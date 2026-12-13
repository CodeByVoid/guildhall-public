package cleanup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type fakeActiveSet struct {
	active    []string
	jobCaches []string
}

func (f fakeActiveSet) ActivePaths() []string   { return f.active }
func (f fakeActiveSet) JobCachePaths() []string { return f.jobCaches }

type fakeMetrics struct {
	freed    uint64
	refusals []string
}

func (m *fakeMetrics) AddFreedBytes(_ int, b uint64) { m.freed += b }
func (m *fakeMetrics) IncRefusal(rule string)        { m.refusals = append(m.refusals, rule) }

type fakeAudit struct {
	events []AuditEvent
}

func (a *fakeAudit) Record(_ context.Context, ev AuditEvent) error {
	a.events = append(a.events, ev)
	return nil
}

func mustWriteFile(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("Chtimes %s: %v", path, err)
		}
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s to survive, got err: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted, got err: %v", path, err)
	}
}

func openTestStore(t *testing.T, dir string) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(dir, "db", "guild.db"),
		BackupDir: filepath.Join(dir, "backups", "pre-migrate"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st
}

func TestDenyListBlocksEveryProtectedPathAndSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	hubRoot := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	mustWriteFile(t, outsideFile, []byte("do not touch"), time.Time{})

	activeWorktree := filepath.Join(hubRoot, "worktrees", "wt-active")
	activeJobDir := filepath.Join(hubRoot, "work", "jobs", "job-running")
	mustWriteFile(t, filepath.Join(activeWorktree, "main.go"), []byte("active"), time.Time{})
	mustWriteFile(t, filepath.Join(activeJobDir, "out.bin"), []byte("running"), time.Time{})

	met := &fakeMetrics{}
	aud := &fakeAudit{}
	del, err := NewDeleter(DeleterOptions{
		HubRoot: hubRoot,
		ActiveSet: fakeActiveSet{
			active: []string{activeWorktree, activeJobDir},
		},
		Metrics: met,
		Audit:   aud,
	})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}

	veryOld := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC)

	// Plant a file in EVERY compiled deny-list path (Master Plan 12.7 & C21 items 1–18).
	plantedDenyFiles := make([]string, 0, len(del.DenyPaths())+6)
	for _, dp := range del.DenyPaths() {
		f := filepath.Join(dp, "planted.dat")
		mustWriteFile(t, f, []byte("protected"), veryOld)
		plantedDenyFiles = append(plantedDenyFiles, f)
	}
	// Additional specific protected paths (nested Hermes state, credentials, VM bundle, archive snapshot).
	extraProtected := []string{
		filepath.Join(hubRoot, "archive", "prj_1.git", "HEAD"),
		filepath.Join(hubRoot, "archive", "snapshots", "stage1.tar.gz"),
		filepath.Join(hubRoot, "secrets", "archive", "deploy_ed25519"),
		filepath.Join(hubRoot, "secrets", "backup", "s3.token"),
		filepath.Join(hubRoot, "secrets", "nodes-ca", "ca.key"),
		filepath.Join(hubRoot, "mnt", "nas-target", "backup.age"),
		filepath.Join(hubRoot, "tmp", ".hermes-default", "memories", "note.md"),
		filepath.Join(hubRoot, "tmp", ".hermes-default", "skills", "skill.md"),
		filepath.Join(hubRoot, "tmp", "login.keychain-db"),
		filepath.Join(hubRoot, "tmp", "win11.vmwarevm"),
	}
	for _, f := range extraProtected {
		mustWriteFile(t, f, []byte("protected"), veryOld)
		plantedDenyFiles = append(plantedDenyFiles, f)
	}

	// 1. Direct Delete on every planted deny-list file AND every deny-list directory must fail.
	for _, f := range plantedDenyFiles {
		if err := del.Delete(ctx, f); !errors.Is(err, ErrDenied) {
			t.Fatalf("Delete(%s) = %v, want ErrDenied", f, err)
		}
		mustExist(t, f)
	}
	for _, dp := range del.DenyPaths() {
		if err := del.Delete(ctx, dp); !errors.Is(err, ErrDenied) {
			t.Fatalf("Delete(dir %s) = %v, want ErrDenied", dp, err)
		}
		mustExist(t, dp)
	}

	// 2. Deleting hubRoot itself or an ancestor of a deny-list directory must fail.
	for _, ancestor := range []string{hubRoot, filepath.Join(hubRoot, "run"), filepath.Join(hubRoot, "worktrees")} {
		if err := del.Delete(ctx, ancestor); !errors.Is(err, ErrDenied) {
			t.Fatalf("Delete(ancestor %s) = %v, want ErrDenied", ancestor, err)
		}
	}

	// 3. Relative path traversal into archive/ and secrets/ must fail.
	traversalPaths := []string{
		filepath.Join(hubRoot, "tmp", "..", "archive", "prj_1.git", "HEAD"),
		filepath.Join(hubRoot, "tmp", "sub", "..", "..", "secrets", "planted.dat"),
		filepath.Join(hubRoot, "tmp", "..", "..", "etc", "hosts"),
	}
	for _, tp := range traversalPaths {
		if err := del.Delete(ctx, tp); !errors.Is(err, ErrDenied) {
			t.Fatalf("Delete(traversal %s) = %v, want ErrDenied", tp, err)
		}
	}

	// 4. Symlink escapes: symlink inside tmp/ pointing to archive/, secrets/, outsideDir, and dangling archive target.
	tmpDir := filepath.Join(hubRoot, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	symlinks := map[string]string{
		filepath.Join(tmpDir, "link-to-archive"):          filepath.Join(hubRoot, "archive"),
		filepath.Join(tmpDir, "link-to-archive-file"):     filepath.Join(hubRoot, "archive", "prj_1.git", "HEAD"),
		filepath.Join(tmpDir, "link-to-secrets"):          filepath.Join(hubRoot, "secrets", "planted.dat"),
		filepath.Join(tmpDir, "link-to-outside"):          outsideFile,
		filepath.Join(tmpDir, "link-to-dangling-archive"): filepath.Join(hubRoot, "archive", "future-snapshot.tar"),
		filepath.Join(hubRoot, "archive", "link-to-tmp"):  filepath.Join(tmpDir, "harmless.txt"),
	}
	mustWriteFile(t, filepath.Join(tmpDir, "harmless.txt"), []byte("ok"), veryOld)
	for link, target := range symlinks {
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("Symlink %s -> %s: %v", link, target, err)
		}
		if err := del.Delete(ctx, link); !errors.Is(err, ErrDenied) {
			t.Fatalf("Delete(symlink %s -> %s) = %v, want ErrDenied", link, target, err)
		}
	}
	// Also test deleting THROUGH a symlinked directory inside tmp/.
	throughLink := filepath.Join(tmpDir, "link-to-archive", "prj_1.git", "HEAD")
	if err := del.Delete(ctx, throughLink); !errors.Is(err, ErrDenied) {
		t.Fatalf("Delete(through symlink %s) = %v, want ErrDenied", throughLink, err)
	}
	mustExist(t, filepath.Join(hubRoot, "archive", "prj_1.git", "HEAD"))
	mustExist(t, outsideFile)

	// 5. Signing RAM disks and outside roots are refused.
	for _, p := range []string{outsideFile, "/Volumes/guild-sign-job_1", "/Volumes/GuildSign-job_2", "/etc/passwd"} {
		if err := del.Delete(ctx, p); !errors.Is(err, ErrDenied) {
			t.Fatalf("Delete(%s) = %v, want ErrDenied", p, err)
		}
	}

	// 6. Active turn worktree and running build job workspace are refused.
	for _, p := range []string{activeWorktree, activeJobDir} {
		if err := del.Delete(ctx, p); !errors.Is(err, ErrDenied) {
			t.Fatalf("Delete(active %s) = %v, want ErrDenied", p, err)
		}
		mustExist(t, p)
	}

	// 7. Legitimate temporary file inside tmp/ CAN be deleted.
	okTmp := filepath.Join(tmpDir, "deletable.tmp")
	mustWriteFile(t, okTmp, []byte("bye"), veryOld)
	if err := del.Delete(ctx, okTmp); err != nil {
		t.Fatalf("Delete(allowed %s): %v", okTmp, err)
	}
	mustNotExist(t, okTmp)

	if len(met.refusals) == 0 || len(aud.events) == 0 {
		t.Fatalf("expected refusal metrics (%d) and audit events (%d) to be recorded", len(met.refusals), len(aud.events))
	}
}

func TestLevel1CleansEligibleFilesAndSparesDenyListAndActiveCaches(t *testing.T) {
	ctx := context.Background()
	hubRoot := t.TempDir()
	st := openTestStore(t, hubRoot)

	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	veryOld := now.AddDate(-10, 0, 0) // 10 years old (C21 ten-year archive check!)
	old40d := now.AddDate(0, 0, -40)
	old200d := now.AddDate(0, 0, -200)
	recent2h := now.Add(-2 * time.Hour)

	activeJobDir := filepath.Join(hubRoot, "work", "jobs", "job_running")
	nextJobCache := filepath.Join(hubRoot, "caches", "gradle", "next-job-cache")
	activeSet := fakeActiveSet{
		active:    []string{activeJobDir},
		jobCaches: []string{nextJobCache},
	}

	met := &fakeMetrics{}
	aud := &fakeAudit{}
	del, err := NewDeleter(DeleterOptions{
		HubRoot:   hubRoot,
		ActiveSet: activeSet,
		Metrics:   met,
		Audit:     aud,
	})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}

	// Plant 10-year-old files in EVERY deny-list directory (including archive/).
	var denyFiles []string
	for _, dp := range del.DenyPaths() {
		f := filepath.Join(dp, "ten-year-old.dat")
		mustWriteFile(t, f, []byte("must survive"), veryOld)
		denyFiles = append(denyFiles, f)
	}
	archiveSnap := filepath.Join(hubRoot, "archive", "app.git", "snap-2016.tar")
	mustWriteFile(t, archiveSnap, []byte("forever"), veryOld)
	denyFiles = append(denyFiles, archiveSnap)

	// Plant active job workspace, next job cache, live guildd.log, and fresh tmp file (must survive).
	mustWriteFile(t, filepath.Join(activeJobDir, "artifact.o"), []byte("busy"), old40d)
	mustWriteFile(t, filepath.Join(nextJobCache, "dep.jar"), []byte("needed"), old40d)
	liveLog := filepath.Join(hubRoot, "logs", "guildd.log")
	mustWriteFile(t, liveLog, []byte("active log"), old200d)
	freshTmp := filepath.Join(hubRoot, "tmp", "recent.tmp")
	mustWriteFile(t, freshTmp, []byte("fresh"), recent2h)
	freshRestore := filepath.Join(hubRoot, "tmp", "restore-tests", "tst_fresh", "db")
	mustWriteFile(t, freshRestore, []byte("in progress"), recent2h)
	// Drill report (not scratch-*) under backups/drills/ must survive.
	drillReport := filepath.Join(hubRoot, "backups", "drills", "report-2026.json")
	mustWriteFile(t, drillReport, []byte(`{"ok":true}`), old40d)

	// Plant symlink escape inside work/jobs/ (no age cutoff) -> Level 1 passes it to Delete,
	// which MUST refuse it, record it in res.Refused, and leave archiveSnap untouched!
	evilLink := filepath.Join(hubRoot, "work", "jobs", "job_evil_link")
	if err := os.MkdirAll(filepath.Dir(evilLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(archiveSnap, evilLink); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	// Plant eligible Level 1 clean-up targets (MUST be cleaned).
	oldTmp := filepath.Join(hubRoot, "tmp", "stale.tmp")
	oldRestore := filepath.Join(hubRoot, "tmp", "restore-tests", "tst_old")
	oldDrillScratch := filepath.Join(hubRoot, "backups", "drills", "scratch-old")
	abandonedJob := filepath.Join(hubRoot, "work", "jobs", "job_finished")
	oldTestResult := filepath.Join(hubRoot, "test-results", "run-1.xcresult")
	oldBuildLog := filepath.Join(hubRoot, "logs", "builds", "job_old.log")
	oldRotatedLog := filepath.Join(hubRoot, "logs", "guildd.log.2026-01-01.gz")
	oldCache := filepath.Join(hubRoot, "caches", "derived_data", "old-branch")
	oldSession := filepath.Join(hubRoot, "sessions", "thr_old.jsonl")

	mustWriteFile(t, oldTmp, make([]byte, 4096), old40d)
	mustWriteFile(t, filepath.Join(oldRestore, "copy.db"), make([]byte, 2048), old40d)
	_ = os.Chtimes(oldRestore, old40d, old40d)
	mustWriteFile(t, filepath.Join(oldDrillScratch, "scratch.db"), make([]byte, 1024), old40d)
	_ = os.Chtimes(oldDrillScratch, old40d, old40d)
	mustWriteFile(t, filepath.Join(abandonedJob, "build.tmp"), make([]byte, 8192), old40d)
	_ = os.Chtimes(abandonedJob, old40d, old40d)
	mustWriteFile(t, oldTestResult, make([]byte, 2048), old40d)
	mustWriteFile(t, oldBuildLog, make([]byte, 2048), old200d)
	mustWriteFile(t, oldRotatedLog, make([]byte, 1024), old200d)
	mustWriteFile(t, filepath.Join(oldCache, "obj.o"), make([]byte, 4096), old40d)
	_ = os.Chtimes(oldCache, old40d, old40d)
	mustWriteFile(t, oldSession, make([]byte, 1024), old40d)

	mgr, err := NewManager(ManagerOptions{
		Deleter:   del,
		Caps:      limits.For(limits.Lean, limits.DiskNormal), // default lean fixture (ADR 0030)
		Store:     st,
		ActiveSet: activeSet,
		Now:       func() time.Time { return now },
		Audit:     aud,
		Metrics:   met,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	res, err := mgr.RunLevel1(ctx, TriggerSchedule)
	if err != nil {
		t.Fatalf("RunLevel1: %v", err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("RunLevel1 errors = %v, want none", res.Errors)
	}
	if res.FreedBytes == 0 || len(res.Deleted) < 9 {
		t.Fatalf("RunLevel1 freed=%d deleted=%d, want >=9 items freed", res.FreedBytes, len(res.Deleted))
	}
	if len(res.Refused) < 2 {
		t.Fatalf("RunLevel1 refused=%v, want active job dir and symlink escape refused", res.Refused)
	}

	// Assert every eligible target was deleted.
	for _, gone := range []string{
		oldTmp, oldRestore, oldDrillScratch, abandonedJob,
		oldTestResult, oldBuildLog, oldRotatedLog, oldCache, oldSession,
	} {
		mustNotExist(t, gone)
	}

	// Assert EVERY deny-list file, active workspace, next-job cache, live log, fresh tmp, and drill report survived.
	for _, keep := range append(denyFiles,
		filepath.Join(activeJobDir, "artifact.o"),
		filepath.Join(nextJobCache, "dep.jar"),
		liveLog, freshTmp, freshRestore, drillReport,
	) {
		mustExist(t, keep)
	}

	// Verify cleanup_run row persisted in SQLite.
	var persistedFreed int64
	err = st.Read(ctx, func(rd *store.Reader) error {
		return rd.QueryRowContext(ctx, `SELECT freed_bytes FROM cleanup_run WHERE id = ?`, res.ID).Scan(&persistedFreed)
	})
	if err != nil || uint64(persistedFreed) != res.FreedBytes {
		t.Fatalf("cleanup_run persisted freed=%d err=%v, want %d", persistedFreed, err, res.FreedBytes)
	}
}

func TestWorktreeWithUnpushedCommitSurvivesLevel1(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	hubRoot := t.TempDir()
	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}

	if err := os.MkdirAll(remoteDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(remoteDir, "init", "--bare", "-b", "main")

	// Clean pushed worktree -> eligible for Level 1 when idle > 30 d.
	cleanWT := filepath.Join(hubRoot, "worktrees", "wt-clean")
	if err := os.MkdirAll(cleanWT, 0o755); err != nil {
		t.Fatal(err)
	}
	run(cleanWT, "init", "-b", "main")
	run(cleanWT, "remote", "add", "origin", remoteDir)
	mustWriteFile(t, filepath.Join(cleanWT, "a.txt"), []byte("v1"), time.Time{})
	run(cleanWT, "add", "a.txt")
	run(cleanWT, "commit", "-m", "init")
	run(cleanWT, "push", "-u", "origin", "main")

	// Unpushed worktree -> MUST survive Level 1 and be reported in UnsavedWorktrees!
	unpushedWT := filepath.Join(hubRoot, "worktrees", "wt-unpushed")
	if err := os.MkdirAll(unpushedWT, 0o755); err != nil {
		t.Fatal(err)
	}
	run(unpushedWT, "clone", remoteDir, ".")
	mustWriteFile(t, filepath.Join(unpushedWT, "local.txt"), []byte("unpushed"), time.Time{})
	run(unpushedWT, "add", "local.txt")
	run(unpushedWT, "commit", "-m", "local unpushed commit")

	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)
	old60d := now.AddDate(0, 0, -60)
	_ = os.Chtimes(cleanWT, old60d, old60d)
	_ = os.Chtimes(unpushedWT, old60d, old60d)

	del, err := NewDeleter(DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}
	// Direct Delete on unpushed worktree must also be refused by Deleter!
	if err := del.Delete(ctx, unpushedWT); !errors.Is(err, ErrDenied) {
		t.Fatalf("Delete(unpushedWT) = %v, want ErrDenied", err)
	}

	mgr, err := NewManager(ManagerOptions{
		Deleter: del,
		Caps:    limits.For(limits.Lean, limits.DiskNormal),
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	res, err := mgr.RunLevel1(ctx, TriggerSchedule)
	if err != nil {
		t.Fatalf("RunLevel1: %v", err)
	}

	mustNotExist(t, cleanWT)
	mustExist(t, unpushedWT)
	if len(res.UnsavedWorktrees) != 1 || !strings.HasSuffix(res.UnsavedWorktrees[0], "wt-unpushed") {
		t.Fatalf("UnsavedWorktrees = %v, want [wt-unpushed]", res.UnsavedWorktrees)
	}
}

func TestPolicyParsingDefaultFileAndArchiveRefusal(t *testing.T) {
	// Parse the checked-in ops/cleanup/policy.default.yaml file.
	defaultPath := filepath.Join("..", "..", "..", "ops", "cleanup", "policy.default.yaml")
	pol, err := LoadPolicyFile(defaultPath)
	if err != nil {
		t.Fatalf("LoadPolicyFile(%s): %v", defaultPath, err)
	}
	if pol.Thresholds.Level1 != 70 || pol.Thresholds.Stop != 95 {
		t.Fatalf("default thresholds = %+v, want 70..95", pol.Thresholds)
	}

	// DiskSmall clamps caps to limits.Caps (ADR 0030).
	effSmall := ResolveEffective(pol, limits.For(limits.Lean, limits.DiskSmall))
	if effSmall.BuildLogsFullDays != 14 || effSmall.DerivedDataIdleDays != 2 || effSmall.CacheCapsBytes["gradle"] != 8*gib {
		t.Fatalf("effective disk-small policy = %+v, want 14d/2d/8GiB", effSmall)
	}

	// Any policy attempting to configure retention for archive/ is refused with archive_retained_forever.
	badArchivePolicies := []string{
		"retention:\n  archive_days: 365\n",
		"archive:\n  retention_days: 90\n",
		"caps_gb:\n  stage_archive: 50\n",
	}
	for _, y := range badArchivePolicies {
		if _, err := ParsePolicy([]byte(y)); !errors.Is(err, ErrArchiveRetainedForever) {
			t.Fatalf("ParsePolicy(%q) = %v, want ErrArchiveRetainedForever", y, err)
		}
	}

	// Out-of-order thresholds are refused (Dev Plan §16.10).
	badThresholds := "thresholds: { level1: 85, level2: 80, hold_builds: 85, level3: 90, stop: 95 }\n"
	if _, err := ParsePolicy([]byte(badThresholds)); err == nil {
		t.Fatal("ParsePolicy accepted out-of-order thresholds, want error")
	}
}

func TestLevel1DiskThresholdStopsEarlyBelowTarget(t *testing.T) {
	ctx := context.Background()
	hubRoot := t.TempDir()
	now := time.Date(2026, 12, 12, 3, 0, 0, 0, time.UTC)

	// Plant 3 abandoned job workspaces with distinct ages.
	job1 := filepath.Join(hubRoot, "work", "jobs", "job_oldest")
	job2 := filepath.Join(hubRoot, "work", "jobs", "job_mid")
	job3 := filepath.Join(hubRoot, "work", "jobs", "job_newest")
	mustWriteFile(t, filepath.Join(job1, "a.bin"), make([]byte, 1024), now.Add(-3*time.Hour))
	_ = os.Chtimes(job1, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	mustWriteFile(t, filepath.Join(job2, "b.bin"), make([]byte, 1024), now.Add(-2*time.Hour))
	_ = os.Chtimes(job2, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	mustWriteFile(t, filepath.Join(job3, "c.bin"), make([]byte, 1024), now.Add(-1*time.Hour))
	_ = os.Chtimes(job3, now.Add(-1*time.Hour), now.Add(-1*time.Hour))

	del, err := NewDeleter(DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}

	// Simulate disk dropping from 72% to 64% (< 65% level 1 target) after deleting the first item.
	calls := 0
	mgr, err := NewManager(ManagerOptions{
		Deleter: del,
		Caps:    limits.For(limits.Lean, limits.DiskNormal),
		Now:     func() time.Time { return now },
		DiskUsage: func(_ context.Context) (float64, error) {
			calls++
			if calls == 1 {
				return 72.0, nil
			}
			return 64.0, nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	res, err := mgr.RunLevel1(ctx, TriggerDiskThreshold)
	if err != nil {
		t.Fatalf("RunLevel1: %v", err)
	}
	if len(res.Deleted) != 1 {
		t.Fatalf("deleted = %d items, want 1 (early stop below 65%%)", len(res.Deleted))
	}
	mustNotExist(t, job1)
	mustExist(t, job2)
	mustExist(t, job3)
}
