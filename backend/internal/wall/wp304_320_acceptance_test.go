package wall_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/wall"
)

// ---------- fake clock & real integration harness ----------

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t
	c.mu.Unlock()
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// staticTokenVerifier maps bearer tokens directly to identity.Session for real Connect RPC tests.
type staticTokenVerifier struct {
	mu     sync.RWMutex
	tokens map[string]identity.Session
}

func newStaticTokenVerifier() *staticTokenVerifier {
	return &staticTokenVerifier{tokens: make(map[string]identity.Session)}
}

func (v *staticTokenVerifier) add(tok string, sess identity.Session) {
	v.mu.Lock()
	v.tokens[tok] = sess
	v.mu.Unlock()
}

func (v *staticTokenVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	v.mu.RLock()
	sess, ok := v.tokens[rawToken]
	v.mu.RUnlock()
	if !ok {
		return identity.Session{}, identity.ErrTokenExpired
	}
	return sess, nil
}

// bearerRoundTripper attaches Authorization: Bearer and optional extra headers on Connect HTTP requests.
type headerRoundTripper struct {
	base    http.RoundTripper
	headers map[string]string
}

func (rt *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	for k, v := range rt.headers {
		clone.Header.Set(k, v)
	}
	return rt.base.RoundTrip(clone)
}

// wallTestEnv wires real SQLite, real audit.Log, real policy.Engine, real settings.Registry,
// real buildq.Queue, real stream.Hub, real api.Server, and wall.Service over HTTP/WS.
type wallTestEnv struct {
	t           *testing.T
	ctx         context.Context
	loc         *time.Location
	clock       *fakeClock
	store       *store.Store
	auditLog    *audit.Log
	policyEng   *policy.Engine
	settingsReg *settings.Registry
	buildQueue  *buildq.Queue
	streamHub   *stream.Hub
	wallSvc     *wall.Service
	wallAdmin   *wall.AdminHandler
	apiSrv      *api.Server
	httpSrv     *httptest.Server
	wsURL       string
	rpcURL      string
	tokens      *staticTokenVerifier
	winStateMu  sync.RWMutex
	winOverride *buildq.WindowState
}

type harnessOpts struct {
	caps          limits.Caps
	startTime     time.Time
	hubWebWallURL string
	hubLocalIPs   []netip.Addr
	nodes         []buildq.NodeInfo
	cloudRunners  []buildq.CloudRunnerInfo
	publishInt    time.Duration
}

func newWallTestEnv(t *testing.T, opts harnessOpts) *wallTestEnv {
	t.Helper()
	ctx := context.Background()

	loc := time.FixedZone("Asia/Shanghai", 8*3600)
	startTime := opts.startTime
	if startTime.IsZero() {
		// Default daytime local clock (14:00) so newly paired walls (ambient_start 19:00) are in full mode.
		startTime = time.Date(2026, 12, 13, 14, 0, 0, 0, loc)
	}
	clk := newFakeClock(startTime)

	caps := opts.caps
	if caps.Name() == "" {
		caps = limits.For(limits.Lean, limits.DiskNormal)
	}

	dbPath := filepath.Join(t.TempDir(), "guildhall.db")
	sizes, err := store.SizesForProfile(string(caps.Name()))
	if err != nil {
		t.Fatalf("store.SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:    dbPath,
		Readers: caps.SQLiteReaders(),
		Now:     clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	audLog, err := audit.Open(st, audit.Options{
		Now:          clk.Now,
		SegmentFsync: -1,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = audLog.Close() })

	polEng, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	// Seed baseline organization, members (owner/super_admin, admin, member, developer, lead, release_manager),
	// and two projects (`prj_alpha`, `prj_beta`).
	seedBaselineEntities(t, ctx, st, clk.Now().UTC().UnixMilli())

	tokVer := newStaticTokenVerifier()
	tokVer.add("tok_owner", identity.Session{MemberID: "mem_owner", DeviceID: "dev_owner", ClientKind: identity.ClientKindMacOS})
	tokVer.add("tok_admin", identity.Session{MemberID: "mem_admin", DeviceID: "dev_admin", ClientKind: identity.ClientKindMacOS})
	tokVer.add("tok_member", identity.Session{MemberID: "mem_alice", DeviceID: "dev_alice", ClientKind: identity.ClientKindMacOS})
	tokVer.add("tok_dev", identity.Session{MemberID: "mem_dev", DeviceID: "dev_dev", ClientKind: identity.ClientKindMacOS})
	tokVer.add("tok_lead", identity.Session{MemberID: "mem_lead", DeviceID: "dev_lead", ClientKind: identity.ClientKindMacOS})
	tokVer.add("tok_rm", identity.Session{MemberID: "mem_rm", DeviceID: "dev_rm", ClientKind: identity.ClientKindMacOS})

	// Real identity.Service (for AuthService.PairWall delegation & RolesOf).
	sessKey := make([]byte, 32)
	for i := range sessKey {
		sessKey[i] = byte(i + 1)
	}

	// Build a real settings.Registry (admin role resolver backed by policy/identity).
	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey:  sessKey,
		CallbackURL: "https://hub.tailnet.ts.net/auth/feishu/callback",
	}, identity.Deps{
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}

	reg, err := settings.New(st, settings.Options{
		AuditLog: audLog,
		Roles:    idSvc,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	env := &wallTestEnv{
		t:           t,
		ctx:         ctx,
		loc:         loc,
		clock:       clk,
		store:       st,
		auditLog:    audLog,
		policyEng:   polEng,
		settingsReg: reg,
		tokens:      tokVer,
	}

	var nodesDir buildq.NodeDirectory
	if len(opts.nodes) > 0 {
		ns := append([]buildq.NodeInfo(nil), opts.nodes...)
		nodesDir = buildq.NodeDirectoryFunc(func(context.Context) ([]buildq.NodeInfo, error) {
			return ns, nil
		})
	}
	var cloudDir buildq.CloudRunnerDirectory
	if len(opts.cloudRunners) > 0 {
		crs := append([]buildq.CloudRunnerInfo(nil), opts.cloudRunners...)
		cloudDir = buildq.CloudRunnerDirectoryFunc(func(context.Context) ([]buildq.CloudRunnerInfo, error) {
			return crs, nil
		})
	}

	winReader := buildq.WindowControllerFunc(func() buildq.WindowState {
		env.winStateMu.RLock()
		ov := env.winOverride
		env.winStateMu.RUnlock()
		if ov != nil {
			return *ov
		}
		cfg, err := settings.Get[settings.ExclusiveWindow](ctx, reg, settings.KeyExclusiveWindow)
		if err != nil {
			cfg = settings.DefaultExclusiveWindow()
		}
		return buildq.WindowState{
			Enabled: cfg.Enabled,
			Active:  false,
			Start:   cfg.Start,
			End:     cfg.End,
		}
	})

	bq, err := buildq.New(ctx, buildq.Config{
		Caps:              caps,
		BootID:            "boot_wall_test",
		DisableCoalescing: true,
	}, buildq.Deps{
		Store:  st,
		Nodes:  nodesDir,
		Cloud:  cloudDir,
		Window: winReader,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })
	env.buildQueue = bq

	// Two-phase wiring: create stream.Hub with proxy hooks pointing to wallSvc once constructed.
	var (
		wallSvcPtr *wall.Service
		shaperPtr  *wall.StreamEventShaper
		auditHook  *wall.StreamAuditHook
	)
	hub := stream.New(stream.Config{
		BootID:         "boot_wall_test",
		Caps:           caps,
		Store:          st,
		Verifier:       tokVer,
		AllowAnyOrigin: true,
		Authorizer:     stream.NewRoleAuthorizer(st, idSvc),
		WallVerifier: wallVerifierFunc(func(ctx context.Context, tok string) (stream.WallSession, error) {
			return wallSvcPtr.StreamWallVerifier().VerifyWallToken(ctx, tok)
		}),
		EventShaper: stream.EventShaperFunc(func(ctx context.Context, sub stream.Subscriber, ev *v1.Event) (*v1.Event, bool) {
			if shaperPtr == nil {
				return ev, true
			}
			return shaperPtr.ShapeEvent(ctx, sub, ev)
		}),
		Audit: streamAuditFunc(func(ctx context.Context, ev stream.AuditEvent) error {
			if auditHook != nil {
				return auditHook.Record(ctx, ev)
			}
			return nil
		}),
		Now: clk.Now,
	})
	t.Cleanup(func() { _ = hub.Close() })
	env.streamHub = hub

	wallURL := opts.hubWebWallURL
	if wallURL == "" {
		wallURL = "https://hub-mini.tailnet.ts.net/wall/"
	}
	wallSvc, err := wall.New(wall.Config{
		Caps:            caps,
		HubWebWallURL:   wallURL,
		HubLocalIPs:     opts.hubLocalIPs,
		Location:        loc,
		PublishInterval: opts.publishInt,
	}, wall.Deps{
		Store:        st,
		Settings:     reg,
		BuildQueue:   bq,
		WindowStatus: winReader,
		Stream:       hub,
		Policy:       polEng,
		AuditLog:     audLog,
		Tokens:       tokVer,
		OutputFilter: feishu.NewOutputFilter(nil),
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("wall.New: %v", err)
	}
	t.Cleanup(func() { _ = wallSvc.Close() })

	wallSvcPtr = wallSvc
	shaperPtr = wallSvc.StreamEventShaper(nil)
	auditHook = wallSvc.StreamAuditHook(nil)
	wallSvc.RegisterWithStream(hub)
	env.wallSvc = wallSvc
	env.wallAdmin = wall.NewAdminHandler(wallSvc)

	// Re-create identity.Service with WallPairer wired so AuthService.PairWall goes end-to-end.
	idSvcWired, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey:  sessKey,
		CallbackURL: "https://hub.tailnet.ts.net/auth/feishu/callback",
	}, identity.Deps{
		WallPairer: wall.NewAuthPairer(wallSvc),
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("identity.New (wired): %v", err)
	}

	apiSrv, err := api.NewServer(api.Config{
		Profile: caps.Name(),
		RateLimit: api.RateLimitConfig{
			WallSnapshot: api.LimitRule{Limit: 1000, Window: time.Minute},
			MemberRPC:    api.LimitRule{Limit: 1000, Window: time.Minute},
		},
	}, api.Deps{
		Store:         st,
		Tokens:        tokVer,
		WallTokens:    wallSvc.APIWallVerifier(),
		Roles:         api.NewIdentityRoleChecker(idSvcWired),
		Permissions:   polEng,
		Audit:         api.NewAuditLogSink(audLog),
		StreamHandler: hub.Handler(),
		Now:           clk.Now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	apiSrv.RegisterAuthService(identity.NewAuthHandler(idSvcWired))
	apiSrv.Register(func(cs *connect.Server) {
		wall.RegisterWallService(cs, wallSvc)
		guildhallv1connect.RegisterAdminServiceHandler(cs, wall.NewAdminServiceStub(wallSvc))
	})

	httpSrv := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(httpSrv.Close)

	env.apiSrv = apiSrv
	env.httpSrv = httpSrv
	env.rpcURL = httpSrv.URL + "/rpc"
	env.wsURL = "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/stream"
	return env
}

func (e *wallTestEnv) setWindowOverride(ws *buildq.WindowState) {
	e.winStateMu.Lock()
	e.winOverride = ws
	e.winStateMu.Unlock()
}

func (e *wallTestEnv) connectClient(bearer string, extraHeaders map[string]string) *connect.Client {
	hdrs := map[string]string{}
	if bearer != "" {
		hdrs["Authorization"] = "Bearer " + bearer
	}
	for k, v := range extraHeaders {
		hdrs[k] = v
	}
	httpCli := &http.Client{
		Transport: &headerRoundTripper{
			base:    e.httpSrv.Client().Transport,
			headers: hdrs,
		},
	}
	tr := connecthttp.NewTransport(httpCli, e.rpcURL)
	return connect.NewClient(tr)
}

func (e *wallTestEnv) authClient(bearer string, extraHeaders map[string]string) guildhallv1connect.AuthServiceClient {
	return guildhallv1connect.NewAuthServiceClient(e.connectClient(bearer, extraHeaders))
}

func (e *wallTestEnv) wallClient(wallToken string) guildhallv1connect.WallServiceClient {
	return guildhallv1connect.NewWallServiceClient(e.connectClient(wallToken, nil))
}

func (e *wallTestEnv) adminClient(bearer string) guildhallv1connect.AdminServiceClient {
	return guildhallv1connect.NewAdminServiceClient(e.connectClient(bearer, nil))
}

type wallVerifierFunc func(ctx context.Context, rawToken string) (stream.WallSession, error)

func (f wallVerifierFunc) VerifyWallToken(ctx context.Context, rawToken string) (stream.WallSession, error) {
	return f(ctx, rawToken)
}

type streamAuditFunc func(ctx context.Context, ev stream.AuditEvent) error

func (f streamAuditFunc) Record(ctx context.Context, ev stream.AuditEvent) error {
	return f(ctx, ev)
}

func seedBaselineEntities(t *testing.T, ctx context.Context, st *store.Store, nowMs int64) {
	t.Helper()
	err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_owner', 'ou_owner', 'Owner Lin', 'zh-Hans', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Admin Chen', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_alice', 'ou_alice', 'Alice Member', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_dev', 'ou_dev', 'Dev Wang', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_lead', 'ou_lead', 'Lead Zhao', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_rm', 'ou_rm', 'RM Sun', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_owner', 'super_admin', 'all', 'system', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_owner', 'member', 'all', 'system', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_admin', 'admin', 'all', 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_admin', 'member', 'all', 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_alice', 'member', 'all', 'mem_admin', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_dev', 'developer', 'project:prj_alpha', 'mem_admin', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_lead', 'lead', 'project:prj_alpha', 'mem_admin', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_rm', 'release_manager', 'all', 'mem_admin', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_alpha', 'org_1', 'Alpha App', 'development', 'hermes', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_beta', 'org_1', 'Beta Service', 'testing', 'claudecode', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed baseline entities: %v", err)
	}
}

// wsWallClient wraps a live WebSocket connection on `/stream` speaking `guildhall.v1`.
type wsWallClient struct {
	t    *testing.T
	conn *websocket.Conn
}

func dialWallWS(t *testing.T, wsURL string) *wsWallClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		Subprotocols: []string{stream.Subprotocol},
	})
	if err != nil {
		t.Fatalf("websocket.Dial(%s): %v", wsURL, err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return &wsWallClient{t: t, conn: c}
}

func (w *wsWallClient) send(cf *v1.ClientFrame) {
	w.t.Helper()
	raw, err := proto.Marshal(cf)
	if err != nil {
		w.t.Fatalf("marshal ClientFrame: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := w.conn.Write(ctx, websocket.MessageBinary, raw); err != nil {
		w.t.Fatalf("ws.Write: %v", err)
	}
}

func (w *wsWallClient) readFrame(timeout time.Duration) (*v1.ServerFrame, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, raw, err := w.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	var sf v1.ServerFrame
	if err := proto.Unmarshal(raw, &sf); err != nil {
		return nil, err
	}
	return &sf, nil
}

func (w *wsWallClient) hello(wallToken, wallID, appVersion string) *v1.Welcome {
	w.t.Helper()
	w.send(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Hello{
			Hello: &v1.Hello{
				ProtocolVersion: stream.ProtocolVersion,
				AccessToken:     wallToken,
				DeviceId:        wallID,
				AppVersion:      appVersion,
				Language:        "en",
			},
		},
	})
	sf, err := w.readFrame(3 * time.Second)
	if err != nil {
		w.t.Fatalf("read Welcome: %v", err)
	}
	if sf.GetWelcome() == nil {
		w.t.Fatalf("expected Welcome frame, got %+v", sf)
	}
	return sf.GetWelcome()
}

func (w *wsWallClient) subscribeWall() {
	w.t.Helper()
	w.send(&v1.ClientFrame{
		Frame: &v1.ClientFrame_Subscribe{
			Subscribe: &v1.Subscribe{
				Topic:   "wall",
				FromSeq: 0,
			},
		},
	})
}

func assertNoSecretStrings(t *testing.T, label string, payload string, forbidden ...string) {
	t.Helper()
	for _, needle := range forbidden {
		if strings.Contains(payload, needle) {
			t.Fatalf("%s leaked forbidden string %q in payload:\n%s", label, needle, payload)
		}
	}
}

func marshalSnapshotAllForms(t *testing.T, snap *v1.WallSnapshot) string {
	t.Helper()
	bin, err := proto.Marshal(snap)
	if err != nil {
		t.Fatalf("proto.Marshal WallSnapshot: %v", err)
	}
	js, err := protojson.Marshal(snap)
	if err != nil {
		t.Fatalf("protojson.Marshal WallSnapshot: %v", err)
	}
	return string(bin) + "\n" + string(js)
}

// ---------- Acceptance Test 1: D2 Privacy Hard Barrier & C34 Output Filter ----------

func TestWP304_320_D2PrivacyHardBarrier_AllModesSnapshotsStreamAndPreview(t *testing.T) {
	env := newWallTestEnv(t, harnessOpts{})
	nowMs := env.clock.Now().UTC().UnixMilli()

	const (
		privateCanary       = "SECRET_PRIVATE_WALL_CANARY"
		privateThreadInProj = "thr_private_alpha_canary"
		privateThreadSolo   = "thr_private_personal_canary"
		sharedThreadAlpha   = "thr_shared_alpha"
		plantedAPIKey       = "sk-live-wall-secret-key-9988776655"
		plantedTSHost       = "macmini-hub.team-alpha.ts.net"
		plantedInternalIP   = "100.64.12.34"
	)

	// Seed shared thread + two private threads (one in prj_alpha, one personal with NULL project_id)
	// plus messages, turns, and a build job linked to the private thread.
	err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES (?, 'prj_alpha', 'shared', 'mem_alice', 'Shared Sprint API', 'running', ?, ?)`,
				[]any{sharedThreadAlpha, nowMs - 60000, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_sh_1', ?, 1, 'mem_alice', 'cm_sh_1', 'user', 'sent', ?, ?)`,
				[]any{sharedThreadAlpha, "Deploy status: using " + plantedAPIKey + " on " + plantedTSHost + " (" + plantedInternalIP + ")", nowMs - 5000}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_sh_2', ?, 2, 'hermes', 'cm_sh_2', 'agent', 'sent', 'All integration tests passed cleanly.', ?)`,
				[]any{sharedThreadAlpha, nowMs - 2000}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, started_at)
			  VALUES ('trn_sh_1', ?, 'mem_alice', 'running', ?)`,
				[]any{sharedThreadAlpha, nowMs - 10000}},

			// Private thread INSIDE prj_alpha (same project scope as the wall!).
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES (?, 'prj_alpha', 'private', 'mem_alice', ?, 'running', ?, ?)`,
				[]any{privateThreadInProj, "Private HR review " + privateCanary, nowMs - 30000, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_priv_1', ?, 1, 'mem_alice', 'cm_pr_1', 'user', 'sent', ?, ?)`,
				[]any{privateThreadInProj, "Confidential salary note " + privateCanary, nowMs - 1000}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, started_at)
			  VALUES ('trn_priv_1', ?, 'mem_alice', 'running', ?)`,
				[]any{privateThreadInProj, nowMs - 1000}},

			// Personal private thread (project_id IS NULL).
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES (?, NULL, 'private', 'mem_owner', ?, 'running', ?, ?)`,
				[]any{privateThreadSolo, "Owner personal note " + privateCanary, nowMs - 20000, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_priv_2', ?, 1, 'mem_owner', 'cm_pr_2', 'user', 'sent', ?, ?)`,
				[]any{privateThreadSolo, "Owner private canary " + privateCanary, nowMs - 500}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(env.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed threads: %v", err)
	}

	// Submit a running build job linked to the PRIVATE thread with canary in title, cmd, and log tail!
	privJob, err := env.buildQueue.Submit(env.ctx, buildq.SubmitSpec{
		Kind:        buildq.KindCompile,
		ProjectID:   "prj_alpha",
		ThreadID:    privateThreadInProj,
		InitiatorID: "mem_alice",
		Cmd:         "go test ./" + privateCanary,
		Title:       "Private build " + privateCanary,
	})
	if err != nil {
		t.Fatalf("submit private build job: %v", err)
	}
	if _, err := env.buildQueue.TryClaimHub(env.ctx, "runner_hub_1"); err != nil {
		t.Fatalf("claim private build job: %v", err)
	}
	if err := env.buildQueue.AppendLog(env.ctx, buildq.LogChunk{
		JobID: privJob.ID,
		Seq:   1,
		Data:  []byte("compiling " + privateCanary + "\n"),
	}); err != nil {
		t.Fatalf("append private build log: %v", err)
	}

	// Pair 3 walls — one in each mode (`full`, `summary`, `ambient`) with scope covering prj_alpha.
	type modeWall struct {
		mode  wall.WallMode
		id    string
		token string
	}
	modes := []wall.WallMode{wall.ModeFull, wall.ModeSummary, wall.ModeAmbient}
	walls := make([]modeWall, 0, 3)

	for _, m := range modes {
		pc, err := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
		if err != nil {
			t.Fatalf("CreatePairingCode(%s): %v", m, err)
		}
		res, err := env.wallSvc.PairWall(env.ctx, wall.PairWallInput{
			PairingCode:     pc.Code,
			ActorID:         "mem_admin",
			Name:            "Wall " + string(m),
			Scope:           "all",
			Mode:            m,
			AmbientStartSet: true,
			AmbientStart:    proto.String(""),
		})
		if err != nil {
			t.Fatalf("PairWall(%s): %v", m, err)
		}
		walls = append(walls, modeWall{mode: m, id: res.Device.ID, token: res.WallToken})
	}

	forbidden := []string{privateCanary, privateThreadInProj, privateThreadSolo, plantedAPIKey, plantedTSHost, plantedInternalIP}

	for _, w := range walls {
		// 1. Check WallService.GetSnapshot over real Connect RPC with wall Bearer token.
		resp, err := env.wallClient(w.token).GetSnapshot(env.ctx, &v1.WallServiceGetSnapshotRequest{})
		if err != nil {
			t.Fatalf("WallService.GetSnapshot(%s): %v", w.mode, err)
		}
		snap := resp.GetSnapshot()
		if snap.GetMode() != w.mode.ToProto() {
			t.Fatalf("GetSnapshot(%s) mode = %v, want %v", w.mode, snap.GetMode(), w.mode.ToProto())
		}
		assertNoSecretStrings(t, "GetSnapshot("+string(w.mode)+")", marshalSnapshotAllForms(t, snap), forbidden...)

		// Verify shared project counts count ONLY the 1 shared thread (never private threads).
		for _, p := range snap.GetProjects() {
			if p.GetProjectId() == "prj_alpha" {
				if p.GetOpenThreads() != 1 {
					t.Fatalf("prj_alpha open_threads (%s) = %d, want 1 (private threads must not be counted)", w.mode, p.GetOpenThreads())
				}
				if p.GetRunningTurns() != 1 {
					t.Fatalf("prj_alpha running_turns (%s) = %d, want 1", w.mode, p.GetRunningTurns())
				}
			}
		}

		// Verify C34 output filtering in full mode masked the planted API key, host, and IP.
		if w.mode == wall.ModeFull {
			if len(snap.GetThreads()) != 1 || len(snap.GetThreads()[0].GetRecent()) != 2 {
				t.Fatalf("full mode expected 1 shared thread with 2 recent lines, got %+v", snap.GetThreads())
			}
			line0 := snap.GetThreads()[0].GetRecent()[0].GetText()
			if !strings.Contains(line0, feishu.RedactedMarker) {
				t.Fatalf("full mode expected C34 redacted marker in line0, got %q", line0)
			}
			// Private-thread build job must NEVER expose log tail even in full mode.
			if len(snap.GetQueue().GetLogTail()) != 0 {
				t.Fatalf("private-thread build job leaked log_tail: %v", snap.GetQueue().GetLogTail())
			}
		} else {
			// Summary & ambient MUST carry ZERO thread titles, ZERO recent lines, ZERO log tails.
			for _, thr := range snap.GetThreads() {
				if thr.GetTitle() != "" || len(thr.GetRecent()) != 0 {
					t.Fatalf("mode %s must not carry thread title or recent text, got %+v", w.mode, thr)
				}
			}
			if len(snap.GetQueue().GetLogTail()) != 0 {
				t.Fatalf("mode %s must not carry log_tail, got %v", w.mode, snap.GetQueue().GetLogTail())
			}
		}

		// 2. Check live WebSocket stream Snapshot AND live wall.updated Event.
		ws := dialWallWS(t, env.wsURL)
		ws.hello(w.token, w.id, "tvOS-1.0.0")
		ws.subscribeWall()
		sf, err := ws.readFrame(3 * time.Second)
		if err != nil {
			t.Fatalf("ws snapshot(%s): %v", w.mode, err)
		}
		wsSnap := sf.GetSnapshot().GetWall()
		if wsSnap == nil {
			t.Fatalf("expected WallSnapshot on stream(%s), got %+v", w.mode, sf)
		}
		assertNoSecretStrings(t, "stream Snapshot("+string(w.mode)+")", marshalSnapshotAllForms(t, wsSnap), forbidden...)

		// Publish an immediate update AND also inject a rogue raw wall.updated containing the private thread
		// to verify StreamEventShaper defense-in-depth drops it!
		if err := env.wallSvc.PublishImmediate(env.ctx); err != nil {
			t.Fatalf("PublishImmediate: %v", err)
		}
		evFrame, err := ws.readFrame(3 * time.Second)
		if err != nil {
			t.Fatalf("ws wall.updated(%s): %v", w.mode, err)
		}
		assertNoSecretStrings(t, "stream wall.updated("+string(w.mode)+")",
			marshalSnapshotAllForms(t, evFrame.GetEvent().GetWallUpdated()), forbidden...)

		// Defense-in-depth: directly publish a synthetic raw event containing the private thread.
		_, _ = env.streamHub.PublishEvent(env.ctx, wall.TopicWall, &v1.Event{
			Topic: wall.TopicWall,
			Type:  wall.EventWallUpdated,
			Payload: &v1.Event_WallUpdated{
				WallUpdated: &v1.WallSnapshot{
					Mode:  v1.WallMode_WALL_MODE_FULL,
					Scope: "all",
					Threads: []*v1.WallThread{
						{ThreadId: privateThreadInProj, ProjectId: "prj_alpha", Title: privateCanary, Recent: []*v1.WallLine{{Text: privateCanary}}},
						{ThreadId: sharedThreadAlpha, ProjectId: "prj_alpha", Title: "Shared Sprint API"},
					},
				},
			},
		})
		rogueFrame, err := ws.readFrame(3 * time.Second)
		if err != nil {
			t.Fatalf("ws defense-in-depth frame(%s): %v", w.mode, err)
		}
		assertNoSecretStrings(t, "stream shaper defense("+string(w.mode)+")",
			marshalSnapshotAllForms(t, rogueFrame.GetEvent().GetWallUpdated()), forbidden...)

		// 3. Check AdminHandler.GetWallPreview for this device (and rich SnapshotDetail JSON).
		prev, err := env.wallSvc.GetWallPreview(env.ctx, "mem_owner", wall.PreviewInput{WallID: w.id})
		if err != nil {
			t.Fatalf("GetWallPreview(%s): %v", w.mode, err)
		}
		detailJSON, _ := json.Marshal(prev)
		assertNoSecretStrings(t, "GetWallPreview("+string(w.mode)+")",
			marshalSnapshotAllForms(t, prev.Snapshot)+"\n"+string(detailJSON), forbidden...)
	}

	// Also verify default preview (WallID == "") excludes private threads completely.
	defPrev, err := env.wallSvc.GetWallPreview(env.ctx, "mem_admin", wall.PreviewInput{})
	if err != nil {
		t.Fatalf("GetWallPreview(default): %v", err)
	}
	defJSON, _ := json.Marshal(defPrev)
	assertNoSecretStrings(t, "GetWallPreview(default)",
		marshalSnapshotAllForms(t, defPrev.Snapshot)+"\n"+string(defJSON), forbidden...)
}

// ---------- Acceptance Test 2: Default Full Mode & Legacy Data Migration ----------

func TestWP304_320_DefaultFullMode_And_LegacyMigration(t *testing.T) {
	env := newWallTestEnv(t, harnessOpts{})
	nowMs := env.clock.Now().UTC().UnixMilli()

	// Seed shared threads in both prj_alpha and prj_beta (with message, reply, code snippet).
	err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_a1', 'prj_alpha', 'shared', 'mem_alice', 'Alpha Checkout Flow', 'running', ?, ?)`, []any{nowMs - 5000, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_a1', 'thr_a1', 1, 'mem_alice', 'cma1', 'user', 'sent', 'Please add idempotency check to checkout.', ?)`, []any{nowMs - 3000}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_a2', 'thr_a1', 2, 'codex', 'cma2', 'code', 'sent', 'func CheckIdem(k string) bool { return true }', ?)`, []any{nowMs - 1000}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			  VALUES ('thr_b1', 'prj_beta', 'shared', 'mem_dev', 'Beta Worker Queue', 'running', ?, ?)`, []any{nowMs - 4000, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			  VALUES ('msg_b1', 'thr_b1', 1, 'mem_dev', 'cmb1', 'user', 'sent', 'Beta message visible only when prj_beta in scope.', ?)`, []any{nowMs - 2000}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(env.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed shared threads: %v", err)
	}

	// Start a shared-thread build job with live log lines so full mode carries build log tails.
	shJob, err := env.buildQueue.Submit(env.ctx, buildq.SubmitSpec{
		Kind:        buildq.KindTest,
		ProjectID:   "prj_alpha",
		ThreadID:    "thr_a1",
		InitiatorID: "mem_alice",
		Cmd:         "go test ./...",
		Title:       "Alpha unit tests",
	})
	if err != nil {
		t.Fatalf("submit shared build job: %v", err)
	}
	if _, err := env.buildQueue.TryClaimHub(env.ctx, "runner_hub_1"); err != nil {
		t.Fatalf("claim shared build job: %v", err)
	}
	if err := env.buildQueue.AppendLog(env.ctx, buildq.LogChunk{
		JobID: shJob.ID,
		Seq:   1,
		Data:  []byte("RUN TestCheckoutIdempotency\nPASS TestCheckoutIdempotency (0.04s)\n"),
	}); err != nil {
		t.Fatalf("append shared build log: %v", err)
	}

	// Pair a brand-new wall over AuthService.PairWall RPC omitting name, scope, mode, ambient_start!
	pc, err := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
	if err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}
	if len(pc.Code) != 6 {
		t.Fatalf("pairing code len = %d, want 6 (%q)", len(pc.Code), pc.Code)
	}
	pairResp, err := env.authClient("tok_admin", nil).PairWall(env.ctx, &v1.PairWallRequest{
		IdempotencyKey: "idem_pair_default_1",
		PairingCode:    pc.Code,
	})
	if err != nil {
		t.Fatalf("AuthService.PairWall: %v", err)
	}
	wd := pairResp.GetWall()
	if wd.GetName() != wall.DefaultWallName {
		t.Fatalf("default name = %q, want %q", wd.GetName(), wall.DefaultWallName)
	}
	if wd.GetScope() != "all" {
		t.Fatalf("default scope = %q, want all", wd.GetScope())
	}
	if wd.GetMode() != v1.WallMode_WALL_MODE_FULL {
		t.Fatalf("default mode = %v, want WALL_MODE_FULL", wd.GetMode())
	}
	if wd.GetAmbientStart() != "19:00" {
		t.Fatalf("default ambient_start = %q, want 19:00", wd.GetAmbientStart())
	}
	if pairResp.GetWallToken() == "" {
		t.Fatalf("expected non-empty wall_token")
	}

	// Verify WallService.GetSnapshot returns shared message text, code snippet, and build log tail!
	snapResp, err := env.wallClient(pairResp.GetWallToken()).GetSnapshot(env.ctx, &v1.WallServiceGetSnapshotRequest{})
	if err != nil {
		t.Fatalf("WallService.GetSnapshot: %v", err)
	}
	snap := snapResp.GetSnapshot()
	if snap.GetMode() != v1.WallMode_WALL_MODE_FULL {
		t.Fatalf("snapshot mode = %v, want FULL", snap.GetMode())
	}
	if len(snap.GetThreads()) != 2 {
		t.Fatalf("expected 2 shared threads for scope=all, got %d", len(snap.GetThreads()))
	}
	foundMsg := false
	foundCode := false
	for _, thr := range snap.GetThreads() {
		for _, line := range thr.GetRecent() {
			if strings.Contains(line.GetText(), "idempotency check to checkout") {
				foundMsg = true
			}
			if strings.Contains(line.GetText(), "func CheckIdem") {
				foundCode = true
			}
		}
	}
	if !foundMsg || !foundCode {
		t.Fatalf("default full snapshot missing shared message/code: foundMsg=%v foundCode=%v snap=%+v", foundMsg, foundCode, snap)
	}
	if len(snap.GetQueue().GetLogTail()) < 2 || !strings.Contains(snap.GetQueue().GetLogTail()[1], "PASS TestCheckoutIdempotency") {
		t.Fatalf("default full snapshot missing running build log tail: %+v", snap.GetQueue().GetLogTail())
	}

	// Pair a project-scoped wall (scope = project:prj_alpha) and confirm prj_beta is excluded.
	pcScoped, err := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindWebWall})
	if err != nil {
		t.Fatalf("CreatePairingCode scoped: %v", err)
	}
	scopedResp, err := env.authClient("tok_admin", nil).PairWall(env.ctx, &v1.PairWallRequest{
		PairingCode: pcScoped.Code,
		Name:        "Alpha Room Screen",
		Scope:       "project:prj_alpha",
	})
	if err != nil {
		t.Fatalf("PairWall scoped: %v", err)
	}
	scopedSnap, err := env.wallClient(scopedResp.GetWallToken()).GetSnapshot(env.ctx, &v1.WallServiceGetSnapshotRequest{})
	if err != nil {
		t.Fatalf("GetSnapshot scoped: %v", err)
	}
	if len(scopedSnap.GetSnapshot().GetThreads()) != 1 || scopedSnap.GetSnapshot().GetThreads()[0].GetThreadId() != "thr_a1" {
		t.Fatalf("scoped wall should only see thr_a1, got %+v", scopedSnap.GetSnapshot().GetThreads())
	}
	if len(scopedSnap.GetSnapshot().GetProjects()) != 1 || scopedSnap.GetSnapshot().GetProjects()[0].GetProjectId() != "prj_alpha" {
		t.Fatalf("scoped wall should only see prj_alpha, got %+v", scopedSnap.GetSnapshot().GetProjects())
	}

	// Test EnsureLegacyDevicesDefaultFull: seed legacy non-default wall_device rows directly in SQLite.
	err = env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, e1 := w.ExecContext(env.ctx, `
			INSERT INTO wall_device (id, name, scope, mode, token_hash, paired_by, last_seen)
			VALUES ('wal_legacy_sum', 'Legacy Summary TV', 'all', 'summary', 'deadbeef1', 'mem_admin', ?)`, nowMs)
		if e1 != nil {
			return e1
		}
		_, e2 := w.ExecContext(env.ctx, `
			INSERT INTO wall_device (id, name, scope, mode, token_hash, paired_by, last_seen)
			VALUES ('wal_legacy_amb', 'Legacy Ambient TV', 'all', 'ambient', 'deadbeef2', 'mem_admin', ?)`, nowMs)
		return e2
	})
	if err != nil {
		t.Fatalf("seed legacy wall devices: %v", err)
	}

	migRes, err := env.wallSvc.EnsureLegacyDevicesDefaultFull(env.ctx)
	if err != nil {
		t.Fatalf("EnsureLegacyDevicesDefaultFull: %v", err)
	}
	if migRes.AlreadyRan || migRes.UpdatedCount != 2 {
		t.Fatalf("unexpected migration result: %+v (want UpdatedCount=2, AlreadyRan=false)", migRes)
	}

	d1, err := env.wallSvc.GetWallDevice(env.ctx, "wal_legacy_sum")
	if err != nil || d1.Mode != wall.ModeFull || d1.AmbientStart == nil || *d1.AmbientStart != "19:00" {
		t.Fatalf("legacy device wal_legacy_sum not migrated to full/19:00: dev=%+v err=%v", d1, err)
	}

	// Admin now intentionally switches wal_legacy_sum to summary; running migration again MUST be a no-op!
	sumMode := wall.ModeSummary
	if _, err := env.wallSvc.UpdateWallDevice(env.ctx, "mem_admin", wall.UpdateWallInput{
		WallID: "wal_legacy_sum",
		Mode:   &sumMode,
	}); err != nil {
		t.Fatalf("UpdateWallDevice to summary: %v", err)
	}
	migRes2, err := env.wallSvc.EnsureLegacyDevicesDefaultFull(env.ctx)
	if err != nil {
		t.Fatalf("second EnsureLegacyDevicesDefaultFull: %v", err)
	}
	if !migRes2.AlreadyRan || migRes2.UpdatedCount != 0 {
		t.Fatalf("second migration should be idempotent no-op, got %+v", migRes2)
	}
	d1After, _ := env.wallSvc.GetWallDevice(env.ctx, "wal_legacy_sum")
	if d1After.Mode != wall.ModeSummary {
		t.Fatalf("intentional summary mode overwritten by second migration: got %s", d1After.Mode)
	}

	// Verify setting.changed audit rows exist with old & new values and hash chain verifies.
	var settingChangedCount int
	err = env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx,
			`SELECT COUNT(*) FROM audit WHERE action = 'setting.changed' AND target IN ('wal_legacy_sum','wal_legacy_amb')`,
		).Scan(&settingChangedCount)
	})
	if err != nil || settingChangedCount != 2 {
		t.Fatalf("expected 2 setting.changed audit rows for legacy migration, got %d (err=%v)", settingChangedCount, err)
	}
	rep, err := audit.Verify(env.ctx, env.store)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify failed: rep=%+v err=%v", rep, err)
	}
}

// ---------- Acceptance Test 3: Per-Device Summary Switch (< 2 s) & Automatic Ambient Start ----------

func TestWP304_320_PerDeviceSummaryAndAmbient_ImmediateModeSwitchUnder2s(t *testing.T) {
	env := newWallTestEnv(t, harnessOpts{
		startTime: time.Date(2026, 12, 13, 14, 0, 0, 0, time.FixedZone("Asia/Shanghai", 8*3600)),
	})
	nowMs := env.clock.Now().UTC().UnixMilli()

	// Seed shared thread + message.
	err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(env.ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at)
			VALUES ('thr_live_1', 'prj_alpha', 'shared', 'mem_alice', 'Live Release Prep', 'running', ?, ?)`, nowMs, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(env.ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, state, text, created_at)
			VALUES ('msg_live_1', 'thr_live_1', 1, 'mem_alice', 'cm_live_1', 'user', 'sent', 'Visible only on full-mode walls!', ?)`, nowMs)
		return err
	})
	if err != nil {
		t.Fatalf("seed thread: %v", err)
	}

	// Pair two walls: walFull (ambient_start 19:00) and walOpt (ambient_start 18:00).
	pc1, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
	wFull, err := env.wallSvc.PairWall(env.ctx, wall.PairWallInput{
		PairingCode: pc1.Code, ActorID: "mem_admin", Name: "Full TV",
	})
	if err != nil {
		t.Fatalf("PairWall full: %v", err)
	}
	pc2, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindWebWall})
	amb18 := "18:00"
	wOpt, err := env.wallSvc.PairWall(env.ctx, wall.PairWallInput{
		PairingCode: pc2.Code, ActorID: "mem_admin", Name: "Lobby Screen",
		AmbientStart: &amb18, AmbientStartSet: true,
	})
	if err != nil {
		t.Fatalf("PairWall opt: %v", err)
	}

	// Connect both walls over live WebSockets and verify app_version updates in SQLite.
	wsFull := dialWallWS(t, env.wsURL)
	wsFull.hello(wFull.WallToken, wFull.Device.ID, "tvOS-26.1.0")
	wsFull.subscribeWall()
	initFull, err := wsFull.readFrame(2 * time.Second)
	if err != nil || len(initFull.GetSnapshot().GetWall().GetThreads()[0].GetRecent()) != 1 {
		t.Fatalf("wsFull initial snapshot expected full text, got frame=%+v err=%v", initFull, err)
	}

	wsOpt := dialWallWS(t, env.wsURL)
	wsOpt.hello(wOpt.WallToken, wOpt.Device.ID, "web-sha9999")
	wsOpt.subscribeWall()
	initOpt, err := wsOpt.readFrame(2 * time.Second)
	if err != nil || len(initOpt.GetSnapshot().GetWall().GetThreads()[0].GetRecent()) != 1 {
		t.Fatalf("wsOpt initial snapshot expected full text, got frame=%+v err=%v", initOpt, err)
	}

	// Confirm app_version was updated in SQLite wall_device on connect (WP-320 step 1).
	devOpt, err := env.wallSvc.GetWallDevice(env.ctx, wOpt.Device.ID)
	if err != nil || devOpt.AppVersion != "web-sha9999" || devOpt.Status != wall.StatusOnline {
		t.Fatalf("expected app_version=web-sha9999 and status=online, got %+v err=%v", devOpt, err)
	}

	// Switch wOpt to `summary` via AdminService.UpdateWall and verify delivery < 2 s with ZERO text!
	tStart := time.Now()
	updResp, err := env.adminClient("tok_admin").UpdateWall(env.ctx, &v1.UpdateWallRequest{
		IdempotencyKey:  "idem_upd_summary",
		WallId:          wOpt.Device.ID,
		Mode:            v1.WallMode_WALL_MODE_SUMMARY,
		ExpectedVersion: devOpt.Version,
	})
	if err != nil {
		t.Fatalf("AdminService.UpdateWall(summary): %v", err)
	}
	if updResp.GetWall().GetMode() != v1.WallMode_WALL_MODE_SUMMARY {
		t.Fatalf("UpdateWall returned mode=%v, want SUMMARY", updResp.GetWall().GetMode())
	}

	// Read frames from wsOpt until we receive wall.updated in SUMMARY mode (must be < 2 s!).
	var (
		gotResync  bool
		gotSummary *v1.WallSnapshot
	)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && gotSummary == nil {
		sf, rerr := wsOpt.readFrame(time.Until(deadline))
		if rerr != nil {
			t.Fatalf("wsOpt read after mode switch: %v", rerr)
		}
		if r := sf.GetResync(); r != nil && r.GetTopic() == "wall" && r.GetReason() == "permission_changed" {
			gotResync = true
			continue
		}
		if ev := sf.GetEvent(); ev != nil && ev.GetWallUpdated() != nil {
			gotSummary = ev.GetWallUpdated()
		}
	}
	elapsed := time.Since(tStart)
	if !gotResync {
		t.Fatalf("expected Resync(wall, permission_changed) on mode switch")
	}
	if gotSummary == nil {
		t.Fatalf("did not receive summary wall.updated within 2s")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("mode switch took %v, want < 2s", elapsed)
	}
	if gotSummary.GetMode() != v1.WallMode_WALL_MODE_SUMMARY {
		t.Fatalf("wsOpt received mode %v, want WALL_MODE_SUMMARY", gotSummary.GetMode())
	}
	for _, thr := range gotSummary.GetThreads() {
		if thr.GetTitle() != "" || len(thr.GetRecent()) != 0 {
			t.Fatalf("summary wall received forbidden text/title: %+v", thr)
		}
	}

	// Meanwhile wsFull STILL receives full mode with message text on the very same publish!
	fullEv, err := wsFull.readFrame(2 * time.Second)
	if err != nil {
		t.Fatalf("wsFull read live update: %v", err)
	}
	fullSnap := fullEv.GetEvent().GetWallUpdated()
	if fullSnap.GetMode() != v1.WallMode_WALL_MODE_FULL || len(fullSnap.GetThreads()[0].GetRecent()) != 1 {
		t.Fatalf("wsFull should keep full mode text while wOpt is summary, got %+v", fullSnap)
	}

	// Switch wOpt back to FULL -> text returns cleanly.
	_, err = env.adminClient("tok_admin").UpdateWall(env.ctx, &v1.UpdateWallRequest{
		IdempotencyKey: "idem_upd_full_again",
		WallId:         wOpt.Device.ID,
		Mode:           v1.WallMode_WALL_MODE_FULL,
	})
	if err != nil {
		t.Fatalf("UpdateWall back to full: %v", err)
	}

	// Verify per-device automatic ambient_start in hub local time:
	// At 18:05 local: wOpt (ambient_start 18:00) -> AMBIENT (day summary + tomorrow schedule, zero text),
	// while wFull (ambient_start 19:00) -> STILL FULL!
	env.clock.Set(time.Date(2026, 12, 13, 18, 5, 0, 0, env.loc))
	optAt1805, err := env.wallSvc.GetSnapshot(env.ctx, wOpt.Device.ID)
	if err != nil {
		t.Fatalf("GetSnapshot wOpt at 18:05: %v", err)
	}
	if optAt1805.EffectiveMode != wall.ModeAmbient || optAt1805.Snapshot.GetMode() != v1.WallMode_WALL_MODE_AMBIENT {
		t.Fatalf("wOpt at 18:05 should auto-switch to ambient, got %s", optAt1805.EffectiveMode)
	}
	if optAt1805.Ambient == nil || optAt1805.Ambient.DaySummary.SharedThreadsLive < 1 || len(optAt1805.Ambient.TomorrowSchedule) == 0 {
		t.Fatalf("ambient snapshot missing day summary or tomorrow schedule: %+v", optAt1805.Ambient)
	}
	if len(optAt1805.Snapshot.GetThreads()[0].GetRecent()) != 0 {
		t.Fatalf("ambient snapshot must carry zero message text")
	}

	fullAt1805, err := env.wallSvc.GetSnapshot(env.ctx, wFull.Device.ID)
	if err != nil {
		t.Fatalf("GetSnapshot wFull at 18:05: %v", err)
	}
	if fullAt1805.EffectiveMode != wall.ModeFull {
		t.Fatalf("wFull (19:00) at 18:05 should remain full, got %s", fullAt1805.EffectiveMode)
	}

	// At 19:05 local: wFull also auto-switches to ambient.
	env.clock.Set(time.Date(2026, 12, 13, 19, 5, 0, 0, env.loc))
	fullAt1905, _ := env.wallSvc.GetSnapshot(env.ctx, wFull.Device.ID)
	if fullAt1905.EffectiveMode != wall.ModeAmbient {
		t.Fatalf("wFull at 19:05 should auto-switch to ambient, got %s", fullAt1905.EffectiveMode)
	}

	// At 04:05 next morning (past nightly reload 04:00): wFull returns to full!
	env.clock.Set(time.Date(2026, 12, 14, 4, 5, 0, 0, env.loc))
	fullAt0405, _ := env.wallSvc.GetSnapshot(env.ctx, wFull.Device.ID)
	if fullAt0405.EffectiveMode != wall.ModeFull {
		t.Fatalf("wFull at 04:05 should return to full after nightly reload, got %s", fullAt0405.EffectiveMode)
	}
}

// ---------- Acceptance Test 4: 8 GB wall_on_hub vs 16 GB+ Allowed & Preview NotOnHub ----------

func TestWP304_320_EightGB_WallOnHub_Vs_16GB_Allowed_And_PreviewNotOnHub(t *testing.T) {
	hubIP := netip.MustParseAddr("100.64.0.10")
	const hubWallURL = "https://team-mini.tailnet.ts.net/wall/"

	// --- Case A: 8 GB baseline (`lean`) hub ---
	leanEnv := newWallTestEnv(t, harnessOpts{
		caps:          limits.For(limits.Lean, limits.DiskNormal),
		hubWebWallURL: hubWallURL,
		hubLocalIPs:   []netip.Addr{hubIP},
	})

	// 1. Pairing with a hub-local code on 8 GB lean hub fails with failed_precondition/wall_on_hub
	//    carrying guidance metadata (`wall.pair.onHub` + wallUrl) and friendly text without raw code!
	pcLocal, err := leanEnv.wallSvc.CreatePairingCode(leanEnv.ctx, wall.CreatePairingCodeInput{
		Kind:       wall.KindWebWall,
		IsHubLocal: true,
	})
	if err != nil {
		t.Fatalf("CreatePairingCode local: %v", err)
	}
	_, err = leanEnv.authClient("tok_admin", nil).PairWall(leanEnv.ctx, &v1.PairWallRequest{
		PairingCode: pcLocal.Code,
		Name:        "Hub Browser",
	})
	if err == nil {
		t.Fatalf("expected wall_on_hub refusal on 8 GB lean hub, got nil")
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("code = %v, want CodeFailedPrecondition (err=%v)", connect.CodeOf(err), err)
	}
	det, ok := api.ExtractErrorDetail(err)
	if !ok || det.GetReason() != api.ReasonWallOnHub {
		t.Fatalf("expected canonical reason %q, got det=%+v ok=%v", api.ReasonWallOnHub, det, ok)
	}
	if det.GetParams()["guidance_key"] != wall.GuidanceKeyPairOnHub {
		t.Fatalf("expected guidance_key=%q, got %+v", wall.GuidanceKeyPairOnHub, det.GetParams())
	}
	if det.GetParams()["wallUrl"] != hubWallURL {
		t.Fatalf("expected wallUrl=%q, got %+v", hubWallURL, det.GetParams())
	}
	if strings.Contains(det.GetMessage(), "wall_on_hub") {
		t.Fatalf("user-facing guidance message must NEVER contain raw wall_on_hub code: %q", det.GetMessage())
	}
	if !leanEnv.wallSvc.RecentHubLocalAttempt() {
		t.Fatalf("expected RecentHubLocalAttempt() to report true after hub-local rejection")
	}

	// 2. Pairing via forwarded hub tailnet IP header on 8 GB lean hub is also refused.
	pcRemote, _ := leanEnv.wallSvc.CreatePairingCode(leanEnv.ctx, wall.CreatePairingCodeInput{Kind: wall.KindWebWall})
	_, err = leanEnv.authClient("tok_admin", map[string]string{
		"X-Forwarded-For": hubIP.String(),
	}).PairWall(leanEnv.ctx, &v1.PairWallRequest{
		PairingCode: pcRemote.Code,
	})
	if det2, ok2 := api.ExtractErrorDetail(err); !ok2 || det2.GetReason() != api.ReasonWallOnHub {
		t.Fatalf("expected wall_on_hub for hub tailnet IP header, got err=%v det=%+v", err, det2)
	}

	// 3. WebWallGuard blocks loopback and hub tailnet IP on `/wall/`, allows another computer's IP.
	guard := leanEnv.wallSvc.WebWallGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	for _, tc := range []struct {
		name       string
		remoteAddr string
		xff        string
		wantStatus int
	}{
		{"loopback", "127.0.0.1:51234", "", http.StatusPreconditionFailed},
		{"hub tailnet ip", "10.0.0.1:443", hubIP.String(), http.StatusPreconditionFailed},
		{"other tailnet computer", "100.64.0.99:51234", "100.64.0.99", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/wall/", nil)
		req.RemoteAddr = tc.remoteAddr
		if tc.xff != "" {
			req.Header.Set("X-Forwarded-For", tc.xff)
		}
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus {
			t.Fatalf("WebWallGuard(%s) status=%d, want %d (body=%s)", tc.name, rec.Code, tc.wantStatus, rec.Body.String())
		}
	}

	// 4. Preview on 8 GB lean hub sets NotOnHub=true, NotOnHubNoteKey=wall.preview.notOnHub,
	//    and enforces 1 fps caching without stale data on mode change.
	prev1, err := leanEnv.wallSvc.GetWallPreview(leanEnv.ctx, "mem_admin", wall.PreviewInput{})
	if err != nil {
		t.Fatalf("GetWallPreview lean: %v", err)
	}
	if !prev1.NotOnHub || prev1.NotOnHubNoteKey != wall.GuidanceKeyPreviewNotOnHub || prev1.RecommendedFPS != 1 {
		t.Fatalf("lean preview missing not_on_hub guidance or 1 fps rate: %+v", prev1)
	}
	if prev1.Cached {
		t.Fatalf("first preview should not be cached")
	}
	prev2, err := leanEnv.wallSvc.GetWallPreview(leanEnv.ctx, "mem_admin", wall.PreviewInput{})
	if err != nil || !prev2.Cached {
		t.Fatalf("second preview within 1s should return cached 1fps frame: prev2=%+v err=%v", prev2, err)
	}
	leanEnv.clock.Advance(1100 * time.Millisecond)
	prev3, err := leanEnv.wallSvc.GetWallPreview(leanEnv.ctx, "mem_admin", wall.PreviewInput{})
	if err != nil || prev3.Cached {
		t.Fatalf("preview after >1s should re-render fresh frame: prev3=%+v err=%v", prev3, err)
	}

	// --- Case B: 16 GB (`standard`) hub allows hub-local pairing and `/wall/`! ---
	stdEnv := newWallTestEnv(t, harnessOpts{
		caps:          limits.For(limits.Standard, limits.DiskNormal),
		hubWebWallURL: hubWallURL,
		hubLocalIPs:   []netip.Addr{hubIP},
	})
	pcStd, err := stdEnv.wallSvc.CreatePairingCode(stdEnv.ctx, wall.CreatePairingCodeInput{
		Kind:       wall.KindWebWall,
		IsHubLocal: true,
	})
	if err != nil {
		t.Fatalf("CreatePairingCode std: %v", err)
	}
	pairStd, err := stdEnv.authClient("tok_admin", map[string]string{
		"X-Forwarded-For": "127.0.0.1",
	}).PairWall(stdEnv.ctx, &v1.PairWallRequest{
		PairingCode: pcStd.Code,
		Name:        "16GB Hub Display",
	})
	if err != nil {
		t.Fatalf("hub-local pairing MUST succeed on 16 GB standard hub, got err=%v", err)
	}
	if pairStd.GetWall().GetMode() != v1.WallMode_WALL_MODE_FULL {
		t.Fatalf("16 GB paired wall mode = %v, want FULL", pairStd.GetWall().GetMode())
	}
	stdPrev, err := stdEnv.wallSvc.GetWallPreview(stdEnv.ctx, "mem_admin", wall.PreviewInput{WallID: pairStd.GetWall().GetId()})
	if err != nil {
		t.Fatalf("GetWallPreview std: %v", err)
	}
	if stdPrev.NotOnHub {
		t.Fatalf("16 GB standard hub preview should have NotOnHub=false")
	}
}

// ---------- Acceptance Test 5: Dynamic Window Footer & Cloud Route Labels ----------

func TestWP304_320_DynamicWindowFooter_And_CloudRouteLabels(t *testing.T) {
	env := newWallTestEnv(t, harnessOpts{
		caps: limits.For(limits.Lean, limits.DiskNormal),
		nodes: []buildq.NodeInfo{
			{
				ID:           "nod_mac_1",
				Name:         "Lin's Mac Studio",
				OS:           "macos",
				State:        buildq.NodeStateOnline,
				Enabled:      true,
				Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
			},
		},
		cloudRunners: []buildq.CloudRunnerInfo{
			{
				ID:       "cr_buildjet",
				Name:     "BuildJet ARM64",
				Provider: "github_actions",
				Labels:   []string{"ubuntu-latest", "windows-latest"},
				Enabled:  true,
			},
		},
	})

	// Change exclusive window dynamically through real settings.Registry to 22:00–02:00!
	winEntry, err := env.settingsReg.GetEntry(env.ctx, settings.KeyExclusiveWindow)
	if err != nil {
		t.Fatalf("settings.GetEntry(exclusive_window): %v", err)
	}
	_, err = env.settingsReg.Set(env.ctx, settings.SetInput{
		ActorID:         "mem_admin",
		Key:             settings.KeyExclusiveWindow,
		ValueJSON:       `{"enabled":true,"start":"22:00","end":"02:00","days":["mon","tue","wed","thu","fri","sat","sun"],"tz":"hub_local"}`,
		ExpectedVersion: winEntry.Version,
	})
	if err != nil {
		t.Fatalf("settings.Set(22:00-02:00): %v", err)
	}

	// Submit 1 running hub job + 3 queued jobs (1 cloud-routed Windows job, 1 node-routed iOS UI test, 1 hub compile).
	runJob, err := env.buildQueue.Submit(env.ctx, buildq.SubmitSpec{
		Kind:        buildq.KindCompile,
		ProjectID:   "prj_alpha",
		InitiatorID: "mem_alice",
		Cmd:         "go build ./...",
		Title:       "Compile guildd",
	})
	if err != nil {
		t.Fatalf("submit running job: %v", err)
	}
	if _, err := env.buildQueue.TryClaimHub(env.ctx, "hub_slot_1"); err != nil {
		t.Fatalf("claim running job: %v", err)
	}
	_ = env.buildQueue.AppendLog(env.ctx, buildq.LogChunk{
		JobID: runJob.ID,
		Seq:   1,
		Data:  []byte("compiling backend/internal/wall\n"),
	})

	// Cloud-routed job (Windows job on 8 GB hub with enabled Windows cloud runner -> `cloud: BuildJet ARM64`).
	_, err = env.buildQueue.Submit(env.ctx, buildq.SubmitSpec{
		Kind:        buildq.KindWindows,
		ProjectID:   "prj_alpha",
		InitiatorID: "mem_alice",
		Cmd:         "msbuild GuildHall.sln",
		Title:       "Windows desktop build",
	})
	if err != nil {
		t.Fatalf("submit cloud job: %v", err)
	}
	// Node-routed heavy job (iOS UI test -> `node: Lin's Mac Studio`).
	_, err = env.buildQueue.Submit(env.ctx, buildq.SubmitSpec{
		Kind:        buildq.KindUITest,
		ProjectID:   "prj_alpha",
		InitiatorID: "mem_alice",
		Cmd:         "xcodebuild test -scheme GuildHall",
		Title:       "iOS UI test",
		Requires:    []string{"sim:iOS-27"},
	})
	if err != nil {
		t.Fatalf("submit node job: %v", err)
	}
	// 3rd queued job so WaitingCount == 3 while NextQueued holds the next 2.
	_, err = env.buildQueue.Submit(env.ctx, buildq.SubmitSpec{
		Kind:        buildq.KindTest,
		ProjectID:   "prj_beta",
		InitiatorID: "mem_dev",
		Cmd:         "go test ./...",
		Title:       "Beta tests",
	})
	if err != nil {
		t.Fatalf("submit 3rd queued job: %v", err)
	}

	pc, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
	paired, err := env.wallSvc.PairWall(env.ctx, wall.PairWallInput{
		PairingCode: pc.Code, ActorID: "mem_admin",
	})
	if err != nil {
		t.Fatalf("PairWall: %v", err)
	}

	detail, err := env.wallSvc.GetSnapshot(env.ctx, paired.Device.ID)
	if err != nil {
		t.Fatalf("GetSnapshot: %v", err)
	}
	q := detail.Snapshot.GetQueue()
	f := detail.QueueFooter

	if q.GetHeavyWindowStart() != "22:00" || q.GetHeavyWindowEnd() != "02:00" {
		t.Fatalf("queue window times = %s..%s, want 22:00..02:00", q.GetHeavyWindowStart(), q.GetHeavyWindowEnd())
	}
	if !strings.Contains(f.WindowLine, "22:00") || !strings.Contains(f.WindowLine, "02:00") {
		t.Fatalf("window footer line must reflect dynamic 22:00–02:00, got %q", f.WindowLine)
	}

	// Assert ZERO hardcoded 01:00 or 05:00 strings anywhere in snapshot or footer!
	detailRaw, _ := json.Marshal(detail)
	allRendered := marshalSnapshotAllForms(t, detail.Snapshot) + "\n" + string(detailRaw)
	assertNoSecretStrings(t, "dynamic window footer", allRendered, "01:00", "05:00")

	// Assert running job + next 2 queued jobs + cloud route label `"cloud: BuildJet ARM64"`.
	if f.Running == nil || f.Running.JobID != runJob.ID {
		t.Fatalf("expected running job %s in footer, got %+v", runJob.ID, f.Running)
	}
	if f.WaitingCount != 3 || len(f.NextQueued) != 2 {
		t.Fatalf("expected WaitingCount=3 and len(NextQueued)=2, got waiting=%d next=%+v", f.WaitingCount, f.NextQueued)
	}
	foundCloudRoute := false
	for _, nj := range f.NextQueued {
		if nj.RouteLabel == "cloud: BuildJet ARM64" {
			foundCloudRoute = true
		}
	}
	if !foundCloudRoute {
		t.Fatalf("expected cloud route label %q in NextQueued, got %+v", "cloud: BuildJet ARM64", f.NextQueued)
	}

	// Verify active manual RunHeavyJobsNow footer attribution.
	startedAt := env.clock.Now().UTC().UnixMilli()
	env.setWindowOverride(&buildq.WindowState{
		Enabled: true,
		Active:  true,
		Start:   "22:00",
		End:     "02:00",
		Manual: &buildq.ManualWindowInfo{
			By:     "mem_admin",
			ByName: "Admin Chen",
			At:     startedAt,
		},
	})
	manDetail, err := env.wallSvc.GetSnapshot(env.ctx, paired.Device.ID)
	if err != nil {
		t.Fatalf("GetSnapshot manual window: %v", err)
	}
	if manDetail.Snapshot.GetQueue().GetRunNowByName() != "Admin Chen" || !manDetail.Snapshot.GetQueue().GetHeavyWindowActive() {
		t.Fatalf("expected RunNowByName=Admin Chen and active=true, got %+v", manDetail.Snapshot.GetQueue())
	}
	if !strings.Contains(manDetail.QueueFooter.WindowLine, "Admin Chen") {
		t.Fatalf("expected manual footer line naming Admin Chen, got %q", manDetail.QueueFooter.WindowLine)
	}

	// Static check: verify ZERO non-test Go files in backend/internal/wall/ hardcode "01:00" or "05:00".
	_, thisFile, _, _ := runtime.Caller(0)
	wallDir := filepath.Dir(thisFile)
	entries, err := os.ReadDir(wallDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", wallDir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		src, rerr := os.ReadFile(filepath.Join(wallDir, e.Name()))
		if rerr != nil {
			t.Fatalf("ReadFile(%s): %v", e.Name(), rerr)
		}
		assertNoSecretStrings(t, "source file "+e.Name(), string(src), `"01:00"`, `"05:00"`)
	}
}

// ---------- Acceptance Test 6: <= 4 updates/s Throttled Publisher ----------

func TestWP304_320_ThrottledPublisher_Max4UpdatesPerSecond(t *testing.T) {
	env := newWallTestEnv(t, harnessOpts{})

	pc, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
	paired, err := env.wallSvc.PairWall(env.ctx, wall.PairWallInput{
		PairingCode: pc.Code, ActorID: "mem_admin",
	})
	if err != nil {
		t.Fatalf("PairWall: %v", err)
	}

	ws := dialWallWS(t, env.wsURL)
	ws.hello(paired.WallToken, paired.Device.ID, "tvOS-1.0")
	ws.subscribeWall()
	if _, err := ws.readFrame(2 * time.Second); err != nil {
		t.Fatalf("initial wall snapshot: %v", err)
	}

	// Collect live `wall.updated` frames in a background reader while bursting 50 source updates.
	var (
		mu         sync.Mutex
		recvTimes  []time.Time
		stopReader = make(chan struct{})
		readerDone = make(chan struct{})
	)
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stopReader:
				return
			default:
			}
			sf, rerr := ws.readFrame(150 * time.Millisecond)
			if rerr != nil {
				continue
			}
			if sf.GetEvent() != nil && sf.GetEvent().GetType() == wall.EventWallUpdated {
				mu.Lock()
				recvTimes = append(recvTimes, time.Now())
				mu.Unlock()
			}
		}
	}()

	// Burst 50 rapid updates across 800 ms (well above 4 Hz).
	for i := 0; i < 50; i++ {
		env.wallSvc.NotifyUpdate()
		time.Sleep(16 * time.Millisecond)
	}
	// Allow trailing coalesced flush to arrive.
	time.Sleep(400 * time.Millisecond)
	close(stopReader)
	<-readerDone

	mu.Lock()
	times := append([]time.Time(nil), recvTimes...)
	mu.Unlock()

	if len(times) == 0 {
		t.Fatalf("expected at least 1 coalesced wall.updated event, got 0")
	}
	if len(times) > 6 {
		t.Fatalf("50-event burst over ~1.2s produced %d wall.updated frames (expected coalescing <= 6)", len(times))
	}

	// Verify rolling 1-second window NEVER exceeds 4 updates/second!
	for i := 0; i < len(times); i++ {
		countIn1s := 0
		for j := i; j < len(times); j++ {
			if times[j].Sub(times[i]) < time.Second {
				countIn1s++
			}
		}
		if countIn1s > 4 {
			t.Fatalf("throttle violated: %d updates within 1s starting at idx %d (times=%v)", countIn1s, i, times)
		}
	}
}

// ---------- Acceptance Test 7: Revoke Immediate Disconnect & 30-Day Retention ----------

func TestWP304_320_RevokeImmediateDisconnect_And_30DayRetention(t *testing.T) {
	env := newWallTestEnv(t, harnessOpts{})

	pc, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
	paired, err := env.wallSvc.PairWall(env.ctx, wall.PairWallInput{
		PairingCode: pc.Code, ActorID: "mem_admin", Name: "Boardroom TV",
	})
	if err != nil {
		t.Fatalf("PairWall: %v", err)
	}

	// Connect wall over live WebSocket.
	ws := dialWallWS(t, env.wsURL)
	ws.hello(paired.WallToken, paired.Device.ID, "tvOS-26.0")
	ws.subscribeWall()
	if _, err := ws.readFrame(2 * time.Second); err != nil {
		t.Fatalf("initial snapshot: %v", err)
	}

	// Revoke via AdminService.RevokeWall and assert immediate close code 4003 on live WS!
	revResp, err := env.adminClient("tok_admin").RevokeWall(env.ctx, &v1.RevokeWallRequest{
		IdempotencyKey: "idem_revoke_1",
		WallId:         paired.Device.ID,
	})
	if err != nil {
		t.Fatalf("AdminService.RevokeWall: %v", err)
	}
	if revResp.GetWall().RevokedAt == nil {
		t.Fatalf("expected RevokedAt set on RevokeWall response")
	}

	// Live WebSocket must close immediately with 4003 (CloseDeviceRevoked).
	_, readErr := ws.readFrame(2 * time.Second)
	if readErr == nil {
		t.Fatalf("expected live WS to close immediately on revoke, got frame instead")
	}
	if code := websocket.CloseStatus(readErr); code != stream.CloseDeviceRevoked {
		t.Fatalf("WS close status = %d, want %d (CloseDeviceRevoked); err=%v", code, stream.CloseDeviceRevoked, readErr)
	}

	// Revoked wall token must fail WallService.GetSnapshot with unauthenticated/device_revoked!
	_, snapErr := env.wallClient(paired.WallToken).GetSnapshot(env.ctx, &v1.WallServiceGetSnapshotRequest{})
	if connect.CodeOf(snapErr) != connect.CodeUnauthenticated {
		t.Fatalf("revoked wall GetSnapshot code=%v, want CodeUnauthenticated (err=%v)", connect.CodeOf(snapErr), snapErr)
	}
	if det, ok := api.ExtractErrorDetail(snapErr); !ok || det.GetReason() != api.ReasonDeviceRevoked {
		t.Fatalf("expected device_revoked reason, got det=%+v ok=%v", det, ok)
	}

	// Row stays visible with status="revoked" for 30 days (check at day 0 and day 29).
	listDay0, err := env.wallSvc.ListWallDevices(env.ctx, "mem_admin")
	if err != nil || len(listDay0) != 1 || listDay0[0].Status != wall.StatusRevoked || listDay0[0].RevokedAt == nil {
		t.Fatalf("day 0 expected 1 revoked wall row, got %+v err=%v", listDay0, err)
	}
	env.clock.Advance(29 * 24 * time.Hour)
	listDay29, err := env.wallSvc.ListWallDevices(env.ctx, "mem_admin")
	if err != nil || len(listDay29) != 1 || listDay29[0].Status != wall.StatusRevoked {
		t.Fatalf("day 29 expected revoked wall still retained, got %+v err=%v", listDay29, err)
	}

	// At day 31 (> 30 days): excluded from ListWallDevices, pruned by PruneExpiredRevoked,
	// while hash-chained audit rows remain intact forever!
	env.clock.Advance(2 * 24 * time.Hour)
	listDay31, err := env.wallSvc.ListWallDevices(env.ctx, "mem_admin")
	if err != nil || len(listDay31) != 0 {
		t.Fatalf("day 31 expected expired revoked wall excluded from list, got %+v err=%v", listDay31, err)
	}
	pruned, err := env.wallSvc.PruneExpiredRevoked(env.ctx)
	if err != nil || pruned != 1 {
		t.Fatalf("PruneExpiredRevoked = (%d, %v), want (1, nil)", pruned, err)
	}

	// Verify handover.WallPort (`RevokeWall`) also works cleanly.
	pc2, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindWebWall})
	p2, err := env.wallSvc.PairWall(env.ctx, wall.PairWallInput{
		PairingCode: pc2.Code, ActorID: "mem_owner", Name: "Handover Wall",
	})
	if err != nil {
		t.Fatalf("PairWall handover: %v", err)
	}
	if err := env.wallSvc.RevokeWall(env.ctx, "mem_owner", p2.Device.ID, "member deactivated"); err != nil {
		t.Fatalf("handover WallPort.RevokeWall: %v", err)
	}
	d2, err := env.wallSvc.GetWallDevice(env.ctx, p2.Device.ID)
	if err != nil || d2.Status != wall.StatusRevoked {
		t.Fatalf("expected revoked status after handover RevokeWall, got %+v err=%v", d2, err)
	}

	rep, err := audit.Verify(env.ctx, env.store)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify after revoke & prune failed: rep=%+v err=%v", rep, err)
	}
}

// ---------- Acceptance Test 8: RBAC, Optimistic Concurrency, Pairing Expiry & Audit Chain ----------

func TestWP304_320_AuditAndRBAC_And_OptimisticConcurrency(t *testing.T) {
	env := newWallTestEnv(t, harnessOpts{})

	// 1. Non-admin roles MUST be refused on PairWall, ListWalls, UpdateWall, RevokeWall, GetWallPreview!
	pc, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
	for _, nonAdminTok := range []string{"tok_member", "tok_dev", "tok_lead", "tok_rm"} {
		_, err := env.authClient(nonAdminTok, nil).PairWall(env.ctx, &v1.PairWallRequest{PairingCode: pc.Code})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("%s PairWall code=%v, want CodePermissionDenied (err=%v)", nonAdminTok, connect.CodeOf(err), err)
		}
		_, err = env.adminClient(nonAdminTok).ListWalls(env.ctx, &v1.ListWallsRequest{})
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("%s ListWalls code=%v, want CodePermissionDenied (err=%v)", nonAdminTok, connect.CodeOf(err), err)
		}
	}
	for _, nonAdminID := range []string{"mem_alice", "mem_dev", "mem_lead", "mem_rm"} {
		if _, err := env.wallSvc.GetWallPreview(env.ctx, nonAdminID, wall.PreviewInput{}); !errors.Is(err, wall.ErrPermissionDenied) {
			t.Fatalf("%s GetWallPreview err=%v, want ErrPermissionDenied", nonAdminID, err)
		}
	}

	// 2. Member bearer token on WallService.GetSnapshot MUST be refused with CodeUnauthenticated.
	if _, err := env.wallClient("tok_admin").GetSnapshot(env.ctx, &v1.WallServiceGetSnapshotRequest{}); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("member token on WallService.GetSnapshot code=%v, want CodeUnauthenticated", connect.CodeOf(err))
	}

	// 3. Admin and super_admin (owner) both succeed, and every mutation is audited in the hash chain.
	paired, err := env.authClient("tok_admin", nil).PairWall(env.ctx, &v1.PairWallRequest{
		IdempotencyKey: "idem_rbac_pair",
		PairingCode:    pc.Code,
		Name:           "Engineering TV",
	})
	if err != nil {
		t.Fatalf("admin PairWall failed: %v", err)
	}
	wallID := paired.GetWall().GetId()
	wallToken := paired.GetWallToken()

	// Non-admin refused on UpdateWall and RevokeWall for existing wall.
	if _, err := env.adminClient("tok_lead").UpdateWall(env.ctx, &v1.UpdateWallRequest{
		IdempotencyKey: "idem_lead_upd",
		WallId:         wallID,
		Name:           proto.String("Hacked"),
	}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("lead UpdateWall code=%v, want CodePermissionDenied", connect.CodeOf(err))
	}
	if _, err := env.adminClient("tok_rm").RevokeWall(env.ctx, &v1.RevokeWallRequest{
		IdempotencyKey: "idem_rm_rev",
		WallId:         wallID,
	}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("release_manager RevokeWall code=%v, want CodePermissionDenied", connect.CodeOf(err))
	}

	// super_admin (owner) updates wall name, scope, mode, ambient_start.
	upd1, err := env.adminClient("tok_owner").UpdateWall(env.ctx, &v1.UpdateWallRequest{
		IdempotencyKey:  "idem_owner_upd_1",
		WallId:          wallID,
		Name:            proto.String("War Room TV"),
		Scope:           proto.String("project:prj_alpha"),
		Mode:            v1.WallMode_WALL_MODE_SUMMARY,
		AmbientStart:    proto.String("20:30"),
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("super_admin UpdateWall: %v", err)
	}
	if upd1.GetWall().GetVersion() != 2 || upd1.GetWall().GetName() != "War Room TV" {
		t.Fatalf("unexpected updated wall: %+v", upd1.GetWall())
	}

	// Stale expected_version returns canonical aborted/version_conflict carrying current entity.
	_, conflictErr := env.adminClient("tok_admin").UpdateWall(env.ctx, &v1.UpdateWallRequest{
		IdempotencyKey:  "idem_stale_upd",
		WallId:          wallID,
		Name:            proto.String("Stale Rename"),
		ExpectedVersion: 1,
	})
	if connect.CodeOf(conflictErr) != connect.CodeAborted {
		t.Fatalf("stale UpdateWall code=%v, want CodeAborted (err=%v)", connect.CodeOf(conflictErr), conflictErr)
	}
	if det, ok := api.ExtractErrorDetail(conflictErr); !ok || det.GetReason() != api.ReasonVersionConflict || len(det.GetCurrentEntity()) == 0 {
		t.Fatalf("expected version_conflict with current entity, got det=%+v ok=%v", det, ok)
	}

	// Expired pairing code (> 10 minutes) is refused.
	pcExp, _ := env.wallSvc.CreatePairingCode(env.ctx, wall.CreatePairingCodeInput{Kind: wall.KindAppleTV})
	env.clock.Advance(11 * time.Minute)
	if _, err := env.authClient("tok_admin", nil).PairWall(env.ctx, &v1.PairWallRequest{
		PairingCode: pcExp.Code,
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expired pairing code code=%v, want CodeInvalidArgument (err=%v)", connect.CodeOf(err), err)
	}

	// Revoke via super_admin.
	if _, err := env.adminClient("tok_owner").RevokeWall(env.ctx, &v1.RevokeWallRequest{
		IdempotencyKey: "idem_owner_rev",
		WallId:         wallID,
	}); err != nil {
		t.Fatalf("super_admin RevokeWall: %v", err)
	}

	// Verify full hash-chained audit trail: wall.paired, wall.updated (with changes), wall.revoked,
	// ZERO secret tokens/codes leaked, and audit.Verify == OK!
	actions := map[string]string{}
	err = env.store.Read(env.ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(env.ctx, `SELECT action, details FROM audit WHERE target = ? ORDER BY seq ASC`, wallID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var act, det string
			if err := rows.Scan(&act, &det); err != nil {
				return err
			}
			actions[act] = det
			assertNoSecretStrings(t, "audit("+act+")", det, wallToken, pc.Code)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	for _, want := range []string{wall.AuditActionWallPaired, wall.AuditActionWallUpdated, wall.AuditActionWallRevoked} {
		if _, ok := actions[want]; !ok {
			t.Fatalf("missing required audit action %q (got %v)", want, actions)
		}
	}
	// Confirm wall.updated recorded old & new changed fields.
	updDet := actions[wall.AuditActionWallUpdated]
	for _, field := range []string{"name", "scope", "mode", "ambient_start", "War Room TV", "summary", "20:30"} {
		if !strings.Contains(updDet, field) {
			t.Fatalf("wall.updated audit details missing %q: %s", field, updDet)
		}
	}

	rep, err := audit.Verify(env.ctx, env.store)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify after audit/RBAC test failed: rep=%+v err=%v", rep, err)
	}
}

// ---------- Acceptance Test 9: AdminHandler, Multi-Project Scope, zh-Hans Footer, Plus Hub & Store Commit Hook ----------

func TestWP304_320_AdminHandler_MultiProjectScope_ZhHans_And_StoreHook(t *testing.T) {
	// Verify `plus` (24 GB+) hub allows hub-local pairing and preview reports NotOnHub=false.
	env := newWallTestEnv(t, harnessOpts{
		caps: limits.For(limits.Plus, limits.DiskNormal),
	})

	adminCtx := identity.WithSession(env.ctx, identity.Session{
		MemberID:   "mem_admin",
		DeviceID:   "dev_admin",
		ClientKind: identity.ClientKindMacOS,
	})

	// Update window to 22:30–02:30 so zh-Hans footer renders dynamic times without hardcoded defaults.
	winEntry, _ := env.settingsReg.GetEntry(env.ctx, settings.KeyExclusiveWindow)
	if _, err := env.settingsReg.Set(env.ctx, settings.SetInput{
		ActorID:         "mem_admin",
		Key:             settings.KeyExclusiveWindow,
		ValueJSON:       `{"enabled":true,"start":"22:30","end":"02:30","days":["mon","tue","wed","thu","fri","sat","sun"],"tz":"hub_local"}`,
		ExpectedVersion: winEntry.Version,
	}); err != nil {
		t.Fatalf("settings.Set: %v", err)
	}

	pc, err := env.wallAdmin.CreatePairingCode(wall.WithHubLocal(adminCtx, true), wall.CreatePairingCodeInput{
		Kind:       wall.KindWebWall,
		AppVersion: "web-v6",
	})
	if err != nil {
		t.Fatalf("AdminHandler.CreatePairingCode: %v", err)
	}

	// Pair with zh-CN (must normalize to zh-Hans per R22) and idempotency replay check.
	pairReq := &v1.PairWallRequest{
		IdempotencyKey: "idem_plus_zh",
		PairingCode:    pc.Code,
		Name:           "大屏电视墙",
		Scope:          "project:prj_beta,prj_alpha",
		Language:       "zh-CN",
	}
	pairResp, err := env.wallAdmin.PairWall(adminCtx, pairReq)
	if err != nil {
		t.Fatalf("AdminHandler.PairWall on plus hub: %v", err)
	}
	// Repeat with same idempotency key returns identical device & token.
	pairReplay, err := env.wallAdmin.PairWall(adminCtx, pairReq)
	if err != nil || pairReplay.GetWall().GetId() != pairResp.GetWall().GetId() || pairReplay.GetWallToken() != pairResp.GetWallToken() {
		t.Fatalf("PairWall idempotency replay mismatch: orig=%+v replay=%+v err=%v", pairResp, pairReplay, err)
	}

	// Verify multi-project scope canonicalization, zh-Hans normalization, and clearing ambient_start.
	devs, err := env.wallAdmin.ListWallDevices(adminCtx)
	if err != nil || len(devs) != 1 {
		t.Fatalf("AdminHandler.ListWallDevices: devs=%+v err=%v", devs, err)
	}
	if devs[0].Kind != wall.KindWebWall || devs[0].Language != "zh-Hans" || devs[0].Scope != "project:prj_alpha,prj_beta" {
		t.Fatalf("unexpected paired device fields: %+v", devs[0])
	}

	clearAmb := ""
	updDev, err := env.wallAdmin.UpdateWallDevice(adminCtx, wall.UpdateWallInput{
		WallID:          devs[0].ID,
		AmbientStart:    &clearAmb,
		AmbientStartSet: true,
		ExpectedVersion: 1,
	})
	if err != nil || updDev.AmbientStart != nil {
		t.Fatalf("clearing ambient_start failed: dev=%+v err=%v", updDev, err)
	}

	// At 21:00 local time, device with cleared ambient_start stays in full mode!
	env.clock.Set(time.Date(2026, 12, 13, 21, 0, 0, 0, env.loc))
	prev, err := env.wallAdmin.GetWallPreview(adminCtx, wall.PreviewInput{WallID: devs[0].ID})
	if err != nil {
		t.Fatalf("AdminHandler.GetWallPreview: %v", err)
	}
	if prev.NotOnHub || prev.EffectiveMode != wall.ModeFull {
		t.Fatalf("plus hub preview with cleared ambient_start expected NotOnHub=false & full, got %+v", prev)
	}
	if !strings.Contains(prev.Detail.QueueFooter.WindowLine, "22:30") || !strings.Contains(prev.Detail.QueueFooter.WindowLine, "重型任务窗口") {
		t.Fatalf("expected zh-Hans dynamic window footer with 22:30, got %q", prev.Detail.QueueFooter.WindowLine)
	}
	assertNoSecretStrings(t, "zh-Hans footer", prev.Detail.QueueFooter.WindowLine, "01:00", "05:00")

	// Verify Store.OnCommit triggers wall publisher on shared thread commits (and ignores wall topic).
	beforePub := env.wallSvc.PublishCount()
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.AppendEvent(env.ctx, "thread:thr_hook_1", "message.added", []byte(`{}`))
		return err
	}); err != nil {
		t.Fatalf("append shared thread commit: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && env.wallSvc.PublishCount() == beforePub {
		time.Sleep(20 * time.Millisecond)
	}
	if env.wallSvc.PublishCount() <= beforePub {
		t.Fatalf("expected OnStoreCommit to trigger wall.updated publication")
	}

	// Revoke via AdminHandler and verify updating a revoked wall is rejected cleanly.
	if _, err := env.wallAdmin.RevokeWallDevice(adminCtx, wall.RevokeWallInput{
		WallID: devs[0].ID,
		Reason: "decommissioned",
	}); err != nil {
		t.Fatalf("AdminHandler.RevokeWallDevice: %v", err)
	}
	newName := "After Revoke"
	if _, err := env.wallAdmin.UpdateWallDevice(adminCtx, wall.UpdateWallInput{
		WallID: devs[0].ID,
		Name:   &newName,
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("updating revoked wall code=%v, want CodeInvalidArgument (err=%v)", connect.CodeOf(err), err)
	}

	// Verify WallDeviceFromProto helper round-trip.
	rt := wall.WallDeviceFromProto(pairResp.GetWall())
	if rt.ID != devs[0].ID || rt.Mode != wall.ModeFull {
		t.Fatalf("WallDeviceFromProto round-trip mismatch: %+v", rt)
	}
}
