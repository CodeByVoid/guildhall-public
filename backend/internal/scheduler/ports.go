package scheduler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Stream topics, events, audit actions and alert kinds owned by C20 scheduler
// (Master Plan Part 20 C20, C24, R16, R32; Dev Plan §3.14).
const (
	TopicHub            = "hub"
	EventScheduleMissed = "schedule.missed"

	AlertKindMissedSchedule = "missed_schedule"
	AlertKindScheduleFailed = "schedule_failed"

	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"

	AuditActionRunNow    = "schedule.run_now"
	AuditActionDismissed = "schedule.dismissed"

	ReasonHubStopped      = "hub_stopped"
	ReasonPreviousRunning = "previous_running"
	ReasonHeavyFixed      = "schedule_heavy_fixed"
)

// Sentinel errors returned by Scheduler operations.
var (
	// ErrHeavyFixedInWindow is returned when a fixed-clock heavy job falls inside the exclusive
	// window (R12, Master Plan C20 config error `schedule_heavy_fixed`).
	ErrHeavyFixedInWindow = errors.New(ReasonHeavyFixed)
	// ErrDerivedOverrideRefused is returned when config attempts to set a fixed clock override on
	// a window-derived entry (Master Plan C20 Configuration).
	ErrDerivedOverrideRefused = errors.New("scheduler: fixed time override refused for derived entry")
	// ErrUnknownJob is returned when referencing an entry name not in the registry.
	ErrUnknownJob = errors.New("scheduler: unknown job")
	// ErrMissedJobNotFound is returned when no schedule_run row matches (job, due_at).
	ErrMissedJobNotFound = errors.New("scheduler: missed job not found")
	// ErrNotMissed is returned when RunMissedJob/DismissMissedJob targets a run not in state missed.
	ErrNotMissed = errors.New("scheduler: job run is not in missed state")
	// ErrJobAlreadyRunning is returned when RunMissedJob is called while an instance is already active.
	ErrJobAlreadyRunning = errors.New("scheduler: job is already running")
	// ErrNoHandler is returned when RunMissedJob targets an entry with no registered handler.
	ErrNoHandler = errors.New("scheduler: no handler registered for job")
	// ErrInvalidWindow is returned when an exclusive window configuration fails validation (R37).
	ErrInvalidWindow = errors.New("window_invalid")
	// ErrInvalidSchedule is returned when a schedule specification or clock override is malformed.
	ErrInvalidSchedule = errors.New("scheduler: invalid schedule")
)

// Clock supplies the current wall time in the hub's local timezone.
type Clock interface {
	Now() time.Time
}

// MonotonicClock is an optional Clock extension used to detect NTP wall-clock jumps > 120 s
// (Master Plan C20 Failure modes).
type MonotonicClock interface {
	Clock
	Monotonic() time.Duration
}

// SystemClock reads the OS wall clock in a configured location and tracks monotonic uptime.
type SystemClock struct {
	loc  *time.Location
	boot time.Time
}

// NewSystemClock creates a SystemClock anchored to loc (defaults to time.Local).
func NewSystemClock(loc *time.Location) *SystemClock {
	if loc == nil {
		loc = time.Local
	}
	return &SystemClock{loc: loc, boot: time.Now()}
}

// Now returns the current time in the configured hub local timezone.
func (c *SystemClock) Now() time.Time {
	return time.Now().In(c.loc)
}

// Monotonic returns monotonic elapsed duration since clock creation.
func (c *SystemClock) Monotonic() time.Duration {
	return time.Since(c.boot)
}

// FakeClock is a thread-safe injectable clock for deterministic tests.
type FakeClock struct {
	mu   sync.RWMutex
	now  time.Time
	mono time.Duration
	loc  *time.Location
}

// NewFakeClock creates a FakeClock starting at t (preserving t's Location).
func NewFakeClock(t time.Time) *FakeClock {
	loc := t.Location()
	if loc == nil {
		loc = time.UTC
	}
	return &FakeClock{now: t.In(loc), loc: loc}
}

// Now returns the fake wall clock time in its configured Location.
func (c *FakeClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Monotonic returns the fake monotonic elapsed duration.
func (c *FakeClock) Monotonic() time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mono
}

// Advance moves both wall time and monotonic time forward by d (normal elapsed time, not an NTP jump).
func (c *FakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d).In(c.loc)
	c.mono += d
	return c.now
}

// Set sets wall time to t and adjusts monotonic time by the same delta when moving forward
// (normal simulated progression). Use JumpWall to simulate an NTP jump.
func (c *FakeClock) Set(t time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := t.In(c.loc)
	if delta := next.Sub(c.now); delta > 0 {
		c.mono += delta
	}
	c.now = next
	return c.now
}

// JumpWall changes wall time by d without advancing the monotonic clock, simulating an NTP jump.
func (c *FakeClock) JumpWall(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d).In(c.loc)
	return c.now
}

// AlertSink raises and clears scheduler alerts. Only internal/alerts writes alert rows (WP-182).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
	Clear(ctx context.Context, dedupeKey string) error
}

// Alert is an alert request emitted by scheduler (R32, Dev Plan §3.14, Master Plan C24).
type Alert struct {
	Kind       string         // "missed_schedule" | "schedule_failed"
	Severity   string         // "warning"
	Source     string         // "scheduler"
	SubjectRef string         // entry name or boot id
	DedupeKey  string         // "missed_schedule:<boot_id>" | "schedule_failed:<entry>"
	Detail     map[string]any // structured non-secret detail
}

// AuditSink records scheduler audit rows (C20: schedule.run_now).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit record produced by scheduler.
type AuditEvent struct {
	Action string         // e.g. "schedule.run_now"
	Actor  string         // member id or "system"
	Target string         // entry name
	Detail map[string]any // structured non-secret detail
}

// Publisher publishes events onto stream topics (R16: topic "hub", event "schedule.missed").
// internal/stream.Hub implements this interface directly.
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// SettingsPort reads hub settings without querying `hub_setting` directly (AGENTS.md §4).
type SettingsPort interface {
	ExclusiveWindow(ctx context.Context) (WindowConfig, error)
}

// RunContext supplies execution metadata to a scheduled handler.
type RunContext struct {
	Job    string
	DueAt  time.Time
	Manual bool   // true when invoked via RunMissedJob
	Actor  string // "system" on scheduled tick; member ID on manual RunMissedJob
}

// Handler executes one scheduled entry. Handlers run in their own goroutine on ticks and
// must respect ctx cancellation.
type Handler func(ctx context.Context, rc RunContext) error

// Metrics observes scheduler runs and lag (Master Plan C20 Observability).
type Metrics interface {
	IncRun(entry string, state RunState)
	ObserveLag(lag time.Duration)
}

type registryMetrics struct {
	runs *metrics.CounterVec
	lag  *metrics.Histogram
}

// NewMetrics registers the C20 Prometheus metrics (`guild_schedule_runs_total` and
// `guild_schedule_lag_seconds`) on reg.
func NewMetrics(reg *metrics.Registry) (Metrics, error) {
	if reg == nil {
		return nil, errors.New("scheduler: metrics registry is nil")
	}
	runs, err := reg.RegisterCounterVec(
		"guild_schedule_runs_total",
		"Total scheduled job executions by entry and terminal state.",
		"entry", "state",
	)
	if err != nil {
		return nil, fmt.Errorf("scheduler: register guild_schedule_runs_total: %w", err)
	}
	lag, err := reg.RegisterHistogram(
		"guild_schedule_lag_seconds",
		"Delay between scheduled due_at and execution start in seconds.",
		[]float64{0.1, 0.5, 1, 5, 15, 30, 60, 120, 300},
	)
	if err != nil {
		return nil, fmt.Errorf("scheduler: register guild_schedule_lag_seconds: %w", err)
	}
	return &registryMetrics{runs: runs, lag: lag}, nil
}

func (m *registryMetrics) IncRun(entry string, state RunState) {
	m.runs.With(entry, string(state)).Inc()
}

func (m *registryMetrics) ObserveLag(lag time.Duration) {
	secs := lag.Seconds()
	if secs < 0 {
		secs = 0
	}
	m.lag.Observe(secs)
}

// FeatureFlags controls optional-integration active predicates for entries whose Master Plan C20
// "Active when" depends on whether an integration is configured.
type FeatureFlags struct {
	DrillEnabled            bool
	DevinfoConfigured       bool
	ArchiveRemoteConfigured bool
	BackupTargetConfigured  bool
	ProviderAccountExists   bool
	OnDutyRosterExists      bool
	BuildNodeRegistered     bool
}

// DefaultFeatureFlags returns flags enabling the standard scheduled entries (including restore
// drill and devinfo verify/poll) so fresh hubs and unit tests exercise the complete schedule set.
func DefaultFeatureFlags() FeatureFlags {
	return FeatureFlags{
		DrillEnabled:            true,
		DevinfoConfigured:       true,
		ArchiveRemoteConfigured: true,
		BackupTargetConfigured:  true,
		ProviderAccountExists:   true,
		OnDutyRosterExists:      true,
		BuildNodeRegistered:     true,
	}
}
