//go:build darwin

package node

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// LaunchAgentManager installs, inspects, and unloads `com.guildhall.buildnode` in the user's
// macOS LaunchAgents session (`gui/<uid>`).
type LaunchAgentManager struct {
	PlistDir string // defaults to ~/Library/LaunchAgents
	UID      int    // defaults to os.Getuid() when <= 0
	RunCmd   CmdRunner
}

// DefaultLaunchAgentsDir returns ~/Library/LaunchAgents.
func DefaultLaunchAgentsDir() (string, error) {
	uh, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(uh, "Library", "LaunchAgents"), nil
}

func (m *LaunchAgentManager) plistPath(label string) (string, error) {
	if label == "" {
		label = LaunchAgentLabel
	}
	dir := strings.TrimSpace(m.PlistDir)
	if dir == "" {
		var err error
		dir, err = DefaultLaunchAgentsDir()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, label+".plist"), nil
}

func (m *LaunchAgentManager) uid() int {
	if m.UID > 0 {
		return m.UID
	}
	return os.Getuid()
}

func (m *LaunchAgentManager) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	if m.RunCmd != nil {
		return m.RunCmd(ctx, nil, name, args...)
	}
	return DefaultCmdRunner(ctx, nil, name, args...)
}

// Install writes the rendered plist and loads it via `launchctl bootstrap gui/<uid> <plist>`
// unless load == false (useful for offline rendering/testing).
func (m *LaunchAgentManager) Install(ctx context.Context, cfg LaunchAgentConfig, load bool) (string, error) {
	if cfg.Label == "" {
		cfg.Label = LaunchAgentLabel
	}
	layout := LayoutFor(cfg.NodeHome)
	if err := EnsureLayout(layout); err != nil {
		return "", err
	}
	data, err := RenderLaunchAgentPlist(cfg)
	if err != nil {
		return "", err
	}
	plistPath, err := m.plistPath(cfg.Label)
	if err != nil {
		return "", err
	}
	if err := atomicWriteFile(plistPath, data, 0o644); err != nil {
		return "", fmt.Errorf("node: write plist %q: %w", plistPath, err)
	}
	if load {
		domain := fmt.Sprintf("gui/%d", m.uid())
		target := domain + "/" + cfg.Label
		// Best-effort bootout of any previous definition before bootstrapping the updated plist.
		_, _ = m.run(ctx, "launchctl", "bootout", target)
		if out, err := m.run(ctx, "launchctl", "bootstrap", domain, plistPath); err != nil {
			return plistPath, fmt.Errorf("node: launchctl bootstrap %s: %w (%s)", domain, err, strings.TrimSpace(string(out)))
		}
	}
	return plistPath, nil
}

// Uninstall unloads the LaunchAgent (ignoring not-loaded) and removes its plist file.
func (m *LaunchAgentManager) Uninstall(ctx context.Context, label string) error {
	if label == "" {
		label = LaunchAgentLabel
	}
	target := fmt.Sprintf("gui/%d/%s", m.uid(), label)
	_, _ = m.run(ctx, "launchctl", "bootout", target)

	plistPath, err := m.plistPath(label)
	if err != nil {
		return err
	}
	if err := os.Remove(plistPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("node: remove plist %q: %w", plistPath, err)
	}
	return nil
}

var reLaunchctlPID = regexp.MustCompile(`(?m)^\s*pid\s*=\s*([0-9]+)`)

// Status inspects plist installation and live `launchctl print gui/<uid>/com.guildhall.buildnode`.
func (m *LaunchAgentManager) Status(ctx context.Context, label string) ServiceStatus {
	if label == "" {
		label = LaunchAgentLabel
	}
	plistPath, _ := m.plistPath(label)
	st := ServiceStatus{
		Label:     label,
		PlistPath: plistPath,
	}
	if plistPath != "" {
		if _, err := os.Stat(plistPath); err == nil {
			st.Installed = true
		}
	}
	target := fmt.Sprintf("gui/%d/%s", m.uid(), label)
	if out, err := m.run(ctx, "launchctl", "print", target); err == nil {
		st.Loaded = true
		if match := reLaunchctlPID.FindStringSubmatch(string(out)); len(match) >= 2 {
			if pid, perr := strconv.Atoi(match[1]); perr == nil && pid > 0 {
				st.PID = pid
			}
		}
	}
	return st
}
