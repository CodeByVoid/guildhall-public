//go:build !darwin

package node

import (
	"context"
	"errors"
)

// LaunchAgentManager manages macOS LaunchAgent lifecycle (no-op stub on non-darwin platforms).
type LaunchAgentManager struct {
	PlistDir string
	UID      int
	RunCmd   CmdRunner
}

// Install is only supported on macOS.
func (m *LaunchAgentManager) Install(_ context.Context, _ LaunchAgentConfig, _ bool) (string, error) {
	return "", errors.New("node: LaunchAgent install is only supported on macOS")
}

// Uninstall is a no-op on non-macOS platforms.
func (m *LaunchAgentManager) Uninstall(_ context.Context, _ string) error {
	return nil
}

// Status reports LaunchAgent unavailable on non-macOS platforms.
func (m *LaunchAgentManager) Status(_ context.Context, label string) ServiceStatus {
	if label == "" {
		label = LaunchAgentLabel
	}
	return ServiceStatus{Label: label}
}
