package feishu_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type stubMembers struct {
	byOpenID  map[string]feishu.MemberIdentity
	byUnionID map[string]feishu.MemberIdentity
}

func (m *stubMembers) ResolveByFeishuID(_ context.Context, openID, unionID string) (feishu.MemberIdentity, bool, error) {
	if openID != "" {
		if mem, ok := m.byOpenID[openID]; ok {
			return mem, true, nil
		}
	}
	if unionID != "" {
		if mem, ok := m.byUnionID[unionID]; ok {
			return mem, true, nil
		}
	}
	return feishu.MemberIdentity{}, false, nil
}

type stubTopicMapper struct {
	bindings map[string]feishu.TopicThreadBinding
}

func (m *stubTopicMapper) ResolveThread(_ context.Context, chatID, topicID string) (feishu.TopicThreadBinding, bool, error) {
	if b, ok := m.bindings[chatID+":"+topicID]; ok {
		return b, true, nil
	}
	return feishu.TopicThreadBinding{}, false, nil
}

type stubThreadRelay struct {
	mu      sync.Mutex
	relayed []feishu.RelayMessageInput
	failErr error
}

func (r *stubThreadRelay) RelayMessage(_ context.Context, in feishu.RelayMessageInput) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failErr != nil {
		return r.failErr
	}
	r.relayed = append(r.relayed, in)
	return nil
}

func (r *stubThreadRelay) Messages() []feishu.RelayMessageInput {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]feishu.RelayMessageInput(nil), r.relayed...)
}

func TestLongConnConsumer_WebSocketTopicRelayDedupeAndReconnect(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	srv := newFeishuTestServer(t, clock)

	members := &stubMembers{
		byOpenID: map[string]feishu.MemberIdentity{
			"ou_lin": {
				MemberID: "mem_lin",
				OpenID:   "ou_lin",
				UnionID:  "on_lin",
				Name:     "Lin",
				Locale:   feishu.LocaleZhHans,
				Active:   true,
			},
			"ou_inactive": {
				MemberID: "mem_ex",
				OpenID:   "ou_inactive",
				Name:     "Former",
				Active:   false,
			},
		},
		byUnionID: map[string]feishu.MemberIdentity{
			"on_union_only": {
				MemberID: "mem_ada",
				OpenID:   "ou_ada_alt",
				UnionID:  "on_union_only",
				Name:     "Ada",
				Locale:   feishu.LocaleEN,
				Active:   true,
			},
		},
	}
	topics := &stubTopicMapper{
		bindings: map[string]feishu.TopicThreadBinding{
			"oc_proj1:omt_shared": {ThreadID: "thr_shared", ProjectID: "prj_1", IsPrivate: false},
			"oc_proj1:omt_priv":   {ThreadID: "thr_priv", ProjectID: "prj_1", IsPrivate: true},
		},
	}
	relay := &stubThreadRelay{}

	conn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:          srv.URL(),
		AppID:            srv.base.AppID(),
		AppSecret:        secrets.NewSecret(srv.base.AppSecret()),
		Now:              clock.Now,
		ReconnectInitial: 5 * time.Millisecond,
		ReconnectMax:     50 * time.Millisecond,
		Sleep:            func(_ context.Context, _ time.Duration) error { return nil },
	}, feishu.ConnectorDeps{
		Members: members,
		Topics:  topics,
		Relay:   relay,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- conn.Consumer.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	srv.WaitWSConnected(3 * time.Second)

	// 1. Bot message in mapped shared topic relays as mapped Feishu member (mention stripped).
	msgEvent := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":   "evt_msg_1",
			"event_type": "im.message.receive_v1",
		},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_type": "user",
				"sender_id":   map[string]any{"open_id": "ou_lin", "union_id": "on_lin"},
			},
			"message": map[string]any{
				"message_id":   "om_in_1",
				"thread_id":    "omt_shared",
				"chat_id":      "oc_proj1",
				"message_type": "text",
				"content":      `{"text":"@_user_1 Please run the iOS tests"}`,
			},
		},
	}
	srv.PushWSEvent(msgEvent)
	ack := srv.WaitAck(3 * time.Second)
	if ack.Type != "ack" || ack.EventID != "evt_msg_1" {
		t.Fatalf("unexpected ack: %+v", ack)
	}

	// 2. Simulate abrupt WebSocket drop and replay the exact same event_id after reconnect:
	//    it MUST be deduplicated and NOT relayed twice.
	srv.DropWS()
	deadline := time.Now().Add(3 * time.Second)
	for srv.WSConnectCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.WSConnectCount() < 2 {
		t.Fatalf("expected consumer to reconnect after WS drop")
	}
	srv.PushWSEvent(msgEvent)
	ack = srv.WaitAck(3 * time.Second)
	if ack.EventID != "evt_msg_1" {
		t.Fatalf("expected duplicate event ack, got %+v", ack)
	}

	// 3. UnionID fallback lookup works for active members.
	srv.PushWSEvent(map[string]any{
		"schema": "2.0",
		"header": map[string]any{"event_id": "evt_msg_union", "event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_type": "user",
				"sender_id":   map[string]any{"open_id": "ou_unrecognized", "union_id": "on_union_only"},
			},
			"message": map[string]any{
				"message_id":   "om_in_2",
				"root_id":      "omt_shared",
				"chat_id":      "oc_proj1",
				"message_type": "text",
				"content":      `{"text":"Check coverage too"}`,
			},
		},
	})
	_ = srv.WaitAck(3 * time.Second)

	// 4. Private thread binding, inactive member, and bot echo are NEVER relayed.
	for _, ev := range []map[string]any{
		{
			"schema": "2.0",
			"header": map[string]any{"event_id": "evt_priv", "event_type": "im.message.receive_v1"},
			"event": map[string]any{
				"sender":  map[string]any{"sender_type": "user", "sender_id": map[string]any{"open_id": "ou_lin"}},
				"message": map[string]any{"message_id": "om_priv", "thread_id": "omt_priv", "chat_id": "oc_proj1", "message_type": "text", "content": `{"text":"private"}`},
			},
		},
		{
			"schema": "2.0",
			"header": map[string]any{"event_id": "evt_inactive", "event_type": "im.message.receive_v1"},
			"event": map[string]any{
				"sender":  map[string]any{"sender_type": "user", "sender_id": map[string]any{"open_id": "ou_inactive"}},
				"message": map[string]any{"message_id": "om_inact", "thread_id": "omt_shared", "chat_id": "oc_proj1", "message_type": "text", "content": `{"text":"nope"}`},
			},
		},
		{
			"schema": "2.0",
			"header": map[string]any{"event_id": "evt_bot", "event_type": "im.message.receive_v1"},
			"event": map[string]any{
				"sender":  map[string]any{"sender_type": "app", "sender_id": map[string]any{"open_id": "ou_lin"}},
				"message": map[string]any{"message_id": "om_bot", "thread_id": "omt_shared", "chat_id": "oc_proj1", "message_type": "text", "content": `{"text":"echo"}`},
			},
		},
	} {
		srv.PushWSEvent(ev)
		_ = srv.WaitAck(3 * time.Second)
	}

	got := relay.Messages()
	if len(got) != 2 {
		t.Fatalf("expected exactly 2 relayed messages (deduped + union fallback), got %d: %+v", len(got), got)
	}
	if got[0].MemberID != "mem_lin" || got[0].ThreadID != "thr_shared" || got[0].Text != "Please run the iOS tests" || got[0].ClientMsgID != "feishu:om_in_1" {
		t.Errorf("unexpected first relayed message: %+v", got[0])
	}
	if got[1].MemberID != "mem_ada" || got[1].Text != "Check coverage too" {
		t.Errorf("unexpected second relayed message: %+v", got[1])
	}
}

func TestLongConnConsumer_ExponentialBackoffCappedAt60sAndConnDownAlert(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	var (
		mu        sync.Mutex
		backoffs  []time.Duration
		downFired atomic.Int32
		dialCalls atomic.Int32
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	consumer := feishu.NewLongConnConsumer(feishu.LongConnConfig{
		WSURL:          "ws://127.0.0.1:1/unreachable",
		Now:            clock.Now,
		InitialBackoff: 1 * time.Second,
		MaxBackoff:     60 * time.Second,
		Dialer: feishu.EventStreamDialerFunc(func(_ context.Context, _ string) (feishu.EventStream, error) {
			dialCalls.Add(1)
			return nil, errors.New("dial refused")
		}),
		Sleep: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			backoffs = append(backoffs, d)
			n := len(backoffs)
			mu.Unlock()
			clock.Advance(d)
			// Stop after 12 failed attempts (> 5 min total elapsed, past 60 s cap).
			if n >= 12 {
				cancel()
				return context.Canceled
			}
			return nil
		},
		OnConnDown: func(_ context.Context, downFor time.Duration) {
			if downFor >= 5*time.Minute {
				downFired.Add(1)
			}
		},
	})

	_ = consumer.Run(ctx)

	wantPrefix := []time.Duration{
		1 * time.Second,
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		16 * time.Second,
		32 * time.Second,
		60 * time.Second,
		60 * time.Second,
		60 * time.Second,
	}
	mu.Lock()
	got := append([]time.Duration(nil), backoffs...)
	mu.Unlock()

	if len(got) < len(wantPrefix) {
		t.Fatalf("expected at least %d backoff samples, got %v", len(wantPrefix), got)
	}
	for i, w := range wantPrefix {
		if got[i] != w {
			t.Errorf("backoff[%d] = %v, want %v (full=%v)", i, got[i], w, got)
		}
	}
	if downFired.Load() != 1 {
		t.Fatalf("expected OnConnDown to fire exactly once after 5 min outage, got %d", downFired.Load())
	}
}

func TestLongConnConsumer_FailedEventNotMarkedSeenAnd24hDedupeTTL(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	deduper := feishu.NewMemoryDeduper(24*time.Hour, 1000, clock.Now)
	relay := &stubThreadRelay{failErr: errors.New("store temporarily busy")}
	consumer := feishu.NewLongConnConsumer(feishu.LongConnConfig{
		Deduper: deduper,
		Members: &stubMembers{byOpenID: map[string]feishu.MemberIdentity{
			"ou_lin": {MemberID: "mem_lin", OpenID: "ou_lin", Active: true},
		}},
		Topics: &stubTopicMapper{bindings: map[string]feishu.TopicThreadBinding{
			"oc_1:omt_1": {ThreadID: "thr_1", ProjectID: "prj_1"},
		}},
		Relay: relay,
		Now:   clock.Now,
	})

	raw := []byte(`{"schema":"2.0","header":{"event_id":"evt_retry_1","event_type":"im.message.receive_v1"},"event":{"sender":{"sender_type":"user","sender_id":{"open_id":"ou_lin"}},"message":{"message_id":"om_r1","thread_id":"omt_1","chat_id":"oc_1","message_type":"text","content":"{\"text\":\"hello\"}"}}}`)

	// First attempt fails transiently -> MUST NOT mark event_id seen (C25).
	if _, _, err := consumer.HandleEventPayload(context.Background(), raw); err == nil {
		t.Fatalf("expected error on transient relay failure")
	}
	if seen, _ := deduper.Seen(context.Background(), "evt_retry_1"); seen {
		t.Fatalf("failed event must not be marked seen")
	}

	// Retry succeeds and marks event_id seen.
	relay.failErr = nil
	if _, _, err := consumer.HandleEventPayload(context.Background(), raw); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if seen, _ := deduper.Seen(context.Background(), "evt_retry_1"); !seen {
		t.Fatalf("succeeded event should be marked seen")
	}
	if len(relay.Messages()) != 1 {
		t.Fatalf("expected 1 message relayed, got %d", len(relay.Messages()))
	}

	// After 24 hours, event_id expires from the dedupe cache.
	clock.Advance(24*time.Hour + time.Second)
	if seen, _ := deduper.Seen(context.Background(), "evt_retry_1"); seen {
		t.Fatalf("expected event_id to expire after 24 hours")
	}
}
