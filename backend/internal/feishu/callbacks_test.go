package feishu_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type stubAlertAcker struct {
	mu      sync.Mutex
	allowed map[string]bool
	alerts  map[string]feishu.AlertCardData
	calls   []struct{ alertID, memberID string }
	now     func() time.Time
}

func (a *stubAlertAcker) AckAlert(_ context.Context, alertID, memberID string) (feishu.AlertCardData, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, struct{ alertID, memberID string }{alertID: alertID, memberID: memberID})
	if !a.allowed[memberID] {
		return feishu.AlertCardData{}, feishu.ErrCallbackUnauthorized
	}
	alr, ok := a.alerts[alertID]
	if !ok {
		return feishu.AlertCardData{}, feishu.ErrNotFound
	}
	if alr.AckedByID == "" {
		alr.AckedByID = memberID
		alr.AckedByName = memberID
		if memberID == "mem_ada" {
			alr.AckedByName = "Ada"
		}
		alr.AckedAt = a.now().UTC()
		a.alerts[alertID] = alr
	}
	return alr, nil
}

type recordingAuditSink struct {
	mu     sync.Mutex
	events []feishu.AuditEvent
}

func (a *recordingAuditSink) Record(_ context.Context, ev feishu.AuditEvent) error {
	a.mu.Lock()
	a.events = append(a.events, ev)
	a.mu.Unlock()
	return nil
}

func (a *recordingAuditSink) Events() []feishu.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]feishu.AuditEvent(nil), a.events...)
}

// TestWP110_Acceptance4_AlertCardAckCallbackUpdatesAllCopiesAndRespectsThrottle verifies
// WP-110 Acceptance 4 [V6]:
//   - Pressing "Acknowledge" on a fake alert.card calls AlertAcker.AckAlert with acked_by set to
//     that member.
//   - Updates EVERY tracked copy of that alert card in place (primary EN + backup ZH-Hans),
//     removing the Acknowledge button and displaying "Acknowledged by {name} at {time}".
//   - Strictly respects the <= 1 update per 3 s card throttle when a prior update just ran!
//   - Refuses an unauthorized non-admin/non-on-duty user with localized toast + audit and no state change.
func TestWP110_Acceptance4_AlertCardAckCallbackUpdatesAllCopiesAndRespectsThrottle(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC))
	sched := newManualTimerScheduler(clock)
	srv := newFeishuTestServer(t, clock)

	alertData := feishu.AlertCardData{
		AlertID:      "alr_disk_85",
		Kind:         "disk_threshold",
		Severity:     "critical",
		Subject:      "Hub data volume reached 85%",
		Source:       "disk",
		FirstSeen:    clock.Now(),
		LastSeen:     clock.Now(),
		Count:        1,
		RoutedToName: "Ada",
	}

	acker := &stubAlertAcker{
		allowed: map[string]bool{"mem_ada": true},
		alerts:  map[string]feishu.AlertCardData{"alr_disk_85": alertData},
		now:     clock.Now,
	}
	aud := &recordingAuditSink{}
	members := &stubMembers{
		byOpenID: map[string]feishu.MemberIdentity{
			"ou_ada":   {MemberID: "mem_ada", OpenID: "ou_ada", Name: "Ada", Locale: feishu.LocaleEN, Active: true},
			"ou_guest": {MemberID: "mem_guest", OpenID: "ou_guest", Name: "Guest", Locale: feishu.LocaleZhHans, Active: true},
		},
	}

	conn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:           srv.URL(),
		AppID:             srv.base.AppID(),
		AppSecret:         secrets.NewSecret(srv.base.AppSecret()),
		VerificationToken: "tok_verify_123",
		CardMinInterval:   3 * time.Second,
		Now:               clock.Now,
		AfterFunc:         sched.AfterFunc,
	}, feishu.ConnectorDeps{
		Members:    members,
		AlertAcker: acker,
		Audit:      aud,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	// Mount CardCallbackHandler on a loopback HTTP server so testkit.FakeFeishu.TriggerCardAction calls it!
	cbSrv := httptest.NewServer(conn.Callbacks)
	defer cbSrv.Close()

	ctx := context.Background()

	// Deliver alert card copies to primary (EN) and backup (zh-Hans) and track both copies.
	primaryResp, err := conn.Client.SendCard(ctx, "open_id", "ou_ada",
		feishu.RenderAlertCard(feishu.LocaleEN, conn.Links, alertData), "uuid-alr-primary")
	if err != nil {
		t.Fatalf("SendCard primary: %v", err)
	}
	backupResp, err := conn.Client.SendCard(ctx, "open_id", "ou_backup",
		feishu.RenderAlertCard(feishu.LocaleZhHans, conn.Links, alertData), "uuid-alr-backup")
	if err != nil {
		t.Fatalf("SendCard backup: %v", err)
	}
	conn.Throttler.TrackAlertCard("alr_disk_85", primaryResp.MessageID, feishu.LocaleEN)
	conn.Throttler.TrackAlertCard("alr_disk_85", backupResp.MessageID, feishu.LocaleZhHans)

	// Trigger an in-place count bump on the primary card at t=0 so the 3-second throttle window is active!
	alertData.Count = 2
	alertData.LastSeen = clock.Now()
	if err := conn.Throttler.Schedule(ctx, primaryResp.MessageID,
		feishu.RenderAlertCard(feishu.LocaleEN, conn.Links, alertData), false); err != nil {
		t.Fatalf("initial count-bump Schedule: %v", err)
	}

	// 1. Unauthorized non-admin / non-on-duty user clicks Acknowledge -> refused with zh-Hans toast & audit!
	status, body, err := srv.base.TriggerCardAction(ctx, cbSrv.URL, testkit.FeishuCardAction{
		Token:         "tok_verify_123",
		OpenID:        "ou_guest",
		OpenMessageID: primaryResp.MessageID,
		ActionValue: map[string]any{
			"action":   "alert.ack",
			"alert_id": "alr_disk_85",
		},
	})
	if err != nil {
		t.Fatalf("TriggerCardAction unauthorized: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("expected HTTP 200 toast response for unauthorized click, got %d: %s", status, string(body))
	}
	if !strings.Contains(string(body), "你无权确认此告警") {
		t.Fatalf("expected localized zh-Hans refusal toast, got %s", string(body))
	}
	acker.mu.Lock()
	if acker.alerts["alr_disk_85"].AckedByID != "" {
		t.Fatalf("unauthorized user mutated alert acked_by!")
	}
	acker.mu.Unlock()

	// 2. At t=1s (within 3 s of the primary card's previous PATCH), on-duty Ada presses Acknowledge!
	sched.Advance(1 * time.Second)
	status, body, err = srv.base.TriggerCardAction(ctx, cbSrv.URL, testkit.FeishuCardAction{
		Token:         "tok_verify_123",
		OpenID:        "ou_ada",
		OpenMessageID: primaryResp.MessageID,
		ActionValue: map[string]any{
			"action":   "alert.ack",
			"alert_id": "alr_disk_85",
		},
	})
	if err != nil {
		t.Fatalf("TriggerCardAction authorized: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("expected HTTP 200 on ack callback, got %d: %s", status, string(body))
	}
	var cbResp feishu.CardCallbackResponse
	if err := json.Unmarshal(body, &cbResp); err != nil {
		t.Fatalf("decode callback response: %v", err)
	}
	if cbResp.Toast == nil || cbResp.Toast.Type != "success" || cbResp.Card == nil {
		t.Fatalf("expected success toast and updated card in response, got %+v", cbResp)
	}

	// Verify acked_by is set to Ada.
	acker.mu.Lock()
	gotAlert := acker.alerts["alr_disk_85"]
	acker.mu.Unlock()
	if gotAlert.AckedByID != "mem_ada" {
		t.Fatalf("alert acked_by = %q, want mem_ada", gotAlert.AckedByID)
	}

	// Because backup card had NO prior PATCH, it updated immediately at t=1s.
	// Because primary card HAD a PATCH at t=0, it MUST NOT have been PATCHed a second time yet at t=1s!
	cardsNow := srv.base.SentCards()
	if cardsNow[0].UpdatedCount != 1 {
		t.Fatalf("primary card violated 3s throttle: updated %d times at t=1s (want 1)", cardsNow[0].UpdatedCount)
	}
	if cardsNow[1].UpdatedCount != 1 || !strings.Contains(cardsNow[1].Content, "Ada 于") || strings.Contains(cardsNow[1].Content, `"alert.ack"`) {
		t.Fatalf("backup card should be updated in place to zh-Hans acked state without ack button: %+v", cardsNow[1])
	}

	// Advance 2 more seconds (reaching t=3s): throttler MUST flush the terminal acknowledged card to primary!
	sched.Advance(2 * time.Second)
	cardsAfter := srv.base.SentCards()
	if cardsAfter[0].UpdatedCount != 2 {
		t.Fatalf("expected primary card throttled flush at t=3s (UpdatedCount=2), got %d", cardsAfter[0].UpdatedCount)
	}
	if !strings.Contains(cardsAfter[0].Content, "Acknowledged by Ada") || strings.Contains(cardsAfter[0].Content, `"alert.ack"`) {
		t.Fatalf("primary card not updated to acknowledged state: %s", cardsAfter[0].Content)
	}

	// Verify audit recorded both alert.ack_refused and alert.acked with client=feishu.
	events := aud.Events()
	var sawRefused, sawAcked bool
	for _, ev := range events {
		if ev.Action == "alert.ack_refused" && ev.Actor == "mem_guest" && ev.Details["client"] == "feishu" {
			sawRefused = true
		}
		if ev.Action == "alert.acked" && ev.Actor == "mem_ada" && ev.Details["client"] == "feishu" {
			sawAcked = true
		}
	}
	if !sawRefused || !sawAcked {
		t.Fatalf("missing expected audit entries (refused=%v acked=%v): %+v", sawRefused, sawAcked, events)
	}
}

func TestCardCallbackHandler_SignatureVerificationAndURLChallenge(t *testing.T) {
	t.Parallel()

	encKey := "test-encrypt-key-secret"
	h := feishu.NewCardCallbackHandler(feishu.CardCallbackConfig{
		VerificationToken: "verify-tok",
		EncryptKey:        secrets.NewSecret(encKey),
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	payload := []byte(`{"type":"url_verification","challenge":"chal_xyz","token":"verify-tok"}`)

	// Missing signature -> 401.
	resp, err := http.Post(srv.URL, "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST missing sig: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without signature, got %d", resp.StatusCode)
	}

	// Valid SHA-256 X-Lark-Signature -> 200 with challenge echo.
	req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Lark-Request-Timestamp", "1700000000")
	req.Header.Set("X-Lark-Request-Nonce", "nonce_1")
	req.Header.Set("X-Lark-Signature", feishu.ComputeCallbackSignature("1700000000", "nonce_1", encKey, payload))

	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST valid sig: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid signature, got %d", resp.StatusCode)
	}
	var out feishu.CardCallbackResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode challenge response: %v", err)
	}
	if out.Challenge != "chal_xyz" {
		t.Fatalf("challenge = %q, want chal_xyz", out.Challenge)
	}
}

func TestAlertCardAckCallback_OverWebSocketLongConnection(t *testing.T) {
	t.Parallel()

	clock := testkit.NewClock(time.Date(2026, 12, 13, 15, 30, 0, 0, time.UTC))
	srv := newFeishuTestServer(t, clock)

	alertData := feishu.AlertCardData{
		AlertID:      "alr_ws_ack",
		Kind:         "node_offline",
		Severity:     "warning",
		Subject:      "Node lin-mac offline > 5 min",
		Source:       "nodes",
		FirstSeen:    clock.Now(),
		LastSeen:     clock.Now(),
		Count:        1,
		RoutedToName: "Ada",
	}
	acker := &stubAlertAcker{
		allowed: map[string]bool{"mem_ada": true},
		alerts:  map[string]feishu.AlertCardData{"alr_ws_ack": alertData},
		now:     clock.Now,
	}
	conn, err := feishu.NewConnector(feishu.ConnectorConfig{
		APIBase:          srv.URL(),
		AppID:            srv.base.AppID(),
		AppSecret:        secrets.NewSecret(srv.base.AppSecret()),
		ReconnectInitial: 5 * time.Millisecond,
		ReconnectMax:     50 * time.Millisecond,
		Now:              clock.Now,
	}, feishu.ConnectorDeps{
		Members: &stubMembers{
			byOpenID: map[string]feishu.MemberIdentity{
				"ou_ada": {MemberID: "mem_ada", OpenID: "ou_ada", Name: "Ada", Locale: feishu.LocaleEN, Active: true},
			},
		},
		AlertAcker: acker,
	})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- conn.Consumer.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	srv.WaitWSConnected(3 * time.Second)

	sent, err := conn.Client.SendCard(ctx, "open_id", "ou_ada",
		feishu.RenderAlertCard(feishu.LocaleEN, conn.Links, alertData), "uuid-ws-alr")
	if err != nil {
		t.Fatalf("SendCard: %v", err)
	}

	// Deliver card.action.trigger over the WebSocket long connection.
	srv.PushWSEvent(map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_id":   "evt_ws_card_ack_1",
			"event_type": "card.action.trigger",
		},
		"event": map[string]any{
			"operator": map[string]any{"open_id": "ou_ada"},
			"action": map[string]any{
				"tag":   "button",
				"value": map[string]any{"action": "alert.ack", "alert_id": "alr_ws_ack"},
			},
			"context": map[string]any{"open_message_id": sent.MessageID},
		},
	})
	ack := srv.WaitAck(3 * time.Second)
	if ack.Type != "ack" || ack.EventID != "evt_ws_card_ack_1" {
		t.Fatalf("unexpected WS ack: %+v", ack)
	}
	acker.mu.Lock()
	gotBy := acker.alerts["alr_ws_ack"].AckedByID
	acker.mu.Unlock()
	if gotBy != "mem_ada" {
		t.Fatalf("alert acked_by via WS = %q, want mem_ada", gotBy)
	}
	cards := srv.base.SentCards()
	if len(cards) != 1 || cards[0].UpdatedCount < 1 || !strings.Contains(cards[0].Content, "Acknowledged by Ada") {
		t.Fatalf("expected alert card updated in place via WS callback, got %+v", cards)
	}
}
