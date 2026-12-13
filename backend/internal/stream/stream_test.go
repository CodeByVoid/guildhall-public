package stream

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func TestSubprotocolRequired(t *testing.T) {
	v := newStaticVerifier()
	ts := newTestServer(t, Config{
		BootID:   "boot_01",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Verifier: v,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, ts.wsURL, &websocket.DialOptions{
		Subprotocols: []string{"wrong.v0"},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.CloseNow() }()

	_, _, err = c.Read(ctx)
	if got := websocket.CloseStatus(err); got != CloseBadProtocol {
		t.Fatalf("close code = %d, want %d (err=%v)", got, CloseBadProtocol, err)
	}
}

func TestHelloAuthWelcomeAndCloseCodes(t *testing.T) {
	v := newStaticVerifier()
	v.add("tok_ok", identity.Session{
		MemberID:     "mem_alice",
		DeviceID:     "dev_alice_mac",
		RolesVersion: 1,
		ClientKind:   identity.ClientKindMacOS,
	})
	v.fail("tok_revoked", identity.ErrDeviceRevoked)
	v.fail("tok_deactivated", identity.ErrMemberDeactivated)

	ts := newTestServer(t, Config{
		BootID:   "boot_test_42",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Verifier: v,
		InitialHubStatus: &v1.HubStatus{
			Profile: &v1.HubProfile{
				Name:        v1.ProfileName_PROFILE_NAME_LEAN,
				DisplayName: "8 GB baseline",
				DisplayKey:  "hub.profile.chip.lean",
			},
		},
	})

	// 1. Binary protobuf Hello -> Welcome.
	cBin := dialWS(t, ts.wsURL)
	w := cBin.hello("tok_ok", "dev_alice_mac")
	if w.GetBootId() != "boot_test_42" {
		t.Fatalf("boot_id = %q, want boot_test_42", w.GetBootId())
	}
	if w.GetProtocolVersion() != ProtocolVersion {
		t.Fatalf("protocol_version = %d, want %d", w.GetProtocolVersion(), ProtocolVersion)
	}
	if w.GetServerTime() <= 0 {
		t.Fatalf("server_time = %d, want > 0", w.GetServerTime())
	}
	if len(w.GetCapabilities()) == 0 {
		t.Fatalf("expected non-empty capabilities")
	}
	if w.GetHubStatus() == nil || w.GetHubStatus().GetProfile().GetDisplayName() != "8 GB baseline" {
		t.Fatalf("expected initial HubStatus in Welcome, got %+v", w.GetHubStatus())
	}
	_ = cBin.conn.Close(websocket.StatusNormalClosure, "bye")

	// 2. JSON text Hello -> Welcome.
	cJSON := dialWS(t, ts.wsURL)
	cJSON.useJSON = true
	wJSON := cJSON.hello("tok_ok", "dev_alice_mac")
	if wJSON.GetBootId() != "boot_test_42" {
		t.Fatalf("JSON welcome boot_id = %q, want boot_test_42", wJSON.GetBootId())
	}
	_ = cJSON.conn.Close(websocket.StatusNormalClosure, "bye")

	// 3. Invalid token -> StreamError(unauthenticated/token_expired) + 4001.
	cBad := dialWS(t, ts.wsURL)
	cBad.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Hello{Hello: &v1.Hello{
		AccessToken: "tok_bad", DeviceId: "dev_x", ProtocolVersion: ProtocolVersion,
	}}})
	errFrame := cBad.readFrame(3 * time.Second).GetError()
	if errFrame == nil || errFrame.GetCode() != "unauthenticated" || errFrame.GetReason() != "token_expired" {
		t.Fatalf("expected unauthenticated/token_expired, got %+v", errFrame)
	}
	if code := cBad.readClose(3 * time.Second); code != CloseUnauthenticated {
		t.Fatalf("close code = %d, want %d", code, CloseUnauthenticated)
	}

	// 4. Revoked device -> StreamError(unauthenticated/device_revoked) + 4003.
	cRev := dialWS(t, ts.wsURL)
	cRev.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Hello{Hello: &v1.Hello{
		AccessToken: "tok_revoked", DeviceId: "dev_rev", ProtocolVersion: ProtocolVersion,
	}}})
	errFrame = cRev.readFrame(3 * time.Second).GetError()
	if errFrame == nil || errFrame.GetCode() != "unauthenticated" || errFrame.GetReason() != "device_revoked" {
		t.Fatalf("expected unauthenticated/device_revoked, got %+v", errFrame)
	}
	if code := cRev.readClose(3 * time.Second); code != CloseDeviceRevoked {
		t.Fatalf("close code = %d, want %d", code, CloseDeviceRevoked)
	}

	// 5. Deactivated member -> StreamError(permission_denied/member_deactivated) + 4003.
	cDeact := dialWS(t, ts.wsURL)
	cDeact.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Hello{Hello: &v1.Hello{
		AccessToken: "tok_deactivated", DeviceId: "dev_deact", ProtocolVersion: ProtocolVersion,
	}}})
	errFrame = cDeact.readFrame(3 * time.Second).GetError()
	if errFrame == nil || errFrame.GetCode() != "permission_denied" || errFrame.GetReason() != "member_deactivated" {
		t.Fatalf("expected permission_denied/member_deactivated, got %+v", errFrame)
	}
	if code := cDeact.readClose(3 * time.Second); code != CloseDeviceRevoked {
		t.Fatalf("close code = %d, want %d", code, CloseDeviceRevoked)
	}

	// 6. Unsupported protocol version -> failed_precondition/client_too_old + 4009.
	cOld := dialWS(t, ts.wsURL)
	cOld.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Hello{Hello: &v1.Hello{
		AccessToken: "tok_ok", DeviceId: "dev_alice_mac", ProtocolVersion: 99,
	}}})
	errFrame = cOld.readFrame(3 * time.Second).GetError()
	if errFrame == nil || errFrame.GetCode() != "failed_precondition" || errFrame.GetReason() != "client_too_old" {
		t.Fatalf("expected failed_precondition/client_too_old, got %+v", errFrame)
	}
	if code := cOld.readClose(3 * time.Second); code != CloseBadProtocol {
		t.Fatalf("close code = %d, want %d", code, CloseBadProtocol)
	}

	// 7. Non-Hello first frame -> 4001.
	cNoHello := dialWS(t, ts.wsURL)
	cNoHello.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Ping{Ping: &v1.Ping{Nonce: "n1"}}})
	_ = cNoHello.readFrame(3 * time.Second)
	if code := cNoHello.readClose(3 * time.Second); code != CloseUnauthenticated {
		t.Fatalf("close code = %d, want %d", code, CloseUnauthenticated)
	}
}

func TestSameDeviceReplaced4011AndMaxConnections4010(t *testing.T) {
	v := newStaticVerifier()
	v.add("tok_d1", identity.Session{MemberID: "mem_1", DeviceID: "dev_1"})
	v.add("tok_d2", identity.Session{MemberID: "mem_2", DeviceID: "dev_2"})
	v.add("tok_d3", identity.Session{MemberID: "mem_3", DeviceID: "dev_3"})

	ts := newTestServer(t, Config{
		BootID:         "boot_cap",
		Caps:           limits.For(limits.Lean, limits.DiskNormal),
		Verifier:       v,
		MaxConnections: 2,
	})

	c1a := dialWS(t, ts.wsURL)
	c1a.hello("tok_d1", "dev_1")

	c2 := dialWS(t, ts.wsURL)
	c2.hello("tok_d2", "dev_2")

	// Third distinct device exceeds MaxConnections=2 -> 4010.
	c3 := dialWS(t, ts.wsURL)
	c3.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Hello{Hello: &v1.Hello{
		AccessToken: "tok_d3", DeviceId: "dev_3", ProtocolVersion: ProtocolVersion,
	}}})
	errFrame := c3.readFrame(3 * time.Second).GetError()
	if errFrame == nil || errFrame.GetCode() != "unavailable" {
		t.Fatalf("expected unavailable error frame, got %+v", errFrame)
	}
	if code := c3.readClose(3 * time.Second); code != CloseShuttingDown {
		t.Fatalf("max conn close code = %d, want %d", code, CloseShuttingDown)
	}

	// Same device dev_1 reconnecting replaces c1a with 4011 even while at MaxConnections=2.
	c1b := dialWS(t, ts.wsURL)
	c1b.hello("tok_d1", "dev_1")
	if code := c1a.readClose(3 * time.Second); code != CloseReplaced {
		t.Fatalf("replaced socket close code = %d, want %d", code, CloseReplaced)
	}
	// Verify c1b is alive with Ping/Pong.
	pong := c1b.ping("alive")
	if pong.GetNonce() != "alive" {
		t.Fatalf("pong nonce = %q, want alive", pong.GetNonce())
	}
}

func TestRevokeDeviceAndDisconnectMember4003(t *testing.T) {
	v := newStaticVerifier()
	v.add("tok_a1", identity.Session{MemberID: "mem_a", DeviceID: "dev_a1"})
	v.add("tok_a2", identity.Session{MemberID: "mem_a", DeviceID: "dev_a2"})
	v.add("tok_b1", identity.Session{MemberID: "mem_b", DeviceID: "dev_b1"})

	ts := newTestServer(t, Config{
		BootID:   "boot_rev",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Verifier: v,
	})

	ca1 := dialWS(t, ts.wsURL)
	ca1.hello("tok_a1", "dev_a1")
	ca2 := dialWS(t, ts.wsURL)
	ca2.hello("tok_a2", "dev_a2")
	cb1 := dialWS(t, ts.wsURL)
	cb1.hello("tok_b1", "dev_b1")

	// RevokeDevice closes only dev_a1 with 4003.
	if err := ts.hub.RevokeDevice(context.Background(), "dev_a1"); err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	if code := ca1.readClose(3 * time.Second); code != CloseDeviceRevoked {
		t.Fatalf("revoked device close = %d, want %d", code, CloseDeviceRevoked)
	}
	if p := ca2.ping("still-here"); p.GetNonce() != "still-here" {
		t.Fatalf("dev_a2 should stay open")
	}

	// Disconnect(mem_a) closes remaining sockets of mem_a with 4003, leaving mem_b unaffected.
	if err := ts.hub.Disconnect(context.Background(), "mem_a"); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if code := ca2.readClose(3 * time.Second); code != CloseDeviceRevoked {
		t.Fatalf("deactivated member close = %d, want %d", code, CloseDeviceRevoked)
	}
	if p := cb1.ping("b-ok"); p.GetNonce() != "b-ok" {
		t.Fatalf("mem_b should stay open")
	}
}

func TestPingPongAndIdleTimeout(t *testing.T) {
	v := newStaticVerifier()
	v.add("tok_p", identity.Session{MemberID: "mem_p", DeviceID: "dev_p"})

	ts := newTestServer(t, Config{
		BootID:      "boot_ping",
		Caps:        limits.For(limits.Lean, limits.DiskNormal),
		Verifier:    v,
		PingTimeout: 180 * time.Millisecond,
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_p", "dev_p")

	// Keep alive across 3 intervals using Ping/Pong.
	for i := 0; i < 3; i++ {
		time.Sleep(70 * time.Millisecond)
		nonce := "n-" + string(rune('a'+i))
		if got := c.ping(nonce).GetNonce(); got != nonce {
			t.Fatalf("pong nonce = %q, want %q", got, nonce)
		}
	}

	// Now go silent past PingTimeout -> server closes connection.
	if code := c.readClose(2 * time.Second); code != websocket.StatusGoingAway {
		t.Fatalf("idle close code = %d, want %d", code, websocket.StatusGoingAway)
	}
}

type recordingActivitySink struct {
	mu      sync.Mutex
	records []string
}

func (s *recordingActivitySink) RecordActivity(_ context.Context, memberID, deviceID string, focused, hadInput bool) error {
	s.mu.Lock()
	s.records = append(s.records, memberID+":"+deviceID)
	s.mu.Unlock()
	return nil
}

func (s *recordingActivitySink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

func TestPresenceTypingAndActivityRateLimit(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	v := newStaticVerifier()
	v.add("tok_a", identity.Session{MemberID: "mem_a", DeviceID: "dev_a"})
	v.add("tok_b", identity.Session{MemberID: "mem_b", DeviceID: "dev_b"})

	act := &recordingActivitySink{}
	ts := newTestServer(t, Config{
		BootID:              "boot_pres",
		Caps:                limits.For(limits.Lean, limits.DiskNormal),
		Verifier:            v,
		Activity:            act,
		Now:                 clk.Now,
		PresenceTTL:         120 * time.Millisecond,
		TypingTTL:           100 * time.Millisecond,
		ActivityMinInterval: 60 * time.Second,
	})

	ca := dialWS(t, ts.wsURL)
	ca.hello("tok_a", "dev_a")
	ca.subscribe("thread:thr_1", 0)
	_ = ca.readFrame(2 * time.Second) // Snapshot

	cb := dialWS(t, ts.wsURL)
	cb.hello("tok_b", "dev_b")
	cb.subscribe("thread:thr_1", 0)
	_ = cb.readFrame(2 * time.Second) // Snapshot

	// Alice reports presence FOCUSED -> both Alice and Bob see PresenceUpdate.
	ca.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Presence{Presence: &v1.Presence{
		ThreadId: "thr_1",
		State:    v1.PresenceState_PRESENCE_STATE_FOCUSED,
	}}})
	pu := cb.readFrame(2 * time.Second).GetPresenceUpdate()
	if pu == nil || pu.GetThreadId() != "thr_1" || len(pu.GetMembers()) != 1 ||
		pu.GetMembers()[0].GetMemberId() != "mem_a" || pu.GetMembers()[0].GetState() != v1.PresenceState_PRESENCE_STATE_FOCUSED {
		t.Fatalf("unexpected PresenceUpdate: %+v", pu)
	}
	_ = ca.readFrame(2 * time.Second) // Alice also receives PresenceUpdate

	// Alice types -> Bob receives TypingUpdate.
	ca.send(&v1.ClientFrame{Frame: &v1.ClientFrame_Typing{Typing: &v1.Typing{ThreadId: "thr_1"}}})
	tu := cb.readFrame(2 * time.Second).GetTypingUpdate()
	if tu == nil || tu.GetThreadId() != "thr_1" || tu.GetMemberId() != "mem_a" {
		t.Fatalf("unexpected TypingUpdate: %+v", tu)
	}

	// Advance clock past PresenceTTL -> sweeper expires Alice and broadcasts empty PresenceUpdate.
	clk.Advance(200 * time.Millisecond)
	pu2 := cb.readFrame(2 * time.Second).GetPresenceUpdate()
	if pu2 == nil || len(pu2.GetMembers()) != 0 {
		t.Fatalf("expected empty PresenceUpdate after TTL expiry, got %+v", pu2)
	}
	pu2a := ca.readFrame(2 * time.Second).GetPresenceUpdate()
	if pu2a == nil || len(pu2a.GetMembers()) != 0 {
		t.Fatalf("expected Alice to receive empty PresenceUpdate after TTL expiry, got %+v", pu2a)
	}

	// ActivityPing rate limited to once per 60 s per device.
	for i := 0; i < 4; i++ {
		ca.send(&v1.ClientFrame{Frame: &v1.ClientFrame_ActivityPing{ActivityPing: &v1.ActivityPing{
			Focused: true, HadInputLast_5Min: true,
		}}})
	}
	ca.ping("sync-act-1")
	if got := act.count(); got != 1 {
		t.Fatalf("activity count before 60s = %d, want 1", got)
	}
	clk.Advance(61 * time.Second)
	ca.send(&v1.ClientFrame{Frame: &v1.ClientFrame_ActivityPing{ActivityPing: &v1.ActivityPing{
		Focused: true, HadInputLast_5Min: true,
	}}})
	ca.ping("sync-act-2")
	if got := act.count(); got != 2 {
		t.Fatalf("activity count after 61s = %d, want 2", got)
	}
}

func TestCoalescing50msAndTurnEndedFlushOrder(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	v := newStaticVerifier()
	v.add("tok_u", identity.Session{MemberID: "mem_u", DeviceID: "dev_u"})

	ts := newTestServer(t, Config{
		BootID:         "boot_coal",
		Caps:           limits.For(limits.Lean, limits.DiskNormal),
		Store:          st,
		Verifier:       v,
		CoalesceWindow: 50 * time.Millisecond,
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_u", "dev_u")
	c.subscribe("thread:thr_c1", 0)
	snapFrame := c.readFrame(3 * time.Second)
	state := reducers.ReduceThread(reducers.NewThreadState("thread:thr_c1"), snapFrame)

	// Start turn (non-coalesced, delivered immediately).
	mustAppendEvent(t, st, "thread:thr_c1", "turn.started", &v1.TurnPayload{
		Turn: &v1.Turn{Id: "trn_1", ThreadId: "thr_c1", State: v1.TurnState_TURN_STATE_RUNNING},
	})
	fTurnStart := c.readFrame(2 * time.Second)
	if fTurnStart.GetEvent() == nil || fTurnStart.GetEvent().GetType() != "turn.started" {
		t.Fatalf("expected turn.started Event, got %+v", fTurnStart)
	}
	state = reducers.ReduceThread(state, fTurnStart)

	// Append 6 deltas + 2 terminal outputs inside a single Store transaction -> coalesced into one Batch!
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		chunks := []string{"Hello", ", ", "Guild", " ", "Hall", "!"}
		for _, ch := range chunks {
			raw, err := EncodePayload("agent.text.delta", &v1.AgentText{
				TurnId: "trn_1", ItemId: "itm_1", Text: ch,
			}, "")
			if err != nil {
				return err
			}
			if _, err := w.AppendEvent(context.Background(), "thread:thr_c1", "agent.text.delta", raw); err != nil {
				return err
			}
		}
		for _, out := range []string{"line1\n", "line2\n"} {
			raw, err := EncodePayload("agent.terminal.output", &v1.AgentTerminalOutput{
				TurnId: "trn_1", CallId: "call_1", Data: []byte(out),
			}, "")
			if err != nil {
				return err
			}
			if _, err := w.AppendEvent(context.Background(), "thread:thr_c1", "agent.terminal.output", raw); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("append deltas: %v", err)
	}

	batchFrame := c.readFrame(2 * time.Second)
	if batchFrame.GetBatch() == nil {
		t.Fatalf("expected coalesced Batch frame, got %T", batchFrame.GetFrame())
	}
	if got := len(batchFrame.GetBatch().GetEvents()); got != 8 {
		t.Fatalf("coalesced Batch len = %d, want 8", got)
	}
	for i, ev := range batchFrame.GetBatch().GetEvents() {
		wantSeq := int64(2 + i)
		if ev.GetSeq() != wantSeq {
			t.Fatalf("batch[%d].seq = %d, want %d", i, ev.GetSeq(), wantSeq)
		}
	}
	state = reducers.ReduceThread(state, batchFrame)

	// Now send 2 more deltas immediately followed by turn.ended (within <5ms, before the 50ms timer).
	// The coalescer MUST flush the 2 deltas BEFORE turn.ended!
	err = st.Tx(context.Background(), func(w *store.Writer) error {
		for _, ch := range []string{" end", "."} {
			raw, err := EncodePayload("agent.text.delta", &v1.AgentText{
				TurnId: "trn_1", ItemId: "itm_1", Text: ch,
			}, "")
			if err != nil {
				return err
			}
			if _, err := w.AppendEvent(context.Background(), "thread:thr_c1", "agent.text.delta", raw); err != nil {
				return err
			}
		}
		rawEnd, err := EncodePayload("turn.ended", &v1.TurnPayload{
			Turn: &v1.Turn{Id: "trn_1", ThreadId: "thr_c1", State: v1.TurnState_TURN_STATE_COMPLETED},
		}, "")
		if err != nil {
			return err
		}
		_, err = w.AppendEvent(context.Background(), "thread:thr_c1", "turn.ended", rawEnd)
		return err
	})
	if err != nil {
		t.Fatalf("append tail + turn.ended: %v", err)
	}

	fFlush := c.readFrame(2 * time.Second)
	if fFlush.GetBatch() == nil || len(fFlush.GetBatch().GetEvents()) != 2 {
		t.Fatalf("expected flushed Batch(2) before turn.ended, got %+v", fFlush)
	}
	fEnd := c.readFrame(2 * time.Second)
	if fEnd.GetEvent() == nil || fEnd.GetEvent().GetType() != "turn.ended" {
		t.Fatalf("expected turn.ended Event after flushed Batch, got %+v", fEnd)
	}

	state = reducers.ReduceThread(state, fFlush)
	if len(state.StreamingItems) != 1 || state.StreamingItems[0].Text != "Hello, Guild Hall! end." {
		t.Fatalf("unexpected streaming text before turn.ended: %+v", state.StreamingItems)
	}
	state = reducers.ReduceThread(state, fEnd)

	if state.LastSeq != 12 || state.NeedsResync {
		t.Fatalf("reducer state: LastSeq=%d NeedsResync=%v outcome=%s", state.LastSeq, state.NeedsResync, state.LastOutcome)
	}
	if state.LastTurn == nil || state.LastTurn.State != "TURN_STATE_COMPLETED" {
		t.Fatalf("expected completed LastTurn after turn.ended, got %+v", state.LastTurn)
	}
}

func TestPublisherAndMetricsIntegration(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_m", Profile: "lean", Version: "0.1.0"})
	rm, err := NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("NewRegistryMetrics: %v", err)
	}
	v := newStaticVerifier()
	v.add("tok_admin", identity.Session{MemberID: "mem_admin", DeviceID: "dev_admin"})

	ts := newTestServer(t, Config{
		BootID:   "boot_m",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Store:    st,
		Verifier: v,
		Metrics:  rm,
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_admin", "dev_admin")
	c.subscribe("hub", 0)
	hubState := reducers.ReduceHub(reducers.NewHubState(), c.readFrame(2*time.Second))

	// Publish via profile.Publisher interface with profile.HubProfile struct.
	var profPub profile.Publisher = ts.hub
	if err := profPub.Publish(context.Background(), profile.Topic, profile.EventProfile, profile.HubProfile{
		Name:        limits.Lean,
		DisplayName: "8 GB baseline",
		DisplayKey:  "hub.profile.chip.lean",
		DiskClass:   limits.DiskNormal,
		MemoryBytes: 8 << 30,
		AutoName:    limits.Lean,
	}); err != nil {
		t.Fatalf("profile.Publisher.Publish: %v", err)
	}

	// Publish via mempressure map payload shape.
	if err := ts.hub.Publish(context.Background(), "hub", "hub.guard", map[string]any{
		"guard":  "memory",
		"level":  "warn",
		"detail": "swap_high",
	}); err != nil {
		t.Fatalf("hub.guard publish: %v", err)
	}

	// Publish via identity.RoleGrant struct.
	if err := ts.hub.Publish(context.Background(), "hub", "role.granted", identity.RoleGrant{
		MemberID:  "mem_bob",
		Role:      identity.RoleReleaseManager,
		Scope:     identity.ScopeAll,
		GrantedBy: "mem_admin",
		GrantedAt: time.Now().UnixMilli(),
		Reason:    "release duty",
		GrantID:   identity.FormatGrantID("mem_bob", identity.RoleReleaseManager, identity.ScopeAll),
	}); err != nil {
		t.Fatalf("role.granted publish: %v", err)
	}

	for i := 0; i < 3; i++ {
		f := c.readFrame(2 * time.Second)
		hubState = reducers.ReduceHub(hubState, f)
	}
	if hubState.LastSeq != 3 || hubState.NeedsResync {
		t.Fatalf("hubState LastSeq=%d NeedsResync=%v", hubState.LastSeq, hubState.NeedsResync)
	}
	if hubState.Guards["memory"].Level != "warn" {
		t.Fatalf("hub.guard not decoded cleanly: %+v", hubState.Guards)
	}
	if len(hubState.Roles) != 1 || hubState.Roles[0].Role != "ROLE_RELEASE_MANAGER" {
		t.Fatalf("role.granted not decoded cleanly: %+v", hubState.Roles)
	}

	// Render Prometheus exposition and check key stream metrics.
	// The client may read the 3rd WebSocket frame before the server writeLoop finishes
	// recording post-write counters/histograms, so poll briefly for the final update.
	wants := []string{
		"guildhall_stream_connections 1",
		"guildhall_stream_subscriptions 1",
		"guildhall_stream_events_published_total 3",
		`guildhall_stream_frames_total{type="event"} 3`,
		`guildhall_stream_admin_events_total{type="hub.profile"} 1`,
		`guildhall_stream_admin_events_total{type="hub.guard"} 1`,
		"guildhall_stream_fanout_seconds_count 3",
		"guildhall_stream_bytes_total ",
	}
	deadline := time.Now().Add(2 * time.Second)
	var out string
	for {
		var sb strings.Builder
		if err := reg.WriteText(&sb); err != nil {
			t.Fatalf("reg.WriteText: %v", err)
		}
		out = sb.String()
		allFound := true
		for _, want := range wants {
			if !strings.Contains(out, want) {
				allFound = false
				break
			}
		}
		if allFound || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output missing %q\n--- full output ---\n%s", want, out)
		}
	}
}
