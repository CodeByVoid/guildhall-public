//go:build !unix

package main

import (
	"os"
	"os/exec"
)

func tryFlockNonBlocking(_ *os.File) (bool, error) { return true, nil }

func unlockFlock(_ *os.File) {}

func setLightProcessGroup(_ *exec.Cmd) {}

func terminateLightProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func killLightProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
