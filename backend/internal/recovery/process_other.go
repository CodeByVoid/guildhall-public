//go:build !unix

package recovery

import (
	"context"
	"fmt"
	"os"
	"time"
)

// OSProcessTerminator terminates processes on non-Unix platforms via os.FindProcess.
type OSProcessTerminator struct {
	Grace time.Duration
}

// NewOSProcessTerminator creates a platform process terminator.
func NewOSProcessTerminator(grace time.Duration) *OSProcessTerminator {
	return &OSProcessTerminator{Grace: grace}
}

// Terminate stops pid if it is still alive.
func (t *OSProcessTerminator) Terminate(_ context.Context, pid int, _ string) (bool, error) {
	if pid <= 1 || pid == os.Getpid() {
		return false, fmt.Errorf("refusing to terminate unsafe pid %d", pid)
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false, nil
	}
	if err := p.Kill(); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
