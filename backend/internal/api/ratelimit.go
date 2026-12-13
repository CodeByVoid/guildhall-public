package api

import (
	"sync"
	"time"
)

// Rate limit bucket names reported in metrics (`guildhall_rate_limited_total{bucket}`).
const (
	BucketMemberRPC     = "member_rpc"
	BucketThreadMessage = "thread_message"
	BucketLoginStart    = "login_start"
	BucketWallSnapshot  = "wall_snapshot"
	BucketTests         = "tests"
	BucketHeavyQuery    = "heavy_query"
)

// Default rate limits fixed by Master Plan 5.5, Part 20 C1, and WP-017.
const (
	DefaultMemberRPCLimit        = 60
	DefaultMemberRPCWindow       = 10 * time.Second
	DefaultThreadMessageLimit    = 10
	DefaultThreadMessageWindow   = 10 * time.Second
	DefaultLoginStartLimit       = 10
	DefaultLoginStartWindow      = time.Hour
	DefaultWallSnapshotLimit     = 6
	DefaultWallSnapshotWindow    = time.Minute
	DefaultTestCheckLimit        = 6
	DefaultTestCheckWindow       = 10 * time.Minute
	DefaultRateLimiterIdleEvict  = 15 * time.Minute
	evictCheckIntervalOperations = 256
)

// LimitRule specifies a maximum number of events allowed in any sliding time window.
type LimitRule struct {
	Limit  int
	Window time.Duration
}

// RateLimitConfig configures the API rate limit buckets (zero values take spec defaults).
type RateLimitConfig struct {
	MemberRPC     LimitRule     // default 60 per 10 s per member
	ThreadMessage LimitRule     // default 10 per 10 s per (member, thread)
	LoginStart    LimitRule     // default 10 per hour per device/source
	WallSnapshot  LimitRule     // default 6 per minute per wall
	TestCheck     LimitRule     // default 6 per 10 min per member
	IdleEvict     time.Duration // default 15 min (Master Plan C1)
	Now           func() time.Time
}

func (c RateLimitConfig) withDefaults() RateLimitConfig {
	if c.MemberRPC.Limit <= 0 {
		c.MemberRPC.Limit = DefaultMemberRPCLimit
	}
	if c.MemberRPC.Window <= 0 {
		c.MemberRPC.Window = DefaultMemberRPCWindow
	}
	if c.ThreadMessage.Limit <= 0 {
		c.ThreadMessage.Limit = DefaultThreadMessageLimit
	}
	if c.ThreadMessage.Window <= 0 {
		c.ThreadMessage.Window = DefaultThreadMessageWindow
	}
	if c.LoginStart.Limit <= 0 {
		c.LoginStart.Limit = DefaultLoginStartLimit
	}
	if c.LoginStart.Window <= 0 {
		c.LoginStart.Window = DefaultLoginStartWindow
	}
	if c.WallSnapshot.Limit <= 0 {
		c.WallSnapshot.Limit = DefaultWallSnapshotLimit
	}
	if c.WallSnapshot.Window <= 0 {
		c.WallSnapshot.Window = DefaultWallSnapshotWindow
	}
	if c.TestCheck.Limit <= 0 {
		c.TestCheck.Limit = DefaultTestCheckLimit
	}
	if c.TestCheck.Window <= 0 {
		c.TestCheck.Window = DefaultTestCheckWindow
	}
	if c.IdleEvict <= 0 {
		c.IdleEvict = DefaultRateLimiterIdleEvict
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// slidingBucket is a bounded ring buffer of timestamps (ns since epoch) holding up to `limit`
// timestamps within `window`. It guarantees that calls 1..limit within `window` always succeed
// and call limit+1 within `window` is always rejected with the exact remaining retry-after time.
type slidingBucket struct {
	times    []int64
	head     int
	count    int
	lastSeen int64
}

func newSlidingBucket(limit int) *slidingBucket {
	return &slidingBucket{times: make([]int64, limit)}
}

func (b *slidingBucket) allow(nowNs, windowNs int64) (bool, time.Duration) {
	b.lastSeen = nowNs
	cutoff := nowNs - windowNs

	// Drop expired entries from the front of the ring.
	for b.count > 0 && b.times[b.head] <= cutoff {
		b.head = (b.head + 1) % len(b.times)
		b.count--
	}

	if b.count >= len(b.times) {
		oldest := b.times[b.head]
		waitNs := (oldest + windowNs) - nowNs
		if waitNs < int64(time.Millisecond) {
			waitNs = int64(time.Millisecond)
		}
		return false, time.Duration(waitNs)
	}

	tail := (b.head + b.count) % len(b.times)
	b.times[tail] = nowNs
	b.count++
	return true, 0
}

type bucketGroup struct {
	mu      sync.Mutex
	rule    LimitRule
	buckets map[string]*slidingBucket
	ops     int
}

func newBucketGroup(rule LimitRule) *bucketGroup {
	return &bucketGroup{
		rule:    rule,
		buckets: make(map[string]*slidingBucket),
	}
}

func (g *bucketGroup) allow(key string, now time.Time, idleEvict time.Duration) (bool, time.Duration) {
	nowNs := now.UnixNano()
	windowNs := g.rule.Window.Nanoseconds()

	g.mu.Lock()
	defer g.mu.Unlock()

	g.ops++
	if g.ops%evictCheckIntervalOperations == 0 {
		g.evictLocked(nowNs, idleEvict.Nanoseconds())
	}

	b, ok := g.buckets[key]
	if !ok {
		b = newSlidingBucket(g.rule.Limit)
		g.buckets[key] = b
	}
	return b.allow(nowNs, windowNs)
}

func (g *bucketGroup) evictLocked(nowNs, idleNs int64) int {
	if idleNs <= 0 {
		return 0
	}
	cutoff := nowNs - idleNs
	removed := 0
	for k, b := range g.buckets {
		if b.lastSeen <= cutoff {
			delete(g.buckets, k)
			removed++
		}
	}
	return removed
}

func (g *bucketGroup) evictIdle(now time.Time, idleEvict time.Duration) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.evictLocked(now.UnixNano(), idleEvict.Nanoseconds())
}

// RateLimiter enforces Master Plan 5.5 and C1 rate limits with automatic idle bucket eviction.
type RateLimiter struct {
	cfg           RateLimitConfig
	memberRPC     *bucketGroup
	threadMessage *bucketGroup
	loginStart    *bucketGroup
	wallSnapshot  *bucketGroup
	testCheck     *bucketGroup
}

// NewRateLimiter constructs a RateLimiter with defaults from Master Plan 5.5 & C1.
func NewRateLimiter(cfg RateLimitConfig) *RateLimiter {
	c := cfg.withDefaults()
	return &RateLimiter{
		cfg:           c,
		memberRPC:     newBucketGroup(c.MemberRPC),
		threadMessage: newBucketGroup(c.ThreadMessage),
		loginStart:    newBucketGroup(c.LoginStart),
		wallSnapshot:  newBucketGroup(c.WallSnapshot),
		testCheck:     newBucketGroup(c.TestCheck),
	}
}

// AllowMemberRPC checks the 60-RPC-per-10s per-member limit.
func (r *RateLimiter) AllowMemberRPC(memberID string) (bool, time.Duration) {
	return r.memberRPC.allow(memberID, r.cfg.Now(), r.cfg.IdleEvict)
}

// AllowThreadMessage checks the 10-messages-per-10s per-(member, thread) limit.
func (r *RateLimiter) AllowThreadMessage(memberID, threadID string) (bool, time.Duration) {
	key := memberID + "\x00" + threadID
	return r.threadMessage.allow(key, r.cfg.Now(), r.cfg.IdleEvict)
}

// AllowLoginStart checks the 10-login-starts-per-hour per source device/IP limit.
func (r *RateLimiter) AllowLoginStart(sourceKey string) (bool, time.Duration) {
	return r.loginStart.allow(sourceKey, r.cfg.Now(), r.cfg.IdleEvict)
}

// AllowWallSnapshot checks the 6-calls-per-minute per-wall limit.
func (r *RateLimiter) AllowWallSnapshot(wallID string) (bool, time.Duration) {
	return r.wallSnapshot.allow(wallID, r.cfg.Now(), r.cfg.IdleEvict)
}

// AllowTestCheck checks the 6-tests-per-10-min per-member limit.
func (r *RateLimiter) AllowTestCheck(memberID string) (bool, time.Duration) {
	return r.testCheck.allow(memberID, r.cfg.Now(), r.cfg.IdleEvict)
}

// EvictIdle removes buckets idle longer than IdleEvict across all groups and returns the count removed.
func (r *RateLimiter) EvictIdle() int {
	now := r.cfg.Now()
	total := 0
	total += r.memberRPC.evictIdle(now, r.cfg.IdleEvict)
	total += r.threadMessage.evictIdle(now, r.cfg.IdleEvict)
	total += r.loginStart.evictIdle(now, r.cfg.IdleEvict)
	total += r.wallSnapshot.evictIdle(now, r.cfg.IdleEvict)
	total += r.testCheck.evictIdle(now, r.cfg.IdleEvict)
	return total
}
