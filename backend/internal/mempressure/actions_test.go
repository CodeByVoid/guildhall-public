package mempressure

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

type fakeIdleExecutorStopper struct {
	mu          sync.Mutex
	idleCount   int
	busyCount   int
	stopCalls   int
	stoppedHist []int
}

func (f *fakeIdleExecutorStopper) StopIdleExecutors(_ context.Context) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopCalls++
	stopped := f.idleCount
	f.idleCount = 0
	f.stoppedHist = append(f.stoppedHist, stopped)
	return stopped
}

type fakeBuildQueueController struct {
	mu      sync.Mutex
	held    bool
	history []bool
}

func (f *fakeBuildQueueController) SetMemoryGuard(_ context.Context, active bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = active
	f.history = append(f.history, active)
	return nil
}

type fakeTurnController struct {
	mu      sync.Mutex
	level   Level
	clearS  int64
	history []Level
}

func (f *fakeTurnController) SetMemoryGuard(level Level, expectedDurationSec int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.level = level
	f.clearS = expectedDurationSec
	f.history = append(f.history, level)
}

type fakeReporterController struct {
	mu      sync.Mutex
	blocked bool
	history []bool
}

func (f *fakeReporterController) SetMemoryGuardBlocked(_ context.Context, blocked bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blocked = blocked
	f.history = append(f.history, blocked)
	return nil
}

type fakeTurnWaitObserver struct {
	mu     sync.Mutex
	paused []MemoryWaitInfo
}

func (f *fakeTurnWaitObserver) OnTurnsPaused(_ context.Context, info MemoryWaitInfo) {
	f.mu.Lock()
	f.paused = append(f.paused, info)
	f.mu.Unlock()
}

type fakeStatusStripObserver struct {
	mu       sync.Mutex
	statuses []Status
}

func (f *fakeStatusStripObserver) OnMemoryGuardStatus(_ context.Context, st Status) {
	f.mu.Lock()
	f.statuses = append(f.statuses, st)
	f.mu.Unlock()
}

func TestWarnGuardActionsAcceptance(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	idleStopper := &fakeIdleExecutorStopper{idleCount: 1, busyCount: 1}
	buildQ := &fakeBuildQueueController{}
	turnCtrl := &fakeTurnController{}
	reporters := &fakeReporterController{}
	alerts := &fakeAlerts{}
	pub := &fakePub{}
	stripObs := &fakeStatusStripObserver{}

	g, err := New(Options{
		Caps:       limits.For(limits.Lean, limits.DiskNormal),
		Sampler:    &fakeSampler{},
		NormalHold: 30 * time.Second,
		Publisher:  pub,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctrl := NewActionController(g, ActionOptions{
		IdleExecutors: idleStopper,
		BuildQueue:    buildQ,
		Turns:         turnCtrl,
		Reporters:     reporters,
		Alerts:        alerts,
		Publisher:     pub, // must not duplicate Guard's hub.guard publish
		OnStatusStrip: stripObs,
	})

	// Baseline normal.
	g.Evaluate(ctx, Sample{At: t0, Pressure: PressureNormal, SwapUsedBytes: 512 * mib})
	if err := ctrl.AllowBuildStart(); err != nil {
		t.Fatalf("AllowBuildStart at normal: %v", err)
	}
	if err := ctrl.AllowReporterStart(); err != nil {
		t.Fatalf("AllowReporterStart at normal: %v", err)
	}
	if _, err := ctrl.AllowTurnStart(); err != nil {
		t.Fatalf("AllowTurnStart at normal: %v", err)
	}

	// Force pressure Warn: immediately stops idle Claude Code executor, blocks reporter starts,
	// holds next build job, emits hub.guard ONCE, while running/new member turns continue!
	g.Evaluate(ctx, Sample{At: t0.Add(2 * time.Second), Pressure: PressureWarn})

	if idleStopper.stopCalls != 1 || idleStopper.idleCount != 0 {
		t.Fatalf("idle executors not stopped on warn: calls=%d remainingIdle=%d", idleStopper.stopCalls, idleStopper.idleCount)
	}
	if idleStopper.busyCount != 1 {
		t.Fatalf("busy running executor was touched on warn: busy=%d", idleStopper.busyCount)
	}
	if !reporters.blocked {
		t.Fatal("reporters were not blocked on warn")
	}
	if !buildQ.held {
		t.Fatal("build queue was not held on warn")
	}
	if turnCtrl.level != LevelWarn {
		t.Fatalf("turn controller level = %s, want warn", turnCtrl.level)
	}
	if err := ctrl.AllowBuildStart(); !errors.Is(err, ErrMemoryGuard) {
		t.Fatalf("AllowBuildStart at warn = %v, want ErrMemoryGuard", err)
	}
	if err := ctrl.AllowReporterStart(); !errors.Is(err, ErrMemoryGuard) {
		t.Fatalf("AllowReporterStart at warn = %v, want ErrMemoryGuard", err)
	}
	if _, err := ctrl.AllowTurnStart(); err != nil {
		t.Fatalf("AllowTurnStart at warn = %v, want nil (member turns allowed at warn)", err)
	}
	if len(pub.events) != 1 || pub.events[0] != "hub/hub.guard" {
		t.Fatalf("hub.guard publish events = %v, want exactly 1 [hub/hub.guard]", pub.events)
	}
	if len(alerts.raised) != 0 {
		t.Fatalf("unexpected alert on initial warn: %+v", alerts.raised)
	}

	// Drop to Normal: must hold for 30 s before releasing builds/reporters.
	g.Evaluate(ctx, Sample{At: t0.Add(4 * time.Second), Pressure: PressureNormal})
	g.Evaluate(ctx, Sample{At: t0.Add(33 * time.Second), Pressure: PressureNormal})
	if !buildQ.held || !reporters.blocked {
		t.Fatal("released build/reporter hold before 30 s normal hold elapsed")
	}

	// At +34 s (30 s continuously normal): transition to Normal releases all holds.
	g.Evaluate(ctx, Sample{At: t0.Add(34 * time.Second), Pressure: PressureNormal})
	if buildQ.held || reporters.blocked || turnCtrl.level != LevelNormal {
		t.Fatalf("post-normal holds not cleared: buildHeld=%v repBlocked=%v turnLvl=%s",
			buildQ.held, reporters.blocked, turnCtrl.level)
	}
	if len(pub.events) != 2 {
		t.Fatalf("hub.guard publish count = %d, want 2 (warn + normal)", len(pub.events))
	}
	if len(stripObs.statuses) != 2 {
		t.Fatalf("status strip updates = %d, want 2", len(stripObs.statuses))
	}
}

func TestCriticalGuardV6WaitAndAlertDedupeAcceptance(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)

	idleStopper := &fakeIdleExecutorStopper{idleCount: 2, busyCount: 1}
	buildQ := &fakeBuildQueueController{}
	turnCtrl := &fakeTurnController{}
	reporters := &fakeReporterController{}
	alerts := &fakeAlerts{}
	waitObs := &fakeTurnWaitObserver{}
	pub := &fakePub{}

	g, err := New(Options{
		Caps:       limits.For(limits.Lean, limits.DiskNormal),
		Sampler:    &fakeSampler{},
		NormalHold: 30 * time.Second,
		Publisher:  pub,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctrl := NewActionController(g, ActionOptions{
		IdleExecutors: idleStopper,
		BuildQueue:    buildQ,
		Turns:         turnCtrl,
		Reporters:     reporters,
		Alerts:        alerts,
		OnTurnPaused:  waitObs,
		DedupeWindow:  DefaultAlertDedupeWindow, // 30 minutes
	})

	// 1. Force Critical at t0 -> pauses new turns with V6 turn.wait.memory and raises ONE critical alert.
	st := g.Evaluate(ctx, Sample{At: t0, Pressure: PressureCritical, SwapUsedBytes: 4 * gib})
	if st.Level != LevelCritical {
		t.Fatalf("level = %s, want critical", st.Level)
	}
	if !buildQ.held || !reporters.blocked || turnCtrl.level != LevelCritical || turnCtrl.clearS != 120 {
		t.Fatalf("critical actions mismatch: buildHeld=%v repBlocked=%v turnLvl=%s clearS=%d",
			buildQ.held, reporters.blocked, turnCtrl.level, turnCtrl.clearS)
	}
	if idleStopper.idleCount != 0 || idleStopper.busyCount != 1 {
		t.Fatalf("critical must stop idle executors without killing busy turns: idle=%d busy=%d",
			idleStopper.idleCount, idleStopper.busyCount)
	}

	waitInfo, err := ctrl.AllowTurnStart()
	if !errors.Is(err, ErrMemoryGuard) || waitInfo == nil {
		t.Fatalf("AllowTurnStart at critical = (%+v, %v), want MemoryWaitInfo + ErrMemoryGuard", waitInfo, err)
	}
	if waitInfo.Key != TurnWaitMemoryKey {
		t.Fatalf("waitInfo.Key = %q, want %q", waitInfo.Key, TurnWaitMemoryKey)
	}
	if waitInfo.Title != "Hub is short of memory" {
		t.Fatalf("waitInfo.Title = %q, want %q", waitInfo.Title, "Hub is short of memory")
	}
	if waitInfo.ExpectedDuration != "usually under 2 minutes" {
		t.Fatalf("waitInfo.ExpectedDuration = %q, want %q", waitInfo.ExpectedDuration, "usually under 2 minutes")
	}
	if waitInfo.NextStep != "your turn starts automatically" {
		t.Fatalf("waitInfo.NextStep = %q, want %q", waitInfo.NextStep, "your turn starts automatically")
	}
	if waitInfo.Params["minutes"] != "2" || waitInfo.TypicalClearSec != 120 {
		t.Fatalf("waitInfo params/clearSec = %v / %d, want minutes=2 / 120", waitInfo.Params, waitInfo.TypicalClearSec)
	}
	if len(waitObs.paused) != 1 || waitObs.paused[0].Key != TurnWaitMemoryKey {
		t.Fatalf("OnTurnsPaused calls = %+v, want 1 turn.wait.memory", waitObs.paused)
	}

	// Verify ProtoDegradedReason helper for WP-196 HubStatus.
	dr := ProtoDegradedReason(t0, st)
	if dr.GetKind() != v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE || dr.GetExpectedDurationS() != 120 || dr.GetParams()["minutes"] != "2" {
		t.Fatalf("ProtoDegradedReason = %+v, want DEGRADED_KIND_MEMORY_PRESSURE 120s minutes=2", dr)
	}

	// Exactly ONE hub_memory_pressure critical alert raised.
	if len(alerts.raised) != 1 {
		t.Fatalf("alerts raised = %d, want 1: %+v", len(alerts.raised), alerts.raised)
	}
	if alerts.raised[0].Kind != AlertKindMemoryPressure || alerts.raised[0].Severity != "critical" || alerts.raised[0].DedupeKey != DedupeKeyMemoryPressure {
		t.Fatalf("raised alert = %+v, want hub_memory_pressure critical", alerts.raised[0])
	}

	// 2. Repeated critical pressure within 30 minutes (Warn -> Critical flap at +5m) is DEDUPLICATED!
	g.Evaluate(ctx, Sample{At: t0.Add(3 * time.Minute), Pressure: PressureWarn})
	g.Evaluate(ctx, Sample{At: t0.Add(5 * time.Minute), Pressure: PressureCritical})
	if len(alerts.raised) != 1 {
		t.Fatalf("repeated critical within 30m raised duplicate alert: %d", len(alerts.raised))
	}
	if got := ctrl.State().CritAlertSuppressedCount; got != 1 {
		t.Fatalf("CritAlertSuppressedCount = %d, want 1", got)
	}

	// 3. Return to Normal (after 30 s hold window) unblocks turns/builds/reporters and clears alert.
	g.Evaluate(ctx, Sample{At: t0.Add(6 * time.Minute), Pressure: PressureNormal})
	g.Evaluate(ctx, Sample{At: t0.Add(6*time.Minute + 30*time.Second), Pressure: PressureNormal})
	if buildQ.held || reporters.blocked || turnCtrl.level != LevelNormal {
		t.Fatalf("normal did not release holds: build=%v rep=%v turn=%s", buildQ.held, reporters.blocked, turnCtrl.level)
	}
	if _, err := ctrl.AllowTurnStart(); err != nil {
		t.Fatalf("AllowTurnStart after normal = %v, want nil", err)
	}
	if len(alerts.cleared) != 1 || alerts.cleared[0] != DedupeKeyMemoryPressure {
		t.Fatalf("alerts cleared = %v, want [%s]", alerts.cleared, DedupeKeyMemoryPressure)
	}

	// 4. Another critical spike at +15m (still inside 30-minute dedupe window) MUST remain deduplicated.
	g.Evaluate(ctx, Sample{At: t0.Add(15 * time.Minute), Pressure: PressureCritical})
	if len(alerts.raised) != 1 {
		t.Fatalf("critical at +15m bypassed 30m dedupe window: raised=%d", len(alerts.raised))
	}
	// Recover cleanly before testing post-window alert.
	g.Evaluate(ctx, Sample{At: t0.Add(20 * time.Minute), Pressure: PressureNormal})
	g.Evaluate(ctx, Sample{At: t0.Add(20*time.Minute + 30*time.Second), Pressure: PressureNormal})

	// 5. After 30 minutes have elapsed (+31m), a new critical spike raises a fresh alert AND
	// TypicalClearSec reflects the 3 completed critical episodes (3m, 1m, 5m -> 90th pct = 5m = 300s).
	g.Evaluate(ctx, Sample{At: t0.Add(31 * time.Minute), Pressure: PressureCritical})
	if len(alerts.raised) != 2 {
		t.Fatalf("critical after 30m dedupe window raised = %d, want 2", len(alerts.raised))
	}
	wi2, err := ctrl.AllowTurnStart()
	if !errors.Is(err, ErrMemoryGuard) || wi2 == nil {
		t.Fatalf("AllowTurnStart at 2nd critical = (%+v, %v)", wi2, err)
	}
	if wi2.TypicalClearSec != 300 || wi2.ExpectedDuration != "usually under 5 minutes" || wi2.Params["minutes"] != "5" {
		t.Fatalf("dynamic TypicalClearSec waitInfo = %+v, want 300s / 'usually under 5 minutes'", wi2)
	}
}

func TestSwapWearWarningStatusStripAndWeeklyReportAcceptance(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	alerts := &fakeAlerts{}
	aud := &fakeAudit{}
	stripObs := &fakeStatusStripObserver{}

	caps := limits.For(limits.Lean, limits.DiskNormal) // 20 GiB daily swap-wear threshold (R20)
	if caps.SwapWearDailyBytes() != 20*gib {
		t.Fatalf("lean SwapWearDailyBytes = %d, want 20 GiB", caps.SwapWearDailyBytes())
	}

	g, err := New(Options{
		Caps:            caps,
		Sampler:         &fakeSampler{},
		Store:           st,
		Location:        time.UTC,
		PersistInterval: time.Minute,
		Audit:           aud,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctrl := NewActionController(g, ActionOptions{
		Alerts:        alerts,
		OnStatusStrip: stripObs,
	})

	day1 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	// Baseline + cross 20 GiB on day 1 (22 GiB written).
	g.Evaluate(ctx, Sample{At: day1, Pressure: PressureNormal, SwapOutBytes: 1 * gib})
	s := g.Evaluate(ctx, Sample{At: day1.Add(10 * time.Minute), Pressure: PressureNormal, SwapOutBytes: 23 * gib})
	if !s.SwapWearWarning {
		t.Fatal("expected Status.SwapWearWarning=true after 22 GiB swap writes on lean")
	}
	actState := ctrl.State()
	if !actState.SwapWearWarning || !actState.SwapWearStrip.Active {
		t.Fatalf("P18 status-strip swap-wear warning not set: %+v", actState.SwapWearStrip)
	}
	if actState.SwapWearStrip.Key != SwapWearKey || !strings.Contains(actState.SwapWearStrip.SummaryLine, "22 GB") {
		t.Fatalf("unexpected SwapWearStrip: %+v", actState.SwapWearStrip)
	}
	if len(alerts.raised) != 1 {
		t.Fatalf("swap-wear alerts raised = %d, want 1", len(alerts.raised))
	}
	if alerts.raised[0].Kind != AlertKindMemoryPressure || alerts.raised[0].Severity != "warning" {
		t.Fatalf("swap-wear alert = %+v, want kind=hub_memory_pressure severity=warning", alerts.raised[0])
	}
	if alerts.raised[0].DedupeKey != DedupeKeySwapWearPrefix+"2026-12-10" {
		t.Fatalf("swap-wear dedupe_key = %q, want %q", alerts.raised[0].DedupeKey, DedupeKeySwapWearPrefix+"2026-12-10")
	}

	// Same-day additional swap writes must NOT duplicate the warning alert.
	g.Evaluate(ctx, Sample{At: day1.Add(20 * time.Minute), Pressure: PressureNormal, SwapOutBytes: 25 * gib})
	if len(alerts.raised) != 1 {
		t.Fatalf("duplicate swap-wear alert on same day: %d", len(alerts.raised))
	}

	// Day 2: +21 GiB over threshold (2nd day).
	day2 := day1.Add(24 * time.Hour)
	g.Evaluate(ctx, Sample{At: day2, Pressure: PressureNormal, SwapOutBytes: 46 * gib})
	// Day 3: +26 GiB over threshold (3rd day -> scale-out trigger per Master Plan 21.6 / 21.14).
	day3 := day2.Add(24 * time.Hour)
	g.Evaluate(ctx, Sample{At: day3, Pressure: PressureNormal, SwapOutBytes: 72 * gib})
	// Day 4: +5 GiB (under threshold -> P18 status strip clears for the new day).
	day4 := day3.Add(24 * time.Hour)
	g.Evaluate(ctx, Sample{At: day4, Pressure: PressureNormal, SwapOutBytes: 77 * gib})

	if ctrl.State().SwapWearWarning {
		t.Fatal("expected SwapWearWarning=false on day 4 (5 GiB < 20 GiB)")
	}
	if len(alerts.raised) != 3 {
		t.Fatalf("expected 3 daily swap-wear warning alerts across days 1-3, got %d", len(alerts.raised))
	}

	report, err := ctrl.WeeklySwapWearReport(ctx, 7)
	if err != nil {
		t.Fatalf("WeeklySwapWearReport: %v", err)
	}
	if len(report.Days) != 4 {
		t.Fatalf("weekly report days = %d, want 4", len(report.Days))
	}
	if report.DaysOverThreshold != 3 || !report.ScaleOutTrigger {
		t.Fatalf("weekly report threshold summary = daysOver:%d scaleOut:%v, want 3/true",
			report.DaysOverThreshold, report.ScaleOutTrigger)
	}
	if report.PeakDay != "2026-12-12" || report.PeakBytes != 26*gib {
		t.Fatalf("weekly report peak = %s (%d), want 2026-12-12 (26 GiB)", report.PeakDay, report.PeakBytes)
	}
	for _, wantSub := range []string{"Swap wear (4d):", "3 days over 20 GB threshold", "peak 26 GB on 2026-12-12", "scale-out trigger"} {
		if !strings.Contains(report.SummaryLine, wantSub) {
			t.Fatalf("weekly SummaryLine %q missing %q", report.SummaryLine, wantSub)
		}
	}
}
