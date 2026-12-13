//go:build linux

package winbuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// DefaultLinuxNodeServiceName is the canonical systemd unit name for Linux build nodes (Dev Plan §20.20).
const DefaultLinuxNodeServiceName = "guildhall-node.service"

// ServiceInstallOptions configures platform service installation (Linux systemd unit).
type ServiceInstallOptions struct {
	ServiceName string
	BinaryPath  string
	HomeDir     string
	Account     string
	Password    string
	User        string
	UnitDir     string
	Start       bool
}

// ServiceStatusInfo summarizes the state of the systemd unit.
type ServiceStatusInfo struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Detail    string `json:"detail,omitempty"`
}

// IsRunningAsWindowsService is always false on Linux.
func IsRunningAsWindowsService() bool { return false }

// RunAsPlatformService executes runFn directly on Linux (systemd manages the foreground process).
func RunAsPlatformService(_ string, runFn func(ctx context.Context) error) error {
	return runFn(context.Background())
}

// RenderSystemdUnit produces the systemd unit content for a Linux Android-only build node (Dev Plan §20.20).
func RenderSystemdUnit(opts ServiceInstallOptions) string {
	user := strings.TrimSpace(opts.User)
	if user == "" {
		user = "guildnode"
	}
	return fmt.Sprintf(`[Unit]
Description=Guild Hall Build Node (Android-only Linux)
After=network-online.target tailscaled.service
Wants=network-online.target

[Service]
Type=simple
User=%s
Group=%s
Environment=GUILDHALL_NODE_HOME=%s
ExecStart=%s --node run --home %s
Restart=on-failure
RestartSec=10
Nice=5
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
`, user, user, opts.HomeDir, opts.BinaryPath, opts.HomeDir)
}

// InstallPlatformService writes `/etc/systemd/system/guildhall-node.service` (or opts.UnitDir)
// and optionally runs `systemctl daemon-reload` and `systemctl enable --now`.
func InstallPlatformService(ctx context.Context, opts ServiceInstallOptions) (string, error) {
	unitName := strings.TrimSpace(opts.ServiceName)
	if unitName == "" {
		unitName = DefaultLinuxNodeServiceName
	}
	if !strings.HasSuffix(unitName, ".service") {
		unitName += ".service"
	}
	unitDir := strings.TrimSpace(opts.UnitDir)
	if unitDir == "" {
		unitDir = "/etc/systemd/system"
	}
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return "", fmt.Errorf("winbuild: create systemd unit dir %q: %w", unitDir, err)
	}
	unitPath := filepath.Join(unitDir, unitName)
	content := RenderSystemdUnit(opts)
	if err := os.WriteFile(unitPath, []byte(content), 0o644); err != nil {
		return "", fmt.Errorf("winbuild: write systemd unit %q: %w", unitPath, err)
	}
	if opts.Start {
		if out, err := exec.CommandContext(ctx, "systemctl", "daemon-reload").CombinedOutput(); err != nil {
			return unitPath, fmt.Errorf("winbuild: systemctl daemon-reload: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		if out, err := exec.CommandContext(ctx, "systemctl", "enable", "--now", unitName).CombinedOutput(); err != nil {
			return unitPath, fmt.Errorf("winbuild: systemctl enable --now %s: %w (%s)", unitName, err, strings.TrimSpace(string(out)))
		}
	}
	return unitPath, nil
}

// UninstallPlatformService stops, disables, and removes the Linux systemd unit.
func UninstallPlatformService(ctx context.Context, serviceName, unitDir string) error {
	unitName := strings.TrimSpace(serviceName)
	if unitName == "" {
		unitName = DefaultLinuxNodeServiceName
	}
	if !strings.HasSuffix(unitName, ".service") {
		unitName += ".service"
	}
	if strings.TrimSpace(unitDir) == "" {
		unitDir = "/etc/systemd/system"
	}
	_ = exec.CommandContext(ctx, "systemctl", "disable", "--now", unitName).Run()
	unitPath := filepath.Join(unitDir, unitName)
	if err := os.Remove(unitPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = exec.CommandContext(ctx, "systemctl", "daemon-reload").Run()
	return nil
}

// InspectPlatformService returns installation and active state of the systemd unit.
func InspectPlatformService(ctx context.Context, serviceName, unitDir string) ServiceStatusInfo {
	unitName := strings.TrimSpace(serviceName)
	if unitName == "" {
		unitName = DefaultLinuxNodeServiceName
	}
	if !strings.HasSuffix(unitName, ".service") {
		unitName += ".service"
	}
	if strings.TrimSpace(unitDir) == "" {
		unitDir = "/etc/systemd/system"
	}
	unitPath := filepath.Join(unitDir, unitName)
	info := ServiceStatusInfo{Name: unitName, Detail: unitPath}
	if _, err := os.Stat(unitPath); err == nil {
		info.Installed = true
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "is-active", unitName).CombinedOutput(); err == nil {
		info.Running = strings.TrimSpace(string(out)) == "active"
	}
	return info
}
