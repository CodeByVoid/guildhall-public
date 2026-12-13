package testkit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
)

// HermesSSEFrame describes one Server-Sent Event frame emitted by FakeHermes.
type HermesSSEFrame struct {
	Event   string        // SSE event name (e.g. "text.delta", "tool.started", "run.completed")
	Data    any           // marshaled to JSON unless string or json.RawMessage
	ID      string        // optional SSE id
	Comment string        // optional SSE :comment keepalive (emitted instead of event/data if Event=="" && Data==nil)
	Delay   time.Duration // optional delay before sending this frame
}

// HermesRunScript configures how FakeHermes responds to one POST /v1/runs call.
type HermesRunScript struct {
	// RunID overrides the generated run ID (optional).
	RunID string
	// HTTPStatus forces a non-200 HTTP response (e.g. 429, 503, 500) instead of streaming SSE.
	HTTPStatus int
	// HTTPBody is written when HTTPStatus != 0.
	HTTPBody string
	// RetryAfterSeconds sets the Retry-After header when HTTPStatus == 429.
	RetryAfterSeconds int

	// EventDelay is applied before each frame when the frame has no explicit Delay.
	EventDelay time.Duration
	// Frames are emitted in order after `run.started` (unless OmitRunStarted is true).
	Frames []HermesSSEFrame
	// OmitRunStarted suppresses the automatic initial `run.started` SSE event.
	OmitRunStarted bool

	// WaitForSteer pauses the SSE stream after Frames until POST /v1/runs/{run_id}/steer arrives
	// (or /stop / client disconnect). After Steer arrives, OnSteerFrames (or a default acknowledgement)
	// are emitted and the run completes.
	WaitForSteer  bool
	OnSteerFrames []HermesSSEFrame
	// SteerHTTPStatus overrides the HTTP status returned by POST /v1/runs/{run_id}/steer (e.g. 409, 501).
	SteerHTTPStatus int

	// WaitForStop pauses the SSE stream after Frames (emitting periodic deltas if RepeatDelta != "")
	// until POST /v1/runs/{run_id}/stop arrives or the client cancels.
	WaitForStop   bool
	RepeatDelta   string
	RepeatEvery   time.Duration
	OnStopFrames  []HermesSSEFrame
	DropMidStream bool // if true, closes the SSE response abruptly without a terminal event
}

// HermesRecordedSession records a POST /v1/sessions call received by FakeHermes.
type HermesRecordedSession struct {
	SessionKey string
	Profile    string
	Model      string
	Effort     string
	Headers    http.Header
	RawBody    string
}

// HermesRecordedRun records a POST /v1/runs call received by FakeHermes.
type HermesRecordedRun struct {
	RunID      string
	SessionKey string
	TurnID     string
	Input      string
	Model      string
	Effort     string
	MCPURL     string
	HasMCPTok  bool
	Headers    http.Header
	RawBody    string
}

// HermesRecordedSteer records a POST /v1/runs/{run_id}/steer call received by FakeHermes.
type HermesRecordedSteer struct {
	RunID      string
	SessionKey string
	Text       string
	RawBody    string
}

// HermesRecordedStop records a POST /v1/runs/{run_id}/stop call received by FakeHermes.
type HermesRecordedStop struct {
	RunID      string
	SessionKey string
}

type fakeHermesActiveRun struct {
	runID   string
	script  HermesRunScript
	steerCh chan string
	stopCh  chan struct{}
	stopMu  sync.Once
}

func (r *fakeHermesActiveRun) signalStop() {
	r.stopMu.Do(func() { close(r.stopCh) })
}

// FakeHermes is a loopback HTTP/SSE test server implementing the exact Guild Hall Hermes protocol
// (backend/internal/adapters/mapping.md) with scripted replays, tool calls, steer, stop/interrupt,
// error injection, latency simulation, and full request capture for sender-identity leak checks.
type FakeHermes struct {
	srv *httptest.Server

	mu              sync.Mutex
	healthStatus    int
	sessionStatus   int
	defaultScript   HermesRunScript
	queuedScripts   []HermesRunScript
	sessionScripts  map[string][]HermesRunScript // sessionKey -> FIFO queue
	activeRuns      map[string]*fakeHermesActiveRun
	recordedSess    []HermesRecordedSession
	recordedRuns    []HermesRecordedRun
	recordedSteers  []HermesRecordedSteer
	recordedStops   []HermesRecordedStop
	runCounter      atomic.Int64
	pidCounter      atomic.Int32
	closed          bool
	activeStreamWG  sync.WaitGroup
	shutdownTrigger chan struct{}
	shutdownOnce    sync.Once
}

// NewFakeHermes starts a loopback HTTP/SSE FakeHermes server ready for immediate use.
// Call Close() when finished to stop all active streams cleanly with zero goroutine leaks.
func NewFakeHermes() *FakeHermes {
	fh := &FakeHermes{
		healthStatus:    http.StatusOK,
		sessionStatus:   http.StatusOK,
		defaultScript:   DefaultHermesScript(),
		sessionScripts:  make(map[string][]HermesRunScript),
		activeRuns:      make(map[string]*fakeHermesActiveRun),
		shutdownTrigger: make(chan struct{}),
	}
	fh.pidCounter.Store(41000)
	fh.srv = httptest.NewServer(http.HandlerFunc(fh.serveHTTP))
	return fh
}

// DefaultHermesScript returns a realistic multi-frame Hermes replay script exercising reasoning,
// plan steps, a tool call, streaming text deltas, usage, and clean completion.
func DefaultHermesScript() HermesRunScript {
	exitZero := int32(0)
	return HermesRunScript{
		EventDelay: 5 * time.Millisecond,
		Frames: []HermesSSEFrame{
			{Event: "reasoning.summary", Data: map[string]any{
				"item_id": "rsn_1",
				"text":    "Checking project context and drafting response.",
			}},
			{Event: "plan.updated", Data: map[string]any{
				"steps": []map[string]any{
					{"title": "Inspect workspace", "state": "completed"},
					{"title": "Draft reply", "state": "in_progress"},
				},
			}},
			{Event: "tool.started", Data: map[string]any{
				"call_id":       "call_1",
				"tool":          "read_file",
				"title":         "Read README.md",
				"input_summary": "README.md",
			}},
			{Event: "tool.ended", Data: map[string]any{
				"call_id":        "call_1",
				"tool":           "read_file",
				"title":          "Read README.md",
				"output_summary": "42 lines",
				"state":          "succeeded",
				"exit_code":      exitZero,
			}},
			{Event: "text.delta", Data: map[string]any{"item_id": "msg_1", "delta": "Hello from "}},
			{Event: "text.delta", Data: map[string]any{"item_id": "msg_1", "delta": "FakeHermes. "}},
			{Event: "text.delta", Data: map[string]any{"item_id": "msg_1", "delta": "All checks look good."}},
			{Event: "usage", Data: map[string]any{
				"tokens_in":  320,
				"tokens_out": 84,
				"cost_micro": 1450,
				"model":      "claude-sonnet-4-6",
			}},
			{Event: "run.completed", Data: map[string]any{
				"item_id":    "msg_1",
				"final_text": "Hello from FakeHermes. All checks look good.",
				"usage": map[string]any{
					"tokens_in":  320,
					"tokens_out": 84,
					"cost_micro": 1450,
					"model":      "claude-sonnet-4-6",
				},
			}},
		},
	}
}

// URL returns the loopback HTTP base URL of FakeHermes (e.g. "http://127.0.0.1:<port>").
func (f *FakeHermes) URL() string { return f.srv.URL }

// Close terminates any in-flight SSE streams and shuts down the underlying httptest.Server.
func (f *FakeHermes) Close() {
	f.shutdownOnce.Do(func() {
		f.mu.Lock()
		f.closed = true
		for _, r := range f.activeRuns {
			r.signalStop()
		}
		f.mu.Unlock()
		close(f.shutdownTrigger)
	})
	f.activeStreamWG.Wait()
	f.srv.Close()
}

// SetHealthStatus configures the HTTP status code returned by GET /health (default 200).
func (f *FakeHermes) SetHealthStatus(code int) {
	f.mu.Lock()
	f.healthStatus = code
	f.mu.Unlock()
}

// SetSessionStatus configures the HTTP status code returned by POST /v1/sessions (default 200).
// Setting 404/405/501 tests hermes.Adapter's lazy-session fallback.
func (f *FakeHermes) SetSessionStatus(code int) {
	f.mu.Lock()
	f.sessionStatus = code
	f.mu.Unlock()
}

// SetDefaultScript sets the fallback script used when no queued or per-session script matches.
func (f *FakeHermes) SetDefaultScript(script HermesRunScript) {
	f.mu.Lock()
	f.defaultScript = script
	f.mu.Unlock()
}

// EnqueueScript appends one or more FIFO scripts consumed by subsequent POST /v1/runs requests.
func (f *FakeHermes) EnqueueScript(scripts ...HermesRunScript) {
	f.mu.Lock()
	f.queuedScripts = append(f.queuedScripts, scripts...)
	f.mu.Unlock()
}

// EnqueueSessionScript appends scripts scoped to a specific X-Hermes-Session-Key (e.g. "thr_fake_busy").
func (f *FakeHermes) EnqueueSessionScript(sessionKey string, scripts ...HermesRunScript) {
	f.mu.Lock()
	f.sessionScripts[sessionKey] = append(f.sessionScripts[sessionKey], scripts...)
	f.mu.Unlock()
}

// ProcessLauncher returns a hermes.ProcessLauncher wired directly to this FakeHermes endpoint so
// real hermes.ProcessManager + hermes.Adapter instances drive HTTP/SSE turns against FakeHermes.
func (f *FakeHermes) ProcessLauncher() hermes.ProcessLauncher {
	return fakeHermesLauncher{fh: f}
}

type fakeHermesLauncher struct {
	fh *FakeHermes
}

func (l fakeHermesLauncher) Start(_ context.Context, _ hermes.ProcessStartSpec) (hermes.RunningProcess, error) {
	pid := int(l.fh.pidCounter.Add(1))
	return hermes.RunningProcess{
		Endpoint: l.fh.URL(),
		PID:      pid,
		Stop: func(context.Context) error {
			return nil
		},
	}, nil
}

// RecordedSessions returns a snapshot of all POST /v1/sessions calls received.
func (f *FakeHermes) RecordedSessions() []HermesRecordedSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]HermesRecordedSession, len(f.recordedSess))
	copy(out, f.recordedSess)
	return out
}

// RecordedRuns returns a snapshot of all POST /v1/runs calls received.
func (f *FakeHermes) RecordedRuns() []HermesRecordedRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]HermesRecordedRun, len(f.recordedRuns))
	copy(out, f.recordedRuns)
	return out
}

// RecordedSteers returns a snapshot of all POST /v1/runs/{id}/steer calls received.
func (f *FakeHermes) RecordedSteers() []HermesRecordedSteer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]HermesRecordedSteer, len(f.recordedSteers))
	copy(out, f.recordedSteers)
	return out
}

// RecordedStops returns a snapshot of all POST /v1/runs/{id}/stop calls received.
func (f *FakeHermes) RecordedStops() []HermesRecordedStop {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]HermesRecordedStop, len(f.recordedStops))
	copy(out, f.recordedStops)
	return out
}

// ResetRecordings clears all recorded session/run/steer/stop calls.
func (f *FakeHermes) ResetRecordings() {
	f.mu.Lock()
	f.recordedSess = nil
	f.recordedRuns = nil
	f.recordedSteers = nil
	f.recordedStops = nil
	f.mu.Unlock()
}

func (f *FakeHermes) popScriptLocked(sessionKey string) HermesRunScript {
	if q := f.sessionScripts[sessionKey]; len(q) > 0 {
		sc := q[0]
		if len(q) == 1 {
			delete(f.sessionScripts, sessionKey)
		} else {
			f.sessionScripts[sessionKey] = q[1:]
		}
		return sc
	}
	if len(f.queuedScripts) > 0 {
		sc := f.queuedScripts[0]
		f.queuedScripts = f.queuedScripts[1:]
		return sc
	}
	return f.defaultScript
}

func (f *FakeHermes) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/health":
		f.handleHealth(w)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/sessions":
		f.handleSession(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/runs":
		f.handleRun(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/runs/") && strings.HasSuffix(r.URL.Path, "/steer"):
		f.handleSteer(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/runs/") && strings.HasSuffix(r.URL.Path, "/stop"):
		f.handleStop(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *FakeHermes) handleHealth(w http.ResponseWriter) {
	f.mu.Lock()
	code := f.healthStatus
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if code >= 200 && code < 300 {
		_, _ = io.WriteString(w, `{"status":"ok","backend":"fake-hermes"}`)
	} else {
		_, _ = io.WriteString(w, `{"status":"unhealthy"}`)
	}
}

func (f *FakeHermes) handleSession(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req struct {
		SessionKey string `json:"session_key"`
		Profile    string `json:"profile"`
		Model      string `json:"model"`
		Effort     string `json:"effort"`
	}
	_ = json.Unmarshal(raw, &req)
	sessKey := r.Header.Get(hermes.SessionKeyHeader)
	if sessKey == "" {
		sessKey = req.SessionKey
	}

	f.mu.Lock()
	status := f.sessionStatus
	f.recordedSess = append(f.recordedSess, HermesRecordedSession{
		SessionKey: sessKey,
		Profile:    req.Profile,
		Model:      req.Model,
		Effort:     req.Effort,
		Headers:    r.Header.Clone(),
		RawBody:    string(raw),
	})
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status >= 200 && status < 300 {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"session_key": sessKey,
			"status":      "ready",
		})
	} else {
		_, _ = io.WriteString(w, `{"error":"session_error"}`)
	}
}

func (f *FakeHermes) handleRun(w http.ResponseWriter, r *http.Request) {
	f.activeStreamWG.Add(1)
	defer f.activeStreamWG.Done()

	raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	var body struct {
		TurnID string `json:"turn_id"`
		Input  string `json:"input"`
		Model  string `json:"model"`
		Effort string `json:"effort"`
		MCPURL string `json:"mcp_url"`
	}
	_ = json.Unmarshal(raw, &body)
	sessKey := r.Header.Get(hermes.SessionKeyHeader)

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	script := f.popScriptLocked(sessKey)
	runID := script.RunID
	if runID == "" {
		runID = fmt.Sprintf("run_fake_%d", f.runCounter.Add(1))
	}
	f.recordedRuns = append(f.recordedRuns, HermesRecordedRun{
		RunID:      runID,
		SessionKey: sessKey,
		TurnID:     body.TurnID,
		Input:      body.Input,
		Model:      body.Model,
		Effort:     body.Effort,
		MCPURL:     body.MCPURL,
		HasMCPTok:  strings.TrimSpace(r.Header.Get(hermes.MCPTokenHeader)) != "",
		Headers:    r.Header.Clone(),
		RawBody:    string(raw),
	})
	if script.HTTPStatus != 0 {
		f.mu.Unlock()
		if script.RetryAfterSeconds > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(script.RetryAfterSeconds))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(script.HTTPStatus)
		if script.HTTPBody != "" {
			_, _ = io.WriteString(w, script.HTTPBody)
		} else {
			_, _ = fmt.Fprintf(w, `{"error":"simulated_http_%d"}`, script.HTTPStatus)
		}
		return
	}
	active := &fakeHermesActiveRun{
		runID:   runID,
		script:  script,
		steerCh: make(chan string, 8),
		stopCh:  make(chan struct{}),
	}
	f.activeRuns[runID] = active
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		delete(f.activeRuns, runID)
		f.mu.Unlock()
	}()

	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set(hermes.RunIDHeader, runID)
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}

	writeFrame := func(fr HermesSSEFrame) bool {
		delay := fr.Delay
		if delay == 0 {
			delay = script.EventDelay
		}
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return false
			case <-f.shutdownTrigger:
				timer.Stop()
				return false
			case <-active.stopCh:
				timer.Stop()
				f.emitStopFrames(w, flusher, script)
				return false
			}
		}
		if err := writeSSEFrame(w, fr); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}

	if !script.OmitRunStarted {
		_ = writeSSEFrame(w, HermesSSEFrame{
			Event: "run.started",
			Data: map[string]any{
				"run_id":      runID,
				"session_key": sessKey,
				"model":       body.Model,
			},
		})
		if flusher != nil {
			flusher.Flush()
		}
	}

	for _, fr := range script.Frames {
		if !writeFrame(fr) {
			return
		}
	}

	if script.DropMidStream {
		return
	}

	if script.WaitForSteer {
		select {
		case steerText := <-active.steerCh:
			frames := script.OnSteerFrames
			if len(frames) == 0 {
				frames = []HermesSSEFrame{
					{Event: "text.delta", Data: map[string]any{
						"item_id": "msg_steer",
						"delta":   "Adjusted direction: " + steerText,
					}},
					{Event: "run.completed", Data: map[string]any{
						"item_id":    "msg_steer",
						"final_text": "Adjusted direction: " + steerText,
					}},
				}
			}
			for _, fr := range frames {
				if !writeFrame(fr) {
					return
				}
			}
			return
		case <-active.stopCh:
			f.emitStopFrames(w, flusher, script)
			return
		case <-r.Context().Done():
			return
		case <-f.shutdownTrigger:
			return
		}
	}

	if script.WaitForStop {
		interval := script.RepeatEvery
		if interval <= 0 {
			interval = 50 * time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-active.stopCh:
				f.emitStopFrames(w, flusher, script)
				return
			case <-r.Context().Done():
				return
			case <-f.shutdownTrigger:
				return
			case <-ticker.C:
				if script.RepeatDelta != "" {
					_ = writeSSEFrame(w, HermesSSEFrame{
						Event: "text.delta",
						Data:  map[string]any{"item_id": "msg_1", "delta": script.RepeatDelta},
					})
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		}
	}
}

func (f *FakeHermes) emitStopFrames(w http.ResponseWriter, flusher http.Flusher, script HermesRunScript) {
	frames := script.OnStopFrames
	if len(frames) == 0 {
		frames = []HermesSSEFrame{
			{Event: "run.stopped", Data: map[string]any{"reason": "stopped"}},
		}
	}
	for _, fr := range frames {
		_ = writeSSEFrame(w, fr)
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func (f *FakeHermes) handleSteer(w http.ResponseWriter, r *http.Request) {
	runID := extractRunIDFromPath(r.URL.Path, "/steer")
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &req)
	sessKey := r.Header.Get(hermes.SessionKeyHeader)

	f.mu.Lock()
	f.recordedSteers = append(f.recordedSteers, HermesRecordedSteer{
		RunID:      runID,
		SessionKey: sessKey,
		Text:       req.Text,
		RawBody:    string(raw),
	})
	active, ok := f.activeRuns[runID]
	f.mu.Unlock()

	if !ok {
		http.Error(w, `{"error":"run_not_found"}`, http.StatusNotFound)
		return
	}
	if active.script.SteerHTTPStatus != 0 {
		w.WriteHeader(active.script.SteerHTTPStatus)
		_, _ = fmt.Fprintf(w, `{"error":"steer_status_%d"}`, active.script.SteerHTTPStatus)
		return
	}
	select {
	case active.steerCh <- req.Text:
	default:
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"status":"steered"}`)
}

func (f *FakeHermes) handleStop(w http.ResponseWriter, r *http.Request) {
	runID := extractRunIDFromPath(r.URL.Path, "/stop")
	sessKey := r.Header.Get(hermes.SessionKeyHeader)

	f.mu.Lock()
	f.recordedStops = append(f.recordedStops, HermesRecordedStop{
		RunID:      runID,
		SessionKey: sessKey,
	})
	active, ok := f.activeRuns[runID]
	f.mu.Unlock()

	if !ok {
		http.Error(w, `{"error":"run_not_found"}`, http.StatusNotFound)
		return
	}
	active.signalStop()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"status":"stopping"}`)
}

func extractRunIDFromPath(path, suffix string) string {
	trimmed := strings.TrimPrefix(path, "/v1/runs/")
	trimmed = strings.TrimSuffix(trimmed, suffix)
	return trimmed
}

func writeSSEFrame(w io.Writer, fr HermesSSEFrame) error {
	if fr.Comment != "" && fr.Event == "" && fr.Data == nil {
		_, err := fmt.Fprintf(w, ": %s\n\n", fr.Comment)
		return err
	}
	var sb strings.Builder
	if fr.ID != "" {
		sb.WriteString("id: ")
		sb.WriteString(fr.ID)
		sb.WriteByte('\n')
	}
	if fr.Event != "" {
		sb.WriteString("event: ")
		sb.WriteString(fr.Event)
		sb.WriteByte('\n')
	}
	var payload string
	switch v := fr.Data.(type) {
	case nil:
		payload = "{}"
	case string:
		payload = v
	case json.RawMessage:
		payload = string(v)
	case []byte:
		payload = string(v)
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("testkit: marshal hermes SSE frame %q: %w", fr.Event, err)
		}
		payload = string(raw)
	}
	for _, line := range strings.Split(payload, "\n") {
		sb.WriteString("data: ")
		sb.WriteString(line)
		sb.WriteByte('\n')
	}
	sb.WriteByte('\n')
	_, err := io.WriteString(w, sb.String())
	return err
}
