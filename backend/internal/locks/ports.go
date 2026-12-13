package locks

import (
	"context"
	"time"
)

// Clock separates wall time (persisted for display) from monotonic time (used for lease expiry so
// NTP or wall-clock jumps never falsely expire or extend an active lease; Dev Plan §16.3, C18).
type Clock interface {
	Now() time.Time
	Monotonic() time.Duration
}

type realClock struct {
	start time.Time
}

func newRealClock() Clock { return realClock{start: time.Now()} }

func (c realClock) Now() time.Time           { return time.Now() }
func (c realClock) Monotonic() time.Duration { return time.Since(c.start) }

// AuditSink records lock audit events (lock.stale_token, lock.force_released; Master Plan C18).
// Optional until internal/audit (WP-018) is wired in.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent matches the small port shape used across guildd packages.
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

// Metrics receives lock observability updates (Master Plan C18: guild_locks_held,
// guild_lock_wait_seconds, guild_lock_expired_total, guild_lock_stale_token_total).
type Metrics interface {
	SetLocksHeld(n int)
	ObserveWait(d time.Duration)
	IncExpired()
	IncStaleToken()
}
