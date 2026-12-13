package twoperson_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	_ "github.com/mattn/go-sqlite3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/store/migrations"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// TestWP180Acceptance_A_AdminVsSuperAdminGrantRules covers WP-180 Acceptance (a):
// an admin granting `admin` or `executive` gets `permission_denied`; a `super_admin`
// granting `executive` succeeds.
func TestWP180Acceptance_A_AdminVsSuperAdminGrantRules(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	h.seedMember("mem_owner", "Owner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_admin", "Admin", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"},
	)
	h.seedMember("mem_target", "Target", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
	)

	authH := identity.NewAuthHandler(h.idSvc)
	adminCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS})
	superCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_owner", ClientKind: identity.ClientKindMacOS})

	// Admin granting admin -> permission_denied/super_admin_only.
	_, err := authH.GrantRole(adminCtx, &v1.GrantRoleRequest{
		MemberId: "mem_target",
		Role:     v1.Role_ROLE_ADMIN,
		Scope:    "all",
		Reason:   "admin attempting to grant admin",
	})
	assertConnectError(t, err, connect.CodePermissionDenied, identity.ReasonSuperAdminOnly)

	// Admin granting executive -> permission_denied/super_admin_only.
	_, err = authH.GrantRole(adminCtx, &v1.GrantRoleRequest{
		MemberId: "mem_target",
		Role:     v1.Role_ROLE_EXECUTIVE,
		Scope:    "all",
		Reason:   "admin attempting to grant executive",
	})
	assertConnectError(t, err, connect.CodePermissionDenied, identity.ReasonSuperAdminOnly)

	// Super admin granting executive -> succeeds and audits role.granted.
	resp, err := authH.GrantRole(superCtx, &v1.GrantRoleRequest{
		MemberId: "mem_target",
		Role:     v1.Role_ROLE_EXECUTIVE,
		Scope:    "all",
		Reason:   "Chairman executive add-on",
	})
	if err != nil {
		t.Fatalf("super_admin granting executive failed: %v", err)
	}
	if resp.GetGrant() == nil || resp.GetGrant().GetRole() != v1.Role_ROLE_EXECUTIVE || resp.GetGrant().GetScope() != "all" {
		t.Fatalf("unexpected GrantRole response: %+v", resp)
	}

	// Admin granting release_manager succeeds AND sends a Feishu notice to the hub owner (R29).
	rmResp, err := authH.GrantRole(adminCtx, &v1.GrantRoleRequest{
		MemberId: "mem_target",
		Role:     v1.Role_ROLE_RELEASE_MANAGER,
		Scope:    "all",
		Reason:   "Designated release manager",
	})
	if err != nil {
		t.Fatalf("admin granting release_manager failed: %v", err)
	}
	if rmResp.GetGrant() == nil || rmResp.GetGrant().GetRole() != v1.Role_ROLE_RELEASE_MANAGER {
		t.Fatalf("unexpected release_manager GrantRole response: %+v", rmResp)
	}
	notifiedOwner := false
	for _, n := range h.idNotif.snapshot() {
		if n.Event == "role.granted" && n.Role == identity.RoleReleaseManager && n.RecipientID == "mem_owner" && n.MemberID == "mem_target" {
			notifiedOwner = true
		}
	}
	if !notifiedOwner {
		t.Fatalf("expected Feishu notice to hub owner on release_manager grant, got %+v", h.idNotif.snapshot())
	}

	if h.countAudit("role.grant_refused") < 2 {
		t.Fatalf("expected >=2 role.grant_refused audit rows, got %d", h.countAudit("role.grant_refused"))
	}
	h.verifyAuditChain()
}

// TestWP180Acceptance_B_ProjectLeadScopedDeveloperGrant covers WP-180 Acceptance (b):
// a lead of project A can grant `developer` in project A and is refused in project B.
func TestWP180Acceptance_B_ProjectLeadScopedDeveloperGrant(t *testing.T) {
	h := newTPHarness(t, map[string][]string{
		"dept_eng": {"prj_a", "prj_c"},
	})
	ctx := context.Background()

	h.seedMember("mem_lead_a", "LeadA", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleLead, Scope: "project:prj_a"},
	)
	h.seedMember("mem_dept_lead", "DeptLead", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleDeptLead, Scope: "department:dept_eng"},
	)
	h.seedMember("mem_bob", "Bob", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
	)

	authH := identity.NewAuthHandler(h.idSvc)
	leadACtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_lead_a", ClientKind: identity.ClientKindMacOS})

	// Project A lead grants developer in project A -> succeeds.
	okResp, err := authH.GrantRole(leadACtx, &v1.GrantRoleRequest{
		MemberId: "mem_bob",
		Role:     v1.Role_ROLE_DEVELOPER,
		Scope:    "project:prj_a",
		Reason:   "Project A backend developer",
	})
	if err != nil {
		t.Fatalf("lead of project A granting developer in project A: %v", err)
	}
	if okResp.GetGrant().GetRole() != v1.Role_ROLE_DEVELOPER || okResp.GetGrant().GetScope() != "project:prj_a" {
		t.Fatalf("unexpected grant: %+v", okResp.GetGrant())
	}

	// Project A lead granting developer in project B -> refused with permission_denied/grant_not_allowed.
	_, err = authH.GrantRole(leadACtx, &v1.GrantRoleRequest{
		MemberId: "mem_bob",
		Role:     v1.Role_ROLE_DEVELOPER,
		Scope:    "project:prj_b",
		Reason:   "cross-project attempt",
	})
	assertConnectError(t, err, connect.CodePermissionDenied, identity.ReasonGrantNotAllowed)

	// Project A lead also cannot grant `lead` even in project A (requires admin/super_admin).
	_, err = authH.GrantRole(leadACtx, &v1.GrantRoleRequest{
		MemberId: "mem_bob",
		Role:     v1.Role_ROLE_LEAD,
		Scope:    "project:prj_a",
		Reason:   "cannot escalate to lead",
	})
	assertConnectError(t, err, connect.CodePermissionDenied, identity.ReasonGrantNotAllowed)

	// Department lead can grant builder/developer in department projects (prj_c), refused in prj_b.
	deptCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_dept_lead", ClientKind: identity.ClientKindMacOS})
	if _, err := authH.GrantRole(deptCtx, &v1.GrantRoleRequest{
		MemberId: "mem_bob",
		Role:     v1.Role_ROLE_BUILDER,
		Scope:    "project:prj_c",
		Reason:   "dept project builder",
	}); err != nil {
		t.Fatalf("dept_lead granting builder in dept project: %v", err)
	}
	_, err = authH.GrantRole(deptCtx, &v1.GrantRoleRequest{
		MemberId: "mem_bob",
		Role:     v1.Role_ROLE_BUILDER,
		Scope:    "project:prj_b",
		Reason:   "outside department",
	})
	assertConnectError(t, err, connect.CodePermissionDenied, identity.ReasonGrantNotAllowed)

	h.verifyAuditChain()
}

// TestWP180Acceptance_C_SuperAdminTwoPersonGrantAndCanonicalSelfConfirm covers WP-180 Acceptance (c)
// and ADR 0013: a `super_admin` granting `super_admin` creates a pending two-person action approved
// by a second `super_admin`; the initiator's own approval is refused with canonical `self_confirm`
// (NOT alias `two_person_required`); a plain `admin`'s approval is refused.
func TestWP180Acceptance_C_SuperAdminTwoPersonGrantAndCanonicalSelfConfirm(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	h.seedMember("mem_sa1", "SuperAdmin1", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_sa2", "SuperAdmin2", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_admin", "PlainAdmin", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"},
	)
	h.seedMember("mem_candidate", "Candidate", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
	)

	authH := identity.NewAuthHandler(h.idSvc)
	tpH := twoperson.NewAdminHandler(h.mgr)

	sa1Ctx := identity.WithSession(ctx, identity.Session{MemberID: "mem_sa1", ClientKind: identity.ClientKindMacOS})
	sa2Ctx := identity.WithSession(ctx, identity.Session{MemberID: "mem_sa2", ClientKind: identity.ClientKindMacOS})
	adminCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS})

	// 1. super_admin 1 initiates GrantRole(super_admin) -> creates pending two-person action (NOT immediate).
	grantResp, err := authH.GrantRole(sa1Ctx, &v1.GrantRoleRequest{
		MemberId: "mem_candidate",
		Role:     v1.Role_ROLE_SUPER_ADMIN,
		Scope:    "all",
		Reason:   "Add third super_admin for continuity",
	})
	if err != nil {
		t.Fatalf("GrantRole(super_admin): %v", err)
	}
	if grantResp.GetGrant() != nil {
		t.Fatalf("super_admin grant must NOT apply immediately before confirmation")
	}
	pending := grantResp.GetTwoPerson()
	if pending == nil || pending.GetState() != v1.TwoPersonState_TWO_PERSON_STATE_PENDING {
		t.Fatalf("expected PENDING two_person response, got %+v", pending)
	}
	reqID := pending.GetTwoPersonRequestId()

	// Candidate does NOT yet hold super_admin.
	if roles, _ := h.idSvc.RolesOf(ctx, "mem_candidate"); hasRoleInSlice(roles, identity.RoleSuperAdmin) {
		t.Fatalf("candidate unexpectedly holds super_admin while pending")
	}

	// 2. Initiator's own approval is refused with canonical `self_confirm` (ADR 0013 — NOT `two_person_required`).
	_, err = tpH.ConfirmTwoPersonAction(sa1Ctx, &v1.ConfirmTwoPersonActionRequest{RequestId: reqID})
	assertConnectError(t, err, connect.CodePermissionDenied, "self_confirm")

	// 3. Plain admin's approval is refused with `super_admin_only`.
	_, err = tpH.ConfirmTwoPersonAction(adminCtx, &v1.ConfirmTwoPersonActionRequest{RequestId: reqID})
	assertConnectError(t, err, connect.CodePermissionDenied, "super_admin_only")

	// 4. Second super_admin approves -> succeeds and grants super_admin atomically.
	confResp, err := tpH.ConfirmTwoPersonAction(sa2Ctx, &v1.ConfirmTwoPersonActionRequest{RequestId: reqID})
	if err != nil {
		t.Fatalf("second super_admin ConfirmTwoPersonAction: %v", err)
	}
	if confResp.GetRequest().GetState() != v1.TwoPersonState_TWO_PERSON_STATE_DONE {
		t.Fatalf("confirmed state = %v, want DONE", confResp.GetRequest().GetState())
	}
	roles, err := h.idSvc.RolesOf(ctx, "mem_candidate")
	if err != nil {
		t.Fatal(err)
	}
	if !hasRoleInSlice(roles, identity.RoleSuperAdmin) {
		t.Fatalf("candidate missing super_admin after second super_admin confirmed: %+v", roles)
	}

	// Also verify revoking super_admin is two-person and revoking last release_manager is two-person.
	revResp, err := authH.RevokeRole(sa1Ctx, &v1.RevokeRoleRequest{
		MemberId: "mem_candidate",
		Role:     v1.Role_ROLE_SUPER_ADMIN,
		Scope:    "all",
		Reason:   "Rotate super_admin",
	})
	if err != nil || revResp.GetTwoPerson() == nil {
		t.Fatalf("RevokeRole(super_admin) = %+v, err=%v; want TwoPersonPending", revResp, err)
	}
	if _, err := tpH.ConfirmTwoPersonAction(sa2Ctx, &v1.ConfirmTwoPersonActionRequest{
		RequestId: revResp.GetTwoPerson().GetTwoPersonRequestId(),
	}); err != nil {
		t.Fatalf("confirm revoke_super_admin: %v", err)
	}
	if roles, _ := h.idSvc.RolesOf(ctx, "mem_candidate"); hasRoleInSlice(roles, identity.RoleSuperAdmin) {
		t.Fatalf("candidate still holds super_admin after confirmed revoke")
	}

	// Grant release_manager to candidate (only holder) -> revoking last release_manager requires two-person.
	if _, err := authH.GrantRole(adminCtx, &v1.GrantRoleRequest{
		MemberId: "mem_candidate",
		Role:     v1.Role_ROLE_RELEASE_MANAGER,
		Scope:    "all",
		Reason:   "Sole release manager",
	}); err != nil {
		t.Fatalf("grant release_manager: %v", err)
	}
	rmRevResp, err := authH.RevokeRole(adminCtx, &v1.RevokeRoleRequest{
		MemberId: "mem_candidate",
		Role:     v1.Role_ROLE_RELEASE_MANAGER,
		Scope:    "all",
		Reason:   "Offboarding sole release manager",
	})
	if err != nil || rmRevResp.GetTwoPerson() == nil {
		t.Fatalf("RevokeRole(last release_manager) = %+v, err=%v; want TwoPersonPending", rmRevResp, err)
	}
	if _, err := tpH.ConfirmTwoPersonAction(sa1Ctx, &v1.ConfirmTwoPersonActionRequest{
		RequestId: rmRevResp.GetTwoPerson().GetTwoPersonRequestId(),
	}); err != nil {
		t.Fatalf("confirm revoke_last_release_manager: %v", err)
	}
	if roles, _ := h.idSvc.RolesOf(ctx, "mem_candidate"); hasRoleInSlice(roles, identity.RoleReleaseManager) {
		t.Fatalf("candidate still holds release_manager after confirmed revoke")
	}

	if h.countAudit("two_person.requested") < 3 || h.countAudit("two_person.approved") < 3 || h.countAudit("two_person.refused") < 2 {
		t.Fatalf("expected audit rows for request/approval/refusal, got req=%d app=%d ref=%d",
			h.countAudit("two_person.requested"), h.countAudit("two_person.approved"), h.countAudit("two_person.refused"))
	}
	h.verifyAuditChain()
}

// TestWP180Acceptance_D_OwnerProtectionRevokeAndDeactivate covers WP-180 Acceptance (d):
// any attempt to revoke the owner's `super_admin` (`owner_protected`) or deactivate the owner
// (`owner_cannot_be_deactivated`) fails.
func TestWP180Acceptance_D_OwnerProtectionRevokeAndDeactivate(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	h.seedMember("mem_owner", "Owner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_sa2", "SuperAdmin2", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_admin", "Admin", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"},
	)

	authH := identity.NewAuthHandler(h.idSvc)
	ownerCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_owner", ClientKind: identity.ClientKindMacOS})
	sa2Ctx := identity.WithSession(ctx, identity.Session{MemberID: "mem_sa2", ClientKind: identity.ClientKindMacOS})
	adminCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS})

	// 1. Revoking owner's super_admin fails with failed_precondition/owner_protected (by self or another super_admin).
	for _, actorCtx := range []context.Context{ownerCtx, sa2Ctx} {
		_, err := authH.RevokeRole(actorCtx, &v1.RevokeRoleRequest{
			MemberId: "mem_owner",
			Role:     v1.Role_ROLE_SUPER_ADMIN,
			Scope:    "all",
			Reason:   "attempt to demote owner",
		})
		assertConnectError(t, err, connect.CodeFailedPrecondition, identity.ReasonOwnerProtected)
	}

	// 2. Deactivating the owner fails with failed_precondition/owner_cannot_be_deactivated (by anyone).
	for _, actorCtx := range []context.Context{ownerCtx, sa2Ctx, adminCtx} {
		_, err := authH.DeactivateMember(actorCtx, &v1.DeactivateMemberRequest{
			MemberId:    "mem_owner",
			Reason:      "attempt to deactivate owner",
			ConfirmName: "Owner",
		})
		assertConnectError(t, err, connect.CodeFailedPrecondition, identity.ReasonOwnerCannotBeDeactivated)
	}

	// Owner remains active with super_admin and hub_owner intact.
	ownerM, err := h.idSvc.GetMember(ctx, "mem_owner")
	if err != nil {
		t.Fatal(err)
	}
	if ownerM.Status != "active" || !ownerM.IsOwner || !hasRoleInSlice(ownerM.Roles, identity.RoleSuperAdmin) {
		t.Fatalf("owner state compromised: %+v", ownerM)
	}
	if h.countAudit("member.deactivate_refused") < 3 {
		t.Fatalf("expected >=3 member.deactivate_refused audit rows, got %d", h.countAudit("member.deactivate_refused"))
	}
	h.verifyAuditChain()
}

// TestWP180Acceptance_E_SoloModeTenMinuteDelayNoticeAndCancel covers WP-180 Acceptance (e):
// with one admin-level account, a two-person action executes ONLY after the 10-minute delay
// and a Feishu notice, cancelling inside the delay stops execution, and completing audits
// `two_person.solo_executed`.
func TestWP180Acceptance_E_SoloModeTenMinuteDelayNoticeAndCancel(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	// Exactly ONE admin-level account (owner + super_admin), plus a regular non-admin member.
	h.seedMember("mem_solo_owner", "SoloOwner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_member", "RegularMember", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
	)

	// 1. Explicit confirmation gate when RequireSoloConfirmation is enabled.
	_, err := h.mgr.Request(ctx, twoperson.RequestInput{
		Action:                  twoperson.ActionRotateHubAgeIdentity,
		Target:                  "hub",
		Reason:                  "solo key rotation",
		InitiatorID:             "mem_solo_owner",
		ClientKind:              identity.ClientKindMacOS,
		RequireSoloConfirmation: true,
		SoloConfirmed:           false,
	})
	if !errors.Is(err, twoperson.ErrSoloConfirmationRequired) {
		t.Fatalf("solo without explicit confirmation err = %v, want ErrSoloConfirmationRequired", err)
	}

	// 2. Start a solo-delayed super_admin grant and CANCEL it inside the 10-minute window.
	cancelRes, err := h.idSvc.GrantRoleWithResult(ctx, identity.GrantRoleInput{
		ActorID:       "mem_solo_owner",
		MemberID:      "mem_member",
		Role:          identity.RoleSuperAdmin,
		Scope:         "all",
		Reason:        "solo grant to cancel",
		ClientKind:    identity.ClientKindMacOS,
		SoloConfirmed: true,
	})
	if err != nil {
		t.Fatalf("solo GrantRoleWithResult (cancel case): %v", err)
	}
	if cancelRes.Grant != nil || cancelRes.TwoPerson == nil || cancelRes.TwoPerson.State != string(twoperson.StateSoloDelayed) {
		t.Fatalf("expected solo_delayed pending response, got %+v", cancelRes)
	}
	if cancelRes.TwoPerson.SoloDueAt == nil {
		t.Fatalf("expected solo_due_at to be set")
	}
	if len(h.tpNotif.soloStarted) != 1 {
		t.Fatalf("expected immediate Feishu notice on solo start, got %d", len(h.tpNotif.soloStarted))
	}

	// Initiator still CANNOT bypass the 10-minute delay via Confirm (canonical self_confirm).
	_, err = h.mgr.Confirm(ctx, twoperson.ConfirmInput{
		RequestID:  cancelRes.TwoPerson.RequestID,
		ActorID:    "mem_solo_owner",
		ClientKind: identity.ClientKindMacOS,
	})
	if !errors.Is(err, twoperson.ErrSelfConfirm) || twoperson.ReasonOf(err) != "self_confirm" {
		t.Fatalf("solo self-confirm err = %v, want self_confirm", err)
	}

	// Advance 5 minutes (inside delay): Sweep must NOT execute it.
	h.clock.Advance(5 * time.Minute)
	rep, err := h.mgr.Sweep(ctx)
	if err != nil || len(rep.SoloExecutedIDs) != 0 {
		t.Fatalf("sweep at 5m should not execute: rep=%+v err=%v", rep, err)
	}
	if roles, _ := h.idSvc.RolesOf(ctx, "mem_member"); hasRoleInSlice(roles, identity.RoleSuperAdmin) {
		t.Fatalf("member unexpectedly granted super_admin before 10m delay")
	}

	// Cancel inside the 10-minute delay -> stops execution permanently.
	cancelled, err := h.mgr.Cancel(ctx, twoperson.CancelInput{
		RequestID:  cancelRes.TwoPerson.RequestID,
		ActorID:    "mem_solo_owner",
		Reason:     "changed mind",
		ClientKind: identity.ClientKindMacOS,
	})
	if err != nil || cancelled.State != twoperson.StateCancelled {
		t.Fatalf("Cancel inside solo delay = %+v, err=%v", cancelled, err)
	}

	// Advance past the original 10-minute due time -> Sweep must execute NOTHING.
	h.clock.Advance(10 * time.Minute)
	rep, err = h.mgr.Sweep(ctx)
	if err != nil || len(rep.SoloExecutedIDs) != 0 {
		t.Fatalf("cancelled solo request must never execute: rep=%+v err=%v", rep, err)
	}
	if roles, _ := h.idSvc.RolesOf(ctx, "mem_member"); hasRoleInSlice(roles, identity.RoleSuperAdmin) {
		t.Fatalf("cancelled solo grant still applied")
	}

	// 3. Start a second solo-delayed super_admin grant and let the full 10-minute delay elapse.
	runRes, err := h.idSvc.GrantRoleWithResult(ctx, identity.GrantRoleInput{
		ActorID:       "mem_solo_owner",
		MemberID:      "mem_member",
		Role:          identity.RoleSuperAdmin,
		Scope:         "all",
		Reason:        "solo grant to execute after delay",
		ClientKind:    identity.ClientKindMacOS,
		SoloConfirmed: true,
	})
	if err != nil || runRes.TwoPerson == nil || runRes.TwoPerson.State != string(twoperson.StateSoloDelayed) {
		t.Fatalf("solo GrantRoleWithResult (execute case) = %+v, err=%v", runRes, err)
	}
	if len(h.tpNotif.soloStarted) != 2 {
		t.Fatalf("expected 2 solo start Feishu notices, got %d", len(h.tpNotif.soloStarted))
	}

	// At 9m59s: NOT executed yet.
	h.clock.Advance(9*time.Minute + 59*time.Second)
	rep, err = h.mgr.Sweep(ctx)
	if err != nil || len(rep.SoloExecutedIDs) != 0 {
		t.Fatalf("solo request executed early at 9m59s: rep=%+v err=%v", rep, err)
	}
	if roles, _ := h.idSvc.RolesOf(ctx, "mem_member"); hasRoleInSlice(roles, identity.RoleSuperAdmin) {
		t.Fatalf("member received super_admin at 9m59s")
	}

	// At 10m00s: Sweep executes the solo action, grants super_admin, audits two_person.solo_executed,
	// and sends Feishu execution notice.
	h.clock.Advance(1 * time.Second)
	rep, err = h.mgr.Sweep(ctx)
	if err != nil {
		t.Fatalf("Sweep at 10m: %v", err)
	}
	if len(rep.SoloExecutedIDs) != 1 || rep.SoloExecutedIDs[0] != runRes.TwoPerson.RequestID {
		t.Fatalf("SoloExecutedIDs = %v, want [%s]", rep.SoloExecutedIDs, runRes.TwoPerson.RequestID)
	}
	roles, err := h.idSvc.RolesOf(ctx, "mem_member")
	if err != nil || !hasRoleInSlice(roles, identity.RoleSuperAdmin) {
		t.Fatalf("member should hold super_admin after 10m solo delay, roles=%+v err=%v", roles, err)
	}
	if h.countAudit("two_person.solo_executed") != 1 {
		t.Fatalf("two_person.solo_executed audit count = %d, want 1", h.countAudit("two_person.solo_executed"))
	}
	if len(h.tpNotif.soloExecuted) != 1 || h.tpNotif.soloExecuted[0].ID != runRes.TwoPerson.RequestID {
		t.Fatalf("expected Feishu solo executed notice, got %+v", h.tpNotif.soloExecuted)
	}
	h.verifyAuditChain()
}

// TestWP180Acceptance_F_RoleExpirySweeper covers WP-180 Acceptance (f):
// a grant with `expires_at` in the past is revoked by the sweeper with `role.revoked{reason: "expired"}`.
func TestWP180Acceptance_F_RoleExpirySweeper(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	pastMs := h.clock.Now().Add(-5 * time.Minute).UnixMilli()
	futureMs := h.clock.Now().Add(2 * time.Hour).UnixMilli()

	h.seedMember("mem_owner", "Owner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_temp", "TempExec", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleExecutive, Scope: "all", ExpiresAt: &pastMs, Reason: "temp board review"},
		identity.RoleGrant{Role: identity.RoleDeveloper, Scope: "project:prj_a", ExpiresAt: &futureMs, Reason: "active sprint"},
	)

	verBefore := h.idSvc.RolesVersion("mem_temp")
	swept, err := h.idSvc.SweepExpiredRoles(ctx)
	if err != nil {
		t.Fatalf("SweepExpiredRoles: %v", err)
	}
	if len(swept) != 1 || swept[0].MemberID != "mem_temp" || swept[0].Role != identity.RoleExecutive {
		t.Fatalf("swept = %+v, want [mem_temp executive]", swept)
	}

	// Row is physically removed from SQLite (even with IncludeExpired: true).
	_, allGrants, err := h.idSvc.ListRoles(ctx, identity.ListRolesFilter{MemberID: "mem_temp", IncludeExpired: true})
	if err != nil {
		t.Fatal(err)
	}
	if hasRoleInSlice(allGrants, identity.RoleExecutive) {
		t.Fatalf("expired executive grant still in role_grant after sweep: %+v", allGrants)
	}
	if !hasRoleInSlice(allGrants, identity.RoleDeveloper) {
		t.Fatalf("non-expired developer grant was wrongly swept: %+v", allGrants)
	}

	// roles_version bumped and Reauthorizer called.
	if h.idSvc.RolesVersion("mem_temp") <= verBefore {
		t.Fatalf("expected roles_version bump after expiry sweep")
	}
	if h.reauth.members["mem_temp"] <= verBefore {
		t.Fatalf("expected Reauthorizer.ReauthorizeMember call after expiry sweep")
	}

	// Hub event role.revoked carries reason: "expired".
	var evPayload string
	if err := h.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT CAST(payload AS TEXT) FROM event WHERE topic = 'hub' AND type = 'role.revoked' ORDER BY seq DESC LIMIT 1`).
			Scan(&evPayload)
	}); err != nil {
		t.Fatalf("read role.revoked event: %v", err)
	}
	if !strings.Contains(evPayload, `"reason":"expired"`) || !strings.Contains(evPayload, `"role":"executive"`) {
		t.Fatalf("unexpected role.revoked event payload: %s", evPayload)
	}

	// Audit row carries action role.revoked with reason "expired".
	var auditDetails string
	if err := h.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT details FROM audit WHERE action = 'role.revoked' AND target = 'mem_temp' ORDER BY seq DESC LIMIT 1`).
			Scan(&auditDetails)
	}); err != nil {
		t.Fatalf("read role.revoked audit: %v", err)
	}
	if !strings.Contains(auditDetails, `"reason":"expired"`) {
		t.Fatalf("unexpected role.revoked audit details: %s", auditDetails)
	}

	h.verifyAuditChain()
}

// TestWP180Acceptance_G_DeptLeadEffectivePermissionsAcrossDepartmentProjects covers WP-180 Acceptance (g):
// `GetEffectivePermissions` for a `dept_lead` lists `automation.approve_l0_l2` (canonical C7 key
// for `approval.l0_l2`, ADR 0125) for EVERY project of the department with that grant as source,
// and is accessible to admins and to the member themself.
func TestWP180Acceptance_G_DeptLeadEffectivePermissionsAcrossDepartmentProjects(t *testing.T) {
	h := newTPHarness(t, map[string][]string{
		"dept_mobile": {"prj_ios", "prj_android"},
		"dept_other":  {"prj_web"},
	})
	ctx := context.Background()

	grantedAt := h.clock.Now().Add(-time.Hour).UnixMilli()
	h.seedMember("mem_admin", "Admin", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"},
	)
	h.seedMember("mem_dlead", "MobileDeptLead", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{
			Role:      identity.RoleDeptLead,
			Scope:     "department:dept_mobile",
			GrantedBy: "mem_admin",
			GrantedAt: grantedAt,
			Reason:    "Head of Mobile Engineering",
		},
	)
	h.seedMember("mem_other", "OtherMember", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
	)

	// Verify WP-180 shorthand alias normalization: approval.l0_l2 -> automation.approve_l0_l2.
	if got := policy.CanonicalAction("approval.l0_l2"); got != "automation.approve_l0_l2" {
		t.Fatalf("CanonicalAction(approval.l0_l2) = %q, want automation.approve_l0_l2", got)
	}

	polH := policy.NewAdminHandler(h.pol)

	// Both admin AND the dept_lead themself can call GetEffectivePermissions.
	callers := []struct {
		name string
		ctx  context.Context
	}{
		{"admin", identity.WithSession(ctx, identity.Session{MemberID: "mem_admin", ClientKind: identity.ClientKindMacOS})},
		{"self", identity.WithSession(ctx, identity.Session{MemberID: "mem_dlead", ClientKind: identity.ClientKindMacOS})},
	}

	for _, caller := range callers {
		t.Run(caller.name, func(t *testing.T) {
			// Unfiltered (scope omitted) expands every project of dept_mobile.
			resp, err := polH.GetEffectivePermissions(caller.ctx, &v1.GetEffectivePermissionsRequest{
				MemberId: "mem_dlead",
			})
			if err != nil {
				t.Fatalf("GetEffectivePermissions(%s): %v", caller.name, err)
			}
			for _, wantScope := range []string{"project:prj_ios", "project:prj_android"} {
				found := findEffectivePerm(resp.GetPermissions(), "automation.approve_l0_l2", wantScope)
				if found == nil {
					t.Fatalf("missing automation.approve_l0_l2 for %s", wantScope)
				}
				if !found.GetAllowed() || found.GetNotGranted() {
					t.Fatalf("automation.approve_l0_l2 for %s should be allowed: %+v", wantScope, found)
				}
				sg := found.GetSourceGrant()
				if sg == nil || sg.GetRole() != v1.Role_ROLE_DEPT_LEAD || sg.GetScope() != "department:dept_mobile" ||
					sg.GetGrantedBy() != "mem_admin" || sg.GetGrantedAt() != grantedAt {
					t.Fatalf("wrong source_grant for %s: %+v", wantScope, sg)
				}

				// Inherited lead -> developer -> builder permissions also present with dept_lead as source.
				for _, inherited := range []string{"project.members", "turn.build_mode", "terminal.takeover", "automation.manage"} {
					inh := findEffectivePerm(resp.GetPermissions(), inherited, wantScope)
					if inh == nil || !inh.GetAllowed() || inh.GetSourceGrant().GetRole() != v1.Role_ROLE_DEPT_LEAD {
						t.Fatalf("expected inherited %s on %s from dept_lead, got %+v", inherited, wantScope, inh)
					}
				}
			}

			// Project outside dept_mobile (prj_web) is NOT granted automation.approve_l0_l2.
			webResp, err := polH.GetEffectivePermissions(caller.ctx, &v1.GetEffectivePermissionsRequest{
				MemberId: "mem_dlead",
				Scope:    proto.String("project:prj_web"),
			})
			if err != nil {
				t.Fatalf("GetEffectivePermissions(prj_web): %v", err)
			}
			webRow := findEffectivePerm(webResp.GetPermissions(), "automation.approve_l0_l2", "project:prj_web")
			if webRow == nil || webRow.GetAllowed() || !webRow.GetNotGranted() {
				t.Fatalf("dept_lead should NOT have automation.approve_l0_l2 on foreign project prj_web: %+v", webRow)
			}
		})
	}

	// Unrelated non-admin member is refused viewing mem_dlead's permissions.
	otherCtx := identity.WithSession(ctx, identity.Session{MemberID: "mem_other", ClientKind: identity.ClientKindMacOS})
	_, err := polH.GetEffectivePermissions(otherCtx, &v1.GetEffectivePermissionsRequest{MemberId: "mem_dlead"})
	assertConnectError(t, err, connect.CodePermissionDenied, "role")
}

// TestWP180Acceptance_H_InvariantsPrivateThreadAllMethodsAndNoDeleteAuditRow covers WP-180 Acceptance (h):
// owner and super_admin get `private_thread` on a member's private thread through EVERY ThreadService
// method (reflected from protobuf descriptors) + stream authorization; cannot turn off/delete audit
// rows; `DeleteAuditRow` does not exist on ANY protobuf service; cannot self-approve.
func TestWP180Acceptance_H_InvariantsPrivateThreadAllMethodsAndNoDeleteAuditRow(t *testing.T) {
	h := newTPHarness(t, nil)
	ctx := context.Background()

	h.seedMember("mem_owner", "Owner", true,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_sa", "SuperAdmin", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
		identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"},
	)
	h.seedMember("mem_alice", "Alice", false,
		identity.RoleGrant{Role: identity.RoleMember, Scope: "all"},
	)

	// Seed a private thread owned by Alice in SQLite.
	if err := h.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			 VALUES ('thr_alice_priv', NULL, 'private', 'mem_alice', 'Private scratch', 'idle', 1, 1)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Reflect over EVERY RPC method of ThreadService from thread.proto.
	threadSvc := v1.File_guildhall_v1_thread_proto.Services().ByName("ThreadService")
	if threadSvc == nil {
		t.Fatalf("ThreadService descriptor not found in File_guildhall_v1_thread_proto")
	}
	if threadSvc.Methods().Len() == 0 {
		t.Fatalf("ThreadService has 0 methods")
	}

	privateTarget := policy.Target{
		Kind:             "thread",
		ThreadID:         "thr_alice_priv",
		ThreadVisibility: "private",
		ThreadCreatorID:  "mem_alice",
	}

	for _, actorID := range []string{"mem_owner", "mem_sa"} {
		for i := 0; i < threadSvc.Methods().Len(); i++ {
			methodName := string(threadSvc.Methods().Get(i).Name())
			dec := h.pol.Evaluate(ctx, policy.Request{
				ActorIDs: []string{actorID},
				Action:   "ThreadService." + methodName,
				Target:   privateTarget,
			})
			if dec.Effect != policy.EffectDeny || dec.Reason != policy.ReasonPrivateThread || !errors.Is(dec.Err(), policy.ErrPrivateThread) {
				t.Fatalf("actor %s on ThreadService.%s private thread = %+v, want deny/private_thread", actorID, methodName, dec)
			}
		}

		// Also verify stream topic authorization refuses subscribing to another member's private thread.
		authz := stream.NewRoleAuthorizer(h.store, h.idSvc)
		subDec, subErr := authz.CanSubscribe(ctx, stream.Subscriber{MemberID: actorID}, "thread:thr_alice_priv")
		if subErr != nil {
			t.Fatalf("stream CanSubscribe(%s, private thread) unexpected err: %v", actorID, subErr)
		}
		if subDec.Allowed || subDec.Reason != "private_thread" {
			t.Fatalf("stream CanSubscribe(%s, private thread) = %+v, want denied with reason private_thread", actorID, subDec)
		}
	}

	// 2. Protobuf reflection across EVERY registered service in guildhall.v1:
	// `DeleteAuditRow` (and any audit-delete / audit-disable RPC) MUST NOT EXIST on ANY service.
	forbiddenAuditMethods := []string{
		"DeleteAuditRow",
		"DeleteAudit",
		"DeleteAuditRecord",
		"RemoveAuditRow",
		"EditAuditRow",
		"UpdateAuditRow",
		"DisableAudit",
		"DisableAuditLog",
		"TruncateAudit",
	}
	serviceCount := 0
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(string(fd.Package()), "guildhall.") {
			return true
		}
		for i := 0; i < fd.Services().Len(); i++ {
			svc := fd.Services().Get(i)
			serviceCount++
			for j := 0; j < svc.Methods().Len(); j++ {
				mName := string(svc.Methods().Get(j).Name())
				for _, bad := range forbiddenAuditMethods {
					if strings.EqualFold(mName, bad) {
						t.Errorf("forbidden audit-mutating RPC %s.%s exists in %s", svc.FullName(), mName, fd.Path())
					}
				}
			}
		}
		return true
	})
	if serviceCount == 0 {
		t.Fatalf("expected >0 guildhall.* protobuf services in GlobalFiles")
	}

	// Also verify *audit.Log Go type has NO Delete/Remove/Disable/Edit/Truncate method.
	auditType := reflect.TypeOf((*audit.Log)(nil))
	for i := 0; i < auditType.NumMethod(); i++ {
		name := strings.ToLower(auditType.Method(i).Name)
		if strings.Contains(name, "delete") || strings.Contains(name, "disable") || strings.Contains(name, "truncate") {
			t.Errorf("audit.Log unexpectedly exposes mutating method %s", auditType.Method(i).Name)
		}
	}

	// 3. Hard policy limits cannot be passed by owner or super_admin.
	for _, actorID := range []string{"mem_owner", "mem_sa"} {
		for _, hardAction := range []string{"private.read_others", "audit.disable", "audit.delete", "two_person.self_confirm"} {
			dec := h.pol.Evaluate(ctx, policy.Request{
				ActorIDs: []string{actorID},
				Action:   hardAction,
			})
			if dec.Effect != policy.EffectDeny || dec.Allowed {
				t.Fatalf("actor %s allowed hard-forbidden action %s: %+v", actorID, hardAction, dec)
			}
		}
	}

	// 4. Neither owner nor super_admin can self-approve a two-person action.
	for _, actorID := range []string{"mem_owner", "mem_sa"} {
		req, err := h.mgr.Request(ctx, twoperson.RequestInput{
			Action:      twoperson.ActionRotateHubAgeIdentity,
			Target:      "hub:" + actorID,
			InitiatorID: actorID,
			ClientKind:  identity.ClientKindMacOS,
		})
		if err != nil {
			t.Fatalf("Request(%s): %v", actorID, err)
		}
		_, err = h.mgr.Confirm(ctx, twoperson.ConfirmInput{
			RequestID:  req.ID,
			ActorID:    actorID,
			ClientKind: identity.ClientKindMacOS,
		})
		if !errors.Is(err, twoperson.ErrSelfConfirm) || twoperson.ReasonOf(err) != "self_confirm" {
			t.Fatalf("self-confirm for %s = %v, want self_confirm", actorID, err)
		}
	}
	h.verifyAuditChain()
}

// TestWP180Acceptance_I_V5FixtureMigrationExecutiveAndNoDefaultReleaseManager covers WP-180 Acceptance (i):
// a v5 fixture database with `owner`, `admin`, and `executive` lead variants (project/department scoped)
// and NO `release_manager` migrates cleanly through `0003_v6.sql`:
//   - v5 `owner` becomes `hub_owner` + `super_admin` (`scope: all`), zero `owner` role grants remain
//   - v5 `executive` lead variants become `executive` grants with `scope: all`
//   - v5 `admin` stays `admin`
//   - NO `release_manager` grant is added
func TestWP180Acceptance_I_V5FixtureMigrationExecutiveAndNoDefaultReleaseManager(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "guild.db")
	backupDir := filepath.Join(dir, "backups")

	// 1. Build a realistic v5 SQLite database by applying migrations 0001 and 0002 only.
	allMigs, err := migrations.All()
	if err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite3", "file:"+dbPath+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at INTEGER NOT NULL,
			sha256 TEXT NOT NULL
		)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range allMigs {
		if m.Version > 2 {
			continue
		}
		if _, err := rawDB.ExecContext(ctx, m.SQL); err != nil {
			t.Fatalf("apply migration %d: %v", m.Version, err)
		}
		sum := sha256.Sum256([]byte(m.SQL))
		if _, err := rawDB.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at, sha256) VALUES (?, 1000, ?)`,
			m.Version, hex.EncodeToString(sum[:])); err != nil {
			t.Fatal(err)
		}
	}

	// Seed v5 fixture data: owner, admin, two executive lead variants (project + department), developer,
	// and explicitly NO release_manager grants.
	const v5Seed = `
	INSERT INTO organization (id, name, kind, created_at) VALUES ('org_v5', 'V5 Corp', 'company', 1000);
	INSERT INTO project (id, org_id, name, stage, created_at) VALUES
		('prj_alpha', 'org_v5', 'Alpha', 'build', 1000),
		('prj_beta',  'org_v5', 'Beta',  'build', 1000);
	INSERT INTO member (id, feishu_open_id, name, language, status) VALUES
		('mem_v5_owner', 'ou_v5_owner', 'Founder', 'zh-Hans', 'active'),
		('mem_v5_admin', 'ou_v5_admin', 'OpsAdmin', 'en', 'active'),
		('mem_v5_chair', 'ou_v5_chair', 'Chairman', 'zh-Hans', 'active'),
		('mem_v5_cto',   'ou_v5_cto',   'CTO', 'en', 'active'),
		('mem_v5_dev',   'ou_v5_dev',   'Engineer', 'en', 'active');
	INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES
		('mem_v5_owner', 'owner', 'all', 'guildctl-init', 1000),
		('mem_v5_admin', 'admin', 'all', 'mem_v5_owner', 1100),
		('mem_v5_chair', 'executive', 'project:prj_alpha', 'mem_v5_owner', 1200),
		('mem_v5_chair', 'executive', 'project:prj_beta',  'mem_v5_owner', 1201),
		('mem_v5_cto',   'executive', 'department:dept_tech', 'mem_v5_owner', 1300),
		('mem_v5_dev',   'developer', 'project:prj_alpha', 'mem_v5_owner', 1400);
	`
	if _, err := rawDB.ExecContext(ctx, v5Seed); err != nil {
		t.Fatalf("seed v5 fixture: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. Open via store.Open -> automatically backs up and runs 0003_v6.sql.
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:      dbPath,
		BackupDir: backupDir,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open migrating v5 fixture: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 3. Verify migrated state through both SQLite and identity/policy services.
	sessionKey := make([]byte, 32)
	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{SessionKey: sessionKey}, identity.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.New(ctx, policy.Options{Store: st})
	if err != nil {
		t.Fatal(err)
	}

	// Owner moved to hub_owner + super_admin; zero role='owner' grants remain.
	isOwner, err := idSvc.IsOwner(ctx, "mem_v5_owner")
	if err != nil || !isOwner {
		t.Fatalf("v5 owner IsOwner = %v, err=%v; want true", isOwner, err)
	}
	ownerRoles, err := idSvc.RolesOf(ctx, "mem_v5_owner")
	if err != nil || !hasRoleInSlice(ownerRoles, identity.RoleSuperAdmin) {
		t.Fatalf("v5 owner missing migrated super_admin grant: %+v", ownerRoles)
	}
	var legacyOwnerCount int
	if err := st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM role_grant WHERE role = 'owner'`).Scan(&legacyOwnerCount)
	}); err != nil {
		t.Fatal(err)
	}
	if legacyOwnerCount != 0 {
		t.Fatalf("found %d legacy owner grants after v6 migration, want 0", legacyOwnerCount)
	}

	// Both v5 executive variants became executive grants with scope='all' (deduplicated per member).
	_, execGrants, err := idSvc.ListRoles(ctx, identity.ListRolesFilter{Role: identity.RoleExecutive})
	if err != nil {
		t.Fatal(err)
	}
	if len(execGrants) != 2 {
		t.Fatalf("migrated executive grants = %d (%+v), want 2 (Chairman + CTO)", len(execGrants), execGrants)
	}
	for _, g := range execGrants {
		if g.Scope != identity.ScopeAll {
			t.Fatalf("migrated executive grant %+v has scope %q, want 'all'", g, g.Scope)
		}
	}

	// v5 admin stayed admin.
	adminRoles, err := idSvc.RolesOf(ctx, "mem_v5_admin")
	if err != nil || !hasRoleInSlice(adminRoles, identity.RoleAdmin) {
		t.Fatalf("v5 admin grant lost after migration: %+v", adminRoles)
	}

	// NO release_manager grant was added (Q33 / WP-180 step 9 & Acceptance (i)).
	_, rmGrants, err := idSvc.ListRoles(ctx, identity.ListRolesFilter{Role: identity.RoleReleaseManager})
	if err != nil {
		t.Fatal(err)
	}
	if len(rmGrants) != 0 {
		t.Fatalf("migration unexpectedly created %d release_manager grants: %+v", len(rmGrants), rmGrants)
	}

	// Policy engine recognizes migrated executive as read_only on shared threads across all projects.
	chairActor, err := pol.LoadActor(ctx, "mem_v5_chair")
	if err != nil {
		t.Fatal(err)
	}
	dec := pol.CanReadThread(ctx, chairActor, policy.Target{
		Kind:             "thread",
		ProjectID:        "prj_beta",
		ThreadVisibility: "shared",
	})
	if dec.Effect != policy.EffectReadOnly {
		t.Fatalf("migrated executive CanReadThread = %+v, want read_only", dec)
	}
}

func hasRoleInSlice(grants []identity.RoleGrant, role identity.Role) bool {
	for _, g := range grants {
		if g.Role == role {
			return true
		}
	}
	return false
}

func findEffectivePerm(list []*v1.EffectivePermission, perm, scope string) *v1.EffectivePermission {
	for _, p := range list {
		if p.GetPermission() == perm && p.GetScope() == scope {
			return p
		}
	}
	return nil
}
