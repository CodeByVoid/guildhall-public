package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// TestP1_8_ProjectOptimisticConcurrency verifies persistent project.version (migration 0004),
// transactional compare-and-swap on expected_version, strict single-winner concurrent updates,
// and aborted/version_conflict carrying the current Project entity on stale writes.
func TestP1_8_ProjectOptimisticConcurrency(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-prj-tok",
			RefreshToken:     "u-prj-ref",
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
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("daemon shutdown: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon shutdown timeout")
		}
	}()

	var httpAddr string
	select {
	case httpAddr = <-addrCh:
	case err := <-done:
		t.Fatalf("daemon exited before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("daemon listen timeout")
	}

	nowMs := time.Now().UTC().UnixMilli()
	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_cas', 'CAS Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_lead', 'ou_cas_lead', 'CAS Lead', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_lead', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_lead', 'super_admin', 'all', 'test', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_lead', 'lead', 'all', 'test', ?)`, []any{nowMs}},
			// Row inserted without specifying version relies on DEFAULT 1 from 0004_project_version.sql.
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_cas', 'org_cas', 'Initial Name', 'active', 'hermes', ?)`, []any{nowMs}},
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

	baseURL := "http://" + httpAddr
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	hc := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: "ou_cas_lead", Name: "CAS Lead"})
	authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, ""))
	startRes, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
		Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
		RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
		LoopbackPort: 21201,
	})
	if err != nil {
		t.Fatalf("StartFeishuLogin: %v", err)
	}
	cbResp, err := hc.Get(baseURL + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	_ = cbResp.Body.Close()
	loc, _ := url.Parse(cbResp.Header.Get("Location"))
	loginRes, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
		OneTimeCode: loc.Query().Get("code"),
		DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
	})
	if err != nil {
		t.Fatalf("CompleteLogin: %v", err)
	}
	leadConn := newConnectClient(tr, baseURL, loginRes.GetAccessToken())
	prjCli := guildhallv1connect.NewProjectServiceClient(leadConn)

	// 1. Initial read returns persisted version = 1.
	got1, err := prjCli.GetProject(ctx, &v1.GetProjectRequest{ProjectId: "prj_cas"})
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if got1.GetProject().GetVersion() != 1 {
		t.Fatalf("initial version = %d, want 1", got1.GetProject().GetVersion())
	}

	// Missing expected_version (0) is rejected.
	zeroName := "Zero Version"
	if _, err := prjCli.UpdateProject(ctx, &v1.UpdateProjectRequest{
		IdempotencyKey:  "cas-zero",
		ProjectId:       "prj_cas",
		ExpectedVersion: 0,
		Name:            &zeroName,
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected_version=0 code = %v, want invalid_argument (err=%v)", connect.CodeOf(err), err)
	}

	// 2. First edit at version 1 advances persisted version to 2.
	firstName := "First Edit"
	upd1, err := prjCli.UpdateProject(ctx, &v1.UpdateProjectRequest{
		IdempotencyKey:  "cas-first",
		ProjectId:       "prj_cas",
		ExpectedVersion: 1,
		Name:            &firstName,
	})
	if err != nil {
		t.Fatalf("first UpdateProject: %v", err)
	}
	if upd1.GetProject().GetVersion() != 2 || upd1.GetProject().GetName() != firstName {
		t.Fatalf("first update = %+v, want version=2 name=%q", upd1.GetProject(), firstName)
	}

	// Verify ListProjects and GetProject both read persisted version = 2.
	listResp, err := prjCli.ListProjects(ctx, &v1.ListProjectsRequest{})
	if err != nil || len(listResp.GetProjects()) != 1 || listResp.GetProjects()[0].GetVersion() != 2 {
		t.Fatalf("ListProjects = (%+v, %v), want single project at version 2", listResp, err)
	}

	// 3. Stale write at version 1 MUST fail with aborted/version_conflict and return current version 2 entity.
	staleName := "Stale Edit"
	_, err = prjCli.UpdateProject(ctx, &v1.UpdateProjectRequest{
		IdempotencyKey:  "cas-stale",
		ProjectId:       "prj_cas",
		ExpectedVersion: 1,
		Name:            &staleName,
	})
	if err == nil {
		t.Fatal("stale UpdateProject unexpectedly succeeded")
	}
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale write code = %v, want aborted (err=%v)", connect.CodeOf(err), err)
	}
	det, ok := api.ExtractErrorDetail(err)
	if !ok || det.GetReason() != api.ReasonVersionConflict {
		t.Fatalf("stale write detail = (%v, %v), want reason=%q", det, ok, api.ReasonVersionConflict)
	}
	if len(det.GetCurrentEntity()) == 0 {
		t.Fatal("stale write ErrorDetail missing current_entity")
	}
	var curEnt v1.Project
	if uerr := proto.Unmarshal(det.GetCurrentEntity(), &curEnt); uerr != nil {
		t.Fatalf("unmarshal current_entity: %v", uerr)
	}
	if curEnt.GetVersion() != 2 || curEnt.GetName() != firstName {
		t.Fatalf("current_entity = %+v, want version=2 name=%q", &curEnt, firstName)
	}

	// 4. Concurrent race: two writers both send expected_version=2 at the exact same time;
	//    strictly ONE succeeds (version 3) and strictly ONE fails with aborted/version_conflict!
	type raceResult struct {
		name string
		resp *v1.UpdateProjectResponse
		err  error
	}
	ready := make(chan struct{})
	results := make([]raceResult, 2)
	var wg sync.WaitGroup
	writers := []struct {
		idem string
		name string
	}{
		{"cas-race-a", "Concurrent Winner A"},
		{"cas-race-b", "Concurrent Winner B"},
	}
	for i, w := range writers {
		wg.Add(1)
		go func(idx int, idem, newName string) {
			defer wg.Done()
			<-ready
			n := newName
			r, e := prjCli.UpdateProject(ctx, &v1.UpdateProjectRequest{
				IdempotencyKey:  idem,
				ProjectId:       "prj_cas",
				ExpectedVersion: 2,
				Name:            &n,
			})
			results[idx] = raceResult{name: newName, resp: r, err: e}
		}(i, w.idem, w.name)
	}
	close(ready)
	wg.Wait()

	var successes, conflicts int
	var winnerName string
	for _, r := range results {
		if r.err == nil {
			successes++
			winnerName = r.resp.GetProject().GetName()
			if r.resp.GetProject().GetVersion() != 3 {
				t.Fatalf("winning concurrent write version = %d, want 3", r.resp.GetProject().GetVersion())
			}
		} else {
			if connect.CodeOf(r.err) != connect.CodeAborted {
				t.Fatalf("losing concurrent write code = %v, want aborted (err=%v)", connect.CodeOf(r.err), r.err)
			}
			d2, ok := api.ExtractErrorDetail(r.err)
			if !ok || d2.GetReason() != api.ReasonVersionConflict {
				t.Fatalf("losing concurrent write detail = (%v, %v), want version_conflict", d2, ok)
			}
			conflicts++
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent same-version updates: successes=%d conflicts=%d, want 1 and 1", successes, conflicts)
	}

	afterRace, err := prjCli.GetProject(ctx, &v1.GetProjectRequest{ProjectId: "prj_cas"})
	if err != nil {
		t.Fatalf("GetProject after race: %v", err)
	}
	if afterRace.GetProject().GetVersion() != 3 || afterRace.GetProject().GetName() != winnerName {
		t.Fatalf("persisted state after race = %+v, want version=3 name=%q", afterRace.GetProject(), winnerName)
	}
}
