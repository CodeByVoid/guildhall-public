package automation_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/automation"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type fakeHermesRunner struct {
	mu       sync.Mutex
	calls    []automation.HermesRunRequest
	costPer  int64
	tokensIn int64
	tokOut   int64
	outputFn func(ctx context.Context, req automation.HermesRunRequest) (string, error)
}

func (f *fakeHermesRunner) RunStep(ctx context.Context, req automation.HermesRunRequest) (automation.HermesRunResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	cost := f.costPer
	ti := f.tokensIn
	to := f.tokOut
	fn := f.outputFn
	f.mu.Unlock()

	if ti == 0 {
		ti = 120
	}
	if to == 0 {
		to = 80
	}
	out := "hermes-ok:" + req.StepID
	if fn != nil {
		var err error
		out, err = fn(ctx, req)
		if err != nil {
			return automation.HermesRunResult{
				Model:     "hermes-test",
				TokensIn:  ti,
				TokensOut: to,
				CostMicro: cost,
			}, err
		}
	}
	return automation.HermesRunResult{
		Output:      out,
		HermesRunID: "hrm_" + req.StepID,
		Model:       "hermes-test",
		TokensIn:    ti,
		TokensOut:   to,
		CostMicro:   cost,
	}, nil
}

func (f *fakeHermesRunner) snapshotCalls() []automation.HermesRunRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]automation.HermesRunRequest(nil), f.calls...)
}

type fakeSideEffects struct {
	mu    sync.Mutex
	calls []automation.SideEffectRequest
}

func (f *fakeSideEffects) ExecuteSideEffect(_ context.Context, req automation.SideEffectRequest) (automation.SideEffectResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	return automation.SideEffectResult{
		ExternalRef: "ext_" + req.StepID,
		Summary:     "executed " + req.Kind,
	}, nil
}

type testEnv struct {
	ctx     context.Context
	dir     string
	clk     *testkit.FakeClock
	st      *store.Store
	alog    *audit.Log
	pol     *policy.Engine
	reg     *settings.Registry
	led     *ledger.Service
	alSvc   *alerts.Service
	bq      *buildq.Queue
	sched   *scheduler.Scheduler
	hermes  *fakeHermesRunner
	sfx     *fakeSideEffects
	svc     *automation.Service
	orgID   string
	projID  string
	proj2ID string
	deptID  string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(dir, "guild.db"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	reg, err := settings.New(st, settings.Options{
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(alog),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Audit:  alerts.NewAuditLogSink(alog),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	bq, err := buildq.New(ctx, buildq.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		LogDir: filepath.Join(dir, "buildlogs"),
	}, buildq.Deps{
		Store: st,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })

	sched, err := scheduler.New(scheduler.Config{
		Store:    st,
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
		Clock:    scheduler.NewFakeClock(clk.Now()),
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	hermes := &fakeHermesRunner{}
	sfx := &fakeSideEffects{}

	var autoSvc *automation.Service
	led, err := ledger.New(st, reg, ledger.Options{
		AuditLog: alog,
		Now:      clk.Now,
		OnKillSwitchChanged: func(cbCtx context.Context, ks ledger.KillSwitchStatus) {
			if autoSvc != nil {
				autoSvc.OnKillSwitchChanged(cbCtx, ks)
			}
		},
	})
	if err != nil {
		t.Fatalf("ledger.New: %v", err)
	}

	autoSvc, err = automation.New(st, automation.Config{
		Location: time.UTC,
	}, automation.Deps{
		Policy:      automation.NewPolicyAuthorizer(pol),
		Audit:       automation.NewAuditLogSink(alog),
		Alerts:      automation.NewAlertsServiceRaiser(alSvc),
		KillSwitch:  automation.NewLedgerKillSwitchAdapter(led),
		Hermes:      hermes,
		BuildQueue:  automation.NewBuildQueueAdapter(bq),
		SideEffects: sfx,
		Scheduler:   automation.NewSchedulerAdapter(sched),
		Usage:       led,
		Budgets:     led,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("automation.New: %v", err)
	}

	e := &testEnv{
		ctx:     ctx,
		dir:     dir,
		clk:     clk,
		st:      st,
		alog:    alog,
		pol:     pol,
		reg:     reg,
		led:     led,
		alSvc:   alSvc,
		bq:      bq,
		sched:   sched,
		hermes:  hermes,
		sfx:     sfx,
		svc:     autoSvc,
		orgID:   "org_test",
		projID:  "prj_alpha",
		proj2ID: "prj_beta",
		deptID:  "dept_eng",
	}

	// Seed org, projects, and members with roles.
	nowMs := clk.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'Guild Org', 'company', ?)`, []any{e.orgID, nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'Alpha', 'dev', 'hermes', ?)`, []any{e.projID, e.orgID, nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'Beta', 'dev', 'hermes', ?)`, []any{e.proj2ID, e.orgID, nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_owner', 'ou_owner', 'Owner', 'en', 'active', ?)`, []any{e.deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_admin', 'ou_admin', 'Admin', 'en', 'active', ?)`, []any{e.deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_dlead', 'ou_dlead', 'Dept Lead', 'en', 'active', ?)`, []any{e.deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_builder', 'ou_builder', 'Builder Alice', 'en', 'active', ?)`, []any{e.deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_member', 'ou_member', 'Plain Member', 'en', 'active', ?)`, []any{e.deptID}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'member', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dlead', 'dept_lead', 'department:dept_eng', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dlead', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_builder', 'builder', 'project:prj_alpha', 'mem_dlead', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_builder', 'builder', 'project:prj_beta', 'mem_dlead', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_builder', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_member', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_dlead')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_builder')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_member')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_beta', 'mem_builder')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	return e
}

func TestCronAndScheduleNextRun(t *testing.T) {
	base := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC) // Sunday
	cases := []struct {
		name string
		tr   automation.TriggerSpec
		want time.Time
	}{
		{
			name: "every 15 minutes cron",
			tr:   automation.TriggerSpec{Kind: automation.TriggerSchedule, Cron: "*/15 * * * *"},
			want: time.Date(2026, 12, 13, 9, 15, 0, 0, time.UTC),
		},
		{
			name: "workdays 08:30 skips Sunday to Monday",
			tr:   automation.TriggerSpec{Kind: automation.TriggerSchedule, Cron: "30 8 * * 1-5"},
			want: time.Date(2026, 12, 14, 8, 30, 0, 0, time.UTC),
		},
		{
			name: "interval 300s",
			tr:   automation.TriggerSpec{Kind: automation.TriggerSchedule, Cadence: "interval", IntervalSeconds: 300},
			want: time.Date(2026, 12, 13, 9, 5, 0, 0, time.UTC),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := automation.ValidateTriggerSpec(tc.tr); err != nil {
				t.Fatalf("ValidateTriggerSpec: %v", err)
			}
			gotMs, err := automation.NextRunAfter(automation.Definition{
				Triggers: []automation.TriggerSpec{tc.tr},
				Steps:    []automation.StepSpec{{ID: "s1", Kind: automation.StepKindHermes, Prompt: "hi"}},
			}, base, time.UTC)
			if err != nil {
				t.Fatalf("NextRunAfter: %v", err)
			}
			if gotMs == nil || *gotMs != tc.want.UnixMilli() {
				t.Fatalf("NextRunAfter = %v, want %d (%v)", gotMs, tc.want.UnixMilli(), tc.want)
			}
		})
	}
}

func TestLifecycleStateMachineOptimisticLockAndAutonomyRBAC(t *testing.T) {
	e := newTestEnv(t)

	defJSON := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"s1","name":"Analyze","kind":"hermes","prompt":"Summarize open tasks"}]}`

	// Plain member (no builder role) is denied SaveDraft.
	_, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:        "mem_member",
		ProjectID:      e.projID,
		Name:           "Denied",
		Autonomy:       "L0",
		DefinitionJSON: defJSON,
	})
	if !errors.Is(err, automation.ErrRoleDenied) {
		t.Fatalf("expected ErrRoleDenied for plain member, got %v", err)
	}

	// Builder saves L0 draft (v1, state=draft, budget_cap_micro=nil Unlimited).
	draft, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:        "mem_builder",
		IdempotencyKey: "idem-save-1",
		ProjectID:      e.projID,
		Name:           "Daily Summary",
		Autonomy:       "L0",
		DefinitionJSON: defJSON,
	})
	if err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	if draft.State != automation.StateDraft || draft.Version != 1 || draft.BudgetCapMicro != nil || draft.BudgetLabel() != "Unlimited" {
		t.Fatalf("unexpected draft: %+v", draft)
	}

	// Direct Draft -> Publish without TestRun MUST fail with test_required!
	_, err = e.svc.Publish(e.ctx, automation.PublishInput{
		ActorID:         "mem_builder",
		ID:              draft.ID,
		ExpectedVersion: draft.Version,
	})
	if !errors.Is(err, automation.ErrTestRequired) {
		t.Fatalf("expected ErrTestRequired before TestRun, got %v", err)
	}

	// Stale expected_version fails with aborted/version_conflict!
	_, err = e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:         "mem_builder",
		ID:              draft.ID,
		Name:            "Daily Summary v2",
		Autonomy:        "L0",
		DefinitionJSON:  defJSON,
		ExpectedVersion: 99,
	})
	if !errors.Is(err, automation.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}

	// TestRun transitions Draft -> Testing and succeeds.
	tr, err := e.svc.TestRun(e.ctx, automation.TestRunInput{
		ActorID: "mem_builder",
		ID:      draft.ID,
	})
	if err != nil {
		t.Fatalf("TestRun: %v", err)
	}
	if !tr.Test || tr.State != automation.RunStateCompleted {
		t.Fatalf("unexpected test run: %+v", tr)
	}
	cur, _, err := e.svc.GetAutomation(e.ctx, "mem_builder", draft.ID)
	if err != nil {
		t.Fatalf("GetAutomation: %v", err)
	}
	if cur.State != automation.StateTesting {
		t.Fatalf("expected state testing, got %q", cur.State)
	}

	// Publish L0 transitions Testing -> Active directly for builder.
	pub, err := e.svc.Publish(e.ctx, automation.PublishInput{
		ActorID:         "mem_builder",
		ID:              draft.ID,
		ExpectedVersion: cur.Version,
	})
	if err != nil {
		t.Fatalf("Publish L0: %v", err)
	}
	if pub.State != automation.StateActive {
		t.Fatalf("expected state active, got %q", pub.State)
	}

	// Pause (Active -> Paused) and Resume (Paused -> Active).
	paused, err := e.svc.Pause(e.ctx, automation.PauseInput{ActorID: "mem_builder", ID: pub.ID})
	if err != nil || paused.State != automation.StatePaused {
		t.Fatalf("Pause failed: %+v err=%v", paused, err)
	}
	resumed, err := e.svc.Resume(e.ctx, automation.ResumeInput{ActorID: "mem_builder", ID: pub.ID})
	if err != nil || resumed.State != automation.StateActive {
		t.Fatalf("Resume failed: %+v err=%v", resumed, err)
	}

	// L2 automation published by builder enters AwaitingApproval until dept_lead approves!
	l2Def := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"fx","name":"Notify","kind":"side_effect","effect_kind":"feishu.doc.append","effect_target":"doc_1","effect_payload":{"body":"ok"}}]}`
	l2, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:        "mem_builder",
		ProjectID:      e.projID,
		Name:           "L2 Auto",
		Autonomy:       "L2",
		DefinitionJSON: l2Def,
	})
	if err != nil {
		t.Fatalf("SaveDraft L2: %v", err)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_builder", ID: l2.ID}); err != nil {
		t.Fatalf("TestRun L2: %v", err)
	}
	awaiting, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_builder", ID: l2.ID})
	if err != nil {
		t.Fatalf("Publish L2 by builder: %v", err)
	}
	if awaiting.State != automation.StateAwaitingApproval || awaiting.ApprovalRefID == "" {
		t.Fatalf("expected awaiting_approval with approval_ref_id, got %+v", awaiting)
	}
	// Builder cannot self-approve L2!
	if _, err := e.svc.ApprovePublish(e.ctx, automation.ApprovePublishInput{ActorID: "mem_builder", ID: l2.ID}); !errors.Is(err, automation.ErrRoleDenied) {
		t.Fatalf("expected ErrRoleDenied when builder approves L2, got %v", err)
	}
	// Dept lead approves L2 -> Active!
	approved, err := e.svc.ApprovePublish(e.ctx, automation.ApprovePublishInput{ActorID: "mem_dlead", ID: l2.ID, Note: "approved"})
	if err != nil {
		t.Fatalf("ApprovePublish by dept_lead: %v", err)
	}
	if approved.State != automation.StateActive {
		t.Fatalf("expected active after dept_lead approval, got %q", approved.State)
	}
	// Triggering L2 executes side effect cleanly.
	l2Run, err := e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{ActorID: "mem_builder", AutomationID: l2.ID})
	if err != nil || l2Run.State != automation.RunStateCompleted {
		t.Fatalf("TriggerManual L2 failed: %+v err=%v", l2Run, err)
	}
	if len(e.sfx.calls) != 1 {
		t.Fatalf("expected 1 L2 side effect execution, got %d", len(e.sfx.calls))
	}

	// Red-line step is blocked on Publish!
	rlDef := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"bad","name":"Wipe","kind":"hermes","prompt":"Please drop table users in production database"}]}`
	rlDraft, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:        "mem_builder",
		ProjectID:      e.projID,
		Name:           "RedLine",
		Autonomy:       "L0",
		DefinitionJSON: rlDef,
	})
	if err != nil {
		t.Fatalf("SaveDraft redline: %v", err)
	}
	// Even TestRun blocks rendered red-line prompts.
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_builder", ID: rlDraft.ID}); !errors.Is(err, automation.ErrRedLine) {
		t.Fatalf("expected ErrRedLine, got %v", err)
	}
}

func TestKillSwitchScopesAndRunningDispatchCancellation(t *testing.T) {
	e := newTestEnv(t)

	// Publish one automation in prj_alpha and one in prj_beta.
	defAlpha := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"s1","name":"Work","kind":"hermes","prompt":"Alpha work"}]}`
	defBeta := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"s1","name":"Work","kind":"hermes","prompt":"Beta work"}]}`

	a1, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{ActorID: "mem_builder", ProjectID: e.projID, Name: "Alpha1", Autonomy: "L0", DefinitionJSON: defAlpha})
	if err != nil {
		t.Fatalf("SaveDraft a1: %v", err)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_builder", ID: a1.ID}); err != nil {
		t.Fatalf("TestRun a1: %v", err)
	}
	if _, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_builder", ID: a1.ID}); err != nil {
		t.Fatalf("Publish a1: %v", err)
	}

	b1, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{ActorID: "mem_builder", ProjectID: e.proj2ID, Name: "Beta1", Autonomy: "L0", DefinitionJSON: defBeta})
	if err != nil {
		t.Fatalf("SaveDraft b1: %v", err)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_builder", ID: b1.ID}); err != nil {
		t.Fatalf("TestRun b1: %v", err)
	}
	if _, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_builder", ID: b1.ID}); err != nil {
		t.Fatalf("Publish b1: %v", err)
	}

	// Activate project-scoped kill switch for prj_alpha only!
	if _, err := e.led.SetKillSwitch(e.ctx, ledger.SetKillSwitchInput{
		ActorID: "mem_admin",
		Roles:   []identity.RoleGrant{{Role: identity.RoleAdmin, Scope: identity.ScopeAll}},
		On:      true,
		Scope:   "project:prj_alpha",
		Reason:  "incident in alpha",
	}); err != nil {
		t.Fatalf("SetKillSwitch project: %v", err)
	}

	// Alpha1 must be paused; Beta1 stays active and executes!
	gotA, _, _ := e.svc.GetAutomation(e.ctx, "mem_builder", a1.ID)
	gotB, _, _ := e.svc.GetAutomation(e.ctx, "mem_builder", b1.ID)
	if gotA.State != automation.StatePaused || !gotA.PausedByKillSwitch {
		t.Fatalf("expected alpha1 paused by kill switch, got state=%q ks=%v", gotA.State, gotA.PausedByKillSwitch)
	}
	if gotB.State != automation.StateActive {
		t.Fatalf("expected beta1 still active, got %q", gotB.State)
	}
	if _, err := e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{ActorID: "mem_builder", AutomationID: b1.ID}); err != nil {
		t.Fatalf("expected beta1 to run while alpha kill-switched, got %v", err)
	}

	// Release project kill switch -> alpha1 resumes automatically!
	if _, err := e.led.SetKillSwitch(e.ctx, ledger.SetKillSwitchInput{
		ActorID: "mem_admin",
		Roles:   []identity.RoleGrant{{Role: identity.RoleAdmin, Scope: identity.ScopeAll}},
		On:      false,
	}); err != nil {
		t.Fatalf("release project kill switch: %v", err)
	}
	gotA, _, _ = e.svc.GetAutomation(e.ctx, "mem_builder", a1.ID)
	if gotA.State != automation.StateActive {
		t.Fatalf("expected alpha1 resumed after kill switch off, got %q", gotA.State)
	}

	// Automation-scoped kill switch cancels an IN-FLIGHT running step immediately!
	startedCh := make(chan struct{})
	e.hermes.outputFn = func(ctx context.Context, _ automation.HermesRunRequest) (string, error) {
		close(startedCh)
		<-ctx.Done()
		return "", ctx.Err()
	}

	doneCh := make(chan error, 1)
	go func() {
		_, rerr := e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{ActorID: "mem_builder", AutomationID: a1.ID})
		doneCh <- rerr
	}()

	<-startedCh
	if err := e.svc.SetAutomationKillSwitch(e.ctx, "mem_admin", a1.ID, true, "stop runaway"); err != nil {
		t.Fatalf("SetAutomationKillSwitch on: %v", err)
	}
	select {
	case rerr := <-doneCh:
		if !errors.Is(rerr, automation.ErrKillSwitch) {
			t.Fatalf("expected in-flight run to stop with ErrKillSwitch, got %v", rerr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for kill switch to cancel running automation")
	}

	// Beta1 is unaffected; releasing automation kill switch resumes alpha1.
	e.hermes.outputFn = nil
	if err := e.svc.SetAutomationKillSwitch(e.ctx, "mem_admin", a1.ID, false, "cleared"); err != nil {
		t.Fatalf("SetAutomationKillSwitch off: %v", err)
	}
	gotA, _, _ = e.svc.GetAutomation(e.ctx, "mem_builder", a1.ID)
	if gotA.State != automation.StateActive {
		t.Fatalf("expected alpha1 resumed after automation kill switch released, got %q", gotA.State)
	}
}

func TestUnlimitedBudgetsAndExplicitCap(t *testing.T) {
	e := newTestEnv(t)
	e.hermes.costPer = 500_000 // $0.50 per run

	defJSON := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"s1","name":"Run","kind":"hermes","prompt":"Do work"}]}`
	aut, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:        "mem_builder",
		ProjectID:      e.projID,
		Name:           "Unlimited Auto",
		Autonomy:       "L0",
		DefinitionJSON: defJSON,
	})
	if err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	if aut.BudgetCapMicro != nil {
		t.Fatalf("expected nil (Unlimited) default budget cap, got %v", *aut.BudgetCapMicro)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_builder", ID: aut.ID}); err != nil {
		t.Fatalf("TestRun: %v", err)
	}
	if _, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_builder", ID: aut.ID}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	// Run 5 times with high spend ($2.50+): MUST succeed with ZERO budget warnings and ZERO alerts!
	for i := 0; i < 5; i++ {
		run, err := e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{
			ActorID:      "mem_builder",
			AutomationID: aut.ID,
		})
		if err != nil {
			t.Fatalf("unlimited run %d failed: %v", i, err)
		}
		if len(run.BudgetWarnings) != 0 {
			t.Fatalf("expected zero budget warnings on Unlimited automation, got %v", run.BudgetWarnings)
		}
	}

	// Now explicitly set a budget cap below cumulative spend -> stops with resource_exhausted/budget_cap!
	capVal := int64(1_000_000)
	capped, err := e.svc.SetBudgetCap(e.ctx, "mem_admin", aut.ID, &capVal)
	if err != nil {
		t.Fatalf("SetBudgetCap: %v", err)
	}
	if capped.BudgetCapMicro == nil || *capped.BudgetCapMicro != capVal {
		t.Fatalf("expected budget cap %d, got %v", capVal, capped.BudgetCapMicro)
	}
	_, err = e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{
		ActorID:      "mem_builder",
		AutomationID: aut.ID,
	})
	if !errors.Is(err, automation.ErrBudgetCap) {
		t.Fatalf("expected ErrBudgetCap after cap reached, got %v", err)
	}

	// Clearing budget cap back to nil (Unlimited) resumes execution with zero warnings!
	if _, err := e.svc.SetBudgetCap(e.ctx, "mem_admin", aut.ID, nil); err != nil {
		t.Fatalf("clear budget cap: %v", err)
	}
	run, err := e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{
		ActorID:      "mem_builder",
		AutomationID: aut.ID,
	})
	if err != nil || len(run.BudgetWarnings) != 0 {
		t.Fatalf("expected clean unlimited run after clearing cap, run=%+v err=%v", run, err)
	}
}

func TestP8MeetingNotesProposalsRequireHumanConfirmationAndRejectPrivateThreads(t *testing.T) {
	e := newTestEnv(t)

	// Seed a private thread to prove D2 rejection.
	nowMs := e.clk.Now().UTC().UnixMilli()
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(e.ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			VALUES ('thr_priv_1', NULL, 'private', 'mem_builder', 'Private Scratch', 'open', 0, ?, ?)`, nowMs, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed private thread: %v", err)
	}

	// Ingesting from a private thread MUST be refused with permission_denied/private_thread!
	if _, err := e.svc.IngestMeetingNotes(e.ctx, automation.IngestMeetingNotesInput{
		ProjectID:      e.projID,
		Title:          "Private Leak Attempt",
		SourceThreadID: "thr_priv_1",
		NotesText:      "- TODO: secret item",
		TriggeredBy:    "mem_builder",
	}); !errors.Is(err, automation.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for private thread source, got %v", err)
	}

	// Configure Hermes reporter to return structured JSON proposals.
	e.hermes.outputFn = func(_ context.Context, req automation.HermesRunRequest) (string, error) {
		// Verify sender identity is never leaked into Hermes prompt!
		if strings.Contains(req.Prompt, "mem_builder") || strings.Contains(req.SystemContext, "mem_builder") {
			t.Errorf("sender identity leaked into Hermes prompt/system context")
		}
		payload, _ := json.Marshal(map[string]any{
			"proposals": []map[string]any{
				{"kind": "backlog_item", "title": "Implement OAuth refresh", "description": "Add token rotation", "priority": "P1"},
				{"kind": "thread", "title": "Architecture follow-up", "description": "Discuss storage layout"},
				{"kind": "decision", "title": "Use SQLite WAL", "description": "Agreed in weekly sync"},
			},
		})
		return string(payload), nil
	}

	batch, err := e.svc.IngestMeetingNotes(e.ctx, automation.IngestMeetingNotesInput{
		ProjectID:   e.projID,
		Title:       "Weekly Sync",
		SourceRef:   "min_feishu_001",
		NotesText:   "Discussed OAuth refresh, storage layout, and SQLite WAL.",
		TriggeredBy: "mem_builder",
	})
	if err != nil {
		t.Fatalf("IngestMeetingNotes: %v", err)
	}
	if len(batch.Proposals) != 3 {
		t.Fatalf("expected 3 pending proposals, got %d", len(batch.Proposals))
	}
	for _, p := range batch.Proposals {
		if p.State != automation.ProposalStatePending || p.AppliedRef != "" {
			t.Fatalf("expected pending unapplied proposal, got %+v", p)
		}
	}

	// Verify ZERO backlog_item rows were auto-created before human confirmation!
	var bklCount int
	_ = e.st.Read(e.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM backlog_item WHERE project_id = ?`, e.projID).Scan(&bklCount)
	})
	if bklCount != 0 {
		t.Fatalf("expected 0 backlog items before person approval, got %d", bklCount)
	}

	// Synthetic/agent actors CANNOT approve P8 proposals!
	for _, fakeActor := range []string{"", "system", "hermes", "agent", "feishu_minutes"} {
		if _, _, err := e.svc.ReviewMeetingProposal(e.ctx, automation.ReviewMeetingProposalInput{
			ActorID:    fakeActor,
			BatchID:    batch.ID,
			ProposalID: batch.Proposals[0].ID,
			Approve:    true,
		}); !errors.Is(err, automation.ErrRoleDenied) {
			t.Fatalf("expected ErrRoleDenied for non-human actor %q, got %v", fakeActor, err)
		}
	}

	// Real person approves proposal 0 (backlog_item) and rejects proposal 1 (thread).
	updatedBatch, prop0, err := e.svc.ReviewMeetingProposal(e.ctx, automation.ReviewMeetingProposalInput{
		ActorID:     "mem_builder",
		BatchID:     batch.ID,
		ProposalID:  batch.Proposals[0].ID,
		Approve:     true,
		EditedTitle: "Implement OAuth refresh (confirmed)",
		Note:        "looks good",
	})
	if err != nil {
		t.Fatalf("ReviewMeetingProposal approve: %v", err)
	}
	if prop0.State != automation.ProposalStateApplied || prop0.AppliedRef == "" {
		t.Fatalf("expected applied backlog proposal, got %+v", prop0)
	}
	if updatedBatch.State != automation.MeetingBatchStatePartiallyApplied {
		t.Fatalf("expected partially_applied batch state, got %q", updatedBatch.State)
	}

	_, prop1, err := e.svc.ReviewMeetingProposal(e.ctx, automation.ReviewMeetingProposalInput{
		ActorID:    "mem_builder",
		BatchID:    batch.ID,
		ProposalID: batch.Proposals[1].ID,
		Approve:    false,
		Note:       "not needed",
	})
	if err != nil || prop1.State != automation.ProposalStateRejected {
		t.Fatalf("ReviewMeetingProposal reject failed: %+v err=%v", prop1, err)
	}

	// Approving proposal 2 (decision) finishes the batch -> applied!
	finalBatch, prop2, err := e.svc.ReviewMeetingProposal(e.ctx, automation.ReviewMeetingProposalInput{
		ActorID:    "mem_builder",
		BatchID:    batch.ID,
		ProposalID: batch.Proposals[2].ID,
		Approve:    true,
	})
	if err != nil || prop2.State != automation.ProposalStateApplied || finalBatch.State != automation.MeetingBatchStateApplied {
		t.Fatalf("ReviewMeetingProposal final failed: prop=%+v batch=%+v err=%v", prop2, finalBatch, err)
	}
}

func TestUnpublishedDraftPromotionIdempotencyAndL0L1L3Autonomy(t *testing.T) {
	e := newTestEnv(t)

	// 1. L0 side_effect stays draft_only (never invokes SideEffectExecutor).
	l0Def := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"fx","name":"Post","kind":"side_effect","effect_kind":"feishu.doc.append","effect_target":"doc_l0","effect_payload":{"body":"hello"}}]}`
	aut, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:        "mem_builder",
		IdempotencyKey: "idem-l0-create",
		ProjectID:      e.projID,
		Name:           "L0 Draft Only",
		Autonomy:       "L0",
		DefinitionJSON: l0Def,
	})
	if err != nil {
		t.Fatalf("SaveDraft L0: %v", err)
	}
	// Repeating SaveDraft with the same idempotency_key returns the exact same automation ID & version.
	autDup, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:        "mem_builder",
		IdempotencyKey: "idem-l0-create",
		ProjectID:      e.projID,
		Name:           "L0 Draft Only",
		Autonomy:       "L0",
		DefinitionJSON: l0Def,
	})
	if err != nil || autDup.ID != aut.ID || autDup.Version != aut.Version {
		t.Fatalf("idempotent SaveDraft mismatch: orig=%+v dup=%+v err=%v", aut, autDup, err)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_builder", ID: aut.ID}); err != nil {
		t.Fatalf("TestRun L0: %v", err)
	}
	pub, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_builder", ID: aut.ID, ExpectedVersion: aut.Version})
	if err != nil {
		t.Fatalf("Publish L0: %v", err)
	}
	runL0, err := e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{ActorID: "mem_builder", AutomationID: pub.ID})
	if err != nil || runL0.State != automation.RunStateCompleted || len(runL0.Steps) != 1 || runL0.Steps[0].State != "draft_only" {
		t.Fatalf("expected L0 side_effect to be draft_only, got %+v err=%v", runL0, err)
	}
	if len(e.sfx.calls) != 0 {
		t.Fatalf("L0 must NEVER invoke SideEffectExecutor, got %d calls", len(e.sfx.calls))
	}

	// 2. Editing an already-Active automation saves an unpublished draft alongside live definition.
	v2Def := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"s1","name":"V2","kind":"hermes","prompt":"Updated v2 prompt"}]}`
	draftV2, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{
		ActorID:         "mem_builder",
		ID:              pub.ID,
		Name:            "L0 Updated V2",
		Autonomy:        "L0",
		DefinitionJSON:  v2Def,
		ExpectedVersion: pub.Version,
	})
	if err != nil {
		t.Fatalf("SaveDraft on active automation: %v", err)
	}
	live, unpubDraft, err := e.svc.GetAutomation(e.ctx, "mem_builder", pub.ID)
	if err != nil {
		t.Fatalf("GetAutomation: %v", err)
	}
	if live.State != automation.StateActive || live.Name != "L0 Draft Only" || unpubDraft == nil || unpubDraft.Name != "L0 Updated V2" {
		t.Fatalf("expected live active + unpublished draft, got live=%+v draft=%+v", live, unpubDraft)
	}
	// Publishing before TestRun on unpublished draft must fail with ErrTestRequired.
	if _, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_builder", ID: pub.ID, ExpectedVersion: draftV2.Version}); !errors.Is(err, automation.ErrTestRequired) {
		t.Fatalf("expected ErrTestRequired before testing unpublished draft, got %v", err)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_builder", ID: pub.ID}); err != nil {
		t.Fatalf("TestRun unpublished draft: %v", err)
	}
	promoted, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_builder", ID: pub.ID, ExpectedVersion: draftV2.Version})
	if err != nil || promoted.Name != "L0 Updated V2" || promoted.Draft != nil {
		t.Fatalf("expected promoted v2 draft with Draft=nil, got %+v err=%v", promoted, err)
	}

	// 3. L1 side_effect creates pending approval_ref and pauses run in awaiting_approval.
	l1Def := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"fx1","name":"L1 Effect","kind":"side_effect","effect_kind":"feishu.doc.append","effect_target":"doc_l1","effect_payload":{"note":"pending"}}]}`
	l1, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{ActorID: "mem_dlead", ProjectID: e.projID, Name: "L1 Gated", Autonomy: "L1", DefinitionJSON: l1Def})
	if err != nil {
		t.Fatalf("SaveDraft L1: %v", err)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_dlead", ID: l1.ID}); err != nil {
		t.Fatalf("TestRun L1: %v", err)
	}
	// Dept lead holds automation.approve_l0_l2 so publishes L1 directly to Active!
	l1Pub, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_dlead", ID: l1.ID})
	if err != nil || l1Pub.State != automation.StateActive {
		t.Fatalf("expected dept_lead to publish L1 directly, got %+v err=%v", l1Pub, err)
	}
	l1Run, err := e.svc.TriggerManual(e.ctx, automation.ManualTriggerInput{ActorID: "mem_dlead", AutomationID: l1.ID})
	if err != nil || l1Run.State != automation.RunStateAwaitingApproval || len(l1Run.Steps) != 1 || l1Run.Steps[0].ApprovalRefID == "" {
		t.Fatalf("expected L1 side_effect run awaiting_approval with approval_ref, got %+v err=%v", l1Run, err)
	}
	if len(e.sfx.calls) != 0 {
		t.Fatalf("L1 side_effect must not execute without approval, got %d calls", len(e.sfx.calls))
	}

	// 4. L3 publish is blocked with ErrRedLine (Chairman Feishu approval required).
	l3, err := e.svc.SaveDraft(e.ctx, automation.SaveDraftInput{ActorID: "mem_dlead", ProjectID: e.projID, Name: "L3 RedLine", Autonomy: "L3", DefinitionJSON: v2Def})
	if err != nil {
		t.Fatalf("SaveDraft L3: %v", err)
	}
	if _, err := e.svc.TestRun(e.ctx, automation.TestRunInput{ActorID: "mem_dlead", ID: l3.ID}); err != nil {
		t.Fatalf("TestRun L3: %v", err)
	}
	if _, err := e.svc.Publish(e.ctx, automation.PublishInput{ActorID: "mem_dlead", ID: l3.ID}); !errors.Is(err, automation.ErrRedLine) {
		t.Fatalf("expected ErrRedLine publishing L3, got %v", err)
	}

	// 5. Reject budget_cap_micro <= 0 (R50: nil means Unlimited, never 0).
	zero := int64(0)
	if _, err := e.svc.SetBudgetCap(e.ctx, "mem_admin", pub.ID, &zero); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for budget_cap_micro=0, got %v", err)
	}
}
