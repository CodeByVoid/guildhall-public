package procwatch_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/claudecode"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/codex"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/procwatch"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// Compile-time zero-glue wiring verification across peer Guild Hall packages (WP-130 readiness).
var (
	_ mempressure.IdleExecutorStopper  = (*procwatch.LifecycleManager)(nil)
	_ mempressure.BuildQueueController = (*buildq.Queue)(nil)
	_ mempressure.TurnController       = (*turns.Scheduler)(nil)
	_ procwatch.IdleAdapter            = (*claudecode.Adapter)(nil)
	_ procwatch.IdleAdapter            = (*codex.Adapter)(nil)
	_ procwatch.IdleAdapter            = (*hermes.Adapter)(nil)
)

type fakeIdleAdapter struct {
	kind     string
	mu       sync.Mutex
	calls    []time.Duration
	stoppedN int
}

func (f *fakeIdleAdapter) Kind() string { return f.kind }

func (f *fakeIdleAdapter) StopIdle(_ context.Context, olderThan time.Duration) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, olderThan)
	return f.stoppedN
}

type memAuditSink struct {
	mu     sync.Mutex
	events []procwatch.AuditEvent
}

func (a *memAuditSink) Record(_ context.Context, ev procwatch.AuditEvent) error {
	a.mu.Lock()
	a.events = append(a.events, ev)
	a.mu.Unlock()
	return nil
}

func TestIdleReaperProfilesLeanStandardPlusAcceptance(t *testing.T) {
	cases := []struct {
		profile     limits.Name
		wantClaude  time.Duration
		wantACP     time.Duration
		wantCodex   time.Duration
		wantHermes  time.Duration
		wantExecCap int
		wantHermCap int
	}{
		{limits.Lean, 2 * time.Minute, 2 * time.Minute, 2 * time.Minute, 5 * time.Minute, 2, 2},
		{limits.Standard, 5 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 6, 4},
		{limits.Plus, 10 * time.Minute, 10 * time.Minute, 15 * time.Minute, 15 * time.Minute, 8, 6},
	}

	for _, tc := range cases {
		t.Run(string(tc.profile), func(t *testing.T) {
			ctx := context.Background()
			clk := testkit.NewClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
			caps := limits.For(tc.profile, limits.DiskNormal)
			aud := &memAuditSink{}

			mgr, err := procwatch.NewLifecycleManager(procwatch.LifecycleOptions{
				Caps:  caps,
				Audit: aud,
				Now:   clk.Now,
			})
			if err != nil {
				t.Fatalf("NewLifecycleManager: %v", err)
			}

			// Verify idle timeouts come exclusively from limits.Caps (R19).
			if got := mgr.IdleTimeoutFor(adapters.KindClaudeCode); got != tc.wantClaude {
				t.Fatalf("ClaudeIdleStop = %v, want %v", got, tc.wantClaude)
			}
			if got := mgr.IdleTimeoutFor(adapters.KindACP); got != tc.wantACP {
				t.Fatalf("ACPIdleStop = %v, want %v", got, tc.wantACP)
			}
			if got := mgr.IdleTimeoutFor(adapters.KindCodex); got != tc.wantCodex {
				t.Fatalf("CodexIdleStop = %v, want %v", got, tc.wantCodex)
			}
			if got := mgr.IdleTimeoutFor(adapters.KindHermes); got != tc.wantHermes {
				t.Fatalf("HermesIdleStop = %v, want %v", got, tc.wantHermes)
			}

			var (
				claudeHibernated bool
				claudeResumedID  string
				busyHibernated   bool
				hermesHibernated bool
			)

			// Register an idle Claude Code executor, a busy Claude Code executor, and an idle Hermes executor.
			idleClaude, err := mgr.Register(procwatch.ExecutorSpec{
				ID:        "exec_claude_idle",
				Kind:      adapters.KindClaudeCode,
				ThreadID:  "thr_idle",
				SessionID: "sess_claude_42",
				PID:       41001,
				PGID:      41001,
				Slot:      1,
				Hibernate: func(context.Context) error {
					claudeHibernated = true
					return nil
				},
				Resume: func(_ context.Context, sessionID string) (procwatch.ResumeResult, error) {
					claudeResumedID = sessionID
					return procwatch.ResumeResult{PID: 42001, PGID: 42001, SessionID: sessionID}, nil
				},
			})
			if err != nil {
				t.Fatalf("Register idleClaude: %v", err)
			}
			if idleClaude.State != procwatch.ExecutorStateIdle {
				t.Fatalf("idleClaude initial state = %s, want idle", idleClaude.State)
			}

			_, err = mgr.Register(procwatch.ExecutorSpec{
				ID:        "exec_claude_busy",
				Kind:      adapters.KindClaudeCode,
				ThreadID:  "thr_busy",
				TurnID:    "trn_running_1",
				SessionID: "sess_busy",
				PID:       41002,
				PGID:      41002,
				Slot:      2,
				Hibernate: func(context.Context) error {
					busyHibernated = true
					return nil
				},
			})
			if err != nil {
				t.Fatalf("Register busyClaude: %v", err)
			}

			_, err = mgr.Register(procwatch.ExecutorSpec{
				ID:       "exec_hermes_idle",
				Kind:     adapters.KindHermes,
				Profile:  "coordinator",
				ThreadID: "thr_chat",
				PID:      41003,
				PGID:     41003,
				Hibernate: func(context.Context) error {
					hermesHibernated = true
					return nil
				},
			})
			if err != nil {
				t.Fatalf("Register hermes: %v", err)
			}

			inv := mgr.Inventory()
			if inv.ExecutorsCap != tc.wantExecCap || inv.HermesCap != tc.wantHermCap {
				t.Fatalf("Inventory caps = exec:%d hermes:%d, want %d/%d",
					inv.ExecutorsCap, inv.HermesCap, tc.wantExecCap, tc.wantHermCap)
			}
			if inv.ExecutorsLive != 2 || inv.HermesLive != 1 || inv.BusyCount != 1 || inv.IdleCount != 2 {
				t.Fatalf("Inventory live counts = %+v", inv)
			}

			// 1 second before Claude idle timeout -> nothing reaped.
			clk.Advance(tc.wantClaude - time.Second)
			if n := mgr.ReapIdle(ctx); n != 0 || claudeHibernated {
				t.Fatalf("reaped early at %v: n=%d claudeHib=%v", tc.wantClaude-time.Second, n, claudeHibernated)
			}

			// At exact Claude idle timeout -> idle Claude hibernates; busy Claude and Hermes stay live!
			clk.Advance(time.Second)
			if n := mgr.ReapIdle(ctx); n != 1 {
				t.Fatalf("ReapIdle at Claude timeout (%v) = %d, want 1", tc.wantClaude, n)
			}
			if !claudeHibernated || busyHibernated || hermesHibernated {
				t.Fatalf("unexpected hibernate states: claude=%v busy=%v hermes=%v",
					claudeHibernated, busyHibernated, hermesHibernated)
			}

			gotSnap, ok := mgr.Get("exec_claude_idle")
			if !ok || gotSnap.State != procwatch.ExecutorStateHibernated || gotSnap.PID != 0 || gotSnap.SessionID != "sess_claude_42" {
				t.Fatalf("hibernated snapshot = %+v (ok=%v), want hibernated pid=0 session=sess_claude_42", gotSnap, ok)
			}

			// Busy executor cannot be hibernated explicitly.
			if err := mgr.Hibernate(ctx, "exec_claude_busy", "manual"); !errors.Is(err, procwatch.ErrExecutorBusy) {
				t.Fatalf("Hibernate busy executor = %v, want ErrExecutorBusy", err)
			}

			// Subsequent turn resumes the hibernated Claude Code session cleanly with preserved SessionID (--resume).
			resumed, err := mgr.Resume(ctx, "exec_claude_idle", "trn_resumed_2")
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if claudeResumedID != "sess_claude_42" || resumed.PID != 42001 || resumed.State != procwatch.ExecutorStateRunning || resumed.TurnID != "trn_resumed_2" {
				t.Fatalf("resumed snapshot = %+v (resumedID=%q), want pid=42001 running trn_resumed_2", resumed, claudeResumedID)
			}

			// Advance past Hermes idle timeout -> idle Hermes hibernates; busy turns still untouched!
			clk.Advance(tc.wantHermes)
			if n := mgr.ReapIdle(ctx); n != 1 || !hermesHibernated || busyHibernated {
				t.Fatalf("ReapIdle at Hermes timeout = n:%d hermes:%v busy:%v", n, hermesHibernated, busyHibernated)
			}

			// Check ProtoExecutors reflects only currently live processes (2 busy Claude Code).
			protos := mgr.ProtoExecutors()
			if len(protos) != 2 {
				t.Fatalf("ProtoExecutors len = %d, want 2 live executors", len(protos))
			}
		})
	}
}

func TestWarnGuardStopsIdleClaudeCodeViaLifecycleManager(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC))
	caps := limits.For(limits.Lean, limits.DiskNormal)

	claudeAdapter := &fakeIdleAdapter{kind: adapters.KindClaudeCode, stoppedN: 1}
	mgr, err := procwatch.NewLifecycleManager(procwatch.LifecycleOptions{
		Caps:     caps,
		Adapters: []procwatch.IdleAdapter{claudeAdapter},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("NewLifecycleManager: %v", err)
	}

	var idleHibernated, busyHibernated bool
	_, _ = mgr.Register(procwatch.ExecutorSpec{
		ID:        "exec_idle_cc",
		Kind:      adapters.KindClaudeCode,
		ThreadID:  "thr_1",
		SessionID: "sess_1",
		PID:       50001,
		Hibernate: func(context.Context) error { idleHibernated = true; return nil },
	})
	_, _ = mgr.Register(procwatch.ExecutorSpec{
		ID:        "exec_busy_cc",
		Kind:      adapters.KindClaudeCode,
		ThreadID:  "thr_2",
		TurnID:    "trn_active",
		SessionID: "sess_2",
		PID:       50002,
		Hibernate: func(context.Context) error { busyHibernated = true; return nil },
	})

	// Wire real mempressure.Guard + mempressure.ActionController directly to *procwatch.LifecycleManager!
	g, err := mempressure.New(mempressure.Options{
		Caps: caps,
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("mempressure.New: %v", err)
	}
	ctrl := mempressure.NewActionController(g, mempressure.ActionOptions{
		IdleExecutors: mgr,
		Now:           clk.Now,
	})

	// Force pressure Warn -> immediately stops idle Claude Code (both tracked session and registered adapter)
	// without waiting for the 2-minute idle timer, while keeping the busy turn running!
	g.Evaluate(ctx, mempressure.Sample{At: clk.Now(), Pressure: mempressure.PressureWarn})

	if !idleHibernated {
		t.Fatal("idle Claude Code executor was not immediately stopped on pressure Warn")
	}
	if busyHibernated {
		t.Fatal("busy Claude Code executor was killed on pressure Warn; running turns must finish")
	}
	if len(claudeAdapter.calls) != 1 || claudeAdapter.calls[0] != 0 {
		t.Fatalf("adapter StopIdle calls = %v, want [0] (immediate stop)", claudeAdapter.calls)
	}
	if err := ctrl.AllowBuildStart(); !errors.Is(err, mempressure.ErrMemoryGuard) {
		t.Fatalf("AllowBuildStart = %v, want ErrMemoryGuard", err)
	}
	if err := ctrl.AllowReporterStart(); !errors.Is(err, mempressure.ErrMemoryGuard) {
		t.Fatalf("AllowReporterStart = %v, want ErrMemoryGuard", err)
	}
	if _, err := ctrl.AllowTurnStart(); err != nil {
		t.Fatalf("AllowTurnStart at Warn = %v, want nil", err)
	}
	if inv := mgr.Inventory(); inv.ExecutorsLive != 1 || inv.HibernatedCount != 1 {
		t.Fatalf("Inventory after warn = %+v, want 1 live / 1 hibernated", inv)
	}
}

type stubClaudeProcess struct {
	pid    int
	inR    *io.PipeReader
	inW    *io.PipeWriter
	outR   *io.PipeReader
	outW   *io.PipeWriter
	killed atomic.Bool
	done   chan struct{}
	once   sync.Once
}

func newStubClaudeProcess(pid int, initJSON string) *stubClaudeProcess {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &stubClaudeProcess{
		pid:  pid,
		inR:  inR,
		inW:  inW,
		outR: outR,
		outW: outW,
		done: make(chan struct{}),
	}
	go func() {
		_, _ = io.WriteString(outW, initJSON+"\n")
	}()
	return p
}

func (p *stubClaudeProcess) PID() int              { return p.pid }
func (p *stubClaudeProcess) Stdin() io.WriteCloser { return p.inW }
func (p *stubClaudeProcess) Stdout() io.ReadCloser { return p.outR }
func (p *stubClaudeProcess) Stderr() io.ReadCloser { return nil }
func (p *stubClaudeProcess) Interrupt() error      { return nil }
func (p *stubClaudeProcess) Wait() error           { <-p.done; return nil }
func (p *stubClaudeProcess) Kill(context.Context) error {
	p.killed.Store(true)
	p.once.Do(func() {
		_ = p.inR.Close()
		_ = p.inW.Close()
		_ = p.outW.Close()
		close(p.done)
	})
	return nil
}

type stubClaudeLauncher struct {
	mu      sync.Mutex
	started []claudecode.ProcessStartSpec
	procs   []*stubClaudeProcess
}

func (l *stubClaudeLauncher) Start(_ context.Context, spec claudecode.ProcessStartSpec) (claudecode.Process, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started = append(l.started, spec)
	sessID := spec.SessionID
	if sessID == "" {
		sessID = "claude_sess_wp104"
	}
	p := newStubClaudeProcess(60000+len(l.started), `{"type":"system","subtype":"init","session_id":"`+sessID+`"}`)
	l.procs = append(l.procs, p)
	return p, nil
}

func TestWarnGuardStopsRealClaudeCodeAdapterAndPreservesResume(t *testing.T) {
	ctx := context.Background()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC))
	caps := limits.For(limits.Lean, limits.DiskNormal)

	root := t.TempDir()
	launcher := &stubClaudeLauncher{}
	ccAdapter := claudecode.NewAdapter(claudecode.Config{
		Caps:          caps,
		ProvidersRoot: filepath.Join(root, "providers"),
		RunDir:        filepath.Join(root, "run"),
		Launcher:      launcher,
		InitWait:      500 * time.Millisecond,
		Now:           clk.Now,
	})
	t.Cleanup(func() { _ = ccAdapter.Shutdown(context.Background()) })

	workDir := filepath.Join(root, "wt")
	ref, err := ccAdapter.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_cc_real",
		OrgID:    "org_1",
		WorkDir:  workDir,
		Model:    "claude-sonnet-4-5",
	})
	if err != nil {
		t.Fatalf("EnsureSession: %v", err)
	}
	if ref.ID != "claude_sess_wp104" {
		t.Fatalf("SessionRef.ID = %q, want claude_sess_wp104", ref.ID)
	}

	// Register real *claudecode.Adapter into LifecycleManager and wire to mempressure ActionController!
	mgr, err := procwatch.NewLifecycleManager(procwatch.LifecycleOptions{
		Caps:     caps,
		Adapters: []procwatch.IdleAdapter{ccAdapter},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("NewLifecycleManager: %v", err)
	}
	g, err := mempressure.New(mempressure.Options{
		Caps: caps,
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("mempressure.New: %v", err)
	}
	_ = mempressure.NewActionController(g, mempressure.ActionOptions{
		IdleExecutors: mgr,
		Now:           clk.Now,
	})

	// Force pressure Warn -> real idle Claude Code subprocess is killed immediately!
	g.Evaluate(ctx, mempressure.Sample{At: clk.Now(), Pressure: mempressure.PressureWarn})

	if !launcher.procs[0].killed.Load() {
		t.Fatal("real idle Claude Code process was NOT stopped on memory guard Warn")
	}
	if got := ccAdapter.SessionID("thr_cc_real"); got != "claude_sess_wp104" {
		t.Fatalf("saved Claude session ID = %q, want claude_sess_wp104 preserved for --resume", got)
	}

	// Subsequent EnsureSession resumes with `--resume claude_sess_wp104`!
	ref2, err := ccAdapter.EnsureSession(ctx, adapters.SessionSpec{
		ThreadID: "thr_cc_real",
		OrgID:    "org_1",
		WorkDir:  workDir,
		Model:    "claude-sonnet-4-5",
	})
	if err != nil {
		t.Fatalf("EnsureSession resume: %v", err)
	}
	if ref2.ID != "claude_sess_wp104" || len(launcher.started) != 2 || launcher.started[1].SessionID != "claude_sess_wp104" {
		t.Fatalf("expected second launch to resume claude_sess_wp104, got ref=%+v started=%+v", ref2, launcher.started)
	}
}
