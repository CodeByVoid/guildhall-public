package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/recovery"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type stubAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	roles api.RoleChecker
}

func (h *stubAdminHandler) KillSwitch(ctx context.Context, req *v1.KillSwitchRequest) (*v1.KillSwitchResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	return &v1.KillSwitchResponse{Status: &v1.KillSwitchStatus{On: req.GetOn(), Scope: req.GetScope()}}, nil
}

func (h *stubAdminHandler) UpdateWall(ctx context.Context, req *v1.UpdateWallRequest) (*v1.UpdateWallResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	return &v1.UpdateWallResponse{Wall: &v1.WallDevice{Id: req.GetWallId(), Name: req.GetName()}}, nil
}

func (h *stubAdminHandler) ConfirmTwoPersonAction(ctx context.Context, _ *v1.ConfirmTwoPersonActionRequest) (*v1.ConfirmTwoPersonActionResponse, error) {
	return &v1.ConfirmTwoPersonActionResponse{}, nil
}

type stubSettingsHandler struct {
	guildhallv1connect.UnimplementedSettingsServiceHandler
}

func (h *stubSettingsHandler) UpdateSettings(_ context.Context, req *v1.UpdateSettingsRequest) (*v1.UpdateSettingsResponse, error) {
	return &v1.UpdateSettingsResponse{Setting: &v1.Setting{Key: req.GetKey(), Scope: req.GetScope()}}, nil
}

type stubMeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	auth *identity.AuthHandler
}

func (h *stubMeHandler) GetMe(ctx context.Context, req *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	return h.auth.GetMe(ctx, req)
}

func (h *stubMeHandler) GetPrivacyNotice(_ context.Context, _ *v1.GetPrivacyNoticeRequest) (*v1.GetPrivacyNoticeResponse, error) {
	return &v1.GetPrivacyNoticeResponse{Notice: &v1.PrivacyNotice{Version: 1, TextEn: "notice"}}, nil
}

func (h *stubMeHandler) AckPrivacyNotice(_ context.Context, req *v1.AckPrivacyNoticeRequest) (*v1.AckPrivacyNoticeResponse, error) {
	return &v1.AckPrivacyNoticeResponse{AckedAt: 1000}, nil
}

type stubWallHandler struct {
	guildhallv1connect.UnimplementedWallServiceHandler
}

func (h *stubWallHandler) GetSnapshot(ctx context.Context, _ *v1.WallServiceGetSnapshotRequest) (*v1.WallServiceGetSnapshotResponse, error) {
	ws, ok := api.WallSessionFromContext(ctx)
	if !ok {
		return nil, api.ErrUnauthenticated(api.ReasonTokenExpired, "missing wall session")
	}
	return &v1.WallServiceGetSnapshotResponse{
		Snapshot: &v1.WallSnapshot{Scope: ws.Scope},
	}, nil
}

type fakeWallVerifier struct {
	tokens map[string]api.WallSession
}

func (f *fakeWallVerifier) VerifyWallToken(_ context.Context, raw string) (api.WallSession, error) {
	if s, ok := f.tokens[raw]; ok {
		return s, nil
	}
	return api.WallSession{}, api.ErrUnauthenticated(api.ReasonTokenExpired, "invalid wall token")
}

type fakePrivacyGate struct {
	needs map[string]bool
}

func (f *fakePrivacyGate) NeedsPrivacyAck(_ context.Context, memberID string) (bool, error) {
	return f.needs[memberID], nil
}

type fakeRoleChecker struct {
	roles map[string]map[string]map[identity.Role]bool // member -> scope -> role -> true
}

func (f *fakeRoleChecker) HasRole(_ context.Context, memberID string, role identity.Role, scope string) (bool, error) {
	if m := f.roles[memberID]; m != nil {
		if m[identity.ScopeAll][role] || m[scope][role] {
			return true, nil
		}
	}
	return false, nil
}

type fakePermChecker struct {
	allowed map[string]bool
}

func (f *fakePermChecker) Allow(_ context.Context, memberID, permission, scope string) (bool, error) {
	return f.allowed[memberID+"|"+permission+"|"+scope], nil
}

func TestEndToEndFullChainAuthPrivacyRecoveringClientReauthRolesAuditMetrics(t *testing.T) {
	st := openTestStore(t)
	clk := newFakeClock(time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC))

	// Real audit log & Prometheus metrics registry.
	auditLog, err := audit.Open(st, audit.Options{Dir: filepath.Join(t.TempDir(), "audit"), Now: clk.Now})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_1", Profile: "lean", Version: "0.1.0"})
	apiMetrics, err := api.NewMetricsRecorder(reg)
	if err != nil {
		t.Fatalf("NewMetricsRecorder: %v", err)
	}

	// Real recovery.Runner starts with Recovering() == true until Run() completes step 9.
	lockMgr, err := locks.New(st, "boot_1", locks.Options{})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	recRunner, err := recovery.NewRunner(recovery.Config{
		BootID: "boot_1",
		Store:  st,
		Locks:  lockMgr,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("recovery.NewRunner: %v", err)
	}

	// Real identity.Service with bootstrapped owner (super_admin + member).
	sessionKey := bytes.Repeat([]byte{0x42}, 32)
	idSvc, err := identity.New(context.Background(), st, identity.ServiceConfig{
		SessionKey:  sessionKey,
		CallbackURL: "https://guildhall.example.ts.net/auth/feishu/callback",
	}, identity.Deps{Now: clk.Now})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}
	owner, err := idSvc.InitOwner(context.Background(), identity.InitOwnerInput{
		FeishuOpenID: "ou_owner",
		Name:         "Owner",
	})
	if err != nil {
		t.Fatalf("InitOwner: %v", err)
	}

	// Seed a mobile P-256 reauth key in SQLite `device` for dev_ios!
	iosPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	iosPubDER, err := x509.MarshalPKIXPublicKey(&iosPriv.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO device (id, member_id, platform, app_version, last_seen, reauth_pubkey)
			VALUES ('dev_ios', ?, 'ios', '1.0.0', ?, ?)`,
			owner.Member.ID, clk.Now().UnixMilli(), base64.StdEncoding.EncodeToString(iosPubDER))
		return err
	}); err != nil {
		t.Fatalf("insert ios device: %v", err)
	}

	// Seed a regular member with NO admin role.
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(), `
			INSERT INTO member (id, feishu_open_id, name, language, status)
			VALUES ('mem_plain', 'ou_plain', 'Plain', 'en', 'active')`); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(), `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
			VALUES ('mem_plain', 'member', 'all', 'test', ?, 'base')`, clk.Now().UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("insert plain member: %v", err)
	}

	freshReauth := clk.Now().Add(-2 * time.Minute)
	staleReauth := clk.Now().Add(-6 * time.Minute)
	verifier := &staticVerifier{
		sessions: map[string]identity.Session{
			"tok-owner-mac": {MemberID: owner.Member.ID, DeviceID: "dev_mac", ClientKind: identity.ClientKindMacOS},
			"tok-owner-ios": {MemberID: owner.Member.ID, DeviceID: "dev_ios", ClientKind: identity.ClientKindIOS},
			"tok-owner-h5":  {MemberID: owner.Member.ID, DeviceID: "dev_h5", ClientKind: identity.ClientKindH5, ReauthAt: &freshReauth},
			"tok-stale-h5":  {MemberID: owner.Member.ID, DeviceID: "dev_h5s", ClientKind: identity.ClientKindH5, ReauthAt: &staleReauth},
			"tok-plain":     {MemberID: "mem_plain", DeviceID: "dev_p", ClientKind: identity.ClientKindMacOS},
		},
	}
	privacy := &fakePrivacyGate{needs: map[string]bool{"mem_plain": true}}
	roleChecker := api.NewIdentityRoleChecker(idSvc)

	blobStore, err := blob.Open(st, blob.Config{Root: filepath.Join(t.TempDir(), "blobs"), Now: clk.Now})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}
	blobHandler, err := blob.NewHandler(blobStore, blob.HTTPConfig{
		Verifier:   verifier,
		Recovering: recRunner.Recovering,
		Privacy:    privacy,
	})
	if err != nil {
		t.Fatalf("blob.NewHandler: %v", err)
	}

	srv, err := api.NewServer(api.Config{
		Profile:            limits.Lean,
		MinProtocolVersion: 2,
		ClientUpdateURL:    "https://guildhall.example.ts.net/download",
	}, api.Deps{
		Store:        st,
		Tokens:       verifier,
		WallTokens:   &fakeWallVerifier{tokens: map[string]api.WallSession{"wall-tok": {WallID: "wal_1", Scope: "all"}}},
		Privacy:      privacy,
		Roles:        roleChecker,
		Recovering:   recRunner.Recovering,
		Audit:        api.NewAuditLogSink(auditLog),
		Metrics:      apiMetrics,
		Now:          clk.Now,
		AuthCallback: http.HandlerFunc(idSvc.HandleFeishuCallback),
		BlobHandler:  blobHandler,
		Health:       &api.HealthConfig{BootID: "boot_1", Version: "0.1.0", Store: st, Recovering: recRunner.Recovering},
		LocalAdminHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("local-ok"))
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	authH := identity.NewAuthHandler(idSvc)
	srv.RegisterAuthService(authH)
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterMeServiceHandler(cs, &stubMeHandler{auth: authH})
		guildhallv1connect.RegisterAdminServiceHandler(cs, &stubAdminHandler{roles: roleChecker})
		guildhallv1connect.RegisterSettingsServiceHandler(cs, &stubSettingsHandler{})
		guildhallv1connect.RegisterWallServiceHandler(cs, &stubWallHandler{})
		guildhallv1connect.RegisterThreadServiceHandler(cs, &stubThreadHandler{
			onGet: func(_ context.Context, req *v1.GetThreadRequest) (*v1.GetThreadResponse, error) {
				if req.GetThreadId() == "panic" {
					panic("super secret database password xyzzy")
				}
				if req.GetThreadId() == "rawerr" {
					return nil, errors.New("sqlite3: disk I/O error at /private/secret/path")
				}
				return &v1.GetThreadResponse{Thread: &v1.Thread{Id: req.GetThreadId()}}, nil
			},
		})
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	protoTransport := connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc")
	jsonTransport := connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc", connecthttp.WithProtoJSON())
	threadProto := guildhallv1connect.NewThreadServiceClient(connect.NewClient(protoTransport))
	threadJSON := guildhallv1connect.NewThreadServiceClient(connect.NewClient(jsonTransport))
	adminProto := guildhallv1connect.NewAdminServiceClient(connect.NewClient(protoTransport))
	settingsProto := guildhallv1connect.NewSettingsServiceClient(connect.NewClient(protoTransport))
	meProto := guildhallv1connect.NewMeServiceClient(connect.NewClient(protoTransport))
	wallProto := guildhallv1connect.NewWallServiceClient(connect.NewClient(protoTransport))
	authProto := guildhallv1connect.NewAuthServiceClient(connect.NewClient(protoTransport))

	// --- 1. Recovering gate blocks RPCs with failed_precondition/hub_recovering + Retry-After ---
	ctxRec, infoRec := connect.NewClientContext(context.Background())
	infoRec.RequestHeader().Set("Authorization", "Bearer tok-owner-mac")
	_, err = threadProto.GetThread(ctxRec, &v1.GetThreadRequest{ThreadId: "thr_1"})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("while recovering: code = %v, want failed_precondition", connect.CodeOf(err))
	}
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonHubRecovering {
		t.Fatalf("while recovering: detail = %+v", det)
	}
	if infoRec.ResponseHeader().Get(api.HeaderRetryAfter) == "" {
		t.Fatalf("while recovering: missing Retry-After header")
	}

	// /healthz reports recovering while recovery is active.
	hResp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	var health api.HealthResponse
	_ = json.NewDecoder(hResp.Body).Decode(&health)
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || health.Status != "recovering" || !health.Recovering {
		t.Fatalf("/healthz while recovering: status=%d body=%+v", hResp.StatusCode, health)
	}

	// Complete start-up recovery -> Recovering() becomes false!
	if _, err := recRunner.Run(context.Background()); err != nil {
		t.Fatalf("recovery.Run: %v", err)
	}

	// --- 2. Both binary protobuf AND JSON Connect work end-to-end + correlation ID echoed ---
	ctxP, infoP := connect.NewClientContext(context.Background())
	infoP.RequestHeader().Set("Authorization", "Bearer tok-owner-mac")
	infoP.RequestHeader().Set(api.HeaderRequestID, "req_custom_123")
	if resp, err := threadProto.GetThread(ctxP, &v1.GetThreadRequest{ThreadId: "thr_proto"}); err != nil || resp.GetThread().GetId() != "thr_proto" {
		t.Fatalf("proto RPC failed: resp=%+v err=%v", resp, err)
	}
	if got := infoP.ResponseHeader().Get(api.HeaderRequestID); got != "req_custom_123" {
		t.Fatalf("X-Request-Id echoed = %q, want req_custom_123", got)
	}

	ctxJ, infoJ := connect.NewClientContext(context.Background())
	infoJ.RequestHeader().Set("Authorization", "Bearer tok-owner-mac")
	if resp, err := threadJSON.GetThread(ctxJ, &v1.GetThreadRequest{ThreadId: "thr_json"}); err != nil || resp.GetThread().GetId() != "thr_json" {
		t.Fatalf("JSON RPC failed: resp=%+v err=%v", resp, err)
	}
	if got := infoJ.ResponseHeader().Get(api.HeaderRequestID); !strings.HasPrefix(got, "req_") {
		t.Fatalf("generated X-Request-Id = %q, want req_ prefix", got)
	}

	// --- 3. Public RPC skips auth; unauthenticated private RPC fails ---
	_, err = authProto.StartFeishuLogin(context.Background(), &v1.StartFeishuLoginRequest{
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
	})
	// Expect Feishu not configured (unavailable/feishu_unreachable), NOT unauthenticated!
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonFeishuUnreachable {
		t.Fatalf("public StartFeishuLogin got err=%v det=%+v, want feishu_unreachable (skipped auth)", err, det)
	}

	_, err = threadProto.GetThread(context.Background(), &v1.GetThreadRequest{ThreadId: "thr_1"})
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated GetThread code = %v, want unauthenticated", connect.CodeOf(err))
	}

	// --- 4. WallService enforces wall-only token ---
	ctxWallBad, infoWallBad := connect.NewClientContext(context.Background())
	infoWallBad.RequestHeader().Set("Authorization", "Bearer tok-owner-mac")
	if _, err := wallProto.GetSnapshot(ctxWallBad, &v1.WallServiceGetSnapshotRequest{}); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("member token on WallService: code=%v, want unauthenticated", connect.CodeOf(err))
	}
	ctxWallOK, infoWallOK := connect.NewClientContext(context.Background())
	infoWallOK.RequestHeader().Set("Authorization", "Bearer wall-tok")
	if snap, err := wallProto.GetSnapshot(ctxWallOK, &v1.WallServiceGetSnapshotRequest{}); err != nil || snap.GetSnapshot().GetScope() != "all" {
		t.Fatalf("wall token on WallService failed: snap=%+v err=%v", snap, err)
	}

	// --- 5. Privacy gate blocks non-exempt RPCs with privacy_ack_required, allows exempt RPCs ---
	ctxPrivBlocked, infoPrivBlocked := connect.NewClientContext(context.Background())
	infoPrivBlocked.RequestHeader().Set("Authorization", "Bearer tok-plain")
	_, err = threadProto.GetThread(ctxPrivBlocked, &v1.GetThreadRequest{ThreadId: "thr_1"})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeFailedPrecondition || det.GetReason() != api.ReasonPrivacyAckRequired {
		t.Fatalf("privacy gate: err=%v det=%+v, want failed_precondition/privacy_ack_required", err, det)
	}

	// Exempt MeService.GetMe and GetPrivacyNotice succeed despite unacked privacy notice!
	ctxPrivExempt, infoPrivExempt := connect.NewClientContext(context.Background())
	infoPrivExempt.RequestHeader().Set("Authorization", "Bearer tok-plain")
	if _, err := meProto.GetMe(ctxPrivExempt, &v1.GetMeRequest{}); err != nil {
		t.Fatalf("exempt GetMe blocked by privacy gate: %v", err)
	}
	ctxPrivNotice, infoPrivNotice := connect.NewClientContext(context.Background())
	infoPrivNotice.RequestHeader().Set("Authorization", "Bearer tok-plain")
	if _, err := meProto.GetPrivacyNotice(ctxPrivNotice, &v1.GetPrivacyNoticeRequest{}); err != nil {
		t.Fatalf("exempt GetPrivacyNotice blocked by privacy gate: %v", err)
	}

	// After acknowledging privacy notice, regular RPCs work.
	privacy.needs["mem_plain"] = false
	ctxPlainOK, infoPlainOK := connect.NewClientContext(context.Background())
	infoPlainOK.RequestHeader().Set("Authorization", "Bearer tok-plain")
	if _, err := threadProto.GetThread(ctxPlainOK, &v1.GetThreadRequest{ThreadId: "thr_1"}); err != nil {
		t.Fatalf("GetThread after privacy ack failed: %v", err)
	}

	// --- 6. Role check denies plain member on AdminService.KillSwitch with permission_denied/role ---
	ctxPlainAdmin, infoPlainAdmin := connect.NewClientContext(context.Background())
	infoPlainAdmin.RequestHeader().Set("Authorization", "Bearer tok-plain")
	_, err = adminProto.KillSwitch(ctxPlainAdmin, &v1.KillSwitchRequest{IdempotencyKey: "k-plain", On: true, Scope: "all"})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonRole {
		t.Fatalf("plain member KillSwitch: err=%v det=%+v, want permission_denied/role", err, det)
	}

	// --- 7. Client gate (R36): mobile gets desktop_required on non-emergency admin mutations ---
	ctxIOSDesk, infoIOSDesk := connect.NewClientContext(context.Background())
	infoIOSDesk.RequestHeader().Set("Authorization", "Bearer tok-owner-ios")
	_, err = adminProto.UpdateWall(ctxIOSDesk, &v1.UpdateWallRequest{IdempotencyKey: "k-w1", WallId: "w1", Name: proto.String("Lobby")})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonDesktopRequired {
		t.Fatalf("iOS UpdateWall: err=%v det=%+v, want permission_denied/desktop_required", err, det)
	}

	// iOS hub-scope UpdateSettings -> desktop_required; member-scope -> allowed!
	ctxIOSHubSet, infoIOSHubSet := connect.NewClientContext(context.Background())
	infoIOSHubSet.RequestHeader().Set("Authorization", "Bearer tok-owner-ios")
	_, err = settingsProto.UpdateSettings(ctxIOSHubSet, &v1.UpdateSettingsRequest{
		IdempotencyKey: "k-s1", Scope: v1.SettingScope_SETTING_SCOPE_HUB, Key: "buildq.exclusive_window",
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonDesktopRequired {
		t.Fatalf("iOS HUB UpdateSettings: err=%v det=%+v, want desktop_required", err, det)
	}

	ctxIOSMemSet, infoIOSMemSet := connect.NewClientContext(context.Background())
	infoIOSMemSet.RequestHeader().Set("Authorization", "Bearer tok-owner-ios")
	if _, err := settingsProto.UpdateSettings(ctxIOSMemSet, &v1.UpdateSettingsRequest{
		IdempotencyKey: "k-s2", Scope: v1.SettingScope_SETTING_SCOPE_MEMBER, Key: "me.crash_reports",
	}); err != nil {
		t.Fatalf("iOS MEMBER UpdateSettings failed: %v", err)
	}

	// Two-person ConfirmTwoPersonAction is desktop-only per R30.
	ctxIOS2P, infoIOS2P := connect.NewClientContext(context.Background())
	infoIOS2P.RequestHeader().Set("Authorization", "Bearer tok-owner-ios")
	_, err = adminProto.ConfirmTwoPersonAction(ctxIOS2P, &v1.ConfirmTwoPersonActionRequest{IdempotencyKey: "k-2p", RequestId: "tpr_1"})
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonDesktopRequired {
		t.Fatalf("iOS ConfirmTwoPersonAction: err=%v det=%+v, want desktop_required", err, det)
	}

	// --- 8. Re-authentication gate (R36): iOS P-256 signature & H5 ReauthAt ---
	// iOS KillSwitch without Reauth -> unauthenticated/reauth_required.
	ctxIOSNoReauth, infoIOSNoReauth := connect.NewClientContext(context.Background())
	infoIOSNoReauth.RequestHeader().Set("Authorization", "Bearer tok-owner-ios")
	_, err = adminProto.KillSwitch(ctxIOSNoReauth, &v1.KillSwitchRequest{IdempotencyKey: "k-ks-1", On: true, Scope: "all"})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeUnauthenticated || det.GetReason() != api.ReasonReauthRequired {
		t.Fatalf("iOS KillSwitch without reauth: err=%v det=%+v, want unauthenticated/reauth_required", err, det)
	}

	// iOS KillSwitch WITH valid P-256 signature succeeds!
	proofMs := clk.Now().UnixMilli()
	payload := api.ReauthSigningPayload(guildhallv1connect.AdminServiceKillSwitchProcedure, "k-ks-1", proofMs)
	digest := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, iosPriv, digest[:])
	if err != nil {
		t.Fatalf("SignASN1: %v", err)
	}
	ctxIOSReauth, infoIOSReauth := connect.NewClientContext(context.Background())
	infoIOSReauth.RequestHeader().Set("Authorization", "Bearer tok-owner-ios")
	ksResp, err := adminProto.KillSwitch(ctxIOSReauth, &v1.KillSwitchRequest{
		IdempotencyKey: "k-ks-1",
		On:             true,
		Scope:          "all",
		Reauth:         &v1.Reauth{UnixMs: proofMs, Signature: sig},
	})
	if err != nil || !ksResp.GetStatus().GetOn() {
		t.Fatalf("iOS KillSwitch with valid P-256 reauth failed: resp=%+v err=%v", ksResp, err)
	}

	// H5 KillSwitch with fresh ReauthAt (< 5 min) succeeds; stale (> 5 min) fails with reauth_required!
	ctxH5OK, infoH5OK := connect.NewClientContext(context.Background())
	infoH5OK.RequestHeader().Set("Authorization", "Bearer tok-owner-h5")
	if _, err := adminProto.KillSwitch(ctxH5OK, &v1.KillSwitchRequest{IdempotencyKey: "k-ks-h5", On: false, Scope: "all"}); err != nil {
		t.Fatalf("H5 KillSwitch with fresh ReauthAt failed: %v", err)
	}
	ctxH5Stale, infoH5Stale := connect.NewClientContext(context.Background())
	infoH5Stale.RequestHeader().Set("Authorization", "Bearer tok-stale-h5")
	_, err = adminProto.KillSwitch(ctxH5Stale, &v1.KillSwitchRequest{IdempotencyKey: "k-ks-h5s", On: true, Scope: "all"})
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonReauthRequired {
		t.Fatalf("H5 stale ReauthAt: err=%v det=%+v, want reauth_required", err, det)
	}

	// --- 9. Unknown Go error & handler panic never leak internal details ---
	ctxRaw, infoRaw := connect.NewClientContext(context.Background())
	infoRaw.RequestHeader().Set("Authorization", "Bearer tok-owner-mac")
	_, err = threadProto.GetThread(ctxRaw, &v1.GetThreadRequest{ThreadId: "rawerr"})
	if connect.CodeOf(err) != connect.CodeInternal || strings.Contains(err.Error(), "sqlite3") || strings.Contains(err.Error(), "/private") {
		t.Fatalf("raw error leaked: %v", err)
	}
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonInternal || !strings.HasPrefix(det.GetCorrelationId(), "req_") {
		t.Fatalf("raw error detail = %+v", det)
	}

	ctxPanic, infoPanic := connect.NewClientContext(context.Background())
	infoPanic.RequestHeader().Set("Authorization", "Bearer tok-owner-mac")
	_, err = threadProto.GetThread(ctxPanic, &v1.GetThreadRequest{ThreadId: "panic"})
	if connect.CodeOf(err) != connect.CodeInternal || strings.Contains(err.Error(), "xyzzy") {
		t.Fatalf("panic leaked: %v", err)
	}
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonInternal || !strings.HasPrefix(det.GetCorrelationId(), "req_") {
		t.Fatalf("panic detail = %+v", det)
	}

	// --- 10. Version gate returns client_too_old with UpdateUrl ---
	ctxOld, infoOld := connect.NewClientContext(context.Background())
	infoOld.RequestHeader().Set("Authorization", "Bearer tok-owner-mac")
	infoOld.RequestHeader().Set(api.HeaderProtocolVersion, "1")
	_, err = threadProto.GetThread(ctxOld, &v1.GetThreadRequest{ThreadId: "thr_1"})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeFailedPrecondition || det.GetReason() != api.ReasonClientTooOld || det.GetUpdateUrl() != "https://guildhall.example.ts.net/download" {
		t.Fatalf("version gate: err=%v det=%+v", err, det)
	}

	// --- 11. Oversized RPC body (> 4 MiB) returns resource_exhausted/body_too_large ---
	bigBody := bytes.Repeat([]byte("a"), int(api.DefaultMaxBodyBytes)+1024)
	statusBig, _, rawBig := rawConnectPost(t, ts.URL+"/rpc"+guildhallv1connect.ThreadServiceCreateThreadProcedure, "tok-owner-mac", "application/json", bigBody)
	if statusBig == http.StatusOK || !strings.Contains(string(rawBig), "resource_exhausted") {
		t.Fatalf("oversized body: status=%d body=%s", statusBig, string(rawBig))
	}

	// --- 12. /local-admin refuses Tailscale Serve / X-Forwarded-For headers ---
	reqLA, _ := http.NewRequest(http.MethodGet, ts.URL+"/local-admin", nil)
	respLA, err := http.DefaultClient.Do(reqLA)
	if err != nil {
		t.Fatalf("direct /local-admin: %v", err)
	}
	_ = respLA.Body.Close()
	if respLA.StatusCode != http.StatusOK {
		t.Fatalf("direct loopback /local-admin status = %d, want 200", respLA.StatusCode)
	}
	for _, hdr := range []string{"Tailscale-User-Login", "Tailscale-User-Name", "X-Forwarded-For"} {
		reqFwd, _ := http.NewRequest(http.MethodGet, ts.URL+"/local-admin", nil)
		reqFwd.Header.Set(hdr, "alice@example.com")
		respFwd, err := http.DefaultClient.Do(reqFwd)
		if err != nil {
			t.Fatalf("/local-admin with %s: %v", hdr, err)
		}
		_ = respFwd.Body.Close()
		if respFwd.StatusCode != http.StatusForbidden {
			t.Fatalf("/local-admin with %s status = %d, want 403", hdr, respFwd.StatusCode)
		}
	}

	// --- 13. Mounted /blob PUT + GET Range works through api.Server.Handler() ---
	blobReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/blob", strings.NewReader("0123456789abcdef"))
	blobReq.Header.Set("Authorization", "Bearer tok-owner-mac")
	blobPutResp, err := http.DefaultClient.Do(blobReq)
	if err != nil {
		t.Fatalf("mounted PUT /blob: %v", err)
	}
	var bp blob.PutResponse
	_ = json.NewDecoder(blobPutResp.Body).Decode(&bp)
	_ = blobPutResp.Body.Close()
	if blobPutResp.StatusCode != http.StatusOK || bp.SizeBytes != 16 {
		t.Fatalf("mounted PUT /blob: status=%d body=%+v", blobPutResp.StatusCode, bp)
	}
	blobGetReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/blob/"+bp.ID, nil)
	blobGetReq.Header.Set("Authorization", "Bearer tok-owner-mac")
	blobGetReq.Header.Set("Range", "bytes=0-9")
	blobGetResp, err := http.DefaultClient.Do(blobGetReq)
	if err != nil {
		t.Fatalf("mounted GET /blob range: %v", err)
	}
	gotRange, _ := io.ReadAll(blobGetResp.Body)
	_ = blobGetResp.Body.Close()
	if blobGetResp.StatusCode != http.StatusPartialContent || string(gotRange) != "0123456789" {
		t.Fatalf("mounted GET /blob range: status=%d body=%q", blobGetResp.StatusCode, string(gotRange))
	}

	// --- 14. Audit chain integrity & Prometheus metrics ---
	verifyRes, err := audit.Verify(context.Background(), st)
	if err != nil || !verifyRes.OK || verifyRes.Checked == 0 {
		t.Fatalf("audit.Verify: res=%+v err=%v", verifyRes, err)
	}
	var metricsBuf bytes.Buffer
	if err := reg.WriteText(&metricsBuf); err != nil {
		t.Fatalf("metrics.WriteText: %v", err)
	}
	mText := metricsBuf.String()
	for _, wantMetric := range []string{
		"guildhall_rpc_requests_total",
		"guildhall_rpc_duration_seconds",
		"guildhall_rpc_panics_total 1",
		"guildhall_privacy_gate_total 1",
		"guildhall_desktop_required_total",
		"guildhall_reauth_total",
		"guildhall_emergency_actions_total",
	} {
		if !strings.Contains(mText, wantMetric) {
			t.Errorf("metrics output missing %q", wantMetric)
		}
	}
}

func TestRoleHelpersDeclarativeInterceptorAndLoopbackServer(t *testing.T) {
	roles := &fakeRoleChecker{
		roles: map[string]map[string]map[identity.Role]bool{
			"mem_lead": {
				"project:prj_1": {identity.RoleLead: true},
			},
			"mem_rm": {
				identity.ScopeAll: {identity.RoleReleaseManager: true},
			},
		},
	}
	perms := &fakePermChecker{
		allowed: map[string]bool{
			"mem_lead|project.approve|project:prj_1": true,
		},
	}

	ctxLead := identity.WithSession(context.Background(), identity.Session{
		MemberID: "mem_lead", ClientKind: identity.ClientKindMacOS,
	})
	if err := api.RequireRole(ctxLead, roles, identity.RoleLead, "project:prj_1"); err != nil {
		t.Fatalf("lead on prj_1 denied: %v", err)
	}
	if err := api.RequireRole(ctxLead, roles, identity.RoleLead, "project:prj_2"); err == nil {
		t.Fatalf("lead on prj_2 unexpectedly allowed")
	}
	// Release manager check emits canonical release_manager_required.
	errRM := api.RequireRole(ctxLead, roles, identity.RoleReleaseManager, identity.ScopeAll)
	ceRM, _ := api.NormalizeError(errRM, "req_1")
	if det, ok := api.ExtractErrorDetail(ceRM); !ok || det.GetReason() != api.ReasonReleaseManagerRequired {
		t.Fatalf("release_manager check: err=%v det=%+v", errRM, det)
	}
	// Super admin check emits canonical super_admin_only.
	errSA := api.RequireRole(ctxLead, roles, identity.RoleSuperAdmin, identity.ScopeAll)
	ceSA, _ := api.NormalizeError(errSA, "req_1")
	if det, ok := api.ExtractErrorDetail(ceSA); !ok || det.GetReason() != api.ReasonSuperAdminOnly {
		t.Fatalf("super_admin check: err=%v det=%+v", errSA, det)
	}
	// Permission helper.
	if err := api.RequirePermission(ctxLead, perms, "project.approve", "project:prj_1"); err != nil {
		t.Fatalf("RequirePermission allowed case failed: %v", err)
	}
	if err := api.RequirePermission(ctxLead, perms, "project.approve", "project:prj_2"); err == nil {
		t.Fatalf("RequirePermission denied case succeeded")
	}

	// Standalone RequireFreshReauth helper.
	now := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	fresh := now.Add(-1 * time.Minute)
	stale := now.Add(-6 * time.Minute)
	ctxH5Fresh := identity.WithSession(context.Background(), identity.Session{
		MemberID: "mem_1", ClientKind: identity.ClientKindH5, ReauthAt: &fresh,
	})
	ctxH5Stale := identity.WithSession(context.Background(), identity.Session{
		MemberID: "mem_1", ClientKind: identity.ClientKindH5, ReauthAt: &stale,
	})
	if err := api.RequireFreshReauth(ctxH5Fresh, now, 5*time.Minute); err != nil {
		t.Fatalf("RequireFreshReauth fresh H5 failed: %v", err)
	}
	if err := api.RequireFreshReauth(ctxH5Stale, now, 5*time.Minute); err == nil {
		t.Fatalf("RequireFreshReauth stale H5 succeeded")
	}
	if err := api.RequireFreshReauth(ctxLead, now, 5*time.Minute); err != nil {
		t.Fatalf("RequireFreshReauth desktop should be exempt: %v", err)
	}

	// Declarative MethodRoleInterceptor on api.Server.
	var invoked atomic.Int64
	srv, err := api.NewServer(api.Config{
		Profile: limits.Lean,
		MethodRoles: map[string]api.RoleRequirement{
			guildhallv1connect.ThreadServiceGetThreadProcedure: {
				AnyRole: []identity.Role{identity.RoleReleaseManager},
			},
		},
	}, api.Deps{
		Tokens: &staticVerifier{
			sessions: map[string]identity.Session{
				"tok-lead": {MemberID: "mem_lead", ClientKind: identity.ClientKindMacOS},
				"tok-rm":   {MemberID: "mem_rm", ClientKind: identity.ClientKindMacOS},
			},
		},
		Roles: roles,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterThreadServiceHandler(cs, &stubThreadHandler{
			onGet: func(_ context.Context, req *v1.GetThreadRequest) (*v1.GetThreadResponse, error) {
				invoked.Add(1)
				return &v1.GetThreadResponse{Thread: &v1.Thread{Id: req.GetThreadId()}}, nil
			},
		})
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	c := guildhallv1connect.NewThreadServiceClient(connect.NewClient(connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc")))

	ctxDeny, infoDeny := connect.NewClientContext(context.Background())
	infoDeny.RequestHeader().Set("Authorization", "Bearer tok-lead")
	_, err = c.GetThread(ctxDeny, &v1.GetThreadRequest{ThreadId: "t1"})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodePermissionDenied || det.GetReason() != api.ReasonReleaseManagerRequired {
		t.Fatalf("declarative MethodRoleInterceptor deny: err=%v det=%+v", err, det)
	}
	if invoked.Load() != 0 {
		t.Fatalf("handler ran despite declarative role denial")
	}

	ctxAllow, infoAllow := connect.NewClientContext(context.Background())
	infoAllow.RequestHeader().Set("Authorization", "Bearer tok-rm")
	if _, err := c.GetThread(ctxAllow, &v1.GetThreadRequest{ThreadId: "t1"}); err != nil || invoked.Load() != 1 {
		t.Fatalf("declarative MethodRoleInterceptor allow failed: err=%v invoked=%d", err, invoked.Load())
	}

	// NewHTTPServer rejects non-loopback addresses and accepts loopback with h2c.
	if _, err := api.NewHTTPServer("0.0.0.0:8480", srv.Handler()); err == nil {
		t.Fatalf("NewHTTPServer accepted non-loopback 0.0.0.0:8480")
	}
	httpSrv, err := api.NewHTTPServer("127.0.0.1:0", srv.Handler())
	if err != nil {
		t.Fatalf("NewHTTPServer loopback failed: %v", err)
	}
	if !httpSrv.Protocols.UnencryptedHTTP2() || !httpSrv.Protocols.HTTP1() {
		t.Fatalf("expected both HTTP/1 and h2c enabled on NewHTTPServer")
	}
}

type fakeFeishuOAuth struct {
	user identity.FeishuUserInfo
}

func (f *fakeFeishuOAuth) AuthorizeURL(p identity.FeishuAuthorizeParams) (string, error) {
	return "https://open.feishu.cn/authorize?state=" + p.State + "&challenge=" + p.CodeChallenge, nil
}

func (f *fakeFeishuOAuth) ExchangeCode(_ context.Context, _, _, _ string) (identity.FeishuUserToken, error) {
	return identity.FeishuUserToken{AccessToken: "feishu_secret_access_tok", RefreshToken: "feishu_secret_refresh_tok"}, nil
}

func (f *fakeFeishuOAuth) GetUserInfo(_ context.Context, _ string) (identity.FeishuUserInfo, error) {
	return f.user, nil
}

func (f *fakeFeishuOAuth) ListOrgUsers(_ context.Context) ([]identity.FeishuUserInfo, error) {
	return nil, nil
}

func TestRealIdentityAuthFlowRawP1363ReauthChunkedBodyLimitAndZeroTokenLogs(t *testing.T) {
	st := openTestStore(t)
	clk := newFakeClock(time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC))

	// Capture every server slog line to prove tokens/secrets NEVER leak to logs.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	sessionKey := bytes.Repeat([]byte{0x77}, 32)
	idSvc, err := identity.New(context.Background(), st, identity.ServiceConfig{
		SessionKey:  sessionKey,
		CallbackURL: "https://hub.example.ts.net/auth/feishu/callback",
	}, identity.Deps{
		Feishu: &fakeFeishuOAuth{user: identity.FeishuUserInfo{OpenID: "ou_owner2", Name: "Owner Two"}},
		Logger: logger,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}
	if _, err := idSvc.InitOwner(context.Background(), identity.InitOwnerInput{
		FeishuOpenID: "ou_owner2",
		Name:         "Owner Two",
	}); err != nil {
		t.Fatalf("InitOwner: %v", err)
	}

	var ksCalls atomic.Int64
	srv, err := api.NewServer(api.Config{
		Profile:      limits.Lean,
		MaxBodyBytes: 4096, // tight body cap to test chunked & Connect client body_too_large quickly
	}, api.Deps{
		Store:        st,
		Tokens:       idSvc, // REAL identity.Service.VerifyAccessToken!
		Roles:        api.NewIdentityRoleChecker(idSvc),
		Logger:       logger,
		Now:          clk.Now,
		AuthCallback: http.HandlerFunc(idSvc.HandleFeishuCallback),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	authH := identity.NewAuthHandler(idSvc)
	srv.RegisterAuthService(authH)
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterMeServiceHandler(cs, &stubMeHandler{auth: authH})
		guildhallv1connect.RegisterThreadServiceHandler(cs, &stubThreadHandler{})
		guildhallv1connect.RegisterAdminServiceHandler(cs, &stubAdminHandlerWithCounter{
			roles: api.NewIdentityRoleChecker(idSvc),
			calls: &ksCalls,
		})
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	transport := connecthttp.NewTransport(ts.Client(), ts.URL+"/rpc")
	authClient := guildhallv1connect.NewAuthServiceClient(connect.NewClient(transport))
	meClient := guildhallv1connect.NewMeServiceClient(connect.NewClient(transport))
	adminClient := guildhallv1connect.NewAdminServiceClient(connect.NewClient(transport))
	threadClient := guildhallv1connect.NewThreadServiceClient(connect.NewClient(transport))

	// 1. Full OAuth login via StartFeishuLogin -> /auth/feishu/callback -> CompleteLogin registering an iOS P-256 reauth key.
	startResp, err := authClient.StartFeishuLogin(context.Background(), &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_IOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin: %v", err)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	cbResp, err := noRedirect.Get(ts.URL + "/auth/feishu/callback?state=" + startResp.GetState() + "&code=feishu_code_1")
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d, want 302", cbResp.StatusCode)
	}
	loc := cbResp.Header.Get("Location")
	idx := strings.Index(loc, "code=")
	if idx < 0 {
		t.Fatalf("callback Location missing code=: %q", loc)
	}
	oneTimeCode := strings.Split(loc[idx+len("code="):], "&")[0]

	iosKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	spkiDER, err := x509.MarshalPKIXPublicKey(&iosKey.PublicKey)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}

	loginResp, err := authClient.CompleteLogin(context.Background(), &v1.CompleteLoginRequest{
		OneTimeCode: oneTimeCode,
		DeviceInfo: &v1.DeviceInfo{
			ClientKind:      v1.ClientKind_CLIENT_KIND_IOS,
			AppVersion:      "1.0.0",
			DeviceName:      "iPhone",
			ReauthPublicKey: spkiDER,
		},
	})
	if err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}
	accessTok := loginResp.GetAccessToken()
	refreshTok := loginResp.GetRefreshToken()

	// 2. Real gh1.<device_id>... access token works on GetMe and returns single X-Request-Id header.
	ctxMe, infoMe := connect.NewClientContext(context.Background())
	infoMe.RequestHeader().Set("Authorization", "Bearer "+accessTok)
	meResp, err := meClient.GetMe(ctxMe, &v1.GetMeRequest{})
	if err != nil || !meResp.GetIsOwner() {
		t.Fatalf("GetMe with real token failed: resp=%+v err=%v", meResp, err)
	}
	if vals := infoMe.ResponseHeader().Values(api.HeaderRequestID); len(vals) != 1 || !strings.HasPrefix(vals[0], "req_") {
		t.Fatalf("expected exactly one X-Request-Id header, got %v", vals)
	}

	// 3. Raw 64-byte IEEE P1363 (r||s) P-256 signature works on iOS emergency KillSwitch + idempotent retry runs handler once!
	proofMs := clk.Now().UnixMilli()
	sigPayload := api.ReauthSigningPayload(guildhallv1connect.AdminServiceKillSwitchProcedure, "k-p1363", proofMs)
	digest := sha256.Sum256(sigPayload)
	rVal, sVal, err := ecdsa.Sign(rand.Reader, iosKey, digest[:])
	if err != nil {
		t.Fatalf("ecdsa.Sign: %v", err)
	}
	rawSig := make([]byte, 64)
	rVal.FillBytes(rawSig[:32])
	sVal.FillBytes(rawSig[32:])

	ksReq := &v1.KillSwitchRequest{
		IdempotencyKey: "k-p1363",
		On:             true,
		Scope:          "all",
		Reauth:         &v1.Reauth{UnixMs: proofMs, Signature: rawSig},
	}
	for attempt := 1; attempt <= 2; attempt++ {
		ctxKS, infoKS := connect.NewClientContext(context.Background())
		infoKS.RequestHeader().Set("Authorization", "Bearer "+accessTok)
		if _, err := adminClient.KillSwitch(ctxKS, ksReq); err != nil {
			t.Fatalf("iOS P1363 KillSwitch attempt %d failed: %v", attempt, err)
		}
	}
	if ksCalls.Load() != 1 {
		t.Fatalf("idempotent retry of emergency action ran handler %d times, want 1", ksCalls.Load())
	}

	// 4. Stale (> 60 s) or wrong-idempotency-key mobile reauth signature is rejected with reauth_required.
	staleMs := clk.Now().Add(-90 * time.Second).UnixMilli()
	staleDigest := sha256.Sum256(api.ReauthSigningPayload(guildhallv1connect.AdminServiceKillSwitchProcedure, "k-stale", staleMs))
	staleSig, _ := ecdsa.SignASN1(rand.Reader, iosKey, staleDigest[:])
	ctxStale, infoStale := connect.NewClientContext(context.Background())
	infoStale.RequestHeader().Set("Authorization", "Bearer "+accessTok)
	_, err = adminClient.KillSwitch(ctxStale, &v1.KillSwitchRequest{
		IdempotencyKey: "k-stale",
		On:             true,
		Scope:          "all",
		Reauth:         &v1.Reauth{UnixMs: staleMs, Signature: staleSig},
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonReauthRequired {
		t.Fatalf("stale mobile reauth: err=%v det=%+v, want reauth_required", err, det)
	}

	// Wrong idempotency_key signed (signature was for k-p1363, sent with k-tampered).
	ctxTamper, infoTamper := connect.NewClientContext(context.Background())
	infoTamper.RequestHeader().Set("Authorization", "Bearer "+accessTok)
	_, err = adminClient.KillSwitch(ctxTamper, &v1.KillSwitchRequest{
		IdempotencyKey: "k-tampered",
		On:             true,
		Scope:          "all",
		Reauth:         &v1.Reauth{UnixMs: proofMs, Signature: rawSig},
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonReauthRequired {
		t.Fatalf("tampered mobile reauth: err=%v det=%+v, want reauth_required", err, det)
	}

	// 5. Oversized request through Connect client returns canonical resource_exhausted/body_too_large.
	ctxBig, infoBig := connect.NewClientContext(context.Background())
	infoBig.RequestHeader().Set("Authorization", "Bearer "+accessTok)
	_, err = threadClient.CreateThread(ctxBig, &v1.CreateThreadRequest{
		IdempotencyKey: "k-big",
		Title:          strings.Repeat("Z", 5000),
	})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeResourceExhausted || det.GetReason() != api.ReasonBodyTooLarge {
		t.Fatalf("oversized Connect RPC: err=%v det=%+v, want resource_exhausted/body_too_large", err, det)
	}

	// 6. Revoking the device via AuthService.Logout immediately invalidates subsequent RPCs with device_revoked.
	ctxOut, infoOut := connect.NewClientContext(context.Background())
	infoOut.RequestHeader().Set("Authorization", "Bearer "+accessTok)
	if _, err := authClient.Logout(ctxOut, &v1.LogoutRequest{IdempotencyKey: "k-out"}); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	ctxRev, infoRev := connect.NewClientContext(context.Background())
	infoRev.RequestHeader().Set("Authorization", "Bearer "+accessTok)
	_, err = meClient.GetMe(ctxRev, &v1.GetMeRequest{})
	if det, ok := api.ExtractErrorDetail(err); !ok || connect.CodeOf(err) != connect.CodeUnauthenticated || det.GetReason() != api.ReasonDeviceRevoked {
		t.Fatalf("post-logout RPC: err=%v det=%+v, want unauthenticated/device_revoked", err, det)
	}

	// 7. Zero token leakage in logs!
	logs := logBuf.String()
	for _, secret := range []string{accessTok, refreshTok, "feishu_secret_access_tok", "feishu_secret_refresh_tok"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("secret token leaked into server logs!")
		}
	}
}

type stubAdminHandlerWithCounter struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	roles api.RoleChecker
	calls *atomic.Int64
}

func (h *stubAdminHandlerWithCounter) KillSwitch(ctx context.Context, req *v1.KillSwitchRequest) (*v1.KillSwitchResponse, error) {
	if err := api.RequireRole(ctx, h.roles, identity.RoleAdmin, identity.ScopeAll); err != nil {
		return nil, err
	}
	h.calls.Add(1)
	return &v1.KillSwitchResponse{Status: &v1.KillSwitchStatus{On: req.GetOn(), Scope: req.GetScope()}}, nil
}
