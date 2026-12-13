package ledger_test

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// Compile-time check: *ledger.Service implements stream.ActivitySink directly.
var _ stream.ActivitySink = (*ledger.Service)(nil)

type fakeRoleResolver struct {
	grants map[string][]identity.RoleGrant
}

func (r *fakeRoleResolver) RolesOf(_ context.Context, memberID string) ([]identity.RoleGrant, error) {
	return append([]identity.RoleGrant(nil), r.grants[memberID]...), nil
}

type ledgerEnv struct {
	st          *store.Store
	auditLog    *audit.Log
	blobs       *blob.Store
	clock       *testkit.FakeClock
	roles       *fakeRoleResolver
	reg         *settings.Registry
	settingsRPC *settings.Handler
	svc         *ledger.Service
	dailyRPC    *ledger.DailyLogHandler
	ledgerRPC   *ledger.LedgerHandler
	adminRPC    *ledger.AdminHandler
	metricsReg  *metrics.Registry
}

func newLedgerEnv(t *testing.T, extraOpts ...func(*ledger.Options)) *ledgerEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(tmpDir, "guild.db"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{Now: clk.Now})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	blobStore, err := blob.Open(st, blob.Config{
		Root: filepath.Join(tmpDir, "blobs"),
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("open blob store: %v", err)
	}

	roles := &fakeRoleResolver{
		grants: map[string][]identity.RoleGrant{
			"mem_alice":     {{MemberID: "mem_alice", Role: identity.RoleDeveloper, Scope: "project:prj_alpha"}},
			"mem_bob":       {{MemberID: "mem_bob", Role: identity.RoleDeveloper, Scope: "project:prj_beta"}},
			"mem_lead":      {{MemberID: "mem_lead", Role: identity.RoleLead, Scope: "project:prj_alpha"}},
			"mem_dept_lead": {{MemberID: "mem_dept_lead", Role: identity.RoleDeptLead, Scope: "department:dept_eng"}},
			"mem_exec":      {{MemberID: "mem_exec", Role: identity.RoleExecutive, Scope: identity.ScopeAll}},
			"mem_admin":     {{MemberID: "mem_admin", Role: identity.RoleAdmin, Scope: identity.ScopeAll}},
			"mem_super":     {{MemberID: "mem_super", Role: identity.RoleSuperAdmin, Scope: identity.ScopeAll}},
		},
	}

	// Seed baseline org, projects, repos, members, and threads.
	err = st.Tx(ctx, func(w *store.Writer) error {
		nowMs := clk.UnixMilli()
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Acme', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_alpha', 'org_1', 'Alpha', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_beta', 'org_1', 'Beta', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO repository (id, project_id, remote_url, default_branch) VALUES ('repo_alpha', 'prj_alpha', 'https://github.com/acme/alpha', 'main')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, crash_reports, version) VALUES ('mem_alice', 'ou_alice', 'Alice', 'en', 'active', 'dept_eng', 1, 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, crash_reports, version) VALUES ('mem_bob', 'ou_bob', 'Bob', 'zh-Hans', 'active', 'dept_ops', 1, 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, crash_reports, version) VALUES ('mem_lead', 'ou_lead', 'Lead', 'en', 'active', 'dept_eng', 1, 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, crash_reports, version) VALUES ('mem_dept_lead', 'ou_dl', 'DeptLead', 'en', 'active', 'dept_eng', 1, 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, crash_reports, version) VALUES ('mem_exec', 'ou_exec', 'Exec', 'en', 'active', 'dept_exec', 1, 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, crash_reports, version) VALUES ('mem_admin', 'ou_admin', 'Admin', 'en', 'active', 'dept_eng', 1, 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id, crash_reports, version) VALUES ('mem_super', 'ou_super', 'Super', 'en', 'active', 'dept_eng', 1, 1)`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_alice')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_lead')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_beta', 'mem_bob')`, nil},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_1', 'prj_alpha', 'shared', 'mem_alice', 'Feature work', 'active', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_priv', NULL, 'private', 'mem_alice', 'Private thoughts', 'active', ?, ?)`, []any{nowMs, nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed fixtures: %v", err)
	}

	reg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Roles:    roles,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	mReg := metrics.NewRegistry(metrics.Options{})
	lMetrics, err := ledger.NewMetrics(mReg)
	if err != nil {
		t.Fatalf("ledger.NewMetrics: %v", err)
	}

	opts := ledger.Options{
		AuditLog: auditLog,
		Roles:    roles,
		Blobs:    blobStore,
		Metrics:  lMetrics,
		Now:      clk.Now,
	}
	for _, fn := range extraOpts {
		fn(&opts)
	}

	svc, err := ledger.New(st, reg, opts)
	if err != nil {
		t.Fatalf("ledger.New: %v", err)
	}

	return &ledgerEnv{
		st:          st,
		auditLog:    auditLog,
		blobs:       blobStore,
		clock:       clk,
		roles:       roles,
		reg:         reg,
		settingsRPC: settings.NewHandler(reg),
		svc:         svc,
		dailyRPC:    ledger.NewDailyLogHandler(svc),
		ledgerRPC:   ledger.NewLedgerHandler(svc),
		adminRPC:    ledger.NewAdminHandler(svc),
		metricsReg:  mReg,
	}
}

func ctxWithSession(memberID string, kind identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		DeviceID:   "dev_test",
		ClientKind: kind,
	})
}

func countLedgerBuckets(t *testing.T, st *store.Store, memberID string) (totalRows, activeRows int) {
	t.Helper()
	err := st.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(),
			`SELECT COUNT(*), COALESCE(SUM(CASE WHEN active > 0 THEN 1 ELSE 0 END), 0) FROM ledger_bucket WHERE member_id = ?`,
			memberID,
		).Scan(&totalRows, &activeRows)
	})
	if err != nil {
		t.Fatalf("count ledger_bucket: %v", err)
	}
	return totalRows, activeRows
}

type auditRow struct {
	Seq     int64
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

func readAuditRows(t *testing.T, st *store.Store) []auditRow {
	t.Helper()
	var out []auditRow
	err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(), `SELECT seq, actor, action, target, details FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var row auditRow
			var raw string
			if err := rows.Scan(&row.Seq, &row.Actor, &row.Action, &row.Target, &raw); err != nil {
				return err
			}
			_ = json.Unmarshal([]byte(raw), &row.Details)
			out = append(out, row)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read audit rows: %v", err)
	}
	return out
}

// WP-127 V6 Active-Time Acceptance Test:
//   - On a fresh hub (`privacy.active_time.enabled = true` by default, Q17), ActivityPing rows ARE stored.
//   - After admin turns `privacy.active_time.enabled` off via SettingsService.UpdateSettings:
//   - NO ActivityPing row is stored for subsequent clients (cleanly, zero error).
//   - A `setting.changed` audit row with old=true / new=false exists (valid hash chain).
//   - Dashboard queries report CountsOnly=true (counts still recorded!).
//   - Also verifies C26 privacy notice ack gating once a privacy_notice version is published.
func TestWP127Acceptance_ActiveTimeDefaultOnThenTurnedOff(t *testing.T) {
	env := newLedgerEnv(t)
	ctx := context.Background()

	// 1. Fresh hub default: privacy.active_time.enabled == true.
	enabled, err := settings.Get[bool](ctx, env.reg, settings.KeyActiveTimeEnabled)
	if err != nil || !enabled {
		t.Fatalf("fresh hub privacy.active_time.enabled = (%v, %v), want (true, nil)", enabled, err)
	}

	// Non-focused or idle ping is ignored cleanly.
	idleRes, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         "mem_alice",
		DeviceID:         "dev_1",
		Focused:          true,
		HadInputLast5Min: false,
	})
	if err != nil || idleRes.Stored {
		t.Fatalf("idle ping = (%+v, %v), want Stored=false/nil", idleRes, err)
	}

	// Active foreground ping IS stored on a fresh hub; a second ping in the same 5-min bucket is idempotent (still 5 min).
	pingRes, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         "mem_alice",
		DeviceID:         "dev_1",
		Focused:          true,
		HadInputLast5Min: true,
	})
	if err != nil || !pingRes.Stored || pingRes.CountsOnly {
		t.Fatalf("fresh hub active ping = (%+v, %v), want Stored=true", pingRes, err)
	}
	env.clock.Advance(2 * time.Minute)
	if _, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         "mem_alice",
		DeviceID:         "dev_1",
		Focused:          true,
		HadInputLast5Min: true,
	}); err != nil {
		t.Fatalf("same-bucket second ping: %v", err)
	}
	total, active := countLedgerBuckets(t, env.st, "mem_alice")
	if total != 1 || active != 1 {
		t.Fatalf("mem_alice buckets after same-bucket pings = (total=%d, active=%d), want (1, 1)", total, active)
	}

	// Dashboard reports ActiveTimeEnabled=true, ActiveMinutes=5.
	myBefore, err := env.svc.GetMyLedger(ctx, "mem_alice", nil, nil)
	if err != nil {
		t.Fatalf("GetMyLedger before off: %v", err)
	}
	if !myBefore.ActiveTimeEnabled || myBefore.CountsOnly || myBefore.TotalActiveMinutes != 5 {
		t.Fatalf("GetMyLedger before off = %+v, want ActiveTimeEnabled=true, TotalActiveMinutes=5", myBefore)
	}

	// 2. Admin turns privacy.active_time.enabled OFF via SettingsService.UpdateSettings.
	adminCtx := ctxWithSession("mem_admin", identity.ClientKindMacOS)
	updResp, err := env.settingsRPC.UpdateSettings(adminCtx, &v1.UpdateSettingsRequest{
		Scope:           v1.SettingScope_SETTING_SCOPE_HUB,
		Key:             settings.KeyActiveTimeEnabled,
		ValueJson:       "false",
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("UpdateSettings(privacy.active_time.enabled=false): %v", err)
	}
	if updResp.GetSetting().GetValueJson() != "false" {
		t.Fatalf("updated value_json = %q, want false", updResp.GetSetting().GetValueJson())
	}

	// Verify setting.changed audit row exists with old=true and new=false.
	rows := readAuditRows(t, env.st)
	var foundAudit bool
	for _, row := range rows {
		if row.Action == "setting.changed" && row.Target == settings.KeyActiveTimeEnabled {
			if row.Details["old"] == true && row.Details["new"] == false {
				foundAudit = true
			}
		}
	}
	if !foundAudit {
		t.Fatalf("missing setting.changed audit row with old=true, new=false; got %+v", rows)
	}

	// 3. Subsequent ActivityPing stores ZERO rows cleanly (no error).
	env.clock.Advance(10 * time.Minute)
	offRes, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         "mem_bob",
		DeviceID:         "dev_2",
		Focused:          true,
		HadInputLast5Min: true,
	})
	if err != nil || offRes.Stored || !offRes.CountsOnly {
		t.Fatalf("ActivityPing while disabled = (%+v, %v), want Stored=false, CountsOnly=true, nil", offRes, err)
	}
	bobTotal, bobActive := countLedgerBuckets(t, env.st, "mem_bob")
	if bobTotal != 0 || bobActive != 0 {
		t.Fatalf("mem_bob buckets while active_time off = (total=%d, active=%d), want (0, 0)", bobTotal, bobActive)
	}

	// Also verify Alice gets no new active bucket, while prompt/turn counts STILL record!
	if err := env.svc.RecordActivity(ctx, "mem_alice", "dev_1", true, true); err != nil {
		t.Fatalf("RecordActivity while off: %v", err)
	}
	if err := env.svc.RecordPrompt(ctx, "mem_alice", env.clock.Now()); err != nil {
		t.Fatalf("RecordPrompt while off: %v", err)
	}
	if err := env.svc.RecordTurn(ctx, "mem_alice", env.clock.Now()); err != nil {
		t.Fatalf("RecordTurn while off: %v", err)
	}
	// Alice now has 2 bucket rows (1 historical active, 1 new counts-only with active=0).
	total, active = countLedgerBuckets(t, env.st, "mem_alice")
	if total != 2 || active != 1 {
		t.Fatalf("mem_alice buckets after off-counts = (total=%d, active=%d), want (2, 1)", total, active)
	}

	// Dashboard queries report counts-only mode (CountsOnly=true, ActiveMinutes=0, Prompts=1, Turns=1).
	myOff, err := env.svc.GetMyLedger(ctx, "mem_alice", nil, nil)
	if err != nil {
		t.Fatalf("GetMyLedger while off: %v", err)
	}
	if myOff.ActiveTimeEnabled || !myOff.CountsOnly || myOff.TotalActiveMinutes != 0 || myOff.TotalPrompts != 1 || myOff.TotalTurns != 1 {
		t.Fatalf("GetMyLedger while off = %+v, want CountsOnly=true, Active=0, Prompts=1, Turns=1", myOff)
	}

	// 4. Turn back on & publish privacy_notice v1 -> unacked member gets zero active rows, acked member gets active row (C26).
	if _, err := env.settingsRPC.UpdateSettings(adminCtx, &v1.UpdateSettingsRequest{
		Scope:           v1.SettingScope_SETTING_SCOPE_HUB,
		Key:             settings.KeyActiveTimeEnabled,
		ValueJson:       "true",
		ExpectedVersion: 2,
	}); err != nil {
		t.Fatalf("re-enable active time: %v", err)
	}
	err = env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO privacy_notice (version, text_en, text_zh, published_at, published_by) VALUES (1, 'Notice EN', 'Notice ZH', ?, 'mem_admin')`,
			env.clock.UnixMilli(),
		)
		return err
	})
	if err != nil {
		t.Fatalf("insert privacy_notice: %v", err)
	}

	env.clock.Advance(10 * time.Minute)
	unackedRes, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         "mem_bob",
		DeviceID:         "dev_2",
		Focused:          true,
		HadInputLast5Min: true,
	})
	if err != nil || unackedRes.Stored || unackedRes.Reason != "privacy_ack_required" {
		t.Fatalf("unacked member ping = (%+v, %v), want Stored=false privacy_ack_required", unackedRes, err)
	}

	// Bob acknowledges v1 -> ping now stored!
	err = env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO privacy_ack (member_id, version, acked_at, client, device_id) VALUES ('mem_bob', 1, ?, 'macos', 'dev_2')`,
			env.clock.UnixMilli(),
		)
		return err
	})
	if err != nil {
		t.Fatalf("insert privacy_ack: %v", err)
	}
	ackedRes, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         "mem_bob",
		DeviceID:         "dev_2",
		Focused:          true,
		HadInputLast5Min: true,
	})
	if err != nil || !ackedRes.Stored {
		t.Fatalf("acked member ping = (%+v, %v), want Stored=true", ackedRes, err)
	}

	verRes, err := audit.Verify(ctx, env.st)
	if err != nil || !verRes.OK {
		t.Fatalf("audit verify failed: %+v %v", verRes, err)
	}
}

// WP-127 P13 Kill Switch Acceptance Test:
//   - Enabling kill switch pauses automation/unattended/optional-build intake and returns exact scope.
//   - Admin cannot release scope `all` (`super_admin_only`); super_admin releases `all` and resumes intake.
//   - Project-scoped kill switch pauses only that project, not other projects.
//   - Mobile/H5 emergency action requires re-auth and records `emergency.action` audit row.
//   - Persists across service restart.
func TestWP127Acceptance_P13KillSwitch(t *testing.T) {
	var hookCalls []ledger.KillSwitchStatus
	env := newLedgerEnv(t, func(o *ledger.Options) {
		o.OnKillSwitchChanged = func(_ context.Context, st ledger.KillSwitchStatus) {
			hookCalls = append(hookCalls, st)
		}
	})
	ctx := context.Background()

	// Fresh hub: kill switch is off.
	if env.svc.IsAutomationIntakePaused() || env.svc.IsUnattendedPaused() || env.svc.IsOptionalBuildPaused() {
		t.Fatalf("fresh hub kill switch must be off")
	}

	// Non-admin refused.
	_, err := env.svc.SetKillSwitch(ctx, ledger.SetKillSwitchInput{
		ActorID:    "mem_alice",
		ClientKind: identity.ClientKindMacOS,
		On:         true,
		Scope:      "all",
	})
	if err == nil || settings.ReasonOf(err) != settings.ReasonRole {
		t.Fatalf("non-admin kill switch err = %v, want permission_denied/role", err)
	}

	// Admin enables kill switch for project:prj_alpha WITHOUT build intake.
	stProj, err := env.svc.SetKillSwitch(ctx, ledger.SetKillSwitchInput{
		ActorID:            "mem_admin",
		ClientKind:         identity.ClientKindMacOS,
		On:                 true,
		Scope:              "project:prj_alpha",
		IncludeBuildIntake: false,
		Reason:             "investigating runaway automation",
	})
	if err != nil {
		t.Fatalf("SetKillSwitch project:prj_alpha: %v", err)
	}
	if !stProj.On || stProj.Scope != "project:prj_alpha" || stProj.IncludeBuildIntake {
		t.Fatalf("unexpected project kill switch status: %+v", stProj)
	}
	if !env.svc.IsAutomationIntakePaused("project:prj_alpha") || !env.svc.IsUnattendedPaused("prj_alpha") {
		t.Fatalf("expected prj_alpha automation & unattended paused")
	}
	if env.svc.IsAutomationIntakePaused("project:prj_beta") || env.svc.IsUnattendedPaused("prj_beta") {
		t.Fatalf("prj_beta must NOT be paused by project:prj_alpha kill switch")
	}
	if env.svc.IsOptionalBuildPaused("project:prj_alpha") {
		t.Fatalf("optional build intake must NOT be paused when IncludeBuildIntake=false")
	}

	// Admin can release non-all scope.
	stOffProj, err := env.svc.SetKillSwitch(ctx, ledger.SetKillSwitchInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		On:         false,
		Reason:     "resolved",
	})
	if err != nil || stOffProj.On {
		t.Fatalf("admin release project scope = (%+v, %v), want On=false", stOffProj, err)
	}

	// Admin enables scope "all" WITH optional build intake via Connect AdminHandler.
	adminCtx := ctxWithSession("mem_admin", identity.ClientKindMacOS)
	ksResp, err := env.adminRPC.KillSwitch(adminCtx, &v1.KillSwitchRequest{
		On:                 true,
		Scope:              "all",
		IncludeBuildIntake: true,
		Reason:             "emergency stop",
	})
	if err != nil {
		t.Fatalf("RPC KillSwitch(all, build=true): %v", err)
	}
	if !ksResp.GetStatus().GetOn() || ksResp.GetStatus().GetScope() != "all" || !ksResp.GetStatus().GetIncludeBuildIntake() {
		t.Fatalf("unexpected RPC KillSwitch status: %+v", ksResp.GetStatus())
	}
	if !env.svc.IsAutomationIntakePaused() || !env.svc.IsUnattendedPaused() || !env.svc.IsOptionalBuildPaused() {
		t.Fatalf("all intake flags must be true for scope=all + include_build_intake=true")
	}
	checker := env.svc.KillSwitchChecker()
	if !checker(ctx, "prj_beta") {
		t.Fatalf("KillSwitchChecker must block prj_beta under scope=all")
	}

	// Reload fresh ledger.Service against the same SQLite store -> persisted state survives restart!
	reloaded, err := ledger.New(env.st, env.reg, ledger.Options{AuditLog: env.auditLog, Roles: env.roles, Now: env.clock.Now})
	if err != nil {
		t.Fatalf("reload ledger.Service: %v", err)
	}
	if !reloaded.IsAutomationIntakePaused() || !reloaded.IsOptionalBuildPaused() {
		t.Fatalf("reloaded service did not restore persisted kill switch")
	}

	// Regular admin CANNOT release scope "all" -> permission_denied/super_admin_only!
	_, err = env.adminRPC.KillSwitch(adminCtx, &v1.KillSwitchRequest{
		On:     false,
		Reason: "trying to release",
	})
	if err == nil {
		t.Fatalf("admin releasing scope all must fail")
	}
	ce, meta := api.NormalizeError(err, "req_ks")
	if ce.Code() != connect.CodePermissionDenied || meta.Reason != api.ReasonSuperAdminOnly {
		t.Fatalf("admin release all = (%v, %q), want (PermissionDenied, super_admin_only)", ce.Code(), meta.Reason)
	}

	// Mobile/H5 super_admin WITHOUT reauth -> unauthenticated/reauth_required.
	h5SuperCtx := ctxWithSession("mem_super", identity.ClientKindH5)
	_, err = env.adminRPC.KillSwitch(h5SuperCtx, &v1.KillSwitchRequest{On: false})
	if err == nil {
		t.Fatalf("H5 super_admin release without reauth must fail")
	}
	ce, meta = api.NormalizeError(err, "req_reauth")
	if ce.Code() != connect.CodeUnauthenticated || meta.Reason != api.ReasonReauthRequired {
		t.Fatalf("H5 without reauth = (%v, %q), want (Unauthenticated, reauth_required)", ce.Code(), meta.Reason)
	}

	// Mobile/H5 super_admin WITH fresh reauth releases scope "all" -> intake resumes + audited!
	h5ReauthCtx := api.WithReauthProof(h5SuperCtx, api.ReauthProof{Method: "feishu", At: env.clock.Now()})
	relResp, err := env.adminRPC.KillSwitch(h5ReauthCtx, &v1.KillSwitchRequest{
		On:     false,
		Reason: "all clear",
	})
	if err != nil {
		t.Fatalf("H5 super_admin release with reauth failed: %v", err)
	}
	if relResp.GetStatus().GetOn() || relResp.GetStatus().GetScope() != "" || relResp.GetStatus().GetIncludeBuildIntake() {
		t.Fatalf("expected kill switch off, got %+v", relResp.GetStatus())
	}
	if env.svc.IsAutomationIntakePaused() || env.svc.IsUnattendedPaused() || env.svc.IsOptionalBuildPaused() {
		t.Fatalf("intake must resume after kill switch turned off")
	}
	if len(hookCalls) < 4 {
		t.Fatalf("expected >=4 OnKillSwitchChanged callbacks, got %d", len(hookCalls))
	}

	// Verify audit rows include setting.changed, kill_switch.changed, and emergency.action.
	rows := readAuditRows(t, env.st)
	var hasKSChanged, hasEmergency bool
	for _, r := range rows {
		if r.Action == "kill_switch.changed" {
			hasKSChanged = true
		}
		if r.Action == "emergency.action" && r.Target == "AdminService.KillSwitch" {
			hasEmergency = true
		}
	}
	if !hasKSChanged || !hasEmergency {
		t.Fatalf("expected kill_switch.changed and emergency.action audit rows, got %+v", rows)
	}
	verRes, err := audit.Verify(ctx, env.st)
	if err != nil || !verRes.OK {
		t.Fatalf("audit verify failed: %+v %v", verRes, err)
	}
}

func TestDailyLogAndP3PRTestReport(t *testing.T) {
	env := newLedgerEnv(t)
	ctx := context.Background()

	// 1. Daily log entries from runs, PRs, and builds.
	t1 := env.clock.Now()
	if _, err := env.svc.RecordRunDailyLog(ctx, ledger.RunDailyLogInput{
		ProjectID: "prj_alpha",
		RunID:     "run_1",
		Kind:      "reporter",
		State:     "succeeded",
		Summary:   "Morning brief generated",
		At:        t1,
	}); err != nil {
		t.Fatalf("RecordRunDailyLog: %v", err)
	}
	env.clock.Advance(5 * time.Minute)
	if _, err := env.svc.RecordBuildDailyLog(ctx, ledger.BuildDailyLogInput{
		ProjectID:  "prj_alpha",
		JobID:      "job_1",
		Kind:       "test",
		State:      "succeeded",
		Route:      "hub",
		DurationMs: 4200,
		Summary:    "go test passed",
		At:         env.clock.Now(),
	}); err != nil {
		t.Fatalf("RecordBuildDailyLog: %v", err)
	}
	env.clock.Advance(5 * time.Minute)
	if _, err := env.svc.RecordPRDailyLog(ctx, ledger.PRDailyLogInput{
		ProjectID:    "prj_alpha",
		RepositoryID: "repo_alpha",
		PRNumber:     41,
		Title:        "Add settings registry",
		State:        "merged",
		MergeSHA:     "abcdef1234567890",
		At:           env.clock.Now(),
	}); err != nil {
		t.Fatalf("RecordPRDailyLog: %v", err)
	}

	// 2. P3 Test report per merged PR: seed build_jobs in SQLite and build structured PR report.
	err := env.st.Tx(ctx, func(w *store.Writer) error {
		nowMs := env.clock.UnixMilli()
		_, err := w.ExecContext(ctx, `
			INSERT INTO build_job (
				id, kind, project_id, thread_id, initiator_id, priority, state,
				enqueued_at, started_at, ended_at, cmd, src_commit, timeout_s,
				exit_code, log_blob, summary, artifacts
			) VALUES
			('job_unit', 'test', 'prj_alpha', 'thr_1', 'mem_alice', 'normal', 'succeeded', ?, ?, ?, 'go test ./...', 'deadbeef1234', 600, 0, 'sha256_log_unit', '{"passed":24,"failed":0,"skipped":1}', '["sha256_cov_xml"]'),
			('job_ui', 'ui-test', 'prj_alpha', 'thr_1', 'mem_alice', 'normal', 'succeeded', ?, ?, ?, 'xcodebuild test', 'deadbeef1234', 900, 0, 'sha256_log_ui', '{"passed":6,"failed":0,"skipped":0}', '["sha256_xcresult"]')`,
			nowMs-10_000, nowMs-9_000, nowMs-5_000,
			nowMs-8_000, nowMs-7_000, nowMs-1_000,
		)
		return err
	})
	if err != nil {
		t.Fatalf("seed build_jobs: %v", err)
	}

	env.clock.Advance(5 * time.Minute)
	prRep, err := env.svc.BuildAndRecordPRTestReport(ctx, ledger.PRTestReportInput{
		ProjectID:      "prj_alpha",
		RepositoryID:   "repo_alpha",
		PRNumber:       42,
		PRTitle:        "Implement WP-127",
		ThreadID:       "thr_1",
		MergeCommitSHA: "deadbeef1234",
		MergedAt:       env.clock.Now(),
	})
	if err != nil {
		t.Fatalf("BuildAndRecordPRTestReport: %v", err)
	}
	if !prRep.AllPassed || prRep.Passed != 30 || prRep.Failed != 0 || prRep.Skipped != 1 || prRep.Total != 31 {
		t.Fatalf("unexpected PR test report counts: %+v", prRep)
	}
	if prRep.DurationMs != 10_000 { // 4000ms + 6000ms
		t.Fatalf("duration_ms = %d, want 10000", prRep.DurationMs)
	}
	if len(prRep.LogBlobs) != 2 || len(prRep.ArtifactRefs) != 2 || prRep.DailyLogID == "" {
		t.Fatalf("expected 2 log blobs, 2 artifact refs, and DailyLogID; got %+v", prRep)
	}

	// Round-trip GetPRTestReport & ListPRTestReports.
	gotRep, err := env.svc.GetPRTestReport(ctx, "repo_alpha", 42)
	if err != nil || gotRep.ID != prRep.ID || gotRep.Passed != 30 {
		t.Fatalf("GetPRTestReport = (%+v, %v)", gotRep, err)
	}
	listedReps, err := env.svc.ListPRTestReports(ctx, "prj_alpha", "2026-12-13", "2026-12-13")
	if err != nil || len(listedReps) != 1 {
		t.Fatalf("ListPRTestReports = (%+v, %v)", listedReps, err)
	}

	// 3. Query via DailyLogService Connect RPC.
	aliceCtx := ctxWithSession("mem_alice", identity.ClientKindMacOS)
	dayResp, err := env.dailyRPC.GetDailyLog(aliceCtx, &v1.GetDailyLogRequest{
		Project: "prj_alpha",
		Date:    "2026-12-13",
	})
	if err != nil {
		t.Fatalf("DailyLogService.GetDailyLog: %v", err)
	}
	if len(dayResp.GetEntries()) != 4 {
		t.Fatalf("expected 4 daily log entries (run, build, pr, pr test report), got %d", len(dayResp.GetEntries()))
	}
	lastEntry := dayResp.GetEntries()[3]
	if lastEntry.GetId() != prRep.DailyLogID || !strings.Contains(lastEntry.GetBody(), "30 passed, 0 failed, 1 skipped") {
		t.Fatalf("unexpected P3 daily log entry: %+v", lastEntry)
	}

	// Filter ListEntries by kind=["pr"] with cursor pagination.
	page1, err := env.svc.ListDailyLogEntries(ctx, ledger.ListDailyLogInput{
		ProjectID: "prj_alpha",
		FromDate:  "2026-12-13",
		ToDate:    "2026-12-13",
		Kinds:     []string{"pr"},
		PageSize:  1,
	})
	if err != nil || len(page1.Entries) != 1 || page1.NextPageToken == "" {
		t.Fatalf("page1 = (%+v, %v), want 1 entry with NextPageToken", page1, err)
	}
	page2, err := env.svc.ListDailyLogEntries(ctx, ledger.ListDailyLogInput{
		ProjectID: "prj_alpha",
		FromDate:  "2026-12-13",
		ToDate:    "2026-12-13",
		Kinds:     []string{"pr"},
		PageToken: page1.NextPageToken,
		PageSize:  1,
	})
	if err != nil || len(page2.Entries) != 1 || page2.NextPageToken != "" || page2.Entries[0].ID == page1.Entries[0].ID {
		t.Fatalf("page2 = (%+v, %v), want distinct second entry and empty token", page2, err)
	}
	listResp, err := env.dailyRPC.ListEntries(aliceCtx, &v1.ListEntriesRequest{
		Project:  "prj_alpha",
		FromDate: "2026-12-13",
		ToDate:   "2026-12-13",
		Kind:     []string{"pr"},
	})
	if err != nil || len(listResp.GetEntries()) != 2 {
		t.Fatalf("ListEntries(kind=pr) = (%d entries, %v), want 2", len(listResp.GetEntries()), err)
	}

	// Failing PR test report marks AllPassed=false.
	failRep, err := env.svc.BuildAndRecordPRTestReport(ctx, ledger.PRTestReportInput{
		ProjectID:    "prj_alpha",
		RepositoryID: "repo_alpha",
		PRNumber:     43,
		Suites: []ledger.PRTestSuiteResult{{
			Name:       "integration",
			Passed:     10,
			Failed:     2,
			Skipped:    0,
			DurationMs: 2500,
			ExitCode:   1,
			LogBlob:    "sha256_fail_log",
		}},
		MergedAt: env.clock.Now(),
	})
	if err != nil || failRep.AllPassed || failRep.Failed != 2 || failRep.Total != 12 {
		t.Fatalf("failing PR report = (%+v, %v), want AllPassed=false Failed=2 Total=12", failRep, err)
	}
}

func TestP10NullableUnlimitedBudgets(t *testing.T) {
	env := newLedgerEnv(t)
	ctx := context.Background()

	// Seed a turn and huge spend (10x typical month) while ALL budgets are NULL (Unlimited).
	err := env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO turn (id, thread_id, initiator_id, state, started_at)
			VALUES ('trn_1', 'thr_1', 'mem_alice', 'Completed', ?)`, env.clock.UnixMilli())
		return err
	})
	if err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	if _, err := env.svc.RecordUsage(ctx, ledger.UsageInput{
		TurnID:    "trn_1",
		OrgID:     "org_1",
		Model:     "claude-sonnet",
		TokensIn:  500_000,
		TokensOut: 200_000,
		CostMicro: 50_000_000, // huge spend
		At:        env.clock.Now(),
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	// 1. Fresh hub: every budget is Unlimited (CapMicro == nil), ZERO warnings, Allowed == true!
	tb, err := env.svc.GetThreadBudget(ctx, "thr_1")
	if err != nil {
		t.Fatalf("GetThreadBudget: %v", err)
	}
	if tb.CapMicro != nil || !tb.Unlimited || tb.DisplayLabel != ledger.LabelUnlimited || len(tb.Warnings) != 0 || tb.AtCap || tb.SpentMicro != 50_000_000 {
		t.Fatalf("fresh thread budget = %+v, want Unlimited with zero warnings and live spend 50000000", tb)
	}

	dec, err := env.svc.EvaluateBudgets(ctx, ledger.EvaluateBudgetInput{
		ThreadID:  "thr_1",
		MemberID:  "mem_alice",
		ProjectID: "prj_alpha",
		OrgID:     "org_1",
	})
	if err != nil {
		t.Fatalf("EvaluateBudgets: %v", err)
	}
	if !dec.Allowed || !dec.Unlimited || len(dec.Warnings) != 0 || dec.Reason != "" {
		t.Fatalf("EvaluateBudgets on Unlimited hub = %+v, want Allowed=true Unlimited=true zero warnings", dec)
	}

	// 2. Setting 0 or negative cap is REFUSED (never store 0 as accidental cap, R50).
	zero := int64(0)
	if _, err := env.svc.SetThreadBudget(ctx, ledger.SetThreadBudgetInput{
		ActorID:  "mem_lead",
		ThreadID: "thr_1",
		CapMicro: &zero,
	}); !errors.Is(err, ledger.ErrInvalidArgument) {
		t.Fatalf("SetThreadBudget(0) err = %v, want ErrInvalidArgument", err)
	}
	neg := int64(-100)
	if _, err := env.svc.SetBudget(ctx, ledger.SetBudgetInput{
		ActorID:   "mem_admin",
		ScopeKind: "organization",
		ScopeID:   "org_1",
		Period:    "month",
		CapMicro:  &neg,
	}); !errors.Is(err, ledger.ErrInvalidArgument) {
		t.Fatalf("SetBudget(-100) err = %v, want ErrInvalidArgument", err)
	}

	// 3. Project lead can set thread budget on their project; developer cannot.
	capWarn := int64(60_000_000) // 50M / 60M = 83% -> warns at >= 80%, still allowed!
	if _, err := env.svc.SetThreadBudget(ctx, ledger.SetThreadBudgetInput{
		ActorID:  "mem_alice",
		ThreadID: "thr_1",
		CapMicro: &capWarn,
	}); !errors.Is(err, ledger.ErrRoleDenied) {
		t.Fatalf("developer SetThreadBudget err = %v, want ErrRoleDenied", err)
	}

	viewWarn, err := env.svc.SetThreadBudget(ctx, ledger.SetThreadBudgetInput{
		ActorID:  "mem_lead",
		ThreadID: "thr_1",
		CapMicro: &capWarn,
	})
	if err != nil {
		t.Fatalf("lead SetThreadBudget(60M): %v", err)
	}
	if viewWarn.Unlimited || viewWarn.AtCap || len(viewWarn.Warnings) != 1 || viewWarn.Warnings[0].Percent < 80 {
		t.Fatalf("expected 80%% warning on 50M/60M budget, got %+v", viewWarn)
	}

	// 4. Lower cap to 40M -> spent 50M >= 40M -> resource_exhausted/budget_cap!
	adminCtx := ctxWithSession("mem_admin", identity.ClientKindMacOS)
	saveResp, err := env.adminRPC.SaveBudget(adminCtx, &v1.SaveBudgetRequest{
		ScopeKind: "organization",
		ScopeId:   "org_1",
		Period:    "month",
		CapMicro:  proto.Int64(40_000_000),
	})
	if err != nil {
		t.Fatalf("SaveBudget(org 40M): %v", err)
	}
	if saveResp.GetBudget().GetCapMicro() != 40_000_000 {
		t.Fatalf("SaveBudget response = %+v", saveResp.GetBudget())
	}

	decBlocked, err := env.svc.EvaluateBudgets(ctx, ledger.EvaluateBudgetInput{
		ThreadID:  "thr_1",
		MemberID:  "mem_alice",
		ProjectID: "prj_alpha",
		OrgID:     "org_1",
	})
	if err != nil {
		t.Fatalf("EvaluateBudgets blocked: %v", err)
	}
	if decBlocked.Allowed || decBlocked.Code != policy.CodeResourceExhausted || decBlocked.Reason != policy.ReasonBudgetCap {
		t.Fatalf("expected resource_exhausted/budget_cap, got %+v", decBlocked)
	}

	// 5. Removing limits (nil / absent cap_micro) returns to Unlimited with zero warnings and allows work!
	if _, err := env.adminRPC.SaveBudget(adminCtx, &v1.SaveBudgetRequest{
		ScopeKind: "organization",
		ScopeId:   "org_1",
		Period:    "month",
		CapMicro:  nil,
	}); err != nil {
		t.Fatalf("SaveBudget clear org: %v", err)
	}
	if _, err := env.svc.SetThreadBudget(ctx, ledger.SetThreadBudgetInput{
		ActorID:  "mem_lead",
		ThreadID: "thr_1",
		CapMicro: nil,
	}); err != nil {
		t.Fatalf("SetThreadBudget clear: %v", err)
	}
	decReset, err := env.svc.EvaluateBudgets(ctx, ledger.EvaluateBudgetInput{
		ThreadID:  "thr_1",
		MemberID:  "mem_alice",
		ProjectID: "prj_alpha",
		OrgID:     "org_1",
	})
	if err != nil || !decReset.Allowed || !decReset.Unlimited || len(decReset.Warnings) != 0 {
		t.Fatalf("after clearing caps, EvaluateBudgets = (%+v, %v), want Allowed+Unlimited+0 warnings", decReset, err)
	}

	listResp, err := env.adminRPC.ListBudgets(adminCtx, &v1.ListBudgetsRequest{})
	if err != nil || len(listResp.GetBudgets()) != 0 {
		t.Fatalf("ListBudgets after clearing all = (%+v, %v), want 0", listResp.GetBudgets(), err)
	}
}

func TestPromptTextRetentionSweeper(t *testing.T) {
	env := newLedgerEnv(t)
	ctx := context.Background()
	now := env.clock.Now()

	// Seed 3 messages: 200 days old, 60 days old, 5 days old; plus ledger_bucket counts.
	err := env.st.Tx(ctx, func(w *store.Writer) error {
		msgs := []struct {
			id   string
			seq  int
			ageD int
			text string
		}{
			{"msg_200d", 1, 200, "very old prompt text"},
			{"msg_60d", 2, 60, "medium old prompt text"},
			{"msg_5d", 3, 5, "recent prompt text"},
		}
		for _, m := range msgs {
			ts := now.Add(-time.Duration(m.ageD) * 24 * time.Hour).UnixMilli()
			if _, err := w.ExecContext(ctx, `
				INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
				VALUES (?, 'thr_1', ?, 'mem_alice', ?, 'user', 'sent', ?, ?)`,
				m.id, m.seq, "cm_"+m.id, m.text, ts,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed messages: %v", err)
	}
	if err := env.svc.RecordPrompt(ctx, "mem_alice", now.Add(-200*24*time.Hour)); err != nil {
		t.Fatalf("RecordPrompt: %v", err)
	}

	// Default retention = 180 days -> only msg_200d is swept; metadata row & ledger counts preserved!
	cand180, err := env.svc.CountPromptRetentionCandidates(ctx, 180)
	if err != nil || cand180 != 1 {
		t.Fatalf("CountPromptRetentionCandidates(180) = (%d, %v), want 1", cand180, err)
	}
	sweep1, err := env.svc.SweepPromptRetention(ctx)
	if err != nil || sweep1.RetentionDays != 180 || sweep1.RowsRedacted != 1 {
		t.Fatalf("SweepPromptRetention(180) = (%+v, %v), want days=180 redacted=1", sweep1, err)
	}

	// Shorten privacy.prompt_retention_days to 30 via settings.Set -> msg_60d is now swept, msg_5d stays!
	if _, err := env.reg.Set(ctx, settings.SetInput{
		Key:             settings.KeyPromptRetentionDays,
		ValueJSON:       "30",
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
	}); err != nil {
		t.Fatalf("shorten prompt_retention_days to 30: %v", err)
	}
	sweep2, err := env.svc.SweepPromptRetention(ctx)
	if err != nil || sweep2.RetentionDays != 30 || sweep2.RowsRedacted != 1 {
		t.Fatalf("SweepPromptRetention(30) = (%+v, %v), want days=30 redacted=1", sweep2, err)
	}

	// Confirm text is NULL for msg_200d & msg_60d, intact for msg_5d, and ledger_bucket count is untouched.
	var nonNullCount, totalMsgs int
	err = env.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT COUNT(*), COUNT(text) FROM message WHERE thread_id = 'thr_1'`,
		).Scan(&totalMsgs, &nonNullCount)
	})
	if err != nil || totalMsgs != 3 || nonNullCount != 1 {
		t.Fatalf("messages after sweeps = (total=%d, nonNull=%d, err=%v), want (3, 1, nil)", totalMsgs, nonNullCount, err)
	}
	counts, err := env.svc.GetUsageCounts(ctx, ledger.UsageCountsFilter{MemberID: "mem_alice"})
	if err != nil || counts.Prompts != 1 {
		t.Fatalf("ledger prompt counts must survive text sweep, got %+v, %v", counts, err)
	}

	// P14 GetRetention via ledger.Service reflects live updated prompt retention (30 days).
	ret, err := env.svc.GetRetention(ctx)
	if err != nil {
		t.Fatalf("GetRetention: %v", err)
	}
	var gotPromptDays int32
	for _, r := range ret.GetRules() {
		if r.GetKey() == "prompt_text" {
			gotPromptDays = r.GetDays()
		}
	}
	if gotPromptDays != 30 {
		t.Fatalf("GetRetention prompt_text days = %d, want 30", gotPromptDays)
	}
}

func TestLedgerServiceRPCsTeamRoleGatingAndCSVExport(t *testing.T) {
	env := newLedgerEnv(t)
	ctx := context.Background()

	// Record activity, prompts, turns, and usage for Alice & Bob.
	if _, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID: "mem_alice", DeviceID: "d1", Focused: true, HadInputLast5Min: true,
	}); err != nil {
		t.Fatalf("ping alice: %v", err)
	}
	if err := env.svc.RecordPrompt(ctx, "mem_alice", env.clock.Now()); err != nil {
		t.Fatalf("prompt alice: %v", err)
	}
	if err := env.svc.RecordTurn(ctx, "mem_alice", env.clock.Now()); err != nil {
		t.Fatalf("turn alice: %v", err)
	}
	if _, err := env.svc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID: "mem_bob", DeviceID: "d2", Focused: true, HadInputLast5Min: true,
	}); err != nil {
		t.Fatalf("ping bob: %v", err)
	}
	err := env.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `INSERT INTO turn (id, thread_id, initiator_id, state, started_at) VALUES ('trn_a', 'thr_1', 'mem_alice', 'Completed', ?)`, env.clock.UnixMilli())
		return err
	})
	if err != nil {
		t.Fatalf("seed turn: %v", err)
	}
	if _, err := env.svc.RecordUsage(ctx, ledger.UsageInput{
		TurnID: "trn_a", OrgID: "org_1", Model: "claude-sonnet", TokensIn: 1200, TokensOut: 400, CostMicro: 3500, At: env.clock.Now(),
	}); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	rate := int64(8000)
	if _, err := env.svc.RecordCloudRunnerUsage(ctx, ledger.CloudRunnerUsageInput{
		JobID: "job_cloud_1", RunnerID: "clr_1", OrgID: "org_1", Minutes: 5, CostRatePerMinMicro: &rate, At: env.clock.Now(),
	}); err != nil {
		t.Fatalf("RecordCloudRunnerUsage: %v", err)
	}

	// 1. GetMyLedger for Alice
	aliceCtx := ctxWithSession("mem_alice", identity.ClientKindMacOS)
	myResp, err := env.ledgerRPC.GetMyLedger(aliceCtx, &v1.GetMyLedgerRequest{})
	if err != nil {
		t.Fatalf("GetMyLedger: %v", err)
	}
	if myResp.GetLedger().GetTotalActiveMinutes() != 5 || myResp.GetLedger().GetTotalCostMicro() != 3500 {
		t.Fatalf("unexpected GetMyLedger: %+v", myResp.GetLedger())
	}

	// 2. GetTeamLedger role checks:
	// - Developer refused
	if _, err := env.ledgerRPC.GetTeamLedger(aliceCtx, &v1.GetTeamLedgerRequest{}); err == nil {
		t.Fatalf("developer GetTeamLedger must be refused")
	}
	// - Project lead sees prj_alpha only (Alice + Lead), refused on prj_beta
	leadCtx := ctxWithSession("mem_lead", identity.ClientKindMacOS)
	projResp, err := env.ledgerRPC.GetTeamLedger(leadCtx, &v1.GetTeamLedgerRequest{ProjectId: "prj_alpha"})
	if err != nil || len(projResp.GetMembers()) != 2 {
		t.Fatalf("lead GetTeamLedger(prj_alpha) = (%d members, %v), want 2", len(projResp.GetMembers()), err)
	}
	if _, err := env.ledgerRPC.GetTeamLedger(leadCtx, &v1.GetTeamLedgerRequest{ProjectId: "prj_beta"}); err == nil {
		t.Fatalf("lead GetTeamLedger(prj_beta) must be refused")
	}
	// - Dept lead sees dept_eng
	deptCtx := ctxWithSession("mem_dept_lead", identity.ClientKindMacOS)
	deptResp, err := env.ledgerRPC.GetTeamLedger(deptCtx, &v1.GetTeamLedgerRequest{DepartmentId: "dept_eng"})
	if err != nil || len(deptResp.GetMembers()) == 0 {
		t.Fatalf("dept_lead GetTeamLedger(dept_eng) = (%d, %v)", len(deptResp.GetMembers()), err)
	}
	// - Executive sees full team
	execCtx := ctxWithSession("mem_exec", identity.ClientKindMacOS)
	execResp, err := env.ledgerRPC.GetTeamLedger(execCtx, &v1.GetTeamLedgerRequest{})
	if err != nil || len(execResp.GetMembers()) < 2 {
		t.Fatalf("executive GetTeamLedger = (%d, %v)", len(execResp.GetMembers()), err)
	}

	// 3. ExportLedger: executive refused (admin-only); admin succeeds & writes verifiable CSV blob!
	if _, err := env.ledgerRPC.ExportLedger(execCtx, &v1.ExportLedgerRequest{}); err == nil {
		t.Fatalf("executive ExportLedger must be refused (admin only)")
	}
	adminCtx := ctxWithSession("mem_admin", identity.ClientKindMacOS)
	expResp, err := env.ledgerRPC.ExportLedger(adminCtx, &v1.ExportLedgerRequest{})
	if err != nil {
		t.Fatalf("admin ExportLedger: %v", err)
	}
	if expResp.GetCsv() == nil || expResp.GetCsv().GetSha256() == "" || expResp.GetCsv().GetContentType() != "text/csv" {
		t.Fatalf("unexpected ExportLedger BlobRef: %+v", expResp.GetCsv())
	}

	rc, _, err := env.blobs.OpenFile(ctx, expResp.GetCsv().GetSha256())
	if err != nil {
		t.Fatalf("open exported CSV blob: %v", err)
	}
	defer func() { _ = rc.Close() }()
	rawCSV, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read CSV blob: %v", err)
	}
	records, err := csv.NewReader(strings.NewReader(string(rawCSV))).ReadAll()
	if err != nil || len(records) < 3 {
		t.Fatalf("parsed CSV records = (%d, %v), want >= 3 (header + alice + bob)", len(records), err)
	}
	if records[0][0] != "member_id" || records[0][3] != "active_minutes" {
		t.Fatalf("unexpected CSV header: %v", records[0])
	}

	// 4. GetUsageCounts across runs, commits, PRs, builds, turns, prompts, usage, and active time.
	err = env.st.Tx(ctx, func(w *store.Writer) error {
		nowMs := env.clock.UnixMilli()
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at) VALUES ('run_c1', 'reporter', 'prj_alpha', 'mem_alice', 'succeeded', ?)`, []any{nowMs}},
			{`INSERT INTO commit_record (sha, repository_id, thread_id, turn_id, initiator_id, pushed_at) VALUES ('sha_c1', 'repo_alpha', 'thr_1', 'trn_a', 'mem_alice', ?)`, []any{nowMs}},
			{`INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state) VALUES ('repo_alpha', 99, 'thr_1', '["mem_alice"]', 'merged')`, nil},
			{`INSERT INTO build_job (id, kind, project_id, thread_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s) VALUES ('job_c1', 'test', 'prj_alpha', 'thr_1', 'mem_alice', 'normal', 'succeeded', ?, 'go test', 300)`, []any{nowMs}},
		} {
			if _, err := w.ExecContext(ctx, q.sql, q.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed usage count entities: %v", err)
	}

	counts, err := env.svc.GetUsageCounts(ctx, ledger.UsageCountsFilter{
		MemberID:  "mem_alice",
		ProjectID: "prj_alpha",
	})
	if err != nil {
		t.Fatalf("GetUsageCounts: %v", err)
	}
	if !counts.ActiveTimeEnabled || counts.CountsOnly || counts.ActiveMinutes != 5 ||
		counts.Prompts != 1 || counts.Turns != 1 || counts.Runs != 1 ||
		counts.Commits != 1 || counts.PRs != 1 || counts.Builds != 1 ||
		counts.TokensIn != 1200 || counts.TokensOut != 400 || counts.CostMicro != 3500 {
		t.Fatalf("unexpected GetUsageCounts: %+v", counts)
	}
}
