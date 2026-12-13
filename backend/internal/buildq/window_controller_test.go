package buildq_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/procwatch"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// ---------- Test Doubles & Zero-Glue Adapters ----------

type windowTestTurnAdapter struct {
	sched *turns.Scheduler
}

func (a windowTestTurnAdapter) EnterExclusiveWindow(ctx context.Context, info buildq.WindowTurnInfo) {
	a.sched.EnterExclusiveWindow(ctx, turns.WindowInfo{
		Start:         info.Start,
		End:           info.End,
		StartAt:       info.StartAt,
		EndAt:         info.EndAt,
		Manual:        info.Manual,
		StartedByName: info.StartedByName,
		StartedAt:     info.StartedAt,
	})
}

func (a windowTestTurnAdapter) LeaveExclusiveWindow(ctx context.Context) {
	a.sched.LeaveExclusiveWindow(ctx)
}

func (a windowTestTurnAdapter) RunningCodingTurns() int {
	return a.sched.RunningCodingTurns()
}

func (a windowTestTurnAdapter) WindowDrained() bool {
	return a.sched.WindowDrained()
}

type procwatchWindowAdapter struct {
	mgr *procwatch.LifecycleManager
}

func (a procwatchWindowAdapter) StopIdleExecutors(ctx context.Context) int {
	return a.mgr.StopIdleExecutors(ctx)
}

func (a procwatchWindowAdapter) LiveCodingExecutors() int {
	return a.mgr.Inventory().ExecutorsLive
}

type fakeReporterController struct {
	mu          sync.Mutex
	paused      bool
	pauseCalls  int
	resumeCalls int
	activeRuns  int
	lastReason  string
}

func (f *fakeReporterController) PauseReporters(_ context.Context, reason string) {
	f.mu.Lock()
	f.paused = true
	f.pauseCalls++
	f.lastReason = reason
	f.mu.Unlock()
}

func (f *fakeReporterController) ResumeReporters(_ context.Context) {
	f.mu.Lock()
	f.paused = false
	f.resumeCalls++
	f.mu.Unlock()
}

func (f *fakeReporterController) ActiveReporterRuns() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeRuns
}

func (f *fakeReporterController) IsPaused() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused
}

type fakeHermesCapController struct {
	mu     sync.Mutex
	active bool
	calls  []bool
}

func (f *fakeHermesCapController) SetExclusiveWindow(_ context.Context, active bool) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active = active
	f.calls = append(f.calls, active)
	if active {
		return 1
	}
	return 0
}

func (f *fakeHermesCapController) States() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.calls...)
}

type fakeMemoryGuard struct {
	mu    sync.Mutex
	level mempressure.Level
}

func (f *fakeMemoryGuard) Level() mempressure.Level {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.level
}

func (f *fakeMemoryGuard) SetLevel(lvl mempressure.Level) {
	f.mu.Lock()
	f.level = lvl
	f.mu.Unlock()
}

type fakeCapsObserver struct {
	mu      sync.Mutex
	history []buildq.WindowExecutionCaps
}

func (f *fakeCapsObserver) ApplyWindowCaps(_ context.Context, caps buildq.WindowExecutionCaps) {
	f.mu.Lock()
	f.history = append(f.history, caps)
	f.mu.Unlock()
}

func (f *fakeCapsObserver) History() []buildq.WindowExecutionCaps {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]buildq.WindowExecutionCaps(nil), f.history...)
}

type fakeCleanupHook struct {
	mu      sync.Mutex
	updates []buildq.CleanupPassSlots
	dueFn   func(now time.Time, slots buildq.CleanupPassSlots) (*buildq.SubmitSpec, bool)
}

func (f *fakeCleanupHook) OnCleanupScheduleUpdated(_ context.Context, slots buildq.CleanupPassSlots) {
	f.mu.Lock()
	f.updates = append(f.updates, slots)
	f.mu.Unlock()
}

func (f *fakeCleanupHook) DueCleanupPass(_ context.Context, now time.Time, slots buildq.CleanupPassSlots) (*buildq.SubmitSpec, bool) {
	f.mu.Lock()
	fn := f.dueFn
	f.mu.Unlock()
	if fn == nil {
		return nil, false
	}
	return fn(now, slots)
}

func (f *fakeCleanupHook) Updates() []buildq.CleanupPassSlots {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]buildq.CleanupPassSlots(nil), f.updates...)
}

type fakeRoleChecker struct {
	mu     sync.Mutex
	grants map[string][]struct {
		role  identity.Role
		scope string
	}
}

func (f *fakeRoleChecker) Grant(memberID string, role identity.Role, scope string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.grants == nil {
		f.grants = make(map[string][]struct {
			role  identity.Role
			scope string
		})
	}
	f.grants[memberID] = append(f.grants[memberID], struct {
		role  identity.Role
		scope string
	}{role: role, scope: scope})
}

func (f *fakeRoleChecker) HasRole(_ context.Context, memberID string, want identity.Role, scope string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, g := range f.grants[memberID] {
		if g.role == want && (g.scope == scope || g.scope == identity.ScopeAll) {
			return true, nil
		}
	}
	return false, nil
}

// ---------- Minimal Controlled Adapter for Real turns.Scheduler ----------

type controllableTurn struct {
	threadID string
	turnID   string
	evCh     chan adapters.AdapterEvent
	doneOnce sync.Once
	deltasMu sync.Mutex
	deltas   []string
}

func (ct *controllableTurn) EmitDelta(text string) {
	ct.deltasMu.Lock()
	ct.deltas = append(ct.deltas, text)
	ct.deltasMu.Unlock()
	ct.evCh <- adapters.AdapterEvent{
		Kind: "agent.text.delta",
		Payload: &v1.AgentText{
			TurnId: ct.turnID,
			Text:   text,
		},
	}
}

func (ct *controllableTurn) Complete(finalText string) {
	ct.doneOnce.Do(func() {
		if finalText != "" {
			ct.evCh <- adapters.AdapterEvent{
				Kind: "agent.text.delta",
				Payload: &v1.AgentText{
					TurnId: ct.turnID,
					Text:   finalText,
				},
			}
		}
		ct.evCh <- adapters.AdapterEvent{
			Kind:    "turn.ended",
			Usage:   &adapters.Usage{TokensIn: 10, TokensOut: 20},
			Outcome: &adapters.TurnOutcome{State: "completed"},
		}
		close(ct.evCh)
	})
}

func (ct *controllableTurn) Interrupt() {
	ct.doneOnce.Do(func() {
		ct.evCh <- adapters.AdapterEvent{
			Kind:    "turn.ended",
			Outcome: &adapters.TurnOutcome{State: "stopped", EndReason: "stopped_by_user"},
		}
		close(ct.evCh)
	})
}

type controllableAdapter struct {
	kind   string
	mu     sync.Mutex
	turns  map[string]*controllableTurn // threadID -> latest turn
	byTurn map[string]*controllableTurn // turnID -> turn
}

func newControllableAdapter(kind string) *controllableAdapter {
	return &controllableAdapter{
		kind:   kind,
		turns:  make(map[string]*controllableTurn),
		byTurn: make(map[string]*controllableTurn),
	}
}

func (a *controllableAdapter) Kind() string { return a.kind }

func (a *controllableAdapter) Capabilities() adapters.Caps {
	return adapters.Caps{Steer: true, Resume: true, RunsPerProcess: 6}
}

func (a *controllableAdapter) EnsureSession(_ context.Context, spec adapters.SessionSpec) (adapters.SessionRef, error) {
	return adapters.SessionRef{
		ID:       "sess_" + spec.ThreadID,
		ThreadID: spec.ThreadID,
		OrgID:    spec.OrgID,
		Profile:  spec.Profile,
	}, nil
}

func (a *controllableAdapter) StartTurn(_ context.Context, ref adapters.SessionRef, input adapters.TurnInput) (adapters.TurnHandle, error) {
	ct := &controllableTurn{
		threadID: ref.ThreadID,
		turnID:   input.TurnID,
		evCh:     make(chan adapters.AdapterEvent, 32),
	}
	a.mu.Lock()
	a.turns[ref.ThreadID] = ct
	a.byTurn[input.TurnID] = ct
	a.mu.Unlock()
	return adapters.TurnHandle{
		TurnID:  input.TurnID,
		Session: ref,
	}, nil
}

func (a *controllableAdapter) Steer(_ context.Context, _ adapters.TurnHandle, _ string) error {
	return nil
}

func (a *controllableAdapter) Interrupt(_ context.Context, h adapters.TurnHandle) error {
	a.mu.Lock()
	ct := a.byTurn[h.TurnID]
	a.mu.Unlock()
	if ct != nil {
		ct.Interrupt()
	}
	return nil
}

func (a *controllableAdapter) Events(h adapters.TurnHandle) <-chan adapters.AdapterEvent {
	a.mu.Lock()
	ct := a.byTurn[h.TurnID]
	a.mu.Unlock()
	if ct == nil {
		ch := make(chan adapters.AdapterEvent)
		close(ch)
		return ch
	}
	return ct.evCh
}

func (a *controllableAdapter) Hibernate(_ context.Context, _ adapters.SessionRef) error { return nil }
func (a *controllableAdapter) Close(_ context.Context, _ adapters.SessionRef) error     { return nil }
func (a *controllableAdapter) StopIdle(_ context.Context, _ time.Duration) int          { return 0 }

func (a *controllableAdapter) TurnForThread(threadID string) *controllableTurn {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.turns[threadID]
}

// ---------- Helpers ----------

func openWindowTestStore(t *testing.T) (*store.Store, *audit.Log) {
	t.Helper()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path: filepath.Join(t.TempDir(), "hub.db"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alog, err := audit.Open(st, audit.Options{})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })
	return st, alog
}

func reduceHubTopic(t *testing.T, st *store.Store) reducers.HubState {
	t.Helper()
	ctx := context.Background()
	var committed []store.CommittedEvent
	if err := st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT seq, type, payload, at FROM event WHERE topic = 'hub' ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			if err := rows.Scan(&ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			committed = append(committed, ce)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("query hub events: %v", err)
	}

	state := reducers.NewHubState()
	// Apply initial snapshot so ReduceHub applies events cleanly.
	state = reducers.ReduceHub(state, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: "hub",
				Seq:   0,
				State: &v1.Snapshot_Hub{
					Hub: &v1.HubSnapshot{
						Status: &v1.HubStatus{},
					},
				},
			},
		},
	})
	for _, ce := range committed {
		ev := stream.DecodeCommittedEvent("hub", ce)
		state = reducers.ReduceHub(state, &v1.ServerFrame{
			Frame: &v1.ServerFrame_Event{Event: ev},
		})
		if state.NeedsResync {
			t.Fatalf("ReduceHub requested resync on seq=%d type=%s: %s", ce.Seq, ce.Type, state.ResyncReason)
		}
	}
	return state
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s after %v", desc, timeout)
}

func assertNoDefaultClocks(t *testing.T, label, s string) {
	t.Helper()
	if strings.Contains(s, "01:00") || strings.Contains(s, "05:00") {
		t.Fatalf("%s unexpectedly contained hardcoded default clock time: %q", label, s)
	}
}

func seedTurnsWorkspace(t *testing.T, st *store.Store, nowMs int64) (orgID, prjID string, members []string) {
	t.Helper()
	ctx := context.Background()
	orgID = "org_win"
	prjID = "prj_win"
	members = []string{"mem_lead", "mem_dev1", "mem_dev2", "mem_chat"}
	err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'Guild', 'company', ?)`, orgID, nowMs); err != nil {
			return err
		}
		names := []string{"Lin", "Dev One", "Dev Two", "Chat User"}
		for i, id := range members {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				id, "ou_"+id, names[i],
			); err != nil {
				return err
			}
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'App', 'active', ?, ?)`,
			prjID, orgID, adapters.KindHermes, nowMs,
		); err != nil {
			return err
		}
		for _, id := range members {
			if _, err := w.ExecContext(ctx, `INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`, prjID, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedTurnsWorkspace: %v", err)
	}
	return orgID, prjID, members
}

func seedTurnThread(t *testing.T, st *store.Store, threadID, prjID, creatorID, backend string, nowMs int64) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				backend_override, last_seq, created_at, updated_at
			) VALUES (?, ?, 'shared', ?, 'Thread', 'idle', ?, 0, ?, ?)`,
			threadID, prjID, creatorID, backend, nowMs, nowMs)
		return err
	})
	if err != nil {
		t.Fatalf("seedTurnThread %s: %v", threadID, err)
	}
}

func seedTurnMessage(t *testing.T, st *store.Store, msgID, threadID, senderID, text string, nowMs int64) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		var seq int64
		_ = w.QueryRowContext(context.Background(), `SELECT COALESCE(MAX(seq), 0) FROM message WHERE thread_id = ?`, threadID).Scan(&seq)
		nextSeq := seq + 1
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, turn_id, created_at)
			VALUES (?, ?, ?, ?, ?, 'prompt', 'queue', 'queued', ?, '[]', NULL, ?)`,
			msgID, threadID, nextSeq, senderID, "c"+msgID, text, nowMs)
		return err
	})
	if err != nil {
		t.Fatalf("seedTurnMessage %s: %v", msgID, err)
	}
}

func readThreadTurnEvents(t *testing.T, st *store.Store, threadID string) []*v1.Event {
	t.Helper()
	var out []*v1.Event
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(),
			`SELECT seq, type, payload, at FROM event WHERE topic = ? ORDER BY seq ASC`, "thread:"+threadID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			if err := rows.Scan(&ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			out = append(out, stream.DecodeCommittedEvent("thread:"+threadID, ce))
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("readThreadTurnEvents: %v", err)
	}
	return out
}

// ---------- Acceptance Test 1 & 2: Default Window & Live Reload (< 2 s, Zero Hardcoded Clocks) ----------

func TestWP114DefaultWindowAndLiveReloadWithoutRestart(t *testing.T) {
	ctx := context.Background()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	st, alog := openWindowTestStore(t)
	clk := testkit.NewClock(time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC)) // Wed 14:00 UTC

	hub := stream.New(stream.Config{Caps: caps, Store: st})
	defer func() { _ = hub.Close() }()

	var ctrl *buildq.ExclusiveWindowController
	reg, err := settings.New(st, settings.Options{
		AuditLog:  alog,
		Publisher: hub,
		Now:       clk.Now,
		OnWindowChanged: func(cbCtx context.Context, win settings.ExclusiveWindow, derived map[string]string) {
			if ctrl != nil {
				ctrl.OnWindowChanged(cbCtx, win, derived)
			}
		},
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	q, err := buildq.New(ctx, buildq.Config{Caps: caps, BootID: "boot_wp114"}, buildq.Deps{
		Store: st,
		Audit: buildq.AuditLogAdapter{Log: alog},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	defer func() { _ = q.Close() }()

	// Seed 3 completed heavy samples for prj_app so ETA is computed & clamped to NextStartAt.
	_ = q.SetWindowState(ctx, buildq.WindowState{Enabled: true, Active: true, Start: "01:00", End: "05:00"})
	for i := 0; i < 3; i++ {
		j, err := q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_app",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme AppUITests",
		})
		if err != nil {
			t.Fatalf("seed heavy %d: %v", i, err)
		}
		if _, err := q.TryClaimHub(ctx, "hub"); err != nil {
			t.Fatalf("claim seed %d: %v", i, err)
		}
		clk.Advance(2 * time.Minute)
		if _, err := q.Finish(ctx, j.ID, buildq.FinishReport{State: buildq.StateSucceeded, DurationMs: 120_000}); err != nil {
			t.Fatalf("finish seed %d: %v", i, err)
		}
	}

	var eventsMu sync.Mutex
	var events []buildq.WindowEvent
	ctrl, err = buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
		Caps:         caps,
		Location:     time.UTC,
		PollInterval: 50 * time.Millisecond,
	}, buildq.WindowControllerDeps{
		Queue:     q,
		Registry:  reg,
		Publisher: hub,
		AuditLog:  alog,
		Now:       clk.Now,
		OnWindowEvent: func(ev buildq.WindowEvent) {
			eventsMu.Lock()
			events = append(events, ev)
			eventsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewExclusiveWindowController: %v", err)
	}

	// Queue a ui-test heavy job with default window (01:00–05:00).
	jUI, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_app",
		ThreadID:  "thr_ui_1",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme AppUITests",
	})
	if err != nil {
		t.Fatalf("submit ui-test: %v", err)
	}
	if jUI.Route != buildq.RouteWindow || jUI.WaitReason != buildq.WaitReasonHeavyWindow {
		t.Fatalf("jUI route/wait = (%q, %q), want (window, heavy_window)", jUI.Route, jUI.WaitReason)
	}

	// Acceptance: default window shows "Waiting for the heavy-job window (01:00) or a build node".
	gotEN := ctrl.JobWaitText(jUI, buildq.LocaleEN)
	wantDefaultEN := "Waiting for the heavy-job window (01:00) or a build node"
	if gotEN != wantDefaultEN {
		t.Fatalf("default job wait text EN = %q, want %q", gotEN, wantDefaultEN)
	}
	gotZH := ctrl.JobWaitText(jUI, buildq.LocaleZhHans)
	wantDefaultZH := "等待重型任务窗口（01:00）或构建节点"
	if gotZH != wantDefaultZH {
		t.Fatalf("default job wait text ZH = %q, want %q", gotZH, wantDefaultZH)
	}

	wantDefaultStart := time.Date(2026, 6, 11, 1, 0, 0, 0, time.UTC).UnixMilli()
	if jUI.EtaAt == nil || *jUI.EtaAt != wantDefaultStart {
		t.Fatalf("default jUI.EtaAt = %v, want %d (01:00 UTC)", jUI.EtaAt, wantDefaultStart)
	}

	// Subscribe to live job updates to verify reload notifies the queued job within < 2 s.
	subCh, unsub, err := q.SubscribeJob(ctx, jUI.ID, 0)
	if err != nil {
		t.Fatalf("SubscribeJob: %v", err)
	}
	defer unsub()

	// Update `buildq.exclusive_window` via internal/settings to 22:00–02:00 WITHOUT restarting guildd.
	updateStart := time.Now()
	newWinJSON, _ := json.Marshal(settings.ExclusiveWindow{
		Enabled: true,
		Start:   "22:00",
		End:     "02:00",
		Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
		TZ:      "hub_local",
	})
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyExclusiveWindow,
		ValueJSON: string(newWinJSON),
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("reg.Set buildq.exclusive_window: %v", err)
	}

	// Verify live job subscriber receives updated ETA (< 2 s).
	wantNewStart := time.Date(2026, 6, 10, 22, 0, 0, 0, time.UTC).UnixMilli()
	select {
	case upd := <-subCh:
		if upd.EtaAt == nil || *upd.EtaAt != wantNewStart {
			t.Fatalf("live JobUpdate EtaAt = %v, want %d (22:00 UTC)", upd.EtaAt, wantNewStart)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting >2s for live JobUpdate on window.changed")
	}
	if elapsed := time.Since(updateStart); elapsed >= 2*time.Second {
		t.Fatalf("live reload took %v, want < 2 s", elapsed)
	}

	// Re-read the same queued job from Queue and check dynamic rendered strings.
	jReloaded, err := q.GetJob(ctx, jUI.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if jReloaded.EtaAt == nil || *jReloaded.EtaAt != wantNewStart {
		t.Fatalf("reloaded jUI.EtaAt = %v, want %d (22:00 UTC)", jReloaded.EtaAt, wantNewStart)
	}

	ws := ctrl.WindowState()
	now := clk.Now()
	renderedEN := []struct {
		name string
		text string
	}{
		{"job.wait.heavyWindow(en)", ctrl.JobWaitText(jReloaded, buildq.LocaleEN)},
		{"job.wait.heavyWindow(zh)", ctrl.JobWaitText(jReloaded, buildq.LocaleZhHans)},
		{"turn.wait.heavyWindow(en)", ctrl.TurnWaitText(buildq.LocaleEN)},
		{"turn.wait.heavyWindow(zh)", ctrl.TurnWaitText(buildq.LocaleZhHans)},
		{"window.banner.before(en)", buildq.RenderWindowBannerBefore(ws, now, buildq.LocaleEN)},
		{"window.banner.before(zh)", buildq.RenderWindowBannerBefore(ws, now, buildq.LocaleZhHans)},
		{"window.banner.during(en)", buildq.RenderWindowBannerDuring(ws, time.UTC, buildq.LocaleEN)},
		{"window.banner.during(zh)", buildq.RenderWindowBannerDuring(ws, time.UTC, buildq.LocaleZhHans)},
		{"hub.status.windowActive(en)", buildq.RenderHubStatusWindowActive(ws, buildq.LocaleEN)},
		{"hub.status.windowActive(zh)", buildq.RenderHubStatusWindowActive(ws, buildq.LocaleZhHans)},
	}
	wantUpdatedEN := "Waiting for the heavy-job window (22:00) or a build node"
	if renderedEN[0].text != wantUpdatedEN {
		t.Fatalf("updated job wait text EN = %q, want %q", renderedEN[0].text, wantUpdatedEN)
	}
	if !strings.Contains(renderedEN[1].text, "（22:00）") {
		t.Fatalf("updated job wait text ZH = %q, want (22:00)", renderedEN[1].text)
	}
	if !strings.Contains(renderedEN[2].text, "02:00") {
		t.Fatalf("updated turn wait text EN = %q, want dynamic end 02:00", renderedEN[2].text)
	}
	for _, r := range renderedEN {
		assertNoDefaultClocks(t, r.name, r.text)
	}

	// Verify hub stream reduces cleanly with new window settings (start=22:00, end=02:00).
	hubState := reduceHubTopic(t, st)
	if hubState.Status == nil || hubState.Status.Window == nil {
		t.Fatalf("expected hub reducer Window state, got %+v", hubState.Status)
	}
	if hubState.Status.Window.Start != "22:00" || hubState.Status.Window.End != "02:00" {
		t.Fatalf("hub reducer window = %s-%s, want 22:00-02:00", hubState.Status.Window.Start, hubState.Status.Window.End)
	}

	// Subtest: live reload via background Run() polling even WITHOUT OnWindowChanged callback!
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	regNoCB, err := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
	if err != nil {
		t.Fatalf("settings.New noCB: %v", err)
	}
	ctrlPoll, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
		Caps:         caps,
		Location:     time.UTC,
		PollInterval: 40 * time.Millisecond,
	}, buildq.WindowControllerDeps{
		Registry: regNoCB,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("NewExclusiveWindowController poll: %v", err)
	}
	go ctrlPoll.Run(runCtx)

	thirdWinJSON, _ := json.Marshal(settings.ExclusiveWindow{
		Enabled: true,
		Start:   "23:15",
		End:     "03:15",
		Days:    []string{"mon", "tue", "wed", "thu", "fri"},
		TZ:      "hub_local",
	})
	if _, err := regNoCB.Set(ctx, settings.SetInput{
		Key:       settings.KeyExclusiveWindow,
		ValueJSON: string(thirdWinJSON),
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("regNoCB.Set: %v", err)
	}
	waitUntil(t, 2*time.Second, "poll-driven live reload to 23:15-03:15", func() bool {
		w := ctrlPoll.WindowState()
		return w.Start == "23:15" && w.End == "03:15"
	})
}

// ---------- Acceptance Test 3: RunHeavyJobsNow, 4.5 GB + 1 Sim Caps, Hermes Chat Streams, Coding Turns Pause ----------

func TestWP114RunHeavyJobsNowWithRealTurnsStreamingAndCaps(t *testing.T) {
	ctx := context.Background()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	st, alog := openWindowTestStore(t)
	clk := testkit.NewClock(time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC))

	orgID, prjID, members := seedTurnsWorkspace(t, st, clk.UnixMilli())
	hub := stream.New(stream.Config{Caps: caps, Store: st})
	defer func() { _ = hub.Close() }()

	reg, err := settings.New(st, settings.Options{AuditLog: alog, Publisher: hub, Now: clk.Now})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	// Configure custom window 22:00-02:00 so zero strings ever show 01:00/05:00.
	winJSON, _ := json.Marshal(settings.ExclusiveWindow{
		Enabled: true,
		Start:   "22:00",
		End:     "02:00",
		Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
		TZ:      "hub_local",
	})
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyExclusiveWindow,
		ValueJSON: string(winJSON),
		ActorID:   "mem_lead",
		Roles:     []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("set window: %v", err)
	}

	// Real turns.Scheduler with controllable Hermes (chat) and Claude Code (coding) adapters.
	hermesAdap := newControllableAdapter(adapters.KindHermes)
	claudeAdap := newControllableAdapter(adapters.KindClaudeCode)
	hermesCapCtrl := &fakeHermesCapController{}

	turnSched, err := turns.New(turns.Config{
		Caps:         caps,
		BootID:       "boot_wp114_manual",
		DefaultOrgID: orgID,
		Location:     time.UTC,
	}, turns.Deps{
		Store:        st,
		Adapters:     turns.AdapterMap{adapters.KindHermes: hermesAdap, adapters.KindClaudeCode: claudeAdap},
		HermesWindow: hermesCapCtrl,
		Clock:        clk,
	})
	if err != nil {
		t.Fatalf("turns.New: %v", err)
	}
	defer func() { _ = turnSched.Close(ctx) }()

	// Real procwatch.LifecycleManager with 1 busy coding executor + 1 idle coding executor.
	pwMgr, err := procwatch.NewLifecycleManager(procwatch.LifecycleOptions{
		Caps: caps,
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("procwatch.NewLifecycleManager: %v", err)
	}
	var idleHibernated bool
	if _, err := pwMgr.Register(procwatch.ExecutorSpec{
		ID:       "exec_idle_codex",
		Kind:     adapters.KindCodex,
		ThreadID: "thr_old",
		PID:      1001,
		Hibernate: func(context.Context) error {
			idleHibernated = true
			return nil
		},
	}); err != nil {
		t.Fatalf("register idle codex: %v", err)
	}
	if _, err := pwMgr.Register(procwatch.ExecutorSpec{
		ID:       "exec_busy_claude",
		Kind:     adapters.KindClaudeCode,
		ThreadID: "thr_code_running",
		TurnID:   "trn_running",
		PID:      1002,
	}); err != nil {
		t.Fatalf("register busy claude: %v", err)
	}

	// Start a running Claude Code turn and a running Hermes coordinator chat turn BEFORE RunHeavyJobsNow.
	seedTurnThread(t, st, "thr_code_running", prjID, members[1], adapters.KindClaudeCode, clk.UnixMilli())
	seedTurnThread(t, st, "thr_code_queued", prjID, members[2], adapters.KindClaudeCode, clk.UnixMilli())
	seedTurnThread(t, st, "thr_chat_stream", prjID, members[3], adapters.KindHermes, clk.UnixMilli())

	seedTurnMessage(t, st, "msg_1", "thr_code_running", members[1], "fix build error", clk.UnixMilli())
	seedTurnMessage(t, st, "msg_2", "thr_chat_stream", members[3], "what is the roadmap?", clk.UnixMilli())

	if _, err := turnSched.Offer(ctx, relay.OfferRequest{ThreadID: "thr_code_running"}); err != nil {
		t.Fatalf("offer thr_code_running: %v", err)
	}
	if _, err := turnSched.Offer(ctx, relay.OfferRequest{ThreadID: "thr_chat_stream"}); err != nil {
		t.Fatalf("offer thr_chat_stream: %v", err)
	}
	waitUntil(t, 2*time.Second, "running coding and chat turns active", func() bool {
		return claudeAdap.TurnForThread("thr_code_running") != nil && hermesAdap.TurnForThread("thr_chat_stream") != nil
	})

	roles := &fakeRoleChecker{}
	roles.Grant("mem_lead", identity.RoleLead, "project:"+prjID)

	q, err := buildq.New(ctx, buildq.Config{Caps: caps, BootID: "boot_wp114_manual"}, buildq.Deps{
		Store: st,
		Audit: buildq.AuditLogAdapter{Log: alog},
		Roles: roles,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	defer func() { _ = q.Close() }()

	reporters := &fakeReporterController{}
	capsObs := &fakeCapsObserver{}
	var winEventsMu sync.Mutex
	var winEvents []buildq.WindowEvent

	ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
		Caps:         caps,
		Location:     time.UTC,
		PollInterval: 50 * time.Millisecond,
	}, buildq.WindowControllerDeps{
		Queue:        q,
		Registry:     reg,
		Turns:        windowTestTurnAdapter{sched: turnSched},
		Executors:    procwatchWindowAdapter{mgr: pwMgr},
		Reporters:    reporters,
		CapsObserver: capsObs,
		Publisher:    hub,
		AuditLog:     alog,
		Roles:        roles,
		Now:          clk.Now,
		OnWindowEvent: func(ev buildq.WindowEvent) {
			winEventsMu.Lock()
			winEvents = append(winEvents, ev)
			winEventsMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewExclusiveWindowController: %v", err)
	}

	// Queue heavy ui-test job on lean hub.
	jHeavy, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindUITest,
		ProjectID:   prjID,
		ThreadID:    "thr_heavy_job",
		InitiatorID: members[1],
		Cmd:         "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme AppUITests",
	})
	if err != nil {
		t.Fatalf("submit heavy ui-test: %v", err)
	}

	// Regular member without lead/admin role is refused with permission_denied/role.
	if _, err := ctrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{
		ActorID:   "mem_dev1",
		ActorName: "Dev One",
	}); err == nil {
		t.Fatalf("expected permission error for non-lead member")
	} else {
		var we *buildq.WireError
		if !errors.As(err, &we) || we.Code != connect.CodePermissionDenied {
			t.Fatalf("expected CodePermissionDenied, got %v", err)
		}
	}

	// Project lead presses "Run heavy jobs now" at 14:00 UTC -> ends_by = 15:00 UTC.
	startedAtMs := clk.UnixMilli()
	res, err := ctrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{
		ActorID:        "mem_lead",
		ActorName:      "Lin",
		Reason:         "Need iOS UI test before beta cut",
		IdempotencyKey: "idemp_run_now_1",
		Client:         "macos",
	})
	if err != nil {
		t.Fatalf("RunHeavyJobsNow: %v", err)
	}
	wantEndsBy := clk.Now().Add(60 * time.Minute).UnixMilli()
	if res.EndsBy != wantEndsBy {
		t.Fatalf("EndsBy = %d, want %d (+60m)", res.EndsBy, wantEndsBy)
	}

	// While coding turn is STILL running: phase MUST be draining (never kills running coding turn!).
	snap := ctrl.Snapshot()
	if snap.Phase != buildq.WindowPhaseDraining || !snap.Draining || snap.AcceptingNewHeavyJobs {
		t.Fatalf("expected draining while coding turn runs, got phase=%s draining=%v accepting=%v",
			snap.Phase, snap.Draining, snap.AcceptingNewHeavyJobs)
	}
	if !idleHibernated {
		t.Fatalf("expected idle Codex executor to be stopped immediately on window entry")
	}
	if !reporters.IsPaused() {
		t.Fatalf("expected reporters to be paused on window entry")
	}
	if states := hermesCapCtrl.States(); len(states) == 0 || !states[len(states)-1] {
		t.Fatalf("expected HermesWindowController.SetExclusiveWindow(true), got %v", states)
	}

	// Hub CANNOT claim the heavy job yet while draining!
	if claimed, err := q.TryClaimHub(ctx, "hub"); err != nil || claimed != nil {
		t.Fatalf("expected nil claim while draining, got claimed=%+v err=%v", claimed, err)
	}

	// Offer a NEW coding turn -> MUST wait with reason `exclusive_window` and dynamic {end} ("15:00")!
	seedTurnMessage(t, st, "msg_3", "thr_code_queued", members[2], "refactor parser", clk.UnixMilli())
	offerRes, err := turnSched.Offer(ctx, relay.OfferRequest{ThreadID: "thr_code_queued"})
	if err != nil || offerRes.Started || offerRes.WaitingReason != turns.WaitReasonExclusiveWindow {
		t.Fatalf("expected new coding turn waiting exclusive_window, got res=%+v err=%v", offerRes, err)
	}
	turnWaitEN := ctrl.TurnWaitText(buildq.LocaleEN)
	if !strings.Contains(turnWaitEN, "15:00") {
		t.Fatalf("turn.wait.heavyWindow = %q, want dynamic end 15:00", turnWaitEN)
	}
	assertNoDefaultClocks(t, "manual turn.wait.heavyWindow", turnWaitEN)

	// Verify emitted turn.waiting detail on thr_code_queued has started_by_name="Lin" and window_end_at=15:00.
	var waitDetail *v1.TurnWaitingDetail
	for _, ev := range readThreadTurnEvents(t, st, "thr_code_queued") {
		if tw := ev.GetTurnWaiting(); tw != nil {
			waitDetail = tw.GetDetail()
		}
	}
	if waitDetail == nil || waitDetail.GetStartedByName() != "Lin" || waitDetail.GetWindowEndAt() != wantEndsBy {
		t.Fatalf("unexpected TurnWaitingDetail: %+v", waitDetail)
	}

	// Hermes coordinator chat turn STILL streams during draining and open!
	hermesAdap.TurnForThread("thr_chat_stream").EmitDelta("Streaming chunk 1 while draining. ")

	// Complete the running coding turn and hibernate its executor -> window transitions draining -> open!
	claudeAdap.TurnForThread("thr_code_running").Complete("Finished cleanly.")
	waitUntil(t, 2*time.Second, "running coding turn finishes", func() bool {
		return turnSched.WindowDrained()
	})
	if err := pwMgr.MarkIdle("exec_busy_claude"); err != nil {
		t.Fatalf("MarkIdle exec_busy_claude: %v", err)
	}
	if err := ctrl.NotifyStateChanged(ctx); err != nil {
		t.Fatalf("NotifyStateChanged: %v", err)
	}

	// Verify window is now OPEN with strict limits.Caps (4.5 GiB + 1 simulator + 1 Hermes live process)!
	openSnap := ctrl.Snapshot()
	if openSnap.Phase != buildq.WindowPhaseOpen || !openSnap.Active || !openSnap.AcceptingNewHeavyJobs {
		t.Fatalf("expected window open, got %+v", openSnap)
	}
	if openSnap.ActiveReason != buildq.WindowReasonManual || !openSnap.Manual {
		t.Fatalf("expected manual active_reason, got reason=%s manual=%v", openSnap.ActiveReason, openSnap.Manual)
	}
	if openSnap.StartedBy != "mem_lead" || openSnap.StartedByName != "Lin" || openSnap.StartedAt == nil || *openSnap.StartedAt != startedAtMs {
		t.Fatalf("manual attribution mismatch: by=%q name=%q at=%v", openSnap.StartedBy, openSnap.StartedByName, openSnap.StartedAt)
	}
	const want45GiB uint64 = 4608 * 1024 * 1024
	if openSnap.ExecutionCaps.HeavyBudgetBytes != want45GiB {
		t.Fatalf("HeavyBudgetBytes = %d, want %d (4.5 GiB)", openSnap.ExecutionCaps.HeavyBudgetBytes, want45GiB)
	}
	if openSnap.ExecutionCaps.MaxSimulators != 1 {
		t.Fatalf("MaxSimulators = %d, want 1", openSnap.ExecutionCaps.MaxSimulators)
	}
	if openSnap.ExecutionCaps.EmulatorAllowed {
		t.Fatalf("EmulatorAllowed must be false on lean (R56)")
	}
	if openSnap.ExecutionCaps.HermesProcessesCap != 1 {
		t.Fatalf("HermesProcessesCap = %d, want 1", openSnap.ExecutionCaps.HermesProcessesCap)
	}
	if openSnap.ExecutionCaps.MaxConcurrentJobs != 1 {
		t.Fatalf("MaxConcurrentJobs = %d, want 1 (R27)", openSnap.ExecutionCaps.MaxConcurrentJobs)
	}

	// Verify WindowState exposes Manual info for P18 / Queue.
	ws := ctrl.WindowState()
	if !ws.Active || ws.Manual == nil || ws.Manual.By != "mem_lead" || ws.Manual.ByName != "Lin" || ws.Manual.At != startedAtMs {
		t.Fatalf("WindowState.Manual mismatch: %+v", ws)
	}
	startedLine := ctrl.ManualStartedByText(buildq.LocaleEN)
	if !strings.Contains(startedLine, "Lin") || !strings.Contains(startedLine, "14:00") || !strings.Contains(startedLine, "15:00") {
		t.Fatalf("ManualStartedByText = %q, want Lin, 14:00, 15:00", startedLine)
	}

	// Verify hub.window stream event carries manual attribution and reduces cleanly for P18.
	hubState := reduceHubTopic(t, st)
	if hubState.Status == nil || hubState.Status.Window == nil {
		t.Fatalf("missing hub reducer Window state")
	}
	if !hubState.Status.Window.Active || !hubState.Status.Window.Manual || hubState.Status.Window.ManualBy != "Lin" ||
		hubState.Status.Window.ManualAt == nil || *hubState.Status.Window.ManualAt != startedAtMs {
		t.Fatalf("hub reducer manual window mismatch: %+v", hubState.Status.Window)
	}

	// Verify audit log recorded `window.manual_started` and `hub.window_entered`.
	seenActions := make(map[string]bool)
	if err := st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT action FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var act string
			if err := rows.Scan(&act); err != nil {
				return err
			}
			seenActions[act] = true
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if !seenActions[buildq.AuditActionWindowManualStarted] || !seenActions[buildq.AuditActionWindowEntered] {
		t.Fatalf("expected audit actions %s and %s, saw %+v",
			buildq.AuditActionWindowManualStarted, buildq.AuditActionWindowEntered, seenActions)
	}

	// Claim and run the queued heavy job immediately while Hermes coordinator chat keeps streaming!
	claimed, err := q.TryClaimHub(ctx, "hub")
	if err != nil || claimed == nil || claimed.JobID != jHeavy.ID {
		t.Fatalf("expected hub to claim heavy job %s, got claimed=%+v err=%v", jHeavy.ID, claimed, err)
	}
	hermesAdap.TurnForThread("thr_chat_stream").EmitDelta("Streaming chunk 2 while heavy job runs!")

	// Confirm claimed job carries ManualWindow attribution in SQLite/GetJob for P18 & thread card.
	runningJob, err := q.GetJob(ctx, jHeavy.ID)
	if err != nil {
		t.Fatalf("GetJob running: %v", err)
	}
	if runningJob.ManualWindow == nil || runningJob.ManualWindow.By != "mem_lead" || runningJob.ManualWindow.At != startedAtMs {
		t.Fatalf("running job ManualWindow mismatch: %+v", runningJob.ManualWindow)
	}

	// Finish the heavy job -> window MUST close immediately, restoring normal caps & resuming coding turns!
	if _, err := q.Finish(ctx, jHeavy.ID, buildq.FinishReport{State: buildq.StateSucceeded, DurationMs: 60_000}); err != nil {
		t.Fatalf("Finish heavy job: %v", err)
	}

	closedSnap := ctrl.Snapshot()
	if closedSnap.Phase != buildq.WindowPhaseClosed || closedSnap.Active || closedSnap.Manual {
		t.Fatalf("expected window closed after queue emptied, got %+v", closedSnap)
	}
	if closedSnap.ExecutionCaps.WindowOpen || closedSnap.ExecutionCaps.MaxSimulators != 0 ||
		closedSnap.ExecutionCaps.HeavyBudgetBytes != caps.BuildSlotBytes() ||
		closedSnap.ExecutionCaps.HermesProcessesCap != caps.HermesProcesses() {
		t.Fatalf("normal caps not restored on close: %+v", closedSnap.ExecutionCaps)
	}
	if reporters.IsPaused() {
		t.Fatalf("expected reporters resumed on window close")
	}
	capsHist := capsObs.History()
	if len(capsHist) < 2 || !capsHist[0].WindowOpen || capsHist[len(capsHist)-1].WindowOpen {
		t.Fatalf("expected caps observer open -> closed transitions, got %+v", capsHist)
	}

	// Queued coding turn MUST start automatically now that the window closed!
	waitUntil(t, 2*time.Second, "waiting coding turn resumes after window closes", func() bool {
		return claudeAdap.TurnForThread("thr_code_queued") != nil
	})
	claudeAdap.TurnForThread("thr_code_queued").Complete("Coding resumed and done.")
	hermesAdap.TurnForThread("thr_chat_stream").Complete("Chat done.")
	waitUntil(t, 2*time.Second, "all turns complete", func() bool {
		return turnSched.Stats().Pools.AgentTurnsUsed == 0
	})

	// Pressing RunHeavyJobsNow with empty queue fails with failed_precondition/no_heavy_jobs.
	_, err = ctrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{
		ActorID:   "mem_lead",
		ActorName: "Lin",
		Scope:     "project:" + prjID,
	})
	var we *buildq.WireError
	if !errors.As(err, &we) || we.Code != connect.CodeFailedPrecondition || we.Reason != "no_heavy_jobs" {
		t.Fatalf("expected failed_precondition/no_heavy_jobs, got %v", err)
	}

	// Verify WindowEvents recorded both active manual run and closed event.
	winEventsMu.Lock()
	var sawManualActive, sawClosedAfter bool
	for _, ev := range winEvents {
		if ev.Active && ev.ActiveReason == buildq.WindowReasonManual && ev.StartedBy == "mem_lead" && ev.StartedAt != nil {
			sawManualActive = true
		}
		if sawManualActive && !ev.Active && ev.Phase == buildq.WindowPhaseClosed {
			sawClosedAfter = true
		}
	}
	winEventsMu.Unlock()
	if !sawManualActive || !sawClosedAfter {
		t.Fatalf("expected hub.window manual active followed by closed event, got sawManualActive=%v sawClosedAfter=%v",
			sawManualActive, sawClosedAfter)
	}
}

// ---------- Acceptance Test 4: Active-Eligibility Rule (R37: Not Needed Now) ----------

func TestWP114ActiveEligibilityNotNeededNow(t *testing.T) {
	ctx := context.Background()
	leanCaps := limits.For(limits.Lean, limits.DiskNormal)

	t.Run("heavy_capable_node_online_preserves_db_setting_and_reports_not_needed", func(t *testing.T) {
		st, alog := openWindowTestStore(t)
		clk := testkit.NewClock(time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC))
		reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})

		var nodesMu sync.Mutex
		nodes := []buildq.NodeInfo{
			{
				ID:           "node_mac_1",
				Name:         "Lin's Mac",
				OS:           "macos",
				State:        buildq.NodeStateOnline,
				Enabled:      true,
				Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
			},
		}
		nodeDir := buildq.NodeDirectoryFunc(func(context.Context) ([]buildq.NodeInfo, error) {
			nodesMu.Lock()
			defer nodesMu.Unlock()
			return append([]buildq.NodeInfo(nil), nodes...), nil
		})

		q, _ := buildq.New(ctx, buildq.Config{Caps: leanCaps}, buildq.Deps{Store: st, Nodes: nodeDir, Now: clk.Now})
		defer func() { _ = q.Close() }()

		ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
			Caps:     leanCaps,
			Location: time.UTC,
		}, buildq.WindowControllerDeps{
			Queue:    q,
			Registry: reg,
			Nodes:    nodeDir,
			Now:      clk.Now,
		})
		if err != nil {
			t.Fatalf("NewExclusiveWindowController: %v", err)
		}

		snap := ctrl.Snapshot()
		if snap.Effective || snap.ActiveReason != buildq.WindowReasonNotNeededNow || snap.DisplayStatus != "Not needed now" ||
			snap.ProtoState != v1.WindowState_WINDOW_STATE_NOT_NEEDED {
			t.Fatalf("expected not_needed_now with heavy node online, got %+v", snap)
		}
		// Setting MUST be preserved in DB with enabled: true.
		dbCfg, err := settings.Get[settings.ExclusiveWindow](ctx, reg, settings.KeyExclusiveWindow)
		if err != nil || !dbCfg.Enabled {
			t.Fatalf("expected DB setting preserved as enabled=true, got %+v err=%v", dbCfg, err)
		}
		// RunHeavyJobsNow refused with window_not_needed.
		_, err = ctrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{ActorID: "mem_admin", ActorName: "Admin"})
		var we *buildq.WireError
		if !errors.As(err, &we) || we.Reason != "window_not_needed" {
			t.Fatalf("expected failed_precondition/window_not_needed, got %v", err)
		}

		// Take heavy node offline -> window automatically re-activates to scheduled!
		nodesMu.Lock()
		nodes[0].State = buildq.NodeStateOffline
		nodesMu.Unlock()
		if err := ctrl.OnClusterChanged(ctx); err != nil {
			t.Fatalf("OnClusterChanged: %v", err)
		}
		snap2 := ctrl.Snapshot()
		if !snap2.Effective || snap2.ActiveReason != buildq.WindowReasonScheduled || snap2.ProtoState != v1.WindowState_WINDOW_STATE_SCHEDULED {
			t.Fatalf("expected scheduled after node goes offline, got %+v", snap2)
		}
	})

	t.Run("enabled_cloud_runner_reports_not_needed_now", func(t *testing.T) {
		st, alog := openWindowTestStore(t)
		clk := testkit.NewClock(time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC))
		reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})

		var cloudMu sync.Mutex
		runners := []buildq.CloudRunnerInfo{
			{
				ID:       "cr_mac",
				Name:     "gha-macos",
				Provider: "github_actions",
				Labels:   []string{"macos-15"},
				Enabled:  true,
			},
		}
		cloudDir := buildq.CloudRunnerDirectoryFunc(func(context.Context) ([]buildq.CloudRunnerInfo, error) {
			cloudMu.Lock()
			defer cloudMu.Unlock()
			return append([]buildq.CloudRunnerInfo(nil), runners...), nil
		})

		ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
			Caps:     leanCaps,
			Location: time.UTC,
		}, buildq.WindowControllerDeps{
			Registry: reg,
			Cloud:    cloudDir,
			Now:      clk.Now,
		})
		if err != nil {
			t.Fatalf("NewExclusiveWindowController: %v", err)
		}
		snap := ctrl.Snapshot()
		if snap.Effective || snap.ActiveReason != buildq.WindowReasonNotNeededNow || snap.DisplayStatus != "Not needed now" ||
			snap.ProtoState != v1.WindowState_WINDOW_STATE_NOT_NEEDED {
			t.Fatalf("expected not_needed_now with enabled cloud runner, got %+v", snap)
		}

		// Disable cloud runner -> window returns to effective scheduled state.
		cloudMu.Lock()
		runners[0].Enabled = false
		cloudMu.Unlock()
		if err := ctrl.OnClusterChanged(ctx); err != nil {
			t.Fatalf("OnClusterChanged: %v", err)
		}
		if snap2 := ctrl.Snapshot(); !snap2.Effective || snap2.ActiveReason != buildq.WindowReasonScheduled {
			t.Fatalf("expected scheduled after cloud runner disabled, got %+v", snap2)
		}
	})

	t.Run("standard_and_plus_profiles_report_not_needed_now", func(t *testing.T) {
		for _, prof := range []limits.Name{limits.Standard, limits.Plus} {
			st, alog := openWindowTestStore(t)
			clk := testkit.NewClock(time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC))
			reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
			ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
				Caps:     limits.For(prof, limits.DiskNormal),
				Location: time.UTC,
			}, buildq.WindowControllerDeps{
				Registry: reg,
				Now:      clk.Now,
			})
			if err != nil {
				t.Fatalf("profile %s: %v", prof, err)
			}
			snap := ctrl.Snapshot()
			if snap.Effective || snap.ActiveReason != buildq.WindowReasonNotNeededNow || snap.DisplayStatus != "Not needed now" {
				t.Fatalf("profile %s expected not_needed_now, got %+v", prof, snap)
			}
			dbCfg, _ := settings.Get[settings.ExclusiveWindow](ctx, reg, settings.KeyExclusiveWindow)
			if !dbCfg.Enabled {
				t.Fatalf("profile %s mutated DB setting", prof)
			}
		}
	})

	t.Run("non_heavy_windows_only_node_does_not_disable_window", func(t *testing.T) {
		st, alog := openWindowTestStore(t)
		clk := testkit.NewClock(time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC))
		reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
		nodeDir := buildq.NodeDirectoryFunc(func(context.Context) ([]buildq.NodeInfo, error) {
			return []buildq.NodeInfo{
				{
					ID:           "node_win",
					Name:         "WinPC",
					OS:           "windows",
					State:        buildq.NodeStateOnline,
					Enabled:      true,
					Capabilities: []string{"windows:msbuild"},
				},
			}, nil
		})
		ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
			Caps:     leanCaps,
			Location: time.UTC,
		}, buildq.WindowControllerDeps{
			Registry: reg,
			Nodes:    nodeDir,
			Now:      clk.Now,
		})
		if err != nil {
			t.Fatalf("NewExclusiveWindowController: %v", err)
		}
		if snap := ctrl.Snapshot(); !snap.Effective || snap.ActiveReason != buildq.WindowReasonScheduled {
			t.Fatalf("Windows-only node should not mark simulator window not_needed, got %+v", snap)
		}
	})
}

// ---------- Acceptance Test 5: node_required Heavy Job NEVER Enters Window Queue ----------

func TestWP114NodeRequiredNeverEntersWindowQueue(t *testing.T) {
	ctx := context.Background()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	st, alog := openWindowTestStore(t)
	// Clock INSIDE the default window (01:30 UTC) so any window-routed job would immediately open it!
	clk := testkit.NewClock(time.Date(2026, 6, 10, 1, 30, 0, 0, time.UTC))
	reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})

	q, err := buildq.New(ctx, buildq.Config{
		Caps: caps,
		NodeRequired: map[string]bool{
			buildq.HeavyTypeAppleUITest: true,
		},
	}, buildq.Deps{Store: st, Audit: buildq.AuditLogAdapter{Log: alog}, Now: clk.Now})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	defer func() { _ = q.Close() }()

	ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
		Caps:     caps,
		Location: time.UTC,
	}, buildq.WindowControllerDeps{
		Queue:    q,
		Registry: reg,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("NewExclusiveWindowController: %v", err)
	}

	// 1. WP-035 configured node_required heavy job (apple_ui_test) fails early with no_heavy_builder.
	_, err = q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_ios",
		ThreadID:  "thr_nr_1",
		Cmd:       "xcodebuild test -scheme UITests",
	})
	var we *buildq.WireError
	if !errors.As(err, &we) || we.Code != connect.CodeFailedPrecondition || we.Reason != buildq.EndReasonNoHeavyBuilder {
		t.Fatalf("expected failed_precondition/no_heavy_builder for apple_ui_test, got %v", err)
	}

	// 2. R56 Android emulator heavy job fails early with no_heavy_builder.
	_, err = q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindTest,
		ProjectID: "prj_and",
		ThreadID:  "thr_nr_2",
		Cmd:       "./gradlew connectedAndroidTest",
	})
	if !errors.As(err, &we) || we.Code != connect.CodeFailedPrecondition || we.Reason != buildq.EndReasonNoHeavyBuilder {
		t.Fatalf("expected failed_precondition/no_heavy_builder for android_emulator, got %v", err)
	}

	// Window MUST remain closed with 0 heavy jobs waiting, and RunHeavyJobsNow MUST refuse with no_heavy_jobs.
	snap := ctrl.Snapshot()
	if snap.Phase != buildq.WindowPhaseClosed || snap.Active || snap.HeavyJobsWaiting != 0 {
		t.Fatalf("node_required jobs must never open or enter the window queue: %+v", snap)
	}
	_, err = ctrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{ActorID: "mem_admin", ActorName: "Admin"})
	if !errors.As(err, &we) || we.Reason != "no_heavy_jobs" {
		t.Fatalf("expected no_heavy_jobs, got %v", err)
	}

	// RenderJobWaitText NEVER emits job.wait.heavyWindow for a node_required job.
	if txt := buildq.RenderJobWaitText(&buildq.Job{
		Route:        buildq.RouteWindow,
		WaitReason:   buildq.WaitReasonHeavyWindow,
		NodeRequired: true,
	}, ctrl.WindowState(), buildq.LocaleEN); txt != "" {
		t.Fatalf("expected empty wait text for node_required job, got %q", txt)
	}
}

// ---------- Acceptance Test 6: Clean-up Pass Priority Slots & Disabled Fallback ----------

func TestWP114CleanupPassPrioritySlotsAndDisabledFallback(t *testing.T) {
	ctx := context.Background()
	caps := limits.For(limits.Lean, limits.DiskNormal)
	st, alog := openWindowTestStore(t)
	// Start at Wed 22:00 UTC.
	clk := testkit.NewClock(time.Date(2026, 6, 10, 22, 0, 0, 0, time.UTC))

	var ctrl *buildq.ExclusiveWindowController
	reg, err := settings.New(st, settings.Options{
		AuditLog: alog,
		Now:      clk.Now,
		OnWindowChanged: func(cbCtx context.Context, win settings.ExclusiveWindow, derived map[string]string) {
			if ctrl != nil {
				ctrl.OnWindowChanged(cbCtx, win, derived)
			}
		},
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	q, err := buildq.New(ctx, buildq.Config{Caps: caps}, buildq.Deps{Store: st, Audit: buildq.AuditLogAdapter{Log: alog}, Now: clk.Now})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	defer func() { _ = q.Close() }()

	cleanupHook := &fakeCleanupHook{
		dueFn: func(now time.Time, slots buildq.CleanupPassSlots) (*buildq.SubmitSpec, bool) {
			if now.Format("15:04") == slots.NightlyCleanup {
				return &buildq.SubmitSpec{
					Kind:      buildq.KindMaintenance,
					ProjectID: "prj_sys",
					Priority:  buildq.PriorityMaintenance,
					Title:     "cleanup_nightly",
					Cmd:       "guildctl cleanup --level 1",
				}, true
			}
			return nil, false
		},
	}

	ctrl, err = buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
		Caps:     caps,
		Location: time.UTC,
	}, buildq.WindowControllerDeps{
		Queue:       q,
		Registry:    reg,
		CleanupHook: cleanupHook,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("NewExclusiveWindowController: %v", err)
	}

	// 1. Default window (01:00–05:00): start+1h30m = 02:30, start+2h30m = 03:30, end+30m = 05:30.
	defSlots := ctrl.CleanupSlots()
	if defSlots.NightlyCleanup != "02:30" || defSlots.SundayCleanup != "03:30" || defSlots.RestoreDrill != "05:30" {
		t.Fatalf("default cleanup slots = %+v, want 02:30/03:30/05:30", defSlots)
	}

	// 2. Update window to 22:00–02:00: start+1h30m = 23:30, start+2h30m = 00:30, end+30m = 02:30.
	customWin, _ := json.Marshal(settings.ExclusiveWindow{
		Enabled: true,
		Start:   "22:00",
		End:     "02:00",
		Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
		TZ:      "hub_local",
	})
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyExclusiveWindow,
		ValueJSON: string(customWin),
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("set 22:00-02:00: %v", err)
	}
	newSlots := ctrl.CleanupSlots()
	if newSlots.NightlyCleanup != "23:30" || newSlots.SundayCleanup != "00:30" || newSlots.RestoreDrill != "02:30" {
		t.Fatalf("custom cleanup slots = %+v, want 23:30/00:30/02:30", newSlots)
	}
	if len(cleanupHook.Updates()) < 2 {
		t.Fatalf("expected CleanupPriorityHook.OnCleanupScheduleUpdated called on reload, got %+v", cleanupHook.Updates())
	}

	// 3. Inside open window (22:00): queue 2 heavy jobs, start heavy #1, advance to 23:30 (cleanup slot).
	j1, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_app",
		ThreadID:  "thr_c1",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Suite1",
	})
	if err != nil {
		t.Fatalf("submit j1: %v", err)
	}
	j2, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_app",
		ThreadID:  "thr_c2",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Suite2",
	})
	if err != nil {
		t.Fatalf("submit j2: %v", err)
	}
	if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseOpen {
		t.Fatalf("expected window open at 22:00 with queued heavy jobs, got %s", snap.Phase)
	}

	// Claim heavy job #1.
	c1, err := q.TryClaimHub(ctx, "hub")
	if err != nil || c1 == nil || c1.JobID != j1.ID {
		t.Fatalf("expected claim j1, got %+v err=%v", c1, err)
	}

	// Advance clock to 23:30 (start + 1h 30m) and evaluate -> CleanupPriorityHook enqueues maintenance pass!
	clk.Advance(90 * time.Minute)
	if err := ctrl.Evaluate(ctx); err != nil {
		t.Fatalf("Evaluate at 23:30: %v", err)
	}

	// Finish heavy job #1 -> clean-up pass (PriorityMaintenance) MUST take priority over queued heavy job #2!
	if _, err := q.Finish(ctx, j1.ID, buildq.FinishReport{State: buildq.StateSucceeded}); err != nil {
		t.Fatalf("finish j1: %v", err)
	}
	cClean, err := q.TryClaimHub(ctx, "hub")
	if err != nil || cClean == nil || cClean.Kind != buildq.KindMaintenance {
		t.Fatalf("expected cleanup maintenance pass claimed before heavy job #2, got %+v err=%v", cClean, err)
	}
	if _, err := q.Finish(ctx, cClean.JobID, buildq.FinishReport{State: buildq.StateSucceeded}); err != nil {
		t.Fatalf("finish cleanup: %v", err)
	}

	// Now heavy job #2 runs and completes -> window closes!
	c2, err := q.TryClaimHub(ctx, "hub")
	if err != nil || c2 == nil || c2.JobID != j2.ID {
		t.Fatalf("expected j2 claimed after cleanup, got %+v err=%v", c2, err)
	}
	if _, err := q.Finish(ctx, j2.ID, buildq.FinishReport{State: buildq.StateSucceeded}); err != nil {
		t.Fatalf("finish j2: %v", err)
	}
	if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosed {
		t.Fatalf("expected window closed after j2 finished, got %s", snap.Phase)
	}

	// 4. Disable the window -> cleanup slots fall back to 02:30 / 03:30 / 05:30 (R12) and wait text uses job.wait.noWindow!
	disabledWin, _ := json.Marshal(settings.ExclusiveWindow{
		Enabled: false,
		Start:   "22:00",
		End:     "02:00",
		Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
		TZ:      "hub_local",
	})
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyExclusiveWindow,
		ValueJSON: string(disabledWin),
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("disable window: %v", err)
	}
	disSlots := ctrl.CleanupSlots()
	if disSlots.NightlyCleanup != "02:30" || disSlots.SundayCleanup != "03:30" || disSlots.RestoreDrill != "05:30" {
		t.Fatalf("disabled cleanup fallback slots = %+v, want 02:30/03:30/05:30", disSlots)
	}
	disSnap := ctrl.Snapshot()
	if disSnap.ActiveReason != buildq.WindowReasonDisabled || disSnap.ProtoState != v1.WindowState_WINDOW_STATE_DISABLED {
		t.Fatalf("expected disabled state, got %+v", disSnap)
	}
	noWinText := buildq.RenderJobWaitHeavyWindow(ctrl.WindowState(), buildq.LocaleEN)
	if !strings.Contains(noWinText, "Run heavy jobs now") {
		t.Fatalf("disabled wait text = %q, want job.wait.noWindow", noWinText)
	}
	assertNoDefaultClocks(t, "disabled job.wait.noWindow", noWinText)

	// 5. Verify Sunday clean-up pass slot (start + 2h 30m) preempts queued heavy jobs too.
	clk.Set(time.Date(2026, 6, 14, 22, 0, 0, 0, time.UTC)) // Sunday 22:00 UTC -> Sunday cleanup at 00:30 Monday
	reEnableWin, _ := json.Marshal(settings.ExclusiveWindow{
		Enabled: true,
		Start:   "22:00",
		End:     "02:00",
		Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
		TZ:      "hub_local",
	})
	if _, err := reg.Set(ctx, settings.SetInput{
		Key:       settings.KeyExclusiveWindow,
		ValueJSON: string(reEnableWin),
		ActorID:   "mem_admin",
		Roles:     []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("re-enable window: %v", err)
	}
	cleanupHook.mu.Lock()
	cleanupHook.dueFn = func(now time.Time, slots buildq.CleanupPassSlots) (*buildq.SubmitSpec, bool) {
		if now.Format("15:04") == slots.SundayCleanup {
			return &buildq.SubmitSpec{
				Kind:      buildq.KindMaintenance,
				ProjectID: "prj_sys",
				Priority:  buildq.PriorityMaintenance,
				Title:     "cleanup_sunday",
				Cmd:       "guildctl cleanup --level 2",
			}, true
		}
		return nil, false
	}
	cleanupHook.mu.Unlock()

	sj1, _ := q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_app",
		ThreadID:  "thr_s1",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Sun1",
	})
	sj2, _ := q.Submit(ctx, buildq.SubmitSpec{
		Kind:      buildq.KindUITest,
		ProjectID: "prj_app",
		ThreadID:  "thr_s2",
		Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Sun2",
	})
	if c, _ := q.TryClaimHub(ctx, "hub"); c == nil || c.JobID != sj1.ID {
		t.Fatalf("expected sj1 claimed, got %+v", c)
	}
	// Advance +2h 30m to Monday 00:30 UTC (Sunday window's start + 2h 30m slot).
	clk.Advance(150 * time.Minute)
	if err := ctrl.Evaluate(ctx); err != nil {
		t.Fatalf("Evaluate at Sunday +2h30m: %v", err)
	}
	_, _ = q.Finish(ctx, sj1.ID, buildq.FinishReport{State: buildq.StateSucceeded})
	cSunClean, _ := q.TryClaimHub(ctx, "hub")
	if cSunClean == nil || cSunClean.Kind != buildq.KindMaintenance {
		t.Fatalf("expected Sunday cleanup (start+2h30m) claimed before sj2, got %+v", cSunClean)
	}
	_, _ = q.Finish(ctx, cSunClean.JobID, buildq.FinishReport{State: buildq.StateSucceeded})
	cSJ2, _ := q.TryClaimHub(ctx, "hub")
	if cSJ2 == nil || cSJ2.JobID != sj2.ID {
		t.Fatalf("expected sj2 claimed after Sunday cleanup, got %+v", cSJ2)
	}
	_, _ = q.Finish(ctx, sj2.ID, buildq.FinishReport{State: buildq.StateSucceeded})
}

// ---------- Acceptance Test 7: Closing at `end` (Running Job Finishes), Memory Guard Hold/Critical, Caps Clamping ----------

func TestWP114ClosingAtEndMemoryGuardAndCapsCeiling(t *testing.T) {
	ctx := context.Background()
	caps := limits.For(limits.Lean, limits.DiskNormal)

	t.Run("closing_at_configured_end_lets_running_job_finish_without_starting_next", func(t *testing.T) {
		st, alog := openWindowTestStore(t)
		// Wed 22:00 UTC with custom 22:00-02:00 window (crosses midnight).
		clk := testkit.NewClock(time.Date(2026, 6, 10, 22, 0, 0, 0, time.UTC))
		reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
		winJSON, _ := json.Marshal(settings.ExclusiveWindow{
			Enabled: true,
			Start:   "22:00",
			End:     "02:00",
			Days:    []string{"mon", "tue", "wed", "thu", "fri"},
			TZ:      "hub_local",
		})
		_, _ = reg.Set(ctx, settings.SetInput{
			Key:       settings.KeyExclusiveWindow,
			ValueJSON: string(winJSON),
			ActorID:   "mem_admin",
			Roles:     []identity.Role{identity.RoleAdmin},
		})

		q, _ := buildq.New(ctx, buildq.Config{Caps: caps}, buildq.Deps{Store: st, Now: clk.Now})
		defer func() { _ = q.Close() }()

		reporters := &fakeReporterController{}
		capsObs := &fakeCapsObserver{}
		ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
			Caps:                caps,
			Location:            time.UTC,
			MaxHeavyBudgetBytes: 16 * 1024 * 1024 * 1024, // Attempt to raise above 4.5 GiB -> MUST be clamped!
			MaxSimulators:       4,                       // Attempt to raise above 1 -> MUST be clamped!
		}, buildq.WindowControllerDeps{
			Queue:        q,
			Registry:     reg,
			Reporters:    reporters,
			CapsObserver: capsObs,
			Now:          clk.Now,
		})
		if err != nil {
			t.Fatalf("NewExclusiveWindowController: %v", err)
		}

		// Empty queue at 22:00 -> stays closed (Master Plan 21.10: nothing pauses when no heavy job queued).
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosed || reporters.IsPaused() {
			t.Fatalf("expected closed with empty queue at start, got %+v", snap)
		}

		// Submit 2 heavy jobs at 22:15 -> window opens immediately!
		clk.Advance(15 * time.Minute)
		j1, _ := q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_end",
			ThreadID:  "thr_e1",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme S1",
		})
		j2, _ := q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_end",
			ThreadID:  "thr_e2",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme S2",
		})

		// Verify caps ceiling clamping (never raised above limits.Caps!).
		openCaps := ctrl.CurrentExecutionCaps()
		if openCaps.HeavyBudgetBytes != caps.WindowHeavyBudgetBytes() || openCaps.MaxSimulators != caps.SimulatorsInWindow() {
			t.Fatalf("caps must never exceed limits.Caps: got %+v, want budget=%d sims=%d",
				openCaps, caps.WindowHeavyBudgetBytes(), caps.SimulatorsInWindow())
		}

		// Claim j1 while open.
		c1, err := q.TryClaimHub(ctx, "hub")
		if err != nil || c1 == nil || c1.JobID != j1.ID {
			t.Fatalf("expected claim j1, got %+v err=%v", c1, err)
		}

		// Advance clock past midnight to Thu 02:00 UTC (configured end) while j1 is STILL running.
		clk.Set(time.Date(2026, 6, 11, 2, 0, 0, 0, time.UTC))
		if err := ctrl.Evaluate(ctx); err != nil {
			t.Fatalf("Evaluate at 02:00: %v", err)
		}
		closingSnap := ctrl.Snapshot()
		if closingSnap.Phase != buildq.WindowPhaseClosing || closingSnap.AcceptingNewHeavyJobs || !closingSnap.CodingTurnsPaused {
			t.Fatalf("expected closing phase at 02:00 with j1 still running, got %+v", closingSnap)
		}
		// WindowState.Active is false during closing so no new heavy job can start!
		if ctrl.WindowState().Active {
			t.Fatalf("WindowState.Active must be false during closing")
		}

		// Finish j1 at 02:05 -> window closes immediately; j2 MUST NOT be claimable on hub!
		clk.Advance(5 * time.Minute)
		if _, err := q.Finish(ctx, j1.ID, buildq.FinishReport{State: buildq.StateSucceeded}); err != nil {
			t.Fatalf("finish j1: %v", err)
		}
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosed || snap.CodingTurnsPaused || reporters.IsPaused() {
			t.Fatalf("expected closed + reporters resumed after j1 finishes, got %+v", snap)
		}
		if c2, err := q.TryClaimHub(ctx, "hub"); err != nil || c2 != nil {
			t.Fatalf("j2 must NOT start after window closed at end, got %+v err=%v", c2, err)
		}
		j2Snap, _ := q.GetJob(ctx, j2.ID)
		if j2Snap.State != buildq.StateQueued || j2Snap.WaitReason != buildq.WaitReasonHeavyWindow {
			t.Fatalf("j2 should remain Queued waiting for next window, got %+v", j2Snap)
		}
	})

	t.Run("memory_guard_30s_normal_hold_and_critical_close", func(t *testing.T) {
		st, alog := openWindowTestStore(t)
		clk := testkit.NewClock(time.Date(2026, 6, 10, 1, 10, 0, 0, time.UTC))
		reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
		q, _ := buildq.New(ctx, buildq.Config{Caps: caps}, buildq.Deps{Store: st, Now: clk.Now})
		defer func() { _ = q.Close() }()

		mem := &fakeMemoryGuard{}
		mem.SetLevel(mempressure.LevelWarn)

		ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
			Caps:             caps,
			Location:         time.UTC,
			MemoryNormalHold: 30 * time.Second,
		}, buildq.WindowControllerDeps{
			Queue:       q,
			Registry:    reg,
			MemoryGuard: mem,
			Now:         clk.Now,
		})
		if err != nil {
			t.Fatalf("NewExclusiveWindowController: %v", err)
		}

		j1, _ := q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_mem",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Mem1",
		})
		_, _ = q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_mem",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Mem2",
		})

		// Under Warn: stays draining (cannot open until Normal for 30 s).
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseDraining {
			t.Fatalf("expected draining under Warn, got %s", snap.Phase)
		}

		// Memory returns to Normal -> still draining at t+15s, opens at t+30s!
		mem.SetLevel(mempressure.LevelNormal)
		_ = ctrl.Evaluate(ctx)
		clk.Advance(15 * time.Second)
		_ = ctrl.Evaluate(ctx)
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseDraining {
			t.Fatalf("expected still draining after only 15s Normal, got %s", snap.Phase)
		}
		clk.Advance(15 * time.Second)
		_ = ctrl.Evaluate(ctx)
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseOpen {
			t.Fatalf("expected open after 30s continuous Normal, got %s", snap.Phase)
		}

		// Claim j1, then trigger Critical memory guard -> moves to closing, j1 finishes, window closes!
		c1, _ := q.TryClaimHub(ctx, "hub")
		if c1 == nil || c1.JobID != j1.ID {
			t.Fatalf("expected j1 claimed, got %+v", c1)
		}
		mem.SetLevel(mempressure.LevelCritical)
		_ = ctrl.Evaluate(ctx)
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosing {
			t.Fatalf("expected closing on Critical memory guard while j1 runs, got %s", snap.Phase)
		}
		_, _ = q.Finish(ctx, j1.ID, buildq.FinishReport{State: buildq.StateSucceeded})
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosed {
			t.Fatalf("expected closed after j1 finishes under Critical, got %s", snap.Phase)
		}
	})

	t.Run("manual_window_works_when_nightly_disabled_and_closes_at_60m_cap", func(t *testing.T) {
		st, alog := openWindowTestStore(t)
		clk := testkit.NewClock(time.Date(2026, 6, 10, 14, 0, 0, 0, time.UTC))
		reg, _ := settings.New(st, settings.Options{AuditLog: alog, Now: clk.Now})
		disJSON, _ := json.Marshal(settings.ExclusiveWindow{
			Enabled: false,
			Start:   "22:00",
			End:     "02:00",
			Days:    []string{"mon", "tue", "wed", "thu", "fri"},
			TZ:      "hub_local",
		})
		_, _ = reg.Set(ctx, settings.SetInput{
			Key:       settings.KeyExclusiveWindow,
			ValueJSON: string(disJSON),
			ActorID:   "mem_admin",
			Roles:     []identity.Role{identity.RoleAdmin},
		})
		q, _ := buildq.New(ctx, buildq.Config{Caps: caps}, buildq.Deps{Store: st, Audit: buildq.AuditLogAdapter{Log: alog}, Now: clk.Now})
		defer func() { _ = q.Close() }()

		ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
			Caps:     caps,
			Location: time.UTC,
		}, buildq.WindowControllerDeps{
			Queue:    q,
			Registry: reg,
			AuditLog: alog,
			Now:      clk.Now,
		})
		if err != nil {
			t.Fatalf("NewExclusiveWindowController: %v", err)
		}

		j1, _ := q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_m60",
			ThreadID:  "thr_m1",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme M1",
		})
		_, _ = q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_m60",
			ThreadID:  "thr_m2",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme M2",
		})

		// RunHeavyJobsNow works even when nightly window is disabled (Master Plan 21.10).
		r1, err := ctrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{
			ActorID:        "mem_admin",
			ActorName:      "Admin",
			IdempotencyKey: "manual_60m_key",
		})
		if err != nil {
			t.Fatalf("RunHeavyJobsNow while nightly disabled: %v", err)
		}
		// Idempotent replay returns same result.
		r2, err := ctrl.RunHeavyJobsNow(ctx, buildq.RunHeavyJobsNowInput{
			ActorID:        "mem_admin",
			ActorName:      "Admin",
			IdempotencyKey: "manual_60m_key",
		})
		if err != nil || r2.EndsBy != r1.EndsBy {
			t.Fatalf("idempotent RunHeavyJobsNow failed: r2=%+v err=%v", r2, err)
		}

		// Claim j1, advance +60m -> moves to closing; finish j1 -> closes back to disabled without starting j2!
		if c, _ := q.TryClaimHub(ctx, "hub"); c == nil || c.JobID != j1.ID {
			t.Fatalf("expected claim j1, got %+v", c)
		}
		clk.Advance(60 * time.Minute)
		_ = ctrl.Evaluate(ctx)
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosing || ctrl.WindowState().Active {
			t.Fatalf("expected closing at +60m manual cap, got %+v", snap)
		}
		_, _ = q.Finish(ctx, j1.ID, buildq.FinishReport{State: buildq.StateSucceeded})
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosed || snap.ActiveReason != buildq.WindowReasonDisabled {
			t.Fatalf("expected return to closed/disabled after 60m manual run finished, got %+v", snap)
		}
		if c2, _ := q.TryClaimHub(ctx, "hub"); c2 != nil {
			t.Fatalf("j2 must not run after 60m manual cap expired, got %+v", c2)
		}
	})

	t.Run("window_changed_excluding_now_closes_open_nightly_window_gracefully", func(t *testing.T) {
		st, alog := openWindowTestStore(t)
		clk := testkit.NewClock(time.Date(2026, 6, 10, 1, 30, 0, 0, time.UTC))
		var ctrl *buildq.ExclusiveWindowController
		reg, _ := settings.New(st, settings.Options{
			AuditLog: alog,
			Now:      clk.Now,
			OnWindowChanged: func(cbCtx context.Context, win settings.ExclusiveWindow, derived map[string]string) {
				if ctrl != nil {
					ctrl.OnWindowChanged(cbCtx, win, derived)
				}
			},
		})
		q, _ := buildq.New(ctx, buildq.Config{Caps: caps}, buildq.Deps{Store: st, Now: clk.Now})
		defer func() { _ = q.Close() }()

		ctrl, err := buildq.NewExclusiveWindowController(ctx, buildq.WindowControllerConfig{
			Caps:     caps,
			Location: time.UTC,
		}, buildq.WindowControllerDeps{
			Queue:    q,
			Registry: reg,
			Now:      clk.Now,
		})
		if err != nil {
			t.Fatalf("NewExclusiveWindowController: %v", err)
		}

		j1, _ := q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_edit",
			ThreadID:  "thr_ed1",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Ed1",
		})
		_, _ = q.Submit(ctx, buildq.SubmitSpec{
			Kind:      buildq.KindUITest,
			ProjectID: "prj_edit",
			ThreadID:  "thr_ed2",
			Cmd:       "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2' -scheme Ed2",
		})
		if c, _ := q.TryClaimHub(ctx, "hub"); c == nil || c.JobID != j1.ID {
			t.Fatalf("expected claim j1, got %+v", c)
		}

		// Admin moves window to 20:00–00:00 (no longer contains 01:30!) -> moves to closing immediately.
		movedJSON, _ := json.Marshal(settings.ExclusiveWindow{
			Enabled: true,
			Start:   "20:00",
			End:     "00:00",
			Days:    []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"},
			TZ:      "hub_local",
		})
		if _, err := reg.Set(ctx, settings.SetInput{
			Key:       settings.KeyExclusiveWindow,
			ValueJSON: string(movedJSON),
			ActorID:   "mem_admin",
			Roles:     []identity.Role{identity.RoleAdmin},
		}); err != nil {
			t.Fatalf("reg.Set moved window: %v", err)
		}
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosing {
			t.Fatalf("expected open -> closing when saved setting no longer covers now, got %+v", snap)
		}
		_, _ = q.Finish(ctx, j1.ID, buildq.FinishReport{State: buildq.StateSucceeded})
		if snap := ctrl.Snapshot(); snap.Phase != buildq.WindowPhaseClosed || snap.Start != "20:00" || snap.End != "00:00" {
			t.Fatalf("expected closed with updated 20:00-00:00 window, got %+v", snap)
		}
	})
}

// ---------- Catalog Parity & Zero Hardcoded Clock Literals Check ----------

func TestWP114CatalogParityAndNoHardcodedClockLiterals(t *testing.T) {
	keys := []string{
		buildq.KeyJobWaitHeavyWindow,
		buildq.KeyJobWaitNoWindow,
		buildq.KeyTurnWaitHeavyWindow,
		buildq.KeyTurnWaitHeavyWindowManual,
		buildq.KeyWindowNotNeeded,
		buildq.KeyWindowManualStartedBy,
		buildq.KeyWindowBannerBefore,
		buildq.KeyWindowBannerDuring,
		buildq.KeyWindowBannerManual,
		buildq.KeyHubStatusWindowActive,
		buildq.KeyHubStatusWindowManual,
		buildq.KeyAdminWindowDrainWaiting,
	}

	files := map[string]string{
		buildq.LocaleEN:     filepath.Join("..", "..", "..", "i18n", "messages", "en.yaml"),
		buildq.LocaleZhHans: filepath.Join("..", "..", "..", "i18n", "messages", "zh-Hans.yaml"),
	}

	for locale, relPath := range files {
		raw, err := os.ReadFile(relPath)
		if err != nil {
			t.Fatalf("read %s: %v", relPath, err)
		}
		var catalog map[string]string
		if err := yaml.Unmarshal(raw, &catalog); err != nil {
			t.Fatalf("unmarshal %s: %v", relPath, err)
		}
		for _, k := range keys {
			catVal, ok := catalog[k]
			if !ok {
				t.Fatalf("catalog %s missing key %q", relPath, k)
			}
			assertNoDefaultClocks(t, locale+":"+k, catVal)
			got := buildq.RenderWindowTemplate(k, nil, locale)
			if got != catVal {
				t.Fatalf("template mismatch for %s[%s]:\n got: %q\nwant: %q", locale, k, got, catVal)
			}
		}
	}
}
