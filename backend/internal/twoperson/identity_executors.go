package twoperson

import (
	"context"
	"errors"
	"fmt"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// RegisterIdentityExecutors wires the role-grant two-person executors (grant_super_admin,
// revoke_super_admin, revoke_last_release_manager) onto mgr so confirmations and matured solo
// delays apply the role_grant change atomically in the same SQLite writer transaction (R30, WP-180).
func RegisterIdentityExecutors(mgr *Manager, idSvc *identity.Service) {
	if mgr == nil || idSvc == nil {
		return
	}

	mgr.RegisterExecutor(ActionGrantSuperAdmin, ActionExecutorFunc(func(ctx context.Context, w *store.Writer, req Request) (string, func(context.Context), error) {
		memberID := stringFromPayload(req.Payload, "member_id", req.Target)
		scope := stringFromPayload(req.Payload, "scope", identity.ScopeAll)
		reason := stringFromPayload(req.Payload, "reason", req.Reason)
		exp := int64PtrFromPayload(req.Payload, "expires_at")

		grant, after, err := idSvc.ApplyRoleGrantTx(ctx, w, identity.GrantRoleInput{
			ActorID:   req.InitiatorID,
			MemberID:  memberID,
			Role:      identity.RoleSuperAdmin,
			Scope:     scope,
			ExpiresAt: exp,
			Reason:    reason,
		})
		if err != nil {
			return "", nil, err
		}
		return grant.GrantID, after, nil
	}))

	mgr.RegisterExecutor(ActionRevokeSuperAdmin, ActionExecutorFunc(func(ctx context.Context, w *store.Writer, req Request) (string, func(context.Context), error) {
		memberID := stringFromPayload(req.Payload, "member_id", req.Target)
		scope := stringFromPayload(req.Payload, "scope", identity.ScopeAll)
		reason := stringFromPayload(req.Payload, "reason", req.Reason)

		after, err := idSvc.ApplyRoleRevokeTx(ctx, w, identity.RevokeRoleInput{
			ActorID:  req.InitiatorID,
			MemberID: memberID,
			Role:     identity.RoleSuperAdmin,
			Scope:    scope,
			Reason:   reason,
		})
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("revoked:%s", identity.FormatGrantID(memberID, identity.RoleSuperAdmin, scope)), after, nil
	}))

	mgr.RegisterExecutor(ActionRevokeLastReleaseManager, ActionExecutorFunc(func(ctx context.Context, w *store.Writer, req Request) (string, func(context.Context), error) {
		memberID := stringFromPayload(req.Payload, "member_id", req.Target)
		scope := stringFromPayload(req.Payload, "scope", identity.ScopeAll)
		reason := stringFromPayload(req.Payload, "reason", req.Reason)

		after, err := idSvc.ApplyRoleRevokeTx(ctx, w, identity.RevokeRoleInput{
			ActorID:  req.InitiatorID,
			MemberID: memberID,
			Role:     identity.RoleReleaseManager,
			Scope:    scope,
			Reason:   reason,
		})
		if err != nil {
			return "", nil, err
		}
		return fmt.Sprintf("revoked:%s", identity.FormatGrantID(memberID, identity.RoleReleaseManager, scope)), after, nil
	}))
}

type identityCoordinatorAdapter struct {
	mgr *Manager
}

// NewIdentityCoordinator adapts *Manager onto identity.TwoPersonCoordinator so internal/identity
// initiates two-person requests without an import cycle.
func NewIdentityCoordinator(mgr *Manager) identity.TwoPersonCoordinator {
	return identityCoordinatorAdapter{mgr: mgr}
}

func (a identityCoordinatorAdapter) RequestFromIdentity(ctx context.Context, in identity.TwoPersonRequestInput) (identity.TwoPersonPending, error) {
	req, err := a.mgr.Request(ctx, RequestInput{
		Action:        in.Action,
		Target:        in.Target,
		Summary:       in.Summary,
		Reason:        in.Reason,
		Payload:       in.Payload,
		InitiatorID:   in.InitiatorID,
		ClientKind:    in.ClientKind,
		SoloConfirmed: in.SoloConfirmed,
	})
	if err != nil {
		return identity.TwoPersonPending{}, mapToIdentityError(err)
	}
	return identity.TwoPersonPending{
		RequestID: req.ID,
		State:     string(req.State),
		SoloDueAt: req.SoloDueAt,
		ExpiresAt: req.ExpiresAt,
	}, nil
}

func mapToIdentityError(err error) error {
	var te *Error
	if !errors.As(err, &te) {
		return err
	}
	switch te.Reason {
	case ReasonTwoPersonPending:
		return &identity.Error{Code: identity.CodeFailedPrecondition, Reason: identity.ReasonTwoPersonPending, Message: te.Message, Cause: err}
	case ReasonDesktopRequired:
		return &identity.Error{Code: identity.CodePermissionDenied, Reason: identity.ReasonDesktopRequired, Message: te.Message, Cause: err}
	case ReasonSuperAdminOnly:
		return &identity.Error{Code: identity.CodePermissionDenied, Reason: identity.ReasonSuperAdminOnly, Message: te.Message, Cause: err}
	case ReasonMemberDeactivated:
		return &identity.Error{Code: identity.CodePermissionDenied, Reason: identity.ReasonMemberDeactivated, Message: te.Message, Cause: err}
	case ReasonRole:
		return &identity.Error{Code: identity.CodePermissionDenied, Reason: identity.ReasonRole, Message: te.Message, Cause: err}
	default:
		switch te.Code {
		case CodeInvalidArgument:
			return &identity.Error{Code: identity.CodeInvalidArgument, Message: te.Message, Cause: err}
		case CodeNotFound:
			return &identity.Error{Code: identity.CodeNotFound, Message: te.Message, Cause: err}
		case CodeFailedPrecondition:
			return &identity.Error{Code: identity.CodeFailedPrecondition, Reason: te.Reason, Message: te.Message, Cause: err}
		default:
			return err
		}
	}
}

func stringFromPayload(m map[string]any, key, fallback string) string {
	if m != nil {
		if v, ok := m[key].(string); ok && v != "" {
			return v
		}
	}
	return fallback
}

func int64PtrFromPayload(m map[string]any, key string) *int64 {
	if m == nil {
		return nil
	}
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case float64:
		n := int64(v)
		return &n
	case int64:
		n := v
		return &n
	case int:
		n := int64(v)
		return &n
	default:
		return nil
	}
}
