package testkit_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

func TestFakeClock_EscalationAndConcurrency(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	clk := testkit.NewClock(start)

	var mu sync.Mutex
	var fired []string

	cancelUnused := clk.AfterFunc(5*time.Minute, func() {
		mu.Lock()
		fired = append(fired, "cancelled")
		mu.Unlock()
	})
	cancelUnused()

	clk.AfterFunc(10*time.Minute, func() {
		mu.Lock()
		fired = append(fired, "critical->backup@10m")
		mu.Unlock()
	})
	clk.AfterFunc(20*time.Minute, func() {
		mu.Lock()
		fired = append(fired, "critical->all_admins@20m")
		mu.Unlock()
	})
	clk.AfterFunc(30*time.Minute, func() {
		mu.Lock()
		fired = append(fired, "warning->backup@30m")
		mu.Unlock()
	})
	clk.AfterFunc(40*time.Minute, func() {
		mu.Lock()
		fired = append(fired, "warning->all_admins@40m")
		mu.Unlock()
	})

	var advanceCount int
	unsub := clk.OnAdvance(func(time.Time) {
		mu.Lock()
		advanceCount++
		mu.Unlock()
	})
	defer unsub()

	if clk.PendingTimers() != 4 {
		t.Fatalf("PendingTimers = %d, want 4", clk.PendingTimers())
	}

	// Concurrent readers while advancing through 10/10/10/10 minute escalation ticks.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_ = clk.Now()
				_ = clk.UnixMilli()
			}
		}()
	}

	clk.Advance(10 * time.Minute)
	clk.Advance(10 * time.Minute)
	clk.Advance(10 * time.Minute)
	clk.Advance(10 * time.Minute)
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"critical->backup@10m",
		"critical->all_admins@20m",
		"warning->backup@30m",
		"warning->all_admins@40m",
	}
	if len(fired) != len(want) {
		t.Fatalf("fired = %v, want %v", fired, want)
	}
	for i := range want {
		if fired[i] != want[i] {
			t.Errorf("fired[%d] = %q, want %q", i, fired[i], want[i])
		}
	}
	if advanceCount != 4 {
		t.Errorf("advanceCount = %d, want 4", advanceCount)
	}
	if got := clk.Now(); !got.Equal(start.Add(40 * time.Minute)) {
		t.Errorf("Now() = %v, want %v", got, start.Add(40*time.Minute))
	}
}

func newHermesAdapterWithFake(t *testing.T, fh *testkit.FakeHermes) *hermes.Adapter {
	t.Helper()
	templatesDir := filepath.Join("..", "..", "..", "ops", "hermes", "profiles")
	pm := hermes.NewProcessManager(hermes.ProcessManagerConfig{
		Caps:               limits.For(limits.Lean, limits.DiskNormal),
		TemplatesDir:       templatesDir,
		HomesBaseDir:       t.TempDir(),
		Launcher:           fh.ProcessLauncher(),
		HealthPollInterval: 5 * time.Millisecond,
		HealthStartTimeout: 2 * time.Second,
	})
	t.Cleanup(func() { _ = pm.Close(context.Background()) })

	ad, err := hermes.NewAdapter(hermes.AdapterConfig{
		ProcessManager: pm,
		KillGrace:      500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = ad.Shutdown(context.Background()) })
	return ad
}

func TestFakeHermes_DefaultReplaySteerStopAndErrors(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	fh := testkit.NewFakeHermes()
	t.Cleanup(fh.Close)
	ad := newHermesAdapterWithFake(t, fh)

	// 1. Default replay script via real hermes.Adapter.
	sess, err := ad.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_test_1",
		OrgID:    "org_test",
		Profile:  hermes.ProfileCoordinator,
		Model:    "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	handle, err := ad.StartTurn(ctx, sess, adapters.TurnInput{
		TurnID: "trn_default_1",
		Text:   "Summarize workspace status",
	})
	if err != nil {
		t.Fatalf("StartTurn default: %v", err)
	}
	var gotKinds []string
	var gotText strings.Builder
	for ev := range ad.Events(handle) {
		gotKinds = append(gotKinds, ev.Kind)
		if ev.Kind == "agent.text.delta" {
			gotText.WriteString(ev.Payload.(*v1.AgentText).GetText())
		}
	}
	if !strings.Contains(gotText.String(), "FakeHermes") {
		t.Fatalf("expected FakeHermes text, got %q (kinds=%v)", gotText.String(), gotKinds)
	}
	if gotKinds[len(gotKinds)-1] != "turn.ended" {
		t.Fatalf("last event = %q, want turn.ended", gotKinds[len(gotKinds)-1])
	}

	// 2. Steer flow.
	fh.EnqueueSessionScript("thr_test_1", testkit.HermesRunScript{
		EventDelay: 2 * time.Millisecond,
		Frames: []testkit.HermesSSEFrame{
			{Event: "text.delta", Data: map[string]any{"item_id": "m1", "delta": "Starting..."}},
		},
		WaitForSteer: true,
	})
	hSteer, err := ad.StartTurn(ctx, sess, adapters.TurnInput{
		TurnID: "trn_steer_1",
		Text:   "Initial task",
	})
	if err != nil {
		t.Fatalf("StartTurn steer: %v", err)
	}
	// Wait for first delta, then steer.
	evCh := ad.Events(hSteer)
	firstEv := <-evCh
	if firstEv.Kind != "agent.text.delta" {
		t.Fatalf("first steer event = %q, want agent.text.delta", firstEv.Kind)
	}
	if err := ad.Steer(ctx, hSteer, "Switch to Go tests"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	var steerCombined strings.Builder
	for ev := range evCh {
		if ev.Kind == "agent.text.delta" {
			steerCombined.WriteString(ev.Payload.(*v1.AgentText).GetText())
		}
	}
	if !strings.Contains(steerCombined.String(), "Switch to Go tests") {
		t.Fatalf("expected steered delta, got %q", steerCombined.String())
	}
	if len(fh.RecordedSteers()) != 1 {
		t.Fatalf("RecordedSteers = %d, want 1", len(fh.RecordedSteers()))
	}

	// 3. Stop / interrupt flow.
	fh.EnqueueSessionScript("thr_test_1", testkit.HermesRunScript{
		EventDelay:  2 * time.Millisecond,
		WaitForStop: true,
		RepeatDelta: ".",
		RepeatEvery: 10 * time.Millisecond,
	})
	hStop, err := ad.StartTurn(ctx, sess, adapters.TurnInput{
		TurnID: "trn_stop_1",
		Text:   "Long running task",
	})
	if err != nil {
		t.Fatalf("StartTurn stop: %v", err)
	}
	stopCh := ad.Events(hStop)
	<-stopCh // wait for at least one delta
	if err := ad.Interrupt(ctx, hStop); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	var endState v1.TurnState
	for ev := range stopCh {
		if ev.Kind == "turn.ended" {
			endState = ev.Payload.(*v1.TurnPayload).GetTurn().GetState()
		}
	}
	if endState != v1.TurnState_TURN_STATE_STOPPED {
		t.Fatalf("stopped turn state = %v, want TURN_STATE_STOPPED", endState)
	}
	if len(fh.RecordedStops()) != 1 {
		t.Fatalf("RecordedStops = %d, want 1", len(fh.RecordedStops()))
	}

	// 4. Rate-limit 429 injection -> adapters.ErrRateLimited with ResetAt.
	fh.EnqueueSessionScript("thr_test_1", testkit.HermesRunScript{
		HTTPStatus:        429,
		RetryAfterSeconds: 60,
	})
	_, err = ad.StartTurn(ctx, sess, adapters.TurnInput{
		TurnID: "trn_429",
		Text:   "Trigger 429",
	})
	if !errors.Is(err, adapters.ErrRateLimited) {
		t.Fatalf("429 err = %v, want ErrRateLimited", err)
	}

	// 5. Lazy session 404 fallback.
	fh.SetSessionStatus(404)
	if _, err := ad.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_lazy_404",
		OrgID:    "org_test",
		Profile:  hermes.ProfileCoordinator,
	}); err != nil {
		t.Fatalf("EnsureSession with 404 fallback: %v", err)
	}
}

func TestFakeClaudeCode_StreamJSONAndInterrupt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	cc := testkit.NewFakeClaudeCode()

	proc, err := cc.Start(ctx, testkit.ClaudeCodeRequest{
		Prompt: "Inspect main.go",
		Model:  "claude-sonnet-4-6",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var types []string
	sc := bufio.NewScanner(proc.Stdout)
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", sc.Text(), err)
		}
		if typ, ok := line["type"].(string); ok {
			types = append(types, typ)
		}
	}
	if err := proc.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if len(types) < 4 || types[0] != "system" || types[len(types)-1] != "result" {
		t.Fatalf("unexpected Claude stream-json event sequence: %v", types)
	}
	if len(cc.RecordedRequests()) != 1 {
		t.Fatalf("RecordedRequests = %d, want 1", len(cc.RecordedRequests()))
	}

	// Test stdin recording and Interrupt() handling.
	cc.EnqueueScript(testkit.ClaudeCodeScript{
		EventDelay:  5 * time.Millisecond,
		WaitForStop: true,
		Events: []testkit.ClaudeStreamEvent{
			{Type: "system", Subtype: "init"},
		},
	})
	p2, err := cc.Start(ctx, testkit.ClaudeCodeRequest{Prompt: "Hold open"})
	if err != nil {
		t.Fatalf("Start wait-for-stop: %v", err)
	}
	_, _ = io.WriteString(p2.Stdin, "{\"type\":\"user\",\"text\":\"ping\"}\n")
	sc2 := bufio.NewScanner(p2.Stdout)
	if !sc2.Scan() {
		t.Fatal("expected init line")
	}
	p2.Interrupt()
	var sawInterrupted bool
	for sc2.Scan() {
		if strings.Contains(sc2.Text(), `"interrupted"`) {
			sawInterrupted = true
		}
	}
	if err := p2.Wait(); err == nil {
		t.Fatal("expected interrupt error from Wait()")
	}
	if !sawInterrupted {
		t.Fatal("expected interrupted result event on stdout")
	}
	if got := p2.RecordedStdinLines(); len(got) != 1 {
		t.Fatalf("RecordedStdinLines = %v, want 1 line", got)
	}
}

func TestFakeCodex_JSONRPCProtocol(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	codex := testkit.NewFakeCodex()
	proc := codex.Start(ctx)
	defer func() { _ = proc.Close() }()

	sc := bufio.NewScanner(proc.Stdout)
	send := func(msg map[string]any) {
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := proc.Stdin.Write(append(raw, '\n')); err != nil {
			t.Fatalf("write stdin: %v", err)
		}
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("unexpected EOF reading codex stdout (err=%v)", sc.Err())
		}
		var out map[string]any
		if err := json.Unmarshal(sc.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", sc.Text(), err)
		}
		return out
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	initResp := readMsg()
	if initResp["error"] != nil {
		t.Fatalf("initialize error: %v", initResp)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "thread/start", "params": map[string]any{"threadId": "thr_cdx"}})
	_ = readMsg()

	// Start a WaitForSteer turn.
	codex.EnqueueScript(testkit.CodexTurnScript{
		EventDelay:   2 * time.Millisecond,
		WaitForSteer: true,
		Notifications: []testkit.CodexNotification{
			{Method: "item/agentMessage/delta", Params: map[string]any{"itemId": "m1", "delta": "working"}},
		},
		TokensIn:  100,
		TokensOut: 40,
	})
	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "turn/start", "params": map[string]any{"threadId": "thr_cdx", "turnId": "trn_cdx_1"}})

	var sawDelta, sawSteered, sawCompleted bool
	for !sawCompleted {
		m := readMsg()
		if method, _ := m["method"].(string); method != "" {
			switch method {
			case "item/agentMessage/delta":
				params, _ := m["params"].(map[string]any)
				delta, _ := params["delta"].(string)
				if delta == "working" && !sawDelta {
					sawDelta = true
					send(map[string]any{"jsonrpc": "2.0", "id": 4, "method": "turn/steer", "params": map[string]any{"turnId": "trn_cdx_1", "text": "focus on lint"}})
				}
				if strings.Contains(delta, "focus on lint") {
					sawSteered = true
				}
			case "turn/completed":
				sawCompleted = true
			}
		}
	}
	if !sawDelta || !sawSteered {
		t.Fatalf("codex steer flow incomplete: sawDelta=%v sawSteered=%v", sawDelta, sawSteered)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "shutdown"})
	shutResp := readMsg()
	if shutResp["error"] != nil {
		t.Fatalf("shutdown error: %v", shutResp)
	}
	if err := proc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(codex.RecordedCalls()) < 5 {
		t.Fatalf("RecordedCalls = %d, want >= 5", len(codex.RecordedCalls()))
	}
}

func TestFakeACP_JSONRPCAndPermissionHandshake(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	acp := testkit.NewFakeACP("fake-acp-agent")
	proc := acp.Start(ctx)
	defer func() { _ = proc.Close() }()

	sc := bufio.NewScanner(proc.Stdout)
	send := func(msg map[string]any) {
		raw, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := proc.Stdin.Write(append(raw, '\n')); err != nil {
			t.Fatalf("write stdin: %v", err)
		}
	}
	readMsg := func() map[string]any {
		if !sc.Scan() {
			t.Fatalf("unexpected EOF reading ACP stdout (err=%v)", sc.Err())
		}
		var out map[string]any
		if err := json.Unmarshal(sc.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal ACP stdout: %v", err)
		}
		return out
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1}})
	initResp := readMsg()
	resMap, _ := initResp["result"].(map[string]any)
	if resMap["protocolVersion"] != float64(1) {
		t.Fatalf("unexpected initialize result: %v", initResp)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{}})
	sessResp := readMsg()
	sessID := sessResp["result"].(map[string]any)["sessionId"].(string)

	// Script with server->client permission request approved by client.
	script := testkit.DefaultACPPromptScript()
	script.RequestPermission = true
	acp.EnqueueScript(script)

	send(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/prompt", "params": map[string]any{"sessionId": sessID, "prompt": "Check config"}})

	var sawPerm, sawUpdate, sawEndTurn bool
	for !sawEndTurn {
		m := readMsg()
		method, _ := m["method"].(string)
		if method == "session/request_permission" {
			sawPerm = true
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      m["id"],
				"result":  map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "allow_once"}},
			})
			continue
		}
		if method == "session/update" {
			sawUpdate = true
			continue
		}
		if m["id"] == float64(3) {
			if r, ok := m["result"].(map[string]any); ok && r["stopReason"] == "end_turn" {
				sawEndTurn = true
			}
		}
	}
	if !sawPerm || !sawUpdate || !sawEndTurn {
		t.Fatalf("ACP flow incomplete: sawPerm=%v sawUpdate=%v sawEndTurn=%v", sawPerm, sawUpdate, sawEndTurn)
	}
}
