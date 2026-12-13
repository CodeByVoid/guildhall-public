//go:build windows

package winbuild

import (
	"context"
	"fmt"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// DefaultWindowsNodeServiceName is the canonical Windows service name for `guild-buildd --node` (R26, Dev Plan §20.11).
const DefaultWindowsNodeServiceName = "GuildHallNode"

// ServiceInstallOptions configures platform service installation (Windows Service or Linux systemd unit).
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

// IsRunningAsWindowsService reports whether the current process was started by the Windows SCM.
func IsRunningAsWindowsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

type nodeServiceHandler struct {
	runFn func(ctx context.Context) error
}

func (h *nodeServiceHandler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	status <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- h.runFn(ctx)
	}()

	status <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case err := <-errCh:
			cancel()
			status <- svc.Status{State: svc.StopPending}
			if err != nil {
				return false, 1
			}
			return false, 0
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
				select {
				case <-errCh:
				case <-time.After(25 * time.Second):
				}
				return false, 0
			}
		}
	}
}

// RunAsPlatformService executes runFn under the Windows Service Control Manager.
func RunAsPlatformService(serviceName string, runFn func(ctx context.Context) error) error {
	if strings.TrimSpace(serviceName) == "" {
		serviceName = DefaultWindowsNodeServiceName
	}
	return svc.Run(serviceName, &nodeServiceHandler{runFn: runFn})
}

// InstallPlatformService registers and optionally starts the Windows service for `guild-buildd --node`.
func InstallPlatformService(_ context.Context, opts ServiceInstallOptions) (string, error) {
	name := strings.TrimSpace(opts.ServiceName)
	if name == "" {
		name = DefaultWindowsNodeServiceName
	}
	if strings.TrimSpace(opts.BinaryPath) == "" {
		return "", fmt.Errorf("winbuild: binary path is required to install service %q", name)
	}
	m, err := mgr.Connect()
	if err != nil {
		return "", fmt.Errorf("winbuild: connect Windows SCM: %w", err)
	}
	defer func() { _ = m.Disconnect() }()

	if existing, err := m.OpenService(name); err == nil {
		_ = existing.Close()
		return "", fmt.Errorf("winbuild: Windows service %q already exists", name)
	}

	cfg := mgr.Config{
		DisplayName:      "Guild Hall Build Node",
		Description:      "Guild Hall remote Windows build node agent (guild-buildd --node)",
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
		ServiceStartName: strings.TrimSpace(opts.Account),
		Password:         opts.Password,
	}
	args := []string{"--node", "run", "--home", opts.HomeDir}
	s, err := m.CreateService(name, opts.BinaryPath, cfg, args...)
	if err != nil {
		return "", fmt.Errorf("winbuild: create Windows service %q: %w", name, err)
	}
	defer func() { _ = s.Close() }()

	// Recovery: restart after 10 s, 3 times (Dev Plan §20.11 step 7).
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
	}, 86400)

	if opts.Start {
		if err := s.Start(); err != nil {
			return name, fmt.Errorf("winbuild: start Windows service %q: %w", name, err)
		}
	}
	return name, nil
}

// UninstallPlatformService stops and removes the Windows build node service.
func UninstallPlatformService(_ context.Context, serviceName, _ string) error {
	name := strings.TrimSpace(serviceName)
	if name == "" {
		name = DefaultWindowsNodeServiceName
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("winbuild: connect Windows SCM: %w", err)
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(name)
	if err != nil {
		return nil // Already absent.
	}
	defer func() { _ = s.Close() }()

	_, _ = s.Control(svc.Stop)
	return s.Delete()
}

// InspectPlatformService returns installation and running status of the Windows service.
func InspectPlatformService(_ context.Context, serviceName, _ string) ServiceStatusInfo {
	name := strings.TrimSpace(serviceName)
	if name == "" {
		name = DefaultWindowsNodeServiceName
	}
	info := ServiceStatusInfo{Name: name}
	m, err := mgr.Connect()
	if err != nil {
		info.Detail = err.Error()
		return info
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(name)
	if err != nil {
		return info
	}
	defer func() { _ = s.Close() }()
	info.Installed = true
	if st, err := s.Query(); err == nil {
		info.Running = st.State == svc.Running
	}
	return info
}
