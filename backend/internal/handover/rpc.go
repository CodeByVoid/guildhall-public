package handover

import (
	"context"
	"strings"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// AdminHandler exposes Connect RPC methods for AdminService handover endpoints:
// GetHandover and ResolveHandoverItem (contracts/proto/guildhall/v1/{admin,handover}.proto).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler wraps svc as a Connect RPC adapter for AdminService.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// GetHandover implements AdminService.GetHandover.
// When the optional request header `X-GuildHall-Start-Handover: true` is present (WP-183 step 2
// manual start via GetHandover without altering frozen handover.proto, ADR 0305), a manual handover
// is started if no open handover exists for member_id (desktop-only).
func (h *AdminHandler) GetHandover(
	ctx context.Context,
	req *v1.GetHandoverRequest,
) (*v1.GetHandoverResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	startManual := false
	if call, ok := connect.CallInfoForServerContext(ctx); ok {
		v := strings.ToLower(strings.TrimSpace(call.RequestHeader().Get(HeaderStartHandover)))
		startManual = v == "true" || v == "1" || v == "yes"
	}

	hnd, err := h.svc.GetHandover(ctx, GetHandoverInput{
		ActorID:    sess.MemberID,
		ClientKind: sess.ClientKind,
		DeviceID:   sess.DeviceID,
		HandoverID: req.GetHandoverId(),
		MemberID:   req.GetMemberId(),
		Start:      startManual,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	if startManual {
		api.MarkAuditRecorded(ctx)
	}
	return &v1.GetHandoverResponse{
		Handover: HandoverToProto(hnd),
	}, nil
}

// ResolveHandoverItem implements AdminService.ResolveHandoverItem (desktop-only admin mutation;
// waive requires super_admin + non-empty note).
func (h *AdminHandler) ResolveHandoverItem(
	ctx context.Context,
	req *v1.ResolveHandoverItemRequest,
) (*v1.ResolveHandoverItemResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	action, err := ActionFromProto(req.GetAction())
	if err != nil {
		return nil, ToConnectError(err)
	}
	toMember := ""
	if req.ToMemberId != nil {
		toMember = req.GetToMemberId()
	}

	res, err := h.svc.ResolveHandoverItem(ctx, ResolveItemInput{
		ActorID:        sess.MemberID,
		ClientKind:     sess.ClientKind,
		DeviceID:       sess.DeviceID,
		IdempotencyKey: req.GetIdempotencyKey(),
		ItemID:         req.GetItemId(),
		Action:         action,
		ToMemberID:     toMember,
		Note:           req.GetNote(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ResolveHandoverItemResponse{
		Item:          ItemToProto(res.Item),
		HandoverState: StateToProto(res.HandoverState),
	}, nil
}

func (h *AdminHandler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok {
		return sess, nil
	}
	if h.svc.deps.Sessions == nil {
		return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing bearer token", nil)
	}
	return h.svc.deps.Sessions.VerifyAccessToken(ctx, tok)
}
