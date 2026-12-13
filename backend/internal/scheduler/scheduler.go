package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Internal sentinel row stored in `schedule_run` to persist the last scheduler tick watermark
// across hub restarts without modifying migrations 0001–0003 (ADR 0110).
const (
	watermarkJob   = "_scheduler_watermark"
	watermarkState = "watermark"
)

// Operational defaults (Master Plan C20).
const (
	DefaultTickInterval       = 10 * time.Second
	DefaultClockJumpThreshold = 120 * time.Second
)

// FixedOverride overrides a compiled-in fixed entry's clock time or heavy classification at start
// (`schedule.<entry>.at` in Master Plan C20 Configuration). Overriding a derived entry's fixed
// clock time is refused; placing a heavy fixed entry inside the exclusive window is refused with
// ErrHeavyFixedInWindow (`schedule_heavy_fixed`).
type FixedOverride struct {
	At    string // optional "HH:MM" override for fixed clock entries
	Heavy *bool  // optional heavy flag override
}

// Config configures a Scheduler.
type Config struct {
	Store    *store.Store   // required
	BootID   string         // hub boot ULID; used for missed_schedule alert dedupe_key
	Caps     limits.Caps    // defaults to 8 GB baseline (limits.Lean, limits.DiskNormal)
	Location *time.Location // hub local timezone; defaults to Clock.Now().Location() or time.Local
	Clock    Clock          // defaults to SystemClock(Location)

	// Window supplies the initial buildq.exclusive_window value when Settings is nil.
	// If both Window and Settings are nil, DefaultWindowConfig() is used.
	Window   *WindowConfig
	Settings SettingsPort

	// HasHeavyBuilder reports whether a heavy-capable build node or cloud runner is currently
	// available (R37, Dev Plan §19.18). When true, the exclusive window is saved but inactive.
	HasHeavyBuilder bool

	// Features toggles optional-integration active predicates. Nil uses DefaultFeatureFlags().
	Features *FeatureFlags

	// Offsets overrides derived-schedule offsets (defaults to 90m / 150m / 30m / 30m).
	Offsets DerivedOffsets

	// Overrides applies fixed-schedule config overrides (`schedule.<entry>.at`) at startup.
	Overrides map[string]FixedOverride

	// ExtraEntries registers additional entries validated at startup (e.g. heavy-fixed checks).
	ExtraEntries []Entry

	// TickInterval sets the background ticker cadence (defaults to 10 s so 10 s polls tick on time).
	TickInterval time.Duration

	// ClockJumpThreshold sets the wall-vs-monotonic NTP jump threshold (defaults to 120 s per C20).
	ClockJumpThreshold time.Duration

	Alerts    AlertSink
	Audit     AuditSink
	Publisher Publisher
	Metrics   Metrics
	Logger    *slog.Logger
}

// MissedJob represents one missed row in `schedule_run` (admin.proto MissedJob).
type MissedJob struct {
	Job    string   `json:"job"`
	DueAt  int64    `json:"due_at"` // ms UTC
	State  RunState `json:"state"`
	RanAt  *int64   `json:"ran_at,omitempty"`
	Reason string   `json:"reason"`
}

// ScheduleInfo is the read-only projection returned by ListSchedules (Master Plan C20).
type ScheduleInfo struct {
	Name              string        `json:"name"`
	Rule              Rule          `json:"rule"`
	Kind              Kind          `json:"kind"`
	Heavy             bool          `json:"heavy"`
	Active            bool          `json:"active"`
	Schedule          string        `json:"schedule"` // "HH:MM", ":MM", or interval
	NextDueAt         *int64        `json:"next_due_at,omitempty"`
	LastState         RunState      `json:"last_state,omitempty"`
	LastRanAt         *int64        `json:"last_ran_at,omitempty"`
	DerivedFromWindow *WindowConfig `json:"derived_from_window,omitempty"`
	Owner             string        `json:"owner,omitempty"`
}

// WindowChangeResult is returned by OnWindowChanged for settings/P18 display (R12, R37).
type WindowChangeResult struct {
	Window       WindowConfig    `json:"window"`
	Effective    bool            `json:"effective"`
	DerivedTimes DerivedTimes    `json:"derived_times"`
	Warnings     []WindowWarning `json:"warnings,omitempty"`
}

type entryRuntime struct {
	entry           Entry
	handler         Handler
	running         bool
	notBefore       time.Time // derived entries never fire/miss for times <= notBefore after window edit
	lastIntervalRun time.Time // interval polls/monitors
	lastClockDue    time.Time // clock-based monitors (dedup without SQLite rows)
	lastState       RunState
	lastRanAt       int64
	lastPeriodDone  string // PeriodKey of last done/running execution (prevents mid-day double run on window edit)
}

// Scheduler owns every hub time trigger, missed-run detection and window-derived recomputation.
type Scheduler struct {
	store              *store.Store
	bootID             string
	caps               limits.Caps
	loc                *time.Location
	clock              Clock
	offsets            DerivedOffsets
	tickInterval       time.Duration
	clockJumpThreshold time.Duration
	alerts             AlertSink
	audit              AuditSink
	pub                Publisher
	metrics            Metrics
	log                *slog.Logger

	// evalMu serializes Tick, SweepMissed, OnWindowChanged, SetHasHeavyBuilder and SetFeatures
	// so a due time is never evaluated against two different window configurations (Master Plan C20).
	evalMu sync.Mutex

	// mu guards entry state, running flags, window config, feature flags and clock watermarks.
	mu              sync.RWMutex
	window          WindowConfig
	hasHeavyBuilder bool
	features        FeatureFlags
	order           []string
	entries         map[string]*entryRuntime

	lastTick     time.Time
	lastWall     time.Time
	lastMono     time.Duration
	hasMono      bool
	tickInited   bool
	missedBootID string

	loopMu   sync.Mutex
	loopStop context.CancelFunc
	loopDone chan struct{}

	handlerWG sync.WaitGroup
}

// New constructs and validates a Scheduler.
func New(cfg Config) (*Scheduler, error) {
	if cfg.Store == nil {
		return nil, errors.New("scheduler: store is required")
	}

	caps := cfg.Caps
	if caps.Name() == "" {
		// 8 GB baseline is the reference default (Dev Plan §19, ADR 0030).
		caps = limits.For(limits.Lean, limits.DiskNormal)
	}

	loc := cfg.Location
	clock := cfg.Clock
	if clock == nil {
		if loc == nil {
			loc = time.Local
		}
		clock = NewSystemClock(loc)
	} else if loc == nil {
		loc = clock.Now().Location()
		if loc == nil {
			loc = time.Local
		}
	}

	win := DefaultWindowConfig()
	if cfg.Settings != nil {
		loaded, err := cfg.Settings.ExclusiveWindow(context.Background())
		if err != nil {
			return nil, fmt.Errorf("scheduler: load exclusive window setting: %w", err)
		}
		win = loaded
	} else if cfg.Window != nil {
		win = cfg.Window.Clone()
	}

	offsets := cfg.Offsets.withDefaults()
	val := ValidateWindow(win, caps.RouteHeavyOffHub() && !cfg.HasHeavyBuilder, offsets)
	if !val.Valid() {
		return nil, fmt.Errorf("scheduler: initial exclusive window: %w", val.Err())
	}

	features := DefaultFeatureFlags()
	if cfg.Features != nil {
		features = *cfg.Features
	}

	tickInterval := cfg.TickInterval
	if tickInterval <= 0 {
		tickInterval = DefaultTickInterval
	}
	jumpThreshold := cfg.ClockJumpThreshold
	if jumpThreshold <= 0 {
		jumpThreshold = DefaultClockJumpThreshold
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	bootID := cfg.BootID
	if bootID == "" {
		bootID = "boot_default"
	}

	s := &Scheduler{
		store:              cfg.Store,
		bootID:             bootID,
		caps:               caps,
		loc:                loc,
		clock:              clock,
		offsets:            offsets,
		tickInterval:       tickInterval,
		clockJumpThreshold: jumpThreshold,
		alerts:             cfg.Alerts,
		audit:              cfg.Audit,
		pub:                cfg.Publisher,
		metrics:            cfg.Metrics,
		log:                logger,
		window:             win,
		hasHeavyBuilder:    cfg.HasHeavyBuilder,
		features:           features,
		entries:            make(map[string]*entryRuntime),
		missedBootID:       bootID,
	}

	for _, e := range DefaultEntries() {
		s.addEntryLocked(e)
	}
	for _, e := range cfg.ExtraEntries {
		if err := s.validateAndAddEntryLocked(e); err != nil {
			return nil, err
		}
	}

	// Apply fixed-time / heavy overrides (Master Plan C20 Configuration & Failure modes).
	for name, ov := range cfg.Overrides {
		rt, ok := s.entries[name]
		if !ok {
			return nil, fmt.Errorf("%w: override for %q", ErrUnknownJob, name)
		}
		if ov.At != "" {
			if rt.entry.Rule == RuleDerived {
				return nil, fmt.Errorf("%w: %q", ErrDerivedOverrideRefused, name)
			}
			ct, err := ParseClockTime(ov.At)
			if err != nil {
				return nil, fmt.Errorf("scheduler: override for %q: %w", name, err)
			}
			rt.entry.Spec.Hour = ct.Hour
			rt.entry.Spec.Minute = ct.Minute
		}
		if ov.Heavy != nil {
			rt.entry.Heavy = *ov.Heavy
		}
	}

	// Compute initial derived schedules and validate that no fixed heavy entry overlaps the window.
	s.recomputeDerivedLocked()
	if err := s.validateFixedHeavyLocked(s.window); err != nil {
		return nil, err
	}

	// Hydrate recent completed period state from SQLite so mid-day window edits after a restart
	// never re-run a derived job that already ran in the current period.
	if err := s.hydrateRecentRuns(context.Background()); err != nil {
		return nil, fmt.Errorf("scheduler: hydrate schedule_run state: %w", err)
	}

	return s, nil
}

func (s *Scheduler) addEntryLocked(e Entry) {
	if _, exists := s.entries[e.Name]; !exists {
		s.order = append(s.order, e.Name)
	}
	s.entries[e.Name] = &entryRuntime{entry: e}
}

func (s *Scheduler) validateAndAddEntryLocked(e Entry) error {
	if e.Name == "" || e.Name == watermarkJob {
		return fmt.Errorf("%w: invalid entry name %q", ErrInvalidSchedule, e.Name)
	}
	if err := e.Spec.Validate(); err != nil {
		return fmt.Errorf("scheduler: entry %q: %w", e.Name, err)
	}
	if e.Rule == "" {
		e.Rule = RuleFixed
	}
	if e.Kind == "" {
		e.Kind = KindJob
	}
	if e.ActiveWhen == "" {
		e.ActiveWhen = ActiveAlways
	}
	if e.Rule == RuleFixed && e.Heavy && SpecOverlapsWindow(e.Spec, s.window) {
		return fmt.Errorf("%w: fixed heavy job %q (%s) falls inside exclusive window %s-%s",
			ErrHeavyFixedInWindow, e.Name, e.Spec.ClockString(), s.window.Start, s.window.End)
	}
	s.addEntryLocked(e)
	return nil
}

// RegisterEntry registers a custom entry at runtime, enforcing the R12 rule that fixed heavy jobs
// inside the exclusive window are refused with ErrHeavyFixedInWindow (`schedule_heavy_fixed`).
func (s *Scheduler) RegisterEntry(e Entry) error {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateAndAddEntryLocked(e); err != nil {
		return err
	}
	if e.Rule == RuleDerived {
		s.recomputeDerivedLocked()
	}
	return nil
}

// RegisterHandler attaches a handler function to a registered schedule entry.
func (s *Scheduler) RegisterHandler(job string, h Handler) error {
	if h == nil {
		return fmt.Errorf("scheduler: nil handler for %q", job)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rt, ok := s.entries[job]
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnknownJob, job)
	}
	rt.handler = h
	return nil
}

// Location returns the hub local timezone used by the scheduler.
func (s *Scheduler) Location() *time.Location {
	return s.loc
}

// WindowEffective reports whether the exclusive window is currently enabled and needed
// (8 GB lean hub with no heavy-capable build node or cloud runner; R37, Dev Plan §19.18).
func (s *Scheduler) WindowEffective() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.windowEffectiveLocked()
}

func (s *Scheduler) windowEffectiveLocked() bool {
	return s.window.Enabled && s.windowNeededLocked()
}

func (s *Scheduler) windowNeededLocked() bool {
	return s.caps.RouteHeavyOffHub() && !s.hasHeavyBuilder
}

// DerivedTimes returns the currently active derived times (`cleanup_nightly`, `cleanup_sunday`,
// `restore_drill`) for P18 display.
func (s *Scheduler) DerivedTimes() DerivedTimes {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return DeriveWindowTimes(s.window, s.windowEffectiveLocked(), s.offsets)
}

// OnWindowChanged validates and applies a `buildq.exclusive_window` update (R12, R37, C20),
// recomputing all window-derived schedules while leaving all fixed-clock entries untouched.
// Any derived due time that moves into the past for today is scheduled for the next period and is
// neither run immediately nor marked missed; any derived job that already ran in the current
// period is not run a second time in that period.
func (s *Scheduler) OnWindowChanged(_ context.Context, cfg WindowConfig) (WindowChangeResult, error) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	needed := s.windowNeededLocked()
	val := ValidateWindow(cfg, needed, s.offsets)
	if !val.Valid() {
		return WindowChangeResult{}, val.Err()
	}

	// Refuse if the new window encloses a fixed heavy job (R12).
	if err := s.validateFixedHeavyLocked(cfg); err != nil {
		return WindowChangeResult{}, err
	}

	now := s.clock.Now().In(s.loc)
	s.window = cfg.Clone()
	s.recomputeDerivedLocked()
	s.advanceDerivedGuardsLocked(now)

	effective := s.windowEffectiveLocked()
	derived := DeriveWindowTimes(s.window, effective, s.offsets)

	return WindowChangeResult{
		Window:       s.window.Clone(),
		Effective:    effective,
		DerivedTimes: derived,
		Warnings:     val.Warnings,
	}, nil
}

// SetHasHeavyBuilder updates whether an external heavy-capable build node or cloud runner is
// available, re-evaluating whether the exclusive window is effective and recomputing derived times.
func (s *Scheduler) SetHasHeavyBuilder(has bool) DerivedTimes {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.clock.Now().In(s.loc)
	s.hasHeavyBuilder = has
	s.recomputeDerivedLocked()
	s.advanceDerivedGuardsLocked(now)
	return DeriveWindowTimes(s.window, s.windowEffectiveLocked(), s.offsets)
}

// SetFeatures updates the optional-integration feature flags dynamically.
func (s *Scheduler) SetFeatures(f FeatureFlags) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	s.mu.Lock()
	s.features = f
	s.mu.Unlock()
}

func (s *Scheduler) validateFixedHeavyLocked(win WindowConfig) error {
	for _, name := range s.order {
		rt := s.entries[name]
		if rt.entry.Rule == RuleFixed && rt.entry.Heavy && SpecOverlapsWindow(rt.entry.Spec, win) {
			return fmt.Errorf("%w: fixed heavy job %q (%s) falls inside exclusive window %s-%s",
				ErrHeavyFixedInWindow, rt.entry.Name, rt.entry.Spec.ClockString(), win.Start, win.End)
		}
	}
	return nil
}

func (s *Scheduler) recomputeDerivedLocked() {
	effective := s.windowEffectiveLocked()
	derived := DeriveWindowTimes(s.window, effective, s.offsets)
	c1, _ := ParseClockTime(derived.CleanupNightly)
	c2, _ := ParseClockTime(derived.CleanupSunday)
	drill, _ := ParseClockTime(derived.RestoreDrill)

	start, errS := ParseClockTime(s.window.Start)
	end, errE := ParseClockTime(s.window.End)
	days, errD := parseDayStrings(s.window.Days)
	if errS != nil || errE != nil || errD != nil {
		def := DefaultWindowConfig()
		start, _ = ParseClockTime(def.Start)
		end, _ = ParseClockTime(def.End)
		days = allWeekdays()
	}

	closeDayDelta := 0
	if end.Minutes() < start.Minutes() {
		closeDayDelta = 1
	}
	closeDays := shiftWeekdays(days, closeDayDelta)

	noticeTime, noticeDayDelta := start.AddMinutes(-s.offsets.WindowNoticeBeforeStartMn)
	noticeDays := shiftWeekdays(days, noticeDayDelta)

	for _, name := range s.order {
		rt := s.entries[name]
		if rt.entry.Rule != RuleDerived {
			continue
		}
		switch rt.entry.DerivedRole {
		case DerivedCleanupNightly:
			rt.entry.Spec = ScheduleSpec{Cadence: CadenceDaily, Hour: c1.Hour, Minute: c1.Minute}
		case DerivedCleanupSunday:
			rt.entry.Spec = ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Sunday, Hour: c2.Hour, Minute: c2.Minute}
		case DerivedRestoreDrill:
			rt.entry.Spec = ScheduleSpec{Cadence: CadenceMonthlyNthWeekday, Weekday: time.Sunday, Nth: 1, Hour: drill.Hour, Minute: drill.Minute}
		case DerivedWindowOpen:
			rt.entry.Spec = ScheduleSpec{Cadence: CadenceWeekdays, Hour: start.Hour, Minute: start.Minute, Weekdays: days}
		case DerivedWindowClose:
			rt.entry.Spec = ScheduleSpec{Cadence: CadenceWeekdays, Hour: end.Hour, Minute: end.Minute, Weekdays: closeDays}
		case DerivedWindowNotice:
			rt.entry.Spec = ScheduleSpec{Cadence: CadenceWeekdays, Hour: noticeTime.Hour, Minute: noticeTime.Minute, Weekdays: noticeDays}
		}
	}
}

// advanceDerivedGuardsLocked prevents a window edit from running a derived entry retroactively
// for a newly-derived time already in the past, or re-running a derived maintenance job
// (cleanup_nightly, cleanup_sunday, restore_drill) that already completed in its current calendar
// period (Master Plan C20). Window open/close/notice always take effect at the next future
// occurrence after now (Dev Plan §19.18).
func (s *Scheduler) advanceDerivedGuardsLocked(now time.Time) {
	for _, name := range s.order {
		rt := s.entries[name]
		if rt.entry.Rule != RuleDerived {
			continue
		}
		guard := now
		switch rt.entry.DerivedRole {
		case DerivedCleanupNightly, DerivedCleanupSunday, DerivedRestoreDrill:
			periodKey := rt.entry.Spec.PeriodKey(now, s.loc)
			if periodKey != "" && rt.lastPeriodDone == periodKey {
				// Already ran in this period: advance guard to the end of the period minus 1 ns so
				// midnight (00:00) of the next period is still eligible.
				periodEnd := rt.entry.Spec.PeriodEnd(now, s.loc).Add(-time.Nanosecond)
				if periodEnd.After(guard) {
					guard = periodEnd
				}
			}
		}
		if guard.After(rt.notBefore) {
			rt.notBefore = guard
		}
	}
}

func (s *Scheduler) isActiveLocked(e Entry) bool {
	switch e.ActiveWhen {
	case ActiveAlways, "":
		return true
	case ActiveWindow:
		return s.windowEffectiveLocked()
	case ActiveDrill:
		return s.features.DrillEnabled
	case ActiveDevinfo:
		return s.features.DevinfoConfigured
	case ActiveArchiveRemote:
		return s.features.ArchiveRemoteConfigured
	case ActiveBackupTarget:
		return s.features.BackupTargetConfigured
	case ActiveProvider:
		return s.features.ProviderAccountExists
	case ActiveOnDutyRoster:
		return s.features.OnDutyRosterExists
	case ActiveBuildNode:
		return s.features.BuildNodeRegistered
	default:
		return true
	}
}

// RecoveryStep returns the Master Plan 11.4 step 7 hook for registration with recovery.Runner.
func (s *Scheduler) RecoveryStep() recovery.Step {
	return recovery.Step{
		Number: recovery.StepMissedSchedules,
		Name:   "missed_schedules",
		Run: func(ctx context.Context, st *recovery.State) error {
			missed, err := s.SweepMissed(ctx)
			if err != nil {
				return err
			}
			st.Report.MissedSchedules = len(missed)
			return nil
		},
	}
}

// SweepMissed inspects the persisted tick watermark in SQLite and records every active KindJob
// entry whose scheduled fire time fell strictly inside (watermark, now) as `missed` in
// `schedule_run`, without executing any of them (Dev Plan §16.10, Master Plan 11.4 step 7).
// Monitors and polls are never marked missed. Each newly missed entry publishes `schedule.missed`
// on topic `hub`, and a single `missed_schedule` (warning) alert is raised via AlertSink.
func (s *Scheduler) SweepMissed(ctx context.Context) ([]MissedJob, error) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()

	now := s.clock.Now().In(s.loc)
	watermark, found, err := s.readWatermark(ctx)
	if err != nil {
		return nil, err
	}
	if !found {
		// First boot on a fresh database: initialize watermark just before now so anything due at
		// `now` fires on the first live tick, with nothing missed.
		initMark := now.Add(-time.Millisecond)
		if err := s.writeWatermark(ctx, initMark); err != nil {
			return nil, err
		}
		s.initTickClockLocked(initMark, now)
		return nil, nil
	}
	return s.sweepMissedLocked(ctx, watermark, now)
}

// SweepMissedRange records missed KindJob runs strictly within (from, to) and advances the
// scheduler watermark to `to - 1ms`. Useful both for recovery tests and explicit downtime sweeps.
func (s *Scheduler) SweepMissedRange(ctx context.Context, from, to time.Time) ([]MissedJob, error) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	return s.sweepMissedLocked(ctx, from.In(s.loc), to.In(s.loc))
}

func (s *Scheduler) sweepMissedLocked(ctx context.Context, from, to time.Time) ([]MissedJob, error) {
	if !to.After(from) {
		s.initTickClockLocked(to.Add(-time.Millisecond), to)
		return nil, nil
	}

	type candidate struct {
		job   string
		dueAt time.Time
	}

	s.mu.RLock()
	var candidates []candidate
	for _, name := range s.order {
		rt := s.entries[name]
		if rt.entry.Kind != KindJob || !s.isActiveLocked(rt.entry) {
			continue
		}
		start := from
		if !rt.notBefore.IsZero() && rt.notBefore.After(start) {
			start = rt.notBefore
		}
		dues := rt.entry.Spec.DueInRange(start, to, false, s.loc)
		for _, due := range dues {
			candidates = append(candidates, candidate{job: rt.entry.Name, dueAt: due})
		}
	}
	s.mu.RUnlock()

	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].dueAt.Equal(candidates[j].dueAt) {
			return candidates[i].dueAt.Before(candidates[j].dueAt)
		}
		return candidates[i].job < candidates[j].job
	})

	newWatermark := to.Add(-time.Millisecond)
	var newlyMissed []MissedJob

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		for _, c := range candidates {
			dueMs := c.dueAt.UnixMilli()
			res, err := w.ExecContext(ctx,
				`INSERT OR IGNORE INTO schedule_run (job, due_at, state, ran_at) VALUES (?, ?, ?, NULL)`,
				c.job, dueMs, string(StateMissed))
			if err != nil {
				return fmt.Errorf("scheduler: record missed %s@%d: %w", c.job, dueMs, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("scheduler: rows affected for missed %s@%d: %w", c.job, dueMs, err)
			}
			if n > 0 {
				newlyMissed = append(newlyMissed, MissedJob{
					Job:    c.job,
					DueAt:  dueMs,
					State:  StateMissed,
					Reason: ReasonHubStopped,
				})
			}
		}
		if err := upsertWatermarkTx(ctx, w, newWatermark.UnixMilli()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Update in-memory status and clock anchor.
	s.mu.Lock()
	for _, m := range newlyMissed {
		if rt, ok := s.entries[m.Job]; ok {
			rt.lastState = StateMissed
		}
	}
	s.mu.Unlock()
	s.initTickClockLocked(newWatermark, to)

	if len(newlyMissed) == 0 {
		return nil, nil
	}

	// Emit metrics, publish schedule.missed events and raise one missed_schedule (warning) alert
	// outside the SQLite transaction (Master Plan C20, C24, R16, R32).
	for _, m := range newlyMissed {
		if s.metrics != nil {
			s.metrics.IncRun(m.Job, StateMissed)
		}
		if s.pub != nil {
			payload := &v1.ScheduleMissed{
				Job: &v1.MissedJobRef{
					Job:    m.Job,
					DueAt:  m.DueAt,
					Reason: m.Reason,
				},
			}
			if err := s.pub.Publish(ctx, TopicHub, EventScheduleMissed, payload); err != nil {
				s.log.Warn("scheduler: publish schedule.missed failed", "job", m.Job, "due_at", m.DueAt, "err", err)
			}
		}
	}

	if s.alerts != nil {
		jobSummaries := make([]map[string]any, 0, len(newlyMissed))
		for _, m := range newlyMissed {
			jobSummaries = append(jobSummaries, map[string]any{
				"job":    m.Job,
				"due_at": m.DueAt,
				"reason": m.Reason,
			})
		}
		if err := s.alerts.Raise(ctx, Alert{
			Kind:       AlertKindMissedSchedule,
			Severity:   SeverityWarning,
			Source:     "scheduler",
			SubjectRef: s.bootID,
			DedupeKey:  s.missedAlertDedupeKey(),
			Detail: map[string]any{
				"boot_id": s.bootID,
				"count":   len(newlyMissed),
				"jobs":    jobSummaries,
			},
		}); err != nil {
			s.log.Warn("scheduler: raise missed_schedule alert failed", "count", len(newlyMissed), "err", err)
		}
	}

	return newlyMissed, nil
}

// Tick evaluates all active entries at the current clock time, records due KindJob rows in
// `schedule_run`, skips overlapping runs with reason `previous_running`, and dispatches handlers
// in their own goroutines without blocking the tick (Master Plan C20).
func (s *Scheduler) Tick(ctx context.Context) error {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()

	now := s.clock.Now().In(s.loc)
	monoNow, hasMono := s.readMono()

	// Initialize lastTick on first live tick if SweepMissed has not run yet.
	s.mu.Lock()
	if !s.tickInited {
		s.mu.Unlock()
		wm, found, err := s.readWatermark(ctx)
		if err != nil {
			return err
		}
		if !found {
			wm = now.Add(-time.Millisecond)
		}
		s.mu.Lock()
		s.lastTick = wm
		s.lastWall = now
		s.lastMono = monoNow
		s.hasMono = hasMono
		s.tickInited = true
	}

	// NTP clock jump detection (Master Plan C20: monotonic vs wall clock > 120 s).
	if hasMono && s.hasMono {
		wallDelta := now.Sub(s.lastWall)
		monoDelta := monoNow - s.lastMono
		drift := wallDelta - monoDelta
		if drift < 0 {
			drift = -drift
		}
		if drift > s.clockJumpThreshold {
			s.log.Warn("scheduler: NTP clock jump detected; re-evaluating due times",
				"wall_delta_s", wallDelta.Seconds(),
				"mono_delta_s", monoDelta.Seconds(),
				"drift_s", drift.Seconds(),
			)
			s.lastTick = now.Add(-time.Millisecond)
			s.lastWall = now
			s.lastMono = monoNow
			s.mu.Unlock()
			return s.writeWatermark(ctx, now)
		}
	}

	prevTick := s.lastTick
	s.lastTick = now
	s.lastWall = now
	s.lastMono = monoNow
	s.hasMono = hasMono

	type dispatch struct {
		name      string
		kind      Kind
		spec      ScheduleSpec
		dueAt     time.Time
		handler   Handler
		overlap   bool
		isJob     bool
		periodKey string
	}

	var dispatches []dispatch

	for _, name := range s.order {
		rt := s.entries[name]
		if !s.isActiveLocked(rt.entry) {
			continue
		}

		if rt.entry.Spec.Cadence == CadenceInterval {
			due := rt.lastIntervalRun.IsZero() || !now.Before(rt.lastIntervalRun.Add(rt.entry.Spec.Interval))
			if !due {
				continue
			}
			if rt.running {
				dispatches = append(dispatches, dispatch{
					name:    name,
					kind:    rt.entry.Kind,
					spec:    rt.entry.Spec,
					dueAt:   now,
					overlap: true,
					isJob:   rt.entry.Kind == KindJob,
				})
				continue
			}
			rt.lastIntervalRun = now
			if rt.handler != nil {
				rt.running = true
				dispatches = append(dispatches, dispatch{
					name:    name,
					kind:    rt.entry.Kind,
					spec:    rt.entry.Spec,
					dueAt:   now,
					handler: rt.handler,
					isJob:   rt.entry.Kind == KindJob,
				})
			}
			continue
		}

		// Clock-based schedule.
		evalStart := prevTick
		if !rt.notBefore.IsZero() && rt.notBefore.After(evalStart) {
			evalStart = rt.notBefore
		}
		dues := rt.entry.Spec.DueInRange(evalStart, now, true, s.loc)
		for _, dueAt := range dues {
			if rt.entry.Kind != KindJob {
				// Clock-based monitors (e.g. swap_wear_sample 23:55, swap_wear_reset 00:00,
				// exclusive_window_notice, onduty_handoff): deduplicate in memory.
				if !rt.lastClockDue.IsZero() && !dueAt.After(rt.lastClockDue) {
					continue
				}
				if rt.running {
					dispatches = append(dispatches, dispatch{
						name:    name,
						kind:    rt.entry.Kind,
						spec:    rt.entry.Spec,
						dueAt:   dueAt,
						overlap: true,
						isJob:   false,
					})
					continue
				}
				rt.lastClockDue = dueAt
				if rt.handler != nil {
					rt.running = true
					dispatches = append(dispatches, dispatch{
						name:    name,
						kind:    rt.entry.Kind,
						spec:    rt.entry.Spec,
						dueAt:   dueAt,
						handler: rt.handler,
						isJob:   false,
					})
				}
				continue
			}

			// Durable KindJob entry.
			if rt.running {
				dispatches = append(dispatches, dispatch{
					name:    name,
					kind:    KindJob,
					spec:    rt.entry.Spec,
					dueAt:   dueAt,
					overlap: true,
					isJob:   true,
				})
				continue
			}

			// Reserve the in-flight slot before releasing mu; if there are multiple due times
			// in one tick (e.g. a large FakeClock.Advance), only the first runs concurrently while
			// any subsequent firing while running is recorded as skipped (or runs if no handler).
			periodKey := rt.entry.Spec.PeriodKey(dueAt, s.loc)
			if rt.handler != nil {
				rt.running = true
			}
			dispatches = append(dispatches, dispatch{
				name:      name,
				kind:      KindJob,
				spec:      rt.entry.Spec,
				dueAt:     dueAt,
				handler:   rt.handler,
				isJob:     true,
				periodKey: periodKey,
			})
		}
	}
	s.mu.Unlock()

	// Persist watermark and claim/skip KindJob rows in a single write transaction.
	nowMs := now.UnixMilli()
	var toLaunch []dispatch

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		if err := upsertWatermarkTx(ctx, w, nowMs); err != nil {
			return err
		}
		for _, d := range dispatches {
			if !d.isJob {
				if !d.overlap && d.handler != nil {
					toLaunch = append(toLaunch, d)
				}
				continue
			}
			dueMs := d.dueAt.UnixMilli()
			if d.overlap {
				res, err := w.ExecContext(ctx,
					`INSERT OR IGNORE INTO schedule_run (job, due_at, state, ran_at) VALUES (?, ?, ?, ?)`,
					d.name, dueMs, string(StateSkipped), nowMs)
				if err != nil {
					return fmt.Errorf("scheduler: record skipped %s@%d: %w", d.name, dueMs, err)
				}
				if n, _ := res.RowsAffected(); n > 0 {
					s.recordStateMemory(d.name, StateSkipped, nowMs, "")
					if s.metrics != nil {
						s.metrics.IncRun(d.name, StateSkipped)
					}
					s.log.Info("scheduler: skipped overlapping run",
						"job", d.name, "due_at", dueMs, "reason", ReasonPreviousRunning)
				}
				continue
			}

			// Primary-key dedup: insert due row first; ignore if (job, due_at) already exists.
			res, err := w.ExecContext(ctx,
				`INSERT OR IGNORE INTO schedule_run (job, due_at, state, ran_at) VALUES (?, ?, ?, NULL)`,
				d.name, dueMs, string(StateDue))
			if err != nil {
				return fmt.Errorf("scheduler: insert due %s@%d: %w", d.name, dueMs, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("scheduler: rows affected %s@%d: %w", d.name, dueMs, err)
			}
			if n == 0 {
				// Already recorded (e.g., missed row or NTP backward jump): release running flag.
				if d.handler != nil {
					s.clearRunning(d.name)
				}
				continue
			}

			if d.handler == nil {
				// No handler attached: leave recorded as done-noop? No, keep as skipped/done only if
				// a handler ran; wait — record `done` for registered entries without a handler?
				// Wait: in tests where only morning_brief has a handler attached, leaving other
				// entries as `skipped` or `done`? Wait: marking `done` when no handler is wired
				// avoids leaving stale `due` rows forever, while keeping `running` false.
				if _, err := w.ExecContext(ctx,
					`UPDATE schedule_run SET state = ?, ran_at = ? WHERE job = ? AND due_at = ?`,
					string(StateDone), nowMs, d.name, dueMs); err != nil {
					return fmt.Errorf("scheduler: mark noop done %s@%d: %w", d.name, dueMs, err)
				}
				s.recordStateMemory(d.name, StateDone, nowMs, d.periodKey)
				continue
			}

			if _, err := w.ExecContext(ctx,
				`UPDATE schedule_run SET state = ?, ran_at = ? WHERE job = ? AND due_at = ?`,
				string(StateRunning), nowMs, d.name, dueMs); err != nil {
				return fmt.Errorf("scheduler: mark running %s@%d: %w", d.name, dueMs, err)
			}
			s.recordStateMemory(d.name, StateRunning, nowMs, d.periodKey)
			toLaunch = append(toLaunch, d)
		}
		return nil
	})
	if err != nil {
		// Release running flags reserved for dispatches that failed to commit.
		for _, d := range dispatches {
			if !d.overlap && d.handler != nil {
				s.clearRunning(d.name)
			}
		}
		return err
	}

	// Record overlap metrics for non-job entries.
	for _, d := range dispatches {
		if !d.isJob && d.overlap {
			s.recordStateMemory(d.name, StateSkipped, nowMs, "")
			if s.metrics != nil {
				s.metrics.IncRun(d.name, StateSkipped)
			}
			s.log.Info("scheduler: skipped overlapping monitor/poll",
				"entry", d.name, "reason", ReasonPreviousRunning)
		}
	}

	// Launch handlers in their own goroutines so Tick never blocks (Master Plan C20).
	for _, d := range toLaunch {
		lag := now.Sub(d.dueAt)
		if s.metrics != nil {
			s.metrics.ObserveLag(lag)
		}
		s.handlerWG.Add(1)
		go s.runHandlerAsync(ctx, d.name, d.isJob, d.dueAt, d.periodKey, d.handler)
	}

	return nil
}

func (s *Scheduler) runHandlerAsync(ctx context.Context, name string, isJob bool, dueAt time.Time, periodKey string, h Handler) {
	defer s.handlerWG.Done()
	defer s.clearRunning(name)

	rc := RunContext{
		Job:    name,
		DueAt:  dueAt,
		Manual: false,
		Actor:  "system",
	}
	runErr := h(ctx, rc)
	finishedMs := s.clock.Now().In(s.loc).UnixMilli()

	finalState := StateDone
	if runErr != nil {
		finalState = StateFailed
	}

	if isJob {
		dueMs := dueAt.UnixMilli()
		if err := s.store.Tx(context.Background(), func(w *store.Writer) error {
			_, err := w.ExecContext(context.Background(),
				`UPDATE schedule_run SET state = ?, ran_at = ? WHERE job = ? AND due_at = ?`,
				string(finalState), finishedMs, name, dueMs)
			return err
		}); err != nil {
			s.log.Error("scheduler: persist terminal run state failed", "job", name, "due_at", dueMs, "state", finalState, "err", err)
		}
	}

	donePeriod := ""
	if finalState == StateDone {
		donePeriod = periodKey
	}
	s.recordStateMemory(name, finalState, finishedMs, donePeriod)

	if s.metrics != nil {
		s.metrics.IncRun(name, finalState)
	}

	s.handleRunAlerts(context.Background(), name, dueAt.UnixMilli(), runErr)
}

func (s *Scheduler) handleRunAlerts(ctx context.Context, name string, dueMs int64, runErr error) {
	if s.alerts == nil {
		return
	}
	dedupeKey := AlertKindScheduleFailed + ":" + name
	if runErr != nil {
		if err := s.alerts.Raise(ctx, Alert{
			Kind:       AlertKindScheduleFailed,
			Severity:   SeverityWarning,
			Source:     "scheduler",
			SubjectRef: name,
			DedupeKey:  dedupeKey,
			Detail: map[string]any{
				"job":    name,
				"due_at": dueMs,
				"error":  runErr.Error(),
			},
		}); err != nil {
			s.log.Warn("scheduler: raise schedule_failed alert failed", "job", name, "err", err)
		}
		return
	}
	if err := s.alerts.Clear(ctx, dedupeKey); err != nil {
		s.log.Warn("scheduler: clear schedule_failed alert failed", "job", name, "err", err)
	}
}

// Start launches the background tick loop until ctx is cancelled or Stop is called.
func (s *Scheduler) Start(ctx context.Context) error {
	s.loopMu.Lock()
	defer s.loopMu.Unlock()
	if s.loopDone != nil {
		return errors.New("scheduler: already started")
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.loopStop = cancel
	s.loopDone = done

	go func() {
		defer close(done)
		ticker := time.NewTicker(s.tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				if err := s.Tick(loopCtx); err != nil && !errors.Is(err, context.Canceled) {
					s.log.Warn("scheduler: tick failed", "err", err)
				}
			}
		}
	}()
	return nil
}

// Stop stops the background tick loop (if running) and waits for all in-flight handler goroutines.
func (s *Scheduler) Stop(ctx context.Context) error {
	s.loopMu.Lock()
	cancel := s.loopStop
	done := s.loopDone
	s.loopStop = nil
	s.loopDone = nil
	s.loopMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	handlersDone := make(chan struct{})
	go func() {
		s.handlerWG.Wait()
		close(handlersDone)
	}()
	select {
	case <-handlersDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitHandlers blocks until all asynchronously dispatched tick handlers have finished.
func (s *Scheduler) WaitHandlers() {
	s.handlerWG.Wait()
}

// ListMissedJobs returns every `schedule_run` row currently in state `missed`, ordered by
// `due_at` ascending, then `job` ascending (AdminService.ListMissedJobs).
func (s *Scheduler) ListMissedJobs(ctx context.Context) ([]MissedJob, error) {
	var jobs []MissedJob
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT job, due_at, state, ran_at
			FROM schedule_run
			WHERE state = ? AND job <> ?
			ORDER BY due_at ASC, job ASC`,
			string(StateMissed), watermarkJob)
		if err != nil {
			return fmt.Errorf("scheduler: list missed jobs: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				m     MissedJob
				state string
				ranAt sql.NullInt64
			)
			if err := rows.Scan(&m.Job, &m.DueAt, &state, &ranAt); err != nil {
				return fmt.Errorf("scheduler: scan missed job: %w", err)
			}
			m.State = RunState(state)
			m.Reason = ReasonHubStopped
			if ranAt.Valid {
				v := ranAt.Int64
				m.RanAt = &v
			}
			jobs = append(jobs, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if jobs == nil {
		jobs = []MissedJob{}
	}
	return jobs, nil
}

// RunMissedJob executes one missed scheduled run on demand ("Run now", AdminService.RunMissedJob).
// It audits `schedule.run_now` with actor, executes the registered handler synchronously, updates
// `schedule_run` to `done` (or `failed`), and clears the `missed_schedule` alert once no missed
// jobs remain.
func (s *Scheduler) RunMissedJob(ctx context.Context, actor, job string, dueAtMs int64) (MissedJob, error) {
	if job == "" || dueAtMs <= 0 {
		return MissedJob{}, fmt.Errorf("%w: job and due_at are required", ErrInvalidSchedule)
	}
	if actor == "" {
		actor = "system"
	}

	s.mu.Lock()
	rt, ok := s.entries[job]
	if !ok {
		s.mu.Unlock()
		return MissedJob{}, fmt.Errorf("%w: %q", ErrUnknownJob, job)
	}
	if rt.handler == nil {
		s.mu.Unlock()
		return MissedJob{}, fmt.Errorf("%w: %q", ErrNoHandler, job)
	}
	if rt.running {
		s.mu.Unlock()
		return MissedJob{}, fmt.Errorf("%w: %q", ErrJobAlreadyRunning, job)
	}
	rt.running = true
	h := rt.handler
	spec := rt.entry.Spec
	s.mu.Unlock()
	defer s.clearRunning(job)

	// Atomically verify the row exists in `missed` state and transition it to `running`.
	startedMs := s.clock.Now().In(s.loc).UnixMilli()
	var currentState string
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		if err := w.QueryRowContext(ctx,
			`SELECT state FROM schedule_run WHERE job = ? AND due_at = ?`,
			job, dueAtMs).Scan(&currentState); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %s@%d", ErrMissedJobNotFound, job, dueAtMs)
			}
			return fmt.Errorf("scheduler: lookup missed job %s@%d: %w", job, dueAtMs, err)
		}
		if RunState(currentState) != StateMissed {
			return fmt.Errorf("%w: %s@%d is %s", ErrNotMissed, job, dueAtMs, currentState)
		}
		if _, err := w.ExecContext(ctx,
			`UPDATE schedule_run SET state = ?, ran_at = ? WHERE job = ? AND due_at = ? AND state = ?`,
			string(StateRunning), startedMs, job, dueAtMs, string(StateMissed)); err != nil {
			return fmt.Errorf("scheduler: mark missed job running %s@%d: %w", job, dueAtMs, err)
		}
		return nil
	})
	if err != nil {
		return MissedJob{}, err
	}

	// Audit `schedule.run_now` (Master Plan C20 Observability).
	if s.audit != nil {
		if err := s.audit.Record(ctx, AuditEvent{
			Action: AuditActionRunNow,
			Actor:  actor,
			Target: job,
			Detail: map[string]any{
				"job":    job,
				"due_at": dueAtMs,
			},
		}); err != nil {
			s.log.Warn("scheduler: audit schedule.run_now failed", "job", job, "due_at", dueAtMs, "err", err)
		}
	}

	dueAt := time.UnixMilli(dueAtMs).In(s.loc)
	runErr := h(ctx, RunContext{
		Job:    job,
		DueAt:  dueAt,
		Manual: true,
		Actor:  actor,
	})

	finishedMs := s.clock.Now().In(s.loc).UnixMilli()
	finalState := StateDone
	if runErr != nil {
		finalState = StateFailed
	}

	if err := s.store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`UPDATE schedule_run SET state = ?, ran_at = ? WHERE job = ? AND due_at = ?`,
			string(finalState), finishedMs, job, dueAtMs)
		return err
	}); err != nil {
		return MissedJob{}, fmt.Errorf("scheduler: update missed job %s@%d to %s: %w", job, dueAtMs, finalState, err)
	}

	donePeriod := ""
	if finalState == StateDone {
		donePeriod = spec.PeriodKey(dueAt, s.loc)
	}
	s.recordStateMemory(job, finalState, finishedMs, donePeriod)

	if s.metrics != nil {
		s.metrics.IncRun(job, finalState)
	}
	s.handleRunAlerts(context.Background(), job, dueAtMs, runErr)
	s.maybeClearMissedAlert(context.Background())

	ranAt := finishedMs
	res := MissedJob{
		Job:    job,
		DueAt:  dueAtMs,
		State:  finalState,
		RanAt:  &ranAt,
		Reason: ReasonHubStopped,
	}
	if runErr != nil {
		return res, fmt.Errorf("scheduler: run missed job %s@%d: %w", job, dueAtMs, runErr)
	}
	return res, nil
}

// DismissMissedJob marks a missed scheduled run as `skipped` without running it, records an audit
// entry, and clears the `missed_schedule` alert once no missed jobs remain (Dev Plan §3.14).
func (s *Scheduler) DismissMissedJob(ctx context.Context, actor, job string, dueAtMs int64) (MissedJob, error) {
	if job == "" || dueAtMs <= 0 {
		return MissedJob{}, fmt.Errorf("%w: job and due_at are required", ErrInvalidSchedule)
	}
	if actor == "" {
		actor = "system"
	}
	nowMs := s.clock.Now().In(s.loc).UnixMilli()
	err := s.store.Tx(ctx, func(w *store.Writer) error {
		var state string
		if err := w.QueryRowContext(ctx,
			`SELECT state FROM schedule_run WHERE job = ? AND due_at = ?`,
			job, dueAtMs).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: %s@%d", ErrMissedJobNotFound, job, dueAtMs)
			}
			return fmt.Errorf("scheduler: lookup missed job %s@%d: %w", job, dueAtMs, err)
		}
		if RunState(state) != StateMissed {
			return fmt.Errorf("%w: %s@%d is %s", ErrNotMissed, job, dueAtMs, state)
		}
		_, err := w.ExecContext(ctx,
			`UPDATE schedule_run SET state = ?, ran_at = ? WHERE job = ? AND due_at = ? AND state = ?`,
			string(StateSkipped), nowMs, job, dueAtMs, string(StateMissed))
		return err
	})
	if err != nil {
		return MissedJob{}, err
	}
	if s.audit != nil {
		if err := s.audit.Record(ctx, AuditEvent{
			Action: AuditActionDismissed,
			Actor:  actor,
			Target: job,
			Detail: map[string]any{"job": job, "due_at": dueAtMs},
		}); err != nil {
			s.log.Warn("scheduler: audit schedule.dismissed failed", "job", job, "due_at", dueAtMs, "err", err)
		}
	}
	if s.metrics != nil {
		s.metrics.IncRun(job, StateSkipped)
	}
	s.maybeClearMissedAlert(ctx)
	ranAt := nowMs
	return MissedJob{
		Job:    job,
		DueAt:  dueAtMs,
		State:  StateSkipped,
		RanAt:  &ranAt,
		Reason: ReasonHubStopped,
	}, nil
}

// ListSchedules returns every compiled-in and registered schedule entry with its rule, kind,
// active state, next due time (guaranteed to match what the tick loop will fire; Master Plan C20),
// last run state, and the window configuration used for derived entries.
func (s *Scheduler) ListSchedules(ctx context.Context) ([]ScheduleInfo, error) {
	// Fetch latest durable run per job from SQLite.
	type lastRow struct {
		state RunState
		ranAt *int64
	}
	dbLatest := make(map[string]lastRow)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT s.job, s.state, s.ran_at
			FROM schedule_run s
			INNER JOIN (
				SELECT job, MAX(due_at) AS max_due
				FROM schedule_run
				WHERE job <> ?
				GROUP BY job
			) latest ON s.job = latest.job AND s.due_at = latest.max_due`,
			watermarkJob)
		if err != nil {
			return fmt.Errorf("scheduler: query latest schedule_run: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				job   string
				state string
				ranAt sql.NullInt64
			)
			if err := rows.Scan(&job, &state, &ranAt); err != nil {
				return fmt.Errorf("scheduler: scan latest schedule_run: %w", err)
			}
			lr := lastRow{state: RunState(state)}
			if ranAt.Valid {
				v := ranAt.Int64
				lr.ranAt = &v
			}
			dbLatest[job] = lr
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	now := s.clock.Now().In(s.loc)
	s.mu.RLock()
	defer s.mu.RUnlock()

	winCopy := s.window.Clone()
	out := make([]ScheduleInfo, 0, len(s.order))
	for _, name := range s.order {
		rt := s.entries[name]
		active := s.isActiveLocked(rt.entry)
		info := ScheduleInfo{
			Name:     rt.entry.Name,
			Rule:     rt.entry.Rule,
			Kind:     rt.entry.Kind,
			Heavy:    rt.entry.Heavy,
			Active:   active,
			Schedule: rt.entry.Spec.ClockString(),
			Owner:    rt.entry.Owner,
		}
		if rt.entry.Rule == RuleDerived {
			wc := winCopy.Clone()
			info.DerivedFromWindow = &wc
		}
		if active {
			next := s.nextDueLocked(rt, now)
			if !next.IsZero() {
				ms := next.UnixMilli()
				info.NextDueAt = &ms
			}
		}
		if rt.entry.Kind == KindJob {
			if lr, ok := dbLatest[name]; ok {
				info.LastState = lr.state
				info.LastRanAt = lr.ranAt
			}
		} else if rt.lastState != "" {
			info.LastState = rt.lastState
			if rt.lastRanAt > 0 {
				v := rt.lastRanAt
				info.LastRanAt = &v
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func (s *Scheduler) nextDueLocked(rt *entryRuntime, now time.Time) time.Time {
	if rt.entry.Spec.Cadence == CadenceInterval {
		if rt.lastIntervalRun.IsZero() {
			return now
		}
		next := rt.lastIntervalRun.Add(rt.entry.Spec.Interval)
		if next.Before(now) {
			return now
		}
		return next
	}
	cursor := now
	if !rt.notBefore.IsZero() && rt.notBefore.After(cursor) {
		cursor = rt.notBefore
	}
	return rt.entry.Spec.NextAfter(cursor, s.loc)
}

func (s *Scheduler) maybeClearMissedAlert(ctx context.Context) {
	if s.alerts == nil {
		return
	}
	remaining, err := s.ListMissedJobs(ctx)
	if err != nil {
		s.log.Warn("scheduler: check remaining missed jobs failed", "err", err)
		return
	}
	if len(remaining) == 0 {
		if err := s.alerts.Clear(ctx, s.missedAlertDedupeKey()); err != nil {
			s.log.Warn("scheduler: clear missed_schedule alert failed", "err", err)
		}
	}
}

func (s *Scheduler) missedAlertDedupeKey() string {
	return AlertKindMissedSchedule + ":" + s.missedBootID
}

func (s *Scheduler) initTickClockLocked(watermark, now time.Time) {
	monoNow, hasMono := s.readMono()
	s.mu.Lock()
	s.lastTick = watermark
	s.lastWall = now
	s.lastMono = monoNow
	s.hasMono = hasMono
	s.tickInited = true
	s.mu.Unlock()
}

func (s *Scheduler) readMono() (time.Duration, bool) {
	if mc, ok := s.clock.(MonotonicClock); ok {
		return mc.Monotonic(), true
	}
	return 0, false
}

func (s *Scheduler) clearRunning(job string) {
	s.mu.Lock()
	if rt, ok := s.entries[job]; ok {
		rt.running = false
	}
	s.mu.Unlock()
}

func (s *Scheduler) recordStateMemory(job string, state RunState, ranAtMs int64, donePeriod string) {
	s.mu.Lock()
	if rt, ok := s.entries[job]; ok {
		rt.lastState = state
		if ranAtMs > 0 {
			rt.lastRanAt = ranAtMs
		}
		if donePeriod != "" {
			rt.lastPeriodDone = donePeriod
		}
	}
	s.mu.Unlock()
}

func (s *Scheduler) hydrateRecentRuns(ctx context.Context) error {
	return s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT job, MAX(due_at)
			FROM schedule_run
			WHERE job <> ? AND state IN ('done', 'running')
			GROUP BY job`,
			watermarkJob)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				job   string
				dueMs int64
			)
			if err := rows.Scan(&job, &dueMs); err != nil {
				return err
			}
			if rt, ok := s.entries[job]; ok {
				rt.lastPeriodDone = rt.entry.Spec.PeriodKey(time.UnixMilli(dueMs).In(s.loc), s.loc)
			}
		}
		return rows.Err()
	})
}

func (s *Scheduler) readWatermark(ctx context.Context) (time.Time, bool, error) {
	var ranAt sql.NullInt64
	err := s.store.Read(ctx, func(r *store.Reader) error {
		err := r.QueryRowContext(ctx,
			`SELECT ran_at FROM schedule_run WHERE job = ? AND due_at = 0`,
			watermarkJob).Scan(&ranAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return time.Time{}, false, fmt.Errorf("scheduler: read watermark: %w", err)
	}
	if !ranAt.Valid {
		return time.Time{}, false, nil
	}
	return time.UnixMilli(ranAt.Int64).In(s.loc), true, nil
}

func (s *Scheduler) writeWatermark(ctx context.Context, at time.Time) error {
	return s.store.Tx(ctx, func(w *store.Writer) error {
		return upsertWatermarkTx(ctx, w, at.UnixMilli())
	})
}

func upsertWatermarkTx(ctx context.Context, w *store.Writer, atMs int64) error {
	_, err := w.ExecContext(ctx, `
		INSERT INTO schedule_run (job, due_at, state, ran_at)
		VALUES (?, 0, ?, ?)
		ON CONFLICT(job, due_at) DO UPDATE SET ran_at = excluded.ran_at`,
		watermarkJob, watermarkState, atMs)
	if err != nil {
		return fmt.Errorf("scheduler: persist watermark: %w", err)
	}
	return nil
}
