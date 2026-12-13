//go:build unix

package acp_test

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
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/acp"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// TestACP_RealProcessGroupKill verifies that acp.ExecLauncher spawns the ACP subprocess with
// Setpgid: true and that StopIdle / Shutdown terminates both the child and any spawned grandchild
// process in the process group with zero orphans (Master Plan C5, WP-303).
func TestACP_RealProcessGroupKill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	grandchildPIDFile := filepath.Join(tmp, "acp-grandchild.pid")
	scriptPath := filepath.Join(tmp, "fake-acp-agent.sh")

	script := `#!/bin/sh
sleep 60 &
GC_PID=$!
echo "$GC_PID" > "` + grandchildPIDFile + `"
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":1,"agentInfo":{"name":"real-pgid-acp","version":"1.0.0"},"agentCapabilities":{"loadSession":true}}}\n'
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"acp_pgid_sess_1"}}\n'
      ;;
  esac
done
wait "$GC_PID"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write helper script: %v", err)
	}

	adp := acp.NewAdapter(acp.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		ShimsDir:      filepath.Join(tmp, "shims"),
		BasePATH:      "/usr/bin:/bin",
		KillGrace:     250 * time.Millisecond,
		RPCTimeout:    3 * time.Second,
		Agent: acp.AgentProfile{
			Name:   "fake-pgid-acp",
			Binary: scriptPath,
		},
		Launcher: &acp.ExecLauncher{
			Binary:    scriptPath,
			KillGrace: 250 * time.Millisecond,
		},
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_acp_pgid",
		OrgID:    "org_acp_pgid",
		WorkDir:  tmp,
	})
	if err != nil {
		t.Fatalf("EnsureSession real subprocess: %v", err)
	}
	if ref.ID != "acp_pgid_sess_1" {
		t.Fatalf("SessionRef.ID = %q, want acp_pgid_sess_1", ref.ID)
	}

	gcPID := waitForPIDFile(t, grandchildPIDFile)
	if err := syscall.Kill(gcPID, 0); err != nil {
		t.Fatalf("expected grandchild pid %d alive before StopIdle, got err=%v", gcPID, err)
	}

	if stopped := adp.StopIdle(ctx, 0); stopped != 1 {
		t.Fatalf("StopIdle(0) = %d, want 1", stopped)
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
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process-group kill", pid)
}
