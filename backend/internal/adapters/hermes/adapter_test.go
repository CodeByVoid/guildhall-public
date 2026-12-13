package hermes_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

// Compile-time check that *adapters.Error satisfies api.WireError so api.NormalizeError maps
// every canonical adapter error cleanly without adapters importing internal/api.
var _ api.WireError = (*adapters.Error)(nil)

func TestSSEReaderMultiLineAndLargePayload(t *testing.T) {
	big := strings.Repeat("A", 128*1024) // > 64 KiB bufio.Scanner default limit
	raw := ":keepalive comment\r\n" +
		"event: text.delta\r\n" +
		"id: 42\r\n" +
		"data: line1\r\n" +
		"data: line2\r\n\r\n" +
		"event: terminal.output\n" +
		"data: " + big + "\n\n"

	r := hermes.NewSSEReader(strings.NewReader(raw))

	ev1, err := r.Next()
	if err != nil {
		t.Fatalf("Next #1: %v", err)
	}
	if ev1.Event != "text.delta" || ev1.ID != "42" || ev1.Data != "line1\nline2" {
		t.Fatalf("unexpected ev1: %+v", ev1)
	}

	ev2, err := r.Next()
	if err != nil {
		t.Fatalf("Next #2: %v", err)
	}
	if ev2.Event != "terminal.output" || len(ev2.Data) != len(big) {
		t.Fatalf("unexpected ev2: event=%q len=%d want %d", ev2.Event, len(ev2.Data), len(big))
	}

	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF, got %v", err)
	}
}

func TestMapSSEEventFullMappingCoverage(t *testing.T) {
	const (
		turnID    = "trn_01MAP"
		accountID = "acc_01"
		model     = "claude-sonnet-4"
	)

	// 1. run.started captures run_id.
	res := hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "run.started",
		Data:  `{"run_id":"run_xyz","session_key":"thr_01"}`,
	})
	if res.RunID != "run_xyz" || len(res.Events) != 0 {
		t.Fatalf("run.started: %+v", res)
	}

	// 2. text.delta via JSON type fallback (no SSE event header).
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Data: `{"type":"text.delta","item_id":"item_1","delta":"hello "}`,
	})
	if len(res.Events) != 1 || res.Events[0].Kind != "agent.text.delta" {
		t.Fatalf("text.delta: %+v", res)
	}
	if at := res.Events[0].Payload.(*v1.AgentText); at.GetText() != "hello " || at.GetItemId() != "item_1" {
		t.Fatalf("unexpected AgentText: %+v", at)
	}

	// 3. reasoning.summary & plan.updated.
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "reasoning.summary",
		Data:  `{"item_id":"r_1","summary":"checking tests"}`,
	})
	if res.Events[0].Kind != "agent.reasoning.summary" || res.Events[0].Payload.(*v1.AgentText).GetText() != "checking tests" {
		t.Fatalf("reasoning.summary: %+v", res)
	}
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "plan.updated",
		Data:  `{"steps":[{"title":"Read code","state":"done"},{"title":"Edit","state":"running"}]}`,
	})
	if res.Events[0].Kind != "agent.plan" {
		t.Fatalf("plan.updated: %+v", res)
	}
	plan := res.Events[0].Payload.(*v1.AgentPlan)
	if len(plan.Steps) != 2 || plan.Steps[0].State != "completed" || plan.Steps[1].State != "in_progress" {
		t.Fatalf("unexpected plan steps: %+v", plan.Steps)
	}

	// 4. tool.started read tool (WriteIntent=false) vs shell/write tool (WriteIntent=true).
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "tool.started",
		Data:  `{"call_id":"c1","tool":"backlog.read","title":"Read backlog","input_summary":"project=p1"}`,
	})
	if res.Events[0].Kind != "agent.tool.started" || res.Events[0].WriteIntent {
		t.Fatalf("read tool should not set WriteIntent: %+v", res.Events[0])
	}
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "tool.started",
		Data:  `{"call_id":"c2","tool":"bash","title":"Run go test","input_summary":"go test ./..."}`,
	})
	if res.Events[0].Kind != "agent.tool.started" || !res.Events[0].WriteIntent {
		t.Fatalf("bash tool must set WriteIntent=true: %+v", res.Events[0])
	}

	// 5. tool.updated with permission & tool.ended with exit_code.
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "tool.updated",
		Data:  `{"call_id":"c2","tool":"bash","permission":"allowed","state":"running"}`,
	})
	if !strings.Contains(res.Events[0].Payload.(*v1.AgentTool).GetOutputSummary(), "permission: allowed") {
		t.Fatalf("expected permission in output_summary: %+v", res.Events[0].Payload)
	}
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "tool.ended",
		Data:  `{"call_id":"c2","tool":"bash","state":"succeeded","output_summary":"PASS","exit_code":0}`,
	})
	toolEnd := res.Events[0].Payload.(*v1.AgentTool)
	if res.Events[0].Kind != "agent.tool.ended" || toolEnd.GetExitCode() != 0 || toolEnd.GetState() != "succeeded" {
		t.Fatalf("tool.ended: %+v", toolEnd)
	}

	// 6. terminal.output (base64) & file.changed.
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "terminal.output",
		Data:  fmt.Sprintf(`{"call_id":"c2","data_base64":%q}`, base64.StdEncoding.EncodeToString([]byte("ok\n"))),
	})
	if res.Events[0].Kind != "agent.terminal.output" || !res.Events[0].WriteIntent || string(res.Events[0].Payload.(*v1.AgentTerminalOutput).GetData()) != "ok\n" {
		t.Fatalf("terminal.output: %+v", res.Events[0])
	}
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "file.changed",
		Data:  `{"path":"backend/main.go","change":"modified","additions":5,"deletions":2}`,
	})
	if res.Events[0].Kind != "agent.file.changed" || !res.Events[0].WriteIntent {
		t.Fatalf("file.changed: %+v", res.Events[0])
	}

	// 7. usage & question.
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "usage",
		Data:  `{"tokens_in":120,"tokens_out":45,"cost_micro":850}`,
	})
	if res.Events[0].Kind != "agent.usage" || res.Events[0].Usage == nil || res.Events[0].Usage.TokensIn != 120 {
		t.Fatalf("usage: %+v", res.Events[0])
	}
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "question",
		Data:  `{"question":"Deploy now?","options":["Yes","No"]}`,
	})
	if res.Events[0].Kind != "agent.question" || len(res.Events[0].Payload.(*v1.AgentQuestion).GetOptions()) != 2 {
		t.Fatalf("question: %+v", res.Events[0])
	}

	// 8. run.failed with rate_limit maps to quota + reset_at.
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{
		Event: "run.failed",
		Data:  `{"code":"rate_limit","message":"429 too many requests","reset_at":1760000000000}`,
	})
	if !res.Terminal || res.Events[0].Outcome == nil || res.Events[0].Outcome.EndReason != "quota" || res.Events[0].Outcome.ResetAt == nil {
		t.Fatalf("rate_limit mapping: %+v", res)
	}

	// 9. ping keepalive ignored; unknown event maps to "unmapped".
	if res := hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{Event: "ping"}); !res.Keepalive {
		t.Fatalf("expected ping keepalive")
	}
	res = hermes.MapSSEEvent(turnID, accountID, model, hermes.SSEEvent{Event: "vendor.custom_event", Data: `{}`})
	if len(res.Events) != 1 || res.Events[0].Kind != adapters.EventKindUnmapped || res.Events[0].RawBackendEvent != "vendor.custom_event" {
		t.Fatalf("unexpected unmapped result: %+v", res)
	}
}

func TestAdapterSteerInterruptDisconnectAndRateLimit(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC))

	t.Run("steer_and_complete", func(t *testing.T) {
		var (
			mu              sync.Mutex
			steerReceivedCh = make(chan string, 1)
			steerHeader     string
		)
		launcher := &fakeLauncher{
			handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get(hermes.SessionKeyHeader) == "" {
						http.Error(w, "missing session header", http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusOK)
				})
				mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set(hermes.RunIDHeader, "run_steer_1")
					flusher := w.(http.Flusher)
					_, _ = fmt.Fprint(w, "event: run.started\ndata: {\"run_id\":\"run_steer_1\"}\n\n")
					_, _ = fmt.Fprint(w, "event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"before \"}\n\n")
					flusher.Flush()

					select {
					case steered := <-steerReceivedCh:
						_, _ = fmt.Fprintf(w, "event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"steered:%s\"}\n\n", steered)
						_, _ = fmt.Fprint(w, "event: run.completed\ndata: {\"usage\":{\"tokens_in\":10,\"tokens_out\":20,\"cost_micro\":100}}\n\n")
						flusher.Flush()
					case <-r.Context().Done():
					}
				})
				mux.HandleFunc("/v1/runs/run_steer_1/steer", func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					steerHeader = r.Header.Get(hermes.SessionKeyHeader)
					mu.Unlock()
					var body struct {
						Text string `json:"text"`
					}
					_ = json.NewDecoder(r.Body).Decode(&body)
					steerReceivedCh <- body.Text
					w.WriteHeader(http.StatusAccepted)
				})
				return mux
			},
		}

		reg := metrics.NewRegistry(metrics.Options{BootID: "boot_1", Profile: "lean", Version: "test"})
		mrec, err := adapters.RegisterMetrics(reg)
		if err != nil {
			t.Fatalf("RegisterMetrics: %v", err)
		}
		pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
		ad, err := hermes.NewAdapter(hermes.AdapterConfig{
			ProcessManager: pm,
			Metrics:        mrec,
			Now:            clk.Now,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = ad.Shutdown(context.Background()) })

		ctx := context.Background()
		ref, err := ad.EnsureSession(ctx, adapters.SessionSpec{
			ThreadID: "thr_steer_01",
			OrgID:    "org1",
			Profile:  hermes.ProfileCoordinator,
		})
		if err != nil {
			t.Fatalf("EnsureSession: %v", err)
		}
		handle, err := ad.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_steer_01", Text: "initial"})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		evCh := ad.Events(handle)
		ev1 := <-evCh
		if ev1.Kind != "agent.text.delta" || ev1.Payload.(*v1.AgentText).GetText() != "before " {
			t.Fatalf("unexpected first event: %+v", ev1)
		}

		if err := ad.Steer(ctx, handle, "focus-on-tests"); err != nil {
			t.Fatalf("Steer: %v", err)
		}

		var gotDelta, gotEnded bool
		for ev := range evCh {
			if ev.Kind == "agent.text.delta" && ev.Payload.(*v1.AgentText).GetText() == "steered:focus-on-tests" {
				gotDelta = true
			}
			if ev.Kind == "turn.ended" && ev.Payload.(*v1.TurnPayload).GetTurn().GetState() == v1.TurnState_TURN_STATE_COMPLETED {
				gotEnded = true
			}
		}
		if !gotDelta || !gotEnded {
			t.Fatalf("expected steered delta and completed turn.ended; gotDelta=%v gotEnded=%v", gotDelta, gotEnded)
		}
		mu.Lock()
		if steerHeader != "thr_steer_01" {
			t.Fatalf("steer X-Hermes-Session-Key = %q, want thr_steer_01", steerHeader)
		}
		mu.Unlock()

		// Confirm C5 metrics render cleanly.
		var promBuf bytes.Buffer
		if err := reg.WriteText(&promBuf); err != nil {
			t.Fatalf("WriteText: %v", err)
		}
		if !strings.Contains(promBuf.String(), `guildhall_backend_events_total{kind="hermes",mapped="true"}`) {
			t.Fatalf("missing backend events metric in:\n%s", promBuf.String())
		}
	})

	t.Run("interrupt_emits_stopped", func(t *testing.T) {
		stoppedCh := make(chan struct{})
		launcher := &fakeLauncher{
			handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				// Return 404 on /v1/sessions to verify graceful fallback to lazy session on /v1/runs!
				mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
				mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					flusher := w.(http.Flusher)
					_, _ = fmt.Fprint(w, "event: run.started\ndata: {\"run_id\":\"run_stop_1\"}\n\n")
					_, _ = fmt.Fprint(w, "event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"working...\"}\n\n")
					flusher.Flush()
					select {
					case <-stoppedCh:
						_, _ = fmt.Fprint(w, "event: run.stopped\ndata: {\"reason\":\"user_stopped\"}\n\n")
						flusher.Flush()
					case <-r.Context().Done():
					}
				})
				mux.HandleFunc("/v1/runs/run_stop_1/stop", func(w http.ResponseWriter, _ *http.Request) {
					close(stoppedCh)
					w.WriteHeader(http.StatusAccepted)
				})
				return mux
			},
		}
		pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
		ad, err := hermes.NewAdapter(hermes.AdapterConfig{ProcessManager: pm, KillGrace: 500 * time.Millisecond})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = ad.Shutdown(context.Background()) })

		ref, err := ad.EnsureSession(context.Background(), adapters.SessionSpec{
			ThreadID: "01NO_PREFIX_THREAD", // verifies SessionKeyForThread adds "thr_"
			OrgID:    "org1",
		})
		if err != nil {
			t.Fatalf("EnsureSession: %v", err)
		}
		if ref.ID != "thr_01NO_PREFIX_THREAD" {
			t.Fatalf("ref.ID = %q, want thr_01NO_PREFIX_THREAD", ref.ID)
		}

		handle, err := ad.StartTurn(context.Background(), ref, adapters.TurnInput{TurnID: "trn_stop_1", Text: "long task"})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		evCh := ad.Events(handle)
		<-evCh // consume first delta (after run.started has set run_id)

		if err := ad.Interrupt(context.Background(), handle); err != nil {
			t.Fatalf("Interrupt: %v", err)
		}
		var final *v1.Turn
		for ev := range evCh {
			if ev.Kind == "turn.ended" {
				final = ev.Payload.(*v1.TurnPayload).GetTurn()
			}
		}
		if final == nil || final.GetState() != v1.TurnState_TURN_STATE_STOPPED {
			t.Fatalf("expected TURN_STATE_STOPPED, got %+v", final)
		}
	})

	t.Run("unexpected_disconnect_emits_backend_exited", func(t *testing.T) {
		launcher := &fakeLauncher{
			handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprint(w, "event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"partial\"}\n\n")
					// Close abruptly without run.completed!
				})
				return mux
			},
		}
		pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
		ad, err := hermes.NewAdapter(hermes.AdapterConfig{ProcessManager: pm})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = ad.Shutdown(context.Background()) })

		ref, err := ad.EnsureSession(context.Background(), adapters.SessionSpec{ThreadID: "thr_eof", OrgID: "org1"})
		if err != nil {
			t.Fatalf("EnsureSession: %v", err)
		}
		handle, err := ad.StartTurn(context.Background(), ref, adapters.TurnInput{TurnID: "trn_eof", Text: "crash mid-stream"})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}

		var gotEnded *v1.Turn
		for ev := range ad.Events(handle) {
			if ev.Kind == "turn.ended" {
				gotEnded = ev.Payload.(*v1.TurnPayload).GetTurn()
			}
		}
		if gotEnded == nil || gotEnded.GetState() != v1.TurnState_TURN_STATE_FAILED || gotEnded.GetEndReason() != "backend_exited" {
			t.Fatalf("expected TURN_STATE_FAILED/backend_exited on unexpected EOF, got %+v", gotEnded)
		}
	})

	t.Run("http_429_rate_limit_and_steer_409", func(t *testing.T) {
		launcher := &fakeLauncher{
			handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Retry-After", "60")
					http.Error(w, "rate limited", http.StatusTooManyRequests)
				})
				return mux
			},
		}
		pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
		ad, err := hermes.NewAdapter(hermes.AdapterConfig{ProcessManager: pm, Now: clk.Now})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = ad.Shutdown(context.Background()) })

		ref, err := ad.EnsureSession(context.Background(), adapters.SessionSpec{ThreadID: "thr_429", OrgID: "org1"})
		if err != nil {
			t.Fatalf("EnsureSession: %v", err)
		}
		_, err = ad.StartTurn(context.Background(), ref, adapters.TurnInput{TurnID: "trn_429", Text: "hi"})
		var ae *adapters.Error
		if !errors.Is(err, adapters.ErrRateLimited) || !errors.As(err, &ae) || ae.Reason != "quota" || ae.ResetAt == nil {
			t.Fatalf("expected ErrRateLimited/quota with ResetAt, got %v", err)
		}

		// Steer on non-existent turn returns ErrThreadBusyForSteer.
		if err := ad.Steer(context.Background(), adapters.TurnHandle{TurnID: "trn_missing"}, "hi"); !errors.Is(err, adapters.ErrThreadBusyForSteer) {
			t.Fatalf("expected ErrThreadBusyForSteer, got %v", err)
		}
	})

	t.Run("reporter_concurrent_run_cap_enforced", func(t *testing.T) {
		release := make(chan struct{})
		launcher := &fakeLauncher{
			handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					flusher := w.(http.Flusher)
					_, _ = fmt.Fprint(w, "event: run.started\ndata: {\"run_id\":\"run_rep\"}\n\n")
					flusher.Flush()
					select {
					case <-release:
						_, _ = fmt.Fprint(w, "event: run.completed\ndata: {}\n\n")
						flusher.Flush()
					case <-r.Context().Done():
					}
				})
				return mux
			},
		}
		// Lean has ReporterRuns == 1.
		pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
		ad, err := hermes.NewAdapter(hermes.AdapterConfig{ProcessManager: pm})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() {
			close(release)
			_ = ad.Shutdown(context.Background())
		})

		ref1, err := ad.EnsureSession(context.Background(), adapters.SessionSpec{ThreadID: "thr_rep1", OrgID: "org1", Profile: hermes.ProfileReporter})
		if err != nil {
			t.Fatalf("EnsureSession rep1: %v", err)
		}
		if _, err := ad.StartTurn(context.Background(), ref1, adapters.TurnInput{TurnID: "trn_rep1", Text: "brief"}); err != nil {
			t.Fatalf("StartTurn rep1: %v", err)
		}

		// Second concurrent reporter run on lean must be rejected with ErrProfileLimit!
		ref2, err := ad.EnsureSession(context.Background(), adapters.SessionSpec{ThreadID: "thr_rep2", OrgID: "org1", Profile: hermes.ProfileReporter})
		if err != nil {
			t.Fatalf("EnsureSession rep2: %v", err)
		}
		if _, err := ad.StartTurn(context.Background(), ref2, adapters.TurnInput{TurnID: "trn_rep2", Text: "18:00 report"}); !errors.Is(err, adapters.ErrProfileLimit) {
			t.Fatalf("expected ErrProfileLimit on 2nd concurrent reporter run on lean, got %v", err)
		}
	})

	t.Run("unmapped_event_flood_sampled_and_hibernate_shared_process", func(t *testing.T) {
		launcher := &fakeLauncher{
			handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
				mux := http.NewServeMux()
				mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
				mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					flusher := w.(http.Flusher)
					for i := 0; i < 120; i++ {
						_, _ = fmt.Fprintf(w, "event: vendor.mystery_%d\ndata: {}\n\n", i)
					}
					_, _ = fmt.Fprint(w, "event: text.delta\ndata: {\"item_id\":\"m1\",\"delta\":\"survived\"}\n\n")
					_, _ = fmt.Fprint(w, "event: run.completed\ndata: {}\n\n")
					flusher.Flush()
				})
				return mux
			},
		}
		reg := metrics.NewRegistry(metrics.Options{BootID: "boot_2", Profile: "lean", Version: "test"})
		mrec, err := adapters.RegisterMetrics(reg)
		if err != nil {
			t.Fatalf("RegisterMetrics: %v", err)
		}
		pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, launcher)
		ad, err := hermes.NewAdapter(hermes.AdapterConfig{ProcessManager: pm, Metrics: mrec})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		t.Cleanup(func() { _ = ad.Shutdown(context.Background()) })

		ctx := context.Background()
		ref1, err := ad.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_flood_1", OrgID: "org1"})
		if err != nil {
			t.Fatalf("EnsureSession 1: %v", err)
		}
		ref2, err := ad.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_flood_2", OrgID: "org1"})
		if err != nil {
			t.Fatalf("EnsureSession 2: %v", err)
		}

		h, err := ad.StartTurn(ctx, ref1, adapters.TurnInput{TurnID: "trn_flood", Text: "go"})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		var unmapped, completed int
		for ev := range ad.Events(h) {
			if ev.Kind == adapters.EventKindUnmapped {
				unmapped++
			}
			if ev.Kind == "turn.ended" && ev.Payload.(*v1.TurnPayload).GetTurn().GetState() == v1.TurnState_TURN_STATE_COMPLETED {
				completed++
			}
		}
		if unmapped != 120 || completed != 1 {
			t.Fatalf("expected 120 unmapped + 1 completed, got unmapped=%d completed=%d", unmapped, completed)
		}

		var prom bytes.Buffer
		if err := reg.WriteText(&prom); err != nil {
			t.Fatalf("WriteText: %v", err)
		}
		if !strings.Contains(prom.String(), `guildhall_backend_events_total{kind="hermes",mapped="false"} 120`) {
			t.Fatalf("expected 120 unmapped events metric, got:\n%s", prom.String())
		}

		// Hibernating ref1 keeps shared process alive for ref2; hibernating ref2 stops it.
		if err := ad.Hibernate(ctx, ref1); err != nil {
			t.Fatalf("Hibernate ref1: %v", err)
		}
		if len(pm.Snapshot()) != 1 {
			t.Fatalf("expected shared process still alive for ref2, got %+v", pm.Snapshot())
		}
		if err := ad.Hibernate(ctx, ref2); err != nil {
			t.Fatalf("Hibernate ref2: %v", err)
		}
		if len(pm.Snapshot()) != 0 {
			t.Fatalf("expected process stopped after last session hibernated, got %+v", pm.Snapshot())
		}
	})
}
