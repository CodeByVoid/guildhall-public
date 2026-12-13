package feishu_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func TestCardThrottler_100RapidUpdatesCoalesceAndFlushFinal(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sched := newManualTimerScheduler(clock)
	reg := metrics.NewRegistry(metrics.Options{})
	met, err := feishu.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}

	type sentRecord struct {
		at    time.Time
		msgID string
		title string
	}
	var (
		mu   sync.Mutex
		sent []sentRecord
	)

	th := feishu.NewCardThrottler(feishu.CardThrottlerOptions{
		MinInterval: 3 * time.Second,
		Metrics:     met,
		Now:         clock.Now,
		AfterFunc:   sched.AfterFunc,
		Updater: func(_ context.Context, messageID string, card feishu.Card) error {
			mu.Lock()
			sent = append(sent, sentRecord{
				at:    clock.Now(),
				msgID: messageID,
				title: card.Header.Title.Content,
			})
			mu.Unlock()
			return nil
		},
	})
	defer th.Close()

	ctx := context.Background()
	links := feishu.DeepLinkConfig{}

	// Fire 100 rapid updates over 1 second (10 ms apart); update #100 is terminal.
	for i := 1; i <= 100; i++ {
		if i > 1 {
			sched.Advance(10 * time.Millisecond)
		}
		card, err := feishu.RenderThreadStatusCard(feishu.LocaleEN, links, feishu.ThreadStatusCardData{
			ThreadID: "thr_rapid",
			Title:    fmt.Sprintf("Step %d", i),
			Status:   "running",
		})
		if err != nil {
			t.Fatalf("render card %d: %v", i, err)
		}
		if err := th.Schedule(ctx, "om_card_1", card, i == 100); err != nil {
			t.Fatalf("Schedule %d: %v", i, err)
		}
	}

	// Only update #1 should have fired during the first 3 s window.
	mu.Lock()
	if len(sent) != 1 {
		t.Fatalf("expected exactly 1 immediate update before 3 s elapses, got %d", len(sent))
	}
	mu.Unlock()

	// Advancing to t=2.9s must NOT trigger the second update yet.
	sched.Advance(1900 * time.Millisecond)
	mu.Lock()
	if len(sent) != 1 {
		t.Fatalf("expected still 1 update before 3 s mark, got %d", len(sent))
	}
	mu.Unlock()

	// Advancing past the 3 s mark flushes update #100 (final state).
	sched.Advance(200 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 2 {
		t.Fatalf("expected exactly 2 updates total (initial + final), got %d: %+v", len(sent), sent)
	}
	if gap := sent[1].at.Sub(sent[0].at); gap < 3*time.Second {
		t.Fatalf("card update interval violated: gap=%v < 3s", gap)
	}
	if sent[0].title != "Thread · Step 1" {
		t.Errorf("first update title = %q, want %q", sent[0].title, "Thread · Step 1")
	}
	if sent[1].title != "Thread · Step 100" {
		t.Errorf("final update title = %q, want %q", sent[1].title, "Thread · Step 100")
	}

	// Verify coalesced counter recorded 98 coalesced updates (#2..#99 replaced by newer updates).
	var buf stringsBuilderWriter
	if err := reg.WriteText(&buf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if !containsMetricLine(buf.String(), "guild_feishu_card_updates_coalesced_total 98") {
		t.Errorf("expected guild_feishu_card_updates_coalesced_total 98 in metrics:\n%s", buf.String())
	}
}

func TestCardThrottler_IndependentCardsDoNotBlockEachOther(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	sched := newManualTimerScheduler(clock)

	var (
		mu   sync.Mutex
		hits = make(map[string]int)
	)
	th := feishu.NewCardThrottler(feishu.CardThrottlerOptions{
		MinInterval: 3 * time.Second,
		Now:         clock.Now,
		AfterFunc:   sched.AfterFunc,
		Updater: func(_ context.Context, messageID string, _ feishu.Card) error {
			mu.Lock()
			hits[messageID]++
			mu.Unlock()
			return nil
		},
	})
	defer th.Close()

	card := feishu.RenderBriefCard(feishu.LocaleEN, feishu.DeepLinkConfig{}, feishu.BriefCardData{Date: "2026-12-13"})
	ctx := context.Background()
	if err := th.Schedule(ctx, "om_a", card, false); err != nil {
		t.Fatalf("Schedule om_a: %v", err)
	}
	if err := th.Schedule(ctx, "om_b", card, false); err != nil {
		t.Fatalf("Schedule om_b: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if hits["om_a"] != 1 || hits["om_b"] != 1 {
		t.Fatalf("expected both distinct cards updated immediately, got %+v", hits)
	}
}

type stringsBuilderWriter struct {
	b []byte
}

func (w *stringsBuilderWriter) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	return len(p), nil
}

func (w *stringsBuilderWriter) String() string { return string(w.b) }

func containsMetricLine(text, want string) bool {
	for _, line := range splitLines(text) {
		if line == want {
			return true
		}
	}
	return false
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
