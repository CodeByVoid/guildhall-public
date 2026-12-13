package handover_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type fakeFeishuGroupPort struct {
	mu          sync.Mutex
	owners      map[string]string // chatID -> owner memberID
	assignCalls []string          // "chatID->toMemberID"
}

func newFakeFeishuGroupPort() *fakeFeishuGroupPort {
	return &fakeFeishuGroupPort{owners: make(map[string]string)}
}

func (f *fakeFeishuGroupPort) ListAdministeredGroups(_ context.Context, memberID, _ string, projectGroups []handover.ProjectFeishuGroup) ([]handover.FeishuGroupInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []handover.FeishuGroupInfo
	for _, pg := range projectGroups {
		if f.owners[pg.ChatID] == memberID {
			out = append(out, handover.FeishuGroupInfo{
				ChatID:      pg.ChatID,
				ProjectID:   pg.ProjectID,
				ProjectName: pg.ProjectName,
				GroupName:   pg.ProjectName + " Chat",
			})
		}
	}
	return out, nil
}

func (f *fakeFeishuGroupPort) AssignGroupOwner(_ context.Context, chatID, toMemberID, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.owners[chatID] = toMemberID
	f.assignCalls = append(f.assignCalls, chatID+"->"+toMemberID)
	return nil
}

func (f *fakeFeishuGroupPort) IsGroupOwnerChanged(_ context.Context, chatID, oldMemberID, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.owners[chatID] != oldMemberID, nil
}

type fakeApprovalPort struct {
	mu         sync.Mutex
	pending    map[string]handover.DiscoveredApproval
	ownerByRef map[string]string
	reassigned map[string]string
	cancelled  map[string]bool
}

func newFakeApprovalPort() *fakeApprovalPort {
	return &fakeApprovalPort{
		pending:    make(map[string]handover.DiscoveredApproval),
		ownerByRef: make(map[string]string),
		reassigned: make(map[string]string),
		cancelled:  make(map[string]bool),
	}
}

func (f *fakeApprovalPort) ListPendingApprovals(_ context.Context, memberID string) ([]handover.DiscoveredApproval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []handover.DiscoveredApproval
	for ref, ap := range f.pending {
		if f.ownerByRef[ref] == memberID && !f.cancelled[ref] {
			out = append(out, ap)
		}
	}
	return out, nil
}

func (f *fakeApprovalPort) ReassignApproval(_ context.Context, ref, toMemberID, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reassigned[ref] = toMemberID
	f.ownerByRef[ref] = toMemberID
	return nil
}

func (f *fakeApprovalPort) CancelApproval(_ context.Context, ref, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelled[ref] = true
	return nil
}

func (f *fakeApprovalPort) IsApprovalResolved(_ context.Context, ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancelled[ref] || f.reassigned[ref] != "", nil
}

type unitEnv struct {
	t            *testing.T
	ctx          context.Context
	dir          string
	devinfoDir   string
	clock        *testkit.FakeClock
	st           *store.Store
	aud          *audit.Log
	pol          *policy.Engine
	odSvc        *onduty.Service
	alSvc        *alerts.Service
	feishuGroups *fakeFeishuGroupPort
	approvals    *fakeApprovalPort
	devinfoPort  *handover.FileDevinfoRecipients
	svc          *handover.Service
}

func newUnitEnv(t *testing.T, cfg handover.Config) *unitEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	devinfoDir := filepath.Join(dir, "guild-devinfo")
	clk := testkit.NewClock(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	nowMs := clk.UnixMilli()
	// Seed organization, projects, and members:
	//  - mem_owner:    active super_admin + owner
	//  - mem_admin:    active admin
	//  - mem_admin2:   active admin (reassignment target for on-duty/walls/providers)
	//  - mem_alice:    active builder(prj_a) + release_manager + lead(prj_a)
	//  - mem_builder:  active builder(prj_a)
	//  - mem_plain:    active member (no builder role)
	//  - mem_rm2:      active release_manager
	//  - mem_inactive: deactivated member
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, feishu_group_id, created_at) VALUES ('prj_a', 'org_1', 'Alpha', 'build', 'oc_alpha_grp', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, feishu_group_id, created_at) VALUES ('prj_b', 'org_1', 'Beta', 'build', 'oc_beta_grp', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_owner', 'ou_owner', 'Owner Wei', 'en', 'wei', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_admin', 'ou_admin', 'Admin Wu', 'en', 'wu', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_admin2', 'ou_admin2', 'Admin Lin', 'en', 'lin', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_alice', 'ou_alice', 'Alice Chen', 'en', 'alice-gh', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_builder', 'ou_builder', 'Bob Builder', 'en', 'bob-gh', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_plain', 'ou_plain', 'Charlie Member', 'en', 'charlie-gh', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_rm2', 'ou_rm2', 'Dana Release', 'en', 'dana-gh', 'active', 1)`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, github_login, status, version) VALUES ('mem_inactive', 'ou_inactive', 'Former Eve', 'en', 'eve-gh', 'deactivated', 1)`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin2', 'admin', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_alice', 'lead', 'project:prj_a', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_alice', 'release_manager', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_builder', 'builder', 'project:prj_a', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_plain', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_rm2', 'release_manager', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_a', 'mem_alice'), ('prj_a', 'mem_builder'), ('prj_a', 'mem_plain')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed unit env: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	fg := newFakeFeishuGroupPort()
	ap := newFakeApprovalPort()
	devPort := handover.NewFileDevinfoRecipients(devinfoDir, st, clk.Now)

	svc, err := handover.New(st, cfg, handover.Deps{
		Policy:       handover.NewPolicyAuthorizer(pol),
		Audit:        handover.NewAuditLogSink(aud),
		Alerts:       handover.NewAlertsServiceRaiser(alSvc),
		Approvals:    ap,
		Devinfo:      devPort,
		FeishuGroups: fg,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("handover.New: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	return &unitEnv{
		t:            t,
		ctx:          ctx,
		dir:          dir,
		devinfoDir:   devinfoDir,
		clock:        clk,
		st:           st,
		aud:          aud,
		pol:          pol,
		odSvc:        odSvc,
		alSvc:        alSvc,
		feishuGroups: fg,
		approvals:    ap,
		devinfoPort:  devPort,
		svc:          svc,
	}
}

func (e *unitEnv) writeRecipientsYAML(content string) {
	e.t.Helper()
	keysDir := filepath.Join(e.devinfoDir, "keys")
	if err := os.MkdirAll(keysDir, 0o700); err != nil {
		e.t.Fatalf("mkdir keys: %v", err)
	}
	if err := os.WriteFile(filepath.Join(keysDir, "recipients.yaml"), []byte(content), 0o600); err != nil {
		e.t.Fatalf("write recipients.yaml: %v", err)
	}
}

func (e *unitEnv) verifyAudit() {
	e.t.Helper()
	rep, err := audit.Verify(e.ctx, e.st)
	if err != nil || !rep.OK {
		e.t.Fatalf("audit.Verify failed: ok=%v err=%v mismatch=%+v", rep.OK, err, rep.Mismatch)
	}
}

func TestManualStartIdempotencyAndAllTenItemKinds(t *testing.T) {
	e := newUnitEnv(t, handover.Config{})
	nowMs := e.clock.UnixMilli()

	// Seed ALL 10 handover_item.kind resources for mem_alice:
	// 1. automation
	// 2. approval (two_person_request)
	// 3. signoff (release approval_ref + Held build_job)
	// 4. on_duty_slot
	// 5. provider_login (provider_account + provider.login audit row)
	// 6. wall_pairing
	// 7. lock (lock + turn)
	// 8. devinfo_recipient (keys/recipients.yaml)
	// 9. feishu_group (project.feishu_group_id + fakeFeishuGroupPort)
	// 10. build_node
	e.writeRecipientsYAML(`recipients:
  - name: rm-alice-gh
    age: age1alicepublickeyexample0000000000000000000000000000000000000
    role: release_manager
    member: mem_alice
    added: "2026-12-01"
`)
	e.feishuGroups.owners["oc_alpha_grp"] = "mem_alice"

	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state)
			  VALUES ('aut_1', 'prj_a', 'mem_alice', 1, 'L1', '{}', 'active')`, nil},
			{`INSERT INTO two_person_request (id, action, target, payload_json, initiator_id, initiated_at, expires_at, needs_super_admin, state)
			  VALUES ('tpr_1', 'delete_organization', 'org_1', '{}', 'mem_alice', ?, ?, 0, 'pending')`, []any{nowMs, nowMs + 86400000}},
			{`INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s, approval_ref_id)
			  VALUES ('job_rel_1', 'release', 'prj_a', 'mem_alice', 'normal', 'Held', ?, 'make release', 600, 'apr_rel_1')`, []any{nowMs}},
			{`INSERT INTO approval_ref (id, category, origin_id, state, deadline)
			  VALUES ('apr_rel_1', 'release_signoff', 'job_rel_1', 'pending', ?)`, []any{nowMs + 86400000}},
			{`INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, enabled)
			  VALUES ('odr_1', 'Primary', 'UTC', 'custom', '09:00', 1)`, nil},
			{`INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at)
			  VALUES ('ods_1', 'odr_1', 'mem_alice', 'primary', ?, ?)`, []any{nowMs + 3600000, nowMs + 7*86400000}},
			{`INSERT INTO provider_account (id, org_id, vendor, mode, label, enabled)
			  VALUES ('pva_1', 'org_1', 'anthropic', 'subscription', 'Team Claude', 1)`, nil},
			{`INSERT INTO wall_device (id, name, scope, mode, token_hash, paired_by, last_seen)
			  VALUES ('wal_1', 'Lobby TV', 'all', 'full', 'sha256_wall_tok', 'mem_alice', ?)`, []any{nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_1', 'prj_a', 'shared', 'mem_alice', 'Build fix', 'open', ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, started_at)
			  VALUES ('trn_1', 'thr_1', 'mem_alice', 'Running', ?)`, []any{nowMs}},
			{`INSERT INTO lock (resource, holder_turn_id, holder_boot_id, holder_pid, fencing_token, lease_expires_at, heartbeat_at)
			  VALUES ('branch:repo_1:main', 'trn_1', 'boot_1', 1234, 7, ?, ?)`, []any{nowMs + 60000, nowMs}},
			{`INSERT INTO build_nodes (id, name, owner_member_id, os, state, created_by, created_at)
			  VALUES ('nod_1', 'alice-macbook', 'mem_alice', 'macos', 'online', 'mem_alice', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(e.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed resources: %v", err)
	}
	if _, err := e.aud.Append(e.ctx, audit.Entry{
		Actor:   "mem_alice",
		Action:  "provider.login",
		Target:  "pva_1",
		Details: map[string]any{"vendor": "anthropic"},
	}); err != nil {
		t.Fatalf("seed provider.login audit: %v", err)
	}

	// Non-admin cannot call GetHandover.
	if _, err := e.svc.GetHandover(e.ctx, handover.GetHandoverInput{
		ActorID:  "mem_plain",
		MemberID: "mem_alice",
	}); !errors.Is(err, handover.ErrRoleDenied) {
		t.Fatalf("non-admin GetHandover err = %v, want ErrRoleDenied", err)
	}

	// GetHandover without Start returns ErrNotFound when no handover exists.
	if _, err := e.svc.GetHandover(e.ctx, handover.GetHandoverInput{
		ActorID:  "mem_admin",
		MemberID: "mem_alice",
	}); !errors.Is(err, handover.ErrNotFound) {
		t.Fatalf("GetHandover before start err = %v, want ErrNotFound", err)
	}

	// Mobile/H5 GetHandover with Start=true is refused with desktop_required.
	if _, err := e.svc.GetHandover(e.ctx, handover.GetHandoverInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindH5,
		MemberID:   "mem_alice",
		Start:      true,
	}); !errors.Is(err, handover.ErrDesktopRequired) {
		t.Fatalf("H5 manual start err = %v, want ErrDesktopRequired", err)
	}

	// Desktop GetHandover with Start=true starts a manual handover discovering all 10 kinds.
	hnd, err := e.svc.GetHandover(e.ctx, handover.GetHandoverInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		MemberID:   "mem_alice",
		Start:      true,
	})
	if err != nil {
		t.Fatalf("GetHandover(Start: true): %v", err)
	}
	if hnd.Reason != handover.ReasonManual || hnd.State != handover.StateOpen {
		t.Fatalf("unexpected handover header: reason=%s state=%s", hnd.Reason, hnd.State)
	}
	if len(hnd.Items) != 10 || hnd.OpenItems != 10 {
		t.Fatalf("expected 10 items (all 10 DB kinds), got len=%d open=%d", len(hnd.Items), hnd.OpenItems)
	}

	byKind := make(map[string]handover.Item, len(hnd.Items))
	for _, it := range hnd.Items {
		byKind[it.Kind] = it
	}
	wantKinds := []string{
		handover.KindAutomation, handover.KindApproval, handover.KindSignoff,
		handover.KindOnDutySlot, handover.KindProviderLogin, handover.KindWallPairing,
		handover.KindLock, handover.KindDevinfoRecipient, handover.KindFeishuGroup,
		handover.KindBuildNode,
	}
	for _, k := range wantKinds {
		if _, ok := byKind[k]; !ok {
			t.Errorf("missing expected handover item kind %q", k)
		}
	}

	// Idempotency: add a 2nd automation and call StartHandover again — must reuse the SAME
	// handover ID and append only the 1 new automation without duplicating the existing 10 items.
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(e.ctx, `
			INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state)
			VALUES ('aut_2', 'prj_a', 'mem_alice', 1, 'L1', '{}', 'active')`)
		return err
	}); err != nil {
		t.Fatalf("insert aut_2: %v", err)
	}
	hnd2, err := e.svc.StartHandover(e.ctx, handover.StartInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		MemberID:   "mem_alice",
		Reason:     handover.ReasonManual,
	})
	if err != nil {
		t.Fatalf("idempotent StartHandover: %v", err)
	}
	if hnd2.ID != hnd.ID {
		t.Fatalf("idempotent StartHandover created new ID %s, want %s", hnd2.ID, hnd.ID)
	}
	if len(hnd2.Items) != 11 || hnd2.OpenItems != 11 {
		t.Fatalf("expected 11 items after appending 1 new automation, got len=%d open=%d", len(hnd2.Items), hnd2.OpenItems)
	}

	// Verify reassign validation rules across kinds:
	// - signoff to non-release_manager refused with release_manager_required
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindSignoff].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_plain",
	}); !errors.Is(err, handover.ErrReleaseManagerRequired) {
		t.Fatalf("signoff reassign to non-RM err = %v, want ErrReleaseManagerRequired", err)
	}
	// - signoff to active release_manager succeeds
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindSignoff].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_rm2",
	}); err != nil {
		t.Fatalf("signoff reassign to mem_rm2: %v", err)
	}

	// - lock cannot be reassigned
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindLock].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_admin2",
	}); !errors.Is(err, handover.ErrInvalidArgument) {
		t.Fatalf("lock reassign err = %v, want ErrInvalidArgument", err)
	}

	// - devinfo_recipient cannot be reassigned
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindDevinfoRecipient].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_rm2",
	}); !errors.Is(err, handover.ErrInvalidArgument) {
		t.Fatalf("devinfo_recipient reassign err = %v, want ErrInvalidArgument", err)
	}

	// - feishu_group to non-lead/non-admin refused; to admin succeeds and invokes FeishuGroupPort
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindFeishuGroup].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_plain",
	}); !errors.Is(err, handover.ErrRoleDenied) {
		t.Fatalf("feishu_group reassign to plain member err = %v, want ErrRoleDenied", err)
	}
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindFeishuGroup].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_admin2",
	}); err != nil {
		t.Fatalf("feishu_group reassign to mem_admin2: %v", err)
	}
	if !slices.Contains(e.feishuGroups.assignCalls, "oc_alpha_grp->mem_admin2") {
		t.Fatalf("expected FeishuGroupPort.AssignGroupOwner call, got %v", e.feishuGroups.assignCalls)
	}

	// - reassigning to deactivated member refused with member_deactivated
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindBuildNode].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_inactive",
	}); !errors.Is(err, handover.ErrMemberDeactivated) {
		t.Fatalf("reassign to deactivated member err = %v, want ErrMemberDeactivated", err)
	}

	// - on_duty_slot to non-admin refused; to active admin succeeds
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindOnDutySlot].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_plain",
	}); !errors.Is(err, handover.ErrRoleDenied) {
		t.Fatalf("on_duty_slot reassign to non-admin err = %v, want ErrRoleDenied", err)
	}
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindOnDutySlot].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_admin2",
	}); err != nil {
		t.Fatalf("on_duty_slot reassign to mem_admin2: %v", err)
	}

	// - wall_pairing reassign transfers paired_by
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     byKind[handover.KindWallPairing].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_admin2",
	}); err != nil {
		t.Fatalf("wall_pairing reassign: %v", err)
	}
	var pairedBy string
	_ = e.st.Read(e.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(e.ctx, `SELECT paired_by FROM wall_device WHERE id = 'wal_1'`).Scan(&pairedBy)
	})
	if pairedBy != "mem_admin2" {
		t.Fatalf("wall_device.paired_by = %q, want mem_admin2", pairedBy)
	}

	// - ListHandovers returns open handover
	listed, err := e.svc.ListHandovers(e.ctx, "mem_admin", handover.ListHandoversFilter{State: handover.StateOpen})
	if err != nil || len(listed) != 1 || listed[0].ID != hnd.ID {
		t.Fatalf("ListHandovers(open) = %+v, err=%v", listed, err)
	}

	e.verifyAudit()
}

func TestRoleRemovalTriggersAndNoOpWhenNothingOwned(t *testing.T) {
	e := newUnitEnv(t, handover.Config{})
	nowMs := e.clock.UnixMilli()

	// 1. Revoking builder when member owns 0 automations creates NO handover.
	got, err := e.svc.OnRoleRevoked(e.ctx, handover.RoleRemovedInput{
		ActorID:  "mem_admin",
		MemberID: "mem_plain",
		Role:     identity.RoleBuilder,
		Scope:    "project:prj_a",
		Reason:   "cleanup",
	})
	if err != nil {
		t.Fatalf("OnRoleRevoked no-op: %v", err)
	}
	if got != nil {
		t.Fatalf("expected nil handover when member owns 0 items, got %+v", got)
	}

	// 2. Revoking release_manager for mem_alice when they have a devinfo recipient starts role_removed handover.
	e.writeRecipientsYAML(`recipients:
  - name: rm-alice-gh
    age: age1alice000000000000000000000000000000000000000000000000000000
    role: release_manager
    member: mem_alice
    added: "2026-12-01"
`)
	// Simulate grant already deleted by identity.Service.RevokeRole.
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(e.ctx, `DELETE FROM role_grant WHERE member_id = 'mem_alice' AND role = 'release_manager'`)
		return err
	}); err != nil {
		t.Fatalf("delete release_manager grant: %v", err)
	}

	rmHnd, err := e.svc.OnRoleRevoked(e.ctx, handover.RoleRemovedInput{
		ActorID:  "mem_admin",
		MemberID: "mem_alice",
		Role:     identity.RoleReleaseManager,
		Scope:    identity.ScopeAll,
		Reason:   "rotated off release duty",
	})
	if err != nil {
		t.Fatalf("OnRoleRevoked release_manager: %v", err)
	}
	if rmHnd == nil || rmHnd.Reason != handover.ReasonRoleRemoved || len(rmHnd.Items) != 1 || rmHnd.Items[0].Kind != handover.KindDevinfoRecipient {
		t.Fatalf("unexpected release_manager role_removed handover: %+v", rmHnd)
	}

	// 3. Revoking admin while on an active on-duty roster starts role_removed handover via HandleCommittedEvent.
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(e.ctx, `INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, enabled) VALUES ('odr_2', 'Ops', 'UTC', 'custom', '09:00', 1)`); err != nil {
			return err
		}
		if _, err := w.ExecContext(e.ctx, `INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at) VALUES ('ods_adm2', 'odr_2', 'mem_admin2', 'primary', ?, ?)`, nowMs, nowMs+3*86400000); err != nil {
			return err
		}
		_, err := w.ExecContext(e.ctx, `DELETE FROM role_grant WHERE member_id = 'mem_admin2' AND role = 'admin'`)
		return err
	}); err != nil {
		t.Fatalf("seed admin2 on-duty: %v", err)
	}

	rawEv, err := stream.EncodePayload("role.revoked", &v1.RolePayload{
		Grant: &v1.RoleGrant{
			MemberId: "mem_admin2",
			Role:     v1.Role_ROLE_ADMIN,
			Scope:    identity.ScopeAll,
			Reason:   "moved teams",
		},
		By: "mem_owner",
	}, "")
	if err != nil {
		t.Fatalf("encode role.revoked: %v", err)
	}
	if err := e.svc.HandleCommittedEvent(e.ctx, store.CommittedEvent{
		Topic:   handover.TopicHub,
		Type:    "role.revoked",
		Payload: rawEv,
	}); err != nil {
		t.Fatalf("HandleCommittedEvent(role.revoked): %v", err)
	}

	admHnd, err := e.svc.GetHandover(e.ctx, handover.GetHandoverInput{
		ActorID:  "mem_owner",
		MemberID: "mem_admin2",
	})
	if err != nil {
		t.Fatalf("GetHandover(mem_admin2): %v", err)
	}
	if admHnd.Reason != handover.ReasonRoleRemoved || len(admHnd.Items) != 1 || admHnd.Items[0].Kind != handover.KindOnDutySlot {
		t.Fatalf("unexpected admin role_removed handover: %+v", admHnd)
	}

	// 4. Revoking builder in project:prj_a only discovers prj_a automations, not prj_b.
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(e.ctx, `
			INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state) VALUES
			('aut_pa', 'prj_a', 'mem_builder', 1, 'L1', '{}', 'active'),
			('aut_pb', 'prj_b', 'mem_builder', 1, 'L1', '{}', 'active')`); err != nil {
			return err
		}
		_, err := w.ExecContext(e.ctx, `DELETE FROM role_grant WHERE member_id = 'mem_builder' AND role = 'builder' AND scope = 'project:prj_a'`)
		return err
	}); err != nil {
		t.Fatalf("seed builder automations: %v", err)
	}
	bHnd, err := e.svc.OnRoleRevoked(e.ctx, handover.RoleRemovedInput{
		ActorID:  "mem_admin",
		MemberID: "mem_builder",
		Role:     identity.RoleBuilder,
		Scope:    "project:prj_a",
	})
	if err != nil {
		t.Fatalf("OnRoleRevoked builder: %v", err)
	}
	if bHnd == nil || len(bHnd.Items) != 1 || bHnd.Items[0].Ref != "aut_pa" {
		t.Fatalf("expected only prj_a automation aut_pa in scoped role_removed handover, got %+v", bHnd)
	}

	e.verifyAudit()
}

func TestReconcileAutoClosedAndStrictDevinfoWizardGate(t *testing.T) {
	e := newUnitEnv(t, handover.Config{RequireDevinfoWizardDone: true})
	nowMs := e.clock.UnixMilli()

	e.writeRecipientsYAML(`recipients:
  - name: rm-alice-gh
    age: age1alice000000000000000000000000000000000000000000000000000000
    role: release_manager
    member: mem_alice
    added: "2026-12-01"
`)
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(e.ctx, `
			INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state)
			VALUES ('aut_del', 'prj_a', 'mem_alice', 1, 'L1', '{}', 'active')`)
		return err
	}); err != nil {
		t.Fatalf("insert automation: %v", err)
	}

	hnd, err := e.svc.StartHandover(e.ctx, handover.StartInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		MemberID:   "mem_alice",
	})
	if err != nil {
		t.Fatalf("StartHandover: %v", err)
	}
	if len(hnd.Items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(hnd.Items))
	}
	var autItem, devItem handover.Item
	for _, it := range hnd.Items {
		switch it.Kind {
		case handover.KindAutomation:
			autItem = it
		case handover.KindDevinfoRecipient:
			devItem = it
		}
	}

	// With RequireDevinfoWizardDone=true, closing devinfo_recipient before wizard finishes is refused.
	if _, err := e.svc.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     devItem.ID,
		Action:     handover.ActionClose,
	}); !errors.Is(err, handover.ErrChecklistIncomplete) {
		t.Fatalf("strict devinfo close before wizard done err = %v, want ErrChecklistIncomplete", err)
	}

	// Externally delete automation and mark remove_release_manager checklist run as done.
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(e.ctx, `DELETE FROM automation WHERE id = 'aut_del'`); err != nil {
			return err
		}
		_, err := w.ExecContext(e.ctx, `
			INSERT INTO checklist_run (id, kind, subject, started_by, started_at, status, ended_at)
			VALUES ('chk_rm_alice', 'remove_release_manager', 'mem_alice', 'mem_admin', ?, 'done', ?)`, nowMs, nowMs+1000)
		return err
	}); err != nil {
		t.Fatalf("simulate external completion: %v", err)
	}

	rec, err := e.svc.ReconcileAutoClosed(e.ctx, hnd.ID)
	if err != nil {
		t.Fatalf("ReconcileAutoClosed: %v", err)
	}
	if !rec.Completed || len(rec.AutoClosed) != 2 {
		t.Fatalf("expected both items auto-closed & handover completed, got %+v", rec)
	}
	for _, it := range rec.AutoClosed {
		if it.ID == autItem.ID && it.Note != handover.AutoCloseMissingNote {
			t.Fatalf("deleted automation note = %q, want %q", it.Note, handover.AutoCloseMissingNote)
		}
	}
	after, err := e.svc.GetHandover(e.ctx, handover.GetHandoverInput{ActorID: "mem_admin", HandoverID: hnd.ID})
	if err != nil {
		t.Fatalf("GetHandover after reconcile: %v", err)
	}
	if after.State != handover.StateCompleted || after.CompletedAt == nil || after.OpenItems != 0 {
		t.Fatalf("handover not completed after reconcile: %+v", after)
	}
	// Open alert should have been cleared.
	alRes, err := e.alSvc.ListAlerts(e.ctx, "mem_admin", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(alRes.Alerts) != 0 {
		t.Fatalf("expected 0 open alerts after handover completion, got %+v", alRes.Alerts)
	}
	e.verifyAudit()
}

type unitAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	h *handover.AdminHandler
}

func (u *unitAdminHandler) GetHandover(ctx context.Context, req *v1.GetHandoverRequest) (*v1.GetHandoverResponse, error) {
	return u.h.GetHandover(ctx, req)
}

func (u *unitAdminHandler) ResolveHandoverItem(ctx context.Context, req *v1.ResolveHandoverItemRequest) (*v1.ResolveHandoverItemResponse, error) {
	return u.h.ResolveHandoverItem(ctx, req)
}

type staticSessionVerifier struct {
	sessions map[string]identity.Session
}

func (s staticSessionVerifier) VerifyAccessToken(_ context.Context, tok string) (identity.Session, error) {
	if sess, ok := s.sessions[tok]; ok {
		return sess, nil
	}
	return identity.Session{}, identity.ErrTokenExpired
}

func TestConnectRPCHandlersHeaderStartAndErrors(t *testing.T) {
	e := newUnitEnv(t, handover.Config{})

	// Re-instantiate service with SessionVerifier for standalone Connect handler tests.
	ver := staticSessionVerifier{
		sessions: map[string]identity.Session{
			"tok_admin_mac": {MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS, DeviceID: "dev_mac"},
			"tok_admin_ios": {MemberID: "mem_admin", ClientKind: identity.ClientKindIOS, DeviceID: "dev_ios"},
			"tok_super_mac": {MemberID: "mem_owner", ClientKind: identity.ClientKindMacOS, DeviceID: "dev_owner"},
			"tok_plain_mac": {MemberID: "mem_plain", ClientKind: identity.ClientKindMacOS, DeviceID: "dev_plain"},
		},
	}
	svc, err := handover.New(e.st, handover.Config{}, handover.Deps{
		Policy:   handover.NewPolicyAuthorizer(e.pol),
		Audit:    handover.NewAuditLogSink(e.aud),
		Alerts:   handover.NewAlertsServiceRaiser(e.alSvc),
		Sessions: ver,
		Now:      e.clock.Now,
	})
	if err != nil {
		t.Fatalf("handover.New: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(e.ctx, `
			INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state)
			VALUES ('aut_rpc', 'prj_a', 'mem_alice', 1, 'L1', '{}', 'active')`)
		return err
	}); err != nil {
		t.Fatalf("insert automation: %v", err)
	}

	mux := http.NewServeMux()
	srv := connect.NewServer()
	guildhallv1connect.RegisterAdminServiceHandler(srv, &unitAdminHandler{h: handover.NewAdminHandler(svc)})
	connecthttp.Mount(mux, srv)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	cli := guildhallv1connect.NewAdminServiceClient(connect.NewClient(connecthttp.NewTransport(ts.Client(), ts.URL)))

	// Unauthenticated request -> CodeUnauthenticated.
	if _, err := cli.GetHandover(e.ctx, &v1.GetHandoverRequest{MemberId: "mem_alice"}); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated GetHandover code = %v, want Unauthenticated", connect.CodeOf(err))
	}

	// Start via X-GuildHall-Start-Handover header from macOS admin.
	ctxStart, callStart := connect.NewClientContext(e.ctx)
	callStart.RequestHeader().Set("Authorization", "Bearer tok_admin_mac")
	callStart.RequestHeader().Set(handover.HeaderStartHandover, "true")
	resp, err := cli.GetHandover(ctxStart, &v1.GetHandoverRequest{MemberId: "mem_alice"})
	if err != nil {
		t.Fatalf("RPC GetHandover(start): %v", err)
	}
	if len(resp.GetHandover().GetItems()) != 1 {
		t.Fatalf("expected 1 item, got %d", len(resp.GetHandover().GetItems()))
	}
	itemID := resp.GetHandover().GetItems()[0].GetId()

	// Mobile client ResolveHandoverItem refused with desktop_required.
	ctxIOS, callIOS := connect.NewClientContext(e.ctx)
	callIOS.RequestHeader().Set("Authorization", "Bearer tok_admin_ios")
	_, err = cli.ResolveHandoverItem(ctxIOS, &v1.ResolveHandoverItemRequest{
		IdempotencyKey: "idem_1",
		ItemId:         itemID,
		Action:         v1.HandoverAction_HANDOVER_ACTION_CLOSE,
	})
	if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "desktop") {
		t.Fatalf("mobile ResolveHandoverItem err = %v (code %v), want PermissionDenied desktop_required", err, connect.CodeOf(err))
	}

	// Admin waive refused with super_admin_only.
	ctxAdm, callAdm := connect.NewClientContext(e.ctx)
	callAdm.RequestHeader().Set("Authorization", "Bearer tok_admin_mac")
	_, err = cli.ResolveHandoverItem(ctxAdm, &v1.ResolveHandoverItemRequest{
		IdempotencyKey: "idem_2",
		ItemId:         itemID,
		Action:         v1.HandoverAction_HANDOVER_ACTION_WAIVE,
		Note:           "trying to waive",
	})
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("admin waive code = %v, want PermissionDenied", connect.CodeOf(err))
	}

	// Super_admin waive with note succeeds and completes handover.
	ctxSup, callSup := connect.NewClientContext(e.ctx)
	callSup.RequestHeader().Set("Authorization", "Bearer tok_super_mac")
	res, err := cli.ResolveHandoverItem(ctxSup, &v1.ResolveHandoverItemRequest{
		IdempotencyKey: "idem_3",
		ItemId:         itemID,
		Action:         v1.HandoverAction_HANDOVER_ACTION_WAIVE,
		Note:           "legacy automation retired by super_admin",
	})
	if err != nil {
		t.Fatalf("super_admin waive: %v", err)
	}
	if res.GetItem().GetState() != v1.HandoverItemState_HANDOVER_ITEM_STATE_WAIVED ||
		res.GetHandoverState() != v1.HandoverState_HANDOVER_STATE_COMPLETED {
		t.Fatalf("unexpected waive RPC response: %+v", res)
	}

	e.verifyAudit()
}

func TestZeroItemHandoverLiveLockReleaseAndSlotOverlapRefusal(t *testing.T) {
	e := newUnitEnv(t, handover.Config{})
	nowMs := e.clock.UnixMilli()

	// 1. Member with 0 owned resources: manual handover auto-completes immediately with 0 open alerts.
	emptyHnd, err := e.svc.StartHandover(e.ctx, handover.StartInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		MemberID:   "mem_plain",
	})
	if err != nil {
		t.Fatalf("StartHandover(0 items): %v", err)
	}
	if emptyHnd.State != handover.StateCompleted || emptyHnd.CompletedAt == nil || len(emptyHnd.Items) != 0 {
		t.Fatalf("expected immediate completion for 0-item handover, got %+v", emptyHnd)
	}
	alRes, err := e.alSvc.ListAlerts(e.ctx, "mem_admin", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(alRes.Alerts) != 0 {
		t.Fatalf("expected 0 open alerts for 0-item handover, got %+v", alRes.Alerts)
	}

	// 2. Closing a LIVE (unexpired) lock through real locks.Manager releases it immediately.
	lockMgr, err := locks.New(e.st, "boot_unit_live", locks.Options{
		Clock: wp183LockClock{clk: e.clock},
	})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	svcWithLocks, err := handover.New(e.st, handover.Config{}, handover.Deps{
		Policy: handover.NewPolicyAuthorizer(e.pol),
		Audit:  handover.NewAuditLogSink(e.aud),
		Alerts: handover.NewAlertsServiceRaiser(e.alSvc),
		Locks:  handover.NewLocksManagerAdapter(lockMgr),
		Now:    e.clock.Now,
	})
	if err != nil {
		t.Fatalf("handover.New: %v", err)
	}
	t.Cleanup(func() { _ = svcWithLocks.Close() })

	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(e.ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			VALUES ('thr_live', 'prj_a', 'shared', 'mem_alice', 'Live lock', 'open', ?, ?)`, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(e.ctx, `
			INSERT INTO turn (id, thread_id, initiator_id, state, started_at)
			VALUES ('trn_live', 'thr_live', 'mem_alice', 'Running', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(e.ctx, `
			INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, enabled)
			VALUES ('odr_ov', 'Overlap Test', 'UTC', 'custom', '09:00', 1)`); err != nil {
			return err
		}
		// mem_alice holds primary, mem_admin2 ALREADY holds overlapping backup in the same roster!
		_, err := w.ExecContext(e.ctx, `
			INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at) VALUES
			('ods_ov_pri', 'odr_ov', 'mem_alice', 'primary', ?, ?),
			('ods_ov_bak', 'odr_ov', 'mem_admin2', 'backup', ?, ?)`,
			nowMs+3600000, nowMs+7200000, nowMs+3600000, nowMs+7200000)
		return err
	}); err != nil {
		t.Fatalf("seed live lock + overlapping slot: %v", err)
	}

	resName := locks.BranchResource("repo_live", "feat/live")
	if _, err := lockMgr.Acquire(e.ctx, resName, locks.Holder{TurnID: "trn_live", PID: 777}); err != nil {
		t.Fatalf("locks.Acquire: %v", err)
	}

	hnd, err := svcWithLocks.StartHandover(e.ctx, handover.StartInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		MemberID:   "mem_alice",
	})
	if err != nil {
		t.Fatalf("StartHandover(live lock + slot): %v", err)
	}
	var lockItemID, slotItemID string
	for _, it := range hnd.Items {
		switch it.Kind {
		case handover.KindLock:
			lockItemID = it.ID
		case handover.KindOnDutySlot:
			slotItemID = it.ID
		}
	}
	if lockItemID == "" || slotItemID == "" {
		t.Fatalf("missing expected lock/slot items: %+v", hnd.Items)
	}

	// Reassigning primary slot to mem_admin2 (who already holds overlapping backup) is refused.
	if _, err := svcWithLocks.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     slotItemID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_admin2",
	}); !errors.Is(err, handover.ErrInvalidArgument) {
		t.Fatalf("overlapping slot reassign err = %v, want ErrInvalidArgument", err)
	}
	// Closing the slot deletes it (leaves gap).
	if _, err := svcWithLocks.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     slotItemID,
		Action:     handover.ActionClose,
		Note:       "leave gap temporarily",
	}); err != nil {
		t.Fatalf("close on_duty_slot: %v", err)
	}

	// Closing the LIVE (unexpired) lock releases it immediately via locks.Manager.Release!
	res, err := svcWithLocks.ResolveHandoverItem(e.ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
		ItemID:     lockItemID,
		Action:     handover.ActionClose,
		Note:       "release active lock",
	})
	if err != nil {
		t.Fatalf("close live lock: %v", err)
	}
	if !res.Completed {
		t.Fatalf("expected handover completed after closing final live lock item")
	}
	held, err := lockMgr.List(e.ctx)
	if err != nil || len(held) != 0 {
		t.Fatalf("expected 0 held locks after live release, got %+v err=%v", held, err)
	}

	// 3. Proto enum round-trip checks.
	for _, r := range []string{handover.ReasonDeactivation, handover.ReasonRoleRemoved, handover.ReasonManual} {
		got, err := handover.ReasonFromProto(handover.ReasonToProto(r))
		if err != nil || got != r {
			t.Fatalf("Reason round-trip %q -> %q (err=%v)", r, got, err)
		}
	}
	for _, st := range []string{handover.StateOpen, handover.StateCompleted} {
		got, err := handover.StateFromProto(handover.StateToProto(st))
		if err != nil || got != st {
			t.Fatalf("State round-trip %q -> %q (err=%v)", st, got, err)
		}
	}
	for _, k := range []string{
		handover.KindAutomation, handover.KindApproval, handover.KindSignoff,
		handover.KindOnDutySlot, handover.KindProviderLogin, handover.KindWallPairing,
		handover.KindLock, handover.KindDevinfoRecipient, handover.KindFeishuGroup,
		handover.KindBuildNode,
	} {
		got, err := handover.ItemKindFromProto(handover.ItemKindToProto(k))
		if err != nil || got != k {
			t.Fatalf("ItemKind round-trip %q -> %q (err=%v)", k, got, err)
		}
	}
	for _, a := range []string{handover.ActionReassign, handover.ActionClose, handover.ActionWaive} {
		got, err := handover.ActionFromProto(handover.ActionToProto(a))
		if err != nil || got != a {
			t.Fatalf("Action round-trip %q -> %q (err=%v)", a, got, err)
		}
	}

	e.verifyAudit()
}
