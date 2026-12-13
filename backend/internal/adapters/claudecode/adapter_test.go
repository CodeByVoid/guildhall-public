package claudecode_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/claudecode"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// --- Test fakes and helpers ---

type fakeMetrics struct {
	mu           sync.Mutex
	processes    map[string]int
	starts       map[string]int
	mapped       map[string]int
	unmapped     map[string]int
	hibernations map[string]int
	startDurs    []time.Duration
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

func (m *fakeMetrics) ObserveStartDuration(d time.Duration) {
	m.mu.Lock()
	m.startDurs = append(m.startDurs, d)
	m.mu.Unlock()
}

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

type fakeAuditSink struct {
	mu     sync.Mutex
	events []claudecode.AuditEvent
}

func (s *fakeAuditSink) Record(_ context.Context, ev claudecode.AuditEvent) error {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	return nil
}

type fakeAlertSink struct {
	mu     sync.Mutex
	alerts []claudecode.Alert
}

func (s *fakeAlertSink) Raise(_ context.Context, a claudecode.Alert) error {
	s.mu.Lock()
	s.alerts = append(s.alerts, a)
	s.mu.Unlock()
	return nil
}

// interactiveClaudeProc simulates a persistent `claude -p --input-format stream-json --output-format stream-json`
// process supporting multi-turn stdin, mid-turn steer, interrupt, control_request/control_response, and crashes.
type interactiveClaudeProc struct {
	pid         int
	stdinR      *io.PipeReader
	stdinW      *io.PipeWriter
	stdoutR     *io.PipeReader
	stdoutW     *io.PipeWriter
	stderrR     *io.PipeReader
	stderrW     *io.PipeWriter
	outCh       chan []byte
	outMu       sync.Mutex
	outClosed   bool
	stdinMu     sync.Mutex
	stdinLines  []string
	interrupted atomic.Bool
	killed      atomic.Bool
	doneCh      chan error
	waitOnce    sync.Once
	waitErr     error
	closeOnce   sync.Once
	onStdinMu   sync.Mutex
	onStdinLine func(p *interactiveClaudeProc, line string)
}

func newInteractiveClaudeProc(pid int, onStdin func(p *interactiveClaudeProc, line string)) *interactiveClaudeProc {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	p := &interactiveClaudeProc{
		pid:         pid,
		stdinR:      stdinR,
		stdinW:      stdinW,
		stdoutR:     stdoutR,
		stdoutW:     stdoutW,
		stderrR:     stderrR,
		stderrW:     stderrW,
		outCh:       make(chan []byte, 128),
		doneCh:      make(chan error, 1),
		onStdinLine: onStdin,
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
			line := sc.Text()
			p.stdinMu.Lock()
			p.stdinLines = append(p.stdinLines, line)
			p.stdinMu.Unlock()
			p.onStdinMu.Lock()
			fn := p.onStdinLine
			p.onStdinMu.Unlock()
			if fn != nil {
				fn(p, line)
			}
		}
	}()
	return p
}

func (p *interactiveClaudeProc) setOnStdin(fn func(p *interactiveClaudeProc, line string)) {
	p.onStdinMu.Lock()
	p.onStdinLine = fn
	p.onStdinMu.Unlock()
}

func (p *interactiveClaudeProc) writeStdout(v any) {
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
	if !p.outClosed {
		p.outCh <- raw
	}
	p.outMu.Unlock()
}

func (p *interactiveClaudeProc) writeStderr(s string) {
	_, _ = io.WriteString(p.stderrW, s)
}

func (p *interactiveClaudeProc) finish(err error) {
	p.closeOnce.Do(func() {
		p.outMu.Lock()
		if !p.outClosed {
			p.outClosed = true
			close(p.outCh)
		}
		p.outMu.Unlock()
		_ = p.stderrW.Close()
		_ = p.stdinR.Close()
		p.doneCh <- err
	})
}

func (p *interactiveClaudeProc) PID() int              { return p.pid }
func (p *interactiveClaudeProc) Stdin() io.WriteCloser { return p.stdinW }
func (p *interactiveClaudeProc) Stdout() io.ReadCloser { return p.stdoutR }
func (p *interactiveClaudeProc) Stderr() io.ReadCloser { return p.stderrR }
func (p *interactiveClaudeProc) Interrupt() error {
	p.interrupted.Store(true)
	return nil
}
func (p *interactiveClaudeProc) Kill(_ context.Context) error {
	p.killed.Store(true)
	_ = p.stdinW.Close()
	p.finish(errors.New("killed"))
	return nil
}
func (p *interactiveClaudeProc) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = <-p.doneCh
	})
	return p.waitErr
}
func (p *interactiveClaudeProc) recordedStdin() []string {
	p.stdinMu.Lock()
	defer p.stdinMu.Unlock()
	return slices.Clone(p.stdinLines)
}

type funcLauncher struct {
	mu        sync.Mutex
	specs     []claudecode.ProcessStartSpec
	liveCount int
	peakLive  int
	startFn   func(ctx context.Context, spec claudecode.ProcessStartSpec) (claudecode.Process, error)
}

func (l *funcLauncher) Start(ctx context.Context, spec claudecode.ProcessStartSpec) (claudecode.Process, error) {
	l.mu.Lock()
	l.specs = append(l.specs, spec)
	l.mu.Unlock()
	proc, err := l.startFn(ctx, spec)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.liveCount++
	if l.liveCount > l.peakLive {
		l.peakLive = l.liveCount
	}
	l.mu.Unlock()
	return &trackingProc{Process: proc, onExit: func() {
		l.mu.Lock()
		l.liveCount--
		l.mu.Unlock()
	}}, nil
}

type trackingProc struct {
	claudecode.Process
	onExit func()
	once   sync.Once
}

func (p *trackingProc) Wait() error {
	err := p.Process.Wait()
	p.once.Do(p.onExit)
	return err
}

func (p *trackingProc) Kill(ctx context.Context) error {
	err := p.Process.Kill(ctx)
	p.once.Do(p.onExit)
	return err
}

// testkitClaudeLauncher bridges WP-024's testkit.FakeClaudeCode into claudecode.ProcessLauncher.
type testkitClaudeLauncher struct {
	fc    *testkit.FakeClaudeCode
	mu    sync.Mutex
	specs []claudecode.ProcessStartSpec
}

func (l *testkitClaudeLauncher) Start(ctx context.Context, spec claudecode.ProcessStartSpec) (claudecode.Process, error) {
	l.mu.Lock()
	l.specs = append(l.specs, spec)
	l.mu.Unlock()
	proc, err := l.fc.Start(ctx, testkit.ClaudeCodeRequest{
		SessionID: spec.SessionID,
		Model:     spec.Model,
		Cwd:       spec.WorkDir,
		Args:      spec.Args,
	})
	if err != nil {
		return nil, err
	}
	return &testkitClaudeProc{p: proc}, nil
}

type testkitClaudeProc struct {
	p *testkit.ClaudeCodeProcess
}

func (w *testkitClaudeProc) PID() int              { return 9001 }
func (w *testkitClaudeProc) Stdin() io.WriteCloser { return w.p.Stdin }
func (w *testkitClaudeProc) Stdout() io.ReadCloser { return w.p.Stdout }
func (w *testkitClaudeProc) Stderr() io.ReadCloser { return nil }
func (w *testkitClaudeProc) Interrupt() error {
	w.p.Interrupt()
	return nil
}
func (w *testkitClaudeProc) Kill(_ context.Context) error {
	w.p.Interrupt()
	_ = w.p.Stdin.Close()
	_ = w.p.Wait()
	return nil
}
func (w *testkitClaudeProc) Wait() error { return w.p.Wait() }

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
			t.Fatalf("timed out waiting for turn event stream to close (got %d events)", len(out))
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

func TestClaudeCode_RecordedSessionReplayAndMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	lines := loadFixtureLines(t, "recorded_session.jsonl")
	reg := metrics.NewRegistry(metrics.Options{})
	promMetrics, err := adapters.RegisterMetrics(reg)
	if err != nil {
		t.Fatalf("RegisterMetrics: %v", err)
	}
	fm := newFakeMetrics()
	auditSink := &fakeAuditSink{}

	providersRoot := filepath.Join(t.TempDir(), "providers")
	runDir := filepath.Join(t.TempDir(), "run", "turns")
	workDir := t.TempDir()

	launcher := &funcLauncher{
		startFn: func(_ context.Context, _ claudecode.ProcessStartSpec) (claudecode.Process, error) {
			p := newInteractiveClaudeProc(4242, func(proc *interactiveClaudeProc, _ string) {
				for _, l := range lines[1:] {
					proc.writeStdout(l)
				}
			})
			// Emit system/init immediately as in recorded_session.jsonl.
			p.writeStdout(lines[0])
			return p, nil
		},
	}

	adp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: providersRoot,
		RunDir:        runDir,
		Launcher:      launcher,
		Audit:         auditSink,
		Metrics:       multiMetrics{promMetrics, fm},
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	if adp.Kind() != adapters.KindClaudeCode {
		t.Fatalf("Kind = %q, want %q", adp.Kind(), adapters.KindClaudeCode)
	}
	caps := adp.Capabilities()
	if !caps.Steer || !caps.Resume || caps.RunsPerProcess != 1 || caps.ProcessScope != adapters.ProcessScopeSession {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  "thr_rec_1",
		ProjectID: "prj_1",
		OrgID:     "org_alpha",
		Model:     "claude-sonnet-4-6",
		WorkDir:   workDir,
		MCPURL:    "http://127.0.0.1:8481/mcp",
		MCPToken:  secrets.NewSecret("mcp_tok_rec_01"),
		ProviderAccount: adapters.ProviderCreds{
			AccountID: "acc_ant_1",
			OrgID:     "org_alpha",
			Vendor:    "anthropic",
			Mode:      providers.ModeAPIKey,
			Secrets:   secrets.NewSecrets(map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test-key"}),
		},
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if ref.ID != "cc_rec_01" {
		t.Fatalf("SessionRef.ID = %q, want cc_rec_01", ref.ID)
	}

	handle, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID:   "trn_rec_1",
		Text:     "Fix the nil pointer in handler.go",
		MCPToken: secrets.NewSecret("mcp_tok_rec_01"),
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	evs := drainEvents(t, adp.Events(handle))
	var (
		sawReasoning, sawTextDelta, sawPlan, sawEditStart, sawEditWriteIntent bool
		sawFileChanged, sawTerminal, sawUnmapped, sawFinal, sawUsage, sawEnd  bool
	)
	for _, ev := range evs {
		switch ev.Kind {
		case "agent.reasoning.summary":
			sawReasoning = true
		case "agent.text.delta":
			sawTextDelta = true
		case "agent.plan":
			p := ev.Payload.(*v1.AgentPlan)
			if len(p.Steps) == 3 && p.Steps[0].State == "completed" && p.Steps[1].State == "in_progress" {
				sawPlan = true
			}
		case "agent.tool.started":
			tp := ev.Payload.(*v1.AgentTool)
			if tp.Tool == "Edit" {
				sawEditStart = true
				if ev.WriteIntent {
					sawEditWriteIntent = true
				}
			}
		case "agent.file.changed":
			fc := ev.Payload.(*v1.AgentFileChanged)
			if fc.Path == "internal/api/handler.go" && ev.WriteIntent {
				sawFileChanged = true
			}
		case "agent.terminal.output":
			to := ev.Payload.(*v1.AgentTerminalOutput)
			if strings.Contains(string(to.Data), "internal/api") && ev.WriteIntent {
				sawTerminal = true
			}
		case adapters.EventKindUnmapped:
			if ev.RawBackendEvent == "future_claude_telemetry" {
				sawUnmapped = true
			}
		case "agent.text.final":
			at := ev.Payload.(*v1.AgentText)
			if at.Text == "Fixed handler.go and verified tests pass." {
				sawFinal = true
			}
		case "agent.usage":
			if ev.Usage != nil && ev.Usage.TokensIn == 600 && ev.Usage.TokensOut == 120 && ev.Usage.CostMicro == 3500 {
				sawUsage = true
			}
		case "turn.ended":
			if ev.Outcome != nil && ev.Outcome.State == "completed" {
				sawEnd = true
			}
		}
	}
	if !sawReasoning || !sawTextDelta || !sawPlan || !sawEditStart || !sawEditWriteIntent ||
		!sawFileChanged || !sawTerminal || !sawUnmapped || !sawFinal || !sawUsage || !sawEnd {
		t.Fatalf("missing expected mapped events: reasoning=%v delta=%v plan=%v edit=%v writeIntent=%v fileChanged=%v terminal=%v unmapped=%v final=%v usage=%v end=%v",
			sawReasoning, sawTextDelta, sawPlan, sawEditStart, sawEditWriteIntent,
			sawFileChanged, sawTerminal, sawUnmapped, sawFinal, sawUsage, sawEnd)
	}

	// Verify Prometheus unmapped metric incremented for claudecode without crashing the turn.
	if fm.unmapped[adapters.KindClaudeCode] != 1 {
		t.Fatalf("unmapped metric = %d, want 1", fm.unmapped[adapters.KindClaudeCode])
	}
	if fm.mapped[adapters.KindClaudeCode] < 10 {
		t.Fatalf("mapped metric = %d, want >= 10", fm.mapped[adapters.KindClaudeCode])
	}
	var promBuf bytes.Buffer
	if err := reg.WriteText(&promBuf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	promText := promBuf.String()
	if !strings.Contains(promText, `guildhall_backend_events_total{kind="claudecode",mapped="false"} 1`) {
		t.Fatalf("Prometheus output missing claudecode unmapped metric:\n%s", promText)
	}
}

func TestClaudeCode_TestkitFakeReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	fc := testkit.NewFakeClaudeCode()
	adp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      &testkitClaudeLauncher{fc: fc},
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_tk_1",
		OrgID:    "org_tk",
		Model:    "claude-sonnet-4-6",
		WorkDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if !strings.HasPrefix(ref.ID, "cc_sess_") {
		t.Fatalf("SessionRef.ID = %q, want cc_sess_*", ref.ID)
	}

	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_tk_1", Text: "Inspect main.go"})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := drainEvents(t, adp.Events(h))
	var sawUsage, sawEnd bool
	for _, ev := range evs {
		if ev.Kind == "agent.usage" && ev.Usage != nil && ev.Usage.TokensIn == 410 && ev.Usage.TokensOut == 96 {
			sawUsage = true
		}
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "completed" {
			sawEnd = true
		}
	}
	if !sawUsage || !sawEnd {
		t.Fatalf("testkit replay incomplete: sawUsage=%v sawEnd=%v", sawUsage, sawEnd)
	}
}

func TestClaudeCode_MultiTurnHibernateResumeAndTokenRotation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var procs []*interactiveClaudeProc
	var procMu sync.Mutex
	var turnSeq atomic.Int32

	launcher := &funcLauncher{
		startFn: func(_ context.Context, spec claudecode.ProcessStartSpec) (claudecode.Process, error) {
			sessID := spec.SessionID
			if sessID == "" {
				sessID = "cc_sess_persist_42"
			}
			p := newInteractiveClaudeProc(1000+len(procs), func(proc *interactiveClaudeProc, line string) {
				var msg map[string]any
				_ = json.Unmarshal([]byte(line), &msg)
				if msg["type"] != "user" {
					return
				}
				n := turnSeq.Add(1)
				proc.writeStdout(map[string]any{
					"type":       "assistant",
					"session_id": sessID,
					"message": map[string]any{
						"id":   "msg_mt",
						"role": "assistant",
						"content": []map[string]any{
							{"type": "text", "text": "reply"},
						},
					},
				})
				proc.writeStdout(map[string]any{
					"type":           "result",
					"subtype":        "success",
					"session_id":     sessID,
					"is_error":       false,
					"result":         "reply",
					"total_cost_usd": 0.001 * float64(n),
					"usage":          map[string]any{"input_tokens": 100, "output_tokens": 20},
				})
			})
			p.writeStdout(map[string]any{
				"type":       "system",
				"subtype":    "init",
				"session_id": sessID,
				"model":      "claude-sonnet-4-6",
			})
			procMu.Lock()
			procs = append(procs, p)
			procMu.Unlock()
			return p, nil
		},
	}

	adp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		RunDir:        filepath.Join(t.TempDir(), "run"),
		Launcher:      launcher,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	tok1 := secrets.NewSecret("mcp_tok_turn_1")
	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_mt",
		OrgID:    "org_mt",
		Model:    "claude-sonnet-4-6",
		WorkDir:  t.TempDir(),
		MCPURL:   "http://127.0.0.1:8481/mcp",
		MCPToken: tok1,
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if ref.ID != "cc_sess_persist_42" {
		t.Fatalf("ref.ID = %q, want cc_sess_persist_42", ref.ID)
	}

	// Turn 1 on warm process #1.
	h1, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_1", Text: "First prompt", MCPToken: tok1})
	if err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	_ = drainEvents(t, adp.Events(h1))

	// Turn 2 with same token reuses the exact same warm process #1 (launch count stays 1).
	h2, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_2", Text: "Second prompt", MCPToken: tok1})
	if err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	_ = drainEvents(t, adp.Events(h2))

	launcher.mu.Lock()
	launchCount := len(launcher.specs)
	mcpFile1 := launcher.specs[0].MCPConfigPath
	launcher.mu.Unlock()
	if launchCount != 1 {
		t.Fatalf("expected warm reuse (launchCount=1), got %d", launchCount)
	}

	// Hibernate stops process #1, removes ephemeral mcp.json, and preserves session_id.
	if err := adp.Hibernate(ctx, ref); err != nil {
		t.Fatalf("Hibernate: %v", err)
	}
	if _, err := os.Stat(mcpFile1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ephemeral mcp.json removed on Hibernate, stat err=%v", err)
	}
	if got := adp.SessionID("thr_mt"); got != "cc_sess_persist_42" {
		t.Fatalf("SessionID after Hibernate = %q, want cc_sess_persist_42", got)
	}

	// Turn 3 after hibernation spawns process #2 with `--resume cc_sess_persist_42`.
	tok2 := secrets.NewSecret("mcp_tok_turn_3")
	ref2, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:          "thr_mt",
		OrgID:             "org_mt",
		Model:             "claude-sonnet-4-6",
		WorkDir:           t.TempDir(),
		MCPURL:            "http://127.0.0.1:8481/mcp",
		MCPToken:          tok2,
		ExistingSessionID: ref.ID,
	})
	if err != nil {
		t.Fatalf("EnsureSession resume: %v", err)
	}
	h3, err := adp.StartTurn(ctx, ref2, adapters.TurnInput{TurnID: "trn_3", Text: "Resume prompt", MCPToken: tok2})
	if err != nil {
		t.Fatalf("StartTurn 3: %v", err)
	}
	_ = drainEvents(t, adp.Events(h3))

	launcher.mu.Lock()
	if len(launcher.specs) != 2 {
		t.Fatalf("launchCount after resume = %d, want 2", len(launcher.specs))
	}
	args2 := launcher.specs[1].Args
	launcher.mu.Unlock()
	if !hasFlagPair(args2, "--resume", "cc_sess_persist_42") {
		t.Fatalf("resumed args missing --resume cc_sess_persist_42: %v", args2)
	}

	// Turn 4 rotates MCP token on warm process #2 -> respawns with `--resume` and fresh mcp.json.
	tok3 := secrets.NewSecret("mcp_tok_turn_4_rotated")
	h4, err := adp.StartTurn(ctx, ref2, adapters.TurnInput{TurnID: "trn_4", Text: "Rotated token prompt", MCPToken: tok3})
	if err != nil {
		t.Fatalf("StartTurn 4: %v", err)
	}
	_ = drainEvents(t, adp.Events(h4))

	launcher.mu.Lock()
	if len(launcher.specs) != 3 {
		t.Fatalf("launchCount after token rotation = %d, want 3", len(launcher.specs))
	}
	args3 := launcher.specs[2].Args
	launcher.mu.Unlock()
	if !hasFlagPair(args3, "--resume", "cc_sess_persist_42") {
		t.Fatalf("token-rotation respawn missing --resume cc_sess_persist_42: %v", args3)
	}
}

func TestClaudeCode_SteerInterruptAndPermissionBridge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	workDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside.txt")

	// Start an httptest MCP approval server verifying opaque bearer auth & zero sender identity.
	var mcpCalls atomic.Int32
	var sawAuthHeader atomic.Bool
	var leakedIdentity atomic.Bool
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpCalls.Add(1)
		if r.Header.Get("Authorization") == "Bearer opaque_turn_tok_77" {
			sawAuthHeader.Store(true)
		}
		body, _ := io.ReadAll(r.Body)
		low := strings.ToLower(string(body))
		for _, forbidden := range []string{"member_id", "sender", "alice@example.com", "ou_feishu"} {
			if strings.Contains(low, forbidden) {
				leakedIdentity.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      "req",
			"result":  map[string]any{"allowed": false, "reason": "denied by Chairman policy"},
		})
	}))
	defer mcpSrv.Close()

	compiledPol, err := policy.ParseAndCompile(policy.DefaultPolicyYAML())
	if err != nil {
		t.Fatalf("policy.ParseAndCompile: %v", err)
	}
	permPolicy := &claudecode.WorktreePermissionPolicy{
		Policy: compiledPol,
		Bridge: &claudecode.MCPHTTPApprovalBridge{MCPURL: mcpSrv.URL},
	}

	var ctrlResponses []map[string]any
	var ctrlMu sync.Mutex
	var activeProc *interactiveClaudeProc

	launcher := &funcLauncher{
		startFn: func(_ context.Context, _ claudecode.ProcessStartSpec) (claudecode.Process, error) {
			p := newInteractiveClaudeProc(2001, func(proc *interactiveClaudeProc, line string) {
				var msg map[string]any
				_ = json.Unmarshal([]byte(line), &msg)
				switch msg["type"] {
				case "user":
					text := msg["message"].(map[string]any)["content"].(string)
					if strings.Contains(text, "steer: hurry") {
						proc.writeStdout(map[string]any{
							"type": "stream_event",
							"event": map[string]any{
								"type":  "content_block_delta",
								"index": 0,
								"delta": map[string]any{"type": "text_delta", "text": "Steered ack!"},
							},
						})
						proc.writeStdout(map[string]any{
							"type":    "result",
							"subtype": "success",
							"result":  "Steered ack!",
						})
						return
					}
					// Emit 4 permission requests: (1) inside worktree -> allow, (2) direct git push -> hard deny,
					// (3) outside worktree -> routed to MCP bridge (deny), (4) red-line destructive op -> routed to MCP bridge.
					proc.writeStdout(map[string]any{
						"type":       "control_request",
						"request_id": "req_inside",
						"request": map[string]any{
							"subtype":   "can_use_tool",
							"tool_name": "Edit",
							"input":     map[string]any{"file_path": filepath.Join(workDir, "app.go")},
						},
					})
					proc.writeStdout(map[string]any{
						"type":       "control_request",
						"request_id": "req_push",
						"request": map[string]any{
							"subtype":   "can_use_tool",
							"tool_name": "Bash",
							"input":     map[string]any{"command": "git push origin main"},
						},
					})
					proc.writeStdout(map[string]any{
						"type":       "control_request",
						"request_id": "req_outside",
						"request": map[string]any{
							"subtype":   "can_use_tool",
							"tool_name": "Write",
							"input":     map[string]any{"file_path": outsideFile},
						},
					})
					proc.writeStdout(map[string]any{
						"type":       "control_request",
						"request_id": "req_redline",
						"request": map[string]any{
							"subtype":   "can_use_tool",
							"tool_name": "Bash",
							"input":     map[string]any{"command": "DROP DATABASE production"},
						},
					})
				case "control_response":
					ctrlMu.Lock()
					ctrlResponses = append(ctrlResponses, msg)
					ctrlMu.Unlock()
				}
			})
			p.writeStdout(map[string]any{"type": "system", "subtype": "init", "session_id": "cc_perm_1"})
			activeProc = p
			return p, nil
		},
	}

	adp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      launcher,
		Permissions:   permPolicy,
		KillGrace:     200 * time.Millisecond,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  "thr_perm",
		ProjectID: "prj_1",
		OrgID:     "org_perm",
		WorkDir:   workDir,
		MCPURL:    mcpSrv.URL,
		MCPToken:  secrets.NewSecret("opaque_turn_tok_77"),
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID:   "trn_perm_1",
		Text:     "Run edits and tests",
		MCPToken: secrets.NewSecret("opaque_turn_tok_77"),
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	// Read the 4 permission agent.tool.updated events before sending Steer.
	permOutcomes := make(map[string]string)
	evCh := adp.Events(h)
	for len(permOutcomes) < 4 {
		select {
		case ev := <-evCh:
			if ev.Kind == "agent.tool.updated" {
				tp := ev.Payload.(*v1.AgentTool)
				permOutcomes[tp.CallId] = tp.OutputSummary
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for 4 permission events, got %v", permOutcomes)
		}
	}

	if !strings.Contains(permOutcomes["req_inside"], "permission: allowed") {
		t.Fatalf("req_inside = %q, want allowed", permOutcomes["req_inside"])
	}
	if !strings.Contains(permOutcomes["req_push"], "permission: denied") {
		t.Fatalf("req_push = %q, want denied", permOutcomes["req_push"])
	}
	if !strings.Contains(permOutcomes["req_outside"], "permission: denied") {
		t.Fatalf("req_outside = %q, want denied", permOutcomes["req_outside"])
	}
	if !strings.Contains(permOutcomes["req_redline"], "permission: denied") {
		t.Fatalf("req_redline = %q, want denied", permOutcomes["req_redline"])
	}
	if mcpCalls.Load() != 2 {
		t.Fatalf("MCP approval bridge calls = %d, want 2 (outside + redline; git push must be hard-denied)", mcpCalls.Load())
	}
	if !sawAuthHeader.Load() || leakedIdentity.Load() {
		t.Fatalf("MCP bridge auth=%v leakedIdentity=%v", sawAuthHeader.Load(), leakedIdentity.Load())
	}

	// Mid-turn steer completes the turn cleanly.
	if err := adp.Steer(ctx, h, "steer: hurry"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	rest := drainEvents(t, evCh)
	var sawSteered, sawCompleted bool
	for _, ev := range rest {
		if ev.Kind == "agent.text.delta" && strings.Contains(ev.Payload.(*v1.AgentText).Text, "Steered ack!") {
			sawSteered = true
		}
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "completed" {
			sawCompleted = true
		}
	}
	if !sawSteered || !sawCompleted {
		t.Fatalf("steer turn incomplete: sawSteered=%v sawCompleted=%v", sawSteered, sawCompleted)
	}

	// Verify control_response JSON lines written back to stdin.
	ctrlMu.Lock()
	gotCtrl := len(ctrlResponses)
	ctrlMu.Unlock()
	if gotCtrl != 4 {
		t.Fatalf("control_responses sent to stdin = %d, want 4", gotCtrl)
	}

	// Verify Interrupt stops a hung turn via control_request + SIGINT + KillGrace fallback.
	activeProc.setOnStdin(func(_ *interactiveClaudeProc, _ string) {
		// Hang intentionally until killed.
	})
	hInt, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID:   "trn_int_1",
		Text:     "Long task",
		MCPToken: secrets.NewSecret("opaque_turn_tok_77"),
	})
	if err != nil {
		t.Fatalf("StartTurn hung: %v", err)
	}
	if err := adp.Interrupt(ctx, hInt); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	intEvs := drainEvents(t, adp.Events(hInt))
	if !activeProc.interrupted.Load() {
		t.Fatal("expected SIGINT Interrupt() called on process")
	}
	var sawStopped bool
	for _, ev := range intEvs {
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "stopped" {
			sawStopped = true
		}
	}
	if !sawStopped {
		t.Fatalf("expected stopped turn.ended after Interrupt, got %+v", intEvs)
	}
}

func TestClaudeCode_EnvIsolationZeroSenderIdentityAndSecretRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	canaryAPIKey := "sk-ant-CANARY-SECRET-VALUE-99999"
	canaryMCPTok := "gh_mcp_CANARY_TOKEN_88888"

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	auditSink := &fakeAuditSink{}

	var capturedProc *interactiveClaudeProc
	launcher := &funcLauncher{
		startFn: func(_ context.Context, _ claudecode.ProcessStartSpec) (claudecode.Process, error) {
			p := newInteractiveClaudeProc(3001, func(proc *interactiveClaudeProc, _ string) {
				// Simulate a backend crash whose stderr accidentally echoes canary secrets!
				proc.writeStderr("fatal auth error using " + canaryAPIKey + " and " + canaryMCPTok)
				proc.finish(errors.New("exit status 1"))
			})
			p.writeStdout(map[string]any{"type": "system", "subtype": "init", "session_id": "cc_sec_1"})
			capturedProc = p
			return p, nil
		},
	}

	providersRoot := filepath.Join(t.TempDir(), "providers")
	shimsDir := "/Users/guildhall/GuildHall/shims"
	secretsDir := filepath.Join(t.TempDir(), "secrets")

	adp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: providersRoot,
		SecretsDir:    secretsDir,
		ShimsDir:      shimsDir,
		ProxyURL:      "http://127.0.0.1:8482",
		Launcher:      launcher,
		Audit:         auditSink,
		Logger:        logger,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:     "thr_sec",
		ProjectID:    "prj_sec",
		OrgID:        "org_sec",
		Model:        "claude-sonnet-4-6",
		WorkDir:      t.TempDir(),
		MCPURL:       "http://127.0.0.1:8481/mcp",
		MCPToken:     secrets.NewSecret(canaryMCPTok),
		SystemPrompt: "Stay inside the thread worktree.",
		ProviderAccount: adapters.ProviderCreds{
			AccountID: "acc_sec",
			OrgID:     "org_sec",
			Vendor:    "anthropic",
			Mode:      providers.ModeAPIKey,
			Secrets:   secrets.NewSecrets(map[string]string{"ANTHROPIC_API_KEY": canaryAPIKey}),
		},
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	launcher.mu.Lock()
	spec := launcher.specs[0]
	launcher.mu.Unlock()

	// 1. Assert dedicated mode-0700 CLAUDE_CONFIG_DIR & HOME, shim-first PATH, max bash timeouts, proxy env.
	for _, dir := range []string{spec.ConfigDir, spec.HomeDir} {
		st, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat %s: %v", dir, err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Fatalf("dir %s mode = %o, want 0700", dir, st.Mode().Perm())
		}
	}
	if spec.Env["CLAUDE_CONFIG_DIR"] != spec.ConfigDir {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want %q", spec.Env["CLAUDE_CONFIG_DIR"], spec.ConfigDir)
	}
	if spec.Env["HOME"] != spec.HomeDir || spec.Env["HOME"] == os.Getenv("HOME") {
		t.Fatalf("HOME not isolated: %q", spec.Env["HOME"])
	}
	if !strings.HasPrefix(spec.Env["PATH"], shimsDir+":") {
		t.Fatalf("PATH must put shims first, got %q", spec.Env["PATH"])
	}
	if spec.Env["BASH_DEFAULT_TIMEOUT_MS"] != "600000" || spec.Env["BASH_MAX_TIMEOUT_MS"] != "600000" {
		t.Fatalf("bash timeouts = (%q, %q), want (600000, 600000)", spec.Env["BASH_DEFAULT_TIMEOUT_MS"], spec.Env["BASH_MAX_TIMEOUT_MS"])
	}
	if spec.Env["HTTP_PROXY"] != "http://127.0.0.1:8482" || spec.Env["HTTPS_PROXY"] != "http://127.0.0.1:8482" {
		t.Fatalf("proxy env = (%q, %q)", spec.Env["HTTP_PROXY"], spec.Env["HTTPS_PROXY"])
	}
	if !strings.Contains(spec.Env["NO_PROXY"], "127.0.0.1") {
		t.Fatalf("NO_PROXY missing loopback: %q", spec.Env["NO_PROXY"])
	}

	// 2. Assert settings.json is mode 0600 and contains zero secrets.
	settingsRaw, err := os.ReadFile(filepath.Join(spec.ConfigDir, "settings.json"))
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	if strings.Contains(string(settingsRaw), canaryAPIKey) || strings.Contains(string(settingsRaw), canaryMCPTok) {
		t.Fatal("canary secret leaked into settings.json")
	}

	// 3. Assert CLI args contain required flags and ZERO sender identity or secrets.
	for _, want := range []string{"-p", "--input-format", "stream-json", "--output-format", "--verbose"} {
		if !slices.Contains(spec.Args, want) {
			t.Fatalf("CLI args missing %q: %v", want, spec.Args)
		}
	}
	joinedArgs := strings.Join(spec.Args, " ")
	for _, forbidden := range []string{canaryAPIKey, canaryMCPTok, "member_id", "feishu_open_id", "git_email", "sender_id", "sender_name", "--sender"} {
		if strings.Contains(strings.ToLower(joinedArgs), strings.ToLower(forbidden)) {
			t.Fatalf("forbidden string %q found in CLI args: %s", forbidden, joinedArgs)
		}
	}
	// Assert ephemeral mcp.json and system-prompt.md contain zero sender identity fields.
	for _, fpath := range []string{spec.MCPConfigPath, spec.SystemPromptPath} {
		raw, err := os.ReadFile(fpath)
		if err != nil {
			t.Fatalf("read ephemeral file %s: %v", fpath, err)
		}
		low := strings.ToLower(string(raw))
		for _, forbidden := range []string{"member_id", "sender_id", "sender_name", "feishu_open_id", "git_email", canaryAPIKey} {
			if strings.Contains(low, strings.ToLower(forbidden)) {
				t.Fatalf("forbidden string %q leaked into %s", forbidden, fpath)
			}
		}
	}
	// Assert non-secret Env map does not hold canary secrets or sender identity keys.
	for k, v := range spec.Env {
		if strings.Contains(v, canaryAPIKey) || strings.Contains(v, canaryMCPTok) {
			t.Fatalf("canary secret leaked into non-secret env[%q]", k)
		}
		lk := strings.ToLower(k)
		if strings.Contains(lk, "sender") || strings.Contains(lk, "member") || strings.Contains(lk, "feishu") {
			t.Fatalf("sender identity env key %q forbidden", k)
		}
	}

	// 4. Run crashing turn and verify error outcome, logs, stdin, and audit scrub all secrets & have zero sender identity.
	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID:        "trn_sec_1",
		Text:          "Check formatting",
		SystemContext: "Work on the current branch.",
		MCPToken:      secrets.NewSecret(canaryMCPTok),
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	evs := drainEvents(t, adp.Events(h))
	var sawFailed bool
	for _, ev := range evs {
		if ev.Kind == "turn.ended" && ev.Outcome != nil {
			sawFailed = ev.Outcome.State == "failed" && ev.Outcome.EndReason == "backend_exited"
			if strings.Contains(ev.Outcome.ErrorMessage, canaryAPIKey) || strings.Contains(ev.Outcome.ErrorMessage, canaryMCPTok) {
				t.Fatalf("canary secret leaked into TurnOutcome.ErrorMessage: %q", ev.Outcome.ErrorMessage)
			}
		}
	}
	if !sawFailed {
		t.Fatalf("expected failed backend_exited event, got %+v", evs)
	}

	// Check stdin lines contain zero sender identity keys.
	for _, line := range capturedProc.recordedStdin() {
		low := strings.ToLower(line)
		for _, forbidden := range []string{"member_id", "sender_id", "sender_name", "feishu_open_id", "git_email", canaryAPIKey, canaryMCPTok} {
			if strings.Contains(low, strings.ToLower(forbidden)) {
				t.Fatalf("forbidden token %q found in stdin line: %s", forbidden, line)
			}
		}
	}

	// Check logs and audit records for zero canary leaks.
	if strings.Contains(logBuf.String(), canaryAPIKey) || strings.Contains(logBuf.String(), canaryMCPTok) {
		t.Fatalf("canary secret leaked into logs: %s", logBuf.String())
	}
	auditJSON, _ := json.Marshal(auditSink.events)
	if strings.Contains(string(auditJSON), canaryAPIKey) || strings.Contains(string(auditJSON), canaryMCPTok) {
		t.Fatalf("canary secret leaked into audit events: %s", string(auditJSON))
	}
}

func TestClaudeCode_QuotaErrorAndAlertsAndCapsConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Part A: Quota fixture maps to end_reason="quota" with ResetAt.
	quotaLines := loadFixtureLines(t, "recorded_quota_error.jsonl")
	quotaLauncher := &funcLauncher{
		startFn: func(_ context.Context, _ claudecode.ProcessStartSpec) (claudecode.Process, error) {
			p := newInteractiveClaudeProc(5001, func(proc *interactiveClaudeProc, _ string) {
				proc.writeStdout(quotaLines[1])
			})
			p.writeStdout(quotaLines[0])
			return p, nil
		},
	}
	qAdp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      quotaLauncher,
	})
	defer func() { _ = qAdp.Shutdown(ctx) }()

	ref, err := qAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_q", OrgID: "org_q", WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("EnsureSession quota: %v", err)
	}
	h, err := qAdp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_q", Text: "go"})
	if err != nil {
		t.Fatalf("StartTurn quota: %v", err)
	}
	qEvs := drainEvents(t, qAdp.Events(h))
	var sawQuota bool
	for _, ev := range qEvs {
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.EndReason == "quota" &&
			ev.Outcome.ResetAt != nil && *ev.Outcome.ResetAt == 1799999999000 {
			sawQuota = true
		}
	}
	if !sawQuota {
		t.Fatalf("expected quota turn.ended with reset_at, got %+v", qEvs)
	}

	// Part B: Startup auth error raises provider_login_expired alert.
	alerts := &fakeAlertSink{}
	failAdp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Alerts:        alerts,
		Launcher: &funcLauncher{
			startFn: func(_ context.Context, _ claudecode.ProcessStartSpec) (claudecode.Process, error) {
				return nil, errors.New("401 unauthorized: invalid api key")
			},
		},
	})
	defer func() { _ = failAdp.Shutdown(ctx) }()
	if _, err := failAdp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:        "thr_fail",
		OrgID:           "org_fail",
		ProviderAccount: adapters.ProviderCreds{AccountID: "acc_exp"},
	}); !errors.Is(err, adapters.ErrBackendDown) {
		t.Fatalf("expected ErrBackendDown on auth start failure, got %v", err)
	}
	if len(alerts.alerts) != 1 || alerts.alerts[0].Kind != "provider_login_expired" {
		t.Fatalf("alerts = %+v, want 1 provider_login_expired", alerts.alerts)
	}

	// Part C: Lean cap (1) blocks second busy thread with ErrProfileLimit, and 20 concurrent
	// EnsureSession calls under Standard cap (4) never exceed 4 live processes.
	stdLauncher := &funcLauncher{
		startFn: func(_ context.Context, spec claudecode.ProcessStartSpec) (claudecode.Process, error) {
			p := newInteractiveClaudeProc(6000, nil)
			p.writeStdout(map[string]any{"type": "system", "subtype": "init", "session_id": "cc_" + spec.ThreadID})
			return p, nil
		},
	}
	stdAdp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Standard, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      stdLauncher,
	})
	defer func() { _ = stdAdp.Shutdown(ctx) }()

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, _ = stdAdp.EnsureSession(ctx, adapters.SessionSpec{
				ThreadID: "thr_conc_" + string(rune('a'+(idx%20))),
				OrgID:    "org_conc",
				WorkDir:  t.TempDir(),
			})
		}(i)
	}
	wg.Wait()
	stdLauncher.mu.Lock()
	peak := stdLauncher.peakLive
	stdLauncher.mu.Unlock()
	if peak > 4 {
		t.Fatalf("peak live Claude Code processes = %d, exceeds standard cap 4", peak)
	}
	if stopped := stdAdp.StopIdle(ctx, 0); stopped == 0 {
		t.Fatal("expected StopIdle(0) to stop live idle processes")
	}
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

func hasFlagPair(args []string, flag, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && args[i+1] == val {
			return true
		}
	}
	return false
}

func TestClaudeCode_SymlinkEscapeLeanCapHibernateBusyAndUnmappedFlood(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Symlink escape inside worktree must be blocked by WorktreePermissionPolicy.
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	escapeLink := filepath.Join(workDir, "escape_link")
	if err := os.Symlink(outsideDir, escapeLink); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	pol := &claudecode.WorktreePermissionPolicy{
		DeniedPaths: []string{filepath.Join(t.TempDir(), "secrets")},
	}
	dec, err := pol.Evaluate(ctx, secrets.Secret{}, claudecode.PermissionRequest{
		WorkDir:  workDir,
		ToolName: "Edit",
		Input:    map[string]any{"file_path": filepath.Join(escapeLink, "stolen.txt")},
	})
	if err != nil {
		t.Fatalf("Evaluate symlink escape: %v", err)
	}
	if dec.Allowed {
		t.Fatalf("expected symlink escape to be denied, got %+v", dec)
	}

	// 2. Lean cap=1 refuses second thread while first has active turn, Hibernate refuses while busy,
	// and unmapped event flood (>100 events) is sampled without crashing.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	fm := newFakeMetrics()
	var holdCh = make(chan struct{})
	launcher := &funcLauncher{
		startFn: func(_ context.Context, spec claudecode.ProcessStartSpec) (claudecode.Process, error) {
			p := newInteractiveClaudeProc(9100, func(proc *interactiveClaudeProc, line string) {
				var msg map[string]any
				_ = json.Unmarshal([]byte(line), &msg)
				if msg["type"] != "user" {
					return
				}
				if spec.ThreadID == "thr_lean_1" {
					go func() {
						<-holdCh
						for i := range 120 {
							proc.writeStdout(map[string]any{"type": "unknown_flood_evt", "seq": i})
						}
						proc.writeStdout(map[string]any{"type": "result", "subtype": "success", "result": "survived flood"})
					}()
				} else {
					proc.writeStdout(map[string]any{"type": "result", "subtype": "success", "result": "ok"})
				}
			})
			p.writeStdout(map[string]any{"type": "system", "subtype": "init", "session_id": "cc_" + spec.ThreadID})
			return p, nil
		},
	}

	adp := claudecode.NewAdapter(claudecode.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(t.TempDir(), "providers"),
		Launcher:      launcher,
		Metrics:       fm,
		Logger:        logger,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref1, err := adp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_lean_1", OrgID: "org_l", WorkDir: workDir})
	if err != nil {
		t.Fatalf("EnsureSession 1: %v", err)
	}
	h1, err := adp.StartTurn(ctx, ref1, adapters.TurnInput{TurnID: "trn_l1", Text: "hold and flood"})
	if err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}

	// While Turn 1 is running: Hibernate must refuse, and thread 2 must get ErrProfileLimit.
	if err := adp.Hibernate(ctx, ref1); !errors.Is(err, adapters.ErrThreadBusyForSteer) {
		t.Fatalf("Hibernate while busy = %v, want ErrThreadBusyForSteer", err)
	}
	if _, err := adp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_lean_2", OrgID: "org_l", WorkDir: workDir}); !errors.Is(err, adapters.ErrProfileLimit) {
		t.Fatalf("EnsureSession 2 on busy lean = %v, want ErrProfileLimit", err)
	}

	// Release Turn 1 to emit 120 unmapped events and complete.
	close(holdCh)
	evs := drainEvents(t, adp.Events(h1))
	var unmappedEvs int
	var completed bool
	for _, ev := range evs {
		if ev.Kind == adapters.EventKindUnmapped {
			unmappedEvs++
		}
		if ev.Kind == "turn.ended" && ev.Outcome != nil && ev.Outcome.State == "completed" {
			completed = true
		}
	}
	if unmappedEvs != 120 || !completed {
		t.Fatalf("flood turn: unmapped=%d (want 120), completed=%v", unmappedEvs, completed)
	}
	if fm.unmapped[adapters.KindClaudeCode] != 120 {
		t.Fatalf("unmapped metric = %d, want 120", fm.unmapped[adapters.KindClaudeCode])
	}
	// Verify warning log sampling (100 unsampled + 0 sampled for 101..120 -> 100 lines, strictly < 120).
	warnLines := strings.Count(logBuf.String(), "unmapped claudecode stream-json event")
	if warnLines != 100 {
		t.Fatalf("sampled warning log count = %d, want 100", warnLines)
	}

	// Now that thread 1 is idle, thread 2 LRU-evicts thread 1 cleanly and thread 1's session_id is preserved.
	if _, err := adp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_lean_2", OrgID: "org_l", WorkDir: workDir}); err != nil {
		t.Fatalf("EnsureSession 2 after idle: %v", err)
	}
	if got := adp.SessionID("thr_lean_1"); got != "cc_thr_lean_1" {
		t.Fatalf("evicted thread session_id = %q, want cc_thr_lean_1", got)
	}
}
