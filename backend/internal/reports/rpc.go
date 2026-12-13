package reports

import (
	"context"
	"strings"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// BriefHandler implements guildhall.v1.BriefServiceHandler backed by *Service (Dev Plan §2.3, WP-201).
type BriefHandler struct {
	svc *Service
}

var _ guildhallv1connect.BriefServiceHandler = (*BriefHandler)(nil)

// NewBriefHandler creates a Connect RPC BriefService handler.
func NewBriefHandler(svc *Service) *BriefHandler {
	return &BriefHandler{svc: svc}
}

// GetBrief implements BriefService.GetBrief.
func (h *BriefHandler) GetBrief(ctx context.Context, req *v1.GetBriefRequest) (*v1.GetBriefResponse, error) {
	if _, err := h.svc.requireActiveSession(ctx); err != nil {
		return nil, ToConnectError(err)
	}
	rec, err := h.svc.GetMorningBrief(ctx, req.GetDate())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetBriefResponse{Brief: rec.ToProto()}, nil
}

// GenerateNow implements BriefService.GenerateNow ("Run now" for a missed morning brief).
func (h *BriefHandler) GenerateNow(ctx context.Context, req *v1.GenerateNowRequest) (*v1.GenerateNowResponse, error) {
	sess, err := h.svc.requireActiveSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	idemKey := strings.TrimSpace(req.GetIdempotencyKey())
	if cached, hit, err := h.svc.lookupIdempotency(ctx, sess.MemberID, guildhallv1connect.BriefServiceGenerateNowProcedure, idemKey, req); err != nil {
		return nil, ToConnectError(err)
	} else if hit {
		var out v1.GenerateNowResponse
		if uerr := proto.Unmarshal(cached, &out); uerr == nil {
			return &out, nil
		}
	}

	rec, err := h.svc.RunMorningBriefNow(ctx, sess.MemberID, req.GetDate(), idemKey)
	if err != nil {
		return nil, ToConnectError(err)
	}
	resp := &v1.GenerateNowResponse{Brief: rec.ToProto()}
	h.svc.saveIdempotency(ctx, sess.MemberID, guildhallv1connect.BriefServiceGenerateNowProcedure, idemKey, req, resp)
	api.MarkAuditRecorded(ctx)
	return resp, nil
}

// GetDailyUpdate implements BriefService.GetDailyUpdate.
func (h *BriefHandler) GetDailyUpdate(ctx context.Context, req *v1.GetDailyUpdateRequest) (*v1.GetDailyUpdateResponse, error) {
	sess, err := h.svc.requireActiveSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	rec, err := h.svc.GetDailyUpdate(ctx, sess.MemberID, req.GetDate(), req.GetProjectId())
	if err != nil {
		return nil, ToConnectError(err)
	}
	return &v1.GetDailyUpdateResponse{
		Update:    rec.Report.ToProto(),
		Confirmed: rec.Confirmed,
	}, nil
}

// ConfirmDailyUpdate implements BriefService.ConfirmDailyUpdate.
func (h *BriefHandler) ConfirmDailyUpdate(ctx context.Context, req *v1.ConfirmDailyUpdateRequest) (*v1.ConfirmDailyUpdateResponse, error) {
	sess, err := h.svc.requireActiveSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	idemKey := strings.TrimSpace(req.GetIdempotencyKey())
	if cached, hit, err := h.svc.lookupIdempotency(ctx, sess.MemberID, guildhallv1connect.BriefServiceConfirmDailyUpdateProcedure, idemKey, req); err != nil {
		return nil, ToConnectError(err)
	} else if hit {
		var out v1.ConfirmDailyUpdateResponse
		if uerr := proto.Unmarshal(cached, &out); uerr == nil {
			return &out, nil
		}
	}

	rec, err := h.svc.ConfirmDailyUpdate(ctx, ConfirmDailyUpdateInput{
		ActorID:        sess.MemberID,
		ReportID:       req.GetReportId(),
		BodyMarkdown:   req.GetBodyMarkdown(),
		IdempotencyKey: idemKey,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	resp := &v1.ConfirmDailyUpdateResponse{Update: rec.Report.ToProto()}
	h.svc.saveIdempotency(ctx, sess.MemberID, guildhallv1connect.BriefServiceConfirmDailyUpdateProcedure, idemKey, req, resp)
	api.MarkAuditRecorded(ctx)
	return resp, nil
}

// GetReport implements BriefService.GetReport.
// Normalizes wire kind aliases (`brief` -> `morning_brief`, `weekly` -> `weekly_summary`,
// `daily` / `daily_report` / `report_1800` -> `daily_summary`, `daily_update` -> `daily_update`)
// and enforces scope authorization and strict private-thread isolation (D2).
func (h *BriefHandler) GetReport(ctx context.Context, req *v1.GetReportRequest) (*v1.GetReportResponse, error) {
	sess, err := h.svc.requireActiveSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}

	rawKind := strings.ToLower(strings.TrimSpace(req.GetKind()))
	if rawKind == "" {
		return nil, ToConnectError(errInvalidArgument("kind is required"))
	}
	scope := strings.TrimSpace(req.GetScope())
	date := strings.TrimSpace(req.GetDate())

	switch rawKind {
	case "brief", string(KindMorningBrief):
		if scope == "" || scope == "team" {
			rec, err := h.svc.GetMorningBrief(ctx, date)
			if err != nil {
				return nil, ToConnectError(err)
			}
			return &v1.GetReportResponse{Report: rec.ToProto()}, nil
		}
		normDay, err := h.svc.normalizeDay(date)
		if err != nil {
			return nil, ToConnectError(err)
		}
		if err := h.svc.authorizeReportRead(ctx, sess.MemberID, KindMorningBrief, scope); err != nil {
			return nil, ToConnectError(err)
		}
		rec, err := h.svc.GetReport(ctx, KindMorningBrief, scope, normDay)
		if err != nil {
			return nil, ToConnectError(err)
		}
		return &v1.GetReportResponse{Report: rec.ToProto()}, nil

	case string(KindDailyUpdate):
		if scope == "" {
			scope = dailyUpdateScope(sess.MemberID, "")
		}
		ownerID, projectID := parseDailyUpdateScope(scope)
		if ownerID != sess.MemberID {
			return nil, ToConnectError(errRoleDenied("personal daily updates are accessible only to their owner"))
		}
		du, err := h.svc.GetDailyUpdate(ctx, sess.MemberID, date, projectID)
		if err != nil {
			return nil, ToConnectError(err)
		}
		return &v1.GetReportResponse{Report: du.Report.ToProto()}, nil

	case "daily", "daily_report", "report_1800", string(KindDailySummary):
		if scope == "" {
			scope = "team"
		}
		if err := h.svc.authorizeReportRead(ctx, sess.MemberID, KindDailySummary, scope); err != nil {
			return nil, ToConnectError(err)
		}
		normDay, err := h.svc.normalizeDay(date)
		if err != nil {
			return nil, ToConnectError(err)
		}
		rec, err := h.svc.GetReport(ctx, KindDailySummary, scope, normDay)
		if err != nil {
			return nil, ToConnectError(err)
		}
		return &v1.GetReportResponse{Report: rec.ToProto()}, nil

	case "weekly", string(KindWeeklySummary):
		if scope == "" {
			scope = "team"
		}
		if err := h.svc.authorizeReportRead(ctx, sess.MemberID, KindWeeklySummary, scope); err != nil {
			return nil, ToConnectError(err)
		}
		rec, err := h.svc.GetWeeklyReport(ctx, scope, date)
		if err != nil {
			return nil, ToConnectError(err)
		}
		return &v1.GetReportResponse{Report: rec.ToProto()}, nil

	case string(KindEveningHandoff), string(KindCatchUpCard):
		if scope == "" {
			return nil, ToConnectError(errInvalidArgument("scope is required for thread reports"))
		}
		if err := h.svc.authorizeThreadScopeNotPrivate(ctx, sess.MemberID, scope); err != nil {
			return nil, ToConnectError(err)
		}
		normDay, err := h.svc.normalizeDay(date)
		if err != nil {
			return nil, ToConnectError(err)
		}
		rec, err := h.svc.GetReport(ctx, ReportKind(rawKind), scope, normDay)
		if err != nil {
			return nil, ToConnectError(err)
		}
		return &v1.GetReportResponse{Report: rec.ToProto()}, nil

	default:
		// Support additional stored report kinds (e.g. `monthly`, `stage` per brief.proto).
		if scope == "" {
			scope = "team"
		}
		if strings.HasPrefix(scope, "thread:") {
			if err := h.svc.authorizeThreadScopeNotPrivate(ctx, sess.MemberID, scope); err != nil {
				return nil, ToConnectError(err)
			}
		}
		normDay, err := h.svc.normalizeDay(date)
		if err != nil {
			return nil, ToConnectError(err)
		}
		rec, err := h.svc.GetReport(ctx, ReportKind(rawKind), scope, normDay)
		if err != nil {
			return nil, ToConnectError(err)
		}
		return &v1.GetReportResponse{Report: rec.ToProto()}, nil
	}
}

// TeamHandler implements guildhall.v1.TeamServiceHandler backed by *Service (Dev Plan §2.3, WP-201).
type TeamHandler struct {
	svc *Service
}

var _ guildhallv1connect.TeamServiceHandler = (*TeamHandler)(nil)

// NewTeamHandler creates a Connect RPC TeamService handler.
func NewTeamHandler(svc *Service) *TeamHandler {
	return &TeamHandler{svc: svc}
}

// GetToday implements TeamService.GetToday (P14).
func (h *TeamHandler) GetToday(ctx context.Context, req *v1.GetTodayRequest) (*v1.GetTodayResponse, error) {
	sess, err := h.svc.requireActiveSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	resp, err := h.svc.GetTeamToday(ctx, TeamTodayInput{
		ActorID:      sess.MemberID,
		Date:         req.GetDate(),
		DepartmentID: req.GetDepartmentId(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return resp, nil
}

// GetDrilldown implements TeamService.GetDrilldown (P15).
func (h *TeamHandler) GetDrilldown(ctx context.Context, req *v1.GetDrilldownRequest) (*v1.GetDrilldownResponse, error) {
	sess, err := h.svc.requireActiveSession(ctx)
	if err != nil {
		return nil, ToConnectError(err)
	}
	fromMs, toMs := extractTimeRange(req.GetTime())
	resp, err := h.svc.GetTeamDrilldown(ctx, TeamDrilldownInput{
		ActorID:   sess.MemberID,
		PersonID:  req.GetPerson(),
		ProjectID: req.GetProject(),
		FromMs:    fromMs,
		ToMs:      toMs,
	})
	if err != nil {
		return nil, ToConnectError(err)
	}
	return resp, nil
}

// ---------- RPC auth, policy & idempotency helpers ----------

func (s *Service) requireActiveSession(ctx context.Context) (identity.Session, error) {
	var sess identity.Session
	var ok bool
	if sess, ok = identity.SessionFromContext(ctx); !ok || strings.TrimSpace(sess.MemberID) == "" {
		call, hasCall := connect.CallInfoForServerContext(ctx)
		if !hasCall {
			return identity.Session{}, errUnauthenticated("authentication required")
		}
		tok, hasTok := identity.ExtractBearerToken(call.RequestHeader().Get("Authorization"))
		if !hasTok || s.deps.Verifier == nil {
			return identity.Session{}, errUnauthenticated("authentication required")
		}
		verified, verr := s.deps.Verifier.VerifyAccessToken(ctx, tok)
		if verr != nil || strings.TrimSpace(verified.MemberID) == "" {
			return identity.Session{}, errUnauthenticated("invalid access token")
		}
		sess = verified
	}

	// Verify member is not deactivated when present in SQLite.
	var status string
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		_ = r.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, sess.MemberID).Scan(&status)
		return nil
	})
	if status == "deactivated" {
		return identity.Session{}, errMemberDeactivated()
	}
	return sess, nil
}

func (s *Service) authorizeReportRead(ctx context.Context, actorID string, kind ReportKind, scope string) error {
	if strings.HasPrefix(scope, "thread:") {
		return s.authorizeThreadScopeNotPrivate(ctx, actorID, scope)
	}
	if strings.HasPrefix(scope, "member:") {
		ownerID, _ := parseDailyUpdateScope(scope)
		if ownerID != actorID {
			return errRoleDenied("member-scoped reports are accessible only to their owner")
		}
		return nil
	}

	// 18:00 daily lead reports require lead / dept_lead / executive / admin role at scope (Master Plan 16.1).
	if kind == KindDailySummary && s.deps.Policy != nil {
		actor, err := s.deps.Policy.LoadActor(ctx, actorID)
		if err != nil {
			return errRoleDenied("caller account not authorized")
		}
		target := policy.Target{Scope: policy.ScopeAll}
		if pid, ok := strings.CutPrefix(scope, "project:"); ok && pid != "" {
			target = policy.Target{Scope: scope, ProjectID: pid}
		} else if did, ok := strings.CutPrefix(scope, "department:"); ok && did != "" {
			target = policy.Target{Scope: scope, DepartmentID: did}
		}
		dec := s.deps.Policy.Evaluate(ctx, policy.Request{
			Actors: []policy.Actor{actor},
			Action: "dashboard.team",
			Target: target,
		})
		if !policyAllowsTeamRead(dec) {
			return errRoleDenied("18:00 daily lead reports require lead, dept_lead, executive, or admin role")
		}
	}
	return nil
}

func (s *Service) authorizeThreadScopeNotPrivate(ctx context.Context, actorID, scope string) error {
	tid := strings.TrimPrefix(scope, "thread:")
	if tid == "" {
		return errInvalidArgument("invalid thread scope")
	}
	var tr threadMetaRow
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var qerr error
		tr, found, qerr = queryThreadMeta(ctx, r, tid)
		return qerr
	})
	if err != nil {
		return err
	}
	if !found {
		return errNotFound("thread")
	}
	if strings.EqualFold(tr.visibility, "private") {
		// Private threads never have shared reports (D2).
		return errPrivateThread()
	}
	return nil
}

func (s *Service) lookupIdempotency(ctx context.Context, memberID, procedure, idemKey string, req proto.Message) ([]byte, bool, error) {
	if idemKey == "" || s.deps.Idempotency == nil {
		return nil, false, nil
	}
	reqHash, err := api.HashProtoRequest(req)
	if err != nil {
		return nil, false, err
	}
	status, raw, err := s.deps.Idempotency.Lookup(ctx, memberID, procedure, idemKey, reqHash)
	if err != nil {
		return nil, false, err
	}
	switch status {
	case api.IdemHit:
		return raw, true, nil
	case api.IdemMismatch:
		return nil, false, errInvalidArgument("idempotency_key reused with a different request payload")
	default:
		return nil, false, nil
	}
}

func (s *Service) saveIdempotency(ctx context.Context, memberID, procedure, idemKey string, req, resp proto.Message) {
	if idemKey == "" || s.deps.Idempotency == nil {
		return
	}
	reqHash, err := api.HashProtoRequest(req)
	if err != nil {
		return
	}
	_ = s.deps.Idempotency.Save(ctx, memberID, procedure, idemKey, reqHash, resp)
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
