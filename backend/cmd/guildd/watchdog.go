package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
)

const (
	watchdogStallMarkerFile = "watchdog-stall.json"
	restartHistoryFile      = "restart-history.json"
	restartLoopWindow       = 5 * time.Minute
	restartLoopThreshold    = 5
)

// watchdog fires onStall once when Tick has not been called for timeout (Dev Plan WP-013 step 4).
// guildd's onStall persists a stall marker under $GH/run/ and exits non-zero so launchd restarts it.
type watchdog struct {
	timeout time.Duration
	onStall func(since time.Duration)

	mu   sync.Mutex
	last time.Time
}

func newWatchdog(timeout time.Duration, onStall func(since time.Duration)) *watchdog {
	return &watchdog{timeout: timeout, onStall: onStall, last: time.Now()}
}

// Tick records that the main loop is alive.
func (w *watchdog) Tick() {
	w.mu.Lock()
	w.last = time.Now()
	w.mu.Unlock()
}

func (w *watchdog) sinceTick() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Since(w.last)
}

// Run checks four times per timeout until ctx ends or the watchdog fires.
func (w *watchdog) Run(ctx context.Context) {
	t := time.NewTicker(max(w.timeout/4, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if since := w.sinceTick(); since > w.timeout {
				w.onStall(since)
				return
			}
		}
	}
}

// watchdogStallMarker is persisted under $GH/run/watchdog-stall.json right before a watchdog-triggered
// stall exit so the restarted guildd process raises a `watchdog_restart` alert on boot (WP-130).
type watchdogStallMarker struct {
	BootID      string `json:"boot_id"`
	FiredAt     int64  `json:"fired_at"` // ms UTC
	SinceLastMs int64  `json:"since_last_ms"`
	TimeoutMs   int64  `json:"timeout_ms"`
	PID         int    `json:"pid"`
}

func watchdogMarkerPath(hubRoot string) string {
	return filepath.Join(hubRoot, "run", watchdogStallMarkerFile)
}

func restartHistoryPath(hubRoot string) string {
	return filepath.Join(hubRoot, "run", restartHistoryFile)
}

func writeWatchdogStallMarker(hubRoot string, m watchdogStallMarker) error {
	if hubRoot == "" {
		return errors.New("watchdog marker: hub root is empty")
	}
	return writeJSONFileAtomic(watchdogMarkerPath(hubRoot), m)
}

func consumeWatchdogStallMarker(hubRoot string) (*watchdogStallMarker, bool, error) {
	if hubRoot == "" {
		return nil, false, nil
	}
	p := watchdogMarkerPath(hubRoot)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	// Always remove the marker once observed so subsequent clean boots do not duplicate alerts.
	rmErr := os.Remove(p)
	var m watchdogStallMarker
	if uerr := json.Unmarshal(raw, &m); uerr != nil {
		return &watchdogStallMarker{}, true, errors.Join(fmt.Errorf("parse watchdog marker: %w", uerr), rmErr)
	}
	return &m, true, rmErr
}

// recordWatchdogRestartHistory appends nowMs to $GH/run/restart-history.json, prunes entries older
// than restartLoopWindow (5 min), and returns the number of restarts inside the window (Master Plan C23).
func recordWatchdogRestartHistory(hubRoot string, now time.Time) (int, error) {
	p := restartHistoryPath(hubRoot)
	nowMs := now.UTC().UnixMilli()
	cutoffMs := now.UTC().Add(-restartLoopWindow).UnixMilli()

	var timestamps []int64
	if raw, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(raw, &timestamps)
	}
	kept := make([]int64, 0, len(timestamps)+1)
	for _, ts := range timestamps {
		if ts >= cutoffMs && ts <= nowMs+int64(time.Minute/time.Millisecond) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, nowMs)
	if err := writeJSONFileAtomic(p, kept); err != nil {
		return len(kept), err
	}
	return len(kept), nil
}

// handleWatchdogRestartOnBoot inspects $GH/run/watchdog-stall.json on startup. When present, it
// raises a `watchdog_restart` alert via raiser (severity "warning", or "critical" + safe mode when
// >= 5 watchdog restarts occurred within 5 minutes per Master Plan C23) and writes an audit entry.
func handleWatchdogRestartOnBoot(
	ctx context.Context,
	hubRoot string,
	currentBootID string,
	now time.Time,
	raiser hubstatus.AlertRaiser,
	auditLog *audit.Log,
	logger *slog.Logger,
) (restarted bool, safeMode bool, err error) {
	marker, found, consumeErr := consumeWatchdogStallMarker(hubRoot)
	if !found {
		return false, false, consumeErr
	}
	if consumeErr != nil && logger != nil {
		logger.Warn("watchdog marker had read/cleanup error; still raising watchdog_restart alert", "err", consumeErr)
	}

	recentCount, histErr := recordWatchdogRestartHistory(hubRoot, now)
	if histErr != nil && logger != nil {
		logger.Warn("watchdog restart history update failed", "err", histErr)
	}

	severity := "warning"
	if recentCount >= restartLoopThreshold {
		safeMode = true
		severity = "critical"
	}

	dedupeSuffix := marker.BootID
	if dedupeSuffix == "" {
		dedupeSuffix = currentBootID
	}
	detail := map[string]any{
		"previous_boot_id":     marker.BootID,
		"current_boot_id":      currentBootID,
		"fired_at":             marker.FiredAt,
		"since_last_ms":        marker.SinceLastMs,
		"timeout_ms":           marker.TimeoutMs,
		"recent_restart_count": recentCount,
		"safe_mode":            safeMode,
	}

	var errs []error
	if raiser != nil {
		if rerr := raiser.Raise(ctx, hubstatus.AlertOccurrence{
			Kind:       "watchdog_restart",
			Severity:   severity,
			Source:     "C23 supervision",
			SubjectRef: currentBootID,
			DedupeKey:  "watchdog_restart:" + dedupeSuffix,
			Detail:     detail,
		}); rerr != nil {
			errs = append(errs, fmt.Errorf("raise watchdog_restart alert: %w", rerr))
		}
	}

	if auditLog != nil {
		if _, aerr := auditLog.Append(ctx, audit.Entry{
			Actor:   "system",
			Action:  "hub.watchdog_restarted",
			Target:  currentBootID,
			Details: detail,
		}); aerr != nil {
			errs = append(errs, fmt.Errorf("audit hub.watchdog_restarted: %w", aerr))
		}
		if safeMode {
			if _, serr := auditLog.Append(ctx, audit.Entry{
				Actor:   "system",
				Action:  "hub.safe_mode",
				Target:  currentBootID,
				Details: detail,
			}); serr != nil {
				errs = append(errs, fmt.Errorf("audit hub.safe_mode: %w", serr))
			}
		}
	}

	return true, safeMode, errors.Join(errs...)
}

func writeJSONFileAtomic(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".run-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	keep = true
	return nil
}
