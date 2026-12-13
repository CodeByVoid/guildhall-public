//go:build !windows && !linux

package winbuild

import (
	"context"
	"errors"
)

// ServiceInstallOptions configures platform service installation.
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

// ServiceStatusInfo summarizes the state of the platform service.
type ServiceStatusInfo struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Detail    string `json:"detail,omitempty"`
}

// IsRunningAsWindowsService is false on non-Windows platforms.
func IsRunningAsWindowsService() bool { return false }

// RunAsPlatformService executes runFn directly on non-Windows platforms.
func RunAsPlatformService(_ string, runFn func(ctx context.Context) error) error {
	return runFn(context.Background())
}

// InstallPlatformService is handled by Windows SCM or Linux systemd on those targets.
func InstallPlatformService(_ context.Context, _ ServiceInstallOptions) (string, error) {
	return "", errors.New("winbuild: platform service install is supported on windows and linux")
}

// UninstallPlatformService is a no-op stub on non-Windows/non-Linux platforms.
func UninstallPlatformService(_ context.Context, _, _ string) error {
	return nil
}

// InspectPlatformService returns an uninstalled status on non-Windows/non-Linux platforms.
func InspectPlatformService(_ context.Context, serviceName, _ string) ServiceStatusInfo {
	return ServiceStatusInfo{Name: serviceName}
}
