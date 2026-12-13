//go:build unix

package procwatch

import (
	"context"
	"errors"
	"os"
	"slices"
	"syscall"
	"time"
)

type unixProcessKiller struct{}

// SystemProcessKiller terminates offending heavy build tool subtrees with SIGTERM -> grace -> SIGKILL.
func SystemProcessKiller() ProcessKiller {
	return unixProcessKiller{}
}

func (unixProcessKiller) KillTree(
	ctx context.Context,
	root ProcessInfo,
	subtree []ProcessInfo,
	execPGID int,
	grace time.Duration,
) ([]int, error) {
	if grace <= 0 {
		grace = DefaultKillGrace
	}
	selfPID := os.Getpid()
	selfPGID, _ := syscall.Getpgid(selfPID)

	targetSet := make(map[int]struct{}, len(subtree)+1)
	if root.PID > 1 && root.PID != selfPID {
		targetSet[root.PID] = struct{}{}
	}
	for _, p := range subtree {
		if p.PID > 1 && p.PID != selfPID {
			targetSet[p.PID] = struct{}{}
		}
	}
	if len(targetSet) == 0 {
		return nil, nil
	}

	targets := make([]int, 0, len(targetSet))
	for pid := range targetSet {
		targets = append(targets, pid)
	}
	slices.Sort(targets)

	// Only signal the process group if the offending tool created its own distinct process group
	// separate from both the executor's PGID and guildd's PGID, so we NEVER kill the executor itself.
	safePGID := root.PGID > 1 && root.PGID == root.PID && root.PGID != execPGID && root.PGID != selfPGID

	// Phase 1: SIGTERM.
	if safePGID {
		_ = syscall.Kill(-root.PGID, syscall.SIGTERM)
	}
	for _, pid := range targets {
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}

	// Wait up to grace, returning immediately once every target PID has exited.
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !anyProcessAlive(targets) {
			return targets, nil
		}
		select {
		case <-ctx.Done():
			// Escalate to SIGKILL immediately on cancellation so offending tools do not leak.
			goto forceKill
		case <-time.After(25 * time.Millisecond):
		}
	}

forceKill:
	// Phase 2: SIGKILL any survivors.
	if safePGID {
		_ = syscall.Kill(-root.PGID, syscall.SIGKILL)
	}
	for _, pid := range targets {
		if isProcessAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}

	// Brief reap poll so callers immediately observe dead processes.
	reapDeadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(reapDeadline) {
		if !anyProcessAlive(targets) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return targets, nil
}

func anyProcessAlive(pids []int) bool {
	for _, pid := range pids {
		if isProcessAlive(pid) {
			return true
		}
	}
	return false
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func currentProcessPGID() int {
	pgid, err := syscall.Getpgid(os.Getpid())
	if err != nil {
		return 0
	}
	return pgid
}
