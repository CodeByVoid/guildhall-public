package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// --- test fakes ---

type fakeAlerts struct {
	mu      sync.Mutex
	raised  []Alert
	cleared []string
}

func (f *fakeAlerts) Raise(_ context.Context, a Alert) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.raised = append(f.raised, a)
	return nil
}

func (f *fakeAlerts) Clear(_ context.Context, dedupeKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, dedupeKey)
	return nil
}

func (f *fakeAlerts) Raised() []Alert {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Alert(nil), f.raised...)
}

func (f *fakeAlerts) Cleared() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cleared...)
}

type fakeAudit struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (f *fakeAudit) Record(_ context.Context, ev AuditEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	return nil
}

func (f *fakeAudit) Events() []AuditEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AuditEvent(nil), f.events...)
}

type publishedEvent struct {
	Topic   string
	Event   string
	Payload any
}

type fakePublisher struct {
	mu     sync.Mutex
	events []publishedEvent
}

func (f *fakePublisher) Publish(_ context.Context, topic, event string, payload any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, publishedEvent{Topic: topic, Event: event, Payload: payload})
	return nil
}

func (f *fakePublisher) Events() []publishedEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]publishedEvent(nil), f.events...)
}

type staticSettings struct {
	win WindowConfig
}

func (s staticSettings) ExclusiveWindow(_ context.Context) (WindowConfig, error) {
	return s.win.Clone(), nil
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "guild.db")
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("store.SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{Path: dbPath}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// =============================================================================
// WP-125 Acceptance (Part 1): Hub stopped from 08:00 to 09:00 across 08:30 brief
// =============================================================================

func TestWP125AcceptancePart1_MissedMorningBriefAndRunNow(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	st := openTestStore(t)

	// Monday 2026-12-14 08:00:00 hub local time (a workday).
	t0800 := time.Date(2026, 12, 14, 8, 0, 0, 0, loc)
	clock := NewFakeClock(t0800)

	// Boot 1: hub is up at 08:00, ticks once (recording watermark = 08:00), then stops.
	sched1, err := New(Config{
		Store:  st,
		BootID: "boot_01",
		Clock:  clock,
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
	})
	if err != nil {
		t.Fatalf("New sched1: %v", err)
	}
	if err := sched1.Tick(ctx); err != nil {
		t.Fatalf("sched1.Tick(08:00): %v", err)
	}
	if err := sched1.Stop(ctx); err != nil {
		t.Fatalf("sched1.Stop: %v", err)
	}

	// Simulate hub stopped from 08:00 to 09:00 (across 08:30 morning brief).
	t0900 := time.Date(2026, 12, 14, 9, 0, 0, 0, loc)
	clock.Set(t0900)

	alerts := &fakeAlerts{}
	aud := &fakeAudit{}
	pub := &fakePublisher{}
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_02"})
	met, err := NewMetrics(reg)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}

	sched2, err := New(Config{
		Store:     st,
		BootID:    "boot_02",
		Clock:     clock,
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Alerts:    alerts,
		Audit:     aud,
		Publisher: pub,
		Metrics:   met,
	})
	if err != nil {
		t.Fatalf("New sched2: %v", err)
	}
	t.Cleanup(func() { _ = sched2.Stop(ctx) })

	var briefRuns atomic.Int32
	var lastRC RunContext
	var rcMu sync.Mutex
	if err := sched2.RegisterHandler(JobMorningBrief, func(_ context.Context, rc RunContext) error {
		briefRuns.Add(1)
		rcMu.Lock()
		lastRC = rc
		rcMu.Unlock()
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler(morning_brief): %v", err)
	}

	var heartbeatRuns atomic.Int32
	if err := sched2.RegisterHandler(JobNodeHeartbeatSweep, func(_ context.Context, _ RunContext) error {
		heartbeatRuns.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler(node_heartbeat_sweep): %v", err)
	}
	var prPollRuns atomic.Int32
	if err := sched2.RegisterHandler(JobDevinfoPRPoll, func(_ context.Context, _ RunContext) error {
		prPollRuns.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler(devinfo_pr_poll): %v", err)
	}

	// Run Master Plan 11.4 start-up recovery with Step 7 (missed_schedules) registered.
	lockMgr, err := locks.New(st, "boot_02", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	recRunner, err := recovery.NewRunner(recovery.Config{
		BootID: "boot_02",
		Store:  st,
		Locks:  lockMgr,
		Now:    clock.Now,
	})
	if err != nil {
		t.Fatalf("recovery.NewRunner: %v", err)
	}
	if err := recRunner.Register(sched2.RecoveryStep()); err != nil {
		t.Fatalf("recovery.Register(StepMissedSchedules): %v", err)
	}
	rep, err := recRunner.Run(ctx)
	if err != nil {
		t.Fatalf("recovery.Run: %v", err)
	}

	// Verify morning_brief NEVER executed automatically on restart.
	if briefRuns.Load() != 0 {
		t.Fatalf("morning_brief ran automatically on restart (%d times); must NEVER run late!", briefRuns.Load())
	}

	// Tick at 09:00 and 09:01 to verify morning_brief STILL does not catch up, while polls resume.
	if err := sched2.Tick(ctx); err != nil {
		t.Fatalf("sched2.Tick(09:00): %v", err)
	}
	sched2.WaitHandlers()
	clock.Advance(60 * time.Second)
	if err := sched2.Tick(ctx); err != nil {
		t.Fatalf("sched2.Tick(09:01): %v", err)
	}
	sched2.WaitHandlers()

	if briefRuns.Load() != 0 {
		t.Fatalf("morning_brief ran automatically after ticks (%d times); must wait for RunMissedJob!", briefRuns.Load())
	}
	if heartbeatRuns.Load() < 2 || prPollRuns.Load() < 2 {
		t.Fatalf("expected polls to resume on live ticks: heartbeat=%d pr_poll=%d", heartbeatRuns.Load(), prPollRuns.Load())
	}

	// Verify ListMissedJobs contains morning_brief at 08:30 (plus daily_updates 08:05, backup_hourly 08:15)
	// and NEVER contains polls/monitors (node_heartbeat_sweep, devinfo_pr_poll, etc.).
	missed, err := sched2.ListMissedJobs(ctx)
	if err != nil {
		t.Fatalf("ListMissedJobs: %v", err)
	}
	if rep.MissedSchedules != len(missed) {
		t.Fatalf("recovery report MissedSchedules=%d, ListMissedJobs len=%d", rep.MissedSchedules, len(missed))
	}

	wantBriefDue := time.Date(2026, 12, 14, 8, 30, 0, 0, loc).UnixMilli()
	var foundBrief *MissedJob
	for i := range missed {
		m := missed[i]
		if m.Job == JobNodeHeartbeatSweep || m.Job == JobDevinfoPRPoll || m.Job == JobGitHubReviewPoll ||
			m.Job == JobAlertEscalationSweep || m.Job == JobDiskSample {
			t.Fatalf("poll/monitor %q was wrongly marked missed!", m.Job)
		}
		if m.Job == JobMorningBrief && m.DueAt == wantBriefDue {
			cp := m
			foundBrief = &cp
		}
	}
	if foundBrief == nil {
		t.Fatalf("morning_brief@08:30 not found in ListMissedJobs: %+v", missed)
	}
	if foundBrief.State != StateMissed {
		t.Fatalf("morning_brief state = %q, want %q", foundBrief.State, StateMissed)
	}

	// Verify schedule.missed event published on topic "hub" for morning_brief.
	var publishedBrief bool
	for _, ev := range pub.Events() {
		if ev.Topic != TopicHub || ev.Event != EventScheduleMissed {
			t.Fatalf("unexpected published event: %+v", ev)
		}
		sm, ok := ev.Payload.(*v1.ScheduleMissed)
		if !ok || sm.GetJob() == nil {
			t.Fatalf("expected *v1.ScheduleMissed payload, got %T", ev.Payload)
		}
		if sm.GetJob().GetJob() == JobMorningBrief && sm.GetJob().GetDueAt() == wantBriefDue {
			publishedBrief = true
		}
	}
	if !publishedBrief {
		t.Fatalf("missing schedule.missed event on topic hub for morning_brief@%d", wantBriefDue)
	}

	// Verify exactly ONE missed_schedule alert of severity warning raised via AlertSink.
	raised := alerts.Raised()
	if len(raised) != 1 {
		t.Fatalf("expected 1 missed_schedule alert, got %d: %+v", len(raised), raised)
	}
	if raised[0].Kind != AlertKindMissedSchedule || raised[0].Severity != SeverityWarning {
		t.Fatalf("alert = %+v, want kind=%q severity=%q", raised[0], AlertKindMissedSchedule, SeverityWarning)
	}
	if raised[0].DedupeKey != "missed_schedule:boot_02" {
		t.Fatalf("alert dedupe_key = %q, want missed_schedule:boot_02", raised[0].DedupeKey)
	}

	// Now call RunMissedJob on morning_brief -> executes ONCE, audits schedule.run_now, updates state to done!
	res, err := sched2.RunMissedJob(ctx, "mem_admin_01", JobMorningBrief, wantBriefDue)
	if err != nil {
		t.Fatalf("RunMissedJob(morning_brief): %v", err)
	}
	if res.State != StateDone || res.RanAt == nil {
		t.Fatalf("RunMissedJob result = %+v, want state=done and non-nil RanAt", res)
	}
	if briefRuns.Load() != 1 {
		t.Fatalf("morning_brief runs = %d, want 1", briefRuns.Load())
	}
	rcMu.Lock()
	if !lastRC.Manual || lastRC.Actor != "mem_admin_01" || lastRC.DueAt.UnixMilli() != wantBriefDue {
		t.Fatalf("unexpected RunContext: %+v", lastRC)
	}
	rcMu.Unlock()

	// Calling RunMissedJob a second time on the same already-ran row must fail with ErrNotMissed.
	if _, err := sched2.RunMissedJob(ctx, "mem_admin_01", JobMorningBrief, wantBriefDue); !errors.Is(err, ErrNotMissed) {
		t.Fatalf("second RunMissedJob err = %v, want ErrNotMissed", err)
	}

	// Audit entry schedule.run_now recorded with actor.
	audEvents := aud.Events()
	if len(audEvents) != 1 || audEvents[0].Action != AuditActionRunNow || audEvents[0].Actor != "mem_admin_01" || audEvents[0].Target != JobMorningBrief {
		t.Fatalf("unexpected audit events: %+v", audEvents)
	}

	// morning_brief is no longer in ListMissedJobs.
	afterMissed, err := sched2.ListMissedJobs(ctx)
	if err != nil {
		t.Fatalf("ListMissedJobs after run: %v", err)
	}
	for _, m := range afterMissed {
		if m.Job == JobMorningBrief {
			t.Fatalf("morning_brief still listed as missed after RunMissedJob: %+v", m)
		}
	}

	// Dismissing the remaining missed jobs clears the missed_schedule alert.
	for _, m := range afterMissed {
		if _, err := sched2.DismissMissedJob(ctx, "mem_admin_01", m.Job, m.DueAt); err != nil {
			t.Fatalf("DismissMissedJob(%s): %v", m.Job, err)
		}
	}
	finalMissed, err := sched2.ListMissedJobs(ctx)
	if err != nil {
		t.Fatalf("ListMissedJobs final: %v", err)
	}
	if len(finalMissed) != 0 {
		t.Fatalf("expected 0 missed jobs after dismissing rest, got %+v", finalMissed)
	}
	foundClear := false
	for _, key := range alerts.Cleared() {
		if key == "missed_schedule:boot_02" {
			foundClear = true
		}
	}
	if !foundClear {
		t.Fatalf("expected missed_schedule:boot_02 alert to clear once all missed jobs resolved, cleared=%v", alerts.Cleared())
	}
}

// =============================================================================
// WP-125 Acceptance (Part 2): Change window to 23:00–03:00 -> derived jobs move,
// fixed jobs (expiry monitor, quarterly review, audit verify, weekly backup) stay!
// =============================================================================

func TestWP125AcceptancePart2_WindowChangeRecomputesDerivedKeepsFixed(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	st := openTestStore(t)

	// Start on Saturday 2026-12-05 12:00 (day before 1st Sunday of Dec 2026 = Dec 6).
	clock := NewFakeClock(time.Date(2026, 12, 5, 12, 0, 0, 0, loc))

	sched, err := New(Config{
		Store:    st,
		BootID:   "boot_win",
		Clock:    clock,
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Settings: staticSettings{win: DefaultWindowConfig()},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sched.Stop(ctx) })

	// Verify initial default derived times (01:00-05:00 -> 02:30, 03:30, 05:30).
	initial := sched.DerivedTimes()
	if initial.CleanupNightly != "02:30" || initial.CleanupSunday != "03:30" || initial.RestoreDrill != "05:30" {
		t.Fatalf("initial derived times = %+v, want 02:30 / 03:30 / 05:30", initial)
	}

	// Change exclusive window to 23:00-03:00 (midnight-crossing).
	res, err := sched.OnWindowChanged(ctx, WindowConfig{
		Enabled: true,
		Start:   "23:00",
		End:     "03:00",
		Days:    AllDays(),
		TZ:      DefaultWindowTZ,
	})
	if err != nil {
		t.Fatalf("OnWindowChanged(23:00-03:00): %v", err)
	}
	if !res.Effective {
		t.Fatal("expected exclusive window to be effective on 8 GB lean hub")
	}
	if res.DerivedTimes.CleanupNightly != "00:30" ||
		res.DerivedTimes.CleanupSunday != "01:30" ||
		res.DerivedTimes.RestoreDrill != "03:30" {
		t.Fatalf("OnWindowChanged derived times = %+v, want 00:30 / 01:30 / 03:30", res.DerivedTimes)
	}

	// Inspect ListSchedules: verify exact next due timestamps for derived AND fixed jobs!
	schedules, err := sched.ListSchedules(ctx)
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	byName := make(map[string]ScheduleInfo, len(schedules))
	for _, info := range schedules {
		byName[info.Name] = info
	}

	assertNextLocal := func(job string, want time.Time, wantClock string) {
		t.Helper()
		info, ok := byName[job]
		if !ok {
			t.Fatalf("job %q missing from ListSchedules", job)
		}
		if !info.Active || info.NextDueAt == nil {
			t.Fatalf("job %q inactive or nil NextDueAt: %+v", job, info)
		}
		if info.Schedule != wantClock {
			t.Fatalf("job %q schedule = %q, want %q", job, info.Schedule, wantClock)
		}
		got := time.UnixMilli(*info.NextDueAt).In(loc)
		if !got.Equal(want) {
			t.Fatalf("job %q next_due_at = %v, want %v", job, got, want)
		}
	}

	// Derived jobs moved to 00:30, 01:30, 03:30 on 1st Sunday (2026-12-06):
	assertNextLocal(JobCleanupNightly, time.Date(2026, 12, 6, 0, 30, 0, 0, loc), "00:30")
	assertNextLocal(JobCleanupSunday, time.Date(2026, 12, 6, 1, 30, 0, 0, loc), "01:30")
	assertNextLocal(JobRestoreDrill, time.Date(2026, 12, 6, 3, 30, 0, 0, loc), "03:30")
	assertNextLocal(JobExclusiveWindowOpen, time.Date(2026, 12, 5, 23, 0, 0, 0, loc), "23:00")
	assertNextLocal(JobExclusiveWindowClose, time.Date(2026, 12, 6, 3, 0, 0, 0, loc), "03:00")
	assertNextLocal(JobExclusiveWindowNotice, time.Date(2026, 12, 5, 22, 30, 0, 0, loc), "22:30")

	// Fixed clock jobs stayed completely untouched!
	assertNextLocal(JobExpiryMonitor, time.Date(2026, 12, 6, 6, 0, 0, 0, loc), "06:00")
	assertNextLocal(JobExpiryMonitorPost, time.Date(2026, 12, 6, 9, 0, 0, 0, loc), "09:00")
	assertNextLocal(JobBackupHourly, time.Date(2026, 12, 5, 12, 15, 0, 0, loc), ":15")
	assertNextLocal(JobBackupWeekly, time.Date(2026, 12, 6, 3, 10, 0, 0, loc), "03:10")
	assertNextLocal(JobDevinfoVerify, time.Date(2026, 12, 6, 4, 15, 0, 0, loc), "04:15")
	assertNextLocal(JobDevinfoDeepVerify, time.Date(2026, 12, 7, 6, 0, 0, 0, loc), "06:00")
	assertNextLocal(JobAuditVerifyDaily, time.Date(2026, 12, 6, 4, 30, 0, 0, loc), "04:30")
	assertNextLocal(JobAuditVerifyWeekly, time.Date(2026, 12, 6, 5, 0, 0, 0, loc), "05:00")
	assertNextLocal(JobQuarterlyAccessReview, time.Date(2027, 1, 4, 10, 0, 0, 0, loc), "10:00")
	assertNextLocal(JobSwapWearSample, time.Date(2026, 12, 5, 23, 55, 0, 0, loc), "23:55")

	// Also prove the tick loop actually fires at those exact ListSchedules times!
	fired := make(map[string]time.Time)
	var firedMu sync.Mutex
	recordFire := func(name string) {
		if err := sched.RegisterHandler(name, func(_ context.Context, rc RunContext) error {
			firedMu.Lock()
			fired[name] = rc.DueAt.In(loc)
			firedMu.Unlock()
			return nil
		}); err != nil {
			t.Fatalf("RegisterHandler(%s): %v", name, err)
		}
	}
	for _, j := range []string{JobCleanupNightly, JobCleanupSunday, JobRestoreDrill, JobExpiryMonitor, JobBackupWeekly} {
		recordFire(j)
	}

	// Step through from Sat 2026-12-05 23:00 to Sun 2026-12-06 06:30 in 5-min ticks.
	clock.Set(time.Date(2026, 12, 5, 23, 0, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick start: %v", err)
	}
	sched.WaitHandlers()
	for i := 0; i < 90; i++ {
		clock.Advance(5 * time.Minute)
		if err := sched.Tick(ctx); err != nil {
			t.Fatalf("Tick step %d: %v", i, err)
		}
		sched.WaitHandlers()
	}

	firedMu.Lock()
	defer firedMu.Unlock()
	checkFired := func(job string, want time.Time) {
		t.Helper()
		got, ok := fired[job]
		if !ok {
			t.Fatalf("job %q never fired during simulation", job)
		}
		if !got.Equal(want) {
			t.Fatalf("job %q fired at %v, want %v", job, got, want)
		}
	}
	checkFired(JobCleanupNightly, time.Date(2026, 12, 6, 0, 30, 0, 0, loc))
	checkFired(JobCleanupSunday, time.Date(2026, 12, 6, 1, 30, 0, 0, loc))
	checkFired(JobBackupWeekly, time.Date(2026, 12, 6, 3, 10, 0, 0, loc))
	checkFired(JobRestoreDrill, time.Date(2026, 12, 6, 3, 30, 0, 0, loc))
	checkFired(JobExpiryMonitor, time.Date(2026, 12, 6, 6, 0, 0, 0, loc))
}

// =============================================================================
// Mid-day window edit after derived run: must NOT re-run or mark missed (C20)
// =============================================================================

func TestWindowEditAfterDerivedRunDoesNotDoubleRunOrMiss(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	st := openTestStore(t)

	// Window 00:00-04:00 -> cleanup_nightly runs at 01:30.
	win0 := WindowConfig{Enabled: true, Start: "00:00", End: "04:00", Days: AllDays(), TZ: DefaultWindowTZ}
	clock := NewFakeClock(time.Date(2026, 12, 14, 1, 29, 0, 0, loc))

	sched, err := New(Config{
		Store:  st,
		BootID: "boot_midday",
		Clock:  clock,
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		Window: &win0,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sched.Stop(ctx) })

	var cleanupRuns atomic.Int32
	if err := sched.RegisterHandler(JobCleanupNightly, func(_ context.Context, _ RunContext) error {
		cleanupRuns.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler: %v", err)
	}

	// Tick at 01:29, then 01:30 -> cleanup_nightly runs once.
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 01:29: %v", err)
	}
	clock.Advance(time.Minute)
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 01:30: %v", err)
	}
	sched.WaitHandlers()
	if cleanupRuns.Load() != 1 {
		t.Fatalf("cleanupRuns = %d, want 1", cleanupRuns.Load())
	}

	// At 02:00, edit window to 01:00-05:00 (cleanup_nightly moves to 02:30 today!).
	// Per C20: editing the window at 02:00 after a 01:30 derived run MUST NOT run it again today.
	clock.Set(time.Date(2026, 12, 14, 2, 0, 0, 0, loc))
	if _, err := sched.OnWindowChanged(ctx, DefaultWindowConfig()); err != nil {
		t.Fatalf("OnWindowChanged: %v", err)
	}

	// Advance past 02:30 today -> must NOT fire a second time today.
	clock.Set(time.Date(2026, 12, 14, 2, 35, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 02:35: %v", err)
	}
	sched.WaitHandlers()
	if cleanupRuns.Load() != 1 {
		t.Fatalf("cleanup_nightly double-ran on same day after window edit: count=%d", cleanupRuns.Load())
	}

	// Advance to tomorrow 02:30 -> fires cleanly!
	clock.Set(time.Date(2026, 12, 15, 2, 30, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick tomorrow 02:30: %v", err)
	}
	sched.WaitHandlers()
	if cleanupRuns.Load() != 2 {
		t.Fatalf("cleanup_nightly did not run next day at new time 02:30: count=%d", cleanupRuns.Load())
	}

	// Also verify: moving derived time into the past for today (before it ran) neither runs late nor marks missed.
	clock.Set(time.Date(2026, 12, 16, 2, 0, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick Dec 16 02:00: %v", err)
	}
	if _, err := sched.OnWindowChanged(ctx, win0); err != nil { // moves cleanup_nightly to 01:30 (already passed!)
		t.Fatalf("OnWindowChanged to 00:00-04:00: %v", err)
	}
	clock.Advance(30 * time.Second)
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick Dec 16 02:00:30: %v", err)
	}
	sched.WaitHandlers()
	if cleanupRuns.Load() != 2 {
		t.Fatalf("derived time moved into past must not run immediately: count=%d", cleanupRuns.Load())
	}
	missed, err := sched.ListMissedJobs(ctx)
	if err != nil {
		t.Fatalf("ListMissedJobs: %v", err)
	}
	for _, m := range missed {
		if m.Job == JobCleanupNightly {
			t.Fatalf("derived time moved into past must not be marked missed: %+v", m)
		}
	}
}

// =============================================================================
// Heavy fixed job refusal vs non-heavy fixed job allowed inside window (R12)
// =============================================================================

func TestHeavyFixedJobRefusedNonHeavyAllowed(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clock := NewFakeClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))

	t.Run("startup refuses fixed heavy job inside default 01:00-05:00 window", func(t *testing.T) {
		_, err := New(Config{
			Store: st,
			Clock: clock,
			ExtraEntries: []Entry{{
				Name:  "custom_heavy_fixed",
				Rule:  RuleFixed,
				Kind:  KindJob,
				Heavy: true,
				Spec:  ScheduleSpec{Cadence: CadenceDaily, Hour: 2, Minute: 0},
			}},
		})
		if !errors.Is(err, ErrHeavyFixedInWindow) {
			t.Fatalf("expected ErrHeavyFixedInWindow, got %v", err)
		}
	})

	t.Run("startup refuses config override marking built-in fixed job heavy inside window", func(t *testing.T) {
		heavyTrue := true
		_, err := New(Config{
			Store: st,
			Clock: clock,
			Overrides: map[string]FixedOverride{
				JobBackupNightly: {Heavy: &heavyTrue}, // 03:00 inside 01:00-05:00
			},
		})
		if !errors.Is(err, ErrHeavyFixedInWindow) {
			t.Fatalf("expected ErrHeavyFixedInWindow for heavy backup_nightly override, got %v", err)
		}
	})

	t.Run("startup refuses fixed time override on derived entry", func(t *testing.T) {
		_, err := New(Config{
			Store: st,
			Clock: clock,
			Overrides: map[string]FixedOverride{
				JobCleanupNightly: {At: "04:00"},
			},
		})
		if !errors.Is(err, ErrDerivedOverrideRefused) {
			t.Fatalf("expected ErrDerivedOverrideRefused, got %v", err)
		}
	})

	t.Run("non-heavy fixed job inside window is allowed; heavy fixed job outside window refused if window moves over it", func(t *testing.T) {
		sched, err := New(Config{
			Store: st,
			Clock: clock,
			ExtraEntries: []Entry{
				{
					Name:  "custom_light_in_window",
					Rule:  RuleFixed,
					Kind:  KindJob,
					Heavy: false,
					Spec:  ScheduleSpec{Cadence: CadenceDaily, Hour: 2, Minute: 15},
				},
				{
					Name:  "custom_heavy_outside_window",
					Rule:  RuleFixed,
					Kind:  KindJob,
					Heavy: true,
					Spec:  ScheduleSpec{Cadence: CadenceDaily, Hour: 23, Minute: 30},
				},
			},
		})
		if err != nil {
			t.Fatalf("expected non-heavy in window and heavy outside window to succeed, got %v", err)
		}
		t.Cleanup(func() { _ = sched.Stop(ctx) })

		// Registering a heavy fixed job inside the window at runtime is refused.
		err = sched.RegisterEntry(Entry{
			Name:  "runtime_heavy_in_window",
			Rule:  RuleFixed,
			Kind:  KindJob,
			Heavy: true,
			Spec:  ScheduleSpec{Cadence: CadenceDaily, Hour: 3, Minute: 0},
		})
		if !errors.Is(err, ErrHeavyFixedInWindow) {
			t.Fatalf("RegisterEntry heavy inside window err = %v, want ErrHeavyFixedInWindow", err)
		}

		// Moving window to 23:00-03:00 now encloses custom_heavy_outside_window (23:30) -> refused!
		_, err = sched.OnWindowChanged(ctx, WindowConfig{
			Enabled: true,
			Start:   "23:00",
			End:     "03:00",
			Days:    AllDays(),
			TZ:      DefaultWindowTZ,
		})
		if !errors.Is(err, ErrHeavyFixedInWindow) {
			t.Fatalf("OnWindowChanged enclosing heavy fixed job err = %v, want ErrHeavyFixedInWindow", err)
		}
	})
}

// =============================================================================
// Profile & heavy-builder effective state: window entries only active on lean
// =============================================================================

func TestWindowEntriesActiveOnlyWhenWindowEffective(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clock := NewFakeClock(time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC))

	// Standard (16 GB) hub: window is saved but inactive, window open/close/notice inactive,
	// derived jobs use standard times (02:30/03:30/05:30).
	winCustom := WindowConfig{Enabled: true, Start: "23:00", End: "03:00", Days: AllDays(), TZ: DefaultWindowTZ}
	schedStd, err := New(Config{
		Store:  st,
		Clock:  clock,
		Caps:   limits.For(limits.Standard, limits.DiskNormal),
		Window: &winCustom,
	})
	if err != nil {
		t.Fatalf("New standard: %v", err)
	}
	t.Cleanup(func() { _ = schedStd.Stop(ctx) })

	if schedStd.WindowEffective() {
		t.Fatal("standard profile must have WindowEffective == false")
	}
	dt := schedStd.DerivedTimes()
	if dt.CleanupNightly != "02:30" || dt.CleanupSunday != "03:30" || dt.RestoreDrill != "05:30" {
		t.Fatalf("inactive window derived times = %+v, want 02:30/03:30/05:30", dt)
	}
	infos, err := schedStd.ListSchedules(ctx)
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	for _, info := range infos {
		if info.Name == JobExclusiveWindowOpen || info.Name == JobExclusiveWindowClose || info.Name == JobExclusiveWindowNotice {
			if info.Active || info.NextDueAt != nil {
				t.Fatalf("window entry %q must be inactive on standard hub: %+v", info.Name, info)
			}
		}
	}

	// Lean hub toggles HasHeavyBuilder true -> inactive (02:30/03:30/05:30), then false -> active (00:30/01:30/03:30).
	schedLean, err := New(Config{
		Store:           st,
		Clock:           clock,
		Caps:            limits.For(limits.Lean, limits.DiskNormal),
		Window:          &winCustom,
		HasHeavyBuilder: true,
	})
	if err != nil {
		t.Fatalf("New lean: %v", err)
	}
	t.Cleanup(func() { _ = schedLean.Stop(ctx) })

	if schedLean.WindowEffective() {
		t.Fatal("lean hub with heavy builder must have WindowEffective == false")
	}
	dtActive := schedLean.SetHasHeavyBuilder(false)
	if !schedLean.WindowEffective() {
		t.Fatal("lean hub after heavy builder offline must have WindowEffective == true")
	}
	if dtActive.CleanupNightly != "00:30" || dtActive.CleanupSunday != "01:30" || dtActive.RestoreDrill != "03:30" {
		t.Fatalf("reactivated lean derived times = %+v, want 00:30/01:30/03:30", dtActive)
	}
}

// =============================================================================
// Overlapping run skipped (`previous_running`), handler failure alert & clear,
// and NTP wall-clock jump (> 120 s) protection (Master Plan C20)
// =============================================================================

func TestOverlapSkipHandlerFailureAndNTPJump(t *testing.T) {
	ctx := context.Background()
	loc := time.UTC
	st := openTestStore(t)
	clock := NewFakeClock(time.Date(2026, 12, 14, 10, 14, 0, 0, loc))
	alerts := &fakeAlerts{}

	sched, err := New(Config{
		Store:  st,
		BootID: "boot_ops",
		Clock:  clock,
		Alerts: alerts,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sched.Stop(ctx) })

	// 1. Overlapping hourly backup: block first run across next hour -> second is skipped (previous_running).
	started := make(chan struct{})
	release := make(chan struct{})
	var backupCalls atomic.Int32
	if err := sched.RegisterHandler(JobBackupHourly, func(_ context.Context, _ RunContext) error {
		if backupCalls.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler(backup_hourly): %v", err)
	}

	if err := sched.Tick(ctx); err != nil { // 10:14
		t.Fatalf("Tick 10:14: %v", err)
	}
	clock.Advance(time.Minute) // 10:15
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 10:15: %v", err)
	}
	<-started

	// Advance 1 hour while 10:15 backup is still running -> 11:15 must be skipped!
	clock.Advance(time.Hour) // 11:15
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 11:15: %v", err)
	}
	close(release)
	sched.WaitHandlers()

	if backupCalls.Load() != 1 {
		t.Fatalf("expected 1 backup run (second skipped), got %d", backupCalls.Load())
	}
	var state1115 string
	due1115 := time.Date(2026, 12, 14, 11, 15, 0, 0, loc).UnixMilli()
	if err := st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT state FROM schedule_run WHERE job = ? AND due_at = ?`,
			JobBackupHourly, due1115).Scan(&state1115)
	}); err != nil {
		t.Fatalf("query skipped row: %v", err)
	}
	if RunState(state1115) != StateSkipped {
		t.Fatalf("11:15 state = %q, want %q", state1115, StateSkipped)
	}

	// 2. Handler failure raises schedule_failed (warning); subsequent success clears it.
	var failOnce atomic.Bool
	failOnce.Store(true)
	if err := sched.RegisterHandler(JobExpiryMonitor, func(_ context.Context, _ RunContext) error {
		if failOnce.Swap(false) {
			return errors.New("upstream error")
		}
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler(expiry_monitor): %v", err)
	}

	clock.Set(time.Date(2026, 12, 15, 6, 0, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick Dec 15 06:00: %v", err)
	}
	sched.WaitHandlers()

	var sawFailedAlert bool
	for _, a := range alerts.Raised() {
		if a.Kind == AlertKindScheduleFailed && a.Severity == SeverityWarning && a.DedupeKey == "schedule_failed:expiry_monitor" {
			sawFailedAlert = true
		}
	}
	if !sawFailedAlert {
		t.Fatalf("expected schedule_failed warning alert, got %+v", alerts.Raised())
	}

	clock.Set(time.Date(2026, 12, 16, 6, 0, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick Dec 16 06:00: %v", err)
	}
	sched.WaitHandlers()

	var sawCleared bool
	for _, k := range alerts.Cleared() {
		if k == "schedule_failed:expiry_monitor" {
			sawCleared = true
		}
	}
	if !sawCleared {
		t.Fatalf("expected schedule_failed:expiry_monitor to clear after success, cleared=%v", alerts.Cleared())
	}

	// 3. NTP clock jump (> 120 s wall vs monotonic): re-evaluates without firing jumped jobs or double-running.
	var briefCalls atomic.Int32
	if err := sched.RegisterHandler(JobMorningBrief, func(_ context.Context, _ RunContext) error {
		briefCalls.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler(morning_brief): %v", err)
	}
	clock.Set(time.Date(2026, 12, 17, 8, 25, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick 08:25: %v", err)
	}
	sched.WaitHandlers()
	briefCalls.Store(0) // reset after stepping past Dec 16 08:30

	// Jump wall clock forward 10 minutes WITHOUT advancing monotonic clock (NTP forward jump).
	clock.JumpWall(10 * time.Minute) // now Dec 17 08:35
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick after NTP forward jump: %v", err)
	}
	sched.WaitHandlers()
	if briefCalls.Load() != 0 {
		t.Fatalf("NTP wall jump across 08:30 must not fire morning_brief late; got %d", briefCalls.Load())
	}

	// Next day: run Dec 18 08:30 normally, then jump wall clock backward 10 minutes and advance
	// across 08:30 again -> primary key (job, due_at) guarantees it never double-runs!
	clock.Set(time.Date(2026, 12, 18, 8, 29, 0, 0, loc))
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick Dec 18 08:29: %v", err)
	}
	clock.Advance(time.Minute) // Dec 18 08:30
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick Dec 18 08:30: %v", err)
	}
	sched.WaitHandlers()
	if briefCalls.Load() != 1 {
		t.Fatalf("expected Dec 18 08:30 brief to run once, got %d", briefCalls.Load())
	}

	clock.JumpWall(-10 * time.Minute) // NTP backward jump to 08:20
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick after NTP backward jump: %v", err)
	}
	clock.Advance(11 * time.Minute) // advance back past 08:30 to 08:31
	if err := sched.Tick(ctx); err != nil {
		t.Fatalf("Tick crossing 08:30 second time: %v", err)
	}
	sched.WaitHandlers()
	if briefCalls.Load() != 1 {
		t.Fatalf("NTP backward jump must never double-run Dec 18 08:30 brief; got %d", briefCalls.Load())
	}
}

// =============================================================================
// End-to-end stream.Hub + reducers.ReduceHub wire compatibility test
// =============================================================================

func TestScheduleMissedStreamReducerIntegration(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	st := openTestStore(t)

	hub := stream.New(stream.Config{
		Store: st,
		Caps:  limits.For(limits.Lean, limits.DiskNormal),
	})
	t.Cleanup(func() { _ = hub.Close() })

	t0800 := time.Date(2026, 12, 14, 8, 0, 0, 0, loc)
	t0900 := time.Date(2026, 12, 14, 9, 0, 0, 0, loc)
	clock := NewFakeClock(t0900)

	sched, err := New(Config{
		Store:     st,
		BootID:    "boot_stream",
		Clock:     clock,
		Publisher: hub, // real stream.Hub!
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sched.Stop(ctx) })

	missed, err := sched.SweepMissedRange(ctx, t0800, t0900)
	if err != nil {
		t.Fatalf("SweepMissedRange: %v", err)
	}
	if len(missed) == 0 {
		t.Fatal("expected missed jobs between 08:00 and 09:00")
	}

	// Read committed events from topic `hub`, decode through stream.DecodeCommittedEvent,
	// and reduce through reducers.ReduceHub to verify full wire compatibility!
	var committed []store.CommittedEvent
	if err := st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx,
			`SELECT topic, seq, type, payload, at FROM event WHERE topic = 'hub' ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			if err := rows.Scan(&ce.Topic, &ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			committed = append(committed, ce)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read hub events: %v", err)
	}

	state := reducers.NewHubState()
	state.HasSnapshot = true
	for _, ce := range committed {
		wireEv := stream.DecodeCommittedEvent("hub", ce)
		state = reducers.ReduceHub(state, &v1.ServerFrame{
			Frame: &v1.ServerFrame_Event{Event: wireEv},
		})
	}

	wantBriefDue := time.Date(2026, 12, 14, 8, 30, 0, 0, loc).UnixMilli()
	var found bool
	for _, ms := range state.MissedSchedules {
		if ms.Job == JobMorningBrief && ms.DueAt == wantBriefDue && ms.Reason == ReasonHubStopped {
			found = true
		}
	}
	if !found {
		t.Fatalf("reducers.ReduceHub missed_schedules = %+v; missing morning_brief@%d", state.MissedSchedules, wantBriefDue)
	}
}

// =============================================================================
// Simulated week with a 6-hour outage (Master Plan C20 Tests that prove it)
// =============================================================================

func TestSimulatedWeekWithSixHourOutage(t *testing.T) {
	ctx := context.Background()
	loc := time.FixedZone("CST", 8*3600)
	st := openTestStore(t)

	// Start Monday 2026-12-07 00:00:00 (7-day week through Sunday 2026-12-13 23:55).
	start := time.Date(2026, 12, 7, 0, 0, 0, 0, loc)
	clock := NewFakeClock(start)
	alerts := &fakeAlerts{}

	var (
		mu             sync.Mutex
		briefRuns      int
		weeklyRuns     int
		cleanupL1Runs  int
		cleanupL2Runs  int
		heartbeatPolls int
	)

	wireHandlers := func(s *Scheduler) {
		for job, fn := range map[string]Handler{
			JobMorningBrief: func(_ context.Context, _ RunContext) error {
				mu.Lock()
				briefRuns++
				mu.Unlock()
				return nil
			},
			JobWeeklyReport: func(_ context.Context, _ RunContext) error {
				mu.Lock()
				weeklyRuns++
				mu.Unlock()
				return nil
			},
			JobCleanupNightly: func(_ context.Context, _ RunContext) error {
				mu.Lock()
				cleanupL1Runs++
				mu.Unlock()
				return nil
			},
			JobCleanupSunday: func(_ context.Context, _ RunContext) error {
				mu.Lock()
				cleanupL2Runs++
				mu.Unlock()
				return nil
			},
			JobNodeHeartbeatSweep: func(_ context.Context, _ RunContext) error {
				mu.Lock()
				heartbeatPolls++
				mu.Unlock()
				return nil
			},
		} {
			if err := s.RegisterHandler(job, fn); err != nil {
				t.Fatalf("RegisterHandler(%s): %v", job, err)
			}
		}
	}

	sched1, err := New(Config{
		Store:  st,
		BootID: "boot_week_1",
		Clock:  clock,
		Alerts: alerts,
	})
	if err != nil {
		t.Fatalf("New sched1: %v", err)
	}
	wireHandlers(sched1)

	// Run Monday 00:00 through Wednesday 06:00 in 15-minute ticks.
	outageStart := time.Date(2026, 12, 9, 6, 0, 0, 0, loc) // Wednesday 06:00
	outageEnd := time.Date(2026, 12, 9, 12, 0, 0, 0, loc)  // Wednesday 12:00 (6-hour outage!)
	weekEnd := time.Date(2026, 12, 14, 0, 0, 0, 0, loc)    // Next Monday 00:00

	for !clock.Now().After(outageStart) {
		if err := sched1.Tick(ctx); err != nil {
			t.Fatalf("sched1.Tick(%v): %v", clock.Now(), err)
		}
		sched1.WaitHandlers()
		if clock.Now().Equal(outageStart) {
			break
		}
		clock.Advance(15 * time.Minute)
	}
	if err := sched1.Stop(ctx); err != nil {
		t.Fatalf("sched1.Stop: %v", err)
	}

	// Simulate 6-hour outage (Wednesday 06:00 -> 12:00).
	clock.Set(outageEnd)
	sched2, err := New(Config{
		Store:  st,
		BootID: "boot_week_2",
		Clock:  clock,
		Alerts: alerts,
	})
	if err != nil {
		t.Fatalf("New sched2: %v", err)
	}
	t.Cleanup(func() { _ = sched2.Stop(ctx) })
	wireHandlers(sched2)

	missed, err := sched2.SweepMissed(ctx)
	if err != nil {
		t.Fatalf("SweepMissed: %v", err)
	}

	// Verify Wednesday morning_brief (08:30) was missed, polls were NOT missed, and brief did NOT run late.
	mu.Lock()
	briefsBeforeResume := briefRuns
	pollsBeforeResume := heartbeatPolls
	mu.Unlock()
	if briefsBeforeResume != 2 { // Monday + Tuesday only
		t.Fatalf("briefRuns before outage end = %d, want 2 (Mon+Tue)", briefsBeforeResume)
	}

	var sawWedBriefMissed bool
	for _, m := range missed {
		if m.Job == JobNodeHeartbeatSweep || m.Job == JobDevinfoPRPoll {
			t.Fatalf("poll %q wrongly marked missed", m.Job)
		}
		if m.Job == JobMorningBrief && time.UnixMilli(m.DueAt).In(loc).Equal(time.Date(2026, 12, 9, 8, 30, 0, 0, loc)) {
			sawWedBriefMissed = true
		}
	}
	if !sawWedBriefMissed {
		t.Fatalf("Wednesday 08:30 morning_brief not in missed list: %+v", missed)
	}

	// Continue running from Wednesday 12:00 through Sunday 23:45 in 15-minute ticks.
	for clock.Now().Before(weekEnd) {
		if err := sched2.Tick(ctx); err != nil {
			t.Fatalf("sched2.Tick(%v): %v", clock.Now(), err)
		}
		sched2.WaitHandlers()
		clock.Advance(15 * time.Minute)
	}

	mu.Lock()
	defer mu.Unlock()
	// 5 workdays minus 1 missed Wednesday = 4 automatic morning briefs (Mon, Tue, Thu, Fri).
	if briefRuns != 4 {
		t.Fatalf("briefRuns over week = %d, want 4 (Wed missed and never auto-caught-up)", briefRuns)
	}
	if weeklyRuns != 1 {
		t.Fatalf("weeklyRuns = %d, want 1 (Friday 17:00)", weeklyRuns)
	}
	if cleanupL1Runs != 7 {
		t.Fatalf("cleanupL1Runs = %d, want 7 (daily 02:30)", cleanupL1Runs)
	}
	if cleanupL2Runs != 1 {
		t.Fatalf("cleanupL2Runs = %d, want 1 (Sunday 03:30)", cleanupL2Runs)
	}
	if heartbeatPolls <= pollsBeforeResume {
		t.Fatalf("polls did not resume after restart: before=%d after=%d", pollsBeforeResume, heartbeatPolls)
	}
}

// =============================================================================
// Background Start/Stop + concurrent OnWindowChanged / ListSchedules (-race)
// =============================================================================

func TestBackgroundLoopConcurrentWindowChanges(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	clock := NewFakeClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))

	sched, err := New(Config{
		Store:        st,
		BootID:       "boot_bg",
		Clock:        clock,
		TickInterval: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var pollTicks atomic.Int32
	if err := sched.RegisterHandler(JobNodeHeartbeatSweep, func(_ context.Context, _ RunContext) error {
		pollTicks.Add(1)
		return nil
	}); err != nil {
		t.Fatalf("RegisterHandler: %v", err)
	}

	if err := sched.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := sched.Start(ctx); err == nil {
		t.Fatal("second Start should return an error")
	}

	// Concurrently advance clock, mutate window, and read schedules under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			clock.Advance(10 * time.Second)
			time.Sleep(3 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		windows := []WindowConfig{
			{Enabled: true, Start: "23:00", End: "03:00", Days: AllDays(), TZ: DefaultWindowTZ},
			DefaultWindowConfig(),
		}
		for i := 0; i < 10; i++ {
			if _, err := sched.OnWindowChanged(ctx, windows[i%2]); err != nil {
				t.Errorf("OnWindowChanged(%d): %v", i, err)
			}
			if _, err := sched.ListSchedules(ctx); err != nil {
				t.Errorf("ListSchedules(%d): %v", i, err)
			}
		}
	}()
	wg.Wait()

	stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := sched.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if pollTicks.Load() == 0 {
		t.Fatal("expected background loop to dispatch node_heartbeat_sweep at least once")
	}
}

func TestDefaultRegistryCompletenessAndMetrics(t *testing.T) {
	entries := DefaultEntries()
	seen := make(map[string]Entry, len(entries))
	for _, e := range entries {
		if _, dup := seen[e.Name]; dup {
			t.Fatalf("duplicate entry name %q", e.Name)
		}
		if err := e.Spec.Validate(); err != nil {
			t.Fatalf("entry %q invalid spec: %v", e.Name, err)
		}
		if e.Heavy {
			t.Fatalf("built-in entry %q must not be marked Heavy (R12)", e.Name)
		}
		seen[e.Name] = e
	}

	required := []struct {
		name  string
		rule  Rule
		kind  Kind
		clock string
	}{
		{JobCleanupNightly, RuleDerived, KindJob, "02:30"},
		{JobCleanupSunday, RuleDerived, KindJob, "03:30"},
		{JobRestoreDrill, RuleDerived, KindJob, "05:30"},
		{JobExclusiveWindowOpen, RuleDerived, KindJob, "01:00"},
		{JobExclusiveWindowClose, RuleDerived, KindJob, "05:00"},
		{JobExclusiveWindowNotice, RuleDerived, KindMonitor, "00:30"},
		{JobBackupHourly, RuleFixed, KindJob, ":15"},
		{JobBackupNightly, RuleFixed, KindJob, "03:00"},
		{JobBackupWeekly, RuleFixed, KindJob, "03:10"},
		{JobDevinfoVerify, RuleFixed, KindJob, "04:15"},
		{JobDevinfoDeepVerify, RuleFixed, KindJob, "06:00"},
		{JobAuditVerifyDaily, RuleFixed, KindJob, "04:30"},
		{JobAuditVerifyWeekly, RuleFixed, KindJob, "05:00"},
		{JobExpiryMonitor, RuleFixed, KindJob, "06:00"},
		{JobExpiryMonitorPost, RuleFixed, KindJob, "09:00"},
		{JobQuarterlyAccessReview, RuleFixed, KindJob, "10:00"},
		{JobMorningBrief, RuleFixed, KindJob, "08:30"},
		{JobDailyUpdates, RuleFixed, KindJob, "08:05"},
		{JobReport1800, RuleFixed, KindJob, "18:00"},
		{JobWeeklyReport, RuleFixed, KindJob, "17:00"},
		{JobStaleDetector, RuleFixed, KindJob, "07:45"},
		{JobSwapWearSample, RuleFixed, KindMonitor, "23:55"},
		{JobSwapWearReset, RuleFixed, KindMonitor, "00:00"},
		{JobNodeHeartbeatSweep, RuleFixed, KindPoll, "10s"},
		{JobDevinfoPRPoll, RuleFixed, KindPoll, "1m0s"},
		{JobGitHubReviewPoll, RuleFixed, KindPoll, "1m0s"},
	}

	for _, want := range required {
		e, ok := seen[want.name]
		if !ok {
			t.Fatalf("required entry %q missing from DefaultEntries()", want.name)
		}
		if e.Rule != want.rule || e.Kind != want.kind || e.Spec.ClockString() != want.clock {
			t.Fatalf("entry %q = (%s, %s, %s), want (%s, %s, %s)",
				want.name, e.Rule, e.Kind, e.Spec.ClockString(), want.rule, want.kind, want.clock)
		}
	}

	// Verify C20 Prometheus metrics render cleanly on metrics.Registry.
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_metrics"})
	m, err := NewMetrics(reg)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	m.IncRun(JobMorningBrief, StateMissed)
	m.IncRun(JobMorningBrief, StateDone)
	m.ObserveLag(1250 * time.Millisecond)

	var buf bytes.Buffer
	if err := reg.WriteText(&buf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	text := buf.String()
	for _, needle := range []string{
		`guild_schedule_runs_total{entry="morning_brief",state="missed"} 1`,
		`guild_schedule_runs_total{entry="morning_brief",state="done"} 1`,
		`guild_schedule_lag_seconds_count 1`,
	} {
		if !strings.Contains(text, needle) {
			t.Fatalf("Prometheus output missing %q:\n%s", needle, text)
		}
	}
}
