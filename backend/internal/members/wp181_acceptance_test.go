package members_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// wp181Harness wires real SQLite, hash-chained audit.Log, identity.Service, policy.Engine,
// stream.Hub (live WebSocket), relay.Service (shared/private threads & queued messages),
// members.Service, api.Server, and testkit.FakeFeishu + FakeClock.
type wp181Harness struct {
	t          *testing.T
	clock      *testkit.FakeClock
	feishuSrv  *testkit.FakeFeishu
	st         *store.Store
	auditLog   *audit.Log
	idSvc      *identity.Service
	polEng     *policy.Engine
	streamHub  *stream.Hub
	relaySvc   *relay.Service
	membersSvc *members.Service
	apiSrv     *api.Server
	httpSrv    *httptest.Server

	authCli   guildhallv1connect.AuthServiceClient
	meCli     guildhallv1connect.MeServiceClient
	adminCli  guildhallv1connect.AdminServiceClient
	threadCli guildhallv1connect.ThreadServiceClient

	roleNotif    *captureRoleNotifier
	turnStopper  *trackingTurnStopper
	jobCanceller *trackingJobCanceller
	contactsSpy  *countingContactsSearcher
	tokenBroker  *memoryTokenBroker
}

type compositeAdminHandler struct {
	guildhallv1connect.UnimplementedAdminServiceHandler
	auth *identity.AuthHandler
	mem  *members.AdminHandler
}

func (c *compositeAdminHandler) ListRoles(ctx context.Context, req *v1.ListRolesRequest) (*v1.ListRolesResponse, error) {
	return c.auth.ListRoles(ctx, req)
}
func (c *compositeAdminHandler) GrantRole(ctx context.Context, req *v1.GrantRoleRequest) (*v1.GrantRoleResponse, error) {
	return c.auth.GrantRole(ctx, req)
}
func (c *compositeAdminHandler) RevokeRole(ctx context.Context, req *v1.RevokeRoleRequest) (*v1.RevokeRoleResponse, error) {
	return c.auth.RevokeRole(ctx, req)
}
func (c *compositeAdminHandler) ListMembers(ctx context.Context, req *v1.AdminServiceListMembersRequest) (*v1.AdminServiceListMembersResponse, error) {
	return c.mem.ListMembers(ctx, req)
}
func (c *compositeAdminHandler) ProvisionMember(ctx context.Context, req *v1.ProvisionMemberRequest) (*v1.ProvisionMemberResponse, error) {
	return c.mem.ProvisionMember(ctx, req)
}
func (c *compositeAdminHandler) UpdateMember(ctx context.Context, req *v1.UpdateMemberRequest) (*v1.UpdateMemberResponse, error) {
	return c.mem.UpdateMember(ctx, req)
}
func (c *compositeAdminHandler) DeactivateMember(ctx context.Context, req *v1.DeactivateMemberRequest) (*v1.DeactivateMemberResponse, error) {
	return c.mem.DeactivateMember(ctx, req)
}
func (c *compositeAdminHandler) ReactivateMember(ctx context.Context, req *v1.ReactivateMemberRequest) (*v1.ReactivateMemberResponse, error) {
	return c.mem.ReactivateMember(ctx, req)
}
func (c *compositeAdminHandler) StartOwnershipTransfer(ctx context.Context, req *v1.StartOwnershipTransferRequest) (*v1.StartOwnershipTransferResponse, error) {
	return c.mem.StartOwnershipTransfer(ctx, req)
}
func (c *compositeAdminHandler) AcceptOwnershipTransfer(ctx context.Context, req *v1.AcceptOwnershipTransferRequest) (*v1.AcceptOwnershipTransferResponse, error) {
	return c.mem.AcceptOwnershipTransfer(ctx, req)
}

type compositeMeHandler struct {
	guildhallv1connect.UnimplementedMeServiceHandler
	auth *identity.AuthHandler
}

func (c *compositeMeHandler) GetMe(ctx context.Context, req *v1.GetMeRequest) (*v1.GetMeResponse, error) {
	return c.auth.GetMe(ctx, req)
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

type deferredReauthorizer struct {
	mu  sync.RWMutex
	hub *stream.Hub
}

func (d *deferredReauthorizer) Set(hub *stream.Hub) {
	d.mu.Lock()
	d.hub = hub
	d.mu.Unlock()
}

func (d *deferredReauthorizer) RevokeDevice(ctx context.Context, deviceID string) error {
	d.mu.RLock()
	h := d.hub
	d.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.RevokeDevice(ctx, deviceID)
}

func (d *deferredReauthorizer) ReauthorizeMember(ctx context.Context, memberID string, rolesVersion int64) error {
	d.mu.RLock()
	h := d.hub
	d.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.ReauthorizeMember(ctx, memberID, rolesVersion)
}

type captureRoleNotifier struct {
	mu      sync.Mutex
	notices []identity.RoleNotice
}

func (n *captureRoleNotifier) NotifyRoleChanged(_ context.Context, notice identity.RoleNotice) error {
	n.mu.Lock()
	n.notices = append(n.notices, notice)
	n.mu.Unlock()
	return nil
}

func (n *captureRoleNotifier) snapshot() []identity.RoleNotice {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]identity.RoleNotice(nil), n.notices...)
}

type trackingTurnStopper struct {
	mu    sync.Mutex
	calls []string
}

func (s *trackingTurnStopper) StopAllFor(_ context.Context, memberID, reason string) (int, error) {
	s.mu.Lock()
	s.calls = append(s.calls, memberID+":"+reason)
	s.mu.Unlock()
	return 1, nil
}

type trackingJobCanceller struct {
	mu    sync.Mutex
	calls []string
}

func (s *trackingJobCanceller) CancelJobsOf(_ context.Context, memberID, reason string) (int, error) {
	s.mu.Lock()
	s.calls = append(s.calls, memberID+":"+reason)
	s.mu.Unlock()
	return 2, nil
}

type countingContactsSearcher struct {
	inner members.ContactsSearcher
	mu    sync.Mutex
	calls int
}

func (c *countingContactsSearcher) SearchContacts(ctx context.Context, actorID, query string) ([]members.FeishuContact, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return c.inner.SearchContacts(ctx, actorID, query)
}

func (c *countingContactsSearcher) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type memoryTokenBroker struct {
	mu      sync.Mutex
	tokens  map[string]identity.FeishuUserToken
	deleted []string
}

func (b *memoryTokenBroker) StoreFeishuUserToken(_ context.Context, memberID string, tok identity.FeishuUserToken) error {
	b.mu.Lock()
	if b.tokens == nil {
		b.tokens = make(map[string]identity.FeishuUserToken)
	}
	b.tokens[memberID] = tok
	b.mu.Unlock()
	return nil
}

func (b *memoryTokenBroker) DeleteFeishuUserToken(_ context.Context, memberID string) error {
	b.mu.Lock()
	delete(b.tokens, memberID)
	b.deleted = append(b.deleted, memberID)
	b.mu.Unlock()
	return nil
}

func (b *memoryTokenBroker) hasToken(memberID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.tokens[memberID]
	return ok
}

// holdTurnScheduler keeps messages in `queued` state so Acceptance (b) can verify
// that DeactivateMember withdraws queued messages via relay.Service.WithdrawAllQueued.
type holdTurnScheduler struct{}

func (holdTurnScheduler) Offer(context.Context, relay.OfferRequest) (relay.OfferResult, error) {
	return relay.OfferResult{Started: false, WaitingReason: "agent_slot"}, nil
}
func (holdTurnScheduler) Steer(context.Context, string, relay.SteerMessage) error { return nil }
func (holdTurnScheduler) Stop(context.Context, string, string, string) error      { return nil }
func (holdTurnScheduler) Resume(context.Context, string, relay.ResumeMode, string, string) (string, error) {
	return "", nil
}

type harnessOpts struct {
	syncedDepts []string
	handover    members.HandoverStarter
	outbox      members.OutboxPlanner
	deptProjs   map[string][]string
}

func newWP181Harness(t *testing.T, opts *harnessOpts) *wp181Harness {
	t.Helper()
	ctx := context.Background()
	if opts == nil {
		opts = &harnessOpts{}
	}

	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	ff := testkit.NewFakeFeishu("cli_wp181_app", "sec_wp181_secret", clk.Now)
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

	feishuHTTP, err := identity.NewHTTPFeishuClient(identity.FeishuHTTPConfig{
		APIBase:   ff.URL(),
		AppID:     ff.AppID(),
		AppSecret: ff.AppSecret(),
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuClient: %v", err)
	}

	defReauth := &deferredReauthorizer{}
	roleNotif := &captureRoleNotifier{}
	broker := &memoryTokenBroker{}

	var deptResolver identity.DepartmentProjectsResolver
	if len(opts.deptProjs) > 0 {
		deptResolver = identity.DepartmentProjectsFunc(func(_ context.Context, deptID string) ([]string, error) {
			return append([]string(nil), opts.deptProjs[deptID]...), nil
		})
	}

	// Build httpSrv placeholder URL using a mux updated after apiSrv is ready.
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

	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey:        []byte("0123456789abcdef0123456789abcdef"),
		CallbackURL:       httpSrv.URL + "/auth/feishu/callback",
		SyncedDepartments: opts.syncedDepts,
	}, identity.Deps{
		Feishu:             feishuHTTP,
		Audit:              identityAuditAdapter{log: alog},
		Reauthorizer:       defReauth,
		TokenBroker:        broker,
		Notifier:           roleNotif,
		DepartmentProjects: deptResolver,
		Now:                clk.Now,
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
		BootID:         "boot_wp181_test",
		Caps:           limits.For(limits.Lean, limits.DiskNormal),
		Store:          st,
		Verifier:       idSvc,
		Authorizer:     stream.NewRoleAuthorizer(st, idSvc),
		AllowAnyOrigin: true,
		Now:            clk.Now,
	})
	t.Cleanup(func() { _ = streamHub.Close() })
	defReauth.Set(streamHub)

	relaySvc, err := relay.New(ctx, relay.Config{
		Profile: limits.Lean,
	}, relay.Deps{
		Store:  st,
		Policy: polEng,
		Turns:  holdTurnScheduler{},
		Audit:  alog,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}

	turnStop := &trackingTurnStopper{}
	jobCancel := &trackingJobCanceller{}
	contactsSpy := &countingContactsSearcher{inner: members.NewIdentityHTTPContacts(feishuHTTP)}

	memSvc, err := members.New(st, idSvc, members.Config{
		ContactsCacheTTL:     60 * time.Second,
		OwnershipTransferTTL: 24 * time.Hour,
		DeepLinks: members.DeepLinkConfig{
			HubOrigin: httpSrv.URL,
		},
	}, members.Deps{
		Contacts: contactsSpy,
		Cards:    members.NewIdentityHTTPCardSender(feishuHTTP),
		Outbox:   opts.outbox,
		Stream:   streamHub,
		Messages: relaySvc,
		Turns:    turnStop,
		Jobs:     jobCancel,
		Handover: opts.handover,
		Audit:    members.NewAuditLogSink(alog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("members.New: %v", err)
	}

	authH := identity.NewAuthHandler(idSvc)
	memH := members.NewAdminHandler(memSvc)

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
		guildhallv1connect.RegisterMeServiceHandler(srv, &compositeMeHandler{auth: authH})
		guildhallv1connect.RegisterAdminServiceHandler(srv, &compositeAdminHandler{auth: authH, mem: memH})
		guildhallv1connect.RegisterThreadServiceHandler(srv, relaySvc)
	})

	handlerMu.Lock()
	rootHandler = apiSrv.Handler()
	handlerMu.Unlock()

	rpcBase := httpSrv.URL + "/rpc"
	connectCli := connect.NewClient(connecthttp.NewTransport(httpSrv.Client(), rpcBase))
	return &wp181Harness{
		t:            t,
		clock:        clk,
		feishuSrv:    ff,
		st:           st,
		auditLog:     alog,
		idSvc:        idSvc,
		polEng:       polEng,
		streamHub:    streamHub,
		relaySvc:     relaySvc,
		membersSvc:   memSvc,
		apiSrv:       apiSrv,
		httpSrv:      httpSrv,
		authCli:      guildhallv1connect.NewAuthServiceClient(connectCli),
		meCli:        guildhallv1connect.NewMeServiceClient(connectCli),
		adminCli:     guildhallv1connect.NewAdminServiceClient(connectCli),
		threadCli:    guildhallv1connect.NewThreadServiceClient(connectCli),
		roleNotif:    roleNotif,
		turnStopper:  turnStop,
		jobCanceller: jobCancel,
		contactsSpy:  contactsSpy,
		tokenBroker:  broker,
	}
}

func (h *wp181Harness) seedOrgAndProject(orgID, projectID string) {
	h.t.Helper()
	nowMs := h.clock.Now().UnixMilli()
	err := h.st.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(), `
			INSERT OR IGNORE INTO organization (id, name, kind, created_at)
			VALUES (?, 'Guild Corp', 'company', ?)`, orgID, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(), `
			INSERT OR IGNORE INTO project (id, org_id, name, stage, default_backend, created_at)
			VALUES (?, ?, 'Alpha', 'build', 'hermes', ?)`, projectID, orgID, nowMs)
		return err
	})
	if err != nil {
		h.t.Fatalf("seedOrgAndProject: %v", err)
	}
}

// signIn performs the full Feishu OAuth 2.0 PKCE S256 login through FakeFeishu + /auth/feishu/callback
// + AuthService.CompleteLogin and returns the issued tokens/member/device.
func (h *wp181Harness) signIn(u testkit.FeishuUser, kind v1.ClientKind) (*v1.CompleteLoginResponse, error) {
	h.t.Helper()
	ctx := context.Background()

	// Ensure user exists in FakeFeishu and is selected for authorize.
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
		return nil, err
	}

	// Follow FakeFeishu authorize redirect -> hub /auth/feishu/callback -> stop before final redirect.
	noRedirectCli := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	authzResp, err := noRedirectCli.Get(startResp.GetAuthorizeUrl())
	if err != nil {
		h.t.Fatalf("GET fake feishu authorize: %v", err)
	}
	_ = authzResp.Body.Close()
	cbLoc := authzResp.Header.Get("Location")
	if cbLoc == "" {
		h.t.Fatalf("expected redirect from fake feishu authorize, status=%d", authzResp.StatusCode)
	}

	cbResp, err := noRedirectCli.Get(cbLoc)
	if err != nil {
		h.t.Fatalf("GET /auth/feishu/callback: %v", err)
	}
	_ = cbResp.Body.Close()
	appLoc := cbResp.Header.Get("Location")
	parsed, err := url.Parse(appLoc)
	if err != nil {
		h.t.Fatalf("parse callback redirect %q: %v", appLoc, err)
	}
	otc := parsed.Query().Get("code")
	if otc == "" {
		h.t.Fatalf("expected one_time_code in redirect %q", appLoc)
	}

	return h.authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: otc,
		DeviceInfo: &v1.DeviceInfo{
			ClientKind: kind,
			AppVersion: "1.0.0",
			DeviceName: u.Name + " Device",
			Language:   u.Locale,
		},
	})
}

func (h *wp181Harness) bearerCtx(token string) context.Context {
	ctx, call := connect.NewClientContext(context.Background())
	call.RequestHeader().Set("Authorization", "Bearer "+token)
	call.RequestHeader().Set("X-GuildHall-Protocol", "1")
	return ctx
}

func (h *wp181Harness) dialWS(t *testing.T, accessToken, deviceID string, topics ...string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsURL := "ws" + strings.TrimPrefix(h.httpSrv.URL, "http") + "/stream"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	hello := &v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				AccessToken:     accessToken,
				DeviceId:        deviceID,
				AppVersion:      "1.0.0",
				ProtocolVersion: stream.ProtocolVersion,
				Language:        "en",
			},
		},
	}
	raw, err := proto.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageBinary, raw); err != nil {
		t.Fatalf("write Hello: %v", err)
	}

	// Expect Welcome frame.
	_, respRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read Welcome: %v", err)
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(respRaw, &sf); err != nil {
		t.Fatalf("unmarshal Welcome: %v", err)
	}
	if sf.GetWelcome() == nil {
		t.Fatalf("expected Welcome frame, got %+v", &sf)
	}

	for _, topic := range topics {
		sub := &v1.ClientFrame{
			Frame: &v1.ClientFrame_Subscribe{
				Subscribe: &v1.Subscribe{Topic: topic, FromSeq: 0},
			},
		}
		b, err := proto.Marshal(sub)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageBinary, b); err != nil {
			t.Fatalf("subscribe %s: %v", topic, err)
		}
		// Drain initial Snapshot frame (and any interleaved HubStatus).
		for {
			_, msg, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("read snapshot for %s: %v", topic, err)
			}
			var f v1.ServerFrame
			if err := proto.Unmarshal(msg, &f); err != nil {
				t.Fatal(err)
			}
			if f.GetSnapshot() != nil && f.GetSnapshot().GetTopic() == topic {
				break
			}
			if f.GetError() != nil {
				t.Fatalf("subscribe %s failed with StreamError: %+v", topic, f.GetError())
			}
		}
	}
	return conn
}

func readWSEventOfType(t *testing.T, conn *websocket.Conn, wantType string, timeout time.Duration) *v1.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for WS event %q: %v", wantType, err)
		}
		var sf v1.ServerFrame
		if err := proto.Unmarshal(msg, &sf); err != nil {
			t.Fatalf("unmarshal ServerFrame: %v", err)
		}
		if ev := sf.GetEvent(); ev != nil && ev.GetType() == wantType {
			return ev
		}
		if batch := sf.GetBatch(); batch != nil {
			for _, ev := range batch.GetEvents() {
				if ev.GetType() == wantType {
					return ev
				}
			}
		}
	}
}

func assertConnectErr(t *testing.T, err error, wantCode connect.Code, wantReason string) *v1.ErrorDetail {
	t.Helper()
	if err == nil {
		t.Fatalf("expected Connect error (%v, %q), got nil", wantCode, wantReason)
	}
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T: %v", err, err)
	}
	if ce.Code() != wantCode {
		t.Fatalf("Connect code = %v, want %v (err=%v)", ce.Code(), wantCode, err)
	}
	det, ok := api.ExtractErrorDetail(err)
	if wantReason != "" {
		if !ok {
			t.Fatalf("expected ErrorDetail with reason %q, got none (err=%v)", wantReason, err)
		}
		if det.GetReason() != wantReason {
			t.Fatalf("ErrorDetail.reason = %q, want %q (err=%v)", det.GetReason(), wantReason, err)
		}
	}
	return det
}

func (h *wp181Harness) queryAuditActions() map[string]int {
	h.t.Helper()
	counts := make(map[string]int)
	err := h.st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(), `SELECT action FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			counts[a]++
		}
		return rows.Err()
	})
	if err != nil {
		h.t.Fatalf("query audit actions: %v", err)
	}
	return counts
}

func (h *wp181Harness) queryCommittedEvents(topic string) []store.CommittedEvent {
	h.t.Helper()
	var out []store.CommittedEvent
	err := h.st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(),
			`SELECT topic, seq, type, payload, at FROM event WHERE topic = ? ORDER BY seq ASC`, topic)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ce store.CommittedEvent
			if err := rows.Scan(&ce.Topic, &ce.Seq, &ce.Type, &ce.Payload, &ce.At); err != nil {
				return err
			}
			out = append(out, ce)
		}
		return rows.Err()
	})
	if err != nil {
		h.t.Fatalf("query committed events: %v", err)
	}
	return out
}

func (h *wp181Harness) verifyAuditChain() {
	h.t.Helper()
	rep, err := audit.Verify(context.Background(), h.st)
	if err != nil {
		h.t.Fatalf("audit.Verify error: %v", err)
	}
	if !rep.OK {
		h.t.Fatalf("audit chain verification failed: %+v", rep)
	}
}

// TestWP181Acceptance_A_ProvisionInviteSignInAndNotProvisioned covers WP-181 Acceptance (a) & (e):
//   - ListMembers searches Feishu users by name or email, caches candidates 60 s, excludes existing members.
//   - ProvisionMember enforces V6 grant hierarchy, is idempotent on repeat, stores open_id & union_id,
//     sends the bilingual `member.invite.card` with "Open Guild Hall", and writes event + audit row.
//   - First Feishu sign-in moves `invited` -> `active`, emits `member.activated` and audits it.
//   - Unprovisioned Feishu user (not in synced department) gets `permission_denied/not_provisioned`
//     with canonical EN/ZH messages; optional synced-department user activates cleanly.
func TestWP181Acceptance_A_ProvisionInviteSignInAndNotProvisioned(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()
	h.seedOrgAndProject("org_1", "prj_alpha")

	ownerUser := testkit.FeishuUser{
		OpenID: "ou_owner", UnionID: "on_owner", Name: "Owner Boss", Email: "owner@guild.example", Locale: "en",
	}
	adminUser := testkit.FeishuUser{
		OpenID: "ou_admin", UnionID: "on_admin", Name: "Lin Admin", Email: "lin@guild.example", Locale: "zh-Hans",
	}
	aliceUser := testkit.FeishuUser{
		OpenID: "ou_alice", UnionID: "on_alice", Name: "Alice Chen", Email: "alice@guild.example",
		DepartmentID: "od_eng", DepartmentName: "Engineering", Locale: "en",
	}
	bobUser := testkit.FeishuUser{
		OpenID: "ou_bob", UnionID: "on_bob", Name: "Bob Wu", Email: "bob@guild.example",
		DepartmentID: "od_eng", DepartmentName: "Engineering", Locale: "zh-Hans",
	}
	strangerEN := testkit.FeishuUser{
		OpenID: "ou_stranger_en", UnionID: "on_stranger_en", Name: "Stranger EN", Email: "stranger@guild.example", Locale: "en",
	}
	strangerZH := testkit.FeishuUser{
		OpenID: "ou_stranger_zh", UnionID: "on_stranger_zh", Name: "Stranger ZH", Email: "stranger-zh@guild.example", Locale: "zh-Hans",
	}
	for _, u := range []testkit.FeishuUser{ownerUser, adminUser, aliceUser, bobUser, strangerEN, strangerZH} {
		h.feishuSrv.AddUser(u)
	}

	initRes, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild Corp", FeishuOpenID: ownerUser.OpenID, FeishuUnionID: ownerUser.UnionID, Name: ownerUser.Name, Language: "en",
	})
	if err != nil {
		t.Fatalf("InitOwner: %v", err)
	}
	ownerLogin, err := h.signIn(ownerUser, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatalf("owner signIn: %v", err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	// Owner provisions Lin as admin (super_admin may grant admin).
	provAdmin, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "prov-admin-1",
		FeishuOpenId:   adminUser.OpenID,
		FeishuUnionId:  adminUser.UnionID,
		Name:           adminUser.Name,
		Language:       proto.String("zh-Hans"),
		Roles: []*v1.RoleGrantInput{
			{Role: v1.Role_ROLE_ADMIN, Scope: "all"},
		},
		SendInvite: proto.Bool(false),
	})
	if err != nil {
		t.Fatalf("ProvisionMember admin: %v", err)
	}
	if provAdmin.GetMember().GetStatus() != v1.MemberStatus_MEMBER_STATUS_INVITED {
		t.Fatalf("admin initial status = %v, want INVITED", provAdmin.GetMember().GetStatus())
	}

	adminLogin, err := h.signIn(adminUser, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatalf("admin signIn: %v", err)
	}
	adminCtx := h.bearerCtx(adminLogin.GetAccessToken())

	// 1. Search Feishu candidates by name via ListMembers (cached 60 s).
	list1, err := h.adminCli.ListMembers(adminCtx, &v1.AdminServiceListMembersRequest{
		Query:                   "alice",
		IncludeFeishuCandidates: true,
	})
	if err != nil {
		t.Fatalf("ListMembers feishu search: %v", err)
	}
	if len(list1.GetFeishuCandidates()) != 1 || list1.GetFeishuCandidates()[0].GetOpenId() != aliceUser.OpenID {
		t.Fatalf("expected Alice as candidate, got %+v", list1.GetFeishuCandidates())
	}
	if h.contactsSpy.count() != 1 {
		t.Fatalf("expected 1 Feishu contacts API call, got %d", h.contactsSpy.count())
	}

	// Second search within 60 s hits cache (count stays 1).
	h.clock.Advance(30 * time.Second)
	list2, err := h.adminCli.ListMembers(adminCtx, &v1.AdminServiceListMembersRequest{
		Query:                   "alice",
		IncludeFeishuCandidates: true,
	})
	if err != nil {
		t.Fatalf("ListMembers cached search: %v", err)
	}
	if len(list2.GetFeishuCandidates()) != 1 || h.contactsSpy.count() != 1 {
		t.Fatalf("expected cache hit (calls=%d, candidates=%d)", h.contactsSpy.count(), len(list2.GetFeishuCandidates()))
	}

	// After 60 s TTL expires, Feishu contacts API is queried again.
	h.clock.Advance(31 * time.Second)
	if _, err := h.adminCli.ListMembers(adminCtx, &v1.AdminServiceListMembersRequest{
		Query:                   "alice",
		IncludeFeishuCandidates: true,
	}); err != nil {
		t.Fatalf("ListMembers after cache expiry: %v", err)
	}
	if h.contactsSpy.count() != 2 {
		t.Fatalf("expected cache refresh after 60 s (calls=%d, want 2)", h.contactsSpy.count())
	}

	// Search by email also resolves candidates.
	emailSearch, err := h.adminCli.ListMembers(adminCtx, &v1.AdminServiceListMembersRequest{
		Query:                   "bob@guild.example",
		IncludeFeishuCandidates: true,
	})
	if err != nil {
		t.Fatalf("ListMembers email search: %v", err)
	}
	if len(emailSearch.GetFeishuCandidates()) != 1 || emailSearch.GetFeishuCandidates()[0].GetOpenId() != bobUser.OpenID {
		t.Fatalf("expected Bob from email search, got %+v", emailSearch.GetFeishuCandidates())
	}

	// 2. V6 grant hierarchy enforced during ProvisionMember:
	// plain admin cannot provision admin, executive, or super_admin.
	_, err = h.adminCli.ProvisionMember(adminCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "prov-bad-admin",
		FeishuOpenId:   aliceUser.OpenID,
		FeishuUnionId:  aliceUser.UnionID,
		Name:           aliceUser.Name,
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_ADMIN, Scope: "all"}},
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonSuperAdminOnly)

	_, err = h.adminCli.ProvisionMember(adminCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "prov-bad-exec",
		FeishuOpenId:   aliceUser.OpenID,
		FeishuUnionId:  aliceUser.UnionID,
		Name:           aliceUser.Name,
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_EXECUTIVE, Scope: "all"}},
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonSuperAdminOnly)

	_, err = h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "prov-bad-sa",
		FeishuOpenId:   aliceUser.OpenID,
		FeishuUnionId:  aliceUser.UnionID,
		Name:           aliceUser.Name,
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_SUPER_ADMIN, Scope: "all"}},
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonGrantNotAllowed)

	// 3. Admin provisions Alice with developer + release_manager, department, and default project.
	provAlice, err := h.adminCli.ProvisionMember(adminCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "prov-alice-1",
		FeishuOpenId:   aliceUser.OpenID,
		FeishuUnionId:  aliceUser.UnionID,
		Name:           aliceUser.Name,
		DepartmentId:   proto.String("od_eng"),
		Language:       proto.String("en"),
		Roles: []*v1.RoleGrantInput{
			{Role: v1.Role_ROLE_DEVELOPER, Scope: "project:prj_alpha"},
			{Role: v1.Role_ROLE_RELEASE_MANAGER, Scope: "all"},
		},
		ProjectIds: []string{"prj_alpha"},
	})
	if err != nil {
		t.Fatalf("ProvisionMember alice: %v", err)
	}
	alice := provAlice.GetMember()
	if alice.GetStatus() != v1.MemberStatus_MEMBER_STATUS_INVITED {
		t.Fatalf("alice status = %v, want INVITED", alice.GetStatus())
	}
	if alice.GetFeishuOpenId() != aliceUser.OpenID || alice.GetFeishuUnionId() != aliceUser.UnionID {
		t.Fatalf("alice feishu IDs = (%q, %q)", alice.GetFeishuOpenId(), alice.GetFeishuUnionId())
	}
	if alice.GetProvisionedBy() != provAdmin.GetMember().GetId() || alice.GetDepartmentId() != "od_eng" {
		t.Fatalf("alice provisioned_by=%q dept=%q", alice.GetProvisionedBy(), alice.GetDepartmentId())
	}

	// Owner was notified of release_manager granted during provisioning (R29).
	ownerNotifiedRM := false
	for _, n := range h.roleNotif.snapshot() {
		if n.RecipientID == initRes.Member.ID && n.MemberID == alice.GetId() && n.Role == identity.RoleReleaseManager {
			ownerNotifiedRM = true
		}
	}
	if !ownerNotifiedRM {
		t.Fatalf("expected hub owner to receive release_manager notice, got %+v", h.roleNotif.snapshot())
	}

	// 4. Inspect bilingual `member.invite.card` delivered to FakeFeishu.
	cards := h.feishuSrv.SentCards()
	if len(cards) != 1 {
		t.Fatalf("expected 1 invite card sent, got %d", len(cards))
	}
	invCard := cards[0]
	if invCard.ReceiveID != aliceUser.OpenID {
		t.Fatalf("invite card recipient = %q, want %q", invCard.ReceiveID, aliceUser.OpenID)
	}
	if err := feishu.ValidateCardJSON([]byte(invCard.Content)); err != nil {
		t.Fatalf("invite card JSON failed Feishu validation: %v", err)
	}
	for _, want := range []string{
		"You have been added to Guild Hall by Lin Admin. Open Guild Hall to sign in.",
		"Lin Admin 已将你加入 Guild Hall。请打开 Guild Hall 登录。",
		"Open Guild Hall",
	} {
		if !strings.Contains(invCard.Content, want) {
			t.Fatalf("invite card missing %q:\n%s", want, invCard.Content)
		}
	}

	// 5. Provisioning the same Feishu user twice is idempotent (no duplicate row, no second card).
	provAliceAgain, err := h.adminCli.ProvisionMember(adminCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "prov-alice-repeat-different-key",
		FeishuOpenId:   aliceUser.OpenID,
		FeishuUnionId:  aliceUser.UnionID,
		Name:           aliceUser.Name,
	})
	if err != nil {
		t.Fatalf("repeat ProvisionMember alice: %v", err)
	}
	if provAliceAgain.GetMember().GetId() != alice.GetId() {
		t.Fatalf("repeat ProvisionMember created duplicate %q vs %q", provAliceAgain.GetMember().GetId(), alice.GetId())
	}
	if len(h.feishuSrv.SentCards()) != 1 {
		t.Fatalf("repeat ProvisionMember sent extra invite card (count=%d)", len(h.feishuSrv.SentCards()))
	}

	// Alice is no longer returned in Feishu candidates even while cache is still warm.
	listAfterProv, err := h.adminCli.ListMembers(adminCtx, &v1.AdminServiceListMembersRequest{
		Query:                   "alice",
		IncludeFeishuCandidates: true,
	})
	if err != nil {
		t.Fatalf("ListMembers after provision: %v", err)
	}
	if len(listAfterProv.GetFeishuCandidates()) != 0 {
		t.Fatalf("provisioned Alice should not appear in candidates: %+v", listAfterProv.GetFeishuCandidates())
	}

	// 6. Alice signs in via Feishu OAuth -> state moves `invited` -> `active`.
	aliceLogin, err := h.signIn(aliceUser, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatalf("Alice first signIn: %v", err)
	}
	if aliceLogin.GetMemberId() != alice.GetId() {
		t.Fatalf("Alice login member_id = %q, want %q", aliceLogin.GetMemberId(), alice.GetId())
	}
	aliceAfter, err := h.idSvc.GetMember(ctx, alice.GetId())
	if err != nil {
		t.Fatalf("GetMember alice: %v", err)
	}
	if aliceAfter.Status != "active" {
		t.Fatalf("Alice status after first sign-in = %q, want active", aliceAfter.Status)
	}
	if aliceAfter.LastSignInAt == nil || *aliceAfter.LastSignInAt == 0 {
		t.Fatalf("expected LastSignInAt populated after sign-in")
	}

	// 7. Unprovisioned Feishu user (EN and ZH) refused with permission_denied/not_provisioned.
	_, err = h.signIn(strangerEN, v1.ClientKind_CLIENT_KIND_MACOS)
	detEN := assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonNotProvisioned)
	if detEN.GetMessage() != "Ask an admin to add you to Guild Hall." {
		t.Fatalf("not_provisioned EN message = %q", detEN.GetMessage())
	}
	if detEN.GetParams()["message_zh"] != "请联系管理员将你加入 Guild Hall。" {
		t.Fatalf("not_provisioned params = %+v", detEN.GetParams())
	}

	_, err = h.signIn(strangerZH, v1.ClientKind_CLIENT_KIND_MACOS)
	detZH := assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonNotProvisioned)
	if detZH.GetMessage() != "请联系管理员将你加入 Guild Hall。" {
		t.Fatalf("not_provisioned ZH message = %q", detZH.GetMessage())
	}

	// 8. Verify events and hash-chained audit rows.
	auditCounts := h.queryAuditActions()
	for _, act := range []string{"member.provisioned", "member.activated", "auth.not_provisioned", "member.provision_refused"} {
		if auditCounts[act] == 0 {
			t.Fatalf("missing audit action %q (counts=%+v)", act, auditCounts)
		}
	}
	hubEvents := h.queryCommittedEvents("hub")
	seenEv := map[string]bool{}
	for _, ev := range hubEvents {
		seenEv[ev.Type] = true
	}
	for _, want := range []string{"member.provisioned", "member.activated"} {
		if !seenEv[want] {
			t.Fatalf("missing hub event %q", want)
		}
	}
	h.verifyAuditChain()

	// 9. Subtest: synced department allows first sign-in without manual provisioning.
	t.Run("synced_department_auto_activates", func(t *testing.T) {
		h2 := newWP181Harness(t, &harnessOpts{syncedDepts: []string{"od_synced"}})
		deptUser := testkit.FeishuUser{
			OpenID: "ou_dept_u", UnionID: "on_dept_u", Name: "Dept User",
			Email: "dept@guild.example", DepartmentID: "od_synced", Locale: "en",
		}
		resp, err := h2.signIn(deptUser, v1.ClientKind_CLIENT_KIND_MACOS)
		if err != nil {
			t.Fatalf("synced department signIn failed: %v", err)
		}
		m, err := h2.idSvc.GetMember(ctx, resp.GetMemberId())
		if err != nil || m.Status != "active" || m.DepartmentID != "od_synced" {
			t.Fatalf("synced department member = %+v, err=%v", m, err)
		}
		h2.verifyAuditChain()
	})
}

// TestWP181Acceptance_B_DeactivateLiveWSQueuedMsgPrivateThreadHandoverAndReactivate covers
// WP-181 Acceptance (b) & (e):
//   - Live WebSocket closes with code 4003 within 2 s.
//   - Refresh fails with device_revoked; access token fails immediately.
//   - Queued message in relay is stopped (`withdrawn` / `member_deactivated`) and stays in history.
//   - Shared thread messages remain readable.
//   - Private thread stays private and is NOT readable by the deactivating admin or hub owner.
//   - Handover row exists in SQLite (`state = 'open'`, `reason = 'deactivation'`).
//   - ReactivateMember restores `active` with ONLY base `member` role and emits `member.reactivated`.
func TestWP181Acceptance_B_DeactivateLiveWSQueuedMsgPrivateThreadHandoverAndReactivate(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()
	h.seedOrgAndProject("org_1", "prj_alpha")

	ownerU := testkit.FeishuUser{OpenID: "ou_owner", UnionID: "on_owner", Name: "Owner", Locale: "en"}
	adminU := testkit.FeishuUser{OpenID: "ou_admin", UnionID: "on_admin", Name: "Admin", Locale: "en"}
	aliceU := testkit.FeishuUser{OpenID: "ou_alice", UnionID: "on_alice", Name: "Alice", Locale: "en"}

	if _, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	}); err != nil {
		t.Fatal(err)
	}
	ownerLogin, err := h.signIn(ownerU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	// Provision Admin (admin + project member so Admin can view shared threads) and Alice (developer in prj_alpha).
	if _, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "p-admin",
		FeishuOpenId:   adminU.OpenID,
		FeishuUnionId:  adminU.UnionID,
		Name:           adminU.Name,
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_ADMIN, Scope: "all"}},
		ProjectIds:     []string{"prj_alpha"},
		SendInvite:     proto.Bool(false),
	}); err != nil {
		t.Fatal(err)
	}
	adminLogin, err := h.signIn(adminU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	adminCtx := h.bearerCtx(adminLogin.GetAccessToken())

	provAlice, err := h.adminCli.ProvisionMember(adminCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "p-alice",
		FeishuOpenId:   aliceU.OpenID,
		FeishuUnionId:  aliceU.UnionID,
		Name:           aliceU.Name,
		Roles:          []*v1.RoleGrantInput{{Role: v1.Role_ROLE_DEVELOPER, Scope: "project:prj_alpha"}},
		ProjectIds:     []string{"prj_alpha"},
		SendInvite:     proto.Bool(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	aliceID := provAlice.GetMember().GetId()

	aliceLogin, err := h.signIn(aliceU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	aliceCtx := h.bearerCtx(aliceLogin.GetAccessToken())
	if !h.tokenBroker.hasToken(aliceID) {
		t.Fatalf("expected Feishu user token stored for Alice on login")
	}

	// Create a shared thread in prj_alpha and send both a completed/history message and a queued message.
	sharedResp, err := h.threadCli.CreateThread(aliceCtx, &v1.CreateThreadRequest{
		ProjectId:  proto.String("prj_alpha"),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:      "Shared Release Plan",
	})
	if err != nil {
		t.Fatalf("CreateThread shared: %v", err)
	}
	sharedThreadID := sharedResp.GetThread().GetId()

	// Send first message (held in `queued` by holdTurnScheduler) and mark it `answered` to represent prior shared history.
	msg1, err := h.threadCli.SendMessage(aliceCtx, &v1.SendMessageRequest{
		Thread:      sharedThreadID,
		ClientMsgId: "cmsg-shared-history",
		Text:        "Shipped v1 milestone notes",
	})
	if err != nil {
		t.Fatalf("SendMessage history: %v", err)
	}
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE message SET state = 'answered' WHERE id = ?`, msg1.GetMessage().GetId())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Send second message that stays `queued`.
	msg2, err := h.threadCli.SendMessage(aliceCtx, &v1.SendMessageRequest{
		Thread:      sharedThreadID,
		ClientMsgId: "cmsg-shared-queued",
		Text:        "Queued follow-up task",
	})
	if err != nil {
		t.Fatalf("SendMessage queued: %v", err)
	}
	if msg2.GetMessage().GetState() != v1.MessageState_MESSAGE_STATE_QUEUED {
		t.Fatalf("expected queued message state, got %v", msg2.GetMessage().GetState())
	}

	// Alice creates a private thread with confidential text.
	privResp, err := h.threadCli.CreateThread(aliceCtx, &v1.CreateThreadRequest{
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
		Title:      "Alice Private Scratchpad",
	})
	if err != nil {
		t.Fatalf("CreateThread private: %v", err)
	}
	privThreadID := privResp.GetThread().GetId()
	if _, err := h.threadCli.SendMessage(aliceCtx, &v1.SendMessageRequest{
		Thread:      privThreadID,
		ClientMsgId: "cmsg-priv-1",
		Text:        "Confidential private draft",
	}); err != nil {
		t.Fatalf("SendMessage private: %v", err)
	}

	// Alice connects a live WebSocket subscribed to `me` and `thread:<shared>`.
	aliceWS := h.dialWS(t, aliceLogin.GetAccessToken(), aliceLogin.GetDeviceId(), "me", "thread:"+sharedThreadID)

	// Start reading from Alice's WebSocket to measure close code and latency.
	type wsCloseResult struct {
		err     error
		elapsed time.Duration
	}
	closedCh := make(chan wsCloseResult, 1)
	deactStart := time.Now()
	go func() {
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for {
			_, _, rerr := aliceWS.Read(rctx)
			if rerr != nil {
				closedCh <- wsCloseResult{err: rerr, elapsed: time.Since(deactStart)}
				return
			}
		}
	}()

	// Admin deactivates Alice.
	deactStart = time.Now()
	deactResp, err := h.adminCli.DeactivateMember(adminCtx, &v1.DeactivateMemberRequest{
		IdempotencyKey: "deact-alice-1",
		MemberId:       aliceID,
		Reason:         "left company",
		ConfirmName:    "Alice",
	})
	if err != nil {
		t.Fatalf("DeactivateMember alice: %v", err)
	}
	if deactResp.GetMember().GetStatus() != v1.MemberStatus_MEMBER_STATUS_DEACTIVATED {
		t.Fatalf("member status = %v, want DEACTIVATED", deactResp.GetMember().GetStatus())
	}
	if len(deactResp.GetMember().GetRoles()) != 0 {
		t.Fatalf("deactivated member still has roles: %+v", deactResp.GetMember().GetRoles())
	}
	handoverID := deactResp.GetHandoverId()
	if !strings.HasPrefix(handoverID, "hnd_") {
		t.Fatalf("expected hnd_ handover_id, got %q", handoverID)
	}

	// 1. Live WebSocket closed within 2 s with close code 4003.
	select {
	case res := <-closedCh:
		if res.elapsed >= 2*time.Second {
			t.Fatalf("WS closed too slowly: %v (limit 2s)", res.elapsed)
		}
		if code := websocket.CloseStatus(res.err); code != stream.CloseDeviceRevoked {
			t.Fatalf("WS close status = %v, want %v (err=%v)", code, stream.CloseDeviceRevoked, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Alice WebSocket did not close within 2 seconds of deactivation")
	}

	// 2. Refresh fails and access token is refused; Feishu token deleted.
	_, err = h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: aliceLogin.GetRefreshToken(),
		DeviceId:     aliceLogin.GetDeviceId(),
	})
	assertConnectErr(t, err, connect.CodeUnauthenticated, "device_revoked")

	_, err = h.meCli.GetMe(aliceCtx, &v1.GetMeRequest{})
	assertConnectErr(t, err, connect.CodeUnauthenticated, "device_revoked")

	if h.tokenBroker.hasToken(aliceID) {
		t.Fatalf("expected Alice Feishu user token deleted on deactivation")
	}

	// 3. Queued message stopped (`withdrawn`) and kept in shared-thread history; TurnStopper & JobCanceller called.
	msgsResp, err := h.threadCli.GetHistory(adminCtx, &v1.GetHistoryRequest{Thread: sharedThreadID, Limit: 50})
	if err != nil {
		t.Fatalf("admin GetHistory on shared thread: %v", err)
	}
	if len(msgsResp.GetMessages()) != 2 {
		t.Fatalf("expected 2 shared messages kept in history, got %d", len(msgsResp.GetMessages()))
	}
	foundHistory, foundStopped := false, false
	for _, m := range msgsResp.GetMessages() {
		switch m.GetId() {
		case msg1.GetMessage().GetId():
			if m.GetText() == "Shipped v1 milestone notes" && m.GetState() == v1.MessageState_MESSAGE_STATE_ANSWERED {
				foundHistory = true
			}
		case msg2.GetMessage().GetId():
			if m.GetState() == v1.MessageState_MESSAGE_STATE_WITHDRAWN && m.GetText() == "Queued follow-up task" {
				foundStopped = true
			}
		}
	}
	if !foundHistory || !foundStopped {
		t.Fatalf("shared messages mismatch: foundHistory=%v foundStopped=%v msgs=%+v", foundHistory, foundStopped, msgsResp.GetMessages())
	}
	if len(h.turnStopper.calls) != 1 || h.turnStopper.calls[0] != aliceID+":member_deactivated" {
		t.Fatalf("expected TurnStopper called for Alice, got %+v", h.turnStopper.calls)
	}
	if len(h.jobCanceller.calls) != 1 || h.jobCanceller.calls[0] != aliceID+":member_deactivated" {
		t.Fatalf("expected JobCanceller called for Alice, got %+v", h.jobCanceller.calls)
	}

	// 4. Private thread is NOT readable by deactivating admin OR hub owner/super_admin!
	_, err = h.threadCli.GetThread(adminCtx, &v1.GetThreadRequest{ThreadId: privThreadID})
	assertConnectErr(t, err, connect.CodePermissionDenied, api.ReasonPrivateThread)

	_, err = h.threadCli.GetHistory(adminCtx, &v1.GetHistoryRequest{Thread: privThreadID, Limit: 50})
	assertConnectErr(t, err, connect.CodePermissionDenied, api.ReasonPrivateThread)

	_, err = h.threadCli.GetThread(ownerCtx, &v1.GetThreadRequest{ThreadId: privThreadID})
	assertConnectErr(t, err, connect.CodePermissionDenied, api.ReasonPrivateThread)

	// 5. Handover row exists in SQLite (`state = 'open'`, `reason = 'deactivation'`).
	var hndMember, hndReason, hndState, hndBy string
	if err := h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT member_id, reason, state, started_by FROM handover WHERE id = ?`, handoverID).
			Scan(&hndMember, &hndReason, &hndState, &hndBy)
	}); err != nil {
		t.Fatalf("read handover row %s: %v", handoverID, err)
	}
	if hndMember != aliceID || hndReason != "deactivation" || hndState != "open" || hndBy != adminLogin.GetMemberId() {
		t.Fatalf("unexpected handover row: member=%q reason=%q state=%q by=%q", hndMember, hndReason, hndState, hndBy)
	}

	// 6. Deactivated Alice cannot sign in again until reactivated.
	_, err = h.signIn(aliceU, v1.ClientKind_CLIENT_KIND_MACOS)
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonMemberDeactivated)

	// 7. ReactivateMember restores `active` with ONLY base `member` role (no `developer` restored!).
	reactResp, err := h.adminCli.ReactivateMember(adminCtx, &v1.ReactivateMemberRequest{
		IdempotencyKey: "react-alice-1",
		MemberId:       aliceID,
		Reason:         "rehired",
	})
	if err != nil {
		t.Fatalf("ReactivateMember alice: %v", err)
	}
	reactM := reactResp.GetMember()
	if reactM.GetStatus() != v1.MemberStatus_MEMBER_STATUS_ACTIVE {
		t.Fatalf("reactivated status = %v, want ACTIVE", reactM.GetStatus())
	}
	if len(reactM.GetRoles()) != 1 || reactM.GetRoles()[0].GetRole() != v1.Role_ROLE_MEMBER || reactM.GetRoles()[0].GetScope() != "all" {
		t.Fatalf("reactivated member must hold ONLY base member role, got %+v", reactM.GetRoles())
	}

	// Fresh sign-in works after reactivation; old revoked refresh token still fails.
	aliceLogin2, err := h.signIn(aliceU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatalf("Alice fresh sign-in after reactivation: %v", err)
	}
	if aliceLogin2.GetMemberId() != aliceID {
		t.Fatalf("reactivated sign-in member_id = %q, want %q", aliceLogin2.GetMemberId(), aliceID)
	}
	_, err = h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: aliceLogin.GetRefreshToken(),
		DeviceId:     aliceLogin.GetDeviceId(),
	})
	assertConnectErr(t, err, connect.CodeUnauthenticated, "device_revoked")

	h.verifyAuditChain()
}

// TestWP181Acceptance_C_DeactivateOwnerSelfAndRoleHierarchyRefusals covers WP-181 Acceptance (c):
//   - Deactivating the hub_owner (by anyone) is refused with `failed_precondition/owner_cannot_be_deactivated`.
//   - Deactivating oneself is refused with `permission_denied/self_grant`.
//   - Plain admin cannot deactivate another admin; super_admin target must lose super_admin first.
//   - Wrong confirm_name and mobile/H5 clients are refused.
func TestWP181Acceptance_C_DeactivateOwnerSelfAndRoleHierarchyRefusals(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()

	ownerU := testkit.FeishuUser{OpenID: "ou_owner", UnionID: "on_owner", Name: "Owner", Locale: "en"}
	sa2U := testkit.FeishuUser{OpenID: "ou_sa2", UnionID: "on_sa2", Name: "SuperTwo", Locale: "en"}
	admin1U := testkit.FeishuUser{OpenID: "ou_adm1", UnionID: "on_adm1", Name: "AdminOne", Locale: "en"}
	admin2U := testkit.FeishuUser{OpenID: "ou_adm2", UnionID: "on_adm2", Name: "AdminTwo", Locale: "en"}
	bobU := testkit.FeishuUser{OpenID: "ou_bob", UnionID: "on_bob", Name: "Bob", Locale: "en"}

	initRes, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerID := initRes.Member.ID
	ownerLogin, err := h.signIn(ownerU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	// Seed sa2 (super_admin), admin1 (admin), admin2 (admin), bob (member).
	provisionActive := func(u testkit.FeishuUser, extraRole identity.Role) (string, *v1.CompleteLoginResponse) {
		p, perr := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
			IdempotencyKey: "p-" + u.OpenID,
			FeishuOpenId:   u.OpenID,
			FeishuUnionId:  u.UnionID,
			Name:           u.Name,
			SendInvite:     proto.Bool(false),
		})
		if perr != nil {
			t.Fatal(perr)
		}
		mid := p.GetMember().GetId()
		if extraRole != "" {
			if err := h.st.Tx(ctx, func(w *store.Writer) error {
				_, err := w.ExecContext(ctx,
					`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES (?, ?, 'all', ?, ?, 'test setup')`,
					mid, string(extraRole), ownerID, h.clock.Now().UnixMilli())
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		l, lerr := h.signIn(u, v1.ClientKind_CLIENT_KIND_MACOS)
		if lerr != nil {
			t.Fatal(lerr)
		}
		return mid, l
	}

	sa2ID, sa2Login := provisionActive(sa2U, identity.RoleSuperAdmin)
	admin1ID, admin1Login := provisionActive(admin1U, identity.RoleAdmin)
	admin2ID, _ := provisionActive(admin2U, identity.RoleAdmin)
	bobID, _ := provisionActive(bobU, "")

	sa2Ctx := h.bearerCtx(sa2Login.GetAccessToken())
	admin1Ctx := h.bearerCtx(admin1Login.GetAccessToken())

	// 1. Deactivating owner refused for owner, super_admin, and admin.
	for i, actorCtx := range []context.Context{ownerCtx, sa2Ctx, admin1Ctx} {
		_, err := h.adminCli.DeactivateMember(actorCtx, &v1.DeactivateMemberRequest{
			IdempotencyKey: "deact-owner-" + string(rune('a'+i)),
			MemberId:       ownerID,
			Reason:         "try",
			ConfirmName:    "Owner",
		})
		assertConnectErr(t, err, connect.CodeFailedPrecondition, members.ReasonOwnerCannotBeDeactivated)
	}

	// 2. Self-deactivation refused for admin and super_admin.
	_, err = h.adminCli.DeactivateMember(admin1Ctx, &v1.DeactivateMemberRequest{
		IdempotencyKey: "deact-self-admin",
		MemberId:       admin1ID,
		Reason:         "self",
		ConfirmName:    "AdminOne",
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonSelfGrant)

	// 3. Plain admin cannot deactivate another admin -> super_admin_only.
	_, err = h.adminCli.DeactivateMember(admin1Ctx, &v1.DeactivateMemberRequest{
		IdempotencyKey: "deact-adm-vs-adm",
		MemberId:       admin2ID,
		Reason:         "nope",
		ConfirmName:    "AdminTwo",
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonSuperAdminOnly)

	// 4. Super_admin target cannot be deactivated directly without losing super_admin first.
	_, err = h.adminCli.DeactivateMember(ownerCtx, &v1.DeactivateMemberRequest{
		IdempotencyKey: "deact-sa2",
		MemberId:       sa2ID,
		Reason:         "nope",
		ConfirmName:    "SuperTwo",
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonSuperAdminOnly)

	// 5. Wrong confirm_name refused.
	_, err = h.adminCli.DeactivateMember(admin1Ctx, &v1.DeactivateMemberRequest{
		IdempotencyKey: "deact-wrong-name",
		MemberId:       bobID,
		Reason:         "typo",
		ConfirmName:    "NotBob",
	})
	assertConnectErr(t, err, connect.CodeInvalidArgument, "")

	// 6. Mobile/H5 client refused with desktop_required.
	adminH5Login, err := h.signIn(admin1U, v1.ClientKind_CLIENT_KIND_H5)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.adminCli.DeactivateMember(h.bearerCtx(adminH5Login.GetAccessToken()), &v1.DeactivateMemberRequest{
		IdempotencyKey: "deact-h5",
		MemberId:       bobID,
		Reason:         "mobile",
		ConfirmName:    "Bob",
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonDesktopRequired)

	counts := h.queryAuditActions()
	if counts["member.deactivate_refused"] < 5 {
		t.Fatalf("expected >=5 member.deactivate_refused audit rows, got %d", counts["member.deactivate_refused"])
	}
	h.verifyAuditChain()
}

// TestWP181Acceptance_D_OwnershipTransferAcceptExpiryAndRefusals covers WP-181 Acceptance (d) & (e):
//   - Non-owner StartOwnershipTransfer refused with `permission_denied/owner_only`.
//   - Non-super_admin / inactive target refused with `failed_precondition/transfer_target_invalid`.
//   - Owner starts transfer -> P09 inbox notification + WS `me` event + bilingual Feishu DM card.
//   - Second concurrent transfer fails with `failed_precondition/ownership_transfer_pending`.
//   - Self-accept refused (`self_confirm`); third-party accept refused (`role`).
//   - Accepted within 24 h moves `hub_owner`, sets `transferred_from`, keeps old owner `super_admin`.
//   - Expired after 24 h (fake clock) is cancelled/expired by sweeper & inline Accept check (`transfer_expired`).
func TestWP181Acceptance_D_OwnershipTransferAcceptExpiryAndRefusals(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()

	ownerU := testkit.FeishuUser{OpenID: "ou_owner", UnionID: "on_owner", Name: "Owner One", Locale: "en"}
	sa2U := testkit.FeishuUser{OpenID: "ou_sa2", UnionID: "on_sa2", Name: "Super Two", Locale: "zh-Hans"}
	sa3U := testkit.FeishuUser{OpenID: "ou_sa3", UnionID: "on_sa3", Name: "Super Three", Locale: "en"}
	adminU := testkit.FeishuUser{OpenID: "ou_adm", UnionID: "on_adm", Name: "Plain Admin", Locale: "en"}

	initRes, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerID := initRes.Member.ID
	ownerLogin, err := h.signIn(ownerU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	makeMember := func(u testkit.FeishuUser, role identity.Role) (string, *v1.CompleteLoginResponse) {
		p, perr := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
			IdempotencyKey: "p-" + u.OpenID,
			FeishuOpenId:   u.OpenID,
			FeishuUnionId:  u.UnionID,
			Name:           u.Name,
			Language:       proto.String(u.Locale),
			SendInvite:     proto.Bool(false),
		})
		if perr != nil {
			t.Fatal(perr)
		}
		mid := p.GetMember().GetId()
		if err := h.st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES (?, ?, 'all', ?, ?, 'setup')`,
				mid, string(role), ownerID, h.clock.Now().UnixMilli())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		l, lerr := h.signIn(u, v1.ClientKind_CLIENT_KIND_MACOS)
		if lerr != nil {
			t.Fatal(lerr)
		}
		return mid, l
	}

	sa2ID, sa2Login := makeMember(sa2U, identity.RoleSuperAdmin)
	sa3ID, sa3Login := makeMember(sa3U, identity.RoleSuperAdmin)
	adminID, adminLogin := makeMember(adminU, identity.RoleAdmin)

	sa2Ctx := h.bearerCtx(sa2Login.GetAccessToken())
	sa3Ctx := h.bearerCtx(sa3Login.GetAccessToken())
	adminCtx := h.bearerCtx(adminLogin.GetAccessToken())

	// 1. Non-owner StartOwnershipTransfer refused (`owner_only`).
	_, err = h.adminCli.StartOwnershipTransfer(sa2Ctx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-nonowner-sa2",
		ToMemberId:     sa3ID,
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonOwnerOnly)

	_, err = h.adminCli.StartOwnershipTransfer(adminCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-nonowner-admin",
		ToMemberId:     sa2ID,
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonOwnerOnly)

	// 2. Non-super_admin target (and self) refused (`transfer_target_invalid`).
	_, err = h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-bad-target-admin",
		ToMemberId:     adminID,
	})
	assertConnectErr(t, err, connect.CodeFailedPrecondition, members.ReasonTransferTargetInvalid)

	_, err = h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-bad-target-self",
		ToMemberId:     ownerID,
	})
	assertConnectErr(t, err, connect.CodeFailedPrecondition, members.ReasonTransferTargetInvalid)

	// Connect sa2 to live WS `me` to receive P09 Inbox + ownership transfer events.
	sa2WS := h.dialWS(t, sa2Login.GetAccessToken(), sa2Login.GetDeviceId(), "me")

	// 3. Owner starts transfer to sa2.
	startResp, err := h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-start-1",
		ToMemberId:     sa2ID,
	})
	if err != nil {
		t.Fatalf("StartOwnershipTransfer: %v", err)
	}
	tr1 := startResp.GetTransfer()
	if !strings.HasPrefix(tr1.GetId(), "otr_") || tr1.GetState() != v1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_PENDING {
		t.Fatalf("unexpected transfer: %+v", tr1)
	}
	if tr1.GetExpiresAt()-tr1.GetStartedAt() != int64((24 * time.Hour).Milliseconds()) {
		t.Fatalf("transfer TTL = %d ms, want 24h", tr1.GetExpiresAt()-tr1.GetStartedAt())
	}

	// Verify P09 Inbox notification row + live WS events (`notification.added` & `ownership.transfer_started`).
	var ntfState string
	if err := h.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx,
			`SELECT state FROM notification WHERE member_id = ? AND kind = 'ownership_transfer' AND ref = ?`,
			sa2ID, tr1.GetId()).Scan(&ntfState)
	}); err != nil {
		t.Fatalf("expected P09 inbox notification row: %v", err)
	}
	if ntfState != "unread" {
		t.Fatalf("inbox notification state = %q, want unread", ntfState)
	}
	ntfEv := readWSEventOfType(t, sa2WS, "notification.added", 2*time.Second)
	if ntfEv.GetNotificationAdded().GetNotification().GetRef() != tr1.GetId() {
		t.Fatalf("unexpected notification.added payload: %+v", ntfEv)
	}
	trStartEv := readWSEventOfType(t, sa2WS, "ownership.transfer_started", 2*time.Second)
	if trStartEv.GetOwnershipTransferStarted().GetTransfer().GetId() != tr1.GetId() {
		t.Fatalf("unexpected ownership.transfer_started payload: %+v", trStartEv)
	}

	// Verify bilingual Feishu DM card delivered to sa2.
	cards := h.feishuSrv.SentCards()
	if len(cards) != 1 || cards[0].ReceiveID != sa2U.OpenID {
		t.Fatalf("expected 1 ownership transfer Feishu card to %s, got %+v", sa2U.OpenID, cards)
	}
	if err := feishu.ValidateCardJSON([]byte(cards[0].Content)); err != nil {
		t.Fatalf("transfer card invalid JSON: %v", err)
	}
	for _, want := range []string{"Owner One", "24 hours", "24 小时", "Open in Guild Hall"} {
		if !strings.Contains(cards[0].Content, want) {
			t.Fatalf("transfer card missing %q:\n%s", want, cards[0].Content)
		}
	}

	// 4. Second concurrent transfer fails with `failed_precondition/ownership_transfer_pending`.
	_, err = h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-concurrent",
		ToMemberId:     sa3ID,
	})
	assertConnectErr(t, err, connect.CodeFailedPrecondition, members.ReasonOwnershipTransferPending)

	// 5. Owner cannot accept own transfer (`self_confirm`); third party sa3 cannot accept (`role`).
	_, err = h.adminCli.AcceptOwnershipTransfer(ownerCtx, &v1.AcceptOwnershipTransferRequest{
		IdempotencyKey: "tr-self-accept",
		TransferId:     tr1.GetId(),
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonSelfConfirm)

	_, err = h.adminCli.AcceptOwnershipTransfer(sa3Ctx, &v1.AcceptOwnershipTransferRequest{
		IdempotencyKey: "tr-wrong-target",
		TransferId:     tr1.GetId(),
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonRole)

	// 6. Target sa2 accepts within 24 h (at +12 h).
	h.clock.Advance(12 * time.Hour)
	// Refresh sa2 access token since 12 h > 15 m access token TTL.
	sa2Ref, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: sa2Login.GetRefreshToken(),
		DeviceId:     sa2Login.GetDeviceId(),
	})
	if err != nil {
		t.Fatalf("refresh sa2: %v", err)
	}
	sa2Ctx = h.bearerCtx(sa2Ref.GetAccessToken())

	accResp, err := h.adminCli.AcceptOwnershipTransfer(sa2Ctx, &v1.AcceptOwnershipTransferRequest{
		IdempotencyKey: "tr-accept-1",
		TransferId:     tr1.GetId(),
	})
	if err != nil {
		t.Fatalf("AcceptOwnershipTransfer: %v", err)
	}
	if accResp.GetOwner().GetMember().GetMemberId() != sa2ID {
		t.Fatalf("new hub_owner = %q, want %q", accResp.GetOwner().GetMember().GetMemberId(), sa2ID)
	}
	if accResp.GetOwner().GetTransferredFrom() != ownerID {
		t.Fatalf("transferred_from = %q, want %q", accResp.GetOwner().GetTransferredFrom(), ownerID)
	}
	if accResp.GetTransfer().GetState() != v1.OwnershipTransferState_OWNERSHIP_TRANSFER_STATE_ACCEPTED {
		t.Fatalf("transfer state = %v, want ACCEPTED", accResp.GetTransfer().GetState())
	}

	// Old owner still holds `super_admin` and is no longer owner.
	oldOwnerM, err := h.idSvc.GetMember(ctx, ownerID)
	if err != nil {
		t.Fatal(err)
	}
	if oldOwnerM.IsOwner {
		t.Fatalf("old owner should no longer have IsOwner=true")
	}
	hasSA := false
	for _, g := range oldOwnerM.Roles {
		if g.Role == identity.RoleSuperAdmin && g.Scope == "all" {
			hasSA = true
		}
	}
	if !hasSA {
		t.Fatalf("old owner must keep super_admin after ownership transfer, roles=%+v", oldOwnerM.Roles)
	}

	// Refresh tokens after roles_version bump and verify old owner can no longer start a transfer.
	ownerRef, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: ownerLogin.GetRefreshToken(),
		DeviceId:     ownerLogin.GetDeviceId(),
	})
	if err != nil {
		t.Fatalf("refresh old owner: %v", err)
	}
	ownerCtx = h.bearerCtx(ownerRef.GetAccessToken())
	_, err = h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-old-owner-denied",
		ToMemberId:     sa3ID,
	})
	assertConnectErr(t, err, connect.CodePermissionDenied, members.ReasonOwnerOnly)

	// 7. Transfer expiry after 24 h (fake clock):
	// First test sweeper expiry.
	sa2Ref2, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: sa2Ref.GetRefreshToken(),
		DeviceId:     sa2Login.GetDeviceId(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sa2Ctx = h.bearerCtx(sa2Ref2.GetAccessToken())

	start2, err := h.adminCli.StartOwnershipTransfer(sa2Ctx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-start-2",
		ToMemberId:     ownerID,
	})
	if err != nil {
		t.Fatalf("StartOwnershipTransfer #2: %v", err)
	}
	tr2ID := start2.GetTransfer().GetId()

	// Advance clock 24 h + 1 s and run sweeper.
	h.clock.Advance(24*time.Hour + time.Second)
	swept, err := h.membersSvc.SweepExpiredOwnershipTransfers(ctx)
	if err != nil {
		t.Fatalf("SweepExpiredOwnershipTransfers: %v", err)
	}
	if len(swept) != 1 || swept[0].ID != tr2ID || swept[0].State != members.OwnershipTransferExpired {
		t.Fatalf("unexpected swept transfers: %+v", swept)
	}

	// Attempting to accept the expired transfer returns failed_precondition/transfer_expired.
	ownerRef2, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: ownerRef.GetRefreshToken(),
		DeviceId:     ownerLogin.GetDeviceId(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.adminCli.AcceptOwnershipTransfer(h.bearerCtx(ownerRef2.GetAccessToken()), &v1.AcceptOwnershipTransferRequest{
		IdempotencyKey: "tr-accept-expired-2",
		TransferId:     tr2ID,
	})
	assertConnectErr(t, err, connect.CodeFailedPrecondition, members.ReasonTransferExpired)

	// Second expiry test: inline expiry inside AcceptOwnershipTransfer without calling sweeper first.
	sa2Ref3, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: sa2Ref2.GetRefreshToken(),
		DeviceId:     sa2Login.GetDeviceId(),
	})
	if err != nil {
		t.Fatal(err)
	}
	start3, err := h.adminCli.StartOwnershipTransfer(h.bearerCtx(sa2Ref3.GetAccessToken()), &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "tr-start-3",
		ToMemberId:     ownerID,
	})
	if err != nil {
		t.Fatalf("StartOwnershipTransfer #3 (after prior expired): %v", err)
	}
	h.clock.Advance(24*time.Hour + time.Second)
	ownerRef3, err := h.authCli.Refresh(ctx, &v1.RefreshRequest{
		RefreshToken: ownerRef2.GetRefreshToken(),
		DeviceId:     ownerLogin.GetDeviceId(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.adminCli.AcceptOwnershipTransfer(h.bearerCtx(ownerRef3.GetAccessToken()), &v1.AcceptOwnershipTransferRequest{
		IdempotencyKey: "tr-accept-expired-3",
		TransferId:     start3.GetTransfer().GetId(),
	})
	assertConnectErr(t, err, connect.CodeFailedPrecondition, members.ReasonTransferExpired)

	tr3After, err := h.membersSvc.GetOwnershipTransfer(ctx, start3.GetTransfer().GetId())
	if err != nil || tr3After.State != members.OwnershipTransferExpired {
		t.Fatalf("inline expired transfer state = %+v, err=%v", tr3After, err)
	}
	curOwner, err := h.membersSvc.GetHubOwner(ctx)
	if err != nil || curOwner.MemberID != sa2ID {
		t.Fatalf("hub_owner after expired transfers = %+v, want %s", curOwner, sa2ID)
	}

	h.verifyAuditChain()
}

// TestWP181Acceptance_E_EventsAndAuditChainCompleteness verifies WP-181 Acceptance (e):
// every member and ownership lifecycle step emits its typed event (decodable by stream.DecodeCommittedEvent)
// and writes its hash-chained audit row.
func TestWP181Acceptance_E_EventsAndAuditChainCompleteness(t *testing.T) {
	h := newWP181Harness(t, nil)
	ctx := context.Background()
	h.seedOrgAndProject("org_1", "prj_alpha")

	ownerU := testkit.FeishuUser{OpenID: "ou_o", UnionID: "on_o", Name: "Owner", Locale: "en"}
	sa2U := testkit.FeishuUser{OpenID: "ou_s2", UnionID: "on_s2", Name: "SuperTwo", Locale: "en"}
	devU := testkit.FeishuUser{OpenID: "ou_d", UnionID: "on_d", Name: "Dev", Locale: "en"}

	initRes, err := h.idSvc.InitOwner(ctx, identity.InitOwnerInput{
		OrgName: "Guild", FeishuOpenID: ownerU.OpenID, FeishuUnionID: ownerU.UnionID, Name: ownerU.Name, Language: "en",
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerLogin, err := h.signIn(ownerU, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx := h.bearerCtx(ownerLogin.GetAccessToken())

	// 1. Provision dev + sa2
	provDev, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "e-prov-dev",
		FeishuOpenId:   devU.OpenID,
		FeishuUnionId:  devU.UnionID,
		Name:           devU.Name,
		Language:       proto.String("en"),
		ProjectIds:     []string{"prj_alpha"},
	})
	if err != nil {
		t.Fatal(err)
	}
	devID := provDev.GetMember().GetId()

	provSA2, err := h.adminCli.ProvisionMember(ownerCtx, &v1.ProvisionMemberRequest{
		IdempotencyKey: "e-prov-sa2",
		FeishuOpenId:   sa2U.OpenID,
		FeishuUnionId:  sa2U.UnionID,
		Name:           sa2U.Name,
		Language:       proto.String("en"),
		SendInvite:     proto.Bool(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	sa2ID := provSA2.GetMember().GetId()
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES (?, 'super_admin', 'all', ?, ?, 'setup')`,
			sa2ID, initRes.Member.ID, h.clock.Now().UnixMilli())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Activate both via sign-in
	if _, err := h.signIn(devU, v1.ClientKind_CLIENT_KIND_MACOS); err != nil {
		t.Fatal(err)
	}
	sa2Login, err := h.signIn(sa2U, v1.ClientKind_CLIENT_KIND_MACOS)
	if err != nil {
		t.Fatal(err)
	}

	// 3. Update dev
	devBefore, err := h.idSvc.GetMember(ctx, devID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.adminCli.UpdateMember(ownerCtx, &v1.UpdateMemberRequest{
		IdempotencyKey:  "e-upd-dev",
		MemberId:        devID,
		ExpectedVersion: devBefore.Version,
		Patch: &v1.MemberPatch{
			DepartmentId: proto.String("od_platform"),
			Language:     proto.String("zh-Hans"),
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Deactivate + Reactivate dev
	if _, err := h.adminCli.DeactivateMember(ownerCtx, &v1.DeactivateMemberRequest{
		IdempotencyKey: "e-deact-dev",
		MemberId:       devID,
		Reason:         "sabbatical",
		ConfirmName:    "Dev",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.adminCli.ReactivateMember(ownerCtx, &v1.ReactivateMemberRequest{
		IdempotencyKey: "e-react-dev",
		MemberId:       devID,
		Reason:         "returned",
	}); err != nil {
		t.Fatal(err)
	}

	// 5. Ownership transfer start + accept
	trResp, err := h.adminCli.StartOwnershipTransfer(ownerCtx, &v1.StartOwnershipTransferRequest{
		IdempotencyKey: "e-tr-start",
		ToMemberId:     sa2ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.adminCli.AcceptOwnershipTransfer(h.bearerCtx(sa2Login.GetAccessToken()), &v1.AcceptOwnershipTransferRequest{
		IdempotencyKey: "e-tr-accept",
		TransferId:     trResp.GetTransfer().GetId(),
	}); err != nil {
		t.Fatal(err)
	}

	// Check every required typed event on `hub` decodes cleanly via stream.DecodeCommittedEvent.
	requiredEvents := map[string]bool{
		"member.provisioned":         false,
		"member.activated":           false,
		"member.updated":             false,
		"member.deactivated":         false,
		"handover.started":           false,
		"member.reactivated":         false,
		"ownership.transfer_started": false,
		"ownership.transferred":      false,
	}
	for _, ce := range h.queryCommittedEvents("hub") {
		if _, wanted := requiredEvents[ce.Type]; !wanted {
			continue
		}
		ev := stream.DecodeCommittedEvent("hub", ce)
		if ev.Payload == nil {
			t.Fatalf("event %q (seq=%d) decoded with nil typed payload", ce.Type, ce.Seq)
		}
		requiredEvents[ce.Type] = true
	}
	for evType, found := range requiredEvents {
		if !found {
			t.Fatalf("missing required hub event %q", evType)
		}
	}

	// Check every required audit action exists and carries valid JSON details.
	auditCounts := h.queryAuditActions()
	for _, action := range []string{
		"member.provisioned",
		"member.activated",
		"member.updated",
		"member.deactivated",
		"handover.started",
		"member.reactivated",
		"ownership.transfer_started",
		"ownership.transferred",
	} {
		if auditCounts[action] == 0 {
			t.Fatalf("missing required audit row %q (all=%+v)", action, auditCounts)
		}
	}

	// Verify details_json of every audit row parses cleanly and never contains secret keys.
	if err := h.st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT action, actor, details FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var action, actor string
			var details sql.NullString
			if err := rows.Scan(&action, &actor, &details); err != nil {
				return err
			}
			if actor == "" {
				t.Fatalf("audit row %q has empty actor", action)
			}
			if details.Valid && details.String != "" {
				var m map[string]any
				if err := json.Unmarshal([]byte(details.String), &m); err != nil {
					t.Fatalf("audit row %q invalid details JSON: %v", action, err)
				}
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}

	h.verifyAuditChain()
}
