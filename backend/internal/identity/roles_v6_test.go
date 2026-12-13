package identity_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type captureRoleNotifier struct {
	mu      sync.Mutex
	notices []identity.RoleNotice
}

func (n *captureRoleNotifier) NotifyRoleChanged(_ context.Context, notice identity.RoleNotice) error {
	n.mu.Lock()
	n.notices = append(n.notices, notice)
	n.mu.Unlock()
	return nil
}

func (n *captureRoleNotifier) list() []identity.RoleNotice {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]identity.RoleNotice(nil), n.notices...)
}

func TestV6SelfRevokeDeactivateMemberAndReleaseManagerOwnerNotice(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)
	notif := &captureRoleNotifier{}

	// Rebuild service on same store with Notifier attached.
	svc, err := identity.New(ctx, h.st, identity.ServiceConfig{
		SessionKey:  []byte("0123456789abcdef0123456789abcdef"),
		CallbackURL: "https://hub.example/auth/feishu/callback",
	}, identity.Deps{
		Feishu:       h.feishuCli,
		Audit:        h.audit,
		Alerts:       h.alerts,
		Reauthorizer: h.reauth,
		TokenBroker:  h.broker,
		Notifier:     notif,
		Now:          h.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	initRes, err := svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Team", FeishuOpenID: "ou_owner", Name: "Owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerID := initRes.Member.ID

	adminM, err := svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerID, Status: "active", Contact: identity.FeishuUserInfo{OpenID: "ou_admin", Name: "Admin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rm1, err := svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerID, Status: "active", Contact: identity.FeishuUserInfo{OpenID: "ou_rm1", Name: "RM One"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rm2, err := svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerID, Status: "active", Contact: identity.FeishuUserInfo{OpenID: "ou_rm2", Name: "RM Two"},
	})
	if err != nil {
		t.Fatal(err)
	}
	devM, err := svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerID, Status: "active", Contact: identity.FeishuUserInfo{OpenID: "ou_dev", Name: "Dev"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: ownerID, MemberID: adminM.ID, Role: identity.RoleAdmin, Scope: "all", Reason: "platform admin",
	}); err != nil {
		t.Fatal(err)
	}

	// Self-revoke is refused with permission_denied/self_grant (WP-180 step 2).
	if err := svc.RevokeRole(ctx, identity.RevokeRoleInput{
		ActorID: adminM.ID, MemberID: adminM.ID, Role: identity.RoleAdmin, Scope: "all", Reason: "self revoke",
	}); !errors.Is(err, identity.ErrSelfGrant) {
		t.Fatalf("self RevokeRole err = %v, want ErrSelfGrant", err)
	}

	// Admin grants release_manager to two members -> owner receives a Feishu notice for each.
	for _, rmID := range []string{rm1.ID, rm2.ID} {
		if _, err := svc.GrantRole(ctx, identity.GrantRoleInput{
			ActorID: adminM.ID, MemberID: rmID, Role: identity.RoleReleaseManager, Scope: "all", Reason: "release duty",
		}); err != nil {
			t.Fatalf("grant release_manager to %s: %v", rmID, err)
		}
	}
	// Revoking one of two release_managers succeeds immediately and notifies the owner.
	if err := svc.RevokeRole(ctx, identity.RevokeRoleInput{
		ActorID: adminM.ID, MemberID: rm1.ID, Role: identity.RoleReleaseManager, Scope: "all", Reason: "rotation",
	}); err != nil {
		t.Fatalf("revoke non-last release_manager: %v", err)
	}

	ownerGrantNotices := 0
	ownerRevokeNotices := 0
	for _, n := range notif.list() {
		if n.RecipientID == ownerID && n.Role == identity.RoleReleaseManager {
			if n.Event == "role.granted" {
				ownerGrantNotices++
			}
			if n.Event == "role.revoked" {
				ownerRevokeNotices++
			}
		}
	}
	if ownerGrantNotices != 2 || ownerRevokeNotices != 1 {
		t.Fatalf("owner release_manager notices: granted=%d revoked=%d, want 2 and 1", ownerGrantNotices, ownerRevokeNotices)
	}

	// DeactivateMember protections:
	// 1. Owner cannot be deactivated.
	if _, err := svc.DeactivateMember(ctx, identity.DeactivateMemberInput{
		ActorID: ownerID, MemberID: ownerID, Reason: "test", ConfirmName: "Owner",
	}); !errors.Is(err, identity.ErrOwnerCannotBeDeactivated) {
		t.Fatalf("deactivate owner err = %v, want ErrOwnerCannotBeDeactivated", err)
	}
	// 2. Self deactivation refused.
	if _, err := svc.DeactivateMember(ctx, identity.DeactivateMemberInput{
		ActorID: adminM.ID, MemberID: adminM.ID, Reason: "test", ConfirmName: "Admin",
	}); !errors.Is(err, identity.ErrSelfGrant) {
		t.Fatalf("self deactivate err = %v, want ErrSelfGrant", err)
	}
	// 3. Plain admin cannot deactivate another admin (requires super_admin).
	admin2, err := svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerID, Status: "active", Contact: identity.FeishuUserInfo{OpenID: "ou_admin2", Name: "Admin2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: ownerID, MemberID: admin2.ID, Role: identity.RoleAdmin, Scope: "all", Reason: "second admin",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeactivateMember(ctx, identity.DeactivateMemberInput{
		ActorID: adminM.ID, MemberID: admin2.ID, Reason: "admin vs admin", ConfirmName: "Admin2",
	}); !errors.Is(err, identity.ErrSuperAdminOnly) {
		t.Fatalf("plain admin deactivating admin err = %v, want ErrSuperAdminOnly", err)
	}
	// Plain admin can deactivate regular member (devM); super_admin can deactivate admin (adminM).
	deactDev, err := svc.DeactivateMember(ctx, identity.DeactivateMemberInput{
		ActorID: adminM.ID, MemberID: devM.ID, Reason: "left team", ConfirmName: "Dev",
	})
	if err != nil {
		t.Fatalf("admin deactivate devM: %v", err)
	}
	if deactDev.Status != "deactivated" || len(deactDev.Roles) != 0 {
		t.Fatalf("deactivated member = %+v", deactDev)
	}
	deactAdmin, err := svc.DeactivateMember(ctx, identity.DeactivateMemberInput{
		ActorID: ownerID, MemberID: adminM.ID, Reason: "admin offboarded", ConfirmName: "Admin",
	})
	if err != nil {
		t.Fatalf("super_admin deactivate adminM: %v", err)
	}
	if deactAdmin.Status != "deactivated" {
		t.Fatalf("deactivated admin status = %q, want deactivated", deactAdmin.Status)
	}

	// Role expiry sweeper skips owner's super_admin defensively even if a stray expiry existed.
	pastMs := h.clock.Now().Add(-time.Minute).UnixMilli()
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`UPDATE role_grant SET expires_at = ? WHERE member_id = ? AND role = 'super_admin'`,
			pastMs, ownerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	swept, err := svc.SweepExpiredRoles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range swept {
		if g.MemberID == ownerID && g.Role == identity.RoleSuperAdmin {
			t.Fatalf("sweeper must never remove hub owner's super_admin")
		}
	}
}
