package mempressure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Canonical wire error reason (contracts/errors.md: resource_exhausted/memory_guard).
const ReasonMemoryGuard = "memory_guard"

// ErrMemoryGuard is returned when the memory guard blocks starting a build, reporter or turn.
var ErrMemoryGuard = errors.New(ReasonMemoryGuard)

// Hub event topic and name (R16, stream.proto HubGuard).
const (
	TopicHub      = "hub"
	EventHubGuard = "hub.guard"
)

// Default timings (Master Plan 5.3, 21.6; Dev Plan §19.5, WP-023 step 3).
const (
	DefaultPollInterval    = 2 * time.Second
	DefaultNormalHold      = 30 * time.Second
	DefaultWarnAlertAfter  = 30 * time.Minute
	DefaultCritAlertAfter  = 60 * time.Second
	DefaultAlertClearAfter = 10 * time.Minute
	DefaultPersistInterval = 10 * time.Minute
	defaultTypicalClearSec = 120
	maxCriticalEpisodes    = 20
)

// PressureLevel is the raw OS VM memory pressure signal (kern.memorystatus_vm_pressure_level).
type PressureLevel int

const (
	PressureNormal   PressureLevel = 1
	PressureWarn     PressureLevel = 2
	PressureCritical PressureLevel = 4
)

func (p PressureLevel) String() string {
	switch p {
	case PressureCritical:
		return "critical"
	case PressureWarn:
		return "warn"
	default:
		return "normal"
	}
}

// Level is the evaluated memory guard level.
type Level int

const (
	LevelNormal Level = iota
	LevelWarn
	LevelCritical
)

func (l Level) String() string {
	switch l {
	case LevelWarn:
		return "warn"
	case LevelCritical:
		return "critical"
	default:
		return "normal"
	}
}

// Guard reasons reported in HubStatus.memory_guard.reasons (Dev Plan §19.5).
const (
	ReasonPressure   = "pressure"
	ReasonSwap       = "swap"
	ReasonCompressed = "compressed"
)

// Transition is emitted whenever the evaluated guard level changes.
type Transition struct {
	From    Level
	To      Level
	Reasons []string
	Sample  Sample
	At      time.Time
}

// Status is a consistent snapshot of the guard's state for HubStatus and callers.
type Status struct {
	Level           Level
	Reasons         []string
	Sample          Sample
	ChangedAt       time.Time
	SwapWritesToday uint64
	SwapWearWarning bool
	TypicalClearSec int64
}

// Options configures a Guard. Every threshold is read strictly from Caps (R20, ADR 0030).
type Options struct {
	Caps            limits.Caps
	Sampler         Sampler // default SystemSampler()
	Store           *store.Store
	Location        *time.Location // hub local time for daily swap wear; default time.Local
	PollInterval    time.Duration  // default 2 s
	NormalHold      time.Duration  // default 30 s
	WarnAlertAfter  time.Duration  // default 30 m
	CritAlertAfter  time.Duration  // default 60 s
	AlertClearAfter time.Duration  // default 10 m
	PersistInterval time.Duration  // default 10 m
	OnTransition    func(Transition)
	OnSwapWear      func(SwapWearWarning)
	Alerts          AlertSink
	Audit           AuditSink
	Publisher       Publisher
	Metrics         Metrics
	Now             func() time.Time
	Logger          *slog.Logger
}

// Guard polls host memory pressure, evaluates warn/critical transitions against limits.Caps,
// and tracks daily swap-out wear.
type Guard struct {
	caps            limits.Caps
	sampler         Sampler
	pollInterval    time.Duration
	normalHold      time.Duration
	warnAlertAfter  time.Duration
	critAlertAfter  time.Duration
	alertClearAfter time.Duration
	onTransition    func(Transition)
	alerts          AlertSink
	publisher       Publisher
	metrics         Metrics
	now             func() time.Time
	log             *slog.Logger
	swapWear        *SwapWearTracker

	mu                  sync.Mutex
	level               Level
	reasons             []string
	lastSample          Sample
	changedAt           time.Time
	normalSince         time.Time
	warnSince           time.Time
	critSince           time.Time
	alertSeverityRaised string // "" | "warning" | "critical"
	criticalEpisodes    []time.Duration
	actions             *ActionController
	suppressOwnAlerts   bool
}

// New creates a Guard driven exclusively by opts.Caps.
func New(opts Options) (*Guard, error) {
	if opts.Caps.Name() == "" {
		return nil, errors.New("mempressure: valid limits.Caps is required")
	}
	sampler := opts.Sampler
	if sampler == nil {
		sampler = SystemSampler()
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	normalHold := opts.NormalHold
	if normalHold <= 0 {
		normalHold = DefaultNormalHold
	}
	warnAlert := opts.WarnAlertAfter
	if warnAlert <= 0 {
		warnAlert = DefaultWarnAlertAfter
	}
	critAlert := opts.CritAlertAfter
	if critAlert <= 0 {
		critAlert = DefaultCritAlertAfter
	}
	clearAlert := opts.AlertClearAfter
	if clearAlert <= 0 {
		clearAlert = DefaultAlertClearAfter
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	sw := NewSwapWearTracker(SwapWearOptions{
		DailyThresholdBytes: opts.Caps.SwapWearDailyBytes(),
		Store:               opts.Store,
		Location:            opts.Location,
		PersistInterval:     opts.PersistInterval,
		OnWarning:           opts.OnSwapWear,
		Alerts:              opts.Alerts,
		Audit:               opts.Audit,
		Logger:              logger,
	})

	return &Guard{
		caps:            opts.Caps,
		sampler:         sampler,
		pollInterval:    poll,
		normalHold:      normalHold,
		warnAlertAfter:  warnAlert,
		critAlertAfter:  critAlert,
		alertClearAfter: clearAlert,
		onTransition:    opts.OnTransition,
		alerts:          opts.Alerts,
		publisher:       opts.Publisher,
		metrics:         opts.Metrics,
		now:             nowFn,
		log:             logger,
		swapWear:        sw,
	}, nil
}

// AttachActions binds an ActionController to receive every guard transition and swap-wear warning.
// When the controller owns an AlertSink, Guard suppresses its own duplicate alert calls so each
// condition raises exactly one alert through the controller's deduplicated pipeline.
func (g *Guard) AttachActions(ctrl *ActionController) {
	g.mu.Lock()
	g.actions = ctrl
	suppress := ctrl != nil && ctrl.hasAlertSink()
	g.suppressOwnAlerts = suppress
	g.mu.Unlock()

	if ctrl == nil {
		g.swapWear.setWarningHandler(false, nil)
		return
	}
	g.swapWear.setWarningHandler(suppress, ctrl.OnSwapWearWarning)
}

// Caps returns the immutable limits.Caps used by this guard.
func (g *Guard) Caps() limits.Caps { return g.caps }

// LoadState hydrates today's persisted swap-wear counters from metrics_daily if Store is set.
func (g *Guard) LoadState(ctx context.Context, now time.Time) error {
	return g.swapWear.Load(ctx, now)
}

// Run polls Sampler every PollInterval until ctx is cancelled, then flushes swap-wear metrics.
func (g *Guard) Run(ctx context.Context) {
	if err := g.LoadState(ctx, g.now()); err != nil {
		g.log.Warn("mempressure: load swap-wear state failed", "err", err)
	}
	if _, err := g.Step(ctx); err != nil && ctx.Err() == nil {
		g.log.Warn("mempressure: initial sample failed", "err", err)
	}
	t := time.NewTicker(g.pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			if err := g.swapWear.Flush(flushCtx); err != nil {
				g.log.Warn("mempressure: flush swap-wear on shutdown failed", "err", err)
			}
			cancel()
			return
		case <-t.C:
			if _, err := g.Step(ctx); err != nil && ctx.Err() == nil {
				g.log.Warn("mempressure: sample failed", "err", err)
			}
		}
	}
}

// Step takes one sample from Sampler and evaluates guard state, alerts and swap wear.
func (g *Guard) Step(ctx context.Context) (Status, error) {
	sample, err := g.sampler.Sample(ctx)
	if err != nil {
		return g.Status(), fmt.Errorf("mempressure: sample: %w", err)
	}
	if sample.At.IsZero() {
		sample.At = g.now()
	}
	return g.Evaluate(ctx, sample), nil
}

// Evaluate applies one Sample to the guard state machine, emitting transitions, alerts and swap-wear warnings.
func (g *Guard) Evaluate(ctx context.Context, sample Sample) Status {
	if sample.At.IsZero() {
		sample.At = g.now()
	}
	raw, reasons := g.classify(sample)

	g.mu.Lock()
	prev := g.level
	next := g.nextLevelLocked(prev, raw, sample.At)

	if prev == LevelCritical && next != LevelCritical && !g.critSince.IsZero() {
		if dur := sample.At.Sub(g.critSince); dur >= 0 {
			g.recordCriticalEpisodeLocked(dur)
		}
	}

	var transition *Transition
	if next != prev {
		g.level = next
		g.changedAt = sample.At
		transition = &Transition{
			From:    prev,
			To:      next,
			Reasons: append([]string(nil), reasons...),
			Sample:  sample,
			At:      sample.At,
		}
	}
	g.reasons = reasons
	g.lastSample = sample

	// Track alert dwell timers.
	var (
		raiseSeverity string
		clearAlert    bool
	)
	switch g.level {
	case LevelCritical:
		if g.critSince.IsZero() {
			g.critSince = sample.At
		}
		if g.warnSince.IsZero() {
			g.warnSince = sample.At
		}
		if g.alertSeverityRaised != "critical" && sample.At.Sub(g.critSince) >= g.critAlertAfter {
			g.alertSeverityRaised = "critical"
			raiseSeverity = "critical"
		}
	case LevelWarn:
		g.critSince = time.Time{}
		if g.warnSince.IsZero() {
			g.warnSince = sample.At
		}
		if g.alertSeverityRaised == "" && sample.At.Sub(g.warnSince) >= g.warnAlertAfter {
			g.alertSeverityRaised = "warning"
			raiseSeverity = "warning"
		}
	case LevelNormal:
		g.critSince = time.Time{}
		g.warnSince = time.Time{}
		if g.alertSeverityRaised != "" && !g.changedAt.IsZero() && sample.At.Sub(g.changedAt) >= g.alertClearAfter {
			g.alertSeverityRaised = ""
			clearAlert = true
		}
	}

	status := g.snapshotLocked()
	actions := g.actions
	suppressAlerts := g.suppressOwnAlerts
	g.mu.Unlock()

	// Update daily swap-wear counter outside g.mu.
	swStatus := g.swapWear.Observe(ctx, sample)
	status.SwapWritesToday = swStatus.TodayBytes
	status.SwapWearWarning = swStatus.Warning

	if g.metrics != nil {
		g.metrics.ObserveSample(sample, status.Level)
	}
	if transition != nil {
		g.handleTransition(ctx, *transition, status, actions)
	}
	if !suppressAlerts && raiseSeverity != "" && g.alerts != nil {
		if err := g.alerts.Raise(ctx, Alert{
			Kind:      AlertKindMemoryPressure,
			Severity:  raiseSeverity,
			DedupeKey: DedupeKeyMemoryPressure,
			Detail: map[string]any{
				"level":            status.Level.String(),
				"reasons":          status.Reasons,
				"swap_used_bytes":  sample.SwapUsedBytes,
				"compressed_bytes": sample.CompressedBytes,
			},
		}); err != nil {
			g.log.Error("mempressure: raise hub_memory_pressure failed", "err", err)
		}
	}
	if !suppressAlerts && clearAlert && g.alerts != nil {
		if err := g.alerts.Clear(ctx, DedupeKeyMemoryPressure); err != nil {
			g.log.Error("mempressure: clear hub_memory_pressure failed", "err", err)
		}
	}

	return status
}

func (g *Guard) classify(s Sample) (Level, []string) {
	warnSwap := g.caps.GuardWarnSwapBytes()
	warnComp := g.caps.GuardWarnCompressedBytes()
	critSwap := g.caps.GuardCritSwapBytes()

	critPressure := s.Pressure >= PressureCritical
	critSwapHit := critSwap > 0 && s.SwapUsedBytes > critSwap
	warnPressure := s.Pressure >= PressureWarn
	warnSwapHit := warnSwap > 0 && s.SwapUsedBytes > warnSwap
	warnCompHit := warnComp > 0 && s.CompressedBytes > warnComp

	var reasons []string
	if warnPressure {
		reasons = append(reasons, ReasonPressure)
	}
	if warnSwapHit || critSwapHit {
		reasons = append(reasons, ReasonSwap)
	}
	if warnCompHit {
		reasons = append(reasons, ReasonCompressed)
	}

	if critPressure || critSwapHit {
		return LevelCritical, reasons
	}
	if warnPressure || warnSwapHit || warnCompHit {
		return LevelWarn, reasons
	}
	return LevelNormal, nil
}

// nextLevelLocked enforces the monotonic guard state machine with a 30 s normal hold before
// leaving warn/critical back to normal (Master Plan 5.3, 21.6; Dev Plan §19.5).
func (g *Guard) nextLevelLocked(prev, raw Level, at time.Time) Level {
	switch raw {
	case LevelCritical:
		g.normalSince = time.Time{}
		return LevelCritical
	case LevelWarn:
		g.normalSince = time.Time{}
		return LevelWarn
	default: // LevelNormal
		if prev == LevelNormal {
			g.normalSince = time.Time{}
			return LevelNormal
		}
		if g.normalSince.IsZero() {
			g.normalSince = at
		}
		if at.Sub(g.normalSince) >= g.normalHold {
			g.normalSince = time.Time{}
			return LevelNormal
		}
		// While waiting for the 30 s all-clear cooldown, remain at Warn so builds/reporters stay
		// held without keeping new turns paused after critical has already cleared.
		return LevelWarn
	}
}

func (g *Guard) recordCriticalEpisodeLocked(d time.Duration) {
	g.criticalEpisodes = append(g.criticalEpisodes, d)
	if len(g.criticalEpisodes) > maxCriticalEpisodes {
		g.criticalEpisodes = g.criticalEpisodes[len(g.criticalEpisodes)-maxCriticalEpisodes:]
	}
}

func (g *Guard) typicalClearSecondsLocked() int64 {
	if len(g.criticalEpisodes) < 3 {
		return defaultTypicalClearSec
	}
	sorted := slices.Clone(g.criticalEpisodes)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	// 90th percentile rounded up to whole minutes (Dev Plan §19.5).
	idx := int(math.Ceil(0.9*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	secs := sorted[idx].Seconds()
	mins := math.Ceil(secs / 60.0)
	if mins < 1 {
		mins = 1
	}
	return int64(mins) * 60
}

func (g *Guard) snapshotLocked() Status {
	return Status{
		Level:           g.level,
		Reasons:         append([]string(nil), g.reasons...),
		Sample:          g.lastSample,
		ChangedAt:       g.changedAt,
		TypicalClearSec: g.typicalClearSecondsLocked(),
	}
}

func (g *Guard) handleTransition(ctx context.Context, tr Transition, status Status, actions *ActionController) {
	if g.metrics != nil {
		g.metrics.IncTransition(tr.To)
	}
	g.log.Info("memory guard transition",
		"from", tr.From.String(),
		"to", tr.To.String(),
		"reasons", strings.Join(tr.Reasons, ","),
		"swap_used_bytes", tr.Sample.SwapUsedBytes,
		"compressed_bytes", tr.Sample.CompressedBytes,
	)
	if g.onTransition != nil {
		g.onTransition(tr)
	}
	if g.publisher != nil {
		payload := buildHubGuardPayload(tr, status)
		if err := g.publisher.Publish(ctx, TopicHub, EventHubGuard, payload); err != nil {
			g.log.Error("mempressure: publish hub.guard failed", "err", err)
		}
	}
	if actions != nil {
		actions.onGuardTransition(ctx, tr, status, g.publisher != nil)
	}
}

// Status returns the current memory guard status.
func (g *Guard) Status() Status {
	g.mu.Lock()
	st := g.snapshotLocked()
	g.mu.Unlock()
	sw := g.swapWear.Status()
	st.SwapWritesToday = sw.TodayBytes
	st.SwapWearWarning = sw.Warning
	return st
}

// Level returns the current guard level.
func (g *Guard) Level() Level {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.level
}

// AllowBuildStart returns ErrMemoryGuard (memory_guard) when the guard is at Warn or Critical.
func (g *Guard) AllowBuildStart() error {
	if lvl := g.Level(); lvl >= LevelWarn {
		return fmt.Errorf("mempressure: %w: memory guard is %s", ErrMemoryGuard, lvl)
	}
	return nil
}

// AllowReporterStart returns ErrMemoryGuard when the guard is at Warn or Critical.
func (g *Guard) AllowReporterStart() error {
	if lvl := g.Level(); lvl >= LevelWarn {
		return fmt.Errorf("mempressure: %w: memory guard is %s", ErrMemoryGuard, lvl)
	}
	return nil
}

// AllowTurnStart returns ErrMemoryGuard when the guard is at Critical (Master Plan 5.3, 21.6).
func (g *Guard) AllowTurnStart() error {
	if lvl := g.Level(); lvl >= LevelCritical {
		return fmt.Errorf("mempressure: %w: memory guard is %s", ErrMemoryGuard, lvl)
	}
	return nil
}

// FlushSwapWear persists today's swap-wear counter to metrics_daily immediately.
func (g *Guard) FlushSwapWear(ctx context.Context) error {
	return g.swapWear.Flush(ctx)
}

// SwapWearHistory returns up to the last days rows of daily swap-wear stats from metrics_daily.
func (g *Guard) SwapWearHistory(ctx context.Context, days int) ([]DailyStats, error) {
	return g.swapWear.History(ctx, days)
}

// SwapWearStripWarning returns the P18 status-strip warning snapshot for today's swap writes.
func (g *Guard) SwapWearStripWarning() SwapWearStripWarning {
	return g.swapWear.StatusStripWarning()
}

// WeeklySwapWearReport returns the 7-day swap-wear series and formatted weekly-report summary line.
func (g *Guard) WeeklySwapWearReport(ctx context.Context, days int) (WeeklySwapWearSummary, error) {
	return g.swapWear.WeeklyReport(ctx, days)
}

// TurnWaitInfo returns the V6 "Hub is short of memory" wait payload built from current guard state.
func (g *Guard) TurnWaitInfo() MemoryWaitInfo {
	return NewMemoryWaitInfo(g.Status().TypicalClearSec)
}
