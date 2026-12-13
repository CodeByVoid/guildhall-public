package automation

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Handler exposes AutomationService over Connect RPC (contracts/proto/guildhall/v1/automation.proto).
type Handler struct {
	svc *Service
}

var _ guildhallv1connect.AutomationServiceHandler = (*Handler)(nil)

// NewHandler constructs a Connect RPC handler for AutomationService.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// ListAutomations implements AutomationService.ListAutomations.
func (h *Handler) ListAutomations(ctx context.Context, req *v1.ListAutomationsRequest) (*v1.ListAutomationsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	var states []string
	for _, st := range req.GetState() {
		states = append(states, StatesFromProto(st)...)
	}
	res, err := h.svc.ListAutomations(ctx, ListAutomationsInput{
		ActorID:   sess.MemberID,
		ProjectID: req.GetProjectId(),
		States:    states,
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.Automation, 0, len(res.Automations))
	for _, a := range res.Automations {
		out = append(out, a.ToProto())
	}
	return &v1.ListAutomationsResponse{
		Automations:   out,
		NextPageToken: res.NextPageToken,
	}, nil
}

// GetAutomation implements AutomationService.GetAutomation.
func (h *Handler) GetAutomation(ctx context.Context, req *v1.GetAutomationRequest) (*v1.GetAutomationResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	aut, draft, err := h.svc.GetAutomation(ctx, sess.MemberID, req.GetId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetAutomationResponse{
		Automation: aut.ToProto(),
		Draft:      draft.ToProto(),
	}, nil
}

// SaveDraft implements AutomationService.SaveDraft.
func (h *Handler) SaveDraft(ctx context.Context, req *v1.SaveDraftRequest) (*v1.SaveDraftResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	in := SaveDraftInput{
		ActorID:         sess.MemberID,
		IdempotencyKey:  req.GetIdempotencyKey(),
		ID:              req.GetId(),
		ProjectID:       req.GetProjectId(),
		Name:            req.GetName(),
		Autonomy:        req.GetAutonomy(),
		DefinitionJSON:  req.GetDefinitionJson(),
		ExpectedVersion: req.GetExpectedVersion(),
	}
	if req.BudgetCapMicro != nil {
		v := req.GetBudgetCapMicro()
		in.BudgetCapMicro = &v
		in.HasBudgetCap = true
	}
	draft, err := h.svc.SaveDraft(ctx, in)
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SaveDraftResponse{Draft: draft.ToProto()}, nil
}

// TestRun implements AutomationService.TestRun.
func (h *Handler) TestRun(ctx context.Context, req *v1.TestRunRequest) (*v1.TestRunResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	run, err := h.svc.TestRun(ctx, TestRunInput{
		ActorID:        sess.MemberID,
		IdempotencyKey: req.GetIdempotencyKey(),
		ID:             req.GetId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.TestRunResponse{Run: run.ToProto()}, nil
}

// Publish implements AutomationService.Publish.
func (h *Handler) Publish(ctx context.Context, req *v1.PublishRequest) (*v1.PublishResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	aut, err := h.svc.Publish(ctx, PublishInput{
		ActorID:         sess.MemberID,
		IdempotencyKey:  req.GetIdempotencyKey(),
		ID:              req.GetId(),
		ExpectedVersion: req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.PublishResponse{Automation: aut.ToProto()}, nil
}

// Pause implements AutomationService.Pause.
func (h *Handler) Pause(ctx context.Context, req *v1.PauseRequest) (*v1.PauseResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	aut, err := h.svc.Pause(ctx, PauseInput{
		ActorID:        sess.MemberID,
		IdempotencyKey: req.GetIdempotencyKey(),
		ID:             req.GetId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.PauseResponse{Automation: aut.ToProto()}, nil
}

// Resume implements AutomationService.Resume.
func (h *Handler) Resume(ctx context.Context, req *v1.ResumeRequest) (*v1.ResumeResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	aut, err := h.svc.Resume(ctx, ResumeInput{
		ActorID:        sess.MemberID,
		IdempotencyKey: req.GetIdempotencyKey(),
		ID:             req.GetId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ResumeResponse{Automation: aut.ToProto()}, nil
}

// ListTemplates implements AutomationService.ListTemplates.
func (h *Handler) ListTemplates(ctx context.Context, _ *v1.ListTemplatesRequest) (*v1.ListTemplatesResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	tpls, err := h.svc.ListTemplates(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.AutomationTemplate, 0, len(tpls))
	for _, t := range tpls {
		out = append(out, t.ToProto())
	}
	return &v1.ListTemplatesResponse{Templates: out}, nil
}

// ListRuns implements AutomationService.ListRuns.
func (h *Handler) ListRuns(ctx context.Context, req *v1.AutomationServiceListRunsRequest) (*v1.AutomationServiceListRunsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.ListRuns(ctx, ListRunsInput{
		ActorID:      sess.MemberID,
		AutomationID: req.GetAutomationId(),
		PageToken:    req.GetPageToken(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.AutomationRun, 0, len(res.Runs))
	for _, r := range res.Runs {
		out = append(out, r.ToProto())
	}
	return &v1.AutomationServiceListRunsResponse{
		Runs:          out,
		NextPageToken: res.NextPageToken,
	}, nil
}

func (h *Handler) requireSession(ctx context.Context) (identity.Session, error) {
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
