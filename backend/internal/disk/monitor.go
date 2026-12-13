package disk

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Canonical wire error reason (contracts/errors.md: resource_exhausted/disk_guard).
const ReasonDiskGuard = "disk_guard"

// ErrDiskGuard is returned when the disk guard blocks starting a build job or turn.
var ErrDiskGuard = errors.New(ReasonDiskGuard)

// Hub stream topic and event name (R16, stream.proto HubGuard).
const (
	TopicHub      = "hub"
	EventHubGuard = "hub.guard"
)

// Default intervals (Master Plan 12.4, 12.6; Dev Plan §3.4, §3.14, §5.1).
const (
	DefaultPollInterval    = 10 * time.Minute
	DefaultAlertClearAfter = 30 * time.Minute
	DefaultDataRoot        = "/Users/guildhall/GuildHall"
)

// Level is the disk threshold tier 0..5 matching Master Plan 12.6 and hubstatus.proto DiskStatus.level.
type Level int

const (
	LevelNormal     Level = 0 // < 70%: normal
	Level1          Level = 1 // >= 70%: run clean-up level 1
	Level2          Level = 2 // >= 80%: run clean-up level 2; warning alert disk_threshold
	LevelHoldBuilds Level = 3 // >= 85%: hold new build jobs (maintenance and P0 still run)
	Level3          Level = 4 // >= 90%: emergency level 3 clean-up; worktree-writing turns wait; critical alert
	LevelStop       Level = 5 // >= 95%: stop starting any agent turn and any job; P0 critical alert
)

func (l Level) String() string {
	switch l {
	case Level1:
		return "level1"
	case Level2:
		return "level2"
	case LevelHoldBuilds:
		return "hold_builds"
	case Level3:
		return "level3"
	case LevelStop:
		return "stop"
	default:
		return "normal"
	}
}

// Thresholds holds the five ascending disk-usage percent thresholds (Master Plan 12.6, Dev Plan §5.1).
type Thresholds struct {
	Level1     int // default 70
	Level2     int // default 80
	HoldBuilds int // default 85
	Level3     int // default 90
	Stop       int // default 95
}

// DefaultThresholds returns the spec thresholds 70 / 80 / 85 / 90 / 95%.
func DefaultThresholds() Thresholds {
	return Thresholds{
		Level1:     70,
		Level2:     80,
		HoldBuilds: 85,
		Level3:     90,
		Stop:       95,
	}
}

// Validate enforces strict ascending threshold ordering (Dev Plan §16.10).
func (t Thresholds) Validate() error {
	if t.Level1 <= 0 || t.Stop > 100 {
		return fmt.Errorf("disk: thresholds out of range (1..100): %+v", t)
	}
	if t.Level1 >= t.Level2 || t.Level2 >= t.HoldBuilds || t.HoldBuilds >= t.Level3 || t.Level3 >= t.Stop {
		return fmt.Errorf("disk: thresholds must be strictly ascending (level1 < level2 < hold_builds < level3 < stop): %+v", t)
	}
	return nil
}

// Evaluate maps a used percentage (0..100) to its Master Plan 12.6 Level.
func (t Thresholds) Evaluate(usedPercent float64) Level {
	switch {
	case usedPercent >= float64(t.Stop):
		return LevelStop
	case usedPercent >= float64(t.Level3):
		return Level3
	case usedPercent >= float64(t.HoldBuilds):
		return LevelHoldBuilds
	case usedPercent >= float64(t.Level2):
		return Level2
	case usedPercent >= float64(t.Level1):
		return Level1
	default:
		return LevelNormal
	}
}

// Sample is one statfs measurement of the hub data volume.
type Sample struct {
	At         time.Time
	Path       string
	TotalBytes uint64
	FreeBytes  uint64
	UsedBytes  uint64
}

// UsedRatio returns used / total in [0, 1].
func (s Sample) UsedRatio() float64 {
	if s.TotalBytes == 0 {
		return 0
	}
	r := float64(s.UsedBytes) / float64(s.TotalBytes)
	if r < 0 {
		return 0
	}
	if r > 1 {
		return 1
	}
	return r
}

// UsedPercent returns used percentage in [0, 100].
func (s Sample) UsedPercent() float64 {
	return s.UsedRatio() * 100.0
}

// Sampler reads free/total space for a path (real statfs or test fake).
type Sampler interface {
	Sample(ctx context.Context, path string) (Sample, error)
}

// AlertSink raises and clears disk_threshold alerts (WP-182 implements it).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
	Clear(ctx context.Context, dedupeKey string) error
}

// Alert is an alert request emitted by the disk monitor.
type Alert struct {
	Kind      string // "disk_threshold"
	Severity  string // "warning" | "critical"
	DedupeKey string
	Detail    map[string]any
}

// Publisher broadcasts hub.guard events on topic "hub" (R16).
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// Metrics receives disk gauge updates (Master Plan C21: guild_disk_used_ratio).
type Metrics interface {
	SetDiskUsedRatio(ratio float64)
}

// Transition reports a change in the evaluated disk threshold level.
type Transition struct {
	From        Level
	To          Level
	UsedPercent float64
	Sample      Sample
	At          time.Time
}

// Status is a snapshot of the disk monitor state (feeds hubstatus.proto DiskStatus).
type Status struct {
	Level       Level
	UsedPercent int // integer percent matching DiskStatus.used_percent
	UsedRatio   float64
	FreeBytes   uint64
	TotalBytes  uint64
	Sample      Sample
	ChangedAt   time.Time
}

// Options configures a Monitor.
type Options struct {
	Path            string // hub data root; default DefaultDataRoot
	Thresholds      *Thresholds
	Sampler         Sampler       // default SystemSampler()
	PollInterval    time.Duration // default 10 min
	AlertClearAfter time.Duration // default 30 min (Dev Plan §3.14)
	Now             func() time.Time
	OnTransition    func(Transition)
	Alerts          AlertSink
	Publisher       Publisher
	Metrics         Metrics
	Logger          *slog.Logger
}

// Monitor polls the hub data volume and enforces Master Plan 12.6 thresholds.
type Monitor struct {
	path            string
	sampler         Sampler
	pollInterval    time.Duration
	alertClearAfter time.Duration
	now             func() time.Time
	onTransition    func(Transition)
	alerts          AlertSink
	publisher       Publisher
	metrics         Metrics
	log             *slog.Logger

	mu                  sync.Mutex
	thresholds          Thresholds
	level               Level
	lastSample          Sample
	changedAt           time.Time
	belowAlertSince     time.Time
	alertSeverityRaised string // "" | "warning" | "critical"
}

// New constructs a disk Monitor.
func New(opts Options) (*Monitor, error) {
	th := DefaultThresholds()
	if opts.Thresholds != nil {
		th = *opts.Thresholds
	}
	if err := th.Validate(); err != nil {
		return nil, err
	}
	path := opts.Path
	if path == "" {
		path = DefaultDataRoot
	}
	sampler := opts.Sampler
	if sampler == nil {
		sampler = SystemSampler()
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	clearAfter := opts.AlertClearAfter
	if clearAfter <= 0 {
		clearAfter = DefaultAlertClearAfter
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Monitor{
		path:            path,
		sampler:         sampler,
		pollInterval:    poll,
		alertClearAfter: clearAfter,
		now:             nowFn,
		onTransition:    opts.OnTransition,
		alerts:          opts.Alerts,
		publisher:       opts.Publisher,
		metrics:         opts.Metrics,
		log:             logger,
		thresholds:      th,
	}, nil
}

// UpdateThresholds validates and applies updated policy thresholds (preserving strict ascending order).
func (m *Monitor) UpdateThresholds(th Thresholds) error {
	if err := th.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	m.thresholds = th
	m.mu.Unlock()
	return nil
}

// Thresholds returns a copy of the active disk thresholds.
func (m *Monitor) Thresholds() Thresholds {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.thresholds
}

// PollInterval returns the configured polling interval (10 min by default).
func (m *Monitor) PollInterval() time.Duration { return m.pollInterval }

// Run samples immediately and then every PollInterval until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	if _, err := m.CheckNow(ctx); err != nil && ctx.Err() == nil {
		m.log.Warn("disk: initial statfs check failed", "path", m.path, "err", err)
	}
	t := time.NewTicker(m.pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := m.CheckNow(ctx); err != nil && ctx.Err() == nil {
				m.log.Warn("disk: statfs check failed", "path", m.path, "err", err)
			}
		}
	}
}

// CheckNow samples the data volume immediately (called periodically and before each build job;
// Dev Plan §3.4) and evaluates thresholds.
func (m *Monitor) CheckNow(ctx context.Context) (Status, error) {
	s, err := m.sampler.Sample(ctx, m.path)
	if err != nil {
		return m.Status(), fmt.Errorf("disk: sample %s: %w", m.path, err)
	}
	if s.At.IsZero() {
		s.At = m.now()
	}
	if s.Path == "" {
		s.Path = m.path
	}
	return m.Evaluate(ctx, s), nil
}

// Evaluate applies one Sample, updating level, alerts, metrics and callbacks.
func (m *Monitor) Evaluate(ctx context.Context, s Sample) Status {
	if s.At.IsZero() {
		s.At = m.now()
	}
	usedPct := s.UsedPercent()
	usedRatio := s.UsedRatio()

	m.mu.Lock()
	next := m.thresholds.Evaluate(usedPct)
	prev := m.level
	var transition *Transition
	if next != prev {
		m.level = next
		m.changedAt = s.At
		transition = &Transition{
			From:        prev,
			To:          next,
			UsedPercent: usedPct,
			Sample:      s,
			At:          s.At,
		}
	}
	m.lastSample = s

	var (
		raiseSeverity string
		clearAlert    bool
	)
	switch {
	case next >= Level3: // >= 90% or >= 95%: critical alert (Dev Plan §3.14)
		m.belowAlertSince = time.Time{}
		if m.alertSeverityRaised != "critical" {
			m.alertSeverityRaised = "critical"
			raiseSeverity = "critical"
		}
	case next >= Level2: // >= 80% or >= 85%: warning alert
		m.belowAlertSince = time.Time{}
		if m.alertSeverityRaised == "" {
			m.alertSeverityRaised = "warning"
			raiseSeverity = "warning"
		}
	default: // below 80%: clear alert after staying below for 30 min (Dev Plan §3.14)
		if m.alertSeverityRaised != "" {
			if m.belowAlertSince.IsZero() {
				m.belowAlertSince = s.At
			}
			if s.At.Sub(m.belowAlertSince) >= m.alertClearAfter {
				m.alertSeverityRaised = ""
				m.belowAlertSince = time.Time{}
				clearAlert = true
			}
		}
	}
	st := m.snapshotLocked()
	m.mu.Unlock()

	if m.metrics != nil {
		m.metrics.SetDiskUsedRatio(usedRatio)
	}
	if transition != nil {
		m.handleTransition(ctx, *transition)
	}
	if raiseSeverity != "" && m.alerts != nil {
		if err := m.alerts.Raise(ctx, Alert{
			Kind:      "disk_threshold",
			Severity:  raiseSeverity,
			DedupeKey: "disk_threshold",
			Detail: map[string]any{
				"level":        int(next),
				"level_name":   next.String(),
				"used_percent": int(usedPct),
				"free_bytes":   s.FreeBytes,
				"total_bytes":  s.TotalBytes,
				"path":         s.Path,
			},
		}); err != nil {
			m.log.Error("disk: raise disk_threshold failed", "err", err)
		}
	}
	if clearAlert && m.alerts != nil {
		if err := m.alerts.Clear(ctx, "disk_threshold"); err != nil {
			m.log.Error("disk: clear disk_threshold failed", "err", err)
		}
	}
	return st
}

func (m *Monitor) handleTransition(ctx context.Context, tr Transition) {
	m.log.Info("disk threshold transition",
		"from", tr.From.String(),
		"to", tr.To.String(),
		"used_percent", int(tr.UsedPercent),
		"free_bytes", tr.Sample.FreeBytes,
	)
	if m.publisher != nil {
		payload := map[string]any{
			"guard":        "disk",
			"level":        tr.To.String(),
			"level_num":    int(tr.To),
			"used_percent": int(tr.UsedPercent),
			"detail":       fmt.Sprintf("disk %d%% used (%s)", int(tr.UsedPercent), tr.To.String()),
		}
		if err := m.publisher.Publish(ctx, TopicHub, EventHubGuard, payload); err != nil {
			m.log.Error("disk: publish hub.guard failed", "err", err)
		}
	}
	if m.onTransition != nil {
		m.onTransition(tr)
	}
}

func (m *Monitor) snapshotLocked() Status {
	return Status{
		Level:       m.level,
		UsedPercent: int(m.lastSample.UsedPercent()),
		UsedRatio:   m.lastSample.UsedRatio(),
		FreeBytes:   m.lastSample.FreeBytes,
		TotalBytes:  m.lastSample.TotalBytes,
		Sample:      m.lastSample,
		ChangedAt:   m.changedAt,
	}
}

// Status returns the latest evaluated disk status.
func (m *Monitor) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

// Level returns the current threshold level (0..5).
func (m *Monitor) Level() Level {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.level
}

// AllowBuildStart checks whether a new build job may start under Master Plan 12.6:
//   - >= 95% (LevelStop): blocks ALL jobs
//   - >= 85% (LevelHoldBuilds): blocks normal/background jobs; maintenance and P0 still run
func (m *Monitor) AllowBuildStart(isMaintenanceOrP0 bool) error {
	lvl := m.Level()
	if lvl >= LevelStop {
		return fmt.Errorf("disk: %w: disk usage at stop threshold (%s)", ErrDiskGuard, lvl)
	}
	if lvl >= LevelHoldBuilds && !isMaintenanceOrP0 {
		return fmt.Errorf("disk: %w: builds held while disk is at %s", ErrDiskGuard, lvl)
	}
	return nil
}

// AllowTurnStart checks whether a new agent turn may start under Master Plan 12.6:
//   - >= 95% (LevelStop): blocks ALL turns
//   - >= 90% (Level3): blocks turns that write to worktrees; reads and chat continue
func (m *Monitor) AllowTurnStart(writesWorktree bool) error {
	lvl := m.Level()
	if lvl >= LevelStop {
		return fmt.Errorf("disk: %w: disk usage at stop threshold (%s)", ErrDiskGuard, lvl)
	}
	if lvl >= Level3 && writesWorktree {
		return fmt.Errorf("disk: %w: worktree-writing turns paused while disk is at %s", ErrDiskGuard, lvl)
	}
	return nil
}
