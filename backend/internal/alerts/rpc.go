package alerts

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// AdminHandler exposes Connect RPC methods for AdminService alert endpoints:
// ListAlerts, AckAlert (E), AssignAlert (E), and ResolveAlert
// (contracts/proto/guildhall/v1/alerts.proto).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler wraps svc as a Connect RPC adapter for AdminService.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// ListAlerts implements AdminService.ListAlerts.
func (h *AdminHandler) ListAlerts(
	ctx context.Context,
	req *v1.ListAlertsRequest,
) (*v1.ListAlertsResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	state, err := StateFromProto(req.GetState())
	if err != nil {
		return nil, ToConnectError(err)
	}
	sevs := make([]string, 0, len(req.GetSeverity()))
	for _, sv := range req.GetSeverity() {
		if sv == v1.AlertSeverity_ALERT_SEVERITY_UNSPECIFIED {
			continue
		}
		s, serr := SeverityFromProto(sv)
		if serr != nil {
			return nil, ToConnectError(serr)
		}
		sevs = append(sevs, s)
	}

	res, err := h.svc.ListAlerts(ctx, sess.MemberID, ListFilter{
		State:      state,
		Severities: sevs,
		Kinds:      req.GetKind(),
		AssignedTo: req.GetAssignedTo(),
		Query:      req.GetQuery(),
		PageToken:  req.GetPageToken(),
		PageSize:   int(req.GetPageSize()),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}

	out := make([]*v1.Alert, 0, len(res.Alerts))
	for _, al := range res.Alerts {
		out = append(out, AlertToProto(al))
	}
	return &v1.ListAlertsResponse{
		Alerts:        out,
		Counts:        CountsToProto(res.Counts),
		NextPageToken: res.NextPageToken,
	}, nil
}

// AckAlert implements AdminService.AckAlert (emergency action on mobile and H5 per R36).
func (h *AdminHandler) AckAlert(
	ctx context.Context,
	req *v1.AckAlertRequest,
) (*v1.AckAlertResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if isMobileOrH5Client(sess.ClientKind) {
		if rerr := api.RequireFreshReauth(ctx, h.svc.now(), api.DefaultReauthTTL); rerr != nil {
			return nil, ToConnectError(newError(ErrReauthRequired, "mobile or H5 alert acknowledgement requires fresh re-authentication", rerr))
		}
	}
	var note *string
	if req.Note != nil {
		v := req.GetNote()
		note = &v
	}
	al, err := h.svc.AckAlert(ctx, AckInput{
		AlertID:        req.GetAlertId(),
		ActorID:        sess.MemberID,
		Note:           note,
		ClientKind:     string(sess.ClientKind),
		DeviceID:       sess.DeviceID,
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.AckAlertResponse{
		Alert: AlertToProto(al),
	}, nil
}

// AssignAlert implements AdminService.AssignAlert (emergency action on mobile and H5 per R36).
func (h *AdminHandler) AssignAlert(
	ctx context.Context,
	req *v1.AssignAlertRequest,
) (*v1.AssignAlertResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if isMobileOrH5Client(sess.ClientKind) {
		if rerr := api.RequireFreshReauth(ctx, h.svc.now(), api.DefaultReauthTTL); rerr != nil {
			return nil, ToConnectError(newError(ErrReauthRequired, "mobile or H5 alert assignment requires fresh re-authentication", rerr))
		}
	}
	var note *string
	if req.Note != nil {
		v := req.GetNote()
		note = &v
	}
	al, err := h.svc.AssignAlert(ctx, AssignInput{
		AlertID:        req.GetAlertId(),
		ActorID:        sess.MemberID,
		ToMemberID:     req.GetToMemberId(),
		Note:           note,
		ClientKind:     string(sess.ClientKind),
		DeviceID:       sess.DeviceID,
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.AssignAlertResponse{
		Alert: AlertToProto(al),
	}, nil
}

// ResolveAlert implements AdminService.ResolveAlert (desktop-only per R36 & admin.proto).
func (h *AdminHandler) ResolveAlert(
	ctx context.Context,
	req *v1.ResolveAlertRequest,
) (*v1.ResolveAlertResponse, error) {
	sess, err := h.requireSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	al, err := h.svc.ResolveAlert(ctx, ResolveInput{
		AlertID:        req.GetAlertId(),
		ActorID:        sess.MemberID,
		Note:           req.GetNote(),
		ClientKind:     string(sess.ClientKind),
		DeviceID:       sess.DeviceID,
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ResolveAlertResponse{
		Alert: AlertToProto(al),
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
