package twoperson

import (
	"context"
	"fmt"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// AdminHandler exposes Connect RPC adapters for AdminService two-person action endpoints
// (ListTwoPersonActions, ConfirmTwoPersonAction, CancelTwoPersonAction — members.proto, R30).
type AdminHandler struct {
	mgr *Manager
}

// NewAdminHandler wraps mgr as a Connect RPC adapter for AdminService.
func NewAdminHandler(mgr *Manager) *AdminHandler {
	return &AdminHandler{mgr: mgr}
}

// ListTwoPersonActions implements AdminService.ListTwoPersonActions.
func (h *AdminHandler) ListTwoPersonActions(
	ctx context.Context,
	req *v1.ListTwoPersonActionsRequest,
) (*v1.ListTwoPersonActionsResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, "missing authentication")
	}
	actor, err := h.mgr.policy.LoadActor(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(mapPolicyError(err))
	}
	if actor.EffectiveStatus() != policy.MemberStatusActive {
		return nil, ToConnectError(ErrMemberDeactivated)
	}
	nowMs := h.mgr.now().UTC().UnixMilli()
	canViewAll := isAdminOrSuperAdmin(actor, nowMs) || hasReleaseManager(actor, nowMs)

	var states []State
	for _, ps := range req.GetState() {
		if ps == v1.TwoPersonState_TWO_PERSON_STATE_UNSPECIFIED {
			continue
		}
		st, err := StateFromProto(ps)
		if err != nil {
			return nil, ToConnectError(err)
		}
		states = append(states, st)
	}
	all, err := h.mgr.List(ctx, ListFilter{States: states})
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.TwoPersonRequest, 0, len(all))
	for _, r := range all {
		if !canViewAll && r.InitiatorID != sess.MemberID && r.Target != sess.MemberID {
			continue
		}
		out = append(out, RequestToProto(r))
	}
	return &v1.ListTwoPersonActionsResponse{Requests: out}, nil
}

// ConfirmTwoPersonAction implements AdminService.ConfirmTwoPersonAction (desktop-only, R30/R36).
func (h *AdminHandler) ConfirmTwoPersonAction(
	ctx context.Context,
	req *v1.ConfirmTwoPersonActionRequest,
) (*v1.ConfirmTwoPersonActionResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, "missing authentication")
	}
	updated, err := h.mgr.Confirm(ctx, ConfirmInput{
		RequestID:  req.GetRequestId(),
		ActorID:    sess.MemberID,
		ClientKind: sess.ClientKind,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.ConfirmTwoPersonActionResponse{
		Request: RequestToProto(updated),
		Result:  updated.Result,
	}, nil
}

// CancelTwoPersonAction implements AdminService.CancelTwoPersonAction (desktop-only, R30/R36).
func (h *AdminHandler) CancelTwoPersonAction(
	ctx context.Context,
	req *v1.CancelTwoPersonActionRequest,
) (*v1.CancelTwoPersonActionResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, "missing authentication")
	}
	updated, err := h.mgr.Cancel(ctx, CancelInput{
		RequestID:  req.GetRequestId(),
		ActorID:    sess.MemberID,
		Reason:     req.GetReason(),
		ClientKind: sess.ClientKind,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.CancelTwoPersonActionResponse{
		Request: RequestToProto(updated),
	}, nil
}

// RequestToProto converts a Request to *guildhallv1.TwoPersonRequest.
func RequestToProto(r Request) *v1.TwoPersonRequest {
	out := &v1.TwoPersonRequest{
		Id:              r.ID,
		Action:          ActionToProto(r.Action),
		Target:          r.Target,
		Summary:         r.Summary,
		Initiator:       &v1.MemberRef{MemberId: r.InitiatorID, Name: r.InitiatorName},
		InitiatedAt:     r.InitiatedAt,
		ExpiresAt:       r.ExpiresAt,
		NeedsSuperAdmin: r.NeedsSuperAdmin,
		State:           StateToProto(r.State),
		Result:          r.Result,
	}
	if r.SecondID != "" {
		out.Second = &v1.MemberRef{MemberId: r.SecondID, Name: r.SecondName}
	}
	if r.SecondAt != nil {
		out.SecondAt = proto.Int64(*r.SecondAt)
	}
	if r.SoloDueAt != nil {
		out.SoloDueAt = proto.Int64(*r.SoloDueAt)
	}
	return out
}

// PendingToProto converts a pending/solo_delayed Request to *guildhallv1.TwoPersonPending.
func PendingToProto(r Request) *v1.TwoPersonPending {
	out := &v1.TwoPersonPending{
		TwoPersonRequestId: r.ID,
		State:              StateToProto(r.State),
		ExpiresAt:          r.ExpiresAt,
	}
	if r.SoloDueAt != nil {
		out.SoloDueAt = proto.Int64(*r.SoloDueAt)
	}
	return out
}

// ActionToProto maps a canonical two-person action string to guildhall.v1.TwoPersonAction.
func ActionToProto(action string) v1.TwoPersonAction {
	switch action {
	case ActionGrantSuperAdmin:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_GRANT_SUPER_ADMIN
	case ActionRevokeSuperAdmin:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REVOKE_SUPER_ADMIN
	case ActionOwnershipTransfer:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_OWNERSHIP_TRANSFER
	case ActionSigningMaintenance:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_SIGNING_MAINTENANCE
	case ActionDeleteOrganization:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_DELETE_ORGANIZATION
	case ActionRotateHubAgeIdentity:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_ROTATE_HUB_AGE_IDENTITY
	case ActionReplaceArchiveCredentials:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REPLACE_ARCHIVE_CREDENTIALS
	case ActionReplaceBackupCredentials:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REPLACE_BACKUP_CREDENTIALS
	case ActionRevokeLastReleaseManager:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REVOKE_LAST_RELEASE_MANAGER
	default:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_UNSPECIFIED
	}
}

// StateToProto maps a domain State to guildhall.v1.TwoPersonState.
func StateToProto(st State) v1.TwoPersonState {
	switch st {
	case StatePending:
		return v1.TwoPersonState_TWO_PERSON_STATE_PENDING
	case StateConfirmed:
		return v1.TwoPersonState_TWO_PERSON_STATE_CONFIRMED
	case StateCancelled:
		return v1.TwoPersonState_TWO_PERSON_STATE_CANCELLED
	case StateExpired:
		return v1.TwoPersonState_TWO_PERSON_STATE_EXPIRED
	case StateSoloDelayed:
		return v1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED
	case StateDone:
		return v1.TwoPersonState_TWO_PERSON_STATE_DONE
	case StateFailed:
		return v1.TwoPersonState_TWO_PERSON_STATE_FAILED
	default:
		return v1.TwoPersonState_TWO_PERSON_STATE_UNSPECIFIED
	}
}

// StateFromProto maps guildhall.v1.TwoPersonState to a domain State.
func StateFromProto(st v1.TwoPersonState) (State, error) {
	switch st {
	case v1.TwoPersonState_TWO_PERSON_STATE_PENDING:
		return StatePending, nil
	case v1.TwoPersonState_TWO_PERSON_STATE_CONFIRMED:
		return StateConfirmed, nil
	case v1.TwoPersonState_TWO_PERSON_STATE_CANCELLED:
		return StateCancelled, nil
	case v1.TwoPersonState_TWO_PERSON_STATE_EXPIRED:
		return StateExpired, nil
	case v1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED:
		return StateSoloDelayed, nil
	case v1.TwoPersonState_TWO_PERSON_STATE_DONE:
		return StateDone, nil
	case v1.TwoPersonState_TWO_PERSON_STATE_FAILED:
		return StateFailed, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unknown two-person state %v", st), nil)
	}
}

func hasReleaseManager(actor policy.Actor, nowMs int64) bool {
	for _, g := range actor.Roles {
		if policy.IsExpiredGrant(g, nowMs) {
			continue
		}
		if g.Role == policy.RoleReleaseManager && g.Scope == policy.ScopeAll {
			return true
		}
	}
	return false
}
