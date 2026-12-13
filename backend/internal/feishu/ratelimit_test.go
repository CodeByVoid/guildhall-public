package feishu_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func TestRateLimiter_PerFamilyTokenBucketsAndPenalize(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	var (
		mu     sync.Mutex
		sleeps []time.Duration
	)
	lim := feishu.NewRateLimiter(feishu.RateLimiterOptions{
		Limits: map[feishu.APIFamily]feishu.FamilyLimit{
			feishu.FamilyIM:       {RatePerSec: 5, Burst: 2},
			feishu.FamilyCard:     {RatePerSec: 5, Burst: 2},
			feishu.FamilyApproval: {RatePerSec: 2, Burst: 1},
			feishu.FamilyContacts: {RatePerSec: 10, Burst: 3},
			feishu.FamilyBitable:  {RatePerSec: 5, Burst: 2},
			feishu.FamilyDoc:      {RatePerSec: 3, Burst: 1},
		},
		Now: clock.Now,
		Sleep: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleeps = append(sleeps, d)
			mu.Unlock()
			clock.Advance(d)
			return nil
		},
	})

	ctx := context.Background()

	// Drain FamilyIM burst (2 tokens) with zero wait.
	for i := 0; i < 2; i++ {
		if err := lim.Wait(ctx, feishu.FamilyIM); err != nil {
			t.Fatalf("Wait burst %d: %v", i, err)
		}
	}
	if len(sleeps) != 0 {
		t.Fatalf("expected 0 sleeps during burst, got %v", sleeps)
	}

	// FamilyContacts has its own independent bucket and must allow immediately.
	if !lim.Allow(feishu.FamilyContacts) {
		t.Fatalf("expected independent FamilyContacts bucket to allow immediately")
	}

	// Next FamilyIM call waits 1/5 s = 200 ms.
	if err := lim.Wait(ctx, feishu.FamilyIM); err != nil {
		t.Fatalf("Wait post-burst: %v", err)
	}
	if len(sleeps) != 1 || sleeps[0] != 200*time.Millisecond {
		t.Fatalf("expected 200ms steady-state wait for 5/s IM bucket, got %v", sleeps)
	}

	// Penalize (simulating HTTP 429 Retry-After: 2s) blocks immediate Allow and shifts Wait.
	lim.Penalize(feishu.FamilyDoc, 2*time.Second)
	if lim.Allow(feishu.FamilyDoc) {
		t.Fatalf("expected FamilyDoc Allow=false while penalized")
	}
	if err := lim.Wait(ctx, feishu.FamilyDoc); err != nil {
		t.Fatalf("Wait penalized FamilyDoc: %v", err)
	}
	if len(sleeps) != 2 || sleeps[1] < 2*time.Second {
		t.Fatalf("expected >= 2s wait after 429 penalty, got %v", sleeps)
	}

	// Verify all 6 families are registered by default.
	if got := feishu.AllAPIFamilies(); len(got) != 6 {
		t.Fatalf("expected 6 API families, got %d (%v)", len(got), got)
	}

	// Canceled context fails immediately without sleeping.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := lim.Wait(cctx, feishu.FamilyApproval); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
