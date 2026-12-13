package mcp

import (
	"crypto/sha256"
	"sync"
	"time"
)

// tokenLimiter enforces per-token sliding-window rate limits for all MCP calls
// (`mcp.calls_per_min_per_token`, default 120) and Feishu write calls
// (`mcp.feishu_writes_per_min_per_token`, default 20) per Master Plan Part 20 C6.
//
// Keys are SHA-256 digests of the presented bearer token; raw tokens are never retained.
type tokenLimiter struct {
	mu               sync.Mutex
	callsPerMin      int
	feishuWritePerMn int
	window           time.Duration
	clock            Clock
	buckets          map[[32]byte]*tokenWindow
}

type tokenWindow struct {
	allCalls     []time.Time
	feishuWrites []time.Time
	lastSeen     time.Time
}

func newTokenLimiter(callsPerMin, feishuWritesPerMin int, clk Clock) *tokenLimiter {
	if clk == nil {
		clk = realClock{}
	}
	return &tokenLimiter{
		callsPerMin:      callsPerMin,
		feishuWritePerMn: feishuWritesPerMin,
		window:           time.Minute,
		clock:            clk,
		buckets:          make(map[[32]byte]*tokenWindow),
	}
}

// Allow checks and records one call for rawToken. On denial it returns (false, retryAfterMs).
func (l *tokenLimiter) Allow(rawToken string, isFeishuWrite bool) (allowed bool, retryAfterMs int64) {
	digest := sha256.Sum256([]byte(rawToken))
	now := l.clock.Now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	// Opportunistic sweep to bound memory under the 6/8/12 MB C6 resource budget.
	if len(l.buckets) > 1024 {
		for k, w := range l.buckets {
			if w.lastSeen.Before(cutoff) {
				delete(l.buckets, k)
			}
		}
	}

	w, ok := l.buckets[digest]
	if !ok {
		w = &tokenWindow{}
		l.buckets[digest] = w
	}
	w.lastSeen = now
	w.allCalls = pruneBefore(w.allCalls, cutoff)
	if isFeishuWrite {
		w.feishuWrites = pruneBefore(w.feishuWrites, cutoff)
	}

	if l.callsPerMin > 0 && len(w.allCalls) >= l.callsPerMin {
		retry := w.allCalls[0].Add(l.window).Sub(now).Milliseconds()
		if retry < 100 {
			retry = 100
		}
		return false, retry
	}
	if isFeishuWrite && l.feishuWritePerMn > 0 && len(w.feishuWrites) >= l.feishuWritePerMn {
		retry := w.feishuWrites[0].Add(l.window).Sub(now).Milliseconds()
		if retry < 100 {
			retry = 100
		}
		return false, retry
	}

	w.allCalls = append(w.allCalls, now)
	if isFeishuWrite {
		w.feishuWrites = append(w.feishuWrites, now)
	}
	return true, 0
}

func pruneBefore(ts []time.Time, cutoff time.Time) []time.Time {
	idx := 0
	for idx < len(ts) && !ts[idx].After(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	remaining := len(ts) - idx
	copy(ts[:remaining], ts[idx:])
	return ts[:remaining]
}
