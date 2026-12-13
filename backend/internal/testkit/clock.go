package testkit

import (
	"slices"
	"sync"
	"time"
)

// DefaultClockStart is the deterministic UTC starting instant used when NewClock receives a zero time.
var DefaultClockStart = time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

type scheduledCallback struct {
	id       uint64
	at       time.Time
	fn       func()
	canceled bool
}

type advanceListener struct {
	id uint64
	fn func(time.Time)
}

// FakeClock is a thread-safe, manually advancing clock for deterministic alert escalation
// (10 / 30 / 10 min, R32), exclusive-window countdown (R37), token expiry, and lease tests.
type FakeClock struct {
	mu        sync.RWMutex
	now       time.Time
	nextID    uint64
	timers    []*scheduledCallback
	listeners []advanceListener
}

// NewClock returns a FakeClock initialized to start (or DefaultClockStart if start is zero).
func NewClock(start time.Time) *FakeClock {
	if start.IsZero() {
		start = DefaultClockStart
	}
	return &FakeClock{
		now: start.UTC(),
	}
}

// Now returns the current simulated UTC instant. It matches the `Now func() time.Time` port used
// across store, identity, stream, api, buildq, and hermes.
func (c *FakeClock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// UnixMilli returns the current simulated time in integer milliseconds UTC.
func (c *FakeClock) UnixMilli() int64 {
	return c.Now().UnixMilli()
}

// Set moves the clock to t (UTC), firing any scheduled callbacks whose deadline <= t in order,
// then notifying advance listeners.
func (c *FakeClock) Set(t time.Time) time.Time {
	target := t.UTC()
	var due []*scheduledCallback
	var listeners []func(time.Time)

	c.mu.Lock()
	c.now = target
	remaining := c.timers[:0]
	for _, tm := range c.timers {
		if tm.canceled {
			continue
		}
		if !tm.at.After(target) {
			due = append(due, tm)
		} else {
			remaining = append(remaining, tm)
		}
	}
	c.timers = remaining
	for _, l := range c.listeners {
		listeners = append(listeners, l.fn)
	}
	c.mu.Unlock()

	slices.SortFunc(due, func(a, b *scheduledCallback) int {
		if a.at.Before(b.at) {
			return -1
		}
		if a.at.After(b.at) {
			return 1
		}
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	for _, tm := range due {
		if tm.fn != nil {
			tm.fn()
		}
	}
	for _, fn := range listeners {
		fn(target)
	}
	return target
}

// Advance moves the clock forward by d and returns the new simulated UTC instant.
// Any scheduled AfterFunc callbacks due at or before the new time are invoked in deadline order,
// followed by OnAdvance listeners.
func (c *FakeClock) Advance(d time.Duration) time.Time {
	c.mu.RLock()
	next := c.now.Add(d)
	c.mu.RUnlock()
	return c.Set(next)
}

// AfterFunc schedules fn to run when the simulated clock reaches Now()+d.
// If d <= 0, fn runs immediately when Advance/Set is next called or synchronously if already due?
// To remain predictable and avoid re-entrant locks, d <= 0 schedules at Now() and fires on the next
// Advance/Set or immediately when FireDue is called; positive d fires once clock >= Now()+d.
func (c *FakeClock) AfterFunc(d time.Duration, fn func()) (cancel func()) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	entry := &scheduledCallback{
		id: id,
		at: c.now.Add(d),
		fn: fn,
	}
	c.timers = append(c.timers, entry)
	c.mu.Unlock()

	return func() {
		c.mu.Lock()
		entry.canceled = true
		c.mu.Unlock()
	}
}

// OnAdvance registers a callback invoked every time Set or Advance moves the clock.
// The returned function unregisters the listener.
func (c *FakeClock) OnAdvance(fn func(now time.Time)) (unsubscribe func()) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.listeners = append(c.listeners, advanceListener{id: id, fn: fn})
	c.mu.Unlock()

	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for i, l := range c.listeners {
			if l.id == id {
				c.listeners = append(c.listeners[:i], c.listeners[i+1:]...)
				return
			}
		}
	}
}

// PendingTimers returns the number of active, non-canceled AfterFunc callbacks awaiting future times.
func (c *FakeClock) PendingTimers() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	n := 0
	for _, tm := range c.timers {
		if !tm.canceled {
			n++
		}
	}
	return n
}
