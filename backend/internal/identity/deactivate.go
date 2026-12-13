package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// DeactivateMemberInput specifies an AdminService.DeactivateMember mutation (R29, R31, WP-180/181).
type DeactivateMemberInput struct {
	ActorID     string
	MemberID    string
	Reason      string
	ConfirmName string
	ClientKind  ClientKind
}

// DeactivateMember enforces owner protection (owner_cannot_be_deactivated), self-deactivation refusal,
// and role hierarchy checks (admin deactivates non-admins; super_admin deactivates admins; a
// super_admin must lose super_admin via two-person first). When allowed, it atomically locks the
// account, revokes all role_grant rows and devices, updates caches, closes sockets, and audits.
func (s *Service) DeactivateMember(ctx context.Context, in DeactivateMemberInput) (Member, error) {
	in.Reason = strings.TrimSpace(in.Reason)
	in.ConfirmName = strings.TrimSpace(in.ConfirmName)
	if in.ActorID == "" || in.MemberID == "" {
		return Member{}, newError(ErrInvalidArgument, "actor_id and member_id are required", nil)
	}
	if isMobileOrH5Client(in.ClientKind) {
		err := newError(ErrDesktopRequired, "deactivating a member requires a desktop client", nil)
		s.auditDeactivateRefusal(ctx, in.ActorID, in.MemberID, err)
		return Member{}, err
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		revokedGrants    []RoleGrant
		revokedDeviceIDs []string
		updatedMember    Member
	)

	err := s.store.Tx(ctx, func(w *store.Writer) error {
		actorStatus, err := getMemberStatusTx(ctx, w, in.ActorID)
		if err != nil {
			return err
		}
		if actorStatus != "active" {
			return newError(ErrMemberDeactivated, "caller account is not active", nil)
		}

		target, err := loadMember(ctx, w, in.MemberID, nowMs)
		if err != nil {
			return err
		}

		// R29 / WP-180 step 3 & Acceptance (d): nobody can deactivate the hub owner.
		var ownerID string
		if err := w.QueryRowContext(ctx, `SELECT member_id FROM hub_owner WHERE id = 1`).Scan(&ownerID); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read hub_owner: %w", err)
		}
		if ownerID != "" && ownerID == in.MemberID {
			return newError(ErrOwnerCannotBeDeactivated, "the hub owner cannot be deactivated before transferring ownership", nil)
		}

		// Nobody can deactivate themselves (C7, WP-181).
		if in.ActorID == in.MemberID {
			return newError(ErrSelfGrant, "a member cannot deactivate themselves", nil)
		}

		if target.Status == "deactivated" {
			return newError(ErrMemberDeactivated, "member is already deactivated", nil)
		}

		actorGrants, err := queryRoleGrants(ctx, w, ListRolesFilter{MemberID: in.ActorID}, nowMs)
		if err != nil {
			return err
		}
		isSuperAdmin := hasRole(actorGrants, RoleSuperAdmin, ScopeAll)
		isAdmin := isSuperAdmin || hasRole(actorGrants, RoleAdmin, ScopeAll)
		if !isAdmin {
			return newError(ErrRoleDenied, "deactivating a member requires admin or super_admin", nil)
		}

		targetIsSuperAdmin := hasRole(target.Roles, RoleSuperAdmin, ScopeAll)
		targetIsAdmin := targetIsSuperAdmin || hasRole(target.Roles, RoleAdmin, ScopeAll)
		if targetIsSuperAdmin {
			return newError(ErrSuperAdminOnly, "a super_admin must have super_admin revoked through two-person confirmation before deactivation", nil)
		}
		if targetIsAdmin && !isSuperAdmin {
			return newError(ErrSuperAdminOnly, "deactivating an admin requires super_admin", nil)
		}
		if in.ConfirmName != "" && in.ConfirmName != target.Name {
			return newError(ErrInvalidArgument, "confirm_name must match the member's display name", nil)
		}

		// Snapshot all grants (including expired) being removed.
		allGrants, err := queryRoleGrants(ctx, w, ListRolesFilter{MemberID: in.MemberID, IncludeExpired: true}, nowMs)
		if err != nil {
			return err
		}
		revokedGrants = allGrants

		if _, err := w.ExecContext(ctx, `
			UPDATE member
			SET status = 'deactivated', deactivated_at = ?, deactivated_by = ?, version = version + 1
			WHERE id = ?`, nowMs, in.ActorID, in.MemberID); err != nil {
			return fmt.Errorf("deactivate member %s: %w", in.MemberID, err)
		}
		if _, err := w.ExecContext(ctx, `DELETE FROM role_grant WHERE member_id = ?`, in.MemberID); err != nil {
			return fmt.Errorf("delete role_grant for deactivated member %s: %w", in.MemberID, err)
		}
		if _, err := w.ExecContext(ctx, `DELETE FROM project_member WHERE member_id = ?`, in.MemberID); err != nil {
			return fmt.Errorf("delete project_member for deactivated member %s: %w", in.MemberID, err)
		}

		dRows, err := w.QueryContext(ctx, `SELECT id FROM device WHERE member_id = ? AND revoked_at IS NULL`, in.MemberID)
		if err != nil {
			return fmt.Errorf("list devices for deactivated member %s: %w", in.MemberID, err)
		}
		for dRows.Next() {
			var did string
			if err := dRows.Scan(&did); err != nil {
				_ = dRows.Close()
				return err
			}
			revokedDeviceIDs = append(revokedDeviceIDs, did)
		}
		if err := dRows.Close(); err != nil {
			return err
		}
		if err := dRows.Err(); err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx,
			`UPDATE device SET revoked_at = ?, refresh_hash = NULL WHERE member_id = ? AND revoked_at IS NULL`,
			nowMs, in.MemberID); err != nil {
			return fmt.Errorf("revoke devices for deactivated member %s: %w", in.MemberID, err)
		}

		for _, g := range revokedGrants {
			evBytes, err := json.Marshal(map[string]any{
				"member_id":  g.MemberID,
				"role":       string(g.Role),
				"scope":      g.Scope,
				"revoked_by": in.ActorID,
				"revoked_at": nowMs,
				"reason":     "deactivated",
			})
			if err != nil {
				return err
			}
			if _, err := w.AppendEvent(ctx, "hub", "role.revoked", evBytes); err != nil {
				return fmt.Errorf("append role.revoked event: %w", err)
			}
		}

		evBytes, err := json.Marshal(map[string]any{
			"member_id":      in.MemberID,
			"feishu_open_id": target.FeishuOpenID,
			"name":           target.Name,
			"status":         "deactivated",
			"by":             in.ActorID,
			"reason":         in.Reason,
		})
		if err != nil {
			return err
		}
		if _, err := w.AppendEvent(ctx, "hub", "member.deactivated", evBytes); err != nil {
			return fmt.Errorf("append member.deactivated event: %w", err)
		}

		updatedMember, err = loadMember(ctx, w, in.MemberID, nowMs)
		return err
	})
	if err != nil {
		s.auditDeactivateRefusal(ctx, in.ActorID, in.MemberID, err)
		return Member{}, err
	}

	for _, did := range revokedDeviceIDs {
		s.markDeviceRevoked(did)
		_ = s.deps.Reauthorizer.RevokeDevice(ctx, did)
	}
	s.mu.Lock()
	s.memberStatus[in.MemberID] = "deactivated"
	s.memberVersions[in.MemberID]++
	newVer := s.memberVersions[in.MemberID]
	s.mu.Unlock()

	_ = s.deps.Reauthorizer.ReauthorizeMember(ctx, in.MemberID, newVer)
	_ = s.deps.TokenBroker.DeleteFeishuUserToken(ctx, in.MemberID)

	for _, g := range revokedGrants {
		_ = s.deps.Audit.Record(ctx, AuditEvent{
			Action: "role.revoked",
			Actor:  in.ActorID,
			Target: in.MemberID,
			Detail: map[string]any{
				"role":   string(g.Role),
				"scope":  g.Scope,
				"reason": "deactivated",
			},
		})
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.deactivated",
		Actor:  in.ActorID,
		Target: in.MemberID,
		Detail: map[string]any{
			"reason":          in.Reason,
			"revoked_devices": len(revokedDeviceIDs),
			"revoked_grants":  len(revokedGrants),
		},
	})
	return updatedMember, nil
}

func (s *Service) auditDeactivateRefusal(ctx context.Context, actorID, targetID string, err error) {
	reason := ReasonOf(err)
	if reason == "" {
		return
	}
	_ = s.deps.Audit.Record(ctx, AuditEvent{
		Action: "member.deactivate_refused",
		Actor:  actorID,
		Target: targetID,
		Detail: map[string]any{"reason": reason},
	})
}
