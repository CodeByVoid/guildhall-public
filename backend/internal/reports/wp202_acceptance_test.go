package reports_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type wp202MemGuard struct {
	mu    sync.RWMutex
	level mempressure.Level
}

func (g *wp202MemGuard) Set(level mempressure.Level) {
	g.mu.Lock()
	g.level = level
	g.mu.Unlock()
}

func (g *wp202MemGuard) Status() mempressure.Status {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return mempressure.Status{Level: g.level}
}

type wp202WikiDelivery struct {
	SideEffectID string
	Target       string
	IdemKey      string
	Payload      reports.DecisionWikiPayload
}

type wp202Harness struct {
	t         *testing.T
	ctx       context.Context
	clock     *testkit.FakeClock
	store     *store.Store
	audit     *audit.Log
	outbox    *outbox.Engine
	sched     *scheduler.Scheduler
	memGuard  *wp202MemGuard
	killOn    atomic.Bool
	svc       *reports.Service
	runCalls  atomic.Int32
	runFn     func(ctx context.Context, req reports.RunRequest) (reports.RunResult, error)
	runMu     sync.Mutex
	seenReqs  []reports.RunRequest
	wikiMu    sync.Mutex
	wikiPosts []wp202WikiDelivery
}

func newWP202Harness(t *testing.T, start time.Time) *wp202Harness {
	t.Helper()
	ctx := context.Background()
	clk := testkit.NewClock(start)
	tmp := t.TempDir()

	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(tmp, "wp202.sqlite"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(tmp, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	h := &wp202Harness{
		t:        t,
		ctx:      ctx,
		clock:    clk,
		store:    st,
		audit:    auditLog,
		memGuard: &wp202MemGuard{level: mempressure.LevelNormal},
	}

	obReg := outbox.DefaultRegistry()
	if err := obReg.RegisterExecutor(outbox.KindFeishuDocUpdate, outbox.ExecutorFunc(func(_ context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
		var payload reports.DecisionWikiPayload
		if err := json.Unmarshal(req.Payload, &payload); err != nil {
			return outbox.ExecResult{}, err
		}
		h.wikiMu.Lock()
		h.wikiPosts = append(h.wikiPosts, wp202WikiDelivery{
			SideEffectID: req.SideEffect.ID,
			Target:       req.SideEffect.Target,
			IdemKey:      req.IdempotencyKey,
			Payload:      payload,
		})
		h.wikiMu.Unlock()
		return outbox.ExecResult{Summary: "wiki_updated:" + payload.WikiTarget}, nil
	})); err != nil {
		t.Fatalf("register wiki executor: %v", err)
	}
	if err := obReg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(func(_ context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
		return outbox.ExecResult{Summary: "sent:" + req.SideEffect.Target}, nil
	})); err != nil {
		t.Fatalf("register feishu message executor: %v", err)
	}

	obEng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: obReg,
		Audit:    outbox.NewAuditSink(auditLog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	h.outbox = obEng

	sched, err := scheduler.New(scheduler.Config{
		Store:    st,
		BootID:   "boot_wp202",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
		Clock:    clk,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	h.sched = sched

	runner := reports.ReporterRunnerFunc(func(ctx context.Context, req reports.RunRequest) (reports.RunResult, error) {
		h.runCalls.Add(1)
		h.runMu.Lock()
		h.seenReqs = append(h.seenReqs, req)
		fn := h.runFn
		h.runMu.Unlock()
		if fn != nil {
			return fn(ctx, req)
		}
		return reports.RunResult{
			RawOutput: `{"summary":"All caught up","status":"in_progress","decisions":["Adopted SQLite WAL"],"blockers":[],"next_steps":["Ship WP-202"]}`,
			TokensIn:  120,
			TokensOut: 40,
			CostMicro: 2500,
			Model:     "claude-sonnet-4-6",
		}, nil
	})

	svc, err := reports.New(reports.Config{
		Caps:               limits.For(limits.Lean, limits.DiskNormal),
		Location:           time.UTC,
		StaleThreshold:     24 * time.Hour,
		DecisionWikiTarget: "wiki_node_eng_decisions",
	}, reports.Deps{
		Store:        st,
		Runner:       runner,
		Clock:        clk,
		MemoryGuard:  h.memGuard,
		KillSwitch:   func(context.Context, string) bool { return h.killOn.Load() },
		Outbox:       reports.NewOutboxPort(obEng),
		OutputFilter: feishu.NewOutputFilter(nil),
		Audit:        reports.NewAuditSink(auditLog),
		Scheduler:    sched,
	})
	if err != nil {
		t.Fatalf("reports.New: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	if err := svc.RegisterSchedulerHandlers(sched); err != nil {
		t.Fatalf("RegisterSchedulerHandlers: %v", err)
	}
	h.svc = svc
	h.seedBaseData()
	return h
}

func (h *wp202Harness) seedBaseData() {
	h.t.Helper()
	nowMs := h.clock.Now().UTC().UnixMilli()
	err := h.store.Tx(h.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_alice', 'ou_alice', 'Alice', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bob', 'ou_bob', 'Bob', 'en', 'active')`, nil},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, feishu_group_id, created_at)
			  VALUES ('prj_core', 'org_1', 'Core Hub', 'Development', 'hermes', 'oc_core', ?)`, []any{nowMs}},
			{`INSERT INTO repository (id, project_id, remote_url, default_branch) VALUES ('repo_core', 'prj_core', 'https://github.com/acme/core', 'main')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(h.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("seedBaseData: %v", err)
	}
}

func (h *wp202Harness) drainOutbox() {
	h.t.Helper()
	planned, err := h.outbox.List(h.ctx, outbox.ListFilter{
		States: []outbox.State{outbox.StatePlanned},
		Limit:  100,
	})
	if err != nil {
		h.t.Fatalf("outbox.List: %v", err)
	}
	for _, se := range planned {
		if _, err := h.outbox.Execute(h.ctx, se.ID); err != nil {
			h.t.Fatalf("outbox.Execute(%s): %v", se.ID, err)
		}
	}
}

// =============================================================================
// WP-202 Feature 1: P4 Stale-work detector (07:45 hub local time, ZERO model calls!)
// =============================================================================

func TestWP202_P4_StaleWorkDetector_0745_NoModel_ExcludesPrivate(t *testing.T) {
	// Monday 2026-12-14 07:45 UTC (exact P4 scheduled time).
	start := time.Date(2026, 12, 14, 7, 45, 0, 0, time.UTC)
	h := newWP202Harness(t, start)

	freshMs := start.Add(-2 * time.Hour).UnixMilli()
	stale36hMs := start.Add(-36 * time.Hour).UnixMilli()
	stale48hMs := start.Add(-48 * time.Hour).UnixMilli()
	stale72hMs := start.Add(-72 * time.Hour).UnixMilli()

	// Seed shared fresh thread, shared stale thread, private stale thread, stale PRs, and stale work orders.
	if err := h.store.Tx(h.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			// Shared fresh thread -> must NOT be flagged stale.
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, last_seq, created_at, updated_at)
			  VALUES ('thr_fresh', 'prj_core', 'shared', 'mem_alice', 'Active API feature', 'running', 'feat/api', 3, ?, ?)`, []any{freshMs, freshMs}},
			// Shared stale thread (36h idle) -> MUST be detected!
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, last_seq, created_at, updated_at)
			  VALUES ('thr_stale_shared', 'prj_core', 'shared', 'mem_alice', 'Stalled billing refactor', 'needs_input', 'feat/billing', 4, ?, ?)`, []any{stale36hMs, stale36hMs}},
			// Private stale thread (72h idle) -> MUST BE STRICTLY EXCLUDED (D2)!
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, last_seq, created_at, updated_at)
			  VALUES ('thr_stale_private', NULL, 'private', 'mem_alice', 'PRIVATE_SECRET_DO_NOT_LEAK', 'idle', 'scratch/priv', 2, ?, ?)`, []any{stale72hMs, stale72hMs}},

			// Open stale PR on shared thread (48h idle) -> MUST be detected!
			{`INSERT INTO pr_record (repository_id, number, thread_id, state, review_check)
			  VALUES ('repo_core', 42, 'thr_stale_shared', 'open', 'pending')`, nil},
			{`INSERT INTO commit_record (sha, repository_id, thread_id, pushed_at)
			  VALUES ('sha_pr42', 'repo_core', 'thr_stale_shared', ?)`, []any{stale48hMs}},
			// Open stale PR on private thread -> MUST BE STRICTLY EXCLUDED!
			{`INSERT INTO pr_record (repository_id, number, thread_id, state, review_check)
			  VALUES ('repo_core', 99, 'thr_stale_private', 'open', 'pending')`, nil},

			// Stale work order on shared thread -> MUST be detected!
			{`INSERT INTO turn (id, thread_id, initiator_id, state, started_at, ended_at)
			  VALUES ('trn_wo_shared', 'thr_stale_shared', 'mem_alice', 'Completed', ?, ?)`, []any{stale48hMs, stale48hMs}},
			{`INSERT INTO work_order (id, turn_id, kanban_ref, state)
			  VALUES ('wo_shared_1', 'trn_wo_shared', 'KB-108 Fix webhook retry', 'in_progress')`, nil},
			// Stale work order on private thread -> MUST BE STRICTLY EXCLUDED!
			{`INSERT INTO turn (id, thread_id, initiator_id, state, started_at, ended_at)
			  VALUES ('trn_wo_priv', 'thr_stale_private', 'mem_alice', 'Completed', ?, ?)`, []any{stale72hMs, stale72hMs}},
			{`INSERT INTO work_order (id, turn_id, kanban_ref, state)
			  VALUES ('wo_priv_1', 'trn_wo_priv', 'PRIVATE_WO_LEAK', 'in_progress')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(h.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed stale fixtures: %v", err)
	}

	// Verify `stale_detector` is registered at 07:45 hub local time and executes via real scheduler!
	schedules, err := h.sched.ListSchedules(h.ctx)
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	foundStale0745 := false
	for _, sc := range schedules {
		if sc.Name == scheduler.JobStaleDetector && sc.Schedule == "07:45" {
			foundStale0745 = true
			break
		}
	}
	if !foundStale0745 {
		t.Fatalf("expected %s scheduled at 07:45, got %+v", scheduler.JobStaleDetector, schedules)
	}
	if err := h.svc.StaleDetectorHandler()(h.ctx, scheduler.RunContext{
		Job:   scheduler.JobStaleDetector,
		DueAt: start,
	}); err != nil {
		t.Fatalf("StaleDetectorHandler: %v", err)
	}

	// CRITICAL INVARIANT: ZERO model calls!
	if got := h.runCalls.Load(); got != 0 {
		t.Fatalf("P4 stale-work detector MUST make 0 model calls, got %d", got)
	}

	// Read persisted P4 report for 2026-12-14.
	rep, err := h.svc.GetStaleWork(h.ctx, "2026-12-14")
	if err != nil {
		t.Fatalf("GetStaleWork: %v", err)
	}
	if rep.ThreadCount != 1 || rep.PRCount != 1 || rep.WorkOrderCount != 1 || len(rep.Items) != 3 {
		t.Fatalf("stale counts = threads:%d prs:%d work_orders:%d total:%d (items=%+v), want 1/1/1/3",
			rep.ThreadCount, rep.PRCount, rep.WorkOrderCount, len(rep.Items), rep.Items)
	}
	rawRep, _ := json.Marshal(rep)
	for _, forbidden := range []string{"thr_stale_private", "PRIVATE_SECRET_DO_NOT_LEAK", "PRIVATE_WO_LEAK", "wo_priv_1", "repo_core#99", "thr_fresh"} {
		if strings.Contains(string(rawRep), forbidden) {
			t.Fatalf("P4 stale report leaked forbidden item %q: %s", forbidden, string(rawRep))
		}
	}

	// Verify P23 Morning brief input builder includes the P4 stale items without private leaks!
	builder := reports.NewInputBuilder(h.store, feishu.NewOutputFilter(nil), time.UTC)
	briefIn, _, err := builder.BuildMorningBriefInput(h.ctx, "2026-12-14", start, 8000)
	if err != nil {
		t.Fatalf("BuildMorningBriefInput: %v", err)
	}
	if !strings.Contains(string(briefIn.JSON), "wo_shared_1") || !strings.Contains(string(briefIn.JSON), "repo_core#42") {
		t.Fatalf("MorningBriefInput missing P4 stale items: %s", string(briefIn.JSON))
	}
	if strings.Contains(string(briefIn.JSON), "PRIVATE_SECRET_DO_NOT_LEAK") || strings.Contains(string(briefIn.JSON), "PRIVATE_WO_LEAK") {
		t.Fatalf("MorningBriefInput leaked private thread data!")
	}
}

// =============================================================================
// WP-202 Feature 2: P7 Decision log mirror (outbox + OutputFilter + refuses private!)
// =============================================================================

func TestWP202_P7_DecisionLogMirror_Outbox_OutputFilter_RefusesPrivate(t *testing.T) {
	start := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	h := newWP202Harness(t, start)
	nowMs := start.UnixMilli()

	if err := h.store.Tx(h.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(h.ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			VALUES ('thr_dec_shared', 'prj_core', 'shared', 'mem_alice', 'Architecture RFC', 'idle', 2, ?, ?)`, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(h.ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			VALUES ('thr_dec_private', NULL, 'private', 'mem_alice', 'Private notes', 'idle', 1, ?, ?)`, nowMs, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(h.ctx, `
			INSERT INTO decision (id, thread_id, what, why, who, at)
			VALUES ('dec_existing_priv', 'thr_dec_private', 'Secret personal choice', 'Private', 'mem_alice', ?)`, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed P7 threads: %v", err)
	}

	// 1. Shared thread decision with accidental secret & tailnet host -> persisted + outbox intent scrubbed!
	rec, err := h.svc.PinAndMirrorDecision(h.ctx, reports.PinDecisionInput{
		ActorID:  "mem_alice",
		ThreadID: "thr_dec_shared",
		What:     "Keep SQLite WAL with key sk-ant-secretvalue1234567890 on hub.guild.ts.net",
		Why:      "Fits 8 GB baseline memory budget cleanly",
	})
	if err != nil {
		t.Fatalf("PinAndMirrorDecision (shared): %v", err)
	}
	if rec.ID == "" || rec.OutboxID == "" || rec.WikiTarget != "wiki_node_eng_decisions" {
		t.Fatalf("PinAndMirrorDecision record = %+v", rec)
	}

	// Re-mirroring same decision is idempotent (returns same outbox intent without duplicating).
	recAgain, err := h.svc.MirrorDecisionToWiki(h.ctx, reports.MirrorDecisionInput{
		ActorID:    "mem_alice",
		DecisionID: rec.ID,
	})
	if err != nil || recAgain.OutboxID != rec.OutboxID {
		t.Fatalf("idempotent MirrorDecisionToWiki = (%+v, %v), want outbox %s", recAgain, err, rec.OutboxID)
	}

	// 2. Private thread decision MUST be strictly refused (both PinAndMirrorDecision & MirrorDecisionToWiki)!
	if _, err := h.svc.PinAndMirrorDecision(h.ctx, reports.PinDecisionInput{
		ActorID:  "mem_alice",
		ThreadID: "thr_dec_private",
		What:     "Private decision must never go to Wiki",
	}); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("PinAndMirrorDecision(private) err = %v, want ErrPrivateThread", err)
	}
	if _, err := h.svc.MirrorDecisionToWiki(h.ctx, reports.MirrorDecisionInput{
		ActorID:    "mem_alice",
		DecisionID: "dec_existing_priv",
	}); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("MirrorDecisionToWiki(private) err = %v, want ErrPrivateThread", err)
	}

	// Drain outbox -> exactly 1 Feishu Wiki delivery, scrubbed of secrets and tailnet hostnames!
	h.drainOutbox()
	h.wikiMu.Lock()
	deliveries := append([]wp202WikiDelivery(nil), h.wikiPosts...)
	h.wikiMu.Unlock()
	if len(deliveries) != 1 {
		t.Fatalf("expected exactly 1 Feishu Wiki delivery, got %d: %+v", len(deliveries), deliveries)
	}
	got := deliveries[0]
	if got.Payload.DecisionID != rec.ID || got.Target != "feishu:wiki:wiki_node_eng_decisions" {
		t.Fatalf("unexpected Wiki delivery: %+v", got)
	}
	for _, secret := range []string{"sk-ant-secretvalue1234567890", "hub.guild.ts.net", "Private decision"} {
		if strings.Contains(got.Payload.What, secret) || strings.Contains(got.Payload.Markdown, secret) {
			t.Fatalf("OutputFilter failed to scrub %q from Wiki payload: %+v", secret, got.Payload)
		}
	}
}

// =============================================================================
// WP-202 Feature 3: P9 On-demand catch-up summary (gate.go + schema retry + D2)
// =============================================================================

func TestWP202_P9_OnDemandCatchUpSummary_GateAndSchemaRetry(t *testing.T) {
	start := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	h := newWP202Harness(t, start)
	nowMs := start.UnixMilli()

	if err := h.store.Tx(h.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_p9_shared', 'prj_core', 'shared', 'mem_alice', 'Release prep', 'running', 2, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_p9_1', 'thr_p9_shared', 1, 'mem_alice', 'c_p9_1', 'prompt', 'answered', 'Prepare beta checklist', ?)`, []any{nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_p9_priv', NULL, 'private', 'mem_alice', 'PRIVATE_P9_TEXT', 'idle', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_p9_priv', 'thr_p9_priv', 1, 'mem_alice', 'c_p9_p1', 'prompt', 'answered', 'TOP_SECRET_PRIVATE_MSG', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(h.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed P9 fixtures: %v", err)
	}

	// 1. Private thread scope is strictly refused with ErrPrivateThread.
	if _, err := h.svc.GenerateCatchUpSummary(h.ctx, reports.CatchUpSummaryInput{
		ActorID:  "mem_alice",
		ThreadID: "thr_p9_priv",
	}); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("GenerateCatchUpSummary(private thread) err = %v, want ErrPrivateThread", err)
	}

	// 2. Memory guard Warn blocks on-demand P9 run (gate.go guard!).
	h.memGuard.Set(mempressure.LevelWarn)
	if _, err := h.svc.GenerateCatchUpSummary(h.ctx, reports.CatchUpSummaryInput{
		ActorID:   "mem_bob",
		ProjectID: "prj_core",
		SinceAt:   start.Add(-6 * time.Hour),
	}); !errors.Is(err, reports.ErrMemoryGuard) {
		t.Fatalf("GenerateCatchUpSummary under memory Warn err = %v, want ErrMemoryGuard", err)
	}
	h.memGuard.Set(mempressure.LevelNormal)

	// 3. Kill switch blocks on-demand P9 run (gate.go guard!).
	h.killOn.Store(true)
	if _, err := h.svc.GenerateCatchUpSummary(h.ctx, reports.CatchUpSummaryInput{
		ActorID:   "mem_bob",
		ProjectID: "prj_core",
	}); !errors.Is(err, reports.ErrKillSwitch) {
		t.Fatalf("GenerateCatchUpSummary under kill switch err = %v, want ErrKillSwitch", err)
	}
	h.killOn.Store(false)

	// 4. First attempt returns invalid schema JSON -> retried ONCE with ValidationFeedback, succeeds on attempt 2!
	var attemptsSeen atomic.Int32
	h.runMu.Lock()
	h.runFn = func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		n := attemptsSeen.Add(1)
		// Verify zero private-thread data or actor identity entered InputJSON!
		if strings.Contains(string(req.InputJSON), "TOP_SECRET_PRIVATE_MSG") ||
			strings.Contains(string(req.InputJSON), "PRIVATE_P9_TEXT") ||
			strings.Contains(string(req.InputJSON), "mem_bob") ||
			strings.Contains(string(req.InputJSON), "mem_alice") {
			return reports.RunResult{}, errors.New("privacy/sender leak in P9 InputJSON")
		}
		if n == 1 {
			// Invalid: missing required fields (`decisions`, `blockers`, `next_steps`).
			return reports.RunResult{RawOutput: `{"summary":"partial draft","status":"in_progress"}`}, nil
		}
		if req.ValidationFeedback == "" {
			return reports.RunResult{}, errors.New("expected non-empty ValidationFeedback on schema retry")
		}
		return reports.RunResult{
			RawOutput: `{"summary":"Beta checklist is underway.","status":"in_progress","decisions":["Freeze schema"],"blockers":[],"next_steps":["Run acceptance tests"]}`,
			TokensIn:  200,
			TokensOut: 60,
			CostMicro: 4000,
			Model:     "claude-sonnet-4-6",
		}, nil
	}
	h.runMu.Unlock()

	rec, err := h.svc.GenerateCatchUpSummary(h.ctx, reports.CatchUpSummaryInput{
		ActorID:   "mem_bob",
		ProjectID: "prj_core",
		SinceAt:   start.Add(-6 * time.Hour),
	})
	if err != nil {
		t.Fatalf("GenerateCatchUpSummary: %v", err)
	}
	if rec.Attempts != 2 || rec.Structured == nil || rec.Structured.Summary != "Beta checklist is underway." {
		t.Fatalf("GenerateCatchUpSummary result = %+v, want Attempts=2 and valid CatchUpDraft", rec)
	}

	// GetCatchUpSummary reads back the persisted summary cleanly!
	fetched, err := h.svc.GetCatchUpSummary(h.ctx, "mem_bob", "project:prj_core", "2026-12-14")
	if err != nil || fetched.ReportID != rec.ReportID || fetched.Structured == nil || fetched.Structured.Summary != rec.Structured.Summary {
		t.Fatalf("GetCatchUpSummary = (%+v, %v), want %s", fetched, err, rec.ReportID)
	}
}

// =============================================================================
// WP-202 Feature 4: P11 Feedback ratings & deterministic weekly sample (excludes private!)
// =============================================================================

func TestWP202_P11_FeedbackRatingsAndWeeklySample_ExcludesPrivate(t *testing.T) {
	start := time.Date(2026, 12, 18, 16, 0, 0, 0, time.UTC) // Friday
	h := newWP202Harness(t, start)
	msgTime := start.Add(-24 * time.Hour).UnixMilli()

	if err := h.store.Tx(h.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_fb_shared', 'prj_core', 'shared', 'mem_alice', 'Shared Q&A', 'idle', 3, ?, ?)`, []any{msgTime, msgTime}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_fb_priv', NULL, 'private', 'mem_alice', 'Private Q&A', 'idle', 2, ?, ?)`, []any{msgTime, msgTime}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, model, started_at)
			  VALUES ('trn_fb_1', 'thr_fb_shared', 'mem_alice', 'Completed', 'hermes', 'claude-sonnet-4-6', ?)`, []any{msgTime}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_user_prompt', 'thr_fb_shared', 1, 'mem_alice', 'c_u1', 'prompt', 'answered', 'How does lock work?', ?)`, []any{msgTime}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, turn_id, created_at)
			  VALUES ('msg_agent_good', 'thr_fb_shared', 2, 'agent', 'c_a1', 'agent', 'posted', 'Branch locks use 60s lease and fencing tokens.', 'trn_fb_1', ?)`, []any{msgTime}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, turn_id, created_at)
			  VALUES ('msg_agent_bad', 'thr_fb_shared', 3, 'agent', 'c_a2', 'agent', 'posted', 'Use key sk-ant-secretvalue1234567890 here.', 'trn_fb_1', ?)`, []any{msgTime}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_agent_priv', 'thr_fb_priv', 1, 'agent', 'c_ap1', 'agent', 'posted', 'PRIVATE_AGENT_ANSWER_DO_NOT_SAMPLE', ?)`, []any{msgTime}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(h.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed P11 fixtures: %v", err)
	}

	// Cannot rate user prompt messages.
	if _, err := h.svc.SubmitFeedback(h.ctx, reports.SubmitFeedbackInput{
		MemberID:  "mem_alice",
		MessageID: "msg_user_prompt",
		Rating:    reports.RatingThumbsUp,
	}); !errors.Is(err, reports.ErrInvalidArgument) {
		t.Fatalf("SubmitFeedback(prompt) err = %v, want ErrInvalidArgument", err)
	}

	// Non-creator Bob cannot rate Alice's private thread message!
	if _, err := h.svc.SubmitFeedback(h.ctx, reports.SubmitFeedbackInput{
		MemberID:  "mem_bob",
		MessageID: "msg_agent_priv",
		Rating:    reports.RatingThumbsDown,
	}); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("SubmitFeedback(bob on private) err = %v, want ErrPrivateThread", err)
	}

	// Creator Alice rates her private message (persists locally for creator, NEVER enters weekly sample!).
	if _, err := h.svc.SubmitFeedback(h.ctx, reports.SubmitFeedbackInput{
		MemberID:  "mem_alice",
		MessageID: "msg_agent_priv",
		Rating:    reports.RatingThumbsDown,
		Note:      "PRIVATE_NOTE_NEVER_SAMPLE",
	}); err != nil {
		t.Fatalf("SubmitFeedback(alice on private): %v", err)
	}

	// Shared ratings: Alice thumbs-up msg_agent_good, Bob thumbs-down msg_agent_bad (with note containing secret).
	if _, err := h.svc.SubmitFeedback(h.ctx, reports.SubmitFeedbackInput{
		MemberID:  "mem_alice",
		MessageID: "msg_agent_good",
		Rating:    reports.RatingThumbsUp,
		Note:      "Clear explanation",
	}); err != nil {
		t.Fatalf("SubmitFeedback(good): %v", err)
	}
	if _, err := h.svc.SubmitFeedback(h.ctx, reports.SubmitFeedbackInput{
		MemberID:  "mem_bob",
		MessageID: "msg_agent_bad",
		Rating:    reports.RatingThumbsDown,
		Note:      "Hallucinated flag on hub.guild.ts.net",
	}); err != nil {
		t.Fatalf("SubmitFeedback(bad): %v", err)
	}

	// Deterministic weekly quality sample: excludes private thread, prioritizes thumbs-down first, scrubs secrets!
	sample1, err := h.svc.WeeklyFeedbackSample(h.ctx, reports.WeeklyFeedbackSampleInput{AsOf: start, Limit: 10})
	if err != nil {
		t.Fatalf("WeeklyFeedbackSample(1): %v", err)
	}
	sample2, err := h.svc.WeeklyFeedbackSample(h.ctx, reports.WeeklyFeedbackSampleInput{AsOf: start, Limit: 10})
	if err != nil {
		t.Fatalf("WeeklyFeedbackSample(2): %v", err)
	}
	if !slices.Equal(sample1.Samples, sample2.Samples) {
		t.Fatalf("WeeklyFeedbackSample is not deterministic: %+v vs %+v", sample1.Samples, sample2.Samples)
	}
	if sample1.TotalCount != 2 || sample1.ThumbsUpCount != 1 || sample1.ThumbsDownCount != 1 || len(sample1.Samples) != 2 {
		t.Fatalf("WeeklyFeedbackSample counts = %+v, want total=2 up=1 down=1 (private excluded!)", sample1)
	}
	if sample1.Samples[0].MessageID != "msg_agent_bad" || sample1.Samples[0].Rating != reports.RatingThumbsDown {
		t.Fatalf("expected thumbs-down sample prioritized first, got %+v", sample1.Samples)
	}
	rawSample, _ := json.Marshal(sample1)
	for _, forbidden := range []string{"PRIVATE_AGENT_ANSWER_DO_NOT_SAMPLE", "PRIVATE_NOTE_NEVER_SAMPLE", "msg_agent_priv", "sk-ant-secretvalue1234567890", "hub.guild.ts.net"} {
		if strings.Contains(string(rawSample), forbidden) {
			t.Fatalf("WeeklyFeedbackSample leaked %q: %s", forbidden, string(rawSample))
		}
	}
}

// =============================================================================
// WP-202 Feature 5: P15 Focus status / notification hold (passes P0 critical!)
// =============================================================================

func TestWP202_P15_FocusStatus_HoldsNonCritical_LetsP0CriticalThrough(t *testing.T) {
	start := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	h := newWP202Harness(t, start)

	focusUntil := start.Add(2 * time.Hour)
	st, err := h.svc.SetFocusUntil(h.ctx, "mem_alice", focusUntil)
	if err != nil {
		t.Fatalf("SetFocusUntil: %v", err)
	}
	if !st.Active || st.FocusUntil == nil || *st.FocusUntil != focusUntil.UnixMilli() {
		t.Fatalf("SetFocusUntil status = %+v, want active until %d", st, focusUntil.UnixMilli())
	}

	// 1. Non-critical notification IS held until focus_until!
	held, heldUntil, err := h.svc.IsNotificationHeld(h.ctx, "mem_alice", start.Add(10*time.Minute), false)
	if err != nil || !held || heldUntil != focusUntil.UnixMilli() {
		t.Fatalf("IsNotificationHeld(non-critical) = (%v, %d, %v), want (true, %d, nil)", held, heldUntil, err, focusUntil.UnixMilli())
	}
	nonCrit, err := h.svc.QueueNotificationWithFocus(h.ctx, reports.FocusNotificationInput{
		MemberID:   "mem_alice",
		Kind:       "tag",
		Ref:        "thr_1:msg_5",
		IsCritical: false,
		At:         start.Add(10 * time.Minute),
	})
	if err != nil || nonCrit.State != "held" || nonCrit.HeldUntil == nil || *nonCrit.HeldUntil != focusUntil.UnixMilli() {
		t.Fatalf("QueueNotificationWithFocus(non-critical) = (%+v, %v), want state=held", nonCrit, err)
	}

	// 2. P0 / CRITICAL alert MUST ALWAYS bypass focus hold!
	critHeld, critUntil, err := h.svc.IsNotificationHeld(h.ctx, "mem_alice", start.Add(10*time.Minute), true)
	if err != nil || critHeld || critUntil != 0 {
		t.Fatalf("IsNotificationHeld(critical P0) = (%v, %d, %v), want (false, 0, nil) — P0 MUST pass through!", critHeld, critUntil, err)
	}
	critNotif, err := h.svc.QueueNotificationWithFocus(h.ctx, reports.FocusNotificationInput{
		MemberID:   "mem_alice",
		Kind:       "alert_routed",
		Ref:        "alr_p0_disk_95",
		IsCritical: true,
		At:         start.Add(10 * time.Minute),
	})
	if err != nil || critNotif.State != "unread" || critNotif.HeldUntil != nil {
		t.Fatalf("QueueNotificationWithFocus(critical P0) = (%+v, %v), want state=unread immediately!", critNotif, err)
	}

	// 3. Clearing focus immediately releases held notifications back to unread!
	cleared, err := h.svc.ClearFocus(h.ctx, "mem_alice")
	if err != nil || cleared.Active || cleared.FocusUntil != nil || cleared.ReleasedNotifications != 1 {
		t.Fatalf("ClearFocus = (%+v, %v), want Active=false ReleasedNotifications=1", cleared, err)
	}
	heldAfterClear, _, err := h.svc.IsNotificationHeld(h.ctx, "mem_alice", start.Add(15*time.Minute), false)
	if err != nil || heldAfterClear {
		t.Fatalf("IsNotificationHeld after ClearFocus = (%v, %v), want false", heldAfterClear, err)
	}

	// 4. Time-based expiry also releases held notifications cleanly!
	shortUntil := start.Add(30 * time.Minute)
	if _, err := h.svc.SetFocusUntil(h.ctx, "mem_alice", shortUntil); err != nil {
		t.Fatalf("SetFocusUntil(30m): %v", err)
	}
	if _, err := h.svc.QueueNotificationWithFocus(h.ctx, reports.FocusNotificationInput{
		MemberID:   "mem_alice",
		Kind:       "job_ended",
		Ref:        "job_99",
		IsCritical: false,
		At:         start.Add(5 * time.Minute),
	}); err != nil {
		t.Fatalf("QueueNotificationWithFocus(job_ended): %v", err)
	}
	h.clock.Advance(31 * time.Minute)
	released, err := h.svc.ReleaseExpiredHeldNotifications(h.ctx, h.clock.Now())
	if err != nil || released != 1 {
		t.Fatalf("ReleaseExpiredHeldNotifications = (%d, %v), want 1", released, err)
	}

	// Verify hash-chained audit log integrity across all P15 operations.
	if vres, err := audit.Verify(h.ctx, h.store); err != nil || !vres.OK {
		t.Fatalf("audit.Verify = (%+v, %v), want OK", vres, err)
	}
}
