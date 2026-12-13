package ledger

import (
	"context"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
)

// DailyLogHandler implements guildhall.v1.DailyLogServiceHandler backed by *Service.
type DailyLogHandler struct {
	svc *Service
}

var _ guildhallv1connect.DailyLogServiceHandler = (*DailyLogHandler)(nil)

// NewDailyLogHandler creates a Connect RPC DailyLogService handler.
func NewDailyLogHandler(svc *Service) *DailyLogHandler {
	return &DailyLogHandler{svc: svc}
}

// GetDailyLog implements DailyLogService.GetDailyLog.
func (h *DailyLogHandler) GetDailyLog(ctx context.Context, req *v1.GetDailyLogRequest) (*v1.GetDailyLogResponse, error) {
	if _, err := requireSession(ctx, h.svc.verifier); err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.GetDailyLog(ctx, req.GetProject(), req.GetDate())
	if err != nil {
		return nil, ToConnectError(err)
	}
	entries := make([]*v1.DailyLogEntry, 0, len(res.Entries))
	for _, e := range res.Entries {
		entries = append(entries, e.ToProto())
	}
	return &v1.GetDailyLogResponse{
		Entries: entries,
		Summary: res.Summary,
	}, nil
}

// ListEntries implements DailyLogService.ListEntries.
func (h *DailyLogHandler) ListEntries(ctx context.Context, req *v1.ListEntriesRequest) (*v1.ListEntriesResponse, error) {
	if _, err := requireSession(ctx, h.svc.verifier); err != nil {
		return nil, ToConnectError(err)
	}
	res, err := h.svc.ListDailyLogEntries(ctx, ListDailyLogInput{
		ProjectID: req.GetProject(),
		FromDate:  req.GetFromDate(),
		ToDate:    req.GetToDate(),
		Kinds:     req.GetKind(),
		PageToken: req.GetPageToken(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	entries := make([]*v1.DailyLogEntry, 0, len(res.Entries))
	for _, e := range res.Entries {
		entries = append(entries, e.ToProto())
	}
	return &v1.ListEntriesResponse{
		Entries:       entries,
		NextPageToken: res.NextPageToken,
	}, nil
}

// LedgerHandler implements guildhall.v1.LedgerServiceHandler backed by *Service.
type LedgerHandler struct {
	svc *Service
}

var _ guildhallv1connect.LedgerServiceHandler = (*LedgerHandler)(nil)

// NewLedgerHandler creates a Connect RPC LedgerService handler.
func NewLedgerHandler(svc *Service) *LedgerHandler {
	return &LedgerHandler{svc: svc}
}

// GetMyLedger implements LedgerService.GetMyLedger.
func (h *LedgerHandler) GetMyLedger(ctx context.Context, req *v1.GetMyLedgerRequest) (*v1.GetMyLedgerResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	fromMs, toMs := extractTimeRange(req.GetTime())
	rep, err := h.svc.GetMyLedger(ctx, sess.MemberID, fromMs, toMs)
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetMyLedgerResponse{
		Ledger: rep.ToProto(),
	}, nil
}

// GetTeamLedger implements LedgerService.GetTeamLedger.
func (h *LedgerHandler) GetTeamLedger(ctx context.Context, req *v1.GetTeamLedgerRequest) (*v1.GetTeamLedgerResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	fromMs, toMs := extractTimeRange(req.GetTime())
	rep, err := h.svc.GetTeamLedger(ctx, TeamLedgerInput{
		ActorID:      sess.MemberID,
		ProjectID:    req.GetProjectId(),
		DepartmentID: req.GetDepartmentId(),
		FromMs:       fromMs,
		ToMs:         toMs,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	members := make([]*v1.MemberLedger, 0, len(rep.Members))
	for _, m := range rep.Members {
		members = append(members, m.ToProto())
	}
	return &v1.GetTeamLedgerResponse{Members: members}, nil
}

// ExportLedger implements LedgerService.ExportLedger.
func (h *LedgerHandler) ExportLedger(ctx context.Context, req *v1.ExportLedgerRequest) (*v1.ExportLedgerResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	fromMs, toMs := extractTimeRange(req.GetTime())
	res, err := h.svc.ExportLedger(ctx, ExportLedgerInput{
		ActorID: sess.MemberID,
		FromMs:  fromMs,
		ToMs:    toMs,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.ExportLedgerResponse{Csv: res.BlobRef}, nil
}

// AdminHandler exposes Connect RPC adapters for WP-127 AdminService methods:
// KillSwitch (P13), ListBudgets, and SaveBudget (P10).
type AdminHandler struct {
	svc *Service
}

// NewAdminHandler creates an AdminService RPC adapter for WP-127 methods.
func NewAdminHandler(svc *Service) *AdminHandler {
	return &AdminHandler{svc: svc}
}

// KillSwitch implements AdminService.KillSwitch (P13; mobile/H5 emergency action with reauth).
func (h *AdminHandler) KillSwitch(ctx context.Context, req *v1.KillSwitchRequest) (*v1.KillSwitchResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	var reauthMethod string
	if proof, ok := api.ReauthProofFromContext(ctx); ok {
		reauthMethod = proof.Method
	} else if req.GetReauth() != nil && req.GetReauth().GetUnixMs() > 0 {
		if len(req.GetReauth().GetSignature()) > 0 {
			reauthMethod = "device_key"
		} else if sess.ClientKind == identity.ClientKindH5 {
			reauthMethod = "feishu"
		}
	}
	st, err := h.svc.SetKillSwitch(ctx, SetKillSwitchInput{
		ActorID:            sess.MemberID,
		ClientKind:         sess.ClientKind,
		DeviceID:           sess.DeviceID,
		ReauthMethod:       reauthMethod,
		On:                 req.GetOn(),
		Scope:              req.GetScope(),
		IncludeBuildIntake: req.GetIncludeBuildIntake(),
		Reason:             req.GetReason(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.KillSwitchResponse{Status: st.ToProto()}, nil
}

// ListBudgets implements AdminService.ListBudgets (P10 / R50).
func (h *AdminHandler) ListBudgets(ctx context.Context, req *v1.ListBudgetsRequest) (*v1.ListBudgetsResponse, error) {
	if _, err := requireSession(ctx, h.svc.verifier); err != nil {
		return nil, ToConnectError(err)
	}
	views, err := h.svc.ListBudgets(ctx, req.GetScopeKind())
	if err != nil {
		return nil, ToConnectError(err)
	}
	out := make([]*v1.Budget, 0, len(views))
	for _, v := range views {
		out = append(out, v.ToProto())
	}
	return &v1.ListBudgetsResponse{Budgets: out}, nil
}

// SaveBudget implements AdminService.SaveBudget (P10 / R50: absent cap_micro = Unlimited).
func (h *AdminHandler) SaveBudget(ctx context.Context, req *v1.SaveBudgetRequest) (*v1.SaveBudgetResponse, error) {
	sess, err := requireSession(ctx, h.svc.verifier)
	if err != nil {
		return nil, ToConnectError(err)
	}
	var capPtr *int64
	if req.CapMicro != nil {
		v := req.GetCapMicro()
		capPtr = &v
	}
	view, err := h.svc.SetBudget(ctx, SetBudgetInput{
		ActorID:   sess.MemberID,
		ScopeKind: req.GetScopeKind(),
		ScopeID:   req.GetScopeId(),
		Period:    req.GetPeriod(),
		CapMicro:  capPtr,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	api.MarkAuditRecorded(ctx)
	return &v1.SaveBudgetResponse{Budget: view.ToProto()}, nil
}

func requireSession(ctx context.Context, verifier TokenVerifier) (identity.Session, error) {
	if sess, ok := identity.SessionFromContext(ctx); ok {
		return sess, nil
	}
	call, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return identity.Session{}, ErrUnauthenticated
	}
	tok, ok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
	if !ok || verifier == nil {
		return identity.Session{}, ErrUnauthenticated
	}
	return verifier.VerifyAccessToken(ctx, tok)
}

func extractTimeRange(tr *v1.TimeRange) (fromMs, toMs *int64) {
	if tr == nil {
		return nil, nil
	}
	if tr.From != nil {
		v := tr.GetFrom()
		fromMs = &v
	}
	if tr.To != nil {
		v := tr.GetTo()
		toMs = &v
	}
	return fromMs, toMs
}
