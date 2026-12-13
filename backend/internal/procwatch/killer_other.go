//go:build !unix

package procwatch

import (
	"context"
	"time"
)

type nopProcessKiller struct{}

// SystemProcessKiller returns a no-op killer on non-Unix hosts.
func SystemProcessKiller() ProcessKiller {
	return nopProcessKiller{}
}

func (nopProcessKiller) KillTree(context.Context, ProcessInfo, []ProcessInfo, int, time.Duration) ([]int, error) {
	return nil, nil
}

func currentProcessPGID() int { return 0 }
