package checklist

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// SigningHandler exposes Connect RPC methods for SigningService guided checklists
// (signing.proto, checklist.proto, WP-194):
//   - StartChecklist
//   - GetChecklist
//   - UpdateChecklistStep
//
// Plus the Go method RunChecklistDetectors for on-demand hub detector refreshes.
type SigningHandler struct {
	guildhallv1connect.UnimplementedSigningServiceHandler
	svc *Service
}

var _ guildhallv1connect.SigningServiceHandler = (*SigningHandler)(nil)

// NewSigningHandler wraps svc as a Connect RPC SigningServiceHandler.
func NewSigningHandler(svc *Service) *SigningHandler {
	return &SigningHandler{svc: svc}
}

// StartChecklist implements SigningService.StartChecklist.
func (h *SigningHandler) StartChecklist(
	ctx context.Context,
	req *v1.StartChecklistRequest,
) (*v1.StartChecklistResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	kind, err := KindFromProto(req.GetKind())
	if err != nil {
		return nil, ToConnectError(err)
	}
	run, err := h.svc.StartChecklist(ctx, StartInput{
		ActorID:        sess.MemberID,
		ClientKind:     sess.ClientKind,
		IdempotencyKey: req.GetIdempotencyKey(),
		Kind:           kind,
		Subject:        req.GetSubject(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.StartChecklistResponse{
		Run: RunToProto(run),
	}, nil
}

// GetChecklist implements SigningService.GetChecklist.
func (h *SigningHandler) GetChecklist(
	ctx context.Context,
	req *v1.GetChecklistRequest,
) (*v1.GetChecklistResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	run, err := h.svc.GetChecklist(ctx, sess.MemberID, req.GetRunId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetChecklistResponse{
		Run: RunToProto(run),
	}, nil
}

// UpdateChecklistStep implements SigningService.UpdateChecklistStep.
func (h *SigningHandler) UpdateChecklistStep(
	ctx context.Context,
	req *v1.UpdateChecklistStepRequest,
) (*v1.UpdateChecklistStepResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	st, err := StepStatusFromProto(req.GetStatus())
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.UpdateChecklistStep(ctx, UpdateStepInput{
		ActorID:        sess.MemberID,
		ClientKind:     sess.ClientKind,
		IdempotencyKey: req.GetIdempotencyKey(),
		RunID:          req.GetRunId(),
		Index:          req.GetIndex(),
		Status:         st,
		Detail:         req.GetDetail(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdateChecklistStepResponse{
		Step:      StepToProto(res.Step),
		RunStatus: RunStatusToProto(res.RunStatus),
	}, nil
}

// RunChecklistDetectors refreshes all automatic detectors on runID and returns the hydrated proto run.
func (h *SigningHandler) RunChecklistDetectors(ctx context.Context, runID string) (*v1.ChecklistRun, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if _, err := h.svc.GetChecklist(ctx, sess.MemberID, runID); err != nil {
		return nil, ToConnectError(err)
	}
	run, err := h.svc.RunChecklistDetectorsAs(ctx, sess.MemberID, sess.ClientKind, runID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return RunToProto(run), nil
}

func (h *SigningHandler) requireSession(ctx context.Context) (identity.Session, error) {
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
