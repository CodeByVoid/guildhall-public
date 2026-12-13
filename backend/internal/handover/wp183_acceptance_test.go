package handover_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

type wp183CompositeAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	mem *members.AdminHandler
	hnd *handover.AdminHandler
	al  *alerts.AdminHandler
	od  *onduty.AdminHandler
}

func (c *wp183CompositeAdminHandler) DeactivateMember(ctx context.Context, req *v1.DeactivateMemberRequest) (*v1.DeactivateMemberResponse, error) {
	return c.mem.DeactivateMember(ctx, req)
}

func (c *wp183CompositeAdminHandler) GetHandover(ctx context.Context, req *v1.GetHandoverRequest) (*v1.GetHandoverResponse, error) {
	return c.hnd.GetHandover(ctx, req)
}

func (c *wp183CompositeAdminHandler) ResolveHandoverItem(ctx context.Context, req *v1.ResolveHandoverItemRequest) (*v1.ResolveHandoverItemResponse, error) {
	return c.hnd.ResolveHandoverItem(ctx, req)
}

func (c *wp183CompositeAdminHandler) ListAlerts(ctx context.Context, req *v1.ListAlertsRequest) (*v1.ListAlertsResponse, error) {
	return c.al.ListAlerts(ctx, req)
}

func (c *wp183CompositeAdminHandler) SaveOnDutyRoster(ctx context.Context, req *v1.SaveOnDutyRosterRequest) (*v1.SaveOnDutyRosterResponse, error) {
	return c.od.SaveOnDutyRoster(ctx, req)
}

type wp183CompositeMeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	auth *identity.AuthHandler
}

func (c *wp183CompositeMeHandler) GetMe(ctx context.Context, req *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	return c.auth.GetMe(ctx, req)
}

type wp183IdentityAudit struct{ log *audit.Log }

func (a wp183IdentityAudit) Record(ctx context.Context, ev identity.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type wp183TwoPersonAudit struct{ log *audit.Log }

func (a wp183TwoPersonAudit) Record(ctx context.Context, ev twoperson.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

func (a wp183TwoPersonAudit) RecordTx(ctx context.Context, w *store.Writer, ev twoperson.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type wp183LockClock struct{ clk *testkit.FakeClock }

func (c wp183LockClock) Now() time.Time { return c.clk.Now() }
func (c wp183LockClock) Monotonic() time.Duration {
	return time.Duration(c.clk.Now().UnixNano())
}

type wp183NodesRoleChecker struct{ pol *policy.Engine }

func (c wp183NodesRoleChecker) HasRole(ctx context.Context, memberID string, role identity.Role, scope string) (bool, error) {
	switch role {
	case identity.RoleAdmin:
		return c.pol.Allow(ctx, memberID, "node.manage", scope)
	case identity.RoleSuperAdmin:
		return c.pol.Allow(ctx, memberID, "node.trusted_signing", scope)
	default:
		return false, nil
	}
}

type wp183FakeLoginRunner struct{}

func (wp183FakeLoginRunner) StartLogin(_ context.Context, _ providers.LoginRequest) (providers.LoginSession, error) {
	return providers.LoginSession{
		LoginURL:  "https://vendor.example/device",
		UserCode:  "ABCD-1234",
		ExpiresAt: time.Now().Add(10 * time.Minute).UnixMilli(),
	}, nil
}

type wp183DeferredReauthorizer struct {
	mu  sync.RWMutex
	hub *stream.Hub
}

func (d *wp183DeferredReauthorizer) Set(hub *stream.Hub) {
	d.mu.Lock()
	d.hub = hub
	d.mu.Unlock()
}

func (d *wp183DeferredReauthorizer) RevokeDevice(ctx context.Context, deviceID string) error {
	d.mu.RLock()
	h := d.hub
	d.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.RevokeDevice(ctx, deviceID)
}

func (d *wp183DeferredReauthorizer) ReauthorizeMember(ctx context.Context, memberID string, rolesVersion int64) error {
	d.mu.RLock()
	h := d.hub
	d.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.ReauthorizeMember(ctx, memberID, rolesVersion)
}

type wp183StreamRecorder struct {
	mu     sync.Mutex
	events []*v1.Event
	ch     chan *v1.Event
}

func newStreamRecorder() *wp183StreamRecorder {
	return &wp183StreamRecorder{ch: make(chan *v1.Event, 64)}
}

func (r *wp183StreamRecorder) record(ev *v1.Event) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	select {
	case r.ch <- ev:
	default:
	}
}

func (r *wp183StreamRecorder) waitForType(t *testing.T, wantType string, timeout time.Duration) *v1.Event {
	t.Helper()
	deadline := time.After(timeout)
	for {
		r.mu.Lock()
		for _, ev := range r.events {
			if ev.GetType() == wantType {
				r.mu.Unlock()
				return ev
			}
		}
		r.mu.Unlock()
		select {
		case ev := <-r.ch:
			if ev.GetType() == wantType {
				return ev
			}
		case <-deadline:
			r.mu.Lock()
			var got []string
			for _, ev := range r.events {
				got = append(got, ev.GetType())
			}
			r.mu.Unlock()
			t.Fatalf("timed out waiting for stream event %q; saw: %v", wantType, got)
		}
	}
}

func signInMember(t *testing.T, ctx context.Context, authCli guildhallv1connect.AuthServiceClient, ff *testkit.FakeFeishu, openID string, kind v1.ClientKind) (accessToken, deviceID string) {
	t.Helper()
	ff.SetDefaultLoginUser(openID)
	rk := v1.RedirectKind_REDIRECT_KIND_APP_SCHEME
	if kind == v1.ClientKind_CLIENT_KIND_H5 {
		rk = v1.RedirectKind_REDIRECT_KIND_H5
	}
	startResp, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     kind,
		RedirectKind: rk,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin(%s): %v", openID, err)
	}
	noRedirectCli := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	authzResp, err := noRedirectCli.Get(startResp.GetAuthorizeUrl())
	if err != nil {
		t.Fatalf("GET authorize(%s): %v", openID, err)
	}
	_ = authzResp.Body.Close()
	cbLoc := authzResp.Header.Get("Location")
	if cbLoc == "" {
		t.Fatalf("expected redirect from fake feishu authorize, status=%d", authzResp.StatusCode)
	}
	cbResp, err := noRedirectCli.Get(cbLoc)
	if err != nil {
		t.Fatalf("GET /auth/feishu/callback(%s): %v", openID, err)
	}
	_ = cbResp.Body.Close()
	parsed, err := url.Parse(cbResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback redirect: %v", err)
	}
	otc := parsed.Query().Get("code")
	if otc == "" {
		t.Fatalf("expected one_time_code in callback redirect %q", cbResp.Header.Get("Location"))
	}
	compResp, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: otc,
		DeviceInfo: &v1.DeviceInfo{
			ClientKind: kind,
			AppVersion: "1.0.0",
			DeviceName: "test-" + openID,
			Language:   "en",
		},
	})
	if err != nil {
		t.Fatalf("CompleteLogin(%s): %v", openID, err)
	}
	return compResp.GetAccessToken(), compResp.GetDeviceId()
}

func dialHubStream(t *testing.T, ctx context.Context, httpURL, token, deviceID string) (*websocket.Conn, *wp183StreamRecorder, func()) {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(httpURL, "http") + "/stream"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	hello := &v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: stream.ProtocolVersion,
				AccessToken:     token,
				DeviceId:        deviceID,
				AppVersion:      "1.0.0",
				Language:        "en",
			},
		},
	}
	raw, err := proto.Marshal(hello)
	if err != nil {
		t.Fatalf("marshal hello: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	// Read Welcome frame.
	_, wBytes, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	var wf v1.ServerFrame
	if err := proto.Unmarshal(wBytes, &wf); err != nil || wf.GetWelcome() == nil {
		t.Fatalf("expected Welcome frame, got %+v err=%v", &wf, err)
	}

	// Subscribe to topic "hub".
	sub := &v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{
				Topic:   handover.TopicHub,
				FromSeq: 0,
			},
		},
	}
	sRaw, err := proto.Marshal(sub)
	if err != nil {
		t.Fatalf("marshal subscribe: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, sRaw); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}

	rec := newStreamRecorder()
	readCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			_, data, rerr := conn.Read(readCtx)
			if rerr != nil {
				return
			}
			var sf v1.ServerFrame
			if uerr := proto.Unmarshal(data, &sf); uerr != nil {
				continue
			}
			if ev := sf.GetEvent(); ev != nil {
				rec.record(ev)
			}
			if batch := sf.GetBatch(); batch != nil {
				for _, ev := range batch.GetEvents() {
					rec.record(ev)
				}
			}
		}
	}()

	cleanup := func() {
		cancel()
		_ = conn.Close(websocket.StatusNormalClosure, "done")
		<-done
	}
	return conn, rec, cleanup
}

// TestWP183Acceptance_FullFixtureDeactivationResolutionAlertsAuditAndOverdue verifies every single
// requirement of Dev Plan §22 WP-183 Acceptance end-to-end against real store, audit, identity,
// policy, stream.Hub, members.Service, onduty.Service, alerts.Service, locks.Manager, nodes.Manager,
// providers.Service, twoperson.Manager, api.Server, and FakeClock:
//
//  1. Fixture member owns EXACTLY 9 items across all required kinds:
//     - 2 automations (in prj_alpha)
//     - 1 pending approval (two_person_request)
//     - 1 on-duty slot (future primary slot in real onduty.Service)
//     - 1 provider login (started via real providers.Service.StartProviderLogin)
//     - 1 wall pairing (wall_device paired by member)
//     - 1 held lock (acquired via real locks.Manager.Acquire)
//     - 1 devinfo recipient (release_manager + keys/recipients.yaml)
//     - 1 registered build node (created via real nodes.Manager.CreateBuildNodeToken)
//  2. Member is deactivated via real members.Service.DeactivateMember (Connect RPC):
//     - Member's account is locked (status='deactivated', devices revoked, access token refused)
//     BEFORE any handover item is resolved.
//     - Handover lists EXACTLY those 9 items.
//     - `handover.started` arrives on stream.Hub (`hub` topic) with open_items = 9.
//     - `handover_open` info alert is raised in real alerts.Service.
//  3. Reassigning an automation to an active member WITHOUT `builder` in that project is REFUSED;
//     reassigning to an active member WITH `builder` in that project SUCCEEDS and updates `automation.owner_id`.
//  4. `waive` by an `admin` is REFUSED (`super_admin_only`);
//     `waive` by a `super_admin` without a note is REFUSED (`invalid_argument`);
//     `waive` by a `super_admin` with a note SUCCEEDS and writes an audited hash-chained row.
//  5. Fake clock advanced < 7 days does NOT raise an overdue warning;
//     fake clock advanced > 7 days raises `handover_overdue` warning alert via SweepOverdueReminders.
//  6. Closing/reassigning all remaining items executes concrete side effects (cancels approval,
//     reassigns on-duty slot, keeps provider login, revokes wall pairing, releases lock in real
//     locks.Manager, links `remove_release_manager` checklist_run, revokes node in real nodes.Manager),
//     automatically transitions handover to `completed`, emits `handover.completed` on stream.Hub,
//     clears BOTH `handover_open` and `handover_overdue` alerts, and `audit.Verify` passes!
func TestWP183Acceptance_FullFixtureDeactivationResolutionAlertsAuditAndOverdue(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	ff := testkit.NewFakeFeishu("cli_wp183", "sec_wp183", clk.Now)
	t.Cleanup(ff.Close)
	for _, u := range []testkit.FeishuUser{
		{OpenID: "ou_owner", UnionID: "on_owner", Name: "Owner Wei", Locale: "en"},
		{OpenID: "ou_admin", UnionID: "on_admin", Name: "Admin Wu", Locale: "en"},
		{OpenID: "ou_admin2", UnionID: "on_admin2", Name: "Admin Lin", Locale: "en"},
		{OpenID: "ou_leaver", UnionID: "on_leaver", Name: "Mia Zhang", Locale: "en"},
		{OpenID: "ou_builder", UnionID: "on_builder", Name: "Leo Builder", Locale: "en"},
		{OpenID: "ou_nobuilder", UnionID: "on_nobuilder", Name: "Sam Plain", Locale: "en"},
	} {
		ff.AddUser(u)
	}

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(dir, "guild.db"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	alog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = alog.Close() })

	masterKey := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("rand master key: %v", err)
	}
	sec, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: secrets.NewMemoryKeychainProvider(masterKey),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	t.Cleanup(func() { _ = sec.Close() })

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

	defReauth := &wp183DeferredReauthorizer{}
	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey:  []byte("0123456789abcdef0123456789abcdef"),
		CallbackURL: httpSrv.URL + "/auth/feishu/callback",
	}, identity.Deps{
		Feishu:       feishuHTTP,
		Audit:        wp183IdentityAudit{log: alog},
		Reauthorizer: defReauth,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}

	polEng, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	streamHub := stream.New(stream.Config{
		BootID:         "boot_wp183",
		Caps:           limits.For(limits.Lean, limits.DiskNormal),
		Store:          st,
		Verifier:       idSvc,
		Authorizer:     stream.NewRoleAuthorizer(st, idSvc),
		AllowAnyOrigin: true,
		Now:            clk.Now,
	})
	t.Cleanup(func() { _ = streamHub.Close() })
	st.OnCommit(streamHub.OnCommit)
	defReauth.Set(streamHub)

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles:    onduty.NewPolicyRoleChecker(polEng),
		Audit:    onduty.NewAuditLogSink(alog),
		Sessions: idSvc,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty:   alerts.NewOnDutyReader(odSvc),
		Roles:    alerts.NewPolicyRoleDirectory(polEng),
		Audit:    alerts.NewAuditLogSink(alog),
		Sessions: idSvc,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	lockMgr, err := locks.New(st, "boot_wp183", locks.Options{
		Clock: wp183LockClock{clk: clk},
	})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}

	nodeMgr, err := nodes.New(ctx, nodes.Config{
		ListenAddr: "127.0.0.1:0",
	}, nodes.Deps{
		Store:   st,
		Secrets: sec,
		Audit:   nodes.AuditLogAdapter{Log: alog},
		Roles:   wp183NodesRoleChecker{pol: polEng},
		Now:     clk.Now,
	})
	if err != nil {
		t.Fatalf("nodes.New: %v", err)
	}

	provSvc, err := providers.New(ctx, st, sec, providers.Config{
		ProvidersDir: filepath.Join(dir, "providers"),
	}, providers.Deps{
		Audit:       providers.AuditLogSink(alog),
		Alerts:      alerts.NewProvidersSink(alSvc),
		LoginRunner: wp183FakeLoginRunner{},
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("providers.New: %v", err)
	}
	t.Cleanup(func() { _ = provSvc.Close() })

	tpMgr, err := twoperson.New(st, polEng, twoperson.Options{
		Audit: wp183TwoPersonAudit{log: alog},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("twoperson.New: %v", err)
	}

	// Prepare real devinfo keys/recipients.yaml containing Mia's age recipient.
	devinfoDir := filepath.Join(dir, "guild-devinfo")
	if err := os.MkdirAll(filepath.Join(devinfoDir, "keys"), 0o700); err != nil {
		t.Fatalf("mkdir devinfo keys: %v", err)
	}
	if err := os.WriteFile(filepath.Join(devinfoDir, "keys", "recipients.yaml"), []byte(`recipients:
  - name: hub
    age: age1hub00000000000000000000000000000000000000000000000000000000
    role: hub
    added: "2026-12-01"
  - name: rm-mia-gh
    age: age1mia00000000000000000000000000000000000000000000000000000000
    role: release_manager
    member: mem_leaver
    added: "2026-12-01"
`), 0o600); err != nil {
		t.Fatalf("write recipients.yaml: %v", err)
	}
	devPort := handover.NewFileDevinfoRecipients(devinfoDir, st, clk.Now)

	hndSvc, err := handover.New(st, handover.Config{}, handover.Deps{
		Policy:        handover.NewPolicyAuthorizer(polEng),
		Audit:         handover.NewAuditLogSink(alog),
		Alerts:        handover.NewAlertsServiceRaiser(alSvc),
		Sessions:      idSvc,
		TwoPerson:     handover.NewTwoPersonManagerAdapter(tpMgr),
		ProviderLogin: handover.NewProvidersServiceAdapter(provSvc),
		Locks:         handover.NewLocksManagerAdapter(lockMgr),
		Devinfo:       devPort,
		BuildNodes:    handover.NewNodesManagerAdapter(nodeMgr),
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("handover.New: %v", err)
	}
	t.Cleanup(func() { _ = hndSvc.Close() })

	memSvc, err := members.New(st, idSvc, members.Config{
		DeepLinks: members.DeepLinkConfig{HubOrigin: httpSrv.URL},
	}, members.Deps{
		Contacts: members.NewIdentityHTTPContacts(feishuHTTP),
		Cards:    members.NewIdentityHTTPCardSender(feishuHTTP),
		Stream:   streamHub,
		Handover: hndSvc, // WP-183 directly wired into real WP-181 members.Service!
		Audit:    members.NewAuditLogSink(alog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("members.New: %v", err)
	}

	authH := identity.NewAuthHandler(idSvc)
	adminH := &wp183CompositeAdminHandler{
		mem: members.NewAdminHandler(memSvc),
		hnd: handover.NewAdminHandler(hndSvc),
		al:  alerts.NewAdminHandler(alSvc),
		od:  onduty.NewAdminHandler(odSvc),
	}
	meH := &wp183CompositeMeHandler{auth: authH}

	apiSrv, err := api.NewServer(api.Config{
		Profile: limits.Lean,
	}, api.Deps{
		Store:         st,
		Tokens:        idSvc,
		Audit:         api.NewAuditLogSink(alog),
		AuthCallback:  http.HandlerFunc(idSvc.HandleFeishuCallback),
		StreamHandler: streamHub.Handler(),
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	apiSrv.Register(func(srv *connect.Server) {
		guildhallv1connect.RegisterAuthServiceHandler(srv, authH)
		guildhallv1connect.RegisterMeServiceHandler(srv, meH)
		guildhallv1connect.RegisterAdminServiceHandler(srv, adminH)
	})
	handlerMu.Lock()
	rootHandler = apiSrv.Handler()
	handlerMu.Unlock()

	rpcBase := httpSrv.URL + "/rpc"
	connectCli := connect.NewClient(connecthttp.NewTransport(httpSrv.Client(), rpcBase))
	authCli := guildhallv1connect.NewAuthServiceClient(connectCli)
	meCli := guildhallv1connect.NewMeServiceClient(connectCli)
	adminCli := guildhallv1connect.NewAdminServiceClient(connectCli)

	// Seed org, project, members, and grants.
	nowMs := clk.UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Hall Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_alpha', 'org_1', 'Alpha', 'build', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, feishu_union_id, name, language, github_login, status, version) VALUES
				('mem_owner', 'ou_owner', 'on_owner', 'Owner Wei', 'en', 'wei', 'active', 1),
				('mem_admin', 'ou_admin', 'on_admin', 'Admin Wu', 'en', 'wu', 'active', 1),
				('mem_admin2', 'ou_admin2', 'on_admin2', 'Admin Lin', 'en', 'lin', 'active', 1),
				('mem_leaver', 'ou_leaver', 'on_leaver', 'Mia Zhang', 'en', 'mia-gh', 'active', 1),
				('mem_builder', 'ou_builder', 'on_builder', 'Leo Builder', 'en', 'leo-gh', 'active', 1),
				('mem_nobuilder', 'ou_nobuilder', 'on_nobuilder', 'Sam Plain', 'en', 'sam-gh', 'active', 1)`, nil},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES
				('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed'),
				('mem_admin', 'admin', 'all', 'mem_owner', ?, 'seed'),
				('mem_admin2', 'admin', 'all', 'mem_owner', ?, 'seed'),
				('mem_leaver', 'builder', 'project:prj_alpha', 'mem_admin', ?, 'seed'),
				('mem_leaver', 'release_manager', 'all', 'mem_admin', ?, 'seed'),
				('mem_builder', 'builder', 'project:prj_alpha', 'mem_admin', ?, 'seed'),
				('mem_nobuilder', 'member', 'all', 'mem_admin', ?, 'seed')`,
				[]any{nowMs, nowMs, nowMs, nowMs, nowMs, nowMs, nowMs}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES
				('prj_alpha', 'mem_leaver'),
				('prj_alpha', 'mem_builder'),
				('prj_alpha', 'mem_nobuilder')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed fixture members: %v", err)
	}

	// Sign in Owner, Admin, and Mia (the leaving member) so all have real access tokens & devices.
	ownerTok, ownerDev := signInMember(t, ctx, authCli, ff, "ou_owner", v1.ClientKind_CLIENT_KIND_MACOS)
	adminTok, _ := signInMember(t, ctx, authCli, ff, "ou_admin", v1.ClientKind_CLIENT_KIND_MACOS)
	leaverTok, _ := signInMember(t, ctx, authCli, ff, "ou_leaver", v1.ClientKind_CLIENT_KIND_MACOS)

	// Open a live WebSocket stream subscribed to topic "hub" as Owner Wei to verify real-time events.
	_, hubRec, closeHubWS := dialHubStream(t, ctx, httpSrv.URL, ownerTok, ownerDev)
	t.Cleanup(closeHubWS)

	// ---- Seed the EXACT 9 WP-183 Acceptance fixture items owned by Mia (mem_leaver) ----

	// (1 & 2) 2 owned automations in prj_alpha.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state) VALUES
			('aut_mia_1', 'prj_alpha', 'mem_leaver', 1, 'L1', '{"name":"nightly-lint"}', 'active'),
			('aut_mia_2', 'prj_alpha', 'mem_leaver', 1, 'L1', '{"name":"release-notes"}', 'active')`)
		return err
	}); err != nil {
		t.Fatalf("seed 2 automations: %v", err)
	}

	// (3) 1 pending approval (two_person_request initiated by Mia: signing_maintenance).
	tpReq, err := tpMgr.Request(ctx, twoperson.RequestInput{
		Action:      policy.TwoPersonSigningMaintenance,
		Target:      "devinfo:default",
		InitiatorID: "mem_leaver",
		ClientKind:  identity.ClientKindMacOS,
		Reason:      "rotate ASC key",
	})
	if err != nil {
		t.Fatalf("create pending approval (two_person_request): %v", err)
	}

	// (4) 1 future on-duty slot via real onduty.Service (14 days window so it stays active past day 8).
	slotStart := clk.Now().Add(2 * time.Hour).UnixMilli()
	slotEnd := clk.Now().Add(14 * 24 * time.Hour).UnixMilli()
	odRes, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:        "Primary Ops",
			Timezone:    "UTC",
			Rotation:    onduty.RotationCustom,
			HandoffTime: "09:00",
			Enabled:     true,
		},
		Slots: []onduty.Slot{
			{
				ID:       "ods_mia_1",
				MemberID: "mem_leaver",
				Kind:     onduty.SlotKindPrimary,
				StartsAt: slotStart,
				EndsAt:   slotEnd,
			},
		},
	})
	if err != nil || len(odRes.Slots) != 1 {
		t.Fatalf("SaveOnDutyRoster: res=%+v err=%v", odRes, err)
	}

	// (5) 1 provider login started by Mia via real providers.Service.StartProviderLogin.
	provAcc, err := provSvc.SaveProviderAccount(ctx, "mem_admin", providers.SaveProviderAccountInput{
		OrgID:   "org_1",
		Vendor:  "anthropic",
		Mode:    providers.ModeSubscription,
		Label:   "Claude Pro Team",
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("SaveProviderAccount: %v", err)
	}
	if _, err := provSvc.StartProviderLogin(ctx, "mem_leaver", provAcc.ID); err != nil {
		t.Fatalf("StartProviderLogin(mem_leaver): %v", err)
	}

	// (6) 1 wall pairing created by Mia.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO wall_device (id, name, scope, mode, token_hash, paired_by, last_seen, app_version)
			VALUES ('wal_mia_1', 'Studio Wall', 'all', 'full', 'sha256_mia_wall', 'mem_leaver', ?, '1.0.0')`, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed wall_device: %v", err)
	}

	// (7) 1 held lock via real locks.Manager.Acquire on a turn initiated by Mia.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			VALUES ('thr_mia_1', 'prj_alpha', 'shared', 'mem_leaver', 'Release prep', 'open', ?, ?)`, nowMs, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO turn (id, thread_id, initiator_id, state, started_at)
			VALUES ('trn_mia_1', 'thr_mia_1', 'mem_leaver', 'Running', ?)`, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed thread+turn: %v", err)
	}
	lockRes := locks.BranchResource("repo_alpha", "release/v1")
	if _, err := lockMgr.Acquire(ctx, lockRes, locks.Holder{TurnID: "trn_mia_1", PID: 4242}); err != nil {
		t.Fatalf("locks.Acquire: %v", err)
	}

	// (8) 1 devinfo recipient: already written in keys/recipients.yaml for mem_leaver (who holds release_manager).

	// (9) 1 registered build node owned by Mia via real nodes.Manager.CreateBuildNodeToken.
	nodeResp, err := nodeMgr.CreateBuildNodeToken(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name:          "mia-mac-studio",
		Os:            v1.NodeOs_NODE_OS_MACOS,
		OwnerMemberId: "mem_leaver",
	})
	if err != nil {
		t.Fatalf("CreateBuildNodeToken: %v", err)
	}
	nodeID := nodeResp.GetNode().GetId()

	bearerCtx := func(tok string) context.Context {
		rctx, ci := connect.NewClientContext(ctx)
		ci.RequestHeader().Set("Authorization", "Bearer "+tok)
		ci.RequestHeader().Set("X-GuildHall-Protocol", "1")
		return rctx
	}

	// Verify Mia's access token works BEFORE deactivation.
	if _, err := meCli.GetMe(bearerCtx(leaverTok), &v1.GetMeRequest{}); err != nil {
		t.Fatalf("leaver GetMe before deactivation failed: %v", err)
	}

	// ---- STEP 1: Deactivate Mia via real members.Service Connect RPC ----
	deactResp, err := adminCli.DeactivateMember(bearerCtx(adminTok), &v1.DeactivateMemberRequest{
		IdempotencyKey: "idem_deact_mia",
		MemberId:       "mem_leaver",
		Reason:         "offboarding",
		ConfirmName:    "Mia Zhang",
	})
	if err != nil {
		t.Fatalf("DeactivateMember RPC: %v", err)
	}
	handoverID := deactResp.GetHandoverId()
	if handoverID == "" {
		t.Fatalf("expected non-empty handover_id from DeactivateMember")
	}

	// ASSERTION A: Account is locked IMMEDIATELY BEFORE any handover item is resolved!
	if deactResp.GetMember().GetStatus() != v1.MemberStatus_MEMBER_STATUS_DEACTIVATED {
		t.Fatalf("member status = %v, want DEACTIVATED", deactResp.GetMember().GetStatus())
	}
	if _, err := meCli.GetMe(bearerCtx(leaverTok), &v1.GetMeRequest{}); err == nil ||
		(connect.CodeOf(err) != connect.CodeUnauthenticated && connect.CodeOf(err) != connect.CodePermissionDenied) {
		t.Fatalf("expected locked deactivated account to be rejected immediately before handover resolution, got err=%v", err)
	}

	// Verify `handover.started` event arrived live on stream.Hub (`hub` topic) with open_items = 9.
	startedEv := hubRec.waitForType(t, handover.EventHandoverStarted, 5*time.Second)
	if startedEv.GetHandoverStarted().GetHandoverId() != handoverID || startedEv.GetHandoverStarted().GetOpenItems() != 9 {
		t.Fatalf("handover.started payload = %+v, want id=%s open_items=9", startedEv.GetHandoverStarted(), handoverID)
	}

	// ---- STEP 2: GetHandover via Connect RPC verifies EXACT 9 items ----
	getResp, err := adminCli.GetHandover(bearerCtx(adminTok), &v1.GetHandoverRequest{MemberId: "mem_leaver"})
	if err != nil {
		t.Fatalf("GetHandover RPC: %v", err)
	}
	hndProto := getResp.GetHandover()
	if hndProto.GetId() != handoverID || hndProto.GetState() != v1.HandoverState_HANDOVER_STATE_OPEN {
		t.Fatalf("unexpected GetHandover: %+v", hndProto)
	}
	if len(hndProto.GetItems()) != 9 || hndProto.GetOpenItems() != 9 {
		t.Fatalf("expected EXACT 9 handover items, got len=%d open=%d items=%+v",
			len(hndProto.GetItems()), hndProto.GetOpenItems(), hndProto.GetItems())
	}

	kindCounts := make(map[v1.HandoverItemKind]int)
	var (
		autItems     []*v1.HandoverItem
		approvalItem *v1.HandoverItem
		onDutyItem   *v1.HandoverItem
		provItem     *v1.HandoverItem
		wallItem     *v1.HandoverItem
		lockItem     *v1.HandoverItem
		devItem      *v1.HandoverItem
		nodeItem     *v1.HandoverItem
	)
	for _, it := range hndProto.GetItems() {
		kindCounts[it.GetKind()]++
		switch it.GetKind() {
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_AUTOMATION:
			autItems = append(autItems, it)
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_APPROVAL:
			approvalItem = it
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_ON_DUTY_SLOT:
			onDutyItem = it
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_PROVIDER_LOGIN:
			provItem = it
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_WALL_PAIRING:
			wallItem = it
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_LOCK:
			lockItem = it
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_DEVINFO_RECIPIENT:
			devItem = it
		case v1.HandoverItemKind_HANDOVER_ITEM_KIND_BUILD_NODE:
			nodeItem = it
		}
	}
	if kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_AUTOMATION] != 2 ||
		kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_APPROVAL] != 1 ||
		kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_ON_DUTY_SLOT] != 1 ||
		kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_PROVIDER_LOGIN] != 1 ||
		kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_WALL_PAIRING] != 1 ||
		kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_LOCK] != 1 ||
		kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_DEVINFO_RECIPIENT] != 1 ||
		kindCounts[v1.HandoverItemKind_HANDOVER_ITEM_KIND_BUILD_NODE] != 1 {
		t.Fatalf("unexpected item kind counts: %+v", kindCounts)
	}
	if approvalItem.GetRef() != tpReq.ID || onDutyItem.GetRef() != "ods_mia_1" ||
		provItem.GetRef() != provAcc.ID || wallItem.GetRef() != "wal_mia_1" ||
		lockItem.GetRef() != lockRes || devItem.GetRef() != "rm-mia-gh" || nodeItem.GetRef() != nodeID {
		t.Fatalf("item refs mismatch: approval=%s onduty=%s prov=%s wall=%s lock=%s dev=%s node=%s",
			approvalItem.GetRef(), onDutyItem.GetRef(), provItem.GetRef(), wallItem.GetRef(),
			lockItem.GetRef(), devItem.GetRef(), nodeItem.GetRef())
	}

	// Verify open `info` alert exists in real alerts.Service.
	if err := hndSvc.Flush(ctx); err != nil {
		t.Fatalf("handover.Flush: %v", err)
	}
	alList, err := alSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	foundOpenAlert := false
	for _, al := range alList.Alerts {
		if al.Kind == handover.AlertKindOpen && al.Severity == alerts.SeverityInfo && al.SubjectRef == handoverID {
			foundOpenAlert = true
		}
	}
	if !foundOpenAlert {
		t.Fatalf("expected open info alert %q for %s, got %+v", handover.AlertKindOpen, handoverID, alList.Alerts)
	}

	// Helper to call ResolveHandoverItem over Connect RPC.
	callResolve := func(tok, idem, itemID string, act v1.HandoverAction, toID, note string) (*v1.ResolveHandoverItemResponse, error) {
		req := &v1.ResolveHandoverItemRequest{
			IdempotencyKey: idem,
			ItemId:         itemID,
			Action:         act,
			Note:           note,
		}
		if toID != "" {
			req.ToMemberId = proto.String(toID)
		}
		return adminCli.ResolveHandoverItem(bearerCtx(tok), req)
	}

	// ---- STEP 3: Automation reassign validation ----
	// Reassigning automation 1 to mem_nobuilder (no `builder` role in prj_alpha) MUST be refused!
	if _, err := callResolve(adminTok, "idem_aut1_bad", autItems[0].GetId(),
		v1.HandoverAction_HANDOVER_ACTION_REASSIGN, "mem_nobuilder", "try non-builder"); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("reassign automation to non-builder err=%v (code=%v), want PermissionDenied", err, connect.CodeOf(err))
	}
	// Verify DB owner unchanged after refused reassign.
	var autOwner string
	_ = st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT owner_id FROM automation WHERE id = ?`, autItems[0].GetRef()).Scan(&autOwner)
	})
	if autOwner != "mem_leaver" {
		t.Fatalf("automation owner changed after refused reassign: %q", autOwner)
	}

	// Reassigning automation 1 to mem_builder (holds `builder` in prj_alpha) SUCCEEDS!
	resAut1, err := callResolve(adminTok, "idem_aut1_ok", autItems[0].GetId(),
		v1.HandoverAction_HANDOVER_ACTION_REASSIGN, "mem_builder", "handed to Leo")
	if err != nil {
		t.Fatalf("reassign automation 1 to builder: %v", err)
	}
	if resAut1.GetItem().GetState() != v1.HandoverItemState_HANDOVER_ITEM_STATE_REASSIGNED ||
		resAut1.GetHandoverState() != v1.HandoverState_HANDOVER_STATE_OPEN {
		t.Fatalf("unexpected resAut1: %+v", resAut1)
	}
	_ = st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT owner_id FROM automation WHERE id = ?`, autItems[0].GetRef()).Scan(&autOwner)
	})
	if autOwner != "mem_builder" {
		t.Fatalf("automation 1 owner_id = %q, want mem_builder", autOwner)
	}

	// ---- STEP 4: Waive authorization & audit ----
	// `waive` by admin MUST be refused (super_admin_only).
	if _, err := callResolve(adminTok, "idem_waive_admin", autItems[1].GetId(),
		v1.HandoverAction_HANDOVER_ACTION_WAIVE, "", "admin attempt"); err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("admin waive err=%v (code=%v), want PermissionDenied", err, connect.CodeOf(err))
	}
	// `waive` by super_admin with empty note MUST be refused (invalid_argument).
	if _, err := callResolve(ownerTok, "idem_waive_empty", autItems[1].GetId(),
		v1.HandoverAction_HANDOVER_ACTION_WAIVE, "", "   "); err == nil || connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("super_admin empty-note waive err=%v (code=%v), want InvalidArgument", err, connect.CodeOf(err))
	}
	// `waive` by super_admin with note SUCCEEDS and writes audited row.
	resWaive, err := callResolve(ownerTok, "idem_waive_ok", autItems[1].GetId(),
		v1.HandoverAction_HANDOVER_ACTION_WAIVE, "", "automation superseded by CI pipeline")
	if err != nil {
		t.Fatalf("super_admin waive: %v", err)
	}
	if resWaive.GetItem().GetState() != v1.HandoverItemState_HANDOVER_ITEM_STATE_WAIVED {
		t.Fatalf("expected WAIVED state, got %v", resWaive.GetItem().GetState())
	}

	// Verify handover.item_resolved arrived on stream.Hub.
	_ = hubRec.waitForType(t, handover.EventHandoverItemResolved, 5*time.Second)

	// ---- STEP 5: Overdue > 7 days warning reminder with FakeClock ----
	// Advance 6 days: NOT overdue yet.
	clk.Advance(6 * 24 * time.Hour)
	sweepEarly, err := hndSvc.SweepOverdueReminders(ctx)
	if err != nil {
		t.Fatalf("SweepOverdueReminders (day 6): %v", err)
	}
	if len(sweepEarly.OverdueRaised) != 0 {
		t.Fatalf("expected 0 overdue reminders at day 6, got %v", sweepEarly.OverdueRaised)
	}

	// Advance 2 more days (total 8 days > 7 days): MUST trigger `handover_overdue` warning alert!
	clk.Advance(2 * 24 * time.Hour)
	sweepLate, err := hndSvc.SweepOverdueReminders(ctx)
	if err != nil {
		t.Fatalf("SweepOverdueReminders (day 8): %v", err)
	}
	if len(sweepLate.OverdueRaised) != 1 || sweepLate.OverdueRaised[0] != handoverID {
		t.Fatalf("expected overdue reminder for %s at day 8, got %+v", handoverID, sweepLate)
	}
	alAfterOverdue, err := alSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{handover.AlertKindOverdue},
	})
	if err != nil {
		t.Fatalf("ListAlerts overdue: %v", err)
	}
	if len(alAfterOverdue.Alerts) != 1 || alAfterOverdue.Alerts[0].Severity != alerts.SeverityWarning {
		t.Fatalf("expected 1 open warning alert %q, got %+v", handover.AlertKindOverdue, alAfterOverdue.Alerts)
	}

	// FakeClock advanced 8 days, so the original 15-minute access token naturally expired;
	// obtain a fresh admin access token before resolving the remaining items.
	adminTok, _ = signInMember(t, ctx, authCli, ff, "ou_admin", v1.ClientKind_CLIENT_KIND_MACOS)

	// ---- STEP 6: Resolve all remaining 7 items & verify concrete side effects ----

	// (3) Close pending approval -> cancels two_person_request via real twoperson.Manager.
	if _, err := callResolve(adminTok, "idem_apr", approvalItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_CLOSE, "", "cancelled during offboarding"); err != nil {
		t.Fatalf("close approval item: %v", err)
	}
	tpAfter, err := tpMgr.Get(ctx, tpReq.ID)
	if err != nil || tpAfter.State != twoperson.StateCancelled {
		t.Fatalf("two_person_request state = %s (err=%v), want cancelled", tpAfter.State, err)
	}

	// (4) Reassign on-duty slot to active admin mem_admin2.
	if _, err := callResolve(adminTok, "idem_od", onDutyItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_REASSIGN, "mem_admin2", "covered by Lin"); err != nil {
		t.Fatalf("reassign on-duty slot: %v", err)
	}
	var slotMember string
	_ = st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT member_id FROM on_duty_slot WHERE id = 'ods_mia_1'`).Scan(&slotMember)
	})
	if slotMember != "mem_admin2" {
		t.Fatalf("on_duty_slot.member_id = %q, want mem_admin2", slotMember)
	}

	// (5) Close provider login (keep account as is).
	if _, err := callResolve(adminTok, "idem_prov", provItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_CLOSE, "", "shared org subscription kept"); err != nil {
		t.Fatalf("close provider login item: %v", err)
	}

	// (6) Close wall pairing -> revokes wall_device.token_hash.
	if _, err := callResolve(adminTok, "idem_wall", wallItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_CLOSE, "", "revoked old wall pairing"); err != nil {
		t.Fatalf("close wall pairing item: %v", err)
	}
	var wallTokNull bool
	_ = st.Read(ctx, func(r *store.Reader) error {
		var tok *string
		if err := r.QueryRowContext(ctx, `SELECT token_hash FROM wall_device WHERE id = 'wal_mia_1'`).Scan(&tok); err != nil {
			return err
		}
		wallTokNull = tok == nil || *tok == ""
		return nil
	})
	if !wallTokNull {
		t.Fatalf("expected wall_device token_hash cleared on close")
	}

	// (7) Close held lock -> releases lock in real locks.Manager!
	if _, err := callResolve(adminTok, "idem_lock", lockItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_CLOSE, "", "released branch lock"); err != nil {
		t.Fatalf("close lock item: %v", err)
	}
	heldLocks, err := lockMgr.List(ctx)
	if err != nil {
		t.Fatalf("locks.List: %v", err)
	}
	if len(heldLocks) != 0 {
		t.Fatalf("expected 0 held locks after handover close, got %+v", heldLocks)
	}

	// (8) Close devinfo recipient -> links/creates `remove_release_manager` checklist_run.
	if _, err := callResolve(adminTok, "idem_devinfo", devItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_CLOSE, "", "started remove_release_manager checklist"); err != nil {
		t.Fatalf("close devinfo recipient item: %v", err)
	}
	var chkCount int
	_ = st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM checklist_run WHERE kind = 'remove_release_manager' AND subject = 'mem_leaver'`).Scan(&chkCount)
	})
	if chkCount != 1 {
		t.Fatalf("expected 1 linked remove_release_manager checklist_run, got %d", chkCount)
	}

	// (9) Close FINAL item (build node) -> revokes node in real nodes.Manager, completes handover,
	//     emits `handover.completed`, and clears both alerts!
	resFinal, err := callResolve(adminTok, "idem_node", nodeItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_CLOSE, "", "revoked Mia's build node")
	if err != nil {
		t.Fatalf("close final build_node item: %v", err)
	}
	if resFinal.GetHandoverState() != v1.HandoverState_HANDOVER_STATE_COMPLETED {
		t.Fatalf("final item resolution handover_state = %v, want COMPLETED", resFinal.GetHandoverState())
	}
	nodeRec, err := nodeMgr.GetNodeRecord(ctx, nodeID)
	if err != nil || nodeRec.State != nodes.StateRevoked {
		t.Fatalf("build node state = %s (err=%v), want revoked", nodeRec.State, err)
	}

	// Verify handover row is completed with non-nil completed_at and 0 open items.
	doneResp, err := adminCli.GetHandover(bearerCtx(adminTok), &v1.GetHandoverRequest{HandoverId: handoverID})
	if err != nil {
		t.Fatalf("GetHandover completed: %v", err)
	}
	if doneResp.GetHandover().GetState() != v1.HandoverState_HANDOVER_STATE_COMPLETED ||
		doneResp.GetHandover().CompletedAt == nil ||
		doneResp.GetHandover().GetOpenItems() != 0 {
		t.Fatalf("completed handover mismatch: %+v", doneResp.GetHandover())
	}

	// Verify `handover.completed` arrived live on stream.Hub (`hub` topic).
	compEv := hubRec.waitForType(t, handover.EventHandoverCompleted, 5*time.Second)
	if compEv.GetHandoverCompleted().GetHandoverId() != handoverID || compEv.GetHandoverCompleted().GetOpenItems() != 0 {
		t.Fatalf("handover.completed payload = %+v", compEv.GetHandoverCompleted())
	}

	// Verify BOTH `handover_open` and `handover_overdue` alerts were automatically cleared!
	alFinal, err := alSvc.ListAlerts(ctx, "mem_admin", alerts.ListFilter{
		State: alerts.StateOpen,
		Kinds: []string{handover.AlertKindOpen, handover.AlertKindOverdue},
	})
	if err != nil {
		t.Fatalf("ListAlerts final: %v", err)
	}
	if len(alFinal.Alerts) != 0 {
		t.Fatalf("expected 0 open handover alerts after completion, got %+v", alFinal.Alerts)
	}

	// Verify audit trail contains handover.started, handover.item_resolved (including waive), handover.completed
	// and passes full cryptographic hash-chain verification!
	rep, err := audit.Verify(ctx, st)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v mismatch=%+v", rep.OK, err, rep.Mismatch)
	}

	var sawStarted, sawWaivedAudit, sawCompleted bool
	if err := st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT actor, action, target, details FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var actor, action, target, details string
			if err := rows.Scan(&actor, &action, &target, &details); err != nil {
				return err
			}
			switch action {
			case handover.AuditActionStarted:
				if target == handoverID {
					sawStarted = true
				}
			case handover.AuditActionItemResolved:
				if target == autItems[1].GetId() && actor == "mem_owner" {
					var m map[string]any
					if uerr := json.Unmarshal([]byte(details), &m); uerr == nil && m["action"] == handover.ActionWaive && m["note"] == "automation superseded by CI pipeline" {
						sawWaivedAudit = true
					}
				}
			case handover.AuditActionCompleted:
				if target == handoverID {
					sawCompleted = true
				}
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("inspect audit rows: %v", err)
	}
	if !sawStarted || !sawWaivedAudit || !sawCompleted {
		t.Fatalf("missing expected audit rows: started=%v waived=%v completed=%v", sawStarted, sawWaivedAudit, sawCompleted)
	}

	// Double-resolving an already completed handover item is refused cleanly (passes api.Server error gate).
	if _, err := callResolve(adminTok, "idem_dup", nodeItem.GetId(),
		v1.HandoverAction_HANDOVER_ACTION_CLOSE, "", "again"); err == nil || connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("double-resolve on completed handover err=%v (code=%v), want InvalidArgument", err, connect.CodeOf(err))
	}

	// Ensure errors.Is check works cleanly on domain sentinel errors too.
	if _, err := hndSvc.GetHandover(ctx, handover.GetHandoverInput{ActorID: "mem_admin", HandoverID: "hnd_missing"}); !errors.Is(err, handover.ErrNotFound) {
		t.Fatalf("missing handover err = %v, want ErrNotFound", err)
	}
}
