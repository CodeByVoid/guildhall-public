package acp_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/acp"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/codex"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// --- Test doubles ---

type fakeAuditSink struct {
	mu     sync.Mutex
	events []acp.AuditEvent
}

func (s *fakeAuditSink) Record(_ context.Context, ev acp.AuditEvent) error {
	s.mu.Lock()
	s.events = append(s.events, ev)
	s.mu.Unlock()
	return nil
}

func (s *fakeAuditSink) snapshot() []acp.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]acp.AuditEvent, len(s.events))
	copy(out, s.events)
	return out
}

type fakeACPLauncher struct {
	mu       sync.Mutex
	fake     *testkit.FakeACP
	specs    []acp.ProcessStartSpec
	starts   int
	live     int
	peakLive int
}

func newFakeACPLauncher(fake *testkit.FakeACP) *fakeACPLauncher {
	if fake == nil {
		fake = testkit.NewFakeACP("fake-acp")
	}
	return &fakeACPLauncher{fake: fake}
}

func (l *fakeACPLauncher) Start(ctx context.Context, spec acp.ProcessStartSpec) (acp.Process, error) {
	l.mu.Lock()
	l.starts++
	l.specs = append(l.specs, spec)
	l.live++
	if l.live > l.peakLive {
		l.peakLive = l.live
	}
	pid := 9000 + l.starts
	l.mu.Unlock()

	p := l.fake.Start(ctx)
	return &fakeACPProc{
		pid: pid,
		p:   p,
		onClose: func() {
			l.mu.Lock()
			l.live--
			l.mu.Unlock()
		},
	}, nil
}

func (l *fakeACPLauncher) startCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.starts
}

func (l *fakeACPLauncher) lastSpec() acp.ProcessStartSpec {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.specs) == 0 {
		return acp.ProcessStartSpec{}
	}
	return l.specs[len(l.specs)-1]
}

type fakeACPProc struct {
	pid     int
	p       *testkit.ACPProcess
	onClose func()
	once    sync.Once
}

func (w *fakeACPProc) PID() int              { return w.pid }
func (w *fakeACPProc) Stdin() io.WriteCloser { return w.p.Stdin }
func (w *fakeACPProc) Stdout() io.ReadCloser { return w.p.Stdout }
func (w *fakeACPProc) Stderr() io.ReadCloser { return nil }
func (w *fakeACPProc) Kill(_ context.Context) error {
	err := w.p.Close()
	w.once.Do(w.onClose)
	return err
}
func (w *fakeACPProc) Wait() error { return nil }

// fixtureReplayLauncher replays `testdata/recorded_session.jsonl` when `session/prompt` arrives.
type fixtureReplayLauncher struct {
	fixtureLines [][]byte
	mu           sync.Mutex
	inbound      []string
}

func newFixtureReplayLauncher(t *testing.T, fixturePath string) *fixtureReplayLauncher {
	t.Helper()
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture %s: %v", fixturePath, err)
	}
	var lines [][]byte
	for _, l := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(l)
		if len(trimmed) > 0 {
			lines = append(lines, append([]byte(nil), trimmed...))
		}
	}
	return &fixtureReplayLauncher{fixtureLines: lines}
}

func (l *fixtureReplayLauncher) Start(ctx context.Context, _ acp.ProcessStartSpec) (acp.Process, error) {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			_ = stdoutW.Close()
			_ = stdinR.Close()
		}()
		sc := bufio.NewScanner(stdinR)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		writeLine := func(b []byte) {
			_, _ = stdoutW.Write(append(append([]byte(nil), b...), '\n'))
		}
		for sc.Scan() {
			txt := sc.Text()
			l.mu.Lock()
			l.inbound = append(l.inbound, txt)
			l.mu.Unlock()
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.Unmarshal([]byte(txt), &req); err != nil {
				continue
			}
			switch req.Method {
			case "initialize":
				writeLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentInfo":{"name":"recorded-acp","version":"1.0.0"},"agentCapabilities":{"loadSession":true}}}`, string(req.ID))))
			case "session/new":
				writeLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"acp_rec_sess_1"}}`, string(req.ID))))
			case "session/prompt":
				for _, line := range l.fixtureLines {
					writeLine(line)
				}
				writeLine([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`, string(req.ID))))
			}
		}
	}()
	return &pipeProc{pid: 8801, stdin: stdinW, stdout: stdoutR, done: done}, nil
}

type pipeProc struct {
	pid    int
	stdin  io.WriteCloser
	stdout io.ReadCloser
	done   chan struct{}
	once   sync.Once
}

func (p *pipeProc) PID() int              { return p.pid }
func (p *pipeProc) Stdin() io.WriteCloser { return p.stdin }
func (p *pipeProc) Stdout() io.ReadCloser { return p.stdout }
func (p *pipeProc) Stderr() io.ReadCloser { return nil }
func (p *pipeProc) Kill(_ context.Context) error {
	p.once.Do(func() {
		_ = p.stdin.Close()
		_ = p.stdout.Close()
		<-p.done
	})
	return nil
}
func (p *pipeProc) Wait() error { <-p.done; return nil }

func drainEvents(t *testing.T, ch <-chan adapters.AdapterEvent, timeout time.Duration) []adapters.AdapterEvent {
	t.Helper()
	var out []adapters.AdapterEvent
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, ev)
		case <-timer.C:
			t.Fatalf("timed out waiting for turn events (got %d so far)", len(out))
		}
	}
}

// TestWP303_RecordedSessionReplayAndMetrics replays testdata/recorded_session.jsonl end-to-end
// through acp.Adapter and verifies every mapped Guild Hall event, WriteIntent flags, unmapped
// Prometheus metric counter, and zero sender identity / secret leakage.
func TestWP303_RecordedSessionReplayAndMetrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	reg := metrics.NewRegistry(metrics.Options{})
	mrec, err := adapters.RegisterMetrics(reg)
	if err != nil {
		t.Fatalf("RegisterMetrics: %v", err)
	}
	auditSink := &fakeAuditSink{}
	launcher := newFixtureReplayLauncher(t, filepath.Join("testdata", "recorded_session.jsonl"))

	adp := acp.NewAdapter(acp.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		ShimsDir:      filepath.Join(tmp, "shims"),
		Launcher:      launcher,
		Audit:         auditSink,
		Metrics:       mrec,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	secretCanary := "sk-acp-canary-secret-998877"
	mcpCanary := "mcp-acp-opaque-canary-112233"
	secBag := secrets.NewSecrets(map[string]string{"ACP_API_KEY": secretCanary})

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  "thr_rec_1",
		ProjectID: "prj_rec_1",
		OrgID:     "org_rec_1",
		WorkDir:   tmp,
		Model:     "gemini-2.5-pro",
		MCPToken:  secrets.NewSecret(mcpCanary),
		ProviderAccount: adapters.ProviderCreds{
			AccountID: "acc_rec_1",
			OrgID:     "org_rec_1",
			Vendor:    "opencode",
			Secrets:   secBag,
		},
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if ref.ID != "acp_rec_sess_1" {
		t.Fatalf("SessionRef.ID = %q, want acp_rec_sess_1", ref.ID)
	}

	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID:   "trn_rec_acp_1",
		Text:     "Fix handler validation and run tests.",
		MCPToken: secrets.NewSecret(mcpCanary),
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}

	evs := drainEvents(t, adp.Events(h), 5*time.Second)

	wantOrder := []string{
		"agent.reasoning.summary",
		"agent.plan",
		"agent.tool.started",    // edit
		"agent.file.changed",    // diff
		"agent.tool.ended",      // edit completed
		"agent.tool.started",    // execute
		"agent.terminal.output", // go test PASS
		"agent.tool.ended",      // execute completed
		"unmapped",              // experimental_telemetry
		"agent.text.delta",      // chunk 1
		"agent.text.delta",      // chunk 2
		"agent.usage",           // usage_update
		"agent.text.final",      // finalized accumulated text
		"turn.ended",            // end_turn -> COMPLETED
	}
	gotKinds := make([]string, 0, len(evs))
	for _, ev := range evs {
		gotKinds = append(gotKinds, ev.Kind)
	}
	if len(gotKinds) != len(wantOrder) {
		t.Fatalf("event sequence mismatch:\ngot  (%d): %v\nwant (%d): %v", len(gotKinds), gotKinds, len(wantOrder), wantOrder)
	}
	for i := range wantOrder {
		if gotKinds[i] != wantOrder[i] {
			t.Fatalf("event[%d] = %q, want %q (all=%v)", i, gotKinds[i], wantOrder[i], gotKinds)
		}
	}

	// Verify WriteIntent on mutating tool/file/terminal events and final text / usage / completion.
	if !evs[2].WriteIntent || !evs[3].WriteIntent || !evs[5].WriteIntent || !evs[6].WriteIntent {
		t.Fatalf("expected WriteIntent=true on edit/file/execute/terminal events")
	}
	fc := evs[3].Payload.(*v1.AgentFileChanged)
	if fc.GetPath() != "internal/api/handler.go" || fc.GetChange() != "modified" || fc.GetAdditions() != 2 || fc.GetDeletions() != 1 {
		t.Fatalf("unexpected AgentFileChanged: %+v", fc)
	}
	fin := evs[12].Payload.(*v1.AgentText)
	if fin.GetText() != "Updated handler.go and all tests pass." {
		t.Fatalf("agent.text.final = %q, want combined text", fin.GetText())
	}
	term := evs[13]
	if term.Outcome == nil || term.Outcome.State != "completed" || term.Usage == nil || term.Usage.TokensIn != 410 || term.Usage.TokensOut != 92 {
		t.Fatalf("unexpected turn.ended: outcome=%+v usage=%+v", term.Outcome, term.Usage)
	}

	// Verify Prometheus metrics counter recorded both mapped="true" and mapped="false" for kind="acp".
	var promBuf bytes.Buffer
	if err := reg.WriteText(&promBuf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	promText := promBuf.String()
	if !strings.Contains(promText, `guildhall_backend_events_total{kind="acp",mapped="false"} 1`) {
		t.Fatalf("expected unmapped metric counter == 1 for kind=acp, got:\n%s", promText)
	}
	if !strings.Contains(promText, `guildhall_backend_events_total{kind="acp",mapped="true"}`) {
		t.Fatalf("expected mapped=true metric counter for kind=acp, got:\n%s", promText)
	}

	// Verify zero canary credential leakage in audit events.
	for _, ae := range auditSink.snapshot() {
		raw, _ := json.Marshal(ae)
		if strings.Contains(string(raw), secretCanary) || strings.Contains(string(raw), mcpCanary) {
			t.Fatalf("secret leaked into audit event: %s", string(raw))
		}
	}
}

// TestWP303_FakeACPLifecycleZeroSenderIdentityAndEnvIsolation verifies FakeACP end-to-end:
// mode-0700 per-org config dir + HOME, shim-first PATH, loopback proxy, zero sender identity,
// Steer unsupported, Hibernate + session/load resume, and Interrupt -> session/cancel.
func TestWP303_FakeACPLifecycleZeroSenderIdentityAndEnvIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	fake := testkit.NewFakeACP("fake-acp-life")
	launcher := newFakeACPLauncher(fake)
	shimsDir := filepath.Join(tmp, "shims")

	adp := acp.NewAdapter(acp.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		ShimsDir:      shimsDir,
		BasePATH:      "/usr/bin:/bin",
		Launcher:      launcher,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	if adp.Kind() != adapters.KindACP {
		t.Fatalf("Kind() = %q, want acp", adp.Kind())
	}
	if caps := adp.Capabilities(); caps.Steer || !caps.Resume || caps.RunsPerProcess != 1 || caps.ProcessScope != adapters.ProcessScopeSession {
		t.Fatalf("unexpected Capabilities(): %+v", caps)
	}

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  "thr_life_1",
		ProjectID: "prj_life_1",
		OrgID:     "org_life_1",
		WorkDir:   tmp,
		ProviderAccount: adapters.ProviderCreds{
			AccountID: "acc_life_1",
			OrgID:     "org_life_1",
			Vendor:    "opencode",
		},
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	// Verify mode-0700 per-org config dir, dedicated HOME, shim-first PATH, loopback proxy.
	spec := launcher.lastSpec()
	for _, dir := range []string{spec.ConfigDir, spec.HomeDir} {
		st, serr := os.Stat(dir)
		if serr != nil {
			t.Fatalf("stat %s: %v", dir, serr)
		}
		if st.Mode().Perm() != 0o700 {
			t.Fatalf("dir %s mode = %o, want 0700", dir, st.Mode().Perm())
		}
	}
	if !strings.HasPrefix(spec.Env["PATH"], shimsDir+":") {
		t.Fatalf("PATH = %q, want shim-first prefix %q", spec.Env["PATH"], shimsDir+":")
	}
	if spec.Env["HTTP_PROXY"] != acp.DefaultProxyURL || spec.Env["HTTPS_PROXY"] != acp.DefaultProxyURL {
		t.Fatalf("proxy env mismatch: %+v", spec.Env)
	}
	if spec.Env["HOME"] != spec.HomeDir {
		t.Fatalf("HOME = %q, want dedicated %q", spec.Env["HOME"], spec.HomeDir)
	}

	// Run one turn and verify zero sender identity anywhere in recorded JSON-RPC calls.
	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID: "trn_life_1",
		Text:   "Summarize repository structure.",
	})
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	// Steer MUST return ErrSteerUnsupported per Master Plan C5.4.
	if err := adp.Steer(ctx, h, "pivot"); !errors.Is(err, adapters.ErrSteerUnsupported) {
		t.Fatalf("Steer err = %v, want ErrSteerUnsupported", err)
	}
	evs := drainEvents(t, adp.Events(h), 5*time.Second)
	if len(evs) == 0 || evs[len(evs)-1].Kind != "turn.ended" || evs[len(evs)-1].Outcome.State != "completed" {
		t.Fatalf("expected completed turn, got %+v", evs)
	}
	for _, call := range fake.RecordedCalls() {
		raw := string(call.Params)
		for _, forbidden := range []string{"sender_id", "initiator_id", "member_id", "feishu_open_id", "alice@"} {
			if strings.Contains(strings.ToLower(raw), forbidden) {
				t.Fatalf("forbidden sender identity field %q leaked in %s: %s", forbidden, call.Method, raw)
			}
		}
	}

	// Hibernate stops the process while preserving sessionId -> next EnsureSession calls session/load!
	origSessionID := ref.ID
	if err := adp.Hibernate(ctx, ref); err != nil {
		t.Fatalf("Hibernate: %v", err)
	}
	if len(adp.LiveSessions()) != 0 {
		t.Fatalf("expected 0 live sessions after Hibernate, got %d", len(adp.LiveSessions()))
	}
	ref2, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_life_1",
		OrgID:    "org_life_1",
		WorkDir:  tmp,
	})
	if err != nil {
		t.Fatalf("EnsureSession resume: %v", err)
	}
	if ref2.ID != origSessionID {
		t.Fatalf("resumed sessionId = %q, want %q", ref2.ID, origSessionID)
	}
	sawLoad := false
	for _, call := range fake.RecordedCalls() {
		if call.Method == "session/load" {
			sawLoad = true
		}
	}
	if !sawLoad {
		t.Fatalf("expected session/load RPC after Hibernate resume")
	}

	// Test Interrupt sends session/cancel and emits turn.ended{stopped}.
	fake.EnqueueScript(testkit.ACPPromptScript{
		EventDelay:    5 * time.Millisecond,
		WaitForCancel: true,
		Updates: []testkit.ACPUpdate{
			{SessionUpdate: "agent_message_chunk", Fields: map[string]any{"content": map[string]any{"type": "text", "text": "Working..."}}},
		},
	})
	hCancel, err := adp.StartTurn(ctx, ref2, adapters.TurnInput{TurnID: "trn_cancel_1", Text: "Long job"})
	if err != nil {
		t.Fatalf("StartTurn cancel: %v", err)
	}
	// Wait for first event then interrupt.
	evCh := adp.Events(hCancel)
	firstEv := <-evCh
	if firstEv.Kind != "agent.text.delta" {
		t.Fatalf("expected first delta before interrupt, got %q", firstEv.Kind)
	}
	if err := adp.Interrupt(ctx, hCancel); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	rest := drainEvents(t, evCh, 5*time.Second)
	last := rest[len(rest)-1]
	if last.Kind != "turn.ended" || last.Outcome == nil || last.Outcome.State != "stopped" {
		t.Fatalf("expected stopped turn after Interrupt, got %+v", last)
	}
}

// TestWP303_PolicyGatedPermissions verifies ACP `session/request_permission` evaluation through
// WorktreePermissionPolicy (worktree allow, git push/secrets hard-deny, red-line + outside-worktree
// MCP approval bridge with zero sender identity).
func TestWP303_PolicyGatedPermissions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "worktree")
	outsideDir := filepath.Join(tmp, "outside")
	secretsDir := filepath.Join(tmp, "secrets")
	for _, d := range []string{workDir, outsideDir, secretsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Compile default policy containing Master Plan Part 14 bilingual red-line rules.
	compiledPol, err := policy.ParseAndCompile(policy.DefaultPolicyYAML())
	if err != nil {
		t.Fatalf("policy.ParseAndCompile: %v", err)
	}

	// Fake loopback MCP server verifying opaque bearer token and ZERO sender identity.
	var (
		bridgeMu    sync.Mutex
		bridgeCalls []string
		bridgeAllow = false
	)
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bridgeMu.Lock()
		bridgeCalls = append(bridgeCalls, r.Header.Get("Authorization")+"|"+string(body))
		allow := bridgeAllow
		bridgeMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      "1",
			"result": map[string]any{
				"allowed": allow,
				"reason":  "mcp_policy_decision",
			},
		})
	}))
	defer mcpSrv.Close()

	permPol := &acp.WorktreePermissionPolicy{
		Policy:      compiledPol,
		DeniedPaths: []string{secretsDir},
		Bridge: &acp.MCPHTTPApprovalBridge{
			MCPURL:     mcpSrv.URL,
			HTTPClient: mcpSrv.Client(),
		},
	}

	fake := testkit.NewFakeACP("fake-acp-perm")
	launcher := newFakeACPLauncher(fake)
	auditSink := &fakeAuditSink{}
	adp := acp.NewAdapter(acp.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		SecretsDir:    secretsDir,
		Launcher:      launcher,
		Permissions:   permPol,
		Audit:         auditSink,
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID:  "thr_perm_1",
		ProjectID: "prj_perm_1",
		OrgID:     "org_perm_1",
		WorkDir:   workDir,
		MCPToken:  secrets.NewSecret("opaque_turn_tok_77"),
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}

	// 1. Inside worktree -> allowed -> turn completes cleanly.
	fake.EnqueueScript(testkit.ACPPromptScript{
		EventDelay:        2 * time.Millisecond,
		RequestPermission: true,
		PermissionTool: map[string]any{
			"toolCallId": "tc_ok",
			"title":      "Edit main.go",
			"kind":       "edit",
			"locations":  []map[string]any{{"path": filepath.Join(workDir, "main.go")}},
		},
		Updates: []testkit.ACPUpdate{
			{SessionUpdate: "agent_message_chunk", Fields: map[string]any{"content": map[string]any{"type": "text", "text": "Edited inside worktree."}}},
		},
		StopReason: "end_turn",
	})
	h1, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_perm_ok", Text: "Edit main.go"})
	if err != nil {
		t.Fatalf("StartTurn ok: %v", err)
	}
	evs1 := drainEvents(t, adp.Events(h1), 5*time.Second)
	if evs1[len(evs1)-1].Outcome.State != "completed" {
		t.Fatalf("expected worktree edit to succeed, got %+v", evs1[len(evs1)-1])
	}

	// 2. Direct `git push` -> hard-denied (never even reaches MCP bridge) -> FakeACP returns refusal.
	fake.EnqueueScript(testkit.ACPPromptScript{
		EventDelay:        2 * time.Millisecond,
		RequestPermission: true,
		PermissionTool: map[string]any{
			"toolCallId": "tc_push",
			"title":      "Run git push",
			"kind":       "execute",
			"rawInput":   map[string]any{"command": "git push origin main"},
		},
		StopReason: "end_turn",
	})
	h2, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_perm_push", Text: "Push code"})
	if err != nil {
		t.Fatalf("StartTurn push: %v", err)
	}
	evs2 := drainEvents(t, adp.Events(h2), 5*time.Second)
	if evs2[len(evs2)-1].Outcome.State != "failed" || evs2[len(evs2)-1].Outcome.EndReason != "refusal" {
		t.Fatalf("expected direct git push to be rejected (refusal), got %+v", evs2[len(evs2)-1])
	}

	// 3. Protected secrets path -> hard-denied (never reaches MCP bridge).
	fake.EnqueueScript(testkit.ACPPromptScript{
		EventDelay:        2 * time.Millisecond,
		RequestPermission: true,
		PermissionTool: map[string]any{
			"toolCallId": "tc_sec",
			"title":      "Read master key",
			"kind":       "read",
			"locations":  []map[string]any{{"path": filepath.Join(secretsDir, "key.age")}},
		},
		StopReason: "end_turn",
	})
	h3, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_perm_sec", Text: "Read secrets"})
	if err != nil {
		t.Fatalf("StartTurn secrets: %v", err)
	}
	evs3 := drainEvents(t, adp.Events(h3), 5*time.Second)
	if evs3[len(evs3)-1].Outcome.State != "failed" || evs3[len(evs3)-1].Outcome.EndReason != "refusal" {
		t.Fatalf("expected secrets path read to be rejected, got %+v", evs3[len(evs3)-1])
	}
	bridgeMu.Lock()
	if len(bridgeCalls) != 0 {
		t.Fatalf("hard-denied actions must not hit approval bridge, got %d calls", len(bridgeCalls))
	}
	bridgeMu.Unlock()

	// 4. Outside worktree -> routed to MCP approval bridge (denied first, then approved).
	fake.EnqueueScript(testkit.ACPPromptScript{
		EventDelay:        2 * time.Millisecond,
		RequestPermission: true,
		PermissionTool: map[string]any{
			"toolCallId": "tc_out",
			"title":      "Edit outside worktree",
			"kind":       "edit",
			"locations":  []map[string]any{{"path": filepath.Join(outsideDir, "escape.txt")}},
		},
		StopReason: "end_turn",
	})
	h4, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_perm_out", Text: "Escape worktree"})
	if err != nil {
		t.Fatalf("StartTurn outside: %v", err)
	}
	evs4 := drainEvents(t, adp.Events(h4), 5*time.Second)
	if evs4[len(evs4)-1].Outcome.State != "failed" || evs4[len(evs4)-1].Outcome.EndReason != "refusal" {
		t.Fatalf("expected outside-worktree edit denied by bridge, got %+v", evs4[len(evs4)-1])
	}

	bridgeMu.Lock()
	if len(bridgeCalls) != 1 {
		t.Fatalf("expected 1 MCP approval bridge call, got %d", len(bridgeCalls))
	}
	if !strings.HasPrefix(bridgeCalls[0], "Bearer opaque_turn_tok_77|") {
		t.Fatalf("expected opaque bearer token on MCP bridge call, got %q", bridgeCalls[0])
	}
	if strings.Contains(strings.ToLower(bridgeCalls[0]), "sender_id") || strings.Contains(strings.ToLower(bridgeCalls[0]), "member_id") {
		t.Fatalf("sender identity leaked into MCP approval call: %q", bridgeCalls[0])
	}
	bridgeMu.Unlock()

	// 5. Outside worktree approved by MCP bridge -> succeeds!
	bridgeMu.Lock()
	bridgeAllow = true
	bridgeMu.Unlock()
	fake.EnqueueScript(testkit.ACPPromptScript{
		EventDelay:        2 * time.Millisecond,
		RequestPermission: true,
		PermissionTool: map[string]any{
			"toolCallId": "tc_out_ok",
			"title":      "Edit approved external file",
			"kind":       "edit",
			"locations":  []map[string]any{{"path": filepath.Join(outsideDir, "approved.txt")}},
		},
		Updates: []testkit.ACPUpdate{
			{SessionUpdate: "agent_message_chunk", Fields: map[string]any{"content": map[string]any{"type": "text", "text": "Approved edit done."}}},
		},
		StopReason: "end_turn",
	})
	h5, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_perm_out_ok", Text: "Approved external edit"})
	if err != nil {
		t.Fatalf("StartTurn outside approved: %v", err)
	}
	evs5 := drainEvents(t, adp.Events(h5), 5*time.Second)
	if evs5[len(evs5)-1].Outcome.State != "completed" {
		t.Fatalf("expected bridge-approved edit to succeed, got %+v", evs5[len(evs5)-1])
	}

	// 6. Red-line destructive command inside worktree -> classified by policy.CompiledPolicy & routed to MCP bridge!
	bridgeMu.Lock()
	bridgeAllow = false
	bridgeMu.Unlock()
	fake.EnqueueScript(testkit.ACPPromptScript{
		EventDelay:        2 * time.Millisecond,
		RequestPermission: true,
		PermissionTool: map[string]any{
			"toolCallId": "tc_redline",
			"title":      "Drop production database",
			"kind":       "execute",
			"rawInput":   map[string]any{"command": "rm -rf / && DROP DATABASE prod", "cwd": workDir},
		},
		StopReason: "end_turn",
	})
	h6, err := adp.StartTurn(ctx, ref, adapters.TurnInput{TurnID: "trn_perm_redline", Text: "Run destructive op"})
	if err != nil {
		t.Fatalf("StartTurn redline: %v", err)
	}
	evs6 := drainEvents(t, adp.Events(h6), 5*time.Second)
	if evs6[len(evs6)-1].Outcome.State != "failed" || evs6[len(evs6)-1].Outcome.EndReason != "refusal" {
		t.Fatalf("expected red-line command denied by bridge, got %+v", evs6[len(evs6)-1])
	}
	bridgeMu.Lock()
	if len(bridgeCalls) != 3 || !strings.Contains(bridgeCalls[2], `"red_line_category":"`) {
		t.Fatalf("expected red-line call routed to MCP bridge with category, calls=%v", bridgeCalls)
	}
	bridgeMu.Unlock()
}

// TestWP303_LeanSharedSecondSlotWithCodex verifies V6-13 (Master Plan Part 21.5, C5.4, WP-303):
//   - ACP IS allowed on lean (`Caps.AcpAllowed() == true`, zero lean refusal!).
//   - On lean limits (`limits.For(limits.Lean, limits.DiskNormal)`), starting a Codex turn and an
//     ACP turn concurrently shares the 2nd executor slot: the later one waits with
//     `turn.wait.agentSlot` (`"Waiting for an agent slot · 1 ahead"`) and starts automatically
//     the moment the first ends — verified BOTH via `SharedExecutorSlotPool` directly AND through
//     the real `turns.Scheduler` + real `codex.Adapter` + real `acp.Adapter`!
func TestWP303_LeanSharedSecondSlotWithCodex(t *testing.T) {
	ctx := context.Background()

	t.Run("shared_slot_pool_lean_waits_1_ahead_and_auto_starts", func(t *testing.T) {
		leanCaps := limits.For(limits.Lean, limits.DiskNormal)
		if !leanCaps.AcpAllowed() || !leanCaps.CodexACPShareSlot() || leanCaps.ACPProcesses() != 1 {
			t.Fatalf("unexpected lean ACP caps: allowed=%v share=%v procs=%d",
				leanCaps.AcpAllowed(), leanCaps.CodexACPShareSlot(), leanCaps.ACPProcesses())
		}

		pool := acp.NewSharedExecutorSlotPool(leanCaps)
		codexLease, err := pool.Acquire(ctx, adapters.KindCodex, nil)
		if err != nil {
			t.Fatalf("Codex acquire lean shared slot: %v", err)
		}

		tmp := t.TempDir()
		waitCh := make(chan acp.WaitNotice, 1)
		fake := testkit.NewFakeACP("lean-shared-acp")
		adp := acp.NewAdapter(acp.Config{
			Caps:          leanCaps,
			ProvidersRoot: filepath.Join(tmp, "providers"),
			Launcher:      newFakeACPLauncher(fake),
			SharedSlot:    pool,
			OnSlotWait: func(_, _ string, notice acp.WaitNotice) {
				waitCh <- notice
			},
		})
		defer func() { _ = adp.Shutdown(ctx) }()

		ref, err := adp.EnsureSession(ctx, adapters.SessionSpec{
			ThreadID: "thr_lean_acp",
			OrgID:    "org_lean",
			WorkDir:  tmp,
		})
		if err != nil {
			t.Fatalf("ACP EnsureSession must NOT refuse on lean: %v", err)
		}

		// Start ACP turn concurrently while Codex holds the lean 2nd slot.
		startedCh := make(chan adapters.TurnHandle, 1)
		errCh := make(chan error, 1)
		go func() {
			h, serr := adp.StartTurn(ctx, ref, adapters.TurnInput{
				TurnID: "trn_lean_acp_1",
				Text:   "Run ACP on shared lean slot.",
			})
			if serr != nil {
				errCh <- serr
				return
			}
			startedCh <- h
		}()

		// Verify ACP waits with canonical `turn.wait.agentSlot` ("Waiting for an agent slot · 1 ahead").
		select {
		case notice := <-waitCh:
			if notice.Reason != acp.WaitReasonAgentSlot || notice.Key != acp.WaitKeyAgentSlot || notice.NAhead != 1 {
				t.Fatalf("unexpected wait notice: %+v", notice)
			}
			if notice.Message != "Waiting for an agent slot · 1 ahead" {
				t.Fatalf("wait message = %q, want %q", notice.Message, "Waiting for an agent slot · 1 ahead")
			}
			if zh := acp.FormatAgentSlotWait("zh-Hans", notice.NAhead); zh != "等待智能体槽位 · 前面还有 1 个" {
				t.Fatalf("zh-Hans wait message = %q", zh)
			}
			if notice.HoldingBackend != adapters.KindCodex {
				t.Fatalf("HoldingBackend = %q, want codex", notice.HoldingBackend)
			}
		case err := <-errCh:
			t.Fatalf("ACP StartTurn unexpectedly failed on lean: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ACP turn.wait.agentSlot notice")
		}

		// ACP must still be waiting while Codex holds the slot.
		select {
		case h := <-startedCh:
			t.Fatalf("ACP turn started prematurely while Codex held lean shared slot: %+v", h)
		case <-time.After(40 * time.Millisecond):
		}

		// Release Codex -> ACP starts automatically and finishes cleanly!
		codexLease.Release()

		var acpHandle adapters.TurnHandle
		select {
		case acpHandle = <-startedCh:
		case err := <-errCh:
			t.Fatalf("ACP StartTurn after Codex release failed: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for ACP turn to start automatically after Codex ended")
		}

		evs := drainEvents(t, adp.Events(acpHandle), 5*time.Second)
		if evs[len(evs)-1].Kind != "turn.ended" || evs[len(evs)-1].Outcome.State != "completed" {
			t.Fatalf("expected ACP turn to complete after acquiring shared slot, got %+v", evs[len(evs)-1])
		}

		// Standard profile runs Codex + ACP concurrently without waiting.
		stdPool := acp.NewSharedExecutorSlotPool(limits.For(limits.Standard, limits.DiskNormal))
		l1, err := stdPool.Acquire(ctx, adapters.KindCodex, nil)
		if err != nil {
			t.Fatalf("standard codex acquire: %v", err)
		}
		waitedStd := false
		l2, err := stdPool.Acquire(ctx, adapters.KindACP, func(acp.WaitNotice) { waitedStd = true })
		if err != nil {
			t.Fatalf("standard acp acquire: %v", err)
		}
		if waitedStd {
			t.Fatalf("standard profile must NOT block ACP while Codex runs")
		}
		l1.Release()
		l2.Release()
	})

	t.Run("needs_16gb_acp_agent_refused_on_lean_only", func(t *testing.T) {
		tmp := t.TempDir()
		heavyAgent := acp.AgentProfile{
			Name:      "heavy-acp",
			Binary:    "heavy-acp",
			Needs16GB: true,
		}
		leanAdp := acp.NewAdapter(acp.Config{
			Caps:          limits.For(limits.Lean, limits.DiskNormal),
			Agent:         heavyAgent,
			ProvidersRoot: filepath.Join(tmp, "providers"),
			Launcher:      newFakeACPLauncher(testkit.NewFakeACP("heavy")),
		})
		defer func() { _ = leanAdp.Shutdown(ctx) }()

		_, err := leanAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_h1", OrgID: "org_h"})
		var ae *adapters.Error
		if !errors.As(err, &ae) || ae.WireCode() != connect.CodeFailedPrecondition || ae.WireReason() != "profile_limit" {
			t.Fatalf("expected failed_precondition/profile_limit for Needs16GB agent on lean, got %v", err)
		}

		stdAdp := acp.NewAdapter(acp.Config{
			Caps:          limits.For(limits.Standard, limits.DiskNormal),
			Agent:         heavyAgent,
			ProvidersRoot: filepath.Join(tmp, "providers-std"),
			Launcher:      newFakeACPLauncher(testkit.NewFakeACP("heavy")),
		})
		defer func() { _ = stdAdp.Shutdown(ctx) }()

		if _, err := stdAdp.EnsureSession(ctx, adapters.SessionSpec{ThreadID: "thr_h2", OrgID: "org_h", WorkDir: tmp}); err != nil {
			t.Fatalf("expected Needs16GB agent to succeed on standard, got %v", err)
		}
	})

	t.Run("real_turns_scheduler_codex_and_acp_adapters_on_lean", func(t *testing.T) {
		tmp := t.TempDir()
		fc := testkit.NewClock(testkit.DefaultClockStart)
		st := openTestStore(t, fc.Now)
		seedWorkspace(t, st, fc.UnixMilli(), "org_sched", "prj_sched", []string{"mem_1", "mem_2"})

		// Real Codex adapter backed by FakeCodex with a turn held open until we release it.
		codexFake := testkit.NewFakeCodex()
		codexGate := make(chan struct{})
		codexStarted := make(chan struct{})
		codexFake.EnqueueScript(testkit.CodexTurnScript{
			EventDelay:  2 * time.Millisecond,
			WaitForStop: true,
		})
		codexAdp := codex.NewAdapter(codex.Config{
			Caps:          limits.For(limits.Lean, limits.DiskNormal),
			ProvidersRoot: filepath.Join(tmp, "providers"),
			Launcher: &codexTestkitLauncher{fake: codexFake, onStart: func() {
				select {
				case <-codexStarted:
				default:
					close(codexStarted)
				}
			}},
		})
		defer func() { _ = codexAdp.Shutdown(ctx) }()

		// Real ACP adapter backed by FakeACP.
		acpFake := testkit.NewFakeACP("sched-acp")
		acpAdp := acp.NewAdapter(acp.Config{
			Caps:          limits.For(limits.Lean, limits.DiskNormal),
			ProvidersRoot: filepath.Join(tmp, "providers"),
			Launcher:      newFakeACPLauncher(acpFake),
		})
		defer func() { _ = acpAdp.Shutdown(ctx) }()

		sched, err := turns.New(turns.Config{
			Caps:         limits.For(limits.Lean, limits.DiskNormal),
			BootID:       "boot_wp303_lean",
			DefaultOrgID: "org_sched",
		}, turns.Deps{
			Store: st,
			Adapters: turns.AdapterMap{
				adapters.KindCodex: codexAdp,
				adapters.KindACP:   acpAdp,
			},
			Clock: fc,
		})
		if err != nil {
			t.Fatalf("turns.New: %v", err)
		}
		defer func() { _ = sched.Close(ctx) }()

		seedThreadAndPrompt(t, st, "thr_s_codex", "prj_sched", "mem_1", adapters.KindCodex, tmp, "codex task", fc.UnixMilli())
		seedThreadAndPrompt(t, st, "thr_s_acp", "prj_sched", "mem_2", adapters.KindACP, tmp, "acp task", fc.UnixMilli()+1)

		resCodex, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: "thr_s_codex"})
		if err != nil || !resCodex.Started {
			t.Fatalf("Offer codex: res=%+v err=%v", resCodex, err)
		}
		select {
		case <-codexStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Codex adapter start")
		}
		// Give Codex turn a moment to enter active state.
		waitFor(t, 3*time.Second, "codex turn active", func() bool {
			return sched.Stats().Pools.CodexUsed == 1
		})

		// Offer ACP turn while Codex holds the lean shared 2nd slot -> MUST wait with agent_slot & 1 ahead!
		resACP, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: "thr_s_acp"})
		if err != nil {
			t.Fatalf("Offer acp must NOT refuse on lean: %v", err)
		}
		if resACP.Started {
			t.Fatalf("expected ACP turn to wait while Codex holds lean shared slot")
		}
		if resACP.WaitingReason != turns.WaitReasonAgentSlot {
			t.Fatalf("WaitingReason = %q, want %q", resACP.WaitingReason, turns.WaitReasonAgentSlot)
		}
		// Inspect persisted `turn.waiting` event for n_ahead == 1.
		waitEv := findTurnWaitingEvent(t, st, "thr_s_acp")
		if waitEv == nil || waitEv.GetReason() != acp.WaitReasonAgentSlot || waitEv.GetDetail().GetNAhead() != 1 {
			t.Fatalf("expected turn.waiting reason=agent_slot n_ahead=1, got %+v", waitEv)
		}
		if msg := acp.FormatAgentSlotWait("en", int(waitEv.GetDetail().GetNAhead())); msg != "Waiting for an agent slot · 1 ahead" {
			t.Fatalf("formatted wait = %q", msg)
		}

		// Finish Codex turn -> ACP starts AUTOMATICALLY and completes through real acp.Adapter + FakeACP!
		close(codexGate)
		if err := sched.Stop(ctx, "thr_s_codex", "", "mem_1"); err != nil {
			t.Fatalf("Stop codex turn: %v", err)
		}

		waitFor(t, 5*time.Second, "ACP turn completes automatically after Codex ends", func() bool {
			return queryTurnState(t, st, "thr_s_acp") == "Completed"
		})
	})
}

// TestWP303_AntigravityQ22TermsCheckGate verifies Q22 (Master Plan 10.5, WP-303):
// Antigravity (`agy acp`) provider accounts MUST be refused before `providers.Service.RecordTermsCheck`
// is recorded in the pre-launch checklist (`failed_precondition/terms_not_accepted`) and MUST
// succeed immediately once `RecordTermsCheck` is recorded!
func TestWP303_AntigravityQ22TermsCheckGate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	fc := testkit.NewClock(testkit.DefaultClockStart)
	st := openTestStore(t, fc.Now)
	seedWorkspace(t, st, fc.UnixMilli(), "org_agy", "prj_agy", []string{"mem_admin", "mem_dev"})

	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(tmp, "secrets"),
		Keychain: secrets.NewMemoryKeychainProvider([]byte("0123456789abcdef0123456789abcdef")),
		Now:      fc.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	provSvc, err := providers.New(ctx, st, secStore, providers.Config{
		ProvidersDir: filepath.Join(tmp, "providers"),
	}, providers.Deps{Now: fc.Now})
	if err != nil {
		t.Fatalf("providers.New: %v", err)
	}
	defer func() { _ = provSvc.Close() }()

	apiKey := "agy-test-secret-key-001"
	acc, err := provSvc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID:    "org_agy",
		Vendor:   "antigravity",
		Mode:     providers.ModeAPIKey,
		Label:    "Team Antigravity",
		APIKey:   &apiKey,
		Enabled:  true,
		Executor: "acp",
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount: %v", err)
	}

	// Verify Q22 pre-launch checklist reports TermsMissing before RecordTermsCheck.
	checklist, err := provSvc.PrelaunchTermsChecklist(ctx)
	if err != nil {
		t.Fatalf("PrelaunchTermsChecklist: %v", err)
	}
	if len(checklist) != 1 || checklist[0].AccountID != acc.ID || checklist[0].State != providers.TermsMissing {
		t.Fatalf("expected checklist TermsMissing before RecordTermsCheck, got %+v", checklist)
	}

	fake := testkit.NewFakeACP("antigravity-agy-acp")
	launcher := newFakeACPLauncher(fake)
	adp := acp.NewAntigravityAdapter(acp.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		Launcher:      launcher,
		TermsGate:     acp.ProvidersTermsGate(provSvc),
	})
	defer func() { _ = adp.Shutdown(ctx) }()

	spec := adapters.SessionSpec{
		ThreadID:  "thr_agy_1",
		ProjectID: "prj_agy",
		OrgID:     "org_agy",
		WorkDir:   tmp,
		ProviderAccount: adapters.ProviderCreds{
			AccountID: acc.ID,
			OrgID:     "org_agy",
			Vendor:    "antigravity",
			Mode:      providers.ModeAPIKey,
		},
	}

	// 1. BEFORE RecordTermsCheck -> refused with failed_precondition/terms_not_accepted & 0 spawns.
	_, err = adp.EnsureSession(ctx, spec)
	if !errors.Is(err, acp.ErrTermsNotAccepted) {
		t.Fatalf("EnsureSession before RecordTermsCheck err = %v, want ErrTermsNotAccepted", err)
	}
	var ae *adapters.Error
	if !errors.As(err, &ae) || ae.WireCode() != connect.CodeFailedPrecondition || ae.WireReason() != acp.ReasonTermsNotAccepted {
		t.Fatalf("unexpected wire error before RecordTermsCheck: %+v", ae)
	}
	if launcher.startCount() != 0 {
		t.Fatalf("Antigravity must NOT spawn before RecordTermsCheck (starts=%d)", launcher.startCount())
	}

	// Also verify fail-closed when TermsGate is nil on an Antigravity adapter.
	nilGateAdp := acp.NewAntigravityAdapter(acp.Config{
		Caps:          limits.For(limits.Lean, limits.DiskNormal),
		ProvidersRoot: filepath.Join(tmp, "providers"),
		Launcher:      launcher,
	})
	defer func() { _ = nilGateAdp.Shutdown(ctx) }()
	if _, err := nilGateAdp.EnsureSession(ctx, spec); !errors.Is(err, acp.ErrTermsNotAccepted) {
		t.Fatalf("expected fail-closed ErrTermsNotAccepted when TermsGate is nil, got %v", err)
	}

	// 2. Record Q22 vendor terms check via providers.Service.RecordTermsCheck.
	updatedAcc, err := provSvc.RecordTermsCheck(ctx, "mem_admin", acc.ID, providers.TermsCheckInput{
		Vendor: "antigravity",
		Plan:   "Team Plan",
		Use:    "Internal Guild Hall coding hub for 8 engineers",
		Link:   "https://antigravity.google/terms",
		Note:   "Reviewed and approved during pre-launch checklist",
	})
	if err != nil {
		t.Fatalf("RecordTermsCheck: %v", err)
	}
	if updatedAcc.TermsCheckState != providers.TermsRecorded {
		t.Fatalf("TermsCheckState = %q, want recorded", updatedAcc.TermsCheckState)
	}

	// 3. AFTER RecordTermsCheck -> succeeds immediately and completes a full turn!
	ref, err := adp.EnsureSession(ctx, spec)
	if err != nil {
		t.Fatalf("EnsureSession after RecordTermsCheck failed: %v", err)
	}
	h, err := adp.StartTurn(ctx, ref, adapters.TurnInput{
		TurnID: "trn_agy_ok_1",
		Text:   "Inspect build config.",
	})
	if err != nil {
		t.Fatalf("StartTurn after RecordTermsCheck failed: %v", err)
	}
	evs := drainEvents(t, adp.Events(h), 5*time.Second)
	if len(evs) == 0 || evs[len(evs)-1].Kind != "turn.ended" || evs[len(evs)-1].Outcome.State != "completed" {
		t.Fatalf("expected Antigravity turn to complete cleanly after RecordTermsCheck, got %+v", evs)
	}
	if launcher.startCount() != 1 {
		t.Fatalf("expected 1 Antigravity process start after RecordTermsCheck, got %d", launcher.startCount())
	}

	// 4. Verify subscription-mode Antigravity account in a single-member org STILL requires RecordTermsCheck (Q22)!
	seedWorkspace(t, st, fc.UnixMilli()+10, "org_solo_agy", "prj_solo_agy", []string{"mem_solo"})
	soloAcc, err := provSvc.SaveProviderAccount(ctx, "mem_solo", providers.SaveProviderAccountInput{
		OrgID:    "org_solo_agy",
		Vendor:   "antigravity",
		Mode:     providers.ModeSubscription,
		Label:    "Solo Antigravity Subscription",
		Enabled:  true,
		Executor: "acp",
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount solo subscription: %v", err)
	}
	soloSpec := adapters.SessionSpec{
		ThreadID:  "thr_solo_agy",
		ProjectID: "prj_solo_agy",
		OrgID:     "org_solo_agy",
		WorkDir:   tmp,
		ProviderAccount: adapters.ProviderCreds{
			AccountID: soloAcc.ID,
			OrgID:     "org_solo_agy",
			Vendor:    "antigravity",
			Mode:      providers.ModeSubscription,
		},
	}
	if _, err := adp.EnsureSession(ctx, soloSpec); !errors.Is(err, acp.ErrTermsNotAccepted) {
		t.Fatalf("Antigravity solo subscription before RecordTermsCheck err = %v, want ErrTermsNotAccepted", err)
	}
	if _, err := provSvc.RecordTermsCheck(ctx, "mem_solo", soloAcc.ID, providers.TermsCheckInput{
		Vendor: "antigravity",
		Plan:   "Individual",
		Use:    "Solo engineering hub",
		Link:   "https://antigravity.google/terms",
	}); err != nil {
		t.Fatalf("RecordTermsCheck solo: %v", err)
	}
	// Evicts idle thr_agy_1 (lean cap=1) and starts thr_solo_agy cleanly once terms are recorded!
	if _, err := adp.EnsureSession(ctx, soloSpec); err != nil {
		t.Fatalf("Antigravity solo subscription after RecordTermsCheck failed: %v", err)
	}
}

// --- SQLite & Codex test helpers for scheduler integration ---

type codexTestkitLauncher struct {
	fake    *testkit.FakeCodex
	onStart func()
}

func (l *codexTestkitLauncher) Start(ctx context.Context, _ codex.ProcessStartSpec) (codex.Process, error) {
	if l.onStart != nil {
		l.onStart()
	}
	p := l.fake.Start(ctx)
	return &codexFakeProc{p: p}, nil
}

type codexFakeProc struct {
	p *testkit.CodexProcess
}

func (w *codexFakeProc) PID() int                     { return 7701 }
func (w *codexFakeProc) Stdin() io.WriteCloser        { return w.p.Stdin }
func (w *codexFakeProc) Stdout() io.ReadCloser        { return w.p.Stdout }
func (w *codexFakeProc) Stderr() io.ReadCloser        { return nil }
func (w *codexFakeProc) Kill(_ context.Context) error { return w.p.Close() }
func (w *codexFakeProc) Wait() error                  { return nil }

func openTestStore(t *testing.T, now func() time.Time) *store.Store {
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

func seedWorkspace(t *testing.T, st *store.Store, nowMs int64, orgID, prjID string, memberIDs []string) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'Acme', 'company', ?)`,
			orgID, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'Guild', 'build', 'hermes', ?)`,
			prjID, orgID, nowMs); err != nil {
			return err
		}
		for i, mid := range memberIDs {
			if _, err := w.ExecContext(context.Background(),
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				mid, fmt.Sprintf("ou_%s_%d", mid, i), "Member "+mid); err != nil {
				return err
			}
			if _, err := w.ExecContext(context.Background(),
				`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
				prjID, mid); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedWorkspace: %v", err)
	}
}

func seedThreadAndPrompt(t *testing.T, st *store.Store, threadID, prjID, memberID, backend, workDir, text string, nowMs int64) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, backend_override, worktree_path, last_seq, created_at, updated_at)
			 VALUES (?, ?, 'shared', ?, ?, 'idle', ?, ?, 1, ?, ?)`,
			threadID, prjID, memberID, "Thread "+threadID, backend, workDir, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, created_at)
			 VALUES (?, ?, 1, ?, ?, 'prompt', 'queue', 'queued', ?, '[]', ?)`,
			"msg_"+threadID, threadID, memberID, "cmsg_"+threadID, text, nowMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedThreadAndPrompt: %v", err)
	}
}

func findTurnWaitingEvent(t *testing.T, st *store.Store, threadID string) *v1.TurnWaiting {
	t.Helper()
	var found *v1.TurnWaiting
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(),
			`SELECT type, payload FROM event WHERE topic = ? ORDER BY seq ASC`, "thread:"+threadID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var typ string
			var raw []byte
			if err := rows.Scan(&typ, &raw); err != nil {
				return err
			}
			if typ == "turn.waiting" {
				var ev v1.Event
				if err := proto.Unmarshal(raw, &ev); err == nil && ev.GetTurnWaiting() != nil {
					found = ev.GetTurnWaiting()
				}
			}
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("findTurnWaitingEvent: %v", err)
	}
	return found
}

func queryTurnState(t *testing.T, st *store.Store, threadID string) string {
	t.Helper()
	var state string
	_ = st.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(),
			`SELECT state FROM turn WHERE thread_id = ? ORDER BY started_at DESC LIMIT 1`, threadID).Scan(&state)
	})
	return state
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}
