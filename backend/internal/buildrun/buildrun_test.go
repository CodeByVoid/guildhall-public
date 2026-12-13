package buildrun_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=GuildTest",
		"GIT_AUTHOR_EMAIL=test@guildhall.local",
		"GIT_COMMITTER_NAME=GuildTest",
		"GIT_COMMITTER_EMAIL=test@guildhall.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestDetachedWorktreeCheckoutPatchAndTeardown(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	workRoot := filepath.Join(tmp, "hub")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}

	mustGit(t, repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/demo\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	origMain := `package main

import "fmt"

func main() { fmt.Println("original") }
`
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte(origMain), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	mustGit(t, repoDir, "add", "go.mod", "main.go")
	mustGit(t, repoDir, "commit", "-m", "initial")
	headSHA := mustGit(t, repoDir, "rev-parse", "HEAD")

	// Modify main.go in working tree to generate a real binary patch, then revert working tree.
	patchedMain := `package main

import "fmt"

func main() { fmt.Println("patched:" + extraGreeting()) }
`
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte(patchedMain), 0o644); err != nil {
		t.Fatalf("write patched main.go: %v", err)
	}
	patchCmd := exec.Command("git", "-C", repoDir, "diff", "--binary", "HEAD")
	patchBytes, err := patchCmd.Output()
	if err != nil {
		t.Fatalf("git diff: %v", err)
	}
	mustGit(t, repoDir, "checkout", "--", "main.go")

	// Set a secret env var in the parent process to verify buildrun strips it from the build env.
	t.Setenv("GUILDHALL_TURN_TOKEN", "secret-turn-token-must-not-leak")
	t.Setenv("OPENAI_API_KEY", "sk-secret-must-not-leak")

	execr, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot:         workRoot,
		LogBatchInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	outBin := filepath.Join(tmp, "demo-bin")
	var (
		mu       sync.Mutex
		chunks   []buildq.LogChunk
		running  bool
		logBytes bytes.Buffer
	)
	jobID := "job_wt_01"
	rep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:         jobID,
		Kind:          buildq.KindCompile,
		ResourceClass: buildq.ClassLight,
		Tool:          "go",
		Args:          []string{"build", "-v", "-o", outBin, "."},
		Cmd:           "go build -v -o " + outBin + " .",
		RepoPath:      repoDir,
		SrcCommit:     headSHA,
		Patch:         patchBytes,
		Untracked: []buildq.UntrackedFile{
			{
				Path: "extra.go",
				Mode: 0o644,
				Data: []byte("package main\nfunc extraGreeting() string { return \"untracked-ok\" }\n"),
			},
		},
		TimeoutS: 60,
	}, buildrun.ExecutionHooks{
		OnRunning: func(context.Context) error {
			mu.Lock()
			running = true
			mu.Unlock()
			return nil
		},
		OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
			mu.Lock()
			chunks = append(chunks, chunk)
			logBytes.Write(chunk.Data)
			mu.Unlock()
			return nil
		},
	})

	if rep.State != buildq.StateSucceeded || rep.ExitCode != 0 {
		t.Fatalf("Execute failed: %+v\nlogs:\n%s", rep, logBytes.String())
	}
	if !running {
		t.Fatalf("expected OnRunning callback to fire")
	}

	// Execute the built binary to prove both patch AND untracked file were compiled in the detached worktree.
	gotOut, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("run built binary: %v (%s)", err, string(gotOut))
	}
	if strings.TrimSpace(string(gotOut)) != "patched:untracked-ok" {
		t.Fatalf("built binary output = %q, want %q", strings.TrimSpace(string(gotOut)), "patched:untracked-ok")
	}

	// Verify detached worktree and job folder were cleanly torn down.
	jobDir := filepath.Join(workRoot, "build", "jobs", jobID)
	if _, err := os.Stat(jobDir); !os.IsNotExist(err) {
		t.Fatalf("expected job dir %s to be removed on teardown, stat err=%v", jobDir, err)
	}
	wtList := mustGit(t, repoDir, "worktree", "list", "--porcelain")
	if strings.Contains(wtList, jobID) {
		t.Fatalf("leaked detached worktree in git worktree list:\n%s", wtList)
	}

	// Verify chunks arrived with gapless seq 1..N.
	mu.Lock()
	for i, c := range chunks {
		if c.Seq != int64(i+1) {
			t.Fatalf("chunk[%d].Seq = %d, want %d", i, c.Seq, i+1)
		}
	}
	mu.Unlock()
}

func TestBadPatchPrepareFailedAndCleanTeardown(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	workRoot := filepath.Join(tmp, "hub")
	_ = os.MkdirAll(repoDir, 0o755)
	mustGit(t, repoDir, "init")
	_ = os.WriteFile(filepath.Join(repoDir, "a.txt"), []byte("hello\n"), 0o644)
	mustGit(t, repoDir, "add", "a.txt")
	mustGit(t, repoDir, "commit", "-m", "init")
	headSHA := mustGit(t, repoDir, "rev-parse", "HEAD")

	execr, err := buildrun.NewExecutor(buildrun.ExecutorConfig{WorkRoot: workRoot})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	jobID := "job_badpatch"
	rep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:     jobID,
		Kind:      buildq.KindCompile,
		Tool:      "go",
		Args:      []string{"version"},
		RepoPath:  repoDir,
		SrcCommit: headSHA,
		Patch:     []byte("this is not a valid git diff\n"),
		TimeoutS:  30,
	}, buildrun.ExecutionHooks{})

	if rep.State != buildq.StateFailed || rep.EndReason != buildq.EndReasonPrepareFailed {
		t.Fatalf("rep = %+v, want Failed/prepare_failed", rep)
	}
	jobDir := filepath.Join(workRoot, "build", "jobs", jobID)
	if _, err := os.Stat(jobDir); !os.IsNotExist(err) {
		t.Fatalf("job dir %s was not cleaned after prepare_failed", jobDir)
	}
}

func TestCleanEnvStripsSecretsAndTurnToken(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("GUILDHALL_TURN_TOKEN", "must-strip-turn")
	t.Setenv("ANTHROPIC_API_KEY", "must-strip-anthropic")

	execr, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot:         filepath.Join(tmp, "hub"),
		LogBatchInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	var out bytes.Buffer
	rep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:    "job_env",
		Kind:     buildq.KindCompile,
		Tool:     "/bin/sh",
		Args:     []string{"-c", "echo TURN=$GUILDHALL_TURN_TOKEN KEY=$ANTHROPIC_API_KEY"},
		WorkDir:  tmp,
		TimeoutS: 10,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, c buildq.LogChunk) error {
			out.Write(c.Data)
			return nil
		},
	})
	if rep.State != buildq.StateSucceeded || rep.ExitCode != 0 {
		t.Fatalf("env check job failed: %+v", rep)
	}
	if strings.TrimSpace(out.String()) != "TURN= KEY=" {
		t.Fatalf("leaked env in build job: %q", out.String())
	}
}

func TestLogBatcher200msAndOrdering(t *testing.T) {
	var (
		mu     sync.Mutex
		chunks []buildq.LogChunk
	)
	b := buildrun.NewLogBatcher(context.Background(), "job_logtest", 50*time.Millisecond, func(_ context.Context, c buildq.LogChunk) error {
		mu.Lock()
		chunks = append(chunks, c)
		mu.Unlock()
		return nil
	})

	outW := b.Writer("stdout")
	errW := b.Writer("stderr")
	_, _ = outW.Write([]byte("hello "))
	_, _ = outW.Write([]byte("world\n"))
	_, _ = errW.Write([]byte("warn line\n"))
	time.Sleep(80 * time.Millisecond)
	_, _ = outW.Write([]byte("done\n"))
	b.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(chunks) < 3 {
		t.Fatalf("expected >=3 chunks across stdout/stderr/timer, got %d", len(chunks))
	}
	var nextOff int64
	var combined strings.Builder
	for i, c := range chunks {
		if c.Seq != int64(i+1) {
			t.Fatalf("chunk[%d].Seq = %d, want %d", i, c.Seq, i+1)
		}
		if c.Offset != nextOff {
			t.Fatalf("chunk[%d].Offset = %d, want %d", i, c.Offset, nextOff)
		}
		nextOff += int64(len(c.Data))
		combined.Write(c.Data)
	}
	if combined.String() != "hello world\nwarn line\ndone\n" {
		t.Fatalf("combined = %q", combined.String())
	}
}

func TestRunnerCancelOverUnixSocket(t *testing.T) {
	dir := t.TempDir()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	sizes, _ := store.SizesForProfile(string(caps.Name()))
	st, err := store.Open(context.Background(), store.Options{Path: filepath.Join(dir, "guild.db")}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	q, err := buildq.New(context.Background(), buildq.Config{Caps: caps}, buildq.Deps{Store: st})
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	sockDir, err := os.MkdirTemp("/tmp", "ghbr-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "buildd.sock")

	ss, err := buildq.ListenUnix(sockPath, q)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close(context.Background()) })

	runner, err := buildrun.NewRunner(buildrun.RunnerConfig{
		SocketPath:        sockPath,
		PollTimeout:       2 * time.Second,
		HeartbeatInterval: 200 * time.Millisecond,
		Executor: buildrun.ExecutorConfig{
			WorkRoot:         filepath.Join(dir, "hub"),
			LogBatchInterval: 50 * time.Millisecond,
			CancelGrace:      500 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	runCtx, stopRunner := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- runner.Run(runCtx)
	}()
	t.Cleanup(func() {
		stopRunner()
		<-runDone
	})

	job, err := q.Submit(context.Background(), buildq.SubmitSpec{
		Kind:    buildq.KindCompile,
		Tool:    "/bin/sh",
		Args:    []string{"-c", "echo started; sleep 30"},
		WorkDir: dir,
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	// Wait until job enters Running.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := q.GetJob(context.Background(), job.ID)
		if cur != nil && cur.State == buildq.StateRunning {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Cancel running job -> runner kills process group and finishes Cancelled (exit 130).
	if _, err := q.Cancel(context.Background(), job.ID, "mem_1", "stop", ""); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := q.GetJob(context.Background(), job.ID)
		if cur != nil && cur.State == buildq.StateCancelled {
			if cur.ExitCode == nil || *cur.ExitCode != 130 {
				t.Fatalf("cancelled exit_code = %v, want 130", cur.ExitCode)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	cur, _ := q.GetJob(context.Background(), job.ID)
	t.Fatalf("job did not reach Cancelled in time; state=%v", cur)
}

func TestToolchainLockAndSelfExclusion(t *testing.T) {
	tmp := t.TempDir()
	realBin := filepath.Join(tmp, "real", "go")
	shimDir := filepath.Join(tmp, "shims")
	shimBin := filepath.Join(shimDir, "go")
	_ = os.MkdirAll(filepath.Dir(realBin), 0o755)
	_ = os.MkdirAll(shimDir, 0o755)
	_ = os.WriteFile(realBin, []byte("#!/bin/sh\necho real\n"), 0o755)
	_ = os.WriteFile(shimBin, []byte("#!/bin/sh\necho shim\n"), 0o755)

	// Map-form lockfile.
	lockPath := filepath.Join(tmp, "toolchains.lock.yaml")
	lockYAML := "version: 1\ntools:\n  go:\n    version: \"1.26.5\"\n    path: \"" + realBin + "\"\n"
	_ = os.WriteFile(lockPath, []byte(lockYAML), 0o644)

	got, err := buildrun.ResolveRealBinary("go", buildrun.ResolveOptions{
		LockPath:    lockPath,
		ExcludeDirs: []string{shimDir},
		SelfPath:    shimBin,
	})
	if err != nil || got != realBin {
		t.Fatalf("ResolveRealBinary from lockfile = (%q, %v), want %q", got, err, realBin)
	}

	// List-form lockfile.
	listLock, err := buildrun.ParseToolchainLock([]byte("toolchains:\n  - name: xcodebuild\n    path: \"" + realBin + "\"\n"))
	if err != nil {
		t.Fatalf("ParseToolchainLock list: %v", err)
	}
	if p, ok := listLock.Lookup("xcodebuild"); !ok || p != realBin {
		t.Fatalf("list lock lookup = (%q, %v), want %q", p, ok, realBin)
	}

	// Self-exclusion: if PATH puts shimDir first, ResolveRealBinary MUST skip shimBin and pick realBin!
	env := []string{"PATH=" + shimDir + string(os.PathListSeparator) + filepath.Dir(realBin)}
	gotFallback, err := buildrun.ResolveRealBinary("go", buildrun.ResolveOptions{
		ExcludeDirs: []string{shimDir},
		SelfPath:    shimBin,
		Env:         env,
	})
	if err != nil || gotFallback != realBin {
		t.Fatalf("ResolveRealBinary fallback = (%q, %v), want %q", gotFallback, err, realBin)
	}

	// FilterShimPATH strips shims dir.
	filtered := buildrun.FilterShimPATH(shimDir + string(os.PathListSeparator) + "/usr/bin")
	if strings.Contains(filtered, shimDir) || !strings.Contains(filtered, "/usr/bin") {
		t.Fatalf("FilterShimPATH = %q", filtered)
	}
}
