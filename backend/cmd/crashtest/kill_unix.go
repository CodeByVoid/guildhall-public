//go:build unix

package main

import (
	"errors"

	"golang.org/x/sys/unix"
)

// deliverSIGKILL sends a hard SIGKILL (kill -9) to pid (Dev Plan §16.4).
func deliverSIGKILL(pid int) error {
	if pid <= 1 {
		return errors.New("crashtest: refusing to SIGKILL invalid pid")
	}
	if err := unix.Kill(pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

// isProcessAlive reports whether pid still exists in the OS process table.
func isProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}
