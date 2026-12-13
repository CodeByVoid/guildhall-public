package stream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

type fakeRoleChecker struct {
	mu     sync.RWMutex
	grants map[string][]identity.RoleGrant
}

func newFakeRoleChecker() *fakeRoleChecker {
	return &fakeRoleChecker{grants: make(map[string][]identity.RoleGrant)}
}

func (f *fakeRoleChecker) set(memberID string, grants ...identity.RoleGrant) {
	f.mu.Lock()
	f.grants[memberID] = grants
	f.mu.Unlock()
}

func (f *fakeRoleChecker) RolesOf(_ context.Context, memberID string) ([]identity.RoleGrant, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return append([]identity.RoleGrant(nil), f.grants[memberID]...), nil
}

type recordingAuditSink struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (a *recordingAuditSink) Record(_ context.Context, ev AuditEvent) error {
	a.mu.Lock()
	a.events = append(a.events, ev)
	a.mu.Unlock()
	return nil
}

func (a *recordingAuditSink) hasAction(action string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, ev := range a.events {
		if ev.Action == action {
			return true
		}
	}
	return false
}

func TestTopicAuthorizationPrivateThreadsAndBuildqMasking(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)

	// Seed org, project, members, project_member, shared thread, private thread, and private build job.
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		now := time.Now().UnixMilli()
		stmts := []string{
			`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild', 'company', ` + fmtInt64(now) + `)`,
			`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'App', 'build', ` + fmtInt64(now) + `)`,
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES
				('mem_owner', 'ou_owner', 'Owner', 'zh-Hans', 'active'),
				('mem_admin', 'ou_admin', 'Admin', 'zh-Hans', 'active'),
				('mem_exec',  'ou_exec',  'Exec',  'zh-Hans', 'active'),
				('mem_rel',   'ou_rel',   'RelMgr','zh-Hans', 'active'),
				('mem_lead',  'ou_lead',  'Lead',  'zh-Hans', 'active'),
				('mem_alice', 'ou_alice', 'Alice', 'zh-Hans', 'active'),
				('mem_bob',   'ou_bob',   'Bob',   'zh-Hans', 'active')`,
			`INSERT INTO project_member (project_id, member_id) VALUES ('prj_1', 'mem_alice'), ('prj_1', 'mem_lead')`,
			`INSERT INTO thread (id, project_id, visibility, creator_id, title, status) VALUES
				('thr_shared', 'prj_1', 'shared',  'mem_alice', 'Shared Thread', 'open'),
				('thr_priv',   NULL,    'private', 'mem_alice', 'Secret Scratch', 'open')`,
			`INSERT INTO build_job (id, kind, project_id, thread_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s) VALUES
				('job_priv', 'test', NULL, 'thr_priv', 'mem_alice', 'normal', 'queued', ` + fmtInt64(now) + `, 'go test', 300)`,
		}
		for _, q := range stmts {
			if _, err := w.ExecContext(context.Background(), q); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	roles := newFakeRoleChecker()
	roles.set("mem_owner", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"}, identity.RoleGrant{Role: identity.RoleSuperAdmin, Scope: "all"})
	roles.set("mem_admin", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"}, identity.RoleGrant{Role: identity.RoleAdmin, Scope: "all"})
	roles.set("mem_exec", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"}, identity.RoleGrant{Role: identity.RoleExecutive, Scope: "all"})
	roles.set("mem_rel", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"}, identity.RoleGrant{Role: identity.RoleReleaseManager, Scope: "all"})
	roles.set("mem_lead", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"}, identity.RoleGrant{Role: identity.RoleLead, Scope: "project:prj_1"})
	roles.set("mem_alice", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"})
	roles.set("mem_bob", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"})

	v := newStaticVerifier()
	for _, id := range []string{"mem_owner", "mem_admin", "mem_exec", "mem_rel", "mem_lead", "mem_alice", "mem_bob"} {
		v.add("tok_"+id, identity.Session{MemberID: id, DeviceID: "dev_" + id})
	}

	authz := NewRoleAuthorizer(st, roles)
	ts := newTestServer(t, Config{
		BootID:     "boot_authz",
		Caps:       limits.For(limits.Lean, limits.DiskNormal),
		Store:      st,
		Verifier:   v,
		Authorizer: authz,
	})

	connect := func(memberID string) *wsClient {
		c := dialWS(t, ts.wsURL)
		c.hello("tok_"+memberID, "dev_"+memberID)
		return c
	}

	assertDenied := func(c *wsClient, topic, wantCode, wantReason string) {
		t.Helper()
		c.subscribe(topic, 0)
		ef := c.readFrame(2 * time.Second).GetError()
		if ef == nil || ef.GetCode() != wantCode || ef.GetReason() != wantReason {
			t.Fatalf("subscribe(%s): expected error (%s/%s), got %+v", topic, wantCode, wantReason, ef)
		}
	}

	assertAllowed := func(c *wsClient, topic string) *v1.Snapshot {
		t.Helper()
		c.subscribe(topic, 0)
		sf := c.readFrame(2 * time.Second)
		if sf.GetSnapshot() == nil {
			t.Fatalf("subscribe(%s): expected Snapshot, got %T (%+v)", topic, sf.GetFrame(), sf.GetError())
		}
		return sf.GetSnapshot()
	}

	cOwner := connect("mem_owner")
	cAdmin := connect("mem_admin")
	cExec := connect("mem_exec")
	cRel := connect("mem_rel")
	cLead := connect("mem_lead")
	cAlice := connect("mem_alice")
	cBob := connect("mem_bob")

	// Private thread thr_priv: ONLY creator Alice allowed; owner/super_admin, admin, executive, lead, bob ALL denied with private_thread!
	assertAllowed(cAlice, "thread:thr_priv")
	for _, denied := range []*wsClient{cOwner, cAdmin, cExec, cLead, cBob} {
		assertDenied(denied, "thread:thr_priv", "permission_denied", "private_thread")
	}

	// Private job job_priv: ONLY creator Alice allowed; owner/admin denied with private_thread!
	assertAllowed(cAlice, "job:job_priv")
	assertDenied(cOwner, "job:job_priv", "permission_denied", "private_thread")
	assertDenied(cAdmin, "job:job_priv", "permission_denied", "private_thread")

	// Shared thread thr_shared: Alice (member), Lead, Exec allowed; Bob (outsider) and non-member Admin denied.
	assertAllowed(cAlice, "thread:thr_shared")
	assertAllowed(cLead, "thread:thr_shared")
	assertAllowed(cExec, "thread:thr_shared")
	assertDenied(cBob, "thread:thr_shared", "permission_denied", "role")
	assertDenied(cAdmin, "thread:thr_shared", "permission_denied", "role")

	// Project prj_1: Alice & Exec get full snapshot; non-member Admin gets metadata_only=true; Bob denied.
	if s := assertAllowed(cAlice, "project:prj_1"); s.GetProject().GetMetadataOnly() {
		t.Fatalf("project member should not get metadata_only")
	}
	if s := assertAllowed(cExec, "project:prj_1"); s.GetProject().GetMetadataOnly() {
		t.Fatalf("executive should not get metadata_only")
	}
	if s := assertAllowed(cAdmin, "project:prj_1"); !s.GetProject().GetMetadataOnly() {
		t.Fatalf("non-member admin must get metadata_only=true on project snapshot")
	}
	assertDenied(cBob, "project:prj_1", "permission_denied", "role")

	// Topic hub: Admin & SuperAdmin only.
	assertAllowed(cOwner, "hub")
	assertAllowed(cAdmin, "hub")
	assertDenied(cExec, "hub", "permission_denied", "role")
	assertDenied(cRel, "hub", "permission_denied", "role")
	assertDenied(cAlice, "hub", "permission_denied", "role")

	// Topic signing: release_manager & admin only.
	assertAllowed(cRel, "signing")
	assertAllowed(cAdmin, "signing")
	assertDenied(cAlice, "signing", "permission_denied", "release_manager_required")

	// Topic team: lead, executive, admin allowed; plain member denied.
	assertAllowed(cLead, "team")
	assertAllowed(cExec, "team")
	assertAllowed(cAdmin, "team")
	assertDenied(cAlice, "team", "permission_denied", "role")

	// Topic wall: denied for member tokens.
	assertDenied(cOwner, "wall", "permission_denied", "role")

	// Topic buildq: open to all signed-in members, but private thread titles/cmds are masked for non-creators!
	assertAllowed(cAlice, "buildq")
	assertAllowed(cBob, "buildq")
	assertAllowed(cOwner, "buildq")

	mustAppendEvent(t, st, "buildq", "buildq.changed", &v1.BuildqChanged{
		Jobs: []*v1.BuildJob{
			{Id: "job_priv", ThreadId: "thr_priv", Title: "Secret Feature", Cmd: "secret-cmd"},
			{Id: "job_pub", ThreadId: "thr_shared", Title: "Public Build", Cmd: "make test"},
		},
	})

	evAlice := cAlice.readFrame(2 * time.Second).GetEvent().GetBuildqChanged()
	if evAlice.GetJobs()[0].GetTitle() != "Secret Feature" {
		t.Fatalf("creator Alice should see own private job title, got %q", evAlice.GetJobs()[0].GetTitle())
	}
	evBob := cBob.readFrame(2 * time.Second).GetEvent().GetBuildqChanged()
	if evBob.GetJobs()[0].GetTitle() != "" || evBob.GetJobs()[0].GetCmd() != "" {
		t.Fatalf("Bob must NOT see private thread job title/cmd, got %+v", evBob.GetJobs()[0])
	}
	if evBob.GetJobs()[1].GetTitle() != "Public Build" {
		t.Fatalf("Bob should see shared job title, got %q", evBob.GetJobs()[1].GetTitle())
	}
	evOwner := cOwner.readFrame(2 * time.Second).GetEvent().GetBuildqChanged()
	if evOwner.GetJobs()[0].GetTitle() != "" {
		t.Fatalf("Owner must NOT see another member's private thread job title, got %q", evOwner.GetJobs()[0].GetTitle())
	}

	// Live ReauthorizeMember: revoke Admin role from mem_admin -> all 4 admin-only topics
	// (hub, signing, team, project:prj_1) receive Resync(permission_changed).
	roles.set("mem_admin", identity.RoleGrant{Role: identity.RoleMember, Scope: "all"})
	if err := ts.hub.ReauthorizeMember(context.Background(), "mem_admin", 2); err != nil {
		t.Fatalf("ReauthorizeMember: %v", err)
	}
	resynced := make(map[string]bool)
	for len(resynced) < 4 {
		sf := cAdmin.readFrame(2 * time.Second)
		r := sf.GetResync()
		if r == nil || r.GetReason() != "permission_changed" {
			t.Fatalf("expected Resync(permission_changed), got %+v", sf)
		}
		resynced[r.GetTopic()] = true
	}
	for _, want := range []string{"hub", "signing", "team", "project:prj_1"} {
		if !resynced[want] {
			t.Fatalf("missing Resync(permission_changed) for topic %q; got %v", want, resynced)
		}
	}
	// Re-subscribing to hub now fails with permission_denied/role.
	assertDenied(cAdmin, "hub", "permission_denied", "role")
}

func TestWallConnectionsModesAndIsolation(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	roles := newFakeRoleChecker()
	wv := newStaticWallVerifier()
	wv.add("wall_tok_full", WallSession{
		WallID: "wal_1",
		Device: &v1.WallDevice{
			Id:    "wal_1",
			Name:  "Team Room TV",
			Scope: "all",
			Mode:  v1.WallMode_WALL_MODE_FULL,
		},
	})
	wv.add("wall_tok_summary", WallSession{
		WallID: "wal_2",
		Device: &v1.WallDevice{
			Id:    "wal_2",
			Name:  "Lobby Display",
			Scope: "all",
			Mode:  v1.WallMode_WALL_MODE_SUMMARY,
		},
	})

	aud := &recordingAuditSink{}
	ts := newTestServer(t, Config{
		BootID:       "boot_wall",
		Caps:         limits.For(limits.Lean, limits.DiskNormal),
		Store:        st,
		Verifier:     newStaticVerifier(),
		WallVerifier: wv,
		Authorizer:   NewRoleAuthorizer(st, roles),
		Audit:        aud,
	})

	ts.hub.RegisterSnapshotProvider(reducers.TopicWall, SnapshotFunc(func(_ context.Context, req SnapshotRequest) (*v1.Snapshot, error) {
		mode := v1.WallMode_WALL_MODE_FULL
		if req.Subscriber.Wall != nil && req.Subscriber.Wall.GetMode() != v1.WallMode_WALL_MODE_UNSPECIFIED {
			mode = req.Subscriber.Wall.GetMode()
		}
		thr := &v1.WallThread{
			ThreadId: "thr_shared",
			Title:    "Sprint Thread",
			Status:   "running",
		}
		if mode == v1.WallMode_WALL_MODE_FULL {
			thr.Recent = []*v1.WallLine{{SenderName: "Alice", Text: "Deploying build"}}
		}
		return &v1.Snapshot{
			Topic: "wall",
			Seq:   1,
			State: &v1.Snapshot_Wall{
				Wall: &v1.WallSnapshot{
					Mode:    mode,
					Scope:   "all",
					Threads: []*v1.WallThread{thr},
				},
			},
		}, nil
	}))

	cFull := dialWS(t, ts.wsURL)
	wFull := cFull.hello("wall_tok_full", "wal_1")
	if wFull.GetWall() == nil || wFull.GetWall().GetId() != "wal_1" || wFull.GetMember() != nil {
		t.Fatalf("unexpected wall Welcome: %+v", wFull)
	}
	if !aud.hasAction("auth.wall_connected") {
		t.Fatalf("expected auth.wall_connected audit event")
	}

	// Wall cannot subscribe to thread, me, or hub.
	for _, forbidden := range []string{"thread:thr_shared", "me", "hub"} {
		cFull.subscribe(forbidden, 0)
		ef := cFull.readFrame(2 * time.Second).GetError()
		if ef == nil || ef.GetCode() != "permission_denied" {
			t.Fatalf("wall subscribe(%s) should be denied, got %+v", forbidden, ef)
		}
	}

	// Full-mode wall gets message text; summary-mode wall gets titles only (no text).
	cFull.subscribe("wall", 0)
	snapFull := cFull.readFrame(2 * time.Second).GetSnapshot().GetWall()
	if snapFull == nil || snapFull.GetMode() != v1.WallMode_WALL_MODE_FULL || len(snapFull.GetThreads()[0].GetRecent()) != 1 {
		t.Fatalf("full wall snapshot should carry recent lines, got %+v", snapFull)
	}

	cSum := dialWS(t, ts.wsURL)
	cSum.hello("wall_tok_summary", "wal_2")
	cSum.subscribe("wall", 0)
	snapSum := cSum.readFrame(2 * time.Second).GetSnapshot().GetWall()
	if snapSum == nil || snapSum.GetMode() != v1.WallMode_WALL_MODE_SUMMARY || len(snapSum.GetThreads()[0].GetRecent()) != 0 {
		t.Fatalf("summary wall snapshot must carry no text lines, got %+v", snapSum)
	}

	// ResyncWall notifies the wall device with permission_changed.
	if err := ts.hub.ResyncWall(context.Background(), "wal_2"); err != nil {
		t.Fatalf("ResyncWall: %v", err)
	}
	r := cSum.readFrame(2 * time.Second).GetResync()
	if r == nil || r.GetTopic() != "wall" || r.GetReason() != "permission_changed" {
		t.Fatalf("expected Resync(wall, permission_changed), got %+v", r)
	}
}

func fmtInt64(n int64) string {
	return strconv.FormatInt(n, 10)
}

type stubFeishuClient struct {
	user identity.FeishuUserInfo
}

func (f *stubFeishuClient) AuthorizeURL(p identity.FeishuAuthorizeParams) (string, error) {
	return "https://open.feishu.cn/auth?state=" + p.State, nil
}

func (f *stubFeishuClient) ExchangeCode(_ context.Context, _, _, _ string) (identity.FeishuUserToken, error) {
	return identity.FeishuUserToken{
		AccessToken:  "u_tok",
		RefreshToken: "r_tok",
		ExpiresAt:    time.Now().Add(2 * time.Hour),
	}, nil
}

func (f *stubFeishuClient) GetUserInfo(_ context.Context, _ string) (identity.FeishuUserInfo, error) {
	return f.user, nil
}

func (f *stubFeishuClient) ListOrgUsers(_ context.Context) ([]identity.FeishuUserInfo, error) {
	return []identity.FeishuUserInfo{f.user}, nil
}

type lazyReauthorizer struct {
	mu  sync.RWMutex
	hub *Hub
}

func (l *lazyReauthorizer) set(h *Hub) {
	l.mu.Lock()
	l.hub = h
	l.mu.Unlock()
}

func (l *lazyReauthorizer) RevokeDevice(ctx context.Context, deviceID string) error {
	l.mu.RLock()
	h := l.hub
	l.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.RevokeDevice(ctx, deviceID)
}

func (l *lazyReauthorizer) ReauthorizeMember(ctx context.Context, memberID string, rolesVersion int64) error {
	l.mu.RLock()
	h := l.hub
	l.mu.RUnlock()
	if h == nil {
		return nil
	}
	return h.ReauthorizeMember(ctx, memberID, rolesVersion)
}

func TestRealIdentityServiceIntegration(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	feishu := &stubFeishuClient{
		user: identity.FeishuUserInfo{
			OpenID:  "ou_owner_real",
			UnionID: "on_owner_real",
			Name:    "Real Owner",
			Locale:  "zh-Hans",
		},
	}
	reauth := &lazyReauthorizer{}
	idSvc, err := identity.New(context.Background(), st, identity.ServiceConfig{
		SessionKey:  []byte("0123456789abcdef0123456789abcdef"),
		CallbackURL: "https://hub.example/auth/feishu/callback",
	}, identity.Deps{
		Feishu:       feishu,
		Reauthorizer: reauth,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}

	initRes, err := idSvc.InitOwner(context.Background(), identity.InitOwnerInput{
		OrgName:       "Guild Corp",
		FeishuOpenID:  "ou_owner_real",
		FeishuUnionID: "on_owner_real",
		Name:          "Real Owner",
		Language:      "zh-Hans",
	})
	if err != nil {
		t.Fatalf("InitOwner: %v", err)
	}

	// Complete real Feishu OAuth flow via identity.Service to mint a genuine HMAC access token.
	startRes, err := idSvc.StartFeishuLogin(context.Background(), identity.StartFeishuLoginInput{
		Platform:     identity.ClientKindMacOS,
		RedirectKind: identity.RedirectKindAppScheme,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin: %v", err)
	}
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/feishu/callback?code=feishu_code_1&state="+url.QueryEscape(startRes.State), nil)
	cbRec := httptest.NewRecorder()
	idSvc.HandleFeishuCallback(cbRec, cbReq)
	loc := cbRec.Header().Get("Location")
	parsedLoc, err := url.Parse(loc)
	if err != nil || parsedLoc.Query().Get("code") == "" {
		t.Fatalf("HandleFeishuCallback redirect = %q (status %d, err %v)", loc, cbRec.Code, err)
	}
	oneTimeCode := parsedLoc.Query().Get("code")
	loginRes, err := idSvc.CompleteLogin(context.Background(), identity.CompleteLoginInput{
		OneTimeCode: oneTimeCode,
		DeviceInfo: identity.DeviceInfo{
			ClientKind: identity.ClientKindMacOS,
			AppVersion: "1.0.0",
			DeviceName: "Owner Mac",
		},
	})
	if err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}

	ts := newTestServer(t, Config{
		BootID:     "boot_real_id",
		Caps:       limits.For(limits.Lean, limits.DiskNormal),
		Store:      st,
		Verifier:   idSvc,
		Welcome:    &IdentityWelcomeProvider{Identity: idSvc},
		Authorizer: NewRoleAuthorizer(st, idSvc),
	})
	reauth.set(ts.hub)

	c := dialWS(t, ts.wsURL)
	w := c.hello(loginRes.AccessToken, loginRes.DeviceID)
	if w.GetMember() == nil || w.GetMember().GetId() != initRes.Member.ID || !w.GetMember().GetIsOwner() {
		t.Fatalf("unexpected Welcome.Member from real identity.Service: %+v", w.GetMember())
	}

	// Owner (super_admin) subscribes to `hub` and receives live event via Store.OnCommit.
	c.subscribe("hub", 0)
	if snap := c.readFrame(2 * time.Second).GetSnapshot(); snap == nil || snap.GetTopic() != "hub" {
		t.Fatalf("expected hub snapshot, got %+v", snap)
	}

	// Revoking the device via real identity.Service.RevokeDevice closes the WebSocket with 4003!
	sess, err := idSvc.VerifyAccessToken(context.Background(), loginRes.AccessToken)
	if err != nil {
		t.Fatalf("VerifyAccessToken: %v", err)
	}
	if _, err := idSvc.RevokeDevice(context.Background(), sess, loginRes.DeviceID); err != nil {
		t.Fatalf("identity.RevokeDevice: %v", err)
	}
	if code := c.readClose(3 * time.Second); code != CloseDeviceRevoked {
		t.Fatalf("real identity.RevokeDevice close code = %d, want %d", code, CloseDeviceRevoked)
	}
}
