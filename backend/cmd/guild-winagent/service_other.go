//go:build !windows

package main

import (
	"context"
	"errors"
)

const defaultServiceName = "GuildHallWinAgent"

func isWindowsService() bool { return false }

func runWindowsService(_ string, runFn func(ctx context.Context) error) error {
	return runFn(context.Background())
}

func installWindowsService(_ string, _ string, _ []string) error {
	return errors.New("windows service installation is only supported on Windows")
}

func uninstallWindowsService(_ string) error {
	return errors.New("windows service uninstallation is only supported on Windows")
}
