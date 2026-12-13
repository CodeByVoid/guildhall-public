package settings

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Handler implements Connect guildhall.v1.SettingsServiceHandler backed by *Registry.
type Handler struct {
	reg *Registry
}

var _ guildhallv1connect.SettingsServiceHandler = (*Handler)(nil)

// NewHandler creates a Connect RPC SettingsService handler backed by reg.
func NewHandler(reg *Registry) *Handler {
	return &Handler{reg: reg}
}

// GetSettings implements SettingsService.GetSettings for both MEMBER and HUB scopes.
func (h *Handler) GetSettings(ctx context.Context, req *v1.GetSettingsRequest) (*v1.GetSettingsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	scope := ScopeFromProto(req.GetScope())
	var entries []Entry
	switch scope {
	case ScopeMember:
		entries, err = h.reg.ListMember(ctx, sess.MemberID, req.GetKeys())
	default:
		entries, err = h.reg.ListHub(ctx, req.GetKeys())
	}
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.Setting, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.ToProto())
	}
	return &v1.GetSettingsResponse{Settings: out}, nil
}

// UpdateSettings implements SettingsService.UpdateSettings for both MEMBER and HUB scopes.
func (h *Handler) UpdateSettings(ctx context.Context, req *v1.UpdateSettingsRequest) (*v1.UpdateSettingsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	scope := ScopeFromProto(req.GetScope())

	var res SetResult
	switch scope {
	case ScopeMember:
		res, err = h.reg.SetMember(ctx, SetMemberInput{
			MemberID:        sess.MemberID,
			Key:             req.GetKey(),
			ValueJSON:       req.GetValueJson(),
			ExpectedVersion: req.GetExpectedVersion(),
		})
	default:
		if api.IsMobileOrH5Client(sess.ClientKind) {
			return nil, ToConnectError(ErrDesktopRequired)
		}
		res, err = h.reg.Set(ctx, SetInput{
			Key:             req.GetKey(),
			ValueJSON:       req.GetValueJson(),
			ExpectedVersion: req.GetExpectedVersion(),
			ActorID:         sess.MemberID,
			Confirm:         true, // UI confirms prior to sending UpdateSettingsRequest
		})
	}
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdateSettingsResponse{
		Setting:      res.Entry.ToProto(),
		DerivedTimes: res.DerivedTimes,
		Warnings:     res.Warnings,
	}, nil
}

// GetRetention implements SettingsService.GetRetention (P14 retention summary).
func (h *Handler) GetRetention(ctx context.Context, _ *v1.GetRetentionRequest) (*v1.GetRetentionResponse, error) {
	if _, err := h.requireSession(ctx); err != nil {
		return nil, ToConnectError(err)
	}
	resp, err := h.reg.GetRetention(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return resp, nil
}

func (h *Handler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, ErrUnauthenticated
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok {
		return identity.Session{}, ErrUnauthenticated
	}
	if h.reg.verifier == nil {
		return identity.Session{}, ErrUnauthenticated
	}
	return h.reg.verifier.VerifyAccessToken(ctx, tok)
}
