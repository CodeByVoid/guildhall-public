package backlog

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// TokenVerifier verifies a raw Bearer access token when Handler is invoked outside api.Server middleware.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, rawToken string) (identity.Session, error)
}

// Handler implements guildhall.v1.BacklogServiceHandler (all 6 RPCs in backlog.proto).
type Handler struct {
	svc      *Service
	verifier TokenVerifier
}

var _ guildhallv1connect.BacklogServiceHandler = (*Handler)(nil)

// NewHandler wraps svc as a Connect RPC BacklogServiceHandler. verifier is optional when mounted
// behind api.Server's auth middleware (which places identity.Session in ctx).
func NewHandler(svc *Service, verifier TokenVerifier) *Handler {
	return &Handler{
		svc:      svc,
		verifier: verifier,
	}
}

// ListItems implements BacklogService.ListItems.
func (h *Handler) ListItems(ctx context.Context, req *v1.ListItemsRequest) (*v1.ListItemsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.ListItems(ctx, sess.MemberID, ListItemsFilter{
		ProjectID: req.GetProjectId(),
		Query:     req.GetQuery(),
		Column:    req.GetColumn(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.BacklogItem, 0, len(res.Items))
	for _, it := range res.Items {
		out = append(out, it.ToProto())
	}
	return &v1.ListItemsResponse{
		Items:         out,
		NextPageToken: res.NextPageToken,
	}, nil
}

// GetItem implements BacklogService.GetItem.
func (h *Handler) GetItem(ctx context.Context, req *v1.GetItemRequest) (*v1.GetItemResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	it, err := h.svc.GetItem(ctx, sess.MemberID, req.GetId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetItemResponse{Item: it.ToProto()}, nil
}

// CreateItem implements BacklogService.CreateItem.
func (h *Handler) CreateItem(ctx context.Context, req *v1.CreateItemRequest) (*v1.CreateItemResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	fields, err := ParseJSONObject(req.GetFieldsJson())
	if err != nil {
		return nil, ToConnectError(err)
	}
	key, _ := fields["key"].(string)
	delete(fields, "key")

	created, err := h.svc.CreateItem(ctx, CreateItemInput{
		ActorID:        sess.MemberID,
		ProjectID:      req.GetProjectId(),
		Key:            key,
		Title:          req.GetTitle(),
		Fields:         fields,
		Column:         req.GetColumn(),
		IdempotencyKey: effectiveIdemKey(ctx, req.GetIdempotencyKey()),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.CreateItemResponse{Item: created.ToProto()}, nil
}

// UpdateItem implements BacklogService.UpdateItem with optimistic locking (`expected_version`).
func (h *Handler) UpdateItem(ctx context.Context, req *v1.UpdateItemRequest) (*v1.UpdateItemResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	patch, err := ParseJSONObject(req.GetPatchJson())
	if err != nil {
		return nil, ToConnectError(err)
	}
	updated, err := h.svc.UpdateItem(ctx, UpdateItemInput{
		ActorID:         sess.MemberID,
		ID:              req.GetId(),
		ExpectedVersion: req.GetExpectedVersion(),
		Patch:           patch,
		IdempotencyKey:  effectiveIdemKey(ctx, req.GetIdempotencyKey()),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.UpdateItemResponse{Item: updated.ToProto()}, nil
}

// MoveCard implements BacklogService.MoveCard with fractional ordering and optimistic locking.
func (h *Handler) MoveCard(ctx context.Context, req *v1.MoveCardRequest) (*v1.MoveCardResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	card, err := h.svc.MoveCard(ctx, MoveCardInput{
		ActorID:         sess.MemberID,
		ID:              req.GetId(),
		Column:          req.GetColumn(),
		BeforeID:        req.GetBeforeId(),
		ExpectedVersion: req.GetExpectedVersion(),
		IdempotencyKey:  effectiveIdemKey(ctx, req.GetIdempotencyKey()),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.MoveCardResponse{Card: card.ToProto()}, nil
}

// ResolveSyncConflict implements BacklogService.ResolveSyncConflict.
func (h *Handler) ResolveSyncConflict(ctx context.Context, req *v1.ResolveSyncConflictRequest) (*v1.ResolveSyncConflictResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	choice, err := ChoiceFromProto(req.GetChoice())
	if err != nil {
		return nil, ToConnectError(err)
	}
	item, err := h.svc.ResolveSyncConflict(ctx, ResolveConflictInput{
		ActorID:        sess.MemberID,
		ID:             req.GetId(),
		Field:          req.GetField(),
		Choice:         choice,
		IdempotencyKey: effectiveIdemKey(ctx, req.GetIdempotencyKey()),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ResolveSyncConflictResponse{Item: item.ToProto()}, nil
}

func (h *Handler) requireSession(ctx context.Context) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok {
		return sess, nil
	}
	if h.verifier != nil {
		if call, ok := connect.CallInfoForServerContext(ctx); ok {
			if tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization")); ok {
				return h.verifier.VerifyAccessToken(ctx, tok)
			}
		}
	}
	return identity.Session{}, newError(ErrUnauthenticated, "missing authentication", nil)
}

func effectiveIdemKey(ctx context.Context, reqKey string) string {
	if reqKey != "" {
		return reqKey
	}
	if h, ok := api.IdempotencyFromContext(ctx); ok {
		return h.Key()
	}
	return ""
}
