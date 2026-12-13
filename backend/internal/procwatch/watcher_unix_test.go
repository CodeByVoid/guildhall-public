//go:build unix

package procwatch_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/procwatch"
)

func TestRealProcessWatchKillsXcodebuildOutsideBuilddAcceptance(t *testing.T) {
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatalf("sleep binary not found: %v", err)
	}

	tmpDir := t.TempDir()
	// Symlink binary named `xcodebuild` outside guild-buildd / shims dir.
	fakeXcodeSymlink := filepath.Join(tmpDir, "xcodebuild")
	if err := os.Symlink(sleepPath, fakeXcodeSymlink); err != nil {
		t.Fatalf("symlink xcodebuild: %v", err)
	}
	// Shell script named `xcodebuild` that spawns a child sleep (verifying full subtree kill).
	scriptDir := filepath.Join(tmpDir, "scripts")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatalf("mkdir scripts: %v", err)
	}
	fakeXcodeScript := filepath.Join(scriptDir, "xcodebuild")
	if err := os.WriteFile(fakeXcodeScript, []byte("#!/bin/sh\n\""+sleepPath+"\" 60\n"), 0o755); err != nil {
		t.Fatalf("write script xcodebuild: %v", err)
	}
	// Legitimate guild-buildd wrapper binary (exempt by both name and BuilddPIDs).
	fakeBuilddBin := filepath.Join(tmpDir, "guild-buildd")
	if err := os.WriteFile(fakeBuilddBin, []byte("#!/bin/sh\n\""+fakeXcodeSymlink+"\" 60 &\necho $! > \"$1\"\nwait\n"), 0o755); err != nil {
		t.Fatalf("write guild-buildd: %v", err)
	}

	t.Run("real_5s_poll_kills_executor_xcodebuild_under_10s_and_spares_buildd", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// 1. Spawn a real fake guild-buildd process running xcodebuild (MUST NEVER be killed!).
		builddChildPIDFile := filepath.Join(tmpDir, "buildd-child.pid")
		builddCmd := exec.Command(fakeBuilddBin, builddChildPIDFile)
		builddCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := builddCmd.Start(); err != nil {
			t.Fatalf("start fake guild-buildd: %v", err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-builddCmd.Process.Pid, syscall.SIGKILL)
			_ = builddCmd.Wait()
		})
		builddChildPID := waitForPIDFile(t, builddChildPIDFile, 3*time.Second)

		// 2. Spawn a real fake executor process (`Setpgid: true`) that launches xcodebuild directly,
		// then stays alive waiting for a signal so we verify the executor itself is NOT killed.
		execChildPIDFile := filepath.Join(tmpDir, "exec-child.pid")
		execScript := fmt.Sprintf(`"%s" 60 &
child=$!
echo "$child" > "%s"
wait "$child" 2>/dev/null || true
"%s" 60
`, fakeXcodeSymlink, execChildPIDFile, sleepPath)
		execCmd := exec.Command("/bin/sh", "-c", execScript)
		execCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := execCmd.Start(); err != nil {
			t.Fatalf("start fake executor: %v", err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-execCmd.Process.Pid, syscall.SIGKILL)
			_ = execCmd.Wait()
		})
		execChildPID := waitForPIDFile(t, execChildPIDFile, 3*time.Second)

		// 3. Register the fake executor in LifecycleManager and start Watcher with REAL
		// DefaultScanInterval (5 s), REAL SystemProcessScanner, and REAL SystemProcessKiller.
		mgr, err := procwatch.NewLifecycleManager(procwatch.LifecycleOptions{
			Caps: limits.For(limits.Lean, limits.DiskNormal),
		})
		if err != nil {
			t.Fatalf("NewLifecycleManager: %v", err)
		}
		if _, err := mgr.Register(procwatch.ExecutorSpec{
			ID:       "exec_real_test",
			Kind:     adapters.KindClaudeCode,
			ThreadID: "thr_real_bypass",
			TurnID:   "trn_real_bypass",
			PID:      execCmd.Process.Pid,
			PGID:     execCmd.Process.Pid,
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}

		reg := metrics.NewRegistry(metrics.Options{BootID: "boot_real", Profile: "lean"})
		met, err := procwatch.NewRegistryMetrics(reg)
		if err != nil {
			t.Fatalf("NewRegistryMetrics: %v", err)
		}

		var (
			mu      sync.Mutex
			notices []procwatch.ThreadNotice
			audits  []procwatch.AuditEvent
		)
		w := procwatch.NewWatcher(procwatch.WatcherOptions{
			Caps:      limits.For(limits.Lean, limits.DiskNormal),
			Executors: mgr,
			Lifecycle: mgr,
			BuilddPIDs: func() []int {
				return []int{builddCmd.Process.Pid}
			},
			ScanInterval: procwatch.DefaultScanInterval, // real 5 s interval
			KillGrace:    200 * time.Millisecond,
			Notifier: procwatch.ThreadNotifierFunc(func(_ context.Context, n procwatch.ThreadNotice) error {
				mu.Lock()
				notices = append(notices, n)
				mu.Unlock()
				return nil
			}),
			Audit: auditFunc(func(_ context.Context, ev procwatch.AuditEvent) error {
				mu.Lock()
				audits = append(audits, ev)
				mu.Unlock()
				return nil
			}),
			Metrics: met,
		})

		startedAt := time.Now()
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			w.Run(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			<-doneCh
		})

		// Wait for the offending xcodebuild child to be detected and killed well under 10 s!
		deadline := startedAt.Add(9500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if !pidAlive(execChildPID) {
				mu.Lock()
				hasNotice := len(notices) > 0
				mu.Unlock()
				if hasNotice {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		elapsed := time.Since(startedAt)

		if pidAlive(execChildPID) {
			t.Fatalf("offending xcodebuild (PID %d) still alive after %v", execChildPID, elapsed)
		}
		if elapsed >= 10*time.Second {
			t.Fatalf("kill took %v, want < 10 s", elapsed)
		}

		// Verify fake executor itself is STILL alive (procwatch killed only the heavy tool, not the executor!).
		if !pidAlive(execCmd.Process.Pid) {
			t.Fatalf("fake executor (PID %d) was killed; procwatch must kill only offending tool subtree", execCmd.Process.Pid)
		}

		// Verify guild-buildd and its xcodebuild child are STILL alive!
		if !pidAlive(builddCmd.Process.Pid) || !pidAlive(builddChildPID) {
			t.Fatalf("guild-buildd tree was killed! buildd(%d)=%v child(%d)=%v",
				builddCmd.Process.Pid, pidAlive(builddCmd.Process.Pid),
				builddChildPID, pidAlive(builddChildPID))
		}

		mu.Lock()
		gotNotices := append([]procwatch.ThreadNotice(nil), notices...)
		gotAudits := append([]procwatch.AuditEvent(nil), audits...)
		mu.Unlock()

		if len(gotNotices) < 1 || gotNotices[0].Key != procwatch.NoticeKeyKilled || gotNotices[0].ThreadID != "thr_real_bypass" {
			t.Fatalf("notices = %+v, want procwatch.killed for thr_real_bypass", gotNotices)
		}
		if !strings.Contains(gotNotices[0].Message, procwatch.CanonicalQueueNoticeMessage) {
			t.Fatalf("notice message %q missing canonical queue guidance", gotNotices[0].Message)
		}
		if len(gotAudits) < 1 || gotAudits[0].Action != procwatch.AuditActionKill {
			t.Fatalf("audits = %+v, want procwatch.kill", gotAudits)
		}

		var sb strings.Builder
		if err := reg.WriteText(&sb); err != nil {
			t.Fatalf("WriteText: %v", err)
		}
		if !strings.Contains(sb.String(), `guild_procwatch_kills_total{tool="xcodebuild"} 1`) {
			t.Fatalf("metrics missing xcodebuild kill count:\n%s", sb.String())
		}
	})

	t.Run("detects_script_xcodebuild_spawned_after_watcher_start_under_10s", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// Fake executor spawns a shell script named `xcodebuild` AFTER the watcher's initial scan,
		// proving the periodic 5 s poll catches newly spawned bypass processes within < 10 s!
		execChildPIDFile := filepath.Join(tmpDir, "exec-script-child.pid")
		triggerFile := filepath.Join(tmpDir, "spawn-trigger")
		execScript := fmt.Sprintf(`while [ ! -f "%s" ]; do "%s" 0.05; done
"%s" &
child=$!
echo "$child" > "%s"
wait "$child" 2>/dev/null || true
"%s" 60
`, triggerFile, sleepPath, fakeXcodeScript, execChildPIDFile, sleepPath)
		execCmd := exec.Command("/bin/sh", "-c", execScript)
		execCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := execCmd.Start(); err != nil {
			t.Fatalf("start fake executor: %v", err)
		}
		t.Cleanup(func() {
			_ = syscall.Kill(-execCmd.Process.Pid, syscall.SIGKILL)
			_ = execCmd.Wait()
		})

		mgr, err := procwatch.NewLifecycleManager(procwatch.LifecycleOptions{
			Caps: limits.For(limits.Lean, limits.DiskNormal),
		})
		if err != nil {
			t.Fatalf("NewLifecycleManager: %v", err)
		}
		_, _ = mgr.Register(procwatch.ExecutorSpec{
			ID:       "exec_script_test",
			Kind:     adapters.KindCodex,
			ThreadID: "thr_script_bypass",
			TurnID:   "trn_script_bypass",
			PID:      execCmd.Process.Pid,
			PGID:     execCmd.Process.Pid,
		})

		var (
			mu      sync.Mutex
			notices []procwatch.ThreadNotice
		)
		w := procwatch.NewWatcher(procwatch.WatcherOptions{
			Caps:         limits.For(limits.Lean, limits.DiskNormal),
			Executors:    mgr,
			ScanInterval: 250 * time.Millisecond,
			KillGrace:    200 * time.Millisecond,
			Notifier: procwatch.ThreadNotifierFunc(func(_ context.Context, n procwatch.ThreadNotice) error {
				mu.Lock()
				notices = append(notices, n)
				mu.Unlock()
				return nil
			}),
		})

		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			w.Run(ctx)
		}()
		t.Cleanup(func() {
			cancel()
			<-doneCh
		})

		// Let initial scan complete, then trigger the bypass xcodebuild script.
		time.Sleep(150 * time.Millisecond)
		triggerAt := time.Now()
		if err := os.WriteFile(triggerFile, []byte("go"), 0o600); err != nil {
			t.Fatalf("write trigger: %v", err)
		}
		childPID := waitForPIDFile(t, execChildPIDFile, 3*time.Second)

		deadline := triggerAt.Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if !pidAlive(childPID) {
				mu.Lock()
				got := len(notices)
				mu.Unlock()
				if got > 0 {
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		if pidAlive(childPID) {
			t.Fatalf("script xcodebuild (PID %d) still alive after %v", childPID, time.Since(triggerAt))
		}
		if !pidAlive(execCmd.Process.Pid) {
			t.Fatalf("executor (PID %d) was unexpectedly killed", execCmd.Process.Pid)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(notices) != 1 || notices[0].Tool != "xcodebuild" {
			t.Fatalf("notices = %+v, want 1 xcodebuild notice", notices)
		}
	})
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 1 {
				return pid
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for PID file %s", path)
	return 0
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

type auditFunc func(ctx context.Context, ev procwatch.AuditEvent) error

func (f auditFunc) Record(ctx context.Context, ev procwatch.AuditEvent) error {
	return f(ctx, ev)
}
