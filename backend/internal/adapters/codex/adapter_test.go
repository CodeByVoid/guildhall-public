package codex_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/codex"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// --- Test fakes & bridges ---

type fakeMetrics struct {
	mu           sync.Mutex
	processes    map[string]int
	starts       map[string]int
	mapped       map[string]int
	unmapped     map[string]int
	hibernations map[string]int
}

func newFakeMetrics() *fakeMetrics {
	return &fakeMetrics{
		processes:    make(map[string]int),
		starts:       make(map[string]int),
		mapped:       make(map[string]int),
		unmapped:     make(map[string]int),
		hibernations: make(map[string]int),
	}
}

func (m *fakeMetrics) SetProcesses(kind string, count int) {
	m.mu.Lock()
	m.processes[kind] = count
	m.mu.Unlock()
}
func (m *fakeMetrics) IncStart(kind, result string) {
	m.mu.Lock()
	m.starts[kind+":"+result]++
	m.mu.Unlock()
}
func (m *fakeMetrics) ObserveStartDuration(time.Duration) {}
func (m *fakeMetrics) IncEvent(kind string, mapped bool) {
	m.mu.Lock()
	if mapped {
		m.mapped[kind]++
	} else {
		m.unmapped[kind]++
	}
	m.mu.Unlock()
}
func (m *fakeMetrics) IncHibernation(kind, reason string) {
	m.mu.Lock()
	m.hibernations[kind+":"+reason]++
	m.mu.Unlock()
}

type multiMetrics []adapters.MetricsRecorder

func (mm multiMetrics) SetProcesses(kind string, count int) {
	for _, m := range mm {
		m.SetProcesses(kind, count)
	}
}
func (mm multiMetrics) IncStart(kind, result string) {
	for _, m := range mm {
		m.IncStart(kind, result)
	}
}
func (mm multiMetrics) ObserveStartDuration(d time.Duration) {
	for _, m := range mm {
		m.ObserveStartDuration(d)
	}
}
func (mm multiMetrics) IncEvent(kind string, mapped bool) {
	for _, m := range mm {
		m.IncEvent(kind, mapped)
	}
}
func (mm multiMetrics) IncHibernation(kind, reason string) {
	for _, m := range mm {
		m.IncHibernation(kind, reason)
	}
}

type fakeAuditSink struct {
	mu     sync.Mutex
	events []codex.AuditEvent
}

func (s *fakeAuditSink) Record(_ context.Context, ev codex.AuditEvent) error {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	return nil
}

// testkitCodexLauncher bridges WP-024's testkit.FakeCodex into codex.ProcessLauncher,
// tracking per-org launches, peak concurrent processes, and allowing forced crash injection.
type testkitCodexLauncher struct {
	mu          sync.Mutex
	fakesByOrg  map[string]*testkit.FakeCodex
	defaultFake *testkit.FakeCodex
	specs       []codex.ProcessStartSpec
	procs       []*testkitCodexProc
	liveCount   int
	peakLive    int
}

func newTestkitCodexLauncher(defaultFake *testkit.FakeCodex) *testkitCodexLauncher {
	return &testkitCodexLauncher{
		fakesByOrg:  make(map[string]*testkit.FakeCodex),
		defaultFake: defaultFake,
	}
}

func (l *testkitCodexLauncher) Start(ctx context.Context, spec codex.ProcessStartSpec) (codex.Process, error) {
	l.mu.Lock()
	l.specs = append(l.specs, spec)
	fc := l.fakesByOrg[spec.OrgID]
	if fc == nil {
		if l.defaultFake != nil {
			fc = l.defaultFake
		} else {
			fc = testkit.NewFakeCodex()
		}
	}
	l.liveCount++
	if l.liveCount > l.peakLive {
		l.peakLive = l.liveCount
	}
	pid := 7000 + len(l.specs)
	l.mu.Unlock()

	p := fc.Start(ctx)
	wrapped := &testkitCodexProc{
		pid: pid,
		p:   p,
		onClose: func() {
			l.mu.Lock()
			l.liveCount--
			l.mu.Unlock()
		},
	}
	l.mu.Lock()
	l.procs = append(l.procs, wrapped)
	l.mu.Unlock()
	return wrapped, nil
}

type testkitCodexProc struct {
	pid     int
	p       *testkit.CodexProcess
	onClose func()
	once    sync.Once
}

func (w *testkitCodexProc) PID() int              { return w.pid }
func (w *testkitCodexProc) Stdin() io.WriteCloser { return w.p.Stdin }
func (w *testkitCodexProc) Stdout() io.ReadCloser { return w.p.Stdout }
func (w *testkitCodexProc) Stderr() io.ReadCloser { return nil }
func (w *testkitCodexProc) Kill(_ context.Context) error {
	err := w.p.Close()
	w.once.Do(w.onClose)
	return err
}
func (w *testkitCodexProc) Wait() error { return nil }

// scriptedRPCProc is a full bidirectional JSON-RPC fake process supporting server-to-client
// approval requests, raw JSONL fixture replay, and crash simulation.
type scriptedRPCProc struct {
	pid      int
	stdinR   *io.PipeReader
	stdinW   *io.PipeWriter
	stdoutR  *io.PipeReader
	stdoutW  *io.PipeWriter
	stderrR  *io.PipeReader
	stderrW  *io.PipeWriter
	outCh    chan []byte
	outMu    sync.Mutex
	closed   bool
	doneCh   chan error
	once     sync.Once
	waitOnce sync.Once
	waitErr  error

	mu        sync.Mutex
	responses map[string]map[string]any // id -> response from client to server request
	respCh    chan string
}

func newScriptedRPCProc(pid int, onMessage func(p *scriptedRPCProc, msg map[string]any)) *scriptedRPCProc {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	p := &scriptedRPCProc{
		pid:       pid,
		stdinR:    stdinR,
		stdinW:    stdinW,
		stdoutR:   stdoutR,
		stdoutW:   stdoutW,
		stderrR:   stderrR,
		stderrW:   stderrW,
		outCh:     make(chan []byte, 128),
		doneCh:    make(chan error, 1),
		responses: make(map[string]map[string]any),
		respCh:    make(chan string, 32),
	}
	go func() {
		for raw := range p.outCh {
			if _, err := p.stdoutW.Write(raw); err != nil {
				break
			}
		}
		_ = p.stdoutW.Close()
	}()
	go func() {
		sc := bufio.NewScanner(stdinR)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var msg map[string]any
			if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
				continue
			}
			// Record responses to server-initiated requests.
			if _, hasMethod := msg["method"]; !hasMethod && msg["id"] != nil {
				idKey := fmt.Sprintf("%v", msg["id"])
				p.mu.Lock()
				p.responses[idKey] = msg
				p.mu.Unlock()
				p.respCh <- idKey
				continue
			}
			if onMessage != nil {
				onMessage(p, msg)
			}
		}
	}()
	return p
}

func (p *scriptedRPCProc) send(v any) {
	var raw []byte
	switch x := v.(type) {
	case string:
		raw = []byte(x)
	case []byte:
		raw = x
	default:
		raw, _ = json.Marshal(v)
	}
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		raw = append(raw, '\n')
	}
	p.outMu.Lock()
	if !p.closed {
		p.outCh <- raw
	}
	p.outMu.Unlock()
}

func (p *scriptedRPCProc) finish(err error) {
	p.once.Do(func() {
		p.outMu.Lock()
		if !p.closed {
			p.closed = true
			close(p.outCh)
		}
		p.outMu.Unlock()
		_ = p.stderrW.Close()
		_ = p.stdinR.Close()
		p.doneCh <- err
	})
}

func (p *scriptedRPCProc) PID() int              { return p.pid }
func (p *scriptedRPCProc) Stdin() io.WriteCloser { return p.stdinW }
func (p *scriptedRPCProc) Stdout() io.ReadCloser { return p.stdoutR }
func (p *scriptedRPCProc) Stderr() io.ReadCloser { return p.stderrR }
func (p *scriptedRPCProc) Kill(_ context.Context) error {
	_ = p.stdinW.Close()
	p.finish(errors.New("killed"))
	return nil
}
func (p *scriptedRPCProc) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = <-p.doneCh
	})
	return p.waitErr
}

type funcLauncher struct {
	mu      sync.Mutex
	specs   []codex.ProcessStartSpec
	startFn func(ctx context.Context, spec codex.ProcessStartSpec) (codex.Process, error)
}

func (l *funcLauncher) Start(ctx context.Context, spec codex.ProcessStartSpec) (codex.Process, error) {
	l.mu.Lock()
	l.specs = append(l.specs, spec)
	l.mu.Unlock()
	return l.startFn(ctx, spec)
}

func drainEvents(t *testing.T, ch <-chan adapters.AdapterEvent) []adapters.AdapterEvent {
	t.Helper()
	var out []adapters.AdapterEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-deadline:
			t.Fatalf("timed out waiting for codex turn event stream to close (got %d events)", len(out))
		}
	}
}

func loadFixtureLines(t *testing.T, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// --- Tests ---

func TestCodex_RecordedSessionReplayAndMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	fixtureLines := loadFixtureLines(t, "recorded_session.jsonl")
	reg := metrics.NewRegistry(metrics.Options{})
	promMetrics, err := adapters.RegisterMetrics(reg)
	if err != nil {
		t.Fatalf("RegisterMetrics: %v", err)
	}
	fm := newFakeMetrics()
	auditSink := &fakeAuditSink{}

	launcher := &funcLauncher{
		startFn: func(_ context.Context, _ codex.ProcessStartSpec) (codex.Process, error) {
			return newScriptedRPCProc(8101, func(p *scriptedRPCProc, msg map[string]any) {
				switch msg["method"] {
				case "initialize":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"serverInfo": map[string]any{"name": "recorded-codex"}}})
				case "thread/start":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"thread": map[string]any{"id": "cdx_rec_thr_1"}}})
				case "turn/start":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"turn": map[string]any{"id": "trn_rec_1", "status": "inProgress"}}})
					for _, l := range fixtureLines {
						p.send(l)
					}
				case "shutdown":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"ok": true}})
					p.finish(nil)
				}
			}), nil
		},
	}

	adp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      launcher,
		Audit:         auditSink,
		Metrics:       multiMetrics{promMetrics, fm},
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	if adp.Kind() != adapters.KindCodex {
		t.Fatalf("Kind = %q, want %q", adp.Kind(), adapters.KindCodex)
	}
	caps := adp.Capabilities()
	if !caps.Steer || !caps.Resume || caps.RunsPerProcess < 2 || caps.ProcessScope != adapters.ProcessScopeOrg {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_rec",
		OrgID:    "org_rec",
		Model:    "gpt-5-codex",
		WorkDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if ref.ID != "cdx_rec_thr_1" {
		t.Fatalf("SessionRef.ID = %q, want cdx_rec_thr_1", ref.ID)
	}

	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_rec_1", Text: "Fix store test"})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := drainEvents(t, adp.Events(h))

	var (
		sawReasoning, sawPlan, sawFileChange, sawCmdStart, sawTerminal bool
		sawCmdEnd, sawUnmapped, sawDelta, sawFinal, sawUsage, sawEnd   bool
	)
	for _, ev := range evs {
		switch ev.Kind {
		case "agent.reasoning.summary":
			sawReasoning = true
		case "agent.plan":
			if len(ev.Payload.(*v1.AgentPlan).Steps) == 2 {
				sawPlan = true
			}
		case "agent.file.changed":
			fc := ev.Payload.(*v1.AgentFileChanged)
			if fc.Path == "internal/store/store.go" && fc.Additions == 8 && fc.Deletions == 2 && ev.WriteIntent {
				sawFileChange = true
			}
		case "agent.tool.started":
			tp := ev.Payload.(*v1.AgentTool)
			if tp.Tool == "commandExecution" && ev.WriteIntent {
				sawCmdStart = true
			}
		case "agent.terminal.output":
			if strings.Contains(string(ev.Payload.(*v1.AgentTerminalOutput).Data), "PASS") && ev.WriteIntent {
				sawTerminal = true
			}
		case "agent.tool.ended":
			tp := ev.Payload.(*v1.AgentTool)
			if tp.Tool == "commandExecution" && tp.State == "succeeded" && tp.ExitCode != nil && *tp.ExitCode == 0 {
				sawCmdEnd = true
			}
		case adapters.EventKindUnmapped:
			if ev.RawBackendEvent == "item/experimentalTelemetry" {
				sawUnmapped = true
			}
		case "agent.text.delta":
			sawDelta = true
		case "agent.text.final":
			if ev.Payload.(*v1.AgentText).Text == "Updated store.go and tests pass." {
				sawFinal = true
			}
		case "agent.usage":
			if ev.Usage != nil && ev.Usage.TokensIn == 320 && ev.Usage.TokensOut == 75 {
				sawUsage = true
			}
		case "turn.ended":
			if ev.Outcome != nil && ev.Outcome.State == "completed" {
				sawEnd = true
			}
		}
	}
	if !sawReasoning || !sawPlan || !sawFileChange || !sawCmdStart || !sawTerminal ||
		!sawCmdEnd || !sawUnmapped || !sawDelta || !sawFinal || !sawUsage || !sawEnd {
		t.Fatalf("missing mapped events: rsn=%v plan=%v fc=%v cmdS=%v term=%v cmdE=%v unmapped=%v delta=%v final=%v usage=%v end=%v",
			sawReasoning, sawPlan, sawFileChange, sawCmdStart, sawTerminal,
			sawCmdEnd, sawUnmapped, sawDelta, sawFinal, sawUsage, sawEnd)
	}
	if fm.unmapped[adapters.KindCodex] != 1 {
		t.Fatalf("unmapped metric = %d, want 1", fm.unmapped[adapters.KindCodex])
	}
	var promBuf bytes.Buffer
	if err := reg.WriteText(&promBuf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if !strings.Contains(promBuf.String(), `guildhall_backend_events_total{kind="codex",mapped="false"} 1`) {
		t.Fatalf("Prometheus output missing codex unmapped metric:\n%s", promBuf.String())
	}
}

func TestCodex_MultiplexedThreadsSteerInterruptAndCrashRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	fakeCodex := testkit.NewFakeCodex()
	launcher := newTestkitCodexLauncher(fakeCodex)

	adp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      launcher,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	// Two threads in the SAME organization share ONE `codex app-server` subprocess.
	refA, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_mux_A",
		OrgID:    "org_mux",
		WorkDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("EnsureSession A: %v", err)
	}
	refB, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_mux_B",
		OrgID:    "org_mux",
		WorkDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("EnsureSession B: %v", err)
	}
	launcher.mu.Lock()
	if len(launcher.specs) != 1 {
		t.Fatalf("expected 1 shared org process for 2 threads, got %d", len(launcher.specs))
	}
	launcher.mu.Unlock()

	// Enqueue Turn A (WaitForSteer) and Turn B (WaitForStop).
	fakeCodex.EnqueueScript(
		testkit.CodexTurnScript{
			EventDelay:   2 * time.Millisecond,
			WaitForSteer: true,
			Notifications: []testkit.CodexNotification{
				{Method: "item/agentMessage/delta", Params: map[string]any{"itemId": "mA", "delta": "A working"}},
			},
			TokensIn:  111,
			TokensOut: 22,
		},
		testkit.CodexTurnScript{
			EventDelay:  2 * time.Millisecond,
			WaitForStop: true,
			Notifications: []testkit.CodexNotification{
				{Method: "item/agentMessage/delta", Params: map[string]any{"itemId": "mB", "delta": "B working"}},
			},
		},
	)

	hA, err := adp.StartTurn(ctx, refA, adapters.TurnInput{TurnID: "trn_mux_A", Text: "Work on A"})
	if err != nil {
		t.Fatalf("StartTurn A: %v", err)
	}
	hB, err := adp.StartTurn(ctx, refB, adapters.TurnInput{TurnID: "trn_mux_B", Text: "Work on B"})
	if err != nil {
		t.Fatalf("StartTurn B: %v", err)
	}

	// Wait for initial deltas on both turns.
	evA1 := <-adp.Events(hA)
	evB1 := <-adp.Events(hB)
	if evA1.Kind != "agent.text.delta" || evB1.Kind != "agent.text.delta" {
		t.Fatalf("unexpected first deltas: A=%q B=%q", evA1.Kind, evB1.Kind)
	}

	// Interrupt Turn B -> ONLY Turn B ends stopped; Turn A keeps running and receives Steer!
	if err := adp.Interrupt(ctx, hB); err != nil {
		t.Fatalf("Interrupt B: %v", err)
	}
	evsB := drainEvents(t, adp.Events(hB))
	var bStopped bool
	for _, ev := range evsB {
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "stopped" {
			bStopped = true
		}
	}
	if !bStopped {
		t.Fatalf("expected Turn B stopped after Interrupt, got %+v", evsB)
	}

	// Steer Turn A -> ONLY Turn A gets steered output and finishes completed!
	if err := adp.Steer(ctx, hA, "focus on race tests"); err != nil {
		t.Fatalf("Steer A: %v", err)
	}
	evsA := drainEvents(t, adp.Events(hA))
	var aSteered, aUsage, aCompleted bool
	for _, ev := range evsA {
		if ev.Kind == "agent.text.delta" && strings.Contains(ev.Payload.(*v1.AgentText).Text, "focus on race tests") {
			aSteered = true
		}
		if ev.Kind == "agent.usage" && ev.Usage != nil && ev.Usage.TokensIn == 111 {
			aUsage = true
		}
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "completed" {
			aCompleted = true
		}
	}
	if !aSteered || !aUsage || !aCompleted {
		t.Fatalf("Turn A steer flow failed: steered=%v usage=%v completed=%v", aSteered, aUsage, aCompleted)
	}

	// --- Crash recovery (Master Plan C5.3): app-server crash fails BOTH running turns and restarts on next turn ---
	fakeCodex.EnqueueScript(
		testkit.CodexTurnScript{EventDelay: 2 * time.Millisecond, WaitForStop: true},
		testkit.CodexTurnScript{EventDelay: 2 * time.Millisecond, WaitForStop: true},
		testkit.DefaultCodexTurnScript(),
	)
	hCrashA, err := adp.StartTurn(ctx, refA, adapters.TurnInput{TurnID: "trn_crash_A", Text: "Before crash A"})
	if err != nil {
		t.Fatalf("StartTurn crash A: %v", err)
	}
	hCrashB, err := adp.StartTurn(ctx, refB, adapters.TurnInput{TurnID: "trn_crash_B", Text: "Before crash B"})
	if err != nil {
		t.Fatalf("StartTurn crash B: %v", err)
	}

	// Simulate abrupt app-server crash by closing the underlying process pipes.
	launcher.mu.Lock()
	crashedProc := launcher.procs[0]
	launcher.mu.Unlock()
	_ = crashedProc.Kill(ctx)

	crashEvsA := drainEvents(t, adp.Events(hCrashA))
	crashEvsB := drainEvents(t, adp.Events(hCrashB))
	assertFailedBackendExited := func(name string, evs []adapters.AdapterEvent) {
		for _, ev := range evs {
			if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "failed" && ev.Outcome.EndReason == "backend_exited" {
				return
			}
		}
		t.Fatalf("%s did not receive failed/backend_exited on app-server crash: %+v", name, evs)
	}
	assertFailedBackendExited("Turn A", crashEvsA)
	assertFailedBackendExited("Turn B", crashEvsB)

	// Next turn on Thread A transparently spawns a new org server, initializes, calls thread/resume, and completes!
	hAfter, err := adp.StartTurn(ctx, refA, adapters.TurnInput{TurnID: "trn_after_crash", Text: "Continue after crash"})
	if err != nil {
		t.Fatalf("StartTurn after crash: %v", err)
	}
	afterEvs := drainEvents(t, adp.Events(hAfter))
	var afterCompleted bool
	for _, ev := range afterEvs {
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "completed" {
			afterCompleted = true
		}
	}
	if !afterCompleted {
		t.Fatalf("expected resumed turn after crash to complete, got %+v", afterEvs)
	}

	launcher.mu.Lock()
	if len(launcher.specs) != 2 {
		t.Fatalf("expected 2 org launches (initial + post-crash restart), got %d", len(launcher.specs))
	}
	launcher.mu.Unlock()

	var sawResume bool
	for _, call := range fakeCodex.RecordedCalls() {
		if call.Method == "thread/resume" && strings.Contains(string(call.Params), refA.ID) {
			sawResume = true
		}
	}
	if !sawResume {
		t.Fatalf("expected thread/resume with %q after app-server crash", refA.ID)
	}
}

func TestCodex_PerOrgLRUCapLeanAndStandardAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Part A: Lean profile (CodexProcesses == 1) — LRU evicts idle org; refuses when busy.
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	leanFakeA := testkit.NewFakeCodex()
	leanFakeB := testkit.NewFakeCodex()
	leanLauncher := newTestkitCodexLauncher(nil)
	leanLauncher.fakesByOrg["org_a"] = leanFakeA
	leanLauncher.fakesByOrg["org_b"] = leanFakeB
	fm := newFakeMetrics()

	leanAdp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      leanLauncher,
		Metrics:       fm,
		Now:           clock,
	})
	defer func() { _ = leanAdp.Shutdown(ctx) }()

	refA, err := leanAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_la", OrgID: "org_a", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("EnsureSession org_a: %v", err)
	}
	advance(10 * time.Second)

	// Starting org_b on lean (cap 1) must LRU-evict idle org_a.
	refB, err := leanAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_lb", OrgID: "org_b", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("EnsureSession org_b: %v", err)
	}
	if live := leanAdp.LiveServers(); len(live) != 1 || live[0].OrgID != "org_b" {
		t.Fatalf("lean live servers = %+v, want only org_b", live)
	}
	if fm.hibernations[adapters.KindCodex+":lru"] != 1 {
		t.Fatalf("lru hibernation count = %d, want 1", fm.hibernations[adapters.KindCodex+":lru"])
	}

	// Start a blocking turn on org_b -> org_a MUST receive ErrProfileLimit (never evict a busy org server!).
	leanFakeB.EnqueueScript(testkit.CodexTurnScript{EventDelay: 2 * time.Millisecond, WaitForStop: true})
	hB, err := leanAdp.StartTurn(ctx, refB, adapters.TurnInput{TurnID: "trn_lb_busy", Text: "Hold slot"})
	if err != nil {
		t.Fatalf("StartTurn org_b: %v", err)
	}
	if _, err := leanAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_la", OrgID: "org_a", WorkDir: t.TempDir()}); !errors.Is(err, adapters.ErrProfileLimit) {
		t.Fatalf("expected ErrProfileLimit while org_b busy on lean, got %v", err)
	}
	// Stop org_b's turn -> now org_a can LRU-evict org_b and resume its thread via thread/resume!
	if err := leanAdp.Interrupt(ctx, hB); err != nil {
		t.Fatalf("Interrupt org_b: %v", err)
	}
	_ = drainEvents(t, leanAdp.Events(hB))
	advance(5 * time.Second)

	hA, err := leanAdp.StartTurn(ctx, refA, adapters.TurnInput{TurnID: "trn_la_resumed", Text: "Resume org_a"})
	if err != nil {
		t.Fatalf("StartTurn org_a resumed: %v", err)
	}
	_ = drainEvents(t, leanAdp.Events(hA))
	if live := leanAdp.LiveServers(); len(live) != 1 || live[0].OrgID != "org_a" {
		t.Fatalf("lean live servers after org_a resume = %+v, want only org_a", live)
	}
	var sawOrgAResume bool
	for _, call := range leanFakeA.RecordedCalls() {
		if call.Method == "thread/resume" && strings.Contains(string(call.Params), refA.ID) {
			sawOrgAResume = true
		}
	}
	if !sawOrgAResume {
		t.Fatal("expected thread/resume on org_a after LRU eviction")
	}

	// Part B: Standard profile (CodexProcesses == 2) — holds 2 orgs, LRU-evicts oldest on 3rd,
	// and never exceeds cap 2 under 20 concurrent EnsureSession calls.
	stdLauncher := newTestkitCodexLauncher(nil)
	stdAdp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      stdLauncher,
		Now:           clock,
	})
	defer func() { _ = stdAdp.Shutdown(ctx) }()

	if _, err := stdAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "t1", OrgID: "org_1", WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("std org_1: %v", err)
	}
	advance(1 * time.Second)
	if _, err := stdAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "t2", OrgID: "org_2", WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("std org_2: %v", err)
	}
	advance(1 * time.Second)
	// Touch org_1 so org_2 becomes LRU!
	if _, err := stdAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "t1b", OrgID: "org_1", WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("std org_1 touch: %v", err)
	}
	advance(1 * time.Second)
	// Starting org_3 must evict org_2 (least recently used) and keep org_1 + org_3.
	if _, err := stdAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "t3", OrgID: "org_3", WorkDir: t.TempDir()}); err != nil {
		t.Fatalf("std org_3: %v", err)
	}
	live := stdAdp.LiveServers()
	if len(live) != 2 || live[0].OrgID != "org_1" || live[1].OrgID != "org_3" {
		t.Fatalf("standard LRU live servers = %+v, want [org_1, org_3]", live)
	}

	// 20 concurrent EnsureSession calls across 5 orgs must NEVER exceed cap 2.
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = stdAdp.EnsureSession(ctx, adapters.SessionSpec{
				ThreadID: fmt.Sprintf("thr_c_%d", idx),
				OrgID:    fmt.Sprintf("org_c_%d", idx%5),
				WorkDir:  t.TempDir(),
			})
		}(i)
	}
	wg.Wait()
	stdLauncher.mu.Lock()
	peak := stdLauncher.peakLive
	stdLauncher.mu.Unlock()
	if peak > 2 {
		t.Fatalf("standard peak live Codex servers = %d, exceeds cap 2", peak)
	}

	// StopIdle(0) stops all idle org servers.
	if stopped := stdAdp.StopIdle(ctx, 0); stopped == 0 {
		t.Fatal("expected StopIdle(0) to stop idle org servers")
	}
	if len(stdAdp.LiveServers()) != 0 {
		t.Fatalf("expected 0 live servers after StopIdle(0), got %+v", stdAdp.LiveServers())
	}
}

func TestCodex_ApprovalPolicyRedLineAndMCPBridge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	workDir := t.TempDir()
	outsidePath := filepath.Join(t.TempDir(), "escape.go")

	var mcpCalls atomic.Int32
	var sawBearer atomic.Bool
	var leakedID atomic.Bool
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpCalls.Add(1)
		if r.Header.Get("Authorization") == "Bearer codex_opaque_tok_55" {
			sawBearer.Store(true)
		}
		body, _ := io.ReadAll(r.Body)
		low := strings.ToLower(string(body))
		for _, forbidden := range []string{"member_id", "sender_id", "feishu_open_id", "alice@example.com"} {
			if strings.Contains(low, forbidden) {
				leakedID.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      "req",
			"result":  map[string]any{"allowed": false, "reason": "needs Chairman approval"},
		})
	}))
	defer mcpSrv.Close()

	compiledPol, err := policy.ParseAndCompile(policy.DefaultPolicyYAML())
	if err != nil {
		t.Fatalf("policy.ParseAndCompile: %v", err)
	}

	var srvProc *scriptedRPCProc
	launcher := &funcLauncher{
		startFn: func(_ context.Context, _ codex.ProcessStartSpec) (codex.Process, error) {
			srvProc = newScriptedRPCProc(8201, func(p *scriptedRPCProc, msg map[string]any) {
				switch msg["method"] {
				case "initialize":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{}})
				case "thread/start":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"thread": map[string]any{"id": "cdx_appr_1"}}})
				case "turn/start":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"turn": map[string]any{"id": "trn_appr_1"}}})
					go func() {
						// 1. Inside-worktree file change -> accept
						p.send(map[string]any{
							"jsonrpc": "2.0", "id": 101,
							"method": "item/fileChange/requestApproval",
							"params": map[string]any{"threadId": "cdx_appr_1", "turnId": "trn_appr_1", "itemId": "fc_in", "path": filepath.Join(workDir, "main.go")},
						})
						// 2. Direct git push -> hard decline (never hits MCP bridge!)
						p.send(map[string]any{
							"jsonrpc": "2.0", "id": 102,
							"method": "item/commandExecution/requestApproval",
							"params": map[string]any{"threadId": "cdx_appr_1", "turnId": "trn_appr_1", "itemId": "cmd_push", "command": "git push origin main", "cwd": workDir},
						})
						// 3. Outside-worktree file change -> routed to MCP bridge -> decline
						p.send(map[string]any{
							"jsonrpc": "2.0", "id": 103,
							"method": "item/fileChange/requestApproval",
							"params": map[string]any{"threadId": "cdx_appr_1", "turnId": "trn_appr_1", "itemId": "fc_out", "path": outsidePath},
						})
						// 4. Red-line command -> routed to MCP bridge -> decline
						p.send(map[string]any{
							"jsonrpc": "2.0", "id": 104,
							"method": "item/commandExecution/requestApproval",
							"params": map[string]any{"threadId": "cdx_appr_1", "turnId": "trn_appr_1", "itemId": "cmd_rl", "command": "DROP DATABASE production", "cwd": workDir},
						})
						// Wait for all 4 client responses before ending the turn.
						for range 4 {
							<-p.respCh
						}
						p.send(map[string]any{
							"jsonrpc": "2.0",
							"method":  "turn/completed",
							"params":  map[string]any{"threadId": "cdx_appr_1", "turn": map[string]any{"id": "trn_appr_1", "status": "completed"}},
						})
					}()
				case "shutdown":
					p.send(map[string]any{"jsonrpc": "2.0", "id": msg["id"], "result": map[string]any{"ok": true}})
					p.finish(nil)
				}
			})
			return srvProc, nil
		},
	}

	adp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      launcher,
		Approval: &codex.WorktreeApprovalPolicy{
			Policy: compiledPol,
			Bridge: &codex.MCPHTTPApprovalBridge{MCPURL: mcpSrv.URL},
		},
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  "thr_appr",
		ProjectID: "prj_1",
		OrgID:     "org_appr",
		WorkDir:   workDir,
		MCPURL:    mcpSrv.URL,
		MCPToken:  secrets.NewSecret("codex_opaque_tok_55"),
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID:   "trn_appr_1",
		Text:     "Apply edits",
		MCPToken: secrets.NewSecret("codex_opaque_tok_55"),
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := drainEvents(t, adp.Events(h))

	// Check JSON-RPC approval decisions sent back to Codex app-server.
	srvProc.mu.Lock()
	decisionOf := func(id string) string {
		r, ok := srvProc.responses[id]
		if !ok {
			return "<missing>"
		}
		res, _ := r["result"].(map[string]any)
		d, _ := res["decision"].(string)
		return d
	}
	d101 := decisionOf("101")
	d102 := decisionOf("102")
	d103 := decisionOf("103")
	d104 := decisionOf("104")
	srvProc.mu.Unlock()

	if d101 != "accept" || d102 != "decline" || d103 != "decline" || d104 != "decline" {
		t.Fatalf("approval decisions = (101:%s, 102:%s, 103:%s, 104:%s), want (accept, decline, decline, decline)",
			d101, d102, d103, d104)
	}
	if mcpCalls.Load() != 2 || !sawBearer.Load() || leakedID.Load() {
		t.Fatalf("MCP bridge calls=%d (want 2) sawBearer=%v leakedID=%v", mcpCalls.Load(), sawBearer.Load(), leakedID.Load())
	}

	// Verify agent.tool.updated events emitted for all 4 approval decisions.
	var toolUpdates int
	for _, ev := range evs {
		if ev.Kind == "agent.tool.updated" {
			toolUpdates++
		}
	}
	if toolUpdates != 4 {
		t.Fatalf("agent.tool.updated count = %d, want 4", toolUpdates)
	}
}

func TestCodex_EnvIsolationZeroSenderIdentityAndSecretRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	canaryAPIKey := "sk-openai-CANARY-SECRET-77777"
	canaryMCPTok := "gh_mcp_CANARY_CODEX_66666"

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	auditSink := &fakeAuditSink{}

	fc := testkit.NewFakeCodex()
	launcher := newTestkitCodexLauncher(fc)

	shimsDir := "/Users/guildhall/GuildHall/shims"
	adp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		ShimsDir:      shimsDir,
		ProxyURL:      "http://127.0.0.1:8482",
		Launcher:      launcher,
		Audit:         auditSink,
		Logger:        logger,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	workDir := t.TempDir()
	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  "thr_sec",
		ProjectID: "prj_sec",
		OrgID:     "org_sec",
		Model:     "gpt-5-codex",
		WorkDir:   workDir,
		MCPURL:    "http://127.0.0.1:8481/mcp",
		MCPToken:  secrets.NewSecret(canaryMCPTok),
		Env:       map[string]string{"GUILDHALL_TURN_TOKEN": "must_not_enter_org_env"},
		ProviderAccount: adapters.ProviderCreds{
			AccountID: "acc_oai_1",
			OrgID:     "org_sec",
			Vendor:    "openai",
			Mode:      providers.ModeAPIKey,
			Secrets:   secrets.NewSecrets(map[string]string{"OPENAI_API_KEY": canaryAPIKey}),
		},
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	launcher.mu.Lock()
	spec := launcher.specs[0]
	launcher.mu.Unlock()

	// 1. Verify mode-0700 CODEX_HOME & HOME, config.toml with cli_auth_credentials_store = "file", shim-first PATH, proxy env.
	for _, dir := range []string{spec.ConfigDir, spec.HomeDir} {
		st, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Fatalf("dir %s mode = %o, want 0700", dir, st.Mode().Perm())
		}
	}
	cfgRaw, err := os.ReadFile(filepath.Join(spec.ConfigDir, "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	if !strings.Contains(string(cfgRaw), `cli_auth_credentials_store = "file"`) {
		t.Fatalf("config.toml missing file credential store setting: %s", string(cfgRaw))
	}
	if spec.Env["CODEX_HOME"] != spec.ConfigDir || spec.Env["HOME"] != spec.HomeDir || spec.Env["HOME"] == os.Getenv("HOME") {
		t.Fatalf("CODEX_HOME/HOME not properly isolated: %+v", spec.Env)
	}
	if !strings.HasPrefix(spec.Env["PATH"], shimsDir+":") {
		t.Fatalf("PATH must put shims first, got %q", spec.Env["PATH"])
	}
	if spec.Env["HTTP_PROXY"] != "http://127.0.0.1:8482" || !strings.Contains(spec.Env["NO_PROXY"], "127.0.0.1") {
		t.Fatalf("proxy env invalid: %+v", spec.Env)
	}
	// Per-turn MCP token MUST NOT appear in shared org process env (Master Plan C5.3).
	if _, leaked := spec.Env["GUILDHALL_TURN_TOKEN"]; leaked {
		t.Fatal("GUILDHALL_TURN_TOKEN must never be placed in shared org codex app-server env")
	}
	for k, v := range spec.Env {
		if strings.Contains(v, canaryAPIKey) || strings.Contains(v, canaryMCPTok) {
			t.Fatalf("canary secret leaked into non-secret env[%q]", k)
		}
	}

	// 2. Run turn and inspect all recorded JSON-RPC calls for zero sender identity and per-turn cwd/mcp params.
	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID:   "trn_sec_cdx",
		Text:     "Run unit tests",
		MCPURL:   "http://127.0.0.1:8481/mcp",
		MCPToken: secrets.NewSecret(canaryMCPTok),
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	_ = drainEvents(t, adp.Events(h))

	var sawTurnStartMCP bool
	for _, call := range fc.RecordedCalls() {
		raw := string(call.Params)
		low := strings.ToLower(raw)
		for _, forbidden := range []string{"member_id", "sender_id", "sender_name", "feishu_open_id", "git_email", canaryAPIKey} {
			if strings.Contains(low, strings.ToLower(forbidden)) {
				t.Fatalf("forbidden string %q found in JSON-RPC %s params: %s", forbidden, call.Method, raw)
			}
		}
		if call.Method == "turn/start" && strings.Contains(raw, workDir) && strings.Contains(raw, canaryMCPTok) {
			sawTurnStartMCP = true
		}
	}
	if !sawTurnStartMCP {
		t.Fatal("expected turn/start params to carry per-turn cwd and opaque mcp.bearerToken")
	}

	// 3. Ensure canary secrets never appear in logs or audit records.
	if strings.Contains(logBuf.String(), canaryAPIKey) || strings.Contains(logBuf.String(), canaryMCPTok) {
		t.Fatalf("canary secret leaked into logs: %s", logBuf.String())
	}
	auditJSON, _ := json.Marshal(auditSink.events)
	if strings.Contains(string(auditJSON), canaryAPIKey) || strings.Contains(string(auditJSON), canaryMCPTok) {
		t.Fatalf("canary secret leaked into audit: %s", string(auditJSON))
	}
}

func TestCodex_SymlinkEscapeHibernateSharedServerRateLimitAndUnmappedFlood(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Symlink escape inside worktree must be declined by WorktreeApprovalPolicy.
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	escapeLink := filepath.Join(workDir, "link_out")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	pol := &codex.WorktreeApprovalPolicy{}
	dec, err := pol.Evaluate(ctx, secrets.Secret{}, codex.ApprovalRequest{
		WorkDir: workDir,
		Kind:    "file_change",
		Paths:   []string{filepath.Join(escapeLink, "evil.go")},
	})
	if err != nil {
		t.Fatalf("Evaluate symlink: %v", err)
	}
	if dec.Allowed {
		t.Fatalf("expected symlink escape declined, got %+v", dec)
	}

	// 2. Shared org server stays alive when 1 of 2 threads hibernates, stops once both hibernate;
	// rate-limit RPC error maps to ErrRateLimited ("quota"); unmapped flood (>100) is sampled.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	fm := newFakeMetrics()
	fc := testkit.NewFakeCodex()
	launcher := newTestkitCodexLauncher(fc)

	adp := codex.NewAdapter(codex.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      launcher,
		Metrics:       fm,
		Logger:        logger,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref1, err := adp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "t_h1", OrgID: "org_h", WorkDir: workDir})
	if err != nil {
		t.Fatalf("EnsureSession t_h1: %v", err)
	}
	ref2, err := adp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "t_h2", OrgID: "org_h", WorkDir: workDir})
	if err != nil {
		t.Fatalf("EnsureSession t_h2: %v", err)
	}

	// Rate-limit JSON-RPC error on turn/start -> adapters.ErrRateLimited (wire reason "quota").
	fc.EnqueueScript(testkit.CodexTurnScript{ErrorCode: 429, ErrorMessage: "rate limit exceeded"})
	if _, err := adp.StartTurn(ctx, ref1, adapters.TurnInput{TurnID: "trn_rl", Text: "rate limited"}); !errors.Is(err, adapters.ErrRateLimited) {
		t.Fatalf("rate-limit turn/start err = %v, want ErrRateLimited", err)
	}

	// Unmapped notification flood (120 unknown notifications) -> all counted, warning sampled at 100, turn completes.
	floodNotifs := make([]testkit.CodexNotification, 0, 120)
	for i := range 120 {
		floodNotifs = append(floodNotifs, testkit.CodexNotification{
			Method: "experimental/unknownFlood",
			Params: map[string]any{"seq": i},
		})
	}
	fc.EnqueueScript(testkit.CodexTurnScript{
		EventDelay:    0,
		Notifications: floodNotifs,
		FinalStatus:   "completed",
	})
	hFlood, err := adp.StartTurn(ctx, ref1, adapters.TurnInput{TurnID: "trn_flood", Text: "flood"})
	if err != nil {
		t.Fatalf("StartTurn flood: %v", err)
	}
	floodEvs := drainEvents(t, adp.Events(hFlood))
	var unmappedCnt int
	var completed bool
	for _, ev := range floodEvs {
		if ev.Kind == adapters.EventKindUnmapped {
			unmappedCnt++
		}
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "completed" {
			completed = true
		}
	}
	if unmappedCnt != 120 || !completed {
		t.Fatalf("codex flood: unmapped=%d (want 120), completed=%v", unmappedCnt, completed)
	}
	if warnLines := strings.Count(logBuf.String(), "unmapped codex JSON-RPC notification"); warnLines != 100 {
		t.Fatalf("sampled warning log count = %d, want 100", warnLines)
	}

	// Hibernating ref1 while ref2 is still active keeps the shared org server alive.
	if err := adp.Hibernate(ctx, ref1); err != nil {
		t.Fatalf("Hibernate ref1: %v", err)
	}
	if len(adp.LiveServers()) != 1 {
		t.Fatalf("expected shared org server still live while ref2 active, got %+v", adp.LiveServers())
	}
	// Hibernating ref2 stops the org server cleanly.
	if err := adp.Hibernate(ctx, ref2); err != nil {
		t.Fatalf("Hibernate ref2: %v", err)
	}
	if len(adp.LiveServers()) != 0 {
		t.Fatalf("expected 0 live org servers after all sessions hibernated, got %+v", adp.LiveServers())
	}
}
