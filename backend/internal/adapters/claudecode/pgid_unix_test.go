//go:build unix

package claudecode_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/claudecode"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// TestClaudeCode_RealProcessGroupKill verifies that ExecLauncher spawns subprocesses with
// Setpgid: true and that stopping/closing kills both the child and any spawned grandchild
// process in the process group with zero orphans left behind (Master Plan C5, WP-103).
func TestClaudeCode_RealProcessGroupKill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	grandchildPIDFile := filepath.Join(tmp, "grandchild.pid")
	scriptPath := filepath.Join(tmp, "fake-claude.sh")

	// Helper shell script mimicking `claude`: spawns a detached grandchild (`sleep 60`),
	// writes grandchild PID to file, emits stream-json `system/init`, and blocks forever.
	script := `#!/bin/sh
sleep 60 &
GC_PID=$!
echo "$GC_PID" > "` + grandchildPIDFile + `"
printf '{"type":"system","subtype":"init","session_id":"cc_real_pgid_1"}\n'
wait "$GC_PID"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write helper script: %v", err)
	}

	adp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		RunDir:        filepath.Join(tmp, "run"),
		ShimsDir:      filepath.Join(tmp, "shims"),
		BasePATH:      "/usr/bin:/bin",
		KillGrace:     250 * time.Millisecond,
		InitWait:      2 * time.Second,
		Launcher: &claudecode.ExecLauncher{
			Binary:    scriptPath,
			KillGrace: 250 * time.Millisecond,
		},
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_pgid",
		OrgID:    "org_pgid",
		WorkDir:  tmp,
	})
	if err != nil {
		t.Fatalf("EnsureSession real subprocess: %v", err)
	}
	if ref.ID != "cc_real_pgid_1" {
		t.Fatalf("SessionRef.ID = %q, want cc_real_pgid_1", ref.ID)
	}

	// Read grandchild PID and verify it is alive before Close.
	gcPID := waitForPIDFile(t, grandchildPIDFile)
	if err := syscall.Kill(gcPID, 0); err != nil {
		t.Fatalf("expected grandchild pid %d alive before Close, got err=%v", gcPID, err)
	}

	// Close must terminate the entire process group (-pgid), killing both child and grandchild.
	if err := adp.Close(ctx, ref); err != nil {
		t.Fatalf("Close: %v", err)
	}

	waitForPIDDead(t, gcPID)
}

func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			s := strings.TrimSpace(string(raw))
			if pid, perr := strconv.Atoi(s); perr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for grandchild PID file %s", path)
	return 0
}

func waitForPIDDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Clean up stray sleep if test fails so CI does not leak processes.
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process-group kill", pid)
}
