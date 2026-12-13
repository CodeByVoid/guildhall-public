package cleanup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// --- Test Fakes ---

type fakeAlertRaiser struct {
	mu      sync.Mutex
	raised  []Alert
	cleared []string
}

func (f *fakeAlertRaiser) Raise(_ context.Context, a Alert) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.raised = append(f.raised, a)
	return nil
}

func (f *fakeAlertRaiser) Clear(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, key)
	return nil
}

func (f *fakeAlertRaiser) RaisedByKind(kind string) []Alert {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Alert
	for _, a := range f.raised {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

func (f *fakeAlertRaiser) ClearedCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, k := range f.cleared {
		if k == key {
			n++
		}
	}
	return n
}

type fakeSettings struct {
	promptDays      int
	diagnosticsDays int
}

func (s *fakeSettings) PromptRetentionDays(_ context.Context) (int, error) {
	return s.promptDays, nil
}

func (s *fakeSettings) DiagnosticsRetentionDays(_ context.Context) (int, error) {
	return s.diagnosticsDays, nil
}

type fakeReleaseOffloader struct {
	mu       sync.Mutex
	calls    []ReleaseArtifact
	verifyOK bool
	failErr  error
}

func (o *fakeReleaseOffloader) VerifyOrOffload(_ context.Context, art ReleaseArtifact) (bool, string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, art)
	if o.failErr != nil {
		return false, "", o.failErr
	}
	if !o.verifyOK {
		return false, "", nil
	}
	return true, "s3://releases/" + art.ProjectID + "/" + art.Name, nil
}

type fakeBranchState struct {
	states map[string]BranchState // key: projectID + ":" + branch
}

func (b fakeBranchState) BranchState(_ context.Context, projectID, branch string) (BranchState, bool, error) {
	st, ok := b.states[projectID+":"+branch]
	return st, ok, nil
}

type fakeCmdCall struct {
	name string
	args []string
}

type fakeCommandRunner struct {
	mu      sync.Mutex
	calls   []fakeCmdCall
	handler func(ctx context.Context, name string, args ...string) (CommandResult, error)
}

func (r *fakeCommandRunner) Run(ctx context.Context, _ string, name string, args ...string) (CommandResult, error) {
	r.mu.Lock()
	r.calls = append(r.calls, fakeCmdCall{name: name, args: append([]string(nil), args...)})
	h := r.handler
	r.mu.Unlock()
	if h != nil {
		return h(ctx, name, args...)
	}
	return CommandResult{}, nil
}

type fakeThreadNotifier struct {
	mu      sync.Mutex
	noticed []UnsavedWorktree
}

func (n *fakeThreadNotifier) NotifyUnsavedWorktree(_ context.Context, wt UnsavedWorktree) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.noticed = append(n.noticed, wt)
	return nil
}

type fakeScheduleRegistrar struct {
	handlers map[string]scheduler.Handler
}

func (r *fakeScheduleRegistrar) RegisterHandler(name string, h scheduler.Handler) error {
	if r.handlers == nil {
		r.handlers = make(map[string]scheduler.Handler)
	}
	r.handlers[name] = h
	return nil
}

// sparseVolumeSampler measures real logical byte sizes of files on disk under root (including
// sparse files created with os.Truncate) against a simulated APFS container capacity.
type sparseVolumeSampler struct {
	root     string
	capacity uint64
}

func (s sparseVolumeSampler) Sample(_ context.Context, _ string) (disk.Sample, error) {
	var used uint64
	_ = filepath.WalkDir(s.root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if info, serr := d.Info(); serr == nil {
			used += uint64(max(info.Size(), 0))
		}
		return nil
	})
	if used > s.capacity {
		used = s.capacity
	}
	return disk.Sample{
		Path:       s.root,
		TotalBytes: s.capacity,
		UsedBytes:  used,
		FreeBytes:  s.capacity - used,
	}, nil
}

func mustWriteSparseFile(t *testing.T, path string, size int64, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", path, err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create sparse %s: %v", path, err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		t.Fatalf("Truncate %s to %d: %v", path, size, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close %s: %v", path, err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("Chtimes %s: %v", path, err)
		}
	}
}

func mustWriteLines(t *testing.T, path string, count int, mtime time.Time) {
	t.Helper()
	var buf bytes.Buffer
	for i := 1; i <= count; i++ {
		_, _ = fmt.Fprintf(&buf, "line-%05d: build output payload padding text\n", i)
	}
	mustWriteFile(t, path, buf.Bytes(), mtime)
}

func initCleanPushedGitWorktree(t *testing.T, wtDir, remoteDir string, mtime time.Time) {
	t.Helper()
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
	if err := os.MkdirAll(wtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(wtDir, "clone", remoteDir, ".")
	if !mtime.IsZero() {
		_ = os.Chtimes(wtDir, mtime, mtime)
	}
}

func initBareRemoteWithSeedCommit(t *testing.T) string {
	t.Helper()
	remoteDir := filepath.Join(t.TempDir(), "remote.git")
	seedDir := filepath.Join(t.TempDir(), "seed")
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
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run(remoteDir, "init", "--bare", "-b", "main")
	run(seedDir, "init", "-b", "main")
	run(seedDir, "remote", "add", "origin", remoteDir)
	mustWriteFile(t, filepath.Join(seedDir, "README.md"), []byte("seed\n"), time.Time{})
	run(seedDir, "add", "README.md")
	run(seedDir, "commit", "-m", "seed")
	run(seedDir, "push", "-u", "origin", "main")
	return remoteDir
}

// --- Test 1: Full §5.5 retention matrix on BOTH disk-small (256 GB) and disk-normal (512 GB+) ---

func TestWP123_RetentionCutoffsBothDiskClasses(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git binary required for WP-123 worktree tests: %v", err)
	}
	remoteDir := initBareRemoteWithSeedCommit(t)

	for _, dc := range []limits.DiskClass{limits.DiskSmall, limits.DiskNormal} {
		t.Run(string(dc), func(t *testing.T) {
			ctx := context.Background()
			hubRoot := t.TempDir()
			st := openTestStore(t, hubRoot)
			now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

			// Seed thread for merged/done worktree (26 hours ago > 24h cutoff).
			mergedWT := filepath.Join(hubRoot, "worktrees", "wt-merged-26h")
			initCleanPushedGitWorktree(t, mergedWT, remoteDir, now.Add(-26*time.Hour))
			if err := st.Tx(ctx, func(w *store.Writer) error {
				_, err := w.ExecContext(ctx, `
					INSERT INTO thread (id, project_id, visibility, creator_id, status, branch, worktree_path, created_at, updated_at)
					VALUES ('thr_merged', 'prj_1', 'shared', 'mem_1', 'merged', 'feat/done', ?, ?, ?)`,
					mergedWT, now.Add(-48*time.Hour).UnixMilli(), now.Add(-26*time.Hour).UnixMilli())
				return err
			}); err != nil {
				t.Fatalf("insert merged thread: %v", err)
			}

			// 1. Build logs: 20d (5000 lines), 100d (5000 lines), 200d (small).
			log20d := filepath.Join(hubRoot, "logs", "builds", "job_20d.log")
			log100d := filepath.Join(hubRoot, "logs", "builds", "job_100d.log")
			log200d := filepath.Join(hubRoot, "logs", "builds", "job_200d.log")
			mustWriteLines(t, log20d, 5000, now.AddDate(0, 0, -20))
			mustWriteLines(t, log100d, 5000, now.AddDate(0, 0, -100))
			mustWriteLines(t, log200d, 100, now.AddDate(0, 0, -200))

			// 2. Non-release build artifacts:
			//    - 5d old artifact (past 3d disk-small, within 7d disk-normal)
			//    - 5 fresh artifacts on same project/branch (keep latest 3, delete oldest 2)
			art5d := filepath.Join(hubRoot, "artifacts", "builds", "prj_1", "feat-a", "build_5d.ipa")
			mustWriteFile(t, art5d, make([]byte, 4096), now.AddDate(0, 0, -5))
			var freshArts []string
			for i := 1; i <= 5; i++ {
				p := filepath.Join(hubRoot, "artifacts", "builds", "prj_1", "main", fmt.Sprintf("build_%d.ipa", i))
				mustWriteFile(t, p, make([]byte, 2048), now.Add(-time.Duration(6-i)*time.Hour))
				freshArts = append(freshArts, p)
			}

			// 3. DerivedData of a worktree: 3d idle (past 2d disk-small, within 5d disk-normal) and 6d idle.
			dd3d := filepath.Join(hubRoot, "caches", "derived_data", "prj_1", "wt-3d")
			dd6d := filepath.Join(hubRoot, "caches", "derived_data", "prj_1", "wt-6d")
			mustWriteFile(t, filepath.Join(dd3d, "Build", "a.o"), make([]byte, 4096), now.AddDate(0, 0, -3))
			_ = os.Chtimes(dd3d, now.AddDate(0, 0, -3), now.AddDate(0, 0, -3))
			mustWriteFile(t, filepath.Join(dd6d, "Build", "b.o"), make([]byte, 4096), now.AddDate(0, 0, -6))
			_ = os.Chtimes(dd6d, now.AddDate(0, 0, -6), now.AddDate(0, 0, -6))

			// 4. Gradle cache cap: 4 fresh 3 GiB sparse entries = 12 GiB (> 8 GiB disk-small, <= 15 GiB disk-normal),
			//    plus an old 15d build-cache entry.
			gradleOldBC := filepath.Join(hubRoot, "caches", "gradle", "build-cache", "old-entry.bin")
			mustWriteFile(t, gradleOldBC, make([]byte, 4096), now.AddDate(0, 0, -15))
			var gradleEntries []string
			for i := 1; i <= 4; i++ {
				p := filepath.Join(hubRoot, "caches", "gradle", fmt.Sprintf("mod-%d.bin", i))
				mustWriteSparseFile(t, p, int64(3*gib), now.Add(-time.Duration(5-i)*time.Hour))
				gradleEntries = append(gradleEntries, p)
			}

			// 5. SwiftPM, Cargo, Go, pnpm cache caps: 2 fresh 3 GiB sparse entries each = 6 GiB (> 4 GiB small, <= 10 GiB normal).
			pkgKinds := []string{"swiftpm", "cargo", "go", "pnpm"}
			pkgOldest := make(map[string]string, len(pkgKinds))
			pkgNewest := make(map[string]string, len(pkgKinds))
			for _, k := range pkgKinds {
				pOld := filepath.Join(hubRoot, "caches", k, "entry-1.dat")
				pNew := filepath.Join(hubRoot, "caches", k, "entry-2.dat")
				mustWriteSparseFile(t, pOld, int64(3*gib), now.Add(-4*time.Hour))
				mustWriteSparseFile(t, pNew, int64(3*gib), now.Add(-1*time.Hour))
				pkgOldest[k] = pOld
				pkgNewest[k] = pNew
			}

			// 6. Release artifacts off-site offload: 40d (past 30d disk-small, within 90d disk-normal) and 100d.
			rel40d := filepath.Join(hubRoot, "artifacts", "releases", "prj_1", "v1.0.0.dmg")
			rel100d := filepath.Join(hubRoot, "artifacts", "releases", "prj_1", "v0.9.0.dmg")
			mustWriteFile(t, rel40d, []byte("release-v1.0.0-payload"), now.AddDate(0, 0, -40))
			mustWriteFile(t, rel100d, []byte("release-v0.9.0-payload"), now.AddDate(0, 0, -100))

			// 7. Previews: open branch (20d -> keep), closed branch 4d (delete small > 2d, keep normal <= 7d), closed 10d (delete both).
			prevOpen := filepath.Join(hubRoot, "previews", "prj_1", "feat-open")
			prevClosed4d := filepath.Join(hubRoot, "previews", "prj_1", "feat-closed-4d")
			prevClosed10d := filepath.Join(hubRoot, "previews", "prj_1", "feat-closed-10d")
			mustWriteFile(t, filepath.Join(prevOpen, "index.html"), []byte("open"), now.AddDate(0, 0, -20))
			_ = os.Chtimes(prevOpen, now.AddDate(0, 0, -20), now.AddDate(0, 0, -20))
			mustWriteFile(t, filepath.Join(prevClosed4d, "index.html"), []byte("c4"), now.AddDate(0, 0, -4))
			_ = os.Chtimes(prevClosed4d, now.AddDate(0, 0, -4), now.AddDate(0, 0, -4))
			mustWriteFile(t, filepath.Join(prevClosed10d, "index.html"), []byte("c10"), now.AddDate(0, 0, -10))
			_ = os.Chtimes(prevClosed10d, now.AddDate(0, 0, -10), now.AddDate(0, 0, -10))

			// 8. Service logs: 10d plain rotated, 45d compressed, live guildd.log.
			svcPlain10d := filepath.Join(hubRoot, "logs", "guildd.log.2026-12-03")
			svcGz45d := filepath.Join(hubRoot, "logs", "guildd.log.2026-10-29.gz")
			svcLive := filepath.Join(hubRoot, "logs", "guildd.log")
			mustWriteFile(t, svcPlain10d, bytes.Repeat([]byte("log line\n"), 500), now.AddDate(0, 0, -10))
			mustWriteFile(t, svcGz45d, []byte("compressed-log"), now.AddDate(0, 0, -45))
			mustWriteFile(t, svcLive, []byte("live"), now.AddDate(0, 0, -200))

			// 9. Executor sessions: 20d (past 14d small, within 30d normal), plus Hermes memories/skills.
			sess20d := filepath.Join(hubRoot, "sessions", "thr_old20.jsonl")
			hermesMem := filepath.Join(hubRoot, "hermes", "memories", "team.md")
			mustWriteFile(t, sess20d, []byte("transcript"), now.AddDate(0, 0, -20))
			mustWriteFile(t, hermesMem, []byte("keep forever"), now.AddDate(-5, 0, 0))

			// 10. Worktrees: idle 10d (past 7d small, within 30d normal) + 14 fresh clean pushed worktrees
			//     to test disk-small 12 active worktree soft cap!
			wtIdle10d := filepath.Join(hubRoot, "worktrees", "wt-idle-10d")
			initCleanPushedGitWorktree(t, wtIdle10d, remoteDir, now.AddDate(0, 0, -10))
			var freshWTs []string
			for i := 1; i <= 14; i++ {
				p := filepath.Join(hubRoot, "worktrees", fmt.Sprintf("wt-fresh-%02d", i))
				initCleanPushedGitWorktree(t, p, remoteDir, now.Add(-time.Duration(20-i)*time.Hour))
				freshWTs = append(freshWTs, p)
			}

			del, err := NewDeleter(DeleterOptions{HubRoot: hubRoot})
			if err != nil {
				t.Fatalf("NewDeleter: %v", err)
			}
			offloader := &fakeReleaseOffloader{verifyOK: true}
			mgr, err := NewManager(ManagerOptions{
				Deleter:          del,
				Caps:             limits.For(limits.Lean, dc),
				Store:            st,
				ReleaseOffloader: offloader,
				BranchState: fakeBranchState{states: map[string]BranchState{
					"prj_1:feat-open":       {Open: true},
					"prj_1:feat-closed-4d":  {Open: false, ClosedAt: now.AddDate(0, 0, -4)},
					"prj_1:feat-closed-10d": {Open: false, ClosedAt: now.AddDate(0, 0, -10)},
				}},
				Now: func() time.Time { return now },
			})
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}

			// Verify EffectivePolicy directly against limits.Caps.
			eff := mgr.EffectivePolicy()
			if dc == limits.DiskSmall {
				if eff.BuildLogsFullDays != 14 || eff.NonReleaseArtifactsDays != 3 || eff.DerivedDataIdleDays != 2 ||
					eff.CacheCapsBytes["gradle"] != 8*gib || eff.ReleaseOffsiteAfterDays != 30 || eff.WorktreesActiveCap != 12 {
					t.Fatalf("disk-small effective policy mismatch: %+v", eff)
				}
			} else {
				if eff.BuildLogsFullDays != 30 || eff.NonReleaseArtifactsDays != 7 || eff.DerivedDataIdleDays != 5 ||
					eff.CacheCapsBytes["gradle"] != 15*gib || eff.ReleaseArtifactsDays != 90 || eff.WorktreesActiveCap != 0 {
					t.Fatalf("disk-normal effective policy mismatch: %+v", eff)
				}
			}

			res, err := mgr.RunLevel1(ctx, TriggerSchedule)
			if err != nil {
				t.Fatalf("RunLevel1: %v", err)
			}
			if len(res.Errors) != 0 {
				t.Fatalf("unexpected RunLevel1 errors: %v", res.Errors)
			}

			// --- Assertions ---
			// Build logs:
			mustNotExist(t, log200d)
			raw20d, err := os.ReadFile(log20d)
			if err != nil {
				t.Fatalf("read log20d: %v", err)
			}
			if dc == limits.DiskSmall {
				if !strings.Contains(string(raw20d), buildLogTrimMarker) {
					t.Fatalf("disk-small: expected 20d build log (>14d) to be trimmed")
				}
				mustNotExist(t, log100d) // > 90d trimmed retention on disk-small
			} else {
				if strings.Contains(string(raw20d), buildLogTrimMarker) {
					t.Fatalf("disk-normal: expected 20d build log (<=30d) to remain full")
				}
				raw100d, err := os.ReadFile(log100d)
				if err != nil {
					t.Fatalf("disk-normal: expected 100d build log (<=180d) to survive trimmed: %v", err)
				}
				if !strings.Contains(string(raw100d), buildLogTrimMarker) {
					t.Fatalf("disk-normal: expected 100d build log (>30d) to be trimmed")
				}
			}

			// Non-release build artifacts:
			mustNotExist(t, freshArts[0])
			mustNotExist(t, freshArts[1])
			mustExist(t, freshArts[2])
			mustExist(t, freshArts[3])
			mustExist(t, freshArts[4])
			if dc == limits.DiskSmall {
				mustNotExist(t, art5d)
			} else {
				mustExist(t, art5d)
			}

			// DerivedData:
			mustNotExist(t, dd6d)
			if dc == limits.DiskSmall {
				mustNotExist(t, dd3d)
			} else {
				mustExist(t, dd3d)
			}

			// Gradle cache cap (8 GiB small vs 15 GiB normal):
			mustNotExist(t, gradleOldBC)
			if dc == limits.DiskSmall {
				mustNotExist(t, gradleEntries[0])
				mustNotExist(t, gradleEntries[1])
				mustExist(t, gradleEntries[2])
				mustExist(t, gradleEntries[3])
			} else {
				for _, ge := range gradleEntries {
					mustExist(t, ge)
				}
			}

			// SwiftPM, Cargo, Go, pnpm caps (4 GiB small vs 10 GiB normal):
			for _, k := range pkgKinds {
				if dc == limits.DiskSmall {
					mustNotExist(t, pkgOldest[k])
					mustExist(t, pkgNewest[k])
				} else {
					mustExist(t, pkgOldest[k])
					mustExist(t, pkgNewest[k])
				}
			}

			// Releases off-site offload (30d small vs 90d normal):
			mustNotExist(t, rel100d)
			if dc == limits.DiskSmall {
				mustNotExist(t, rel40d)
				if len(res.OffloadedReleases) != 2 {
					t.Fatalf("disk-small OffloadedReleases = %d, want 2", len(res.OffloadedReleases))
				}
			} else {
				mustExist(t, rel40d)
				if len(res.OffloadedReleases) != 1 {
					t.Fatalf("disk-normal OffloadedReleases = %d, want 1", len(res.OffloadedReleases))
				}
			}
			for _, off := range res.OffloadedReleases {
				if len(off.SHA256) != 64 {
					t.Fatalf("expected verified SHA-256 on offloaded release, got %+v", off)
				}
			}

			// Previews:
			mustExist(t, prevOpen)
			mustNotExist(t, prevClosed10d)
			if dc == limits.DiskSmall {
				mustNotExist(t, prevClosed4d)
			} else {
				mustExist(t, prevClosed4d)
			}

			// Service logs:
			mustExist(t, svcLive)
			if dc == limits.DiskSmall {
				mustNotExist(t, svcPlain10d)
				mustExist(t, svcPlain10d+".gz")
				mustNotExist(t, svcGz45d)
			} else {
				mustExist(t, svcPlain10d)
				mustExist(t, svcGz45d)
			}

			// Executor sessions & Hermes memories:
			mustExist(t, hermesMem)
			if dc == limits.DiskSmall {
				mustNotExist(t, sess20d)
			} else {
				mustExist(t, sess20d)
			}

			// Worktrees (merged +24h, idle 7d/30d, soft cap 12 on disk-small):
			mustNotExist(t, mergedWT)
			if dc == limits.DiskSmall {
				mustNotExist(t, wtIdle10d)
				mustNotExist(t, freshWTs[0])
				mustNotExist(t, freshWTs[1])
				for i := 2; i < len(freshWTs); i++ {
					mustExist(t, freshWTs[i])
				}
			} else {
				mustExist(t, wtIdle10d)
				for _, wt := range freshWTs {
					mustExist(t, wt)
				}
			}
		})
	}
}

// --- Test 2: Sparse-file disk fill crossing 70%, 80%, 85%, 90%, and 95% thresholds ---

func TestWP123_SparseFileDiskThresholds70_80_85_90_95(t *testing.T) {
	ctx := context.Background()
	hubRoot := t.TempDir()
	st := openTestStore(t, hubRoot)
	now := time.Date(2026, 12, 13, 4, 0, 0, 0, time.UTC)
	curNow := now

	const volumeCap uint64 = 256 * gib // 256 GiB simulated APFS data volume
	sampler := sparseVolumeSampler{root: hubRoot, capacity: volumeCap}

	// Plant a cleanable abandoned job workspace, a fresh Gradle cache (kept until Level 3),
	// a 10d build log (kept at Level 1/2 on disk-normal, deleted at Level 3 > 7d),
	// two non-release artifacts (latest 1 per project kept at Level 3), and a protected archive file.
	abandonedJob := filepath.Join(hubRoot, "work", "jobs", "job_stale")
	mustWriteFile(t, filepath.Join(abandonedJob, "a.o"), make([]byte, 1024), now.Add(-2*time.Hour))
	_ = os.Chtimes(abandonedJob, now.Add(-2*time.Hour), now.Add(-2*time.Hour))

	freshCache := filepath.Join(hubRoot, "caches", "gradle", "fresh-cache.dat")
	mustWriteFile(t, freshCache, make([]byte, 4096), now.Add(-2*time.Hour))

	log10d := filepath.Join(hubRoot, "logs", "builds", "job_10d.log")
	mustWriteFile(t, log10d, []byte("10 day old build log\n"), now.AddDate(0, 0, -10))

	artOlder := filepath.Join(hubRoot, "artifacts", "builds", "prj_1", "main", "b1.ipa")
	artLatest := filepath.Join(hubRoot, "artifacts", "builds", "prj_1", "main", "b2.ipa")
	mustWriteFile(t, artOlder, []byte("older"), now.Add(-4*time.Hour))
	mustWriteFile(t, artLatest, []byte("latest"), now.Add(-1*time.Hour))

	archiveFile := filepath.Join(hubRoot, "archive", "prj_1.git", "HEAD")
	mustWriteFile(t, archiveFile, []byte("ref: refs/heads/main\n"), now.AddDate(-5, 0, 0))

	// Sparse ballast file inside protected db/ so clean-up never removes our simulated fill ballast.
	ballastPath := filepath.Join(hubRoot, "db", "sim_volume_ballast.sparse")
	setFillPercent := func(pct float64) {
		bytes := int64(float64(volumeCap) * (pct / 100.0))
		mustWriteSparseFile(t, ballastPath, bytes, now)
	}

	var (
		holdBuildsCalls []bool
		holdWTCalls     []bool
		stopIntakeCalls []bool
		level3QueueHold []bool
	)
	alerts := &fakeAlertRaiser{}
	del, err := NewDeleter(DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}
	mgr, err := NewManager(ManagerOptions{
		Deleter:     del,
		Caps:        limits.For(limits.Lean, limits.DiskNormal),
		Store:       st,
		Alerts:      alerts,
		DiskSampler: sampler,
		DiskUsage: func(ctx context.Context) (float64, error) {
			s, serr := sampler.Sample(ctx, hubRoot)
			return s.UsedPercent(), serr
		},
		Now: func() time.Time { return curNow },
		ThresholdCallbacks: ThresholdCallbacks{
			HoldBuilds: func(_ context.Context, hold bool, _ string) error {
				holdBuildsCalls = append(holdBuildsCalls, hold)
				return nil
			},
			HoldWorktreeTurns: func(_ context.Context, hold bool, _ string) error {
				holdWTCalls = append(holdWTCalls, hold)
				return nil
			},
			StopIntake: func(_ context.Context, stop bool, _ string) error {
				stopIntakeCalls = append(stopIntakeCalls, stop)
				return nil
			},
			HoldQueueForLevel3: func(_ context.Context, hold bool) error {
				level3QueueHold = append(level3QueueHold, hold)
				return nil
			},
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Step 0: 60% -> Normal.
	setFillPercent(60)
	act, err := mgr.CheckDiskNow(ctx)
	if err != nil {
		t.Fatalf("CheckDiskNow(60%%): %v", err)
	}
	if act.ToLevel != disk.LevelNormal || act.CleanupTriggered != 0 || act.BuildsHeld || act.IntakeStopped {
		t.Fatalf("60%% action = %+v, want normal", act)
	}

	// Step 1: 72% -> Level 1 triggered; abandoned job cleaned; NO disk_threshold alert; builds not held.
	setFillPercent(72)
	act, err = mgr.CheckDiskNow(ctx)
	if err != nil {
		t.Fatalf("CheckDiskNow(72%%): %v", err)
	}
	if act.ToLevel != disk.Level1 || act.CleanupTriggered != Level1 || act.AlertRaised != "" || act.BuildsHeld {
		t.Fatalf("72%% action = %+v, want level 1 without alert/hold", act)
	}
	mustNotExist(t, abandonedJob)
	mustExist(t, freshCache)

	// Step 2: 82% -> Level 2 triggered + warning disk_threshold alert.
	setFillPercent(82)
	act, err = mgr.CheckDiskNow(ctx)
	if err != nil {
		t.Fatalf("CheckDiskNow(82%%): %v", err)
	}
	if act.ToLevel != disk.Level2 || act.CleanupTriggered != Level2 || act.AlertRaised != SeverityWarning || act.BuildsHeld {
		t.Fatalf("82%% action = %+v, want level 2 + warning alert", act)
	}
	mustExist(t, freshCache) // still fresh (< 14d) at Level 2

	// Step 3: 86% -> HoldBuilds(true) + warning alert; normal builds blocked, maintenance/P0 still allowed.
	setFillPercent(86)
	act, err = mgr.CheckDiskNow(ctx)
	if err != nil {
		t.Fatalf("CheckDiskNow(86%%): %v", err)
	}
	if act.ToLevel != disk.LevelHoldBuilds || !act.BuildsHeld || act.AlertRaised != SeverityWarning || act.IntakeStopped {
		t.Fatalf("86%% action = %+v, want hold_builds + warning alert", act)
	}
	if err := mgr.AllowBuildStart(false); !errors.Is(err, disk.ErrDiskGuard) {
		t.Fatalf("AllowBuildStart(normal) at 86%% = %v, want ErrDiskGuard", err)
	}
	if err := mgr.AllowBuildStart(true); err != nil {
		t.Fatalf("AllowBuildStart(maintenance/P0) at 86%% = %v, want nil", err)
	}

	// Step 4: 92% -> Level 3 emergency cleanup (holds queue during run) + HoldWorktreeTurns + critical alert!
	// Level 3 deletes fresh rebuildable caches, logs > 7d, and all artifacts except latest 1 per project;
	// ballast remains >= 80% so TargetUnmet triggers critical cleanup_failed alert too!
	setFillPercent(92)
	act, err = mgr.CheckDiskNow(ctx)
	if err != nil {
		t.Fatalf("CheckDiskNow(92%%): %v", err)
	}
	if act.ToLevel != disk.Level3 || act.CleanupTriggered != Level3 || !act.WorktreeTurnsHeld || act.AlertRaised != SeverityCritical || act.IntakeStopped {
		t.Fatalf("92%% action = %+v, want level 3 + worktree hold + critical alert", act)
	}
	if len(level3QueueHold) < 2 || !level3QueueHold[0] || level3QueueHold[1] {
		t.Fatalf("expected HoldQueueForLevel3(true, false), got %v", level3QueueHold)
	}
	mustNotExist(t, freshCache) // purged by Level 3
	mustNotExist(t, log10d)     // > 7d purged by Level 3
	mustNotExist(t, artOlder)   // only latest 1 per project survives Level 3
	mustExist(t, artLatest)
	mustExist(t, archiveFile) // NEVER deleted even at Level 3!
	if err := mgr.AllowTurnStart(true); !errors.Is(err, disk.ErrDiskGuard) {
		t.Fatalf("AllowTurnStart(writesWorktree) at 92%% = %v, want ErrDiskGuard", err)
	}
	if err := mgr.AllowTurnStart(false); err != nil {
		t.Fatalf("AllowTurnStart(chat/read) at 92%% = %v, want nil", err)
	}
	if act.RunResult == nil || !act.RunResult.TargetUnmet {
		t.Fatalf("expected Level 3 TargetUnmet=true when disk remains 92%%")
	}
	if len(alerts.RaisedByKind(AlertKindCleanupFailed)) == 0 {
		t.Fatalf("expected critical cleanup_failed alert when Level 3 target unmet")
	}

	// Step 5: 96% -> StopIntake(true) + P0 critical disk_threshold alert; ALL builds and turns blocked.
	setFillPercent(96)
	act, err = mgr.CheckDiskNow(ctx)
	if err != nil {
		t.Fatalf("CheckDiskNow(96%%): %v", err)
	}
	if act.ToLevel != disk.LevelStop || !act.IntakeStopped || act.AlertRaised != SeverityCritical {
		t.Fatalf("96%% action = %+v, want stop + critical alert", act)
	}
	if err := mgr.AllowBuildStart(true); !errors.Is(err, disk.ErrDiskGuard) {
		t.Fatalf("AllowBuildStart(P0) at 96%% = %v, want ErrDiskGuard", err)
	}
	if err := mgr.AllowTurnStart(false); !errors.Is(err, disk.ErrDiskGuard) {
		t.Fatalf("AllowTurnStart(read) at 96%% = %v, want ErrDiskGuard", err)
	}
	diskAlerts := alerts.RaisedByKind(AlertKindDiskThreshold)
	if len(diskAlerts) < 4 {
		t.Fatalf("expected >=4 disk_threshold alerts across 80/85/90/95%%, got %d: %+v", len(diskAlerts), diskAlerts)
	}
	if p0, _ := diskAlerts[len(diskAlerts)-1].Detail["p0"].(bool); !p0 {
		t.Fatalf("expected final 96%% disk_threshold alert to mark p0=true, got %+v", diskAlerts[len(diskAlerts)-1].Detail)
	}

	// Step 6: Recovery to 55% -> holds/stops released immediately; disk_threshold alert clears after 30 min cooldown.
	setFillPercent(55)
	act, err = mgr.CheckDiskNow(ctx)
	if err != nil {
		t.Fatalf("CheckDiskNow(55%% t0): %v", err)
	}
	if act.BuildsHeld || act.WorktreeTurnsHeld || act.IntakeStopped || act.AlertCleared {
		t.Fatalf("55%% immediate recovery = %+v, want holds released & alert pending 30m cooldown", act)
	}
	if len(holdBuildsCalls) != 2 || !holdBuildsCalls[0] || holdBuildsCalls[1] {
		t.Fatalf("holdBuildsCalls = %v, want [true, false]", holdBuildsCalls)
	}
	if len(holdWTCalls) != 2 || !holdWTCalls[0] || holdWTCalls[1] {
		t.Fatalf("holdWTCalls = %v, want [true, false]", holdWTCalls)
	}
	if len(stopIntakeCalls) != 2 || !stopIntakeCalls[0] || stopIntakeCalls[1] {
		t.Fatalf("stopIntakeCalls = %v, want [true, false]", stopIntakeCalls)
	}

	curNow = curNow.Add(15 * time.Minute)
	act, _ = mgr.CheckDiskNow(ctx)
	if act.AlertCleared {
		t.Fatalf("disk_threshold alert cleared too early at 15 min")
	}

	curNow = curNow.Add(20 * time.Minute) // total 35 min >= 30 min cooldown
	act, _ = mgr.CheckDiskNow(ctx)
	if !act.AlertCleared || alerts.ClearedCount(DedupeKeyDiskThreshold) != 1 {
		t.Fatalf("expected disk_threshold alert to clear after 30 min, act=%+v cleared=%d", act, alerts.ClearedCount(DedupeKeyDiskThreshold))
	}
}

// --- Test 3: Deny-list fortress surviving Level 1, Level 2, and Level 3 / Emergency ---

func TestWP123_DenyListFortressSurvivesLevel3AndEmergency(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git binary required: %v", err)
	}
	ctx := context.Background()
	hubRoot := t.TempDir()
	st := openTestStore(t, hubRoot)
	remoteDir := initBareRemoteWithSeedCommit(t)
	now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	tenYearsAgo := now.AddDate(-10, 0, 0)

	// Custom simulated mounted signer RAM disk + external devinfo cache path.
	fakeVolumesDir := t.TempDir()
	signerRAMDisk := filepath.Join(fakeVolumesDir, "guildsign-job_99")
	signerSecret := filepath.Join(signerRAMDisk, "cert.p12")
	mustWriteFile(t, signerSecret, []byte("decrypted-cert"), tenYearsAgo)

	extDevinfoDir := filepath.Join(t.TempDir(), "guild-devinfo")
	extDevinfoFile := filepath.Join(extDevinfoDir, "credentials.yaml")
	mustWriteFile(t, extDevinfoFile, []byte("team: T123\n"), tenYearsAgo)

	// Prove NewDeleter rejects /opt/guildhall or signer RAM disks as ExtraAllowedCacheRoots.
	if _, err := NewDeleter(DeleterOptions{
		HubRoot:                hubRoot,
		ExtraAllowedCacheRoots: []string{"/opt/guildhall"},
	}); err == nil {
		t.Fatal("NewDeleter accepted /opt/guildhall in ExtraAllowedCacheRoots, want error")
	}
	if _, err := NewDeleter(DeleterOptions{
		HubRoot:                hubRoot,
		SignerMountPrefixes:    []string{filepath.Join(fakeVolumesDir, "guildsign-")},
		ExtraAllowedCacheRoots: []string{signerRAMDisk},
	}); err == nil {
		t.Fatal("NewDeleter accepted signer RAM disk in ExtraAllowedCacheRoots, want error")
	}

	// Plant dirty, stashed, unpushed, and branch-locked worktrees + dirty private scratch folder.
	dirtyWT := filepath.Join(hubRoot, "worktrees", "wt-dirty")
	initCleanPushedGitWorktree(t, dirtyWT, remoteDir, tenYearsAgo)
	mustWriteFile(t, filepath.Join(dirtyWT, "uncommitted.txt"), []byte("wip"), tenYearsAgo)
	_ = os.Chtimes(dirtyWT, tenYearsAgo, tenYearsAgo)

	unpushedWT := filepath.Join(hubRoot, "worktrees", "wt-unpushed")
	initCleanPushedGitWorktree(t, unpushedWT, remoteDir, tenYearsAgo)
	mustWriteFile(t, filepath.Join(unpushedWT, "local.txt"), []byte("unpushed"), tenYearsAgo)
	cmd := exec.Command("git", "add", "local.txt")
	cmd.Dir = unpushedWT
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v %s", err, out)
	}
	cmd = exec.Command("git", "commit", "-m", "local only")
	cmd.Dir = unpushedWT
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e.com", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v %s", err, out)
	}
	_ = os.Chtimes(unpushedWT, tenYearsAgo, tenYearsAgo)

	lockedWT := filepath.Join(hubRoot, "worktrees", "wt-locked")
	initCleanPushedGitWorktree(t, lockedWT, remoteDir, tenYearsAgo)
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, status, repository_id, branch, worktree_path, created_at, updated_at)
			VALUES ('thr_locked', 'prj_1', 'shared', 'mem_1', 'active', 'rep_1', 'feat/locked', ?, ?, ?)`,
			lockedWT, tenYearsAgo.UnixMilli(), tenYearsAgo.UnixMilli()); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO lock (resource, holder_turn_id, holder_boot_id, holder_pid, fencing_token, lease_expires_at, heartbeat_at)
			VALUES ('branch:rep_1:feat/locked', 'trn_active', 'boot_1', 1234, 7, ?, ?)`,
			now.Add(60*time.Second).UnixMilli(), now.UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("seed locked worktree: %v", err)
	}

	dirtyScratch := filepath.Join(hubRoot, "scratch", "priv-dirty")
	initCleanPushedGitWorktree(t, dirtyScratch, remoteDir, tenYearsAgo)
	mustWriteFile(t, filepath.Join(dirtyScratch, "notes.txt"), []byte("private uncommitted"), tenYearsAgo)
	_ = os.Chtimes(dirtyScratch, tenYearsAgo, tenYearsAgo)

	activeJobWS := filepath.Join(hubRoot, "work", "jobs", "job_live")
	mustWriteFile(t, filepath.Join(activeJobWS, "live.o"), []byte("live"), tenYearsAgo)

	lockChecker := StoreBranchLockChecker{Store: st, Now: func() time.Time { return now }}
	met := &fakeMetrics{}
	aud := &fakeAudit{}
	del, err := NewDeleter(DeleterOptions{
		HubRoot:             hubRoot,
		SignerMountPrefixes: []string{filepath.Join(fakeVolumesDir, "guildsign-")},
		DevinfoCachePaths:   []string{extDevinfoDir},
		ActiveSet:           fakeActiveSet{active: []string{activeJobWS}},
		BranchLockChecker:   lockChecker,
		Metrics:             met,
		Audit:               aud,
	})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}

	// Plant 10-year-old files in EVERY denied subtree (v4 + v5 + v6).
	fortressFiles := []string{
		filepath.Join(hubRoot, "db", "guild.db-wal"),
		filepath.Join(hubRoot, "db", "guild.db-shm"),
		filepath.Join(hubRoot, "audit", "seg-0001.jsonl"),
		filepath.Join(hubRoot, "archive", "prj_1.git", "HEAD"),
		filepath.Join(hubRoot, "archive", "snapshots", "stage-2016.tar.zst"),
		filepath.Join(hubRoot, "secrets", "nodes-ca", "ca.key"),
		filepath.Join(hubRoot, "secrets", "nodes", "node-mac-1.key"),
		filepath.Join(hubRoot, "secrets", "archive", "deploy_ed25519"),
		filepath.Join(hubRoot, "secrets", "backup", "s3.token"),
		filepath.Join(hubRoot, "repos", "_devinfo", "credentials.yaml"),
		filepath.Join(hubRoot, "caches", "guild-devinfo", "checkout.yaml"),
		filepath.Join(hubRoot, "caches", "devinfo", "pin.yaml"),
		filepath.Join(hubRoot, "devinfo", "cache.yaml"),
		filepath.Join(hubRoot, "run", "signer", "job_1.json"),
		filepath.Join(hubRoot, "mnt", "nas-backup", "nightly.age"),
		filepath.Join(hubRoot, "run", "mnt", "bkt_1", "nightly.age"),
		filepath.Join(hubRoot, "backups", "nightly-2026-12-12", "manifest.json"),
		filepath.Join(hubRoot, "backups", "drills", "drl_01.json"),
		filepath.Join(hubRoot, "hermes", "memories", "core.md"),
		filepath.Join(hubRoot, "hermes", "skills", "deploy.md"),
		filepath.Join(hubRoot, "hermes", "config", "hermes.yaml"),
		signerSecret,
		extDevinfoFile,
		filepath.Join(dirtyWT, "uncommitted.txt"),
		filepath.Join(unpushedWT, "local.txt"),
		filepath.Join(lockedWT, "README.md"),
		filepath.Join(dirtyScratch, "notes.txt"),
		filepath.Join(activeJobWS, "live.o"),
	}
	for _, f := range fortressFiles {
		if _, err := os.Stat(f); errors.Is(err, os.ErrNotExist) {
			mustWriteFile(t, f, []byte("fortress"), tenYearsAgo)
		}
	}

	// Plant symlink escapes inside tmp/ and caches/gradle/ targeting archive, secrets, db WAL, /opt/guildhall, signer RAM disk.
	symlinks := map[string]string{
		filepath.Join(hubRoot, "tmp", "esc-archive"):              filepath.Join(hubRoot, "archive", "snapshots", "stage-2016.tar.zst"),
		filepath.Join(hubRoot, "tmp", "esc-db-wal"):               filepath.Join(hubRoot, "db", "guild.db-wal"),
		filepath.Join(hubRoot, "tmp", "esc-node-key"):             filepath.Join(hubRoot, "secrets", "nodes-ca", "ca.key"),
		filepath.Join(hubRoot, "tmp", "esc-opt"):                  "/opt/guildhall/bin/guild-signer",
		filepath.Join(hubRoot, "tmp", "esc-signer-disk"):          signerSecret,
		filepath.Join(hubRoot, "caches", "gradle", "esc-devinfo"): extDevinfoFile,
	}
	for link, target := range symlinks {
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("Symlink %s -> %s: %v", link, target, err)
		}
	}

	// Direct Deleter.Delete must refuse EVERY fortress file, /opt/guildhall, signer RAM disks, locked worktree, and symlink escape!
	directDeny := append(append([]string(nil), fortressFiles...),
		"/opt/guildhall",
		"/opt/guildhall/bin/guild-signer",
		"/opt/guildhall/handoff/job_1/out",
		"/Volumes/guildsign-job_1",
		"/Volumes/GuildSign-job_2",
		"/Volumes/guild-sign-job_3",
		signerRAMDisk,
		lockedWT,
		dirtyWT,
		unpushedWT,
		dirtyScratch,
	)
	for link := range symlinks {
		directDeny = append(directDeny, link)
	}
	for _, p := range directDeny {
		if err := del.Delete(ctx, p); !errors.Is(err, ErrDenied) {
			t.Fatalf("Deleter.Delete(%s) = %v, want ErrDenied", p, err)
		}
	}

	// Configure policy at MINIMUM possible retention (1 day everywhere) and run Levels 1, 2, AND 3!
	minPolicy := DefaultPolicy()
	minPolicy.Retention.BuildLogsFullDays = 1
	minPolicy.Retention.BuildLogsTrimmedDays = 1
	minPolicy.Retention.TestResultsDays = 1
	minPolicy.Retention.NonReleaseArtifactsDays = 1
	minPolicy.Retention.ReleaseArtifactsDays = 1
	minPolicy.Retention.PreviewAfterCloseDays = 1
	minPolicy.Retention.WorktreeAfterMergeHours = 1
	minPolicy.Retention.WorktreeIdleDays = 1
	minPolicy.Retention.ExecutorSessionsDays = 1
	minPolicy.Retention.ServiceLogs = ServiceLogYAML{PlainDays: 1, CompressedDays: 1}
	minPolicy.UnusedCacheDays = 1

	mgr, err := NewManager(ManagerOptions{
		Deleter:           del,
		Caps:              limits.For(limits.Lean, limits.DiskSmall),
		Policy:            &minPolicy,
		Store:             st,
		ActiveSet:         fakeActiveSet{active: []string{activeJobWS}},
		BranchLockChecker: lockChecker,
		Now:               func() time.Time { return now },
		Audit:             aud,
		Metrics:           met,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	for _, lvl := range []int{Level1, Level2, Level3} {
		res, err := mgr.Run(ctx, lvl, TriggerManual)
		if err != nil {
			t.Fatalf("Run(level %d): %v", lvl, err)
		}
		if len(res.Errors) != 0 {
			t.Fatalf("Run(level %d) unexpected errors: %v", lvl, res.Errors)
		}
	}

	// EVERY single fortress file MUST survive untouched after Levels 1, 2, AND 3!
	for _, f := range fortressFiles {
		mustExist(t, f)
	}
}

// --- Test 4: Simulators, Android AVDs, Homebrew hook, Blob GC, OpenFiles lsof, DB retention, Build cache guard ---

func TestWP123_Cleaners_Tools_BlobGC_OpenFiles_DBRetention(t *testing.T) {
	ctx := context.Background()
	hubRoot := t.TempDir()
	st := openTestStore(t, hubRoot)
	now := time.Date(2026, 12, 13, 3, 30, 0, 0, time.UTC)

	// 1. Setup blobs via real internal/blob.Store:
	//    - liveRefBlob (refs=1, 100d old) -> SURVIVES
	//    - snapshotBlob (class=snapshot, refs=0, 10y old) -> SURVIVES FOREVER (Q18)
	//    - jobLogRefBlob (refs=0, 100d old, referenced by build_job.log_blob) -> SURVIVES
	//    - freshUnrefBlob (refs=0, 2h old, < 24h grace) -> SURVIVES
	//    - expiredLogBlob (class=log, refs=0, 20d old) -> DELETED on disk-small (14d)
	//    - expiredArtBlob (class=artifact, refs=0, 5d old) -> DELETED on disk-small (3d)
	blobRoot := filepath.Join(hubRoot, "blobs")
	bStore, err := blob.Open(st, blob.Config{Root: blobRoot, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}
	putBlob := func(content, class string, refs int64, age time.Duration) string {
		meta, err := bStore.Put(ctx, strings.NewReader(content), blob.PutOptions{Class: class})
		if err != nil {
			t.Fatalf("blob.Put(%s): %v", class, err)
		}
		ts := now.Add(-age).UTC().UnixMilli()
		if err := st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `UPDATE blob SET refs = ?, created_at = ?, last_ref_at = ? WHERE sha256 = ?`,
				refs, ts, ts, meta.SHA256)
			return err
		}); err != nil {
			t.Fatalf("update blob age: %v", err)
		}
		return meta.SHA256
	}
	liveRefSHA := putBlob("live-ref-content", blob.ClassAttachment, 1, 100*24*time.Hour)
	snapSHA := putBlob("stage-snapshot-forever", blob.ClassSnapshot, 0, 10*365*24*time.Hour)
	jobRefSHA := putBlob("job-log-still-referenced", blob.ClassLog, 0, 100*24*time.Hour)
	freshUnrefSHA := putBlob("fresh-grace-blob", blob.ClassAttachment, 0, 2*time.Hour)
	expiredLogSHA := putBlob("expired-20d-log-blob", blob.ClassLog, 0, 20*24*time.Hour)
	expiredArtSHA := putBlob("expired-5d-artifact-blob", blob.ClassArtifact, 0, 5*24*time.Hour)

	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO build_job (id, kind, priority, state, enqueued_at, cmd, timeout_s, log_blob)
			VALUES ('job_ref', 'compile', 'normal', 'succeeded', ?, 'go test', 60, ?)`,
			now.UnixMilli(), jobRefSHA); err != nil {
			return err
		}
		// Seed member + client_error rows (10d old & 3d old) and messages (200d old & 30d old).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (id, feishu_open_id, name, status) VALUES ('mem_1', 'ou_1', 'Alice', 'active')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO client_error (id, member_id, platform, app_version, build, kind, stack_hash, stack, created_at)
			VALUES
				('cer_old', 'mem_1', 'macos', '1.0', '1', 'crash', 'h1', 'trace1', ?),
				('cer_new', 'mem_1', 'macos', '1.0', '1', 'crash', 'h2', 'trace2', ?)`,
			now.AddDate(0, 0, -10).UnixMilli(), now.AddDate(0, 0, -3).UnixMilli()); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			VALUES
				('msg_old', 'thr_1', 1, 'mem_1', 'c1', 'prompt', 'done', 'secret old prompt', ?),
				('msg_new', 'thr_1', 2, 'mem_1', 'c2', 'prompt', 'done', 'recent prompt', ?)`,
			now.AddDate(0, 0, -200).UnixMilli(), now.AddDate(0, 0, -30).UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("seed db rows: %v", err)
	}

	// 2. Plant open-file directory (protected by lsof +D) and running build job cache (protected at Level 1/2).
	openCacheDir := filepath.Join(hubRoot, "caches", "npm", "open-by-executor")
	cleanCacheDir := filepath.Join(hubRoot, "caches", "npm", "idle-clean")
	runningJobCache := filepath.Join(hubRoot, "caches", "cargo", "running-build-cache")
	mustWriteFile(t, filepath.Join(openCacheDir, "pkg.tgz"), make([]byte, 2048), now.AddDate(0, 0, -30))
	_ = os.Chtimes(openCacheDir, now.AddDate(0, 0, -30), now.AddDate(0, 0, -30))
	mustWriteFile(t, filepath.Join(cleanCacheDir, "old.tgz"), make([]byte, 2048), now.AddDate(0, 0, -30))
	_ = os.Chtimes(cleanCacheDir, now.AddDate(0, 0, -30), now.AddDate(0, 0, -30))
	mustWriteFile(t, filepath.Join(runningJobCache, "crate.rlib"), make([]byte, 2048), now.AddDate(0, 0, -30))
	_ = os.Chtimes(runningJobCache, now.AddDate(0, 0, -30), now.AddDate(0, 0, -30))

	// 3. Plant fake Android AVD dirs (one idle > 14d, one pinned by project, one fresh).
	avdRoot := filepath.Join(t.TempDir(), "avds")
	idleAVDPath := filepath.Join(avdRoot, "pixel_idle.avd")
	pinnedAVDPath := filepath.Join(avdRoot, "pixel_pinned.avd")
	freshAVDPath := filepath.Join(avdRoot, "pixel_fresh.avd")
	for p, mt := range map[string]time.Time{
		idleAVDPath:   now.AddDate(0, 0, -25),
		pinnedAVDPath: now.AddDate(0, 0, -25),
		freshAVDPath:  now.AddDate(0, 0, -2),
	} {
		mustWriteFile(t, filepath.Join(p, "config.ini"), []byte("avd=1"), mt)
		_ = os.Chtimes(p, mt, mt)
	}

	// 4. Mock CommandRunner for simctl, avdmanager, sdkmanager, and lsof.
	simDevicesJSON := `{
		"devices": {
			"com.apple.CoreSimulator.SimRuntime.iOS-26-0": [
				{"udid":"SIM-KEEP-RECENT","name":"iPhone 17","state":"Shutdown","isAvailable":true,"lastBootedAt":"2026-12-10T00:00:00Z"},
				{"udid":"SIM-DEL-IDLE","name":"iPhone 17 Clone 1","state":"Shutdown","isAvailable":true,"lastBootedAt":"2026-11-01T00:00:00Z"},
				{"udid":"SIM-BOOTED","name":"iPhone 17 Pro","state":"Booted","isAvailable":true,"lastBootedAt":"2026-10-01T00:00:00Z"}
			],
			"com.apple.CoreSimulator.SimRuntime.iOS-25-0": [
				{"udid":"SIM-WIN-KEEP","name":"iPhone Window","state":"Shutdown","isAvailable":true,"lastBootedAt":"2026-10-01T00:00:00Z"}
			]
		}
	}`
	simRuntimesJSON := `{
		"runtimes": [
			{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-26-0","name":"iOS 26.0","isAvailable":true},
			{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-18-0","name":"iOS 18.0","isAvailable":true}
		]
	}`
	avdListOut := fmt.Sprintf(`Available Android Virtual Devices:
    Name: pixel_idle
    Path: %s
  Target: Android 15
---------
    Name: pixel_pinned
    Path: %s
  Target: Android 15
---------
    Name: pixel_fresh
    Path: %s
  Target: Android 15
`, idleAVDPath, pinnedAVDPath, freshAVDPath)
	sdkListOut := "system-images;android-35;google_apis;arm64-v8a | 1 | Google APIs\nsystem-images;android-31;google_apis;arm64-v8a | 1 | Old Image\n"

	cmdRunner := &fakeCommandRunner{
		handler: func(_ context.Context, name string, args ...string) (CommandResult, error) {
			switch name {
			case "lsof":
				if len(args) == 2 && args[0] == "+D" && strings.HasSuffix(args[1], filepath.Join("caches", "npm", "open-by-executor")) {
					return CommandResult{Stdout: "node 1234 guildhall 5r REG pkg.tgz\n", ExitCode: 0}, nil
				}
				return CommandResult{ExitCode: 1}, errors.New("exit status 1")
			case "xcrun":
				joined := strings.Join(args, " ")
				switch joined {
				case "simctl delete unavailable":
					return CommandResult{}, nil
				case "simctl list devices --json":
					return CommandResult{Stdout: simDevicesJSON}, nil
				case "simctl list runtimes --json":
					return CommandResult{Stdout: simRuntimesJSON}, nil
				case "simctl delete SIM-DEL-IDLE":
					return CommandResult{}, nil
				default:
					return CommandResult{}, fmt.Errorf("unexpected xcrun call: %s", joined)
				}
			case "avdmanager":
				joined := strings.Join(args, " ")
				switch joined {
				case "list avd":
					return CommandResult{Stdout: avdListOut}, nil
				case "delete avd -n pixel_idle":
					return CommandResult{}, nil
				default:
					return CommandResult{}, fmt.Errorf("unexpected avdmanager call: %s", joined)
				}
			case "sdkmanager":
				return CommandResult{Stdout: sdkListOut}, nil
			default:
				return CommandResult{}, fmt.Errorf("unexpected cmd: %s %v", name, args)
			}
		},
	}

	brewTrigger := filepath.Join(hubRoot, "run", "brew-cleanup.trigger")
	settings := &fakeSettings{promptDays: 180, diagnosticsDays: 7} // §5.5: shortened from 90 -> 7!
	del, err := NewDeleter(DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}
	mgr, err := NewManager(ManagerOptions{
		Deleter:          del,
		Caps:             limits.For(limits.Lean, limits.DiskSmall),
		Store:            st,
		ActiveSet:        fakeActiveSet{jobCaches: []string{runningJobCache}},
		OpenFilesChecker: LsofOpenFilesChecker{Runner: cmdRunner, Timeout: 2 * time.Second},
		Settings:         settings,
		CommandRunner:    cmdRunner,
		HomebrewHook:     FileHomebrewHook{TriggerPath: brewTrigger, Now: func() time.Time { return now }},
		Toolchains: ProjectToolchains{
			UsedSimulatorRuntimes: map[string]bool{"com.apple.CoreSimulator.SimRuntime.iOS-26-0": true},
			ActiveWindowRuntime:   "com.apple.CoreSimulator.SimRuntime.iOS-25-0",
			UsedAndroidImages:     map[string]bool{"system-images;android-35;google_apis;arm64-v8a": true},
			ProjectAVDs:           map[string]bool{"pixel_pinned": true},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Run Level 2 (exercises all cleaners including simulators, AVDs, Homebrew hook, blob GC, open files, DB retention).
	res, err := mgr.RunLevel2(ctx, TriggerSchedule)
	if err != nil {
		t.Fatalf("RunLevel2: %v", err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("RunLevel2 errors: %v", res.Errors)
	}

	// Open-files & running build cache checks:
	mustExist(t, openCacheDir)
	mustNotExist(t, cleanCacheDir)
	mustExist(t, runningJobCache)
	if len(res.SkippedOpen) != 1 || !strings.HasSuffix(res.SkippedOpen[0], filepath.Join("caches", "npm", "open-by-executor")) {
		t.Fatalf("SkippedOpen = %v, want [open-by-executor]", res.SkippedOpen)
	}

	// Simulator, Android AVD, and Homebrew hook checks:
	if !res.Tools.UnavailableSimulatorsPruned {
		t.Fatalf("expected UnavailableSimulatorsPruned=true")
	}
	if len(res.Tools.DeletedSimulatorUDIDs) != 1 || res.Tools.DeletedSimulatorUDIDs[0] != "SIM-DEL-IDLE" {
		t.Fatalf("DeletedSimulatorUDIDs = %v, want [SIM-DEL-IDLE]", res.Tools.DeletedSimulatorUDIDs)
	}
	if len(res.Tools.DeletedAndroidAVDs) != 1 || res.Tools.DeletedAndroidAVDs[0] != "pixel_idle" {
		t.Fatalf("DeletedAndroidAVDs = %v, want [pixel_idle]", res.Tools.DeletedAndroidAVDs)
	}
	if !res.Tools.HomebrewTriggered {
		t.Fatalf("expected HomebrewTriggered=true")
	}
	trigData, err := os.ReadFile(brewTrigger)
	if err != nil || !strings.Contains(string(trigData), `"prune_days":14`) {
		t.Fatalf("brew trigger file = %q err=%v, want prune_days 14", string(trigData), err)
	}
	// Verify unreferenced simulator runtime & Android image are REPORTED (not deleted!).
	recJoined := strings.Join(res.Tools.AdminRecommendations, "\n")
	if !strings.Contains(recJoined, "iOS-18-0") || !strings.Contains(recJoined, "android-31") {
		t.Fatalf("expected unreferenced runtime & Android image in AdminRecommendations, got %v", res.Tools.AdminRecommendations)
	}

	// Blob GC checks:
	for _, keepSHA := range []string{liveRefSHA, snapSHA, jobRefSHA, freshUnrefSHA} {
		if _, err := bStore.Stat(ctx, keepSHA); err != nil {
			t.Fatalf("expected blob %s to survive GC, got %v", keepSHA, err)
		}
	}
	for _, goneSHA := range []string{expiredLogSHA, expiredArtSHA} {
		if _, err := bStore.Stat(ctx, goneSHA); !errors.Is(err, blob.ErrNotFound) {
			t.Fatalf("expected expired unreferenced blob %s to be GC'd, got %v", goneSHA, err)
		}
	}

	// DB retention checks (§5.5 diagnostics 90 -> 7d & prompt text 180d):
	if res.RetentionSweep.ClientErrorsDeleted != 1 || res.RetentionSweep.PromptsRedacted != 1 {
		t.Fatalf("RetentionSweep = %+v, want ClientErrorsDeleted=1 PromptsRedacted=1", res.RetentionSweep)
	}
	var ceCount int
	var oldMsgText, newMsgText *string
	if err := st.Read(ctx, func(rd *store.Reader) error {
		if err := rd.QueryRowContext(ctx, `SELECT COUNT(*) FROM client_error`).Scan(&ceCount); err != nil {
			return err
		}
		if err := rd.QueryRowContext(ctx, `SELECT text FROM message WHERE id = 'msg_old'`).Scan(&oldMsgText); err != nil {
			return err
		}
		return rd.QueryRowContext(ctx, `SELECT text FROM message WHERE id = 'msg_new'`).Scan(&newMsgText)
	}); err != nil {
		t.Fatalf("verify DB retention: %v", err)
	}
	if ceCount != 1 {
		t.Fatalf("remaining client_error count = %d, want 1 (only 3d-old row)", ceCount)
	}
	if oldMsgText != nil {
		t.Fatalf("expected msg_old.text to be NULL (redacted), got %q", *oldMsgText)
	}
	if newMsgText == nil || *newMsgText != "recent prompt" {
		t.Fatalf("expected msg_new.text preserved, got %v", newMsgText)
	}

	// Test LsofOpenFilesChecker timeout fails closed:
	timeoutChecker := LsofOpenFilesChecker{
		Timeout: 20 * time.Millisecond,
		Runner: &fakeCommandRunner{
			handler: func(ctx context.Context, _ string, _ ...string) (CommandResult, error) {
				<-ctx.Done()
				return CommandResult{ExitCode: -1}, ctx.Err()
			},
		},
	}
	open, err := timeoutChecker.HasOpenFiles(ctx, hubRoot)
	if err == nil || !open {
		t.Fatalf("expected timed-out lsof to fail closed (open=true, err!=nil), got open=%v err=%v", open, err)
	}

	// Test RunAfterJob deletes finished job workspace & trims project DerivedData over cap:
	finJobWS := filepath.Join(hubRoot, "work", "jobs", "job_done_42")
	mustWriteFile(t, filepath.Join(finJobWS, "out.bin"), make([]byte, 4096), now)
	ddOld := filepath.Join(hubRoot, "caches", "derived_data", "prj_x", "wt-old")
	ddNew := filepath.Join(hubRoot, "caches", "derived_data", "prj_x", "wt-new")
	mustWriteSparseFile(t, filepath.Join(ddOld, "a.o"), int64(5*gib), now.Add(-2*time.Hour))
	_ = os.Chtimes(ddOld, now.Add(-2*time.Hour), now.Add(-2*time.Hour))
	mustWriteSparseFile(t, filepath.Join(ddNew, "b.o"), int64(5*gib), now.Add(-1*time.Hour))
	_ = os.Chtimes(ddNew, now.Add(-1*time.Hour), now.Add(-1*time.Hour))
	postRes, err := mgr.RunAfterJob(ctx, "job_done_42", "prj_x")
	if err != nil || len(postRes.Errors) != 0 {
		t.Fatalf("RunAfterJob: res=%+v err=%v", postRes, err)
	}
	mustNotExist(t, finJobWS)
	mustNotExist(t, ddOld) // 10 GiB > 8 GiB disk-small per-project cap -> oldest evicted
	mustExist(t, ddNew)
}

// --- Test 5: Failed pass alert, P18 Storage reports, Policy versioning/audit, Metrics & Scheduler ---

func TestWP123_FailedPassAlert_P18Reports_PolicyAudit_Metrics_Scheduler(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git binary required: %v", err)
	}
	ctx := context.Background()
	hubRoot := t.TempDir()
	st := openTestStore(t, hubRoot)
	remoteDir := initBareRemoteWithSeedCommit(t)
	now := time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC)
	curNow := now

	// Plant folders for P18 DiskUsageReport, including a giant mounted target under $GH/mnt/ that MUST be skipped!
	mustWriteFile(t, filepath.Join(hubRoot, "archive", "prj_alpha.git", "pack.idx"), make([]byte, 12000), now)
	mustWriteFile(t, filepath.Join(hubRoot, "caches", "gradle", "big.jar"), make([]byte, 30000), now)
	mustWriteFile(t, filepath.Join(hubRoot, "artifacts", "builds", "prj_alpha", "main", "app.dmg"), make([]byte, 20000), now)
	mustWriteSparseFile(t, filepath.Join(hubRoot, "mnt", "nas_mount", "giant_offsite.age"), int64(50*gib), now)
	mustWriteSparseFile(t, filepath.Join(hubRoot, "run", "mnt", "bkt_1", "giant_offsite2.age"), int64(50*gib), now)

	// Plant a dirty worktree + clean worktree + thread metadata for P18 UnsavedWorktrees!
	dirtyWT := filepath.Join(hubRoot, "worktrees", "wt-p18-dirty")
	cleanWT := filepath.Join(hubRoot, "worktrees", "wt-p18-clean")
	initCleanPushedGitWorktree(t, dirtyWT, remoteDir, now.Add(-2*time.Hour))
	initCleanPushedGitWorktree(t, cleanWT, remoteDir, now.Add(-2*time.Hour))
	mustWriteFile(t, filepath.Join(dirtyWT, "wip.go"), []byte("package main\n"), now)
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, status, branch, worktree_path, created_at, updated_at)
			VALUES ('thr_p18', 'prj_alpha', 'shared', 'mem_dev', 'active', 'feat/p18', ?, ?, ?)`,
			dirtyWT, now.UnixMilli(), now.UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	// Plant a 40d release archive to trigger a simulated offload failure -> cleanup_failed alert!
	rel40d := filepath.Join(hubRoot, "artifacts", "releases", "prj_alpha", "v1.2.dmg")
	mustWriteFile(t, rel40d, []byte("release-payload"), now.AddDate(0, 0, -40))

	alerts := &fakeAlertRaiser{}
	aud := &fakeAudit{}
	notifier := &fakeThreadNotifier{}
	offloader := &fakeReleaseOffloader{failErr: errors.New("s3 target unreachable")}

	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_1", Profile: "lean", Version: "test"})
	rm, err := NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}
	del, err := NewDeleter(DeleterOptions{
		HubRoot: hubRoot,
		Audit:   aud,
		Metrics: rm,
	})
	if err != nil {
		t.Fatalf("NewDeleter: %v", err)
	}
	mgr, err := NewManager(ManagerOptions{
		Deleter:          del,
		Caps:             limits.For(limits.Lean, limits.DiskSmall),
		Store:            st,
		ReleaseOffloader: offloader,
		Alerts:           alerts,
		ThreadNotifier:   notifier,
		Audit:            aud,
		Metrics:          rm,
		Now:              func() time.Time { return curNow },
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// 1. Failing clean-up pass MUST NOT delete release AND MUST raise cleanup_failed alert!
	resFail, err := mgr.RunCleanup(ctx, Level1, "mem_admin")
	if err != nil {
		t.Fatalf("RunCleanup(fail): %v", err)
	}
	if len(resFail.Errors) == 0 {
		t.Fatalf("expected error from failing offloader, got none")
	}
	mustExist(t, rel40d) // failed offload NEVER deletes local release!
	cfAlerts := alerts.RaisedByKind(AlertKindCleanupFailed)
	if len(cfAlerts) != 1 || cfAlerts[0].Severity != SeverityWarning || cfAlerts[0].DedupeKey != DedupeKeyCleanupFailed {
		t.Fatalf("expected 1 warning cleanup_failed alert, got %+v", cfAlerts)
	}

	// Verify manual run audited with actor="mem_admin".
	foundManualAudit := false
	for _, ev := range aud.events {
		if ev.Action == AuditActionRun && ev.Actor == "mem_admin" && ev.Target == resFail.ID {
			foundManualAudit = true
		}
	}
	if !foundManualAudit {
		t.Fatalf("expected cleanup.run audit with actor mem_admin, got %+v", aud.events)
	}

	// 2. Next clean run succeeds (offloader now healthy) and CLEARS cleanup_failed alert!
	curNow = curNow.Add(5 * time.Minute)
	offloader.failErr = nil
	offloader.verifyOK = true
	resOK, err := mgr.RunCleanup(ctx, Level1, "mem_admin")
	if err != nil || len(resOK.Errors) != 0 {
		t.Fatalf("RunCleanup(ok): res=%+v err=%v", resOK, err)
	}
	mustNotExist(t, rel40d)
	if alerts.ClearedCount(DedupeKeyCleanupFailed) != 1 {
		t.Fatalf("expected cleanup_failed alert to clear on clean run, cleared=%d", alerts.ClearedCount(DedupeKeyCleanupFailed))
	}

	// Invalid level refused cleanly.
	if _, err := mgr.RunCleanup(ctx, 4, "mem_admin"); !errors.Is(err, ErrInvalidLevel) {
		t.Fatalf("RunCleanup(level 4) = %v, want ErrInvalidLevel", err)
	}

	// 3. P18 ListCleanupRuns pagination (2 runs newest-first).
	page1, token1, err := mgr.ListCleanupRuns(ctx, 1, "")
	if err != nil || len(page1) != 1 || page1[0].ID != resOK.ID || token1 == "" {
		t.Fatalf("ListCleanupRuns page 1 = %+v token=%q err=%v", page1, token1, err)
	}
	page2, token2, err := mgr.ListCleanupRuns(ctx, 1, token1)
	if err != nil || len(page2) != 1 || page2[0].ID != resFail.ID || len(page2[0].Errors) == 0 || token2 != "" {
		t.Fatalf("ListCleanupRuns page 2 = %+v token=%q err=%v", page2, token2, err)
	}

	// 4. P18 DiskUsageReport: largest folders, archive size, project usage, and ZERO descent into $GH/mnt/!
	rep, err := mgr.DiskUsageReport(ctx, 10)
	if err != nil {
		t.Fatalf("DiskUsageReport: %v", err)
	}
	if rep.DiskClass != limits.DiskSmall || rep.ArchiveBytes != 12000 {
		t.Fatalf("DiskUsageReport header mismatch: class=%s archive=%d", rep.DiskClass, rep.ArchiveBytes)
	}
	if rep.HubTotalBytes >= gib {
		t.Fatalf("DiskUsageReport descended into mounted target under mnt/! HubTotalBytes=%d", rep.HubTotalBytes)
	}
	if len(rep.LargestFolders) == 0 || rep.LargestFolders[0].SizeBytes < 30000 {
		t.Fatalf("LargestFolders = %+v, want caches >= 30000 first", rep.LargestFolders)
	}
	foundArchiveFolder := false
	for _, f := range rep.LargestFolders {
		if f.Path == "archive" && f.Protected {
			foundArchiveFolder = true
		}
		if strings.HasPrefix(f.Path, "mnt") || strings.Contains(f.Path, "nas_mount") {
			t.Fatalf("mounted backup target leaked into LargestFolders: %+v", f)
		}
	}
	if !foundArchiveFolder {
		t.Fatalf("expected protected archive folder in LargestFolders: %+v", rep.LargestFolders)
	}
	if len(rep.ProjectUsage) == 0 || rep.ProjectUsage[0].ProjectID != "prj_alpha" {
		t.Fatalf("ProjectUsage = %+v, want prj_alpha", rep.ProjectUsage)
	}

	// 5. P18 UnsavedWorktrees: reports dirty worktree with SQLite metadata, omits clean worktree!
	unsaved, err := mgr.UnsavedWorktrees(ctx)
	if err != nil {
		t.Fatalf("UnsavedWorktrees: %v", err)
	}
	if len(unsaved) != 1 {
		t.Fatalf("UnsavedWorktrees = %+v, want 1 dirty worktree", unsaved)
	}
	if unsaved[0].ThreadID != "thr_p18" || unsaved[0].ProjectID != "prj_alpha" || !unsaved[0].HasUncommitted {
		t.Fatalf("UnsavedWorktrees[0] = %+v, want thr_p18 / prj_alpha / HasUncommitted", unsaved[0])
	}

	// 6. P18 RetentionSummary: archive always kept forever.
	retSum := mgr.RetentionSummary(ctx)
	if !retSum.StageArchivesKeptForever || retSum.BuildLogsFullDays != 14 || retSum.ReleaseOffsiteAfterDays != 30 {
		t.Fatalf("RetentionSummary = %+v", retSum)
	}

	// 7. Policy versioning, archive refusal, conflict check, and dual audit (cleanup.policy_updated + setting.changed).
	polRec, err := mgr.GetCleanupPolicy(ctx)
	if err != nil || polRec.Version != 1 {
		t.Fatalf("GetCleanupPolicy = %+v err=%v", polRec, err)
	}
	if _, err := mgr.UpdateCleanupPolicy(ctx, "mem_admin", "retention:\n  archive_days: 30\n", 1); !errors.Is(err, ErrArchiveRetainedForever) {
		t.Fatalf("UpdateCleanupPolicy(archive) = %v, want ErrArchiveRetainedForever", err)
	}
	updatedYAML := strings.Replace(polRec.YAML, "unused_cache_days: 14", "unused_cache_days: 10", 1)
	if _, err := mgr.UpdateCleanupPolicy(ctx, "mem_admin", updatedYAML, 99); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("UpdateCleanupPolicy(stale version) = %v, want ErrVersionConflict", err)
	}
	polRec2, err := mgr.UpdateCleanupPolicy(ctx, "mem_admin", updatedYAML, 1)
	if err != nil || polRec2.Version != 2 || polRec2.Policy.UnusedCacheDays != 10 {
		t.Fatalf("UpdateCleanupPolicy = %+v err=%v", polRec2, err)
	}
	var gotPolicyAudit, gotSettingAudit bool
	for _, ev := range aud.events {
		if ev.Action == AuditActionPolicyUpdated && ev.Actor == "mem_admin" {
			gotPolicyAudit = true
		}
		if ev.Action == AuditActionSettingChange && ev.Actor == "mem_admin" && ev.Detail["old_value"] != nil && ev.Detail["new_value"] != nil {
			gotSettingAudit = true
		}
	}
	if !gotPolicyAudit || !gotSettingAudit {
		t.Fatalf("expected both cleanup.policy_updated (%v) and setting.changed (%v) audits", gotPolicyAudit, gotSettingAudit)
	}

	// 8. Prometheus metrics export check (C21 Observability).
	_ = del.Delete(ctx, filepath.Join(hubRoot, "archive", "prj_alpha.git", "pack.idx")) // trigger 1 refusal metric
	var promBuf bytes.Buffer
	if err := reg.WriteText(&promBuf); err != nil {
		t.Fatalf("reg.WriteText: %v", err)
	}
	promText := promBuf.String()
	for _, metricName := range []string{
		"guild_disk_used_ratio",
		"guild_cleanup_freed_bytes_total",
		"guild_cleanup_refusals_total",
		"guild_cache_bytes",
	} {
		if !strings.Contains(promText, metricName) {
			t.Fatalf("missing Prometheus metric %q in output:\n%s", metricName, promText)
		}
	}

	// 9. Scheduler handler registration check (C20/C21).
	schedReg := &fakeScheduleRegistrar{}
	if err := mgr.RegisterScheduledJobs(schedReg); err != nil {
		t.Fatalf("RegisterScheduledJobs: %v", err)
	}
	for _, jobName := range []string{
		scheduler.JobCleanupNightly,
		scheduler.JobCleanupSunday,
		scheduler.JobRetention,
		scheduler.JobDiagnosticsRetention,
		scheduler.JobDiskReport,
	} {
		if schedReg.handlers[jobName] == nil {
			t.Fatalf("expected scheduler handler registered for %s", jobName)
		}
	}
}
