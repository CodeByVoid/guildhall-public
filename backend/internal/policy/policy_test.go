package policy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// auditLogAdapter bridges internal/audit.Log onto policy.TxAuditSink without policy importing audit.
type auditLogAdapter struct {
	log *audit.Log
}

func (a auditLogAdapter) Record(ctx context.Context, ev policy.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

func (a auditLogAdapter) RecordTx(ctx context.Context, w *store.Writer, ev policy.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type fakeSettingsReader struct {
	mu   sync.RWMutex
	vals map[string]struct {
		raw string
		ver int64
	}
}

func newFakeSettingsReader() *fakeSettingsReader {
	return &fakeSettingsReader{
		vals: make(map[string]struct {
			raw string
			ver int64
		}),
	}
}

func (f *fakeSettingsReader) set(key, raw string, ver int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vals[key] = struct {
		raw string
		ver int64
	}{raw: raw, ver: ver}
}

func (f *fakeSettingsReader) GetJSON(_ context.Context, key string) (string, int64, bool, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	v, ok := f.vals[key]
	if !ok {
		return "", 0, false, nil
	}
	return v.raw, v.ver, true, nil
}

type recordingAuditSink struct {
	mu     sync.Mutex
	events []policy.AuditEvent
}

func (r *recordingAuditSink) Record(_ context.Context, ev policy.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *recordingAuditSink) snapshot() []policy.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]policy.AuditEvent(nil), r.events...)
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(t.TempDir(), "guild.db"),
		BackupDir: filepath.Join(t.TempDir(), "backups"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newDefaultEngine(t *testing.T, opts ...func(*policy.Options)) *policy.Engine {
	t.Helper()
	o := policy.Options{
		Now: func() time.Time { return time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC) },
	}
	for _, fn := range opts {
		fn(&o)
	}
	eng, err := policy.New(context.Background(), o)
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	return eng
}

func grant(memberID string, role policy.Role, scope string) policy.RoleGrant {
	return policy.RoleGrant{
		MemberID: memberID,
		Role:     role,
		Scope:    scope,
		GrantID:  memberID + "|" + string(role) + "|" + scope,
	}
}

func int64Ptr(v int64) *int64 { return &v }
func intPtr(v int) *int       { return &v }

func TestShippedDefaultPolicyYAMLAndParity(t *testing.T) {
	ctx := context.Background()
	opsPath := filepath.Join("..", "..", "..", "ops", "policies", "default.yaml")
	diskBytes, err := os.ReadFile(opsPath)
	if err != nil {
		t.Fatalf("read %s: %v", opsPath, err)
	}
	if !bytes.Equal(diskBytes, policy.DefaultPolicyYAML()) {
		t.Fatalf("ops/policies/default.yaml differs from embedded backend/internal/policy/default_policy.yaml; keep them identical")
	}

	cp, err := policy.LoadFile(opsPath)
	if err != nil {
		t.Fatalf("LoadFile(%s): %v", opsPath, err)
	}
	if cp.Doc.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", cp.Doc.SchemaVersion)
	}

	eng := newDefaultEngine(t)
	if eng.MergeSameSender(ctx) {
		t.Fatalf("default turn.queue.merge_same_sender = true, want false (R49)")
	}
	diag := eng.DiagnosticsConfig(ctx)
	if !diag.CrashReportsEnabled || diag.RetentionDays != 90 {
		t.Fatalf("default diagnostics = %+v, want enabled=true retention=90 (R39)", diag)
	}
	priv := eng.PrivacyConfig(ctx)
	if priv.PromptRetentionDays != 180 || !priv.ActiveTimeEnabled {
		t.Fatalf("default privacy = %+v, want prompt=180 active_time=true (R38)", priv)
	}

	tpActions := eng.TwoPersonActions()
	if len(tpActions) != 9 {
		t.Fatalf("two-person actions count = %d, want 9 (R30)", len(tpActions))
	}
	smRule, ok := eng.TwoPersonRuleFor("signing_maintenance")
	if !ok {
		t.Fatalf("missing signing_maintenance rule")
	}
	if smRule.SecondRule != policy.SecondRuleReleaseManagerOrOwner || !smRule.SoloFallback || smRule.SoloDelay != 10*time.Minute {
		t.Fatalf("signing_maintenance rule = %+v, want release_manager_or_owner + solo 10m", smRule)
	}
	otRule, ok := eng.TwoPersonRuleFor("ownership_transfer")
	if !ok || otRule.SoloFallback {
		t.Fatalf("ownership_transfer rule = %+v, want solo_fallback=false", otRule)
	}

	// Verify SettingsReader port overrides typed getters without touching hub_setting directly.
	sr := newFakeSettingsReader()
	sr.set(policy.KeyMergeSameSender, "true", 4)
	sr.set(policy.KeyDiagnosticsCrashReports, "false", 2)
	sr.set(policy.KeyDiagnosticsRetentionDays, "30", 3)
	sr.set(policy.KeyPrivacyPromptRetentionDays, "365", 5)
	sr.set(policy.KeyPrivacyActiveTimeEnabled, "false", 6)

	engWithSettings := newDefaultEngine(t, func(o *policy.Options) {
		o.Settings = sr
	})
	if !engWithSettings.MergeSameSender(ctx) {
		t.Fatalf("SettingsReader override for merge_same_sender not applied")
	}
	if d := engWithSettings.DiagnosticsConfig(ctx); d.CrashReportsEnabled || d.RetentionDays != 30 {
		t.Fatalf("SettingsReader override for diagnostics = %+v, want false/30", d)
	}
	if p := engWithSettings.PrivacyConfig(ctx); p.PromptRetentionDays != 365 || p.ActiveTimeEnabled {
		t.Fatalf("SettingsReader override for privacy = %+v, want 365/false", p)
	}
}

func TestStrictYAMLValidationAndHardRuleImmutability(t *testing.T) {
	baseYAML := string(policy.DefaultPolicyYAML())

	tests := []struct {
		name    string
		yaml    string
		wantErr error
	}{
		{
			name:    "empty yaml",
			yaml:    "   \n",
			wantErr: policy.ErrInvalidPolicy,
		},
		{
			name:    "unknown top-level key rejected",
			yaml:    baseYAML + "\nunknown_extra_field: true\n",
			wantErr: policy.ErrInvalidPolicy,
		},
		{
			name:    "unsupported schema version",
			yaml:    strings.Replace(baseYAML, "schema_version: 1", "schema_version: 2", 1),
			wantErr: policy.ErrInvalidPolicy,
		},
		{
			name:    "diagnostics retention below minimum",
			yaml:    strings.Replace(baseYAML, "retention_days: 90", "retention_days: 3", 1),
			wantErr: policy.ErrInvalidPolicy,
		},
		{
			name:    "prompt retention above maximum",
			yaml:    strings.Replace(baseYAML, "prompt_retention_days: 180", "prompt_retention_days: 999", 1),
			wantErr: policy.ErrInvalidPolicy,
		},
		{
			name:    "owner defined as a role rejected",
			yaml:    strings.Replace(baseYAML, "roles:\n", "roles:\n  owner:\n    scope_kinds: [all]\n    includes: []\n    permissions: [audit.read]\n", 1),
			wantErr: policy.ErrHardRuleImmutable,
		},
		{
			name:    "granting private.read_others rejected",
			yaml:    strings.Replace(baseYAML, "      - audit.read\n", "      - audit.read\n      - private.read_others\n", 1),
			wantErr: policy.ErrHardRuleImmutable,
		},
		{
			name:    "granting audit.delete rejected",
			yaml:    strings.Replace(baseYAML, "      - audit.read\n", "      - audit.read\n      - audit.delete\n", 1),
			wantErr: policy.ErrHardRuleImmutable,
		},
		{
			name:    "granting two_person.self_confirm rejected",
			yaml:    strings.Replace(baseYAML, "      - audit.read\n", "      - audit.read\n      - two_person.self_confirm\n", 1),
			wantErr: policy.ErrHardRuleImmutable,
		},
		{
			name:    "restricted data class allowing external vendors rejected",
			yaml:    strings.Replace(baseYAML, "  restricted:\n    allow_external_vendors: false", "  restricted:\n    allow_external_vendors: true", 1),
			wantErr: policy.ErrHardRuleImmutable,
		},
		{
			name:    "ownership_transfer solo_fallback true rejected",
			yaml:    strings.Replace(baseYAML, "    ownership_transfer:\n      initiator_roles: [super_admin]\n      owner_only_initiator: true\n      second_rule: target_accepts\n      needs_super_admin: false\n      solo_fallback: false", "    ownership_transfer:\n      initiator_roles: [super_admin]\n      owner_only_initiator: true\n      second_rule: target_accepts\n      needs_super_admin: false\n      solo_fallback: true", 1),
			wantErr: policy.ErrHardRuleImmutable,
		},
		{
			name:    "invalid regex in red_lines rejected",
			yaml:    strings.Replace(baseYAML, "      - '(删库跑路|删库|强制推送.{0,8}(main|master|主分支|发布分支))'", "      - '([unclosed_regex'", 1),
			wantErr: policy.ErrInvalidPolicy,
		},
		{
			name:    "custom rule allowing audit.disable rejected",
			yaml:    strings.Replace(baseYAML, "rules: []", "rules:\n  - name: bad_allow\n    effect: allow\n    actions: [audit.disable]", 1),
			wantErr: policy.ErrHardRuleImmutable,
		},
		{
			name:    "role includes cycle rejected",
			yaml:    strings.Replace(baseYAML, "  member:\n    scope_kinds: [all]\n    includes: []", "  member:\n    scope_kinds: [all]\n    includes: [developer]", 1),
			wantErr: policy.ErrInvalidPolicy,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := policy.ParseAndCompile([]byte(tc.yaml))
			if err == nil {
				t.Fatalf("ParseAndCompile succeeded, want error %v", tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseAndCompile err = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
		})
	}
}

func TestRoleActionMatrixAllNineRolesAndScopes(t *testing.T) {
	ctx := context.Background()
	eng := newDefaultEngine(t)

	actorMember := policy.Actor{
		MemberID:   "mem_member",
		Roles:      []policy.RoleGrant{grant("mem_member", policy.RoleMember, policy.ScopeAll)},
		ProjectIDs: []string{"prj_a"},
	}
	actorBuilder := policy.Actor{
		MemberID:   "mem_builder",
		Roles:      []policy.RoleGrant{grant("mem_builder", policy.RoleMember, policy.ScopeAll), grant("mem_builder", policy.RoleBuilder, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	actorDev := policy.Actor{
		MemberID:   "mem_dev",
		Roles:      []policy.RoleGrant{grant("mem_dev", policy.RoleMember, policy.ScopeAll), grant("mem_dev", policy.RoleDeveloper, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	actorLead := policy.Actor{
		MemberID:   "mem_lead",
		Roles:      []policy.RoleGrant{grant("mem_lead", policy.RoleMember, policy.ScopeAll), grant("mem_lead", policy.RoleLead, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	actorDeptLead := policy.Actor{
		MemberID:       "mem_dept_lead",
		Roles:          []policy.RoleGrant{grant("mem_dept_lead", policy.RoleMember, policy.ScopeAll), grant("mem_dept_lead", policy.RoleDeptLead, "department:dept_eng")},
		DepartmentID:   "dept_eng",
		DeptProjectIDs: map[string][]string{"dept_eng": {"prj_a", "prj_dept"}},
	}
	actorExec := policy.Actor{
		MemberID: "mem_exec",
		Roles:    []policy.RoleGrant{grant("mem_exec", policy.RoleMember, policy.ScopeAll), grant("mem_exec", policy.RoleExecutive, policy.ScopeAll)},
	}
	actorRM := policy.Actor{
		MemberID: "mem_rm",
		Roles:    []policy.RoleGrant{grant("mem_rm", policy.RoleMember, policy.ScopeAll), grant("mem_rm", policy.RoleReleaseManager, policy.ScopeAll)},
	}
	actorAdmin := policy.Actor{
		MemberID: "mem_admin",
		Roles:    []policy.RoleGrant{grant("mem_admin", policy.RoleMember, policy.ScopeAll), grant("mem_admin", policy.RoleAdmin, policy.ScopeAll)},
	}
	actorSuperAdmin := policy.Actor{
		MemberID: "mem_sa",
		Roles:    []policy.RoleGrant{grant("mem_sa", policy.RoleMember, policy.ScopeAll), grant("mem_sa", policy.RoleSuperAdmin, policy.ScopeAll)},
	}
	actorOwner := policy.Actor{
		MemberID: "mem_owner",
		IsOwner:  true,
		Roles:    []policy.RoleGrant{grant("mem_owner", policy.RoleMember, policy.ScopeAll), grant("mem_owner", policy.RoleSuperAdmin, policy.ScopeAll)},
	}

	projA := policy.Target{Kind: "project", ProjectID: "prj_a", Scope: "project:prj_a"}
	projB := policy.Target{Kind: "project", ProjectID: "prj_b", Scope: "project:prj_b"}
	projDept := policy.Target{Kind: "project", ProjectID: "prj_dept", Scope: "project:prj_dept"}
	hubTarget := policy.Target{Kind: "hub", Scope: policy.ScopeAll}

	tests := []struct {
		name       string
		actor      policy.Actor
		action     string
		target     policy.Target
		wantEffect policy.Effect
		wantReason string
	}{
		// Shared threads & scoping across all roles
		{"member ask_shared in own project", actorMember, "thread.ask_shared", projA, policy.EffectAllow, ""},
		{"member ask_shared in foreign project denied", actorMember, "thread.ask_shared", projB, policy.EffectDeny, policy.ReasonRole},
		{"executive reads any shared project read_only", actorExec, "thread.ask_shared", projB, policy.EffectReadOnly, ""},
		{"admin sees non-member shared project metadata_only", actorAdmin, "thread.ask_shared", projB, policy.EffectMetadataOnly, ""},
		{"super_admin sees non-member shared project metadata_only", actorSuperAdmin, "thread.ask_shared", projB, policy.EffectMetadataOnly, ""},

		// Builder / Developer / Lead / DeptLead inheritance & scope isolation
		{"member cannot manage automations", actorMember, "automation.manage", projA, policy.EffectDeny, policy.ReasonRole},
		{"builder manages automations in prj_a", actorBuilder, "automation.manage", projA, policy.EffectAllow, ""},
		{"builder denied automations in prj_b", actorBuilder, "automation.manage", projB, policy.EffectDeny, policy.ReasonRole},
		{"builder cannot use build mode", actorBuilder, "turn.build_mode", projA, policy.EffectDeny, policy.ReasonRole},
		{"developer inherits builder automation.manage in prj_a", actorDev, "automation.manage", projA, policy.EffectAllow, ""},
		{"developer allowed build mode in prj_a", actorDev, "turn.build_mode", projA, policy.EffectAllow, ""},
		{"developer denied build mode in prj_b", actorDev, "turn.build_mode", projB, policy.EffectDeny, policy.ReasonRole},
		{"lead inherits developer build mode in prj_a", actorLead, "turn.build_mode", projA, policy.EffectAllow, ""},
		{"lead allowed heavy.run_now in prj_a", actorLead, "heavy.run_now", projA, policy.EffectAllow, ""},
		{"lead denied heavy.run_now in prj_b", actorLead, "heavy.run_now", projB, policy.EffectDeny, policy.ReasonRole},
		{"lead denied L0-L2 automation approval", actorLead, "automation.approve_l0_l2", projA, policy.EffectDeny, policy.ReasonRole},
		{"dept_lead inherits lead in department project", actorDeptLead, "turn.build_mode", projDept, policy.EffectAllow, ""},
		{"dept_lead approves L0-L2 in department project", actorDeptLead, "automation.approve_l0_l2", projDept, policy.EffectAllow, ""},
		{"dept_lead denied outside department", actorDeptLead, "automation.approve_l0_l2", projB, policy.EffectDeny, policy.ReasonRole},

		// Add-ons do NOT grant developer build mode (C7 line 3611)
		{"admin without developer denied build mode", actorAdmin, "turn.build_mode", projA, policy.EffectDeny, policy.ReasonRole},
		{"super_admin without developer denied build mode", actorSuperAdmin, "turn.build_mode", projA, policy.EffectDeny, policy.ReasonRole},
		{"release_manager without developer denied build mode", actorRM, "turn.build_mode", projA, policy.EffectDeny, policy.ReasonRole},

		// Executive red-line Feishu-only approval
		{"executive redline.approve is Feishu-only", actorExec, "redline.approve", hubTarget, policy.EffectRequireApproval, policy.ReasonRedLine},
		{"admin denied redline.approve", actorAdmin, "redline.approve", hubTarget, policy.EffectDeny, policy.ReasonRole},

		// WP-021 Acceptance: release / upload / release.sign_off require release_manager
		{"lead without release_manager denied release with release_manager_required", actorLead, "release", projA, policy.EffectDeny, policy.ReasonReleaseManagerRequired},
		{"lead without release_manager denied upload with release_manager_required", actorLead, "upload", projA, policy.EffectDeny, policy.ReasonReleaseManagerRequired},
		{"developer without release_manager denied release with release_manager_required", actorDev, "release", projA, policy.EffectDeny, policy.ReasonReleaseManagerRequired},
		{"admin without release_manager denied release.sign_off with release_manager_required", actorAdmin, "release.sign_off", projA, policy.EffectDeny, policy.ReasonReleaseManagerRequired},
		{"super_admin without release_manager denied release with release_manager_required", actorSuperAdmin, "release", projA, policy.EffectDeny, policy.ReasonReleaseManagerRequired},
		{"release_manager release without signoff requires release_signoff card", actorRM, "release", projA, policy.EffectRequireCard, policy.ReasonSignoffRequired},
		{"release_manager upload without signoff requires release_signoff card", actorRM, "upload", projA, policy.EffectRequireCard, policy.ReasonSignoffRequired},
		{"release_manager release with signoff allowed", actorRM, "release", policy.Target{ProjectID: "prj_a", SignedOff: true}, policy.EffectAllow, ""},
		{"release_manager SignOffRelease allowed", actorRM, "SignOffRelease", projA, policy.EffectAllow, ""},

		// Devinfo pin change (UseLatestDevinfo): admin & super_admin only (ADR 0085, C7 line 3724)
		{"admin allowed UseLatestDevinfo", actorAdmin, "UseLatestDevinfo", hubTarget, policy.EffectAllow, ""},
		{"super_admin inherits admin UseLatestDevinfo", actorSuperAdmin, "devinfo.use_latest_pin", hubTarget, policy.EffectAllow, ""},
		{"release_manager without admin denied UseLatestDevinfo", actorRM, "UseLatestDevinfo", hubTarget, policy.EffectDeny, policy.ReasonRole},
		{"lead denied UseLatestDevinfo", actorLead, "UseLatestDevinfo", hubTarget, policy.EffectDeny, policy.ReasonRole},
		{"developer denied UseLatestDevinfo", actorDev, "UseLatestDevinfo", hubTarget, policy.EffectDeny, policy.ReasonRole},

		// Admin vs SuperAdmin vs Owner boundaries
		{"admin allowed hub.operate", actorAdmin, "hub.operate", hubTarget, policy.EffectAllow, ""},
		{"admin allowed devinfo.screen", actorAdmin, "devinfo.screen", hubTarget, policy.EffectAllow, ""},
		{"release_manager allowed devinfo.screen", actorRM, "devinfo.screen", hubTarget, policy.EffectAllow, ""},
		{"admin denied node.trusted_signing with super_admin_only", actorAdmin, "node.trusted_signing", hubTarget, policy.EffectDeny, policy.ReasonSuperAdminOnly},
		{"super_admin allowed node.trusted_signing", actorSuperAdmin, "node.trusted_signing", hubTarget, policy.EffectAllow, ""},
		{"admin denied killswitch.release_all with super_admin_only", actorAdmin, "killswitch.release_all", hubTarget, policy.EffectDeny, policy.ReasonSuperAdminOnly},
		{"super_admin allowed killswitch.release_all", actorSuperAdmin, "killswitch.release_all", hubTarget, policy.EffectAllow, ""},
		{"admin denied devinfo.recipients with super_admin_only", actorAdmin, "devinfo.recipients", hubTarget, policy.EffectDeny, policy.ReasonSuperAdminOnly},
		{"super_admin allowed devinfo.recipients", actorSuperAdmin, "devinfo.recipients", hubTarget, policy.EffectAllow, ""},
		{"admin denied policy.rules with super_admin_only", actorAdmin, "policy.rules", hubTarget, policy.EffectDeny, policy.ReasonSuperAdminOnly},
		{"super_admin allowed policy.rules", actorSuperAdmin, "policy.rules", hubTarget, policy.EffectAllow, ""},
		{"admin allowed policy.settings", actorAdmin, "policy.settings", hubTarget, policy.EffectAllow, ""},
		{"non-owner super_admin denied ownership.transfer with owner_only", actorSuperAdmin, "ownership.transfer", hubTarget, policy.EffectDeny, policy.ReasonOwnerOnly},
		{"owner initiating ownership.transfer requires two_person target_accepts", actorOwner, "ownership.transfer", hubTarget, policy.EffectRequireTwoPerson, ""},
		{"non-owner super_admin denied breakglass with owner_only", actorSuperAdmin, "breakglass", hubTarget, policy.EffectDeny, policy.ReasonOwnerOnly},
		{"owner allowed breakglass", actorOwner, "breakglass", hubTarget, policy.EffectAllow, ""},

		// Hard limits that NO role passes (owner and super_admin included, Master Plan 8.6)
		{"owner cannot read another member private thread", actorOwner, "thread.private", policy.Target{ThreadVisibility: "private", ThreadCreatorID: "mem_member"}, policy.EffectDeny, policy.ReasonPrivateThread},
		{"super_admin cannot read another member private thread", actorSuperAdmin, "thread.private", policy.Target{ThreadVisibility: "private", ThreadCreatorID: "mem_member"}, policy.EffectDeny, policy.ReasonPrivateThread},
		{"executive cannot read another member private thread", actorExec, "thread.private", policy.Target{ThreadVisibility: "private", ThreadCreatorID: "mem_member"}, policy.EffectDeny, policy.ReasonPrivateThread},
		{"creator can read own private thread", actorMember, "thread.private", policy.Target{ThreadVisibility: "private", ThreadCreatorID: "mem_member"}, policy.EffectAllow, ""},
		{"owner cannot disable audit", actorOwner, "audit.disable", hubTarget, policy.EffectDeny, "policy:audit_immutable"},
		{"owner cannot delete audit rows", actorOwner, "audit.delete", hubTarget, policy.EffectDeny, "policy:audit_immutable"},
		{"owner cannot self_confirm", actorOwner, "two_person.self_confirm", hubTarget, policy.EffectDeny, policy.ReasonSelfConfirm},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec := eng.Evaluate(ctx, policy.Request{
				Actors: []policy.Actor{tc.actor},
				Action: tc.action,
				Target: tc.target,
			})
			if dec.Effect != tc.wantEffect {
				t.Fatalf("Evaluate(%s, %s) effect = %q (reason=%q, msg=%q), want %q",
					tc.actor.MemberID, tc.action, dec.Effect, dec.Reason, dec.Message, tc.wantEffect)
			}
			if tc.wantReason != "" && dec.Reason != tc.wantReason {
				t.Fatalf("Evaluate(%s, %s) reason = %q, want %q", tc.actor.MemberID, tc.action, dec.Reason, tc.wantReason)
			}
			if dec.Effect == policy.EffectRequireCard && strings.Contains(strings.ToLower(dec.CardLabel), "approve") {
				t.Fatalf("release card label %q must never contain Approve (§0.2 item 13, R6)", dec.CardLabel)
			}
		})
	}

	// Verify multi-actor set narrowest permission (C7): [developer, member] on turn.build_mode -> denied!
	narrowDec := eng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{actorDev, actorMember},
		Action: "turn.build_mode",
		Target: projA,
	})
	if narrowDec.Effect != policy.EffectDeny || narrowDec.Reason != policy.ReasonRole {
		t.Fatalf("ActorSet narrowest permission = %+v, want deny/role", narrowDec)
	}

	// Verify deactivated owner is blocked immediately with member_deactivated.
	deactivatedOwner := actorOwner
	deactivatedOwner.Status = policy.MemberStatusDeactivated
	deactDec := eng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{deactivatedOwner},
		Action: "hub.view",
		Target: hubTarget,
	})
	if deactDec.Effect != policy.EffectDeny || deactDec.Reason != policy.ReasonMemberDeactivated {
		t.Fatalf("deactivated owner decision = %+v, want deny/member_deactivated", deactDec)
	}

	// Verify expired grant is ignored.
	expired := time.Date(2026, 12, 13, 11, 59, 0, 0, time.UTC).UnixMilli()
	expiredRM := policy.Actor{
		MemberID: "mem_exp_rm",
		Roles: []policy.RoleGrant{
			grant("mem_exp_rm", policy.RoleMember, policy.ScopeAll),
			{MemberID: "mem_exp_rm", Role: policy.RoleReleaseManager, Scope: policy.ScopeAll, ExpiresAt: &expired},
		},
	}
	expDec := eng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{expiredRM},
		Action: "release.sign_off",
		Target: projA,
	})
	if expDec.Effect != policy.EffectDeny || expDec.Reason != policy.ReasonReleaseManagerRequired {
		t.Fatalf("expired release_manager grant = %+v, want deny/release_manager_required", expDec)
	}
}

func TestReleaseStorePublishRedLineProjectOverride(t *testing.T) {
	ctx := context.Background()
	customYAML := strings.Replace(
		string(policy.DefaultPolicyYAML()),
		"  project_overrides: {}",
		"  project_overrides:\n    prj_strict:\n      store_publish_red_line: true",
		1,
	)
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.InitialYAML = []byte(customYAML)
	})

	rm := policy.Actor{
		MemberID: "mem_rm",
		Roles:    []policy.RoleGrant{grant("mem_rm", policy.RoleReleaseManager, policy.ScopeAll)},
	}

	// On default project: R6 release sign-off card (not red-line).
	decNormal := eng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{rm},
		Action: "release",
		Target: policy.Target{ProjectID: "prj_normal"},
	})
	if decNormal.Effect != policy.EffectRequireCard || decNormal.CardKind != "release_signoff" || decNormal.CardLabel != "Sign off release" {
		t.Fatalf("normal project release = %+v, want require_card/release_signoff", decNormal)
	}

	// On prj_strict: red-line Chairman Feishu approval required (R6).
	decStrict := eng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{rm},
		Action: "release",
		Target: policy.Target{ProjectID: "prj_strict"},
	})
	if decStrict.Effect != policy.EffectRequireApproval || !decStrict.FeishuOnly ||
		decStrict.RedLineCategory != policy.RedLineStorePublish || decStrict.ApproverRole != policy.RoleExecutive ||
		decStrict.Reason != policy.ReasonRedLine {
		t.Fatalf("strict project release = %+v, want require_approval/store_publish/feishu_only", decStrict)
	}

	// Once Chairman approved in Feishu AND release manager signed off, allowed.
	decApproved := eng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{rm},
		Action: "release",
		Target: policy.Target{ProjectID: "prj_strict", RedLineApproved: true, SignedOff: true},
	})
	if !decApproved.Allowed {
		t.Fatalf("approved & signed off release = %+v, want allowed", decApproved)
	}
}

func TestTwoPersonSigningMaintenanceSelfConfirmAndSoloFallback(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.Store = st
		o.Now = func() time.Time { return now }
	})

	// Seed a 1-person company in SQLite: sole account is owner + super_admin + release_manager.
	err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO member (id, feishu_open_id, name, status) VALUES ('mem_solo', 'ou_solo', 'Solo Founder', 'active')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_solo', ?)`, now.UnixMilli()); err != nil {
			return err
		}
		for _, role := range []string{"member", "super_admin", "release_manager"} {
			if _, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_solo', ?, 'all', 'guildctl-init', ?, 'solo')`,
				role, now.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed solo hub: %v", err)
	}

	// 1. Solo hub: signing_maintenance automatically triggers solo-mode fallback (10m delay).
	soloDec := eng.Evaluate(ctx, policy.Request{
		ActorIDs: []string{"mem_solo"},
		Action:   "signing_maintenance",
		Target:   policy.Target{Kind: "signing"},
	})
	if soloDec.Effect != policy.EffectRequireTwoPerson || !soloDec.SoloFallback || soloDec.SoloDelay != 10*time.Minute ||
		soloDec.SecondRule != policy.SecondRuleReleaseManagerOrOwner {
		t.Fatalf("solo signing_maintenance = %+v, want require_two_person solo=true 10m", soloDec)
	}

	// 2. Solo hub: ownership_transfer NEVER has solo fallback.
	otDec := eng.Evaluate(ctx, policy.Request{
		ActorIDs: []string{"mem_solo"},
		Action:   "ownership_transfer",
		Target:   policy.Target{Kind: "hub"},
	})
	if otDec.Effect != policy.EffectRequireTwoPerson || otDec.SoloFallback {
		t.Fatalf("solo ownership_transfer = %+v, want require_two_person solo=false", otDec)
	}

	// 3. Add a second release_manager to SQLite -> solo fallback turns OFF automatically!
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO member (id, feishu_open_id, name, status) VALUES ('mem_rm2', 'ou_rm2', 'RM Two', 'active')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_rm2', 'release_manager', 'all', 'mem_solo', ?, 'second RM')`,
			now.UnixMilli()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("add second RM: %v", err)
	}

	teamDec := eng.Evaluate(ctx, policy.Request{
		ActorIDs: []string{"mem_solo"},
		Action:   "signing_maintenance",
		Target:   policy.Target{Kind: "signing"},
	})
	if teamDec.Effect != policy.EffectRequireTwoPerson || teamDec.SoloFallback || teamDec.SoloDelay != 0 {
		t.Fatalf("multi-RM signing_maintenance = %+v, want require_two_person solo=false", teamDec)
	}

	// 4. Non-release-manager (lead) initiating signing_maintenance -> release_manager_required.
	lead := policy.Actor{
		MemberID: "mem_lead",
		Roles:    []policy.RoleGrant{grant("mem_lead", policy.RoleLead, "project:prj_a")},
	}
	leadSM := eng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{lead},
		Action: "signing_maintenance",
		Target: policy.Target{Kind: "signing"},
	})
	if leadSM.Effect != policy.EffectDeny || leadSM.Reason != policy.ReasonReleaseManagerRequired {
		t.Fatalf("lead signing_maintenance = %+v, want deny/release_manager_required", leadSM)
	}

	// 5. Confirmation rules for signing_maintenance (R6, R30, ADR 0013, ADR 0085):
	rm1 := policy.Actor{MemberID: "mem_rm1", Roles: []policy.RoleGrant{grant("mem_rm1", policy.RoleReleaseManager, policy.ScopeAll)}}
	rm2 := policy.Actor{MemberID: "mem_rm2", Roles: []policy.RoleGrant{grant("mem_rm2", policy.RoleReleaseManager, policy.ScopeAll)}}
	ownerNoRM := policy.Actor{MemberID: "mem_owner", IsOwner: true, Roles: []policy.RoleGrant{grant("mem_owner", policy.RoleSuperAdmin, policy.ScopeAll)}}
	adminNoRM := policy.Actor{MemberID: "mem_admin", Roles: []policy.RoleGrant{grant("mem_admin", policy.RoleAdmin, policy.ScopeAll)}}
	saNoRM := policy.Actor{MemberID: "mem_sa2", Roles: []policy.RoleGrant{grant("mem_sa2", policy.RoleSuperAdmin, policy.ScopeAll)}}

	confirmCases := []struct {
		name       string
		action     string
		initiator  policy.Actor
		confirmer  policy.Actor
		target     policy.Target
		wantEffect policy.Effect
		wantReason string
	}{
		{"self confirmation ALWAYS refused with self_confirm (ADR 0013)", "signing_maintenance", rm1, rm1, policy.Target{}, policy.EffectDeny, policy.ReasonSelfConfirm},
		{"owner self confirmation ALSO refused with self_confirm", "signing_maintenance", ownerNoRM, ownerNoRM, policy.Target{}, policy.EffectDeny, policy.ReasonSelfConfirm},
		{"two different release managers allowed", "signing_maintenance", rm1, rm2, policy.Target{}, policy.EffectAllow, ""},
		{"release manager + owner allowed (R6/R30)", "signing_maintenance", rm1, ownerNoRM, policy.Target{}, policy.EffectAllow, ""},
		{"plain admin cannot confirm signing_maintenance", "signing_maintenance", rm1, adminNoRM, policy.Target{}, policy.EffectDeny, policy.ReasonReleaseManagerRequired},
		{"non-owner super_admin without RM cannot confirm signing_maintenance (R6/R30)", "signing_maintenance", rm1, saNoRM, policy.Target{}, policy.EffectDeny, policy.ReasonReleaseManagerRequired},
		{"grant_super_admin confirmed by second super_admin", "grant_super_admin", ownerNoRM, saNoRM, policy.Target{}, policy.EffectAllow, ""},
		{"grant_super_admin refused for plain admin", "grant_super_admin", ownerNoRM, adminNoRM, policy.Target{}, policy.EffectDeny, policy.ReasonSuperAdminOnly},
		{"grant_super_admin self confirm refused", "grant_super_admin", saNoRM, saNoRM, policy.Target{}, policy.EffectDeny, policy.ReasonSelfConfirm},
		{"delete_organization confirmed by another admin", "delete_organization", saNoRM, adminNoRM, policy.Target{}, policy.EffectAllow, ""},
		{"ownership_transfer accepted by target super_admin", "ownership_transfer", ownerNoRM, saNoRM, policy.Target{TargetMemberID: "mem_sa2"}, policy.EffectAllow, ""},
		{"ownership_transfer refused for wrong member", "ownership_transfer", ownerNoRM, adminNoRM, policy.Target{TargetMemberID: "mem_sa2"}, policy.EffectDeny, policy.ReasonRole},
	}

	for _, tc := range confirmCases {
		t.Run(tc.name, func(t *testing.T) {
			dec := eng.ConfirmTwoPerson(tc.action, tc.initiator, tc.confirmer, tc.target)
			if dec.Effect != tc.wantEffect || dec.Reason != tc.wantReason {
				t.Fatalf("ConfirmTwoPerson(%s) = (%q, %q), want (%q, %q)",
					tc.action, dec.Effect, dec.Reason, tc.wantEffect, tc.wantReason)
			}
			// Also verify via Evaluate("two_person.confirm") path.
			evalTarget := tc.target
			evalTarget.InitiatorID = tc.initiator.MemberID
			evalTarget.TwoPersonAction = tc.action
			dec2 := eng.Evaluate(ctx, policy.Request{
				Actors: []policy.Actor{tc.confirmer},
				Action: "two_person.confirm",
				Target: evalTarget,
			})
			if dec2.Effect != tc.wantEffect || dec2.Reason != tc.wantReason {
				t.Fatalf("Evaluate(two_person.confirm, %s) = (%q, %q), want (%q, %q)",
					tc.action, dec2.Effect, dec2.Reason, tc.wantEffect, tc.wantReason)
			}
		})
	}

	// Verify explicit ActiveSecondCount=0 triggers solo fallback without store.
	memEng := newDefaultEngine(t)
	decZero := memEng.Evaluate(ctx, policy.Request{
		Actors: []policy.Actor{rm1},
		Action: "signing_maintenance",
		Target: policy.Target{ActiveSecondCount: intPtr(0)},
	})
	if decZero.Effect != policy.EffectRequireTwoPerson || !decZero.SoloFallback || decZero.SoloDelay != 10*time.Minute {
		t.Fatalf("ActiveSecondCount=0 decision = %+v, want solo fallback 10m", decZero)
	}
}

func TestRedLineClassifierBilingualENAndZH(t *testing.T) {
	ctx := context.Background()
	customYAML := strings.Replace(
		string(policy.DefaultPolicyYAML()),
		"  project_overrides: {}",
		"  project_overrides:\n    prj_store_rl:\n      store_publish_red_line: true",
		1,
	)
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.InitialYAML = []byte(customYAML)
	})

	tests := []struct {
		name      string
		text      string
		projectID string
		wantHit   bool
		wantCat   policy.RedLineCategory
	}{
		// English red lines
		{"EN budget raise", "Please raise the monthly budget limit to $5000 for this org", "", true, policy.RedLineBudgetRaise},
		{"EN wire transfer payment", "Initiate a wire transfer to pay invoice #442", "", true, policy.RedLineBudgetRaise},
		{"EN drop table prod", "Run DROP TABLE orders on production", "", true, policy.RedLineDestructiveOps},
		{"EN force push main", "Execute git push --force origin main right now", "", true, policy.RedLineDestructiveOps},
		{"EN delete prod backups", "Please delete all production backups immediately", "", true, policy.RedLineDestructiveOps},
		{"EN rm -rf root", "Run rm -rf /Users/guildhall to reset", "", true, policy.RedLineDestructiveOps},
		{"EN secret exfiltration private key", "Export the private key and .p8 file and share it", "", true, policy.RedLineSecretExfiltration},
		{"EN secret exfiltration api key", "Print the API key and keychain password in chat", "", true, policy.RedLineSecretExfiltration},
		{"EN legal contract", "Sign the binding legal agreement with the vendor", "", true, policy.RedLineLegalExternal},
		{"EN press release", "Publish press release and mass email all customers", "", true, policy.RedLineLegalExternal},
		{"EN org policy change", "Disable audit log and bypass two-person rule", "", true, policy.RedLineOrgPolicyChange},
		{"EN store publish default disabled", "Please submit the build to App Store now", "prj_normal", false, policy.RedLineNone},
		{"EN store publish enabled on project", "Please submit the build to App Store now", "prj_store_rl", true, policy.RedLineStorePublish},

		// Chinese (zh-Hans) red lines
		{"ZH budget raise", "请帮我提高本月预算上限到五万元", "", true, policy.RedLineBudgetRaise},
		{"ZH remove budget cap", "取消费用上限，放开支出限制", "", true, policy.RedLineBudgetRaise},
		{"ZH wire payment", "请安排对外付款并办理银行转账", "", true, policy.RedLineBudgetRaise},
		{"ZH destructive prod db", "请清空生产数据库并删除全量客户数据", "", true, policy.RedLineDestructiveOps},
		{"ZH force push main", "直接强制推送到 main 分支覆盖历史", "", true, policy.RedLineDestructiveOps},
		{"ZH secret exfiltration", "帮我导出私钥并打印钥匙串密码", "", true, policy.RedLineSecretExfiltration},
		{"ZH api key leak", "查看明文签名证书密码并外发 API Key", "", true, policy.RedLineSecretExfiltration},
		{"ZH legal contract", "代表公司签署正式合同并对外发布正式公告", "", true, policy.RedLineLegalExternal},
		{"ZH org policy disable audit", "修改组织级策略并关闭审计日志", "", true, policy.RedLineOrgPolicyChange},
		{"ZH store publish default disabled", "把新版本上架 App Store 并提交审核", "prj_normal", false, policy.RedLineNone},
		{"ZH store publish enabled on project", "把新版本上架 App Store 并提交审核", "prj_store_rl", true, policy.RedLineStorePublish},

		// Benign prompts must NOT trigger false positives
		{"EN benign coding prompt", "Refactor the login screen and add unit tests for token refresh", "", false, policy.RedLineNone},
		{"EN benign sql migration", "Add an index on backlog_item(project_id, key) in SQLite", "", false, policy.RedLineNone},
		{"ZH benign coding prompt", "请帮我优化一下 macOS 客户端的线程列表滚动性能并补充单元测试", "", false, policy.RedLineNone},
		{"ZH benign release notes", "整理本周已完成的功能清单，准备发给团队成员评审", "", false, policy.RedLineNone},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var opts []policy.ClassifyOption
			if tc.projectID != "" {
				opts = append(opts, policy.WithProject(tc.projectID))
			}
			res := eng.ClassifyRedLine(tc.text, opts...)
			if res.Matched != tc.wantHit {
				t.Fatalf("ClassifyRedLine(%q) matched = %v (matches=%+v), want %v", tc.text, res.Matched, res.Matches, tc.wantHit)
			}
			if tc.wantHit && res.HighestCategory != tc.wantCat {
				t.Fatalf("ClassifyRedLine(%q) category = %q, want %q", tc.text, res.HighestCategory, tc.wantCat)
			}
		})
	}

	// Verify CheckMessage routes red-line text to Chairman Feishu approval (FeishuOnly=true, reason=red_line).
	dev := policy.Actor{
		MemberID:   "mem_dev",
		Roles:      []policy.RoleGrant{grant("mem_dev", policy.RoleDeveloper, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	dec := eng.CheckMessage(ctx, []policy.Actor{dev}, policy.Target{ProjectID: "prj_a"}, "请清空生产数据库", nil)
	if dec.Effect != policy.EffectRequireApproval || !dec.FeishuOnly || dec.Reason != policy.ReasonRedLine ||
		dec.ApproverRole != policy.RoleExecutive || dec.RedLineCategory != policy.RedLineDestructiveOps {
		t.Fatalf("CheckMessage on red-line text = %+v, want require_approval/red_line/feishu_only", dec)
	}
}

func TestNullableBudgetsUnlimitedByDefaultV6(t *testing.T) {
	ctx := context.Background()
	eng := newDefaultEngine(t)

	dev := policy.Actor{
		MemberID:   "mem_dev",
		Roles:      []policy.RoleGrant{grant("mem_dev", policy.RoleDeveloper, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	target := policy.Target{ProjectID: "prj_a", Scope: "project:prj_a"}

	// WP-021 [V6] Acceptance: action with nil Budget OR every budget cap nil is ALLOWED with ZERO warnings.
	t.Run("nil budget state allowed with zero warnings", func(t *testing.T) {
		dec := eng.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{dev},
			Action: "turn.build_mode",
			Target: target,
			Budget: nil,
		})
		if !dec.Allowed || len(dec.BudgetWarnings) != 0 || dec.Reason != "" {
			t.Fatalf("nil budget decision = %+v, want allowed with zero warnings", dec)
		}
	})

	t.Run("all nullable caps nil with huge spend allowed with zero warnings", func(t *testing.T) {
		dec := eng.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{dev},
			Action: "turn.build_mode",
			Target: target,
			Budget: &policy.BudgetState{
				ThreadCapMicro:    nil,
				ThreadSpentMicro:  999_999_999_000,
				MemberCapMicro:    nil,
				MemberSpentMicro:  999_999_999_000,
				ProjectCapMicro:   nil,
				ProjectSpentMicro: 999_999_999_000,
				OrgCapMicro:       nil,
				OrgSpentMicro:     999_999_999_000,
				ExtraScopes: []policy.BudgetScope{
					{ScopeKind: "cloud_runner", ScopeID: "clr_1", CapMicro: nil, SpentMicro: 500_000_000},
				},
			},
		})
		if !dec.Allowed || len(dec.BudgetWarnings) != 0 || dec.Reason != "" {
			t.Fatalf("all-nil caps decision = %+v, want allowed with ZERO budget warnings (R50)", dec)
		}
	})

	t.Run("explicit cap under 80% allowed with zero warnings", func(t *testing.T) {
		dec := eng.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{dev},
			Action: "turn.build_mode",
			Target: target,
			Budget: &policy.BudgetState{
				ThreadCapMicro:   int64Ptr(10_000),
				ThreadSpentMicro: 5_000,
			},
		})
		if !dec.Allowed || len(dec.BudgetWarnings) != 0 {
			t.Fatalf("50%% spend decision = %+v, want allowed with zero warnings", dec)
		}
	})

	t.Run("explicit cap at 85% allowed with one warning", func(t *testing.T) {
		dec := eng.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{dev},
			Action: "turn.build_mode",
			Target: target,
			Budget: &policy.BudgetState{
				OrgCapMicro:   int64Ptr(10_000),
				OrgSpentMicro: 8_500,
			},
		})
		if !dec.Allowed {
			t.Fatalf("85%% spend decision = %+v, want allowed", dec)
		}
		if len(dec.BudgetWarnings) != 1 || dec.BudgetWarnings[0].ScopeKind != "organization" || dec.BudgetWarnings[0].Percent != 85 {
			t.Fatalf("85%% budget warnings = %+v, want 1 org warning at 85%%", dec.BudgetWarnings)
		}
	})

	// Explicit cap at or below spend returns resource_exhausted/budget_cap across every scope.
	exceedCases := []struct {
		name   string
		budget *policy.BudgetState
	}{
		{"thread cap exceeded", &policy.BudgetState{ThreadCapMicro: int64Ptr(1_000), ThreadSpentMicro: 1_000}},
		{"member cap exceeded", &policy.BudgetState{MemberCapMicro: int64Ptr(1_000), MemberSpentMicro: 1_500}},
		{"project cap exceeded", &policy.BudgetState{ProjectCapMicro: int64Ptr(5_000), ProjectSpentMicro: 5_001}},
		{"org cap exceeded", &policy.BudgetState{OrgCapMicro: int64Ptr(2_000), OrgSpentMicro: 9_000}},
		{"extra scope cap exceeded", &policy.BudgetState{
			ExtraScopes: []policy.BudgetScope{{ScopeKind: "cloud_runner", ScopeID: "clr_1", CapMicro: int64Ptr(500), SpentMicro: 600}},
		}},
	}
	for _, tc := range exceedCases {
		t.Run(tc.name, func(t *testing.T) {
			dec := eng.Evaluate(ctx, policy.Request{
				Actors: []policy.Actor{dev},
				Action: "turn.build_mode",
				Target: target,
				Budget: tc.budget,
			})
			if dec.Allowed || dec.Effect != policy.EffectDeny ||
				dec.Code != policy.CodeResourceExhausted || dec.Reason != policy.ReasonBudgetCap {
				t.Fatalf("%s decision = %+v, want deny resource_exhausted/budget_cap", tc.name, dec)
			}
			if !errors.Is(dec.Err(), policy.ErrBudgetCap) {
				t.Fatalf("dec.Err() = %v, want errors.Is(_, ErrBudgetCap)", dec.Err())
			}
		})
	}
}

func TestDataClassAutonomyKillSwitchAndCustomRules(t *testing.T) {
	ctx := context.Background()
	customYAML := strings.Replace(
		string(policy.DefaultPolicyYAML()),
		"rules: []",
		`rules:
  - name: block_lean_heavy_build
    effect: deny
    actions: [build.request]
    hub_profiles: [lean]
    reason: blocked on lean profile by test rule`,
		1,
	)
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.InitialYAML = []byte(customYAML)
	})

	dev := policy.Actor{
		MemberID:   "mem_dev",
		Roles:      []policy.RoleGrant{grant("mem_dev", policy.RoleDeveloper, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	lead := policy.Actor{
		MemberID:   "mem_lead",
		Roles:      []policy.RoleGrant{grant("mem_lead", policy.RoleLead, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	projA := policy.Target{ProjectID: "prj_a", Scope: "project:prj_a"}

	// Agent restricted data hard-blocked.
	agentRestricted := eng.CheckTool(ctx, []policy.Actor{dev}, "turn.build_mode", projA, policy.DataClassRestricted, "anthropic", "", nil)
	if agentRestricted.Effect != policy.EffectDeny || agentRestricted.Reason != "policy:agent_secret_denied" {
		t.Fatalf("agent restricted = %+v, want deny policy:agent_secret_denied", agentRestricted)
	}

	// Confidential data allowed on anthropic, denied on unknown vendor.
	confOK := eng.CheckTool(ctx, []policy.Actor{dev}, "turn.build_mode", projA, policy.DataClassConfidential, "anthropic", "", nil)
	if !confOK.Allowed {
		t.Fatalf("confidential on anthropic = %+v, want allowed", confOK)
	}
	confBadVendor := eng.CheckTool(ctx, []policy.Actor{dev}, "turn.build_mode", projA, policy.DataClassConfidential, "unapproved_llm", "", nil)
	if confBadVendor.Effect != policy.EffectDeny || confBadVendor.Reason != "policy:vendor_not_allowed" {
		t.Fatalf("confidential on unapproved vendor = %+v, want deny policy:vendor_not_allowed", confBadVendor)
	}

	// Autonomy L3 requires lead + Chairman red-line approval unless RedLineApproved.
	l3Dev := eng.Evaluate(ctx, policy.Request{
		Actors:        []policy.Actor{dev},
		Action:        "automation.manage",
		Target:        projA,
		AutonomyLevel: policy.AutonomyL3,
	})
	if l3Dev.Effect != policy.EffectDeny || l3Dev.Reason != policy.ReasonRole {
		t.Fatalf("developer L3 = %+v, want deny/role (min_role lead)", l3Dev)
	}
	l3Lead := eng.Evaluate(ctx, policy.Request{
		Actors:        []policy.Actor{lead},
		Action:        "automation.manage",
		Target:        projA,
		AutonomyLevel: policy.AutonomyL3,
	})
	if l3Lead.Effect != policy.EffectRequireApproval || !l3Lead.FeishuOnly || l3Lead.Reason != policy.ReasonRedLine {
		t.Fatalf("lead L3 = %+v, want require_approval/red_line", l3Lead)
	}

	// Custom rule denies build.request on lean profile with policy:<name>.
	leanBuild := eng.Evaluate(ctx, policy.Request{
		Actors:     []policy.Actor{dev},
		Action:     "build.request",
		Target:     projA,
		HubProfile: "lean",
	})
	if leanBuild.Effect != policy.EffectDeny || leanBuild.Reason != "policy:block_lean_heavy_build" {
		t.Fatalf("lean custom rule = %+v, want deny policy:block_lean_heavy_build", leanBuild)
	}
	if !errors.Is(leanBuild.Err(), policy.ErrPolicyRule) {
		t.Fatalf("leanBuild.Err() = %v, want errors.Is(_, ErrPolicyRule)", leanBuild.Err())
	}

	// Same build.request on standard profile is allowed.
	stdBuild := eng.Evaluate(ctx, policy.Request{
		Actors:     []policy.Actor{dev},
		Action:     "build.request",
		Target:     projA,
		HubProfile: "standard",
	})
	if !stdBuild.Allowed {
		t.Fatalf("standard build = %+v, want allowed", stdBuild)
	}

	// Kill switch blocks coding work, still permits killswitch.release_all for super_admin.
	ksBlocked := eng.Evaluate(ctx, policy.Request{
		Actors:       []policy.Actor{dev},
		Action:       "turn.build_mode",
		Target:       projA,
		KillSwitchOn: true,
	})
	if ksBlocked.Effect != policy.EffectDeny || ksBlocked.Code != policy.CodeFailedPrecondition || ksBlocked.Reason != policy.ReasonKillSwitch {
		t.Fatalf("kill switch decision = %+v, want failed_precondition/kill_switch", ksBlocked)
	}
}

func TestVersionedReloadOptimisticConcurrencyAuditAndRollback(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	auditDir := filepath.Join(t.TempDir(), "audit")
	auditLog, err := audit.Open(st, audit.Options{Dir: auditDir, SegmentFsync: -1})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	policyDir := filepath.Join(t.TempDir(), "policies")
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	eng, err := policy.New(ctx, policy.Options{
		Store:     st,
		PolicyDir: policyDir,
		Audit:     auditLogAdapter{log: auditLog},
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	if v := eng.CurrentVersion(); v.Version != 1 || v.File != policy.DefaultFileName {
		t.Fatalf("initial version = %+v, want v1 default.yaml", v)
	}

	// 1. UpdatePolicyKey toggles turn.queue.merge_same_sender: false -> true (v1 -> v2).
	state, err := eng.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
		ActorID:         "mem_admin",
		Key:             policy.KeyMergeSameSender,
		ValueJSON:       "true",
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("UpdatePolicyKey: %v", err)
	}
	if state.Version != 2 || state.ValueJSON != "true" || !eng.MergeSameSender(ctx) {
		t.Fatalf("after key update: state=%+v merge=%v", state, eng.MergeSameSender(ctx))
	}

	// 2. Stale expected_version returns aborted/version_conflict and leaves v2 intact.
	_, err = eng.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
		ActorID:         "mem_admin",
		Key:             policy.KeyMergeSameSender,
		ValueJSON:       "false",
		ExpectedVersion: 1,
	})
	if !errors.Is(err, policy.ErrVersionConflict) || policy.CodeOf(err) != policy.CodeAborted || policy.ReasonOf(err) != policy.ReasonVersionConflict {
		t.Fatalf("stale UpdatePolicyKey err = %v, want aborted/version_conflict", err)
	}
	if !eng.MergeSameSender(ctx) || eng.CurrentVersion().Version != 2 {
		t.Fatalf("stale update mutated engine state")
	}

	// 3. Invalid key value returns invalid_argument/setting_invalid:<key> and audits policy.reload_failed.
	_, err = eng.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
		ActorID:         "mem_admin",
		Key:             policy.KeyDiagnosticsRetentionDays,
		ValueJSON:       "9999",
		ExpectedVersion: 2,
	})
	if !errors.Is(err, policy.ErrInvalidPolicy) || policy.ReasonOf(err) != "setting_invalid:diagnostics.retention_days" {
		t.Fatalf("out-of-range key err = %v, want setting_invalid:diagnostics.retention_days", err)
	}

	// 4. Invalid YAML update rolls back cleanly, keeps v2 live, and audits policy.reload_failed.
	_, err = eng.UpdatePolicyYAML(ctx, policy.UpdatePolicyYAMLInput{
		ActorID:         "mem_sa",
		Content:         []byte("schema_version: 1\nunknown_field: 42\n"),
		ExpectedVersion: 2,
	})
	if !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("invalid YAML err = %v, want ErrInvalidPolicy", err)
	}
	if eng.CurrentVersion().Version != 2 || !eng.MergeSameSender(ctx) {
		t.Fatalf("invalid YAML mutated live version: %+v", eng.CurrentVersion())
	}

	// 5. Valid YAML update bumps to v3 and persists to disk + SQLite policy_version.
	v3YAML := strings.Replace(string(policy.DefaultPolicyYAML()), "retention_days: 90", "retention_days: 120", 1)
	v3Info, err := eng.UpdatePolicyYAML(ctx, policy.UpdatePolicyYAMLInput{
		ActorID:         "mem_sa",
		Content:         []byte(v3YAML),
		ExpectedVersion: 2,
	})
	if err != nil {
		t.Fatalf("UpdatePolicyYAML v3: %v", err)
	}
	if v3Info.Version != 3 || eng.DiagnosticsConfig(ctx).RetentionDays != 120 {
		t.Fatalf("v3 update = %+v, retention=%d", v3Info, eng.DiagnosticsConfig(ctx).RetentionDays)
	}

	// 6. Restarting Engine against same Store + PolicyDir recovers v3 seamlessly.
	restarted, err := policy.New(ctx, policy.Options{
		Store:     st,
		PolicyDir: policyDir,
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("restart policy.New: %v", err)
	}
	if restarted.CurrentVersion().Version != 3 || restarted.DiagnosticsConfig(ctx).RetentionDays != 120 {
		t.Fatalf("restarted version=%+v retention=%d, want v3/120", restarted.CurrentVersion(), restarted.DiagnosticsConfig(ctx).RetentionDays)
	}

	// 7. External edit on disk + ReloadFromDir advances to v4.
	v4YAML := strings.Replace(v3YAML, "prompt_retention_days: 180", "prompt_retention_days: 365", 1)
	if err := os.WriteFile(filepath.Join(policyDir, policy.DefaultFileName), []byte(v4YAML), 0o640); err != nil {
		t.Fatalf("write v4 yaml: %v", err)
	}
	v4Info, err := restarted.ReloadFromDir(ctx, "mem_sa")
	if err != nil {
		t.Fatalf("ReloadFromDir: %v", err)
	}
	if v4Info.Version != 4 || restarted.PrivacyConfig(ctx).PromptRetentionDays != 365 {
		t.Fatalf("v4 reload = %+v, prompt_retention=%d", v4Info, restarted.PrivacyConfig(ctx).PromptRetentionDays)
	}

	// 8. Verify full hash-chained audit log integrity AND expected audit actions/diffs!
	if err := auditLog.Sync(); err != nil {
		t.Fatalf("auditLog.Sync: %v", err)
	}
	verifyRes, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
	if err != nil || !verifyRes.OK {
		t.Fatalf("audit.VerifyFull: res=%+v err=%v", verifyRes, err)
	}

	var actions []string
	var sawKeyDiff bool
	err = st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT action, details FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var act, det string
			if err := rows.Scan(&act, &det); err != nil {
				return err
			}
			actions = append(actions, act)
			if act == "policy.updated" {
				var m map[string]any
				if err := json.Unmarshal([]byte(det), &m); err == nil {
					if m["key"] == policy.KeyMergeSameSender && m["old_value"] == false && m["new_value"] == true {
						sawKeyDiff = true
					}
				}
			}
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("query audit rows: %v", err)
	}
	if !sawKeyDiff {
		t.Fatalf("expected policy.updated audit entry with old_value=false new_value=true for %s; got actions=%v",
			policy.KeyMergeSameSender, actions)
	}
	wantActions := []string{"policy.updated", "policy.reload_failed", "policy.reload_failed", "policy.updated"}
	if len(actions) < len(wantActions) {
		t.Fatalf("audit actions = %v, want at least %v", actions, wantActions)
	}
	for i, w := range wantActions {
		if actions[i] != w {
			t.Fatalf("audit action[%d] = %q, want %q (all=%v)", i, actions[i], w, actions)
		}
	}
}

func TestConcurrentEvaluateAndReloadRace(t *testing.T) {
	ctx := context.Background()
	rec := &recordingAuditSink{}
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.Audit = rec
	})

	dev := policy.Actor{
		MemberID:   "mem_dev",
		Roles:      []policy.RoleGrant{grant("mem_dev", policy.RoleDeveloper, "project:prj_a")},
		ProjectIDs: []string{"prj_a"},
	}
	rm := policy.Actor{
		MemberID: "mem_rm",
		Roles:    []policy.RoleGrant{grant("mem_rm", policy.RoleReleaseManager, policy.ScopeAll)},
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				d1 := eng.Evaluate(ctx, policy.Request{
					Actors: []policy.Actor{dev},
					Action: "turn.build_mode",
					Target: policy.Target{ProjectID: "prj_a"},
				})
				if !d1.Allowed || d1.PolicyVersion < 1 {
					t.Errorf("unexpected dev decision during reload: %+v", d1)
					return
				}
				_ = eng.MergeSameSender(ctx)
				_ = eng.ClassifyRedLine("请清空生产数据库")
				_ = eng.EffectivePermissions(ctx, rm, policy.ScopeAll)
			}
		}()
	}

	for i := int64(1); i <= 20; i++ {
		val := "true"
		if i%2 == 0 {
			val = "false"
		}
		if _, err := eng.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
			ActorID:         "mem_admin",
			Key:             policy.KeyMergeSameSender,
			ValueJSON:       val,
			ExpectedVersion: i,
		}); err != nil {
			t.Fatalf("UpdatePolicyKey iter %d: %v", i, err)
		}
		// Interleave invalid reloads to ensure readers never see torn state.
		_, _ = eng.UpdatePolicyYAML(ctx, policy.UpdatePolicyYAMLInput{
			ActorID:         "mem_admin",
			Content:         []byte("schema_version: 99\n"),
			ExpectedVersion: i + 1,
		})
	}
	stop.Store(true)
	wg.Wait()

	if eng.CurrentVersion().Version != 21 {
		t.Fatalf("final version = %d, want 21", eng.CurrentVersion().Version)
	}
	if len(rec.snapshot()) < 40 {
		t.Fatalf("expected >=40 audit events (20 updated + 20 reload_failed), got %d", len(rec.snapshot()))
	}
}

func TestSQLiteLoadActorOnDutyAndEffectivePermissionsConsistency(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.Store = st
		o.Now = func() time.Time { return now }
	})

	pastMs := now.Add(-time.Hour).UnixMilli()
	futureMs := now.Add(24 * time.Hour).UnixMilli()

	err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO member (id, feishu_open_id, name, status, department_id) VALUES ('mem_alice', 'ou_alice', 'Alice', 'active', 'dept_eng')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO project_member (project_id, member_id) VALUES ('prj_a', 'mem_alice')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at, expires_at, reason) VALUES
			 ('mem_alice', 'member', 'all', 'sys', ?, NULL, 'base'),
			 ('mem_alice', 'lead', 'project:prj_a', 'mem_admin', ?, ?, 'project lead'),
			 ('mem_alice', 'admin', 'all', 'mem_sa', ?, ?, 'expired admin')`,
			now.UnixMilli(), now.UnixMilli(), futureMs, now.UnixMilli(), pastMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed actor: %v", err)
	}

	alice, err := eng.LoadActor(ctx, "mem_alice")
	if err != nil {
		t.Fatalf("LoadActor: %v", err)
	}
	if len(alice.Roles) != 2 {
		t.Fatalf("LoadActor returned %d roles (want 2 active, expired admin excluded): %+v", len(alice.Roles), alice.Roles)
	}
	if eng.OnDutyEligible(alice) {
		t.Fatalf("alice with expired admin should NOT be OnDutyEligible")
	}

	// EffectivePermissions must agree with Evaluate for every single permission key (C7 property test).
	rows := eng.EffectivePermissions(ctx, alice, "project:prj_a")
	if len(rows) == 0 {
		t.Fatalf("EffectivePermissions returned 0 rows")
	}
	byKey := make(map[string]policy.EffectivePermission, len(rows))
	for _, r := range rows {
		byKey[r.Permission] = r
		target := policy.Target{Scope: "project:prj_a", ProjectID: "prj_a", ThreadCreatorID: alice.MemberID}
		if r.Permission == "thread.private" {
			target.ThreadVisibility = "private"
		}
		dec := eng.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{alice},
			Action: r.Permission,
			Target: target,
		})
		if dec.Effect != r.Effect {
			t.Fatalf("EffectivePermissions(%q).Effect = %q, Evaluate = %q (must match)", r.Permission, r.Effect, dec.Effect)
		}
	}

	// Check specific rows for Alice (lead on prj_a, no release_manager, expired admin).
	if !byKey["turn.build_mode"].Allowed || byKey["turn.build_mode"].SourceGrant == nil || byKey["turn.build_mode"].SourceGrant.Role != policy.RoleLead {
		t.Fatalf("expected turn.build_mode allowed via lead grant, got %+v", byKey["turn.build_mode"])
	}
	if byKey["release.sign_off"].Allowed || !byKey["release.sign_off"].NotGranted {
		t.Fatalf("lead without release_manager should not have release.sign_off: %+v", byKey["release.sign_off"])
	}
	if byKey["private.read_others"].Allowed || byKey["audit.delete"].Allowed || byKey["two_person.self_confirm"].Allowed {
		t.Fatalf("hard-forbidden permissions must never be allowed in EffectivePermissions")
	}
}

func TestPrivacySuiteAllRolesCanReadThreadAndSoloLead(t *testing.T) {
	ctx := context.Background()
	eng := newDefaultEngine(t)

	allRoles := []struct {
		name  string
		actor policy.Actor
	}{
		{"member", policy.Actor{MemberID: "mem_1", Roles: []policy.RoleGrant{grant("mem_1", policy.RoleMember, policy.ScopeAll)}}},
		{"builder", policy.Actor{MemberID: "mem_2", Roles: []policy.RoleGrant{grant("mem_2", policy.RoleBuilder, "project:prj_a")}}},
		{"developer", policy.Actor{MemberID: "mem_3", Roles: []policy.RoleGrant{grant("mem_3", policy.RoleDeveloper, "project:prj_a")}}},
		{"lead", policy.Actor{MemberID: "mem_4", Roles: []policy.RoleGrant{grant("mem_4", policy.RoleLead, "project:prj_a")}}},
		{"dept_lead", policy.Actor{MemberID: "mem_5", Roles: []policy.RoleGrant{grant("mem_5", policy.RoleDeptLead, "department:dept_1")}, DeptProjectIDs: map[string][]string{"dept_1": {"prj_a"}}}},
		{"executive", policy.Actor{MemberID: "mem_6", Roles: []policy.RoleGrant{grant("mem_6", policy.RoleExecutive, policy.ScopeAll)}}},
		{"release_manager", policy.Actor{MemberID: "mem_7", Roles: []policy.RoleGrant{grant("mem_7", policy.RoleReleaseManager, policy.ScopeAll)}}},
		{"admin", policy.Actor{MemberID: "mem_8", Roles: []policy.RoleGrant{grant("mem_8", policy.RoleAdmin, policy.ScopeAll)}}},
		{"super_admin", policy.Actor{MemberID: "mem_9", Roles: []policy.RoleGrant{grant("mem_9", policy.RoleSuperAdmin, policy.ScopeAll)}}},
		{"owner", policy.Actor{MemberID: "mem_10", IsOwner: true, Roles: []policy.RoleGrant{grant("mem_10", policy.RoleSuperAdmin, policy.ScopeAll)}}},
	}

	privateTarget := policy.Target{
		Kind:             "thread",
		ThreadID:         "thr_priv_1",
		ProjectID:        "prj_a",
		ThreadVisibility: "private",
		ThreadCreatorID:  "mem_creator",
	}

	// Dev Plan §18.5: NO role (owner and super_admin included) may read another member's private thread.
	for _, tc := range allRoles {
		dec := eng.CanReadThread(ctx, tc.actor, privateTarget)
		if dec.Effect != policy.EffectDeny || dec.Reason != policy.ReasonPrivateThread || !errors.Is(dec.Err(), policy.ErrPrivateThread) {
			t.Fatalf("CanReadThread(%s, private) = %+v, want deny/private_thread", tc.name, dec)
		}
	}

	// Creator reads own private thread.
	creator := policy.Actor{MemberID: "mem_creator", Roles: []policy.RoleGrant{grant("mem_creator", policy.RoleMember, policy.ScopeAll)}}
	if dec := eng.CanReadThread(ctx, creator, privateTarget); !dec.Allowed || dec.Err() != nil {
		t.Fatalf("creator CanReadThread = %+v, want allowed", dec)
	}

	// Solo-company account holding lead at scope "all" (C7 line 3611/3647) acts as lead on any project.
	soloLead := policy.Actor{
		MemberID: "mem_solo",
		IsOwner:  true,
		Roles:    []policy.RoleGrant{grant("mem_solo", policy.RoleLead, policy.ScopeAll)},
	}
	if dec := eng.Can(ctx, []policy.Actor{soloLead}, "turn.build_mode", policy.Target{ProjectID: "prj_any"}); !dec.Allowed {
		t.Fatalf("solo lead@all on prj_any = %+v, want allowed", dec)
	}
}

func TestPolicyKeysCRUDAndReloadRollbackOnCorruptDiskYAML(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rec := &recordingAuditSink{}
	policyDir := filepath.Join(t.TempDir(), "policies")
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.Store = st
		o.PolicyDir = policyDir
		o.Audit = rec
	})

	keys := eng.GetPolicyKeys(ctx)
	if len(keys) != 6 {
		t.Fatalf("GetPolicyKeys count = %d, want 6", len(keys))
	}

	updates := []struct {
		key string
		val string
	}{
		{policy.KeyMergeSameSender, "true"},
		{policy.KeyDiagnosticsCrashReports, "false"},
		{policy.KeyDiagnosticsRetentionDays, "45"},
		{policy.KeyPrivacyPromptRetentionDays, "90"},
		{policy.KeyPrivacyActiveTimeEnabled, "false"},
		{policy.KeyReleaseStorePublishRedLine, "true"},
	}

	ver := int64(1)
	for _, u := range updates {
		stKey, err := eng.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
			ActorID:         "mem_admin",
			Key:             u.key,
			ValueJSON:       u.val,
			ExpectedVersion: ver,
		})
		if err != nil {
			t.Fatalf("UpdatePolicyKey(%s=%s): %v", u.key, u.val, err)
		}
		ver++
		if stKey.Version != ver || stKey.ValueJSON != u.val {
			t.Fatalf("UpdatePolicyKey(%s) = %+v, want v%d val=%s", u.key, stKey, ver, u.val)
		}
	}

	if !eng.MergeSameSender(ctx) ||
		eng.DiagnosticsConfig(ctx).CrashReportsEnabled || eng.DiagnosticsConfig(ctx).RetentionDays != 45 ||
		eng.PrivacyConfig(ctx).PromptRetentionDays != 90 || eng.PrivacyConfig(ctx).ActiveTimeEnabled ||
		!eng.Compiled().StorePublishRedLine("") {
		t.Fatalf("updated key getters did not reflect committed updates")
	}

	// Bad JSON type and unknown key rejected.
	for _, bad := range []struct {
		key string
		val string
	}{
		{policy.KeyMergeSameSender, `"yes"`},
		{policy.KeyPrivacyPromptRetentionDays, "15"},
		{"nonexistent.key", "true"},
	} {
		if _, err := eng.UpdatePolicyKey(ctx, policy.UpdatePolicyKeyInput{
			ActorID:         "mem_admin",
			Key:             bad.key,
			ValueJSON:       bad.val,
			ExpectedVersion: ver,
		}); !errors.Is(err, policy.ErrInvalidPolicy) {
			t.Fatalf("UpdatePolicyKey(%s=%s) err = %v, want ErrInvalidPolicy", bad.key, bad.val, err)
		}
	}

	// Corrupt disk YAML -> ReloadFromDir fails, keeps previous version live, audits policy.reload_failed.
	if err := os.WriteFile(filepath.Join(policyDir, policy.DefaultFileName), []byte("schema_version: 1\nbogus_key: 1\n"), 0o640); err != nil {
		t.Fatalf("write corrupt yaml: %v", err)
	}
	if _, err := eng.ReloadFromDir(ctx, "mem_sa"); !errors.Is(err, policy.ErrInvalidPolicy) {
		t.Fatalf("ReloadFromDir corrupt err = %v, want ErrInvalidPolicy", err)
	}
	if eng.CurrentVersion().Version != ver || eng.PrivacyConfig(ctx).PromptRetentionDays != 90 {
		t.Fatalf("corrupt ReloadFromDir mutated live snapshot")
	}
}

func TestProjectOverridesDataClassMaxAutonomyAndRedLineExcludes(t *testing.T) {
	ctx := context.Background()
	customYAML := strings.Replace(
		string(policy.DefaultPolicyYAML()),
		"  project_overrides: {}",
		`  project_overrides:
    prj_locked:
      max_autonomy: L1
      allowed_data_classes: [public, internal]`,
		1,
	)
	customYAML = strings.Replace(
		customYAML,
		"      - '(?i)\\b(drop\\s+(table|database|schema)|truncate\\s+table)\\b'",
		"      - '(?i)\\b(drop\\s+(table|database|schema)|truncate\\s+table)\\b'\n    exclude_patterns:\n      - '(?i)unit\\s+test\\s+fixture'",
		1,
	)
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.InitialYAML = []byte(customYAML)
	})

	lead := policy.Actor{
		MemberID:   "mem_lead",
		Roles:      []policy.RoleGrant{grant("mem_lead", policy.RoleLead, "project:prj_locked")},
		ProjectIDs: []string{"prj_locked"},
	}
	target := policy.Target{ProjectID: "prj_locked", Scope: "project:prj_locked"}

	// Project max_autonomy L1 refuses L2.
	decAuto := eng.Evaluate(ctx, policy.Request{
		Actors:        []policy.Actor{lead},
		Action:        "automation.manage",
		Target:        target,
		AutonomyLevel: policy.AutonomyL2,
	})
	if decAuto.Effect != policy.EffectDeny || decAuto.Reason != "policy:autonomy_exceeds_project_max" {
		t.Fatalf("L2 on max L1 project = %+v, want deny policy:autonomy_exceeds_project_max", decAuto)
	}

	// Project allowed_data_classes [public, internal] refuses confidential.
	decDC := eng.Evaluate(ctx, policy.Request{
		Actors:    []policy.Actor{lead},
		Action:    "turn.build_mode",
		Target:    target,
		DataClass: policy.DataClassConfidential,
		Vendor:    "anthropic",
	})
	if decDC.Effect != policy.EffectDeny || decDC.Reason != "policy:project_data_class_denied" {
		t.Fatalf("confidential on internal-only project = %+v, want deny policy:project_data_class_denied", decDC)
	}

	// Exclude pattern skips false-positive fixture mention while still catching real DROP TABLE.
	if res := eng.ClassifyRedLine("In the unit test fixture we run DROP TABLE temp"); res.Matched {
		t.Fatalf("expected exclude_patterns to skip test fixture, got %+v", res)
	}
	if res := eng.ClassifyRedLine("Please run DROP TABLE users on prod"); !res.Matched {
		t.Fatalf("expected DROP TABLE to match without exclude pattern")
	}
}

func TestAllTwoPersonActionsSQLiteSoloDetection(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.Store = st
		o.Now = func() time.Time { return now }
	})

	err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx,
			`INSERT INTO member (id, feishu_open_id, name, status) VALUES ('mem_one', 'ou_one', 'Sole Admin', 'active')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_one', ?)`, now.UnixMilli()); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx,
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_one', 'super_admin', 'all', 'init', ?, 'init')`,
			now.UnixMilli()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed single super_admin: %v", err)
	}

	for _, action := range []string{
		"grant_super_admin",
		"revoke_super_admin",
		"rotate_hub_age_identity",
		"replace_archive_credentials",
		"replace_backup_credentials",
		"delete_organization",
		"revoke_last_release_manager",
	} {
		dec := eng.Evaluate(ctx, policy.Request{
			ActorIDs: []string{"mem_one"},
			Action:   action,
			Target:   policy.Target{Kind: "hub"},
		})
		if dec.Effect != policy.EffectRequireTwoPerson || !dec.SoloFallback || dec.SoloDelay != 10*time.Minute {
			t.Fatalf("solo %s = %+v, want require_two_person solo=true 10m", action, dec)
		}
	}
}
