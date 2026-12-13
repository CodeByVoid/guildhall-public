package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func startTestHub(t *testing.T, cfg Config) *FakeHub {
	t.Helper()
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	if cfg.StateDir == "" {
		cfg.StateDir = t.TempDir()
	}
	hub, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Start(%+v): %v", cfg, err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := hub.Close(shutCtx); err != nil {
			t.Errorf("Close(%s): %v", cfg.Scenario, err)
		}
	})
	return hub
}

type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (b *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cp := req.Clone(req.Context())
	if b.token != "" {
		cp.Header.Set("Authorization", "Bearer "+b.token)
	}
	base := b.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cp)
}

func newRPCClient(baseURL, token string) (*connect.Client, *http.Client) {
	tr := &http.Transport{}
	hc := &http.Client{
		Transport: &bearerTransport{token: token, base: tr},
		Timeout:   10 * time.Second,
	}
	cc := connect.NewClient(connecthttp.NewTransport(hc, baseURL+"/rpc"))
	return cc, hc
}

func wsWriteFrame(t *testing.T, ctx context.Context, ws *websocket.Conn, cf *v1.ClientFrame) {
	t.Helper()
	raw, err := proto.Marshal(cf)
	if err != nil {
		t.Fatalf("marshal ClientFrame: %v", err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("ws write ClientFrame: %v", err)
	}
}

func wsReadFrame(t *testing.T, ctx context.Context, ws *websocket.Conn) *v1.ServerFrame {
	t.Helper()
	_, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("ws read ServerFrame: %v", err)
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil {
		t.Fatalf("unmarshal ServerFrame: %v", err)
	}
	return &sf
}

// TestWP024Acceptance_BusyThreadWebSocketStreaming verifies the primary WP-024 acceptance gate:
// fakehub --scenario busy-thread --profile lean serves a real WebSocket client on /stream
// (`guildhall.v1`), delivers Welcome (with 8 GB baseline profile chip) + Snapshot + live scripted
// events (`agent.text.delta`, `agent.tool.*`, `agent.text.final`, `turn.ended`), and passes the
// reference Thread reducer with zero gaps.
func TestWP024Acceptance_BusyThreadWebSocketStreaming(t *testing.T) {
	hub := startTestHub(t, Config{
		Scenario: "busy-thread",
		Profile:  "lean",
	})
	info := hub.DevInfo()

	// 1. Check /healthz and /dev/info.
	resp, err := http.Get(hub.URL() + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	devResp, err := http.Get(hub.URL() + "/dev/info")
	if err != nil || devResp.StatusCode != http.StatusOK {
		t.Fatalf("/dev/info failed: resp=%v err=%v", devResp, err)
	}
	var fetched DevInfo
	if err := json.NewDecoder(devResp.Body).Decode(&fetched); err != nil {
		t.Fatalf("decode /dev/info: %v", err)
	}
	_ = devResp.Body.Close()
	if fetched.Scenario != "busy-thread" || fetched.Profile != "lean" || fetched.ProfileDisplayName != "8 GB baseline" {
		t.Fatalf("unexpected /dev/info: %+v", fetched)
	}

	// 2. Connect real WebSocket client on /stream (subprotocol guildhall.v1).
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ws, _, err := websocket.Dial(ctx, info.StreamURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("websocket.Dial(%s): %v", info.StreamURL, err)
	}
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "test done") }()

	wsWriteFrame(t, ctx, ws, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				AccessToken:     info.Tokens["owner"],
				DeviceId:        info.DeviceIDs["owner"],
				AppVersion:      "0.1.0-test",
				ProtocolVersion: 1,
				Language:        "en",
			},
		},
	})

	welFrame := wsReadFrame(t, ctx, ws)
	wel := welFrame.GetWelcome()
	if wel == nil {
		t.Fatalf("expected Welcome frame, got %T (%+v)", welFrame.GetFrame(), welFrame.GetError())
	}
	if wel.GetHubStatus().GetProfile().GetName() != v1.ProfileName_PROFILE_NAME_LEAN ||
		wel.GetHubStatus().GetProfile().GetDisplayName() != "8 GB baseline" ||
		wel.GetHubStatus().GetProfile().GetDisplayKey() != "hub.profile.chip.lean" {
		t.Fatalf("unexpected Welcome profile: %+v", wel.GetHubStatus().GetProfile())
	}

	topic := "thread:" + info.ThreadID
	wsWriteFrame(t, ctx, ws, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{Topic: topic, FromSeq: 0},
		},
	})

	state := reducers.NewThreadState(topic)
	seenTypes := map[string]int{}
	sawSnapshot := false
	sawTurnEnded := false

	for !sawTurnEnded {
		sf := wsReadFrame(t, ctx, ws)
		switch f := sf.GetFrame().(type) {
		case *v1.ServerFrame_Snapshot:
			sawSnapshot = true
			state = reducers.ReduceThread(state, sf)
		case *v1.ServerFrame_Event:
			seenTypes[f.Event.GetType()]++
			state = reducers.ReduceThread(state, sf)
			if f.Event.GetType() == "turn.ended" {
				sawTurnEnded = true
			}
		case *v1.ServerFrame_Batch:
			for _, ev := range f.Batch.GetEvents() {
				seenTypes[ev.GetType()]++
				if ev.GetType() == "turn.ended" {
					sawTurnEnded = true
				}
			}
			state = reducers.ReduceThread(state, sf)
		case *v1.ServerFrame_HubStatus:
			// connection-wide frame; ignore for thread reducer
		default:
			t.Fatalf("unexpected frame type %T", sf.GetFrame())
		}
		if state.NeedsResync {
			t.Fatalf("thread reducer requested resync (gap/error): %+v", state.BaseState)
		}
	}

	if !sawSnapshot {
		t.Fatal("never received initial ThreadSnapshot")
	}
	for _, wantType := range []string{"message.added", "turn.started", "agent.tool.started", "agent.tool.ended", "agent.text.delta", "agent.text.final", "turn.ended"} {
		if seenTypes[wantType] == 0 {
			t.Errorf("missing expected live event %q (saw=%v)", wantType, seenTypes)
		}
	}

	// Verify AdminService.GetHubProfile matches limits.For(limits.Lean, ...).
	cc, hc := newRPCClient(hub.URL(), info.Tokens["owner"])
	defer hc.CloseIdleConnections()
	adminClient := guildhallv1connect.NewAdminServiceClient(cc)
	profResp, err := adminClient.GetHubProfile(ctx, &v1.GetHubProfileRequest{})
	if err != nil {
		t.Fatalf("GetHubProfile: %v", err)
	}
	wantCaps := limits.For(limits.Lean, limits.DiskNormal)
	if profResp.GetProfile().GetDisplayName() != wantCaps.DisplayName() {
		t.Fatalf("GetHubProfile display = %q, want %q", profResp.GetProfile().GetDisplayName(), wantCaps.DisplayName())
	}
}

// TestWP024Acceptance_AllScenariosLoadServeAndShutDownCleanly loops over EVERY scenario in
// AllScenarios(), proves each loads, starts, serves /healthz, /rpc/, and /stream, and shuts down
// cleanly with zero goroutine leaks.
func TestWP024Acceptance_AllScenariosLoadServeAndShutDownCleanly(t *testing.T) {
	// Warm up & settle baseline goroutines.
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	runtime.GC()
	time.Sleep(30 * time.Millisecond)
	baseGoroutines := runtime.NumGoroutine()

	scenarios := AllScenarios()
	if len(scenarios) < 21 {
		t.Fatalf("expected at least 21 scenarios (v5+v6), got %d", len(scenarios))
	}

	for _, sc := range scenarios {
		sc := sc
		t.Run(sc.Name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()

			cfg := Config{
				Scenario: sc.Name,
				Profile:  "lean",
				Addr:     "127.0.0.1:0",
				StateDir: t.TempDir(),
			}
			if sc.Name == "slow" {
				cfg.RPCDelay = 25 * time.Millisecond
			}
			hub, err := Start(ctx, cfg)
			if err != nil {
				t.Fatalf("Start(%s): %v", sc.Name, err)
			}
			defer func() {
				shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer shutCancel()
				if err := hub.Close(shutCtx); err != nil {
					t.Fatalf("Close(%s): %v", sc.Name, err)
				}
			}()

			info := hub.DevInfo()
			if info.Scenario != sc.Name {
				t.Fatalf("DevInfo.Scenario = %q, want %q", info.Scenario, sc.Name)
			}

			// 1. /healthz
			hcRaw := &http.Client{Transport: &http.Transport{}}
			defer hcRaw.CloseIdleConnections()
			hResp, err := hcRaw.Get(hub.URL() + "/healthz")
			if err != nil {
				t.Fatalf("/healthz error: %v", err)
			}
			_ = hResp.Body.Close()
			if sc.Name == "hub-unreachable" {
				if hResp.StatusCode != http.StatusServiceUnavailable {
					t.Fatalf("hub-unreachable /healthz = %d, want 503", hResp.StatusCode)
				}
			} else if hResp.StatusCode != http.StatusOK {
				t.Fatalf("%s /healthz = %d, want 200", sc.Name, hResp.StatusCode)
			}

			// 2. /rpc/ (MeService.GetMe — exempt from privacy gate so it works in privacy-new-version too!)
			cc, hc := newRPCClient(hub.URL(), info.Tokens["owner"])
			defer hc.CloseIdleConnections()
			meClient := guildhallv1connect.NewMeServiceClient(cc)
			meResp, meErr := meClient.GetMe(ctx, &v1.GetMeRequest{})
			if sc.Name == "hub-unreachable" {
				if meErr == nil || connect.CodeOf(meErr) != connect.CodeUnavailable {
					t.Fatalf("hub-unreachable GetMe err = %v, want CodeUnavailable", meErr)
				}
			} else {
				if meErr != nil {
					t.Fatalf("%s GetMe error: %v", sc.Name, meErr)
				}
				if meResp.GetMember().GetId() != SeedOwnerID {
					t.Fatalf("%s GetMe member = %q, want %q", sc.Name, meResp.GetMember().GetId(), SeedOwnerID)
				}
			}

			// 3. /stream WebSocket handshake (`guildhall.v1`)
			wsDialClient := &http.Client{Transport: &http.Transport{}}
			defer wsDialClient.CloseIdleConnections()
			ws, _, err := websocket.Dial(ctx, info.StreamURL, &websocket.DialOptions{
				Subprotocols: []string{stream.Subprotocol},
				HTTPClient:   wsDialClient,
			})
			if err != nil {
				t.Fatalf("%s websocket dial: %v", sc.Name, err)
			}
			defer func() { _ = ws.Close(websocket.StatusNormalClosure, "done") }()
			if sc.Name == "hub-unreachable" {
				sf := wsReadFrame(t, ctx, ws)
				if sf.GetError() == nil || sf.GetError().GetCode() != "unavailable" {
					t.Fatalf("hub-unreachable stream frame = %+v, want StreamError(unavailable)", sf)
				}
			} else {
				wsWriteFrame(t, ctx, ws, &v1.ClientFrame{
					Frame: &v1.ClientFrame_Hello{
						Hello: &v1.Hello{
							AccessToken:     info.Tokens["owner"],
							DeviceId:        info.DeviceIDs["owner"],
							AppVersion:      "0.1.0-test",
							ProtocolVersion: 1,
						},
					},
				})
				sf := wsReadFrame(t, ctx, ws)
				if sf.GetWelcome() == nil {
					t.Fatalf("%s expected Welcome on /stream, got %T (%+v)", sc.Name, sf.GetFrame(), sf.GetError())
				}
			}
		})
	}

	// Verify zero goroutine leaks across all 24 full start/serve/close cycles.
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseGoroutines+4 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	afterGoroutines := runtime.NumGoroutine()
	if afterGoroutines > baseGoroutines+6 {
		t.Fatalf("goroutine leak detected after running %d scenarios: before=%d after=%d",
			len(scenarios), baseGoroutines, afterGoroutines)
	}
}

func TestScenario_SteerAndStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Steer scenario
	hubSteer := startTestHub(t, Config{Scenario: "steer", Profile: "lean"})
	infoSteer := hubSteer.DevInfo()
	cc, hc := newRPCClient(hubSteer.URL(), infoSteer.Tokens["owner"])
	defer hc.CloseIdleConnections()
	thrClient := guildhallv1connect.NewThreadServiceClient(cc)

	if _, err := thrClient.SendMessage(ctx, &v1.SendMessageRequest{
		Thread:      infoSteer.ThreadID,
		ClientMsgId: "steer_init_1",
		Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
		Text:        "Start investigating logs",
	}); err != nil {
		t.Fatalf("SendMessage(steer init): %v", err)
	}
	// Wait briefly until FakeHermes has accepted the run.
	waitUntil(t, 2*time.Second, func() bool { return len(hubSteer.Fakes().Hermes.RecordedRuns()) == 1 })

	if _, err := thrClient.SendMessage(ctx, &v1.SendMessageRequest{
		Thread:      infoSteer.ThreadID,
		ClientMsgId: "steer_live_2",
		Mode:        v1.MessageMode_MESSAGE_MODE_STEER,
		Text:        "Focus on Android Gradle failure",
	}); err != nil {
		t.Fatalf("SendMessage(STEER): %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool { return len(hubSteer.Fakes().Hermes.RecordedSteers()) == 1 })
	if got := hubSteer.Fakes().Hermes.RecordedSteers()[0].Text; got != "Focus on Android Gradle failure" {
		t.Fatalf("recorded steer text = %q", got)
	}

	// 2. Stop scenario
	hubStop := startTestHub(t, Config{Scenario: "stop", Profile: "lean"})
	infoStop := hubStop.DevInfo()
	cc2, hc2 := newRPCClient(hubStop.URL(), infoStop.Tokens["owner"])
	defer hc2.CloseIdleConnections()
	thrClient2 := guildhallv1connect.NewThreadServiceClient(cc2)

	if _, err := thrClient2.SendMessage(ctx, &v1.SendMessageRequest{
		Thread:      infoStop.ThreadID,
		ClientMsgId: "stop_init_1",
		Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
		Text:        "Run long task",
	}); err != nil {
		t.Fatalf("SendMessage(stop init): %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool { return len(hubStop.Fakes().Hermes.RecordedRuns()) == 1 })
	if _, err := thrClient2.StopTurn(ctx, &v1.StopTurnRequest{ThreadId: infoStop.ThreadID}); err != nil {
		t.Fatalf("StopTurn: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool { return len(hubStop.Fakes().Hermes.RecordedStops()) == 1 })
}

func TestScenario_QueueOf5AndQueueETA(t *testing.T) {
	ctx := context.Background()

	// 1. queue-of-5
	hub5 := startTestHub(t, Config{Scenario: "queue-of-5", Profile: "lean"})
	cc, hc := newRPCClient(hub5.URL(), hub5.DevInfo().Tokens["owner"])
	defer hc.CloseIdleConnections()
	bqClient := guildhallv1connect.NewBuildServiceClient(cc)
	adminClient := guildhallv1connect.NewAdminServiceClient(cc)

	qResp, err := bqClient.ListQueue(ctx, &v1.ListQueueRequest{})
	if err != nil {
		t.Fatalf("ListQueue(queue-of-5): %v", err)
	}
	if len(qResp.GetJobs()) != 5 {
		t.Fatalf("queue-of-5 jobs = %d, want 5", len(qResp.GetJobs()))
	}
	var sawWindowWait bool
	for _, j := range qResp.GetJobs() {
		if j.GetWaitingReason() == "heavy_window" {
			sawWindowWait = true
		}
	}
	if !sawWindowWait {
		t.Fatal("expected at least one job waiting on heavy_window")
	}
	nodesResp, err := adminClient.ListBuildNodes(ctx, &v1.ListBuildNodesRequest{})
	if err != nil || len(nodesResp.GetNodes()) != 1 {
		t.Fatalf("ListBuildNodes: nodes=%v err=%v", nodesResp.GetNodes(), err)
	}

	// 2. queue-eta: 20 samples/class -> computed eta_at; < 3 samples -> nil eta_at (R48)
	hubETA := startTestHub(t, Config{Scenario: "queue-eta", Profile: "lean"})
	cc2, hc2 := newRPCClient(hubETA.URL(), hubETA.DevInfo().Tokens["owner"])
	defer hc2.CloseIdleConnections()
	bq2 := guildhallv1connect.NewBuildServiceClient(cc2)

	etaResp, err := bq2.ListQueue(ctx, &v1.ListQueueRequest{})
	if err != nil {
		t.Fatalf("ListQueue(queue-eta): %v", err)
	}
	var withETA, withoutETAAlt int
	for _, j := range etaResp.GetJobs() {
		if j.GetState() == v1.JobState_JOB_STATE_QUEUED || j.GetState() == v1.JobState_JOB_STATE_HELD {
			if j.GetProjectId() == SeedProjectID && j.EtaAt != nil {
				withETA++
			}
			if j.GetProjectId() == SeedProjectAltID && j.EtaAt == nil {
				withoutETAAlt++
			}
		}
	}
	if withETA < 3 || withoutETAAlt != 1 {
		t.Fatalf("unexpected ETA counts: withETA=%d (want >=3), withoutETAAlt=%d (want 1)", withETA, withoutETAAlt)
	}
}

func TestScenario_AlertEscalationAndNoRoster(t *testing.T) {
	ctx := context.Background()

	// 1. alert-escalation with FakeClock 10m / 10m / 30m / ack
	hub := startTestHub(t, Config{Scenario: "alert-escalation", Profile: "lean"})
	cc, hc := newRPCClient(hub.URL(), hub.DevInfo().Tokens["owner"])
	defer hc.CloseIdleConnections()
	admin := guildhallv1connect.NewAdminServiceClient(cc)

	findAlert := func(id string) *v1.Alert {
		resp, err := admin.ListAlerts(ctx, &v1.ListAlertsRequest{State: v1.AlertState_ALERT_STATE_ALL})
		if err != nil {
			t.Fatalf("ListAlerts: %v", err)
		}
		for _, a := range resp.GetAlerts() {
			if a.GetId() == id {
				return a
			}
		}
		t.Fatalf("alert %q not found", id)
		return nil
	}

	if a := findAlert("alr_01JFAKE_CRIT_000000001"); a.GetEscalationLevel() != 0 {
		t.Fatalf("initial critical escalation = %d, want 0", a.GetEscalationLevel())
	}

	// +10 min -> critical escalates to level 1 (backup), warning stays at level 0.
	hub.AdvanceClock(10 * time.Minute)
	if a := findAlert("alr_01JFAKE_CRIT_000000001"); a.GetEscalationLevel() != 1 || a.GetRoutedTo().GetMemberId() != SeedMemberID {
		t.Fatalf("after +10m critical = level %d routed=%v, want level 1 backup", a.GetEscalationLevel(), a.GetRoutedTo())
	}
	if a := findAlert("alr_01JFAKE_WARN_000000002"); a.GetEscalationLevel() != 0 {
		t.Fatalf("after +10m warning = level %d, want 0", a.GetEscalationLevel())
	}

	// +10 min (20m total) -> critical escalates to level 2 (all_admins).
	hub.AdvanceClock(10 * time.Minute)
	if a := findAlert("alr_01JFAKE_CRIT_000000001"); a.GetEscalationLevel() != 2 || a.GetRoutedTo().GetMemberId() != "all_admins" {
		t.Fatalf("after +20m critical = level %d routed=%v, want level 2 all_admins", a.GetEscalationLevel(), a.GetRoutedTo())
	}

	// +10 min (30m total) -> warning escalates to level 1 (backup).
	hub.AdvanceClock(10 * time.Minute)
	if a := findAlert("alr_01JFAKE_WARN_000000002"); a.GetEscalationLevel() != 1 {
		t.Fatalf("after +30m warning = level %d, want 1", a.GetEscalationLevel())
	}

	// Acknowledge warning alert and advance +15m -> must NOT escalate further!
	if _, err := admin.AckAlert(ctx, &v1.AckAlertRequest{
		IdempotencyKey: "idem-ack-warn",
		AlertId:        "alr_01JFAKE_WARN_000000002",
	}); err != nil {
		t.Fatalf("AckAlert: %v", err)
	}
	hub.AdvanceClock(15 * time.Minute)
	if a := findAlert("alr_01JFAKE_WARN_000000002"); a.GetState() != v1.AlertState_ALERT_STATE_ACKED || a.GetEscalationLevel() != 1 {
		t.Fatalf("acked warning changed unexpectedly: state=%v level=%d", a.GetState(), a.GetEscalationLevel())
	}

	// Verify FakeFeishu received DM cards for initial + backup + all_admins deliveries.
	if cards := hub.Fakes().Feishu.SentCards(); len(cards) < 6 {
		t.Fatalf("expected >= 6 Feishu alert DM cards across escalations, got %d", len(cards))
	}

	// 2. no-roster scenario
	hubNR := startTestHub(t, Config{Scenario: "no-roster", Profile: "lean"})
	cc2, hc2 := newRPCClient(hubNR.URL(), hubNR.DevInfo().Tokens["owner"])
	defer hc2.CloseIdleConnections()
	admin2 := guildhallv1connect.NewAdminServiceClient(cc2)

	odResp, err := admin2.GetOnDutyNow(ctx, &v1.GetOnDutyNowRequest{})
	if err != nil {
		t.Fatalf("GetOnDutyNow: %v", err)
	}
	if odResp.GetOnDuty().GetRosterConfigured() || odResp.GetOnDuty().GetPrimary() != nil {
		t.Fatalf("no-roster OnDutyNow = %+v, want roster_configured=false & primary=nil", odResp.GetOnDuty())
	}
}

func TestScenario_WindowCustomAndDegradedGuards(t *testing.T) {
	ctx := context.Background()

	// 1. window-custom: 22:00-02:00, zero hardcoded 01:00/05:00
	hubWin := startTestHub(t, Config{Scenario: "window-custom", Profile: "lean"})
	cc, hc := newRPCClient(hubWin.URL(), hubWin.DevInfo().Tokens["owner"])
	defer hc.CloseIdleConnections()
	admin := guildhallv1connect.NewAdminServiceClient(cc)
	settings := guildhallv1connect.NewSettingsServiceClient(cc)

	hsResp, err := admin.GetHubStatus(ctx, &v1.GetHubStatusRequest{})
	if err != nil {
		t.Fatalf("GetHubStatus(window-custom): %v", err)
	}
	win := hsResp.GetStatus().GetWindow()
	if win.GetStart() != "22:00" || win.GetEnd() != "02:00" {
		t.Fatalf("window = %s-%s, want 22:00-02:00", win.GetStart(), win.GetEnd())
	}
	updResp, err := settings.UpdateSettings(ctx, &v1.UpdateSettingsRequest{
		IdempotencyKey:  "idem-win-upd",
		Scope:           v1.SettingScope_SETTING_SCOPE_HUB,
		Key:             "buildq.exclusive_window",
		ValueJson:       `{"enabled":true,"start":"23:00","end":"03:00","days":["mon","tue","wed","thu","fri","sat","sun"],"tz":"hub_local"}`,
		ExpectedVersion: 2,
	})
	if err != nil {
		t.Fatalf("UpdateSettings(window): %v", err)
	}
	if updResp.GetDerivedTimes()["cleanup_nightly"] != "00:30" || updResp.GetDerivedTimes()["restore_drill"] != "03:30" {
		t.Fatalf("unexpected derived times: %v", updResp.GetDerivedTimes())
	}

	// 2. memory-pressure, disk-low, on-battery, queue-paused degraded kinds
	cases := []struct {
		scenario string
		wantKind v1.DegradedKind
	}{
		{"memory-pressure", v1.DegradedKind_DEGRADED_KIND_MEMORY_PRESSURE},
		{"disk-low", v1.DegradedKind_DEGRADED_KIND_DISK_LOW},
		{"on-battery", v1.DegradedKind_DEGRADED_KIND_ON_BATTERY},
		{"queue-paused", v1.DegradedKind_DEGRADED_KIND_QUEUE_PAUSED},
	}
	for _, tc := range cases {
		h := startTestHub(t, Config{Scenario: tc.scenario, Profile: "lean"})
		c, hcl := newRPCClient(h.URL(), h.DevInfo().Tokens["owner"])
		ac := guildhallv1connect.NewAdminServiceClient(c)
		stResp, err := ac.GetHubStatus(ctx, &v1.GetHubStatusRequest{})
		hcl.CloseIdleConnections()
		if err != nil {
			t.Fatalf("%s GetHubStatus: %v", tc.scenario, err)
		}
		found := false
		for _, d := range stResp.GetStatus().GetDegraded() {
			if d.GetKind() == tc.wantKind {
				found = true
			}
		}
		if !found {
			t.Errorf("%s missing degraded kind %v (got=%v)", tc.scenario, tc.wantKind, stResp.GetStatus().GetDegraded())
		}
	}
}

func TestScenario_SlowErrorsPrivacyCrashWallAndV6Workflows(t *testing.T) {
	ctx := context.Background()

	// 1. slow
	hubSlow := startTestHub(t, Config{Scenario: "slow", Profile: "lean", RPCDelay: 80 * time.Millisecond})
	ccSlow, hcSlow := newRPCClient(hubSlow.URL(), hubSlow.DevInfo().Tokens["owner"])
	defer hcSlow.CloseIdleConnections()
	t0 := time.Now()
	if _, err := guildhallv1connect.NewMeServiceClient(ccSlow).GetMe(ctx, &v1.GetMeRequest{}); err != nil {
		t.Fatalf("slow GetMe: %v", err)
	}
	if elapsed := time.Since(t0); elapsed < 75*time.Millisecond {
		t.Fatalf("slow RPC completed too fast (%v < 75ms)", elapsed)
	}

	// 2. errors (AdminService returns canonical unavailable/backend_down while MeService succeeds)
	hubErr := startTestHub(t, Config{Scenario: "errors", Profile: "lean"})
	ccErr, hcErr := newRPCClient(hubErr.URL(), hubErr.DevInfo().Tokens["owner"])
	defer hcErr.CloseIdleConnections()
	if _, err := guildhallv1connect.NewMeServiceClient(ccErr).GetMe(ctx, &v1.GetMeRequest{}); err != nil {
		t.Fatalf("errors GetMe should succeed: %v", err)
	}
	_, adminErr := guildhallv1connect.NewAdminServiceClient(ccErr).GetHubStatus(ctx, &v1.GetHubStatusRequest{})
	if adminErr == nil || connect.CodeOf(adminErr) != connect.CodeUnavailable {
		t.Fatalf("errors GetHubStatus = %v, want CodeUnavailable", adminErr)
	}
	if det, ok := api.ExtractErrorDetail(adminErr); !ok || det.GetReason() != api.ReasonBackendDown {
		t.Fatalf("errors ErrorDetail = %+v (ok=%v), want backend_down", det, ok)
	}

	// 3. privacy-new-version (blocks non-exempt RPCs until AckPrivacyNotice v2)
	hubPriv := startTestHub(t, Config{Scenario: "privacy-new-version", Profile: "lean"})
	ccPriv, hcPriv := newRPCClient(hubPriv.URL(), hubPriv.DevInfo().Tokens["owner"])
	defer hcPriv.CloseIdleConnections()
	projPriv := guildhallv1connect.NewProjectServiceClient(ccPriv)
	mePriv := guildhallv1connect.NewMeServiceClient(ccPriv)

	_, blockedErr := projPriv.ListProjects(ctx, &v1.ListProjectsRequest{})
	if blockedErr == nil || connect.CodeOf(blockedErr) != connect.CodeFailedPrecondition {
		t.Fatalf("expected privacy gate block, got %v", blockedErr)
	}
	if det, ok := api.ExtractErrorDetail(blockedErr); !ok || det.GetReason() != api.ReasonPrivacyAckRequired {
		t.Fatalf("expected privacy_ack_required, got %+v", det)
	}
	if _, err := mePriv.AckPrivacyNotice(ctx, &v1.AckPrivacyNoticeRequest{
		IdempotencyKey: "idem-ack-v2",
		Version:        2,
		Client:         "macos 0.1.0-test",
	}); err != nil {
		t.Fatalf("AckPrivacyNotice(2): %v", err)
	}
	if _, err := projPriv.ListProjects(ctx, &v1.ListProjectsRequest{}); err != nil {
		t.Fatalf("ListProjects after privacy ack failed: %v", err)
	}

	// 4. crash-reports-off
	hubCrash := startTestHub(t, Config{Scenario: "crash-reports-off", Profile: "lean"})
	ccCrash, hcCrash := newRPCClient(hubCrash.URL(), hubCrash.DevInfo().Tokens["owner"])
	defer hcCrash.CloseIdleConnections()
	_, crashErr := guildhallv1connect.NewDiagnosticsServiceClient(ccCrash).SubmitCrashReport(ctx, &v1.SubmitCrashReportRequest{
		IdempotencyKey: "idem-crash-1",
		Platform:       v1.ClientKind_CLIENT_KIND_MACOS,
		AppVersion:     "0.1.0",
		BuildNumber:    "1",
		Kind:           v1.ClientErrorKind_CLIENT_ERROR_KIND_CRASH,
		Stack:          "frame0",
	})
	if det, ok := api.ExtractErrorDetail(crashErr); !ok || det.GetReason() != api.ReasonCrashReportsOff {
		t.Fatalf("expected crash_reports_off, got err=%v det=%+v", crashErr, det)
	}

	// 5. wall-modes (full, summary, ambient + D2 private thread exclusion)
	hubWall := startTestHub(t, Config{Scenario: "wall-modes", Profile: "lean"})
	wallInfo := hubWall.DevInfo()
	for _, tc := range []struct {
		key       string
		wantMode  v1.WallMode
		wantLines bool
	}{
		{"full", v1.WallMode_WALL_MODE_FULL, true},
		{"summary", v1.WallMode_WALL_MODE_SUMMARY, false},
		{"ambient", v1.WallMode_WALL_MODE_AMBIENT, false},
	} {
		wcc, whc := newRPCClient(hubWall.URL(), wallInfo.WallTokens[tc.key])
		wResp, err := guildhallv1connect.NewWallServiceClient(wcc).GetSnapshot(ctx, &v1.WallServiceGetSnapshotRequest{})
		whc.CloseIdleConnections()
		if err != nil {
			t.Fatalf("WallService.GetSnapshot(%s): %v", tc.key, err)
		}
		snap := wResp.GetSnapshot()
		if snap.GetMode() != tc.wantMode {
			t.Fatalf("wall %s mode = %v, want %v", tc.key, snap.GetMode(), tc.wantMode)
		}
		hasLines := false
		for _, th := range snap.GetThreads() {
			if th.GetThreadId() == SeedThreadPrivateID || strings.Contains(th.GetTitle(), "secret") {
				t.Fatalf("D2 violation: private thread leaked on %s wall!", tc.key)
			}
			for _, ln := range th.GetRecent() {
				hasLines = true
				if strings.Contains(ln.GetText(), "CONFIDENTIAL_PRIVATE_NOTE") {
					t.Fatalf("D2 violation: private message text leaked on %s wall!", tc.key)
				}
			}
		}
		if hasLines != tc.wantLines {
			t.Fatalf("wall %s hasLines=%v, want %v", tc.key, hasLines, tc.wantLines)
		}
	}

	// 6. sync-conflict + two-person self_confirm + storage-checks + hub-unreachable toggle
	hubSync := startTestHub(t, Config{Scenario: "sync-conflict", Profile: "lean"})
	ccSync, hcSync := newRPCClient(hubSync.URL(), hubSync.DevInfo().Tokens["owner"])
	defer hcSync.CloseIdleConnections()
	bk := guildhallv1connect.NewBacklogServiceClient(ccSync)
	itemResp, err := bk.GetItem(ctx, &v1.GetItemRequest{Id: SeedBacklogID})
	if err != nil || itemResp.GetItem().GetSyncState() != v1.SyncState_SYNC_STATE_CONFLICT || len(itemResp.GetItem().GetConflicts()) == 0 {
		t.Fatalf("sync-conflict GetItem: resp=%+v err=%v", itemResp, err)
	}
	_, confErr := bk.UpdateItem(ctx, &v1.UpdateItemRequest{
		IdempotencyKey:  "idem-stale-ver",
		Id:              SeedBacklogID,
		ExpectedVersion: 1, // stale (actual is 3)
		PatchJson:       `{"title":"stale"}`,
	})
	if det, ok := api.ExtractErrorDetail(confErr); !ok || det.GetReason() != api.ReasonVersionConflict {
		t.Fatalf("expected version_conflict, got err=%v det=%+v", confErr, det)
	}

	// two-person self_confirm check
	hubTP := startTestHub(t, Config{Scenario: "two-person-pending", Profile: "lean"})
	ccOwner, hcOwner := newRPCClient(hubTP.URL(), hubTP.DevInfo().Tokens["owner"])
	defer hcOwner.CloseIdleConnections()
	_, selfErr := guildhallv1connect.NewAdminServiceClient(ccOwner).ConfirmTwoPersonAction(ctx, &v1.ConfirmTwoPersonActionRequest{
		IdempotencyKey: "idem-self-confirm",
		RequestId:      SeedTwoPersonID1,
	})
	if det, ok := api.ExtractErrorDetail(selfErr); !ok || det.GetReason() != api.ReasonSelfConfirm {
		t.Fatalf("expected self_confirm (ADR 0013), got err=%v det=%+v", selfErr, det)
	}
	ccDev, hcDev := newRPCClient(hubTP.URL(), hubTP.DevInfo().Tokens["dev"])
	defer hcDev.CloseIdleConnections()
	if _, err := guildhallv1connect.NewAdminServiceClient(ccDev).ConfirmTwoPersonAction(ctx, &v1.ConfirmTwoPersonActionRequest{
		IdempotencyKey: "idem-second-confirm",
		RequestId:      SeedTwoPersonID1,
	}); err != nil {
		t.Fatalf("second admin ConfirmTwoPersonAction failed: %v", err)
	}

	// storage-checks: ASC + Play read-only HTTP checks + archive remote checks
	hubSto := startTestHub(t, Config{Scenario: "storage-checks", Profile: "lean"})
	ccSto, hcSto := newRPCClient(hubSto.URL(), hubSto.DevInfo().Tokens["owner"])
	defer hcSto.CloseIdleConnections()
	signClient := guildhallv1connect.NewSigningServiceClient(ccSto)
	chkResp, err := signClient.CheckDeveloperAccount(ctx, &v1.CheckDeveloperAccountRequest{
		IdempotencyKey: "idem-chk-apple",
		Id:             "dva_01JFAKE_APPLE_00000001",
	})
	if err != nil || chkResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("CheckDeveloperAccount(apple): resp=%+v err=%v", chkResp, err)
	}
	if len(hubSto.Fakes().ASC.RecordedRequests()) == 0 {
		t.Fatal("expected CheckDeveloperAccount to hit FakeAppStoreConnect")
	}

	// hub-unreachable dynamic toggle via /dev/hub-unreachable
	hubUnr := startTestHub(t, Config{Scenario: "hub-unreachable", Profile: "lean"})
	togResp, err := http.Post(hubUnr.URL()+"/dev/hub-unreachable", "application/json", bytes.NewReader([]byte(`{"unreachable":false}`)))
	if err != nil || togResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /dev/hub-unreachable failed: resp=%v err=%v", togResp, err)
	}
	_ = togResp.Body.Close()
	okResp, err := http.Get(hubUnr.URL() + "/healthz")
	if err != nil || okResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz after toggle reachable = %v err=%v, want 200", okResp, err)
	}
	_ = okResp.Body.Close()
}

func TestScenario_InterruptedHandoverAndProfiles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. interrupted-thread: Interrupted state, confirmed + uncertain side effects, ResolveSideEffect, Continue.
	hubInt := startTestHub(t, Config{Scenario: "interrupted-thread", Profile: "lean"})
	intInfo := hubInt.DevInfo()
	ccInt, hcInt := newRPCClient(hubInt.URL(), intInfo.Tokens["owner"])
	defer hcInt.CloseIdleConnections()
	thrClient := guildhallv1connect.NewThreadServiceClient(ccInt)

	gtResp, err := thrClient.GetThread(ctx, &v1.GetThreadRequest{ThreadId: SeedThreadInterruptedID})
	if err != nil {
		t.Fatalf("GetThread(interrupted): %v", err)
	}
	if gtResp.GetThread().GetStatus() != v1.ThreadStatus_THREAD_STATUS_INTERRUPTED {
		t.Fatalf("interrupted thread status = %v, want INTERRUPTED", gtResp.GetThread().GetStatus())
	}
	// Subscribe to thread snapshot to verify confirmed + uncertain open side effects are delivered.
	wsInt, _, err := websocket.Dial(ctx, intInfo.StreamURL, &websocket.DialOptions{Subprotocols: []string{stream.Subprotocol}})
	if err != nil {
		t.Fatalf("dial interrupted WS: %v", err)
	}
	defer func() { _ = wsInt.Close(websocket.StatusNormalClosure, "done") }()
	wsWriteFrame(t, ctx, wsInt, &v1.ClientFrame{Frame: &v1.ClientFrame_Hello{Hello: &v1.Hello{
		AccessToken: intInfo.Tokens["owner"], DeviceId: intInfo.DeviceIDs["owner"], ProtocolVersion: 1,
	}}})
	if wel := wsReadFrame(t, ctx, wsInt).GetWelcome(); wel == nil {
		t.Fatal("expected Welcome on interrupted-thread stream")
	}
	wsWriteFrame(t, ctx, wsInt, &v1.ClientFrame{Frame: &v1.ClientFrame_Subscribe{Subscribe: &v1.Subscribe{
		Topic: "thread:" + SeedThreadInterruptedID, FromSeq: 0,
	}}})
	snapFrame := wsReadFrame(t, ctx, wsInt)
	if len(snapFrame.GetSnapshot().GetThread().GetOpenSideEffects()) != 2 {
		t.Fatalf("interrupted snapshot open_side_effects = %d, want 2",
			len(snapFrame.GetSnapshot().GetThread().GetOpenSideEffects()))
	}
	resResp, err := thrClient.ResolveSideEffect(ctx, &v1.ResolveSideEffectRequest{
		IdempotencyKey: "idem-res-sfx-1",
		Id:             "sfx_01JFAKE_UNCERTAIN_00002",
		Action:         v1.SideEffectAction_SIDE_EFFECT_ACTION_CHECKED_DONE,
	})
	if err != nil || resResp.GetSideEffect().GetState() != v1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED {
		t.Fatalf("ResolveSideEffect: resp=%+v err=%v", resResp, err)
	}
	if _, err := thrClient.Continue(ctx, &v1.ContinueRequest{
		IdempotencyKey: "idem-continue-1",
		Thread:         SeedThreadInterruptedID,
	}); err != nil {
		t.Fatalf("Continue interrupted thread: %v", err)
	}

	// 2. member-handover: invited + deactivated members, handover checklist, Feishu contact search.
	hubMem := startTestHub(t, Config{Scenario: "member-handover", Profile: "lean"})
	ccMem, hcMem := newRPCClient(hubMem.URL(), hubMem.DevInfo().Tokens["owner"])
	defer hcMem.CloseIdleConnections()
	adminMem := guildhallv1connect.NewAdminServiceClient(ccMem)

	memResp, err := adminMem.ListMembers(ctx, &v1.AdminServiceListMembersRequest{
		IncludeFeishuCandidates: true,
		Query:                   "Eva",
	})
	if err != nil {
		t.Fatalf("ListMembers: %v", err)
	}
	var sawInvited, sawDeactivated bool
	for _, m := range memResp.GetMembers() {
		if m.GetId() == SeedInvitedID && m.GetStatus() == v1.MemberStatus_MEMBER_STATUS_INVITED {
			sawInvited = true
		}
		if m.GetId() == SeedDeactID && m.GetStatus() == v1.MemberStatus_MEMBER_STATUS_DEACTIVATED {
			sawDeactivated = true
		}
	}
	if !sawInvited || !sawDeactivated {
		t.Fatalf("expected invited + deactivated members in member-handover (invited=%v deact=%v)", sawInvited, sawDeactivated)
	}
	if len(memResp.GetFeishuCandidates()) == 0 || memResp.GetFeishuCandidates()[0].GetOpenId() != "ou_fake_candidate_eva" {
		t.Fatalf("expected Feishu contact search candidate 'Eva Wu', got %+v", memResp.GetFeishuCandidates())
	}
	hndResp, err := adminMem.GetHandover(ctx, &v1.GetHandoverRequest{HandoverId: SeedHandoverID})
	if err != nil || hndResp.GetHandover().GetMember().GetMemberId() != SeedDeactID || len(hndResp.GetHandover().GetItems()) == 0 {
		t.Fatalf("GetHandover: resp=%+v err=%v", hndResp, err)
	}

	// 3. Profile caps across lean (default 8 GB baseline), standard (16 GB), and plus (24 GB+).
	for _, tc := range []struct {
		prof     string
		wantName v1.ProfileName
		wantCaps limits.Caps
	}{
		{"lean", v1.ProfileName_PROFILE_NAME_LEAN, limits.For(limits.Lean, limits.DiskNormal)},
		{"standard", v1.ProfileName_PROFILE_NAME_STANDARD, limits.For(limits.Standard, limits.DiskNormal)},
		{"plus", v1.ProfileName_PROFILE_NAME_PLUS, limits.For(limits.Plus, limits.DiskNormal)},
	} {
		h := startTestHub(t, Config{Scenario: "lean-profile", Profile: tc.prof})
		ccP, hcP := newRPCClient(h.URL(), h.DevInfo().Tokens["owner"])
		pResp, err := guildhallv1connect.NewAdminServiceClient(ccP).GetHubProfile(ctx, &v1.GetHubProfileRequest{})
		hcP.CloseIdleConnections()
		if err != nil {
			t.Fatalf("GetHubProfile(%s): %v", tc.prof, err)
		}
		if pResp.GetProfile().GetName() != tc.wantName ||
			pResp.GetProfile().GetDisplayName() != tc.wantCaps.DisplayName() ||
			pResp.GetProfile().GetDisplayKey() != tc.wantCaps.DisplayKey() {
			t.Fatalf("profile %s mismatch: got %+v want %s/%s",
				tc.prof, pResp.GetProfile(), tc.wantCaps.DisplayName(), tc.wantCaps.DisplayKey())
		}
	}
}

func TestCLI_ListScenariosAndLoopbackGuard(t *testing.T) {
	if code := runCLI([]string{"--list-scenarios"}); code != 0 {
		t.Fatalf("--list-scenarios exited %d, want 0", code)
	}
	if err := validateLoopbackAddr("0.0.0.0:8480"); err == nil {
		t.Fatal("expected non-loopback address 0.0.0.0:8480 to be rejected")
	}
	if err := validateLoopbackAddr("127.0.0.1:0"); err != nil {
		t.Fatalf("expected loopback address 127.0.0.1:0 to be accepted: %v", err)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not satisfied before timeout")
}
