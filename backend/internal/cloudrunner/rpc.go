package cloudrunner

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// AdminHandler exposes the five Connect RPC methods for AdminService cloud runner endpoints:
// ListCloudRunners, SaveCloudRunner, SetCloudRunnerEnabled, TestCloudRunner, and DeleteCloudRunner
// (contracts/proto/guildhall/v1/cloudrunner.proto, V6-9, WP-191).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler wraps svc as a Connect RPC adapter for AdminService.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// ListCloudRunners implements AdminService.ListCloudRunners.
// Returns configured runners with spend this month; tokens are NEVER returned.
func (h *AdminHandler) ListCloudRunners(
	ctx context.Context,
	_ *v1.ListCloudRunnersRequest,
) (*v1.ListCloudRunnersResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	runners, err := h.svc.ListRunners(ctx, ActorContext{
		MemberID:   sess.MemberID,
		ClientKind: sess.ClientKind,
		DeviceID:   sess.DeviceID,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.CloudRunner, 0, len(runners))
	for _, r := range runners {
		out = append(out, RunnerToProto(r))
	}
	return &v1.ListCloudRunnersResponse{Runners: out}, nil
}

// SaveCloudRunner implements AdminService.SaveCloudRunner (desktop-only admin mutation).
func (h *AdminHandler) SaveCloudRunner(
	ctx context.Context,
	req *v1.SaveCloudRunnerRequest,
) (*v1.SaveCloudRunnerResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	prov, err := ProviderFromProto(req.GetProvider())
	if err != nil {
		return nil, ToConnectError(err)
	}

	var id string
	if req.Id != nil {
		id = req.GetId()
	}
	var tok *secrets.Secret
	if req.Token != nil && req.GetToken() != "" {
		s := secrets.NewSecret(req.GetToken())
		tok = &s
	}
	var spendCap *int64
	if req.SpendCapMicro != nil {
		v := req.GetSpendCapMicro()
		spendCap = &v
	}

	runner, err := h.svc.SaveCloudRunner(ctx, SaveRunnerInput{
		Actor: ActorContext{
			MemberID:       sess.MemberID,
			ClientKind:     sess.ClientKind,
			DeviceID:       sess.DeviceID,
			IdempotencyKey: req.GetIdempotencyKey(),
		},
		ID:                id,
		Name:              req.GetName(),
		Provider:          prov,
		Repository:        req.GetRepository(),
		Labels:            append([]string(nil), req.GetLabels()...),
		Token:             tok,
		CostPerMinuteNote: req.GetCostPerMinuteNote(),
		SpendCapMicro:     spendCap,
		ExpectedVersion:   req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SaveCloudRunnerResponse{
		Runner: RunnerToProto(runner),
	}, nil
}

// SetCloudRunnerEnabled implements AdminService.SetCloudRunnerEnabled (desktop-only admin mutation).
func (h *AdminHandler) SetCloudRunnerEnabled(
	ctx context.Context,
	req *v1.SetCloudRunnerEnabledRequest,
) (*v1.SetCloudRunnerEnabledResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	runner, err := h.svc.SetCloudRunnerEnabled(ctx, SetEnabledInput{
		Actor: ActorContext{
			MemberID:       sess.MemberID,
			ClientKind:     sess.ClientKind,
			DeviceID:       sess.DeviceID,
			IdempotencyKey: req.GetIdempotencyKey(),
		},
		ID:      req.GetId(),
		Enabled: req.GetEnabled(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SetCloudRunnerEnabledResponse{
		Runner: RunnerToProto(runner),
	}, nil
}

// TestCloudRunner implements AdminService.TestCloudRunner (async smoke test job returning test_id).
func (h *AdminHandler) TestCloudRunner(
	ctx context.Context,
	req *v1.TestCloudRunnerRequest,
) (*v1.TestCloudRunnerResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	testID, err := h.svc.StartTestCloudRunner(ctx, TestRunnerInput{
		Actor: ActorContext{
			MemberID:       sess.MemberID,
			ClientKind:     sess.ClientKind,
			DeviceID:       sess.DeviceID,
			IdempotencyKey: req.GetIdempotencyKey(),
		},
		ID: req.GetId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.TestCloudRunnerResponse{TestId: testID}, nil
}

// DeleteCloudRunner implements AdminService.DeleteCloudRunner (desktop-only admin mutation).
func (h *AdminHandler) DeleteCloudRunner(
	ctx context.Context,
	req *v1.DeleteCloudRunnerRequest,
) (*v1.DeleteCloudRunnerResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if err := h.svc.DeleteCloudRunner(ctx, DeleteRunnerInput{
		Actor: ActorContext{
			MemberID:       sess.MemberID,
			ClientKind:     sess.ClientKind,
			DeviceID:       sess.DeviceID,
			IdempotencyKey: req.GetIdempotencyKey(),
		},
		ID:          req.GetId(),
		ConfirmName: req.GetConfirmName(),
	}); err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.DeleteCloudRunnerResponse{}, nil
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
