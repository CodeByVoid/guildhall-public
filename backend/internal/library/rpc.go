package library

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// Handler exposes LibraryService over Connect RPC (contracts/proto/guildhall/v1/library.proto).
type Handler struct {
	svc *Service
}

var _ guildhallv1connect.LibraryServiceHandler = (*Handler)(nil)

// NewHandler constructs a Connect RPC handler for LibraryService.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// ListAgents implements LibraryService.ListAgents.
func (h *Handler) ListAgents(ctx context.Context, req *v1.ListAgentsRequest) (*v1.ListAgentsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	agents, err := h.svc.ListAgents(ctx, sess.MemberID, req.GetProjectId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.AgentProfile, 0, len(agents))
	for _, a := range agents {
		out = append(out, a.ToProto())
	}
	return &v1.ListAgentsResponse{Agents: out}, nil
}

// ListSkills implements LibraryService.ListSkills.
func (h *Handler) ListSkills(ctx context.Context, req *v1.ListSkillsRequest) (*v1.ListSkillsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	skills, err := h.svc.ListSkills(ctx, sess.MemberID, req.GetProjectId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.Skill, 0, len(skills))
	for _, sk := range skills {
		out = append(out, sk.ToProto())
	}
	return &v1.ListSkillsResponse{Skills: out}, nil
}

// ListPrompts implements LibraryService.ListPrompts.
func (h *Handler) ListPrompts(ctx context.Context, req *v1.ListPromptsRequest) (*v1.ListPromptsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.ListPrompts(ctx, ListPromptsInput{
		ActorID:   sess.MemberID,
		ProjectID: req.GetProjectId(),
		Query:     req.GetQuery(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.PromptItem, 0, len(res.Prompts))
	for _, p := range res.Prompts {
		out = append(out, p.ToProto())
	}
	return &v1.ListPromptsResponse{
		Prompts:       out,
		NextPageToken: res.NextPageToken,
	}, nil
}

// GetPromptStats implements LibraryService.GetPromptStats (P12).
func (h *Handler) GetPromptStats(ctx context.Context, req *v1.GetPromptStatsRequest) (*v1.GetPromptStatsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	stats, err := h.svc.GetPromptStats(ctx, sess.MemberID, req.GetPromptItemId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetPromptStatsResponse{
		Prompt:          stats.Prompt.ToProto(),
		SuccessRate:     stats.SuccessRate,
		RecentThreadIds: stats.RecentThreadIDs,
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
