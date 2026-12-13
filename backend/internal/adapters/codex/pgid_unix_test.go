//go:build unix

package codex_test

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
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/codex"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// TestCodex_RealProcessGroupKill verifies that codex.ExecLauncher spawns `codex app-server`
// with Setpgid: true and that stopping/shutting down terminates both the child and any
// spawned grandchild process in the process group with zero orphans (Master Plan C5, WP-103).
func TestCodex_RealProcessGroupKill(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	grandchildPIDFile := filepath.Join(tmp, "codex-grandchild.pid")
	scriptPath := filepath.Join(tmp, "fake-codex-app-server.sh")

	// Minimal shell helper speaking line-delimited JSON-RPC initialize & thread/start,
	// spawning a background grandchild (`sleep 60`), and ignoring `shutdown` so process-group
	// SIGTERM/SIGKILL teardown is genuinely exercised.
	script := `#!/bin/sh
sleep 60 &
GC_PID=$!
echo "$GC_PID" > "` + grandchildPIDFile + `"
while IFS= read -r line; do
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"serverInfo":{"name":"real-pgid-codex"}}}\n'
      ;;
    *'"method":"thread/start"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{"thread":{"id":"cdx_pgid_thr_1"}}}\n'
      ;;
    *'"method":"shutdown"'*)
      # Ignore shutdown RPC intentionally so SIGTERM/SIGKILL must tear down the process group.
      sleep 60
      ;;
  esac
done
wait "$GC_PID"
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write helper script: %v", err)
	}

	adp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		ShimsDir:      filepath.Join(tmp, "shims"),
		BasePATH:      "/usr/bin:/bin",
		KillGrace:     250 * time.Millisecond,
		RPCTimeout:    3 * time.Second,
		Launcher: &codex.ExecLauncher{
			Binary:    scriptPath,
			KillGrace: 250 * time.Millisecond,
		},
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_cdx_pgid",
		OrgID:    "org_cdx_pgid",
		WorkDir:  tmp,
	})
	if err != nil {
		t.Fatalf("EnsureSession real subprocess: %v", err)
	}
	if ref.ID != "cdx_pgid_thr_1" {
		t.Fatalf("SessionRef.ID = %q, want cdx_pgid_thr_1", ref.ID)
	}

	gcPID := waitForPIDFile(t, grandchildPIDFile)
	if err := syscall.Kill(gcPID, 0); err != nil {
		t.Fatalf("expected grandchild pid %d alive before StopIdle, got err=%v", gcPID, err)
	}

	// StopIdle(0) stops the idle org server and must kill the entire process group (-pgid).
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
