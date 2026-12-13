//go:build unix

package buildrun_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// TestWP113AcceptanceDaemonAndSimulatorTeardown verifies that detached setsid() children
// mimicking GradleDaemon, KotlinCompileDaemon, and a simulator child — plus newly booted
// simulators and emulators — are guaranteed terminated after job teardown (`pgrep -f GradleDaemon`
// empty), while unrelated host processes are untouched and shared caches remain intact.
func TestWP113AcceptanceDaemonAndSimulatorTeardown(t *testing.T) {
	tmp := t.TempDir()
	hubRoot := filepath.Join(tmp, "hub")
	workDir := filepath.Join(tmp, "android-app")
	_ = os.MkdirAll(workDir, 0o755)

	helperSrc := filepath.Join(tmp, "fake_gradle.go")
	helperBin := filepath.Join(tmp, "real-tools", "gradle")
	_ = os.MkdirAll(filepath.Dir(helperBin), 0o755)
	_ = os.WriteFile(helperSrc, []byte(`package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--daemon-sleep" {
		time.Sleep(60 * time.Second)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "--stop" {
		return
	}
	pidFile := os.Getenv("WP113_PID_FILE")
	tag := os.Getenv("WP113_DAEMON_TAG")
	gh := os.Getenv("GRADLE_USER_HOME")
	props, _ := os.ReadFile(filepath.Join(gh, "gradle.properties"))
	fmt.Printf("GRADLE_PROPS=%q\n", string(props))

	self, _ := os.Executable()
	var pids []int
	for _, label := range []string{
		"org.gradle.launcher.daemon.bootstrap.GradleDaemon-" + tag,
		"org.jetbrains.kotlin.daemon.KotlinCompileDaemon-" + tag,
		"SimulatorChild-" + tag,
	} {
		cmd := exec.Command(self, "--daemon-sleep", label)
		cmd.Env = os.Environ()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "spawn %s: %v\n", label, err)
			os.Exit(1)
		}
		pids = append(pids, cmd.Process.Pid)
		_ = cmd.Process.Release()
	}
	f, _ := os.Create(pidFile)
	for _, p := range pids {
		fmt.Fprintf(f, "%d\n", p)
	}
	_ = f.Close()
	fmt.Println("fake gradle finished leaving detached daemons behind")
}
`), 0o644)

	buildCmd := exec.Command("go", "build", "-o", helperBin, helperSrc)
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake gradle helper: %v\n%s", err, string(out))
	}

	// Hostile project gradle.properties attempting to raise heap to -Xmx8g on lean.
	_ = os.WriteFile(filepath.Join(workDir, "gradle.properties"), []byte("org.gradle.jvmargs=-Xmx8g\norg.gradle.daemon=true\n"), 0o644)

	uniqueTag := fmt.Sprintf("wp113_%d", time.Now().UnixNano())
	pidFile := filepath.Join(tmp, "spawned_pids.txt")
	t.Setenv("WP113_PID_FILE", pidFile)
	t.Setenv("WP113_DAEMON_TAG", uniqueTag)

	// Ensure test cleanup kills any spawned daemon if an assertion fails early.
	t.Cleanup(func() {
		if raw, err := os.ReadFile(pidFile); err == nil {
			for _, s := range strings.Fields(string(raw)) {
				var pid int
				if _, err := fmt.Sscanf(s, "%d", &pid); err == nil && pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})

	// Unrelated control process (no GUILDHALL_JOB_ID) must survive job teardown untouched.
	unrelatedCmd := exec.Command(helperBin, "--daemon-sleep", "unrelated-"+uniqueTag)
	unrelatedCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := unrelatedCmd.Start(); err != nil {
		t.Fatalf("start unrelated control proc: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(unrelatedCmd.Process.Pid, syscall.SIGKILL)
		_, _ = unrelatedCmd.Process.Wait()
	})

	fakeTR := newFakeTeardownRunner()
	lock, err := buildrun.ParseToolchainLock([]byte(fmt.Sprintf("version: 1\ntools:\n  gradle:\n    path: %q\n", helperBin)))
	if err != nil {
		t.Fatalf("ParseToolchainLock: %v", err)
	}
	execr, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot:       hubRoot,
		Caps:           limits.For(limits.Lean, limits.DiskSmall),
		Lock:           lock,
		TeardownRunner: fakeTR,
		SurvivorGrace:  150 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	var (
		logBuf  bytes.Buffer
		tearRep buildrun.TeardownReport
	)
	rep := execr.Execute(context.Background(), &buildq.ClaimedJob{
		JobID:    "job_teardown_accept_" + uniqueTag,
		Kind:     buildq.KindUITest,
		Tool:     "gradle",
		Args:     []string{"connectedDebugAndroidTest"},
		WorkDir:  workDir,
		TimeoutS: 30,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, c buildq.LogChunk) error {
			logBuf.Write(c.Data)
			return nil
		},
		OnTeardown: func(_ context.Context, r buildrun.TeardownReport) {
			tearRep = r
		},
	})
	if rep.State != buildq.StateSucceeded || rep.ExitCode != 0 {
		t.Fatalf("fake gradle job failed: %+v\nlogs:\n%s", rep, logBuf.String())
	}

	// 1. Verify lean gradle.properties overrode project's -Xmx8g.
	if !strings.Contains(logBuf.String(), "org.gradle.jvmargs=-Xmx1536m") ||
		!strings.Contains(logBuf.String(), "kotlin.compiler.execution.strategy=in-process") {
		t.Fatalf("expected lean gradle.properties injected, got logs:\n%s", logBuf.String())
	}

	// 2. Verify ALL 3 detached daemons (GradleDaemon, KotlinCompileDaemon, SimulatorChild) are DEAD!
	rawPIDs, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read spawned pids: %v", err)
	}
	pidLines := strings.Fields(string(rawPIDs))
	if len(pidLines) != 3 {
		t.Fatalf("expected 3 spawned daemon PIDs, got %v", pidLines)
	}
	for _, s := range pidLines {
		var pid int
		_, _ = fmt.Sscanf(s, "%d", &pid)
		if err := syscall.Kill(pid, 0); err == nil {
			t.Fatalf("daemon PID %d survived job teardown!", pid)
		}
	}

	// 3. Verify `pgrep -f GradleDaemon-<uniqueTag>` is empty!
	if pgrepPath, err := exec.LookPath("pgrep"); err == nil {
		pg := exec.Command(pgrepPath, "-f", "GradleDaemon-"+uniqueTag)
		if out, err := pg.CombinedOutput(); err == nil {
			t.Fatalf("pgrep still found GradleDaemon survivor after teardown: %s", string(out))
		}
	}

	// 4. Verify teardown killed the 3 job-scoped PIDs, stopped gradle, shut down ONLY newly booted
	// simulator, and killed newly booted emulator — while leaving unrelated control process alive!
	if len(tearRep.KilledPIDs) < 3 {
		t.Fatalf("expected >= 3 killed survivor PIDs, got %+v", tearRep)
	}
	if !tearRep.GradleStopped {
		t.Fatalf("expected gradle --stop to run during teardown")
	}
	if len(tearRep.ShutdownSimulators) != 1 || tearRep.ShutdownSimulators[0] != "SIM-JOB-BOOTED" {
		t.Fatalf("ShutdownSimulators = %v, want [SIM-JOB-BOOTED]", tearRep.ShutdownSimulators)
	}
	if len(tearRep.KilledEmulators) != 1 || tearRep.KilledEmulators[0] != "emulator-5554" {
		t.Fatalf("KilledEmulators = %v, want [emulator-5554]", tearRep.KilledEmulators)
	}
	if err := syscall.Kill(unrelatedCmd.Process.Pid, 0); err != nil {
		t.Fatalf("teardown killed unrelated process %d! err=%v", unrelatedCmd.Process.Pid, err)
	}

	// 5. Verify job scratch dir (including gradle-home symlinks) was removed while shared cache survived!
	jobDir := filepath.Join(hubRoot, "build", "jobs", "job_teardown_accept")
	if _, err := os.Stat(jobDir); !os.IsNotExist(err) {
		t.Fatalf("job dir %s leaked after teardown", jobDir)
	}
	if _, err := os.Stat(filepath.Join(hubRoot, "build", "cache", "gradle", "caches")); err != nil {
		t.Fatalf("shared gradle cache was unexpectedly removed: %v", err)
	}
}

type fakeTeardownRunner struct {
	mu          sync.Mutex
	simListCall int
	adbListCall int
	calls       []string
}

func newFakeTeardownRunner() *fakeTeardownRunner {
	return &fakeTeardownRunner{}
}

func (f *fakeTeardownRunner) Run(_ context.Context, _ []string, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	f.calls = append(f.calls, line)

	if name == "xcrun" && len(args) >= 4 && args[0] == "simctl" && args[1] == "list" {
		f.simListCall++
		if f.simListCall == 1 {
			return []byte(`{"devices":{"iOS-27":[{"udid":"SIM-PRE-EXISTING","state":"Booted"}]}}`), nil
		}
		return []byte(`{"devices":{"iOS-27":[{"udid":"SIM-PRE-EXISTING","state":"Booted"},{"udid":"SIM-JOB-BOOTED","state":"Booted"}]}}`), nil
	}
	if name == "adb" && len(args) == 1 && args[0] == "devices" {
		f.adbListCall++
		if f.adbListCall == 1 {
			return []byte("List of devices attached\n"), nil
		}
		return []byte("List of devices attached\nemulator-5554\tdevice\n"), nil
	}
	return []byte("ok\n"), nil
}
