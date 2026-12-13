package cleanup

import (
	"context"
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/disk"
)

// ThresholdAction summarizes the actions taken when evaluating a disk usage sample against the
// Master Plan 12.6 thresholds (70 / 80 / 85 / 90 / 95%).
type ThresholdAction struct {
	FromLevel         disk.Level `json:"from_level"`
	ToLevel           disk.Level `json:"to_level"`
	UsedPercent       float64    `json:"used_percent"`
	CleanupTriggered  int        `json:"cleanup_triggered,omitempty"` // 0, 1, 2, or 3
	CleanupEnqueued   bool       `json:"cleanup_enqueued,omitempty"`
	RunResult         *RunResult `json:"run_result,omitempty"`
	BuildsHeld        bool       `json:"builds_held"`
	WorktreeTurnsHeld bool       `json:"worktree_turns_held"`
	IntakeStopped     bool       `json:"intake_stopped"`
	AlertRaised       string     `json:"alert_raised,omitempty"` // "" | "warning" | "critical"
	AlertCleared      bool       `json:"alert_cleared,omitempty"`
	Errors            []string   `json:"errors,omitempty"`
}

// CheckDiskNow samples the hub data volume via DiskSampler (defaulting to disk.SystemSampler())
// and evaluates Master Plan 12.6 thresholds.
func (m *Manager) CheckDiskNow(ctx context.Context) (ThresholdAction, error) {
	sampler := m.diskSampler
	if sampler == nil {
		sampler = disk.SystemSampler()
	}
	sample, err := sampler.Sample(ctx, m.deleter.HubRoot())
	if err != nil {
		return ThresholdAction{}, fmt.Errorf("cleanup: sample disk %s: %w", m.deleter.HubRoot(), err)
	}
	if sample.At.IsZero() {
		sample.At = m.now()
	}
	return m.EvaluateDiskSample(ctx, sample)
}

// HandleDiskTransition reacts to a disk.Monitor transition event using the same 70/80/85/90/95%
// rules as EvaluateDiskSample.
func (m *Manager) HandleDiskTransition(ctx context.Context, tr disk.Transition) (ThresholdAction, error) {
	sample := tr.Sample
	if sample.At.IsZero() {
		sample.At = tr.At
	}
	if sample.At.IsZero() {
		sample.At = m.now()
	}
	return m.EvaluateDiskSample(ctx, sample)
}

// EvaluateDiskSample evaluates sample against Master Plan 12.6 thresholds (70 / 80 / 85 / 90 / 95%),
// updates hold/stop state via ThresholdCallbacks, triggers the appropriate clean-up level (1, 2, or 3),
// and raises or clears v6 `disk_threshold` alerts routed to the on-duty person (WP-182).
func (m *Manager) EvaluateDiskSample(ctx context.Context, sample disk.Sample) (ThresholdAction, error) {
	if sample.At.IsZero() {
		sample.At = m.now()
	}
	if sample.Path == "" {
		sample.Path = m.deleter.HubRoot()
	}

	eff := m.EffectivePolicy()
	usedPct := sample.UsedPercent()
	usedRatio := sample.UsedRatio()
	next := eff.Thresholds.Evaluate(usedPct)

	if cm, ok := m.metrics.(CacheMetrics); ok {
		cm.SetDiskUsedRatio(usedRatio)
	}

	m.threshMu.Lock()
	prev := m.diskLevel
	m.diskLevel = next
	m.lastUsedPct = usedPct
	m.lastEvaluatedAt = sample.At

	wantHoldBuilds := next >= disk.LevelHoldBuilds
	wantHoldWorktreeTurns := next >= disk.Level3
	wantStopIntake := next >= disk.LevelStop

	holdBuildsChanged := wantHoldBuilds != m.buildsHeld
	holdWTChanged := wantHoldWorktreeTurns != m.worktreeTurnsHeld
	stopIntakeChanged := wantStopIntake != m.intakeStopped

	m.buildsHeld = wantHoldBuilds
	m.worktreeTurnsHeld = wantHoldWorktreeTurns
	m.intakeStopped = wantStopIntake

	var (
		raiseSeverity string
		isP0          bool
		clearAlert    bool
	)
	switch {
	case next >= disk.LevelStop:
		m.diskBelowAlertSince = time.Time{}
		if m.diskAlertSeverity != SeverityCritical || prev < disk.LevelStop {
			m.diskAlertSeverity = SeverityCritical
			raiseSeverity = SeverityCritical
			isP0 = true
		}
	case next >= disk.Level3:
		m.diskBelowAlertSince = time.Time{}
		if m.diskAlertSeverity != SeverityCritical || prev < disk.Level3 {
			m.diskAlertSeverity = SeverityCritical
			raiseSeverity = SeverityCritical
		}
	case next >= disk.Level2:
		m.diskBelowAlertSince = time.Time{}
		// Raise warning at 80% and escalate/update detail when crossing 85% hold_builds.
		if m.diskAlertSeverity == "" || (next > prev && next >= disk.LevelHoldBuilds) {
			if m.diskAlertSeverity == "" {
				m.diskAlertSeverity = SeverityWarning
			}
			raiseSeverity = SeverityWarning
		}
	default:
		// Below 80%: clear alert after remaining below level 2 continuously for AlertClearAfter (30 min).
		if m.diskAlertSeverity != "" {
			if m.diskBelowAlertSince.IsZero() {
				m.diskBelowAlertSince = sample.At
			}
			if sample.At.Sub(m.diskBelowAlertSince) >= m.alertClearAfter {
				m.diskAlertSeverity = ""
				m.diskBelowAlertSince = time.Time{}
				clearAlert = true
			}
		}
	}
	m.threshMu.Unlock()

	act := ThresholdAction{
		FromLevel:         prev,
		ToLevel:           next,
		UsedPercent:       usedPct,
		BuildsHeld:        wantHoldBuilds,
		WorktreeTurnsHeld: wantHoldWorktreeTurns,
		IntakeStopped:     wantStopIntake,
		AlertRaised:       raiseSeverity,
		AlertCleared:      clearAlert,
	}

	// 1. Apply hold / stop callbacks immediately before starting clean-up so new intake stops first.
	if holdBuildsChanged && m.thresholdCB.HoldBuilds != nil {
		reason := fmt.Sprintf("disk usage %.1f%% (%s)", usedPct, next.String())
		if err := m.thresholdCB.HoldBuilds(ctx, wantHoldBuilds, reason); err != nil {
			act.Errors = append(act.Errors, fmt.Sprintf("holdBuilds(%v): %v", wantHoldBuilds, err))
		}
	}
	if holdWTChanged && m.thresholdCB.HoldWorktreeTurns != nil {
		reason := "Hub disk nearly full"
		if !wantHoldWorktreeTurns {
			reason = fmt.Sprintf("disk usage recovered to %.1f%%", usedPct)
		}
		if err := m.thresholdCB.HoldWorktreeTurns(ctx, wantHoldWorktreeTurns, reason); err != nil {
			act.Errors = append(act.Errors, fmt.Sprintf("holdWorktreeTurns(%v): %v", wantHoldWorktreeTurns, err))
		}
	}
	if stopIntakeChanged && m.thresholdCB.StopIntake != nil {
		reason := fmt.Sprintf("disk usage %.1f%% (%s)", usedPct, next.String())
		if err := m.thresholdCB.StopIntake(ctx, wantStopIntake, reason); err != nil {
			act.Errors = append(act.Errors, fmt.Sprintf("stopIntake(%v): %v", wantStopIntake, err))
		}
	}

	// 2. Emit / clear `disk_threshold` alert routed to on-duty person (WP-182).
	if raiseSeverity != "" && m.alerts != nil {
		if err := m.alerts.Raise(ctx, Alert{
			Kind:       AlertKindDiskThreshold,
			Severity:   raiseSeverity,
			Source:     "disk",
			SubjectRef: sample.Path,
			DedupeKey:  DedupeKeyDiskThreshold,
			Detail: map[string]any{
				"level":               int(next),
				"level_name":          next.String(),
				"used_percent":        int(usedPct),
				"free_bytes":          sample.FreeBytes,
				"total_bytes":         sample.TotalBytes,
				"builds_held":         wantHoldBuilds,
				"worktree_turns_held": wantHoldWorktreeTurns,
				"intake_stopped":      wantStopIntake,
				"p0":                  isP0,
				"path":                sample.Path,
			},
		}); err != nil {
			act.Errors = append(act.Errors, fmt.Sprintf("raise disk_threshold: %v", err))
		}
	}
	if clearAlert && m.alerts != nil {
		if err := m.alerts.Clear(ctx, DedupeKeyDiskThreshold); err != nil {
			act.Errors = append(act.Errors, fmt.Sprintf("clear disk_threshold: %v", err))
		}
	}

	// 3. Trigger the matching clean-up level (Master Plan 12.6):
	//   - >= 70% (Level1): run Level 1
	//   - >= 80% (Level2 / LevelHoldBuilds): run Level 2
	//   - >= 90% (Level3 / LevelStop): run Level 3 emergency clean-up directly (holds queue)
	var desiredCleanup int
	switch {
	case next >= disk.Level3:
		desiredCleanup = Level3
	case next >= disk.Level2:
		desiredCleanup = Level2
	case next >= disk.Level1:
		desiredCleanup = Level1
	}

	if desiredCleanup > 0 {
		act.CleanupTriggered = desiredCleanup
		if desiredCleanup < Level3 && m.thresholdCB.EnqueueMaintenance != nil {
			if err := m.thresholdCB.EnqueueMaintenance(ctx, desiredCleanup, TriggerDiskThreshold); err != nil {
				act.Errors = append(act.Errors, fmt.Sprintf("enqueue maintenance level %d: %v", desiredCleanup, err))
			} else {
				act.CleanupEnqueued = true
			}
		} else {
			res, err := m.Run(ctx, desiredCleanup, TriggerDiskThreshold)
			act.RunResult = &res
			if err != nil {
				act.Errors = append(act.Errors, fmt.Sprintf("cleanup level %d: %v", desiredCleanup, err))
			}
		}
	}

	return act, nil
}

// ThresholdStatus returns a snapshot of the current disk threshold enforcement state.
func (m *Manager) ThresholdStatus() ThresholdStatus {
	m.threshMu.Lock()
	defer m.threshMu.Unlock()
	return ThresholdStatus{
		Level:             m.diskLevel,
		UsedPercent:       m.lastUsedPct,
		DiskClass:         m.caps.DiskClass(),
		BuildsHeld:        m.buildsHeld,
		WorktreeTurnsHeld: m.worktreeTurnsHeld,
		IntakeStopped:     m.intakeStopped,
		LastEvaluatedAt:   m.lastEvaluatedAt,
	}
}

// AllowBuildStart checks Master Plan 12.6 build-intake gating:
//   - >= 95% (LevelStop): blocks ALL jobs
//   - >= 85% (LevelHoldBuilds): holds normal builds; maintenance and P0 still run
func (m *Manager) AllowBuildStart(isMaintenanceOrP0 bool) error {
	st := m.ThresholdStatus()
	if st.IntakeStopped || st.Level >= disk.LevelStop {
		return fmt.Errorf("cleanup: %w: disk usage %.1f%% at stop threshold", disk.ErrDiskGuard, st.UsedPercent)
	}
	if (st.BuildsHeld || st.Level >= disk.LevelHoldBuilds) && !isMaintenanceOrP0 {
		return fmt.Errorf("cleanup: %w: new builds held at %.1f%% disk usage", disk.ErrDiskGuard, st.UsedPercent)
	}
	return nil
}

// AllowTurnStart checks Master Plan 12.6 turn-intake gating:
//   - >= 95% (LevelStop): blocks ALL turns
//   - >= 90% (Level3): blocks turns that write to worktrees ("Hub disk nearly full"); reads & chat continue
func (m *Manager) AllowTurnStart(writesWorktree bool) error {
	st := m.ThresholdStatus()
	if st.IntakeStopped || st.Level >= disk.LevelStop {
		return fmt.Errorf("cleanup: %w: disk usage %.1f%% at stop threshold", disk.ErrDiskGuard, st.UsedPercent)
	}
	if (st.WorktreeTurnsHeld || st.Level >= disk.Level3) && writesWorktree {
		return fmt.Errorf("cleanup: %w: Hub disk nearly full (%.1f%%)", disk.ErrDiskGuard, st.UsedPercent)
	}
	return nil
}
