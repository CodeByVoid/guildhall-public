package release

import (
	"context"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// SigningHandler exposes Connect RPC handlers for the SigningService methods owned by WP-122
// (`StartSigningMaintenance` and `ListCredentialExpiries`), embedding
// `UnimplementedSigningServiceHandler` for methods owned by sibling packages.
type SigningHandler struct {
	guildhallv1connect.UnimplementedSigningServiceHandler
	svc *Service
}

var _ guildhallv1connect.SigningServiceHandler = (*SigningHandler)(nil)

// NewSigningHandler wraps svc as a Connect SigningServiceHandler.
func NewSigningHandler(svc *Service) *SigningHandler {
	return &SigningHandler{svc: svc}
}

// StartSigningMaintenance implements SigningService.StartSigningMaintenance (two-person, R6, R30, WP-122).
func (h *SigningHandler) StartSigningMaintenance(
	ctx context.Context,
	req *v1.StartSigningMaintenanceRequest,
) (*v1.StartSigningMaintenanceResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ctx, ErrUnauthenticated)
	}

	res, err := h.svc.StartSigningMaintenance(ctx, StartMaintenanceInput{
		IdempotencyKey: req.GetIdempotencyKey(),
		ActorID:        sess.MemberID,
		ClientKind:     sess.ClientKind,
		Kind:           req.GetKind(),
		AppKey:         req.GetAppKey(),
		Platform:       protoPlatformName(req.GetPlatform()),
		Recipient:      req.GetRecipient(),
		Reason:         req.GetReason(),
	})
	if err != nil {
		return nil, ToConnectError(ctx, err)
	}
	api.MarkAuditRecorded(ctx)

	return &v1.StartSigningMaintenanceResponse{
		TwoPerson: twoPersonToPendingProto(res.TwoPerson),
		JobId:     res.JobID,
	}, nil
}

// ListCredentialExpiries implements SigningService.ListCredentialExpiries (P19 expiry timeline, WP-122).
func (h *SigningHandler) ListCredentialExpiries(
	ctx context.Context,
	req *v1.ListCredentialExpiriesRequest,
) (*v1.ListCredentialExpiriesResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ctx, ErrUnauthenticated)
	}
	dec := h.svc.roles.Evaluate(ctx, policy.Request{
		ActorIDs: []string{sess.MemberID},
		Action:   "devinfo.screen",
		Target:   policy.Target{Kind: "devinfo", ID: "expiries"},
	})
	if !dec.Allowed {
		return nil, ToConnectError(ctx, mapPolicyDecisionError(dec))
	}

	_, protos, err := h.svc.ListCredentialExpiries(ctx, req.GetPlatform())
	if err != nil {
		return nil, ToConnectError(ctx, err)
	}
	return &v1.ListCredentialExpiriesResponse{
		Expiries: protos,
	}, nil
}

// ThreadSignOffHandler exposes Connect RPC `ThreadService.SignOffRelease` (R6, WP-121).
type ThreadSignOffHandler struct {
	guildhallv1connect.UnimplementedThreadServiceHandler
	svc *Service
}

var _ guildhallv1connect.ThreadServiceHandler = (*ThreadSignOffHandler)(nil)

// NewThreadSignOffHandler wraps svc as a Connect ThreadServiceHandler for SignOffRelease.
func NewThreadSignOffHandler(svc *Service) *ThreadSignOffHandler {
	return &ThreadSignOffHandler{svc: svc}
}

// SignOffRelease implements ThreadService.SignOffRelease (R6: release_manager required).
func (h *ThreadSignOffHandler) SignOffRelease(
	ctx context.Context,
	req *v1.SignOffReleaseRequest,
) (*v1.SignOffReleaseResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ctx, ErrUnauthenticated)
	}
	surface := SurfaceFeishu
	switch sess.ClientKind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid:
		surface = SurfaceMobile
	case identity.ClientKindH5:
		surface = SurfaceH5
	}
	res, err := h.svc.SignOffRelease(ctx, SignOffReleaseInput{
		RequestID:      req.GetRequestId(),
		ActorID:        sess.MemberID,
		Decision:       req.GetDecision(),
		Surface:        surface,
		Note:           req.GetNote(),
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, ToConnectError(ctx, err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SignOffReleaseResponse{
		Request: res.Request,
	}, nil
}

func twoPersonToPendingProto(req twoperson.Request) *v1.TwoPersonPending {
	st := v1.TwoPersonState_TWO_PERSON_STATE_PENDING
	switch req.State {
	case twoperson.StateSoloDelayed:
		st = v1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED
	case twoperson.StateConfirmed:
		st = v1.TwoPersonState_TWO_PERSON_STATE_CONFIRMED
	case twoperson.StateCancelled:
		st = v1.TwoPersonState_TWO_PERSON_STATE_CANCELLED
	case twoperson.StateExpired:
		st = v1.TwoPersonState_TWO_PERSON_STATE_EXPIRED
	}
	out := &v1.TwoPersonPending{
		TwoPersonRequestId: req.ID,
		State:              st,
		ExpiresAt:          req.ExpiresAt,
	}
	if req.SoloDueAt != nil {
		v := *req.SoloDueAt
		out.SoloDueAt = &v
	}
	return out
}

func protoPlatformName(p v1.AppPlatform) string {
	switch p {
	case v1.AppPlatform_APP_PLATFORM_APPLE:
		return "apple"
	case v1.AppPlatform_APP_PLATFORM_ANDROID:
		return "android"
	case v1.AppPlatform_APP_PLATFORM_WINDOWS:
		return "windows"
	case v1.AppPlatform_APP_PLATFORM_WEB:
		return "web"
	default:
		return ""
	}
}
