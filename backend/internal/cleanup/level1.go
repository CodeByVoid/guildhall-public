package cleanup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Clean-up levels and triggers (Master Plan 12.4, 12.6, C21; admin.proto CleanupRun).
const (
	Level1 = 1
	Level2 = 2
	Level3 = 3

	TriggerSchedule      = "schedule"
	TriggerDiskThreshold = "disk_threshold"
	TriggerManual        = "manual"
	TriggerPostJob       = "post_job"
)

// DiskUsageFunc returns the current data-volume used percentage (0..100) for early-stop checks.
type DiskUsageFunc func(ctx context.Context) (float64, error)

// Candidate is one file or directory considered for deletion during clean-up (Dev Plan §5.2).
type Candidate struct {
	Path      string    `json:"path"`
	SizeBytes uint64    `json:"size_bytes"`
	LastUsed  time.Time `json:"last_used"`
	Reason    string    `json:"reason"`
	Priority  int       `json:"priority"` // lower value is deleted first
}

// RunResult summarizes a clean-up run (stored in table cleanup_run and returned to callers).
type RunResult struct {
	ID                     string               `json:"id"`
	Level                  int                  `json:"level"`
	Trigger                string               `json:"trigger"`
	Actor                  string               `json:"actor,omitempty"`
	StartedAt              time.Time            `json:"started_at"`
	EndedAt                time.Time            `json:"ended_at"`
	FreedBytes             uint64               `json:"freed_bytes"`
	Deleted                []Candidate          `json:"deleted"`
	Trimmed                []TrimmedItem        `json:"trimmed,omitempty"`
	OffloadedReleases      []OffloadedRelease   `json:"offloaded_releases,omitempty"`
	BlobGC                 BlobGCResult         `json:"blob_gc,omitempty"`
	RetentionSweep         RetentionSweepResult `json:"retention_sweep,omitempty"`
	Tools                  ToolCleanupSummary   `json:"tools,omitempty"`
	Refused                []string             `json:"refused,omitempty"`
	SkippedOpen            []string             `json:"skipped_open,omitempty"`
	UnsavedWorktrees       []string             `json:"unsaved_worktrees,omitempty"`
	UnsavedWorktreeDetails []UnsavedWorktree    `json:"unsaved_worktree_details,omitempty"`
	TargetUnmet            bool                 `json:"target_unmet,omitempty"`
	Errors                 []string             `json:"errors,omitempty"`
}

// ManagerOptions configures the clean-up Manager.
type ManagerOptions struct {
	Deleter            *Deleter
	Caps               limits.Caps
	Policy             *Policy // default DefaultPolicy()
	Store              *store.Store
	ActiveSet          ActiveSetProvider
	WorktreeGuard      WorktreeGuard
	BranchLockChecker  BranchLockChecker // default StoreBranchLockChecker when Store != nil
	OpenFilesChecker   OpenFilesChecker  // optional lsof +D (2 s cap) open-file guard
	ReleaseOffloader   ReleaseOffloader  // off-site verification before pruning releases/Xcode archives
	BranchState        BranchStateProvider
	Settings           SettingsPort
	Alerts             AlertRaiser
	ThreadNotifier     ThreadNotifier
	CommandRunner      CommandRunner // injectable runner for xcrun simctl / avdmanager / sdkmanager
	HomebrewHook       HomebrewCleanupHook
	Toolchains         ProjectToolchains
	BlobRoot           string        // default $GH/blobs
	DiskUsage          DiskUsageFunc // optional; used for early-stop & post-Level-3 target check
	DiskSampler        disk.Sampler  // optional; used by DiskUsageReport & CheckDiskNow
	ThresholdCallbacks ThresholdCallbacks
	AlertClearAfter    time.Duration     // default 30 min (Dev Plan §3.14)
	ExtraCacheDirs     map[string]string // optional external cache kind -> dir (e.g. "derived_data" -> ~/Library/...)
	Now                func() time.Time
	Audit              AuditSink
	Metrics            Metrics
	Logger             *slog.Logger
}

// Manager executes post-job, Level 1, Level 2, and Level 3 clean-up passes strictly through
// Deleter.Delete, enforces disk thresholds (70/80/85/90/95%), and serves P18 Storage queries.
// Only one clean-up run executes at a time (Master Plan C21).
type Manager struct {
	deleter          *Deleter
	caps             limits.Caps
	store            *store.Store
	activeSet        ActiveSetProvider
	wtGuard          WorktreeGuard
	branchLocks      BranchLockChecker
	openFiles        OpenFilesChecker
	releaseOffloader ReleaseOffloader
	branchState      BranchStateProvider
	settings         SettingsPort
	alerts           AlertRaiser
	threadNotifier   ThreadNotifier
	cmdRunner        CommandRunner
	homebrewHook     HomebrewCleanupHook
	toolchains       ProjectToolchains
	blobRoot         string
	diskUsage        DiskUsageFunc
	diskSampler      disk.Sampler
	thresholdCB      ThresholdCallbacks
	alertClearAfter  time.Duration
	extraCacheDirs   map[string]string
	now              func() time.Time
	audit            AuditSink
	metrics          Metrics
	log              *slog.Logger

	mu     sync.RWMutex
	policy Policy

	threshMu            sync.Mutex
	diskLevel           disk.Level
	lastUsedPct         float64
	lastEvaluatedAt     time.Time
	buildsHeld          bool
	worktreeTurnsHeld   bool
	intakeStopped       bool
	diskAlertSeverity   string // "" | "warning" | "critical"
	diskBelowAlertSince time.Time

	runMu sync.Mutex // serializes clean-up runs (Master Plan C21)
}

// NewManager creates a clean-up Manager using opts.Deleter and opts.Caps.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.Deleter == nil {
		return nil, errors.New("cleanup: Deleter is required")
	}
	if opts.Caps.Name() == "" {
		return nil, errors.New("cleanup: valid limits.Caps is required")
	}
	pol := DefaultPolicy()
	if opts.Policy != nil {
		if err := opts.Policy.Validate(); err != nil {
			return nil, err
		}
		pol = *opts.Policy
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	wtGuard := opts.WorktreeGuard
	if wtGuard == nil {
		wtGuard = GitWorktreeGuard{}
	}
	branchLocks := opts.BranchLockChecker
	if branchLocks == nil && opts.Store != nil {
		branchLocks = StoreBranchLockChecker{Store: opts.Store, Now: nowFn}
	}
	clearAfter := opts.AlertClearAfter
	if clearAfter <= 0 {
		clearAfter = DefaultAlertClearAfter
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	extra := make(map[string]string, len(opts.ExtraCacheDirs))
	for k, v := range opts.ExtraCacheDirs {
		if v != "" {
			extra[k] = v
		}
	}
	return &Manager{
		deleter:          opts.Deleter,
		caps:             opts.Caps,
		store:            opts.Store,
		activeSet:        opts.ActiveSet,
		wtGuard:          wtGuard,
		branchLocks:      branchLocks,
		openFiles:        opts.OpenFilesChecker,
		releaseOffloader: opts.ReleaseOffloader,
		branchState:      opts.BranchState,
		settings:         opts.Settings,
		alerts:           opts.Alerts,
		threadNotifier:   opts.ThreadNotifier,
		cmdRunner:        opts.CommandRunner,
		homebrewHook:     opts.HomebrewHook,
		toolchains:       opts.Toolchains,
		blobRoot:         opts.BlobRoot,
		diskUsage:        opts.DiskUsage,
		diskSampler:      opts.DiskSampler,
		thresholdCB:      opts.ThresholdCallbacks,
		alertClearAfter:  clearAfter,
		extraCacheDirs:   extra,
		now:              nowFn,
		audit:            opts.Audit,
		metrics:          opts.Metrics,
		log:              logger,
		policy:           pol,
	}, nil
}

// Deleter returns the underlying guarded Deleter.
func (m *Manager) Deleter() *Deleter { return m.deleter }

// Caps returns the active hub profile and disk-class limits.Caps.
func (m *Manager) Caps() limits.Caps { return m.caps }

// Policy returns a copy of the active Policy.
func (m *Manager) Policy() Policy {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.policy
}

// EffectivePolicy resolves the active Policy against limits.Caps.
func (m *Manager) EffectivePolicy() EffectivePolicy {
	m.mu.RLock()
	pol := m.policy
	m.mu.RUnlock()
	return ResolveEffective(pol, m.caps)
}

// UpdatePolicy parses, validates and applies new clean-up policy YAML in memory.
// Any archive retention key is refused with ErrArchiveRetainedForever.
func (m *Manager) UpdatePolicy(data []byte) (Policy, error) {
	pol, err := ParsePolicy(data)
	if err != nil {
		return Policy{}, err
	}
	m.mu.Lock()
	m.policy = pol
	m.mu.Unlock()
	return pol, nil
}

// RunLevel1 executes a Level 1 clean-up pass (nightly / 70% threshold).
func (m *Manager) RunLevel1(ctx context.Context, trigger string) (RunResult, error) {
	return m.runWithActor(ctx, Level1, trigger, "system")
}

// RunLevel2 executes a Level 2 clean-up pass (weekly Sunday / 80% threshold).
func (m *Manager) RunLevel2(ctx context.Context, trigger string) (RunResult, error) {
	return m.runWithActor(ctx, Level2, trigger, "system")
}

// RunLevel3 executes a Level 3 emergency clean-up pass (90% / 95% threshold or confirmed manual run).
func (m *Manager) RunLevel3(ctx context.Context, trigger string) (RunResult, error) {
	return m.runWithActor(ctx, Level3, trigger, "system")
}

// Run executes clean-up at the requested level (1, 2, or 3) with the given trigger.
func (m *Manager) Run(ctx context.Context, level int, trigger string) (RunResult, error) {
	return m.runWithActor(ctx, level, trigger, "system")
}

// RunCleanup executes an audited manual clean-up pass for level (1, 2, or 3) requested by actor
// (AdminService.RunCleanupNow; Master Plan C21, Dev Plan §5.4).
func (m *Manager) RunCleanup(ctx context.Context, level int, actor string) (RunResult, error) {
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	return m.runWithActor(ctx, level, TriggerManual, actor)
}

func targetUsedPercent(level int) float64 {
	switch level {
	case Level1:
		return Level1TargetUsedPercent
	case Level2:
		return Level2TargetUsedPercent
	case Level3:
		return Level3TargetUsedPercent
	default:
		return Level1TargetUsedPercent
	}
}

func ulidMake() string { return ulid.Make().String() }

func (m *Manager) runWithActor(ctx context.Context, level int, trigger, actor string) (RunResult, error) {
	if level < Level1 || level > Level3 {
		return RunResult{}, fmt.Errorf("cleanup: %w: %d (want 1, 2, or 3)", ErrInvalidLevel, level)
	}
	if trigger == "" {
		trigger = TriggerManual
	}
	if actor == "" {
		actor = "system"
	}

	m.runMu.Lock()
	defer m.runMu.Unlock()

	// Level 3 holds the build queue while it runs between jobs (Master Plan C21, Dev Plan §5.2).
	var holdErr error
	if level >= Level3 && m.thresholdCB.HoldQueueForLevel3 != nil {
		if err := m.thresholdCB.HoldQueueForLevel3(ctx, true); err != nil {
			holdErr = err
		} else {
			defer func() {
				if rerr := m.thresholdCB.HoldQueueForLevel3(context.WithoutCancel(ctx), false); rerr != nil {
					m.log.Error("cleanup: release queue hold after Level 3 failed", "err", rerr)
				}
			}()
		}
	}

	started := m.now()
	res := RunResult{
		ID:        "cln_" + ulidMake(),
		Level:     level,
		Trigger:   trigger,
		Actor:     actor,
		StartedAt: started,
	}
	if holdErr != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("hold queue for level 3: %v", holdErr))
	}

	eff := m.EffectivePolicy()
	root := m.deleter.HubRoot()
	targetPct := targetUsedPercent(level)

	// Level 1 & 2 spare caches of the running and next queued job; Level 3 skips active set only (§5.2).
	var jobCaches []string
	if level < Level3 {
		jobCaches = m.canonicalJobCaches()
	}

	// 1. Collect all deletion candidates, trim/compress plans, and unsaved worktrees for this level.
	plan := m.collectCandidatesForLevel(ctx, root, eff, started, level, jobCaches)
	res.UnsavedWorktrees = plan.unsavedPaths
	res.UnsavedWorktreeDetails = plan.unsavedDetails

	// Notify threads about unsaved worktrees if a ThreadNotifier is configured (Master Plan C21).
	if m.threadNotifier != nil {
		for _, uw := range plan.unsavedDetails {
			if nerr := m.threadNotifier.NotifyUnsavedWorktree(ctx, uw); nerr != nil {
				m.log.Warn("cleanup: notify unsaved worktree failed", "path", uw.Path, "err", nerr)
			}
		}
	}

	// Sort candidates by (reason priority, oldest LastUsed, path) per Dev Plan §5.2.
	candidates := plan.candidates
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority < candidates[j].Priority
		}
		if !candidates[i].LastUsed.Equal(candidates[j].LastUsed) {
			return candidates[i].LastUsed.Before(candidates[j].LastUsed)
		}
		return candidates[i].Path < candidates[j].Path
	})

	reachedTarget := func() bool {
		if trigger != TriggerDiskThreshold || m.diskUsage == nil {
			return false
		}
		pct, err := m.diskUsage(ctx)
		return err == nil && pct < targetPct
	}

	// 2. Delete candidates strictly through Deleter.Delete, stopping early on disk-threshold runs once below target.
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			res.Errors = append(res.Errors, err.Error())
			break
		}
		if reachedTarget() {
			break
		}
		// Check open file handles (lsof +D, max 2 s) for directory candidates (Dev Plan §5.2).
		if m.openFiles != nil {
			if info, serr := os.Lstat(c.Path); serr == nil && info.IsDir() {
				open, oerr := m.openFiles.HasOpenFiles(ctx, c.Path)
				if oerr != nil {
					m.log.Warn("cleanup: open-file check failed closed, skipping candidate", "path", c.Path, "err", oerr)
					res.SkippedOpen = append(res.SkippedOpen, c.Path)
					continue
				}
				if open {
					res.SkippedOpen = append(res.SkippedOpen, c.Path)
					continue
				}
			}
		}
		if err := m.deleter.Delete(ctx, c.Path); err != nil {
			if errors.Is(err, ErrDenied) {
				res.Refused = append(res.Refused, c.Path)
				continue
			}
			res.Errors = append(res.Errors, fmt.Sprintf("%s: %v", c.Path, err))
			continue
		}
		res.Deleted = append(res.Deleted, c)
		res.FreedBytes += c.SizeBytes
	}

	// 3. Trim build logs aged between full and trimmed retention (2,000 + 2,000 lines).
	for _, tc := range plan.logTrims {
		if ctx.Err() != nil || reachedTarget() {
			break
		}
		item, changed, err := m.trimBuildLogFile(ctx, tc.Path, BuildLogTrimLines)
		if err != nil {
			if errors.Is(err, ErrDenied) {
				res.Refused = append(res.Refused, tc.Path)
				continue
			}
			res.Errors = append(res.Errors, fmt.Sprintf("trim %s: %v", tc.Path, err))
			continue
		}
		if changed {
			res.Trimmed = append(res.Trimmed, item)
			res.FreedBytes += item.FreedBytes
		}
	}

	// 4. Compress rotated plain service logs past plain retention into .gz.
	for _, sc := range plan.logCompresses {
		if ctx.Err() != nil || reachedTarget() {
			break
		}
		item, err := m.compressRotatedLog(ctx, sc.Path)
		if err != nil {
			if errors.Is(err, ErrDenied) {
				res.Refused = append(res.Refused, sc.Path)
				continue
			}
			res.Errors = append(res.Errors, fmt.Sprintf("compress %s: %v", sc.Path, err))
			continue
		}
		res.Trimmed = append(res.Trimmed, item)
		res.Deleted = append(res.Deleted, Candidate{
			Path:      sc.Path,
			SizeBytes: item.FreedBytes,
			LastUsed:  sc.LastUsed,
			Reason:    sc.Reason,
			Priority:  sc.Priority,
		})
		res.FreedBytes += item.FreedBytes
	}

	// 5. Off-site release archive offload verification before local pruning (disk-small 30d / normal 90d,
	// plus Level 2+ uploaded Xcode archives > 30d). NEVER deletes locally unless verified off-site!
	if m.releaseOffloader != nil && ctx.Err() == nil && !reachedTarget() {
		releases := m.collectReleaseOffloadCandidates(root, eff, started, level)
		for _, art := range releases {
			if ctx.Err() != nil || reachedTarget() {
				break
			}
			sha, serr := computeArtifactSHA256(art.Path)
			if serr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("hash release %s: %v", art.Path, serr))
				continue
			}
			art.SHA256 = sha
			verified, targetRef, oerr := m.releaseOffloader.VerifyOrOffload(ctx, art)
			if oerr != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("offload release %s: %v", art.Path, oerr))
				continue
			}
			if !verified {
				continue
			}
			if derr := m.deleter.Delete(ctx, art.Path); derr != nil {
				if errors.Is(derr, ErrDenied) {
					res.Refused = append(res.Refused, art.Path)
					continue
				}
				res.Errors = append(res.Errors, fmt.Sprintf("prune offloaded release %s: %v", art.Path, derr))
				continue
			}
			res.Deleted = append(res.Deleted, Candidate{
				Path:      art.Path,
				SizeBytes: art.SizeBytes,
				LastUsed:  art.ModTime,
				Reason:    "release_offloaded_verified",
				Priority:  34,
			})
			res.OffloadedReleases = append(res.OffloadedReleases, OffloadedRelease{
				Path:      art.Path,
				ProjectID: art.ProjectID,
				TargetRef: targetRef,
				SHA256:    sha,
				SizeBytes: art.SizeBytes,
			})
			res.FreedBytes += art.SizeBytes
		}
	}

	// 6. Blob garbage collection (unreferenced non-snapshot blobs past grace + retention).
	if ctx.Err() == nil && !reachedTarget() {
		bgc := m.runBlobGC(ctx, root, eff, started, level)
		res.BlobGC = bgc
		res.FreedBytes += bgc.FreedBytes
		res.Errors = append(res.Errors, bgc.Errors...)
		for _, sha := range bgc.DeletedBlobs {
			res.Deleted = append(res.Deleted, Candidate{
				Path:     filepath.Join("blobs", sha[0:2], sha[2:4], sha),
				LastUsed: started,
				Reason:   "blob_gc_unreferenced",
				Priority: 55,
			})
		}
	}

	// 7. Database retention sweeps (v6: client_error & prompt text redaction).
	if ctx.Err() == nil && m.store != nil {
		sweep, serr := m.RunRetentionSweep(ctx)
		if serr != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("retention sweep: %v", serr))
		} else {
			res.RetentionSweep = sweep
		}
	}

	// 8. External tool cleaners (simulators, Android AVDs, non-blocking Homebrew LaunchAgent hook).
	if ctx.Err() == nil && !reachedTarget() {
		toolSum, toolErrs := m.runToolCleaners(ctx, level, eff, started)
		res.Tools = toolSum
		res.Errors = append(res.Errors, toolErrs...)
	}

	// 9. Post-Level-3 target check (Master Plan C21 Failure modes: target not reached after level 3 -> critical alert).
	if level >= Level3 && trigger == TriggerDiskThreshold && m.diskUsage != nil {
		if pct, err := m.diskUsage(ctx); err == nil && pct >= Level3TargetUsedPercent {
			res.TargetUnmet = true
		}
	}

	res.EndedAt = m.now()
	if m.metrics != nil && res.FreedBytes > 0 {
		m.metrics.AddFreedBytes(level, res.FreedBytes)
	}

	// 10. Persist cleanup_run row in SQLite.
	recordErr := m.recordRun(ctx, res)
	if recordErr != nil {
		res.Errors = append(res.Errors, fmt.Sprintf("record cleanup_run: %v", recordErr))
	}

	// 11. Emit v6 cleanup_failed alert on errors or unmet Level 3 target; clear on clean success (Dev Plan §3.14, C21).
	m.emitRunAlerts(ctx, res)

	// 12. Audit cleanup.run (Master Plan C21).
	if m.audit != nil {
		if err := m.audit.Record(ctx, AuditEvent{
			Action: AuditActionRun,
			Actor:  actor,
			Target: res.ID,
			Detail: map[string]any{
				"level":              res.Level,
				"trigger":            res.Trigger,
				"freed_bytes":        res.FreedBytes,
				"items":              len(res.Deleted),
				"trimmed":            len(res.Trimmed),
				"offloaded_releases": len(res.OffloadedReleases),
				"blobs_gc_deleted":   len(res.BlobGC.DeletedBlobs),
				"refused":            len(res.Refused),
				"unsaved_worktrees":  len(res.UnsavedWorktrees),
				"target_unmet":       res.TargetUnmet,
				"errors":             len(res.Errors),
			},
		}); err != nil {
			m.log.Error("cleanup: audit cleanup.run failed", "id", res.ID, "err", err)
		}
	}

	if recordErr != nil {
		return res, recordErr
	}
	return res, nil
}

func (m *Manager) emitRunAlerts(ctx context.Context, res RunResult) {
	if m.alerts == nil {
		return
	}
	if res.TargetUnmet {
		if err := m.alerts.Raise(ctx, Alert{
			Kind:       AlertKindCleanupFailed,
			Severity:   SeverityCritical,
			Source:     "cleanup",
			SubjectRef: res.ID,
			DedupeKey:  DedupeKeyCleanupLevel3Fail,
			Detail: map[string]any{
				"run_id":       res.ID,
				"level":        res.Level,
				"trigger":      res.Trigger,
				"target_unmet": true,
				"freed_bytes":  res.FreedBytes,
				"error_count":  len(res.Errors),
				"errors":       res.Errors,
			},
		}); err != nil {
			m.log.Error("cleanup: raise critical level3 cleanup_failed alert failed", "err", err)
		}
	} else if res.Level >= Level3 {
		if err := m.alerts.Clear(ctx, DedupeKeyCleanupLevel3Fail); err != nil {
			m.log.Error("cleanup: clear level3 cleanup_failed alert failed", "err", err)
		}
	}

	if len(res.Errors) > 0 {
		sev := SeverityWarning
		if res.Level >= Level3 {
			sev = SeverityCritical
		}
		if err := m.alerts.Raise(ctx, Alert{
			Kind:       AlertKindCleanupFailed,
			Severity:   sev,
			Source:     "cleanup",
			SubjectRef: res.ID,
			DedupeKey:  DedupeKeyCleanupFailed,
			Detail: map[string]any{
				"run_id":      res.ID,
				"level":       res.Level,
				"trigger":     res.Trigger,
				"freed_bytes": res.FreedBytes,
				"error_count": len(res.Errors),
				"errors":      res.Errors,
			},
		}); err != nil {
			m.log.Error("cleanup: raise cleanup_failed alert failed", "err", err)
		}
	} else {
		if err := m.alerts.Clear(ctx, DedupeKeyCleanupFailed); err != nil {
			m.log.Error("cleanup: clear cleanup_failed alert failed", "err", err)
		}
	}
}

type levelPlan struct {
	candidates     []Candidate
	logTrims       []Candidate
	logCompresses  []Candidate
	unsavedPaths   []string
	unsavedDetails []UnsavedWorktree
}

func (m *Manager) collectCandidatesForLevel(
	ctx context.Context,
	root string,
	eff EffectivePolicy,
	now time.Time,
	level int,
	jobCaches []string,
) levelPlan {
	var plan levelPlan

	// Priority 10: temporary files and expired restore-test / drill scratch directories.
	scratchCutoff := now.Add(-eff.TempScratchMaxAge)
	if level >= Level3 {
		scratchCutoff = now.Add(-time.Hour)
	}
	plan.candidates = append(plan.candidates, m.scanTempDir(filepath.Join(root, "tmp"), scratchCutoff, 10)...)
	plan.candidates = append(plan.candidates, m.scanDrillScratch(filepath.Join(root, "backups", "drills"), scratchCutoff, 10)...)
	plan.candidates = append(plan.candidates, m.scanDirectChildren(filepath.Join(root, "backups", "restore-test"), scratchCutoff, "restore_test_scratch", 10, nil)...)

	// Priority 20: abandoned build job workspaces (active workspaces are rejected by Deleter activeSet).
	plan.candidates = append(plan.candidates, m.scanDirectChildren(filepath.Join(root, "work", "jobs"), time.Time{}, "job_workspace", 20, jobCaches)...)
	plan.candidates = append(plan.candidates, m.scanDirectChildren(filepath.Join(root, "jobs"), time.Time{}, "job_workspace", 20, jobCaches)...)

	// Priority 25–30: build logs (full -> trimmed 2,000+2,000 -> deleted; Level 3 > 7d) & test results.
	blPlan := m.planBuildLogs(filepath.Join(root, "logs", "builds"), eff, now, level, jobCaches)
	plan.candidates = append(plan.candidates, blPlan.deleteCandidates...)
	plan.logTrims = append(plan.logTrims, blPlan.trimTargets...)

	testCutoff := now.AddDate(0, 0, -eff.TestResultsDays)
	if level >= Level3 {
		testCutoff = now.AddDate(0, 0, -7)
	}
	plan.candidates = append(plan.candidates, m.scanDirectChildren(filepath.Join(root, "test-results"), testCutoff, "test_results_expired", 30, jobCaches)...)

	// Priority 32: non-release build artifacts (latest 3 within 7d/3d; Level 3 latest 1 per project).
	plan.candidates = append(plan.candidates, m.scanNonReleaseArtifacts([]string{
		filepath.Join(root, "artifacts", "builds"),
		filepath.Join(root, "artifacts", "non-release"),
	}, eff, now, level, 32, jobCaches)...)

	// Priority 33: preview artifacts (branch open + 7d / 2d disk-small).
	plan.candidates = append(plan.candidates, m.scanPreviewArtifacts(ctx, []string{
		filepath.Join(root, "previews"),
		filepath.Join(root, "artifacts", "previews"),
	}, eff, now, level, 33)...)

	// Priority 35: rotated service logs (compress plain past plain retention; delete past compressed retention).
	slPlan := m.planServiceLogs(filepath.Join(root, "logs"), eff, now, level, 35)
	plan.candidates = append(plan.candidates, slPlan.deleteCandidates...)
	plan.logCompresses = append(plan.logCompresses, slPlan.compressTargets...)

	// Priority 40: rebuildable build caches (DerivedData, Gradle, SwiftPM, npm, pnpm, NuGet, Go, Cargo, Android).
	plan.candidates = append(plan.candidates, m.scanAllCaches(root, eff, now, level, 40, jobCaches)...)

	// Priority 50: expired executor sessions (Claude Code, Codex, Hermes sessions; never memories/skills).
	plan.candidates = append(plan.candidates, m.scanExecutorSessions(ctx, root, eff, now, level, 50, jobCaches)...)

	// Priority 60: clean, pushed, unlocked worktrees & private scratch folders (never dirty/unpushed/locked).
	wtCands, wtUnsaved, wtDetails := m.scanWorktreesAndScratch(ctx, root, eff, now, level, 60)
	plan.candidates = append(plan.candidates, wtCands...)
	plan.unsavedPaths = append(plan.unsavedPaths, wtUnsaved...)
	plan.unsavedDetails = append(plan.unsavedDetails, wtDetails...)

	return plan
}

func (m *Manager) canonicalJobCaches() []string {
	if m.activeSet == nil {
		return nil
	}
	raw := m.activeSet.JobCachePaths()
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if cp, err := canonicalPath(p); err == nil {
			out = append(out, cp)
		}
	}
	return out
}

func isProtectedByJobCache(path string, jobCaches []string) bool {
	if len(jobCaches) == 0 {
		return false
	}
	cp, err := canonicalPath(path)
	if err != nil {
		return false
	}
	for _, jc := range jobCaches {
		if isSameOrUnder(cp, jc) || isUnder(jc, cp) {
			return true
		}
	}
	return false
}

func (m *Manager) scanTempDir(tmpDir string, cutoff time.Time, priority int) []Candidate {
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return nil
	}
	var out []Candidate
	for _, e := range entries {
		p := filepath.Join(tmpDir, e.Name())
		if e.Name() == "restore-tests" && e.IsDir() {
			// Dev Plan §5.3: delete restore-test scratch folders only after 24 h.
			out = append(out, m.scanDirectChildren(p, cutoff, "restore_test_scratch", priority, nil)...)
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		out = append(out, Candidate{
			Path:      p,
			SizeBytes: pathSize(p),
			LastUsed:  info.ModTime(),
			Reason:    "tmp_expired",
			Priority:  priority,
		})
	}
	return out
}

func (m *Manager) scanDrillScratch(drillsDir string, cutoff time.Time, priority int) []Candidate {
	entries, err := os.ReadDir(drillsDir)
	if err != nil {
		return nil
	}
	var out []Candidate
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "scratch-") {
			continue
		}
		p := filepath.Join(drillsDir, e.Name())
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		out = append(out, Candidate{
			Path:      p,
			SizeBytes: pathSize(p),
			LastUsed:  info.ModTime(),
			Reason:    "drill_scratch_expired",
			Priority:  priority,
		})
	}
	return out
}

func (m *Manager) scanDirectChildren(dir string, cutoff time.Time, reason string, priority int, jobCaches []string) []Candidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Candidate
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if isProtectedByJobCache(p, jobCaches) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if !cutoff.IsZero() && info.ModTime().After(cutoff) {
			continue
		}
		out = append(out, Candidate{
			Path:      p,
			SizeBytes: pathSize(p),
			LastUsed:  info.ModTime(),
			Reason:    reason,
			Priority:  priority,
		})
	}
	return out
}

func (m *Manager) scanCacheDir(dir, kind string, idleCutoff time.Time, capBytes uint64, priority int, jobCaches []string) []Candidate {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	return m.scanCacheEntries(dir, entries, kind, idleCutoff, capBytes, priority, jobCaches)
}

func (m *Manager) scanCacheEntries(dir string, entries []os.DirEntry, kind string, idleCutoff time.Time, capBytes uint64, priority int, jobCaches []string) []Candidate {
	type cacheItem struct {
		path    string
		size    uint64
		modTime time.Time
		expired bool
	}
	var (
		items     []cacheItem
		totalSize uint64
	)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if isProtectedByJobCache(p, jobCaches) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		sz := pathSize(p)
		totalSize += sz
		items = append(items, cacheItem{
			path:    p,
			size:    sz,
			modTime: info.ModTime(),
			expired: !idleCutoff.IsZero() && !info.ModTime().After(idleCutoff),
		})
	}

	// Oldest first so over-cap pruning removes least-recently-used entries (Master Plan 12.5).
	sort.Slice(items, func(i, j int) bool {
		if !items[i].modTime.Equal(items[j].modTime) {
			return items[i].modTime.Before(items[j].modTime)
		}
		return items[i].path < items[j].path
	})

	var (
		out       []Candidate
		remaining = totalSize
	)
	for _, it := range items {
		if it.expired {
			out = append(out, Candidate{
				Path:      it.path,
				SizeBytes: it.size,
				LastUsed:  it.modTime,
				Reason:    "cache_unused:" + kind,
				Priority:  priority,
			})
			remaining -= it.size
		}
	}
	if capBytes > 0 && remaining > capBytes {
		for _, it := range items {
			if it.expired {
				continue
			}
			if remaining <= capBytes {
				break
			}
			out = append(out, Candidate{
				Path:      it.path,
				SizeBytes: it.size,
				LastUsed:  it.modTime,
				Reason:    "cache_over_cap:" + kind,
				Priority:  priority + 1,
			})
			remaining -= it.size
		}
	}
	return out
}

func (m *Manager) recordRun(ctx context.Context, res RunResult) error {
	if m.store == nil {
		return nil
	}
	itemsJSON, err := json.Marshal(res.Deleted)
	if err != nil {
		return fmt.Errorf("cleanup: marshal items: %w", err)
	}
	errsJSON, err := json.Marshal(res.Errors)
	if err != nil {
		return fmt.Errorf("cleanup: marshal errors: %w", err)
	}
	return m.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO cleanup_run (id, level, trigger, started_at, ended_at, freed_bytes, items, errors)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			res.ID, res.Level, res.Trigger,
			res.StartedAt.UnixMilli(), res.EndedAt.UnixMilli(),
			int64(res.FreedBytes), string(itemsJSON), string(errsJSON))
		if err != nil {
			return fmt.Errorf("cleanup: insert cleanup_run: %w", err)
		}
		return nil
	})
}

func pathSize(root string) uint64 {
	var total uint64
	_ = filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil && !info.IsDir() {
			total += uint64(max(info.Size(), 0))
		}
		return nil
	})
	return total
}

// GitWorktreeGuard implements Dev Plan §5.2's worktree safety rule: a worktree is clean only when
// git status --porcelain is empty, git stash list is empty, and HEAD is reachable from a remote
// ref or refs/guildhall/backup/*. Any failure or non-git directory fails closed (protected).
type GitWorktreeGuard struct{}

func (GitWorktreeGuard) IsCleanAndPushed(ctx context.Context, dir string) (bool, string, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return false, "not a git worktree (failing closed)", nil
	}
	out, err := runGit(ctx, dir, "status", "--porcelain")
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(out) != "" {
		return false, "worktree has uncommitted changes", nil
	}
	out, err = runGit(ctx, dir, "stash", "list")
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(out) != "" {
		return false, "worktree has stashed changes", nil
	}
	remoteOut, err := runGit(ctx, dir, "branch", "-r", "--contains", "HEAD")
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(remoteOut) != "" {
		return true, "", nil
	}
	// Also accept commits backed up under refs/guildhall/backup/* (Dev Plan §5.2).
	backupOut, err := runGit(ctx, dir, "for-each-ref", "--contains", "HEAD", "refs/guildhall/backup/")
	if err == nil && strings.TrimSpace(backupOut) != "" {
		return true, "", nil
	}
	return false, "worktree has local commits not pushed to any remote ref", nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
