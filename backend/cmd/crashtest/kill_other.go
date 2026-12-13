//go:build !unix

package main

import (
	"errors"
	"os"
)

// deliverSIGKILL terminates pid forcefully on non-Unix platforms.
func deliverSIGKILL(pid int) error {
	if pid <= 1 {
		return errors.New("crashtest: refusing to kill invalid pid")
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return nil
	}
	if err := p.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

// isProcessAlive is best-effort on non-Unix platforms.
func isProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	_, err := os.FindProcess(pid)
	return err == nil
}
