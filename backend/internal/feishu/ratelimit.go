package feishu

import (
	"context"
	"sync"
	"time"
)

// APIFamily identifies a Feishu Open Platform API rate-limit family (Master Plan C25, Dev Plan §16.9).
type APIFamily string

const (
	FamilyIM       APIFamily = "im"
	FamilyCard     APIFamily = "card"
	FamilyApproval APIFamily = "approval"
	FamilyContacts APIFamily = "contacts"
	FamilyBitable  APIFamily = "bitable"
	FamilyDoc      APIFamily = "doc"
)

// AllAPIFamilies lists every Feishu API family managed by the global token-bucket limiter.
func AllAPIFamilies() []APIFamily {
	return []APIFamily{
		FamilyIM,
		FamilyCard,
		FamilyApproval,
		FamilyContacts,
		FamilyBitable,
		FamilyDoc,
	}
}

// FamilyLimit configures the steady-state rate and burst capacity for one Feishu API family.
type FamilyLimit struct {
	RatePerSec float64
	Burst      int
}

// DefaultFamilyLimits returns the C25 hub-wide token-bucket defaults:
// im 5/s, card 5/s, approval 5/s, contacts 10/s, bitable 5/s, doc 3/s, burst 10.
func DefaultFamilyLimits() map[APIFamily]FamilyLimit {
	return map[APIFamily]FamilyLimit{
		FamilyIM:       {RatePerSec: 5, Burst: 10},
		FamilyCard:     {RatePerSec: 5, Burst: 10},
		FamilyApproval: {RatePerSec: 5, Burst: 10},
		FamilyContacts: {RatePerSec: 10, Burst: 10},
		FamilyBitable:  {RatePerSec: 5, Burst: 10},
		FamilyDoc:      {RatePerSec: 3, Burst: 10},
	}
}

// RateLimiterOptions configures RateLimiter.
type RateLimiterOptions struct {
	Limits  map[APIFamily]FamilyLimit
	Metrics Metrics
	Now     func() time.Time
	Sleep   func(ctx context.Context, d time.Duration) error
}

type tokenBucket struct {
	mu           sync.Mutex
	ratePerSec   float64
	burst        float64
	tokens       float64
	lastRefill   time.Time
	blockedUntil time.Time
}

func newTokenBucket(lim FamilyLimit, now time.Time) *tokenBucket {
	rate := lim.RatePerSec
	if rate <= 0 {
		rate = 5
	}
	burst := float64(lim.Burst)
	if burst < 1 {
		burst = 10
	}
	return &tokenBucket{
		ratePerSec: rate,
		burst:      burst,
		tokens:     burst,
		lastRefill: now,
	}
}

func (b *tokenBucket) refillLocked(now time.Time) {
	if now.After(b.lastRefill) {
		elapsed := now.Sub(b.lastRefill).Seconds()
		b.tokens += elapsed * b.ratePerSec
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.lastRefill = now
	}
}

func (b *tokenBucket) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if now.Before(b.blockedUntil) {
		return false
	}
	b.refillLocked(now)
	if b.tokens >= 1 {
		b.tokens -= 1
		return true
	}
	return false
}

// reserve consumes one token (allowing debt) and returns how long the caller must wait
// before sending. Because reservations advance the debt atomically, concurrent callers are
// spaced cleanly without thundering herds.
func (b *tokenBucket) reserve(now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked(now)

	var penaltyWait time.Duration
	if now.Before(b.blockedUntil) {
		penaltyWait = b.blockedUntil.Sub(now)
	}

	b.tokens -= 1
	var tokenWait time.Duration
	if b.tokens < 0 {
		deficit := -b.tokens
		tokenWait = time.Duration(deficit / b.ratePerSec * float64(time.Second))
		if tokenWait <= 0 {
			tokenWait = time.Nanosecond
		}
	}
	if penaltyWait > tokenWait {
		return penaltyWait
	}
	return tokenWait
}

// penalize shifts the bucket's blockedUntil window forward (e.g. after a Feishu HTTP 429
// Retry-After response) and drains currently cached burst tokens.
func (b *tokenBucket) penalize(now time.Time, d time.Duration) {
	if d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked(now)
	if b.tokens > 0 {
		b.tokens = 0
	}
	until := now.Add(d)
	if until.After(b.blockedUntil) {
		b.blockedUntil = until
	}
}

// RateLimiter is the hub-wide Feishu token-bucket limiter partitioned by APIFamily (C25, §16.9).
type RateLimiter struct {
	mu      sync.RWMutex
	buckets map[APIFamily]*tokenBucket
	metrics Metrics
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
}

// NewRateLimiter constructs a hub-wide Feishu RateLimiter initialized with C25 defaults merged
// with any caller overrides in opts.Limits.
func NewRateLimiter(opts RateLimiterOptions) *RateLimiter {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = sleepContext
	}
	met := opts.Metrics
	if met == nil {
		met = nopMetrics{}
	}

	merged := DefaultFamilyLimits()
	for fam, lim := range opts.Limits {
		if lim.RatePerSec > 0 || lim.Burst > 0 {
			cur := merged[fam]
			if lim.RatePerSec > 0 {
				cur.RatePerSec = lim.RatePerSec
			}
			if lim.Burst > 0 {
				cur.Burst = lim.Burst
			}
			merged[fam] = cur
		}
	}

	start := nowFn()
	buckets := make(map[APIFamily]*tokenBucket, len(merged))
	for fam, lim := range merged {
		buckets[fam] = newTokenBucket(lim, start)
	}
	return &RateLimiter{
		buckets: buckets,
		metrics: met,
		now:     nowFn,
		sleep:   sleepFn,
	}
}

func (l *RateLimiter) bucketFor(family APIFamily) *tokenBucket {
	l.mu.RLock()
	b, ok := l.buckets[family]
	l.mu.RUnlock()
	if ok {
		return b
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok = l.buckets[family]; ok {
		return b
	}
	b = newTokenBucket(FamilyLimit{RatePerSec: 5, Burst: 10}, l.now())
	l.buckets[family] = b
	return b
}

// Allow reports whether a single call in family can proceed immediately without waiting.
func (l *RateLimiter) Allow(family APIFamily) bool {
	if l == nil {
		return true
	}
	return l.bucketFor(family).allow(l.now())
}

// Wait blocks until one token is available for family or ctx is canceled, recording any wait
// duration in guild_feishu_rate_wait_seconds.
func (l *RateLimiter) Wait(ctx context.Context, family APIFamily) error {
	if l == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	wait := l.bucketFor(family).reserve(l.now())
	if wait <= 0 {
		l.metrics.ObserveRateWait(family, 0)
		return nil
	}
	if err := l.sleep(ctx, wait); err != nil {
		return err
	}
	l.metrics.ObserveRateWait(family, wait)
	return nil
}

// Penalize pauses further immediate sends for family for retryAfter (called when Feishu returns
// HTTP 429 or rate-limit error codes so concurrent goroutines back off together).
func (l *RateLimiter) Penalize(family APIFamily, retryAfter time.Duration) {
	if l == nil || retryAfter <= 0 {
		return
	}
	l.bucketFor(family).penalize(l.now(), retryAfter)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
