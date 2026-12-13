package main

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestClassifyShimCommand(t *testing.T) {
	cases := []struct {
		tool   string
		args   []string
		action shimAction
		kind   buildq.Kind
	}{
		{"go", []string{"build", "./..."}, actionJob, buildq.KindCompile},
		{"go", []string{"install", "./cmd/foo"}, actionJob, buildq.KindCompile},
		{"go", []string{"test", "./..."}, actionJob, buildq.KindTest},
		{"go", []string{"version"}, actionPassthrough, ""},
		{"go", []string{"env", "GOPATH"}, actionPassthrough, ""},
		{"go", []string{"list", "./..."}, actionPassthrough, ""},
		{"go", []string{"mod", "tidy"}, actionPassthrough, ""},
		{"go", nil, actionPassthrough, ""},
		{"xcodebuild", []string{"-version"}, actionPassthrough, ""},
		{"xcodebuild", []string{"-showsdks"}, actionPassthrough, ""},
		{"xcodebuild", []string{"build", "-scheme", "GuildHall"}, actionJob, buildq.KindCompile},
		{"xcodebuild", []string{"clean", "build", "-scheme", "GuildHall"}, actionJob, buildq.KindCompile},
		{"xcodebuild", []string{"test", "-scheme", "GuildHall"}, actionJob, buildq.KindTest},
		{"xcodebuild", []string{"archive", "-scheme", "GuildHall"}, actionJob, buildq.KindPackage},
		{"guild", []string{"build", "status", "job_123"}, actionGuildCLI, ""},
	}
	for _, tc := range cases {
		gotAct, gotKind := classifyShimCommand(tc.tool, tc.args)
		if gotAct != tc.action || gotKind != tc.kind {
			t.Errorf("classifyShimCommand(%q, %v) = (%v, %q), want (%v, %q)",
				tc.tool, tc.args, gotAct, gotKind, tc.action, tc.kind)
		}
	}
}

func TestShimUnreachableExits69AndPassthroughWorks(t *testing.T) {
	tmp := t.TempDir()
	shimBin := filepath.Join(tmp, "bin", "guild-shim")
	buildBinary(t, ".", shimBin)

	shimDir := filepath.Join(tmp, "shims")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatalf("mkdir shims: %v", err)
	}
	goSymlink := filepath.Join(shimDir, "go")
	if err := os.Symlink(shimBin, goSymlink); err != nil {
		t.Fatalf("symlink go: %v", err)
	}

	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("lookpath go: %v", err)
	}
	lockPath := filepath.Join(tmp, "toolchains.lock.yaml")
	if err := os.WriteFile(lockPath, []byte("version: 1\ntools:\n  go:\n    path: \""+realGo+"\"\n"), 0o644); err != nil {
		t.Fatalf("write lockfile: %v", err)
	}

	missingSock := filepath.Join(tmp, "does-not-exist.sock")
	baseEnv := append(os.Environ(),
		"GUILDHALL_BUILD_SOCKET="+missingSock,
		"GUILDHALL_TOOLCHAINS_LOCK="+lockPath,
		"GUILDHALL_SHIM_DIR="+shimDir,
		"GUILDHALL_TURN_TOKEN=ght1.dummy.token",
	)

	// 1. `go version` MUST pass through directly to the real `go` binary even when guildd is unreachable!
	verCmd := exec.Command(goSymlink, "version")
	verCmd.Env = baseEnv
	verOut, err := verCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go version passthrough failed: %v\n%s", err, string(verOut))
	}
	if !strings.Contains(string(verOut), "go version go") {
		t.Fatalf("go version unexpected output: %q", string(verOut))
	}

	// 2. `go build` MUST fail with exit code 69 (EX_UNAVAILABLE) and a clear message, never falling back!
	buildCmd := exec.Command(goSymlink, "build", "./...")
	buildCmd.Dir = tmp
	buildCmd.Env = baseEnv
	var buildOut, buildErr bytes.Buffer
	buildCmd.Stdout = &buildOut
	buildCmd.Stderr = &buildErr
	err = buildCmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected ExitError 69 when guildd unreachable, got err=%v out=%q err=%q", err, buildOut.String(), buildErr.String())
	}
	if exitErr.ExitCode() != 69 {
		t.Fatalf("unreachable exit code = %d, want 69; stderr=%q", exitErr.ExitCode(), buildErr.String())
	}
	if !strings.Contains(strings.ToLower(buildErr.String()), "unreachable") {
		t.Fatalf("expected clear unreachable message on stderr, got: %q", buildErr.String())
	}
}

func TestShimToolFlagAndNonZeroBuildExitCode(t *testing.T) {
	tmp := t.TempDir()
	shimBin := filepath.Join(tmp, "bin", "guild-shim")
	builddBin := filepath.Join(tmp, "bin", "guild-buildd")
	buildBinary(t, ".", shimBin)
	buildBinary(t, "../guild-buildd", builddBin)

	sockBase, err := os.MkdirTemp("/tmp", "ghsh-nz-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockPath := filepath.Join(sockBase, "run", "buildd.sock")

	q, _, tm := startTestBuildq(t, filepath.Join(tmp, "hub"), sockPath)
	_ = q
	stopBuildd := startBuilddProcess(t, builddBin, sockPath, filepath.Join(tmp, "hub"), "")
	defer stopBuildd()

	tok, err := tm.Issue(buildq.TurnClaims{TurnID: "trn_fail", ThreadID: "thr_fail", InitiatorID: "mem_1"})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	// Create a broken Go package so `go build` fails with non-zero exit code.
	badPkg := filepath.Join(tmp, "badpkg")
	_ = os.MkdirAll(badPkg, 0o755)
	_ = os.WriteFile(filepath.Join(badPkg, "go.mod"), []byte("module example.com/bad\n\ngo 1.26\n"), 0o644)
	_ = os.WriteFile(filepath.Join(badPkg, "main.go"), []byte("package main\nfunc main() { undefinedSymbol() }\n"), 0o644)

	// Invoke guild-shim directly using `--tool go` flag.
	cmd := exec.Command(shimBin, "--tool", "go", "--socket", sockPath, "build", ".")
	cmd.Dir = badPkg
	cmd.Env = append(os.Environ(), "GUILDHALL_TURN_TOKEN="+tok)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()

	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
		t.Fatalf("expected non-zero exit code for broken go build, got err=%v", err)
	}
	combined := outBuf.String() + errBuf.String()
	if !strings.Contains(combined, "undefinedSymbol") {
		t.Fatalf("expected compiler error streamed to shim output, got:\n%s", combined)
	}
}

// TestWP022AcceptanceConcurrentGoBuildsSerializesAndPrintsPosition2 exercises the full
// WP-022 acceptance criteria end-to-end with real compiled `guild-shim` (symlinked as `go`),
// real `buildq` (SQLite + Unix domain socket mode 0600 + turn-token auth), real compiled
// `guild-buildd` (detached git worktree checkout + 200 ms log streaming + clean teardown),
// and two concurrent real `go build` invocations.
func TestWP022AcceptanceConcurrentGoBuildsSerializesAndPrintsPosition2(t *testing.T) {
	tmp := t.TempDir()
	hubRoot := filepath.Join(tmp, "hub")
	shimBin := filepath.Join(tmp, "bin", "guild-shim")
	builddBin := filepath.Join(tmp, "bin", "guild-buildd")
	buildBinary(t, ".", shimBin)
	buildBinary(t, "../guild-buildd", builddBin)

	// Create symlink `go -> guild-shim` inside shims/ directory.
	shimDir := filepath.Join(tmp, "shims")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatalf("mkdir shims: %v", err)
	}
	goShim := filepath.Join(shimDir, "go")
	if err := os.Symlink(shimBin, goShim); err != nil {
		t.Fatalf("symlink go: %v", err)
	}

	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("lookpath go: %v", err)
	}

	// Barrier & overlap detector wrapper pointed to by ops/toolchains.lock.yaml so:
	//  - Job 1 signals `job1.started` and waits for `job1.release` (so Job 2 deterministically queues at position 2),
	//  - Any concurrent execution of two `go build` invocations immediately fails via atomic mkdir lock,
	//  - Every build records START/END lines to trace.log and executes the REAL `go build`.
	syncDir := filepath.Join(tmp, "sync")
	_ = os.MkdirAll(syncDir, 0o755)
	traceFile := filepath.Join(syncDir, "trace.log")
	activeLock := filepath.Join(syncDir, "active.lock")
	job1Started := filepath.Join(syncDir, "job1.started")
	job1Release := filepath.Join(syncDir, "job1.release")

	wrapperPath := filepath.Join(tmp, "real-tools", "go")
	_ = os.MkdirAll(filepath.Dir(wrapperPath), 0o755)
	wrapperScript := `#!/bin/sh
set -eu
REAL_GO="` + realGo + `"
if [ "${1:-}" != "build" ]; then
  exec "$REAL_GO" "$@"
fi

TAG="unknown"
for arg in "$@"; do
  case "$arg" in
    *app1*) TAG="app1" ;;
    *app2*) TAG="app2" ;;
  esac
done

if ! mkdir "` + activeLock + `" 2>/dev/null; then
  echo "CONCURRENT_OVERLAP_DETECTED:$TAG" >> "` + traceFile + `"
  echo "ERROR: concurrent build overlap detected for $TAG" >&2
  exit 99
fi
trap 'rmdir "` + activeLock + `" 2>/dev/null || true' EXIT

echo "START:$TAG" >> "` + traceFile + `"
echo "building $TAG via real go"

if [ "$TAG" = "app1" ]; then
  touch "` + job1Started + `"
  i=0
  while [ ! -f "` + job1Release + `" ] && [ "$i" -lt 200 ]; do
    sleep 0.02
    i=$((i + 1))
  done
fi

"$REAL_GO" "$@"
RC=$?
echo "END:$TAG" >> "` + traceFile + `"
exit $RC
`
	if err := os.WriteFile(wrapperPath, []byte(wrapperScript), 0o755); err != nil {
		t.Fatalf("write go wrapper: %v", err)
	}

	lockPath := filepath.Join(hubRoot, "ops", "toolchains.lock.yaml")
	_ = os.MkdirAll(filepath.Dir(lockPath), 0o755)
	lockYAML := "version: 1\ntools:\n  go:\n    version: \"1.26\"\n    path: \"" + wrapperPath + "\"\n"
	if err := os.WriteFile(lockPath, []byte(lockYAML), 0o644); err != nil {
		t.Fatalf("write toolchains.lock.yaml: %v", err)
	}

	// Create a real temp git repository with two Go main packages (`./cmd/app1` and `./cmd/app2`).
	repoDir := filepath.Join(tmp, "repo")
	_ = os.MkdirAll(filepath.Join(repoDir, "cmd", "app1"), 0o755)
	_ = os.MkdirAll(filepath.Join(repoDir, "cmd", "app2"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/wp022accept\n\ngo 1.26\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "cmd", "app1", "main.go"), []byte("package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"app1-ok\") }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "cmd", "app2", "main.go"), []byte("package main\nimport \"fmt\"\nfunc main() { fmt.Println(\"app2-ok\") }\n"), 0o644)
	mustGit(t, repoDir, "init")
	mustGit(t, repoDir, "add", ".")
	mustGit(t, repoDir, "commit", "-m", "initial commit")

	// Start real buildq + mode-0600 Unix domain socket + real guild-buildd process.
	sockBase, err := os.MkdirTemp("/tmp", "ghacc-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockPath := filepath.Join(sockBase, "run", "buildd.sock")

	q, _, tm := startTestBuildq(t, hubRoot, sockPath)
	stopBuildd := startBuilddProcess(t, builddBin, sockPath, hubRoot, lockPath)
	defer stopBuildd()

	tok1, err := tm.Issue(buildq.TurnClaims{TurnID: "trn_1", ThreadID: "thr_1", ProjectID: "prj_1", InitiatorID: "mem_1"})
	if err != nil {
		t.Fatalf("issue tok1: %v", err)
	}
	tok2, err := tm.Issue(buildq.TurnClaims{TurnID: "trn_2", ThreadID: "thr_2", ProjectID: "prj_1", InitiatorID: "mem_2"})
	if err != nil {
		t.Fatalf("issue tok2: %v", err)
	}

	outDir := filepath.Join(tmp, "out")
	_ = os.MkdirAll(outDir, 0o755)
	bin1 := filepath.Join(outDir, "app1")
	bin2 := filepath.Join(outDir, "app2")

	type shellResult struct {
		exitCode int
		stdout   string
		stderr   string
		err      error
	}

	runGoBuild := func(tok, outPath, pkg string) shellResult {
		cmd := exec.Command(goShim, "build", "-v", "-o", outPath, pkg)
		cmd.Dir = repoDir
		cmd.Env = append(os.Environ(),
			"GUILDHALL_BUILD_SOCKET="+sockPath,
			"GUILDHALL_TOOLCHAINS_LOCK="+lockPath,
			"GUILDHALL_SHIM_DIR="+shimDir,
			"GUILDHALL_TURN_TOKEN="+tok,
		)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		rc := 0
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			rc = exitErr.ExitCode()
		} else if err != nil {
			rc = -1
		}
		return shellResult{exitCode: rc, stdout: outBuf.String(), stderr: errBuf.String(), err: err}
	}

	var (
		wg   sync.WaitGroup
		res1 shellResult
		res2 shellResult
	)

	// Launch Shell 1 (`go build` for app1).
	wg.Add(1)
	go func() {
		defer wg.Done()
		res1 = runGoBuild(tok1, bin1, "./cmd/app1")
	}()

	// Wait deterministically until Job 1 is actively executing inside guild-buildd.
	waitForFile(t, job1Started, 10*time.Second)

	// Launch Shell 2 concurrently (`go build` for app2) while Job 1 holds the sole hub slot!
	wg.Add(1)
	go func() {
		defer wg.Done()
		res2 = runGoBuild(tok2, bin2, "./cmd/app2")
	}()

	// Wait until Job 2 is recorded in the queue behind Job 1, then release Job 1.
	deadline := time.Now().Add(10 * time.Second)
	queuedTwo := false
	for time.Now().Before(deadline) {
		jobs, _, _ := q.ListQueue(context.Background(), buildq.ListOptions{})
		if len(jobs) >= 2 {
			queuedTwo = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !queuedTwo {
		_ = os.WriteFile(job1Release, []byte("go\n"), 0o644)
		t.Fatalf("Job 2 did not enqueue behind running Job 1 in time")
	}
	if err := os.WriteFile(job1Release, []byte("go\n"), 0o644); err != nil {
		t.Fatalf("release job1: %v", err)
	}

	wg.Wait()

	// 1. Both shells must exit 0 with streamed logs!
	if res1.exitCode != 0 {
		t.Fatalf("Shell 1 failed (exit %d, err=%v)\nstdout:\n%s\nstderr:\n%s", res1.exitCode, res1.err, res1.stdout, res1.stderr)
	}
	if res2.exitCode != 0 {
		t.Fatalf("Shell 2 failed (exit %d, err=%v)\nstdout:\n%s\nstderr:\n%s", res2.exitCode, res2.err, res2.stdout, res2.stderr)
	}
	if !strings.Contains(res1.stdout, "building app1 via real go") {
		t.Fatalf("Shell 1 missing streamed log output; stdout=%q stderr=%q", res1.stdout, res1.stderr)
	}
	if !strings.Contains(res2.stdout, "building app2 via real go") {
		t.Fatalf("Shell 2 missing streamed log output; stdout=%q stderr=%q", res2.stdout, res2.stderr)
	}

	// 2. Shell 2 MUST print `Guild Hall: queued compile job <id> (position 2 ...)` on stderr!
	wantRe := regexp.MustCompile(`Guild Hall: queued compile job job_[0-9A-Z]+ \(position 2\b`)
	if !wantRe.MatchString(res2.stderr) {
		t.Fatalf("Shell 2 stderr did not print position 2 queued line:\n%s", res2.stderr)
	}

	// 3. Strictly serial execution (zero overlap): START:app1 -> END:app1 -> START:app2 -> END:app2!
	traceRaw, err := os.ReadFile(traceFile)
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	lines := strings.Fields(strings.TrimSpace(string(traceRaw)))
	wantTrace := []string{"START:app1", "END:app1", "START:app2", "END:app2"}
	if strings.Join(lines, ",") != strings.Join(wantTrace, ",") {
		t.Fatalf("execution trace = %v, want strictly serial %v", lines, wantTrace)
	}

	// 4. Both compiled Go binaries execute and print their expected output!
	out1, err := exec.Command(bin1).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out1)) != "app1-ok" {
		t.Fatalf("run app1 = (%q, %v), want app1-ok", string(out1), err)
	}
	out2, err := exec.Command(bin2).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out2)) != "app2-ok" {
		t.Fatalf("run app2 = (%q, %v), want app2-ok", string(out2), err)
	}

	// 5. Detached git worktrees were cleanly torn down after both builds!
	wtList := mustGit(t, repoDir, "worktree", "list", "--porcelain")
	if strings.Contains(wtList, "job_") {
		t.Fatalf("leaked detached git worktree:\n%s", wtList)
	}

	// 6. Both jobs persisted in SQLite with resource_class=light, route=hub, ran_on=hub, log_blob set!
	recent, _, err := q.ListQueue(context.Background(), buildq.ListOptions{IncludeRecent: true})
	if err != nil || len(recent) != 2 {
		t.Fatalf("ListQueue(IncludeRecent) = (%d jobs, %v), want 2", len(recent), err)
	}
	for _, j := range recent {
		if j.ResourceClass != buildq.ClassLight || j.Route != buildq.RouteHub || j.RanOn != buildq.RouteHub || j.State != buildq.StateSucceeded {
			t.Fatalf("unexpected persisted job %s: class=%s route=%s ran_on=%s state=%s",
				j.ID, j.ResourceClass, j.Route, j.RanOn, j.State)
		}
		if j.LogBlob == "" {
			t.Fatalf("job %s missing persisted log_blob", j.ID)
		}
	}
}

func TestShimLoopbackHTTPAndUncommittedPatchAndXcodebuildClass(t *testing.T) {
	tmp := t.TempDir()
	hubRoot := filepath.Join(tmp, "hub")
	sockBase, err := os.MkdirTemp("/tmp", "ghhttp-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockPath := filepath.Join(sockBase, "run", "buildd.sock")

	q, _, tm := startTestBuildq(t, hubRoot, sockPath)

	// Mount q.ShimHandler() on a loopback HTTP server (matching Master Plan C1 127.0.0.1:8481).
	httpSrv := httptest.NewServer(q.ShimHandler())
	t.Cleanup(httpSrv.Close)

	// Fake xcodebuild binary in lockfile that prints args and exits 0.
	fakeXcode := filepath.Join(tmp, "real", "xcodebuild")
	_ = os.MkdirAll(filepath.Dir(fakeXcode), 0o755)
	_ = os.WriteFile(fakeXcode, []byte("#!/bin/sh\necho \"xcodebuild ran: $*\"\n"), 0o755)
	lockPath := filepath.Join(hubRoot, "ops", "toolchains.lock.yaml")
	_ = os.MkdirAll(filepath.Dir(lockPath), 0o755)
	_ = os.WriteFile(lockPath, []byte("version: 1\ntools:\n  xcodebuild:\n    path: \""+fakeXcode+"\"\n"), 0o644)

	builddBin := filepath.Join(tmp, "bin", "guild-buildd")
	buildBinary(t, "../guild-buildd", builddBin)
	stopBuildd := startBuilddProcess(t, builddBin, sockPath, hubRoot, lockPath)
	defer stopBuildd()

	tok, err := tm.Issue(buildq.TurnClaims{TurnID: "trn_http", ThreadID: "thr_http", ProjectID: "prj_ios", InitiatorID: "mem_1"})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}
	t.Setenv("GUILDHALL_TURN_TOKEN", tok)
	t.Setenv("GUILDHALL_BUILD_SOCKET", "")

	// Run inside an isolated temp workspace directory rather than the monorepo checkout.
	workDir := filepath.Join(tmp, "ios-app")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir workDir: %v", err)
	}
	t.Chdir(workDir)

	var outBuf, errBuf bytes.Buffer
	rc := runShim(context.Background(), []string{
		"guild-shim", "--tool", "xcodebuild", "--hub-url", httpSrv.URL, "--toolchains", lockPath,
		"build", "-scheme", "GuildHallMac",
	}, strings.NewReader(""), &outBuf, &errBuf)
	if rc != 0 {
		t.Fatalf("xcodebuild via HTTP shim exit=%d\nstdout=%s\nstderr=%s", rc, outBuf.String(), errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "xcodebuild ran: build -scheme GuildHallMac") {
		t.Fatalf("unexpected xcodebuild output: %q", outBuf.String())
	}

	recent, _, err := q.ListQueue(context.Background(), buildq.ListOptions{IncludeRecent: true})
	if err != nil || len(recent) != 1 {
		t.Fatalf("expected 1 job, got %d (err=%v)", len(recent), err)
	}
	if recent[0].ResourceClass != buildq.ClassStandard {
		t.Fatalf("xcodebuild build resource_class = %s, want standard", recent[0].ResourceClass)
	}

	// Verify `guild build status` and `guild build logs` subcommands over HTTP.
	var stOut, stErr bytes.Buffer
	if rc := runShim(context.Background(), []string{
		"guild-shim", "--tool", "guild", "--hub-url", httpSrv.URL,
		"build", "status", recent[0].ID,
	}, strings.NewReader(""), &stOut, &stErr); rc != 0 {
		t.Fatalf("guild build status exit=%d stderr=%s", rc, stErr.String())
	}
	if !strings.Contains(stOut.String(), "class=standard") || !strings.Contains(stOut.String(), "state=Succeeded") {
		t.Fatalf("unexpected guild build status output: %q", stOut.String())
	}

	var logOut, logErr bytes.Buffer
	if rc := runShim(context.Background(), []string{
		"guild-shim", "--tool", "guild", "--hub-url", httpSrv.URL,
		"build", "logs", recent[0].ID,
	}, strings.NewReader(""), &logOut, &logErr); rc != 0 {
		t.Fatalf("guild build logs exit=%d stderr=%s", rc, logErr.String())
	}
	if !strings.Contains(logOut.String(), "xcodebuild ran: build -scheme GuildHallMac") {
		t.Fatalf("unexpected guild build logs output: %q", logOut.String())
	}
}

// ---------- Test helpers ----------

func buildBinary(t *testing.T, pkgDir, outPath string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(outPath), err)
	}
	cmd := exec.Command("go", "build", "-o", outPath, pkgDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %s failed: %v\n%s", pkgDir, err, string(out))
	}
}

func startTestBuildq(t *testing.T, hubRoot, sockPath string) (*buildq.Queue, *store.Store, *buildq.HMACTurnTokenManager) {
	t.Helper()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	sizes, err := store.SizesForProfile(string(caps.Name()))
	if err != nil {
		t.Fatalf("sizes: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path: filepath.Join(hubRoot, "db", "guild.db"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	bs, err := blob.Open(st, blob.Config{Root: filepath.Join(hubRoot, "blobs")})
	if err != nil {
		t.Fatalf("open blob store: %v", err)
	}
	tm, err := buildq.NewHMACTurnTokenManager([]byte("wp022-acceptance-turn-token-key-0123456789"), nil)
	if err != nil {
		t.Fatalf("new turn token manager: %v", err)
	}
	q, err := buildq.New(context.Background(), buildq.Config{
		Caps:   caps,
		BootID: "boot_wp022_accept",
		LogDir: filepath.Join(hubRoot, "build", "logs"),
	}, buildq.Deps{
		Store:    st,
		Blobs:    bs,
		TurnAuth: tm,
	})
	if err != nil {
		t.Fatalf("new queue: %v", err)
	}
	t.Cleanup(func() { _ = q.Close() })

	ss, err := buildq.ListenUnix(sockPath, q)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close(context.Background()) })

	return q, st, tm
}

func startBuilddProcess(t *testing.T, builddBin, sockPath, hubRoot, lockPath string) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	args := []string{
		"--socket", sockPath,
		"--root", hubRoot,
		"--log-batch-ms", "50",
		"--poll-timeout", "2s",
	}
	if lockPath != "" {
		args = append(args, "--toolchains", lockPath)
	}
	cmd := exec.CommandContext(ctx, builddBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start guild-buildd: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return func() {
		cancel()
		<-done
	}
}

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

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for file %s", path)
}
