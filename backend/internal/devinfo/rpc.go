//go:build cgo

package devinfo

import (
	"context"
	"errors"
	"strings"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// SigningHandler exposes Connect RPC handlers for the SigningService methods owned by WP-119
// (`UseLatestDevinfo`, `GetSigningOverview`, `ListRecipients`, `GetDevinfoRemote`), embedding
// `UnimplementedSigningServiceHandler` for methods implemented by WP-120 / WP-192 / WP-193 / WP-194.
type SigningHandler struct {
	guildhallv1connect.UnimplementedSigningServiceHandler
	svc *HubService
}

var _ guildhallv1connect.SigningServiceHandler = (*SigningHandler)(nil)

// NewSigningHandler wraps svc as a Connect RPC SigningServiceHandler.
func NewSigningHandler(svc *HubService) *SigningHandler {
	return &SigningHandler{svc: svc}
}

// UseLatestDevinfo implements SigningService.UseLatestDevinfo (Master Plan Part 22.15, C17, WP-119).
func (h *SigningHandler) UseLatestDevinfo(
	ctx context.Context,
	req *v1.UseLatestDevinfoRequest,
) (*v1.UseLatestDevinfoResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ctx, ErrUnauthenticated)
	}

	res, err := h.svc.UseLatestDevinfo(ctx, UseLatestInput{
		TeamID:         DefaultTeamID,
		ActorID:        sess.MemberID,
		ExpectedCommit: req.GetExpectedCommit(),
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, ToConnectError(ctx, err)
	}
	api.MarkAuditRecorded(ctx)

	return &v1.UseLatestDevinfoResponse{
		VerifyJobId: res.VerifyJobID,
		Pin:         res.Pin.ToProto(),
	}, nil
}

// GetSigningOverview implements SigningService.GetSigningOverview (pin, verify status, recipients).
func (h *SigningHandler) GetSigningOverview(
	ctx context.Context,
	_ *v1.GetSigningOverviewRequest,
) (*v1.GetSigningOverviewResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ctx, ErrUnauthenticated)
	}
	if err := h.svc.AuthorizeAction(ctx, sess.MemberID, "devinfo.screen"); err != nil {
		return nil, ToConnectError(ctx, err)
	}

	resp := &v1.GetSigningOverviewResponse{
		Verify: h.svc.GetVerifyStatus(ctx, DefaultTeamID).ToProto(),
	}
	pin, err := h.svc.pins.GetPin(ctx, DefaultTeamID)
	if err == nil {
		resp.Pin = pin.ToProto()
	} else if !errors.Is(err, ErrPinNotFound) {
		return nil, ToConnectError(ctx, err)
	}

	if recs, rerr := h.svc.ListRecipientsAtPin(ctx, DefaultTeamID); rerr == nil {
		resp.Recipients = recipientsToProto(recs)
	}
	return resp, nil
}

// ListRecipients implements SigningService.ListRecipients (read-only age recipients from pinned commit).
func (h *SigningHandler) ListRecipients(
	ctx context.Context,
	_ *v1.ListRecipientsRequest,
) (*v1.ListRecipientsResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ctx, ErrUnauthenticated)
	}
	if err := h.svc.AuthorizeAction(ctx, sess.MemberID, "devinfo.screen"); err != nil {
		return nil, ToConnectError(ctx, err)
	}
	recs, err := h.svc.ListRecipientsAtPin(ctx, DefaultTeamID)
	if err != nil {
		if errors.Is(err, ErrPinNotFound) {
			return &v1.ListRecipientsResponse{}, nil
		}
		return nil, ToConnectError(ctx, err)
	}
	return &v1.ListRecipientsResponse{
		Recipients: recipientsToProto(recs),
	}, nil
}

// GetDevinfoRemote implements SigningService.GetDevinfoRemote (never returns secret values, §21.16).
func (h *SigningHandler) GetDevinfoRemote(
	ctx context.Context,
	_ *v1.GetDevinfoRemoteRequest,
) (*v1.GetDevinfoRemoteResponse, error) {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok || strings.TrimSpace(sess.MemberID) == "" {
		return nil, ToConnectError(ctx, ErrUnauthenticated)
	}
	if err := h.svc.AuthorizeAction(ctx, sess.MemberID, "devinfo.screen"); err != nil {
		return nil, ToConnectError(ctx, err)
	}
	remote, err := h.svc.GetRemote(ctx, DefaultTeamID)
	if err != nil {
		if errors.Is(err, ErrRemoteNotConfigured) {
			return &v1.GetDevinfoRemoteResponse{}, nil
		}
		return nil, ToConnectError(ctx, err)
	}
	return &v1.GetDevinfoRemoteResponse{
		Remote: remote.ToProto(),
	}, nil
}

// SigningSnapshot builds a topic `signing` stream snapshot containing the current DevinfoPin
// (implements stream.SnapshotProvider for TopicSigning).
func (s *HubService) SigningSnapshot(ctx context.Context, req stream.SnapshotRequest) (*v1.Snapshot, error) {
	ss := &v1.SigningSnapshot{}
	if pin, err := s.pins.GetPin(ctx, DefaultTeamID); err == nil {
		ss.Pin = pin.ToProto()
	} else if !errors.Is(err, ErrPinNotFound) {
		return nil, err
	}
	return &v1.Snapshot{
		Topic:  req.Topic,
		Reason: req.Reason,
		State:  &v1.Snapshot_Signing{Signing: ss},
	}, nil
}

func recipientsToProto(in []RecipientEntry) []*v1.Recipient {
	if len(in) == 0 {
		return nil
	}
	out := make([]*v1.Recipient, 0, len(in))
	for _, r := range in {
		out = append(out, &v1.Recipient{
			Name:      r.Name,
			PublicKey: r.Age,
			Kind:      r.Role,
			MemberId:  strings.TrimPrefix(r.Member, "member:"),
		})
	}
	return out
}

// ToConnectError maps WP-119 domain errors onto canonical Connect errors with ErrorDetail (R1, contracts/errors.md).
func ToConnectError(ctx context.Context, err error) *connect.Error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	corrID := api.CorrelationIDFromContext(ctx)
	var apiErr *api.Error
	switch {
	case errors.Is(err, ErrUnauthenticated):
		apiErr = api.ErrUnauthenticated(api.ReasonTokenExpired, "authentication required")
	case func() bool { var pde *PolicyDeniedError; return errors.As(err, &pde) }():
		var pde *PolicyDeniedError
		_ = errors.As(err, &pde)
		reason := pde.Reason
		if reason == "" {
			reason = api.ReasonRole
		}
		apiErr = api.ErrPermissionDenied(reason, pde.Error())
	case errors.Is(err, ErrPermissionDenied):
		apiErr = api.ErrPermissionDenied(api.ReasonRole, err.Error())
	case func() bool { var vce *VersionConflictError; return errors.As(err, &vce) }():
		var vce *VersionConflictError
		_ = errors.As(err, &vce)
		ae := api.NewError(connect.CodeAborted, api.ReasonVersionConflict, vce.Error()).WithCause(err)
		if vce.ActualCommit != "" {
			if raw, merr := proto.Marshal(&v1.DevinfoPin{CommitSha: vce.ActualCommit}); merr == nil {
				ae = ae.WithCurrentEntity("guildhall.v1.DevinfoPin", raw)
			}
		}
		apiErr = ae
	case func() bool { var vfe *VerifyFailedError; return errors.As(err, &vfe) }():
		var vfe *VerifyFailedError
		_ = errors.As(err, &vfe)
		apiErr = api.ErrFailedPrecondition(api.ReasonDevinfoPinUnverified, vfe.Error()).WithCause(err)
	case errors.Is(err, ErrRemoteNotConfigured):
		apiErr = api.ErrFailedPrecondition(api.ReasonDevinfoPinUnverified, "devinfo remote is not configured").WithCause(err)
	case errors.Is(err, ErrInvalidRemoteURL) || errors.Is(err, ErrCredentialsInURL):
		apiErr = api.ErrInvalidArgument(api.ReasonURLInvalid, err.Error()).WithCause(err)
	case errors.Is(err, ErrProposalPathNotAllowed):
		apiErr = api.ErrPermissionDenied(api.ReasonDevinfoPathNotAllowed, err.Error()).WithCause(err)
	case errors.Is(err, ErrProposalSecretDetected):
		apiErr = api.ErrFailedPrecondition(api.ReasonSecretDetected, err.Error()).WithCause(err)
	default:
		apiErr = api.NewError(connect.CodeInternal, api.ReasonInternal, "devinfo operation failed").WithCause(err)
	}
	out, _ := api.NormalizeError(apiErr, corrID)
	return out
}
