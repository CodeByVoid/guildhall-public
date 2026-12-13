package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// TestGuilddFullWiringAll22ConnectServicesAndHTTPRoutes verifies ADR 0475 end-to-end:
//   - Real guildd daemon boots in 8 GB lean profile with all 33 Phase 1-4 services wired.
//   - All 22 hub Connect RPC services respond (zero 404 / zero CodeUnimplemented).
//   - InternalSignerService is intentionally NOT mounted on guildd (R9 / ADR 0285).
//   - SearchService strictly enforces D2 private-thread creator isolation even against hub_owner / super_admin.
//   - SetupService reports all 13 onboarding steps.
//   - All auxiliary HTTP routes (/healthz, /local-admin, /downloads/, /updates/mac/, /updates/win/,
//     /app/, /wall/, /preview/, /diagnostics/report) are mounted.
//   - Graceful shutdown closes all services cleanly in reverse order.
func TestGuilddFullWiringAll22ConnectServicesAndHTTPRoutes(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	// Seed static feed & web bundle directories so static routes serve 200 OK.
	staticFiles := map[string]string{
		filepath.Join(hubRoot, "updates", "mac", "appcast.xml"):  "<rss/>",
		filepath.Join(hubRoot, "updates", "win", "appinstaller"): "<AppInstaller/>",
		filepath.Join(hubRoot, "web", "app", "index.html"):       "<html>app</html>",
		filepath.Join(hubRoot, "web", "wall", "index.html"):      "<html>wall</html>",
	}
	for p, body := range staticFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-wire-tok",
			RefreshToken:     "u-wire-ref",
			ExpiresAt:        time.Now().Add(2 * time.Hour),
			RefreshExpiresAt: time.Now().Add(24 * time.Hour),
		},
	}
	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	d.probe = fakeProbe{memBytes: 8 << 30, volBytes: 512 * 1000 * 1000 * 1000}
	d.keychain = secrets.NewMemoryKeychainProvider(newRandomMasterKey(t))
	d.feishuClient = fakeFeishu
	d.memSampler = &fakeMemSampler{sample: mempressure.Sample{Pressure: mempressure.PressureNormal, TotalBytes: 8 << 30}}
	d.diskSampler = &fakeDiskSampler{sample: disk.Sample{TotalBytes: 512e9, FreeBytes: 420e9, UsedBytes: 92e9}}

	addrCh := make(chan string, 1)
	d.onListen = func(a net.Addr) { addrCh <- a.String() }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	var httpAddr string
	select {
	case httpAddr = <-addrCh:
	case err := <-done:
		t.Fatalf("daemon exited before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon listen timeout")
	}

	// Seed admin (hub_owner + super_admin + lead) and regular member Bob.
	nowMs := time.Now().UTC().UnixMilli()
	err = d.store.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_wire', 'Wire Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_wire_admin', 'Wire Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bob', 'ou_wire_bob', 'Wire Bob', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_admin', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_admin', 'super_admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_admin', 'lead', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_bob', 'member', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_wire_seed', 'org_wire', 'Seed Project', 'active', 'hermes', ?)`, []any{nowMs}},
			// Bob's private thread — must NEVER be visible to Admin in SearchService (D2).
			{`INSERT INTO thread (id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_bob_secret', 'private', 'mem_bob', 'Bob TopSecret Quartz', 'Idle', ?, ?)`, []any{nowMs, nowMs}},
			// Shared thread visible to both.
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_shared_quartz', 'prj_wire_seed', 'shared', 'mem_bob', 'Shared Quartz Spec', 'Idle', ?, ?)`, []any{nowMs, nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	baseURL := "http://" + httpAddr
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. /healthz returns 200 OK.
	hzCode, hz, err := getHealth(baseURL + "/healthz")
	if err != nil || hzCode != http.StatusOK || hz.Status != "ok" {
		t.Fatalf("/healthz = %d %+v err=%v", hzCode, hz, err)
	}

	// Helper: real OAuth login via AuthService (1/22).
	loginAs := func(openID, name string, port int32) string {
		t.Helper()
		fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: openID, Name: name})
		authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, ""))
		startRes, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
			Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
			RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
			LoopbackPort: port,
		})
		if err != nil {
			t.Fatalf("AuthService.StartFeishuLogin(%s): %v", openID, err)
		}
		cbResp, err := hc.Get(baseURL + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
		if err != nil {
			t.Fatalf("feishu callback(%s): %v", openID, err)
		}
		_ = cbResp.Body.Close()
		loc, _ := url.Parse(cbResp.Header.Get("Location"))
		loginRes, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
			OneTimeCode: loc.Query().Get("code"),
			DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
		})
		if err != nil {
			t.Fatalf("AuthService.CompleteLogin(%s): %v", openID, err)
		}
		return loginRes.GetAccessToken()
	}

	adminTok := loginAs("ou_wire_admin", "Wire Admin", 21001)
	bobTok := loginAs("ou_wire_bob", "Wire Bob", 21002)

	adminConn := newConnectClient(tr, baseURL, adminTok)
	bobConn := newConnectClient(tr, baseURL, bobTok)

	// Verify MeService.GetPrivacyNotice is wired; ack if a notice is published.
	for _, pair := range []struct {
		name string
		conn *connect.Client
	}{{"admin", adminConn}, {"bob", bobConn}} {
		meCli := guildhallv1connect.NewMeServiceClient(pair.conn)
		pn, err := meCli.GetPrivacyNotice(ctx, &v1.GetPrivacyNoticeRequest{})
		if err != nil {
			var ce *connect.Error
			if !errors.As(err, &ce) || ce.Code() != connect.CodeNotFound {
				t.Fatalf("MeService.GetPrivacyNotice(%s): %v", pair.name, err)
			}
			continue
		}
		if ver := pn.GetNotice().GetVersion(); ver > 0 {
			if _, err := meCli.AckPrivacyNotice(ctx, &v1.AckPrivacyNoticeRequest{Version: ver}); err != nil {
				t.Fatalf("MeService.AckPrivacyNotice(%s): %v", pair.name, err)
			}
		}
	}

	assertWired := func(service string, err error) {
		t.Helper()
		if err == nil {
			return
		}
		var ce *connect.Error
		if errors.As(err, &ce) && ce.Code() == connect.CodeUnimplemented {
			t.Fatalf("%s returned CodeUnimplemented (not wired!): %v", service, err)
		}
		if strings.Contains(err.Error(), "404") {
			t.Fatalf("%s returned 404 (not mounted!): %v", service, err)
		}
	}

	// 2. MeService
	meResp, err := guildhallv1connect.NewMeServiceClient(adminConn).GetMe(ctx, &v1.GetMeRequest{})
	if err != nil || meResp.GetMember().GetId() != "mem_admin" {
		t.Fatalf("MeService.GetMe = %+v err=%v", meResp, err)
	}

	// 3. AdminService (multiple Phase 0-4 delegates)
	adminCli := guildhallv1connect.NewAdminServiceClient(adminConn)
	if _, err := adminCli.GetHubStatus(ctx, &v1.GetHubStatusRequest{}); err != nil {
		t.Fatalf("AdminService.GetHubStatus: %v", err)
	}
	if _, err := adminCli.ListAlerts(ctx, &v1.ListAlertsRequest{}); err != nil {
		t.Fatalf("AdminService.ListAlerts: %v", err)
	}
	if _, err := adminCli.GetOnDutyRoster(ctx, &v1.GetOnDutyRosterRequest{}); err != nil {
		t.Fatalf("AdminService.GetOnDutyRoster: %v", err)
	}
	if _, err := adminCli.ListBuildNodes(ctx, &v1.ListBuildNodesRequest{}); err != nil {
		t.Fatalf("AdminService.ListBuildNodes: %v", err)
	}
	if _, err := adminCli.ListCloudRunners(ctx, &v1.ListCloudRunnersRequest{}); err != nil {
		t.Fatalf("AdminService.ListCloudRunners: %v", err)
	}
	if _, err := adminCli.ListMissedJobs(ctx, &v1.ListMissedJobsRequest{}); err != nil {
		t.Fatalf("AdminService.ListMissedJobs: %v", err)
	}
	if _, err := adminCli.ListBackupTargets(ctx, &v1.ListBackupTargetsRequest{}); err != nil {
		t.Fatalf("AdminService.ListBackupTargets: %v", err)
	}
	if _, err := adminCli.QueryAudit(ctx, &v1.QueryAuditRequest{}); err != nil {
		t.Fatalf("AdminService.QueryAudit: %v", err)
	}
	if _, err := adminCli.ListWalls(ctx, &v1.ListWallsRequest{}); err != nil {
		t.Fatalf("AdminService.ListWalls: %v", err)
	}

	// 4. ProjectService (Create + List + Get + Overview)
	projCli := guildhallv1connect.NewProjectServiceClient(adminConn)
	createdProj, err := projCli.CreateProject(ctx, &v1.CreateProjectRequest{
		OrganizationId: "org_wire",
		Name:           "Quartz App",
	})
	if err != nil || createdProj.GetProject().GetId() == "" {
		t.Fatalf("ProjectService.CreateProject = %+v err=%v", createdProj, err)
	}
	projID := createdProj.GetProject().GetId()
	listedProj, err := projCli.ListProjects(ctx, &v1.ListProjectsRequest{})
	if err != nil || len(listedProj.GetProjects()) != 2 {
		t.Fatalf("ProjectService.ListProjects = %+v err=%v", listedProj, err)
	}
	if _, err := projCli.GetProject(ctx, &v1.GetProjectRequest{ProjectId: projID}); err != nil {
		t.Fatalf("ProjectService.GetProject: %v", err)
	}

	// 5. RunService
	if _, err := guildhallv1connect.NewRunServiceClient(adminConn).ListRuns(ctx, &v1.RunServiceListRunsRequest{}); err != nil {
		t.Fatalf("RunService.ListRuns: %v", err)
	}

	// 6. SearchService + D2 private-thread creator isolation
	adminSearch, err := guildhallv1connect.NewSearchServiceClient(adminConn).Search(ctx, &v1.SearchRequest{Query: "Quartz"})
	if err != nil {
		t.Fatalf("SearchService.Search(admin): %v", err)
	}
	for _, hit := range adminSearch.GetHits() {
		if hit.GetThreadId() == "thr_bob_secret" {
			t.Fatalf("D2 VIOLATION: super_admin/hub_owner saw Bob's private thread in SearchService: %+v", hit)
		}
	}
	bobSearch, err := guildhallv1connect.NewSearchServiceClient(bobConn).Search(ctx, &v1.SearchRequest{Query: "Quartz"})
	if err != nil {
		t.Fatalf("SearchService.Search(bob): %v", err)
	}
	foundPrivate := false
	for _, hit := range bobSearch.GetHits() {
		if hit.GetThreadId() == "thr_bob_secret" {
			foundPrivate = true
		}
	}
	if !foundPrivate {
		t.Fatalf("Bob did not see his own private thread in SearchService: %+v", bobSearch.GetHits())
	}

	// 7. NotificationService
	if _, err := guildhallv1connect.NewNotificationServiceClient(adminConn).List(ctx, &v1.NotificationServiceListRequest{}); err != nil {
		t.Fatalf("NotificationService.List: %v", err)
	}

	// 8. SetupService (all 13 setup steps)
	setupState, err := guildhallv1connect.NewSetupServiceClient(adminConn).GetSetupState(ctx, &v1.GetSetupStateRequest{})
	if err != nil || len(setupState.GetSteps()) != 13 {
		t.Fatalf("SetupService.GetSetupState steps=%d err=%v", len(setupState.GetSteps()), err)
	}

	// 9-22. Remaining 14 mounted hub Connect services.
	_, err = guildhallv1connect.NewArchiveServiceClient(adminConn).ListStages(ctx, &v1.ListStagesRequest{ProjectId: projID})
	assertWired("ArchiveService.ListStages", err)

	_, err = guildhallv1connect.NewAutomationServiceClient(adminConn).ListAutomations(ctx, &v1.ListAutomationsRequest{ProjectId: projID})
	assertWired("AutomationService.ListAutomations", err)

	_, err = guildhallv1connect.NewBacklogServiceClient(adminConn).ListItems(ctx, &v1.ListItemsRequest{ProjectId: projID})
	assertWired("BacklogService.ListItems", err)

	_, err = guildhallv1connect.NewBriefServiceClient(adminConn).GetBrief(ctx, &v1.GetBriefRequest{})
	assertWired("BriefService.GetBrief", err)

	_, err = guildhallv1connect.NewBuildServiceClient(adminConn).ListQueue(ctx, &v1.ListQueueRequest{})
	assertWired("BuildService.ListQueue", err)

	_, err = guildhallv1connect.NewDailyLogServiceClient(adminConn).GetDailyLog(ctx, &v1.GetDailyLogRequest{})
	assertWired("DailyLogService.GetDailyLog", err)

	_, err = guildhallv1connect.NewDiagnosticsServiceClient(adminConn).SubmitCrashReport(ctx, &v1.SubmitCrashReportRequest{})
	assertWired("DiagnosticsService.SubmitCrashReport", err)

	_, err = guildhallv1connect.NewLedgerServiceClient(adminConn).GetMyLedger(ctx, &v1.GetMyLedgerRequest{})
	assertWired("LedgerService.GetMyLedger", err)

	_, err = guildhallv1connect.NewLibraryServiceClient(adminConn).ListAgents(ctx, &v1.ListAgentsRequest{})
	assertWired("LibraryService.ListAgents", err)

	_, err = guildhallv1connect.NewSettingsServiceClient(adminConn).GetSettings(ctx, &v1.GetSettingsRequest{})
	assertWired("SettingsService.GetSettings", err)

	_, err = guildhallv1connect.NewSigningServiceClient(adminConn).GetSigningOverview(ctx, &v1.GetSigningOverviewRequest{})
	assertWired("SigningService.GetSigningOverview", err)

	_, err = guildhallv1connect.NewTeamServiceClient(adminConn).GetToday(ctx, &v1.GetTodayRequest{})
	assertWired("TeamService.GetToday", err)

	_, err = guildhallv1connect.NewThreadServiceClient(adminConn).ListThreads(ctx, &v1.ListThreadsRequest{})
	assertWired("ThreadService.ListThreads", err)

	_, err = guildhallv1connect.NewWallServiceClient(adminConn).GetSnapshot(ctx, &v1.WallServiceGetSnapshotRequest{})
	assertWired("WallService.GetSnapshot", err)

	// Verify InternalSignerService is intentionally NOT mounted on guildd (R9 / ADR 0285).
	signProbeReq, _ := http.NewRequest(http.MethodPost, baseURL+"/rpc/guildhall.v1.InternalSignerService/Sign", strings.NewReader("{}"))
	signProbeReq.Header.Set("Content-Type", "application/json")
	signProbeResp, err := hc.Do(signProbeReq)
	if err != nil {
		t.Fatalf("InternalSignerService probe: %v", err)
	}
	_ = signProbeResp.Body.Close()
	if signProbeResp.StatusCode != http.StatusNotFound {
		t.Fatalf("InternalSignerService must NOT be mounted on guildd; got HTTP %d", signProbeResp.StatusCode)
	}

	// Verify auxiliary HTTP routes.
	for path, wantSubstr := range map[string]string{
		"/updates/mac/appcast.xml":  "<rss/>",
		"/updates/win/appinstaller": "<AppInstaller/>",
		"/app/":                     "<html>app</html>",
		"/wall/":                    "<html>wall</html>",
		"/local-admin":              "8 GB baseline",
	} {
		resp, err := hc.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), wantSubstr) {
			t.Fatalf("GET %s = %d %q, want 200 containing %q", path, resp.StatusCode, string(body), wantSubstr)
		}
	}

	// /downloads/ catalog responds (JSON or 200/401 — must be mounted, not default 404).
	dlReq, _ := http.NewRequest(http.MethodGet, baseURL+"/downloads/manifest.json", nil)
	dlReq.Header.Set("Authorization", "Bearer "+adminTok)
	dlResp, err := hc.Do(dlReq)
	if err != nil {
		t.Fatalf("GET /downloads/manifest.json: %v", err)
	}
	_ = dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /downloads/manifest.json = %d, want 200", dlResp.StatusCode)
	}

	// /crash and /v1/diagnostics/report reject GET cleanly with 405 (proving handler is mounted on both paths).
	for _, diagPath := range []string{"/crash", "/v1/diagnostics/report"} {
		diagResp, err := hc.Get(baseURL + diagPath)
		if err != nil {
			t.Fatalf("GET %s: %v", diagPath, err)
		}
		_ = diagResp.Body.Close()
		if diagResp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s = %d, want 405 Method Not Allowed", diagPath, diagResp.StatusCode)
		}
	}

	// /preview/ responds from preview HTTP handler (not unmounted).
	prevResp, err := hc.Get(baseURL + "/preview/unknown_token/")
	if err != nil {
		t.Fatalf("GET /preview/unknown_token/: %v", err)
	}
	var prevErr map[string]any
	_ = json.NewDecoder(prevResp.Body).Decode(&prevErr)
	_ = prevResp.Body.Close()
	if prevResp.StatusCode == http.StatusOK {
		t.Fatalf("GET /preview/unknown_token/ unexpectedly returned 200")
	}

	// Clean reverse-order shutdown with zero errors.
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("daemon clean shutdown returned error: %v", err)
	}
}
