package feishu

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// DefaultCardMinInterval is the C25 / Dev Plan §13 per-card in-place update throttle (<= 1 per 3 s).
const DefaultCardMinInterval = 3 * time.Second

// CardUpdaterFn performs the underlying Feishu PATCH call to replace a card in place.
type CardUpdaterFn func(ctx context.Context, messageID string, card Card) error

// Timer abstracts time.Timer so tests can drive the 3-second throttle deterministically.
type Timer interface {
	Stop() bool
}

// CardThrottlerOptions configures CardThrottler.
type CardThrottlerOptions struct {
	MinInterval time.Duration // default 3 s (C25 `feishu.card_min_interval_s`)
	Updater     CardUpdaterFn
	Metrics     Metrics
	Logger      *slog.Logger
	Now         func() time.Time
	AfterFunc   func(d time.Duration, fn func()) Timer
	OnError     func(messageID string, err error)
}

type pendingCardUpdate struct {
	card     Card
	terminal bool
}

type cardSlot struct {
	lastSent time.Time
	hasSent  bool
	inFlight bool
	timer    Timer
	pending  *pendingCardUpdate
}

// TrackedAlertCard records one delivered Feishu DM card copy of an alert so acknowledgement or
// resolution updates every copy (primary, backup, all admins) in place (Dev Plan §13, C25).
type TrackedAlertCard struct {
	MessageID string
	Locale    Locale
}

// CardThrottler serializes and throttles in-place Feishu card updates per messageID so no card is
// updated more than once every MinInterval (3 s). Intermediate updates are coalesced into the
// newest state, and terminal updates (ended, interrupted, failed, acknowledged, resolved) are
// always flushed at the next allowed slot and never dropped (Master Plan C25).
type CardThrottler struct {
	minInterval time.Duration
	updater     CardUpdaterFn
	metrics     Metrics
	logger      *slog.Logger
	now         func() time.Time
	afterFunc   func(d time.Duration, fn func()) Timer
	onError     func(messageID string, err error)

	mu         sync.Mutex
	closed     bool
	slots      map[string]*cardSlot
	alertCards map[string]map[string]TrackedAlertCard // alertID -> messageID -> record
	wg         sync.WaitGroup
	baseCtx    context.Context
	cancelBase context.CancelFunc
}

// NewCardThrottler constructs a per-card 3-second update throttler.
func NewCardThrottler(opts CardThrottlerOptions) *CardThrottler {
	minInt := opts.MinInterval
	if minInt <= 0 {
		minInt = DefaultCardMinInterval
	}
	met := opts.Metrics
	if met == nil {
		met = nopMetrics{}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	afterFn := opts.AfterFunc
	if afterFn == nil {
		afterFn = func(d time.Duration, fn func()) Timer {
			return time.AfterFunc(d, fn)
		}
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	return &CardThrottler{
		minInterval: minInt,
		updater:     opts.Updater,
		metrics:     met,
		logger:      logger,
		now:         nowFn,
		afterFunc:   afterFn,
		onError:     opts.OnError,
		slots:       make(map[string]*cardSlot),
		alertCards:  make(map[string]map[string]TrackedAlertCard),
		baseCtx:     baseCtx,
		cancelBase:  cancel,
	}
}

// MinInterval returns the configured minimum spacing between updates to the same card.
func (t *CardThrottler) MinInterval() time.Duration { return t.minInterval }

// Schedule requests an in-place update for messageID.
//   - When the slot is idle and at least MinInterval has elapsed since the previous update, the
//     update executes synchronously immediately.
//   - Otherwise, card replaces any waiting update in the slot (incrementing the coalesced metric)
//     and will be sent as soon as the 3 s window opens. Setting terminal=true guarantees the final
//     state is never dropped.
func (t *CardThrottler) Schedule(ctx context.Context, messageID string, card Card, terminal bool) error {
	if messageID == "" {
		return errInvalidArg("message_id is required for card update")
	}
	if t.updater == nil {
		return errInvalidArg("card updater function is not configured")
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrClosed
	}
	slot := t.slots[messageID]
	if slot == nil {
		slot = &cardSlot{}
		t.slots[messageID] = slot
	}
	now := t.now()
	elapsed := now.Sub(slot.lastSent)
	canSendNow := !slot.inFlight && (!slot.hasSent || elapsed >= t.minInterval)
	if canSendNow {
		if slot.timer != nil {
			slot.timer.Stop()
			slot.timer = nil
		}
		// Coalesce any stale pending entry if one existed.
		if slot.pending != nil {
			t.metrics.IncCardUpdateCoalesced()
			slot.pending = nil
		}
		slot.inFlight = true
		slot.lastSent = now
		slot.hasSent = true
		t.wg.Add(1)
		t.mu.Unlock()

		err := t.updater(ctx, messageID, card)
		t.finishSend(messageID, card, terminal, err)
		return err
	}

	// Slot is busy or within the 3-second cooldown window: coalesce into the single pending slot.
	if slot.pending != nil {
		t.metrics.IncCardUpdateCoalesced()
		terminal = terminal || slot.pending.terminal
	}
	slot.pending = &pendingCardUpdate{
		card:     card,
		terminal: terminal,
	}
	if !slot.inFlight && slot.timer == nil {
		delay := t.minInterval - elapsed
		if delay < 0 {
			delay = 0
		}
		t.armTimerLocked(messageID, slot, delay)
	}
	t.mu.Unlock()
	return nil
}

func (t *CardThrottler) armTimerLocked(messageID string, slot *cardSlot, delay time.Duration) {
	if t.closed {
		return
	}
	slot.timer = t.afterFunc(delay, func() {
		t.onTimer(messageID)
	})
}

func (t *CardThrottler) onTimer(messageID string) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	slot := t.slots[messageID]
	if slot == nil {
		t.mu.Unlock()
		return
	}
	slot.timer = nil
	if slot.inFlight || slot.pending == nil {
		t.mu.Unlock()
		return
	}
	now := t.now()
	elapsed := now.Sub(slot.lastSent)
	if slot.hasSent && elapsed < t.minInterval {
		t.armTimerLocked(messageID, slot, t.minInterval-elapsed)
		t.mu.Unlock()
		return
	}
	pend := slot.pending
	slot.pending = nil
	slot.inFlight = true
	slot.lastSent = now
	slot.hasSent = true
	t.wg.Add(1)
	t.mu.Unlock()

	err := t.updater(t.baseCtx, messageID, pend.card)
	if err != nil {
		t.logger.Warn("feishu throttled card update failed", "message_id", messageID, "terminal", pend.terminal, "error", err)
		if t.onError != nil {
			t.onError(messageID, err)
		}
	}
	t.finishSend(messageID, pend.card, pend.terminal, err)
}

func (t *CardThrottler) finishSend(messageID string, _ Card, _ bool, _ error) {
	t.mu.Lock()
	defer func() {
		t.mu.Unlock()
		t.wg.Done()
	}()
	slot := t.slots[messageID]
	if slot == nil {
		return
	}
	slot.inFlight = false
	if t.closed || slot.pending == nil {
		return
	}
	if slot.timer == nil {
		now := t.now()
		elapsed := now.Sub(slot.lastSent)
		delay := t.minInterval - elapsed
		if delay < 0 {
			delay = 0
		}
		t.armTimerLocked(messageID, slot, delay)
	}
}

// HasPending reports whether messageID has a coalesced update waiting for its next 3 s slot.
func (t *CardThrottler) HasPending(messageID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	slot := t.slots[messageID]
	return slot != nil && (slot.pending != nil || slot.inFlight)
}

// TrackAlertCard registers a Feishu DM card copy for alertID so later acknowledgement or
// resolution updates every copy of that alert in place (C25, Dev Plan §13).
func (t *CardThrottler) TrackAlertCard(alertID, messageID string, locale Locale) {
	if alertID == "" || messageID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.alertCards[alertID]
	if m == nil {
		m = make(map[string]TrackedAlertCard)
		t.alertCards[alertID] = m
	}
	m[messageID] = TrackedAlertCard{
		MessageID: messageID,
		Locale:    NormalizeLocale(string(locale)),
	}
}

// TrackedAlertCards returns all tracked card copies for alertID.
func (t *CardThrottler) TrackedAlertCards(alertID string) []TrackedAlertCard {
	t.mu.Lock()
	defer t.mu.Unlock()
	m := t.alertCards[alertID]
	if len(m) == 0 {
		return nil
	}
	out := make([]TrackedAlertCard, 0, len(m))
	for _, rec := range m {
		out = append(out, rec)
	}
	return out
}

// UntrackAlert removes tracked card entries for alertID once the alert is resolved.
func (t *CardThrottler) UntrackAlert(alertID string) {
	t.mu.Lock()
	delete(t.alertCards, alertID)
	t.mu.Unlock()
}

// UpdateAlertCards schedules an in-place update on every tracked card copy of alertID, rendering
// each copy in its recipient's locale and honoring the 3-second per-card throttle.
func (t *CardThrottler) UpdateAlertCards(ctx context.Context, links DeepLinkConfig, data AlertCardData, terminal bool) error {
	copies := t.TrackedAlertCards(data.AlertID)
	var firstErr error
	for _, cp := range copies {
		card := RenderAlertCard(cp.Locale, links, data)
		if err := t.Schedule(ctx, cp.MessageID, card, terminal); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Close stops all pending timers and waits for in-flight card updates to finish cleanly.
func (t *CardThrottler) Close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	for _, slot := range t.slots {
		if slot.timer != nil {
			slot.timer.Stop()
			slot.timer = nil
		}
	}
	t.mu.Unlock()
	t.cancelBase()
	t.wg.Wait()
}
