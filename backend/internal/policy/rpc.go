package policy

import (
	"context"
	"errors"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// AdminHandler exposes Connect RPC adapters owned by internal/policy (AdminService.GetEffectivePermissions,
// Master Plan C7, WP-180).
type AdminHandler struct {
	eng *Engine
}

// NewAdminHandler wraps eng as a Connect RPC adapter for policy-owned AdminService methods.
func NewAdminHandler(eng *Engine) *AdminHandler {
	return &AdminHandler{eng: eng}
}

// GetEffectivePermissions implements AdminService.GetEffectivePermissions (Master Plan C7, WP-180).
// Accessible to admins/super_admins for any member, to leads for members of their projects, and to
// every active member for themselves.
func (h *AdminHandler) GetEffectivePermissions(
	ctx context.Context,
	req *v1.GetEffectivePermissionsRequest,
) (*v1.GetEffectivePermissionsResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, "missing authentication")
	}
	var scope string
	if req.Scope != nil {
		scope = req.GetScope()
	}
	memberID, rows, err := h.eng.GetEffectivePermissions(ctx, sess.MemberID, req.GetMemberId(), scope)
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.EffectivePermission, 0, len(rows))
	for _, r := range rows {
		out = append(out, EffectivePermissionToProto(r))
	}
	return &v1.GetEffectivePermissionsResponse{
		MemberId:    memberID,
		Permissions: out,
	}, nil
}

// EffectivePermissionToProto converts an EffectivePermission row to *guildhallv1.EffectivePermission.
func EffectivePermissionToProto(p EffectivePermission) *v1.EffectivePermission {
	out := &v1.EffectivePermission{
		Permission: p.Permission,
		Scope:      p.Scope,
		Allowed:    p.Allowed,
		NotGranted: p.NotGranted,
	}
	if p.SourceGrant != nil {
		out.SourceGrant = identity.RoleGrantToProto(*p.SourceGrant)
	}
	return out
}

// ToConnectError converts a *policy.Error into a *connect.Error carrying a canonical guildhall.v1.ErrorDetail
// (contracts/errors.md, R1, ADR 0013). Non-domain errors map to CodeInternal without leaking internals.
func ToConnectError(err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	var pe *Error
	if !errors.As(err, &pe) {
		return connect.NewError(connect.CodeInternal, "internal error").WithCause(err)
	}
	code := connect.CodeInternal
	switch pe.Code {
	case CodePermissionDenied:
		code = connect.CodePermissionDenied
	case CodeInvalidArgument:
		code = connect.CodeInvalidArgument
	case CodeNotFound:
		code = connect.CodeNotFound
	case CodeAborted:
		code = connect.CodeAborted
	case CodeFailedPrecondition:
		code = connect.CodeFailedPrecondition
	case CodeResourceExhausted:
		code = connect.CodeResourceExhausted
	}
	out := connect.NewError(code, pe.Message).WithCause(err)
	if pe.Reason != "" {
		if det, derr := connectproto.NewErrorDetail(&v1.ErrorDetail{
			Reason:  pe.Reason,
			Message: pe.Message,
			Params:  pe.Params,
		}); derr == nil {
			out = out.WithDetail(det)
		}
	}
	return out
}
