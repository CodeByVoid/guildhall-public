package identity_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	testAppID     = "cli_guildhall_test"
	testAppSecret = "feishu_top_secret_never_log_me"
)

type testHarness struct {
	t         *testing.T
	st        *store.Store
	clock     *fakeClock
	feishuSrv *fakeFeishuServer
	feishuCli *identity.HTTPFeishuClient
	audit     *recordingAudit
	alerts    *recordingAlerts
	reauth    *recordingReauth
	broker    *recordingTokenBroker
	logs      *bytes.Buffer
	sessionK  []byte
	svc       *identity.Service
	hubSrv    *httptest.Server
	authCli   guildhallv1connect.AuthServiceClient
	meCli     guildhallv1connect.MeServiceClient
	adminCli  guildhallv1connect.AdminServiceClient
}

type testMeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	auth *identity.AuthHandler
}

func (m testMeHandler) GetMe(ctx context.Context, req *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	return m.auth.GetMe(ctx, req)
}

type testAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	auth *identity.AuthHandler
}

func (a testAdminHandler) ListRoles(ctx context.Context, req *v1.ListRolesRequest) (*v1.ListRolesResponse, error) {
	return a.auth.ListRoles(ctx, req)
}
func (a testAdminHandler) GrantRole(ctx context.Context, req *v1.GrantRoleRequest) (*v1.GrantRoleResponse, error) {
	return a.auth.GrantRole(ctx, req)
}
func (a testAdminHandler) RevokeRole(ctx context.Context, req *v1.RevokeRoleRequest) (*v1.RevokeRoleResponse, error) {
	return a.auth.RevokeRole(ctx, req)
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	clock := newFakeClock(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	st, err := store.Open(context.Background(), store.Options{
		Path:      filepath.Join(dir, "db", "guild.db"),
		BackupDir: filepath.Join(dir, "backups"),
		Now:       clock.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	feishuSrv := newFakeFeishuServer(t, testAppID, testAppSecret)
	feishuCli, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
		APIBase:   feishuSrv.URL(),
		AppID:     testAppID,
		AppSecret: testAppSecret,
		Now:       clock.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuClient: %v", err)
	}

	audit := &recordingAudit{}
	alerts := &recordingAlerts{}
	reauth := newRecordingReauth()
	broker := newRecordingTokenBroker()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	sessionK := make([]byte, 32)
	if _, err := rand.Read(sessionK); err != nil {
		t.Fatal(err)
	}

	// Start the HTTP server first with a placeholder handler so we know its exact callback URL.
	var mux http.ServeMux
	hubSrv := httptest.NewServer(&mux)
	t.Cleanup(hubSrv.Close)

	svc, err := identity.New(context.Background(), st, identity.ServiceConfig{
		SessionKey:  sessionK,
		CallbackURL: hubSrv.URL + "/auth/feishu/callback",
	}, identity.Deps{
		Feishu:       feishuCli,
		Audit:        audit,
		Alerts:       alerts,
		Reauthorizer: reauth,
		TokenBroker:  broker,
		Logger:       logger,
		Now:          clock.Now,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}

	authHandler := identity.NewAuthHandler(svc)
	rpcServer := connect.NewServer()
	guildhallv1connect.RegisterAuthServiceHandler(rpcServer, authHandler)
	guildhallv1connect.RegisterMeServiceHandler(rpcServer, testMeHandler{auth: authHandler})
	guildhallv1connect.RegisterAdminServiceHandler(rpcServer, testAdminHandler{auth: authHandler})

	mux.HandleFunc("/auth/feishu/callback", svc.HandleFeishuCallback)
	connecthttp.Mount(&mux, rpcServer)

	transport := connecthttp.NewTransport(hubSrv.Client(), hubSrv.URL)
	client := connect.NewClient(transport)

	return &testHarness{
		t:         t,
		st:        st,
		clock:     clock,
		feishuSrv: feishuSrv,
		feishuCli: feishuCli,
		audit:     audit,
		alerts:    alerts,
		reauth:    reauth,
		broker:    broker,
		logs:      &logBuf,
		sessionK:  sessionK,
		svc:       svc,
		hubSrv:    hubSrv,
		authCli:   guildhallv1connect.NewAuthServiceClient(client),
		meCli:     guildhallv1connect.NewMeServiceClient(client),
		adminCli:  guildhallv1connect.NewAdminServiceClient(client),
	}
}

func bearerCtx(ctx context.Context, accessToken string) context.Context {
	cctx, call := connect.NewClientContext(ctx)
	call.RequestHeader().Set("Authorization", "Bearer "+accessToken)
	return cctx
}

func connectErrorReason(t *testing.T, err error) (connect.Code, string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T: %v", err, err)
	}
	for _, det := range ce.Details() {
		msg, uerr := connectproto.UnmarshalErrorDetail(det)
		if uerr != nil {
			continue
		}
		if ed, ok := msg.(*v1.ErrorDetail); ok {
			return ce.Code(), ed.GetReason()
		}
	}
	return ce.Code(), ""
}

// signInViaConnect runs the full browser-redirect OAuth + PKCE flow against fakeFeishuServer and
// /auth/feishu/callback, then calls AuthService.CompleteLogin over Connect RPC.
func (h *testHarness) signInViaConnect(u fakeFeishuUser, kind v1.ClientKind, rk v1.RedirectKind, devInfo *v1.DeviceInfo, loopbackPort int32) (*v1.CompleteLoginResponse, string, error) {
	h.t.Helper()
	ctx := context.Background()
	h.feishuSrv.setNextUser(u)

	startResp, err := h.authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     kind,
		RedirectKind: rk,
		DeviceId:     devInfo.GetDeviceId(),
		LoopbackPort: loopbackPort,
	})
	if err != nil {
		return nil, "", err
	}

	// Follow authorize -> /auth/feishu/callback WITHOUT following the final custom-scheme / loopback redirect.
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp1, err := noRedirect.Get(startResp.GetAuthorizeUrl())
	if err != nil {
		h.t.Fatalf("GET fake Feishu authorize: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusFound {
		h.t.Fatalf("authorize status = %d, want 302", resp1.StatusCode)
	}
	cbURL := resp1.Header.Get("Location")

	resp2, err := noRedirect.Get(cbURL)
	if err != nil {
		h.t.Fatalf("GET /auth/feishu/callback: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusFound {
		h.t.Fatalf("callback status = %d, want 302", resp2.StatusCode)
	}
	if cc := resp2.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		h.t.Errorf("callback Cache-Control = %q, want no-store", cc)
	}
	finalLoc := resp2.Header.Get("Location")
	parsedLoc, err := url.Parse(finalLoc)
	if err != nil {
		h.t.Fatalf("parse final redirect %q: %v", finalLoc, err)
	}
	if parsedLoc.Query().Get("state") != startResp.GetState() {
		h.t.Fatalf("final redirect state = %q, want %q", parsedLoc.Query().Get("state"), startResp.GetState())
	}
	otc := parsedLoc.Query().Get("code")
	if otc == "" {
		h.t.Fatalf("final redirect %q missing one-time code", finalLoc)
	}

	completeResp, err := h.authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: otc,
		DeviceInfo:  devInfo,
	})
	return completeResp, finalLoc, err
}

func makeTestP256SPKI(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// WP-015 Acceptance: integration test against fake Feishu covering sign-in (PKCE + state + callback
// + CompleteLogin), refresh rotation, reuse of an old refresh token revokes the device, granted
// release_manager appears in GetMe.roles, and InitOwner creates super_admin + hub_owner with no
// release_manager or executive grant.
func TestAcceptanceFeishuSignInRefreshReuseAndRoles(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	// 1. Bootstrap first owner (InitOwner / guildctl init contract).
	ownerUser := fakeFeishuUser{
		OpenID:       "ou_owner_01",
		UnionID:      "on_owner_01",
		Name:         "Taylor",
		Email:        "taylor@example.com",
		DepartmentID: "od_exec",
		Locale:       "zh-CN", // must normalize to zh-Hans (R22)
	}
	initRes, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName:       "Example Studio",
		OrgKind:       "company",
		FeishuOpenID:  ownerUser.OpenID,
		FeishuUnionID: ownerUser.UnionID,
		Name:          ownerUser.Name,
		Email:         ownerUser.Email,
		DepartmentID:  ownerUser.DepartmentID,
		Language:      ownerUser.Locale,
	})
	if err != nil {
		t.Fatalf("InitOwner: %v", err)
	}
	if !initRes.Member.IsOwner {
		t.Fatalf("expected init owner IsOwner=true")
	}
	if initRes.Member.Language != "zh-Hans" {
		t.Fatalf("expected zh-Hans locale per R22, got %q", initRes.Member.Language)
	}
	var hasSuperAdmin, hasReleaseManager, hasExecutive bool
	for _, g := range initRes.Member.Roles {
		switch g.Role {
		case identity.RoleSuperAdmin:
			hasSuperAdmin = true
		case identity.RoleReleaseManager:
			hasReleaseManager = true
		case identity.RoleExecutive:
			hasExecutive = true
		}
	}
	if !hasSuperAdmin || hasReleaseManager || hasExecutive {
		t.Fatalf("InitOwner roles = %+v; want super_admin with NO release_manager or executive", initRes.Member.Roles)
	}

	// 2. Provision Alice (invited) from Feishu contact data.
	aliceUser := fakeFeishuUser{
		OpenID:       "ou_alice_01",
		UnionID:      "on_alice_01",
		Name:         "Alice",
		Email:        "alice@example.com",
		DepartmentID: "od_eng",
		Locale:       "en-US",
	}
	alice, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: initRes.Member.ID,
		Contact: identity.FeishuUserInfo{
			OpenID:       aliceUser.OpenID,
			UnionID:      aliceUser.UnionID,
			Name:         aliceUser.Name,
			Email:        aliceUser.Email,
			DepartmentID: aliceUser.DepartmentID,
			Locale:       aliceUser.Locale,
		},
	})
	if err != nil {
		t.Fatalf("ProvisionMemberFromFeishu: %v", err)
	}
	if alice.Status != "invited" || alice.Language != "en" {
		t.Fatalf("provisioned alice = %+v, want status=invited language=en", alice)
	}

	// 3. Alice signs in through fake Feishu OAuth (PKCE S256 + state + /auth/feishu/callback + CompleteLogin).
	loginResp, finalLoc, err := h.signInViaConnect(
		aliceUser,
		v1.ClientKind_CLIENT_KIND_MACOS,
		v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{
			ClientKind:      v1.ClientKind_CLIENT_KIND_MACOS,
			AppVersion:      "1.0.0",
			DeviceName:      "Alice MacBook Pro",
			ReauthPublicKey: makeTestP256SPKI(t),
		},
		0,
	)
	if err != nil {
		t.Fatalf("Alice CompleteLogin: %v", err)
	}
	if !strings.HasPrefix(finalLoc, "guildhall://auth?") {
		t.Fatalf("app scheme redirect = %q, want guildhall://auth?...", finalLoc)
	}
	if loginResp.GetMemberId() != alice.ID || loginResp.GetDeviceId() == "" {
		t.Fatalf("loginResp member/device = %s / %s", loginResp.GetMemberId(), loginResp.GetDeviceId())
	}
	if !strings.HasPrefix(loginResp.GetAccessToken(), "gh1.") {
		t.Fatalf("access token format = %q, want gh1. prefix", loginResp.GetAccessToken())
	}
	if !h.broker.hasToken(alice.ID) {
		t.Fatalf("expected Feishu user token stored in TokenBroker")
	}
	if !h.audit.hasAction("member.activated") || !h.audit.hasAction("auth.login") {
		t.Fatalf("missing member.activated/auth.login audit rows: %+v", h.audit.all())
	}
	// Check 15 min access token and 30 day refresh token lifetimes.
	accessTTL := time.Duration(loginResp.GetAccessExpiresAt()-h.clock.Now().UnixMilli()) * time.Millisecond
	refreshTTL := time.Duration(loginResp.GetRefreshExpiresAt()-h.clock.Now().UnixMilli()) * time.Millisecond
	if accessTTL != 15*time.Minute {
		t.Fatalf("access TTL = %v, want 15m", accessTTL)
	}
	if refreshTTL != 30*24*time.Hour {
		t.Fatalf("refresh TTL = %v, want 30d", refreshTTL)
	}

	// 4. Verify Alice's access token and GetMe before release_manager grant.
	sess, err := h.svc.VerifyAccessToken(ctx, loginResp.GetAccessToken())
	if err != nil {
		t.Fatalf("VerifyAccessToken: %v", err)
	}
	if sess.MemberID != alice.ID || sess.DeviceID != loginResp.GetDeviceId() || sess.ClientKind != identity.ClientKindMacOS {
		t.Fatalf("unexpected session: %+v", sess)
	}

	meBefore, err := h.meCli.GetMe(bearerCtx(ctx, loginResp.GetAccessToken()), &v1.GetMeRequest{})
	if err != nil {
		t.Fatalf("GetMe before grant: %v", err)
	}
	if meBefore.GetIsOwner() {
		t.Fatalf("Alice should not be owner")
	}
	for _, r := range meBefore.GetRoles() {
		if r.GetRole() == v1.Role_ROLE_RELEASE_MANAGER {
			t.Fatalf("Alice unexpectedly has release_manager before grant")
		}
	}

	// 5. Owner signs in and grants release_manager to Alice via Connect AdminService.GrantRole.
	ownerLogin, _, err := h.signInViaConnect(
		ownerUser,
		v1.ClientKind_CLIENT_KIND_MACOS,
		v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS, DeviceName: "Owner Mac"},
		0,
	)
	if err != nil {
		t.Fatalf("Owner sign-in: %v", err)
	}

	grantResp, err := h.adminCli.GrantRole(bearerCtx(ctx, ownerLogin.GetAccessToken()), &v1.GrantRoleRequest{
		MemberId: alice.ID,
		Role:     v1.Role_ROLE_RELEASE_MANAGER,
		Scope:    "all",
		Reason:   "Designated release manager for iOS and Android releases",
	})
	if err != nil {
		t.Fatalf("GrantRole(release_manager): %v", err)
	}
	if grantResp.GetGrant().GetRole() != v1.Role_ROLE_RELEASE_MANAGER {
		t.Fatalf("GrantRole returned %+v", grantResp.GetGrant())
	}
	if !h.audit.hasAction("role.granted") {
		t.Fatalf("expected role.granted audit row")
	}

	// 6. Because GrantRole bumped Alice's roles_version, Alice's old access token is refused with token_expired.
	_, err = h.meCli.GetMe(bearerCtx(ctx, loginResp.GetAccessToken()), &v1.GetMeRequest{})
	code, reason := connectErrorReason(t, err)
	if code != connect.CodeUnauthenticated || reason != identity.ReasonTokenExpired {
		t.Fatalf("stale access token after role change: got (%v, %q), want (unauthenticated, token_expired)", code, reason)
	}

	// 7. Alice refreshes using R1 -> receives fresh A2 and rotated R2.
	r1 := loginResp.GetRefreshToken()
	refResp, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: r1,
		DeviceId:     loginResp.GetDeviceId(),
	})
	if err != nil {
		t.Fatalf("Refresh(R1): %v", err)
	}
	a2 := refResp.GetAccessToken()
	r2 := refResp.GetRefreshToken()
	if r2 == r1 || a2 == "" {
		t.Fatalf("expected rotated refresh token and new access token")
	}

	// 8. GetMe with A2 now includes release_manager in GetMe.roles!
	meAfter, err := h.meCli.GetMe(bearerCtx(ctx, a2), &v1.GetMeRequest{})
	if err != nil {
		t.Fatalf("GetMe after grant+refresh: %v", err)
	}
	foundRM := false
	for _, r := range meAfter.GetRoles() {
		if r.GetRole() == v1.Role_ROLE_RELEASE_MANAGER && r.GetScope() == "all" {
			foundRM = true
			if r.GetSourceGrant().GetGrantId() != identity.FormatGrantID(alice.ID, identity.RoleReleaseManager, "all") {
				t.Errorf("unexpected grant_id %q", r.GetSourceGrant().GetGrantId())
			}
		}
	}
	if !foundRM {
		t.Fatalf("expected release_manager in GetMe.roles, got %+v", meAfter.GetRoles())
	}

	// 9. Reuse detection: replaying old refresh token R1 immediately revokes Alice's device!
	_, err = h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: r1,
		DeviceId:     loginResp.GetDeviceId(),
	})
	code, reason = connectErrorReason(t, err)
	if code != connect.CodeUnauthenticated || reason != identity.ReasonDeviceRevoked {
		t.Fatalf("replayed R1: got (%v, %q), want (unauthenticated, device_revoked)", code, reason)
	}
	if !h.audit.hasAction("auth.refresh_reuse") {
		t.Fatalf("expected auth.refresh_reuse audit row")
	}
	if !h.reauth.wasDeviceRevoked(loginResp.GetDeviceId()) {
		t.Fatalf("expected Reauthorizer.RevokeDevice called for %s", loginResp.GetDeviceId())
	}

	// 10. Both A2 and R2 are now rejected with device_revoked!
	_, err = h.meCli.GetMe(bearerCtx(ctx, a2), &v1.GetMeRequest{})
	code, reason = connectErrorReason(t, err)
	if code != connect.CodeUnauthenticated || reason != identity.ReasonDeviceRevoked {
		t.Fatalf("A2 after reuse revocation: got (%v, %q), want (unauthenticated, device_revoked)", code, reason)
	}
	_, err = h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: r2,
		DeviceId:     loginResp.GetDeviceId(),
	})
	code, reason = connectErrorReason(t, err)
	if code != connect.CodeUnauthenticated || reason != identity.ReasonDeviceRevoked {
		t.Fatalf("R2 after reuse revocation: got (%v, %q), want (unauthenticated, device_revoked)", code, reason)
	}

	// 11. Verify zero secret/token leakage into logs or audit details.
	auditJSON, _ := json.Marshal(h.audit.all())
	combined := h.logs.String() + string(auditJSON)
	for _, secret := range []string{testAppSecret, r1, r2, a2, loginResp.GetAccessToken(), "u_access_secret_", "u_refresh_secret_"} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked into logs or audit output", secret)
		}
	}
}

func TestRefreshReuseSurvivesRestartAndForgedTokenDoesNotRevoke(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	u := fakeFeishuUser{OpenID: "ou_bob", Name: "Bob", Locale: "en"}
	_, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Org", FeishuOpenID: u.OpenID, Name: u.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	login, _, err := h.signInViaConnect(u, v1.ClientKind_CLIENT_KIND_WINDOWS, v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_WINDOWS}, 54321)
	if err != nil {
		t.Fatal(err)
	}
	r1 := login.GetRefreshToken()
	devID := login.GetDeviceId()

	// Garbage / forged refresh token must fail without revoking the legitimate device.
	_, err = h.svc.Refresh(ctx, identity.RefreshInput{
		RefreshToken: "ghr1." + devID + ".9999999999999.forgednonce.AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		DeviceID:     devID,
	})
	if !errors.Is(err, identity.ErrTokenExpired) {
		t.Fatalf("forged token err = %v, want ErrTokenExpired", err)
	}
	// Legitimate rotation still succeeds!
	ref1, err := h.svc.Refresh(ctx, identity.RefreshInput{RefreshToken: r1, DeviceID: devID})
	if err != nil {
		t.Fatalf("legitimate Refresh after forged attempt failed: %v", err)
	}

	// Simulate hub restart with a brand-new identity.Service on the same SQLite DB & SessionKey.
	restarted, err := identity.New(ctx, h.st, identity.ServiceConfig{
		SessionKey:  h.sessionK,
		CallbackURL: h.hubSrv.URL + "/auth/feishu/callback",
	}, identity.Deps{Now: h.clock.Now, Audit: h.audit})
	if err != nil {
		t.Fatalf("restart identity.New: %v", err)
	}

	// Replaying R1 after restart MUST still trigger reuse revocation!
	_, err = restarted.Refresh(ctx, identity.RefreshInput{RefreshToken: r1, DeviceID: devID})
	if !errors.Is(err, identity.ErrDeviceRevoked) {
		t.Fatalf("replayed R1 after restart = %v, want ErrDeviceRevoked", err)
	}
	// And R2 is now revoked too.
	_, err = restarted.Refresh(ctx, identity.RefreshInput{RefreshToken: ref1.RefreshToken, DeviceID: devID})
	if !errors.Is(err, identity.ErrDeviceRevoked) {
		t.Fatalf("R2 after reuse revocation = %v, want ErrDeviceRevoked", err)
	}
}

func TestLoginDeniedUnprovisionedDeactivatedAndReauth(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	owner := fakeFeishuUser{OpenID: "ou_owner2", Name: "Owner", Locale: "zh-Hans"}
	_, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Org", FeishuOpenID: owner.OpenID, Name: owner.Name,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unprovisioned Feishu user -> permission_denied/not_provisioned.
	stranger := fakeFeishuUser{OpenID: "ou_stranger", UnionID: "on_stranger", Name: "Stranger", Email: "s@example.com"}
	_, _, err = h.signInViaConnect(stranger, v1.ClientKind_CLIENT_KIND_MACOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS}, 0)
	code, reason := connectErrorReason(t, err)
	if code != connect.CodePermissionDenied || reason != identity.ReasonNotProvisioned {
		t.Fatalf("unprovisioned login: got (%v, %q), want (permission_denied, not_provisioned)", code, reason)
	}
	if !h.audit.hasAction("auth.not_provisioned") {
		t.Fatalf("expected auth.not_provisioned audit event")
	}

	// 2. Deactivated member -> permission_denied/member_deactivated.
	deactUser := fakeFeishuUser{OpenID: "ou_deact", Name: "Former"}
	deactMember, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		Contact: identity.FeishuUserInfo{OpenID: deactUser.OpenID, Name: deactUser.Name},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE member SET status = 'deactivated' WHERE id = ?`, deactMember.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err = h.signInViaConnect(deactUser, v1.ClientKind_CLIENT_KIND_MACOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS}, 0)
	code, reason = connectErrorReason(t, err)
	if code != connect.CodePermissionDenied || reason != identity.ReasonMemberDeactivated {
		t.Fatalf("deactivated login: got (%v, %q), want (permission_denied, member_deactivated)", code, reason)
	}

	// 3. H5 REAUTH flow passes prompt=consent and sets reauth_at.
	reauthResp, reauthLoc, err := h.signInViaConnect(owner, v1.ClientKind_CLIENT_KIND_H5, v1.RedirectKind_REDIRECT_KIND_REAUTH,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_H5}, 0)
	if err != nil {
		t.Fatalf("H5 REAUTH CompleteLogin: %v", err)
	}
	if !strings.HasPrefix(reauthLoc, "/app/auth/reauth?") {
		t.Fatalf("REAUTH redirect = %q, want /app/auth/reauth?...", reauthLoc)
	}
	if reauthResp.ReauthAt == nil || *reauthResp.ReauthAt == 0 {
		t.Fatalf("expected reauth_at populated on REAUTH CompleteLogin")
	}
	h.feishuSrv.mu.Lock()
	prompt := h.feishuSrv.lastAuthQuery.Get("prompt")
	h.feishuSrv.mu.Unlock()
	if prompt != "consent" {
		t.Fatalf("REAUTH authorize prompt = %q, want consent", prompt)
	}

	// 4. Loopback redirect builds http://127.0.0.1:<port>/cb.
	_, loopLoc, err := h.signInViaConnect(owner, v1.ClientKind_CLIENT_KIND_WINDOWS, v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_WINDOWS}, 49152)
	if err != nil {
		t.Fatalf("loopback login: %v", err)
	}
	if !strings.HasPrefix(loopLoc, "http://127.0.0.1:49152/cb?") {
		t.Fatalf("loopback redirect = %q", loopLoc)
	}
}

func TestTokenExpiryDevicesLogoutAndRevoke(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	ownerUser := fakeFeishuUser{OpenID: "ou_own", Name: "Owner"}
	initRes, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Org", FeishuOpenID: ownerUser.OpenID, Name: ownerUser.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	bobUser := fakeFeishuUser{OpenID: "ou_bob2", Name: "Bob"}
	bob, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: initRes.Member.ID,
		Contact: identity.FeishuUserInfo{OpenID: bobUser.OpenID, Name: bobUser.Name},
	})
	if err != nil {
		t.Fatal(err)
	}

	ownerLogin, _, err := h.signInViaConnect(ownerUser, v1.ClientKind_CLIENT_KIND_MACOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS, DeviceName: "Owner Mac"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	bobMac, _, err := h.signInViaConnect(bobUser, v1.ClientKind_CLIENT_KIND_MACOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS, DeviceName: "Bob Mac"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	bobPhone, _, err := h.signInViaConnect(bobUser, v1.ClientKind_CLIENT_KIND_IOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_IOS, DeviceName: "Bob iPhone", ReauthPublicKey: makeTestP256SPKI(t)}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Bob lists own devices -> 2 devices, one marked current, iPhone has reauth key.
	listResp, err := h.authCli.ListDevices(bearerCtx(ctx, bobMac.GetAccessToken()), &v1.ListDevicesRequest{})
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(listResp.GetDevices()) != 2 {
		t.Fatalf("Bob device count = %d, want 2", len(listResp.GetDevices()))
	}
	var currentCount, reauthKeyCount int
	for _, d := range listResp.GetDevices() {
		if d.GetIsCurrent() {
			currentCount++
		}
		if d.GetHasReauthKey() {
			reauthKeyCount++
		}
	}
	if currentCount != 1 || reauthKeyCount != 1 {
		t.Fatalf("currentCount=%d reauthKeyCount=%d, want 1 and 1", currentCount, reauthKeyCount)
	}

	// Non-admin Bob cannot list or revoke Owner's devices.
	_, err = h.authCli.ListDevices(bearerCtx(ctx, bobMac.GetAccessToken()), &v1.ListDevicesRequest{MemberId: initRes.Member.ID})
	code, reason := connectErrorReason(t, err)
	if code != connect.CodePermissionDenied || reason != identity.ReasonRole {
		t.Fatalf("non-admin ListDevices other: (%v, %q)", code, reason)
	}
	_, err = h.authCli.RevokeDevice(bearerCtx(ctx, bobMac.GetAccessToken()), &v1.RevokeDeviceRequest{DeviceId: ownerLogin.GetDeviceId()})
	code, reason = connectErrorReason(t, err)
	if code != connect.CodePermissionDenied || reason != identity.ReasonRole {
		t.Fatalf("non-admin RevokeDevice other: (%v, %q)", code, reason)
	}

	// Admin/owner revokes Bob's phone -> Bob's phone access token immediately fails with device_revoked.
	revResp, err := h.authCli.RevokeDevice(bearerCtx(ctx, ownerLogin.GetAccessToken()), &v1.RevokeDeviceRequest{DeviceId: bobPhone.GetDeviceId()})
	if err != nil {
		t.Fatalf("admin RevokeDevice: %v", err)
	}
	if revResp.GetDevice().RevokedAt == nil {
		t.Fatalf("expected RevokedAt set")
	}
	if _, err := h.svc.VerifyAccessToken(ctx, bobPhone.GetAccessToken()); !errors.Is(err, identity.ErrDeviceRevoked) {
		t.Fatalf("VerifyAccessToken after revoke = %v, want ErrDeviceRevoked", err)
	}

	// Bob logs out on his Mac.
	if _, err := h.authCli.Logout(bearerCtx(ctx, bobMac.GetAccessToken()), &v1.LogoutRequest{}); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, err := h.svc.VerifyAccessToken(ctx, bobMac.GetAccessToken()); !errors.Is(err, identity.ErrDeviceRevoked) {
		t.Fatalf("VerifyAccessToken after logout = %v, want ErrDeviceRevoked", err)
	}

	// Access token expires after 15m, refresh still works; refresh expires after 30d.
	h.clock.Advance(16 * time.Minute)
	if _, err := h.svc.VerifyAccessToken(ctx, ownerLogin.GetAccessToken()); !errors.Is(err, identity.ErrTokenExpired) {
		t.Fatalf("VerifyAccessToken after 16m = %v, want ErrTokenExpired", err)
	}
	refreshed, err := h.svc.Refresh(ctx, identity.RefreshInput{
		RefreshToken: ownerLogin.GetRefreshToken(),
		DeviceID:     ownerLogin.GetDeviceId(),
	})
	if err != nil {
		t.Fatalf("Refresh after 16m failed: %v", err)
	}
	h.clock.Advance(31 * 24 * time.Hour)
	if _, err := h.svc.Refresh(ctx, identity.RefreshInput{
		RefreshToken: refreshed.RefreshToken,
		DeviceID:     ownerLogin.GetDeviceId(),
	}); !errors.Is(err, identity.ErrTokenExpired) {
		t.Fatalf("Refresh after 31d = %v, want ErrTokenExpired", err)
	}
	_ = bob
}

func TestRolesHierarchyProtectionAndExpiry(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	initRes, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Org", FeishuOpenID: "ou_owner", Name: "Owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerID := initRes.Member.ID

	// Solo mode (only 1 active member): owner may self-grant release_manager.
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: ownerID, MemberID: ownerID, Role: identity.RoleReleaseManager, Scope: "all", Reason: "solo company setup",
	}); err != nil {
		t.Fatalf("solo self-grant failed: %v", err)
	}

	// Add active admin and active developer.
	adminM, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerID, Status: "active", Contact: identity.FeishuUserInfo{OpenID: "ou_admin", Name: "Admin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	devM, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: ownerID, Status: "active", Contact: identity.FeishuUserInfo{OpenID: "ou_dev", Name: "Dev"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: ownerID, MemberID: adminM.ID, Role: identity.RoleAdmin, Scope: "all", Reason: "platform admin",
	}); err != nil {
		t.Fatalf("grant admin: %v", err)
	}

	// Multi-member self-grant refused with self_grant.
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: adminM.ID, MemberID: adminM.ID, Role: identity.RoleReleaseManager, Scope: "all", Reason: "self grant attempt",
	}); !errors.Is(err, identity.ErrSelfGrant) {
		t.Fatalf("self-grant err = %v, want ErrSelfGrant", err)
	}

	// Plain admin cannot grant admin, executive, or super_admin (super_admin_only).
	for _, r := range []identity.Role{identity.RoleAdmin, identity.RoleExecutive, identity.RoleSuperAdmin} {
		if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
			ActorID: adminM.ID, MemberID: devM.ID, Role: r, Scope: "all", Reason: "escalation attempt",
		}); !errors.Is(err, identity.ErrSuperAdminOnly) {
			t.Fatalf("admin granting %s: err = %v, want ErrSuperAdminOnly", r, err)
		}
	}

	// Plain admin CAN grant lead (project), dept_lead (department), release_manager (all).
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: adminM.ID, MemberID: devM.ID, Role: identity.RoleLead, Scope: "project:prj_1", Reason: "project lead",
	}); err != nil {
		t.Fatalf("admin grant lead: %v", err)
	}
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: adminM.ID, MemberID: devM.ID, Role: identity.RoleDeptLead, Scope: "department:od_eng", Reason: "dept lead",
	}); err != nil {
		t.Fatalf("admin grant dept_lead: %v", err)
	}

	// Project lead on prj_1 can grant developer on prj_1, NOT on prj_2.
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: devM.ID, MemberID: adminM.ID, Role: identity.RoleDeveloper, Scope: "project:prj_1", Reason: "coding access",
	}); err != nil {
		t.Fatalf("lead grant developer in own project: %v", err)
	}
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: devM.ID, MemberID: adminM.ID, Role: identity.RoleDeveloper, Scope: "project:prj_2", Reason: "wrong project",
	}); !errors.Is(err, identity.ErrGrantNotAllowed) {
		t.Fatalf("lead grant developer in other project = %v, want ErrGrantNotAllowed", err)
	}

	// Invalid scopes and legacy "owner" role rejected.
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: ownerID, MemberID: devM.ID, Role: identity.Role("owner"), Scope: "all", Reason: "bad role",
	}); !errors.Is(err, identity.ErrInvalidArgument) {
		t.Fatalf("legacy owner role err = %v, want ErrInvalidArgument", err)
	}
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: ownerID, MemberID: devM.ID, Role: identity.RoleReleaseManager, Scope: "project:prj_1", Reason: "wrong scope",
	}); !errors.Is(err, identity.ErrInvalidArgument) {
		t.Fatalf("release_manager project scope err = %v, want ErrInvalidArgument", err)
	}

	// Owner's super_admin grant is protected (owner_protected).
	if err := h.svc.RevokeRole(ctx, identity.RevokeRoleInput{
		ActorID: ownerID, MemberID: ownerID, Role: identity.RoleSuperAdmin, Scope: "all", Reason: "cannot drop",
	}); !errors.Is(err, identity.ErrOwnerProtected) {
		t.Fatalf("revoke owner super_admin = %v, want ErrOwnerProtected", err)
	}

	// Timed grant expires automatically on read.
	expAt := h.clock.Now().Add(1 * time.Hour).UnixMilli()
	if _, err := h.svc.GrantRole(ctx, identity.GrantRoleInput{
		ActorID: ownerID, MemberID: devM.ID, Role: identity.RoleExecutive, Scope: "all", ExpiresAt: &expAt, Reason: "temp executive",
	}); err != nil {
		t.Fatalf("timed executive grant: %v", err)
	}
	h.clock.Advance(2 * time.Hour)
	activeGrants, err := h.svc.RolesOf(ctx, devM.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range activeGrants {
		if g.Role == identity.RoleExecutive {
			t.Fatalf("expired executive grant still returned by RolesOf")
		}
	}
	defs, allGrants, err := h.svc.ListRoles(ctx, identity.ListRolesFilter{MemberID: devM.ID, IncludeExpired: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(defs) != 9 {
		t.Fatalf("role definitions count = %d, want 9", len(defs))
	}
	foundExpired := false
	for _, g := range allGrants {
		if g.Role == identity.RoleExecutive {
			foundExpired = true
		}
	}
	if !foundExpired {
		t.Fatalf("IncludeExpired=true did not include expired executive grant")
	}

	// Revoking a non-owner's grant succeeds and writes role.revoked.
	if err := h.svc.RevokeRole(ctx, identity.RevokeRoleInput{
		ActorID: ownerID, MemberID: adminM.ID, Role: identity.RoleAdmin, Scope: "all", Reason: "role rotation",
	}); err != nil {
		t.Fatalf("RevokeRole admin: %v", err)
	}
	if !h.audit.hasAction("role.revoked") {
		t.Fatalf("expected role.revoked audit event")
	}
}

func TestFeishuOrgSyncUpdatesLeaversAndOwnerProtection(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	ownerUser := fakeFeishuUser{OpenID: "ou_sync_owner", Name: "Owner Old", DepartmentID: "od_1"}
	initRes, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Org", FeishuOpenID: ownerUser.OpenID, Name: ownerUser.Name, DepartmentID: ownerUser.DepartmentID,
	})
	if err != nil {
		t.Fatal(err)
	}
	carolUser := fakeFeishuUser{OpenID: "ou_carol", UnionID: "on_carol", Name: "Carol Old", DepartmentID: "od_1"}
	carol, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: initRes.Member.ID, Contact: identity.FeishuUserInfo{OpenID: carolUser.OpenID, Name: carolUser.Name, DepartmentID: carolUser.DepartmentID},
	})
	if err != nil {
		t.Fatal(err)
	}
	daveUser := fakeFeishuUser{OpenID: "ou_dave", UnionID: "on_dave", Name: "Dave", DepartmentID: "od_1"}
	dave, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: initRes.Member.ID, Contact: identity.FeishuUserInfo{OpenID: daveUser.OpenID, Name: daveUser.Name, DepartmentID: daveUser.DepartmentID},
	})
	if err != nil {
		t.Fatal(err)
	}
	daveLogin, _, err := h.signInViaConnect(daveUser, v1.ClientKind_CLIENT_KIND_MACOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS}, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Org directory (paginated across 2 pages because orgPageSize=2):
	// - Owner renamed & moved department (later also tested as resigned)
	// - Carol renamed & moved department
	// - Dave resigned -> must be deactivated, devices/grants/tokens revoked, member_left alert raised
	// - Eve unknown -> MUST NOT be created!
	h.feishuSrv.setOrgUsers([]fakeFeishuUser{
		{OpenID: ownerUser.OpenID, Name: "Owner New", DepartmentID: "od_exec"},
		{OpenID: carolUser.OpenID, UnionID: carolUser.UnionID, Name: "Carol New", DepartmentID: "od_eng"},
		{OpenID: daveUser.OpenID, UnionID: daveUser.UnionID, Name: "Dave", IsResigned: true},
		{OpenID: "ou_eve_unprovisioned", Name: "Eve Stranger", DepartmentID: "od_eng"},
	})

	rep, err := h.svc.SyncFeishuOrg(ctx)
	if err != nil {
		t.Fatalf("SyncFeishuOrg: %v", err)
	}
	if rep.Checked != 3 || rep.Updated != 2 || rep.Deactivated != 1 {
		t.Fatalf("unexpected sync report: %+v", rep)
	}

	carolAfter, err := h.svc.GetMember(ctx, carol.ID)
	if err != nil {
		t.Fatal(err)
	}
	if carolAfter.Name != "Carol New" || carolAfter.DepartmentID != "od_eng" {
		t.Fatalf("Carol not updated: %+v", carolAfter)
	}

	daveAfter, err := h.svc.GetMember(ctx, dave.ID)
	if err != nil {
		t.Fatal(err)
	}
	if daveAfter.Status != "deactivated" || daveAfter.DeactivatedBy != "guildhall-hub" || len(daveAfter.Roles) != 0 {
		t.Fatalf("Dave not cleanly deactivated: %+v", daveAfter)
	}
	if _, err := h.svc.VerifyAccessToken(ctx, daveLogin.GetAccessToken()); !errors.Is(err, identity.ErrDeviceRevoked) {
		t.Fatalf("Dave's token after leaver sync = %v, want ErrDeviceRevoked", err)
	}
	if !h.alerts.hasKind("member_left") {
		t.Fatalf("expected member_left info alert")
	}
	if h.broker.hasToken(dave.ID) {
		t.Fatalf("expected Dave's Feishu token deleted from TokenBroker")
	}

	// Verify Eve was NEVER auto-created.
	var memberCount int
	if err := h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM member`).Scan(&memberCount)
	}); err != nil {
		t.Fatal(err)
	}
	if memberCount != 3 {
		t.Fatalf("member count = %d, want 3 (org sync must never create members)", memberCount)
	}

	// Owner reported resigned in Feishu -> MUST stay active and raise warning alert!
	h.feishuSrv.setOrgUsers([]fakeFeishuUser{
		{OpenID: ownerUser.OpenID, Name: "Owner New", IsResigned: true},
	})
	rep2, err := h.svc.SyncFeishuOrg(ctx)
	if err != nil {
		t.Fatalf("SyncFeishuOrg owner resigned: %v", err)
	}
	if rep2.OwnerAlerts != 1 || rep2.Deactivated != 0 {
		t.Fatalf("owner resigned report = %+v, want OwnerAlerts=1 Deactivated=0", rep2)
	}
	ownerAfter, err := h.svc.GetMember(ctx, initRes.Member.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ownerAfter.Status != "active" {
		t.Fatalf("owner was deactivated by org sync!")
	}

	// Feishu failure raises feishu_sync_failed alert.
	h.feishuSrv.mu.Lock()
	h.feishuSrv.failOrgSync = true
	h.feishuSrv.mu.Unlock()
	if _, err := h.svc.SyncFeishuOrg(ctx); !errors.Is(err, identity.ErrFeishuUnreachable) {
		t.Fatalf("expected ErrFeishuUnreachable on org sync failure, got %v", err)
	}
	if !h.alerts.hasKind("feishu_sync_failed") {
		t.Fatalf("expected feishu_sync_failed alert")
	}
}

func TestFeishuClientTenantConfigAndSecretRedaction(t *testing.T) {
	// Default APIBase is China tenant https://open.feishu.cn (Q3).
	cnClient, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{AppID: "cli_cn", AppSecret: "s3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	if cnClient.APIBase() != config.DefaultFeishuAPIBase {
		t.Fatalf("default api_base = %q, want %q", cnClient.APIBase(), config.DefaultFeishuAPIBase)
	}

	// Switching to Lark international tenant requires only changing APIBase.
	larkClient, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
		APIBase:   "https://open.larksuite.com/",
		AppID:     "cli_lark",
		AppSecret: "lark_secret_value",
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := larkClient.AuthorizeURL(identity.FeishuAuthorizeParams{
		State: "st1", CodeChallenge: "ch1", RedirectURI: "https://hub.ts.net/auth/feishu/callback",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "https://open.larksuite.com/open-apis/authen/v1/authorize?") {
		t.Fatalf("Lark authorize URL = %q", u)
	}

	// Secret redaction on config and user tokens.
	cfg := identity.FeishuHTTPConfig{APIBase: config.DefaultFeishuAPIBase, AppID: "cli_1", AppSecret: "topsecret123"}
	if strings.Contains(cfg.String(), "topsecret123") {
		t.Fatalf("FeishuHTTPConfig.String leaked AppSecret: %s", cfg.String())
	}
	tok := identity.FeishuUserToken{AccessToken: "at_secret", RefreshToken: "rt_secret"}
	if strings.Contains(tok.String(), "at_secret") || strings.Contains(tok.GoString(), "rt_secret") {
		t.Fatalf("FeishuUserToken leaked secrets: %s / %#v", tok.String(), tok)
	}
}

func TestCallbackReplayOneTimeCodeReplayPKCEAndFeishuDown(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	u := fakeFeishuUser{OpenID: "ou_pkce", Name: "PKCE User", Locale: "en"}
	if _, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Org", FeishuOpenID: u.OpenID, Name: u.Name,
	}); err != nil {
		t.Fatal(err)
	}
	h.feishuSrv.setNextUser(u)

	// Client-side PKCE challenge/verifier check + single-use state & one-time code checks.
	clientVerifier, clientChallenge, err := identity.GeneratePKCE()
	if err != nil {
		t.Fatal(err)
	}
	start, err := h.svc.StartFeishuLogin(ctx, identity.StartFeishuLoginInput{
		Platform:            identity.ClientKindMacOS,
		RedirectKind:        identity.RedirectKindAppScheme,
		ClientCodeChallenge: clientChallenge,
	})
	if err != nil {
		t.Fatal(err)
	}
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	r1, err := noRedirect.Get(start.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = r1.Body.Close()
	cbURL := r1.Header.Get("Location")

	r2, err := noRedirect.Get(cbURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = r2.Body.Close()
	if r2.StatusCode != http.StatusFound {
		t.Fatalf("first callback = %d, want 302", r2.StatusCode)
	}
	// Replaying the same callback URL (consumed state) must fail with 400.
	rReplay, err := noRedirect.Get(cbURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = rReplay.Body.Close()
	if rReplay.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed callback state status = %d, want 400", rReplay.StatusCode)
	}

	locURL, err := url.Parse(r2.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	otc := locURL.Query().Get("code")

	// Wrong verifier consumes the code and returns ErrTokenExpired.
	if _, err := h.svc.CompleteLogin(ctx, identity.CompleteLoginInput{
		OneTimeCode:  otc,
		CodeVerifier: "wrong_verifier_value_that_is_at_least_43_characters_long",
		DeviceInfo:   identity.DeviceInfo{ClientKind: identity.ClientKindMacOS},
	}); !errors.Is(err, identity.ErrTokenExpired) {
		t.Fatalf("wrong PKCE verifier err = %v, want ErrTokenExpired", err)
	}
	// Replaying the consumed one-time code even with the right verifier must fail.
	if _, err := h.svc.CompleteLogin(ctx, identity.CompleteLoginInput{
		OneTimeCode:  otc,
		CodeVerifier: clientVerifier,
		DeviceInfo:   identity.DeviceInfo{ClientKind: identity.ClientKindMacOS},
	}); !errors.Is(err, identity.ErrTokenExpired) {
		t.Fatalf("replayed one_time_code err = %v, want ErrTokenExpired", err)
	}

	// Fresh login with matching client PKCE verifier succeeds.
	start2, err := h.svc.StartFeishuLogin(ctx, identity.StartFeishuLoginInput{
		Platform:            identity.ClientKindMacOS,
		RedirectKind:        identity.RedirectKindAppScheme,
		ClientCodeChallenge: clientChallenge,
	})
	if err != nil {
		t.Fatal(err)
	}
	r3, err := noRedirect.Get(start2.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = r3.Body.Close()
	r4, err := noRedirect.Get(r3.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r4.Body.Close()
	loc2, _ := url.Parse(r4.Header.Get("Location"))
	if _, err := h.svc.CompleteLogin(ctx, identity.CompleteLoginInput{
		OneTimeCode:  loc2.Query().Get("code"),
		CodeVerifier: clientVerifier,
		DeviceInfo:   identity.DeviceInfo{ClientKind: identity.ClientKindMacOS},
	}); err != nil {
		t.Fatalf("CompleteLogin with matching PKCE verifier failed: %v", err)
	}

	// When Feishu token exchange fails, /auth/feishu/callback returns 503 feishu_unreachable.
	h.feishuSrv.mu.Lock()
	h.feishuSrv.failExchange = true
	h.feishuSrv.mu.Unlock()
	start3, err := h.svc.StartFeishuLogin(ctx, identity.StartFeishuLoginInput{
		Platform:     identity.ClientKindMacOS,
		RedirectKind: identity.RedirectKindAppScheme,
	})
	if err != nil {
		t.Fatal(err)
	}
	r5, err := noRedirect.Get(start3.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = r5.Body.Close()
	r6, err := noRedirect.Get(r5.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	_ = r6.Body.Close()
	if r6.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("callback with Feishu down status = %d, want 503", r6.StatusCode)
	}
}

func TestRunOrgSyncLoopListRolesRPCAndLastSuperAdmin(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()

	ownerUser := fakeFeishuUser{OpenID: "ou_loop_owner", Name: "Owner"}
	initRes, err := h.svc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Org", FeishuOpenID: ownerUser.OpenID, Name: ownerUser.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	memberUser := fakeFeishuUser{OpenID: "ou_loop_mem", Name: "Before Sync", DepartmentID: "od_old"}
	mem, err := h.svc.ProvisionMemberFromFeishu(ctx, identity.ProvisionFromFeishuInput{
		ActorID: initRes.Member.ID, Status: "active",
		Contact: identity.FeishuUserInfo{OpenID: memberUser.OpenID, Name: memberUser.Name, DepartmentID: memberUser.DepartmentID},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Test AdminService.ListRoles over Connect RPC (admin vs non-admin).
	ownerLogin, _, err := h.signInViaConnect(ownerUser, v1.ClientKind_CLIENT_KIND_MACOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS}, 0)
	if err != nil {
		t.Fatal(err)
	}
	memLogin, _, err := h.signInViaConnect(memberUser, v1.ClientKind_CLIENT_KIND_MACOS, v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
		&v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS}, 0)
	if err != nil {
		t.Fatal(err)
	}

	listResp, err := h.adminCli.ListRoles(bearerCtx(ctx, ownerLogin.GetAccessToken()), &v1.ListRolesRequest{})
	if err != nil {
		t.Fatalf("admin ListRoles: %v", err)
	}
	if len(listResp.GetDefinitions()) != 9 || len(listResp.GetGrants()) < 3 {
		t.Fatalf("ListRoles defs=%d grants=%d", len(listResp.GetDefinitions()), len(listResp.GetGrants()))
	}
	// Non-admin listing all roles is denied; listing own roles is allowed.
	_, err = h.adminCli.ListRoles(bearerCtx(ctx, memLogin.GetAccessToken()), &v1.ListRolesRequest{})
	code, reason := connectErrorReason(t, err)
	if code != connect.CodePermissionDenied || reason != identity.ReasonRole {
		t.Fatalf("non-admin ListRoles all: (%v, %q)", code, reason)
	}
	ownList, err := h.adminCli.ListRoles(bearerCtx(ctx, memLogin.GetAccessToken()), &v1.ListRolesRequest{MemberId: mem.ID})
	if err != nil || len(ownList.GetGrants()) != 1 {
		t.Fatalf("member ListRoles own: err=%v grants=%d", err, len(ownList.GetGrants()))
	}

	// PairWall without WallPairer wired returns CodeUnimplemented.
	_, err = h.authCli.PairWall(ctx, &v1.PairWallRequest{PairingCode: "123456"})
	code, _ = connectErrorReason(t, err)
	if code != connect.CodeUnimplemented {
		t.Fatalf("PairWall unwired code = %v, want unimplemented", code)
	}

	// Test last_super_admin protection directly on a non-owner sole active super_admin.
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `DELETE FROM hub_owner`); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.svc.RevokeRole(ctx, identity.RevokeRoleInput{
		ActorID: initRes.Member.ID, MemberID: initRes.Member.ID, Role: identity.RoleSuperAdmin, Scope: "all", Reason: "last super admin test",
	}); !errors.Is(err, identity.ErrLastSuperAdmin) {
		t.Fatalf("revoke last super_admin = %v, want ErrLastSuperAdmin", err)
	}

	// Test RunOrgSync background loop updates member and exits cleanly on cancel.
	h.feishuSrv.setOrgUsers([]fakeFeishuUser{
		{OpenID: memberUser.OpenID, Name: "After Loop Sync", DepartmentID: "od_new"},
	})
	loopSvc, err := identity.New(ctx, h.st, identity.ServiceConfig{
		SessionKey:      h.sessionK,
		CallbackURL:     h.hubSrv.URL + "/auth/feishu/callback",
		OrgSyncInterval: 20 * time.Millisecond,
	}, identity.Deps{Feishu: h.feishuCli, Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		loopSvc.RunOrgSync(loopCtx)
		close(done)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, err := loopSvc.GetMember(ctx, mem.ID)
		if err == nil && got.Name == "After Loop Sync" && got.DepartmentID == "od_new" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	<-done

	got, err := loopSvc.GetMember(ctx, mem.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "After Loop Sync" || got.DepartmentID != "od_new" {
		t.Fatalf("RunOrgSync did not sync member: %+v", got)
	}
}
