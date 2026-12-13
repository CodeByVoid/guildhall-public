package diagnostics

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// DiagnosticsHandler implements guildhallv1connect.DiagnosticsServiceHandler
// (`SubmitCrashReport` and `SubmitDiagnostics`).
type DiagnosticsHandler struct {
	svc *Service
}

var _ guildhallv1connect.DiagnosticsServiceHandler = (*DiagnosticsHandler)(nil)

// NewDiagnosticsHandler wraps svc as a Connect RPC DiagnosticsServiceHandler.
func NewDiagnosticsHandler(svc *Service) *DiagnosticsHandler {
	return &DiagnosticsHandler{svc: svc}
}

// SubmitCrashReport implements DiagnosticsService.SubmitCrashReport.
func (h *DiagnosticsHandler) SubmitCrashReport(
	ctx context.Context,
	req *v1.SubmitCrashReportRequest,
) (*v1.SubmitCrashReportResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	// Check switches first so disabled intake immediately returns failed_precondition/crash_reports_off.
	if err := h.svc.checkSwitches(ctx, sess.MemberID); err != nil {
		h.svc.metrics.IncReportRejected(ReasonCrashReportsOff)
		return nil, ToConnectError(err)
	}
	platform, err := PlatformFromProto(req.GetPlatform())
	if err != nil {
		return nil, ToConnectError(err)
	}
	kind, err := KindFromProto(req.GetKind(), true)
	if err != nil {
		return nil, ToConnectError(err)
	}
	stored, err := h.svc.SubmitCrashReport(ctx, CrashReportInput{
		MemberID:    sess.MemberID,
		DeviceID:    sess.DeviceID,
		Platform:    platform,
		AppVersion:  req.GetAppVersion(),
		Build:       req.GetBuildNumber(),
		OSVersion:   req.GetOsVersion(),
		DeviceClass: req.GetDeviceClass(),
		Kind:        kind,
		ErrorCode:   req.GetErrorCode(),
		Stack:       req.GetStack(),
		OccurredAt:  req.GetOccurredAt(),
		PayloadBlob: req.GetPayloadBlob(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.SubmitCrashReportResponse{Id: stored.ID}, nil
}

// SubmitDiagnostics implements DiagnosticsService.SubmitDiagnostics.
func (h *DiagnosticsHandler) SubmitDiagnostics(
	ctx context.Context,
	req *v1.SubmitDiagnosticsRequest,
) (*v1.SubmitDiagnosticsResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if err := h.svc.checkSwitches(ctx, sess.MemberID); err != nil {
		h.svc.metrics.IncReportRejected(ReasonCrashReportsOff)
		return nil, ToConnectError(err)
	}
	platform, err := PlatformFromProto(req.GetPlatform())
	if err != nil {
		return nil, ToConnectError(err)
	}
	stored, err := h.svc.SubmitDiagnostics(ctx, DiagnosticsBundleInput{
		MemberID:   sess.MemberID,
		DeviceID:   sess.DeviceID,
		Blob:       req.GetBlob(),
		Platform:   platform,
		AppVersion: req.GetAppVersion(),
		Note:       req.GetNote(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.SubmitDiagnosticsResponse{Id: stored.ID}, nil
}

// MeHandler implements the four MeService diagnostics RPCs
// (`SetMyCrashReporting`, `ListMyDiagnostics`, `DeleteMyDiagnostic`, `DeleteAllMyDiagnostics`).
type MeHandler struct {
	svc *Service
}

// NewMeHandler wraps svc as a Connect RPC adapter for MeService diagnostics methods.
func NewMeHandler(svc *Service) *MeHandler {
	return &MeHandler{svc: svc}
}

// SetMyCrashReporting implements MeService.SetMyCrashReporting.
func (h *MeHandler) SetMyCrashReporting(
	ctx context.Context,
	req *v1.SetMyCrashReportingRequest,
) (*v1.SetMyCrashReportingResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	st, err := h.svc.SetMyCrashReporting(ctx, sess.MemberID, req.GetEnabled())
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SetMyCrashReportingResponse{
		Enabled:      st.Enabled,
		AdminEnabled: st.AdminEnabled,
	}, nil
}

// ListMyDiagnostics implements MeService.ListMyDiagnostics.
func (h *MeHandler) ListMyDiagnostics(
	ctx context.Context,
	req *v1.ListMyDiagnosticsRequest,
) (*v1.ListMyDiagnosticsResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.ListMyDiagnostics(ctx, sess.MemberID, req.GetPageToken(), DefaultPageSize)
	if err != nil {
		return nil, ToConnectError(err)
	}
	reports := make([]*v1.ClientError, 0, len(res.Reports))
	for _, r := range res.Reports {
		reports = append(reports, r.ToProto())
	}
	return &v1.ListMyDiagnosticsResponse{
		Reports:       reports,
		RetentionDays: res.RetentionDays,
		NextPageToken: res.NextPageToken,
	}, nil
}

// DeleteMyDiagnostic implements MeService.DeleteMyDiagnostic.
func (h *MeHandler) DeleteMyDiagnostic(
	ctx context.Context,
	req *v1.DeleteMyDiagnosticRequest,
) (*v1.DeleteMyDiagnosticResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	if err := h.svc.DeleteMyDiagnostic(ctx, sess.MemberID, req.GetId()); err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.DeleteMyDiagnosticResponse{}, nil
}

// DeleteAllMyDiagnostics implements MeService.DeleteAllMyDiagnostics.
func (h *MeHandler) DeleteAllMyDiagnostics(
	ctx context.Context,
	req *v1.DeleteAllMyDiagnosticsRequest,
) (*v1.DeleteAllMyDiagnosticsResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	deleted, err := h.svc.DeleteAllMyDiagnostics(ctx, sess.MemberID, req.GetConfirm())
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.DeleteAllMyDiagnosticsResponse{Deleted: deleted}, nil
}

// AdminHandler implements the three AdminService diagnostics RPCs
// (`GetDiagnosticsPolicy`, `SetDiagnosticsPolicy`, `ListClientErrors`).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler wraps svc as a Connect RPC adapter for AdminService diagnostics methods.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// GetDiagnosticsPolicy implements AdminService.GetDiagnosticsPolicy.
func (h *AdminHandler) GetDiagnosticsPolicy(
	ctx context.Context,
	_ *v1.GetDiagnosticsPolicyRequest,
) (*v1.GetDiagnosticsPolicyResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	pol, err := h.svc.GetDiagnosticsPolicy(ctx, sess.MemberID)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetDiagnosticsPolicyResponse{Policy: pol.ToProto()}, nil
}

// SetDiagnosticsPolicy implements AdminService.SetDiagnosticsPolicy.
func (h *AdminHandler) SetDiagnosticsPolicy(
	ctx context.Context,
	req *v1.SetDiagnosticsPolicyRequest,
) (*v1.SetDiagnosticsPolicyResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	pol, err := h.svc.SetDiagnosticsPolicy(ctx, SetPolicyInput{
		ActorID:             sess.MemberID,
		ClientKind:          sess.ClientKind,
		CrashReportsEnabled: req.GetCrashReportsEnabled(),
		RetentionDays:       req.GetRetentionDays(),
		ExpectedVersion:     req.GetExpectedVersion(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SetDiagnosticsPolicyResponse{Policy: pol.ToProto()}, nil
}

// ListClientErrors implements AdminService.ListClientErrors.
func (h *AdminHandler) ListClientErrors(
	ctx context.Context,
	req *v1.ListClientErrorsRequest,
) (*v1.ListClientErrorsResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	var platform string
	if req.GetPlatform() != v1.ClientKind_CLIENT_KIND_UNSPECIFIED {
		platform, err = PlatformFromProto(req.GetPlatform())
		if err != nil {
			return nil, ToConnectError(err)
		}
	}
	var kind string
	if req.GetKind() != v1.ClientErrorKind_CLIENT_ERROR_KIND_UNSPECIFIED {
		kind, err = KindFromProto(req.GetKind(), false)
		if err != nil {
			return nil, ToConnectError(err)
		}
	}
	var since *int64
	if req.Since != nil {
		v := req.GetSince()
		since = &v
	}
	res, err := h.svc.ListClientErrors(ctx, ListClientErrorsFilter{
		ActorID:    sess.MemberID,
		Platform:   platform,
		AppVersion: req.GetAppVersion(),
		Since:      since,
		StackHash:  req.GetStackHash(),
		MemberID:   req.GetMemberId(),
		Kind:       kind,
		PageToken:  req.GetPageToken(),
		PageSize:   DefaultPageSize,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	groups := make([]*v1.ClientErrorGroup, 0, len(res.Groups))
	for _, g := range res.Groups {
		groups = append(groups, g.ToProto())
	}
	return &v1.ListClientErrorsResponse{
		Groups:        groups,
		NextPageToken: res.NextPageToken,
	}, nil
}

// requireSession uses a Session placed in ctx by api auth middleware (WP-017) or, when called
// directly in standalone servers/tests, verifies the Authorization: Bearer header from Connect CallInfo.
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
