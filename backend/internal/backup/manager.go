package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Manager owns local SQLite snapshots, Hermes snapshots, append-only audit copies, off-site
// backup target replication, connectivity/backup/restore tests, and the monthly restore drill.
type Manager struct {
	hubID               string
	hubRoot             string
	backupsDir          string
	hermesDir           string
	auditDir            string
	caps                limits.Caps
	retention           Retention
	store               *store.Store
	secrets             *secrets.Store
	policy              *policy.Engine
	twoperson           *twoperson.Manager
	verifier            TokenVerifier
	encrypter           Encrypter
	hubRecipient        string
	hubIdentity         secrets.Secret
	breakGlassRecipient string
	drivers             *targets.Registry
	deleter             Deleter
	alerts              AlertSink
	audit               AuditSink
	metrics             Metrics
	copyTimeout         time.Duration
	testBackupBytes     int
	probeBytes          int
	snapshotFn          SnapshotFunc
	readFreeSpace       targets.FreeSpaceReader
	now                 func() time.Time
	logger              *slog.Logger

	runMu       sync.Mutex // C22: one backup at a time
	ledgerMu    sync.Mutex // guards state/copies.json
	targetMuMap sync.Mutex
	targetLocks map[string]*sync.Mutex // C22: per-target serialization of copies and tests

	stateMu          sync.Mutex
	targetFailStreak map[string]int
	lastHourlyAt     time.Time
	lastOffsiteOKAt  time.Time

	asyncTests *asyncTestTracker
}

// NewManager initializes a backup Manager from cfg.
func NewManager(cfg Config) (*Manager, error) {
	if strings.TrimSpace(cfg.HubRoot) == "" {
		return nil, fmt.Errorf("%w: HubRoot is required", ErrInvalidConfig)
	}
	if cfg.Store == nil {
		return nil, fmt.Errorf("%w: Store is required", ErrInvalidConfig)
	}
	hubRoot, err := filepath.Abs(cfg.HubRoot)
	if err != nil {
		return nil, fmt.Errorf("backup: resolve HubRoot: %w", err)
	}
	backupsDir := cfg.BackupsDir
	if strings.TrimSpace(backupsDir) == "" {
		backupsDir = filepath.Join(hubRoot, "backups")
	}
	hermesDir := cfg.HermesDir
	if strings.TrimSpace(hermesDir) == "" {
		hermesDir = filepath.Join(hubRoot, "hermes")
	}
	auditDir := cfg.AuditDir
	if strings.TrimSpace(auditDir) == "" {
		auditDir = filepath.Join(hubRoot, "audit")
	}
	hubID := strings.TrimSpace(cfg.HubID)
	if hubID == "" {
		hubID = "hub"
	}
	caps := cfg.Caps
	if caps.Name() == "" {
		caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	ret := applyRetentionOverrides(RetentionForCaps(caps), cfg.RetentionOverrides, logger)

	enc := cfg.Encrypter
	if enc == nil {
		enc = NewAgeEncrypter()
	}
	if strings.TrimSpace(cfg.HubRecipient) != "" {
		if err := enc.ValidateRecipient(cfg.HubRecipient); err != nil {
			return nil, fmt.Errorf("backup: HubRecipient: %w", err)
		}
	}
	if strings.TrimSpace(cfg.BreakGlassRecipient) != "" {
		if err := enc.ValidateRecipient(cfg.BreakGlassRecipient); err != nil {
			return nil, fmt.Errorf("backup: BreakGlassRecipient: %w", err)
		}
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	readFree := cfg.ReadFreeSpace
	if readFree == nil {
		readFree = targets.FreeSpaceBytes
	}
	snapFn := cfg.SnapshotFunc
	if snapFn == nil {
		snapFn = vacuumIntoSnapshot
	}
	copyTimeout := cfg.CopyTimeout
	if copyTimeout <= 0 {
		copyTimeout = DefaultCopyTimeout
	}
	testBytes := cfg.TestBackupBytes
	if testBytes <= 0 {
		testBytes = DefaultTestBackupBytes
	}
	probeBytes := cfg.ProbeBytes
	if probeBytes <= 0 {
		probeBytes = targets.DefaultProbeBytes
	}

	var dirRemover targets.DirRemover
	if cfg.Deleter != nil {
		dirRemover = cfg.Deleter.Delete
	}
	drvs := cfg.Drivers
	if drvs == nil {
		drvs = targets.DefaultRegistry(targets.DefaultRegistryOptions{
			ExternalDisk: targets.ExternalDiskOptions{
				ReadFreeSpace: readFree,
				Now:           nowFn,
			},
			NAS: targets.NASOptions{
				MountBaseDir:  filepath.Join(hubRoot, "run", "mnt"),
				ReadFreeSpace: readFree,
				Now:           nowFn,
			},
			S3: targets.S3Options{
				Now: nowFn,
			},
			Git: targets.GitOptions{
				ScratchBaseDir: filepath.Join(backupsDir, "drills"),
				RemoveDir:      dirRemover,
				Now:            nowFn,
			},
		})
	}

	mgr := &Manager{
		hubID:               hubID,
		hubRoot:             hubRoot,
		backupsDir:          backupsDir,
		hermesDir:           hermesDir,
		auditDir:            auditDir,
		caps:                caps,
		retention:           ret,
		store:               cfg.Store,
		secrets:             cfg.Secrets,
		policy:              cfg.Policy,
		twoperson:           cfg.TwoPerson,
		verifier:            cfg.Verifier,
		encrypter:           enc,
		hubRecipient:        strings.TrimSpace(cfg.HubRecipient),
		hubIdentity:         cfg.HubIdentity,
		breakGlassRecipient: strings.TrimSpace(cfg.BreakGlassRecipient),
		drivers:             drvs,
		deleter:             cfg.Deleter,
		alerts:              cfg.Alerts,
		audit:               cfg.Audit,
		metrics:             cfg.Metrics,
		copyTimeout:         copyTimeout,
		testBackupBytes:     testBytes,
		probeBytes:          probeBytes,
		snapshotFn:          snapFn,
		readFreeSpace:       readFree,
		now:                 nowFn,
		logger:              logger,
		targetLocks:         make(map[string]*sync.Mutex),
		targetFailStreak:    make(map[string]int),
		asyncTests:          newAsyncTestTracker(),
	}
	if cfg.TwoPerson != nil {
		mgr.RegisterTwoPersonExecutor(cfg.TwoPerson)
	}
	return mgr, nil
}

// Retention returns the effective retention policy derived from limits.Caps.
func (m *Manager) Retention() Retention { return m.retention }

// BackupsDir returns the root directory holding local backup sets and drill reports.
func (m *Manager) BackupsDir() string { return m.backupsDir }

// RegisterSchedules binds C22 backup and drill handlers onto a C20 scheduler (R12, R56).
func (m *Manager) RegisterSchedules(reg ScheduleRegistrar) error {
	bindings := []struct {
		name string
		fn   scheduler.Handler
	}{
		{
			name: scheduler.JobBackupHourly,
			fn: func(ctx context.Context, _ scheduler.RunContext) error {
				_, err := m.RunHourly(ctx)
				return err
			},
		},
		{
			name: scheduler.JobBackupNightly,
			fn: func(ctx context.Context, _ scheduler.RunContext) error {
				_, err := m.RunNightly(ctx)
				return err
			},
		},
		{
			name: scheduler.JobBackupWeekly,
			fn: func(ctx context.Context, _ scheduler.RunContext) error {
				_, err := m.RunWeekly(ctx)
				return err
			},
		},
		{
			name: scheduler.JobRestoreDrill,
			fn: func(ctx context.Context, rc scheduler.RunContext) error {
				rep, err := m.RunRestoreDrill(ctx, rc.Actor)
				if err != nil {
					return err
				}
				if rep.Result == "failed" {
					return fmt.Errorf("%w: %s", ErrDrillFailed, rep.Error)
				}
				return nil
			},
		},
		{
			name: scheduler.JobBackupTargetHealth,
			fn: func(ctx context.Context, _ scheduler.RunContext) error {
				return m.CheckTargetHealth(ctx)
			},
		},
	}
	for _, b := range bindings {
		if err := reg.RegisterHandler(b.name, b.fn); err != nil {
			return fmt.Errorf("backup: register schedule %s: %w", b.name, err)
		}
	}
	return nil
}

// IsProtectedBackup implements cleanup.BackupGuard: only ephemeral scratch folders under
// $GH/backups/drills/scratch-* may be deleted by cleanup.Deleter; all backup sets, manifests,
// copy state, and drill reports are protected (Master Plan 12.7, C21 item 17).
func (m *Manager) IsProtectedBackup(_ context.Context, path string) (bool, string) {
	clean, err := canonicalizeExistingPrefix(path)
	if err != nil {
		return true, "cannot resolve backup path"
	}
	drillsDir, err := canonicalizeExistingPrefix(filepath.Join(m.backupsDir, "drills"))
	if err != nil {
		return true, "cannot resolve drills dir"
	}
	if strings.HasPrefix(clean, drillsDir+string(filepath.Separator)) {
		rel, rerr := filepath.Rel(drillsDir, clean)
		if rerr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			top := strings.Split(filepath.ToSlash(rel), "/")[0]
			if strings.HasPrefix(top, "scratch-") {
				return false, ""
			}
		}
	}
	return true, "backup set and drill reports are protected by backup manager"
}

func canonicalizeExistingPrefix(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if eval, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(eval), nil
	}
	var tail []string
	cur := abs
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{filepath.Clean(eval)}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
	}
}

// RunHourly executes the fixed-clock :15 local SQLite VACUUM INTO snapshot and prunes
// local hourly sets to Retention.HourlyLocal (24 on disk-normal, 12 on disk-small).
func (m *Manager) RunHourly(ctx context.Context) (BackupRunResult, error) {
	return m.runBackup(ctx, TierHourly, "", "system", false)
}

// RunNightly executes the fixed-clock 03:00 daily backup: SQLite VACUUM INTO snapshot,
// Hermes homes nightly snapshot (keep 7), append-only audit segment copy, age-encrypted
// fan-out to every enabled backup_target, and safe local/target retention pruning.
func (m *Manager) RunNightly(ctx context.Context) (BackupRunResult, error) {
	return m.runBackup(ctx, TierDaily, "", "system", true)
}

// RunWeekly executes the fixed-clock Sunday 03:10 weekly backup with off-site fan-out
// and retention pruning (4 on disk-normal, 2 on disk-small).
func (m *Manager) RunWeekly(ctx context.Context) (BackupRunResult, error) {
	return m.runBackup(ctx, TierWeekly, "", "system", true)
}

// RunBackupNow executes an on-demand backup set and replicates it to targetID (or every enabled
// target when targetID is empty).
func (m *Manager) RunBackupNow(ctx context.Context, targetID, actor string) (BackupRunResult, error) {
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	return m.runBackup(ctx, TierManual, strings.TrimSpace(targetID), actor, true)
}

func (m *Manager) runBackup(ctx context.Context, tier Tier, singleTargetID, actor string, offsite bool) (BackupRunResult, error) {
	m.runMu.Lock()
	defer m.runMu.Unlock()

	now := m.now().UTC()
	setID := "bks_" + ulid.MustNew(ulid.Timestamp(now), rand.Reader).String()
	setDir := filepath.Join(m.backupsDir, string(tier), setID)
	if err := os.MkdirAll(setDir, 0o700); err != nil {
		return BackupRunResult{}, fmt.Errorf("backup: create set dir %s: %w", setDir, err)
	}

	// 1. SQLite VACUUM INTO snapshot + PRAGMA integrity_check with retry-once (Master Plan C22).
	dbDst := filepath.Join(setDir, "guild.db")
	if err := m.snapshotWithRetry(ctx, dbDst); err != nil {
		_ = removeOwnedTree(setDir)
		m.raiseAlertBestEffort(ctx, Alert{
			Kind:       AlertKindBackupFailed,
			Severity:   SeverityCritical,
			Source:     "backup",
			SubjectRef: setID,
			DedupeKey:  "backup_failed:snapshot:" + string(tier),
			Detail: map[string]any{
				"tier":   string(tier),
				"set_id": setID,
				"error":  err.Error(),
			},
		})
		return BackupRunResult{}, err
	}
	dbHash, dbSize, err := hashFileSHA256(dbDst)
	if err != nil {
		_ = removeOwnedTree(setDir)
		return BackupRunResult{}, fmt.Errorf("backup: hash db snapshot: %w", err)
	}
	tableCounts, auditHeadSeq, auditHeadHash, err := inspectSnapshotDB(ctx, dbDst)
	if err != nil {
		_ = removeOwnedTree(setDir)
		return BackupRunResult{}, err
	}

	manifest := Manifest{
		Version:       1,
		SetID:         setID,
		HubID:         m.hubID,
		Tier:          tier,
		CreatedAt:     now.UnixMilli(),
		Files:         []ManifestFile{{Path: "guild.db", Size: dbSize, SHA256: dbHash}},
		TableCounts:   tableCounts,
		AuditHeadSeq:  auditHeadSeq,
		AuditHeadHash: auditHeadHash,
	}

	entries := []bundleEntry{{archivePath: "guild.db", diskPath: dbDst}}
	res := BackupRunResult{
		SetID:    setID,
		Tier:     tier,
		LocalDir: setDir,
	}

	// 2. For daily/weekly/manual: snapshot Hermes homes and include append-only audit segments.
	var auditSegRelPaths []string
	if offsite {
		hermesSetArchive := filepath.Join(setDir, "hermes.tar.gz")
		hCount, hHash, hSize, herr := archiveDirTarGz(ctx, m.hermesDir, hermesSetArchive)
		if herr != nil {
			_ = removeOwnedTree(setDir)
			return BackupRunResult{}, fmt.Errorf("backup: snapshot hermes homes: %w", herr)
		}
		if hCount > 0 {
			manifest.HermesFileCount = hCount
			manifest.Files = append(manifest.Files, ManifestFile{
				Path:   "hermes.tar.gz",
				Size:   hSize,
				SHA256: hHash,
			})
			entries = append(entries, bundleEntry{archivePath: "hermes.tar.gz", diskPath: hermesSetArchive})

			// Keep dedicated nightly Hermes home snapshots under $GH/backups/hermes/ (keep 7).
			if tier == TierDaily || tier == TierWeekly {
				hSnapID := "bkh_" + ulid.MustNew(ulid.Timestamp(now), rand.Reader).String()
				hSnapDir := filepath.Join(m.backupsDir, "hermes", hSnapID)
				if cerr := copyFileAtomic(hermesSetArchive, filepath.Join(hSnapDir, "hermes.tar.gz"), 0o600); cerr == nil {
					_ = writeJSONFileAtomic(filepath.Join(hSnapDir, "manifest.json"), map[string]any{
						"id":         hSnapID,
						"created_at": now.UnixMilli(),
						"files":      hCount,
						"size":       hSize,
						"sha256":     hHash,
					})
					res.HermesSnapshotDir = hSnapDir
					_, _ = m.pruneLocalDir(filepath.Join(m.backupsDir, "hermes"), m.retention.HermesLocal)
				}
			}
		}

		// Audit daily segment files ($GH/audit/YYYY/MM/DD.jsonl) included in bundle and synced append-only.
		segs, serr := listAuditSegments(ctx, m.auditDir)
		if serr != nil {
			_ = removeOwnedTree(setDir)
			return BackupRunResult{}, fmt.Errorf("backup: list audit segments: %w", serr)
		}
		auditSegRelPaths = segs
		manifest.AuditSegCount = len(segs)
		for _, rel := range segs {
			diskPath := filepath.Join(m.auditDir, filepath.FromSlash(rel))
			sh, ss, herr := hashFileSHA256(diskPath)
			if herr != nil {
				_ = removeOwnedTree(setDir)
				return BackupRunResult{}, fmt.Errorf("backup: hash audit segment %s: %w", rel, herr)
			}
			arcPath := "audit/" + rel
			manifest.Files = append(manifest.Files, ManifestFile{
				Path:   arcPath,
				Size:   ss,
				SHA256: sh,
			})
			entries = append(entries, bundleEntry{archivePath: arcPath, diskPath: diskPath})
		}
	}

	// Build cleartext bundle.tar.gz temporarily for encryption (always removed via os.Remove).
	var plainBundlePath string
	if offsite {
		plainBundlePath = filepath.Join(setDir, ".bundle.tar.gz.tmp")
		if err := createBundleTarGz(ctx, plainBundlePath, manifest, entries); err != nil {
			_ = removeOwnedTree(setDir)
			return BackupRunResult{}, err
		}
		defer func() { _ = os.Remove(plainBundlePath) }()

		// Also store a local age-encrypted copy when base recipients are configured, so even
		// local-only restore drills exercise decryption.
		if baseRecips := m.baseRecipients(); len(baseRecips) > 0 {
			localAgePath := filepath.Join(setDir, "bundle.tar.gz.age")
			bHash, bSize, eerr := m.encryptFile(ctx, plainBundlePath, localAgePath, baseRecips)
			if eerr != nil {
				_ = removeOwnedTree(setDir)
				return BackupRunResult{}, fmt.Errorf("backup: encrypt local bundle: %w", eerr)
			}
			manifest.BundleSHA256 = bHash
			manifest.BundleSizeBytes = bSize
		}
	}

	if err := writeJSONFileAtomic(filepath.Join(setDir, "manifest.json"), manifest); err != nil {
		_ = removeOwnedTree(setDir)
		return BackupRunResult{}, fmt.Errorf("backup: write manifest: %w", err)
	}
	res.Manifest = manifest

	// Clear any prior snapshot alert on success.
	m.clearAlertBestEffort(ctx, "backup_failed:snapshot:"+string(tier))
	if tier == TierHourly {
		m.stateMu.Lock()
		m.lastHourlyAt = now
		m.stateMu.Unlock()
	}

	// 3. Off-site fan-out to every enabled backup_target in name order (R41, C22).
	var enabledTargets []Target
	anyOffsiteVerified := false
	if offsite {
		var terr error
		if singleTargetID != "" {
			var t Target
			t, terr = m.GetTarget(ctx, singleTargetID)
			if terr == nil {
				enabledTargets = []Target{t}
			}
		} else {
			enabledTargets, terr = m.ListEnabledTargets(ctx)
		}
		if terr != nil {
			return res, fmt.Errorf("backup: load backup targets: %w", terr)
		}

		if len(enabledTargets) == 0 && m.retention.OffsiteRequired {
			m.raiseAlertBestEffort(ctx, Alert{
				Kind:       AlertKindBackupFailed,
				Severity:   SeverityCritical,
				Source:     "backup",
				SubjectRef: setID,
				DedupeKey:  "backup_failed:offsite_required",
				Detail: map[string]any{
					"tier":    string(tier),
					"set_id":  setID,
					"message": "disk-small hub requires at least one enabled off-site backup target",
				},
			})
		}

		type failedTargetInfo struct {
			target Target
			errMsg string
			streak int
		}
		var failedTargets []failedTargetInfo

		for _, t := range enabledTargets {
			copyRec, segsSaved, cerr := m.replicateSetToTarget(ctx, t, tier, manifest, plainBundlePath, auditSegRelPaths)
			res.Copies = append(res.Copies, copyRec)
			res.AuditSegmentsSaved += segsSaved
			if cerr != nil {
				streak := m.incTargetFailStreak(t.ID)
				failedTargets = append(failedTargets, failedTargetInfo{
					target: t,
					errMsg: copyRec.Error,
					streak: streak,
				})
				if m.metrics != nil {
					m.metrics.IncTargetCopy(t.ID, "failed")
					m.metrics.SetTargetStatus(t.ID, 0)
				}
				m.logger.Error("backup off-site copy failed; continuing to remaining targets",
					"set_id", setID, "target_id", t.ID, "target_name", t.Name, "err", copyRec.Error)
				continue
			}
			anyOffsiteVerified = true
			m.resetTargetFailStreak(t.ID)
			m.stateMu.Lock()
			m.lastOffsiteOKAt = m.now().UTC()
			m.stateMu.Unlock()
			if m.metrics != nil {
				m.metrics.IncTargetCopy(t.ID, "ok")
				m.metrics.SetTargetStatus(t.ID, 1)
				m.metrics.SetOffsiteLagSeconds(0)
			}
			m.clearAlertBestEffort(ctx, "backup_failed:"+t.ID)
			m.clearAlertBestEffort(ctx, "backup_failed:offsite_required")
			m.clearAlertBestEffort(ctx, "backup_failed:offsite_none")
		}

		// Emit backup_failed alerts for failed targets per C22 severity rules:
		// critical when disk-small OR 2+ consecutive failures OR no enabled target holds a verified copy;
		// warning when another target succeeded on disk-normal first night.
		for _, ft := range failedTargets {
			sev := SeverityWarning
			if m.retention.OffsiteRequired || ft.streak >= 2 || !anyOffsiteVerified {
				sev = SeverityCritical
			}
			m.raiseAlertBestEffort(ctx, Alert{
				Kind:       AlertKindBackupFailed,
				Severity:   sev,
				Source:     "backup",
				SubjectRef: ft.target.ID,
				DedupeKey:  "backup_failed:" + ft.target.ID,
				Detail: map[string]any{
					"set_id":              setID,
					"tier":                string(tier),
					"target_id":           ft.target.ID,
					"target_name":         ft.target.Name,
					"target_kind":         string(ft.target.Kind),
					"consecutive_failure": ft.streak,
					"any_target_verified": anyOffsiteVerified,
					"error":               ft.errMsg,
				},
			})
		}
		if len(enabledTargets) > 0 && !anyOffsiteVerified {
			m.raiseAlertBestEffort(ctx, Alert{
				Kind:       AlertKindBackupFailed,
				Severity:   SeverityCritical,
				Source:     "backup",
				SubjectRef: setID,
				DedupeKey:  "backup_failed:offsite_none",
				Detail: map[string]any{
					"set_id":  setID,
					"tier":    string(tier),
					"message": "no enabled off-site target received a verified copy of the backup set",
				},
			})
		}
	}

	// 4. Local retention pruning.
	switch tier {
	case TierHourly:
		pruned, perr := m.pruneLocalDir(filepath.Join(m.backupsDir, string(TierHourly)), m.retention.HourlyLocal)
		if perr != nil {
			m.logger.Warn("backup: prune local hourly sets failed", "err", perr)
		}
		res.PrunedLocal = pruned
	case TierDaily:
		// C22 item 17: never delete local daily sets while an off-site copy is required/configured
		// and no target holds a verified copy of the newest nightly set!
		if m.canPruneLocalOffsiteTier(len(enabledTargets), anyOffsiteVerified) {
			pruned, perr := m.pruneLocalDir(filepath.Join(m.backupsDir, string(TierDaily)), m.retention.DailyLocal)
			if perr != nil {
				m.logger.Warn("backup: prune local daily sets failed", "err", perr)
			}
			res.PrunedLocal = pruned
		}
	case TierWeekly:
		if m.canPruneLocalOffsiteTier(len(enabledTargets), anyOffsiteVerified) {
			pruned, perr := m.pruneLocalDir(filepath.Join(m.backupsDir, string(TierWeekly)), m.retention.WeeklyLocal)
			if perr != nil {
				m.logger.Warn("backup: prune local weekly sets failed", "err", perr)
			}
			res.PrunedLocal = pruned
		}
	}

	// 5. Metrics & audit.
	if m.metrics != nil {
		m.metrics.SetLastSuccess(tier, float64(now.Unix()))
		totalBytes := dbSize
		if manifest.BundleSizeBytes > 0 {
			totalBytes = manifest.BundleSizeBytes
		}
		m.metrics.SetBackupBytes(tier, totalBytes)
	}
	m.recordAuditBestEffort(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditBackupCompleted,
		Target: setID,
		Details: map[string]any{
			"set_id":        setID,
			"tier":          string(tier),
			"db_bytes":      dbSize,
			"bundle_bytes":  manifest.BundleSizeBytes,
			"targets_total": len(res.Copies),
			"pruned_local":  res.PrunedLocal,
		},
	})
	return res, nil
}

func (m *Manager) canPruneLocalOffsiteTier(enabledTargetCount int, newestVerified bool) bool {
	if enabledTargetCount == 0 && !m.retention.OffsiteRequired {
		return true
	}
	return newestVerified
}

func (m *Manager) snapshotWithRetry(ctx context.Context, dstPath string) error {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if err := m.snapshotFn(ctx, m.store.Path(), dstPath); err != nil {
			lastErr = err
			_ = os.Remove(dstPath)
			continue
		}
		if err := verifySQLiteIntegrity(ctx, dstPath); err != nil {
			lastErr = err
			_ = os.Remove(dstPath)
			m.logger.Warn("backup: snapshot failed PRAGMA integrity_check; retrying once",
				"attempt", attempt, "err", err)
			continue
		}
		return nil
	}
	return fmt.Errorf("backup: snapshot failed after retry: %w", lastErr)
}

func (m *Manager) replicateSetToTarget(
	ctx context.Context,
	t Target,
	tier Tier,
	manifest Manifest,
	plainBundlePath string,
	auditSegRelPaths []string,
) (CopyRecord, int, error) {
	unlock := m.lockTarget(t.ID)
	defer unlock()

	started := m.now().UTC()
	rec := CopyRecord{
		SetID:      manifest.SetID,
		Tier:       tier,
		TargetID:   t.ID,
		TargetName: t.Name,
		State:      "failed",
		StartedAt:  started.UnixMilli(),
	}

	copyCtx, cancel := context.WithTimeout(ctx, m.copyTimeout)
	defer cancel()

	drv, err := m.drivers.Lookup(t.Kind)
	if err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = err.Error()
		_ = m.recordCopy(rec)
		return rec, 0, err
	}
	creds, err := m.loadTargetCredentials(copyCtx, t)
	if err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = err.Error()
		_ = m.recordCopy(rec)
		return rec, 0, err
	}
	defer creds.Zero()

	recips, err := m.recipientsForTarget(t)
	if err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = creds.Scrub(err.Error())
		_ = m.recordCopy(rec)
		return rec, 0, err
	}

	// Encrypt bundle specifically for this target's recipient set into a temp file.
	encTmp, err := os.CreateTemp(filepath.Dir(plainBundlePath), ".enc-target-*.age")
	if err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = err.Error()
		_ = m.recordCopy(rec)
		return rec, 0, err
	}
	encPath := encTmp.Name()
	_ = encTmp.Close()
	defer func() { _ = os.Remove(encPath) }()

	encHash, encSize, err := m.encryptFile(copyCtx, plainBundlePath, encPath, recips)
	if err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = creds.Scrub(err.Error())
		_ = m.recordCopy(rec)
		return rec, 0, err
	}

	spec := t.ToSpec(m.hubID)
	setPrefix := fmt.Sprintf("sets/%s/%s", tier, manifest.SetID)
	bundleKey := setPrefix + "/bundle.tar.gz.age"
	manifestKey := setPrefix + "/manifest.json"

	// Upload encrypted bundle.
	f, err := os.Open(encPath)
	if err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = err.Error()
		_ = m.recordCopy(rec)
		return rec, 0, err
	}
	putErr := drv.PutObject(copyCtx, spec, creds, bundleKey, f, encSize)
	_ = f.Close()
	if putErr != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = creds.Scrub(putErr.Error())
		_ = m.recordCopy(rec)
		return rec, 0, putErr
	}

	// Upload cleartext non-secret remote manifest.
	rm := RemoteManifest{
		Version:         1,
		SetID:           manifest.SetID,
		HubID:           m.hubID,
		Tier:            tier,
		CreatedAt:       manifest.CreatedAt,
		BundleSHA256:    encHash,
		BundleSizeBytes: encSize,
	}
	rmBytes, err := json.MarshalIndent(rm, "", "  ")
	if err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = err.Error()
		_ = m.recordCopy(rec)
		return rec, 0, err
	}
	rmBytes = append(rmBytes, '\n')
	if err := drv.PutObject(copyCtx, spec, creds, manifestKey, bytes.NewReader(rmBytes), int64(len(rmBytes))); err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = creds.Scrub(err.Error())
		_ = m.recordCopy(rec)
		return rec, 0, err
	}

	// Mandatory read-back verification: stream encrypted bundle back and compare size + SHA-256 (C22).
	h := sha256.New()
	cw := &countingWriter{w: h}
	if err := drv.GetObject(copyCtx, spec, creds, bundleKey, cw); err != nil {
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = creds.Scrub(fmt.Sprintf("read-back verify failed: %v", err))
		_ = m.recordCopy(rec)
		return rec, 0, err
	}
	gotHash := hex.EncodeToString(h.Sum(nil))
	if cw.n != encSize || gotHash != encHash {
		merr := fmt.Errorf("%w: target %s read-back mismatch (want size=%d sha256=%s, got size=%d sha256=%s)",
			ErrChecksumMismatch, t.ID, encSize, encHash, cw.n, gotHash)
		rec.EndedAt = m.now().UTC().UnixMilli()
		rec.Error = merr.Error()
		_ = m.recordCopy(rec)
		return rec, 0, merr
	}

	// Write break-glass bootstrap file (backup-bootstrap.age, C22 line 5904) best-effort.
	_ = m.uploadBootstrapFile(copyCtx, drv, spec, creds, t, recips, manifest.SetID)

	// Append-only audit segments copy (never pruned on target; C22 line 5888).
	segsSaved := 0
	if len(auditSegRelPaths) > 0 {
		existingObjs, _ := drv.ListObjects(copyCtx, spec, creds, "audit/")
		existingMap := make(map[string]int64, len(existingObjs))
		for _, o := range existingObjs {
			existingMap[o.Key] = o.Size
		}
		for _, rel := range auditSegRelPaths {
			objKey := "audit/" + rel + ".age"
			srcPath := filepath.Join(m.auditDir, filepath.FromSlash(rel))
			var encBuf bytes.Buffer
			sf, oerr := os.Open(srcPath)
			if oerr != nil {
				continue
			}
			eerr := m.encrypter.Encrypt(copyCtx, &encBuf, sf, recips)
			_ = sf.Close()
			if eerr != nil {
				continue
			}
			if _, exists := existingMap[objKey]; exists && !strings.HasSuffix(rel, m.now().UTC().Format("2006/01/02")+".jsonl") {
				// Completed past-day segment already present on target: append-only, skip re-upload.
				continue
			}
			if perr := drv.PutObject(copyCtx, spec, creds, objKey, bytes.NewReader(encBuf.Bytes()), int64(encBuf.Len())); perr == nil {
				segsSaved++
			}
		}
	}

	// Prune expired sets on target (daily: 7, weekly: 4; NEVER prune audit/!).
	switch tier {
	case TierDaily:
		_ = m.pruneTargetTier(copyCtx, drv, spec, creds, TierDaily, m.retention.DailyTarget)
	case TierWeekly:
		_ = m.pruneTargetTier(copyCtx, drv, spec, creds, TierWeekly, m.retention.WeeklyTarget)
	}

	ended := m.now().UTC()
	rec.State = "verified"
	rec.Bytes = encSize
	rec.SHA256 = encHash
	rec.EndedAt = ended.UnixMilli()
	_ = m.recordCopy(rec)
	_ = m.updateTargetBackupAt(ctx, t.ID, ended.UnixMilli())
	if m.metrics != nil {
		m.metrics.ObserveTargetCopy(ended.Sub(started))
	}
	return rec, segsSaved, nil
}

func (m *Manager) uploadBootstrapFile(
	ctx context.Context,
	drv targets.Driver,
	spec targets.TargetSpec,
	creds targets.Credentials,
	t Target,
	recips []string,
	latestSetID string,
) error {
	bootRecips := recips
	if m.breakGlassRecipient != "" {
		bootRecips = []string{m.breakGlassRecipient}
		if m.hubRecipient != "" && m.hubRecipient != m.breakGlassRecipient {
			bootRecips = append(bootRecips, m.hubRecipient)
		}
	}
	payload := map[string]any{
		"version":       1,
		"hub_id":        m.hubID,
		"target_id":     t.ID,
		"target_name":   t.Name,
		"target_kind":   string(t.Kind),
		"latest_set_id": latestSetID,
		"updated_at":    m.now().UTC().UnixMilli(),
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	var enc bytes.Buffer
	if err := m.encrypter.Encrypt(ctx, &enc, bytes.NewReader(raw), bootRecips); err != nil {
		return err
	}
	return drv.PutObject(ctx, spec, creds, "backup-bootstrap.age", bytes.NewReader(enc.Bytes()), int64(enc.Len()))
}

func (m *Manager) pruneTargetTier(
	ctx context.Context,
	drv targets.Driver,
	spec targets.TargetSpec,
	creds targets.Credentials,
	tier Tier,
	keep int,
) error {
	if keep <= 0 {
		return nil
	}
	prefix := fmt.Sprintf("sets/%s/", tier)
	objs, err := drv.ListObjects(ctx, spec, creds, prefix)
	if err != nil {
		return err
	}
	setKeys := map[string][]string{}
	for _, o := range objs {
		rest := strings.TrimPrefix(o.Key, prefix)
		setID, _, ok := strings.Cut(rest, "/")
		if !ok || setID == "" {
			continue
		}
		setKeys[setID] = append(setKeys[setID], o.Key)
	}
	if len(setKeys) <= keep {
		return nil
	}
	ids := make([]string, 0, len(setKeys))
	for id := range setKeys {
		ids = append(ids, id)
	}
	// ULID set IDs sort chronologically oldest -> newest.
	sort.Strings(ids)
	toDelete := ids[:len(ids)-keep]
	for _, id := range toDelete {
		for _, k := range setKeys[id] {
			_ = drv.DeleteObject(ctx, spec, creds, k)
		}
	}
	return nil
}

func (m *Manager) pruneLocalDir(tierDir string, keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}
	entries, err := os.ReadDir(tierDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && (strings.HasPrefix(e.Name(), "bks_") || strings.HasPrefix(e.Name(), "bkh_")) {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) <= keep {
		return 0, nil
	}
	sort.Strings(dirs)
	pruned := 0
	for _, name := range dirs[:len(dirs)-keep] {
		if err := removeOwnedTree(filepath.Join(tierDir, name)); err != nil {
			return pruned, err
		}
		pruned++
	}
	return pruned, nil
}

// TestConnection runs ordered connectivity checks against a saved backup target, persists
// last_test_at/last_test_result, and audits backup.target_tested. Never raises alerts (C22).
func (m *Manager) TestConnection(ctx context.Context, targetID, actor string) (targets.TestResult, error) {
	t, err := m.GetTarget(ctx, targetID)
	if err != nil {
		return targets.TestResult{}, err
	}
	unlock := m.lockTarget(t.ID)
	defer unlock()

	drv, err := m.drivers.Lookup(t.Kind)
	if err != nil {
		return targets.TestResult{}, err
	}
	creds, err := m.loadTargetCredentials(ctx, t)
	if err != nil {
		return targets.TestResult{}, err
	}
	defer creds.Zero()

	res := drv.TestConnection(ctx, t.ToSpec(m.hubID), creds, targets.ProbeOptions{
		ProbeBytes: m.probeBytes,
	})
	_ = m.updateTargetTestResult(ctx, t.ID, res)
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	m.recordAuditBestEffort(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditTargetTested,
		Target: t.ID,
		Details: map[string]any{
			"target_id": t.ID,
			"name":      t.Name,
			"kind":      string(t.Kind),
			"ok":        res.OK,
			"summary":   res.Summary,
		},
	})
	return res, nil
}

// TestTargetDraft runs TestConnection against an unsaved target draft (R41, P18 / P28).
func (m *Manager) TestTargetDraft(ctx context.Context, spec targets.TargetSpec, secret secrets.Secret) (targets.TestResult, error) {
	if spec.HubID == "" {
		spec.HubID = m.hubID
	}
	drv, err := m.drivers.Lookup(spec.Kind)
	if err != nil {
		return targets.TestResult{}, err
	}
	creds := targets.Credentials{Value: secret}
	defer creds.Zero()
	return drv.TestConnection(ctx, spec, creds, targets.ProbeOptions{
		ProbeBytes: m.probeBytes,
	}), nil
}

// RunBackupTest ("Test backup now", C22 / R41): builds a small encrypted test set (default 1 MiB +
// manifest), writes it under guildhall-test/test-<ts>/, reads it back, decrypts with the hub's
// backup key, compares SHA-256, and deletes only that test set. Manual tests never raise alerts.
func (m *Manager) RunBackupTest(ctx context.Context, targetID, actor string) (targets.TestResult, error) {
	t, err := m.GetTarget(ctx, targetID)
	if err != nil {
		return targets.TestResult{}, err
	}
	unlock := m.lockTarget(t.ID)
	defer unlock()

	res := targets.TestResult{CheckedAt: m.now().UTC().UnixMilli()}
	finish := func() (targets.TestResult, error) {
		_ = m.updateTargetTestResult(ctx, t.ID, res)
		m.auditBackupTest(ctx, actor, t, res)
		return res, nil
	}

	drv, err := m.drivers.Lookup(t.Kind)
	if err != nil {
		res.Checks = []targets.CheckResult{{Check: "driver", Status: targets.CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return finish()
	}
	creds, err := m.loadTargetCredentials(ctx, t)
	if err != nil {
		res.Checks = []targets.CheckResult{{Check: "credentials", Status: targets.CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return finish()
	}
	defer creds.Zero()

	recips, err := m.recipientsForTarget(t)
	if err != nil {
		res.Checks = []targets.CheckResult{{Check: "recipients", Status: targets.CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return finish()
	}
	if m.hubIdentity.IsEmpty() {
		msg := "hub backup identity is required to verify backup test decryption"
		res.Checks = []targets.CheckResult{{Check: "identity", Status: targets.CheckFail, Message: msg}}
		res.Summary = msg
		return finish()
	}

	// 1. Build 1 MiB random payload and encrypt it to the target's recipients.
	t0 := time.Now()
	plain := make([]byte, m.testBackupBytes)
	if _, err := rand.Read(plain); err != nil {
		res.Checks = []targets.CheckResult{{Check: "encrypt", Status: targets.CheckFail, Message: err.Error()}}
		res.Summary = err.Error()
		return finish()
	}
	wantSum := sha256.Sum256(plain)
	var cipherBuf bytes.Buffer
	if err := m.encrypter.Encrypt(ctx, &cipherBuf, bytes.NewReader(plain), recips); err != nil {
		res.Checks = []targets.CheckResult{{Check: "encrypt", Status: targets.CheckFail, DurationMs: time.Since(t0).Milliseconds(), Message: err.Error()}}
		res.Summary = err.Error()
		return finish()
	}
	res.Checks = append(res.Checks, targets.CheckResult{
		Check:      "encrypt",
		Status:     targets.CheckPass,
		DurationMs: time.Since(t0).Milliseconds(),
		Message:    fmt.Sprintf("encrypted %d bytes for %d recipients", len(plain), len(recips)),
	})

	// 2. Write to guildhall-test/test-<unix_ms>/
	t1 := time.Now()
	spec := t.ToSpec(m.hubID)
	testPrefix := fmt.Sprintf("guildhall-test/test-%d", m.now().UTC().UnixMilli())
	objKey := testPrefix + "/payload.bin.age"
	manifestKey := testPrefix + "/manifest.json"
	manifestBytes, _ := json.Marshal(map[string]any{
		"sha256": hex.EncodeToString(wantSum[:]),
		"bytes":  len(plain),
	})
	if err := drv.PutObject(ctx, spec, creds, objKey, bytes.NewReader(cipherBuf.Bytes()), int64(cipherBuf.Len())); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks, targets.CheckResult{Check: "upload", Status: targets.CheckFail, DurationMs: time.Since(t1).Milliseconds(), Message: "upload failed", Detail: msg})
		res.Summary = msg
		return finish()
	}
	_ = drv.PutObject(ctx, spec, creds, manifestKey, bytes.NewReader(manifestBytes), int64(len(manifestBytes)))
	defer func() {
		cleanCtx := context.WithoutCancel(ctx)
		_ = drv.DeleteObject(cleanCtx, spec, creds, objKey)
		_ = drv.DeleteObject(cleanCtx, spec, creds, manifestKey)
	}()
	res.Checks = append(res.Checks, targets.CheckResult{
		Check:      "upload",
		Status:     targets.CheckPass,
		DurationMs: time.Since(t1).Milliseconds(),
		Message:    "uploaded encrypted test set",
	})

	// 3. Read back and decrypt with hub identity, comparing SHA-256.
	t2 := time.Now()
	var downloaded bytes.Buffer
	if err := drv.GetObject(ctx, spec, creds, objKey, &downloaded); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks, targets.CheckResult{Check: "verify", Status: targets.CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "read-back failed", Detail: msg})
		res.Summary = msg
		return finish()
	}
	var decrypted bytes.Buffer
	if err := m.encrypter.Decrypt(ctx, &decrypted, bytes.NewReader(downloaded.Bytes()), []secrets.Secret{m.hubIdentity}); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks, targets.CheckResult{Check: "verify", Status: targets.CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: "decrypt failed", Detail: msg})
		res.Summary = msg
		return finish()
	}
	if sha256.Sum256(decrypted.Bytes()) != wantSum {
		msg := "decrypted SHA-256 mismatch"
		res.Checks = append(res.Checks, targets.CheckResult{Check: "verify", Status: targets.CheckFail, DurationMs: time.Since(t2).Milliseconds(), Message: msg})
		res.Summary = msg
		return finish()
	}
	res.Checks = append(res.Checks, targets.CheckResult{
		Check:      "verify",
		Status:     targets.CheckPass,
		DurationMs: time.Since(t2).Milliseconds(),
		Message:    "read-back decrypted and SHA-256 matched",
	})

	// 4. Delete test set explicitly and assert cleanup.
	t3 := time.Now()
	if err := drv.DeleteObject(ctx, spec, creds, objKey); err != nil {
		msg := creds.Scrub(err.Error())
		res.Checks = append(res.Checks, targets.CheckResult{Check: "cleanup", Status: targets.CheckFail, DurationMs: time.Since(t3).Milliseconds(), Message: "delete test set failed", Detail: msg})
		res.Summary = msg
		return finish()
	}
	_ = drv.DeleteObject(ctx, spec, creds, manifestKey)
	res.Checks = append(res.Checks, targets.CheckResult{
		Check:      "cleanup",
		Status:     targets.CheckPass,
		DurationMs: time.Since(t3).Milliseconds(),
		Message:    "deleted test set from target",
	})
	res.OK = true
	res.Summary = "backup test passed"
	return finish()
}

func (m *Manager) auditBackupTest(ctx context.Context, actor string, t Target, res targets.TestResult) {
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	m.recordAuditBestEffort(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditBackupTest,
		Target: t.ID,
		Details: map[string]any{
			"target_id": t.ID,
			"name":      t.Name,
			"ok":        res.OK,
			"summary":   res.Summary,
		},
	})
}

// RunRestoreTest ("Test restore of the latest set", C22 / R41): downloads the newest (or specified)
// set directly from targetID (never the local copy), restores into a scratch directory under
// $GH/backups/drills/scratch-rst_<ulid>/, verifies checksums, SQLite PRAGMA integrity_check,
// 10 key table counts, audit hash chain, and Hermes snapshot count, then deletes the scratch folder
// via cleanup.Deleter. Manual restore tests persist their result on backup_target and audit
// backup.restore_tested without raising alerts.
func (m *Manager) RunRestoreTest(ctx context.Context, targetID, setID, actor string) (DrillReport, error) {
	t, err := m.GetTarget(ctx, targetID)
	if err != nil {
		return DrillReport{}, err
	}
	unlock := m.lockTarget(t.ID)
	defer unlock()

	rep := m.restoreVerifyFromTarget(ctx, "rst_"+ulid.Make().String(), t, setID, nil)

	tr := targets.TestResult{
		OK:        rep.Result == "ok",
		CheckedAt: rep.EndedAt,
		Checks:    rep.Checks,
		Summary:   rep.Result,
	}
	if rep.Error != "" {
		tr.Summary = rep.Error
	}
	_ = m.updateTargetRestoreTestResult(ctx, t.ID, tr)

	// Persist durable restore test drill report under $GH/backups/drills/<rst_id>.json (protected by cleanup denylist).
	reportPath := filepath.Join(m.backupsDir, "drills", rep.ID+".json")
	if werr := writeJSONFileAtomic(reportPath, rep); werr != nil {
		m.logger.Warn("backup: write restore test report failed", "report_id", rep.ID, "err", werr)
	}

	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	m.recordAuditBestEffort(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditRestoreTest,
		Target: t.ID,
		Details: map[string]any{
			"target_id":       t.ID,
			"backup_set":      rep.BackupSetID,
			"result":          rep.Result,
			"duration_ms":     rep.DurationMs,
			"scratch_cleaned": rep.ScratchCleaned,
		},
	})
	return rep, nil
}

// RunRestoreDrill executes the scheduled monthly restore drill (PROP-A6, R12, R56, Master Plan C22).
// When enabled off-site targets exist, it restores and verifies the latest set from each enabled
// target in name order (proving the full off-site decryption & restore path). With no enabled target,
// it verifies the newest local set with warning "Local set only". On any failure it raises a critical
// `restore_drill_failed` alert through AlertSink.
func (m *Manager) RunRestoreDrill(ctx context.Context, actor string) (DrillReport, error) {
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	started := m.now().UTC()
	drillID := "drl_" + ulid.MustNew(ulid.Timestamp(started), rand.Reader).String()

	enabledTargets, err := m.ListEnabledTargets(ctx)
	if err != nil {
		return DrillReport{}, fmt.Errorf("backup: list enabled targets for drill: %w", err)
	}

	var finalRep DrillReport
	if len(enabledTargets) == 0 {
		finalRep = m.restoreVerifyLocalLatest(ctx, drillID)
	} else {
		// Verify every enabled target in name order; if any fails, record failure.
		finalRep = DrillReport{
			ID:        drillID,
			StartedAt: started.UnixMilli(),
			Result:    "ok",
		}
		allSkippedDisk := true
		for _, t := range enabledTargets {
			unlock := m.lockTarget(t.ID)
			sub := m.restoreVerifyFromTarget(ctx, drillID+"_"+t.ID, t, "", nil)
			unlock()

			if finalRep.BackupSetID == "" {
				finalRep.BackupSetID = sub.BackupSetID
				finalRep.TargetID = t.ID
				finalRep.TargetName = t.Name
			}
			for _, c := range sub.Checks {
				c.Check = t.Name + ":" + c.Check
				finalRep.Checks = append(finalRep.Checks, c)
			}
			finalRep.ScratchCleaned = sub.ScratchCleaned
			finalRep.TableCounts = sub.TableCounts
			finalRep.AuditChecked = sub.AuditChecked
			finalRep.HermesFileCount = sub.HermesFileCount

			if sub.Result != "skipped_disk" {
				allSkippedDisk = false
			}
			if sub.Result == "failed" {
				finalRep.Result = "failed"
				finalRep.TargetID = t.ID
				finalRep.TargetName = t.Name
				finalRep.BackupSetID = sub.BackupSetID
				finalRep.Error = sub.Error
				break
			}
		}
		if allSkippedDisk && finalRep.Result == "ok" {
			finalRep.Result = "skipped_disk"
		}
		ended := m.now().UTC()
		finalRep.EndedAt = ended.UnixMilli()
		finalRep.DurationMs = ended.Sub(started).Milliseconds()
	}

	// Persist durable drill report under $GH/backups/drills/<drl_id>.json (protected by cleanup denylist).
	reportPath := filepath.Join(m.backupsDir, "drills", finalRep.ID+".json")
	if err := writeJSONFileAtomic(reportPath, finalRep); err != nil {
		m.logger.Warn("backup: write drill report failed", "drill_id", finalRep.ID, "err", err)
	}

	// Metrics & alerts.
	switch finalRep.Result {
	case "ok":
		if m.metrics != nil {
			m.metrics.SetRestoreDrillResult(1)
		}
		m.clearAlertBestEffort(ctx, AlertKindRestoreDrillFailed)
	case "skipped_disk":
		if m.metrics != nil {
			m.metrics.SetRestoreDrillResult(2)
		}
	default:
		if m.metrics != nil {
			m.metrics.SetRestoreDrillResult(0)
		}
		m.raiseAlertBestEffort(ctx, Alert{
			Kind:       AlertKindRestoreDrillFailed,
			Severity:   SeverityCritical,
			Source:     "backup",
			SubjectRef: finalRep.ID,
			DedupeKey:  AlertKindRestoreDrillFailed,
			Detail: map[string]any{
				"drill_id":    finalRep.ID,
				"backup_set":  finalRep.BackupSetID,
				"target_id":   finalRep.TargetID,
				"target_name": finalRep.TargetName,
				"error":       finalRep.Error,
			},
		})
	}

	m.recordAuditBestEffort(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditDrillCompleted,
		Target: finalRep.ID,
		Details: map[string]any{
			"drill_id":        finalRep.ID,
			"backup_set":      finalRep.BackupSetID,
			"target_id":       finalRep.TargetID,
			"result":          finalRep.Result,
			"local_only":      finalRep.LocalOnly,
			"duration_ms":     finalRep.DurationMs,
			"scratch_cleaned": finalRep.ScratchCleaned,
			"error":           finalRep.Error,
		},
	})
	return finalRep, nil
}

func (m *Manager) restoreVerifyFromTarget(
	ctx context.Context,
	runID string,
	t Target,
	wantSetID string,
	identities []secrets.Secret,
) (rep DrillReport) {
	started := m.now().UTC()
	rep = DrillReport{
		ID:         runID,
		TargetID:   t.ID,
		TargetName: t.Name,
		StartedAt:  started.UnixMilli(),
		Result:     "failed",
	}
	finish := func(result, errMsg string) DrillReport {
		ended := m.now().UTC()
		rep.EndedAt = ended.UnixMilli()
		rep.DurationMs = ended.Sub(started).Milliseconds()
		rep.Result = result
		rep.Error = errMsg
		return rep
	}

	drv, err := m.drivers.Lookup(t.Kind)
	if err != nil {
		return finish("failed", err.Error())
	}
	creds, err := m.loadTargetCredentials(ctx, t)
	if err != nil {
		return finish("failed", err.Error())
	}
	defer creds.Zero()

	spec := t.ToSpec(m.hubID)
	objs, err := drv.ListObjects(ctx, spec, creds, "sets/")
	if err != nil {
		return finish("failed", creds.Scrub(fmt.Sprintf("list target sets failed: %v", err)))
	}

	bundleKey, manifestKey, foundSetID, bundleSize := selectRemoteSet(objs, wantSetID)
	if bundleKey == "" {
		return finish("failed", fmt.Sprintf("no backup set found on target %s", t.Name))
	}
	rep.BackupSetID = foundSetID

	// Disk space guard: skip when free space < 2 * set size (Master Plan C22, PROP-A6).
	if err := os.MkdirAll(filepath.Join(m.backupsDir, "drills"), 0o700); err != nil {
		return finish("failed", err.Error())
	}
	if freeBytes, ferr := m.readFreeSpace(filepath.Join(m.backupsDir, "drills")); ferr == nil && bundleSize > 0 {
		needed := uint64(bundleSize) * 2
		if freeBytes < needed {
			rep.Checks = append(rep.Checks, targets.CheckResult{
				Check:   "disk_space",
				Status:  targets.CheckWarn,
				Message: fmt.Sprintf("skipped_disk: %d bytes free, %d bytes needed", freeBytes, needed),
			})
			rep.ScratchCleaned = true
			return finish("skipped_disk", "")
		}
	}

	// Scratch folder under $GH/backups/drills/scratch-<runID>/ (explicitly permitted by cleanup.Deleter).
	scratchDir := filepath.Join(m.backupsDir, "drills", "scratch-"+runID)
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		return finish("failed", err.Error())
	}
	defer func() {
		if cerr := m.removeScratch(context.WithoutCancel(ctx), scratchDir); cerr != nil {
			m.logger.Warn("backup: failed to remove restore scratch dir", "path", scratchDir, "err", cerr)
			return
		}
		if _, serr := os.Stat(scratchDir); errors.Is(serr, os.ErrNotExist) {
			rep.ScratchCleaned = true
		}
	}()

	// Optional remote manifest check (verifies encrypted blob hash before decrypting).
	var remoteManifest *RemoteManifest
	if manifestKey != "" {
		var mbuf bytes.Buffer
		if gerr := drv.GetObject(ctx, spec, creds, manifestKey, &mbuf); gerr == nil {
			var rm RemoteManifest
			if json.Unmarshal(mbuf.Bytes(), &rm) == nil {
				remoteManifest = &rm
			}
		}
	}

	// Download encrypted bundle from target (NEVER from local copy).
	encPath := filepath.Join(scratchDir, "bundle.tar.gz.age")
	ef, err := os.OpenFile(encPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return finish("failed", err.Error())
	}
	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(ef, h)}
	getErr := drv.GetObject(ctx, spec, creds, bundleKey, cw)
	clErr := ef.Close()
	if getErr != nil || clErr != nil {
		return finish("failed", creds.Scrub(fmt.Sprintf("download bundle failed: %v", errors.Join(getErr, clErr))))
	}
	if remoteManifest != nil {
		gotSum := hex.EncodeToString(h.Sum(nil))
		if gotSum != remoteManifest.BundleSHA256 || cw.n != remoteManifest.BundleSizeBytes {
			msg := fmt.Sprintf("downloaded bundle checksum mismatch: want %s (%d bytes), got %s (%d bytes)",
				remoteManifest.BundleSHA256, remoteManifest.BundleSizeBytes, gotSum, cw.n)
			rep.Checks = append(rep.Checks, targets.CheckResult{Check: "download_checksum", Status: targets.CheckFail, Message: msg})
			return finish("failed", msg)
		}
	}
	rep.Checks = append(rep.Checks, targets.CheckResult{
		Check:   "download",
		Status:  targets.CheckPass,
		Message: fmt.Sprintf("downloaded set %s (%d bytes) from %s", foundSetID, cw.n, t.Name),
	})

	// Decrypt using supplied identities or hub identity.
	ids := identities
	if len(ids) == 0 && !m.hubIdentity.IsEmpty() {
		ids = []secrets.Secret{m.hubIdentity}
	}
	if len(ids) == 0 {
		msg := "no decryption identity available"
		rep.Checks = append(rep.Checks, targets.CheckResult{Check: "decrypt", Status: targets.CheckFail, Message: msg})
		return finish("failed", msg)
	}
	plainTarPath := filepath.Join(scratchDir, "bundle.tar.gz")
	if err := m.decryptFile(ctx, encPath, plainTarPath, ids); err != nil {
		msg := fmt.Sprintf("decrypt failed: %v", err)
		rep.Checks = append(rep.Checks, targets.CheckResult{Check: "decrypt", Status: targets.CheckFail, Message: msg})
		return finish("failed", msg)
	}
	rep.Checks = append(rep.Checks, targets.CheckResult{
		Check:   "decrypt",
		Status:  targets.CheckPass,
		Message: "decrypted backup bundle",
	})

	// Extract into scratchDir/extracted and verify everything.
	extractDir := filepath.Join(scratchDir, "extracted")
	if _, err := extractTarGz(ctx, plainTarPath, extractDir); err != nil {
		msg := fmt.Sprintf("extract bundle failed: %v", err)
		rep.Checks = append(rep.Checks, targets.CheckResult{Check: "extract", Status: targets.CheckFail, Message: msg})
		return finish("failed", msg)
	}
	manifest, err := readManifestFile(filepath.Join(extractDir, "manifest.json"))
	if err != nil {
		return finish("failed", err.Error())
	}
	checks, auditChecked, verr := verifyRestoredDir(ctx, extractDir, manifest)
	rep.Checks = append(rep.Checks, checks...)
	rep.TableCounts = manifest.TableCounts
	rep.AuditChecked = auditChecked
	rep.HermesFileCount = manifest.HermesFileCount
	if verr != nil {
		return finish("failed", verr.Error())
	}
	return finish("ok", "")
}

func (m *Manager) restoreVerifyLocalLatest(ctx context.Context, drillID string) (rep DrillReport) {
	started := m.now().UTC()
	rep = DrillReport{
		ID:        drillID,
		StartedAt: started.UnixMilli(),
		Result:    "failed",
		LocalOnly: true,
		Warning:   "Local set only",
	}
	finish := func(result, errMsg string) DrillReport {
		ended := m.now().UTC()
		rep.EndedAt = ended.UnixMilli()
		rep.DurationMs = ended.Sub(started).Milliseconds()
		rep.Result = result
		rep.Error = errMsg
		return rep
	}

	setDir, manifest, err := m.findLatestLocalSet()
	if err != nil {
		return finish("failed", err.Error())
	}
	rep.BackupSetID = manifest.SetID

	// Disk space guard: skip when free space < 2 * set size.
	var setSize int64
	if manifest.BundleSizeBytes > 0 {
		setSize = manifest.BundleSizeBytes
	} else {
		for _, f := range manifest.Files {
			setSize += f.Size
		}
	}
	if err := os.MkdirAll(filepath.Join(m.backupsDir, "drills"), 0o700); err != nil {
		return finish("failed", err.Error())
	}
	if freeBytes, ferr := m.readFreeSpace(filepath.Join(m.backupsDir, "drills")); ferr == nil && setSize > 0 {
		if freeBytes < uint64(setSize)*2 {
			rep.Checks = append(rep.Checks, targets.CheckResult{
				Check:   "disk_space",
				Status:  targets.CheckWarn,
				Message: fmt.Sprintf("skipped_disk: %d bytes free, %d bytes needed", freeBytes, uint64(setSize)*2),
			})
			rep.ScratchCleaned = true
			return finish("skipped_disk", "")
		}
	}

	scratchDir := filepath.Join(m.backupsDir, "drills", "scratch-"+drillID)
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		return finish("failed", err.Error())
	}
	defer func() {
		if cerr := m.removeScratch(context.WithoutCancel(ctx), scratchDir); cerr != nil {
			m.logger.Warn("backup: failed to remove restore scratch dir", "path", scratchDir, "err", cerr)
			return
		}
		if _, serr := os.Stat(scratchDir); errors.Is(serr, os.ErrNotExist) {
			rep.ScratchCleaned = true
		}
	}()

	extractDir := filepath.Join(scratchDir, "extracted")
	localBundleAge := filepath.Join(setDir, "bundle.tar.gz.age")
	if _, serr := os.Stat(localBundleAge); serr == nil && !m.hubIdentity.IsEmpty() {
		// Verify local encrypted bundle checksum if present, decrypt, and extract.
		if manifest.BundleSHA256 != "" {
			gotHash, gotSize, herr := hashFileSHA256(localBundleAge)
			if herr != nil || gotHash != manifest.BundleSHA256 || gotSize != manifest.BundleSizeBytes {
				msg := fmt.Sprintf("local encrypted bundle tampered or corrupt (want %s, got %s)", manifest.BundleSHA256, gotHash)
				rep.Checks = append(rep.Checks, targets.CheckResult{Check: "bundle_checksum", Status: targets.CheckFail, Message: msg})
				return finish("failed", msg)
			}
		}
		plainTar := filepath.Join(scratchDir, "bundle.tar.gz")
		if err := m.decryptFile(ctx, localBundleAge, plainTar, []secrets.Secret{m.hubIdentity}); err != nil {
			msg := fmt.Sprintf("decrypt local bundle failed: %v", err)
			rep.Checks = append(rep.Checks, targets.CheckResult{Check: "decrypt", Status: targets.CheckFail, Message: msg})
			return finish("failed", msg)
		}
		if _, err := extractTarGz(ctx, plainTar, extractDir); err != nil {
			msg := fmt.Sprintf("extract local bundle failed: %v", err)
			rep.Checks = append(rep.Checks, targets.CheckResult{Check: "extract", Status: targets.CheckFail, Message: msg})
			return finish("failed", msg)
		}
		innerManifest, err := readManifestFile(filepath.Join(extractDir, "manifest.json"))
		if err != nil {
			return finish("failed", err.Error())
		}
		manifest = innerManifest
	} else {
		// Copy local set files (e.g. hourly snapshot without encrypted bundle) into scratchDir/extracted.
		if err := os.MkdirAll(extractDir, 0o700); err != nil {
			return finish("failed", err.Error())
		}
		for _, mf := range manifest.Files {
			src := filepath.Join(setDir, filepath.FromSlash(mf.Path))
			dst := filepath.Join(extractDir, filepath.FromSlash(mf.Path))
			if err := copyFileAtomic(src, dst, 0o600); err != nil {
				return finish("failed", fmt.Sprintf("stage local file %s: %v", mf.Path, err))
			}
		}
	}

	checks, auditChecked, verr := verifyRestoredDir(ctx, extractDir, manifest)
	rep.Checks = append(rep.Checks, checks...)
	rep.TableCounts = manifest.TableCounts
	rep.AuditChecked = auditChecked
	rep.HermesFileCount = manifest.HermesFileCount
	if verr != nil {
		return finish("failed", verr.Error())
	}
	return finish("ok", "")
}

// RestoreOptions configures RestoreToDir for full hub restore (same hub or replacement Mac).
type RestoreOptions struct {
	// TargetID selects an off-site backup target; empty restores from a local backup set.
	TargetID string
	// SetID selects a specific backup set ID; empty restores the newest available set.
	SetID string
	// DestDir is the destination hub root directory where db/guild.db, hermes/, and audit/ are placed.
	DestDir string
	// Identities supplies decryption identities (e.g. hub backup key or owner break-glass key).
	// Defaults to Manager's HubIdentity when empty.
	Identities []secrets.Secret
	// Actor is recorded in the backup.restored audit event.
	Actor string
}

// RestoreToDir downloads/reads a backup set, decrypts (if encrypted), verifies manifest checksums,
// SQLite PRAGMA integrity_check, 10 key table counts, and audit hash chain in a scratch directory,
// and only after all checks pass places db/guild.db, hermes/, and audit/ into opts.DestDir.
func (m *Manager) RestoreToDir(ctx context.Context, opts RestoreOptions) (Manifest, error) {
	if strings.TrimSpace(opts.DestDir) == "" {
		return Manifest{}, fmt.Errorf("%w: DestDir is required", ErrInvalidConfig)
	}
	destDir, err := filepath.Abs(opts.DestDir)
	if err != nil {
		return Manifest{}, err
	}
	runID := "restore_" + ulid.Make().String()
	scratchDir := filepath.Join(m.backupsDir, "drills", "scratch-"+runID)
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		return Manifest{}, err
	}
	defer func() {
		_ = m.removeScratch(context.WithoutCancel(ctx), scratchDir)
	}()

	extractDir := filepath.Join(scratchDir, "extracted")
	var manifest Manifest

	ids := opts.Identities
	if len(ids) == 0 && !m.hubIdentity.IsEmpty() {
		ids = []secrets.Secret{m.hubIdentity}
	}

	if strings.TrimSpace(opts.TargetID) != "" {
		t, gerr := m.GetTarget(ctx, opts.TargetID)
		if gerr != nil {
			return Manifest{}, gerr
		}
		drv, lerr := m.drivers.Lookup(t.Kind)
		if lerr != nil {
			return Manifest{}, lerr
		}
		creds, cerr := m.loadTargetCredentials(ctx, t)
		if cerr != nil {
			return Manifest{}, cerr
		}
		defer creds.Zero()

		spec := t.ToSpec(m.hubID)
		objs, lerr := drv.ListObjects(ctx, spec, creds, "sets/")
		if lerr != nil {
			return Manifest{}, lerr
		}
		bundleKey, _, _, _ := selectRemoteSet(objs, opts.SetID)
		if bundleKey == "" {
			return Manifest{}, fmt.Errorf("%w: set %q on target %s", ErrNotFound, opts.SetID, t.ID)
		}
		encPath := filepath.Join(scratchDir, "bundle.tar.gz.age")
		ef, oerr := os.OpenFile(encPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if oerr != nil {
			return Manifest{}, oerr
		}
		gErr := drv.GetObject(ctx, spec, creds, bundleKey, ef)
		cErr := ef.Close()
		if gErr != nil || cErr != nil {
			return Manifest{}, errors.Join(gErr, cErr)
		}
		plainTar := filepath.Join(scratchDir, "bundle.tar.gz")
		if err := m.decryptFile(ctx, encPath, plainTar, ids); err != nil {
			return Manifest{}, err
		}
		if _, err := extractTarGz(ctx, plainTar, extractDir); err != nil {
			return Manifest{}, err
		}
		manifest, err = readManifestFile(filepath.Join(extractDir, "manifest.json"))
		if err != nil {
			return Manifest{}, err
		}
	} else {
		var setDir string
		if strings.TrimSpace(opts.SetID) != "" {
			setDir, manifest, err = m.findLocalSetByID(opts.SetID)
		} else {
			setDir, manifest, err = m.findLatestLocalSet()
		}
		if err != nil {
			return Manifest{}, err
		}
		localBundleAge := filepath.Join(setDir, "bundle.tar.gz.age")
		if _, serr := os.Stat(localBundleAge); serr == nil && len(ids) > 0 {
			plainTar := filepath.Join(scratchDir, "bundle.tar.gz")
			if err := m.decryptFile(ctx, localBundleAge, plainTar, ids); err != nil {
				return Manifest{}, err
			}
			if _, err := extractTarGz(ctx, plainTar, extractDir); err != nil {
				return Manifest{}, err
			}
			manifest, err = readManifestFile(filepath.Join(extractDir, "manifest.json"))
			if err != nil {
				return Manifest{}, err
			}
		} else {
			if err := os.MkdirAll(extractDir, 0o700); err != nil {
				return Manifest{}, err
			}
			for _, mf := range manifest.Files {
				src := filepath.Join(setDir, filepath.FromSlash(mf.Path))
				dst := filepath.Join(extractDir, filepath.FromSlash(mf.Path))
				if err := copyFileAtomic(src, dst, 0o600); err != nil {
					return Manifest{}, err
				}
			}
		}
	}

	if _, _, verr := verifyRestoredDir(ctx, extractDir, manifest); verr != nil {
		return Manifest{}, verr
	}

	// Place verified files into destDir.
	if err := copyFileAtomic(filepath.Join(extractDir, "guild.db"), filepath.Join(destDir, "db", "guild.db"), 0o600); err != nil {
		return Manifest{}, fmt.Errorf("backup: place restored guild.db: %w", err)
	}
	if manifest.HermesFileCount > 0 {
		if _, err := extractTarGz(ctx, filepath.Join(extractDir, "hermes.tar.gz"), filepath.Join(destDir, "hermes")); err != nil {
			return Manifest{}, fmt.Errorf("backup: restore hermes homes: %w", err)
		}
	}
	for _, mf := range manifest.Files {
		if strings.HasPrefix(mf.Path, "audit/") {
			src := filepath.Join(extractDir, filepath.FromSlash(mf.Path))
			dst := filepath.Join(destDir, filepath.FromSlash(mf.Path))
			if err := copyFileAtomic(src, dst, 0o640); err != nil {
				return Manifest{}, fmt.Errorf("backup: restore audit segment %s: %w", mf.Path, err)
			}
		}
	}

	actor := strings.TrimSpace(opts.Actor)
	if actor == "" {
		actor = "system"
	}
	m.recordAuditBestEffort(ctx, AuditEvent{
		Actor:  actor,
		Action: AuditBackupRestored,
		Target: manifest.SetID,
		Details: map[string]any{
			"set_id":    manifest.SetID,
			"target_id": opts.TargetID,
			"dest_dir":  destDir,
		},
	})
	return manifest, nil
}

// ListBackups returns local backup sets (when targetID == "") or sets stored on a specific target.
func (m *Manager) ListBackups(ctx context.Context, targetID string) ([]SetInfo, error) {
	if strings.TrimSpace(targetID) != "" {
		return m.listRemoteBackups(ctx, targetID)
	}
	var out []SetInfo
	for _, tier := range []Tier{TierHourly, TierDaily, TierWeekly, TierManual} {
		tierDir := filepath.Join(m.backupsDir, string(tier))
		entries, err := os.ReadDir(tierDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), "bks_") {
				continue
			}
			setDir := filepath.Join(tierDir, e.Name())
			mf, err := readManifestFile(filepath.Join(setDir, "manifest.json"))
			if err != nil {
				continue
			}
			var size int64
			if mf.BundleSizeBytes > 0 {
				size = mf.BundleSizeBytes
			} else {
				for _, f := range mf.Files {
					size += f.Size
				}
			}
			out = append(out, SetInfo{
				ID:        mf.SetID,
				Tier:      mf.Tier,
				CreatedAt: mf.CreatedAt,
				SizeBytes: size,
				Verified:  true,
				Path:      setDir,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

func (m *Manager) listRemoteBackups(ctx context.Context, targetID string) ([]SetInfo, error) {
	t, err := m.GetTarget(ctx, targetID)
	if err != nil {
		return nil, err
	}
	drv, err := m.drivers.Lookup(t.Kind)
	if err != nil {
		return nil, err
	}
	creds, err := m.loadTargetCredentials(ctx, t)
	if err != nil {
		return nil, err
	}
	defer creds.Zero()

	spec := t.ToSpec(m.hubID)
	objs, err := drv.ListObjects(ctx, spec, creds, "sets/")
	if err != nil {
		return nil, err
	}
	var out []SetInfo
	for _, o := range objs {
		if !strings.HasSuffix(o.Key, "/bundle.tar.gz.age") {
			continue
		}
		segs := strings.Split(o.Key, "/")
		if len(segs) < 4 {
			continue
		}
		tier := Tier(segs[1])
		setID := segs[2]
		out = append(out, SetInfo{
			ID:        setID,
			Tier:      tier,
			TargetID:  t.ID,
			CreatedAt: o.ModifiedAt,
			SizeBytes: o.Size,
			Verified:  m.hasVerifiedOffsiteCopy(setID),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// ListRestoreDrills returns persisted restore drill reports newest-first.
func (m *Manager) ListRestoreDrills() ([]DrillReport, error) {
	drillsDir := filepath.Join(m.backupsDir, "drills")
	entries, err := os.ReadDir(drillsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []DrillReport
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") ||
			(!strings.HasPrefix(e.Name(), "drl_") && !strings.HasPrefix(e.Name(), "rst_")) {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(drillsDir, e.Name()))
		if rerr != nil {
			continue
		}
		var rep DrillReport
		if json.Unmarshal(raw, &rep) == nil {
			out = append(out, rep)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	return out, nil
}

// CheckTargetHealth checks hourly backup freshness (C22: alert critical if no hourly backup > 3h),
// off-site lag metric, and disk-small off-site requirement (wired to scheduler.JobBackupTargetHealth).
func (m *Manager) CheckTargetHealth(ctx context.Context) error {
	now := m.now().UTC()
	m.stateMu.Lock()
	lastHourly := m.lastHourlyAt
	lastOffsite := m.lastOffsiteOKAt
	m.stateMu.Unlock()

	if !lastHourly.IsZero() && now.Sub(lastHourly) > DefaultHourlyFreshLimit {
		m.raiseAlertBestEffort(ctx, Alert{
			Kind:       AlertKindBackupFailed,
			Severity:   SeverityCritical,
			Source:     "backup",
			SubjectRef: "hourly",
			DedupeKey:  "backup_failed:hourly_stale",
			Detail: map[string]any{
				"last_hourly_at": lastHourly.UnixMilli(),
				"age_seconds":    int64(now.Sub(lastHourly).Seconds()),
			},
		})
	}
	if !lastOffsite.IsZero() && m.metrics != nil {
		m.metrics.SetOffsiteLagSeconds(now.Sub(lastOffsite).Seconds())
	}
	if m.retention.OffsiteRequired {
		enabled, err := m.ListEnabledTargets(ctx)
		if err != nil {
			return err
		}
		if len(enabled) == 0 {
			m.raiseAlertBestEffort(ctx, Alert{
				Kind:       AlertKindBackupFailed,
				Severity:   SeverityCritical,
				Source:     "backup",
				SubjectRef: "offsite",
				DedupeKey:  "backup_failed:offsite_required",
				Detail: map[string]any{
					"message": "disk-small hub has no enabled off-site backup target",
				},
			})
		}
	}
	return nil
}

// --- Internal helpers ---

func selectRemoteSet(objs []targets.ObjectInfo, wantSetID string) (bundleKey, manifestKey, setID string, bundleSize int64) {
	type candidate struct {
		setID       string
		bundleKey   string
		manifestKey string
		bundleSize  int64
	}
	byID := map[string]*candidate{}
	for _, o := range objs {
		segs := strings.Split(o.Key, "/")
		if len(segs) < 4 || segs[0] != "sets" {
			continue
		}
		id := segs[2]
		if wantSetID != "" && id != wantSetID {
			continue
		}
		c := byID[id]
		if c == nil {
			c = &candidate{setID: id}
			byID[id] = c
		}
		switch segs[3] {
		case "bundle.tar.gz.age":
			c.bundleKey = o.Key
			c.bundleSize = o.Size
		case "manifest.json":
			c.manifestKey = o.Key
		}
	}
	var ids []string
	for id, c := range byID {
		if c.bundleKey != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", "", "", 0
	}
	sort.Strings(ids)
	newest := byID[ids[len(ids)-1]]
	return newest.bundleKey, newest.manifestKey, newest.setID, newest.bundleSize
}

func (m *Manager) findLatestLocalSet() (string, Manifest, error) {
	// Prefer daily/weekly/manual sets over hourly when available.
	for _, tiers := range [][]Tier{{TierDaily, TierWeekly, TierManual}, {TierHourly}} {
		var bestDir string
		var bestManifest Manifest
		for _, tier := range tiers {
			tierDir := filepath.Join(m.backupsDir, string(tier))
			entries, err := os.ReadDir(tierDir)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() || !strings.HasPrefix(e.Name(), "bks_") {
					continue
				}
				setDir := filepath.Join(tierDir, e.Name())
				mf, merr := readManifestFile(filepath.Join(setDir, "manifest.json"))
				if merr != nil {
					continue
				}
				if bestDir == "" || mf.CreatedAt > bestManifest.CreatedAt || (mf.CreatedAt == bestManifest.CreatedAt && mf.SetID > bestManifest.SetID) {
					bestDir = setDir
					bestManifest = mf
				}
			}
		}
		if bestDir != "" {
			return bestDir, bestManifest, nil
		}
	}
	return "", Manifest{}, fmt.Errorf("%w: no local backup sets found", ErrNotFound)
}

func (m *Manager) findLocalSetByID(setID string) (string, Manifest, error) {
	for _, tier := range []Tier{TierDaily, TierWeekly, TierManual, TierHourly} {
		setDir := filepath.Join(m.backupsDir, string(tier), setID)
		mf, err := readManifestFile(filepath.Join(setDir, "manifest.json"))
		if err == nil {
			return setDir, mf, nil
		}
	}
	return "", Manifest{}, fmt.Errorf("%w: local set %q", ErrNotFound, setID)
}

func (m *Manager) baseRecipients() []string {
	var out []string
	if m.hubRecipient != "" {
		out = append(out, m.hubRecipient)
	}
	if m.breakGlassRecipient != "" && m.breakGlassRecipient != m.hubRecipient {
		out = append(out, m.breakGlassRecipient)
	}
	return out
}

func (m *Manager) recipientsForTarget(t Target) ([]string, error) {
	seen := map[string]struct{}{}
	var out []string
	add := func(r string) error {
		r = strings.TrimSpace(r)
		if r == "" {
			return nil
		}
		if _, dup := seen[r]; dup {
			return nil
		}
		if err := m.encrypter.ValidateRecipient(r); err != nil {
			return err
		}
		seen[r] = struct{}{}
		out = append(out, r)
		return nil
	}
	if err := add(m.hubRecipient); err != nil {
		return nil, err
	}
	if err := add(m.breakGlassRecipient); err != nil {
		return nil, err
	}
	for _, r := range t.ExtraRecipients {
		if err := add(r); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no encryption recipients configured (set HubRecipient and BreakGlassRecipient)", ErrInvalidConfig)
	}
	return out, nil
}

func (m *Manager) encryptFile(ctx context.Context, srcPath, dstPath string, recipients []string) (shaHex string, size int64, err error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = src.Close() }()

	tmp := dstPath + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", 0, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmp)
		}
	}()

	h := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(dst, h)}
	if err := m.encrypter.Encrypt(ctx, cw, src, recipients); err != nil {
		_ = dst.Close()
		return "", 0, err
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return "", 0, err
	}
	if err := dst.Close(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		return "", 0, err
	}
	keep = true
	return hex.EncodeToString(h.Sum(nil)), cw.n, nil
}

func (m *Manager) decryptFile(ctx context.Context, srcPath, dstPath string, identities []secrets.Secret) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	tmp := dstPath + ".tmp"
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmp)
		}
	}()
	if err := m.encrypter.Decrypt(ctx, dst, src, identities); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Sync(); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dstPath); err != nil {
		return err
	}
	keep = true
	return nil
}

func (m *Manager) removeScratch(ctx context.Context, scratchDir string) error {
	if m.deleter != nil {
		return m.deleter.Delete(ctx, scratchDir)
	}
	return removeOwnedTree(scratchDir)
}

func (m *Manager) lockTarget(targetID string) func() {
	m.targetMuMap.Lock()
	mu, ok := m.targetLocks[targetID]
	if !ok {
		mu = &sync.Mutex{}
		m.targetLocks[targetID] = mu
	}
	m.targetMuMap.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (m *Manager) incTargetFailStreak(targetID string) int {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.targetFailStreak[targetID]++
	return m.targetFailStreak[targetID]
}

func (m *Manager) resetTargetFailStreak(targetID string) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.targetFailStreak[targetID] = 0
}

func (m *Manager) raiseAlertBestEffort(ctx context.Context, a Alert) {
	if m.alerts == nil {
		return
	}
	if err := m.alerts.Raise(ctx, a); err != nil {
		m.logger.Warn("backup: failed to raise alert", "kind", a.Kind, "dedupe_key", a.DedupeKey, "err", err)
	}
}

func (m *Manager) clearAlertBestEffort(ctx context.Context, dedupeKey string) {
	if m.alerts == nil {
		return
	}
	if err := m.alerts.Clear(ctx, dedupeKey); err != nil {
		m.logger.Warn("backup: failed to clear alert", "dedupe_key", dedupeKey, "err", err)
	}
}

func (m *Manager) recordAuditTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	if m.audit == nil {
		return nil
	}
	if txSink, ok := m.audit.(TxAuditSink); ok {
		return txSink.RecordTx(ctx, w, ev)
	}
	return nil
}

func (m *Manager) recordAuditBestEffort(ctx context.Context, ev AuditEvent) {
	if m.audit == nil {
		return
	}
	if err := m.audit.Record(ctx, ev); err != nil {
		m.logger.Warn("backup: failed to record audit event", "action", ev.Action, "err", err)
	}
}
