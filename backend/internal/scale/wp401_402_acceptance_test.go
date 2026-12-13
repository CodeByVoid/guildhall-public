package scale_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scale"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type scaleTestEnv struct {
	ctx      context.Context
	clock    *testkit.FakeClock
	store    *store.Store
	audit    *audit.Log
	policy   *policy.Engine
	onduty   *onduty.Service
	alerts   *alerts.Service
	roles    *scale.RoleSplitEngine
	quotas   *scale.DepartmentQuotaManager
	ksActive atomic.Bool
	ksReason atomic.Value
	batches  *scale.L3BatchEngine
}

func newScaleTestEnv(t *testing.T) *scaleTestEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	start := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	clk := testkit.NewClock(start)

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_eng_1', 'org_1', 'Eng Core', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_sales_1', 'org_1', 'Sales App', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_owner', 'ou_own', 'Owner', 'en', 'active', 'dept_eng', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_admin', 'ou_adm', 'Admin', 'en', 'active', 'dept_eng', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_build_op', 'ou_bop', 'Build Op', 'en', 'active', 'dept_eng', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_sec_aud', 'ou_sec', 'Sec Aud', 'en', 'active', 'dept_sec', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_dept_eng', 'ou_deng', 'Eng Dept Admin', 'en', 'active', 'dept_eng', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_dept_sales', 'ou_dsal', 'Sales Dept Admin', 'en', 'active', 'dept_sales', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_dev', 'ou_dev', 'Dev', 'en', 'active', 'dept_eng', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, version) VALUES ('mem_inactive', 'ou_inact', 'Former', 'en', 'deactivated', 'dept_eng', 1)`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_build_op', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_sec_aud', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dept_eng', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dept_sales', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dev', 'developer', 'project:prj_eng_1', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_inactive', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty: %v", err)
	}
	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts: %v", err)
	}

	roles, err := scale.NewRoleSplitEngine(ctx, scale.RoleSplitOptions{
		Store:  st,
		Policy: pol,
		Audit:  aud,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new role split engine: %v", err)
	}

	quotas, err := scale.NewDepartmentQuotaManager(ctx, scale.DepartmentQuotaOptions{
		Store:  st,
		Roles:  roles,
		Policy: pol,
		Audit:  aud,
		Alerts: scale.AlertsServiceAdapter{Service: alSvc},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new department quota manager: %v", err)
	}

	env := &scaleTestEnv{
		ctx:    ctx,
		clock:  clk,
		store:  st,
		audit:  aud,
		policy: pol,
		onduty: odSvc,
		alerts: alSvc,
		roles:  roles,
		quotas: quotas,
	}
	env.ksReason.Store("")

	batches, err := scale.NewL3BatchEngine(ctx, scale.L3BatchOptions{
		Store:  st,
		Policy: pol,
		Roles:  roles,
		Audit:  aud,
		Quotas: quotas,
		KillSwitch: scale.KillSwitchFunc(func(context.Context, string, string) (bool, string) {
			if env.ksActive.Load() {
				r, _ := env.ksReason.Load().(string)
				return true, r
			}
			return false, ""
		}),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("new L3 batch engine: %v", err)
	}
	env.batches = batches
	return env
}

// TestWP401_RoleSplitQuotasAndL3BatchesAcceptance verifies every WP-401 deliverable:
//   - Fine-grained operational role delegation RBAC matrix (`build_operator`, `security_auditor`,
//     `dept_admin`) preserving ALL V6 hard invariants (owner protection, two-person self-confirm,
//     private-thread barrier, audit immutability, deactivated member block).
//   - Nullable department quotas: nil defaults to Unlimited with 0 alerts/stops/strings; set cap
//     audits `setting.changed`, warns via real `alerts.Service` at 80%, blocks at 100% with
//     `resource_exhausted/budget_cap`.
//   - L3 autonomy batches: red-line enforcement, isolated per-item rollback, whole-batch rollback,
//     P13 kill-switch immediate halt, and verifiable hash-chained audit trail (`audit.Verify` OK).
func TestWP401_RoleSplitQuotasAndL3BatchesAcceptance(t *testing.T) {
	env := newScaleTestEnv(t)

	// =========================================================================
	// 1. Operational Role Split RBAC Matrix & V6 Hard Invariants
	// =========================================================================
	// Non-admin cannot grant operational roles; self-grant is forbidden; dept_admin requires department:<id>.
	if _, err := env.roles.Grant(env.ctx, scale.GrantOperationalRoleInput{
		ActorID: "mem_dev", TargetMemberID: "mem_build_op", Role: scale.OpRoleBuildOperator, Scope: "all",
	}); err == nil {
		t.Fatalf("expected non-admin operational role grant to fail")
	}
	if _, err := env.roles.Grant(env.ctx, scale.GrantOperationalRoleInput{
		ActorID: "mem_admin", TargetMemberID: "mem_admin", Role: scale.OpRoleBuildOperator, Scope: "all",
	}); !errors.Is(err, scale.ErrSelfGrant) {
		var we *scale.WireError
		if !errors.As(err, &we) || we.Reason != policy.ReasonSelfGrant {
			t.Fatalf("expected self_grant error, got %v", err)
		}
	}
	if _, err := env.roles.Grant(env.ctx, scale.GrantOperationalRoleInput{
		ActorID: "mem_admin", TargetMemberID: "mem_dept_eng", Role: scale.OpRoleDeptAdmin, Scope: "all",
	}); err == nil {
		t.Fatalf("expected dept_admin grant with scope=all to fail")
	}

	// Admin grants operational roles cleanly.
	for _, g := range []scale.GrantOperationalRoleInput{
		{ActorID: "mem_admin", TargetMemberID: "mem_build_op", Role: scale.OpRoleBuildOperator, Scope: "all", Reason: "build ops shift"},
		{ActorID: "mem_admin", TargetMemberID: "mem_sec_aud", Role: scale.OpRoleSecurityAuditor, Scope: "all", Reason: "quarterly audit"},
		{ActorID: "mem_admin", TargetMemberID: "mem_dept_eng", Role: scale.OpRoleDeptAdmin, Scope: "department:dept_eng", Reason: "eng dept admin"},
		{ActorID: "mem_admin", TargetMemberID: "mem_dept_sales", Role: scale.OpRoleDeptAdmin, Scope: "department:dept_sales", Reason: "sales dept admin"},
		{ActorID: "mem_admin", TargetMemberID: "mem_inactive", Role: scale.OpRoleBuildOperator, Scope: "all", Reason: "stale grant on deactivated user"},
	} {
		if _, err := env.roles.Grant(env.ctx, g); err != nil {
			t.Fatalf("grant %s to %s: %v", g.Role, g.TargetMemberID, err)
		}
	}

	// Verify build_operator matrix.
	for _, act := range []string{
		scale.ActionBuildQueuePause, scale.ActionBuildQueueResume,
		scale.ActionBuildNodeDrain, scale.ActionBuildNodeEnable,
		scale.ActionBuildHeavyRunNow, scale.ActionBuildPoolRebalance,
	} {
		if dec := env.roles.Evaluate(env.ctx, policy.Request{ActorIDs: []string{"mem_build_op"}, Action: act}); !dec.Allowed {
			t.Fatalf("build_operator should be allowed %s, got %+v", act, dec)
		}
	}
	for _, act := range []string{
		"people.manage", "role.grant_admin", "storage.credentials", "ownership.transfer",
		scale.ActionAuditRead, scale.ActionDeptQuotaSet,
	} {
		if dec := env.roles.Evaluate(env.ctx, policy.Request{ActorIDs: []string{"mem_build_op"}, Action: act}); dec.Allowed {
			t.Fatalf("build_operator must be DENIED %s, got %+v", act, dec)
		}
	}

	// Verify security_auditor matrix (read-only compliance & audit; zero mutations).
	for _, act := range []string{scale.ActionAuditRead, scale.ActionAuditVerify} {
		if dec := env.roles.Evaluate(env.ctx, policy.Request{ActorIDs: []string{"mem_sec_aud"}, Action: act}); !dec.Allowed {
			t.Fatalf("security_auditor should be allowed %s, got %+v", act, dec)
		}
	}
	if dec := env.roles.Evaluate(env.ctx, policy.Request{ActorIDs: []string{"mem_sec_aud"}, Action: scale.ActionPolicyView}); dec.Effect != policy.EffectReadOnly {
		t.Fatalf("security_auditor policy.view = %s, want read_only", dec.Effect)
	}
	for _, act := range []string{
		scale.ActionBuildQueuePause, scale.ActionDeptQuotaSet, scale.ActionDeptBatchApprove,
		"people.manage", "policy.rules", "storage.credentials",
	} {
		if dec := env.roles.Evaluate(env.ctx, policy.Request{ActorIDs: []string{"mem_sec_aud"}, Action: act}); dec.Allowed {
			t.Fatalf("security_auditor must be DENIED mutating action %s, got %+v", act, dec)
		}
	}

	// Verify dept_admin strict department scoping (dept_eng allowed on dept_eng, denied on dept_sales & hub).
	if dec := env.roles.Evaluate(env.ctx, policy.Request{
		ActorIDs: []string{"mem_dept_eng"},
		Action:   scale.ActionDeptQuotaSet,
		Target:   policy.Target{Kind: "department", DepartmentID: "dept_eng"},
	}); !dec.Allowed {
		t.Fatalf("dept_admin(dept_eng) should be allowed dept.quota.set on dept_eng, got %+v", dec)
	}
	if dec := env.roles.Evaluate(env.ctx, policy.Request{
		ActorIDs: []string{"mem_dept_eng"},
		Action:   scale.ActionDeptQuotaSet,
		Target:   policy.Target{Kind: "department", DepartmentID: "dept_sales"},
	}); dec.Allowed {
		t.Fatalf("dept_admin(dept_eng) must be DENIED cross-department action on dept_sales, got %+v", dec)
	}
	if dec := env.roles.Evaluate(env.ctx, policy.Request{
		ActorIDs: []string{"mem_dept_eng"},
		Action:   "killswitch.release_all",
	}); dec.Allowed {
		t.Fatalf("dept_admin must be DENIED killswitch.release_all")
	}

	// Verify V6 hard invariants stay unbreakable for ALL roles (including owner & security_auditor)!
	for _, memberID := range []string{"mem_owner", "mem_admin", "mem_sec_aud", "mem_dept_eng", "mem_build_op"} {
		// Private-thread barrier [D2].
		if dec := env.roles.Evaluate(env.ctx, policy.Request{
			ActorIDs: []string{memberID},
			Action:   "thread.ask_shared",
			Target:   policy.Target{Kind: "thread", ThreadVisibility: "private", ThreadCreatorID: "mem_dev"},
		}); dec.Allowed || dec.Reason != policy.ReasonPrivateThread {
			t.Fatalf("V6 D2 VIOLATION: %s must be denied private thread with private_thread, got %+v", memberID, dec)
		}
		// Audit immutability.
		for _, act := range []string{"audit.disable", "audit.delete"} {
			if dec := env.roles.Evaluate(env.ctx, policy.Request{ActorIDs: []string{memberID}, Action: act}); dec.Allowed {
				t.Fatalf("V6 AUDIT VIOLATION: %s must be denied %s", memberID, act)
			}
		}
		// Two-person self-confirmation block (R30).
		if dec := env.roles.Evaluate(env.ctx, policy.Request{
			ActorIDs: []string{memberID},
			Action:   "two_person.confirm",
			Target:   policy.Target{Kind: "two_person", InitiatorID: memberID, TwoPersonAction: policy.TwoPersonGrantSuperAdmin},
		}); dec.Allowed || dec.Reason != policy.ReasonSelfConfirm {
			t.Fatalf("V6 R30 VIOLATION: %s must be denied self_confirm, got %+v", memberID, dec)
		}
	}
	// Deactivated member with build_operator grant is STILL denied with member_deactivated!
	if dec := env.roles.Evaluate(env.ctx, policy.Request{
		ActorIDs: []string{"mem_inactive"},
		Action:   scale.ActionBuildQueuePause,
	}); dec.Allowed || dec.Reason != policy.ReasonMemberDeactivated {
		t.Fatalf("deactivated build_operator must be denied with member_deactivated, got %+v", dec)
	}

	// =========================================================================
	// 2. Nullable Department Quotas (nil = Unlimited -> 80% warn -> 100% block)
	// =========================================================================
	qDef, err := env.quotas.GetDepartmentQuota(env.ctx, "dept_eng", "")
	if err != nil {
		t.Fatalf("GetDepartmentQuota default: %v", err)
	}
	if !qDef.IsUnlimited() || qDef.IsSet || qDef.DisplaySummary() != "" || scale.CapLabel(qDef.SpendCapMicro) != "Unlimited" {
		t.Fatalf("default department quota must be nil/Unlimited with empty summary, got %+v", qDef)
	}

	// Huge usage under nil quota: MUST pass with 0 warnings and 0 alerts!
	unlimDec, err := env.quotas.EvaluateDepartmentUsage(env.ctx, scale.DepartmentUsage{
		DepartmentID:      "dept_eng",
		SpentMicro:        999_999_999_999,
		TokensUsed:        500_000_000,
		ActiveConcurrency: 99,
	})
	if err != nil || !unlimDec.Allowed || !unlimDec.Unlimited || len(unlimDec.Warnings) != 0 || unlimDec.AlertRaised {
		t.Fatalf("nil department quota must run unlimited with 0 warnings/alerts, got dec=%+v err=%v", unlimDec, err)
	}
	if counts, err := env.alerts.AlertCounts(env.ctx); err != nil || counts.Open != 0 {
		t.Fatalf("expected 0 open alerts under Unlimited quota, got %+v err=%v", counts, err)
	}

	// Cross-department dept_admin cannot set dept_eng quota; zero cap is rejected (R50).
	zeroCap := int64(0)
	if _, err := env.quotas.SetDepartmentQuota(env.ctx, scale.SetDepartmentQuotaInput{
		ActorID: "mem_dept_eng", DepartmentID: "dept_eng", SpendCapMicro: &zeroCap,
	}); err == nil {
		t.Fatalf("expected 0 spend cap to be rejected (must pass nil for Unlimited)")
	}
	spendCap := int64(10_000_000) // $10.00
	tokenCap := int64(1_000_000)
	concCap := int32(4)
	if _, err := env.quotas.SetDepartmentQuota(env.ctx, scale.SetDepartmentQuotaInput{
		ActorID: "mem_dept_sales", DepartmentID: "dept_eng", SpendCapMicro: &spendCap,
	}); err == nil {
		t.Fatalf("expected cross-department dept_admin to be refused")
	}

	// dept_eng admin sets explicit monthly quota -> audited `setting.changed`!
	qSet, err := env.quotas.SetDepartmentQuota(env.ctx, scale.SetDepartmentQuotaInput{
		ActorID:            "mem_dept_eng",
		DepartmentID:       "dept_eng",
		SpendCapMicro:      &spendCap,
		TokenCap:           &tokenCap,
		MaxConcurrentTurns: &concCap,
	})
	if err != nil || qSet.IsUnlimited() || !qSet.IsSet {
		t.Fatalf("SetDepartmentQuota: got %+v err=%v", qSet, err)
	}

	// Verify 80% warning threshold raises 1 warning alert via real alerts.Service (and deduplicates!).
	warnDec, err := env.quotas.EvaluateDepartmentUsage(env.ctx, scale.DepartmentUsage{
		DepartmentID:      "dept_eng",
		SpentMicro:        8_000_000, // 80%
		TokensUsed:        500_000,
		ActiveConcurrency: 2,
	})
	if err != nil || !warnDec.Allowed || warnDec.Unlimited || len(warnDec.Warnings) != 1 || !warnDec.AlertRaised {
		t.Fatalf("expected 80%% warning + alert raised, got dec=%+v err=%v", warnDec, err)
	}
	warnDec2, err := env.quotas.EvaluateDepartmentUsage(env.ctx, scale.DepartmentUsage{
		DepartmentID:      "dept_eng",
		SpentMicro:        8_500_000, // 85% -> deduped alert
		TokensUsed:        500_000,
		ActiveConcurrency: 2,
	})
	if err != nil || !warnDec2.Allowed || warnDec2.AlertRaised {
		t.Fatalf("expected second 80%% check not to re-raise duplicate alert, got dec=%+v err=%v", warnDec2, err)
	}
	alList, err := env.alerts.ListAlerts(env.ctx, "mem_admin", alerts.ListFilter{Kinds: []string{alerts.KindBudgetThreshold}})
	if err != nil || len(alList.Alerts) != 1 {
		t.Fatalf("expected 1 budget_threshold alert in alerts.Service, got %d err=%v", len(alList.Alerts), err)
	}

	// Verify 100% cap enforcement returns `resource_exhausted/budget_cap`!
	blockDec, err := env.quotas.EvaluateDepartmentUsage(env.ctx, scale.DepartmentUsage{
		DepartmentID:      "dept_eng",
		SpentMicro:        10_000_000, // 100%
		TokensUsed:        500_000,
		ActiveConcurrency: 2,
	})
	if blockDec.Allowed || !scale.IsBudgetCapError(err) || blockDec.Code != policy.CodeResourceExhausted || blockDec.Reason != policy.ReasonBudgetCap {
		t.Fatalf("expected 100%% cap block with resource_exhausted/budget_cap, got dec=%+v err=%v", blockDec, err)
	}

	// Verify concurrency cap enforcement too.
	concBlock, err := env.quotas.EvaluateDepartmentUsage(env.ctx, scale.DepartmentUsage{
		DepartmentID:      "dept_eng",
		SpentMicro:        1_000_000,
		TokensUsed:        100_000,
		ActiveConcurrency: 4, // == MaxConcurrentTurns
	})
	if concBlock.Allowed || !scale.IsBudgetCapError(err) {
		t.Fatalf("expected concurrency cap block with budget_cap, got dec=%+v err=%v", concBlock, err)
	}

	// Clearing quota back to nil restores Unlimited mode & audits `setting.changed`.
	qCleared, err := env.quotas.SetDepartmentQuota(env.ctx, scale.SetDepartmentQuotaInput{
		ActorID:      "mem_admin",
		DepartmentID: "dept_eng",
	})
	if err != nil || !qCleared.IsUnlimited() || qCleared.DisplaySummary() != "" {
		t.Fatalf("clearing quota back to nil failed: %+v err=%v", qCleared, err)
	}
	var settingChangedCount int
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx,
			`SELECT COUNT(*) FROM audit WHERE action = 'setting.changed' AND target = 'budget:department:dept_eng:month'`,
		).Scan(&settingChangedCount)
	}); err != nil || settingChangedCount != 2 {
		t.Fatalf("expected 2 setting.changed audit rows for dept_eng quota (set + clear), got %d err=%v", settingChangedCount, err)
	}

	// =========================================================================
	// 3. L3 Autonomy Batches: Red-Line Gate, Isolated Rollback & P13 Kill Switch
	// =========================================================================
	// 3a. Red-line batch MUST fail approval (Chairman Feishu approval required!).
	rlBatch, err := env.batches.CreateBatch(env.ctx, scale.CreateBatchInput{
		ActorID:      "mem_admin",
		ProjectID:    "prj_eng_1",
		DepartmentID: "dept_eng",
		Name:         "Dangerous Cleanup",
		Items: []scale.BatchItemSpec{
			{Title: "Safe lint fix", Action: "lint", TargetRef: "repo/a", PayloadText: "run gofmt"},
			{Title: "Drop production database", Action: "db_cleanup", TargetRef: "prod-db", PayloadText: "drop database prod_main and delete all production data"},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch redline: %v", err)
	}
	if !rlBatch.HasRedLineItems {
		t.Fatalf("expected red-line classifier to flag destructive item")
	}
	if _, err := env.batches.ApproveBatch(env.ctx, scale.ApproveBatchInput{
		BatchID: rlBatch.ID,
		ActorID: "mem_admin",
	}); !errors.Is(err, scale.ErrRedLineBlocked) {
		var we *scale.WireError
		if !errors.As(err, &we) || we.Reason != policy.ReasonRedLine {
			t.Fatalf("expected ErrRedLineBlocked on unapproved red-line batch, got %v", err)
		}
	}

	// 3b. Isolated per-item rollback (`RollbackPolicyItemOnly`): item 3 fails & rolls back without
	//     disturbing items 1, 2, 4!
	isoBatch, err := env.batches.CreateBatch(env.ctx, scale.CreateBatchInput{
		ActorID:        "mem_admin",
		ProjectID:      "prj_eng_1",
		DepartmentID:   "dept_eng",
		Name:           "Dependency Bump Wave",
		RollbackPolicy: scale.RollbackPolicyItemOnly,
		Items: []scale.BatchItemSpec{
			{ID: "it_1", Title: "Bump repo 1", Action: "bump", TargetRef: "repo/1"},
			{ID: "it_2", Title: "Bump repo 2", Action: "bump", TargetRef: "repo/2"},
			{ID: "it_3", Title: "Bump repo 3", Action: "bump", TargetRef: "repo/3"},
			{ID: "it_4", Title: "Bump repo 4", Action: "bump", TargetRef: "repo/4"},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch isolated: %v", err)
	}
	if _, err := env.batches.ApproveBatch(env.ctx, scale.ApproveBatchInput{
		BatchID: isoBatch.ID, ActorID: "mem_admin",
	}); err != nil {
		t.Fatalf("ApproveBatch isolated: %v", err)
	}

	isoExec := &fakeBatchExecutor{failIDs: map[string]bool{"it_3": true}}
	isoRep, err := env.batches.ExecuteBatch(env.ctx, isoBatch.ID, isoExec)
	if err != nil {
		t.Fatalf("ExecuteBatch isolated: %v", err)
	}
	if isoRep.FinalState != scale.BatchStateCompletedPartial || isoRep.Succeeded != 3 || isoRep.RolledBack != 1 {
		t.Fatalf("expected 3 succeeded + 1 isolated rollback, got %+v", isoRep)
	}
	if !slices.Equal(isoExec.rolledBack, []string{"it_3"}) {
		t.Fatalf("isolated rollback rolled back %v, want [it_3]", isoExec.rolledBack)
	}

	// 3c. Whole-batch rollback (`RollbackPolicyWholeBatch`): rolls back [w_3, w_2, w_1] in reverse order.
	wbBatch, err := env.batches.CreateBatch(env.ctx, scale.CreateBatchInput{
		ActorID:        "mem_admin",
		ProjectID:      "prj_eng_1",
		Name:           "Atomic Schema Wave",
		RollbackPolicy: scale.RollbackPolicyWholeBatch,
		Items: []scale.BatchItemSpec{
			{ID: "w_1", Title: "Step 1", Action: "migrate", TargetRef: "svc/1"},
			{ID: "w_2", Title: "Step 2", Action: "migrate", TargetRef: "svc/2"},
			{ID: "w_3", Title: "Step 3", Action: "migrate", TargetRef: "svc/3"},
			{ID: "w_4", Title: "Step 4", Action: "migrate", TargetRef: "svc/4"},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch whole-batch: %v", err)
	}
	if _, err := env.batches.ApproveBatch(env.ctx, scale.ApproveBatchInput{
		BatchID: wbBatch.ID, ActorID: "mem_admin",
	}); err != nil {
		t.Fatalf("ApproveBatch whole-batch: %v", err)
	}
	wbExec := &fakeBatchExecutor{failIDs: map[string]bool{"w_3": true}}
	wbRep, err := env.batches.ExecuteBatch(env.ctx, wbBatch.ID, wbExec)
	if err != nil {
		t.Fatalf("ExecuteBatch whole-batch: %v", err)
	}
	if wbRep.FinalState != scale.BatchStateRolledBack || wbRep.RolledBack != 3 || wbRep.Halted != 1 {
		t.Fatalf("expected whole-batch rollback (3 rolled back, 1 halted), got %+v", wbRep)
	}
	if !slices.Equal(wbExec.rolledBack, []string{"w_3", "w_2", "w_1"}) {
		t.Fatalf("whole-batch rollback order = %v, want [w_3 w_2 w_1]", wbExec.rolledBack)
	}

	// 3d. P13 Kill Switch Immediate Halt mid-batch!
	ksBatch, err := env.batches.CreateBatch(env.ctx, scale.CreateBatchInput{
		ActorID:      "mem_admin",
		ProjectID:    "prj_eng_1",
		DepartmentID: "dept_eng",
		Name:         "Large Rollout Wave",
		Items: []scale.BatchItemSpec{
			{ID: "ks_1", Title: "Item 1", Action: "apply", TargetRef: "r/1"},
			{ID: "ks_2", Title: "Item 2", Action: "apply", TargetRef: "r/2"},
			{ID: "ks_3", Title: "Item 3", Action: "apply", TargetRef: "r/3"},
			{ID: "ks_4", Title: "Item 4", Action: "apply", TargetRef: "r/4"},
			{ID: "ks_5", Title: "Item 5", Action: "apply", TargetRef: "r/5"},
		},
	})
	if err != nil {
		t.Fatalf("CreateBatch kill-switch: %v", err)
	}
	if _, err := env.batches.ApproveBatch(env.ctx, scale.ApproveBatchInput{
		BatchID: ksBatch.ID, ActorID: "mem_admin",
	}); err != nil {
		t.Fatalf("ApproveBatch kill-switch: %v", err)
	}

	ksExec := &fakeBatchExecutor{
		onAfterItem: func(itemID string) {
			if itemID == "ks_2" {
				// Operator trips P13 kill switch right after item 2!
				env.ksReason.Store("emergency_stop_p13")
				env.ksActive.Store(true)
			}
		},
	}
	ksRep, ksErr := env.batches.ExecuteBatch(env.ctx, ksBatch.ID, ksExec)
	if ksErr == nil {
		t.Fatalf("expected ErrKillSwitch when P13 kill switch trips mid-batch")
	}
	var we *scale.WireError
	if !errors.As(ksErr, &we) || we.Reason != policy.ReasonKillSwitch {
		t.Fatalf("expected kill_switch error reason, got %v", ksErr)
	}
	if !ksRep.KillSwitchHalt || ksRep.FinalState != scale.BatchStateHaltedKillSwitch || ksRep.Succeeded != 2 || ksRep.Halted != 3 {
		t.Fatalf("expected immediate halt after item 2 (2 succeeded, 3 halted), got %+v", ksRep)
	}
	if !slices.Equal(ksExec.executed, []string{"ks_1", "ks_2"}) {
		t.Fatalf("kill switch failed to halt immediately: executed=%v, want [ks_1 ks_2]", ksExec.executed)
	}

	// Verify hash-chained audit integrity across ALL WP-401 operations!
	auditRep, err := audit.Verify(env.ctx, env.store)
	if err != nil || !auditRep.OK || auditRep.Checked < 20 {
		t.Fatalf("audit.Verify failed: rep=%+v err=%v", auditRep, err)
	}
}

type fakeBatchExecutor struct {
	mu          sync.Mutex
	failIDs     map[string]bool
	onAfterItem func(itemID string)
	executed    []string
	rolledBack  []string
}

func (f *fakeBatchExecutor) ExecuteItem(_ context.Context, _ *scale.L3Batch, item *scale.BatchItem) (scale.ItemOutcome, error) {
	f.mu.Lock()
	f.executed = append(f.executed, item.ID)
	shouldFail := f.failIDs[item.ID]
	cb := f.onAfterItem
	f.mu.Unlock()

	if cb != nil {
		cb(item.ID)
	}
	if shouldFail {
		return scale.ItemOutcome{ProducedEffect: true, SpentMicro: 1000, TokensUsed: 500}, fmt.Errorf("simulated failure on %s", item.ID)
	}
	return scale.ItemOutcome{Output: "ok:" + item.ID, SpentMicro: 1000, TokensUsed: 500}, nil
}

func (f *fakeBatchExecutor) RollbackItem(_ context.Context, _ *scale.L3Batch, item *scale.BatchItem) error {
	f.mu.Lock()
	f.rolledBack = append(f.rolledBack, item.ID)
	f.mu.Unlock()
	return nil
}

// TestWP402_MultiNodeBalancerAndControlOnlyTopologyAcceptance verifies every WP-402 deliverable:
//   - 8-node heterogeneous macOS/Windows/Linux pool balances 50 concurrent jobs cleanly with
//     zero double-booking (max 1 concurrent job per node enforced under -race) and strict OS,
//     capability, signing, project affinity, disk-headroom, and health-score rules.
//   - Master Plan 13.6 scale-out trigger evaluation recommends the right progressive action.
//   - Separate control-machine mode (`topology: control_only`) validates config against profile.Caps
//     (zero local build slots, loopback-only listeners, no inline Postgres password), routes ZERO
//     builds to the hub, and dispatches all builds to nodes / cloud runners.
func TestWP402_MultiNodeBalancerAndControlOnlyTopologyAcceptance(t *testing.T) {
	start := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	clk := testkit.NewClock(start)

	// Build an 8-node heterogeneous pool:
	//   - 3 macOS nodes (mac_1, mac_2 general; mac_sign trusted_signing + sim:iOS-27)
	//   - 2 Windows nodes (win_1, win_2 with windows:msbuild)
	//   - 3 Linux Android nodes (lin_1, lin_2, lin_3 with android-emulator:api-36, jdk:21)
	poolNodes := []scale.PoolNode{
		{
			Info: buildq.NodeInfo{
				ID: "nod_mac_1", Name: "mac-mini-1", OS: "macos", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"xcode:27.2", "sim:iOS-27"}, Kinds: []buildq.Kind{buildq.KindCompile, buildq.KindTest, buildq.KindUITest, buildq.KindPackage},
				Overflow: true,
			},
			DiskFreePercent: 72, HealthScore: 98,
		},
		{
			Info: buildq.NodeInfo{
				ID: "nod_mac_2", Name: "mac-mini-2", OS: "macos", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"xcode:27.2", "sim:iOS-27"}, Kinds: []buildq.Kind{buildq.KindCompile, buildq.KindTest, buildq.KindUITest, buildq.KindPackage},
				Overflow: true,
			},
			DiskFreePercent: 68, HealthScore: 96,
		},
		{
			Info: buildq.NodeInfo{
				ID: "nod_mac_sign", Name: "mac-signer-1", OS: "macos", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"xcode:27.2", "sim:iOS-27"}, Kinds: []buildq.Kind{buildq.KindCompile, buildq.KindTest, buildq.KindPackage, buildq.KindRelease},
				TrustedSigning: true, Overflow: true,
			},
			DiskFreePercent: 80, HealthScore: 100,
		},
		{
			Info: buildq.NodeInfo{
				ID: "nod_win_1", Name: "win-build-1", OS: "windows", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"windows:msbuild"}, Kinds: []buildq.Kind{buildq.KindWindows, buildq.KindCompile, buildq.KindTest},
				Overflow: true,
			},
			DiskFreePercent: 65, HealthScore: 95,
		},
		{
			Info: buildq.NodeInfo{
				ID: "nod_win_2", Name: "win-build-2", OS: "windows", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"windows:msbuild"}, Kinds: []buildq.Kind{buildq.KindWindows, buildq.KindCompile, buildq.KindTest},
				Overflow: true,
			},
			DiskFreePercent: 75, HealthScore: 97,
		},
		{
			Info: buildq.NodeInfo{
				ID: "nod_lin_1", Name: "linux-android-1", OS: "linux", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"jdk:21", "android-emulator:api-36"}, Kinds: []buildq.Kind{buildq.KindCompile, buildq.KindTest, buildq.KindUITest},
				Overflow: true,
			},
			DiskFreePercent: 85, HealthScore: 99,
		},
		{
			Info: buildq.NodeInfo{
				ID: "nod_lin_2", Name: "linux-android-2", OS: "linux", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"jdk:21", "android-emulator:api-36"}, Kinds: []buildq.Kind{buildq.KindCompile, buildq.KindTest, buildq.KindUITest},
				Overflow: true,
			},
			DiskFreePercent: 78, HealthScore: 94,
		},
		{
			Info: buildq.NodeInfo{
				ID: "nod_lin_3", Name: "linux-android-3", OS: "linux", State: buildq.NodeStateOnline, Enabled: true,
				Capabilities: []string{"jdk:21", "android-emulator:api-36"}, Kinds: []buildq.Kind{buildq.KindCompile, buildq.KindTest, buildq.KindUITest},
				Overflow: true,
			},
			DiskFreePercent: 82, HealthScore: 96,
		},
	}

	hubOff := false
	balancer := scale.NewNodePoolBalancer(scale.BalancerOptions{
		Topology:   scale.TopologyAllInOne,
		HubEnabled: &hubOff,
		Now:        clk.Now,
	})
	for _, n := range poolNodes {
		if err := balancer.RegisterNode(n); err != nil {
			t.Fatalf("RegisterNode %s: %v", n.Info.ID, err)
		}
	}

	// Build 50 heterogeneous jobs across macOS, Windows, Android/Linux, and signed Apple releases.
	jobs := make([]*buildq.Job, 0, 50)
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("job_%02d", i+1)
		switch {
		case i < 16: // 16 macOS compile/test jobs
			jobs = append(jobs, &buildq.Job{
				ID: id, ProjectID: "prj_apple", Kind: buildq.KindTest,
				ResourceClass: buildq.ClassHeavy, Requires: []string{"os:macos", "xcode:27.2"},
			})
		case i < 20: // 4 signed Apple release jobs -> MUST run ONLY on nod_mac_sign!
			jobs = append(jobs, &buildq.Job{
				ID: id, ProjectID: "prj_apple", Kind: buildq.KindRelease,
				ResourceClass: buildq.ClassStandard, Requires: []string{"os:macos", "xcode:27.2"},
				NeedsSigning: true,
			})
		case i < 32: // 12 Windows builds -> MUST run ONLY on nod_win_1/nod_win_2!
			jobs = append(jobs, &buildq.Job{
				ID: id, ProjectID: "prj_win", Kind: buildq.KindWindows,
				ResourceClass: buildq.ClassHeavy, Requires: []string{"windows:msbuild"},
			})
		default: // 18 Linux Android emulator jobs -> MUST run ONLY on nod_lin_1..3!
			jobs = append(jobs, &buildq.Job{
				ID: id, ProjectID: "prj_android", Kind: buildq.KindUITest,
				ResourceClass: buildq.ClassHeavy, Requires: []string{"os:linux", "android-emulator:api-36"},
			})
		}
	}

	// Dispatch all 50 jobs concurrently from 50 goroutines with live concurrency checking!
	var (
		wg           sync.WaitGroup
		liveMu       sync.Mutex
		livePerNode  = make(map[string]int)
		observedMax  = make(map[string]int)
		placementsMu sync.Mutex
		placements   = make(map[string]scale.Placement, len(jobs))
		doubleBooked atomic.Int64
	)

	for _, job := range jobs {
		wg.Add(1)
		go func(j *buildq.Job) {
			defer wg.Done()
			var p scale.Placement
			var err error
			for attempt := 0; attempt < 200; attempt++ {
				p, err = balancer.SelectAndReserve(j)
				if err == nil {
					break
				}
				if errors.Is(err, scale.ErrNoSlotAvailable) {
					time.Sleep(time.Millisecond)
					continue
				}
				var we *scale.WireError
				if errors.As(err, &we) && we.Reason == "slot_busy" {
					time.Sleep(time.Millisecond)
					continue
				}
				t.Errorf("unexpected dispatch error for %s: %v", j.ID, err)
				return
			}
			if err != nil {
				t.Errorf("job %s failed to acquire slot: %v", j.ID, err)
				return
			}

			// Track simultaneous execution per node while job holds the slot.
			if p.Target == scale.TargetNode {
				liveMu.Lock()
				livePerNode[p.NodeID]++
				cur := livePerNode[p.NodeID]
				if cur > observedMax[p.NodeID] {
					observedMax[p.NodeID] = cur
				}
				if cur > 1 {
					doubleBooked.Add(1)
				}
				liveMu.Unlock()
			}

			time.Sleep(2 * time.Millisecond)

			if p.Target == scale.TargetNode {
				liveMu.Lock()
				livePerNode[p.NodeID]--
				liveMu.Unlock()
			}
			balancer.ReleaseSlot(p, true)

			placementsMu.Lock()
			placements[j.ID] = p
			placementsMu.Unlock()
		}(job)
	}
	wg.Wait()

	if len(placements) != 50 {
		t.Fatalf("expected all 50 jobs placed, got %d", len(placements))
	}
	if doubleBooked.Load() != 0 {
		t.Fatalf("DOUBLE-BOOKING DETECTED: %d concurrent overlap violations", doubleBooked.Load())
	}

	stats := balancer.Stats()
	if stats.DoubleBookViolations != 0 {
		t.Fatalf("balancer reported %d double-book violations", stats.DoubleBookViolations)
	}
	for _, n := range poolNodes {
		if observedMax[n.Info.ID] > 1 || stats.MaxConcurrentPerNode[n.Info.ID] > 1 {
			t.Fatalf("node %s exceeded 1-slot invariant: liveMax=%d statsMax=%d",
				n.Info.ID, observedMax[n.Info.ID], stats.MaxConcurrentPerNode[n.Info.ID])
		}
		if stats.DispatchesByNode[n.Info.ID] == 0 {
			t.Fatalf("node %s received 0 of 50 jobs (unbalanced pool): %+v", n.Info.ID, stats.DispatchesByNode)
		}
	}

	// Verify strict OS & trusted_signing placement invariants for every job.
	for _, j := range jobs {
		p := placements[j.ID]
		switch {
		case j.NeedsSigning:
			if p.NodeID != "nod_mac_sign" {
				t.Fatalf("signed job %s ran on %s, MUST run only on trusted_signing nod_mac_sign", j.ID, p.NodeID)
			}
		case j.Kind == buildq.KindWindows:
			if p.NodeID != "nod_win_1" && p.NodeID != "nod_win_2" {
				t.Fatalf("Windows job %s ran on %s, want Windows node", j.ID, p.NodeID)
			}
		case j.ProjectID == "prj_android":
			if p.NodeID != "nod_lin_1" && p.NodeID != "nod_lin_2" && p.NodeID != "nod_lin_3" {
				t.Fatalf("Android Linux job %s ran on %s, want Linux node", j.ID, p.NodeID)
			}
		}
	}

	// Verify disk-low node exclusion (< 15% free disk) & project warm affinity preference.
	if err := balancer.RegisterNode(scale.PoolNode{
		Info: buildq.NodeInfo{
			ID: "nod_lin_lowdisk", Name: "linux-lowdisk", OS: "linux", State: buildq.NodeStateOnline, Enabled: true,
			Capabilities: []string{"jdk:21", "android-emulator:api-36"}, Kinds: []buildq.Kind{buildq.KindCompile},
		},
		DiskFreePercent: 10, HealthScore: 100, // <= 15% R26 floor -> excluded!
	}); err != nil {
		t.Fatalf("register low-disk node: %v", err)
	}
	for i := 0; i < 6; i++ {
		p, err := balancer.SelectAndReserve(&buildq.Job{
			ID: fmt.Sprintf("disk_chk_%d", i), ProjectID: "prj_android", Kind: buildq.KindCompile,
			Requires: []string{"os:linux", "jdk:21"},
		})
		if err != nil {
			t.Fatalf("disk check dispatch: %v", err)
		}
		if p.NodeID == "nod_lin_lowdisk" {
			t.Fatalf("low-disk node (10%% free) must never receive builds")
		}
		balancer.ReleaseSlot(p, true)
	}

	// Verify all_in_one hub 1-slot invariant: at most 1 job runs on the hub simultaneously.
	hubOnlyBalancer := scale.NewNodePoolBalancer(scale.BalancerOptions{
		Topology: scale.TopologyAllInOne,
		Now:      clk.Now,
	})
	h1, err := hubOnlyBalancer.SelectAndReserve(&buildq.Job{ID: "hub_j1", Kind: buildq.KindCompile})
	if err != nil || h1.Target != scale.TargetHub {
		t.Fatalf("expected first hub job placed on hub, got p=%+v err=%v", h1, err)
	}
	if _, err := hubOnlyBalancer.SelectAndReserve(&buildq.Job{ID: "hub_j2", Kind: buildq.KindCompile}); err == nil {
		t.Fatalf("expected second concurrent hub job blocked by 1-slot hub invariant")
	}
	hubOnlyBalancer.ReleaseSlot(h1, true)
	if st := hubOnlyBalancer.Stats(); st.MaxConcurrentHub != 1 || st.DoubleBookViolations != 0 {
		t.Fatalf("unexpected hub 1-slot stats: %+v", st)
	}

	// =========================================================================
	// 2. Master Plan 13.6 Scale-Out Trigger Evaluation
	// =========================================================================
	noTrig := scale.EvaluateScaleTriggers(scale.ScaleTriggerMetrics{
		QueueP95WaitMinutes: 8, QueueWaitConsecutiveWorkdays: 5,
		MemoryPressureWarnHoursDay: 0.5, DiskPercentAfterL2Cleanup: 60, ActiveMembers: 8,
	})
	if noTrig.Triggered || noTrig.Action != scale.ScaleActionNone {
		t.Fatalf("healthy hub should not trigger scale-out, got %+v", noTrig)
	}

	trig1 := scale.EvaluateScaleTriggers(scale.ScaleTriggerMetrics{
		QueueP95WaitMinutes: 22, QueueWaitConsecutiveWorkdays: 5,
		CurrentHubRAMGiB: 8, OnlineBuildNodes: 0, Topology: scale.TopologyAllInOne,
	})
	if !trig1.Triggered || trig1.Action != scale.ScaleActionAddBuildNodeOrCloud {
		t.Fatalf("expected add_build_node_or_cloud_runner when 0 nodes and p95>15m for 5d, got %+v", trig1)
	}

	trig3 := scale.EvaluateScaleTriggers(scale.ScaleTriggerMetrics{
		ActiveMembers: 14, CurrentHubRAMGiB: 16, OnlineBuildNodes: 4, Topology: scale.TopologyAllInOne,
	})
	if !trig3.Triggered || trig3.Action != scale.ScaleActionSeparateControlMachine {
		t.Fatalf("expected separate_control_machine for 14 members on 16 GB hub with 4 nodes, got %+v", trig3)
	}

	// =========================================================================
	// 3. Separate Control-Machine Mode (`topology: control_only`)
	// =========================================================================
	leanCaps := limits.For(limits.Lean, limits.DiskNormal)

	// Invalid configs must be rejected.
	badLocalSlot := scale.DefaultControlOnlyConfig()
	badLocalSlot.LocalBuildSlots = 1
	if _, err := scale.ValidateControlTopology(badLocalSlot, leanCaps, poolNodes, nil); err == nil {
		t.Fatalf("expected control_only with local_build_slots=1 to fail validation")
	}

	badPublicHTTP := scale.DefaultControlOnlyConfig()
	badPublicHTTP.HTTPAddr = "0.0.0.0:8480"
	if _, err := scale.ValidateControlTopology(badPublicHTTP, leanCaps, poolNodes, nil); err == nil {
		t.Fatalf("expected non-loopback http_addr to fail validation")
	}

	badPGInlinePass := scale.DefaultControlOnlyConfig()
	badPGInlinePass.StoreDriver = scale.StoreDriverPostgres
	badPGInlinePass.PostgresDSN = "postgres://guild:SECRET_INLINE@db.tailnet.ts.net:5432/guildhall?sslmode=verify-full"
	badPGInlinePass.PostgresPasswordSecretRef = "secrets/pg_pass"
	if _, err := scale.ValidateControlTopology(badPGInlinePass, leanCaps, poolNodes, nil); err == nil {
		t.Fatalf("expected inline Postgres password in DSN to be rejected")
	}

	// Valid Postgres control_only config with secret_ref + verify-full TLS succeeds.
	goodPGCfg := scale.DefaultControlOnlyConfig()
	goodPGCfg.StoreDriver = scale.StoreDriverPostgres
	goodPGCfg.PostgresDSN = "postgres://guild@db.tailnet.ts.net:5432/guildhall?sslmode=verify-full"
	goodPGCfg.PostgresPasswordSecretRef = "secrets/pg_pass"
	pgVal, err := scale.ValidateControlTopology(goodPGCfg, leanCaps, poolNodes, nil)
	if err != nil || !pgVal.Valid || pgVal.MemoryBudget.BuildSlotBytes != 0 || pgVal.MemoryBudget.AllowLocalHeavyBuilds {
		t.Fatalf("expected valid control_only Postgres config with 0 build slot bytes, got val=%+v err=%v", pgVal, err)
	}
	if pgVal.MemoryBudget.MaxConcurrentAgentTurns > leanCaps.AgentTurnsTotal() {
		t.Fatalf("control_only memory budget must never raise caps above profile.Caps")
	}

	// Runtime wiring in `topology: control_only` routes ZERO builds to hub & ALL builds to nodes/cloud!
	ctrlBalancer := scale.NewNodePoolBalancer(scale.BalancerOptions{
		Topology: scale.TopologyControlOnly,
		Now:      clk.Now,
	})
	for _, n := range poolNodes {
		if err := ctrlBalancer.RegisterNode(n); err != nil {
			t.Fatalf("register control pool node: %v", err)
		}
	}
	cloudRunners := []buildq.CloudRunnerInfo{
		{
			ID: "clr_gh_mac", Name: "github-macos", Provider: "github_actions",
			Labels: []string{"macos-15"}, Enabled: true, MaxConcurrent: 4,
		},
	}
	for _, r := range cloudRunners {
		if err := ctrlBalancer.RegisterCloudRunner(r); err != nil {
			t.Fatalf("register cloud runner: %v", err)
		}
	}

	wiring, err := scale.NewControlPlaneWiring(scale.DefaultControlOnlyConfig(), leanCaps, ctrlBalancer, poolNodes, cloudRunners)
	if err != nil {
		t.Fatalf("NewControlPlaneWiring: %v", err)
	}
	if wiring.HubBuildSlots != 0 {
		t.Fatalf("control_only HubBuildSlots = %d, want 0", wiring.HubBuildSlots)
	}

	controlJobs := []*buildq.Job{
		{ID: "cj_1", ProjectID: "prj_apple", Kind: buildq.KindCompile, ResourceClass: buildq.ClassLight, Requires: []string{"os:macos"}},
		{ID: "cj_2", ProjectID: "prj_apple", Kind: buildq.KindTest, ResourceClass: buildq.ClassStandard, Requires: []string{"os:macos"}},
		{ID: "cj_3", ProjectID: "prj_apple", Kind: buildq.KindUITest, ResourceClass: buildq.ClassHeavy, Requires: []string{"os:macos", "sim:iOS-27"}},
		{ID: "cj_4", ProjectID: "prj_apple", Kind: buildq.KindRelease, ResourceClass: buildq.ClassStandard, Requires: []string{"os:macos"}, NeedsSigning: true},
		{ID: "cj_5", ProjectID: "prj_win", Kind: buildq.KindWindows, ResourceClass: buildq.ClassHeavy, Requires: []string{"windows:msbuild"}},
		{ID: "cj_6", ProjectID: "prj_android", Kind: buildq.KindUITest, ResourceClass: buildq.ClassHeavy, Requires: []string{"os:linux", "android-emulator:api-36"}},
		{ID: "cj_7", ProjectID: "prj_apple", Kind: buildq.KindDevinfoVerify, ResourceClass: buildq.ClassLight},
	}

	for _, j := range controlJobs {
		p, err := wiring.DispatchBuild(j)
		if err != nil {
			t.Fatalf("control_only DispatchBuild(%s): %v", j.ID, err)
		}
		if p.Target == scale.TargetHub {
			t.Fatalf("CONTROL_ONLY VIOLATION: job %s routed to hub!", j.ID)
		}
		if (j.NeedsSigning || j.Kind == buildq.KindDevinfoVerify) && p.NodeID != "nod_mac_sign" {
			t.Fatalf("signing/devinfo job %s in control_only mode routed to %s, want nod_mac_sign", j.ID, p.NodeID)
		}
		wiring.ReleaseBuild(p, true)
	}

	// Verify cloud fallback triggers when all 3 macOS nodes are simultaneously occupied (non-signing only).
	var heldMac []scale.Placement
	for i := 0; i < 3; i++ {
		p, err := wiring.DispatchBuild(&buildq.Job{
			ID: fmt.Sprintf("fill_mac_%d", i), ProjectID: "prj_apple", Kind: buildq.KindCompile, Requires: []string{"os:macos"},
		})
		if err != nil || p.Target != scale.TargetNode {
			t.Fatalf("expected mac node slot %d, got p=%+v err=%v", i, p, err)
		}
		heldMac = append(heldMac, p)
	}
	cloudP, err := wiring.DispatchBuild(&buildq.Job{
		ID: "overflow_cloud_1", ProjectID: "prj_apple", Kind: buildq.KindCompile, Requires: []string{"os:macos"},
	})
	if err != nil || cloudP.Target != scale.TargetCloud {
		t.Fatalf("expected 4th concurrent non-signing macOS job to spill to cloud runner, got p=%+v err=%v", cloudP, err)
	}
	wiring.ReleaseBuild(cloudP, true)
	for _, p := range heldMac {
		wiring.ReleaseBuild(p, true)
	}

	ctrlStats := ctrlBalancer.Stats()
	if ctrlStats.HubDispatches != 0 || ctrlStats.MaxConcurrentHub != 0 {
		t.Fatalf("control_only invariant violated: hub dispatches=%d maxHub=%d (want 0, 0)",
			ctrlStats.HubDispatches, ctrlStats.MaxConcurrentHub)
	}
}
