package feishu

import (
	"context"
	"sync"
	"time"
)

const (
	// DefaultEventDedupeTTL is C25's 24-hour event-ID deduplication window.
	DefaultEventDedupeTTL = 24 * time.Hour
	// DefaultEventDedupeMaxEntries bounds memory usage for the in-memory deduplicator.
	DefaultEventDedupeMaxEntries = 50_000
)

// EventDeduper tracks processed Feishu event IDs for 24 hours so reconnect replays and
// at-least-once webhook deliveries are ignored cleanly (Master Plan C25).
type EventDeduper interface {
	// Seen reports whether eventID has already been committed within the dedupe window.
	Seen(ctx context.Context, eventID string) (bool, error)
	// MarkSeen records eventID as processed after the event's side effect/store commit succeeds.
	MarkSeen(ctx context.Context, eventID string) error
}

// MemoryDeduper is a concurrency-safe, memory-bounded 24-hour in-memory EventDeduper.
type MemoryDeduper struct {
	ttl        time.Duration
	maxEntries int
	now        func() time.Time

	mu      sync.Mutex
	entries map[string]time.Time
}

var _ EventDeduper = (*MemoryDeduper)(nil)

// NewMemoryDeduper constructs a MemoryDeduper with C25 defaults (24 h TTL, 50k cap).
func NewMemoryDeduper(ttl time.Duration, maxEntries int, now func() time.Time) *MemoryDeduper {
	if ttl <= 0 {
		ttl = DefaultEventDedupeTTL
	}
	if maxEntries <= 0 {
		maxEntries = DefaultEventDedupeMaxEntries
	}
	if now == nil {
		now = time.Now
	}
	return &MemoryDeduper{
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        now,
		entries:    make(map[string]time.Time),
	}
}

func (d *MemoryDeduper) Seen(_ context.Context, eventID string) (bool, error) {
	if eventID == "" {
		return false, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	at, ok := d.entries[eventID]
	if !ok {
		return false, nil
	}
	if d.now().Sub(at) >= d.ttl {
		delete(d.entries, eventID)
		return false, nil
	}
	return true, nil
}

func (d *MemoryDeduper) MarkSeen(_ context.Context, eventID string) error {
	if eventID == "" {
		return nil
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries[eventID] = now
	if len(d.entries) > d.maxEntries {
		d.pruneLocked(now)
	}
	return nil
}

// Len returns the number of currently tracked event IDs.
func (d *MemoryDeduper) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.entries)
}

func (d *MemoryDeduper) pruneLocked(now time.Time) {
	for id, at := range d.entries {
		if now.Sub(at) >= d.ttl {
			delete(d.entries, id)
		}
	}
	// If still over capacity, evict the oldest half to stay strictly bounded in memory.
	if len(d.entries) <= d.maxEntries {
		return
	}
	target := d.maxEntries / 2
	for len(d.entries) > target {
		var oldestID string
		var oldestAt time.Time
		for id, at := range d.entries {
			if oldestID == "" || at.Before(oldestAt) {
				oldestID = id
				oldestAt = at
			}
		}
		if oldestID == "" {
			break
		}
		delete(d.entries, oldestID)
	}
}
