package reports

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
)

// runGate enforces:
//  1. Profile reporter concurrency cap from limits.Caps (1 lean / 2 standard / 3 plus; lowerable only).
//  2. Memory guard blocking on LevelWarn and LevelCritical (Master Plan 21.6, C26).
//  3. Exclusive heavy-job window pause (Master Plan 21.5, C26).
//  4. Member-turn precedence yield (Master Plan 21.5, C26).
//  5. P13 kill switch enforcement.
//  6. C26 2-hour max delay -> `missed` semantics when opts.WaitForGate is true.
type runGate struct {
	mu       sync.Mutex
	maxSlots int
	active   int
	peak     int
	notify   chan struct{}
	closed   bool
}

func newRunGate(maxSlots int) *runGate {
	if maxSlots <= 0 {
		maxSlots = 1
	}
	return &runGate{
		maxSlots: maxSlots,
		notify:   make(chan struct{}),
	}
}

func (g *runGate) close() {
	g.mu.Lock()
	if !g.closed {
		g.closed = true
		close(g.notify)
	}
	g.mu.Unlock()
}

func (g *runGate) broadcast() {
	g.mu.Lock()
	if !g.closed {
		close(g.notify)
		g.notify = make(chan struct{})
	}
	g.mu.Unlock()
}

func (g *runGate) activeCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

func (g *runGate) peakCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peak
}

func (g *runGate) release() {
	g.mu.Lock()
	if g.active > 0 {
		g.active--
	}
	if !g.closed {
		close(g.notify)
		g.notify = make(chan struct{})
	}
	g.mu.Unlock()
}

// checkStartConditions verifies kill switch, memory guard, exclusive window, and member-turn yield.
// Returns (blockErr, retryable) where retryable=true means waiting may clear the block (memory guard,
// exclusive window, member turn waiting), while retryable=false means fail immediately (kill switch).
func (s *Service) checkStartConditions(ctx context.Context, projectID string) (error, bool) {
	// P13 kill switch stops unattended runs immediately (not retryable via wait).
	if s.deps.KillSwitch != nil && s.deps.KillSwitch(ctx, projectID) {
		scope := "all"
		if projectID != "" {
			scope = "project:" + projectID
		}
		return errKillSwitch(scope), false
	}

	// Memory guard: Warn or Critical blocks all new reporter starts (Master Plan 21.6, C26).
	if s.deps.MemoryGuard != nil {
		st := s.deps.MemoryGuard.Status()
		if st.Level >= mempressure.LevelWarn {
			return errMemoryGuard(st.Level.String()), true
		}
	}

	// Exclusive heavy-job window pauses reporter starts (Master Plan 21.5, C26).
	if s.deps.ExclusiveWindow != nil && s.deps.ExclusiveWindow.IsExclusiveWindowActive(ctx) {
		return errExclusiveWindow(), true
	}

	// Member turns always take precedence over reporter runs (Master Plan 21.5, C26).
	if s.deps.MemberTurns != nil && s.deps.MemberTurns.HasWaitingMemberTurns() {
		return ErrMemberTurnWaiting, true
	}

	return nil, false
}

// acquireGateSlot enforces all gate conditions and acquires one concurrency slot from limits.Caps.
// Returns a release function that MUST be called when the reporter run completes.
func (s *Service) acquireGateSlot(ctx context.Context, projectID string, opts RunOptions) (func(), error) {
	waitStart := s.clock.Now()

	var deadline time.Time
	if opts.WaitForGate {
		base := waitStart
		if opts.DueAt > 0 {
			base = time.UnixMilli(opts.DueAt).UTC()
		}
		deadline = base.Add(s.cfg.MaxDelay)
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		if blockErr, retryable := s.checkStartConditions(ctx, projectID); blockErr != nil {
			if !retryable || !opts.WaitForGate {
				return nil, blockErr
			}
			if !s.clock.Now().Before(deadline) {
				return nil, ErrMissed
			}
			if err := s.waitForGateEvent(ctx, deadline); err != nil {
				return nil, err
			}
			continue
		}

		// Try to claim one concurrency slot (<= Caps.ReporterRuns()).
		s.gate.mu.Lock()
		if s.gate.closed {
			s.gate.mu.Unlock()
			return nil, ErrClosed
		}
		if s.gate.active < s.gate.maxSlots {
			s.gate.active++
			if s.gate.active > s.gate.peak {
				s.gate.peak = s.gate.active
			}
			s.gate.mu.Unlock()
			if waited := s.clock.Now().Sub(waitStart); waited > 0 {
				s.metrics.ObserveWait(waited)
			}
			var once sync.Once
			return func() {
				once.Do(func() {
					s.gate.release()
				})
			}, nil
		}
		ch := s.gate.notify
		s.gate.mu.Unlock()

		// All profile reporter slots are busy: wait for a slot to free up (bounded by ctx / MaxDelay).
		if opts.WaitForGate && !s.clock.Now().Before(deadline) {
			return nil, ErrMissed
		}
		if err := s.waitForSlotOrDeadline(ctx, ch, opts.WaitForGate, deadline); err != nil {
			return nil, err
		}
	}
}

func (s *Service) waitForGateEvent(ctx context.Context, deadline time.Time) error {
	s.gate.mu.Lock()
	if s.gate.closed {
		s.gate.mu.Unlock()
		return ErrClosed
	}
	ch := s.gate.notify
	s.gate.mu.Unlock()

	now := s.clock.Now()
	if !now.Before(deadline) {
		return ErrMissed
	}
	waitDur := s.cfg.GatePollInterval
	if rem := deadline.Sub(now); rem < waitDur {
		waitDur = rem
	}

	tickCh := make(chan struct{}, 1)
	cancel := s.clock.AfterFunc(waitDur, func() {
		select {
		case tickCh <- struct{}{}:
		default:
		}
	})
	defer cancel()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	case <-tickCh:
		if !s.clock.Now().Before(deadline) {
			return ErrMissed
		}
		return nil
	}
}

func (s *Service) waitForSlotOrDeadline(ctx context.Context, ch <-chan struct{}, hasDeadline bool, deadline time.Time) error {
	if !hasDeadline {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
			return nil
		}
	}
	now := s.clock.Now()
	if !now.Before(deadline) {
		return ErrMissed
	}
	rem := deadline.Sub(now)
	timerCh := make(chan struct{}, 1)
	cancel := s.clock.AfterFunc(rem, func() {
		select {
		case timerCh <- struct{}{}:
		default:
		}
	})
	defer cancel()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	case <-timerCh:
		if !s.clock.Now().Before(deadline) {
			return ErrMissed
		}
		return nil
	}
}

func isGateBlockError(err error) bool {
	return errors.Is(err, ErrMemoryGuard) ||
		errors.Is(err, ErrExclusiveWindow) ||
		errors.Is(err, ErrKillSwitch) ||
		errors.Is(err, ErrMemberTurnWaiting)
}
