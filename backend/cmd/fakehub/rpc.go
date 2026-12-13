package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	connect "connectrpc.com/connect/v2"
	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

func (f *FakeHub) registerRPCServices(srv *api.Server, roles api.RoleChecker) {
	authHandler := identity.NewAuthHandler(f.identitySvc)
	srv.RegisterAuthService(authHandler)
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterMeServiceHandler(cs, &fakeMeHandler{fh: f, auth: authHandler})
		guildhallv1connect.RegisterProjectServiceHandler(cs, &fakeProjectHandler{fh: f})
		guildhallv1connect.RegisterThreadServiceHandler(cs, &fakeThreadHandler{fh: f})
		guildhallv1connect.RegisterBacklogServiceHandler(cs, &fakeBacklogHandler{fh: f})
		guildhallv1connect.RegisterBuildServiceHandler(cs, buildq.NewConnectHandler(f.buildQueue))
		guildhallv1connect.RegisterSettingsServiceHandler(cs, &fakeSettingsHandler{fh: f, roles: roles})
		guildhallv1connect.RegisterDiagnosticsServiceHandler(cs, &fakeDiagnosticsHandler{fh: f})
		guildhallv1connect.RegisterWallServiceHandler(cs, &fakeWallHandler{fh: f})
		guildhallv1connect.RegisterSigningServiceHandler(cs, &fakeSigningHandler{fh: f, roles: roles})
		guildhallv1connect.RegisterAdminServiceHandler(cs, &fakeAdminHandler{fh: f, roles: roles, auth: authHandler})
	})
}

// ---------- MeService ----------

type fakeMeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	fh   *FakeHub
	auth *identity.AuthHandler
}

func (h *fakeMeHandler) GetMe(ctx context.Context, req *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	resp, err := h.auth.GetMe(ctx, req)
	if err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	cur, acked, _ := h.fh.privacyStateFor(ctx, sess.MemberID)
	resp.Privacy = &v1.PrivacyState{CurrentVersion: cur, AckedVersion: acked}
	resp.CrashReportsAdminEnabled = h.fh.crashReportsAdminEnabled(ctx)
	return resp, nil
}

func (h *fakeMeHandler) GetPrivacyNotice(ctx context.Context, req *v1.GetPrivacyNoticeRequest) (*v1.GetPrivacyNoticeResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	var notice v1.PrivacyNotice
	var pubBy string
	var acked sql.NullInt64
	err := h.fh.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT version, text_en, text_zh, published_at, published_by FROM privacy_notice ORDER BY version DESC LIMIT 1`
		args := []any{}
		if req.Version != nil {
			q = `SELECT version, text_en, text_zh, published_at, published_by FROM privacy_notice WHERE version = ?`
			args = append(args, req.GetVersion())
		}
		if err := r.QueryRowContext(ctx, q, args...).Scan(&notice.Version, &notice.TextEn, &notice.TextZh, &notice.PublishedAt, &pubBy); err != nil {
			return err
		}
		_ = r.QueryRowContext(ctx, `SELECT acked_at FROM privacy_ack WHERE member_id = ? AND version = ?`, sess.MemberID, notice.Version).Scan(&acked)
		return nil
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, api.ErrNotFound("privacy notice not found")
		}
		return nil, err
	}
	notice.PublishedBy = &v1.MemberRef{MemberId: pubBy, Name: h.fh.memberName(ctx, pubBy)}
	resp := &v1.GetPrivacyNoticeResponse{
		Notice:           &notice,
		ContactAdminName: "Alice Chen",
	}
	if acked.Valid {
		resp.AckedAt = proto.Int64(acked.Int64)
	}
	return resp, nil
}

func (h *fakeMeHandler) AckPrivacyNotice(ctx context.Context, req *v1.AckPrivacyNoticeRequest) (*v1.AckPrivacyNoticeResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	cur, _, err := h.fh.privacyStateFor(ctx, sess.MemberID)
	if err != nil {
		return nil, err
	}
	if req.GetVersion() != cur {
		return nil, api.ErrInvalidArgument("", fmt.Sprintf("must acknowledge current privacy version %d", cur))
	}
	nowMs := h.fh.clock.UnixMilli()
	client := req.GetClient()
	if client == "" {
		client = string(sess.ClientKind)
	}
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT OR REPLACE INTO privacy_ack (member_id, version, acked_at, client, device_id)
			VALUES (?, ?, ?, ?, ?)`,
			sess.MemberID, req.GetVersion(), nowMs, client, sess.DeviceID); err != nil {
			return err
		}
		_, err := h.fh.auditLog.AppendTx(ctx, w, audit.Entry{
			Actor:  sess.MemberID,
			Action: "privacy.acked",
			Target: fmt.Sprintf("v%d", req.GetVersion()),
			Details: map[string]any{
				"version":   req.GetVersion(),
				"client":    client,
				"device_id": sess.DeviceID,
			},
		})
		return err
	}); err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	return &v1.AckPrivacyNoticeResponse{
		Version: req.GetVersion(),
		AckedAt: nowMs,
		Privacy: &v1.PrivacyState{CurrentVersion: cur, AckedVersion: req.GetVersion()},
	}, nil
}

func (h *fakeMeHandler) SetMyCrashReporting(ctx context.Context, req *v1.SetMyCrashReportingRequest) (*v1.SetMyCrashReportingResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	val := 0
	if req.GetEnabled() {
		val = 1
	}
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE member SET crash_reports = ? WHERE id = ?`, val, sess.MemberID)
		return err
	}); err != nil {
		return nil, err
	}
	return &v1.SetMyCrashReportingResponse{
		Enabled:      req.GetEnabled(),
		AdminEnabled: h.fh.crashReportsAdminEnabled(ctx),
	}, nil
}

func (h *fakeMeHandler) GetFeatureFlags(_ context.Context, _ *v1.GetFeatureFlagsRequest) (*v1.GetFeatureFlagsResponse, error) {
	return &v1.GetFeatureFlagsResponse{Flags: map[string]bool{}}, nil
}

// ---------- ProjectService ----------

type fakeProjectHandler struct {
	guildhallv1connect.UnimplementedProjectServiceHandler
	fh *FakeHub
}

func (h *fakeProjectHandler) ListProjects(ctx context.Context, _ *v1.ListProjectsRequest) (*v1.ListProjectsResponse, error) {
	list, err := h.fh.listProjectsProto(ctx)
	if err != nil {
		return nil, err
	}
	return &v1.ListProjectsResponse{Projects: list}, nil
}

func (h *fakeProjectHandler) GetProject(ctx context.Context, req *v1.GetProjectRequest) (*v1.GetProjectResponse, error) {
	p, err := h.fh.loadProjectProto(ctx, req.GetProjectId())
	if err != nil {
		return nil, err
	}
	return &v1.GetProjectResponse{Project: p}, nil
}

// ---------- ThreadService ----------

type fakeThreadHandler struct {
	guildhallv1connect.UnimplementedThreadServiceHandler
	fh *FakeHub
}

func (h *fakeThreadHandler) SendMessage(ctx context.Context, req *v1.SendMessageRequest) (*v1.SendMessageResponse, error) {
	return h.fh.threadHandler.SendMessage(ctx, req)
}

func (h *fakeThreadHandler) StopTurn(ctx context.Context, req *v1.StopTurnRequest) (*v1.StopTurnResponse, error) {
	return h.fh.threadHandler.StopTurn(ctx, req)
}

func (h *fakeThreadHandler) ListThreads(ctx context.Context, req *v1.ListThreadsRequest) (*v1.ListThreadsResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	list, err := h.fh.listProjectThreadsProto(ctx, req.GetProjectId(), sess.MemberID)
	if err != nil {
		return nil, err
	}
	if req.GetPrivateOnly() {
		filtered := make([]*v1.Thread, 0)
		for _, t := range list {
			if t.GetVisibility() == v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE && t.GetCreatorId() == sess.MemberID {
				filtered = append(filtered, t)
			}
		}
		list = filtered
	}
	return &v1.ListThreadsResponse{Threads: list}, nil
}

func (h *fakeThreadHandler) GetThread(ctx context.Context, req *v1.GetThreadRequest) (*v1.GetThreadResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	t, err := h.fh.loadThreadProto(ctx, req.GetThreadId())
	if err != nil {
		return nil, err
	}
	// Hard D2 invariant: private threads are creator-only for every role, owner and super_admin included.
	if t.GetVisibility() == v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE && t.GetCreatorId() != sess.MemberID {
		return nil, api.ErrPermissionDenied(api.ReasonPrivateThread, "private thread is creator-only")
	}
	return &v1.GetThreadResponse{Thread: t}, nil
}

func (h *fakeThreadHandler) CreateThread(ctx context.Context, req *v1.CreateThreadRequest) (*v1.CreateThreadResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	nowMs := h.fh.clock.UnixMilli()
	id := "thr_" + ulid.Make().String()
	vis := "shared"
	if req.GetVisibility() == v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE {
		vis = "private"
	}
	projID := req.GetProjectId()
	if vis == "shared" && projID == "" {
		projID = SeedProjectID
	}
	title := strings.TrimSpace(req.GetTitle())
	if title == "" {
		title = "New thread"
	}
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		var pVal any
		if projID != "" {
			pVal = projID
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO thread (
				id, project_id, visibility, creator_id, title, status,
				budget_cap_micro, last_seq, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'idle', NULL, 0, ?, ?)`,
			id, pVal, vis, sess.MemberID, title, nowMs, nowMs)
		return err
	}); err != nil {
		return nil, err
	}
	t, err := h.fh.loadThreadProto(ctx, id)
	if err != nil {
		return nil, err
	}
	return &v1.CreateThreadResponse{Thread: t}, nil
}

func (h *fakeThreadHandler) Continue(ctx context.Context, req *v1.ContinueRequest) (*v1.ContinueResponse, error) {
	nowMs := h.fh.clock.UnixMilli()
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE thread SET status = 'idle', updated_at = ? WHERE id = ?`, nowMs, req.GetThread())
		return err
	}); err != nil {
		return nil, err
	}
	return &v1.ContinueResponse{TurnId: "trn_" + ulid.Make().String()}, nil
}

func (h *fakeThreadHandler) ResolveSideEffect(ctx context.Context, req *v1.ResolveSideEffectRequest) (*v1.ResolveSideEffectResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	nowMs := h.fh.clock.UnixMilli()
	state := "confirmed"
	resLabel := "checked_done"
	switch req.GetAction() {
	case v1.SideEffectAction_SIDE_EFFECT_ACTION_RUN_AGAIN:
		state = "planned"
		resLabel = "run_again"
	case v1.SideEffectAction_SIDE_EFFECT_ACTION_DISCARD:
		state = "discarded"
		resLabel = "discard"
	}
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE side_effect SET state = ?, resolved_by = ?, resolution = ?, updated_at = ?
			WHERE id = ?`, state, sess.MemberID, resLabel, nowMs, req.GetId())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return api.ErrNotFound("side effect not found")
		}
		return nil
	}); err != nil {
		return nil, err
	}
	sfx, err := h.fh.loadSideEffectProto(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return &v1.ResolveSideEffectResponse{SideEffect: sfx}, nil
}

// ---------- BacklogService ----------

type fakeBacklogHandler struct {
	guildhallv1connect.UnimplementedBacklogServiceHandler
	fh *FakeHub
}

func (h *fakeBacklogHandler) ListItems(ctx context.Context, req *v1.ListItemsRequest) (*v1.ListItemsResponse, error) {
	items, err := h.fh.listBacklogItemsProto(ctx, req.GetProjectId())
	if err != nil {
		return nil, err
	}
	return &v1.ListItemsResponse{Items: items}, nil
}

func (h *fakeBacklogHandler) GetItem(ctx context.Context, req *v1.GetItemRequest) (*v1.GetItemResponse, error) {
	it, err := h.fh.loadBacklogItemProto(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return &v1.GetItemResponse{Item: it}, nil
}

func (h *fakeBacklogHandler) UpdateItem(ctx context.Context, req *v1.UpdateItemRequest) (*v1.UpdateItemResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	cur, err := h.fh.loadBacklogItemProto(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	if req.GetExpectedVersion() > 0 && req.GetExpectedVersion() != cur.GetVersion() {
		raw, _ := proto.Marshal(cur)
		return nil, api.NewError(connect.CodeAborted, api.ReasonVersionConflict, "backlog item modified concurrently").
			WithCurrentEntity("guildhall.v1.BacklogItem", raw)
	}
	nowMs := h.fh.clock.UnixMilli()
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE backlog_item SET fields = ?, version = version + 1, updated_by = ?, updated_at = ?
			WHERE id = ?`, req.GetPatchJson(), sess.MemberID, nowMs, req.GetId())
		return err
	}); err != nil {
		return nil, err
	}
	updated, err := h.fh.loadBacklogItemProto(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return &v1.UpdateItemResponse{Item: updated}, nil
}

func (h *fakeBacklogHandler) ResolveSyncConflict(ctx context.Context, req *v1.ResolveSyncConflictRequest) (*v1.ResolveSyncConflictResponse, error) {
	sess, _ := identity.SessionFromContext(ctx)
	nowMs := h.fh.clock.UnixMilli()
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE backlog_item SET sync_state = 'synced', version = version + 1, updated_by = ?, updated_at = ?
			WHERE id = ?`, sess.MemberID, nowMs, req.GetId())
		return err
	}); err != nil {
		return nil, err
	}
	updated, err := h.fh.loadBacklogItemProto(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return &v1.ResolveSyncConflictResponse{Item: updated}, nil
}

// ---------- SettingsService ----------

type fakeSettingsHandler struct {
	guildhallv1connect.UnimplementedSettingsServiceHandler
	fh    *FakeHub
	roles api.RoleChecker
}

func (h *fakeSettingsHandler) GetSettings(ctx context.Context, req *v1.GetSettingsRequest) (*v1.GetSettingsResponse, error) {
	out := make([]*v1.Setting, 0)
	err := h.fh.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT key, value_json, version, updated_by, updated_at FROM hub_setting ORDER BY key`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		filter := make(map[string]bool, len(req.GetKeys()))
		for _, k := range req.GetKeys() {
			filter[k] = true
		}
		for rows.Next() {
			var s v1.Setting
			var upAt int64
			if err := rows.Scan(&s.Key, &s.ValueJson, &s.Version, &s.UpdatedBy, &upAt); err != nil {
				return err
			}
			if len(filter) > 0 && !filter[s.Key] {
				continue
			}
			s.Scope = v1.SettingScope_SETTING_SCOPE_HUB
			s.IsSet = true
			s.UpdatedAt = proto.Int64(upAt)
			s.EditRole = "admin"
			out = append(out, &s)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.GetSettingsResponse{Settings: out}, nil
}

func (h *fakeSettingsHandler) UpdateSettings(ctx context.Context, req *v1.UpdateSettingsRequest) (*v1.UpdateSettingsResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	nowMs := h.fh.clock.UnixMilli()

	var derived map[string]string
	var oldVal string
	var curVer int64
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		err := w.QueryRowContext(ctx, `SELECT value_json, version FROM hub_setting WHERE key = ?`, req.GetKey()).Scan(&oldVal, &curVer)
		if errors.Is(err, sql.ErrNoRows) {
			return api.ErrInvalidArgument("", "unknown setting key: "+req.GetKey())
		}
		if err != nil {
			return err
		}
		if req.GetExpectedVersion() > 0 && req.GetExpectedVersion() != curVer {
			return api.NewError(connect.CodeAborted, api.ReasonVersionConflict, "setting version conflict")
		}
		if req.GetKey() == "buildq.exclusive_window" {
			var cfg windowSettingJSON
			if err := json.Unmarshal([]byte(req.GetValueJson()), &cfg); err != nil {
				return api.ErrInvalidArgument(api.ReasonWindowInvalid, "invalid exclusive window JSON")
			}
			if cfg.Start == cfg.End || len(cfg.Days) == 0 {
				return api.ErrInvalidArgument(api.ReasonWindowInvalid, "start must differ from end and days cannot be empty")
			}
			derived = computeDerivedWindowTimes(cfg.Start, cfg.End)
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE hub_setting SET value_json = ?, version = ?, updated_by = ?, updated_at = ?
			WHERE key = ?`, req.GetValueJson(), curVer+1, sess.MemberID, nowMs, req.GetKey()); err != nil {
			return err
		}
		_, err = h.fh.auditLog.AppendTx(ctx, w, audit.Entry{
			Actor:  sess.MemberID,
			Action: "setting.changed",
			Target: req.GetKey(),
			Details: map[string]any{
				"key": req.GetKey(),
				"old": oldVal,
				"new": req.GetValueJson(),
			},
		})
		return err
	}); err != nil {
		return nil, err
	}
	api.MarkAuditRecorded(ctx)
	h.fh.refreshHubStatus()
	return &v1.UpdateSettingsResponse{
		Setting: &v1.Setting{
			Key:       req.GetKey(),
			Scope:     v1.SettingScope_SETTING_SCOPE_HUB,
			ValueJson: req.GetValueJson(),
			IsSet:     true,
			Version:   curVer + 1,
			UpdatedBy: sess.MemberID,
			UpdatedAt: proto.Int64(nowMs),
		},
		DerivedTimes: derived,
	}, nil
}

// ---------- DiagnosticsService ----------

type fakeDiagnosticsHandler struct {
	guildhallv1connect.UnimplementedDiagnosticsServiceHandler
	fh *FakeHub
}

func (h *fakeDiagnosticsHandler) SubmitCrashReport(ctx context.Context, req *v1.SubmitCrashReportRequest) (*v1.SubmitCrashReportResponse, error) {
	if !h.fh.crashReportsAdminEnabled(ctx) {
		return nil, api.ErrFailedPrecondition(api.ReasonCrashReportsOff, "crash reports are turned off by admin policy")
	}
	sess, _ := identity.SessionFromContext(ctx)
	id := "cer_" + ulid.Make().String()
	nowMs := h.fh.clock.UnixMilli()
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO client_error (
				id, member_id, platform, app_version, build, os_version, device_class,
				kind, error_code, stack_hash, stack, symbolicated, created_at
			) VALUES (?, ?, 'macos', ?, ?, ?, ?, 'crash', ?, ?, ?, 0, ?)`,
			id, sess.MemberID, req.GetAppVersion(), req.GetBuildNumber(), req.GetOsVersion(),
			req.GetDeviceClass(), req.GetErrorCode(), sha256Hex(req.GetStack())[:16], req.GetStack(), nowMs)
		return err
	}); err != nil {
		return nil, err
	}
	return &v1.SubmitCrashReportResponse{Id: id}, nil
}

// ---------- WallService ----------

type fakeWallHandler struct {
	guildhallv1connect.UnimplementedWallServiceHandler
	fh *FakeHub
}

func (h *fakeWallHandler) GetSnapshot(ctx context.Context, _ *v1.WallServiceGetSnapshotRequest) (*v1.WallServiceGetSnapshotResponse, error) {
	wsSess, ok := api.WallSessionFromContext(ctx)
	if !ok {
		return nil, api.ErrUnauthenticated(api.ReasonTokenExpired, "wall token required")
	}
	snap, err := h.fh.buildWallSnapshot(ctx, wallModeFromString(wsSess.Mode), wsSess.Scope)
	if err != nil {
		return nil, err
	}
	return &v1.WallServiceGetSnapshotResponse{Snapshot: snap}, nil
}

// ---------- SigningService ----------

type fakeSigningHandler struct {
	guildhallv1connect.UnimplementedSigningServiceHandler
	fh    *FakeHub
	roles api.RoleChecker
}

func (h *fakeSigningHandler) ListDeveloperAccounts(ctx context.Context, _ *v1.ListDeveloperAccountsRequest) (*v1.ListDeveloperAccountsResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	out := make([]*v1.DeveloperAccount, 0)
	err := h.fh.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, platform, account_key, fields_json, status, version FROM developer_account ORDER BY id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, plat, key, fieldsJSON, st string
			var ver int64
			if err := rows.Scan(&id, &plat, &key, &fieldsJSON, &st, &ver); err != nil {
				return err
			}
			acc := &v1.DeveloperAccount{
				Id:         id,
				AccountKey: key,
				Status:     devAccountStatusFromDB(st),
				Version:    ver,
			}
			if plat == "apple" {
				acc.Platform = v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE
			} else {
				acc.Platform = v1.DeveloperPlatform_DEVELOPER_PLATFORM_GOOGLE_PLAY
			}
			out = append(out, acc)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.ListDeveloperAccountsResponse{Accounts: out}, nil
}

func (h *fakeSigningHandler) CheckDeveloperAccount(ctx context.Context, req *v1.CheckDeveloperAccountRequest) (*v1.CheckDeveloperAccountResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	var plat, key string
	if err := h.fh.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT platform, account_key FROM developer_account WHERE id = ?`, req.GetId()).Scan(&plat, &key)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, api.ErrNotFound("developer account not found")
		}
		return nil, err
	}

	nowMs := h.fh.clock.UnixMilli()
	passed := true
	checkKey := "asc_certificates"
	if plat == "apple" {
		httpReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.fh.asc.URL()+"/v1/certificates", nil)
		httpReq.Header.Set("Authorization", "Bearer fake-asc-jwt")
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil || resp.StatusCode != http.StatusOK {
			passed = false
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
	} else {
		checkKey = "play_applications"
		httpReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.fh.play.URL()+"/androidpublisher/v3/applications", nil)
		httpReq.Header.Set("Authorization", "Bearer fake-play-oauth")
		resp, err := http.DefaultClient.Do(httpReq)
		if err != nil || resp.StatusCode != http.StatusOK {
			passed = false
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
	}
	chkState := v1.CheckState_CHECK_STATE_PASS
	tstState := v1.TestState_TEST_STATE_PASSED
	if !passed {
		chkState = v1.CheckState_CHECK_STATE_FAIL
		tstState = v1.TestState_TEST_STATE_FAILED
	}
	res := &v1.TestResult{
		TestId:    "tst_" + ulid.Make().String(),
		State:     tstState,
		StartedAt: nowMs,
		EndedAt:   proto.Int64(nowMs + 25),
		Checks: []*v1.TestCheck{
			{Key: checkKey, State: chkState, DurationMs: 25},
		},
	}
	return &v1.CheckDeveloperAccountResponse{
		Result: res,
		Account: &v1.DeveloperAccount{
			Id:         req.GetId(),
			AccountKey: key,
			Status:     v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIGURED,
			LastCheck:  res,
		},
	}, nil
}

// ---------- AdminService ----------

type fakeAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	fh    *FakeHub
	roles api.RoleChecker
	auth  *identity.AuthHandler
}

func (h *fakeAdminHandler) GetHubStatus(ctx context.Context, _ *v1.GetHubStatusRequest) (*v1.GetHubStatusResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	status := h.fh.buildHubStatus()
	caps := h.fh.caps
	strip := &v1.StatusStrip{
		ProfileChipKey:  caps.DisplayKey(),
		MemoryPressure:  status.GetMemory().GetPressure(),
		DiskUsedPercent: status.GetDisk().GetUsedPercent(),
		UpsState:        status.GetUps().GetState(),
		ActiveAlerts:    status.GetAlerts().GetOpen(),
		OnDuty:          status.GetOnDuty(),
	}
	return &v1.GetHubStatusResponse{
		Status:        status,
		Strip:         strip,
		HermesCap:     int32(caps.HermesProcesses()),        //nolint:gosec // small cap
		ExecutorsCap:  int32(caps.ExecutorProcessesTotal()), //nolint:gosec // small cap
		TurnsCap:      int32(caps.AgentTurnsTotal()),        //nolint:gosec // small cap
		BootId:        h.fh.bootID,
		GuilddVersion: "0.1.0-fakehub",
		UptimeS:       int64(h.fh.clock.Now().Sub(h.fh.startedAt).Seconds()),
	}, nil
}

func (h *fakeAdminHandler) GetHubProfile(ctx context.Context, _ *v1.GetHubProfileRequest) (*v1.GetHubProfileResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	entries := h.fh.caps.Entries()
	capsMap := make(map[string]string, len(entries))
	for _, e := range entries {
		k := e.Key
		if k == "" {
			k = e.Name
		}
		capsMap[k] = fmt.Sprint(e.Value)
	}
	return &v1.GetHubProfileResponse{
		Profile: hubProfileToProto(h.fh.profMgr.HubProfile()),
		Caps:    capsMap,
	}, nil
}

func (h *fakeAdminHandler) ListAlerts(ctx context.Context, req *v1.ListAlertsRequest) (*v1.ListAlertsResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	alerts, err := h.fh.listAlertsProto(ctx, req.GetState())
	if err != nil {
		return nil, err
	}
	return &v1.ListAlertsResponse{
		Alerts: alerts,
		Counts: h.fh.countAlerts(ctx),
	}, nil
}

func (h *fakeAdminHandler) AckAlert(ctx context.Context, req *v1.AckAlertRequest) (*v1.AckAlertResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	nowMs := h.fh.clock.UnixMilli()
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `
			UPDATE alert SET acked_by = ?, acked_at = ?, next_escalation_at = NULL, note = COALESCE(?, note)
			WHERE id = ?`, sess.MemberID, nowMs, req.Note, req.GetAlertId())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return api.ErrNotFound("alert not found")
		}
		return nil
	}); err != nil {
		return nil, err
	}
	al, err := h.fh.loadAlertProto(ctx, req.GetAlertId())
	if err != nil {
		return nil, err
	}
	if raw, merr := stream.EncodePayload("alert.acked", &v1.AlertPayload{
		Alert:      al,
		OpenCounts: h.fh.countAlerts(ctx),
	}, req.GetIdempotencyKey()); merr == nil {
		_ = h.fh.store.Tx(ctx, func(w *store.Writer) error {
			_, err := w.AppendEvent(ctx, "hub", "alert.acked", raw)
			return err
		})
	}
	h.fh.refreshHubStatus()
	return &v1.AckAlertResponse{Alert: al}, nil
}

func (h *fakeAdminHandler) GetOnDutyNow(ctx context.Context, _ *v1.GetOnDutyNowRequest) (*v1.GetOnDutyNowResponse, error) {
	return &v1.GetOnDutyNowResponse{OnDuty: h.fh.loadOnDutyNow(ctx)}, nil
}

func (h *fakeAdminHandler) ListBuildNodes(ctx context.Context, _ *v1.ListBuildNodesRequest) (*v1.ListBuildNodesResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	nodes, err := h.fh.listBuildNodesProto(ctx)
	if err != nil {
		return nil, err
	}
	return &v1.ListBuildNodesResponse{Nodes: nodes}, nil
}

func (h *fakeAdminHandler) ListWalls(ctx context.Context, _ *v1.ListWallsRequest) (*v1.ListWallsResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	walls := make([]*v1.WallDevice, 0)
	err := h.fh.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, COALESCE(name,''), COALESCE(scope,'all'), mode, COALESCE(paired_by,''), last_seen, ambient_start, app_version FROM wall_device ORDER BY id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var wd v1.WallDevice
			var modeStr string
			var lastSeen sql.NullInt64
			var amb, appVer sql.NullString
			if err := rows.Scan(&wd.Id, &wd.Name, &wd.Scope, &modeStr, &wd.PairedBy, &lastSeen, &amb, &appVer); err != nil {
				return err
			}
			wd.Mode = wallModeFromString(modeStr)
			if lastSeen.Valid {
				wd.LastSeen = proto.Int64(lastSeen.Int64)
			}
			if amb.Valid && amb.String != "" {
				wd.AmbientStart = proto.String(amb.String)
			}
			if appVer.Valid {
				wd.AppVersion = appVer.String
			}
			wd.Version = 1
			walls = append(walls, &wd)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &v1.ListWallsResponse{Walls: walls}, nil
}

func (h *fakeAdminHandler) ListMembers(ctx context.Context, req *v1.AdminServiceListMembersRequest) (*v1.AdminServiceListMembersResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	mems, err := h.fh.listMembersProto(ctx)
	if err != nil {
		return nil, err
	}
	resp := &v1.AdminServiceListMembersResponse{Members: mems}
	if req.GetIncludeFeishuCandidates() {
		existing := make(map[string]bool, len(mems))
		for _, m := range mems {
			existing[m.GetFeishuOpenId()] = true
		}
		for _, c := range h.fh.feishu.SearchContacts(req.GetQuery()) {
			if existing[c.OpenID] {
				continue
			}
			resp.FeishuCandidates = append(resp.FeishuCandidates, &v1.FeishuCandidate{
				OpenId:         c.OpenID,
				UnionId:        c.UnionID,
				Name:           c.Name,
				Email:          c.Email,
				DepartmentId:   c.DepartmentID,
				DepartmentName: c.DepartmentName,
			})
		}
	}
	return resp, nil
}

func (h *fakeAdminHandler) GetHandover(ctx context.Context, req *v1.GetHandoverRequest) (*v1.GetHandoverResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	hnd, err := h.fh.loadHandoverProto(ctx, req.GetHandoverId(), req.GetMemberId())
	if err != nil {
		return nil, err
	}
	return &v1.GetHandoverResponse{Handover: hnd}, nil
}

func (h *fakeAdminHandler) ListTwoPersonActions(ctx context.Context, _ *v1.ListTwoPersonActionsRequest) (*v1.ListTwoPersonActionsResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	list, err := h.fh.listTwoPersonProto(ctx)
	if err != nil {
		return nil, err
	}
	return &v1.ListTwoPersonActionsResponse{Requests: list}, nil
}

func (h *fakeAdminHandler) ConfirmTwoPersonAction(ctx context.Context, req *v1.ConfirmTwoPersonActionRequest) (*v1.ConfirmTwoPersonActionResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	sess, _ := identity.SessionFromContext(ctx)
	var initiatorID string
	err := h.fh.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT initiator_id FROM two_person_request WHERE id = ?`, req.GetRequestId()).Scan(&initiatorID)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("two-person request not found")
	}
	if err != nil {
		return nil, err
	}
	// Hard R30 / ADR 0013 invariant: initiator can never confirm their own two-person action (`self_confirm`).
	if initiatorID == sess.MemberID {
		return nil, api.ErrPermissionDenied(api.ReasonSelfConfirm, "initiator cannot confirm their own two-person action")
	}
	nowMs := h.fh.clock.UnixMilli()
	if err := h.fh.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE two_person_request SET state = 'confirmed', second_id = ?, second_at = ?
			WHERE id = ?`, sess.MemberID, nowMs, req.GetRequestId())
		return err
	}); err != nil {
		return nil, err
	}
	list, _ := h.fh.listTwoPersonProto(ctx)
	for _, tp := range list {
		if tp.GetId() == req.GetRequestId() {
			return &v1.ConfirmTwoPersonActionResponse{Request: tp}, nil
		}
	}
	return &v1.ConfirmTwoPersonActionResponse{}, nil
}

func (h *fakeAdminHandler) GetDiagnosticsPolicy(ctx context.Context, _ *v1.GetDiagnosticsPolicyRequest) (*v1.GetDiagnosticsPolicyResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	return &v1.GetDiagnosticsPolicyResponse{
		Policy: &v1.DiagnosticsPolicy{
			CrashReportsEnabled: h.fh.crashReportsAdminEnabled(ctx),
			RetentionDays:       90,
			Version:             1,
		},
	}, nil
}

func (h *fakeAdminHandler) TestArchiveRemote(ctx context.Context, req *v1.TestArchiveRemoteRequest) (*v1.TestArchiveRemoteResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	kind := v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY
	if req.GetDraft() != nil && req.GetDraft().GetAuthKind() != v1.GitAuthKind_GIT_AUTH_KIND_UNSPECIFIED {
		kind = req.GetDraft().GetAuthKind()
	}
	return &v1.TestArchiveRemoteResponse{
		Result: h.fh.gitRemote.RunChecks("tst_"+ulid.Make().String(), kind),
	}, nil
}

func (h *fakeAdminHandler) ListBudgets(ctx context.Context, _ *v1.ListBudgetsRequest) (*v1.ListBudgetsResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	// R50: every budget cap defaults to absent (Unlimited).
	return &v1.ListBudgetsResponse{
		Budgets: []*v1.Budget{
			{ScopeKind: "organization", ScopeId: SeedOrgID, Period: "month", CapMicro: nil, SpentMicro: 42000},
		},
	}, nil
}

func (h *fakeAdminHandler) ListRoles(ctx context.Context, req *v1.ListRolesRequest) (*v1.ListRolesResponse, error) {
	return h.auth.ListRoles(ctx, req)
}

// ---------- SQLite entity loaders ----------

func (f *FakeHub) loadProjectProto(ctx context.Context, projectID string) (*v1.Project, error) {
	var p v1.Project
	var feishuGroup, feishuBase sql.NullString
	err := f.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT id, org_id, name, stage, default_backend, feishu_group_id, feishu_base_app, COALESCE(created_at, 0)
			FROM project WHERE id = ?`, projectID).
			Scan(&p.Id, &p.OrganizationId, &p.Name, &p.Stage, &p.DefaultBackend, &feishuGroup, &feishuBase, &p.CreatedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("project not found")
	}
	if err != nil {
		return nil, err
	}
	p.FeishuGroupId = feishuGroup.String
	p.FeishuBaseApp = feishuBase.String
	p.Version = 1
	return &p, nil
}

func (f *FakeHub) listProjectsProto(ctx context.Context) ([]*v1.Project, error) {
	var out []*v1.Project
	err := f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id, org_id, name, stage, default_backend, COALESCE(feishu_group_id,''), COALESCE(created_at, 0) FROM project ORDER BY id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var p v1.Project
			if err := rows.Scan(&p.Id, &p.OrganizationId, &p.Name, &p.Stage, &p.DefaultBackend, &p.FeishuGroupId, &p.CreatedAt); err != nil {
				return err
			}
			p.Version = 1
			out = append(out, &p)
		}
		return rows.Err()
	})
	return out, err
}

func (f *FakeHub) loadThreadProto(ctx context.Context, threadID string) (*v1.Thread, error) {
	var t v1.Thread
	var projID, repoID, branch sql.NullString
	var visStr, statusStr string
	var budgetCap sql.NullInt64
	err := f.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT id, project_id, visibility, creator_id, COALESCE(title,''), status,
			       repository_id, branch, budget_cap_micro, last_seq, COALESCE(created_at,0), COALESCE(updated_at,0)
			FROM thread WHERE id = ?`, threadID).
			Scan(&t.Id, &projID, &visStr, &t.CreatorId, &t.Title, &statusStr,
				&repoID, &branch, &budgetCap, &t.LastSeq, &t.CreatedAt, &t.UpdatedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("thread not found")
	}
	if err != nil {
		return nil, err
	}
	t.ProjectId = projID.String
	t.RepositoryId = repoID.String
	t.Branch = branch.String
	if visStr == "private" {
		t.Visibility = v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE
	} else {
		t.Visibility = v1.ThreadVisibility_THREAD_VISIBILITY_SHARED
	}
	t.Status = threadStatusFromDB(statusStr)
	if budgetCap.Valid {
		t.BudgetCapMicro = proto.Int64(budgetCap.Int64)
	}
	return &t, nil
}

func (f *FakeHub) listProjectThreadsProto(ctx context.Context, projectID, callerID string) ([]*v1.Thread, error) {
	var out []*v1.Thread
	err := f.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id FROM thread WHERE (visibility = 'shared' OR creator_id = ?)`
		args := []any{callerID}
		if projectID != "" {
			q += ` AND project_id = ?`
			args = append(args, projectID)
		}
		q += ` ORDER BY updated_at DESC`
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			t, err := f.loadThreadProto(ctx, id)
			if err == nil {
				out = append(out, t)
			}
		}
		return nil
	})
	return out, err
}

func (f *FakeHub) loadThreadMessages(ctx context.Context, threadID string) ([]*v1.Message, error) {
	var out []*v1.Message
	err := f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, thread_id, seq, sender_id, client_msg_id, kind, COALESCE(mode,''), state, COALESCE(text,''), COALESCE(turn_id,''), COALESCE(created_at,0)
			FROM message WHERE thread_id = ? ORDER BY seq ASC`, threadID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var m v1.Message
			var kindStr, modeStr, stateStr string
			if err := rows.Scan(&m.Id, &m.ThreadId, &m.Seq, &m.SenderId, &m.ClientMsgId, &kindStr, &modeStr, &stateStr, &m.Text, &m.TurnId, &m.CreatedAt); err != nil {
				return err
			}
			m.Kind = msgKindFromDB(kindStr)
			m.Mode = msgModeFromDB(modeStr)
			m.State = msgStateFromDB(stateStr)
			out = append(out, &m)
		}
		return rows.Err()
	})
	return out, err
}

func (f *FakeHub) loadThreadSideEffects(ctx context.Context, threadID string) ([]*v1.SideEffect, error) {
	var out []*v1.SideEffect
	err := f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, COALESCE(origin_kind,''), COALESCE(origin_id,''), COALESCE(thread_id,''), COALESCE(initiator_id,''),
			       kind, target, state, attempts, COALESCE(result,''), COALESCE(created_at,0), COALESCE(updated_at,0),
			       COALESCE(resolved_by,''), COALESCE(resolution,'')
			FROM side_effect WHERE thread_id = ? ORDER BY created_at ASC`, threadID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			s, err := scanSideEffect(rows)
			if err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	return out, err
}

func (f *FakeHub) loadSideEffectProto(ctx context.Context, id string) (*v1.SideEffect, error) {
	var out *v1.SideEffect
	err := f.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(origin_kind,''), COALESCE(origin_id,''), COALESCE(thread_id,''), COALESCE(initiator_id,''),
			       kind, target, state, attempts, COALESCE(result,''), COALESCE(created_at,0), COALESCE(updated_at,0),
			       COALESCE(resolved_by,''), COALESCE(resolution,'')
			FROM side_effect WHERE id = ?`, id)
		s, err := scanSideEffect(row)
		if err != nil {
			return err
		}
		out = s
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("side effect not found")
	}
	return out, err
}

type rowScan interface {
	Scan(dest ...any) error
}

func scanSideEffect(sc rowScan) (*v1.SideEffect, error) {
	var s v1.SideEffect
	var stateStr string
	if err := sc.Scan(&s.Id, &s.OriginKind, &s.OriginId, &s.ThreadId, &s.InitiatorId,
		&s.Kind, &s.Target, &stateStr, &s.Attempts, &s.Result, &s.CreatedAt, &s.UpdatedAt,
		&s.ResolvedBy, &s.Resolution); err != nil {
		return nil, err
	}
	s.State = sideEffectStateFromDB(stateStr)
	return &s, nil
}

func (f *FakeHub) loadBacklogItemProto(ctx context.Context, id string) (*v1.BacklogItem, error) {
	var it v1.BacklogItem
	var syncState, syncBase sql.NullString
	err := f.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT id, COALESCE(project_id,''), COALESCE(key,''), version, fields, COALESCE(feishu_record_id,''),
			       sync_state, sync_base, COALESCE(updated_by,''), COALESCE(updated_at,0)
			FROM backlog_item WHERE id = ?`, id).
			Scan(&it.Id, &it.ProjectId, &it.Key, &it.Version, &it.FieldsJson, &it.FeishuRecordId,
				&syncState, &syncBase, &it.UpdatedBy, &it.UpdatedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("backlog item not found")
	}
	if err != nil {
		return nil, err
	}
	var fm map[string]any
	if json.Unmarshal([]byte(it.FieldsJson), &fm) == nil {
		if title, ok := fm["title"].(string); ok {
			it.Title = title
		}
	}
	switch syncState.String {
	case "conflict":
		it.SyncState = v1.SyncState_SYNC_STATE_CONFLICT
		it.Conflicts = []*v1.SyncConflict{
			{
				Field:      "title",
				LocalJson:  `"Ship 8 GB baseline (local edit)"`,
				RemoteJson: `"Verify 8 GB baseline chip (Feishu Base edit)"`,
				BaseJson:   `"Verify 8 GB lean profile chip"`,
			},
			{
				Field:      "priority",
				LocalJson:  `"P0"`,
				RemoteJson: `"P2"`,
				BaseJson:   `"P1"`,
			},
		}
	case "pending":
		it.SyncState = v1.SyncState_SYNC_STATE_PENDING
	case "local_only":
		it.SyncState = v1.SyncState_SYNC_STATE_LOCAL_ONLY
	default:
		it.SyncState = v1.SyncState_SYNC_STATE_SYNCED
	}
	return &it, nil
}

func (f *FakeHub) listBacklogItemsProto(ctx context.Context, projectID string) ([]*v1.BacklogItem, error) {
	var ids []string
	err := f.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id FROM backlog_item`
		var args []any
		if projectID != "" {
			q += ` WHERE project_id = ?`
			args = append(args, projectID)
		}
		q += ` ORDER BY key ASC`
		rows, err := r.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := make([]*v1.BacklogItem, 0, len(ids))
	for _, id := range ids {
		it, err := f.loadBacklogItemProto(ctx, id)
		if err == nil {
			out = append(out, it)
		}
	}
	return out, nil
}

func (f *FakeHub) loadMemberProto(ctx context.Context, id string) (*v1.Member, error) {
	m, err := f.identitySvc.GetMember(ctx, id)
	if err != nil {
		return nil, err
	}
	isOwner, _ := f.identitySvc.IsOwner(ctx, id)
	return &v1.Member{
		Id:            m.ID,
		Name:          m.Name,
		Status:        memberStatusFromDB(m.Status),
		FeishuOpenId:  m.FeishuOpenID,
		FeishuUnionId: m.FeishuUnionID,
		Language:      m.Language,
		GitName:       m.GitName,
		GitEmail:      m.GitEmail,
		DepartmentId:  m.DepartmentID,
		IsOwner:       isOwner,
		Version:       m.Version,
	}, nil
}

func (f *FakeHub) listMembersProto(ctx context.Context) ([]*v1.Member, error) {
	var ids []string
	err := f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT id FROM member ORDER BY id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := make([]*v1.Member, 0, len(ids))
	for _, id := range ids {
		if m, err := f.loadMemberProto(ctx, id); err == nil {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *FakeHub) loadAlertProto(ctx context.Context, id string) (*v1.Alert, error) {
	var al v1.Alert
	var sev, paramsJSON string
	var routedTo, assignedTo, ackedBy, resolvedBy, note sql.NullString
	var ackedAt, resolvedAt sql.NullInt64
	err := f.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT id, kind, severity, source, COALESCE(subject_ref,''), title_key, params_json,
			       created_at, last_seen_at, count, routed_to, escalation_level, assigned_to,
			       acked_by, acked_at, resolved_by, resolved_at, note, dedupe_key
			FROM alert WHERE id = ?`, id).
			Scan(&al.Id, &al.Kind, &sev, &al.Source, &al.SubjectRef, &al.TitleKey, &paramsJSON,
				&al.CreatedAt, &al.LastSeenAt, &al.Count, &routedTo, &al.EscalationLevel, &assignedTo,
				&ackedBy, &ackedAt, &resolvedBy, &resolvedAt, &note, &al.DedupeKey)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("alert not found")
	}
	if err != nil {
		return nil, err
	}
	switch sev {
	case "critical":
		al.Severity = v1.AlertSeverity_ALERT_SEVERITY_CRITICAL
	case "warning":
		al.Severity = v1.AlertSeverity_ALERT_SEVERITY_WARNING
	default:
		al.Severity = v1.AlertSeverity_ALERT_SEVERITY_INFO
	}
	if resolvedAt.Valid {
		al.State = v1.AlertState_ALERT_STATE_RESOLVED
		al.ResolvedAt = proto.Int64(resolvedAt.Int64)
	} else if ackedAt.Valid {
		al.State = v1.AlertState_ALERT_STATE_ACKED
		al.AckedAt = proto.Int64(ackedAt.Int64)
	} else {
		al.State = v1.AlertState_ALERT_STATE_OPEN
	}
	if routedTo.Valid && routedTo.String != "" {
		al.RoutedTo = &v1.MemberRef{MemberId: routedTo.String, Name: f.memberName(ctx, routedTo.String)}
	}
	if assignedTo.Valid && assignedTo.String != "" {
		al.AssignedTo = &v1.MemberRef{MemberId: assignedTo.String, Name: f.memberName(ctx, assignedTo.String)}
	}
	if ackedBy.Valid && ackedBy.String != "" {
		al.AckedBy = &v1.MemberRef{MemberId: ackedBy.String, Name: f.memberName(ctx, ackedBy.String)}
	}
	if resolvedBy.Valid && resolvedBy.String != "" {
		al.ResolvedBy = &v1.MemberRef{MemberId: resolvedBy.String, Name: f.memberName(ctx, resolvedBy.String)}
	}
	al.Note = note.String
	_ = json.Unmarshal([]byte(paramsJSON), &al.Params)
	return &al, nil
}

func (f *FakeHub) listAlertsProto(ctx context.Context, stateFilter v1.AlertState) ([]*v1.Alert, error) {
	var ids []string
	err := f.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id FROM alert`
		switch stateFilter {
		case v1.AlertState_ALERT_STATE_OPEN:
			q += ` WHERE resolved_at IS NULL AND acked_at IS NULL`
		case v1.AlertState_ALERT_STATE_ACKED:
			q += ` WHERE resolved_at IS NULL AND acked_at IS NOT NULL`
		case v1.AlertState_ALERT_STATE_RESOLVED:
			q += ` WHERE resolved_at IS NOT NULL`
		}
		q += ` ORDER BY created_at DESC`
		rows, err := r.QueryContext(ctx, q)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := make([]*v1.Alert, 0, len(ids))
	for _, id := range ids {
		if a, err := f.loadAlertProto(ctx, id); err == nil {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f *FakeHub) listBuildNodesProto(ctx context.Context) ([]*v1.BuildNode, error) {
	var out []*v1.BuildNode
	err := f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, name, owner_member_id, os, capabilities_json, trusted_signing,
			       last_seen_at, state, COALESCE(arch,'arm64'), COALESCE(version,''), created_at, version_row
			FROM build_nodes ORDER BY name`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n v1.BuildNode
			var ownerID, osStr, capsJSON, stateStr string
			var trusted int
			var lastSeen sql.NullInt64
			if err := rows.Scan(&n.Id, &n.Name, &ownerID, &osStr, &capsJSON, &trusted,
				&lastSeen, &stateStr, &n.Arch, &n.Version, &n.CreatedAt, &n.VersionRow); err != nil {
				return err
			}
			n.Owner = &v1.MemberRef{MemberId: ownerID, Name: f.memberName(ctx, ownerID)}
			n.Os = nodeOSFromDB(osStr)
			n.State = nodeStateFromDB(stateStr)
			n.TrustedSigning = trusted != 0
			n.Enabled = n.State != v1.NodeState_NODE_STATE_DISABLED && n.State != v1.NodeState_NODE_STATE_REVOKED
			if lastSeen.Valid {
				n.LastSeenAt = proto.Int64(lastSeen.Int64)
			}
			_ = json.Unmarshal([]byte(capsJSON), &n.Capabilities)
			out = append(out, &n)
		}
		return rows.Err()
	})
	return out, err
}

func (f *FakeHub) loadHandoverProto(ctx context.Context, handoverID, memberID string) (*v1.Handover, error) {
	var h v1.Handover
	var memID, reasonStr, stateStr string
	var compAt sql.NullInt64
	err := f.store.Read(ctx, func(r *store.Reader) error {
		q := `SELECT id, member_id, reason, started_by, started_at, state, completed_at FROM handover WHERE `
		var arg any
		if handoverID != "" {
			q += `id = ?`
			arg = handoverID
		} else {
			q += `member_id = ? ORDER BY started_at DESC LIMIT 1`
			arg = memberID
		}
		if err := r.QueryRowContext(ctx, q, arg).Scan(&h.Id, &memID, &reasonStr, &h.StartedBy, &h.StartedAt, &stateStr, &compAt); err != nil {
			return err
		}
		rows, err := r.QueryContext(ctx, `
			SELECT id, handover_id, kind, ref, summary, COALESCE(suggested_to,''), state, COALESCE(resolved_to,''), COALESCE(resolved_by,''), resolved_at, COALESCE(note,'')
			FROM handover_item WHERE handover_id = ? ORDER BY id`, h.Id)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var it v1.HandoverItem
			var kStr, stStr, sugTo, resTo string
			var resAt sql.NullInt64
			if err := rows.Scan(&it.Id, &it.HandoverId, &kStr, &it.Ref, &it.Summary, &sugTo, &stStr, &resTo, &it.ResolvedBy, &resAt, &it.Note); err != nil {
				return err
			}
			it.Kind = handoverKindFromDB(kStr)
			it.State = handoverItemStateFromDB(stStr)
			if sugTo != "" {
				it.SuggestedTo = &v1.MemberRef{MemberId: sugTo, Name: f.memberName(ctx, sugTo)}
			}
			if resTo != "" {
				it.ResolvedTo = &v1.MemberRef{MemberId: resTo, Name: f.memberName(ctx, resTo)}
			}
			if resAt.Valid {
				it.ResolvedAt = proto.Int64(resAt.Int64)
			}
			if it.State == v1.HandoverItemState_HANDOVER_ITEM_STATE_TODO {
				h.OpenItems++
			}
			h.Items = append(h.Items, &it)
		}
		return rows.Err()
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, api.ErrNotFound("handover not found")
	}
	if err != nil {
		return nil, err
	}
	h.Member = &v1.MemberRef{MemberId: memID, Name: f.memberName(ctx, memID)}
	h.Reason = v1.HandoverReason_HANDOVER_REASON_DEACTIVATION
	if stateStr == "completed" {
		h.State = v1.HandoverState_HANDOVER_STATE_COMPLETED
	} else {
		h.State = v1.HandoverState_HANDOVER_STATE_OPEN
	}
	if compAt.Valid {
		h.CompletedAt = proto.Int64(compAt.Int64)
	}
	return &h, nil
}

func (f *FakeHub) listTwoPersonProto(ctx context.Context) ([]*v1.TwoPersonRequest, error) {
	var out []*v1.TwoPersonRequest
	err := f.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, action, target, payload_json, initiator_id, initiated_at, expires_at,
			       needs_super_admin, state, COALESCE(second_id,''), second_at
			FROM two_person_request ORDER BY initiated_at DESC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var tp v1.TwoPersonRequest
			var actStr, payloadJSON, initID, stateStr, secID string
			var needsSA int
			var secAt sql.NullInt64
			if err := rows.Scan(&tp.Id, &actStr, &tp.Target, &payloadJSON, &initID, &tp.InitiatedAt, &tp.ExpiresAt,
				&needsSA, &stateStr, &secID, &secAt); err != nil {
				return err
			}
			tp.Action = twoPersonActionFromDB(actStr)
			tp.NeedsSuperAdmin = needsSA != 0
			tp.State = twoPersonStateFromDB(stateStr)
			tp.Initiator = &v1.MemberRef{MemberId: initID, Name: f.memberName(ctx, initID)}
			if secID != "" {
				tp.Second = &v1.MemberRef{MemberId: secID, Name: f.memberName(ctx, secID)}
			}
			if secAt.Valid {
				tp.SecondAt = proto.Int64(secAt.Int64)
			}
			var pm map[string]any
			if json.Unmarshal([]byte(payloadJSON), &pm) == nil {
				if sum, ok := pm["summary"].(string); ok {
					tp.Summary = sum
				}
			}
			out = append(out, &tp)
		}
		return rows.Err()
	})
	return out, err
}

// ---------- Enum converters ----------

func threadStatusFromDB(s string) v1.ThreadStatus {
	switch strings.ToLower(s) {
	case "running":
		return v1.ThreadStatus_THREAD_STATUS_RUNNING
	case "needs_input":
		return v1.ThreadStatus_THREAD_STATUS_NEEDS_INPUT
	case "waiting":
		return v1.ThreadStatus_THREAD_STATUS_WAITING
	case "interrupted":
		return v1.ThreadStatus_THREAD_STATUS_INTERRUPTED
	case "stopped":
		return v1.ThreadStatus_THREAD_STATUS_STOPPED
	case "done":
		return v1.ThreadStatus_THREAD_STATUS_DONE
	case "archived":
		return v1.ThreadStatus_THREAD_STATUS_ARCHIVED
	default:
		return v1.ThreadStatus_THREAD_STATUS_IDLE
	}
}

func msgKindFromDB(s string) v1.MessageKind {
	switch strings.ToLower(s) {
	case "agent":
		return v1.MessageKind_MESSAGE_KIND_AGENT
	case "comment":
		return v1.MessageKind_MESSAGE_KIND_COMMENT
	case "system":
		return v1.MessageKind_MESSAGE_KIND_SYSTEM
	default:
		return v1.MessageKind_MESSAGE_KIND_PROMPT
	}
}

func msgModeFromDB(s string) v1.MessageMode {
	if strings.EqualFold(s, "steer") {
		return v1.MessageMode_MESSAGE_MODE_STEER
	}
	return v1.MessageMode_MESSAGE_MODE_QUEUE
}

func msgStateFromDB(s string) v1.MessageState {
	switch strings.ToLower(s) {
	case "queued":
		return v1.MessageState_MESSAGE_STATE_QUEUED
	case "in_turn":
		return v1.MessageState_MESSAGE_STATE_IN_TURN
	case "withdrawn":
		return v1.MessageState_MESSAGE_STATE_WITHDRAWN
	case "posted":
		return v1.MessageState_MESSAGE_STATE_POSTED
	default:
		return v1.MessageState_MESSAGE_STATE_ANSWERED
	}
}

func sideEffectStateFromDB(s string) v1.SideEffectState {
	switch strings.ToLower(s) {
	case "planned":
		return v1.SideEffectState_SIDE_EFFECT_STATE_PLANNED
	case "executing":
		return v1.SideEffectState_SIDE_EFFECT_STATE_EXECUTING
	case "confirmed":
		return v1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED
	case "failed":
		return v1.SideEffectState_SIDE_EFFECT_STATE_FAILED
	case "discarded":
		return v1.SideEffectState_SIDE_EFFECT_STATE_DISCARDED
	default:
		return v1.SideEffectState_SIDE_EFFECT_STATE_UNCERTAIN
	}
}

func memberStatusFromDB(s string) v1.MemberStatus {
	switch strings.ToLower(s) {
	case "invited":
		return v1.MemberStatus_MEMBER_STATUS_INVITED
	case "deactivated":
		return v1.MemberStatus_MEMBER_STATUS_DEACTIVATED
	default:
		return v1.MemberStatus_MEMBER_STATUS_ACTIVE
	}
}

func nodeOSFromDB(s string) v1.NodeOs {
	switch strings.ToLower(s) {
	case "windows":
		return v1.NodeOs_NODE_OS_WINDOWS
	case "linux":
		return v1.NodeOs_NODE_OS_LINUX
	default:
		return v1.NodeOs_NODE_OS_MACOS
	}
}

func nodeStateFromDB(s string) v1.NodeState {
	switch strings.ToLower(s) {
	case "pending":
		return v1.NodeState_NODE_STATE_PENDING
	case "registered":
		return v1.NodeState_NODE_STATE_REGISTERED
	case "offline":
		return v1.NodeState_NODE_STATE_OFFLINE
	case "draining":
		return v1.NodeState_NODE_STATE_DRAINING
	case "disabled":
		return v1.NodeState_NODE_STATE_DISABLED
	case "revoked":
		return v1.NodeState_NODE_STATE_REVOKED
	default:
		return v1.NodeState_NODE_STATE_ONLINE
	}
}

func devAccountStatusFromDB(s string) v1.DeveloperAccountStatus {
	switch strings.ToLower(s) {
	case "configured":
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIGURED
	case "confirmed":
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIRMED
	case "failed":
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_FAILED
	default:
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_UNCONFIGURED
	}
}

func handoverKindFromDB(s string) v1.HandoverItemKind {
	switch s {
	case "automation":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_AUTOMATION
	case "approval":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_APPROVAL
	case "signoff":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_SIGNOFF
	case "on_duty_slot":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_ON_DUTY_SLOT
	case "provider_login":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_PROVIDER_LOGIN
	case "wall_pairing":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_WALL_PAIRING
	case "lock":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_LOCK
	case "devinfo_recipient":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_DEVINFO_RECIPIENT
	case "feishu_group":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_FEISHU_GROUP
	case "build_node":
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_BUILD_NODE
	default:
		return v1.HandoverItemKind_HANDOVER_ITEM_KIND_UNSPECIFIED
	}
}

func handoverItemStateFromDB(s string) v1.HandoverItemState {
	switch s {
	case "reassigned":
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_REASSIGNED
	case "closed":
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_CLOSED
	case "waived":
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_WAIVED
	default:
		return v1.HandoverItemState_HANDOVER_ITEM_STATE_TODO
	}
}

func twoPersonActionFromDB(s string) v1.TwoPersonAction {
	switch s {
	case "grant_super_admin":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_GRANT_SUPER_ADMIN
	case "revoke_super_admin":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REVOKE_SUPER_ADMIN
	case "ownership_transfer":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_OWNERSHIP_TRANSFER
	case "signing_maintenance":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_SIGNING_MAINTENANCE
	case "delete_organization":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_DELETE_ORGANIZATION
	case "rotate_hub_age_identity":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_ROTATE_HUB_AGE_IDENTITY
	case "replace_archive_credentials":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REPLACE_ARCHIVE_CREDENTIALS
	case "replace_backup_credentials":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REPLACE_BACKUP_CREDENTIALS
	case "revoke_last_release_manager":
		return v1.TwoPersonAction_TWO_PERSON_ACTION_REVOKE_LAST_RELEASE_MANAGER
	default:
		return v1.TwoPersonAction_TWO_PERSON_ACTION_UNSPECIFIED
	}
}

func twoPersonStateFromDB(s string) v1.TwoPersonState {
	switch s {
	case "confirmed":
		return v1.TwoPersonState_TWO_PERSON_STATE_CONFIRMED
	case "cancelled":
		return v1.TwoPersonState_TWO_PERSON_STATE_CANCELLED
	case "expired":
		return v1.TwoPersonState_TWO_PERSON_STATE_EXPIRED
	case "solo_delayed":
		return v1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED
	case "done":
		return v1.TwoPersonState_TWO_PERSON_STATE_DONE
	case "failed":
		return v1.TwoPersonState_TWO_PERSON_STATE_FAILED
	default:
		return v1.TwoPersonState_TWO_PERSON_STATE_PENDING
	}
}
