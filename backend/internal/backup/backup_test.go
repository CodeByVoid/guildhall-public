package backup_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// --- Shared test harness ---

type memKeychain struct {
	key []byte
}

func (m memKeychain) LoadMasterKey(context.Context) ([]byte, error) {
	cp := make([]byte, len(m.key))
	copy(cp, m.key)
	return cp, nil
}

type recordingAlertSink struct {
	mu      sync.Mutex
	raised  []backup.Alert
	cleared []string
}

func (r *recordingAlertSink) Raise(_ context.Context, a backup.Alert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.raised = append(r.raised, a)
	return nil
}

func (r *recordingAlertSink) Clear(_ context.Context, dedupeKey string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleared = append(r.cleared, dedupeKey)
	return nil
}

func (r *recordingAlertSink) RaisedByKind(kind string) []backup.Alert {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []backup.Alert
	for _, a := range r.raised {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

func (r *recordingAlertSink) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.raised = nil
	r.cleared = nil
}

type testS3Bucket struct {
	mu          sync.RWMutex
	bucket      string
	region      string
	accessKey   string
	secretKey   string
	unreachable bool
	objects     map[string][]byte
}

func newTestS3Bucket(bucket, region, accessKey, secretKey string) *testS3Bucket {
	return &testS3Bucket{
		bucket:    bucket,
		region:    region,
		accessKey: accessKey,
		secretKey: secretKey,
		objects:   make(map[string][]byte),
	}
}

func (s *testS3Bucket) SetUnreachable(v bool) {
	s.mu.Lock()
	s.unreachable = v
	s.mu.Unlock()
}

func (s *testS3Bucket) Keys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.objects))
	for k := range s.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *testS3Bucket) TamperFirstBundle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.objects {
		if strings.HasSuffix(k, "/bundle.tar.gz.age") && len(v) > 32 {
			cp := append([]byte(nil), v...)
			cp[len(cp)-10] ^= 0xFF
			s.objects[k] = cp
			return true
		}
	}
	return false
}

func (s *testS3Bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	down := s.unreachable
	bucket := s.bucket
	ak := s.accessKey
	sk := s.secretKey
	region := s.region
	s.mu.RUnlock()

	if down {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	body, _ := io.ReadAll(r.Body)
	if err := targets.VerifySigV4Signature(r, ak, sk, region, body); err != nil {
		http.Error(w, "Forbidden: "+err.Error(), http.StatusForbidden)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	reqBucket, key, _ := strings.Cut(path, "/")
	if reqBucket != bucket {
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}
	switch {
	case r.Method == http.MethodHead && key == "":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Has("versioning"):
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`)
	case r.Method == http.MethodGet && key == "" && r.URL.Query().Get("list-type") == "2":
		prefix := r.URL.Query().Get("prefix")
		s.mu.RLock()
		type item struct {
			Key          string `xml:"Key"`
			Size         int64  `xml:"Size"`
			LastModified string `xml:"LastModified"`
		}
		type respXML struct {
			XMLName     xml.Name `xml:"ListBucketResult"`
			IsTruncated bool     `xml:"IsTruncated"`
			Contents    []item   `xml:"Contents"`
		}
		out := respXML{}
		for k, v := range s.objects {
			if strings.HasPrefix(k, prefix) {
				out.Contents = append(out.Contents, item{
					Key:          k,
					Size:         int64(len(v)),
					LastModified: time.Now().UTC().Format(time.RFC3339),
				})
			}
		}
		s.mu.RUnlock()
		sort.Slice(out.Contents, func(i, j int) bool { return out.Contents[i].Key < out.Contents[j].Key })
		w.Header().Set("Content-Type", "application/xml")
		_ = xml.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPut && key != "":
		s.mu.Lock()
		cp := make([]byte, len(body))
		copy(cp, body)
		s.objects[key] = cp
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && key != "":
		s.mu.RLock()
		data, ok := s.objects[key]
		s.mu.RUnlock()
		if !ok {
			http.Error(w, "NoSuchKey", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	case r.Method == http.MethodDelete && key != "":
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed)
	}
}

type testEnv struct {
	hubRoot    string
	store      *store.Store
	auditLog   *audit.Log
	secrets    *secrets.Store
	deleter    *cleanup.Deleter
	alerts     *recordingAlertSink
	metricsReg *metrics.Registry
	mgr        *backup.Manager
	hubKey     backup.AgeKeyPair
	breakGlass backup.AgeKeyPair
	logBuf     *bytes.Buffer
	clock      *scheduler.FakeClock
}

type envOpts struct {
	caps          limits.Caps
	overrides     backup.RetentionOverrides
	snapshotFn    backup.SnapshotFunc
	readFreeSpace targets.FreeSpaceReader
}

func newTestEnv(t *testing.T, opts envOpts) *testEnv {
	t.Helper()
	ctx := context.Background()
	hubRoot := t.TempDir()
	dbPath := filepath.Join(hubRoot, "db", "guild.db")
	auditDir := filepath.Join(hubRoot, "audit")
	hermesDir := filepath.Join(hubRoot, "hermes")
	secretsDir := filepath.Join(hubRoot, "secrets")

	clk := scheduler.NewFakeClock(time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC))

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: dbPath,
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alog, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	masterKey := bytes.Repeat([]byte{0x42}, secrets.MasterKeySize)
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      secretsDir,
		Keychain: memKeychain{key: masterKey},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	hubKey, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatal(err)
	}
	breakGlass, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatal(err)
	}

	// Seed realistic hub rows & Hermes files & audit records.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		now := clk.Now().UnixMilli()
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Example Studio', 'company', ?)`, now); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO member (id, feishu_open_id, name, status) VALUES ('mem_1', 'ou_1', 'Taylor', 'active')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'GuildHall', 'build', ?)`, now); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_1', 'prj_1', 'shared', 'mem_1', 'Backups', 'open', ?, ?)`, now, now); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at) VALUES ('msg_1', 'thr_1', 1, 'mem_1', 'cm_1', 'text', 'sent', 'hello backup', ?)`, now); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	if _, err := alog.Record(ctx, "mem_1", "hub.seeded", "hub", map[string]any{"ok": true}); err != nil {
		t.Fatalf("seed audit: %v", err)
	}
	if err := alog.Sync(); err != nil {
		t.Fatalf("audit sync: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(hermesDir, "memories"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(hermesDir, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hermesDir, "memories", "team.md"), []byte("# Team memory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hermesDir, "skills", "release.md"), []byte("# Release skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	alerts := &recordingAlertSink{}

	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_test", Profile: "lean", Version: "test"})
	bMetrics, err := backup.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}

	caps := opts.caps
	if caps.Name() == "" {
		caps = limits.For(limits.Lean, limits.DiskNormal)
	}

	// Wire real cleanup.Deleter with a late-bound BackupGuard pointing to mgr!
	var guardRef *backup.Manager
	deleter, err := cleanup.NewDeleter(cleanup.DeleterOptions{
		HubRoot: hubRoot,
		BackupGuard: backupGuardFunc(func(ctx context.Context, path string) (bool, string) {
			if guardRef == nil {
				return true, "uninitialized"
			}
			return guardRef.IsProtectedBackup(ctx, path)
		}),
		Logger: logger,
	})
	if err != nil {
		t.Fatalf("cleanup.NewDeleter: %v", err)
	}

	mgr, err := backup.NewManager(backup.Config{
		HubID:               "hub_test",
		HubRoot:             hubRoot,
		Caps:                caps,
		RetentionOverrides:  opts.overrides,
		Store:               st,
		Secrets:             secStore,
		HubRecipient:        hubKey.Recipient,
		HubIdentity:         hubKey.Identity,
		BreakGlassRecipient: breakGlass.Recipient,
		Deleter:             deleter,
		Alerts:              alerts,
		Audit:               backup.NewAuditSink(alog),
		Metrics:             bMetrics,
		TestBackupBytes:     4096,
		ProbeBytes:          2048,
		SnapshotFunc:        opts.snapshotFn,
		ReadFreeSpace:       opts.readFreeSpace,
		Now:                 clk.Now,
		Logger:              logger,
	})
	if err != nil {
		t.Fatalf("backup.NewManager: %v", err)
	}
	guardRef = mgr

	return &testEnv{
		hubRoot:    hubRoot,
		store:      st,
		auditLog:   alog,
		secrets:    secStore,
		deleter:    deleter,
		alerts:     alerts,
		metricsReg: reg,
		mgr:        mgr,
		hubKey:     hubKey,
		breakGlass: breakGlass,
		logBuf:     &logBuf,
		clock:      clk,
	}
}

type backupGuardFunc func(ctx context.Context, path string) (bool, string)

func (f backupGuardFunc) IsProtectedBackup(ctx context.Context, path string) (bool, string) {
	return f(ctx, path)
}

func countDirEntries(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() {
			n++
		}
	}
	return n
}

// --- Retention Tests (disk-normal 24/7/4 and disk-small 12/3/2) ---

func TestSnapshotAndRetentionDiskNormal(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, envOpts{
		caps: limits.For(limits.Standard, limits.DiskNormal),
		// Attempt to raise hourly retention above cap (must clamp to 24 and log cap_exceeds_profile).
		overrides: backup.RetentionOverrides{HourlyLocal: 99},
	})

	ret := env.mgr.Retention()
	if ret.HourlyLocal != 24 || ret.DailyLocal != 7 || ret.WeeklyLocal != 4 || ret.OffsiteRequired {
		t.Fatalf("unexpected disk-normal retention: %+v", ret)
	}
	if !strings.Contains(env.logBuf.String(), "cap_exceeds_profile") {
		t.Errorf("expected cap_exceeds_profile warning when override exceeds cap, logs=%s", env.logBuf.String())
	}

	// Hourly: run 26 snapshots -> strictly 24 retained.
	for i := 0; i < 26; i++ {
		env.clock.Advance(time.Hour)
		if _, err := env.mgr.RunHourly(ctx); err != nil {
			t.Fatalf("RunHourly #%d: %v", i, err)
		}
	}
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "hourly")); got != 24 {
		t.Fatalf("disk-normal hourly retained = %d, want 24", got)
	}

	// Daily: run 9 snapshots -> strictly 7 retained locally, Hermes snapshots capped at 7.
	for i := 0; i < 9; i++ {
		env.clock.Advance(24 * time.Hour)
		if _, err := env.mgr.RunNightly(ctx); err != nil {
			t.Fatalf("RunNightly #%d: %v", i, err)
		}
	}
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "daily")); got != 7 {
		t.Fatalf("disk-normal daily retained = %d, want 7", got)
	}
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "hermes")); got != 7 {
		t.Fatalf("hermes snapshots retained = %d, want 7", got)
	}

	// Weekly: run 6 snapshots -> strictly 4 retained locally.
	for i := 0; i < 6; i++ {
		env.clock.Advance(7 * 24 * time.Hour)
		if _, err := env.mgr.RunWeekly(ctx); err != nil {
			t.Fatalf("RunWeekly #%d: %v", i, err)
		}
	}
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "weekly")); got != 4 {
		t.Fatalf("disk-normal weekly retained = %d, want 4", got)
	}
}

func TestSnapshotAndRetentionDiskSmall(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, envOpts{
		caps: limits.For(limits.Lean, limits.DiskSmall),
	})

	ret := env.mgr.Retention()
	if ret.HourlyLocal != 12 || ret.DailyLocal != 3 || ret.WeeklyLocal != 2 || !ret.OffsiteRequired || ret.StepPages != 256 {
		t.Fatalf("unexpected disk-small retention: %+v", ret)
	}

	// Configure required enabled external_disk target on disk-small.
	extDir := t.TempDir()
	const uuid = "AAAA-BBBB-CCCC-DDDD"
	if err := os.WriteFile(filepath.Join(extDir, ".guildhall-volume-uuid"), []byte(uuid), 0o600); err != nil {
		t.Fatal(err)
	}
	tgt, err := env.mgr.SaveTarget(ctx, backup.SaveTargetRequest{
		Name:         "small-offsite",
		Kind:         targets.KindExternalDisk,
		ExternalDisk: &targets.ExternalDiskConfig{MountPath: extDir, VolumeUUID: uuid},
		Enabled:      true,
		Actor:        "mem_1",
	})
	if err != nil {
		t.Fatalf("SaveTarget: %v", err)
	}

	// Refuses deleting or disabling the last enabled target on disk-small!
	if err := env.mgr.DeleteTarget(ctx, tgt.ID, "mem_1"); !errors.Is(err, backup.ErrLastOffsiteTarget) {
		t.Fatalf("expected ErrLastOffsiteTarget on delete, got %v", err)
	}
	if _, err := env.mgr.SaveTarget(ctx, backup.SaveTargetRequest{
		ID:              tgt.ID,
		Name:            tgt.Name,
		Kind:            tgt.Kind,
		ExternalDisk:    &targets.ExternalDiskConfig{MountPath: extDir, VolumeUUID: uuid},
		Enabled:         false,
		ExpectedVersion: tgt.Version,
		Actor:           "mem_1",
	}); !errors.Is(err, backup.ErrLastOffsiteTarget) {
		t.Fatalf("expected ErrLastOffsiteTarget on disable, got %v", err)
	}

	// Hourly: 15 -> 12 retained locally.
	for i := 0; i < 15; i++ {
		env.clock.Advance(time.Hour)
		if _, err := env.mgr.RunHourly(ctx); err != nil {
			t.Fatalf("RunHourly #%d: %v", i, err)
		}
	}
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "hourly")); got != 12 {
		t.Fatalf("disk-small hourly retained = %d, want 12", got)
	}

	// Daily: 5 -> 3 retained locally (off-site copy succeeds so pruning is safe).
	for i := 0; i < 5; i++ {
		env.clock.Advance(24 * time.Hour)
		if _, err := env.mgr.RunNightly(ctx); err != nil {
			t.Fatalf("RunNightly #%d: %v", i, err)
		}
	}
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "daily")); got != 3 {
		t.Fatalf("disk-small daily retained = %d, want 3", got)
	}

	// Weekly: 4 -> 2 retained locally.
	for i := 0; i < 4; i++ {
		env.clock.Advance(7 * 24 * time.Hour)
		if _, err := env.mgr.RunWeekly(ctx); err != nil {
			t.Fatalf("RunWeekly #%d: %v", i, err)
		}
	}
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "weekly")); got != 2 {
		t.Fatalf("disk-small weekly retained = %d, want 2", got)
	}
}

// --- WP-124 Acceptance 1: Restore drill, integrity_check, scratch cleanup, tamper -> restore_drill_failed ---

func TestAcceptance1_RestoreDrillAndTamperAlert(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, envOpts{
		caps: limits.For(limits.Lean, limits.DiskNormal),
	})

	// Add one enabled external_disk target so the drill proves the full off-site decrypt & restore path.
	extDir := t.TempDir()
	const uuid = "DRILL-UUID-0001"
	if err := os.WriteFile(filepath.Join(extDir, ".guildhall-volume-uuid"), []byte(uuid), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := env.mgr.SaveTarget(ctx, backup.SaveTargetRequest{
		Name:         "drill-disk",
		Kind:         targets.KindExternalDisk,
		ExternalDisk: &targets.ExternalDiskConfig{MountPath: extDir, VolumeUUID: uuid},
		Enabled:      true,
		Actor:        "mem_1",
	})
	if err != nil {
		t.Fatalf("SaveTarget: %v", err)
	}
	if err := env.auditLog.Sync(); err != nil {
		t.Fatal(err)
	}

	runRes, err := env.mgr.RunNightly(ctx)
	if err != nil {
		t.Fatalf("RunNightly: %v", err)
	}
	if len(runRes.Copies) != 1 || runRes.Copies[0].State != "verified" {
		t.Fatalf("expected verified off-site copy, got %+v", runRes.Copies)
	}

	// Run monthly restore drill: must complete well within 2 h RTO, verify checksums + PRAGMA integrity_check + audit chain + Hermes, and delete scratch!
	start := time.Now()
	rep, err := env.mgr.RunRestoreDrill(ctx, "system")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunRestoreDrill: %v", err)
	}
	if rep.Result != "ok" {
		t.Fatalf("expected drill result ok, got %q (err=%s, checks=%+v)", rep.Result, rep.Error, rep.Checks)
	}
	if elapsed >= 2*time.Hour {
		t.Fatalf("restore drill exceeded 2h RTO: %v", elapsed)
	}
	if !rep.ScratchCleaned {
		t.Fatalf("expected scratch directory to be cleaned up")
	}
	if rep.AuditChecked == 0 || rep.HermesFileCount != 2 {
		t.Fatalf("expected audit_checked > 0 and hermes_file_count == 2, got %d / %d", rep.AuditChecked, rep.HermesFileCount)
	}
	// Verify no scratch-* directories remain under $GH/backups/drills/.
	drillsDir := filepath.Join(env.mgr.BackupsDir(), "drills")
	entries, err := os.ReadDir(drillsDir)
	if err != nil {
		t.Fatalf("ReadDir drills: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "scratch-") {
			t.Fatalf("scratch directory was not deleted: %s", e.Name())
		}
	}
	// Verify durable drill report exists and cleanup.Deleter refuses deleting it!
	drills, err := env.mgr.ListRestoreDrills()
	if err != nil || len(drills) != 1 || drills[0].Result != "ok" {
		t.Fatalf("ListRestoreDrills = %+v, err=%v", drills, err)
	}
	reportFile := filepath.Join(drillsDir, drills[0].ID+".json")
	if err := env.deleter.Delete(ctx, reportFile); !errors.Is(err, cleanup.ErrDenied) {
		t.Fatalf("expected cleanup.Deleter to refuse deleting drill report, got %v", err)
	}
	if gotAlerts := env.alerts.RaisedByKind(backup.AlertKindRestoreDrillFailed); len(gotAlerts) != 0 {
		t.Fatalf("unexpected restore_drill_failed alert on passing drill: %+v", gotAlerts)
	}

	// Tamper with the off-site encrypted backup bundle -> drill MUST fail and raise critical restore_drill_failed!
	bundleOnDisk := filepath.Join(extDir, "guildhall", "hub_test", "sets", "daily", runRes.SetID, "bundle.tar.gz.age")
	raw, err := os.ReadFile(bundleOnDisk)
	if err != nil {
		t.Fatalf("read bundle on external disk: %v", err)
	}
	raw[len(raw)-8] ^= 0xFF
	if err := os.WriteFile(bundleOnDisk, raw, 0o600); err != nil {
		t.Fatalf("tamper bundle: %v", err)
	}

	failRep, err := env.mgr.RunRestoreDrill(ctx, "system")
	if err != nil {
		t.Fatalf("RunRestoreDrill on tampered set returned error: %v", err)
	}
	if failRep.Result != "failed" {
		t.Fatalf("expected tampered backup drill to fail, got %+v", failRep)
	}
	if !failRep.ScratchCleaned {
		t.Fatalf("expected scratch cleaned even after failed drill")
	}
	drillAlerts := env.alerts.RaisedByKind(backup.AlertKindRestoreDrillFailed)
	if len(drillAlerts) != 1 || drillAlerts[0].Severity != backup.SeverityCritical {
		t.Fatalf("expected 1 critical restore_drill_failed alert, got %+v", drillAlerts)
	}

	// Insufficient disk space -> drill skips cleanly with skipped_disk (no false failure alert).
	envLowDisk := newTestEnv(t, envOpts{
		caps:          limits.For(limits.Lean, limits.DiskSmall),
		readFreeSpace: func(string) (uint64, error) { return 16, nil },
	})
	if _, err := envLowDisk.mgr.RunNightly(ctx); err != nil {
		t.Fatalf("RunNightly low disk: %v", err)
	}
	skipRep, err := envLowDisk.mgr.RunRestoreDrill(ctx, "system")
	if err != nil {
		t.Fatalf("RunRestoreDrill low disk: %v", err)
	}
	if skipRep.Result != "skipped_disk" {
		t.Fatalf("expected skipped_disk, got %+v", skipRep)
	}
	if got := envLowDisk.alerts.RaisedByKind(backup.AlertKindRestoreDrillFailed); len(got) != 0 {
		t.Fatalf("skipped_disk should not raise restore_drill_failed, got %+v", got)
	}
}

// --- WP-124 Acceptance 2: Two enabled fake targets (external_disk + httptest S3), partial failure alert ---

func TestAcceptance2_TwoTargetsFanOutAndPartialFailure(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, envOpts{
		caps: limits.For(limits.Lean, limits.DiskNormal),
	})

	// Target 1: external_disk temp folder.
	extDir := t.TempDir()
	const extUUID = "EXT-DISK-UUID-9999"
	if err := os.WriteFile(filepath.Join(extDir, ".guildhall-volume-uuid"), []byte(extUUID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	extTarget, err := env.mgr.SaveTarget(ctx, backup.SaveTargetRequest{
		Name:         "01-external-disk",
		Kind:         targets.KindExternalDisk,
		ExternalDisk: &targets.ExternalDiskConfig{MountPath: extDir, VolumeUUID: extUUID},
		Enabled:      true,
		Actor:        "mem_1",
	})
	if err != nil {
		t.Fatalf("SaveTarget external_disk: %v", err)
	}

	// Target 2: httptest.Server S3-compatible bucket with real SigV4 auth.
	const (
		s3Bucket    = "guildhall-offsite"
		s3Region    = "us-east-1"
		s3AccessKey = "AKIAGUILDHALLTEST01"
		s3SecretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCY-SECRET-DO-NOT-LEAK"
	)
	s3Fake := newTestS3Bucket(s3Bucket, s3Region, s3AccessKey, s3SecretKey)
	s3Srv := httptest.NewServer(s3Fake)
	defer s3Srv.Close()

	s3Target, err := env.mgr.SaveTarget(ctx, backup.SaveTargetRequest{
		Name: "02-s3-bucket",
		Kind: targets.KindS3,
		S3: &targets.S3Config{
			Endpoint:    s3Srv.URL,
			Bucket:      s3Bucket,
			Prefix:      "prod",
			Region:      s3Region,
			AccessKeyID: s3AccessKey,
			PathStyle:   true,
		},
		Secret:  secrets.NewSecret(s3SecretKey),
		Enabled: true,
		Actor:   "mem_1",
	})
	if err != nil {
		t.Fatalf("SaveTarget s3: %v", err)
	}
	if err := env.auditLog.Sync(); err != nil {
		t.Fatal(err)
	}

	// 1. Nightly backup lands encrypted copy + manifest + bootstrap + audit segments on BOTH targets!
	res1, err := env.mgr.RunNightly(ctx)
	if err != nil {
		t.Fatalf("RunNightly #1: %v", err)
	}
	if len(res1.Copies) != 2 {
		t.Fatalf("expected 2 target copies, got %d: %+v", len(res1.Copies), res1.Copies)
	}
	for _, c := range res1.Copies {
		if c.State != "verified" {
			t.Fatalf("target %s copy not verified: %+v", c.TargetName, c)
		}
	}
	if got := env.alerts.RaisedByKind(backup.AlertKindBackupFailed); len(got) != 0 {
		t.Fatalf("unexpected backup_failed alert when both targets succeeded: %+v", got)
	}

	// Verify encrypted bundle + bootstrap + append-only audit segment on external_disk.
	extBundle := filepath.Join(extDir, "guildhall", "hub_test", "sets", "daily", res1.SetID, "bundle.tar.gz.age")
	if _, err := os.Stat(extBundle); err != nil {
		t.Fatalf("expected encrypted bundle on external_disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(extDir, "guildhall", "hub_test", "backup-bootstrap.age")); err != nil {
		t.Fatalf("expected backup-bootstrap.age on external_disk: %v", err)
	}
	// Verify encrypted bundle + audit segment on S3 bucket.
	s3Keys := s3Fake.Keys()
	hasS3Bundle, hasS3Audit, hasS3Boot := false, false, false
	for _, k := range s3Keys {
		if strings.HasSuffix(k, "/sets/daily/"+res1.SetID+"/bundle.tar.gz.age") {
			hasS3Bundle = true
		}
		if strings.Contains(k, "/audit/") && strings.HasSuffix(k, ".jsonl.age") {
			hasS3Audit = true
		}
		if strings.HasSuffix(k, "/backup-bootstrap.age") {
			hasS3Boot = true
		}
	}
	if !hasS3Bundle || !hasS3Audit || !hasS3Boot {
		t.Fatalf("missing expected S3 objects (bundle=%v audit=%v boot=%v); keys=%v", hasS3Bundle, hasS3Audit, hasS3Boot, s3Keys)
	}

	// Prove break-glass full restore from the S3 target using ONLY the owner's break-glass identity!
	restoreDest := t.TempDir()
	restoredManifest, err := env.mgr.RestoreToDir(ctx, backup.RestoreOptions{
		TargetID:   s3Target.ID,
		SetID:      res1.SetID,
		DestDir:    restoreDest,
		Identities: []secrets.Secret{env.breakGlass.Identity},
		Actor:      "mem_1",
	})
	if err != nil {
		t.Fatalf("RestoreToDir with break-glass key from S3: %v", err)
	}
	if restoredManifest.SetID != res1.SetID {
		t.Fatalf("restored set=%s want %s", restoredManifest.SetID, res1.SetID)
	}
	if _, err := os.Stat(filepath.Join(restoreDest, "db", "guild.db")); err != nil {
		t.Fatalf("restored guild.db missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(restoreDest, "hermes", "memories", "team.md")); err != nil {
		t.Fatalf("restored hermes memory missing: %v", err)
	}
	// Verify audit chain directly on restored DB + segments using audit.VerifyDBPath!
	audRep, err := audit.VerifyDBPath(ctx, filepath.Join(restoreDest, "db", "guild.db"), "", audit.VerifyOptions{
		AuditDir:        filepath.Join(restoreDest, "audit"),
		RequireSegments: true,
	})
	if err != nil || !audRep.OK {
		t.Fatalf("restored audit chain invalid: rep=%+v err=%v", audRep, err)
	}

	// 2. Make the S3 target UNREACHABLE -> nightly backup raises `backup_failed` alert while external_disk STILL succeeds!
	env.clock.Advance(24 * time.Hour)
	s3Fake.SetUnreachable(true)

	res2, err := env.mgr.RunNightly(ctx)
	if err != nil {
		t.Fatalf("RunNightly #2 (partial target failure should still finish): %v", err)
	}
	if len(res2.Copies) != 2 {
		t.Fatalf("expected 2 copy records, got %d", len(res2.Copies))
	}
	var extOK, s3Failed bool
	for _, c := range res2.Copies {
		if c.TargetID == extTarget.ID && c.State == "verified" {
			extOK = true
		}
		if c.TargetID == s3Target.ID && c.State == "failed" {
			s3Failed = true
		}
	}
	if !extOK || !s3Failed {
		t.Fatalf("expected external_disk verified and s3 failed, got %+v", res2.Copies)
	}
	extBundle2 := filepath.Join(extDir, "guildhall", "hub_test", "sets", "daily", res2.SetID, "bundle.tar.gz.age")
	if _, err := os.Stat(extBundle2); err != nil {
		t.Fatalf("expected second encrypted set on external_disk despite S3 failure: %v", err)
	}
	bfAlerts := env.alerts.RaisedByKind(backup.AlertKindBackupFailed)
	if len(bfAlerts) != 1 || bfAlerts[0].SubjectRef != s3Target.ID {
		t.Fatalf("expected 1 backup_failed alert for S3 target %s, got %+v", s3Target.ID, bfAlerts)
	}

	// 3. Make BOTH targets fail (swap external_disk UUID while S3 is still unreachable) ->
	// critical backup_failed alert AND local daily sets are NOT pruned (never below 1 verified copy)!
	env.alerts.Reset()
	if err := os.WriteFile(filepath.Join(extDir, ".guildhall-volume-uuid"), []byte("WRONG-DISK-UUID"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		env.clock.Advance(24 * time.Hour)
		if _, err := env.mgr.RunNightly(ctx); err != nil {
			t.Fatalf("RunNightly all-fail #%d: %v", i, err)
		}
	}
	// Daily retention is 7, we now have 10 daily sets and NONE were pruned because newest set has 0 verified off-site copies!
	if got := countDirEntries(t, filepath.Join(env.mgr.BackupsDir(), "daily")); got != 10 {
		t.Fatalf("expected local daily sets to be preserved (10) while all off-site targets fail, got %d", got)
	}
	critFound := false
	for _, a := range env.alerts.RaisedByKind(backup.AlertKindBackupFailed) {
		if a.Severity == backup.SeverityCritical {
			critFound = true
			break
		}
	}
	if !critFound {
		t.Fatalf("expected critical backup_failed alert when all targets fail")
	}

	// 4. Zero secret leakage scan across logs, SQLite backup_target table, audit rows, and alerts!
	assertNoSecretLeak(t, env, s3SecretKey, env.hubKey.Identity.Value(), env.breakGlass.Identity.Value())
}

func TestTargetTests_BackupTest_RestoreTest_AndLegacyImport(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, envOpts{
		caps: limits.For(limits.Lean, limits.DiskNormal),
	})

	const (
		s3Bucket    = "guildhall-tests"
		s3Region    = "us-east-1"
		s3AccessKey = "AKIATEST02"
		s3SecretKey = "TOP-SECRET-S3-VALUE-MUST-NEVER-LEAK"
	)
	s3Fake := newTestS3Bucket(s3Bucket, s3Region, s3AccessKey, s3SecretKey)
	s3Srv := httptest.NewServer(s3Fake)
	defer s3Srv.Close()

	s3Target, err := env.mgr.SaveTarget(ctx, backup.SaveTargetRequest{
		Name: "s3-main",
		Kind: targets.KindS3,
		S3: &targets.S3Config{
			Endpoint:    s3Srv.URL,
			Bucket:      s3Bucket,
			Region:      s3Region,
			AccessKeyID: s3AccessKey,
			PathStyle:   true,
		},
		Secret:  secrets.NewSecret(s3SecretKey),
		Enabled: true,
		Actor:   "mem_1",
	})
	if err != nil {
		t.Fatalf("SaveTarget: %v", err)
	}
	if !s3Target.SecretSet || s3Target.SecretRef == "" {
		t.Fatalf("expected SecretSet=true and non-empty SecretRef, got %+v", s3Target)
	}

	// 1. TestConnection
	connRes, err := env.mgr.TestConnection(ctx, s3Target.ID, "mem_1")
	if err != nil || !connRes.OK {
		t.Fatalf("TestConnection: res=%+v err=%v", connRes, err)
	}

	// 2. RunBackupTest ("Test backup now"): encrypts, uploads, reads back, decrypts, verifies SHA-256, deletes test set,
	//    and persists last_test_at / last_test_result on the backup_target row (Dev Plan §2.3.1 step 9).
	if err := env.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE backup_target SET last_test_at = NULL, last_test_result = NULL WHERE id = ?`, s3Target.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	btestRes, err := env.mgr.RunBackupTest(ctx, s3Target.ID, "mem_1")
	if err != nil || !btestRes.OK {
		t.Fatalf("RunBackupTest: res=%+v err=%v", btestRes, err)
	}
	afterBTest, err := env.mgr.GetTarget(ctx, s3Target.ID)
	if err != nil || afterBTest.LastTestAt == 0 || afterBTest.LastTestResult == nil || !afterBTest.LastTestResult.OK {
		t.Fatalf("RunBackupTest must persist last_test_at/last_test_result on backup_target row, got %+v err=%v", afterBTest, err)
	}
	for _, k := range s3Fake.Keys() {
		if strings.Contains(k, "guildhall-test/") {
			t.Fatalf("RunBackupTest did not clean up test object: %s", k)
		}
	}

	// 3. RunNightly then delete local copy, then RunRestoreTest -> proves RunRestoreTest reads from target, never local copy!
	if err := env.auditLog.Sync(); err != nil {
		t.Fatal(err)
	}
	runRes, err := env.mgr.RunNightly(ctx)
	if err != nil {
		t.Fatalf("RunNightly: %v", err)
	}
	if err := os.RemoveAll(runRes.LocalDir); err != nil {
		t.Fatalf("remove local copy: %v", err)
	}
	rtestRep, err := env.mgr.RunRestoreTest(ctx, s3Target.ID, "", "mem_1")
	if err != nil || rtestRep.Result != "ok" || !rtestRep.ScratchCleaned {
		t.Fatalf("RunRestoreTest: rep=%+v err=%v", rtestRep, err)
	}
	// Manual tests must NOT raise alerts (Master Plan C22).
	if len(env.alerts.RaisedByKind(backup.AlertKindBackupFailed)) != 0 || len(env.alerts.RaisedByKind(backup.AlertKindRestoreDrillFailed)) != 0 {
		t.Fatalf("manual tests unexpectedly raised alerts: %+v", env.alerts.raised)
	}

	// Check persisted target metadata (last_test_result, last_backup_at, last_restore_test_result).
	reloaded, err := env.mgr.GetTarget(ctx, s3Target.ID)
	if err != nil {
		t.Fatalf("GetTarget: %v", err)
	}
	if reloaded.LastTestResult == nil || !reloaded.LastTestResult.OK || reloaded.LastBackupAt == 0 ||
		reloaded.LastRestoreTestResult == nil || !reloaded.LastRestoreTestResult.OK {
		t.Fatalf("expected persisted test & backup metadata, got %+v", reloaded)
	}

	// 4. One-time legacy backup.offsite.target import (ADR 0023 / WP-013 step 6).
	imported, legacyTgt, err := env.mgr.ImportLegacyOffsiteTarget(ctx, "s3://legacy-bucket/guild", "system")
	if err != nil || !imported || legacyTgt == nil || legacyTgt.Enabled || legacyTgt.Kind != targets.KindS3 {
		t.Fatalf("ImportLegacyOffsiteTarget = (%v, %+v, %v)", imported, legacyTgt, err)
	}
	// Second import is idempotent (no duplicate row).
	imported2, legacyTgt2, err := env.mgr.ImportLegacyOffsiteTarget(ctx, "s3://legacy-bucket/guild", "system")
	if err != nil || imported2 || legacyTgt2.ID != legacyTgt.ID {
		t.Fatalf("second ImportLegacyOffsiteTarget = (%v, %+v, %v)", imported2, legacyTgt2, err)
	}
	if got := env.alerts.RaisedByKind(backup.AlertKindLegacyConfig); len(got) != 1 || got[0].Severity != backup.SeverityInfo {
		t.Fatalf("expected 1 info legacy import alert, got %+v", got)
	}

	// 5. Scan everything for zero secret leakage.
	assertNoSecretLeak(t, env, s3SecretKey, env.hubKey.Identity.Value(), env.breakGlass.Identity.Value())
}

func TestSnapshotRetryOnceOnCorruptCopy(t *testing.T) {
	ctx := context.Background()

	// Attempt 1 writes corrupt bytes; Attempt 2 succeeds with real VACUUM INTO.
	attempts := 0
	env := newTestEnv(t, envOpts{
		snapshotFn: func(ctx context.Context, src, dst string) error {
			attempts++
			if attempts == 1 {
				return os.WriteFile(dst, []byte("not-a-valid-sqlite-database"), 0o600)
			}
			// Delegate to real VACUUM INTO on attempt 2.
			db, err := sql.Open("sqlite3", src)
			if err != nil {
				return err
			}
			defer func() { _ = db.Close() }()
			_, err = db.ExecContext(ctx, "VACUUM INTO ?", dst)
			return err
		},
	})
	if _, err := env.mgr.RunHourly(ctx); err != nil {
		t.Fatalf("expected retry to recover from first corrupt snapshot, got %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 snapshot attempts, got %d", attempts)
	}
	if len(env.alerts.RaisedByKind(backup.AlertKindBackupFailed)) != 0 {
		t.Fatalf("should not raise backup_failed when retry succeeds")
	}

	// Always corrupt -> fails after 2 attempts and raises critical backup_failed!
	envFail := newTestEnv(t, envOpts{
		snapshotFn: func(_ context.Context, _, dst string) error {
			return os.WriteFile(dst, []byte("corrupt-db"), 0o600)
		},
	})
	if _, err := envFail.mgr.RunHourly(ctx); err == nil {
		t.Fatal("expected persistent corrupt snapshot to fail")
	}
	bf := envFail.alerts.RaisedByKind(backup.AlertKindBackupFailed)
	if len(bf) != 1 || bf[0].Severity != backup.SeverityCritical {
		t.Fatalf("expected 1 critical backup_failed alert, got %+v", bf)
	}
}

func TestSchedulerIntegrationAndConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, envOpts{
		caps: limits.For(limits.Lean, limits.DiskNormal),
	})

	sched, err := scheduler.New(scheduler.Config{
		Store:  env.store,
		Clock:  env.clock,
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_1",
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	if err := env.mgr.RegisterSchedules(sched); err != nil {
		t.Fatalf("RegisterSchedules: %v", err)
	}

	// Run concurrent SQLite writes while VACUUM INTO snapshots execute under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			id := fmt.Sprintf("msg_conc_%d", i)
			seq := i + 10
			if err := env.store.Tx(ctx, func(w *store.Writer) error {
				_, err := w.ExecContext(ctx,
					`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
					 VALUES (?, 'thr_1', ?, 'mem_1', ?, 'text', 'sent', 'concurrent write', ?)`,
					id, seq, id, env.clock.Now().UnixMilli())
				return err
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 3; i++ {
			if _, err := env.mgr.RunHourly(ctx); err != nil {
				errCh <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent write/snapshot error: %v", err)
	}

	// Verify Prometheus metrics rendered cleanly.
	var metricsBuf bytes.Buffer
	if err := env.metricsReg.WriteText(&metricsBuf); err != nil {
		t.Fatalf("metrics WriteText: %v", err)
	}
	metricsText := metricsBuf.String()
	for _, want := range []string{"guild_backup_last_success_timestamp", "guild_backup_bytes"} {
		if !strings.Contains(metricsText, want) {
			t.Errorf("expected metric %s in exposition output", want)
		}
	}
}

type xorTestEncrypter struct{}

func (xorTestEncrypter) ValidateRecipient(r string) error {
	if !strings.HasPrefix(r, "test-rec:") {
		return backup.ErrInvalidConfig
	}
	return nil
}

func (xorTestEncrypter) Encrypt(_ context.Context, dst io.Writer, src io.Reader, _ []string) error {
	raw, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	for i := range raw {
		raw[i] ^= 0x5A
	}
	_, err = dst.Write(raw)
	return err
}

func (xorTestEncrypter) Decrypt(_ context.Context, dst io.Writer, src io.Reader, _ []secrets.Secret) error {
	raw, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	for i := range raw {
		raw[i] ^= 0x5A
	}
	_, err = dst.Write(raw)
	return err
}

func TestLocalOnlyDrill_CorruptLocalDB_HealthCheck_AndCustomEncrypter(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, envOpts{
		caps: limits.For(limits.Lean, limits.DiskNormal),
	})

	// 1. Local-only restore drill (no enabled off-site target) succeeds with "Local set only" warning.
	if err := env.auditLog.Sync(); err != nil {
		t.Fatal(err)
	}
	res, err := env.mgr.RunNightly(ctx)
	if err != nil {
		t.Fatalf("RunNightly local-only: %v", err)
	}
	rep, err := env.mgr.RunRestoreDrill(ctx, "system")
	if err != nil {
		t.Fatalf("RunRestoreDrill local-only: %v", err)
	}
	if rep.Result != "ok" || !rep.LocalOnly || rep.Warning != "Local set only" || !rep.ScratchCleaned {
		t.Fatalf("unexpected local-only drill report: %+v", rep)
	}

	// ListBackups returns the local set.
	localSets, err := env.mgr.ListBackups(ctx, "")
	if err != nil || len(localSets) != 1 || localSets[0].ID != res.SetID {
		t.Fatalf("ListBackups local = %+v, err=%v", localSets, err)
	}

	// 2. Corrupt local encrypted bundle -> local drill fails and raises critical restore_drill_failed.
	bundlePath := filepath.Join(res.LocalDir, "bundle.tar.gz.age")
	raw, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-4] ^= 0xAA
	if err := os.WriteFile(bundlePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	badRep, err := env.mgr.RunRestoreDrill(ctx, "system")
	if err != nil {
		t.Fatalf("RunRestoreDrill corrupt local: %v", err)
	}
	if badRep.Result != "failed" || !badRep.ScratchCleaned {
		t.Fatalf("expected failed local drill with scratch cleaned, got %+v", badRep)
	}
	if alerts := env.alerts.RaisedByKind(backup.AlertKindRestoreDrillFailed); len(alerts) != 1 {
		t.Fatalf("expected 1 restore_drill_failed alert, got %+v", alerts)
	}

	// 3. CheckTargetHealth raises critical backup_failed when hourly backup is > 3 hours stale.
	if _, err := env.mgr.RunHourly(ctx); err != nil {
		t.Fatalf("RunHourly: %v", err)
	}
	env.alerts.Reset()
	env.clock.Advance(4 * time.Hour)
	if err := env.mgr.CheckTargetHealth(ctx); err != nil {
		t.Fatalf("CheckTargetHealth: %v", err)
	}
	staleAlerts := env.alerts.RaisedByKind(backup.AlertKindBackupFailed)
	if len(staleAlerts) != 1 || staleAlerts[0].DedupeKey != "backup_failed:hourly_stale" || staleAlerts[0].Severity != backup.SeverityCritical {
		t.Fatalf("expected critical hourly_stale alert, got %+v", staleAlerts)
	}

	// 4. Pluggable custom Encrypter works end-to-end with external_disk target and RunBackupNow.
	customRoot := t.TempDir()
	extDir := t.TempDir()
	customMgr, err := backup.NewManager(backup.Config{
		HubID:               "hub_custom",
		HubRoot:             customRoot,
		Store:               env.store,
		Encrypter:           xorTestEncrypter{},
		HubRecipient:        "test-rec:hub",
		HubIdentity:         secrets.NewSecret("test-id:hub"),
		BreakGlassRecipient: "test-rec:breakglass",
		TestBackupBytes:     1024,
		ProbeBytes:          512,
	})
	if err != nil {
		t.Fatalf("NewManager custom encrypter: %v", err)
	}
	tgt, err := customMgr.SaveTarget(ctx, backup.SaveTargetRequest{
		Name:         "custom-enc-disk",
		Kind:         targets.KindExternalDisk,
		ExternalDisk: &targets.ExternalDiskConfig{MountPath: extDir},
		Enabled:      true,
		Actor:        "mem_1",
	})
	if err != nil {
		t.Fatalf("SaveTarget custom: %v", err)
	}
	nowRes, err := customMgr.RunBackupNow(ctx, tgt.ID, "mem_1")
	if err != nil || len(nowRes.Copies) != 1 || nowRes.Copies[0].State != "verified" {
		t.Fatalf("RunBackupNow custom encrypter: res=%+v err=%v", nowRes, err)
	}
	remoteSets, err := customMgr.ListBackups(ctx, tgt.ID)
	if err != nil || len(remoteSets) != 1 || remoteSets[0].ID != nowRes.SetID {
		t.Fatalf("ListBackups remote = %+v, err=%v", remoteSets, err)
	}
	testRep, err := customMgr.RunRestoreTest(ctx, tgt.ID, nowRes.SetID, "mem_1")
	if err != nil || testRep.Result != "ok" {
		t.Fatalf("RunRestoreTest custom encrypter: rep=%+v err=%v", testRep, err)
	}
}

func assertNoSecretLeak(t *testing.T, env *testEnv, forbidden ...string) {
	t.Helper()
	ctx := context.Background()
	check := func(where, content string) {
		for _, sec := range forbidden {
			if sec != "" && strings.Contains(content, sec) {
				t.Errorf("SECRET LEAKED in %s (matched forbidden secret prefix %q...)", where, sec[:min(8, len(sec))])
			}
		}
	}

	// 1. Logs
	check("slog output", env.logBuf.String())

	// 2. Alerts
	for _, a := range env.alerts.raised {
		check("alert "+a.Kind, fmt.Sprintf("%+v", a))
	}

	// 3. SQLite backup_target & audit tables
	_ = env.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, name, config_json, COALESCE(secret_ref,''), COALESCE(last_test_result,''), COALESCE(last_restore_test_result,'') FROM backup_target`)
		if err == nil {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var a, b, c, d, e, f string
				if rows.Scan(&a, &b, &c, &d, &e, &f) == nil {
					check("backup_target row "+a, a+b+c+d+e+f)
				}
			}
		}
		arows, err := r.QueryContext(ctx, `SELECT action, target, details FROM audit`)
		if err == nil {
			defer func() { _ = arows.Close() }()
			for arows.Next() {
				var act, tgt, det string
				if arows.Scan(&act, &tgt, &det) == nil {
					check("audit row "+act, act+tgt+det)
				}
			}
		}
		return nil
	})

	// 4. Audit JSONL files and backup manifests / drill reports / copy ledger
	for _, dir := range []string{filepath.Join(env.hubRoot, "audit"), env.mgr.BackupsDir()} {
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			ext := filepath.Ext(p)
			if ext == ".json" || ext == ".jsonl" {
				if raw, rerr := os.ReadFile(p); rerr == nil {
					check(p, string(raw))
				}
			}
			return nil
		})
	}
}
