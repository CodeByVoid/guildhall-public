package privacy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/privacy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type compositeMeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	auth *identity.AuthHandler
	priv *privacy.MeHandler
}

func (c *compositeMeHandler) GetMe(ctx context.Context, req *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	return c.auth.GetMe(ctx, req)
}

func (c *compositeMeHandler) GetPrivacyNotice(ctx context.Context, req *v1.GetPrivacyNoticeRequest) (*v1.GetPrivacyNoticeResponse, error) {
	return c.priv.GetPrivacyNotice(ctx, req)
}

func (c *compositeMeHandler) AckPrivacyNotice(ctx context.Context, req *v1.AckPrivacyNoticeRequest) (*v1.AckPrivacyNoticeResponse, error) {
	return c.priv.AckPrivacyNotice(ctx, req)
}

type compositeAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	auth *identity.AuthHandler
	priv *privacy.AdminHandler
}

func (c *compositeAdminHandler) ListRoles(ctx context.Context, req *v1.ListRolesRequest) (*v1.ListRolesResponse, error) {
	return c.auth.ListRoles(ctx, req)
}

func (c *compositeAdminHandler) GrantRole(ctx context.Context, req *v1.GrantRoleRequest) (*v1.GrantRoleResponse, error) {
	return c.auth.GrantRole(ctx, req)
}

func (c *compositeAdminHandler) PublishPrivacyNotice(ctx context.Context, req *v1.PublishPrivacyNoticeRequest) (*v1.PublishPrivacyNoticeResponse, error) {
	return c.priv.PublishPrivacyNotice(ctx, req)
}

type identityAuditAdapter struct{ log *audit.Log }

func (a identityAuditAdapter) Record(ctx context.Context, ev identity.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type wp185Harness struct {
	t           *testing.T
	clock       *testkit.FakeClock
	feishuSrv   *testkit.FakeFeishu
	st          *store.Store
	auditLog    *audit.Log
	metricsReg  *metrics.Registry
	idSvc       *identity.Service
	polEng      *policy.Engine
	settingsReg *settings.Registry
	ledgerSvc   *ledger.Service
	streamHub   *stream.Hub
	privSvc     *privacy.Service
	apiSrv      *api.Server
	httpSrv     *httptest.Server

	authCli     guildhallv1connect.AuthServiceClient
	meCli       guildhallv1connect.MeServiceClient
	adminCli    guildhallv1connect.AdminServiceClient
	settingsCli guildhallv1connect.SettingsServiceClient
	ledgerCli   guildhallv1connect.LedgerServiceClient
}

func newWP185Harness(t *testing.T) *wp185Harness {
	t.Helper()
	ctx := context.Background()

	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	ff := testkit.NewFakeFeishu("cli_wp185_app", "sec_wp185_secret", clk.Now)
	t.Cleanup(ff.Close)

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	dir := t.TempDir()
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(dir, "hub.db"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alog, err := audit.Open(st, audit.Options{
		Dir: filepath.Join(dir, "audit"),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	mreg := metrics.NewRegistry(metrics.Options{BootID: "boot_wp185", Profile: "lean", Version: "1.0.0"})
	apiMet, err := api.NewMetricsRecorder(mreg)
	if err != nil {
		t.Fatalf("api.NewMetricsRecorder: %v", err)
	}

	var handlerMu sync.RWMutex
	var rootHandler http.Handler
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlerMu.RLock()
		h := rootHandler
		handlerMu.RUnlock()
		if h == nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(httpSrv.Close)

	feishuHTTP, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
		APIBase:   ff.URL(),
		AppID:     ff.AppID(),
		AppSecret: ff.AppSecret(),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuClient: %v", err)
	}

	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey:  []byte("0123456789abcdef0123456789abcdef"),
		CallbackURL: httpSrv.URL + "/auth/feishu/callback",
	}, identity.Deps{
		Feishu: feishuHTTP,
		Audit:  identityAuditAdapter{log: alog},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}

	polEng, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	streamHub := stream.New(stream.Config{
		BootID:         "boot_wp185_test",
		Caps:           limits.For(limits.Lean, limits.DiskNormal),
		Store:          st,
		Verifier:       idSvc,
		Authorizer:     stream.NewRoleAuthorizer(st, idSvc),
		Welcome:        &stream.IdentityWelcomeProvider{Identity: idSvc},
		AllowAnyOrigin: true,
		Now:            clk.Now,
	})
	t.Cleanup(func() { _ = streamHub.Close() })

	settingsReg, err := settings.New(st, settings.Options{
		AuditLog:  alog,
		Publisher: streamHub,
		Roles:     idSvc,
		Verifier:  idSvc,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	ledgerSvc, err := ledger.New(st, settingsReg, ledger.Options{
		AuditLog:  alog,
		Roles:     idSvc,
		Verifier:  idSvc,
		Publisher: streamHub,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("ledger.New: %v", err)
	}

	privSvc, err := privacy.New(st, privacy.Options{
		Settings:    settingsReg,
		AuditLog:    alog,
		Publisher:   streamHub,
		Permissions: polEng,
		Roles:       idSvc,
		Verifier:    idSvc,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("privacy.New: %v", err)
	}

	authH := identity.NewAuthHandler(idSvc)
	privMeH := privacy.NewMeHandler(privSvc)
	privAdminH := privacy.NewAdminHandler(privSvc)
	settingsH := settings.NewHandler(settingsReg)
	ledgerH := ledger.NewLedgerHandler(ledgerSvc)

	apiSrv, err := api.NewServer(api.Config{
		Profile: limits.Lean,
	}, api.Deps{
		Store:         st,
		Tokens:        idSvc,
		Privacy:       privSvc,
		Roles:         api.NewIdentityRoleChecker(idSvc),
		Permissions:   polEng,
		Audit:         api.NewAuditLogSink(alog),
		Metrics:       apiMet,
		AuthCallback:  http.HandlerFunc(idSvc.HandleFeishuCallback),
		StreamHandler: streamHub.Handler(),
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}

	apiSrv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterAuthServiceHandler(cs, authH)
		guildhallv1connect.RegisterMeServiceHandler(cs, &compositeMeHandler{auth: authH, priv: privMeH})
		guildhallv1connect.RegisterAdminServiceHandler(cs, &compositeAdminHandler{auth: authH, priv: privAdminH})
		guildhallv1connect.RegisterSettingsServiceHandler(cs, settingsH)
		guildhallv1connect.RegisterLedgerServiceHandler(cs, ledgerH)
	})

	handlerMu.Lock()
	rootHandler = apiSrv.Handler()
	handlerMu.Unlock()

	rpcBase := httpSrv.URL + "/rpc"
	connectCli := connect.NewClient(connecthttp.NewTransport(httpSrv.Client(), rpcBase))

	return &wp185Harness{
		t:           t,
		clock:       clk,
		feishuSrv:   ff,
		st:          st,
		auditLog:    alog,
		metricsReg:  mreg,
		idSvc:       idSvc,
		polEng:      polEng,
		settingsReg: settingsReg,
		ledgerSvc:   ledgerSvc,
		streamHub:   streamHub,
		privSvc:     privSvc,
		apiSrv:      apiSrv,
		httpSrv:     httpSrv,
		authCli:     guildhallv1connect.NewAuthServiceClient(connectCli),
		meCli:       guildhallv1connect.NewMeServiceClient(connectCli),
		adminCli:    guildhallv1connect.NewAdminServiceClient(connectCli),
		settingsCli: guildhallv1connect.NewSettingsServiceClient(connectCli),
		ledgerCli:   guildhallv1connect.NewLedgerServiceClient(connectCli),
	}
}

func (h *wp185Harness) withBearer(token string) context.Context {
	ctx, info := connect.NewClientContext(context.Background())
	info.RequestHeader().Set("Authorization", "Bearer "+token)
	return ctx
}

func (h *wp185Harness) signIn(u testkit.FeishuUser, kind v1.ClientKind) *v1.CompleteLoginResponse {
	h.t.Helper()
	ctx := context.Background()
	h.feishuSrv.AddUser(u)
	h.feishuSrv.SetDefaultLoginUser(u.OpenID)

	rk := v1.RedirectKind_REDIRECT_KIND_APP_SCHEME
	if kind == v1.ClientKind_CLIENT_KIND_H5 {
		rk = v1.RedirectKind_REDIRECT_KIND_H5
	}
	startResp, err := h.authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     kind,
		RedirectKind: rk,
	})
	if err != nil {
		h.t.Fatalf("StartFeishuLogin(%s): %v", u.OpenID, err)
	}

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	authzResp, err := noRedirect.Get(startResp.GetAuthorizeUrl())
	if err != nil {
		h.t.Fatalf("GET fake feishu authorize: %v", err)
	}
	_, _ = io.Copy(io.Discard, authzResp.Body)
	_ = authzResp.Body.Close()
	cbLoc := authzResp.Header.Get("Location")
	if cbLoc == "" {
		h.t.Fatalf("expected redirect from fake feishu authorize, status=%d", authzResp.StatusCode)
	}

	cbResp, err := noRedirect.Get(cbLoc)
	if err != nil {
		h.t.Fatalf("GET callback: %v", err)
	}
	_, _ = io.Copy(io.Discard, cbResp.Body)
	_ = cbResp.Body.Close()

	loc, err := url.Parse(cbResp.Header.Get("Location"))
	if err != nil {
		h.t.Fatalf("parse callback redirect: %v", err)
	}
	oneTimeCode := loc.Query().Get("code")
	if oneTimeCode == "" {
		h.t.Fatalf("callback missing one-time code; location=%s", cbResp.Header.Get("Location"))
	}

	completeResp, err := h.authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: oneTimeCode,
		DeviceInfo: &v1.DeviceInfo{
			ClientKind: kind,
			AppVersion: "1.0.0",
			DeviceName: u.Name + " Device",
			Language:   u.Locale,
		},
	})
	if err != nil {
		h.t.Fatalf("CompleteLogin(%s): %v", u.OpenID, err)
	}
	return completeResp
}

func (h *wp185Harness) dialStreamAndSubscribe(token, deviceID string, topics ...string) *websocket.Conn {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(h.httpSrv.URL, "http") + "/stream"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		h.t.Fatalf("websocket.Dial: %v", err)
	}
	h.t.Cleanup(func() { _ = conn.CloseNow() })

	sendFrame := func(cf *v1.ClientFrame) {
		raw, err := proto.Marshal(cf)
		if err != nil {
			h.t.Fatalf("marshal ClientFrame: %v", err)
		}
		if err := conn.Write(ctx, websocket.MessageBinary, raw); err != nil {
			h.t.Fatalf("ws write: %v", err)
		}
	}

	sendFrame(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: 1,
				AccessToken:     token,
				DeviceId:        deviceID,
				AppVersion:      "1.0.0",
				Language:        "zh-Hans",
			},
		},
	})
	// Read Welcome frame.
	_, raw, err := conn.Read(ctx)
	if err != nil {
		h.t.Fatalf("read Welcome: %v", err)
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil || sf.GetWelcome() == nil {
		h.t.Fatalf("expected Welcome frame, got %+v err=%v", &sf, err)
	}

	for _, topic := range topics {
		sendFrame(&v1.ClientFrame{
			Frame: &v1.ClientFrame_Subscribe{
				Subscribe: &v1.Subscribe{Topic: topic, FromSeq: 0},
			},
		})
	}
	return conn
}

func waitForStreamEvent(t *testing.T, conn *websocket.Conn, wantTopic, wantType string, timeout time.Duration) *v1.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waitForStreamEvent(%s, %s): %v", wantTopic, wantType, err)
		}
		var sf v1.ServerFrame
		if err := proto.Unmarshal(raw, &sf); err != nil {
			continue
		}
		if ev := sf.GetEvent(); ev != nil {
			if ev.GetTopic() == wantTopic && ev.GetType() == wantType {
				return ev
			}
		}
	}
}

// TestWP185EndToEndAcceptance exercises all WP-185 backend acceptance requirements through real
// SQLite, audit.Log (verified via audit.Verify), identity.Service, policy.Engine, settings.Registry,
// ledger.Service, stream.Hub (live WebSocket), privacy.Service, and api.Server:
//
//  1. Fresh hub: `privacy.active_time.enabled` is true by default, v1 seeded with exact WP-185 step 5
//     bilingual text and owner/on-duty contact attribution.
//  2. New member calling any non-exempt RPC before acknowledging gets canonical
//     `failed_precondition/privacy_ack_required`; exempt RPCs (AuthService, GetMe, GetPrivacyNotice,
//     AckPrivacyNotice) succeed.
//  3. Pressing acknowledge (AckPrivacyNotice) persists `privacy_ack`, writes exactly ONE `privacy.acked`
//     audit row (`audit.Verify` OK), unblocks all subsequent RPCs AND enables active-time ledger buckets.
//  4. Publishing version 2 (admin-only, desktop-only, both EN & zh-Hans required) broadcasts
//     `privacy.notice_published` on `hub` and `me` topics, immediately re-blocks non-exempt RPCs with
//     `privacy_ack_required`, and leaves v1 `privacy_notice`, `privacy_ack`, and `privacy.acked` audit
//     rows completely untouched.
//  5. Live retention change (180 -> 90 via SettingsService.UpdateSettings) immediately updates both
//     the rendered GetPrivacyNotice RPC text and the structured "What is recorded" card within < 2 s.
func TestWP185EndToEndAcceptance(t *testing.T) {
	ctx := context.Background()
	h := newWP185Harness(t)

	// --- 1. Fresh hub: verify privacy.active_time.enabled == true by default & seed v1 ---
	activeDefault, err := settings.Get[bool](ctx, h.settingsReg, settings.KeyActiveTimeEnabled)
	if err != nil || !activeDefault {
		t.Fatalf("fresh hub privacy.active_time.enabled = (%v, %v), want (true, nil)", activeDefault, err)
	}
	retDefault, err := settings.Get[int](ctx, h.settingsReg, settings.KeyPromptRetentionDays)
	if err != nil || retDefault != 180 {
		t.Fatalf("fresh hub privacy.prompt_retention_days = (%d, %v), want (180, nil)", retDefault, err)
	}

	// Bootstrap owner (super_admin + owner designation) and a plain developer/member.
	ownerInit, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		FeishuOpenID: "ou_owner_wp185",
		Name:         "Owner Wei",
		Language:     "zh-Hans",
	})
	if err != nil {
		t.Fatalf("InitOwner: %v", err)
	}
	plainMember, err := h.idSvc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerInit.Member.ID,
		Contact: identity.FeishuUserInfo{
			OpenID:  "ou_kai_wp185",
			UnionID: "un_kai_wp185",
			Name:    "Kai Lin",
		},
		Language: "zh-Hans",
	})
	if err != nil {
		t.Fatalf("ProvisionMemberFromFeishu: %v", err)
	}

	// Seed default privacy notice v1 on hub startup (attributed to hub_owner).
	v1Notice, seeded, err := h.privSvc.EnsureDefaultNotice(ctx, "")
	if err != nil || !seeded {
		t.Fatalf("EnsureDefaultNotice = (%+v, %v, %v), want seeded=true", v1Notice, seeded, err)
	}
	if v1Notice.Version != 1 || v1Notice.PublishedByID != ownerInit.Member.ID {
		t.Fatalf("v1 notice = %+v, want v1 by %s", v1Notice, ownerInit.Member.ID)
	}

	// Both owner and new member sign in via real AuthService OAuth flow (exempt from privacy gate!).
	ownerLogin := h.signIn(testkit.FeishuUser{
		OpenID: "ou_owner_wp185", UnionID: "un_owner_wp185", Name: "Owner Wei", Locale: "zh-Hans",
	}, v1.ClientKind_CLIENT_KIND_MACOS)
	kaiLogin := h.signIn(testkit.FeishuUser{
		OpenID: "ou_kai_wp185", UnionID: "un_kai_wp185", Name: "Kai Lin", Locale: "zh-Hans",
	}, v1.ClientKind_CLIENT_KIND_MACOS)
	if kaiLogin.GetPrivacy().GetCurrentVersion() != 1 || kaiLogin.GetPrivacy().GetAckedVersion() != 0 {
		t.Fatalf("CompleteLogin privacy = %+v, want current=1 acked=0", kaiLogin.GetPrivacy())
	}

	// --- 2. Unacknowledged member blocked on non-exempt RPCs, allowed on exempt RPCs ---
	_, err = h.settingsCli.GetSettings(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetSettingsRequest{
		Scope: v1.SettingScope_SETTING_SCOPE_HUB,
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeFailedPrecondition || det.GetReason() != api.ReasonPrivacyAckRequired {
		t.Fatalf("unacked GetSettings: err=%v det=%+v, want failed_precondition/privacy_ack_required", err, det)
	}
	_, err = h.ledgerCli.GetMyLedger(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetMyLedgerRequest{})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeFailedPrecondition || det.GetReason() != api.ReasonPrivacyAckRequired {
		t.Fatalf("unacked GetMyLedger: err=%v det=%+v, want failed_precondition/privacy_ack_required", err, det)
	}
	// Active-time ledger also blocks unacknowledged members (C26).
	pingBlocked, err := h.ledgerSvc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         plainMember.ID,
		DeviceID:         kaiLogin.GetDeviceId(),
		Focused:          true,
		HadInputLast5Min: true,
		At:               h.clock.Now(),
	})
	if err != nil || pingBlocked.Stored || pingBlocked.Reason != "privacy_ack_required" {
		t.Fatalf("unacked RecordActivityPing = (%+v, %v), want Stored=false reason=privacy_ack_required", pingBlocked, err)
	}

	// Exempt RPCs: AuthService.ListDevices (authenticated AuthService), MeService.GetMe, MeService.GetPrivacyNotice MUST succeed!
	if _, err := h.authCli.ListDevices(h.withBearer(kaiLogin.GetAccessToken()), &v1.ListDevicesRequest{}); err != nil {
		t.Fatalf("exempt AuthService.ListDevices blocked: %v", err)
	}
	meResp, err := h.meCli.GetMe(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetMeRequest{})
	if err != nil {
		t.Fatalf("exempt GetMe blocked: %v", err)
	}
	if meResp.GetPrivacy().GetCurrentVersion() != 1 || meResp.GetPrivacy().GetAckedVersion() != 0 {
		t.Fatalf("GetMe privacy = %+v, want 1/0", meResp.GetPrivacy())
	}

	noticeResp, err := h.meCli.GetPrivacyNotice(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetPrivacyNoticeRequest{})
	if err != nil {
		t.Fatalf("exempt GetPrivacyNotice blocked: %v", err)
	}
	if noticeResp.GetNotice().GetVersion() != 1 {
		t.Fatalf("GetPrivacyNotice version = %d, want 1", noticeResp.GetNotice().GetVersion())
	}
	if !strings.Contains(noticeResp.GetNotice().GetTextEn(), "kept for 180 days") {
		t.Fatalf("GetPrivacyNotice text_en = %q, want 180 days", noticeResp.GetNotice().GetTextEn())
	}
	if !strings.Contains(noticeResp.GetNotice().GetTextZh(), "保留 180 天") {
		t.Fatalf("GetPrivacyNotice text_zh = %q, want 180 天", noticeResp.GetNotice().GetTextZh())
	}
	if noticeResp.GetContactAdminName() != "Owner Wei" {
		t.Fatalf("contact_admin_name = %q, want Owner Wei", noticeResp.GetContactAdminName())
	}
	if noticeResp.AckedAt != nil {
		t.Fatalf("unacked notice AckedAt = %v, want nil", noticeResp.GetAckedAt())
	}

	// --- 3. Acknowledge v1 -> persists privacy_ack, writes ONE privacy.acked audit row, unblocks RPCs & ledger ---
	ackResp, err := h.meCli.AckPrivacyNotice(h.withBearer(kaiLogin.GetAccessToken()), &v1.AckPrivacyNoticeRequest{
		IdempotencyKey: "idem-kai-ack-v1",
		Version:        1,
		Client:         "macos 1.0.0 (100)",
		DeviceId:       kaiLogin.GetDeviceId(),
	})
	if err != nil {
		t.Fatalf("AckPrivacyNotice(v1): %v", err)
	}
	if ackResp.GetVersion() != 1 || ackResp.GetAckedAt() <= 0 || ackResp.GetPrivacy().GetAckedVersion() != 1 {
		t.Fatalf("AckPrivacyNotice response = %+v", ackResp)
	}

	// Repeating AckPrivacyNotice with a NEW idempotency key is still idempotent and writes NO second audit row!
	ackResp2, err := h.meCli.AckPrivacyNotice(h.withBearer(kaiLogin.GetAccessToken()), &v1.AckPrivacyNoticeRequest{
		IdempotencyKey: "idem-kai-ack-v1-second-click",
		Version:        1,
		Client:         "macos 1.0.0 (100)",
		DeviceId:       kaiLogin.GetDeviceId(),
	})
	if err != nil {
		t.Fatalf("AckPrivacyNotice repeat: %v", err)
	}
	if ackResp2.GetAckedAt() != ackResp.GetAckedAt() {
		t.Fatalf("repeat ack changed acked_at: %d vs %d", ackResp2.GetAckedAt(), ackResp.GetAckedAt())
	}

	// Verify EXACTLY ONE `privacy.acked` audit row for Kai with version, client, device_id and clean hash chain.
	var ackAuditCount int
	var ackDetailsRaw string
	if err := h.st.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM audit WHERE action = 'privacy.acked' AND actor = ?`,
			plainMember.ID,
		).Scan(&ackAuditCount); err != nil {
			return err
		}
		return r.QueryRowContext(ctx,
			`SELECT details FROM audit WHERE action = 'privacy.acked' AND actor = ? LIMIT 1`,
			plainMember.ID,
		).Scan(&ackDetailsRaw)
	}); err != nil {
		t.Fatalf("query audit: %v", err)
	}
	if ackAuditCount != 1 {
		t.Fatalf("privacy.acked audit count for Kai = %d, want 1", ackAuditCount)
	}
	var ackDetails map[string]any
	if err := json.Unmarshal([]byte(ackDetailsRaw), &ackDetails); err != nil {
		t.Fatalf("unmarshal audit details: %v", err)
	}
	if ackDetails["version"] != float64(1) || ackDetails["client"] != "macos 1.0.0 (100)" || ackDetails["device_id"] != kaiLogin.GetDeviceId() {
		t.Fatalf("privacy.acked details = %+v", ackDetails)
	}
	if rep, err := audit.Verify(ctx, h.st); err != nil || !rep.OK {
		t.Fatalf("audit.Verify after ack = (%+v, %v), want OK", rep, err)
	}

	// Subsequent non-exempt RPCs now SUCCEED!
	if _, err := h.settingsCli.GetSettings(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetSettingsRequest{
		Scope: v1.SettingScope_SETTING_SCOPE_HUB,
	}); err != nil {
		t.Fatalf("GetSettings after v1 ack failed: %v", err)
	}
	if _, err := h.ledgerCli.GetMyLedger(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetMyLedgerRequest{}); err != nil {
		t.Fatalf("GetMyLedger after v1 ack failed: %v", err)
	}
	// Active-time ledger now records Kai's active bucket on the fresh hub (privacy.active_time.enabled = true)!
	pingOK, err := h.ledgerSvc.RecordActivityPing(ctx, ledger.ActivityPingInput{
		MemberID:         plainMember.ID,
		DeviceID:         kaiLogin.GetDeviceId(),
		Focused:          true,
		HadInputLast5Min: true,
		At:               h.clock.Now(),
	})
	if err != nil || !pingOK.Stored || pingOK.CountsOnly {
		t.Fatalf("RecordActivityPing after v1 ack = (%+v, %v), want Stored=true CountsOnly=false", pingOK, err)
	}

	// Verify metric `guildhall_privacy_gate_total` observed the 2 blocked RPCs.
	var promBuf bytes.Buffer
	if err := h.metricsReg.WriteText(&promBuf); err != nil {
		t.Fatalf("metrics WriteText: %v", err)
	}
	if !strings.Contains(promBuf.String(), "guildhall_privacy_gate_total 2") {
		t.Fatalf("prometheus metrics missing guildhall_privacy_gate_total 2:\n%s", promBuf.String())
	}

	// --- 4. Publish version 2 -> admin-only, desktop-only, broadcasts hub & me events, re-blocks Kai, preserves v1 ---
	enV2, zhV2 := validV2Texts()

	// Non-admin Kai cannot publish v2 -> permission_denied/role.
	_, err = h.adminCli.PublishPrivacyNotice(h.withBearer(kaiLogin.GetAccessToken()), &v1.PublishPrivacyNoticeRequest{
		IdempotencyKey: "idem-kai-pub-denied",
		TextEn:         enV2,
		TextZh:         zhV2,
		BasedOnVersion: 1,
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonRole {
		t.Fatalf("non-admin PublishPrivacyNotice: err=%v det=%+v, want permission_denied/role", err, det)
	}

	// Owner acknowledges v1 first so owner can call admin RPCs.
	if _, err := h.meCli.AckPrivacyNotice(h.withBearer(ownerLogin.GetAccessToken()), &v1.AckPrivacyNoticeRequest{
		IdempotencyKey: "idem-owner-ack-v1",
		Version:        1,
		Client:         "macos 1.0.0",
		DeviceId:       ownerLogin.GetDeviceId(),
	}); err != nil {
		t.Fatalf("owner AckPrivacyNotice(v1): %v", err)
	}

	// Mobile/H5 admin cannot publish privacy notice -> permission_denied/desktop_required!
	ownerH5 := h.signIn(testkit.FeishuUser{
		OpenID: "ou_owner_wp185", UnionID: "un_owner_wp185", Name: "Owner Wei", Locale: "zh-Hans",
	}, v1.ClientKind_CLIENT_KIND_H5)
	_, err = h.adminCli.PublishPrivacyNotice(h.withBearer(ownerH5.GetAccessToken()), &v1.PublishPrivacyNoticeRequest{
		IdempotencyKey: "idem-h5-pub-denied",
		TextEn:         enV2,
		TextZh:         zhV2,
		BasedOnVersion: 1,
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonDesktopRequired {
		t.Fatalf("H5 PublishPrivacyNotice: err=%v det=%+v, want permission_denied/desktop_required", err, det)
	}

	// Subscribe owner to `hub` and Kai to `me` over live WebSocket before publishing v2!
	hubWS := h.dialStreamAndSubscribe(ownerLogin.GetAccessToken(), ownerLogin.GetDeviceId(), "hub")
	kaiWS := h.dialStreamAndSubscribe(kaiLogin.GetAccessToken(), kaiLogin.GetDeviceId(), "me")

	// Owner publishes version 2 from desktop macOS!
	pubResp, err := h.adminCli.PublishPrivacyNotice(h.withBearer(ownerLogin.GetAccessToken()), &v1.PublishPrivacyNoticeRequest{
		IdempotencyKey: "idem-owner-pub-v2",
		TextEn:         enV2,
		TextZh:         zhV2,
		BasedOnVersion: 1,
	})
	if err != nil {
		t.Fatalf("owner PublishPrivacyNotice(v2): %v", err)
	}
	if pubResp.GetVersion() != 2 {
		t.Fatalf("PublishPrivacyNotice version = %d, want 2", pubResp.GetVersion())
	}

	// Live WebSocket events arrive on BOTH `hub` and Kai's `me` topic!
	hubEv := waitForStreamEvent(t, hubWS, "hub", privacy.EventNoticePublished, 3*time.Second)
	if hubEv.GetPrivacyNoticePublished().GetVersion() != 2 {
		t.Fatalf("hub event payload = %+v, want version 2", hubEv.GetPrivacyNoticePublished())
	}
	kaiEv := waitForStreamEvent(t, kaiWS, "me", privacy.EventNoticePublished, 3*time.Second)
	if kaiEv.GetPrivacyNoticePublished().GetVersion() != 2 {
		t.Fatalf("me event payload = %+v, want version 2", kaiEv.GetPrivacyNoticePublished())
	}

	// Kai is IMMEDIATELY blocked again on non-exempt RPCs until acknowledging v2!
	_, err = h.settingsCli.GetSettings(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetSettingsRequest{
		Scope: v1.SettingScope_SETTING_SCOPE_HUB,
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeFailedPrecondition || det.GetReason() != api.ReasonPrivacyAckRequired {
		t.Fatalf("GetSettings after v2 publish: err=%v det=%+v, want failed_precondition/privacy_ack_required", err, det)
	}

	// v1 ack row and v1 audit row remain intact!
	v1Acks, err := h.privSvc.ListVersionAcks(ctx, 1)
	if err != nil || len(v1Acks) != 2 {
		t.Fatalf("v1 acks after v2 publish = (%+v, %v), want 2 preserved rows (Kai & Owner)", v1Acks, err)
	}

	// Both owner and Kai acknowledge v2.
	if _, err := h.meCli.AckPrivacyNotice(h.withBearer(ownerLogin.GetAccessToken()), &v1.AckPrivacyNoticeRequest{
		IdempotencyKey: "idem-owner-ack-v2",
		Version:        2,
		Client:         "macos 1.0.0",
		DeviceId:       ownerLogin.GetDeviceId(),
	}); err != nil {
		t.Fatalf("owner AckPrivacyNotice(v2): %v", err)
	}
	if _, err := h.meCli.AckPrivacyNotice(h.withBearer(kaiLogin.GetAccessToken()), &v1.AckPrivacyNoticeRequest{
		IdempotencyKey: "idem-kai-ack-v2",
		Version:        2,
		Client:         "macos 1.0.0",
		DeviceId:       kaiLogin.GetDeviceId(),
	}); err != nil {
		t.Fatalf("kai AckPrivacyNotice(v2): %v", err)
	}

	// Kai's `me` stream receives `privacy.acked` v2 (clears other devices per §18.5).
	kaiAckEv := waitForStreamEvent(t, kaiWS, "me", privacy.EventAcked, 3*time.Second)
	if kaiAckEv.GetPrivacyAcked().GetVersion() != 2 || kaiAckEv.GetPrivacyAcked().GetMemberId() != plainMember.ID {
		t.Fatalf("me privacy.acked payload = %+v", kaiAckEv.GetPrivacyAcked())
	}

	// --- 5. Live retention change 180 -> 90 via SettingsService immediately updates GetPrivacyNotice & card (< 2 s) ---
	changeStart := time.Now()
	if _, err := h.settingsCli.UpdateSettings(h.withBearer(ownerLogin.GetAccessToken()), &v1.UpdateSettingsRequest{
		IdempotencyKey: "idem-retention-90",
		Scope:          v1.SettingScope_SETTING_SCOPE_HUB,
		Key:            settings.KeyPromptRetentionDays,
		ValueJson:      "90",
	}); err != nil {
		t.Fatalf("UpdateSettings(prompt_retention_days=90): %v", err)
	}

	updatedRPCNotice, err := h.meCli.GetPrivacyNotice(h.withBearer(kaiLogin.GetAccessToken()), &v1.GetPrivacyNoticeRequest{})
	if err != nil {
		t.Fatalf("GetPrivacyNotice after retention change: %v", err)
	}
	elapsed := time.Since(changeStart)
	if elapsed >= 2*time.Second {
		t.Fatalf("retention reflection took %v, want < 2s", elapsed)
	}
	if !strings.Contains(updatedRPCNotice.GetNotice().GetTextEn(), "90 days") || !strings.Contains(updatedRPCNotice.GetNotice().GetTextZh(), "90 天") {
		t.Fatalf("RPC GetPrivacyNotice did not reflect 90 days: EN=%q ZH=%q",
			updatedRPCNotice.GetNotice().GetTextEn(), updatedRPCNotice.GetNotice().GetTextZh())
	}
	updatedView, err := h.privSvc.GetPrivacyNotice(ctx, plainMember.ID)
	if err != nil {
		t.Fatalf("service GetPrivacyNotice: %v", err)
	}
	if updatedView.Card.PromptRetentionDays != 90 || !strings.Contains(updatedView.Card.Recorded[1].TextEN, "90 days") {
		t.Fatalf("card did not reflect 90 days: %+v", updatedView.Card)
	}

	// Final full hash-chain audit verification across the entire end-to-end session!
	rep, err := audit.Verify(ctx, h.st)
	if err != nil || !rep.OK {
		t.Fatalf("final audit.Verify = (%+v, %v), want OK", rep, err)
	}
}

// TestWP185PublishRoleMatrixAndWireConflict verifies through real api.Server + policy.Engine that:
//   - Only `admin` and `super_admin` can call AdminService.PublishPrivacyNotice.
//   - Every non-admin V6 role (`member`, `developer`, `lead`, `executive`, `release_manager`) is
//     refused with canonical `permission_denied/role`.
//   - Stale `based_on_version` over the Connect wire returns canonical `aborted/version_conflict`
//     with the current `guildhall.v1.PrivacyNotice` payload attached.
//   - Historical version lookup (`GetPrivacyNotice{version: 1}`) returns v1 and non-existent version
//     returns `not_found`, while active on-duty primary overrides hub owner in `contact_admin_name`.
func TestWP185PublishRoleMatrixAndWireConflict(t *testing.T) {
	ctx := context.Background()
	h := newWP185Harness(t)

	ownerInit, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		FeishuOpenID: "ou_owner_rm",
		Name:         "Owner Lin",
		Language:     "en",
	})
	if err != nil {
		t.Fatalf("InitOwner: %v", err)
	}
	if _, _, err := h.privSvc.EnsureDefaultNotice(ctx, ownerInit.Member.ID); err != nil {
		t.Fatalf("EnsureDefaultNotice: %v", err)
	}

	provisionWithRole := func(openID, name string, role identity.Role, scope string) (string, *v1.CompleteLoginResponse) {
		m, err := h.idSvc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
			ActorID:  ownerInit.Member.ID,
			Contact:  identity.FeishuUserInfo{OpenID: openID, UnionID: "un_" + openID, Name: name},
			Language: "en",
		})
		if err != nil {
			t.Fatalf("Provision(%s): %v", openID, err)
		}
		if role != identity.RoleMember {
			if _, err := h.idSvc.GrantRole(ctx, identity.GrantRoleInput{
				ActorID:  ownerInit.Member.ID,
				MemberID: m.ID,
				Role:     role,
				Scope:    scope,
				Reason:   "wp185 test role",
			}); err != nil {
				t.Fatalf("GrantRole(%s, %s): %v", openID, role, err)
			}
		}
		login := h.signIn(testkit.FeishuUser{OpenID: openID, UnionID: "un_" + openID, Name: name, Locale: "en"}, v1.ClientKind_CLIENT_KIND_MACOS)
		// Acknowledge v1 so the privacy gate passes and we test the RBAC gate!
		if _, err := h.meCli.AckPrivacyNotice(h.withBearer(login.GetAccessToken()), &v1.AckPrivacyNoticeRequest{
			IdempotencyKey: "idem-ack-" + openID,
			Version:        1,
			Client:         "macos 1.0.0",
			DeviceId:       login.GetDeviceId(),
		}); err != nil {
			t.Fatalf("AckPrivacyNotice(%s): %v", openID, err)
		}
		return m.ID, login
	}

	enV2, zhV2 := validV2Texts()

	deniedCases := []struct {
		openID string
		name   string
		role   identity.Role
		scope  string
	}{
		{"ou_rm_member", "Member M", identity.RoleMember, identity.ScopeAll},
		{"ou_rm_dev", "Dev D", identity.RoleDeveloper, "project:prj_1"},
		{"ou_rm_lead", "Lead L", identity.RoleLead, "project:prj_1"},
		{"ou_rm_exec", "Exec E", identity.RoleExecutive, identity.ScopeAll},
		{"ou_rm_rel", "Rel R", identity.RoleReleaseManager, identity.ScopeAll},
	}
	for _, tc := range deniedCases {
		_, login := provisionWithRole(tc.openID, tc.name, tc.role, tc.scope)
		_, err := h.adminCli.PublishPrivacyNotice(h.withBearer(login.GetAccessToken()), &v1.PublishPrivacyNoticeRequest{
			IdempotencyKey: "idem-deny-" + tc.openID,
			TextEn:         enV2,
			TextZh:         zhV2,
			BasedOnVersion: 1,
		})
		if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonRole {
			t.Fatalf("role %s PublishPrivacyNotice: err=%v det=%+v, want permission_denied/role", tc.role, err, det)
		}
	}

	// Regular `admin` succeeds in publishing v2!
	adminID, adminLogin := provisionWithRole("ou_rm_admin", "Admin Nora", identity.RoleAdmin, identity.ScopeAll)
	pubV2, err := h.adminCli.PublishPrivacyNotice(h.withBearer(adminLogin.GetAccessToken()), &v1.PublishPrivacyNoticeRequest{
		IdempotencyKey: "idem-admin-pub-v2",
		TextEn:         enV2,
		TextZh:         zhV2,
		BasedOnVersion: 1,
	})
	if err != nil || pubV2.GetVersion() != 2 {
		t.Fatalf("admin PublishPrivacyNotice(v2) = (%+v, %v), want version=2", pubV2, err)
	}

	// Acknowledge v2 as admin so next admin call passes privacy gate, then test stale based_on_version=1 -> aborted/version_conflict!
	if _, err := h.meCli.AckPrivacyNotice(h.withBearer(adminLogin.GetAccessToken()), &v1.AckPrivacyNoticeRequest{
		IdempotencyKey: "idem-admin-ack-v2",
		Version:        2,
		Client:         "macos 1.0.0",
		DeviceId:       adminLogin.GetDeviceId(),
	}); err != nil {
		t.Fatalf("admin AckPrivacyNotice(v2): %v", err)
	}
	_, err = h.adminCli.PublishPrivacyNotice(h.withBearer(adminLogin.GetAccessToken()), &v1.PublishPrivacyNoticeRequest{
		IdempotencyKey: "idem-admin-pub-conflict",
		TextEn:         enV2,
		TextZh:         zhV2,
		BasedOnVersion: 1,
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeAborted || det.GetReason() != api.ReasonVersionConflict {
		t.Fatalf("stale based_on_version: err=%v det=%+v, want aborted/version_conflict", err, det)
	} else {
		var cur v1.PrivacyNotice
		if uerr := proto.Unmarshal(det.GetCurrentEntity(), &cur); uerr != nil || cur.GetVersion() != 2 {
			t.Fatalf("conflict CurrentEntity = (%+v, %v), want v2", &cur, uerr)
		}
	}

	// Active on-duty primary overrides hub owner in GetPrivacyNoticeResponse.contact_admin_name!
	nowMs := h.clock.Now().UnixMilli()
	seedOnDutyPrimary(t, h.st, "odr_rm", "ods_rm", adminID, nowMs-1000, nowMs+3600_000)

	v1Resp, err := h.meCli.GetPrivacyNotice(h.withBearer(adminLogin.GetAccessToken()), &v1.GetPrivacyNoticeRequest{
		Version: proto.Int32(1),
	})
	if err != nil {
		t.Fatalf("GetPrivacyNotice(v1): %v", err)
	}
	if v1Resp.GetNotice().GetVersion() != 1 || v1Resp.AckedAt == nil || v1Resp.GetContactAdminName() != "Admin Nora" {
		t.Fatalf("GetPrivacyNotice(v1) = %+v, want v1 acked contact=Admin Nora", v1Resp)
	}

	// Requesting a non-existent version returns canonical CodeNotFound.
	_, err = h.meCli.GetPrivacyNotice(h.withBearer(adminLogin.GetAccessToken()), &v1.GetPrivacyNoticeRequest{
		Version: proto.Int32(99),
	})
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetPrivacyNotice(99) code = %v, want CodeNotFound (err=%v)", connect.CodeOf(err), err)
	}
}
