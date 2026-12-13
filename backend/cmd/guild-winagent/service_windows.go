//go:build windows

package main

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const defaultServiceName = "GuildHallWinAgent"

func isWindowsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

type winAgentSvcHandler struct {
	runFn func(ctx context.Context) error
}

func (h *winAgentSvcHandler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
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
				case <-time.After(15 * time.Second):
				}
				return false, 0
			}
		}
	}
}

func runWindowsService(name string, runFn func(ctx context.Context) error) error {
	return svc.Run(name, &winAgentSvcHandler{runFn: runFn})
}

func installWindowsService(name, exePath string, args []string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect SCM: %w", err)
	}
	defer func() { _ = m.Disconnect() }()

	if existing, err := m.OpenService(name); err == nil {
		_ = existing.Close()
		return fmt.Errorf("service %q already exists", name)
	}

	s, err := m.CreateService(name, exePath, mgr.Config{
		DisplayName:      "Guild Hall Windows VM Build Agent",
		Description:      "Executes Guild Hall Windows VM build jobs over the host-only channel",
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
	}, args...)
	if err != nil {
		return fmt.Errorf("create service %q: %w", name, err)
	}
	defer func() { _ = s.Close() }()

	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
	}, 3600)
	return nil
}

func uninstallWindowsService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect SCM: %w", err)
	}
	defer func() { _ = m.Disconnect() }()

	s, err := m.OpenService(name)
	if err != nil {
		return nil
	}
	defer func() { _ = s.Close() }()

	_, _ = s.Control(svc.Stop)
	return s.Delete()
}
