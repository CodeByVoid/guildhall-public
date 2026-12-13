package remote

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// AdminHandler exposes Connect RPC methods for AdminService Git archive remote endpoints:
// GetArchiveRemote, SaveArchiveRemote, and TestArchiveRemote (storage.proto, WP-189).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler wraps svc as a Connect RPC adapter for AdminService.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// GetArchiveRemote implements AdminService.GetArchiveRemote.
func (h *AdminHandler) GetArchiveRemote(
	ctx context.Context,
	_ *v1.GetArchiveRemoteRequest,
) (*v1.GetArchiveRemoteResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	rem, err := h.svc.GetForActor(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetArchiveRemoteResponse{
		Remote: RemoteToProto(rem),
	}, nil
}

// SaveArchiveRemote implements AdminService.SaveArchiveRemote.
func (h *AdminHandler) SaveArchiveRemote(
	ctx context.Context,
	req *v1.SaveArchiveRemoteRequest,
) (*v1.SaveArchiveRemoteResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	authKind, err := AuthKindFromProto(req.GetAuthKind())
	if err != nil {
		return nil, ToConnectError(err)
	}
	layout, err := LayoutFromProto(req.GetLayout())
	if err != nil {
		return nil, ToConnectError(err)
	}

	in := SaveInput{
		ActorID:         sess.MemberID,
		ClientKind:      sess.ClientKind,
		IdempotencyKey:  req.GetIdempotencyKey(),
		URL:             req.GetUrl(),
		URLTemplate:     req.GetUrlTemplate(),
		AuthKind:        authKind,
		GenerateSSHKey:  req.GetGenerateSshKey(),
		Layout:          layout,
		BranchTemplate:  req.GetBranchTemplate(),
		ExpectedVersion: req.GetExpectedVersion(),
	}
	if req.Token != nil {
		in.TokenProvided = true
		in.Token = secrets.NewSecret(req.GetToken())
	}
	if req.ConfirmHostKey != nil {
		v := req.GetConfirmHostKey()
		in.ConfirmHostKey = &v
	}

	res, err := h.svc.Save(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)

	out := &v1.SaveArchiveRemoteResponse{
		Remote: RemoteToProto(res.Remote),
	}
	if res.TwoPerson != nil {
		out.TwoPerson = twoperson.PendingToProto(*res.TwoPerson)
	}
	return out, nil
}

// TestArchiveRemote implements AdminService.TestArchiveRemote.
func (h *AdminHandler) TestArchiveRemote(
	ctx context.Context,
	req *v1.TestArchiveRemoteRequest,
) (*v1.TestArchiveRemoteResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}

	in := TestInput{
		ActorID:    sess.MemberID,
		ClientKind: sess.ClientKind,
		UseSaved:   req.GetUseSaved(),
	}
	if d := req.GetDraft(); d != nil && !req.GetUseSaved() {
		authKind, aerr := AuthKindFromProto(d.GetAuthKind())
		if aerr != nil {
			return nil, ToConnectError(aerr)
		}
		draft := &DraftInput{
			URL:      d.GetUrl(),
			AuthKind: authKind,
		}
		if d.GetToken() != "" {
			draft.Token = secrets.NewSecret(d.GetToken())
		}
		in.Draft = draft
	}

	res, err := h.svc.TestConnection(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.TestArchiveRemoteResponse{
		Result: TestResultToProto(&res),
	}, nil
}

func (h *AdminHandler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok && sess.MemberID != "" {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok {
		return identity.Session{}, newError(ErrUnauthenticated, "missing bearer token", nil)
	}
	if h.svc.verifier == nil {
		return identity.Session{}, newError(ErrUnauthenticated, "token verifier not configured", nil)
	}
	return h.svc.verifier.VerifyAccessToken(ctx, tok)
}
