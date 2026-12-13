package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/url"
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
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
)

// TestP1_9_RunServiceFilterBeforePageCursorAndRealSteps verifies RunService against a live guildd:
//  1. Older failed runs are NEVER shadowed by newer completed runs when filtering with small page_size.
//  2. All contract filters (kind, project_id, member_id, state, backend, model, time) apply in SQL
//     BEFORE pagination.
//  3. Stable ordering (started_at DESC, id DESC) + keyset cursor next_page_token traverses every
//     row with zero duplicates or drops, even across identical timestamps.
//  4. D2 private-thread isolation hides private-thread runs from non-creators (even super_admin).
//  5. GetRunSteps returns real persisted steps for turn runs (plan + tool + build_job + text),
//     automation runs (persisted JSON envelope steps), and report runs (persisted report body).
func TestP1_9_RunServiceFilterBeforePageCursorAndRealSteps(t *testing.T) {
	hubRoot := t.TempDir()
	cfgPath := writeWiringConfig(t, hubRoot, "lean")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	fakeFeishu := &switchableFeishuClient{
		tok: identity.FeishuUserToken{
			AccessToken:      "u-run-tok",
			RefreshToken:     "u-run-ref",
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

	baseT := time.Now().UTC().UnixMilli() - 60_000

	// Build real encoded stream event payloads for the turn run's persisted steps.
	planPayload, err := stream.EncodePayload("agent.plan", &v1.AgentPlan{
		TurnId: "trn_steps",
		Steps: []*v1.PlanStep{
			{Title: "Inspect failing unit test", State: "completed"},
			{Title: "Run build queue check", State: "completed"},
		},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	toolStartPayload, err := stream.EncodePayload("agent.tool.started", &v1.AgentTool{
		TurnId:       "trn_steps",
		CallId:       "call_grep_1",
		Tool:         "rg",
		Title:        "Search repository for handler",
		InputSummary: "pattern=ListRuns",
		State:        "running",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	toolEndPayload, err := stream.EncodePayload("agent.tool.ended", &v1.AgentTool{
		TurnId:        "trn_steps",
		CallId:        "call_grep_1",
		Tool:          "rg",
		Title:         "Search repository for handler",
		OutputSummary: "Matched rpc_runs.go:240",
		State:         "succeeded",
		ExitCode:      proto.Int32(0),
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	textFinalPayload, err := stream.EncodePayload("agent.text.final", &v1.AgentText{
		TurnId: "trn_steps",
		Text:   "Fixed SQL filtering and verified tests pass.",
	}, "")
	if err != nil {
		t.Fatal(err)
	}

	autoEnvelope, _ := json.Marshal(map[string]any{
		"_run_v":           1,
		"project_id":       "prj_alpha",
		"summary":          "Nightly release check passed",
		"total_cost_micro": 4200,
		"steps": []map[string]any{
			{
				"step_id":   "st_plan",
				"step_name": "Generate changelog",
				"kind":      "plan",
				"state":     "completed",
				"output":    "3 commits summarized",
			},
			{
				"step_id":      "st_build",
				"step_name":    "Run macOS test build",
				"kind":         "build",
				"state":        "completed",
				"build_job_id": "job_auto_1",
				"output":       "exit 0",
			},
		},
	})

	if err := d.store.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_r', 'Runs Org', 'company', ?)`, []any{baseT}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_run_admin', 'Run Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bob', 'ou_run_bob', 'Run Bob', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_admin', ?)`, []any{baseT}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_admin', 'super_admin', 'all', 'test', ?)`, []any{baseT}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES ('mem_bob', 'member', 'all', 'test', ?)`, []any{baseT}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_alpha', 'org_r', 'Alpha', 'active', 'hermes', ?)`, []any{baseT}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_beta', 'org_r', 'Beta', 'active', 'codex', ?)`, []any{baseT}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_shared', 'prj_alpha', 'shared', 'mem_admin', 'Shared Thread', 'Idle', ?, ?)`, []any{baseT, baseT}},
			{`INSERT INTO thread (id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_bob_priv', 'private', 'mem_bob', 'Bob Private', 'Idle', ?, ?)`, []any{baseT, baseT}},

			// Turn & events for rich Turn run (`run_turn_1`)
			{`INSERT INTO turn (id, thread_id, initiator_id, cosender_ids, state, backend, profile, model, effort, started_at, ended_at, tokens_in, tokens_out, cost_micro) VALUES ('trn_steps', 'thr_shared', 'mem_admin', '[]', 'Completed', 'claude_code', 'code', 'claude-opus-4', 'high', ?, ?, 1000, 500, 15000)`, []any{baseT + 3000, baseT + 3500}},
			{`INSERT INTO event (topic, seq, type, payload, at) VALUES ('thread:thr_shared', 1, 'agent.plan', ?, ?)`, []any{planPayload, baseT + 3050}},
			{`INSERT INTO event (topic, seq, type, payload, at) VALUES ('thread:thr_shared', 2, 'agent.tool.started', ?, ?)`, []any{toolStartPayload, baseT + 3100}},
			{`INSERT INTO event (topic, seq, type, payload, at) VALUES ('thread:thr_shared', 3, 'agent.tool.ended', ?, ?)`, []any{toolEndPayload, baseT + 3200}},
			{`INSERT INTO event (topic, seq, type, payload, at) VALUES ('thread:thr_shared', 4, 'agent.text.final', ?, ?)`, []any{textFinalPayload, baseT + 3450}},
			{`INSERT INTO build_job (id, kind, project_id, thread_id, turn_id, initiator_id, priority, state, enqueued_at, started_at, ended_at, cmd, timeout_s, summary) VALUES ('job_turn_1', 'light', 'prj_alpha', 'thr_shared', 'trn_steps', 'mem_admin', 'normal', 'succeeded', ?, ?, ?, 'go test ./...', 300, 'all green')`, []any{baseT + 3250, baseT + 3260, baseT + 3400}},

			// Private thread turn belonging to Bob (must NEVER leak to mem_admin!)
			{`INSERT INTO turn (id, thread_id, initiator_id, cosender_ids, state, backend, model, started_at, ended_at) VALUES ('trn_priv', 'thr_bob_priv', 'mem_bob', '[]', 'Completed', 'hermes', 'gpt-5', ?, ?)`, []any{baseT + 9000, baseT + 9100}},
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary) VALUES ('run_priv_bob', 'turn', 'trn_priv', 'mem_bob', 'completed', ?, ?, 'secret private turn')`, []any{baseT + 9000, baseT + 9100}},

			// Automation definition + run (`run_auto_1`)
			{`INSERT INTO automation (id, project_id, owner_id, version, autonomy, definition, state) VALUES ('aut_nightly', 'prj_alpha', 'mem_admin', 1, 'supervised', '{}', 'active')`, nil},

			// Persisted report row for `run_rep_failed`
			{`INSERT INTO report (id, kind, scope, day, state, body, run_id) VALUES ('rep_old_fail', 'morning_brief', 'project:prj_beta', '2026-12-13', 'failed', 'Timeout reaching feed', 'run_1_old_failed')`, nil},

			// 5 visible runs with carefully chosen timestamps (including an EXACT timestamp tie!):
			//   - run_1_old_failed:  started_at = baseT+1000, state = failed (older, shadowed by newer completed runs!)
			//   - run_2_tie_a:       started_at = baseT+2000, state = completed (tie A)
			//   - run_2_tie_b:       started_at = baseT+2000, state = completed (tie B, id > tie A -> comes BEFORE tie A)
			//   - run_3_turn:        started_at = baseT+3000, state = completed (turn run with steps)
			//   - run_4_auto:        started_at = baseT+4000, state = completed (automation run with steps)
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary) VALUES ('run_1_old_failed', 'report', 'rep_old_fail', 'mem_bob', 'failed', ?, ?, 'brief failed')`, []any{baseT + 1000, baseT + 1100}},
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary) VALUES ('run_2_tie_a', 'report', 'rep_tie_a', 'mem_admin', 'completed', ?, ?, 'tie A')`, []any{baseT + 2000, baseT + 2100}},
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary) VALUES ('run_2_tie_b', 'report', 'rep_tie_b', 'mem_admin', 'completed', ?, ?, 'tie B')`, []any{baseT + 2000, baseT + 2100}},
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary) VALUES ('run_3_turn', 'turn', 'trn_steps', 'mem_admin', 'completed', ?, ?, 'turn done')`, []any{baseT + 3000, baseT + 3500}},
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, ended_at, summary) VALUES ('run_4_auto', 'automation', 'aut_nightly', 'mem_admin', 'completed', ?, ?, ?)`, []any{baseT + 4000, baseT + 4500, string(autoEnvelope)}},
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

	loginAs := func(openID, name string, port int32) *connect.Client {
		t.Helper()
		fakeFeishu.SetUser(identity.FeishuUserInfo{OpenID: openID, Name: name})
		authCli := guildhallv1connect.NewAuthServiceClient(newConnectClient(tr, baseURL, ""))
		startRes, err := authCli.StartFeishuLogin(ctx, &v1.StartFeishuLoginRequest{
			Platform:     v1.ClientKind_CLIENT_KIND_MACOS,
			RedirectKind: v1.RedirectKind_REDIRECT_KIND_LOOPBACK,
			LoopbackPort: port,
		})
		if err != nil {
			t.Fatalf("StartFeishuLogin(%s): %v", openID, err)
		}
		cbResp, err := hc.Get(baseURL + "/auth/feishu/callback?state=" + url.QueryEscape(startRes.GetState()) + "&code=c1")
		if err != nil {
			t.Fatalf("callback(%s): %v", openID, err)
		}
		_ = cbResp.Body.Close()
		loc, _ := url.Parse(cbResp.Header.Get("Location"))
		loginRes, err := authCli.CompleteLogin(ctx, &v1.CompleteLoginRequest{
			OneTimeCode: loc.Query().Get("code"),
			DeviceInfo:  &v1.DeviceInfo{ClientKind: v1.ClientKind_CLIENT_KIND_MACOS},
		})
		if err != nil {
			t.Fatalf("CompleteLogin(%s): %v", openID, err)
		}
		return newConnectClient(tr, baseURL, loginRes.GetAccessToken())
	}

	adminRunCli := guildhallv1connect.NewRunServiceClient(loginAs("ou_run_admin", "Run Admin", 21301))
	bobRunCli := guildhallv1connect.NewRunServiceClient(loginAs("ou_run_bob", "Run Bob", 21302))

	// 1. Regression: older `failed` run MUST be returned even with PageSize=1 and 4 newer completed runs!
	failedPage, err := adminRunCli.ListRuns(ctx, &v1.RunServiceListRunsRequest{
		State:    "failed",
		PageSize: 1,
	})
	if err != nil {
		t.Fatalf("ListRuns(state=failed): %v", err)
	}
	if len(failedPage.GetRuns()) != 1 || failedPage.GetRuns()[0].GetId() != "run_1_old_failed" {
		t.Fatalf("ListRuns(state=failed, page_size=1) = %+v, want [run_1_old_failed]", failedPage.GetRuns())
	}
	if failedPage.GetNextPageToken() != "" {
		t.Fatalf("expected empty next_page_token when no further failed runs exist, got %q", failedPage.GetNextPageToken())
	}

	// 2. Full cursor pagination with PageSize=1 across all 5 admin-visible runs (proving tie-breaker
	//    stability AND D2 exclusion of Bob's private run `run_priv_bob`).
	wantOrder := []string{"run_4_auto", "run_3_turn", "run_2_tie_b", "run_2_tie_a", "run_1_old_failed"}
	var gotOrder []string
	var pageToken string
	for pageNum := 0; pageNum < 10; pageNum++ {
		resp, err := adminRunCli.ListRuns(ctx, &v1.RunServiceListRunsRequest{
			PageSize:  1,
			PageToken: pageToken,
		})
		if err != nil {
			t.Fatalf("ListRuns page %d: %v", pageNum, err)
		}
		if len(resp.GetRuns()) != 1 {
			t.Fatalf("page %d len = %d, want 1", pageNum, len(resp.GetRuns()))
		}
		gotOrder = append(gotOrder, resp.GetRuns()[0].GetId())
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			break
		}
	}
	if len(gotOrder) != len(wantOrder) {
		t.Fatalf("paginated IDs = %v, want %v", gotOrder, wantOrder)
	}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("paginated IDs[%d] = %q, want %q (all=%v)", i, gotOrder[i], wantOrder[i], gotOrder)
		}
	}

	// Malformed page_token rejected with invalid_argument.
	if _, err := adminRunCli.ListRuns(ctx, &v1.RunServiceListRunsRequest{PageToken: "!!!not-valid!!!"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("bad page_token code = %v, want invalid_argument", connect.CodeOf(err))
	}

	// 3. Contract filters: kind, project_id, member_id, backend, model, time range.
	turnByFilters, err := adminRunCli.ListRuns(ctx, &v1.RunServiceListRunsRequest{
		Kind:      v1.RunKind_RUN_KIND_TURN,
		ProjectId: "prj_alpha",
		MemberId:  "mem_admin",
		Backend:   "claude_code",
		Model:     "claude-opus-4",
		Time:      &v1.TimeRange{From: proto.Int64(baseT + 2500), To: proto.Int64(baseT + 3500)},
	})
	if err != nil {
		t.Fatalf("ListRuns combined filters: %v", err)
	}
	if len(turnByFilters.GetRuns()) != 1 || turnByFilters.GetRuns()[0].GetId() != "run_3_turn" {
		t.Fatalf("combined filter runs = %+v, want [run_3_turn]", turnByFilters.GetRuns())
	}
	if gotTurn := turnByFilters.GetRuns()[0]; gotTurn.GetProjectId() != "prj_alpha" || gotTurn.GetThreadId() != "thr_shared" || gotTurn.GetCostMicro() != 15000 {
		t.Fatalf("hydrated turn run = %+v", gotTurn)
	}

	autoList, err := adminRunCli.ListRuns(ctx, &v1.RunServiceListRunsRequest{
		Kind:      v1.RunKind_RUN_KIND_AUTOMATION,
		ProjectId: "prj_alpha",
	})
	if err != nil || len(autoList.GetRuns()) != 1 || autoList.GetRuns()[0].GetId() != "run_4_auto" || autoList.GetRuns()[0].GetSummary() != "Nightly release check passed" {
		t.Fatalf("automation filter = (%+v, %v)", autoList, err)
	}

	// 4. D2 private-thread isolation on GetRun & GetRunSteps: Bob sees his private run; super_admin is refused!
	if _, err := adminRunCli.GetRun(ctx, &v1.GetRunRequest{RunId: "run_priv_bob"}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("admin GetRun(private) code = %v, want permission_denied", connect.CodeOf(err))
	} else if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonPrivateThread {
		t.Fatalf("admin GetRun(private) detail = (%v, %v), want private_thread", det, ok)
	}
	if _, err := adminRunCli.GetRunSteps(ctx, &v1.GetRunStepsRequest{RunId: "run_priv_bob"}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("admin GetRunSteps(private) code = %v, want permission_denied", connect.CodeOf(err))
	}
	if bobPriv, err := bobRunCli.GetRun(ctx, &v1.GetRunRequest{RunId: "run_priv_bob"}); err != nil || bobPriv.GetRun().GetId() != "run_priv_bob" {
		t.Fatalf("bob GetRun(private) = (%+v, %v)", bobPriv, err)
	}

	// 5. GetRunSteps returns REAL persisted steps for Turn, Automation, and Report runs!
	turnStepsResp, err := adminRunCli.GetRunSteps(ctx, &v1.GetRunStepsRequest{RunId: "run_3_turn"})
	if err != nil {
		t.Fatalf("GetRunSteps(run_3_turn): %v", err)
	}
	turnSteps := turnStepsResp.GetSteps()
	// Expect: 2 plan steps + 1 merged tool step (call_grep_1) + 1 build_job step (job_turn_1) + 1 text step = 5 real steps!
	if len(turnSteps) != 5 {
		t.Fatalf("turn steps len = %d, want 5: %+v", len(turnSteps), turnSteps)
	}
	seenKinds := map[string]bool{}
	for i, st := range turnSteps {
		if st.GetIndex() != int32(i+1) {
			t.Fatalf("turn step[%d] index = %d, want %d", i, st.GetIndex(), i+1)
		}
		seenKinds[st.GetKind()] = true
		if st.GetKind() == "tool" {
			if st.GetRefId() != "call_grep_1" || st.GetState() != "succeeded" || st.GetDetail() != "Matched rpc_runs.go:240" || st.EndedAt == nil {
				t.Fatalf("unexpected merged tool step: %+v", st)
			}
		}
		if st.GetKind() == "build_job" {
			if st.GetRefId() != "job_turn_1" || st.GetState() != "succeeded" || st.GetDetail() != "all green" {
				t.Fatalf("unexpected build_job step: %+v", st)
			}
		}
		if st.GetKind() == "text" {
			if st.GetDetail() != "Fixed SQL filtering and verified tests pass." {
				t.Fatalf("unexpected text step: %+v", st)
			}
		}
	}
	for _, wantKind := range []string{"plan", "tool", "build_job", "text"} {
		if !seenKinds[wantKind] {
			t.Fatalf("turn steps missing kind %q (got %+v)", wantKind, turnSteps)
		}
	}

	autoStepsResp, err := adminRunCli.GetRunSteps(ctx, &v1.GetRunStepsRequest{RunId: "run_4_auto"})
	if err != nil {
		t.Fatalf("GetRunSteps(run_4_auto): %v", err)
	}
	if len(autoStepsResp.GetSteps()) != 2 {
		t.Fatalf("automation steps len = %d, want 2: %+v", len(autoStepsResp.GetSteps()), autoStepsResp.GetSteps())
	}
	if autoStepsResp.GetSteps()[0].GetKind() != "plan" || autoStepsResp.GetSteps()[0].GetTitle() != "Generate changelog" {
		t.Fatalf("auto step 0 = %+v", autoStepsResp.GetSteps()[0])
	}
	if autoStepsResp.GetSteps()[1].GetKind() != "build_job" || autoStepsResp.GetSteps()[1].GetRefId() != "job_auto_1" {
		t.Fatalf("auto step 1 = %+v", autoStepsResp.GetSteps()[1])
	}

	repStepsResp, err := adminRunCli.GetRunSteps(ctx, &v1.GetRunStepsRequest{RunId: "run_1_old_failed"})
	if err != nil {
		t.Fatalf("GetRunSteps(run_1_old_failed): %v", err)
	}
	if len(repStepsResp.GetSteps()) != 1 || repStepsResp.GetSteps()[0].GetRefId() != "rep_old_fail" || repStepsResp.GetSteps()[0].GetDetail() != "Timeout reaching feed" {
		t.Fatalf("report steps = %+v", repStepsResp.GetSteps())
	}

	// Non-existent run returns not_found.
	if _, err := adminRunCli.GetRunSteps(ctx, &v1.GetRunStepsRequest{RunId: "run_missing"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetRunSteps(missing) code = %v, want not_found", connect.CodeOf(err))
	}
}
