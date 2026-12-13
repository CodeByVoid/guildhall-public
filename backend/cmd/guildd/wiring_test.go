package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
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
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// ---------- Test fakes for hardware probe, Feishu, memory & disk samplers ----------

type fakeProbe struct {
	memBytes uint64
	volBytes uint64
}

func (p fakeProbe) MemBytes() (uint64, error)            { return p.memBytes, nil }
func (p fakeProbe) VolumeBytes(_ string) (uint64, error) { return p.volBytes, nil }

type fakeFeishuClient struct {
	user identity.FeishuUserInfo
	tok  identity.FeishuUserToken
}

func (f *fakeFeishuClient) AuthorizeURL(params identity.FeishuAuthorizeParams) (string, error) {
	u := url.URL{Scheme: "https", Host: "fake.feishu.local", Path: "/authorize"}
	q := u.Query()
	q.Set("state", params.State)
	q.Set("redirect_uri", params.RedirectURI)
	q.Set("code_challenge", params.CodeChallenge)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (f *fakeFeishuClient) ExchangeCode(_ context.Context, code, codeVerifier, _ string) (identity.FeishuUserToken, error) {
	if code == "" || codeVerifier == "" {
		return identity.FeishuUserToken{}, errors.New("code and verifier required")
	}
	return f.tok, nil
}

func (f *fakeFeishuClient) GetUserInfo(_ context.Context, _ string) (identity.FeishuUserInfo, error) {
	return f.user, nil
}

func (f *fakeFeishuClient) ListOrgUsers(_ context.Context) ([]identity.FeishuUserInfo, error) {
	return []identity.FeishuUserInfo{f.user}, nil
}

type fakeMemSampler struct {
	mu     sync.Mutex
	sample mempressure.Sample
}

func (s *fakeMemSampler) Set(sample mempressure.Sample) {
	s.mu.Lock()
	s.sample = sample
	s.mu.Unlock()
}

func (s *fakeMemSampler) Sample(_ context.Context) (mempressure.Sample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.sample
	out.At = time.Now()
	return out, nil
}

type fakeDiskSampler struct {
	mu     sync.Mutex
	sample disk.Sample
}

func (s *fakeDiskSampler) Set(sample disk.Sample) {
	s.mu.Lock()
	s.sample = sample
	s.mu.Unlock()
}

func (s *fakeDiskSampler) Sample(_ context.Context, path string) (disk.Sample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.sample
	out.At = time.Now()
	out.Path = path
	return out, nil
}

func newRandomMasterKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

// bearerTransport adds an Authorization: Bearer header to outgoing Connect RPC calls.
type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (b *bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.base.RoundTrip(req)
}

func newConnectClient(base *http.Transport, baseURL, token string) *connect.Client {
	rt := http.RoundTripper(base)
	if token != "" {
		rt = &bearerTransport{base: base, token: token}
	}
	hc := &http.Client{Transport: rt, Timeout: 10 * time.Second}
	return connect.NewClient(
		connecthttp.NewTransport(hc, baseURL+"/rpc"),
	)
}

func writeWiringConfig(t *testing.T, root, profileName string) string {
	t.Helper()
	p := filepath.Join(root, "guildd.yaml")
	body := fmt.Sprintf(`hub:
  root: %s
  profile: %s
http:
  addr: 127.0.0.1:0
metrics:
  listen: 127.0.0.1:0
feishu:
  app_id: cli_test_app
  callback_url: http://127.0.0.1/auth/feishu/callback
log:
  level: debug
`, root, profileName)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// seedOwnerAndStaleState bootstraps a fresh database with the hub owner, a stale lock from a
// previous boot ID, and a stale Running turn so recovery steps 1–3 can be verified on daemon boot.
func seedOwnerAndStaleState(t *testing.T, cfg config.Config, ownerOpenID, ownerName string) (ownerID string) {
	t.Helper()
	ctx := context.Background()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:      cfg.Store.Path,
		BackupDir: cfg.Store.BackupDir,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}()

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{SessionKey: key}, identity.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName:      "Test Org",
		OrgKind:      "company",
		FeishuOpenID: ownerOpenID,
		Name:         ownerName,
		Email:        "owner@example.com",
		Language:     "en",
	})
	if err != nil {
		t.Fatal(err)
	}

	nowMs := time.Now().UTC().UnixMilli()
	prevBoot := "01PREVBOOT0000000000000000"
	if err := st.Tx(ctx, func(w *store.Writer) error {
		// Seed a stale branch lock held by a previous boot ID (with fencing_token = 7).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO lock (resource, holder_turn_id, holder_boot_id, holder_pid, fencing_token, lease_expires_at, heartbeat_at)
			VALUES (?, 'trn_stale_01', ?, 0, 7, ?, ?)`,
			locks.BranchResource("rep_01", "main"), prevBoot, nowMs+60_000, nowMs); err != nil {
			return err
		}
		// Seed a stale Running turn + thread from the previous boot ID.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (id, title, visibility, creator_id, status, created_at, updated_at)
			VALUES ('thr_stale_01', 'Stale thread', 'private', ?, 'Running', ?, ?)`,
			res.Member.ID, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO turn (id, thread_id, initiator_id, state, boot_id, started_at)
			VALUES ('trn_stale_01', 'thr_stale_01', ?, 'Running', ?, ?)`,
			res.Member.ID, prevBoot, nowMs); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return res.Member.ID
}

func readServerFrame(t *testing.T, ctx context.Context, ws *websocket.Conn) *v1.ServerFrame {
	t.Helper()
	_, raw, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("ws.Read failed: %v", err)
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil {
		t.Fatalf("unmarshal ServerFrame: %v", err)
	}
	return &sf
}

func sendClientFrame(t *testing.T, ctx context.Context, ws *websocket.Conn, cf *v1.ClientFrame) {
	t.Helper()
	raw, err := proto.Marshal(cf)
	if err != nil {
		t.Fatalf("marshal ClientFrame: %v", err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("ws.Write failed: %v", err)
	}
}

func TestFullDaemonBootAndEndToEndWiring(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeWiringConfig(t, root, "plus") // Forced plus on 8 GiB -> refused, runs lean ("8 GB baseline")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	const ownerOpenID = "ou_owner_e2e"
	ownerID := seedOwnerAndStaleState(t, cfg, ownerOpenID, "Alice Owner")

	kc := secrets.NewMemoryKeychainProvider(newRandomMasterKey(t))
	fakeFeishu := &fakeFeishuClient{
		user: identity.FeishuUserInfo{
			OpenID: ownerOpenID,
			Name:   "Alice Owner",
			Email:  "owner@example.com",
		},
		tok: identity.FeishuUserToken{
			AccessToken:      "u-feishu-access-token-secret",
			RefreshToken:     "u-feishu-refresh-token-secret",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(30 * 24 * time.Hour),
			Scope:            "contact:user.base:readonly",
		},
	}
	memSamp := &fakeMemSampler{sample: mempressure.Sample{
		Pressure:        mempressure.PressureNormal,
		UsedBytes:       4 << 30,
		TotalBytes:      8 << 30,
		SwapUsedBytes:   256 << 20,
		CompressedBytes: 512 << 20,
	}}
	diskSamp := &fakeDiskSampler{sample: disk.Sample{
		TotalBytes: 512 * 1000 * 1000 * 1000,
		UsedBytes:  100 * 1000 * 1000 * 1000,
		FreeBytes:  412 * 1000 * 1000 * 1000,
	}}

	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d.configPath = cfgPath
	d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000} // 8 GiB RAM, 512 GB disk
	d.keychain = kc
	d.feishuClient = fakeFeishu
	d.memSampler = memSamp
	d.diskSampler = diskSamp
	d.memPoll = 25 * time.Millisecond
	d.diskPoll = 25 * time.Millisecond

	httpAddrCh := make(chan string, 1)
	metricsAddrCh := make(chan string, 1)
	d.onListen = func(a net.Addr) { httpAddrCh <- a.String() }
	d.onMetricsListen = func(a net.Addr) { metricsAddrCh <- a.String() }

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(runCtx) }()

	var httpAddr, metricsAddr string
	select {
	case httpAddr = <-httpAddrCh:
	case err := <-done:
		cancel()
		t.Fatalf("daemon exited before listening: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for daemon HTTP listener")
	}
	select {
	case metricsAddr = <-metricsAddrCh:
	case <-time.After(5 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for daemon metrics listener")
	}

	baseURL := "http://" + httpAddr
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. /healthz returns 200 JSON with boot_id and recovering=false.
	resp, err := httpClient.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	var h api.HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || h.Status != "ok" || h.BootID != d.bootID || h.Recovering {
		t.Fatalf("/healthz = %d %+v, want 200 ok boot_id=%s recovering=false", resp.StatusCode, h, d.bootID)
	}

	// 2. Verify forced plus on 8 GiB started lean ("8 GB baseline"), audited hub.profile_refused,
	//    persisted hub_profile_history, and published hub.profile on topic "hub".
	if d.caps.Name() != limits.Lean || d.caps.DisplayName() != "8 GB baseline" {
		t.Fatalf("running caps = %s (%q), want lean (8 GB baseline)", d.caps.Name(), d.caps.DisplayName())
	}
	if d.profMgr.Resolved().Refused != "plus" {
		t.Fatalf("resolved.Refused = %q, want plus", d.profMgr.Resolved().Refused)
	}

	var refusedAuditCount int
	var histProfile, histRefused string
	var hubEvType string
	var hubEvPayload []byte
	var hubEvSeq, hubEvAt int64
	var staleTurnState string
	if err := d.store.Read(context.Background(), func(r *store.Reader) error {
		if err := r.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM audit WHERE action = 'hub.profile_refused'`).Scan(&refusedAuditCount); err != nil {
			return err
		}
		if err := r.QueryRowContext(context.Background(),
			`SELECT profile, COALESCE(refused_value, '') FROM hub_profile_history ORDER BY at DESC LIMIT 1`).Scan(&histProfile, &histRefused); err != nil {
			return err
		}
		if err := r.QueryRowContext(context.Background(),
			`SELECT seq, type, payload, at FROM event WHERE topic = 'hub' AND type = 'hub.profile' ORDER BY seq ASC LIMIT 1`).
			Scan(&hubEvSeq, &hubEvType, &hubEvPayload, &hubEvAt); err != nil {
			return err
		}
		if err := r.QueryRowContext(context.Background(),
			`SELECT state FROM turn WHERE id = 'trn_stale_01'`).Scan(&staleTurnState); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect sqlite state: %v", err)
	}
	if refusedAuditCount != 1 {
		t.Fatalf("hub.profile_refused audit count = %d, want 1", refusedAuditCount)
	}
	if histProfile != "lean" || histRefused != "plus" {
		t.Fatalf("hub_profile_history = (%q, %q), want (lean, plus)", histProfile, histRefused)
	}
	if staleTurnState != "Interrupted" {
		t.Fatalf("stale turn state = %q, want Interrupted", staleTurnState)
	}
	decodedProfileEv := stream.DecodeCommittedEvent("hub", store.CommittedEvent{
		Topic: "hub", Seq: hubEvSeq, Type: hubEvType, Payload: hubEvPayload, At: hubEvAt,
	})
	if decodedProfileEv.GetHubProfile().GetProfile().GetName() != v1.ProfileName_PROFILE_NAME_LEAN ||
		decodedProfileEv.GetHubProfile().GetProfile().GetDisplayName() != "8 GB baseline" {
		t.Fatalf("decoded hub.profile event = %+v, want lean / 8 GB baseline", decodedProfileEv.GetHubProfile())
	}

	// Verify full hash-chained audit log integrity including daily segment files.
	verifyRep, err := audit.VerifyFull(context.Background(), d.store, audit.VerifyOptions{
		AuditDir:        d.cfg.Audit.Dir,
		RequireSegments: true,
	})
	if err != nil || !verifyRep.OK || verifyRep.Checked < 2 {
		t.Fatalf("audit.VerifyFull = %+v, err=%v", verifyRep, err)
	}

	// 3. Stale lock from previous boot ID was expired before the listener opened, preserving fencing token watermark.
	activeLocks, err := d.locksMgr.List(context.Background())
	if err != nil {
		t.Fatalf("locksMgr.List: %v", err)
	}
	if len(activeLocks) != 0 {
		t.Fatalf("expected 0 active locks after recovery, got %+v", activeLocks)
	}
	tok, err := d.locksMgr.Acquire(context.Background(), locks.BranchResource("rep_01", "main"), locks.Holder{TurnID: "trn_new_01"})
	if err != nil {
		t.Fatalf("acquire previously stale lock: %v", err)
	}
	if tok != 8 {
		t.Fatalf("new fencing token = %d, want 8 (strictly monotonic past 7)", tok)
	}
	if err := d.locksMgr.Release(context.Background(), locks.BranchResource("rep_01", "main"), tok); err != nil {
		t.Fatalf("release lock: %v", err)
	}

	// 4. Complete Feishu OAuth sign-in end-to-end: StartFeishuLogin -> /auth/feishu/callback -> CompleteLogin.
	anonRPC := newConnectClient(tr, baseURL, "")
	authCli := guildhallv1connect.NewAuthServiceClient(anonRPC)

	startRes, err := authCli.StartFeishuLogin(context.Background(), &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		LoopbackPort: 19999,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin: %v", err)
	}
	if startRes.GetState() == "" || startRes.GetAuthorizeUrl() == "" {
		t.Fatalf("unexpected StartFeishuLoginResponse: %+v", startRes)
	}

	cbURL := fmt.Sprintf("%s/auth/feishu/callback?state=%s&code=fake-feishu-code", baseURL, url.QueryEscape(startRes.GetState()))
	cbResp, err := httpClient.Get(cbURL)
	if err != nil {
		t.Fatalf("GET /auth/feishu/callback: %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound {
		t.Fatalf("callback status = %d, want 302", cbResp.StatusCode)
	}
	loc, err := url.Parse(cbResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback redirect %q: %v", cbResp.Header.Get("Location"), err)
	}
	otc := loc.Query().Get("code")
	if otc == "" {
		t.Fatalf("missing one_time_code in redirect %q", loc.String())
	}

	loginRes, err := authCli.CompleteLogin(context.Background(), &v1.CompleteLoginRequest{
		OneTimeCode: otc,
		DeviceInfo: &v1.DeviceInfo{
			ClientKind: v1.ClientKind_CLIENT_KIND_MACOS,
			AppVersion: "1.0.0-test",
			DeviceName: "Test Mac",
		},
	})
	if err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}
	if loginRes.GetMemberId() != ownerID || loginRes.GetAccessToken() == "" || loginRes.GetDeviceId() == "" {
		t.Fatalf("unexpected CompleteLoginResponse: %+v", loginRes)
	}

	// Verify encrypted Feishu user token was persisted through tokens.Broker.
	handout, err := d.tokenBroker.GetFeishuUserToken(context.Background(), ownerID)
	if err != nil {
		t.Fatalf("GetFeishuUserToken after login: %v", err)
	}
	if handout.Token.Value() != "u-feishu-access-token-secret" {
		t.Fatalf("stored Feishu token mismatch")
	}
	handout.Zero()

	// 5. Authenticated Connect RPC calls at /rpc/ (MeService + AdminService).
	authedRPC := newConnectClient(tr, baseURL, loginRes.GetAccessToken())
	meCli := guildhallv1connect.NewMeServiceClient(authedRPC)
	adminCli := guildhallv1connect.NewAdminServiceClient(authedRPC)

	meRes, err := meCli.GetMe(context.Background(), &v1.GetMeRequest{})
	if err != nil {
		t.Fatalf("MeService.GetMe: %v", err)
	}
	if meRes.GetMember().GetId() != ownerID || !meRes.GetIsOwner() {
		t.Fatalf("GetMe = %+v, want owner %s", meRes, ownerID)
	}

	profRes, err := adminCli.GetHubProfile(context.Background(), &v1.GetHubProfileRequest{})
	if err != nil {
		t.Fatalf("AdminService.GetHubProfile: %v", err)
	}
	if profRes.GetProfile().GetName() != v1.ProfileName_PROFILE_NAME_LEAN ||
		profRes.GetProfile().GetDisplayName() != "8 GB baseline" ||
		profRes.GetCaps()["stream.ring_per_topic"] != "500" {
		t.Fatalf("GetHubProfile = %+v", profRes)
	}

	// Forcing plus via RPC on 8 GiB must fail with failed_precondition/profile_exceeds_hardware.
	_, err = adminCli.SetHubProfile(context.Background(), &v1.SetHubProfileRequest{
		IdempotencyKey: "idem-set-plus",
		Name:           v1.ProfileName_PROFILE_NAME_PLUS,
	})
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeFailedPrecondition {
		t.Fatalf("SetHubProfile(PLUS) err = %v, want failed_precondition", err)
	}
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonProfileExceedsHardware {
		t.Fatalf("SetHubProfile(PLUS) detail = %+v (ok=%v), want reason %s", det, ok, api.ReasonProfileExceedsHardware)
	}

	hubStRes, err := adminCli.GetHubStatus(context.Background(), &v1.GetHubStatusRequest{})
	if err != nil {
		t.Fatalf("AdminService.GetHubStatus: %v", err)
	}
	if hubStRes.GetBootId() != d.bootID || hubStRes.GetStatus().GetRecovering() {
		t.Fatalf("GetHubStatus = %+v", hubStRes)
	}

	locksRes, err := adminCli.ListLocks(context.Background(), &v1.ListLocksRequest{})
	if err != nil || len(locksRes.GetLocks()) != 0 {
		t.Fatalf("ListLocks = %+v, err=%v", locksRes, err)
	}

	polRes, err := adminCli.GetPolicies(context.Background(), &v1.GetPoliciesRequest{})
	if err != nil || len(polRes.GetPolicies()) == 0 {
		t.Fatalf("GetPolicies = %+v, err=%v", polRes, err)
	}
	updPolRes, err := adminCli.UpdatePolicy(context.Background(), &v1.UpdatePolicyRequest{
		IdempotencyKey:  "idem-pol-1",
		Key:             "turn.queue.merge_same_sender",
		ValueJson:       "true",
		ExpectedVersion: 1,
	})
	if err != nil || updPolRes.GetPolicy().GetValueJson() != "true" || updPolRes.GetPolicy().GetVersion() != 2 {
		t.Fatalf("UpdatePolicy = %+v, err=%v", updPolRes, err)
	}

	orgRes, err := adminCli.SaveOrganization(context.Background(), &v1.SaveOrganizationRequest{
		IdempotencyKey: "idem-org-1",
		Organization: &v1.Organization{
			Name: "Acme AI",
			Kind: v1.OrganizationKind_ORGANIZATION_KIND_COMPANY,
		},
	})
	if err != nil || orgRes.GetOrganization().GetId() == "" {
		t.Fatalf("SaveOrganization = %+v, err=%v", orgRes, err)
	}
	secretVal := "sk-ant-test-never-echo-99999"
	acctRes, err := adminCli.SaveProviderAccount(context.Background(), &v1.SaveProviderAccountRequest{
		IdempotencyKey: "idem-pva-1",
		OrganizationId: orgRes.GetOrganization().GetId(),
		Vendor:         "anthropic",
		Mode:           v1.ProviderMode_PROVIDER_MODE_API_KEY,
		Label:          "Primary Anthropic",
		ApiKey:         proto.String(secretVal),
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount: %v", err)
	}
	if !acctRes.GetAccount().GetSecretSet() {
		t.Fatalf("expected secret_set=true on saved provider account")
	}

	// 6. Authenticated WebSocket /stream (guildhall.v1): Welcome + Subscribe("hub") + live events.
	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	ws, _, err := websocket.Dial(wsCtx, "ws://"+httpAddr+"/stream", &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("dial /stream: %v", err)
	}
	defer func() { _ = ws.CloseNow() }()
	if ws.Subprotocol() != stream.Subprotocol {
		t.Fatalf("negotiated subprotocol = %q, want %q", ws.Subprotocol(), stream.Subprotocol)
	}

	sendClientFrame(t, wsCtx, ws, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: stream.ProtocolVersion,
				AccessToken:     loginRes.GetAccessToken(),
				DeviceId:        loginRes.GetDeviceId(),
				AppVersion:      "1.0.0-test",
			},
		},
	})

	welcomeFrame := readServerFrame(t, wsCtx, ws)
	welcome := welcomeFrame.GetWelcome()
	if welcome == nil {
		t.Fatalf("first server frame was %T, want Welcome", welcomeFrame.GetFrame())
	}
	if welcome.GetBootId() != d.bootID {
		t.Fatalf("Welcome.boot_id = %q, want %q", welcome.GetBootId(), d.bootID)
	}
	if welcome.GetMember().GetId() != ownerID {
		t.Fatalf("Welcome.member.id = %q, want %q", welcome.GetMember().GetId(), ownerID)
	}
	if welcome.GetHubStatus().GetProfile().GetDisplayName() != "8 GB baseline" {
		t.Fatalf("Welcome.hub_status.profile = %+v, want 8 GB baseline", welcome.GetHubStatus().GetProfile())
	}

	sendClientFrame(t, wsCtx, ws, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{Topic: "hub", FromSeq: 0},
		},
	})
	snapFrame := readServerFrame(t, wsCtx, ws)
	if snap := snapFrame.GetSnapshot(); snap == nil || snap.GetTopic() != "hub" || snap.GetSeq() < 1 ||
		snap.GetHub().GetStatus().GetProfile().GetDisplayName() != "8 GB baseline" {
		t.Fatalf("hub Snapshot frame = %+v", snapFrame)
	}

	// Live hub.profile event via SetHubProfile(LEAN) + verify guildd.yaml updated atomically.
	if _, err := adminCli.SetHubProfile(context.Background(), &v1.SetHubProfileRequest{
		IdempotencyKey: "idem-set-lean",
		Name:           v1.ProfileName_PROFILE_NAME_LEAN,
	}); err != nil {
		t.Fatalf("SetHubProfile(LEAN): %v", err)
	}
	// Trigger memory pressure warn and disk level 2 so both guard loops emit hub.guard live.
	memSamp.Set(mempressure.Sample{
		Pressure:        mempressure.PressureWarn,
		UsedBytes:       7 << 30,
		TotalBytes:      8 << 30,
		SwapUsedBytes:   2 << 30,
		CompressedBytes: 3 << 30,
	})
	diskSamp.Set(disk.Sample{
		TotalBytes: 512 * 1000 * 1000 * 1000,
		UsedBytes:  420 * 1000 * 1000 * 1000, // ~82% -> Level2
		FreeBytes:  92 * 1000 * 1000 * 1000,
	})

	sawProfileEv := false
	sawMemGuardEv := false
	sawDiskGuardEv := false
	deadline := time.Now().Add(3 * time.Second)
	for (!sawProfileEv || !sawMemGuardEv || !sawDiskGuardEv) && time.Now().Before(deadline) {
		rCtx, rCancel := context.WithDeadline(context.Background(), deadline)
		sf := readServerFrame(t, rCtx, ws)
		rCancel()
		ev := sf.GetEvent()
		if ev == nil {
			continue
		}
		switch ev.GetType() {
		case "hub.profile":
			if ev.GetHubProfile().GetProfile().GetName() == v1.ProfileName_PROFILE_NAME_LEAN {
				sawProfileEv = true
			}
		case "hub.guard":
			switch ev.GetHubGuard().GetGuard() {
			case "memory":
				if ev.GetHubGuard().GetLevel() == "warn" {
					sawMemGuardEv = true
				}
			case "disk":
				if ev.GetHubGuard().GetLevel() == "level2" {
					sawDiskGuardEv = true
				}
			}
		}
	}
	if !sawProfileEv || !sawMemGuardEv || !sawDiskGuardEv {
		t.Fatalf("missing live stream events: hub.profile=%v mem_guard=%v disk_guard=%v",
			sawProfileEv, sawMemGuardEv, sawDiskGuardEv)
	}
	if gotRing := d.streamHub.Stats().RingCapPerTopic; gotRing != stream.LeanWarnRingEvents {
		t.Fatalf("lean warn stream ring cap = %d, want %d", gotRing, stream.LeanWarnRingEvents)
	}
	updatedCfg, err := config.Load(cfgPath)
	if err != nil || updatedCfg.Hub.Profile != "lean" {
		t.Fatalf("guildd.yaml after SetHubProfile(LEAN): profile=%q err=%v", updatedCfg.Hub.Profile, err)
	}

	// 7. Authenticated /blob PUT and GET with HTTP Range (206 Partial Content).
	payload := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	wantSum := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(wantSum[:])

	putReq, err := http.NewRequest(http.MethodPut, baseURL+"/blob?name=sample.bin", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	putReq.Header.Set("Authorization", "Bearer "+loginRes.GetAccessToken())
	putReq.Header.Set("Content-Type", "application/octet-stream")
	putResp, err := httpClient.Do(putReq)
	if err != nil {
		t.Fatalf("PUT /blob: %v", err)
	}
	var putBody blob.PutResponse
	if err := json.NewDecoder(putResp.Body).Decode(&putBody); err != nil {
		_ = putResp.Body.Close()
		t.Fatalf("decode PUT /blob: %v", err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK || putBody.ID != wantHex || putBody.SizeBytes != int64(len(payload)) {
		t.Fatalf("PUT /blob = %d %+v, want 200 id=%s size=%d", putResp.StatusCode, putBody, wantHex, len(payload))
	}

	getReq, err := http.NewRequest(http.MethodGet, baseURL+"/blob/"+wantHex, nil)
	if err != nil {
		t.Fatal(err)
	}
	getReq.Header.Set("Authorization", "Bearer "+loginRes.GetAccessToken())
	getReq.Header.Set("Range", "bytes=100-199")
	getResp, err := httpClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET /blob Range: %v", err)
	}
	chunk, err := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if getResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("GET /blob Range status = %d, want 206", getResp.StatusCode)
	}
	if gotCR := getResp.Header.Get("Content-Range"); gotCR != fmt.Sprintf("bytes 100-199/%d", len(payload)) {
		t.Fatalf("Content-Range = %q", gotCR)
	}
	if getResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options: nosniff")
	}
	if !bytes.Equal(chunk, payload[100:200]) {
		t.Fatalf("Range body mismatch")
	}

	// 8. Verify RevokeDevice triggers lateReauthorizer -> live /stream closes with 4003 (CloseDeviceRevoked).
	if _, err := guildhallv1connect.NewAuthServiceClient(authedRPC).RevokeDevice(context.Background(), &v1.RevokeDeviceRequest{
		DeviceId: loginRes.GetDeviceId(),
	}); err != nil {
		t.Fatalf("AuthService.RevokeDevice: %v", err)
	}
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 3*time.Second)
	for {
		_, _, rerr := ws.Read(closeCtx)
		if rerr != nil {
			if status := websocket.CloseStatus(rerr); status != stream.CloseDeviceRevoked {
				t.Fatalf("stream close status after RevokeDevice = %v (err=%v), want %d", status, rerr, stream.CloseDeviceRevoked)
			}
			break
		}
	}
	closeCancel()

	// 9. /metrics on loopback contains rich guildhall_ metrics from all wired components.
	mResp, err := httpClient.Get("http://" + metricsAddr + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	mBody, err := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if err != nil || mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status=%d err=%v", mResp.StatusCode, err)
	}
	mText := string(mBody)
	for _, want := range []string{
		`guildhall_process_info{boot_id="` + d.bootID + `",profile="lean",version="dev"} 1`,
		"guildhall_store_commits_total",
		"guildhall_audit_records_total",
		"guildhall_rpc_requests_total",
		"guildhall_stream_connections",
		"guildhall_memory_guard_level",
		"guildhall_disk_used_ratio",
	} {
		if !strings.Contains(mText, want) {
			t.Errorf("/metrics missing %q", want)
		}
	}

	// 10. Graceful shutdown & verify complete audit chain on disk (and zero secret leakage).
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("daemon Run returned error on shutdown: %v", err)
	}

	finalVerify, err := audit.VerifyDBPath(context.Background(), d.cfg.Store.Path, "", audit.VerifyOptions{
		AuditDir:        d.cfg.Audit.Dir,
		RequireSegments: true,
	})
	if err != nil || !finalVerify.OK {
		t.Fatalf("final audit verify failed: %+v err=%v", finalVerify, err)
	}
	if err := filepath.WalkDir(d.cfg.Audit.Dir, func(path string, ent os.DirEntry, werr error) error {
		if werr != nil || ent.IsDir() {
			return werr
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if bytes.Contains(raw, []byte(secretVal)) || bytes.Contains(raw, []byte("u-feishu-access-token-secret")) {
			t.Errorf("secret leaked into audit segment %s", path)
		}
		return nil
	}); err != nil {
		t.Fatalf("scan audit segments: %v", err)
	}
}

func TestDaemonDegradedSecretsLockedMode(t *testing.T) {
	root := t.TempDir()
	cfgPath := writeWiringConfig(t, root, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	const ownerOpenID = "ou_locked_owner"
	seedOwnerAndStaleState(t, cfg, ownerOpenID, "Locked Owner")

	sharedSessionKey := make([]byte, 32)
	if _, err := rand.Read(sharedSessionKey); err != nil {
		t.Fatal(err)
	}
	kc := secrets.NewMemoryKeychainProvider(newRandomMasterKey(t))
	fakeFeishu := &fakeFeishuClient{
		user: identity.FeishuUserInfo{OpenID: ownerOpenID, Name: "Locked Owner"},
		tok:  identity.FeishuUserToken{AccessToken: "u-tok", ExpiresAt: time.Now().Add(time.Hour)},
	}

	// Boot 1 (unlocked): sign in, create an organization + API key account, then shut down cleanly.
	d1 := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d1.configPath = cfgPath
	d1.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
	d1.keychain = kc
	d1.feishuClient = fakeFeishu
	d1.sessionKey = sharedSessionKey
	d1.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
	d1.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 400e9, UsedBytes: 112e9}}

	addrCh1 := make(chan string, 1)
	d1.onListen = func(a net.Addr) { addrCh1 <- a.String() }
	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- d1.Run(ctx1) }()
	addr1 := <-addrCh1

	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	authCli1 := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, "http://"+addr1, ""))
	startRes, err := authCli1.StartFeishuLogin(context.Background(), &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		LoopbackPort: 19997,
	})
	if err != nil {
		t.Fatal(err)
	}
	cbResp, err := hc.Get("http://" + addr1 + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c-lock")
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	loc, _ := url.Parse(cbResp.Header.Get("Location"))
	loginRes, err := authCli1.CompleteLogin(context.Background(), &v1.CompleteLoginRequest{
		OneTimeCode: loc.Query().Get("code"),
		DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
	})
	if err != nil {
		t.Fatal(err)
	}
	adminCli1 := guildhallv1connect.NewAdminServiceClient(newConnectClient(tr, "http://"+addr1, loginRes.GetAccessToken()))
	orgRes, err := adminCli1.SaveOrganization(context.Background(), &v1.SaveOrganizationRequest{
		IdempotencyKey: "idem-lock-org",
		Organization:   &v1.Organization{Name: "Lock Org", Kind: v1.OrganizationKind_ORGANIZATION_KIND_COMPANY},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adminCli1.SaveProviderAccount(context.Background(), &v1.SaveProviderAccountRequest{
		IdempotencyKey: "idem-lock-pva-1",
		OrganizationId: orgRes.GetOrganization().GetId(),
		Vendor:         "anthropic",
		Mode:           v1.ProviderMode_PROVIDER_MODE_API_KEY,
		Label:          "Existing Account",
		ApiKey:         proto.String("sk-ant-before-lock"),
		Enabled:        true,
	}); err != nil {
		t.Fatal(err)
	}
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("daemon 1 shutdown: %v", err)
	}

	// Boot 2 (keychain locked): starts cleanly in degraded secrets_locked mode.
	kc.SetLocked(true)
	d2 := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d2.configPath = cfgPath
	d2.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
	d2.keychain = kc
	d2.feishuClient = fakeFeishu
	d2.sessionKey = sharedSessionKey
	d2.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
	d2.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 400e9, UsedBytes: 112e9}}

	addrCh2 := make(chan string, 1)
	d2.onListen = func(a net.Addr) { addrCh2 <- a.String() }
	ctx2, cancel2 := context.WithCancel(context.Background())
	done2 := make(chan error, 1)
	go func() { done2 <- d2.Run(ctx2) }()
	addr2 := <-addrCh2
	defer func() {
		cancel2()
		if err := <-done2; err != nil {
			t.Fatalf("daemon 2 shutdown: %v", err)
		}
	}()

	if !d2.secretsStore.Locked() {
		t.Fatal("expected secretsStore to start in degraded locked mode")
	}

	// /healthz and non-secret metadata RPCs continue working while locked.
	code, h, err := getHealth("http://" + addr2 + "/healthz")
	if err != nil || code != http.StatusOK || h.Status != "ok" {
		t.Fatalf("/healthz in locked mode = %d %+v err=%v", code, h, err)
	}
	adminCli2 := guildhallv1connect.NewAdminServiceClient(newConnectClient(tr, "http://"+addr2, loginRes.GetAccessToken()))
	listRes, err := adminCli2.ListProviderAccounts(context.Background(), &v1.ListProviderAccountsRequest{
		OrganizationId: orgRes.GetOrganization().GetId(),
	})
	if err != nil || len(listRes.GetAccounts()) != 1 || !listRes.GetAccounts()[0].GetSecretSet() {
		t.Fatalf("ListProviderAccounts while locked = %+v err=%v", listRes, err)
	}

	// Writing a new secret via RPC fails cleanly with failed_precondition/secrets_locked.
	_, err = adminCli2.SaveProviderAccount(context.Background(), &v1.SaveProviderAccountRequest{
		IdempotencyKey: "idem-lock-pva-fail",
		OrganizationId: orgRes.GetOrganization().GetId(),
		Vendor:         "openai",
		Mode:           v1.ProviderMode_PROVIDER_MODE_API_KEY,
		Label:          "Blocked Account",
		ApiKey:         proto.String("sk-openai-blocked"),
		Enabled:        true,
	})
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeFailedPrecondition {
		t.Fatalf("SaveProviderAccount while locked err = %v, want failed_precondition", err)
	}
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonSecretsLocked {
		t.Fatalf("SaveProviderAccount while locked detail = %+v (ok=%v), want reason %s", det, ok, api.ReasonSecretsLocked)
	}

	// Unlock keychain -> secretsStore.Unlock recovers cleanly and secret writes work again.
	kc.SetLocked(false)
	if err := d2.secretsStore.Unlock(context.Background()); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if d2.secretsStore.Locked() {
		t.Fatal("expected secretsStore unlocked after Unlock")
	}
	if _, err := adminCli2.SaveProviderAccount(context.Background(), &v1.SaveProviderAccountRequest{
		IdempotencyKey: "idem-lock-pva-ok",
		OrganizationId: orgRes.GetOrganization().GetId(),
		Vendor:         "openai",
		Mode:           v1.ProviderMode_PROVIDER_MODE_API_KEY,
		Label:          "Unlocked Account",
		ApiKey:         proto.String("sk-openai-unlocked"),
		Enabled:        true,
	}); err != nil {
		t.Fatalf("SaveProviderAccount after Unlock: %v", err)
	}
}

func TestDaemonCleanShutdownZeroGoroutineLeaks(t *testing.T) {
	// Let any stray runtime/previous-test goroutines settle first.
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	root := t.TempDir()
	cfgPath := writeWiringConfig(t, root, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	const ownerOpenID = "ou_leak_check"
	seedOwnerAndStaleState(t, cfg, ownerOpenID, "Leak Check")

	kc := secrets.NewMemoryKeychainProvider(newRandomMasterKey(t))
	fakeFeishu := &fakeFeishuClient{
		user: identity.FeishuUserInfo{OpenID: ownerOpenID, Name: "Leak Check"},
		tok: identity.FeishuUserToken{
			AccessToken:  "u-leak-access",
			RefreshToken: "u-leak-refresh",
			ExpiresAt:    time.Now().Add(2 * time.Hour),
		},
	}

	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d.configPath = cfgPath
	d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
	d.keychain = kc
	d.feishuClient = fakeFeishu
	d.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
	d.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 400e9, UsedBytes: 112e9}}
	d.memPoll = 20 * time.Millisecond
	d.diskPoll = 20 * time.Millisecond
	d.loopInterval = 20 * time.Millisecond
	d.watchdogTimeout = time.Second

	httpAddrCh := make(chan string, 1)
	d.onListen = func(a net.Addr) { httpAddrCh <- a.String() }
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(runCtx) }()

	httpAddr := <-httpAddrCh
	baseURL := "http://" + httpAddr
	tr := &http.Transport{DisableKeepAlives: true}
	hc := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Authenticate and open an active WebSocket connection before shutting down.
	authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, ""))
	startRes, err := authCli.StartFeishuLogin(context.Background(), &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		LoopbackPort: 19998,
	})
	if err != nil {
		t.Fatal(err)
	}
	cbResp, err := hc.Get(baseURL + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	loc, _ := url.Parse(cbResp.Header.Get("Location"))
	loginRes, err := authCli.CompleteLogin(context.Background(), &v1.CompleteLoginRequest{
		OneTimeCode: loc.Query().Get("code"),
		DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
	})
	if err != nil {
		t.Fatal(err)
	}

	wsCtx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	ws, _, err := websocket.Dial(wsCtx, "ws://"+httpAddr+"/stream", &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	sendClientFrame(t, wsCtx, ws, &v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: stream.ProtocolVersion,
				AccessToken:     loginRes.GetAccessToken(),
				DeviceId:        loginRes.GetDeviceId(),
			},
		},
	})
	if frame := readServerFrame(t, wsCtx, ws); frame.GetWelcome() == nil {
		t.Fatalf("expected Welcome, got %+v", frame)
	}

	// Trigger graceful shutdown while the WebSocket is actively connected.
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("daemon Run returned %v on shutdown", err)
	}
	_ = ws.CloseNow()
	tr.CloseIdleConnections()

	// Wait up to 2 s for all daemon goroutines to finish exiting.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	after := runtime.NumGoroutine()
	if after > baseline {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		t.Fatalf("goroutine leak detected: baseline=%d after=%d\n%s", baseline, after, string(buf[:n]))
	}
}
