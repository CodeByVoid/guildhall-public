//go:build unix

package recovery

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// OSProcessTerminator sends SIGTERM, waits up to Grace for exit, then sends SIGKILL.
type OSProcessTerminator struct {
	Grace time.Duration
}

// NewOSProcessTerminator creates a Unix process terminator with grace between SIGTERM and SIGKILL.
func NewOSProcessTerminator(grace time.Duration) *OSProcessTerminator {
	if grace <= 0 {
		grace = 2 * time.Second
	}
	return &OSProcessTerminator{Grace: grace}
}

// Terminate stops pid if it is still alive. PIDs <= 1 or the current guildd process are refused.
func (t *OSProcessTerminator) Terminate(ctx context.Context, pid int, _ string) (bool, error) {
	if pid <= 1 || pid == os.Getpid() {
		return false, fmt.Errorf("refusing to terminate unsafe pid %d", pid)
	}
	if err := unix.Kill(pid, unix.SIGTERM); err != nil {
		if errors.Is(err, unix.ESRCH) {
			return false, nil
		}
		return false, fmt.Errorf("SIGTERM pid %d: %w", pid, err)
	}

	deadline := time.NewTimer(t.Grace)
	defer deadline.Stop()
	poll := time.NewTicker(25 * time.Millisecond)
	defer poll.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-poll.C:
			if err := unix.Kill(pid, 0); errors.Is(err, unix.ESRCH) {
				return true, nil
			}
		case <-deadline.C:
			if err := unix.Kill(pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
				return false, fmt.Errorf("SIGKILL pid %d: %w", pid, err)
			}
			return true, nil
		}
	}
}
