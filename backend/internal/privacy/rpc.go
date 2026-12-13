package privacy

import (
	"context"
	"strings"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// MeHandler implements Connect RPC MeService.GetPrivacyNotice and MeService.AckPrivacyNotice
// (contracts/proto/guildhall/v1/me.proto, privacy.proto; Dev Plan §2.3.1, WP-185).
// It embeds UnimplementedMeServiceHandler so it can be mounted directly on a Connect server or
// delegated to from guildd's composite MeService handler.
type MeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	svc *Service
}

var _ guildhallv1connect.MeServiceHandler = (*MeHandler)(nil)

// NewMeHandler creates a Connect RPC MeService privacy handler backed by svc.
func NewMeHandler(svc *Service) *MeHandler {
	return &MeHandler{svc: svc}
}

// GetPrivacyNotice implements MeService.GetPrivacyNotice (exempt from the privacy gate).
func (h *MeHandler) GetPrivacyNotice(
	ctx context.Context,
	req *v1.GetPrivacyNoticeRequest,
) (*v1.GetPrivacyNoticeResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	var view NoticeView
	if req != nil && req.Version != nil {
		view, err = h.svc.GetPrivacyNoticeVersion(ctx, sess.MemberID, req.GetVersion())
	} else {
		view, err = h.svc.GetPrivacyNotice(ctx, sess.MemberID)
	}
	if err != nil {
		return nil, ToConnectError(err)
	}
	return view.ToProto(), nil
}

// AckPrivacyNotice implements MeService.AckPrivacyNotice (exempt from the privacy gate).
func (h *MeHandler) AckPrivacyNotice(
	ctx context.Context,
	req *v1.AckPrivacyNoticeRequest,
) (*v1.AckPrivacyNoticeResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	client := strings.TrimSpace(req.GetClient())
	if client == "" {
		client = string(sess.ClientKind)
	}
	deviceID := strings.TrimSpace(req.GetDeviceId())
	if deviceID == "" {
		deviceID = sess.DeviceID
	}

	res, err := h.svc.AckPrivacyNotice(ctx, AckInput{
		MemberID: sess.MemberID,
		Version:  req.GetVersion(),
		Client:   client,
		DeviceID: deviceID,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return res.ToProto(), nil
}

// AdminHandler implements Connect RPC AdminService.PublishPrivacyNotice
// (contracts/proto/guildhall/v1/admin.proto, privacy.proto; Dev Plan §2.3.1, WP-185).
// It embeds UnimplementedAdminServiceHandler so it can be mounted directly on a Connect server or
// delegated to from guildd's composite AdminService handler.
type AdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	svc *Service
}

var _ guildhallv1connect.AdminServiceHandler = (*AdminHandler)(nil)

// NewAdminHandler creates a Connect RPC AdminService privacy handler backed by svc.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// PublishPrivacyNotice implements AdminService.PublishPrivacyNotice (admin or super_admin, desktop only).
func (h *AdminHandler) PublishPrivacyNotice(
	ctx context.Context,
	req *v1.PublishPrivacyNoticeRequest,
) (*v1.PublishPrivacyNoticeResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if api.IsMobileOrH5Client(sess.ClientKind) {
		return nil, ToConnectError(ErrDesktopRequired)
	}
	res, err := h.svc.PublishPrivacyNotice(ctx, PublishInput{
		ActorID:        sess.MemberID,
		TextEN:         req.GetTextEn(),
		TextZH:         req.GetTextZh(),
		BasedOnVersion: req.GetBasedOnVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.PublishPrivacyNoticeResponse{
		Version: res.Notice.Version,
	}, nil
}

func requireSession(ctx context.Context, verifier TokenVerifier) (identity.Session, error) {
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
	if verifier == nil {
		return identity.Session{}, newError(ErrUnauthenticated, "token verifier not configured", nil)
	}
	return verifier.VerifyAccessToken(ctx, tok)
}
