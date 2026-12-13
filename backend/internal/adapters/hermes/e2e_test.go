package hermes_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

type recordedHTTPReq struct {
	Method  string
	Path    string
	Headers http.Header
	Body    string
}

type staticVerifier struct {
	sessions map[string]identity.Session
}

func (v staticVerifier) VerifyAccessToken(_ context.Context, raw string) (identity.Session, error) {
	if s, ok := v.sessions[raw]; ok {
		return s, nil
	}
	return identity.Session{}, identity.ErrTokenExpired
}

type allowAllStreamAuthz struct{}

func (allowAllStreamAuthz) CanSubscribe(_ context.Context, _ stream.Subscriber, _ string) (stream.AuthDecision, error) {
	return stream.AuthDecision{Allowed: true}, nil
}

func (allowAllStreamAuthz) IsAdmin(_ context.Context, _ stream.Subscriber) (bool, error) {
	return false, nil
}

func openE2EStore(t *testing.T, now func() time.Time) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:        filepath.Join(t.TempDir(), "guild.db"),
		Now:         now,
		BatchWindow: 2 * time.Millisecond,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestEndToEndSendMessageStreamsOverWebSocketAndHidesSenderIdentity(t *testing.T) {
	// WP-020 End-to-End Acceptance Test:
	// Fake Hermes SSE server + real SQLite store + real stream.Hub + real api.Server (Connect RPC)
	// + real WebSocket client (subprotocol guildhall.v1) + reference client reducer (reducers.ReduceThread).
	//
	// Verifies:
	//  1. Calling ThreadService.SendMessage streams `message.added`, `turn.started`, `agent.text.delta`,
	//     `agent.tool.started`, `agent.tool.ended`, `agent.usage`, `agent.text.final`, and
	//     `turn.ended{TURN_STATE_COMPLETED}` end-to-end through store.OnCommit -> stream.Hub -> WebSocket.
	//  2. `X-Hermes-Session-Key: thr_<id>` is sent on both `/v1/sessions` and `/v1/runs`.
	//  3. Sender identity (member_id, name, email, feishu_open_id) NEVER appears in prompt text,
	//     HTTP request bodies, or readable tool arguments (Dev Plan §0.2 item 5).
	//  4. Private threads reject non-creators with `permission_denied/private_thread`.
	//  5. Repeat `client_msg_id` returns `already_exists/client_msg_id`.
	//  6. `StopTurn` interrupts a running turn cleanly and streams `turn.ended{TURN_STATE_STOPPED}`.

	clk := newFakeClock(time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC))
	st := openE2EStore(t, clk.Now)

	const (
		orgID          = "org_01ACME"
		projectID      = "prj_01GUILD"
		sharedThreadID = "thr_01E2ESHARED"
		privThreadID   = "thr_01E2EPRIVATE"
		stopThreadID   = "thr_01E2ESTOP"
		steerThreadID  = "thr_01E2ESTEER"
		aliceID        = "mem_01ALICESECRET"
		aliceName      = "Alice SecretName"
		aliceEmail     = "alice.secret@example.com"
		aliceOpenID    = "ou_secret_alice_999"
		bobID          = "mem_01BOBOTHER"
		aliceToken     = "tok_alice_access"
		bobToken       = "tok_bob_access"
		mcpTurnCanary  = "mcp_opaque_canary_token_987654"
	)

	// Seed SQLite tables using the applied migrations 0001-0003.
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		nowMs := clk.Now().UnixMilli()
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'Acme', 'company', ?)`, []any{orgID, nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, status) VALUES (?, ?, ?, 'en', ?, ?, 'active')`,
				[]any{aliceID, aliceOpenID, aliceName, aliceName, aliceEmail}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, 'ou_bob', 'Bob', 'en', 'active')`,
				[]any{bobID}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'Guild', 'build', 'hermes', ?)`,
				[]any{projectID, orgID, nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`, []any{projectID, aliceID}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at) VALUES (?, ?, 'shared', ?, 'E2E Thread', 'idle', 0, ?, ?)`,
				[]any{sharedThreadID, projectID, aliceID, nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at) VALUES (?, NULL, 'private', ?, 'Alice Private', 'idle', 0, ?, ?)`,
				[]any{privThreadID, aliceID, nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at) VALUES (?, ?, 'shared', ?, 'Stop Thread', 'idle', 0, ?, ?)`,
				[]any{stopThreadID, projectID, aliceID, nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at) VALUES (?, ?, 'shared', ?, 'Steer Thread', 'idle', 0, ?, ?)`,
				[]any{steerThreadID, projectID, aliceID, nowMs, nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(context.Background(), s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed SQLite: %v", err)
	}

	// Track every HTTP request arriving at fake Hermes so we can strictly assert headers & zero sender identity.
	var (
		reqMu        sync.Mutex
		recordedReqs []recordedHTTPReq
		stopGate     = make(chan struct{})
		stopStarted  = make(chan struct{})
		steerStarted = make(chan struct{})
		steerTextCh  = make(chan string, 1)
	)
	recordReq := func(r *http.Request) string {
		raw, _ := io.ReadAll(r.Body)
		reqMu.Lock()
		recordedReqs = append(recordedReqs, recordedHTTPReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			Headers: r.Header.Clone(),
			Body:    string(raw),
		})
		reqMu.Unlock()
		return string(raw)
	}

	launcher := &fakeLauncher{
		handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
			mux := http.NewServeMux()
			mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
				recordReq(r)
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, r *http.Request) {
				body := recordReq(r)
				sessionKey := r.Header.Get(hermes.SessionKeyHeader)
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)

				if sessionKey == stopThreadID {
					w.Header().Set(hermes.RunIDHeader, "run_e2e_stop")
					_, _ = fmt.Fprint(w, "event: run.started\ndata: {\"run_id\":\"run_e2e_stop\"}\n\n")
					_, _ = fmt.Fprint(w, "event: text.delta\ndata: {\"item_id\":\"m_stop\",\"delta\":\"starting...\"}\n\n")
					flusher.Flush()
					close(stopStarted)
					select {
					case <-stopGate:
						_, _ = fmt.Fprint(w, "event: run.stopped\ndata: {\"reason\":\"stopped\"}\n\n")
						flusher.Flush()
					case <-r.Context().Done():
					}
					return
				}

				if sessionKey == steerThreadID {
					w.Header().Set(hermes.RunIDHeader, "run_e2e_steer")
					_, _ = fmt.Fprint(w, "event: run.started\ndata: {\"run_id\":\"run_e2e_steer\"}\n\n")
					_, _ = fmt.Fprint(w, "event: text.delta\ndata: {\"item_id\":\"m_steer\",\"delta\":\"first \"}\n\n")
					flusher.Flush()
					close(steerStarted)
					select {
					case steered := <-steerTextCh:
						_, _ = fmt.Fprintf(w, "event: text.delta\ndata: {\"item_id\":\"m_steer\",\"delta\":\"then %s\"}\n\n", steered)
						_, _ = fmt.Fprint(w, "event: run.completed\ndata: {}\n\n")
						flusher.Flush()
					case <-r.Context().Done():
					}
					return
				}

				_ = body
				w.Header().Set(hermes.RunIDHeader, "run_e2e_1")
				events := []string{
					"event: run.started\ndata: {\"run_id\":\"run_e2e_1\"}\n\n",
					"event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"Hello \"}\n\n",
					"event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"from \"}\n\n",
					"event: tool.started\ndata: {\"call_id\":\"call_1\",\"tool\":\"backlog.read\",\"title\":\"Read backlog\",\"input_summary\":\"project=prj_01GUILD\"}\n\n",
					"event: tool.ended\ndata: {\"call_id\":\"call_1\",\"tool\":\"backlog.read\",\"title\":\"Read backlog\",\"state\":\"succeeded\",\"output_summary\":\"3 items\"}\n\n",
					"event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"Hermes!\"}\n\n",
					"event: usage\ndata: {\"tokens_in\":42,\"tokens_out\":17,\"cost_micro\":250}\n\n",
					"event: run.completed\ndata: {}\n\n",
				}
				for _, frame := range events {
					_, _ = fmt.Fprint(w, frame)
					flusher.Flush()
					time.Sleep(5 * time.Millisecond)
				}
			})
			mux.HandleFunc("/v1/runs/run_e2e_stop/stop", func(w http.ResponseWriter, r *http.Request) {
				recordReq(r)
				close(stopGate)
				w.WriteHeader(http.StatusAccepted)
			})
			mux.HandleFunc("/v1/runs/run_e2e_steer/steer", func(w http.ResponseWriter, r *http.Request) {
				raw := recordReq(r)
				var p struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal([]byte(raw), &p)
				steerTextCh <- p.Text
				w.WriteHeader(http.StatusAccepted)
			})
			return mux
		},
	}

	caps := limits.For(limits.Lean, limits.DiskNormal)
	pm, _, _ := newTestProcessManager(t, caps, clk, launcher)
	adapter, err := hermes.NewAdapter(hermes.AdapterConfig{
		ProcessManager: pm,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Shutdown(context.Background()) })

	handler, err := hermes.NewMinimalThreadHandler(hermes.MinimalThreadHandlerConfig{
		Store:        st,
		Adapter:      adapter,
		DefaultOrgID: orgID,
		BootID:       "boot_e2e",
		MCPTokenForTurn: func(_, _ string) secrets.Secret {
			return secrets.NewSecret(mcpTurnCanary)
		},
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("NewMinimalThreadHandler: %v", err)
	}
	t.Cleanup(func() { _ = handler.Close(context.Background()) })

	verifier := staticVerifier{
		sessions: map[string]identity.Session{
			aliceToken: {MemberID: aliceID, DeviceID: "dev_alice", ClientKind: identity.ClientKindMacOS, RolesVersion: 1},
			bobToken:   {MemberID: bobID, DeviceID: "dev_bob", ClientKind: identity.ClientKindMacOS, RolesVersion: 1},
		},
	}

	// Real stream.Hub wired automatically to store.OnCommit!
	hub := stream.New(stream.Config{
		Store:          st,
		Caps:           caps,
		BootID:         "boot_e2e",
		Verifier:       verifier,
		Authorizer:     allowAllStreamAuthz{},
		CoalesceWindow: 15 * time.Millisecond,
		Now:            clk.Now,
	})
	t.Cleanup(func() { _ = hub.Close() })

	// Real api.Server mounting both Connect /rpc/ (ThreadService) and WebSocket /stream!
	apiSrv, err := api.NewServer(api.Config{Profile: limits.Lean}, api.Deps{
		Store:         st,
		Tokens:        verifier,
		StreamHandler: hub.Handler(),
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	apiSrv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterThreadServiceHandler(cs, handler)
	})
	httpSrv := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(httpSrv.Close)

	// 1. Connect real WebSocket client to /stream and subscribe to thread:<sharedThreadID>.
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/stream"
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wsCancel()
	wsConn, _, err := websocket.Dial(wsCtx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	sendWS := func(cf *v1.ClientFrame) {
		t.Helper()
		raw, err := proto.Marshal(cf)
		if err != nil {
			t.Fatalf("marshal ClientFrame: %v", err)
		}
		if err := wsConn.Write(wsCtx, websocket.MessageBinary, raw); err != nil {
			t.Fatalf("ws Write: %v", err)
		}
	}
	readWS := func(timeout time.Duration) *v1.ServerFrame {
		t.Helper()
		rctx, rcancel := context.WithTimeout(context.Background(), timeout)
		defer rcancel()
		_, raw, err := wsConn.Read(rctx)
		if err != nil {
			t.Fatalf("ws Read: %v", err)
		}
		var sf v1.ServerFrame
		if err := proto.Unmarshal(raw, &sf); err != nil {
			t.Fatalf("unmarshal ServerFrame: %v", err)
		}
		return &sf
	}

	// Hello -> Welcome.
	sendWS(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				AccessToken:     aliceToken,
				DeviceId:        "dev_alice",
				AppVersion:      "1.0.0",
				ProtocolVersion: stream.ProtocolVersion,
				Language:        "en",
			},
		},
	})
	if sf := readWS(3 * time.Second); sf.GetWelcome() == nil {
		t.Fatalf("expected Welcome, got %T (%v)", sf.GetFrame(), sf.GetError())
	}

	// Subscribe to thread:<sharedThreadID> from seq 0 -> Snapshot (empty initial).
	topic := "thread:" + sharedThreadID
	sendWS(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{Topic: topic, FromSeq: 0},
		},
	})
	snapFrame := readWS(3 * time.Second)
	if snapFrame.GetSnapshot() == nil {
		t.Fatalf("expected Snapshot, got %T (%v)", snapFrame.GetFrame(), snapFrame.GetError())
	}

	// Initialize canonical client reducer state with the thread metadata.
	state := reducers.NewThreadState(topic)
	state.Thread = &reducers.ThreadRecord{
		ID:         sharedThreadID,
		ProjectID:  projectID,
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED.String(),
		CreatorID:  aliceID,
		Status:     v1.ThreadStatus_THREAD_STATUS_IDLE.String(),
	}

	// 2. Call ThreadService.SendMessage over Connect HTTP RPC (/rpc/guildhall.v1.ThreadService/SendMessage).
	sendRPC := func(token string, proc string, body map[string]any) (*http.Response, []byte) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, httpSrv.URL+"/rpc"+proc, strings.NewReader(string(raw)))
		if err != nil {
			t.Fatalf("new RPC req: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Guildhall-Protocol-Version", "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("do RPC %s: %v", proc, err)
		}
		respBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, respBytes
	}

	resp, respBytes := sendRPC(aliceToken, guildhallv1connect.ThreadServiceSendMessageProcedure, map[string]any{
		"thread":        sharedThreadID,
		"client_msg_id": "cmsg_01",
		"text":          "Draft the release checklist",
		"mode":          "MESSAGE_MODE_QUEUE",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SendMessage HTTP %d: %s", resp.StatusCode, string(respBytes))
	}

	// 3. Collect all WebSocket frames until `turn.ended` and run every frame through reducers.ReduceThread!
	var (
		seenTypes []string
		deltaText strings.Builder
		turnEnded *v1.Turn
		toolEnded *v1.AgentTool
		textFinal *v1.AgentText
	)
	for turnEnded == nil {
		sf := readWS(5 * time.Second)
		state = reducers.ReduceThread(state, sf)

		var events []*v1.Event
		if ev := sf.GetEvent(); ev != nil {
			events = []*v1.Event{ev}
		} else if b := sf.GetBatch(); b != nil {
			events = b.GetEvents()
		}
		for _, ev := range events {
			if ev.GetTopic() != topic {
				continue
			}
			seenTypes = append(seenTypes, ev.GetType())
			switch ev.GetType() {
			case "agent.text.delta":
				deltaText.WriteString(ev.GetAgentTextDelta().GetText())
			case "agent.text.final":
				textFinal = ev.GetAgentTextFinal()
			case "agent.tool.ended":
				toolEnded = ev.GetAgentToolEnded()
			case "turn.ended":
				turnEnded = ev.GetTurnEnded().GetTurn()
			}
		}
	}

	if err := handler.Wait(wsCtx); err != nil {
		t.Fatalf("handler.Wait: %v", err)
	}

	// Verify streamed deltas, tool calls, compacted final text, and turn.ended{Completed}.
	if deltaText.String() != "Hello from Hermes!" {
		t.Fatalf("streamed delta text = %q, want %q (events=%v)", deltaText.String(), "Hello from Hermes!", seenTypes)
	}
	if textFinal == nil || textFinal.GetText() != "Hello from Hermes!" || textFinal.GetMessageId() == "" {
		t.Fatalf("expected compacted agent.text.final with message_id, got %+v", textFinal)
	}
	if toolEnded == nil || toolEnded.GetTool() != "backlog.read" || toolEnded.GetState() != "succeeded" {
		t.Fatalf("expected tool.ended for backlog.read, got %+v", toolEnded)
	}
	if turnEnded.GetState() != v1.TurnState_TURN_STATE_COMPLETED {
		t.Fatalf("expected turn.ended COMPLETED, got %v", turnEnded.GetState())
	}
	if turnEnded.GetTokensIn() != 42 || turnEnded.GetTokensOut() != 17 || turnEnded.GetCostMicro() != 250 {
		t.Fatalf("unexpected usage on turn.ended: in=%d out=%d cost=%d", turnEnded.GetTokensIn(), turnEnded.GetTokensOut(), turnEnded.GetCostMicro())
	}

	// Verify reference client reducer state converged cleanly!
	if state.RunningTurn != nil || state.LastTurn == nil || state.LastTurn.State != v1.TurnState_TURN_STATE_COMPLETED.String() {
		t.Fatalf("unexpected reducer turn state: running=%+v last=%+v", state.RunningTurn, state.LastTurn)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("expected 2 messages (prompt + agent reply) in reducer state, got %d: %+v", len(state.Messages), state.Messages)
	}
	if state.Messages[0].State != v1.MessageState_MESSAGE_STATE_ANSWERED.String() || state.Messages[1].Text != "Hello from Hermes!" {
		t.Fatalf("unexpected reducer messages: %+v", state.Messages)
	}

	// 4. CRITICAL SECURITY CHECKS (§0.2 item 5 & C5.1):
	//    - X-Hermes-Session-Key: thr_01E2ESHARED sent on both /v1/sessions and /v1/runs.
	//    - ZERO sender identity in any Hermes HTTP request body, headers, or tool arguments!
	//    - MCP token sent ONLY in X-Guildhall-MCP-Token header, NEVER in JSON body or SQLite events!
	reqMu.Lock()
	reqs := append([]recordedHTTPReq(nil), recordedReqs...)
	reqMu.Unlock()

	var sawSessionReq, sawRunReq bool
	forbiddenIdentity := []string{aliceID, aliceName, aliceEmail, aliceOpenID}
	for _, r := range reqs {
		if r.Path == "/v1/sessions" {
			sawSessionReq = true
			if got := r.Headers.Get(hermes.SessionKeyHeader); got != sharedThreadID {
				t.Fatalf("/v1/sessions %s = %q, want %q", hermes.SessionKeyHeader, got, sharedThreadID)
			}
		}
		if r.Path == "/v1/runs" {
			sawRunReq = true
			if got := r.Headers.Get(hermes.SessionKeyHeader); got != sharedThreadID {
				t.Fatalf("/v1/runs %s = %q, want %q", hermes.SessionKeyHeader, got, sharedThreadID)
			}
			if got := r.Headers.Get(hermes.MCPTokenHeader); got != mcpTurnCanary {
				t.Fatalf("/v1/runs missing expected opaque MCP token header")
			}
			if strings.Contains(r.Body, mcpTurnCanary) {
				t.Fatalf("MCP token must NEVER appear in JSON request body: %s", r.Body)
			}
		}
		for _, idStr := range forbiddenIdentity {
			if strings.Contains(r.Body, idStr) {
				t.Fatalf("VIOLATION (§0.2 item 5): sender identity %q leaked into Hermes %s body: %s", idStr, r.Path, r.Body)
			}
			for hk, hvals := range r.Headers {
				for _, hv := range hvals {
					if strings.Contains(hv, idStr) {
						t.Fatalf("VIOLATION (§0.2 item 5): sender identity %q leaked into Hermes header %s=%q", idStr, hk, hv)
					}
				}
			}
		}
	}
	if !sawSessionReq || !sawRunReq {
		t.Fatalf("expected both /v1/sessions and /v1/runs requests, got %+v", reqs)
	}

	// Verify SQLite `turn` and `message` rows persisted cleanly and MCP token never landed in SQLite events.
	if err := st.Read(context.Background(), func(r *store.Reader) error {
		var turnState string
		var tokIn, tokOut, cost int64
		if err := r.QueryRowContext(context.Background(),
			`SELECT state, tokens_in, tokens_out, cost_micro FROM turn WHERE thread_id = ?`, sharedThreadID).
			Scan(&turnState, &tokIn, &tokOut, &cost); err != nil {
			return err
		}
		if turnState != "completed" || tokIn != 42 || tokOut != 17 || cost != 250 {
			return fmt.Errorf("unexpected turn row: state=%q in=%d out=%d cost=%d", turnState, tokIn, tokOut, cost)
		}
		var msgCount int
		if err := r.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM message WHERE thread_id = ?`, sharedThreadID).Scan(&msgCount); err != nil {
			return err
		}
		if msgCount != 2 {
			return fmt.Errorf("expected 2 persisted messages (prompt+agent), got %d", msgCount)
		}
		var leaked int
		if err := r.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM event WHERE instr(CAST(payload AS TEXT), ?) > 0`, mcpTurnCanary).Scan(&leaked); err != nil {
			return err
		}
		if leaked > 0 {
			return fmt.Errorf("MCP token leaked into %d event rows", leaked)
		}
		return nil
	}); err != nil {
		t.Fatalf("SQLite verification failed: %v", err)
	}

	// 5. Repeat SendMessage with same client_msg_id -> already_exists/client_msg_id.
	dupResp, dupBytes := sendRPC(aliceToken, guildhallv1connect.ThreadServiceSendMessageProcedure, map[string]any{
		"thread":        sharedThreadID,
		"client_msg_id": "cmsg_01",
		"text":          "Draft the release checklist",
	})
	if dupResp.StatusCode != http.StatusConflict || !strings.Contains(string(dupBytes), "client_msg_id") {
		t.Fatalf("expected already_exists/client_msg_id (HTTP 409), got HTTP %d: %s", dupResp.StatusCode, string(dupBytes))
	}

	// 6. Private thread access by Bob -> permission_denied/private_thread (§0.2 items 7 & 22).
	privResp, privBytes := sendRPC(bobToken, guildhallv1connect.ThreadServiceSendMessageProcedure, map[string]any{
		"thread":        privThreadID,
		"client_msg_id": "cmsg_bob_1",
		"text":          "snooping",
	})
	if privResp.StatusCode != http.StatusForbidden || !strings.Contains(string(privBytes), "private_thread") {
		t.Fatalf("expected permission_denied/private_thread (HTTP 403), got HTTP %d: %s", privResp.StatusCode, string(privBytes))
	}

	// 7. StopTurn interrupts a running turn and streams turn.ended{TURN_STATE_STOPPED}.
	stopTopic := "thread:" + stopThreadID
	sendWS(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{Topic: stopTopic, FromSeq: 0},
		},
	})
	if sf := readWS(3 * time.Second); sf.GetSnapshot() == nil {
		t.Fatalf("expected Snapshot for stopTopic, got %T", sf.GetFrame())
	}

	sr, srBytes := sendRPC(aliceToken, guildhallv1connect.ThreadServiceSendMessageProcedure, map[string]any{
		"thread":        stopThreadID,
		"client_msg_id": "cmsg_stop_1",
		"text":          "run forever",
	})
	if sr.StatusCode != http.StatusOK {
		t.Fatalf("SendMessage(stopThread) HTTP %d: %s", sr.StatusCode, string(srBytes))
	}
	<-stopStarted

	stopResp, stopBytes := sendRPC(aliceToken, guildhallv1connect.ThreadServiceStopTurnProcedure, map[string]any{
		"idempotency_key": "idem_stop_1",
		"thread_id":       stopThreadID,
	})
	if stopResp.StatusCode != http.StatusOK {
		t.Fatalf("StopTurn HTTP %d: %s", stopResp.StatusCode, string(stopBytes))
	}

	var stoppedTurn *v1.Turn
	for stoppedTurn == nil {
		sf := readWS(5 * time.Second)
		var events []*v1.Event
		if ev := sf.GetEvent(); ev != nil {
			events = []*v1.Event{ev}
		} else if b := sf.GetBatch(); b != nil {
			events = b.GetEvents()
		}
		for _, ev := range events {
			if ev.GetTopic() == stopTopic && ev.GetType() == "turn.ended" {
				stoppedTurn = ev.GetTurnEnded().GetTurn()
			}
		}
	}
	if stoppedTurn.GetState() != v1.TurnState_TURN_STATE_STOPPED {
		t.Fatalf("expected TURN_STATE_STOPPED after StopTurn, got %v", stoppedTurn.GetState())
	}
	if err := handler.Wait(wsCtx); err != nil {
		t.Fatalf("handler.Wait after StopTurn: %v", err)
	}

	// 8. SendMessage in STEER mode during a running turn forwards steer text (without sender identity)
	//    and streams steered deltas + turn.ended{COMPLETED} over WebSocket.
	steerTopic := "thread:" + steerThreadID
	sendWS(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{Topic: steerTopic, FromSeq: 0},
		},
	})
	if sf := readWS(3 * time.Second); sf.GetSnapshot() == nil {
		t.Fatalf("expected Snapshot for steerTopic, got %T", sf.GetFrame())
	}

	stResp, stBytes := sendRPC(aliceToken, guildhallv1connect.ThreadServiceSendMessageProcedure, map[string]any{
		"thread":        steerThreadID,
		"client_msg_id": "cmsg_steer_start",
		"text":          "start planning",
		"mode":          "MESSAGE_MODE_QUEUE",
	})
	if stResp.StatusCode != http.StatusOK {
		t.Fatalf("SendMessage(steerThread) HTTP %d: %s", stResp.StatusCode, string(stBytes))
	}
	<-steerStarted

	steerResp, steerBytes := sendRPC(aliceToken, guildhallv1connect.ThreadServiceSendMessageProcedure, map[string]any{
		"thread":        steerThreadID,
		"client_msg_id": "cmsg_steer_msg",
		"text":          "prioritize tests",
		"mode":          "MESSAGE_MODE_STEER",
	})
	if steerResp.StatusCode != http.StatusOK {
		t.Fatalf("SendMessage(STEER) HTTP %d: %s", steerResp.StatusCode, string(steerBytes))
	}

	var (
		steerFinalText strings.Builder
		steerTurnEnded *v1.Turn
	)
	for steerTurnEnded == nil {
		sf := readWS(5 * time.Second)
		var events []*v1.Event
		if ev := sf.GetEvent(); ev != nil {
			events = []*v1.Event{ev}
		} else if b := sf.GetBatch(); b != nil {
			events = b.GetEvents()
		}
		for _, ev := range events {
			if ev.GetTopic() != steerTopic {
				continue
			}
			if ev.GetType() == "agent.text.delta" {
				steerFinalText.WriteString(ev.GetAgentTextDelta().GetText())
			}
			if ev.GetType() == "turn.ended" {
				steerTurnEnded = ev.GetTurnEnded().GetTurn()
			}
		}
	}
	if steerFinalText.String() != "first then prioritize tests" || steerTurnEnded.GetState() != v1.TurnState_TURN_STATE_COMPLETED {
		t.Fatalf("unexpected steer outcome: text=%q turn=%+v", steerFinalText.String(), steerTurnEnded)
	}
	if err := handler.Wait(wsCtx); err != nil {
		t.Fatalf("handler.Wait after steer: %v", err)
	}

	// Re-verify ALL recorded requests (including /stop and /steer) leaked ZERO sender identity!
	reqMu.Lock()
	allReqs := append([]recordedHTTPReq(nil), recordedReqs...)
	reqMu.Unlock()
	for _, r := range allReqs {
		for _, idStr := range forbiddenIdentity {
			if strings.Contains(r.Body, idStr) {
				t.Fatalf("VIOLATION (§0.2 item 5): sender identity %q leaked into %s body: %s", idStr, r.Path, r.Body)
			}
		}
	}
}
