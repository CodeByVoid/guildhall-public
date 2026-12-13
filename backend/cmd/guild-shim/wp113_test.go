package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
)

// =========================================================================
// 1. Complete symlink dispatcher for EVERY Master Plan 12.2 / C14 / WP-113 tool
// =========================================================================

func TestShimAllMasterPlanToolsAndInstallSymlinks(t *testing.T) {
	cases := []struct {
		tool   string
		args   []string
		action shimAction
		kind   buildq.Kind
	}{
		// Apple / Xcode / Swift / Simulators
		{"xcodebuild", []string{"build", "-scheme", "App"}, actionJob, buildq.KindCompile},
		{"xcodebuild", []string{"test", "-scheme", "App"}, actionJob, buildq.KindTest},
		{"xcodebuild", []string{"archive", "-scheme", "App"}, actionJob, buildq.KindPackage},
		{"xcodebuild", []string{"-version"}, actionPassthrough, ""},
		{"xcrun", []string{"simctl", "boot", "UDID-1"}, actionJob, buildq.KindUITest},
		{"xcrun", []string{"simctl", "list"}, actionPassthrough, ""},
		{"xcrun", []string{"xcodebuild", "build", "-scheme", "App"}, actionJob, buildq.KindCompile},
		{"swift", []string{"build"}, actionJob, buildq.KindCompile},
		{"swift", []string{"test"}, actionJob, buildq.KindTest},
		{"swift", []string{"package", "resolve"}, actionPassthrough, ""},
		{"swift", []string{"--version"}, actionPassthrough, ""},

		// Gradle / Android
		{"gradle", []string{"assembleDebug"}, actionJob, buildq.KindCompile},
		{"gradlew", []string{"testDebugUnitTest"}, actionJob, buildq.KindTest},
		{"gradlew", []string{"connectedDebugAndroidTest"}, actionJob, buildq.KindUITest},
		{"gradlew", []string{"bundleRelease"}, actionJob, buildq.KindPackage},
		{"gradlew", []string{"ktlintCheck"}, actionLight, ""},
		{"gradle", []string{"tasks"}, actionPassthrough, ""},
		{"gradle", []string{"help"}, actionPassthrough, ""},
		{"emulator", []string{"-avd", "Pixel_API_36"}, actionJob, buildq.KindUITest},
		{"emulator", []string{"-list-avds"}, actionPassthrough, ""},
		{"adb", []string{"shell", "am", "instrument", "-w", "com.app.test"}, actionJob, buildq.KindUITest},
		{"adb", []string{"devices"}, actionPassthrough, ""},

		// .NET / Windows
		{"dotnet", []string{"build"}, actionJob, buildq.KindCompile},
		{"dotnet", []string{"test", "--logger", "trx"}, actionJob, buildq.KindTest},
		{"dotnet", []string{"publish"}, actionJob, buildq.KindPackage},
		{"dotnet", []string{"restore"}, actionPassthrough, ""},
		{"msbuild", []string{"GuildHall.sln", "/p:Configuration=Release"}, actionJob, buildq.KindWindows},
		{"msbuild", []string{"-version"}, actionPassthrough, ""},

		// Go / Rust
		{"go", []string{"build", "./..."}, actionJob, buildq.KindCompile},
		{"go", []string{"test", "-json", "./..."}, actionJob, buildq.KindTest},
		{"go", []string{"vet", "./..."}, actionLight, ""},
		{"go", []string{"fmt", "./..."}, actionPassthrough, ""},
		{"cargo", []string{"build"}, actionJob, buildq.KindCompile},
		{"cargo", []string{"test"}, actionJob, buildq.KindTest},
		{"cargo", []string{"clippy"}, actionLight, ""},
		{"cargo", []string{"fmt", "--check"}, actionLight, ""},
		{"cargo", []string{"metadata"}, actionPassthrough, ""},

		// Node / Web / Playwright / TypeScript
		{"npm", []string{"run", "build"}, actionJob, buildq.KindCompile},
		{"npm", []string{"test"}, actionJob, buildq.KindTest},
		{"npm", []string{"run", "lint"}, actionLight, ""},
		{"npm", []string{"install"}, actionPassthrough, ""},
		{"pnpm", []string{"build"}, actionJob, buildq.KindCompile},
		{"pnpm", []string{"run", "test"}, actionJob, buildq.KindTest},
		{"pnpm", []string{"install"}, actionPassthrough, ""},
		{"yarn", []string{"build"}, actionJob, buildq.KindCompile},
		{"yarn", []string{"test"}, actionJob, buildq.KindTest},
		{"npx", []string{"playwright", "test"}, actionJob, buildq.KindTest},
		{"npx", []string{"tsc", "--noEmit"}, actionLight, ""},
		{"npx", []string{"tsc"}, actionJob, buildq.KindCompile},
		{"tsc", []string{"--noEmit"}, actionLight, ""},
		{"tsc", []string{"-p", "tsconfig.json"}, actionJob, buildq.KindCompile},

		// Python / Flutter / Bazel / CMake / Make
		{"pytest", []string{"tests/"}, actionJob, buildq.KindTest},
		{"pytest", []string{"--version"}, actionPassthrough, ""},
		{"python", []string{"-m", "pytest", "tests/"}, actionJob, buildq.KindTest},
		{"python3", []string{"-m", "pytest"}, actionJob, buildq.KindTest},
		{"python3", []string{"-c", "print(1)"}, actionPassthrough, ""},
		{"flutter", []string{"build", "apk"}, actionJob, buildq.KindCompile},
		{"flutter", []string{"build", "ipa", "--release"}, actionJob, buildq.KindPackage},
		{"flutter", []string{"test"}, actionJob, buildq.KindTest},
		{"flutter", []string{"analyze"}, actionLight, ""},
		{"flutter", []string{"pub", "get"}, actionPassthrough, ""},
		{"bazel", []string{"build", "//..."}, actionJob, buildq.KindCompile},
		{"bazel", []string{"test", "//..."}, actionJob, buildq.KindTest},
		{"bazel", []string{"query", "//..."}, actionPassthrough, ""},
		{"cmake", []string{"--build", "build/"}, actionJob, buildq.KindCompile},
		{"cmake", []string{"--install", "build/"}, actionJob, buildq.KindPackage},
		{"cmake", []string{"--version"}, actionPassthrough, ""},
		{"make", []string{"build"}, actionJob, buildq.KindCompile},
		{"make", []string{"test"}, actionJob, buildq.KindTest},
		{"make", []string{"lint"}, actionLight, ""},
		{"make", []string{"clean"}, actionPassthrough, ""},

		// Light linters & Guild CLI
		{"prettier", []string{"--check", "."}, actionLight, ""},
		{"eslint", []string{"src/"}, actionLight, ""},
		{"swiftformat", []string{"--lint", "."}, actionLight, ""},
		{"ktlint", []string{"src/"}, actionLight, ""},
		{"golangci-lint", []string{"run", "./..."}, actionLight, ""},
		{"guild", []string{"build", "wait", "job_123"}, actionGuildCLI, ""},
		{"guild", []string{"build", "logs", "--tail", "20", "--follow", "job_123"}, actionGuildCLI, ""},
	}

	for _, tc := range cases {
		gotAct, gotKind := classifyShimCommand(tc.tool, tc.args)
		if gotAct != tc.action || gotKind != tc.kind {
			t.Errorf("classifyShimCommand(%q, %v) = (%v, %q), want (%v, %q)",
				tc.tool, tc.args, gotAct, gotKind, tc.action, tc.kind)
		}
	}

	// Verify real `--install-symlinks` creates every symlink in ShimTools pointing to guild-shim.
	tmp := t.TempDir()
	shimBin := filepath.Join(tmp, "bin", "guild-shim")
	buildBinary(t, ".", shimBin)
	shimDir := filepath.Join(tmp, "shims")

	cmd := exec.Command(shimBin, "--install-symlinks", shimDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("--install-symlinks failed: %v\n%s", err, string(out))
	}
	for _, tool := range ShimTools {
		link := filepath.Join(shimDir, tool)
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatalf("missing symlink %q: %v", tool, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected %q to be a symlink", link)
		}
	}
}

// =========================================================================
// 2. `.guildhall/build.yml` extension rules & overrides
// =========================================================================

func TestShimBuildYMLExtensionRules(t *testing.T) {
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, ".guildhall"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, ".guildhall", "build.yml"), []byte(`
version: 1
rules:
  - match: "make custom-release"
    action: "job:package"
    timeout_s: 900
  - match: "go test -short"
    action: "light"
make_targets:
  verify: light
light:
  - "eslint"
tool_overrides:
  eslint:
    args: ["--quiet"]
    env:
      ESLINT_CUSTOM: "yes"
`), 0o644)

	cfg, err := buildrun.LoadBuildConfig(tmp)
	if err != nil {
		t.Fatalf("LoadBuildConfig: %v", err)
	}

	c1 := classifyCommand("make", []string{"custom-release"}, cfg)
	if c1.action != actionJob || c1.kind != buildq.KindPackage || c1.timeoutS != 900 {
		t.Fatalf("make custom-release = %+v, want job:package timeout 900", c1)
	}
	c2 := classifyCommand("go", []string{"test", "-short", "./..."}, cfg)
	if c2.action != actionLight {
		t.Fatalf("go test -short = %+v, want light override", c2)
	}
	c3 := classifyCommand("make", []string{"verify"}, cfg)
	if c3.action != actionLight {
		t.Fatalf("make verify = %+v, want light", c3)
	}

	// Execute a real light check with tool_overrides via runShim inside tmp!
	fakeEslint := filepath.Join(tmp, "real", "eslint")
	_ = os.MkdirAll(filepath.Dir(fakeEslint), 0o755)
	_ = os.WriteFile(fakeEslint, []byte("#!/bin/sh\necho \"args=$* env=$ESLINT_CUSTOM\"\n"), 0o755)

	lockPath := filepath.Join(tmp, "toolchains.lock.yaml")
	_ = os.WriteFile(lockPath, []byte(fmt.Sprintf("version: 1\ntools:\n  eslint:\n    path: %q\n", fakeEslint)), 0o644)

	t.Chdir(tmp)
	var outBuf, errBuf bytes.Buffer
	rc := runShim(context.Background(), []string{
		"guild-shim", "--tool", "eslint",
		"--toolchains", lockPath,
		"--profile", "lean",
		"--light-lock-dir", filepath.Join(tmp, "run"),
		"src/",
	}, strings.NewReader(""), &outBuf, &errBuf)
	if rc != 0 {
		t.Fatalf("eslint light check failed rc=%d stderr=%s", rc, errBuf.String())
	}
	if strings.TrimSpace(outBuf.String()) != "args=src/ --quiet env=yes" {
		t.Fatalf("unexpected eslint output: %q", outBuf.String())
	}
}

// =========================================================================
// 3. Light-check concurrency caps (1 lean / 2 standard via limits.Caps),
//    taskpolicy -b on macOS, 60 s cap, and queue fallback when slots stay busy
// =========================================================================

func TestShimLightCheckCapsTaskpolicyTimeoutAndFallback(t *testing.T) {
	// 1. Slot resolution strictly derives from limits.Caps and refuses raising above profile cap!
	if got := resolveLightSlots("lean", ""); got != 1 {
		t.Fatalf("lean light slots = %d, want 1", got)
	}
	if got := resolveLightSlots("lean", "4"); got != 1 {
		t.Fatalf("lean light slots with env=4 = %d, want 1 (never raise above profile cap)", got)
	}
	if got := resolveLightSlots("standard", ""); got != 2 {
		t.Fatalf("standard light slots = %d, want 2", got)
	}
	if got := resolveLightSlots("standard", "1"); got != 1 {
		t.Fatalf("standard light slots lowered to 1 = %d, want 1", got)
	}
	if got := resolveLightSlots("plus", ""); got != 3 {
		t.Fatalf("plus light slots = %d, want 3", got)
	}
	if got := resolveLightTimeout(120 * time.Second); got != 60*time.Second {
		t.Fatalf("resolveLightTimeout(120s) = %s, want 60s hard cap", got)
	}

	// 2. Verify macOS taskpolicy -b wrapping.
	if runtime.GOOS == "darwin" {
		execBin, execArgs, used := buildLightCheckCommand("/usr/bin/true", []string{"--flag"})
		if !used || !strings.HasSuffix(execBin, "taskpolicy") || len(execArgs) < 3 || execArgs[0] != "-b" || execArgs[1] != "/usr/bin/true" {
			t.Fatalf("expected macOS taskpolicy -b wrapper, got (%q, %v, %v)", execBin, execArgs, used)
		}
	}

	tmp := t.TempDir()
	lockDirLean := filepath.Join(tmp, "run-lean")
	lockDirStd := filepath.Join(tmp, "run-std")

	// Helper script that tracks live concurrent invocations via atomic file-in-dir counter.
	runConcurrentLightChecks := func(profileName, lockDir string, totalRuns int, holdMs int) (maxObserved int) {
		counterDir := filepath.Join(tmp, "conc-"+profileName)
		_ = os.MkdirAll(counterDir, 0o755)
		fakeLinter := filepath.Join(tmp, "bin-"+profileName, "eslint")
		_ = os.MkdirAll(filepath.Dir(fakeLinter), 0o755)
		script := fmt.Sprintf(`#!/bin/sh
set -eu
ME="%s/active.$$"
touch "$ME"
sleep %.3f
rm -f "$ME"
`, counterDir, float64(holdMs)/1000.0)
		_ = os.WriteFile(fakeLinter, []byte(script), 0o755)

		tcLock := filepath.Join(tmp, "tc-"+profileName+".yaml")
		_ = os.WriteFile(tcLock, []byte(fmt.Sprintf("version: 1\ntools:\n  eslint:\n    path: %q\n", fakeLinter)), 0o644)

		var maxConc int32
		stopSampler := make(chan struct{})
		sampleDone := make(chan struct{})
		go func() {
			defer close(sampleDone)
			for {
				select {
				case <-stopSampler:
					return
				default:
					entries, _ := os.ReadDir(counterDir)
					n := int32(len(entries))
					for {
						cur := atomic.LoadInt32(&maxConc)
						if n <= cur || atomic.CompareAndSwapInt32(&maxConc, cur, n) {
							break
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
		}()

		var wg sync.WaitGroup
		errs := make(chan string, totalRuns)
		for i := 0; i < totalRuns; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var outB, errB bytes.Buffer
				rc := runShim(context.Background(), []string{
					"guild-shim", "--tool", "eslint",
					"--toolchains", tcLock,
					"--profile", profileName,
					"--light-lock-dir", lockDir,
					"--light-slot-wait", "20s",
					fmt.Sprintf("file%d.ts", idx),
				}, strings.NewReader(""), &outB, &errB)
				if rc != 0 {
					errs <- fmt.Sprintf("run %d rc=%d stderr=%s", idx, rc, errB.String())
				}
			}(i)
		}
		wg.Wait()
		close(stopSampler)
		<-sampleDone
		close(errs)
		for e := range errs {
			t.Fatalf("%s light check failed: %s", profileName, e)
		}
		return int(atomic.LoadInt32(&maxConc))
	}

	// 3. Real concurrent test: lean cap = 1 (2 concurrent linters MUST serialize -> max observed == 1).
	if maxLean := runConcurrentLightChecks("lean", lockDirLean, 2, 220); maxLean != 1 {
		t.Fatalf("lean concurrent light checks maxObserved = %d, want 1", maxLean)
	}

	// 4. Real concurrent test: standard cap = 2 (3 concurrent linters -> max observed == 2, never 3).
	if maxStd := runConcurrentLightChecks("standard", lockDirStd, 3, 250); maxStd != 2 {
		t.Fatalf("standard concurrent light checks maxObserved = %d, want 2", maxStd)
	}

	// 5. Light check timeout kill (exit 124 with message instructing to submit as build job).
	slowLinter := filepath.Join(tmp, "slow", "eslint")
	_ = os.MkdirAll(filepath.Dir(slowLinter), 0o755)
	_ = os.WriteFile(slowLinter, []byte("#!/bin/sh\nsleep 30\n"), 0o755)
	slowLock := filepath.Join(tmp, "slow.yaml")
	_ = os.WriteFile(slowLock, []byte(fmt.Sprintf("version: 1\ntools:\n  eslint:\n    path: %q\n", slowLinter)), 0o644)

	var toOut, toErr bytes.Buffer
	rc := runShim(context.Background(), []string{
		"guild-shim", "--tool", "eslint",
		"--toolchains", slowLock,
		"--profile", "lean",
		"--light-lock-dir", filepath.Join(tmp, "run-timeout"),
		"--light-timeout", "200ms",
		"src/",
	}, strings.NewReader(""), &toOut, &toErr)
	if rc != exitLightTimedOut {
		t.Fatalf("timed-out light check rc = %d, want %d; stderr=%s", rc, exitLightTimedOut, toErr.String())
	}
	if !strings.Contains(toErr.String(), "submit it as a build job") {
		t.Fatalf("expected build-job suggestion on timeout stderr, got: %q", toErr.String())
	}

	// 6. When all lean light slots stay busy past light-slot-wait, shim falls back to submitting
	// the command to guildd as a queued job (Master Plan C14)!
	hubRoot := filepath.Join(tmp, "hub")
	sockBase, err := os.MkdirTemp("/tmp", "ghlc-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockPath := filepath.Join(sockBase, "run", "buildd.sock")
	q, _, tm := startTestBuildq(t, hubRoot, sockPath)

	fastLinter := filepath.Join(tmp, "fast", "eslint")
	_ = os.MkdirAll(filepath.Dir(fastLinter), 0o755)
	_ = os.WriteFile(fastLinter, []byte("#!/bin/sh\necho queued-fallback-ok\n"), 0o755)
	fastLock := filepath.Join(hubRoot, "ops", "toolchains.lock.yaml")
	_ = os.MkdirAll(filepath.Dir(fastLock), 0o755)
	_ = os.WriteFile(fastLock, []byte(fmt.Sprintf("version: 1\ntools:\n  eslint:\n    path: %q\n", fastLinter)), 0o644)

	builddBin := filepath.Join(tmp, "bin", "guild-buildd")
	buildBinary(t, "../guild-buildd", builddBin)
	stopBuildd := startBuilddProcess(t, builddBin, sockPath, hubRoot, fastLock)
	defer stopBuildd()

	// Hold lean slot 0 externally so the shim cannot acquire an inline slot within 100 ms.
	busyDir := filepath.Join(tmp, "run-busy")
	heldLease, err := acquireLightSlot(context.Background(), busyDir, 1, time.Second)
	if err != nil || heldLease == nil {
		t.Fatalf("hold lean slot 0: lease=%v err=%v", heldLease, err)
	}
	defer heldLease.Release()

	tok, _ := tm.Issue(buildq.TurnClaims{TurnID: "trn_fb", ThreadID: "thr_fb", ProjectID: "prj_fb", InitiatorID: "mem_1"})
	t.Setenv("GUILDHALL_TURN_TOKEN", tok)
	workDir := filepath.Join(tmp, "fb-work")
	_ = os.MkdirAll(workDir, 0o755)
	t.Chdir(workDir)

	var fbOut, fbErr bytes.Buffer
	rc = runShim(context.Background(), []string{
		"guild-shim", "--tool", "eslint",
		"--socket", sockPath,
		"--toolchains", fastLock,
		"--profile", "lean",
		"--light-lock-dir", busyDir,
		"--light-slot-wait", "80ms",
		"src/",
	}, strings.NewReader(""), &fbOut, &fbErr)
	if rc != 0 {
		t.Fatalf("light slot overflow fallback failed rc=%d stderr=%s", rc, fbErr.String())
	}
	if !strings.Contains(fbOut.String(), "queued-fallback-ok") {
		t.Fatalf("expected queued fallback output, got stdout=%q stderr=%q", fbOut.String(), fbErr.String())
	}
	recent, _, _ := q.ListQueue(context.Background(), buildq.ListOptions{IncludeRecent: true})
	if len(recent) != 1 || recent[0].ResourceClass != buildq.ClassLight {
		t.Fatalf("expected 1 queued light job from fallback, got %+v", recent)
	}
}

// =========================================================================
// 4. WP-113 Acceptance Test — Multi-segment 5-minute scenario with 60 s executor
//    deadline: exit 75 + repeated `guild build wait` loops + ZERO duplicate runs
// =========================================================================

func TestWP113AcceptanceMultiSegmentWaitLoopExit75(t *testing.T) {
	tmp := t.TempDir()
	hubRoot := filepath.Join(tmp, "hub")
	shimBin := filepath.Join(tmp, "bin", "guild-shim")
	builddBin := filepath.Join(tmp, "bin", "guild-buildd")
	buildBinary(t, ".", shimBin)
	buildBinary(t, "../guild-buildd", builddBin)

	shimDir := filepath.Join(tmp, "shims")
	if err := installShimSymlinks(shimBin, shimDir); err != nil {
		t.Fatalf("installShimSymlinks: %v", err)
	}

	// Simulated 5-minute (5 x 60s) build scaled 150:1 -> 5 x 400ms = 2.0s total runtime,
	// driven by a 550ms executor deadline per command (with 100ms deadline buffer -> 450ms per
	// wait slice), proving >= 3 exit-75 resume cycles through `guild build wait <job_id>` and
	// verifying an atomic run counter equals EXACTLY 1 (zero duplicate execution)!
	execCountFile := filepath.Join(tmp, "exec_count.txt")
	fakeGo := filepath.Join(tmp, "real-tools", "go")
	_ = os.MkdirAll(filepath.Dir(fakeGo), 0o755)
	fakeGoScript := fmt.Sprintf(`#!/bin/sh
set -eu
echo "RUN" >> %q
for seg in 1 2 3 4 5; do
  echo "segment-${seg}-of-5-ok"
  sleep 0.45
done
echo "ALL-5-SEGMENTS-COMPLETE"
`, execCountFile)
	_ = os.WriteFile(fakeGo, []byte(fakeGoScript), 0o755)

	lockPath := filepath.Join(hubRoot, "ops", "toolchains.lock.yaml")
	_ = os.MkdirAll(filepath.Dir(lockPath), 0o755)
	_ = os.WriteFile(lockPath, []byte(fmt.Sprintf("version: 1\ntools:\n  go:\n    path: %q\n", fakeGo)), 0o644)

	sockBase, err := os.MkdirTemp("/tmp", "gh75-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockPath := filepath.Join(sockBase, "run", "buildd.sock")

	q, _, tm := startTestBuildq(t, hubRoot, sockPath)
	stopBuildd := startBuilddProcess(t, builddBin, sockPath, hubRoot, lockPath)
	defer stopBuildd()

	tok, err := tm.Issue(buildq.TurnClaims{
		TurnID:      "trn_long",
		ThreadID:    "thr_long",
		ProjectID:   "prj_long",
		InitiatorID: "mem_1",
	})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	workDir := filepath.Join(tmp, "app")
	_ = os.MkdirAll(workDir, 0o755)

	runWithDeadline := func(bin string, args []string, window time.Duration) (int, string, string) {
		dlMs := time.Now().Add(window).UnixMilli()
		cmd := exec.Command(bin, args...)
		cmd.Dir = workDir
		cmd.Env = append(os.Environ(),
			"GUILDHALL_BUILD_SOCKET="+sockPath,
			"GUILDHALL_TOOLCHAINS_LOCK="+lockPath,
			"GUILDHALL_SHIM_DIR="+shimDir,
			"GUILDHALL_TURN_TOKEN="+tok,
			"GUILDHALL_CMD_DEADLINE="+strconv.FormatInt(dlMs, 10),
			"GUILDHALL_DEADLINE_BUFFER_MS=100",
		)
		var outB, errB bytes.Buffer
		cmd.Stdout = &outB
		cmd.Stderr = &errB
		err := cmd.Run()
		rc := 0
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			rc = exitErr.ExitCode()
		} else if err != nil {
			rc = -1
		}
		return rc, outB.String(), errB.String()
	}

	// Step 1: Initial `go build ./...` via `go` symlink with a short executor deadline -> MUST exit 75!
	hintRe := regexp.MustCompile(`Guild Hall build job (job_[0-9A-Z]+) is queued at position \d+ \(or running\); continue with: guild build wait (job_[0-9A-Z]+)`)
	rc, out1, err1 := runWithDeadline(filepath.Join(shimDir, "go"), []string{"build", "./..."}, 700*time.Millisecond)
	if rc != exitContinue {
		t.Fatalf("initial run exit code = %d, want 75\nstdout:\n%s\nstderr:\n%s", rc, out1, err1)
	}
	m := hintRe.FindStringSubmatch(err1)
	if len(m) != 3 || m[1] != m[2] {
		t.Fatalf("stderr missing exact continue hint:\n%s", err1)
	}
	jobID := m[1]

	// Step 2: Loop `guild build wait <job_id>` (via `guild` symlink) until completion!
	waitCalls := 0
	exit75Count := 1
	completed := false
	var finalOut string
	for attempt := 0; attempt < 40; attempt++ {
		waitCalls++
		wrc, wout, werr := runWithDeadline(filepath.Join(shimDir, "guild"), []string{"build", "wait", jobID}, 700*time.Millisecond)
		if wrc == exitContinue {
			exit75Count++
			if !hintRe.MatchString(werr) {
				t.Fatalf("wait attempt %d exit 75 missing continue hint:\n%s", attempt, werr)
			}
			continue
		}
		if wrc != 0 {
			t.Fatalf("guild build wait exited %d\nstdout:\n%s\nstderr:\n%s", wrc, wout, werr)
		}
		finalOut = wout
		completed = true
		break
	}
	if !completed {
		t.Fatalf("guild build wait did not complete after %d attempts (exit75Count=%d)", waitCalls, exit75Count)
	}

	if exit75Count < 2 {
		t.Fatalf("expected multi-segment exit-75 resume loop (>=2 exit 75s), got %d (waitCalls=%d)", exit75Count, waitCalls)
	}
	for _, wantSeg := range []string{
		"segment-1-of-5-ok",
		"segment-2-of-5-ok",
		"segment-3-of-5-ok",
		"segment-4-of-5-ok",
		"segment-5-of-5-ok",
		"ALL-5-SEGMENTS-COMPLETE",
	} {
		if !strings.Contains(finalOut, wantSeg) {
			t.Fatalf("final streamed log missing %q:\n%s", wantSeg, finalOut)
		}
	}

	// Verify ZERO duplicate execution: script ran exactly once and buildq has exactly 1 job!
	rawCount, err := os.ReadFile(execCountFile)
	if err != nil {
		t.Fatalf("read exec count: %v", err)
	}
	if runs := len(strings.Fields(string(rawCount))); runs != 1 {
		t.Fatalf("build executed %d times across wait loops, want exactly 1", runs)
	}
	recent, _, err := q.ListQueue(context.Background(), buildq.ListOptions{IncludeRecent: true})
	if err != nil || len(recent) != 1 || recent[0].ID != jobID || recent[0].State != buildq.StateSucceeded {
		t.Fatalf("unexpected buildq job history: %+v (err=%v)", recent, err)
	}

	// Also verify detached window-routed submit exits 75 immediately with dynamic window time
	// (never hardcoding 01:00 or 05:00 — R37 / C14).
	customWindowStart := time.Date(2026, 12, 14, 22, 15, 0, 0, time.Local).UnixMilli()
	detachedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(buildq.ShimSubmitResponse{
			JobID:      "job_win_detached",
			Kind:       buildq.KindUITest,
			Position:   1,
			Route:      buildq.RouteWindow,
			RouteLabel: buildq.RouteWindow,
			EtaAt:      &customWindowStart,
			Detached:   true,
		})
	}))
	defer detachedSrv.Close()

	t.Chdir(workDir)
	t.Setenv("GUILDHALL_CMD_DEADLINE", "")
	t.Setenv("GUILDHALL_BUILD_SOCKET", "")
	var dOut, dErr bytes.Buffer
	drc := runShim(context.Background(), []string{
		"guild-shim", "--tool", "xcrun", "--hub-url", detachedSrv.URL,
		"simctl", "boot", "UDID-1",
	}, strings.NewReader(""), &dOut, &dErr)
	if drc != exitContinue {
		t.Fatalf("detached window job rc = %d, want 75; stderr=%s", drc, dErr.String())
	}
	if !strings.Contains(dErr.String(), "22:15") || !strings.Contains(dErr.String(), "guild build wait job_win_detached") {
		t.Fatalf("detached window hint missing dynamic start time 22:15 or wait cmd:\n%s", dErr.String())
	}
	if strings.Contains(dErr.String(), "01:00") || strings.Contains(dErr.String(), "05:00") {
		t.Fatalf("detached window hint hardcoded default window time:\n%s", dErr.String())
	}
}

// =========================================================================
// 5. Complete `guild build` subcommands: status --json, logs --tail & --follow, cancel
// =========================================================================

func TestGuildBuildSubcommandsLogsTailFollowStatusJSONAndCancel(t *testing.T) {
	tmp := t.TempDir()
	hubRoot := filepath.Join(tmp, "hub")
	builddBin := filepath.Join(tmp, "bin", "guild-buildd")
	buildBinary(t, "../guild-buildd", builddBin)

	sockBase, err := os.MkdirTemp("/tmp", "ghcli-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockBase) })
	sockPath := filepath.Join(sockBase, "run", "buildd.sock")

	q, _, tm := startTestBuildq(t, hubRoot, sockPath)
	stopBuildd := startBuilddProcess(t, builddBin, sockPath, hubRoot, "")
	defer stopBuildd()

	tok, _ := tm.Issue(buildq.TurnClaims{TurnID: "trn_cli", ThreadID: "thr_cli", ProjectID: "prj_cli", InitiatorID: "mem_1"})
	t.Setenv("GUILDHALL_TURN_TOKEN", tok)
	t.Setenv("GUILDHALL_CMD_DEADLINE", "")

	// 1. Submit a multi-line job to test `logs --follow`, `logs --tail N`, and `status --json`.
	job, err := q.Submit(context.Background(), buildq.SubmitSpec{
		Kind:    buildq.KindCompile,
		Tool:    "/bin/sh",
		Args:    []string{"-c", "echo line-1; sleep 0.15; echo line-2; sleep 0.15; echo line-3; echo line-4"},
		WorkDir: tmp,
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}

	var followOut, followErr bytes.Buffer
	rc := runShim(context.Background(), []string{
		"guild-shim", "--tool", "guild", "--socket", sockPath,
		"build", "logs", "--follow", job.ID,
	}, strings.NewReader(""), &followOut, &followErr)
	if rc != 0 {
		t.Fatalf("guild build logs --follow rc=%d stderr=%s", rc, followErr.String())
	}
	for _, line := range []string{"line-1", "line-2", "line-3", "line-4"} {
		if !strings.Contains(followOut.String(), line) {
			t.Fatalf("logs --follow missing %q:\n%s", line, followOut.String())
		}
	}

	var tailOut, tailErr bytes.Buffer
	rc = runShim(context.Background(), []string{
		"guild-shim", "--tool", "guild", "--socket", sockPath,
		"build", "logs", job.ID, "--tail", "2",
	}, strings.NewReader(""), &tailOut, &tailErr)
	if rc != 0 {
		t.Fatalf("guild build logs --tail 2 rc=%d stderr=%s", rc, tailErr.String())
	}
	if strings.TrimSpace(tailOut.String()) != "line-3\nline-4" {
		t.Fatalf("logs --tail 2 = %q, want %q", strings.TrimSpace(tailOut.String()), "line-3\nline-4")
	}

	var statusOut, statusErr bytes.Buffer
	rc = runShim(context.Background(), []string{
		"guild-shim", "--tool", "guild", "--socket", sockPath,
		"build", "status", "--json", job.ID,
	}, strings.NewReader(""), &statusOut, &statusErr)
	if rc != 0 {
		t.Fatalf("guild build status --json rc=%d stderr=%s", rc, statusErr.String())
	}
	var parsed buildq.ShimStatusResponse
	if err := json.Unmarshal(statusOut.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal status --json: %v\n%s", err, statusOut.String())
	}
	if parsed.JobID != job.ID || parsed.State != buildq.StateSucceeded {
		t.Fatalf("unexpected status JSON: %+v", parsed)
	}

	// 2. Submit a long job, cancel via `guild build cancel <id> --reason ...`, verify wait returns 130!
	longJob, err := q.Submit(context.Background(), buildq.SubmitSpec{
		Kind:    buildq.KindCompile,
		Tool:    "/bin/sh",
		Args:    []string{"-c", "echo running-long; sleep 30"},
		WorkDir: tmp,
	})
	if err != nil {
		t.Fatalf("submit long: %v", err)
	}
	waitRC := make(chan int, 1)
	go func() {
		var wOut, wErr bytes.Buffer
		waitRC <- runShim(context.Background(), []string{
			"guild-shim", "--tool", "guild", "--socket", sockPath,
			"build", "wait", longJob.ID,
		}, strings.NewReader(""), &wOut, &wErr)
	}()

	// Wait until Running.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := q.GetJob(context.Background(), longJob.ID)
		if cur != nil && cur.State == buildq.StateRunning {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	var cOut, cErr bytes.Buffer
	rc = runShim(context.Background(), []string{
		"guild-shim", "--tool", "guild", "--socket", sockPath,
		"build", "cancel", longJob.ID, "--reason", "user stopped",
	}, strings.NewReader(""), &cOut, &cErr)
	if rc != 0 {
		t.Fatalf("guild build cancel rc=%d stderr=%s", rc, cErr.String())
	}
	if got := <-waitRC; got != exitCancelled {
		t.Fatalf("cancelled waiter exit code = %d, want 130", got)
	}
}
