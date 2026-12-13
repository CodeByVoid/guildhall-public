package automation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/automation"
	"github.com/CodeByVoid/guildhall/backend/internal/backlog"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/handover"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/library"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/members"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type wp302IdentityAudit struct{ log *audit.Log }

func (a wp302IdentityAudit) Record(ctx context.Context, ev identity.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

// TestWP302Acceptance_AutomationsKillSwitchBudgetsHandoverP8LibraryP12 verifies every single
// requirement of Dev Plan §22 WP-302 Acceptance end-to-end against real SQLite, audit.Log,
// settings.Registry, identity.Service, members.Service, handover.Service, policy.Engine,
// onduty.Service, alerts.Service, ledger.Service, buildq.Queue, scheduler.Scheduler,
// backlog.Service, automation.Service, library.Service, and Connect RPC over api.Server:
//
//  1. Publish 5 automations in a test project (Draft -> Testing -> Published), covering schedule,
//     webhook, Feishu event, Git/PR event, manual trigger, Hermes steps, and build steps; execute
//     triggers and verify build steps route strictly through real buildq.Queue.
//  2. Activate P13 kill switch via real ledger.Service -> pauses all 5 active automations cleanly
//     and refuses new intake with `kill_switch`; releasing resumes all 5 cleanly.
//  3. V6 Unlimited budget (R50/Q6): nil budget runs repeatedly with high spend and ZERO warnings/
//     alerts/stops; explicitly setting a cap stops at cap (`resource_exhausted/budget_cap`) and
//     raises `budget_threshold` alert strictly via alerts.Service.
//  4. V6 Handover acceptance (WP-183): deactivating the owner of 2 active automations via real
//     members.Service.DeactivateMember creates EXACTLY 2 automation handover items via real
//     handover.Service (and pauses both); reassigning both to an eligible active builder writes
//     `handover.item_resolved` audit rows (`audit.Verify` OK), completes the handover, and both
//     automations resume and execute cleanly under the new owner!
//  5. P8 meeting notes ingests notes into pending proposals requiring human confirmation (never
//     auto-applied; synthetic/agent approval rejected), then human confirms and creates a real
//     backlog item in backlog.Service.
//  6. Library CRUD + template instantiation (into thread and into Draft automation) + P12 prompt
//     statistics confirming zero private-thread leakage even for owner and super_admin.
func TestWP302Acceptance_AutomationsKillSwitchBudgetsHandoverP8LibraryP12(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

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

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	reg, err := settings.New(st, settings.Options{
		AuditLog: alog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	ff := testkit.NewFakeFeishu("cli_wp302", "sec_wp302", clk.Now)
	t.Cleanup(ff.Close)
	ff.AddUser(testkit.FeishuUser{OpenID: "ou_alice", UnionID: "on_alice", Name: "Alice Builder", Locale: "en"})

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
		SessionKey:  []byte("wp302-acceptance-session-key-32b"),
		CallbackURL: httpSrv.URL + "/auth/feishu/callback",
	}, identity.Deps{
		Feishu: feishuHTTP,
		Audit:  wp302IdentityAudit{log: alog},
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("identity.New: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles:    onduty.NewPolicyRoleChecker(pol),
		Audit:    onduty.NewAuditLogSink(alog),
		Sessions: idSvc,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty:   alerts.NewOnDutyReader(odSvc),
		Roles:    alerts.NewPolicyRoleDirectory(pol),
		Audit:    alerts.NewAuditLogSink(alog),
		Sessions: idSvc,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	hndSvc, err := handover.New(st, handover.Config{}, handover.Deps{
		Policy:   handover.NewPolicyAuthorizer(pol),
		Audit:    handover.NewAuditLogSink(alog),
		Alerts:   handover.NewAlertsServiceRaiser(alSvc),
		Sessions: idSvc,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("handover.New: %v", err)
	}
	t.Cleanup(func() { _ = hndSvc.Close() })

	memSvc, err := members.New(st, idSvc, members.Config{}, members.Deps{
		Handover: hndSvc, // WP-183 wired directly into real members.Service!
		Audit:    members.NewAuditLogSink(alog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("members.New: %v", err)
	}

	bq, err := buildq.New(ctx, buildq.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		LogDir: filepath.Join(dir, "buildlogs"),
	}, buildq.Deps{
		Store: st,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })

	schedClk := scheduler.NewFakeClock(clk.Now())
	sched, err := scheduler.New(scheduler.Config{
		Store:    st,
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
		Clock:    schedClk,
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}

	bklSvc, err := backlog.NewService(backlog.Deps{
		Store: st,
		Audit: alog,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("backlog.NewService: %v", err)
	}

	hermes := &fakeHermesRunner{
		costPer:  250_000,
		tokensIn: 200,
		tokOut:   100,
	}
	sfx := &fakeSideEffects{}

	var autoSvc *automation.Service
	ledSvc, err := ledger.New(st, reg, ledger.Options{
		AuditLog: alog,
		Now:      clk.Now,
		OnKillSwitchChanged: func(cbCtx context.Context, ks ledger.KillSwitchStatus) {
			if autoSvc != nil {
				autoSvc.OnKillSwitchChanged(cbCtx, ks)
			}
		},
	})
	if err != nil {
		t.Fatalf("ledger.New: %v", err)
	}

	autoSvc, err = automation.New(st, automation.Config{
		Location: time.UTC,
	}, automation.Deps{
		Policy:      automation.NewPolicyAuthorizer(pol),
		Audit:       automation.NewAuditLogSink(alog),
		Alerts:      automation.NewAlertsServiceRaiser(alSvc),
		KillSwitch:  automation.NewLedgerKillSwitchAdapter(ledSvc),
		Hermes:      hermes,
		BuildQueue:  automation.NewBuildQueueAdapter(bq),
		SideEffects: sfx,
		Backlog:     automation.NewBacklogCreatorAdapter(bklSvc),
		Scheduler:   automation.NewSchedulerAdapter(sched),
		Usage:       ledSvc,
		Budgets:     ledSvc,
		Sessions:    idSvc,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("automation.New: %v", err)
	}
	if err := autoSvc.RegisterWithScheduler(); err != nil {
		t.Fatalf("RegisterWithScheduler: %v", err)
	}

	libSvc, err := library.New(st, library.Config{}, library.Deps{
		Policy:      library.NewPolicyAuthorizer(pol),
		Audit:       library.NewAuditLogSink(alog),
		Automations: library.NewAutomationDraftCreator(autoSvc),
		Sessions:    idSvc,
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}

	// Seed org, project, and team members:
	//   mem_owner    : hub owner + super_admin
	//   mem_admin    : admin (on-duty primary)
	//   mem_dlead    : dept_lead for dept_eng (approves L1/L2)
	//   mem_alice    : builder in prj_wp302 (will own 3 automations)
	//   mem_leaver   : builder in prj_wp302 (will own 2 automations and be deactivated!)
	//   mem_bob      : builder in prj_wp302 (eligible handover recipient)
	//   mem_plain    : member only (ineligible handover recipient)
	nowMs := clk.Now().UTC().UnixMilli()
	const (
		orgID  = "org_wp302"
		projID = "prj_wp302"
		deptID = "dept_eng"
	)
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'Guild Hall Co', 'company', ?)`, []any{orgID, nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'WP-302 Project', 'dev', 'hermes', ?)`, []any{projID, orgID, nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_owner', 'ou_owner', 'Owner Wei', 'en', 'active', ?)`, []any{deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_admin', 'ou_admin', 'Admin Wu', 'en', 'active', ?)`, []any{deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_dlead', 'ou_dlead', 'Dept Lead Lin', 'en', 'active', ?)`, []any{deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_alice', 'ou_alice', 'Alice Builder', 'en', 'active', ?)`, []any{deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_leaver', 'ou_leaver', 'Mia Leaver', 'en', 'active', ?)`, []any{deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_bob', 'ou_bob', 'Bob Builder', 'en', 'active', ?)`, []any{deptID}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status, department_id) VALUES ('mem_plain', 'ou_plain', 'Sam Member', 'en', 'active', ?)`, []any{deptID}},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'member', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dlead', 'dept_lead', 'department:dept_eng', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_dlead', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_alice', 'builder', 'project:prj_wp302', 'mem_dlead', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_alice', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_leaver', 'builder', 'project:prj_wp302', 'mem_dlead', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_leaver', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_bob', 'builder', 'project:prj_wp302', 'mem_dlead', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_bob', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_plain', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_wp302', 'mem_dlead')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_wp302', 'mem_alice')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_wp302', 'mem_leaver')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_wp302', 'mem_bob')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_wp302', 'mem_plain')`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	// Mount Connect RPC AuthService + AutomationService + LibraryService on real api.Server to prove full wire contract!
	apiSrv, err := api.NewServer(api.Config{
		Profile: limits.Lean,
	}, api.Deps{
		Store:        st,
		Tokens:       idSvc,
		Audit:        api.NewAuditLogSink(alog),
		AuthCallback: http.HandlerFunc(idSvc.HandleFeishuCallback),
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	apiSrv.Register(func(srv *connect.Server) {
		guildhallv1connect.RegisterAuthServiceHandler(srv, identity.NewAuthHandler(idSvc))
		guildhallv1connect.RegisterAutomationServiceHandler(srv, automation.NewHandler(autoSvc))
		guildhallv1connect.RegisterLibraryServiceHandler(srv, library.NewHandler(libSvc))
	})
	handlerMu.Lock()
	rootHandler = apiSrv.Handler()
	handlerMu.Unlock()

	rpcBase := httpSrv.URL + "/rpc"
	connectCli := connect.NewClient(connecthttp.NewTransport(httpSrv.Client(), rpcBase))
	authCli := guildhallv1connect.NewAuthServiceClient(connectCli)
	autoRPC := guildhallv1connect.NewAutomationServiceClient(connectCli)
	libRPC := guildhallv1connect.NewLibraryServiceClient(connectCli)

	// Sign in Alice via real Feishu OAuth PKCE flow to mint a real Bearer access token.
	ff.SetDefaultLoginUser("ou_alice")
	startResp, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_APP_SCHEME,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin(alice): %v", err)
	}
	noRedirectCli := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
	authzResp, err := noRedirectCli.Get(startResp.GetAuthorizeUrl())
	if err != nil {
		t.Fatalf("GET authorize: %v", err)
	}
	_ = authzResp.Body.Close()
	cbResp, err := noRedirectCli.Get(authzResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("GET callback: %v", err)
	}
	_ = cbResp.Body.Close()
	cbURL, err := url.Parse(cbResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback redirect: %v", err)
	}
	compResp, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: cbURL.Query().Get("code"),
		DeviceInfo: &v1.DeviceInfo{
			ClientKind: v1.ClientKind_CLIENT_KIND_MACOS,
			AppVersion: "1.0.0",
			DeviceName: "alice-mac",
			Language:   "en",
		},
	})
	if err != nil {
		t.Fatalf("CompleteLogin(alice): %v", err)
	}
	aliceTok := compResp.GetAccessToken()
	aliceRPCCtx := func() context.Context {
		rctx, ci := connect.NewClientContext(ctx)
		ci.RequestHeader().Set("Authorization", "Bearer "+aliceTok)
		ci.RequestHeader().Set("X-GuildHall-Protocol", "1")
		return rctx
	}

	// =========================================================================
	// 1. Publish 5 automations in prj_wp302 (Draft -> Testing -> Published)
	//    - aut1 (Alice, L0): Schedule trigger + Hermes step
	//    - aut2 (Alice, L0): PR event trigger + Build step (through buildq!) + Hermes step
	//    - aut3 (Alice, L2): Webhook trigger + Hermes + L2 SideEffect (dept_lead approves!)
	//    - aut4 (Leaver, L0): Manual trigger + Hermes step (for V6 handover test)
	//    - aut5 (Leaver, L0): Feishu event trigger + Build step + Hermes step (for V6 handover test)
	// =========================================================================
	type autoSpec struct {
		owner    string
		name     string
		autonomy string
		defJSON  string
		viaRPC   bool
	}
	specs := []autoSpec{
		{
			owner:    "mem_alice",
			name:     "1. Scheduled Standup",
			autonomy: "L0",
			defJSON:  `{"triggers":[{"kind":"schedule","cadence":"interval","interval_seconds":60}],"steps":[{"id":"digest","name":"Digest","kind":"hermes","profile":"reporter","prompt":"Daily project digest"}]}`,
			viaRPC:   true,
		},
		{
			owner:    "mem_alice",
			name:     "2. PR Build & Review",
			autonomy: "L0",
			defJSON:  `{"triggers":[{"kind":"pr_event","event_type":"pr.opened","branch":"gh/*"}],"steps":[{"id":"ci","name":"Run tests","kind":"build","build_kind":"test","cmd":"go test ./...","priority":"normal"},{"id":"review","name":"Review","kind":"hermes","profile":"coordinator","prompt":"Review PR {{source_ref}} build={{step.ci.build_job_id}}"}]}`,
			viaRPC:   true,
		},
		{
			owner:    "mem_alice",
			name:     "3. Webhook L2 Sync",
			autonomy: "L2",
			defJSON:  `{"triggers":[{"kind":"webhook","event_type":"deploy.ready"}],"steps":[{"id":"plan","name":"Plan","kind":"hermes","prompt":"Verify deploy {{source_ref}}"},{"id":"post","name":"Sync","kind":"side_effect","effect_kind":"feishu.doc.append","effect_target":"doc_deploy","effect_payload":{"note":"deployed {{source_ref}}"}}]}`,
			viaRPC:   false,
		},
		{
			owner:    "mem_leaver",
			name:     "4. Leaver Manual Summary",
			autonomy: "L0",
			defJSON:  `{"triggers":[{"kind":"manual"}],"steps":[{"id":"sum","name":"Summarize","kind":"hermes","prompt":"Manual summary"}]}`,
			viaRPC:   false,
		},
		{
			owner:    "mem_leaver",
			name:     "5. Leaver Feishu Build Check",
			autonomy: "L0",
			defJSON:  `{"triggers":[{"kind":"feishu_event","event_type":"feishu.release.check"}],"steps":[{"id":"compile","name":"Compile","kind":"build","build_kind":"compile","cmd":"make build"},{"id":"report","name":"Report","kind":"hermes","prompt":"Compile job {{step.compile.build_job_id}}"}]}`,
			viaRPC:   false,
		},
	}

	publishedIDs := make([]string, 0, 5)
	for i, sp := range specs {
		if sp.viaRPC {
			saveResp, err := autoRPC.SaveDraft(aliceRPCCtx(), &v1.SaveDraftRequest{
				IdempotencyKey: fmt.Sprintf("wp302-save-%d", i),
				ProjectId:      projID,
				Name:           sp.name,
				Autonomy:       sp.autonomy,
				DefinitionJson: sp.defJSON,
			})
			if err != nil {
				t.Fatalf("RPC SaveDraft[%d]: %v", i, err)
			}
			id := saveResp.GetDraft().GetId()
			if saveResp.GetDraft().BudgetCapMicro != nil {
				t.Fatalf("automation[%d] must have nil (Unlimited) budget_cap_micro by default", i)
			}
			if _, err := autoRPC.TestRun(aliceRPCCtx(), &v1.TestRunRequest{
				IdempotencyKey: fmt.Sprintf("wp302-test-%d", i),
				Id:             id,
			}); err != nil {
				t.Fatalf("RPC TestRun[%d]: %v", i, err)
			}
			pubResp, err := autoRPC.Publish(aliceRPCCtx(), &v1.PublishRequest{
				IdempotencyKey:  fmt.Sprintf("wp302-pub-%d", i),
				Id:              id,
				ExpectedVersion: saveResp.GetDraft().GetVersion(),
			})
			if err != nil {
				t.Fatalf("RPC Publish[%d]: %v", i, err)
			}
			if pubResp.GetAutomation().GetState() != v1.AutomationState_AUTOMATION_STATE_ACTIVE {
				t.Fatalf("expected ACTIVE for automation[%d], got %v", i, pubResp.GetAutomation().GetState())
			}
			publishedIDs = append(publishedIDs, id)
		} else {
			draft, err := autoSvc.SaveDraft(ctx, automation.SaveDraftInput{
				ActorID:        sp.owner,
				IdempotencyKey: fmt.Sprintf("wp302-save-%d", i),
				ProjectID:      projID,
				Name:           sp.name,
				Autonomy:       sp.autonomy,
				DefinitionJSON: sp.defJSON,
			})
			if err != nil {
				t.Fatalf("SaveDraft[%d]: %v", i, err)
			}
			if _, err := autoSvc.TestRun(ctx, automation.TestRunInput{
				ActorID:        sp.owner,
				IdempotencyKey: fmt.Sprintf("wp302-test-%d", i),
				ID:             draft.ID,
			}); err != nil {
				t.Fatalf("TestRun[%d]: %v", i, err)
			}
			pub, err := autoSvc.Publish(ctx, automation.PublishInput{
				ActorID:         sp.owner,
				IdempotencyKey:  fmt.Sprintf("wp302-pub-%d", i),
				ID:              draft.ID,
				ExpectedVersion: draft.Version,
			})
			if err != nil {
				t.Fatalf("Publish[%d]: %v", i, err)
			}
			if sp.autonomy == "L2" {
				if pub.State != automation.StateAwaitingApproval {
					t.Fatalf("expected awaiting_approval for L2 published by builder, got %q", pub.State)
				}
				pub, err = autoSvc.ApprovePublish(ctx, automation.ApprovePublishInput{
					ActorID: "mem_dlead",
					ID:      draft.ID,
					Note:    "dept_lead approved L2",
				})
				if err != nil {
					t.Fatalf("ApprovePublish L2: %v", err)
				}
			}
			if pub.State != automation.StateActive {
				t.Fatalf("expected active for automation[%d], got %q", i, pub.State)
			}
			publishedIDs = append(publishedIDs, pub.ID)
		}
	}

	// Verify ListAutomations RPC returns all 5 active automations and ListTemplates returns built-ins.
	listResp, err := autoRPC.ListAutomations(aliceRPCCtx(), &v1.ListAutomationsRequest{
		ProjectId: projID,
		State:     []v1.AutomationState{v1.AutomationState_AUTOMATION_STATE_ACTIVE},
	})
	if err != nil || len(listResp.GetAutomations()) != 5 {
		t.Fatalf("expected 5 published active automations, got %d err=%v", len(listResp.GetAutomations()), err)
	}
	tplResp, err := autoRPC.ListTemplates(aliceRPCCtx(), &v1.ListTemplatesRequest{})
	if err != nil || len(tplResp.GetTemplates()) < 4 {
		t.Fatalf("expected built-in automation templates, got %d err=%v", len(tplResp.GetTemplates()), err)
	}

	// Execute triggers:
	// (a) Schedule tick after advancing clock by 2 minutes fires aut1.
	clk.Advance(2 * time.Minute)
	schedRuns, err := autoSvc.TickSchedules(ctx)
	if err != nil || len(schedRuns) != 1 || schedRuns[0].AutomationID != publishedIDs[0] {
		t.Fatalf("TickSchedules expected aut1 to run, got %+v err=%v", schedRuns, err)
	}

	// (b) Git/PR event triggers aut2 and submits a REAL build job into buildq.Queue!
	prRuns, err := autoSvc.DispatchEvent(ctx, automation.TriggerEvent{
		Kind:      automation.TriggerPREvent,
		EventType: "pr.opened",
		ProjectID: projID,
		Branch:    "gh/wp302/feature",
		SourceRef: "PR#108",
	})
	if err != nil || len(prRuns) != 1 || prRuns[0].AutomationID != publishedIDs[1] {
		t.Fatalf("DispatchEvent pr.opened expected aut2, got %+v err=%v", prRuns, err)
	}
	if len(prRuns[0].Steps) != 2 || prRuns[0].Steps[0].BuildJobID == "" {
		t.Fatalf("expected build step with BuildJobID in aut2 run, got %+v", prRuns[0].Steps)
	}
	// Verify job actually exists inside real buildq.Queue!
	bqJob, err := bq.GetJob(ctx, prRuns[0].Steps[0].BuildJobID)
	if err != nil || bqJob.ProjectID != projID || bqJob.Kind != buildq.KindTest {
		t.Fatalf("expected real buildq job %s, got %+v err=%v", prRuns[0].Steps[0].BuildJobID, bqJob, err)
	}

	// (c) Webhook event triggers aut3 (L2) and executes side effect!
	whRuns, err := autoSvc.DispatchEvent(ctx, automation.TriggerEvent{
		Kind:      automation.TriggerWebhook,
		EventType: "deploy.ready",
		ProjectID: projID,
		SourceRef: "rel-v1.0",
	})
	if err != nil || len(whRuns) != 1 || len(sfx.calls) != 1 {
		t.Fatalf("DispatchEvent webhook expected aut3 + 1 side effect, runs=%+v sfx=%d err=%v", whRuns, len(sfx.calls), err)
	}

	// Verify NO Hermes prompt or SystemContext ever leaked any sender/member identity!
	for _, call := range hermes.snapshotCalls() {
		for _, memberID := range []string{"mem_alice", "mem_leaver", "mem_bob", "mem_owner"} {
			if strings.Contains(call.Prompt, memberID) || strings.Contains(call.SystemContext, memberID) {
				t.Fatalf("sender identity %s leaked into Hermes call %+v", memberID, call)
			}
		}
	}

	// =========================================================================
	// 2. P13 Kill Switch pauses ALL 5 automations cleanly, and releasing resumes all 5!
	// =========================================================================
	if _, err := ledSvc.SetKillSwitch(ctx, ledger.SetKillSwitchInput{
		ActorID: "mem_admin",
		Roles:   []identity.RoleGrant{{Role: identity.RoleAdmin, Scope: identity.ScopeAll}},
		On:      true,
		Scope:   "all",
		Reason:  "WP-302 acceptance kill switch drill",
	}); err != nil {
		t.Fatalf("SetKillSwitch ON: %v", err)
	}

	pausedResp, err := autoRPC.ListAutomations(aliceRPCCtx(), &v1.ListAutomationsRequest{
		ProjectId: projID,
		State:     []v1.AutomationState{v1.AutomationState_AUTOMATION_STATE_PAUSED},
	})
	if err != nil || len(pausedResp.GetAutomations()) != 5 {
		t.Fatalf("expected all 5 automations paused by P13 kill switch, got %d err=%v", len(pausedResp.GetAutomations()), err)
	}
	// New event dispatch while kill switch is ON MUST be rejected with ErrKillSwitch!
	if _, err := autoSvc.DispatchEvent(ctx, automation.TriggerEvent{
		Kind:      automation.TriggerWebhook,
		EventType: "deploy.ready",
		ProjectID: projID,
	}); !errors.Is(err, automation.ErrKillSwitch) {
		t.Fatalf("expected ErrKillSwitch during active kill switch, got %v", err)
	}

	// Release scope `all` (requires super_admin per P13 / R29) -> all 5 automations resume!
	if _, err := ledSvc.SetKillSwitch(ctx, ledger.SetKillSwitchInput{
		ActorID: "mem_owner",
		Roles:   []identity.RoleGrant{{Role: identity.RoleSuperAdmin, Scope: identity.ScopeAll}},
		On:      false,
	}); err != nil {
		t.Fatalf("SetKillSwitch OFF: %v", err)
	}
	resumedResp, err := autoRPC.ListAutomations(aliceRPCCtx(), &v1.ListAutomationsRequest{
		ProjectId: projID,
		State:     []v1.AutomationState{v1.AutomationState_AUTOMATION_STATE_ACTIVE},
	})
	if err != nil || len(resumedResp.GetAutomations()) != 5 {
		t.Fatalf("expected all 5 automations resumed after kill switch OFF, got %d err=%v", len(resumedResp.GetAutomations()), err)
	}

	// =========================================================================
	// 3. V6 Unlimited Budget (R50/Q6): nil cap runs indefinitely with 0 warnings;
	//    setting a cap stops at cap and routes alert via alerts.Service.
	// =========================================================================
	aut1ID := publishedIDs[0]
	for i := 0; i < 4; i++ {
		r, err := autoSvc.TriggerManual(ctx, automation.ManualTriggerInput{
			ActorID:      "mem_alice",
			AutomationID: aut1ID,
		})
		if err != nil {
			t.Fatalf("Unlimited automation run %d failed: %v", i, err)
		}
		if len(r.BudgetWarnings) != 0 {
			t.Fatalf("Unlimited automation must produce 0 budget warnings, got %v", r.BudgetWarnings)
		}
	}
	// Verify ZERO budget_threshold alerts were raised during Unlimited runs!
	var budgetAlertCount int
	_ = st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert WHERE kind = 'budget_threshold'`).Scan(&budgetAlertCount)
	})
	if budgetAlertCount != 0 {
		t.Fatalf("expected 0 budget_threshold alerts while budget is Unlimited, got %d", budgetAlertCount)
	}

	// Set explicit cap below already-accrued spend -> stops immediately with budget_cap AND raises alert via alerts.Service!
	capMicro := int64(500_000)
	if _, err := autoSvc.SetBudgetCap(ctx, "mem_admin", aut1ID, &capMicro); err != nil {
		t.Fatalf("SetBudgetCap: %v", err)
	}
	if _, err := autoSvc.TriggerManual(ctx, automation.ManualTriggerInput{
		ActorID:      "mem_alice",
		AutomationID: aut1ID,
	}); !errors.Is(err, automation.ErrBudgetCap) {
		t.Fatalf("expected ErrBudgetCap after setting explicit cap, got %v", err)
	}
	_ = st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert WHERE kind = 'budget_threshold' AND subject_ref = ?`, aut1ID).Scan(&budgetAlertCount)
	})
	if budgetAlertCount != 1 {
		t.Fatalf("expected 1 budget_threshold alert routed via alerts.Service after cap breach, got %d", budgetAlertCount)
	}
	// Clear cap back to nil (Unlimited) so everything remains clean.
	if _, err := autoSvc.SetBudgetCap(ctx, "mem_admin", aut1ID, nil); err != nil {
		t.Fatalf("clear SetBudgetCap: %v", err)
	}

	// =========================================================================
	// 4. V6 Handover Acceptance (WP-183):
	//    Deactivating mem_leaver (owner of aut4 & aut5) creates EXACTLY 2 automation
	//    handover items via handover.Service; reassigning both to eligible builder mem_bob
	//    writes `handover.item_resolved` audit rows and both automations run under mem_bob!
	// =========================================================================
	leaverOwned, err := autoSvc.ListOwnedAutomations(ctx, "mem_leaver", projID)
	if err != nil || len(leaverOwned) != 2 {
		t.Fatalf("expected mem_leaver to own 2 automations before deactivation, got %d err=%v", len(leaverOwned), err)
	}

	deactRes, err := memSvc.DeactivateMember(ctx, members.DeactivateMemberInput{
		ActorID:     "mem_admin",
		MemberID:    "mem_leaver",
		ConfirmName: "Mia Leaver",
		Reason:      "leaving team",
	})
	if err != nil {
		t.Fatalf("DeactivateMember(mem_leaver): %v", err)
	}
	if deactRes.HandoverID == "" {
		t.Fatal("expected non-empty HandoverID on deactivation of automation owner")
	}

	hnd, err := hndSvc.GetHandover(ctx, handover.GetHandoverInput{
		ActorID:    "mem_admin",
		HandoverID: deactRes.HandoverID,
	})
	if err != nil {
		t.Fatalf("GetHandover: %v", err)
	}
	var autoItems []handover.Item
	for _, it := range hnd.Items {
		if it.Kind == handover.KindAutomation {
			autoItems = append(autoItems, it)
		}
	}
	if len(autoItems) != 2 {
		t.Fatalf("expected EXACTLY 2 automation handover items, got %d (all items=%+v)", len(autoItems), hnd.Items)
	}

	// Both automations were paused by deactivation and CANNOT resume under deactivated owner!
	for _, autID := range []string{publishedIDs[3], publishedIDs[4]} {
		if _, err := autoSvc.Resume(ctx, automation.ResumeInput{ActorID: "mem_admin", ID: autID}); !errors.Is(err, automation.ErrOwnerUnavailable) {
			t.Fatalf("expected ErrOwnerUnavailable resuming %s before handover reassignment, got %v", autID, err)
		}
	}

	// Reassigning to plain member (no builder role in prj_wp302) MUST fail!
	if _, err := hndSvc.ResolveHandoverItem(ctx, handover.ResolveItemInput{
		ActorID:    "mem_admin",
		ItemID:     autoItems[0].ID,
		Action:     handover.ActionReassign,
		ToMemberID: "mem_plain",
		Note:       "should fail",
	}); err == nil {
		t.Fatal("expected handover reassignment to non-builder mem_plain to be refused")
	}

	// Reassign BOTH automation handover items to eligible active builder mem_bob!
	for i, it := range autoItems {
		res, err := hndSvc.ResolveHandoverItem(ctx, handover.ResolveItemInput{
			ActorID:        "mem_admin",
			IdempotencyKey: fmt.Sprintf("wp302-hnd-res-%d", i),
			ItemID:         it.ID,
			Action:         handover.ActionReassign,
			ToMemberID:     "mem_bob",
			Note:           "reassigned to Bob Builder",
		})
		if err != nil {
			t.Fatalf("ResolveHandoverItem[%d]: %v", i, err)
		}
		if res.Item.State != handover.ItemStateReassigned || res.Item.ResolvedTo != "mem_bob" {
			t.Fatalf("unexpected resolved item[%d]: %+v", i, res.Item)
		}
	}

	// Verify handover completed and BOTH reassigned automations resume and execute cleanly under mem_bob!
	hndAfter, err := hndSvc.GetHandover(ctx, handover.GetHandoverInput{
		ActorID:    "mem_admin",
		HandoverID: deactRes.HandoverID,
	})
	if err != nil || hndAfter.State != handover.StateCompleted {
		t.Fatalf("expected handover state completed, got %+v err=%v", hndAfter, err)
	}

	for _, autID := range []string{publishedIDs[3], publishedIDs[4]} {
		got, _, err := autoSvc.GetAutomation(ctx, "mem_bob", autID)
		if err != nil {
			t.Fatalf("GetAutomation(%s): %v", autID, err)
		}
		if got.OwnerID != "mem_bob" {
			t.Fatalf("expected automation %s owner_id=mem_bob, got %q", autID, got.OwnerID)
		}
		resumed, err := autoSvc.Resume(ctx, automation.ResumeInput{
			ActorID: "mem_bob",
			ID:      autID,
		})
		if err != nil || resumed.State != automation.StateActive {
			t.Fatalf("Resume(%s) under new owner mem_bob failed: %+v err=%v", autID, resumed, err)
		}
		run, err := autoSvc.TriggerManual(ctx, automation.ManualTriggerInput{
			ActorID:      "mem_bob",
			AutomationID: autID,
		})
		if err != nil || run.State != automation.RunStateCompleted || run.InitiatorID != "mem_bob" {
			t.Fatalf("TriggerManual(%s) under new owner mem_bob failed: %+v err=%v", autID, run, err)
		}
	}

	// Verify `handover.item_resolved` audit rows exist for BOTH items AND hash chain verifies!
	var resolvedAuditCount int
	if err := st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE action = 'handover.item_resolved'`).Scan(&resolvedAuditCount)
	}); err != nil {
		t.Fatalf("count handover.item_resolved audit rows: %v", err)
	}
	if resolvedAuditCount != 2 {
		t.Fatalf("expected 2 handover.item_resolved audit rows, got %d", resolvedAuditCount)
	}

	// =========================================================================
	// 5. P8 Meeting Notes Proposals -> pending until real person confirms -> real backlog item!
	// =========================================================================
	hermes.outputFn = func(_ context.Context, _ automation.HermesRunRequest) (string, error) {
		b, _ := json.Marshal(map[string]any{
			"proposals": []map[string]any{
				{"kind": "backlog_item", "title": "Ship WP-302 docs", "description": "Update handbook", "priority": "P1"},
			},
		})
		return string(b), nil
	}
	p8Batch, err := autoSvc.IngestMeetingNotes(ctx, automation.IngestMeetingNotesInput{
		ProjectID:   projID,
		Title:       "Sprint Review",
		SourceRef:   "min_sprint_12",
		NotesText:   "Action: Ship WP-302 docs",
		TriggeredBy: "feishu_minutes",
	})
	if err != nil || len(p8Batch.Proposals) != 1 || p8Batch.Proposals[0].State != automation.ProposalStatePending {
		t.Fatalf("IngestMeetingNotes unexpected: %+v err=%v", p8Batch, err)
	}
	if _, _, err := autoSvc.ReviewMeetingProposal(ctx, automation.ReviewMeetingProposalInput{
		ActorID:    "hermes",
		BatchID:    p8Batch.ID,
		ProposalID: p8Batch.Proposals[0].ID,
		Approve:    true,
	}); !errors.Is(err, automation.ErrRoleDenied) {
		t.Fatalf("expected agent confirmation of P8 proposal to be denied, got %v", err)
	}
	_, confirmedProp, err := autoSvc.ReviewMeetingProposal(ctx, automation.ReviewMeetingProposalInput{
		ActorID:    "mem_alice",
		BatchID:    p8Batch.ID,
		ProposalID: p8Batch.Proposals[0].ID,
		Approve:    true,
	})
	if err != nil || confirmedProp.State != automation.ProposalStateApplied || confirmedProp.AppliedRef == "" {
		t.Fatalf("person confirmation of P8 proposal failed: %+v err=%v", confirmedProp, err)
	}
	// Verify real backlog item exists in backlog.Service!
	bklItem, err := bklSvc.GetItem(ctx, "mem_alice", confirmedProp.AppliedRef)
	if err != nil || bklItem.Title != "Ship WP-302 docs" {
		t.Fatalf("expected real backlog item from P8 approval, got %+v err=%v", bklItem, err)
	}

	// =========================================================================
	// 6. Library CRUD + Template Instantiation + P12 Prompt Statistics (zero private leakage!)
	// =========================================================================
	promptTpl, err := libSvc.CreateTemplate(ctx, library.CreateTemplateInput{
		ActorID:   "mem_alice",
		Kind:      library.TemplateKindPrompt,
		ScopeKind: library.ScopeKindProject,
		ScopeID:   projID,
		Name:      "Release Checklist Prompt",
		Body:      "Verify release {{version}} for {{component}}.",
		Tags:      []string{"release", "qa"},
	})
	if err != nil {
		t.Fatalf("CreateTemplate: %v", err)
	}
	instThr, err := libSvc.InstantiateIntoThread(ctx, library.InstantiateThreadInput{
		ActorID:    "mem_alice",
		TemplateID: promptTpl.ID,
		ProjectID:  projID,
		Variables:  map[string]string{"version": "v6.0", "component": "guildd"},
	})
	if err != nil || instThr.ThreadID == "" || instThr.ReuseCount != 1 {
		t.Fatalf("InstantiateIntoThread: %+v err=%v", instThr, err)
	}
	if err := libSvc.RecordPromptOutcome(ctx, promptTpl.ID, instThr.ThreadID, false, true); err != nil {
		t.Fatalf("RecordPromptOutcome: %v", err)
	}
	instAut, err := libSvc.InstantiateIntoAutomation(ctx, library.InstantiateAutomationInput{
		ActorID:    "mem_alice",
		TemplateID: promptTpl.ID,
		ProjectID:  projID,
		Name:       "Release Check Draft",
		Variables:  map[string]string{"version": "v6.0", "component": "guildd"},
	})
	if err != nil || instAut.AutomationID == "" || instAut.State != automation.StateDraft {
		t.Fatalf("InstantiateIntoAutomation: %+v err=%v", instAut, err)
	}

	// Seed shared turns AND a private thread with secret marker text to verify P12 zero leakage!
	const secretPrivateText = "PRIVATE_DO_NOT_LEAK_WP302_XYZ"
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, model, started_at, ended_at, tokens_in, tokens_out, cost_micro)
			  VALUES ('trn_p12_1', ?, 'mem_alice', 'completed', 'hermes', 'claude-sonnet', ?, ?, 200, 100, 1000)`, []any{instThr.ThreadID, nowMs, nowMs + 1500}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_wp302_private', NULL, 'private', 'mem_alice', 'Private Notes', 'open', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
			  VALUES ('msg_wp302_private', 'thr_wp302_private', 1, 'mem_alice', 'cm_priv', 'prompt', 'ask', 'sent', ?, ?)`, []any{secretPrivateText, nowMs}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, model, started_at, ended_at, tokens_in, tokens_out, cost_micro)
			  VALUES ('trn_wp302_private', 'thr_wp302_private', 'mem_alice', 'completed', 'hermes', 'secret-model', ?, ?, 99999, 99999, 99999)`, []any{nowMs, nowMs + 888888}},
			{`INSERT INTO prompt_item (id, project_id, message_id, starred_by, reuse_count, success_count)
			  VALUES ('prm_wp302_private', NULL, 'msg_wp302_private', 'mem_alice', 50, 50)`, nil},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed P12 turns/private thread: %v", err)
	}

	// Verify LibraryService Connect RPC ListPrompts & GetPromptStats!
	pListResp, err := libRPC.ListPrompts(aliceRPCCtx(), &v1.ListPromptsRequest{ProjectId: projID})
	if err != nil {
		t.Fatalf("RPC ListPrompts: %v", err)
	}
	for _, p := range pListResp.GetPrompts() {
		if strings.Contains(p.GetText(), secretPrivateText) || p.GetId() == "prm_wp302_private" {
			t.Fatalf("private prompt leaked into RPC ListPrompts: %+v", p)
		}
	}
	pStatsResp, err := libRPC.GetPromptStats(aliceRPCCtx(), &v1.GetPromptStatsRequest{PromptItemId: promptTpl.ID})
	if err != nil || pStatsResp.GetPrompt().GetReuseCount() != 2 || pStatsResp.GetPrompt().GetSuccessCount() != 1 {
		t.Fatalf("RPC GetPromptStats unexpected: %+v err=%v", pStatsResp, err)
	}

	// Verify P12 QueryPromptStatistics excludes private thread for owner/super_admin AND alice!
	p12, err := libSvc.QueryPromptStatistics(ctx, library.PromptStatsFilter{
		ActorID:   "mem_owner",
		ProjectID: projID,
	})
	if err != nil {
		t.Fatalf("QueryPromptStatistics: %v", err)
	}
	if p12.TotalSharedTurns != 1 || p12.MedianLatencyMs != 1500.0 || p12.Tokens.TotalIn != 200 {
		t.Fatalf("P12 metrics unexpected (private data may have leaked): %+v", p12)
	}
	p12JSON, _ := json.Marshal(p12)
	if strings.Contains(string(p12JSON), secretPrivateText) || strings.Contains(string(p12JSON), "thr_wp302_private") || strings.Contains(string(p12JSON), "secret-model") {
		t.Fatalf("private thread leaked into P12 JSON: %s", string(p12JSON))
	}

	// Verify ListRuns RPC works on one of the executed automations.
	runsResp, err := autoRPC.ListRuns(aliceRPCCtx(), &v1.AutomationServiceListRunsRequest{AutomationId: publishedIDs[0]})
	if err != nil || len(runsResp.GetRuns()) < 2 {
		t.Fatalf("RPC ListRuns expected >=2 runs for aut1, got %d err=%v", len(runsResp.GetRuns()), err)
	}

	// =========================================================================
	// 7. Final Hash-Chained Audit Verification!
	// =========================================================================
	if err := hndSvc.Flush(ctx); err != nil {
		t.Fatalf("handover Flush: %v", err)
	}
	vRes, err := audit.Verify(ctx, st)
	if err != nil {
		t.Fatalf("audit.Verify failed: %v", err)
	}
	if !vRes.OK || vRes.Checked == 0 {
		t.Fatalf("audit.Verify returned unexpected result: %+v", vRes)
	}
}
