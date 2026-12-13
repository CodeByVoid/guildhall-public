package git_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/git"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestMirrorCloneFetchDeduplicationLoopAndBundle(t *testing.T) {
	ctx := context.Background()

	// Wrap the real git binary so we can count exact `fetch` invocations and inject a small
	// delay during fetch to deterministically prove concurrent deduplication.
	countFile := filepath.Join(t.TempDir(), "fetch.count")
	wrapperGit := filepath.Join(t.TempDir(), "git-wrap.sh")
	realGit := mustFindRealGit(t)
	script := fmt.Sprintf(`#!/bin/sh
if [ "${1:-}" = "fetch" ]; then
  echo 1 >> %q
  sleep 0.12
fi
exec %q "$@"
`, countFile, realGit)
	if err := os.WriteFile(wrapperGit, []byte(script), 0o755); err != nil {
		t.Fatalf("write git wrapper: %v", err)
	}

	env := newTestEnv(t, limits.For(limits.Standard, limits.DiskNormal), func(o *git.Options) {
		o.GitBinary = wrapperGit
		o.FetchInterval = 40 * time.Millisecond
	})
	remote, initialSHA := initBareRemote(t, nil)

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_alpha",
		ProjectID:    "prj_alpha",
		ProjectSlug:  "alpha",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}

	wantBarePath := filepath.Join(env.hubRoot, "repos", "alpha.git")
	if repo.BarePath != wantBarePath {
		t.Fatalf("BarePath = %q, want %q", repo.BarePath, wantBarePath)
	}
	if repo.DefaultBranch != "main" {
		t.Fatalf("DefaultBranch = %q, want main", repo.DefaultBranch)
	}

	// Create a local thread worktree before fetching to confirm fetch NEVER prunes local gh/* branches.
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9LOCAL",
		ProjectID:    "prj_alpha",
		ProjectSlug:  "alpha",
		ThreadSlug:   "keep-local-branch",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	// Reset fetch counter after initial clone fetch.
	_ = os.Remove(countFile)

	// Push an upstream commit, then fire 6 concurrent Fetch(ctx, "prj_alpha") calls.
	sha2 := pushUpstreamCommit(t, remote, "hello.txt", "v2\n", "feat: upstream commit 2")

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- env.svc.Fetch(ctx, "prj_alpha")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Fetch failed: %v", err)
		}
	}

	// Deduplication: all 6 concurrent callers must share ONE `git fetch` invocation.
	rawCounts, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read fetch count: %v", err)
	}
	fetchInvocations := len(strings.Split(strings.TrimSpace(string(rawCounts)), "\n"))
	if fetchInvocations != 1 {
		t.Fatalf("expected exactly 1 deduplicated git fetch invocation, got %d", fetchInvocations)
	}

	// Mirror must now have sha2 at origin/main, AND local branch gh/alpha/keep-local-branch must still exist.
	gotOriginMain := strings.TrimSpace(mustRunGit(t, repo.BarePath, nil, "rev-parse", "refs/remotes/origin/main"))
	if gotOriginMain != sha2 {
		t.Fatalf("origin/main = %s, want %s", gotOriginMain, sha2)
	}
	if _, _, err := runGitCmd(repo.BarePath, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+wt.Branch); err != nil {
		t.Fatalf("local thread branch %s vanished after fetch: %v", wt.Branch, err)
	}

	// Periodic background fetch loop picks up commit 3 automatically.
	sha3 := pushUpstreamCommit(t, remote, "hello.txt", "v3\n", "feat: upstream commit 3")
	loopCtx, loopCancel := context.WithCancel(ctx)
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		env.svc.RunFetchLoop(loopCtx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got := strings.TrimSpace(mustRunGit(t, repo.BarePath, nil, "rev-parse", "refs/remotes/origin/main"))
		if got == sha3 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	loopCancel()
	<-loopDone

	if got := strings.TrimSpace(mustRunGit(t, repo.BarePath, nil, "rev-parse", "refs/remotes/origin/main")); got != sha3 {
		t.Fatalf("RunFetchLoop did not fetch sha3 (%s), got %s", sha3, got)
	}

	// Verify Bundle creates a valid git bundle for initialSHA under 2 GiB (R26).
	bundlePath := filepath.Join(env.hubRoot, "build", "bundles", "job_01.bundle")
	nBytes, err := env.svc.Bundle(ctx, repo.ID, initialSHA, bundlePath)
	if err != nil {
		t.Fatalf("Bundle: %v", err)
	}
	if nBytes <= 0 {
		t.Fatalf("expected non-empty bundle, got %d bytes", nBytes)
	}
	mustRunGit(t, repo.BarePath, nil, "bundle", "verify", bundlePath)
}

func TestWorktreeLifecycleBranchAndSafeTeardown(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	remote, initialSHA := initBareRemote(t, nil)
	seedMemberAndThread(t, env.store, "prj_web", "thr_01J9MAIN", "shared", "mem_mia", "ou_mia", "Mia Zhang", "mia@example.com")

	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_web",
		ProjectID:    "prj_web",
		ProjectSlug:  "web",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}

	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9MAIN",
		ProjectID:    "prj_web",
		ProjectSlug:  "web",
		ThreadSlug:   "Fix Login UI!",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}
	if wt.Branch != "gh/web/fix-login-ui" {
		t.Fatalf("Branch = %q, want gh/web/fix-login-ui", wt.Branch)
	}
	wantDir := filepath.Join(env.hubRoot, "worktrees", "web", "thr_01J9MAIN")
	if wt.Path != wantDir {
		t.Fatalf("Path = %q, want %q", wt.Path, wantDir)
	}

	// Idempotent EnsureWorktree for same thread returns identical Worktree.
	wtAgain, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9MAIN",
		ProjectID:    "prj_web",
		ProjectSlug:  "web",
		ThreadSlug:   "Fix Login UI!",
		RepositoryID: repo.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree idempotent: %v", err)
	}
	if wtAgain != wt || len(env.svc.ActiveWorktrees()) != 1 {
		t.Fatalf("expected idempotent reuse (active=1), got %+v active=%d", wtAgain, len(env.svc.ActiveWorktrees()))
	}

	// Verify SQLite thread row was updated with repository_id, branch, worktree_path.
	var dbRepo, dbBranch, dbPath string
	if err := env.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT repository_id, branch, worktree_path FROM thread WHERE id = ?`, wt.ThreadID).
			Scan(&dbRepo, &dbBranch, &dbPath)
	}); err != nil {
		t.Fatalf("read thread row: %v", err)
	}
	if dbRepo != repo.ID || dbBranch != wt.Branch || dbPath != wt.Path {
		t.Fatalf("thread DB mismatch: repo=%q branch=%q path=%q", dbRepo, dbBranch, dbPath)
	}

	// Make a commit in wt, then BranchWorktree from that commit.
	handle, err := env.svc.BeginTurnCommitContext(ctx, git.TurnCommitContext{
		TurnID:                "trn_01JABRANCH",
		ThreadID:              wt.ThreadID,
		ThreadSlug:            "fix-login-ui",
		RepositoryID:          repo.ID,
		Branch:                wt.Branch,
		WorktreePath:          wt.Path,
		InitiatorID:           "mem_mia",
		InitiatorName:         "Mia Zhang",
		InitiatorEmail:        "mia@example.com",
		InitiatorFeishuOpenID: "ou_mia",
		Backend:               "hermes/coder",
		Model:                 "claude-sonnet-4-6",
		FencingToken:          1,
	})
	if err != nil {
		t.Fatalf("BeginTurnCommitContext: %v", err)
	}
	writeWorktreeFile(t, wt.Path, "login.go", "package login\n")
	mustRunGit(t, wt.Path, handle.Env(), "add", "login.go")
	mustRunGit(t, wt.Path, handle.Env(), "commit", "-m", "feat: login")
	parentSHA := strings.TrimSpace(mustRunGit(t, wt.Path, nil, "rev-parse", "HEAD"))
	if parentSHA == initialSHA {
		t.Fatalf("expected new commit SHA")
	}

	childWT, err := env.svc.BranchWorktree(ctx, git.BranchWorktreeRequest{
		ThreadID:       "thr_01J9CHILD",
		ParentThreadID: wt.ThreadID,
		FromCommit:     parentSHA,
		ProjectID:      "prj_web",
		ProjectSlug:    "web",
		ThreadSlug:     "login-oauth",
		RepositoryID:   repo.ID,
	})
	if err != nil {
		t.Fatalf("BranchWorktree: %v", err)
	}
	childHEAD := strings.TrimSpace(mustRunGit(t, childWT.Path, nil, "rev-parse", "HEAD"))
	if childHEAD != parentSHA {
		t.Fatalf("child worktree HEAD = %s, want parentSHA %s", childHEAD, parentSHA)
	}

	// RemoveWorktree without Force MUST refuse a worktree with unpushed commits (Master Plan 12.7).
	if err := env.svc.RemoveWorktree(ctx, git.RemoveWorktreeRequest{ThreadID: wt.ThreadID, Force: false}); !errors.Is(err, git.ErrWorktreeDirty) {
		t.Fatalf("expected ErrWorktreeDirty on unpushed worktree without Force, got %v", err)
	}

	// RemoveWorktree with Force tears down cleanly and clears disk + SQLite.
	if err := env.svc.RemoveWorktree(ctx, git.RemoveWorktreeRequest{ThreadID: wt.ThreadID, Force: true, DeleteBranch: true}); err != nil {
		t.Fatalf("RemoveWorktree(Force=true): %v", err)
	}
	if _, err := os.Stat(wt.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected removed worktree dir %s to not exist, stat err=%v", wt.Path, err)
	}
	if len(env.svc.ActivePaths()) != 1 || env.svc.ActivePaths()[0] != childWT.Path {
		t.Fatalf("ActivePaths = %v, want [%s]", env.svc.ActivePaths(), childWT.Path)
	}
}

// TestWorktreeCapDiskSmall12FIFOQueue verifies limits.Caps.WorktreesActiveCap() == 12 on disk-small:
// excess callers wait in strict FIFO order with "Worktree limit reached" and unblock in FIFO order
// when worktrees are removed (Master Plan C10, Dev Plan §22 WP-107).
func TestWorktreeCapDiskSmall12FIFOQueue(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	if env.svc.WorktreeCap() != 12 {
		t.Fatalf("WorktreeCap on disk-small = %d, want 12", env.svc.WorktreeCap())
	}

	remote, _ := initBareRemote(t, nil)
	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_cap",
		ProjectID:    "prj_cap",
		ProjectSlug:  "cap",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}

	// Fill all 12 active slots.
	for i := 1; i <= 12; i++ {
		tid := fmt.Sprintf("thr_%02d", i)
		if _, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
			ThreadID:     tid,
			ProjectID:    "prj_cap",
			ProjectSlug:  "cap",
			ThreadSlug:   fmt.Sprintf("task-%02d", i),
			RepositoryID: repo.ID,
		}); err != nil {
			t.Fatalf("EnsureWorktree %s: %v", tid, err)
		}
	}
	if got := len(env.svc.ActiveWorktrees()); got != 12 {
		t.Fatalf("active worktrees = %d, want 12", got)
	}

	// Idempotent call for an already-active thread must NOT wait even when cap is full.
	if _, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01",
		ProjectID:    "prj_cap",
		ProjectSlug:  "cap",
		ThreadSlug:   "task-01",
		RepositoryID: repo.ID,
	}); err != nil {
		t.Fatalf("idempotent EnsureWorktree at cap failed: %v", err)
	}

	// Enqueue 13th and 14th callers sequentially; verify both report "Worktree limit reached"
	// with FIFO positions 1 and 2, and verify they unblock strictly in FIFO order (13 before 14).
	wait13 := make(chan git.WorktreeWaitInfo, 1)
	done13 := make(chan error, 1)
	go func() {
		_, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
			ThreadID:     "thr_13",
			ProjectID:    "prj_cap",
			ProjectSlug:  "cap",
			ThreadSlug:   "task-13",
			RepositoryID: repo.ID,
			OnWaiting:    func(info git.WorktreeWaitInfo) { wait13 <- info },
		})
		done13 <- err
	}()

	info13 := <-wait13
	if info13.Message != "Worktree limit reached" || info13.Reason != "disk" || info13.Active != 12 || info13.Cap != 12 || info13.Position != 1 {
		t.Fatalf("unexpected wait info for thr_13: %+v", info13)
	}

	wait14 := make(chan git.WorktreeWaitInfo, 1)
	done14 := make(chan error, 1)
	go func() {
		_, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
			ThreadID:     "thr_14",
			ProjectID:    "prj_cap",
			ProjectSlug:  "cap",
			ThreadSlug:   "task-14",
			RepositoryID: repo.ID,
			OnWaiting:    func(info git.WorktreeWaitInfo) { wait14 <- info },
		})
		done14 <- err
	}()

	info14 := <-wait14
	if info14.Message != "Worktree limit reached" || info14.Position != 2 {
		t.Fatalf("unexpected wait info for thr_14: %+v", info14)
	}

	// Cancel a 15th waiter via ctx timeout and verify error includes "Worktree limit reached".
	cancelCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	_, cerr := env.svc.EnsureWorktree(cancelCtx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_15",
		ProjectID:    "prj_cap",
		ProjectSlug:  "cap",
		ThreadSlug:   "task-15",
		RepositoryID: repo.ID,
	})
	if !errors.Is(cerr, context.DeadlineExceeded) || !strings.Contains(cerr.Error(), "Worktree limit reached") {
		t.Fatalf("expected deadline exceeded mentioning 'Worktree limit reached', got %v", cerr)
	}

	// Release thr_01 -> ONLY thr_13 (FIFO head) must unblock; thr_14 stays waiting.
	if err := env.svc.RemoveWorktree(ctx, git.RemoveWorktreeRequest{ThreadID: "thr_01", Force: true}); err != nil {
		t.Fatalf("RemoveWorktree thr_01: %v", err)
	}
	select {
	case err := <-done13:
		if err != nil {
			t.Fatalf("thr_13 failed after slot freed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for thr_13 to unblock")
	}
	select {
	case err := <-done14:
		t.Fatalf("thr_14 unblocked prematurely (FIFO violated), err=%v", err)
	case <-time.After(60 * time.Millisecond):
		// Expected: thr_14 is still waiting behind the 12-worktree cap.
	}

	// Release thr_02 -> thr_14 now unblocks.
	if err := env.svc.RemoveWorktree(ctx, git.RemoveWorktreeRequest{ThreadID: "thr_02", Force: true}); err != nil {
		t.Fatalf("RemoveWorktree thr_02: %v", err)
	}
	select {
	case err := <-done14:
		if err != nil {
			t.Fatalf("thr_14 failed after second slot freed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for thr_14 to unblock")
	}
	if got := len(env.svc.ActiveWorktrees()); got != 12 {
		t.Fatalf("active worktrees = %d, want 12", got)
	}
}

func TestWorktreeCapDiskNormalUnlimitedAndProfileClamps(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Standard, limits.DiskNormal), nil)
	if env.svc.WorktreeCap() != 0 {
		t.Fatalf("WorktreeCap on disk-normal = %d, want 0 (unlimited)", env.svc.WorktreeCap())
	}
	if env.svc.MaxProcs() != 2 {
		t.Fatalf("MaxProcs on standard = %d, want 2", env.svc.MaxProcs())
	}

	remote, _ := initBareRemote(t, nil)
	repo, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_unlim",
		ProjectID:    "prj_unlim",
		ProjectSlug:  "unlim",
		RemoteURL:    remote,
	})
	if err != nil {
		t.Fatalf("EnsureMirror: %v", err)
	}

	var waited atomic.Int32
	for i := 1; i <= 14; i++ {
		if _, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
			ThreadID:     fmt.Sprintf("thr_u%02d", i),
			ProjectID:    "prj_unlim",
			ProjectSlug:  "unlim",
			ThreadSlug:   fmt.Sprintf("u-%02d", i),
			RepositoryID: repo.ID,
			OnWaiting:    func(git.WorktreeWaitInfo) { waited.Add(1) },
		}); err != nil {
			t.Fatalf("EnsureWorktree %d: %v", i, err)
		}
	}
	if waited.Load() != 0 {
		t.Fatalf("unexpected wait on unlimited disk-normal: %d", waited.Load())
	}

	// Config overrides may lower caps, never raise them above profile (Dev Plan §0.2 item 17).
	envClamped := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), func(o *git.Options) {
		o.MaxProcs = 99
		o.WorktreeCapOverride = 99
	})
	if envClamped.svc.MaxProcs() != 1 {
		t.Fatalf("lean MaxProcs clamped = %d, want 1", envClamped.svc.MaxProcs())
	}
	if envClamped.svc.WorktreeCap() != 12 {
		t.Fatalf("disk-small WorktreeCap clamped = %d, want 12", envClamped.svc.WorktreeCap())
	}

	envLowered := newTestEnv(t, limits.For(limits.Plus, limits.DiskSmall), func(o *git.Options) {
		o.MaxProcs = 2
		o.WorktreeCapOverride = 4
	})
	if envLowered.svc.MaxProcs() != 2 {
		t.Fatalf("plus lowered MaxProcs = %d, want 2", envLowered.svc.MaxProcs())
	}
	if envLowered.svc.WorktreeCap() != 4 {
		t.Fatalf("disk-small lowered WorktreeCap = %d, want 4", envLowered.svc.WorktreeCap())
	}
}

func TestMultiRepoDisambiguationAndRestartReload(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t, limits.For(limits.Lean, limits.DiskSmall), nil)
	remote1, _ := initBareRemote(t, nil)
	remote2, _ := initBareRemote(t, nil)
	seedMemberAndThread(t, env.store, "prj_multi", "thr_01J9RELOAD", "shared", "mem_mia", "ou_mia", "Mia Zhang", "mia@example.com")

	r1, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_one",
		ProjectID:    "prj_multi",
		ProjectSlug:  "multi",
		RemoteURL:    remote1,
	})
	if err != nil {
		t.Fatalf("EnsureMirror r1: %v", err)
	}
	r2, err := env.svc.EnsureMirror(ctx, git.MirrorSpec{
		RepositoryID: "rep_two",
		ProjectID:    "prj_multi",
		ProjectSlug:  "multi",
		RemoteURL:    remote2,
	})
	if err != nil {
		t.Fatalf("EnsureMirror r2: %v", err)
	}
	if r1.BarePath == r2.BarePath {
		t.Fatalf("expected distinct bare mirror paths for multi-repo project, both got %q", r1.BarePath)
	}
	if !strings.HasSuffix(r1.BarePath, filepath.Join("repos", "multi.git")) {
		t.Fatalf("unexpected r1 BarePath: %q", r1.BarePath)
	}
	if !strings.HasSuffix(r2.BarePath, filepath.Join("repos", "multi", "rep_two.git")) {
		t.Fatalf("unexpected r2 BarePath: %q", r2.BarePath)
	}

	// Fetch by project ID fetches both mirrors.
	sha1 := pushUpstreamCommit(t, remote1, "a.txt", "1\n", "feat: r1")
	sha2 := pushUpstreamCommit(t, remote2, "b.txt", "2\n", "feat: r2")
	if err := env.svc.Fetch(ctx, "prj_multi"); err != nil {
		t.Fatalf("Fetch prj_multi: %v", err)
	}
	if got := strings.TrimSpace(mustRunGit(t, r1.BarePath, nil, "rev-parse", "refs/remotes/origin/main")); got != sha1 {
		t.Fatalf("r1 origin/main = %s, want %s", got, sha1)
	}
	if got := strings.TrimSpace(mustRunGit(t, r2.BarePath, nil, "rev-parse", "refs/remotes/origin/main")); got != sha2 {
		t.Fatalf("r2 origin/main = %s, want %s", got, sha2)
	}

	// Create a worktree tied to a seeded thread row, then construct a fresh Service instance
	// simulating a guildd restart and verify the active worktree is reloaded from SQLite.
	wt, err := env.svc.EnsureWorktree(ctx, git.EnsureWorktreeRequest{
		ThreadID:     "thr_01J9RELOAD",
		ProjectID:    "prj_multi",
		ProjectSlug:  "multi",
		ThreadSlug:   "reload-check",
		RepositoryID: r1.ID,
	})
	if err != nil {
		t.Fatalf("EnsureWorktree: %v", err)
	}

	svc2, err := git.New(git.Options{
		HubRoot: env.hubRoot,
		Store:   env.store,
		Caps:    limits.For(limits.Lean, limits.DiskSmall),
		Locks:   env.locks,
		Deleter: env.deleter,
	})
	if err != nil {
		t.Fatalf("git.New (restart): %v", err)
	}
	t.Cleanup(svc2.Close)

	reloaded := svc2.ActiveWorktrees()
	if len(reloaded) != 1 || reloaded[0].ThreadID != wt.ThreadID || reloaded[0].Path != wt.Path {
		t.Fatalf("reloaded ActiveWorktrees = %+v, want [%+v]", reloaded, wt)
	}
}

func mustFindRealGit(t *testing.T) string {
	t.Helper()
	out, _, err := runGitCmd("", nil, "--exec-path")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("locate git: %v", err)
	}
	// Resolve via PATH search cleanly using `which` semantics.
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		cand := filepath.Join(dir, "git")
		if info, statErr := os.Stat(cand); statErr == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
	}
	t.Fatalf("could not locate git binary on PATH")
	return ""
}
