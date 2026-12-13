package policy_test

import (
	"context"
	"errors"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestWP180PermissionAliasesAndSQLiteDeptLeadFallback(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	// No custom DepartmentProjectsResolver: verify default SQLite fallback via project_member JOIN member.
	eng := newDefaultEngine(t, func(o *policy.Options) {
		o.Store = st
		o.Now = func() time.Time { return now }
	})

	// Every WP-180 shorthand alias resolves to a canonical C7 permission key.
	for alias, want := range policy.PermissionAliases() {
		if got := policy.CanonicalAction(alias); got != want {
			t.Errorf("CanonicalAction(%q) = %q, want %q", alias, got, want)
		}
	}

	err := st.Tx(ctx, func(w *store.Writer) error {
		for _, q := range []string{
			`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Org', 'company', 1)`,
			`INSERT INTO project (id, org_id, name, stage, created_at) VALUES
				('prj_a', 'org_1', 'Alpha', 'build', 1),
				('prj_b', 'org_1', 'Beta', 'build', 1),
				('prj_x', 'org_1', 'External', 'build', 1)`,
			`INSERT INTO member (id, feishu_open_id, name, status, department_id) VALUES
				('mem_admin', 'ou_admin', 'Admin', 'active', 'dept_ops'),
				('mem_dlead', 'ou_dlead', 'DeptLead', 'active', 'dept_eng'),
				('mem_eng1',  'ou_eng1',  'Eng1', 'active', 'dept_eng'),
				('mem_lead_x','ou_leadx', 'LeadX', 'active', 'dept_other'),
				('mem_other', 'ou_other', 'Other', 'active', 'dept_other')`,
			`INSERT INTO project_member (project_id, member_id) VALUES
				('prj_a', 'mem_eng1'),
				('prj_b', 'mem_eng1'),
				('prj_x', 'mem_other')`,
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES
				('mem_admin',  'member',    'all',                 'sys',       100, 'base'),
				('mem_admin',  'admin',     'all',                 'sys',       100, 'admin'),
				('mem_dlead',  'member',    'all',                 'sys',       100, 'base'),
				('mem_dlead',  'dept_lead', 'department:dept_eng', 'mem_admin', 200, 'eng dept lead'),
				('mem_eng1',   'member',    'all',                 'sys',       100, 'base'),
				('mem_eng1',   'developer', 'project:prj_a',       'mem_dlead', 300, 'dev'),
				('mem_lead_x', 'member',    'all',                 'sys',       100, 'base'),
				('mem_lead_x', 'lead',      'project:prj_x',       'mem_admin', 300, 'lead x'),
				('mem_other',  'member',    'all',                 'sys',       100, 'base')`,
		} {
			if _, err := w.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Policy.Allow works with WP-180 shorthand alias "approval.l0_l2" on both department projects, denied on prj_x.
	for _, pid := range []string{"prj_a", "prj_b"} {
		ok, err := eng.Allow(ctx, "mem_dlead", "approval.l0_l2", "project:"+pid)
		if err != nil || !ok {
			t.Fatalf("Allow(mem_dlead, approval.l0_l2, project:%s) = (%v, %v), want (true, nil)", pid, ok, err)
		}
	}
	if ok, err := eng.Allow(ctx, "mem_dlead", "approval.l0_l2", "project:prj_x"); err != nil || ok {
		t.Fatalf("Allow(mem_dlead, approval.l0_l2, project:prj_x) = (%v, %v), want (false, nil)", ok, err)
	}

	// AdminHandler.GetEffectivePermissions access control:
	h := policy.NewAdminHandler(eng)

	// 1. Member viewing own permissions (with omitted member_id -> defaults to self).
	eng1Ctx := identity.WithSession(ctx, identity.Session{MemberID: "mem_eng1"})
	selfResp, err := h.GetEffectivePermissions(eng1Ctx, &v1.GetEffectivePermissionsRequest{})
	if err != nil {
		t.Fatalf("self GetEffectivePermissions: %v", err)
	}
	if selfResp.GetMemberId() != "mem_eng1" {
		t.Fatalf("member_id = %q, want mem_eng1", selfResp.GetMemberId())
	}

	// 2. Lead of prj_x can view mem_other's permissions for project:prj_x, but NOT for all scopes or other projects.
	leadXCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_lead_x"})
	leadResp, err := h.GetEffectivePermissions(leadXCtx, &v1.GetEffectivePermissionsRequest{
		MemberId: "mem_other",
		Scope:    proto.String("project:prj_x"),
	})
	if err != nil || len(leadResp.GetPermissions()) == 0 {
		t.Fatalf("project lead viewing own project member = %+v, err=%v", leadResp, err)
	}
	_, err = h.GetEffectivePermissions(leadXCtx, &v1.GetEffectivePermissionsRequest{
		MemberId: "mem_eng1",
		Scope:    proto.String("project:prj_a"),
	})
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodePermissionDenied {
		t.Fatalf("foreign lead GetEffectivePermissions err = %v, want CodePermissionDenied", err)
	}

	// 3. Department scope query expands every project in dept_eng.
	adminCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_admin"})
	deptResp, err := h.GetEffectivePermissions(adminCtx, &v1.GetEffectivePermissionsRequest{
		MemberId: "mem_dlead",
		Scope:    proto.String("department:dept_eng"),
	})
	if err != nil {
		t.Fatalf("department GetEffectivePermissions: %v", err)
	}
	seenProjects := map[string]bool{}
	for _, p := range deptResp.GetPermissions() {
		if p.GetPermission() == "automation.approve_l0_l2" && p.GetAllowed() && p.GetSourceGrant().GetRole() == v1.Role_ROLE_DEPT_LEAD {
			seenProjects[p.GetScope()] = true
		}
	}
	if !seenProjects["project:prj_a"] || !seenProjects["project:prj_b"] {
		t.Fatalf("department scope expansion missing projects: %+v", seenProjects)
	}
}
