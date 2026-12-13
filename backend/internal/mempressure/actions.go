package mempressure

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
)

// DefaultAlertDedupeWindow is the 30-minute alert deduplication window required by Master Plan R32
// and Dev Plan §22 WP-104 / WP-182.
const DefaultAlertDedupeWindow = 30 * time.Minute

// MemoryWaitInfo carries the V6 member-facing waiting metadata for "Hub is short of memory"
// matching WP-196's catalogue (Master Plan 5.3, 21.12, R48; Dev Plan §19.19, WP-104 step 5).
type MemoryWaitInfo struct {
	Reason           string            // canonical wire reason: "memory_guard"
	Key              string            // canonical i18n key: "turn.wait.memory"
	Title            string            // "Hub is short of memory"
	TypicalClearSec  int64             // dynamic 90th-pct clear duration (default 120 s)
	ExpectedMinutes  int64             // ceil(TypicalClearSec / 60), min 1 (default 2)
	ExpectedDuration string            // "usually under 2 minutes" (or dynamic N minutes)
	NextStep         string            // "your turn starts automatically"
	Params           map[string]string // ICU parameters matching i18n/messages/*.yaml
	Message          string            // formatted English summary line
}

// NewMemoryWaitInfo constructs the V6 turn.wait.memory metadata from typicalClearSec (default 120 s).
func NewMemoryWaitInfo(typicalClearSec int64) MemoryWaitInfo {
	if typicalClearSec <= 0 {
		typicalClearSec = defaultTypicalClearSec
	}
	mins := (typicalClearSec + 59) / 60
	if mins < 1 {
		mins = 1
	}
	expected := fmt.Sprintf("usually under %d minutes", mins)
	if mins == 1 {
		expected = "usually under 1 minute"
	}
	const (
		title    = "Hub is short of memory"
		nextStep = "your turn starts automatically"
	)
	return MemoryWaitInfo{
		Reason:           ReasonMemoryGuard,
		Key:              TurnWaitMemoryKey,
		Title:            title,
		TypicalClearSec:  typicalClearSec,
		ExpectedMinutes:  mins,
		ExpectedDuration: expected,
		NextStep:         nextStep,
		Params: map[string]string{
			"minutes": strconv.FormatInt(mins, 10),
		},
		Message: fmt.Sprintf("%s · %s · %s", title, expected, nextStep),
	}
}

// ProtoDegradedReason builds the HubStatus degraded reason entry for memory pressure (R48, WP-196).
func ProtoDegradedReason(since time.Time, st Status) *v1.DegradedReason {
	info := NewMemoryWaitInfo(st.TypicalClearSec)
	return &v1.DegradedReason{
		Kind:              v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE,
		Since:             since.UTC().UnixMilli(),
		ExpectedDurationS: proto.Int64(info.TypicalClearSec),
		Params:            info.Params,
	}
}

func buildHubGuardPayload(tr Transition, st Status) map[string]any {
	payload := map[string]any{
		"guard":           "memory",
		"level":           tr.To.String(),
		"detail":          strings.Join(tr.Reasons, ","),
		"reasons":         tr.Reasons,
		"typical_clear_s": st.TypicalClearSec,
	}
	if tr.To >= LevelCritical {
		info := NewMemoryWaitInfo(st.TypicalClearSec)
		payload["wait_key"] = info.Key
		payload["expected_duration"] = info.ExpectedDuration
		payload["next_step"] = info.NextStep
	}
	return payload
}

// ActionOptions configures an ActionController connecting mempressure.Guard transitions to hub
// actions via nil-safe ports.
type ActionOptions struct {
	IdleExecutors IdleExecutorStopper
	BuildQueue    BuildQueueController
	Turns         TurnController
	Reporters     ReporterController
	Alerts        AlertSink
	Publisher     Publisher
	Audit         AuditSink
	OnStatusStrip StatusStripObserver
	OnTurnPaused  TurnWaitObserver
	DedupeWindow  time.Duration // default DefaultAlertDedupeWindow (30 m)
	Now           func() time.Time
	Logger        *slog.Logger
}

// ActionOutcome summarizes the concrete hub actions executed for one guard transition.
type ActionOutcome struct {
	From                 Level
	To                   Level
	IdleExecutorsStopped int
	ReportersBlocked     bool
	BuildsHeld           bool
	TurnsPaused          bool
	WaitInfo             *MemoryWaitInfo
	AlertRaised          bool
	AlertDeduplicated    bool
	AlertCleared         bool
}

// ActionState is a consistent point-in-time snapshot of the memory guard action controller.
type ActionState struct {
	Level                    Level
	ReportersBlocked         bool
	BuildsHeld               bool
	TurnsPaused              bool
	WaitInfo                 *MemoryWaitInfo
	SwapWearWarning          bool
	SwapWearStrip            SwapWearStripWarning
	CritAlertOpen            bool
	CritAlertRaisedCount     int
	CritAlertSuppressedCount int
	CritAlertLastSeenAt      time.Time
}

// ActionController connects mempressure.Guard transitions (Normal / Warn / Critical) and daily
// swap-wear thresholds to concrete hub actions:
//   - Warn: stop idle executors immediately, block new reporter starts, hold next build job, emit hub.guard.
//   - Critical: everything in Warn + pause new turns with V6 turn.wait.memory ("Hub is short of memory",
//     "usually under 2 minutes", "your turn starts automatically") + raise one deduplicated (30 min)
//     hub_memory_pressure critical alert.
//   - Normal (after hold window): unblock reporters/builds/turns and clear hub_memory_pressure.
//   - Swap-wear > Caps.SwapWearDailyBytes(): set P18 status-strip warning, raise hub_memory_pressure
//     warning alert (once per day), and expose weekly-report summary line.
type ActionController struct {
	guard         *Guard
	idleExecutors IdleExecutorStopper
	buildQueue    BuildQueueController
	turns         TurnController
	reporters     ReporterController
	alerts        AlertSink
	publisher     Publisher
	audit         AuditSink
	onStatusStrip StatusStripObserver
	onTurnPaused  TurnWaitObserver
	dedupeWindow  time.Duration
	now           func() time.Time
	log           *slog.Logger

	mu                       sync.Mutex
	level                    Level
	reportersBlocked         bool
	buildsHeld               bool
	turnsPaused              bool
	waitInfo                 *MemoryWaitInfo
	critAlertOpen            bool
	lastCritAlertAt          time.Time
	critAlertLastSeenAt      time.Time
	critAlertRaisedCount     int
	critAlertSuppressedCount int
	swapWearWarnedDay        string
	swapWearWarning          bool
	swapWearStrip            SwapWearStripWarning
}

// NewActionController creates an ActionController and binds it to guard when guard != nil.
func NewActionController(guard *Guard, opts ActionOptions) *ActionController {
	dedupe := opts.DedupeWindow
	if dedupe <= 0 {
		dedupe = DefaultAlertDedupeWindow
	}
	nowFn := opts.Now
	if nowFn == nil {
		if guard != nil && guard.now != nil {
			nowFn = guard.now
		} else {
			nowFn = time.Now
		}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	c := &ActionController{
		guard:         guard,
		idleExecutors: opts.IdleExecutors,
		buildQueue:    opts.BuildQueue,
		turns:         opts.Turns,
		reporters:     opts.Reporters,
		alerts:        opts.Alerts,
		publisher:     opts.Publisher,
		audit:         opts.Audit,
		onStatusStrip: opts.OnStatusStrip,
		onTurnPaused:  opts.OnTurnPaused,
		dedupeWindow:  dedupe,
		now:           nowFn,
		log:           logger,
	}
	if guard != nil {
		guard.AttachActions(c)
	}
	return c
}

func (c *ActionController) hasAlertSink() bool {
	return c.alerts != nil
}

// HandleTransition applies concrete hub actions for one memory guard transition.
// When invoked through a bound *Guard, Guard handles hub.guard publishing if Guard.Publisher is set;
// direct callers also emit hub.guard via ActionOptions.Publisher.
func (c *ActionController) HandleTransition(ctx context.Context, tr Transition, status Status) ActionOutcome {
	return c.onGuardTransition(ctx, tr, status, false)
}

func (c *ActionController) onGuardTransition(ctx context.Context, tr Transition, status Status, guardPublished bool) ActionOutcome {
	at := tr.At
	if at.IsZero() {
		at = c.now()
	}
	if status.TypicalClearSec <= 0 && c.guard != nil {
		status.TypicalClearSec = c.guard.Status().TypicalClearSec
	}

	outcome := ActionOutcome{
		From: tr.From,
		To:   tr.To,
	}

	switch tr.To {
	case LevelWarn:
		// Warn: immediately stop idle executors, block new reporter starts, hold next build job.
		// Running turns and any running build job continue untouched (Master Plan 5.3, 21.6).
		if c.idleExecutors != nil {
			outcome.IdleExecutorsStopped = c.idleExecutors.StopIdleExecutors(ctx)
		}
		if c.reporters != nil {
			if err := c.reporters.SetMemoryGuardBlocked(ctx, true); err != nil {
				c.log.Error("mempressure: block reporters on warn failed", "err", err)
			}
		}
		if c.buildQueue != nil {
			if err := c.buildQueue.SetMemoryGuard(ctx, true); err != nil {
				c.log.Error("mempressure: hold build queue on warn failed", "err", err)
			}
		}
		if c.turns != nil {
			c.turns.SetMemoryGuard(LevelWarn, status.TypicalClearSec)
		}

		c.mu.Lock()
		c.level = LevelWarn
		c.reportersBlocked = true
		c.buildsHeld = true
		c.turnsPaused = false
		c.waitInfo = nil
		c.mu.Unlock()

		outcome.ReportersBlocked = true
		outcome.BuildsHeld = true

	case LevelCritical:
		// Critical: all Warn actions + pause new turns with V6 turn.wait.memory + raise one
		// hub_memory_pressure critical alert deduplicated for 30 minutes (R32, WP-104).
		if c.idleExecutors != nil {
			outcome.IdleExecutorsStopped = c.idleExecutors.StopIdleExecutors(ctx)
		}
		if c.reporters != nil {
			if err := c.reporters.SetMemoryGuardBlocked(ctx, true); err != nil {
				c.log.Error("mempressure: block reporters on critical failed", "err", err)
			}
		}
		if c.buildQueue != nil {
			if err := c.buildQueue.SetMemoryGuard(ctx, true); err != nil {
				c.log.Error("mempressure: hold build queue on critical failed", "err", err)
			}
		}

		waitInfo := NewMemoryWaitInfo(status.TypicalClearSec)
		if c.turns != nil {
			c.turns.SetMemoryGuard(LevelCritical, waitInfo.TypicalClearSec)
		}

		var raiseAlert bool
		var deduped bool
		c.mu.Lock()
		c.level = LevelCritical
		c.reportersBlocked = true
		c.buildsHeld = true
		c.turnsPaused = true
		wiCopy := waitInfo
		c.waitInfo = &wiCopy
		if !c.lastCritAlertAt.IsZero() && at.Sub(c.lastCritAlertAt) < c.dedupeWindow {
			deduped = true
			c.critAlertSuppressedCount++
			c.critAlertLastSeenAt = at
		} else {
			raiseAlert = true
			c.lastCritAlertAt = at
			c.critAlertLastSeenAt = at
			c.critAlertOpen = true
			c.critAlertRaisedCount++
		}
		c.mu.Unlock()

		outcome.ReportersBlocked = true
		outcome.BuildsHeld = true
		outcome.TurnsPaused = true
		outcome.WaitInfo = &waitInfo
		outcome.AlertDeduplicated = deduped

		if c.onTurnPaused != nil {
			c.onTurnPaused.OnTurnsPaused(ctx, waitInfo)
		}
		if raiseAlert && c.alerts != nil {
			if err := c.alerts.Raise(ctx, Alert{
				Kind:      AlertKindMemoryPressure,
				Severity:  "critical",
				DedupeKey: DedupeKeyMemoryPressure,
				Detail: map[string]any{
					"level":             LevelCritical.String(),
					"reasons":           tr.Reasons,
					"swap_used_bytes":   tr.Sample.SwapUsedBytes,
					"compressed_bytes":  tr.Sample.CompressedBytes,
					"wait_key":          waitInfo.Key,
					"expected_duration": waitInfo.ExpectedDuration,
					"expected_minutes":  waitInfo.ExpectedMinutes,
					"next_step":         waitInfo.NextStep,
				},
			}); err != nil {
				c.log.Error("mempressure: raise critical hub_memory_pressure alert failed", "err", err)
			} else {
				outcome.AlertRaised = true
			}
		} else if raiseAlert {
			outcome.AlertRaised = true
		}

	case LevelNormal:
		// Normal (after Guard's 30 s hold window): unblock reporters/builds/turns and clear alert.
		if c.reporters != nil {
			if err := c.reporters.SetMemoryGuardBlocked(ctx, false); err != nil {
				c.log.Error("mempressure: unblock reporters on normal failed", "err", err)
			}
		}
		if c.buildQueue != nil {
			if err := c.buildQueue.SetMemoryGuard(ctx, false); err != nil {
				c.log.Error("mempressure: release build queue on normal failed", "err", err)
			}
		}
		if c.turns != nil {
			c.turns.SetMemoryGuard(LevelNormal, 0)
		}

		var clearAlert bool
		c.mu.Lock()
		c.level = LevelNormal
		c.reportersBlocked = false
		c.buildsHeld = false
		c.turnsPaused = false
		c.waitInfo = nil
		if c.critAlertOpen {
			c.critAlertOpen = false
			clearAlert = true
		}
		c.mu.Unlock()

		if clearAlert && c.alerts != nil {
			if err := c.alerts.Clear(ctx, DedupeKeyMemoryPressure); err != nil {
				c.log.Error("mempressure: clear hub_memory_pressure alert failed", "err", err)
			} else {
				outcome.AlertCleared = true
			}
		} else if clearAlert {
			outcome.AlertCleared = true
		}
	}

	if !guardPublished && c.publisher != nil {
		payload := buildHubGuardPayload(tr, status)
		if err := c.publisher.Publish(ctx, TopicHub, EventHubGuard, payload); err != nil {
			c.log.Error("mempressure: publish hub.guard failed", "err", err)
		}
	}
	if c.onStatusStrip != nil {
		c.onStatusStrip.OnMemoryGuardStatus(ctx, status)
	}
	return outcome
}

// OnSwapWearWarning handles a daily swap-wear threshold breach (> limits.Caps.SwapWearDailyBytes()):
// sets the P18 status-strip warning flag and raises a deduplicated hub_memory_pressure alert of
// severity warning (once per hub-local calendar day).
func (c *ActionController) OnSwapWearWarning(ctx context.Context, w SwapWearWarning) {
	todayGiB := float64(w.TodayBytes) / bytesPerGiB
	threshGiB := float64(w.ThresholdBytes) / bytesPerGiB
	gbText := formatGiB(w.TodayBytes)
	strip := SwapWearStripWarning{
		Active:         true,
		Day:            w.Day,
		TodayBytes:     w.TodayBytes,
		ThresholdBytes: w.ThresholdBytes,
		TodayGiB:       todayGiB,
		ThresholdGiB:   threshGiB,
		Key:            SwapWearKey,
		BannerKey:      SwapWearBannerKey,
		SummaryLine:    fmt.Sprintf("Swap writes today: %s GB", gbText),
		BannerLine:     fmt.Sprintf("Swap writes today: %s GB · heavy swapping wears the SSD; see Hub profile help", gbText),
	}

	c.mu.Lock()
	alreadyWarned := c.swapWearWarnedDay == w.Day
	c.swapWearWarnedDay = w.Day
	c.swapWearWarning = true
	c.swapWearStrip = strip
	c.mu.Unlock()

	if !alreadyWarned && c.alerts != nil {
		if err := c.alerts.Raise(ctx, Alert{
			Kind:      AlertKindMemoryPressure,
			Severity:  "warning",
			DedupeKey: DedupeKeySwapWearPrefix + w.Day,
			Detail:    swapWearAlertDetail(w),
		}); err != nil {
			c.log.Error("mempressure: raise swap-wear warning alert failed", "err", err)
		}
	}
	if c.onStatusStrip != nil && c.guard != nil {
		st := c.guard.Status()
		st.SwapWearWarning = true
		if w.TodayBytes > st.SwapWritesToday {
			st.SwapWritesToday = w.TodayBytes
		}
		c.onStatusStrip.OnMemoryGuardStatus(ctx, st)
	}
}

// AllowReporterStart returns ErrMemoryGuard while reporters are blocked by Warn or Critical.
func (c *ActionController) AllowReporterStart() error {
	c.mu.Lock()
	blocked := c.reportersBlocked
	lvl := c.level
	c.mu.Unlock()
	if blocked {
		return fmt.Errorf("mempressure: %w: reporter starts blocked at %s", ErrMemoryGuard, lvl)
	}
	if c.guard != nil {
		return c.guard.AllowReporterStart()
	}
	return nil
}

// AllowBuildStart returns ErrMemoryGuard while builds are held by Warn or Critical.
func (c *ActionController) AllowBuildStart() error {
	c.mu.Lock()
	held := c.buildsHeld
	lvl := c.level
	c.mu.Unlock()
	if held {
		return fmt.Errorf("mempressure: %w: builds held at %s", ErrMemoryGuard, lvl)
	}
	if c.guard != nil {
		return c.guard.AllowBuildStart()
	}
	return nil
}

// AllowTurnStart checks whether new turns may start. When paused at Critical, it returns the V6
// MemoryWaitInfo ("Hub is short of memory", expected duration, next step) alongside ErrMemoryGuard.
func (c *ActionController) AllowTurnStart() (*MemoryWaitInfo, error) {
	c.mu.Lock()
	paused := c.turnsPaused
	var wi *MemoryWaitInfo
	if c.waitInfo != nil {
		cp := *c.waitInfo
		wi = &cp
	}
	lvl := c.level
	c.mu.Unlock()
	if paused {
		if wi == nil {
			var clearSec int64
			if c.guard != nil {
				clearSec = c.guard.Status().TypicalClearSec
			}
			info := NewMemoryWaitInfo(clearSec)
			wi = &info
		}
		return wi, fmt.Errorf("mempressure: %w: %s", ErrMemoryGuard, wi.Message)
	}
	if c.guard != nil {
		if err := c.guard.AllowTurnStart(); err != nil {
			info := c.guard.TurnWaitInfo()
			return &info, fmt.Errorf("mempressure: %w: %s (level %s)", ErrMemoryGuard, info.Message, lvl)
		}
	}
	return nil, nil
}

// State returns a consistent snapshot of the controller's current action state and P18 status strip.
func (c *ActionController) State() ActionState {
	c.mu.Lock()
	st := ActionState{
		Level:                    c.level,
		ReportersBlocked:         c.reportersBlocked,
		BuildsHeld:               c.buildsHeld,
		TurnsPaused:              c.turnsPaused,
		SwapWearWarning:          c.swapWearWarning,
		SwapWearStrip:            c.swapWearStrip,
		CritAlertOpen:            c.critAlertOpen,
		CritAlertRaisedCount:     c.critAlertRaisedCount,
		CritAlertSuppressedCount: c.critAlertSuppressedCount,
		CritAlertLastSeenAt:      c.critAlertLastSeenAt,
	}
	if c.waitInfo != nil {
		cp := *c.waitInfo
		st.WaitInfo = &cp
	}
	c.mu.Unlock()

	if c.guard != nil {
		strip := c.guard.SwapWearStripWarning()
		st.SwapWearStrip = strip
		st.SwapWearWarning = strip.Active
	}
	return st
}

// WeeklySwapWearReport returns the 7-day swap-wear series and summary line from the bound Guard.
func (c *ActionController) WeeklySwapWearReport(ctx context.Context, days int) (WeeklySwapWearSummary, error) {
	if c.guard == nil {
		return BuildWeeklySwapWearSummary(nil, 0), nil
	}
	return c.guard.WeeklySwapWearReport(ctx, days)
}
