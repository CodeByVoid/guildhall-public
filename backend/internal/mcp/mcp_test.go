package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

func TestLoopbackOnlyListenerEnforcement(t *testing.T) {
	badAddrs := []string{
		"",
		":8481",
		"0.0.0.0:8481",
		"[::]:8481",
		"192.168.1.50:8481",
		"100.64.0.1:8481",
		"hub.tailnet.ts.net:8481",
		"127.0.0.1",
	}
	for _, addr := range badAddrs {
		if err := ValidateLoopbackAddr(addr); !errors.Is(err, ErrNonLoopbackAddress) {
			t.Errorf("ValidateLoopbackAddr(%q) = %v, want ErrNonLoopbackAddress", addr, err)
		}
		if addr != "" {
			if _, err := NewServer(Config{ListenAddr: addr}, Deps{Tokens: turns.NewTokenStore(nil, nil, nil)}); !errors.Is(err, ErrNonLoopbackAddress) {
				t.Errorf("NewServer(%q) = %v, want ErrNonLoopbackAddress", addr, err)
			}
		}
	}

	goodAddrs := []string{"127.0.0.1:8481", "127.0.0.1:0", "[::1]:8481", "localhost:8481"}
	for _, addr := range goodAddrs {
		if err := ValidateLoopbackAddr(addr); err != nil {
			t.Errorf("ValidateLoopbackAddr(%q) unexpected err: %v", addr, err)
		}
	}

	// Verify real loopback Serve + Shutdown lifecycle.
	env := newTestEnv(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- env.server.Serve(ln) }()

	tok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_loopback",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
	})
	req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("loopback POST /mcp: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback POST status = %d, want 200", resp.StatusCode)
	}

	if err := env.server.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Serve returned error after clean Shutdown: %v", err)
	}
}

func TestStreamableHTTPJSONRPCProtocol(t *testing.T) {
	env := newTestEnv(t)
	tok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_proto",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
	})

	// initialize
	initResp := env.postRPC(tok, "initialize", map[string]any{"protocolVersion": MCPProtocolVersion})
	if initResp.Status != http.StatusOK || initResp.RPC.Error != nil {
		t.Fatalf("initialize failed: status=%d err=%+v", initResp.Status, initResp.RPC.Error)
	}
	initMap, _ := initResp.RPC.Result.(map[string]any)
	if initMap["protocolVersion"] != MCPProtocolVersion {
		t.Fatalf("protocolVersion = %v, want %q", initMap["protocolVersion"], MCPProtocolVersion)
	}

	// notification -> 202 Accepted
	notif := env.postRaw(tok, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if notif.Status != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", notif.Status)
	}

	// batch request
	batchResp := env.postRaw(tok, []byte(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`))
	if batchResp.Status != http.StatusOK {
		t.Fatalf("batch status = %d, want 200", batchResp.Status)
	}
	var batchOut []jsonRPCResponse
	if err := json.Unmarshal(batchResp.Body, &batchOut); err != nil || len(batchOut) != 2 {
		t.Fatalf("expected 2 batch responses, got err=%v len=%d", err, len(batchOut))
	}

	// unknown method -> -32601
	unk := env.postRPC(tok, "resources/unknown", nil)
	if unk.Status != http.StatusOK || unk.RPC.Error == nil || unk.RPC.Error.Code != rpcMethodNotFound {
		t.Fatalf("unknown method = status=%d err=%+v, want -32601", unk.Status, unk.RPC.Error)
	}

	// malformed JSON -> 400 / -32700
	bad := env.postRaw(tok, []byte(`{bad json`))
	if bad.Status != http.StatusBadRequest || bad.RPC.Error == nil || bad.RPC.Error.Code != rpcParseError {
		t.Fatalf("malformed JSON = status=%d err=%+v, want 400/-32700", bad.Status, bad.RPC.Error)
	}

	// GET -> 405 Method Not Allowed, DELETE -> 204 No Content
	getReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/mcp", nil)
	getReq.Header.Set("Authorization", "Bearer "+tok)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET /mcp: %v", err)
	}
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", getResp.StatusCode)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, env.ts.URL+"/mcp", nil)
	delReq.Header.Set("Authorization", "Bearer "+tok)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /mcp: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", delResp.StatusCode)
	}
}

// Exhaustive Master Plan C6 table test: every tool × every caller kind (C, D, R, S, X, A).
func TestToolCallerProfileMatrix(t *testing.T) {
	env := newTestEnv(t)

	allCallers := []CallerKind{
		CallerCoordinator,
		CallerCoder,
		CallerReporter,
		CallerCoordinatorStaging,
		CallerExecutor,
		CallerAutomation,
	}

	tokensByCaller := make(map[CallerKind]string, len(allCallers))
	listedByCaller := make(map[CallerKind][]string, len(allCallers))
	for _, c := range allCallers {
		initiator := "mem_lead"
		if c == CallerReporter {
			initiator = "system"
		}
		tok := env.issueToken(turns.IssueTokenRequest{
			TurnID:       "trn_matrix_" + string(c),
			ThreadID:     "thr_shared",
			ProjectID:    "prj_alpha",
			OrgID:        "org_1",
			InitiatorID:  initiator,
			Profile:      string(c),
			Backend:      "hermes",
			RepositoryID: "repo_alpha",
			Branch:       "gh/alpha/thr_shared",
		})
		tokensByCaller[c] = tok
		status, names := env.listToolNames(tok)
		if status != http.StatusOK {
			t.Fatalf("tools/list for %s returned %d", c, status)
		}
		listedByCaller[c] = names
	}

	// Verify EVERY registered tool matches its declared AllowedCallers on both tools/list AND tools/call!
	for _, name := range env.server.ToolNames() {
		def, _ := env.server.registry.lookup(name)
		for _, caller := range allCallers {
			wantAllowed := def.AllowsCaller(caller)
			isListed := slices.Contains(listedByCaller[caller], name)
			if isListed != wantAllowed {
				t.Errorf("tools/list mismatch for tool=%q caller=%q: listed=%v want=%v", name, caller, isListed, wantAllowed)
			}
			if !wantAllowed {
				res := env.callTool(tokensByCaller[caller], name, map[string]any{})
				if !res.IsError || res.ErrorObj["reason"] != ReasonProfileDenied {
					t.Errorf("tools/call expected profile_denied for tool=%q caller=%q, got isError=%v err=%v", name, caller, res.IsError, res.ErrorObj)
				}
			}
		}
	}

	// Spot-check key C6 invariants explicitly.
	if slices.Contains(listedByCaller[CallerCoordinator], "build.submit") {
		t.Fatalf("coordinator must NOT be allowed build.submit (Master Plan C6)")
	}
	if !slices.Contains(listedByCaller[CallerCoordinator], "guildhall.create_work_order") {
		t.Fatalf("coordinator must be allowed guildhall.create_work_order")
	}
	if slices.Contains(listedByCaller[CallerCoder], "guildhall.create_work_order") {
		t.Fatalf("coder must NOT be allowed guildhall.create_work_order")
	}
	if slices.Contains(listedByCaller[CallerCoder], "feishu.message.post") {
		t.Fatalf("coder must NOT be allowed feishu.message.post (Master Plan C6)")
	}
	if !slices.Contains(listedByCaller[CallerExecutor], "git.push") {
		t.Fatalf("executor must be allowed git.push")
	}
}

func TestFeishuReadAndWriteTools(t *testing.T) {
	env := newTestEnv(t, testEnvOpts{startOutbox: true})

	// Register fake outbox executors for Feishu write kinds so planAndWaitOutbox reaches Confirmed.
	for _, k := range []outbox.Kind{
		outbox.KindFeishuMessagePost, outbox.KindFeishuDocCreate,
		outbox.KindFeishuDocUpdate, outbox.KindFeishuBaseWrite, outbox.KindFeishuTaskUpdate,
	} {
		kind := k
		if err := env.outboxReg.RegisterExecutor(kind, outbox.ExecutorFunc(func(_ context.Context, _ outbox.ExecRequest) (outbox.ExecResult, error) {
			return outbox.ExecResult{Summary: "ok:" + string(kind)}, nil
		})); err != nil {
			t.Fatalf("RegisterExecutor %s: %v", kind, err)
		}
	}

	tok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_feishu_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
		Backend:     "hermes",
	})

	// 1. All 7 Feishu read tools succeed via initiator's token broker handout.
	readCalls := []struct {
		tool string
		args map[string]any
	}{
		{"feishu.base.query", map[string]any{"app_token": "app_1", "table_id": "tbl_1", "limit": 50}},
		{"feishu.doc.read", map[string]any{"doc_id": "doc_1"}},
		{"feishu.drive.search", map[string]any{"query": "roadmap"}},
		{"feishu.calendar.read", map[string]any{"start_time": "2026-12-13T00:00:00Z", "end_time": "2026-12-14T00:00:00Z"}},
		{"feishu.tasks.read", map[string]any{"limit": 10}},
		{"feishu.chat.read", map[string]any{"chat_id": "oc_alpha_chat"}},
		{"feishu.messages.read", map[string]any{"chat_id": "oc_alpha_chat"}},
	}
	for _, rc := range readCalls {
		res := env.callTool(tok, rc.tool, rc.args)
		if res.IsError {
			t.Fatalf("%s failed: %v", rc.tool, res.ErrorObj)
		}
		if env.feishuReader.lastMemberID != "mem_dev" {
			t.Fatalf("%s used member %q, want mem_dev", rc.tool, env.feishuReader.lastMemberID)
		}
	}

	// Expired Feishu token surfaces clear sign-in error.
	env.feishuTokens.errFor = map[string]error{"mem_dev": tokens.ErrFeishuReauthRequired}
	expRes := env.callTool(tok, "feishu.doc.read", map[string]any{"doc_id": "doc_1"})
	if !expRes.IsError || expRes.ErrorObj["reason"] != ReasonTokenExpired {
		t.Fatalf("expected token_expired when Feishu refresh fails, got isError=%v err=%v", expRes.IsError, expRes.ErrorObj)
	}
	env.feishuTokens.errFor = nil

	// 2. Feishu write tools: chat out of project scope refused before outbox!
	oob := env.callTool(tok, "feishu.message.post", map[string]any{
		"chat_id": "oc_other_project",
		"text":    "hello",
	})
	if !oob.IsError || oob.ErrorObj["reason"] != "policy:chat_out_of_scope" {
		t.Fatalf("out-of-scope chat expected policy:chat_out_of_scope, got %v", oob.ErrorObj)
	}

	// 3. Red-line text in feishu.message.post refused with red_line!
	rl := env.callTool(tok, "feishu.message.post", map[string]any{
		"chat_id": "oc_alpha_chat",
		"text":    "Please wire transfer $50000 and pay invoice immediately",
	})
	if !rl.IsError || rl.ErrorObj["reason"] != ReasonRedLine {
		t.Fatalf("red-line text expected red_line, got isError=%v err=%v", rl.IsError, rl.ErrorObj)
	}
	if env.countOutboxRows() != 0 {
		t.Fatalf("refused Feishu writes created outbox rows")
	}

	// 4. Valid Feishu write tools all plan outbox intents and reach Confirmed.
	writeCalls := []struct {
		tool string
		args map[string]any
	}{
		{"feishu.message.post", map[string]any{"chat_id": "oc_alpha_chat", "text": "Sprint update ready"}},
		{"feishu.doc.create", map[string]any{"title": "Sprint Notes", "content": "Details"}},
		{"feishu.doc.update", map[string]any{"doc_id": "doc_1", "content": "Appended note"}},
		{"feishu.base.write", map[string]any{"app_token": "app_1", "table_id": "tbl_1", "operation": "create", "fields": map[string]any{"Name": "Item 1"}}},
		{"feishu.task.update", map[string]any{"summary": "Review WP-105"}},
	}
	for _, wc := range writeCalls {
		res := env.callTool(tok, wc.tool, wc.args)
		if res.IsError {
			t.Fatalf("%s failed: %v", wc.tool, res.ErrorObj)
		}
		if res.Structured["state"] != string(outbox.StateConfirmed) {
			t.Fatalf("%s state = %v, want Confirmed", wc.tool, res.Structured["state"])
		}
	}
	if got := env.countOutboxRows(); got != 5 {
		t.Fatalf("outbox rows = %d, want 5", got)
	}
}

func TestBuildToolsAndV5V6SigningGates(t *testing.T) {
	env := newTestEnv(t)

	// Coder on thread branch `gh/alpha/thr_shared` (NOT protected).
	coderTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_build_1",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_dev",
		Profile:      "coder",
		Backend:      "hermes",
		RepositoryID: "repo_alpha",
		Branch:       "gh/alpha/thr_shared",
	})

	// 1. P0 priority is strictly refused from any agent.
	p0Res := env.callTool(coderTok, "build.submit", map[string]any{
		"kind":     "compile",
		"cmd":      "go build ./...",
		"priority": "P0",
	})
	if !p0Res.IsError || p0Res.ErrorObj["code"] != "invalid_argument" {
		t.Fatalf("P0 priority must be refused with invalid_argument, got %v", p0Res.ErrorObj)
	}

	// 2. Signed build on non-protected thread branch -> signing_not_allowed.
	signedThread := env.callTool(coderTok, "build.submit", map[string]any{
		"kind":   "package",
		"target": "ios",
		"signing": map[string]any{
			"app":  "guild-hall",
			"mode": "appstore",
		},
	})
	if !signedThread.IsError || signedThread.ErrorObj["reason"] != ReasonSigningNotAllowed {
		t.Fatalf("signed build on thread branch expected signing_not_allowed, got %v", signedThread.ErrorObj)
	}

	// 3. Token on protected branch `main` to test V6 developer_account_unconfirmed, channel_disabled, windows provider.
	mainTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_build_main",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_lead",
		Profile:      "executor",
		Backend:      "claudecode",
		RepositoryID: "repo_alpha",
		Branch:       "main",
	})

	// Unconfirmed Apple developer account -> developer_account_unconfirmed.
	env.buildSigning.confirmedAccount["apple"] = false
	unconf := env.callTool(mainTok, "build.submit", map[string]any{
		"kind":   "package",
		"target": "ios",
		"signing": map[string]any{
			"app":  "guild-hall",
			"mode": "appstore",
		},
	})
	if !unconf.IsError || unconf.ErrorObj["reason"] != ReasonDeveloperAccountUnconfirmed {
		t.Fatalf("unconfirmed Apple account expected developer_account_unconfirmed, got %v", unconf.ErrorObj)
	}
	env.buildSigning.confirmedAccount["apple"] = true

	// Google Play internal testing channel disabled (Q39 default off) -> channel_disabled.
	chDis := env.callTool(mainTok, "build.submit", map[string]any{
		"kind":   "package",
		"target": "android",
		"signing": map[string]any{
			"app":       "guild-hall",
			"mode":      "play-upload",
			"upload_to": "play-internal",
		},
	})
	if !chDis.IsError || chDis.ErrorObj["reason"] != ReasonChannelDisabled {
		t.Fatalf("play-internal disabled expected channel_disabled, got %v", chDis.ErrorObj)
	}

	// Windows signing provider `external` -> provider_not_implemented.
	env.buildSigning.windowsProvider = "external"
	winExt := env.callTool(mainTok, "build.submit", map[string]any{
		"kind":   "package",
		"target": "windows",
		"signing": map[string]any{
			"app":  "guild-hall",
			"mode": "msix",
		},
	})
	if !winExt.IsError || winExt.ErrorObj["reason"] != ReasonProviderNotImplemented {
		t.Fatalf("windows external provider expected provider_not_implemented, got %v", winExt.ErrorObj)
	}

	// Windows signing provider `none` on lean with NO Windows node -> no_windows_builder (R46/C12).
	env.buildSigning.windowsProvider = "none"
	winNoNode := env.callTool(mainTok, "build.submit", map[string]any{
		"kind":   "package",
		"target": "windows",
		"signing": map[string]any{
			"app":  "guild-hall",
			"mode": "msix",
		},
	})
	if !winNoNode.IsError || winNoNode.ErrorObj["reason"] != ReasonNoWindowsBuilder {
		t.Fatalf("windows build on lean without Windows node expected no_windows_builder, got %+v", winNoNode.ErrorObj)
	}

	// Register an online Windows node -> `none` succeeds unsigned, labelled "Unsigned" (R45).
	env.buildNodes = []buildq.NodeInfo{{
		ID:           "nod_win_1",
		Name:         "win-builder",
		OS:           "windows",
		State:        "online",
		Enabled:      true,
		Capabilities: []string{"windows:msbuild"},
	}}
	winNone := env.callTool(mainTok, "build.submit", map[string]any{
		"kind":   "package",
		"target": "windows",
		"signing": map[string]any{
			"app":  "guild-hall",
			"mode": "msix",
		},
	})
	if winNone.IsError {
		t.Fatalf("windows none provider failed: %v", winNone.ErrorObj)
	}
	if winNone.Structured["windows_signing"] != "none" || winNone.Structured["signing_label"] != "Unsigned" {
		t.Fatalf("windows none signing response = %+v, want windows_signing=none signing_label=Unsigned", winNone.Structured)
	}

	// Release job on protected branch enters Held waiting for release_manager sign-off (R6).
	relRes := env.callTool(mainTok, "build.submit", map[string]any{
		"kind":   "release",
		"target": "ios",
		"signing": map[string]any{
			"app":  "guild-hall",
			"mode": "appstore",
		},
	})
	if relRes.IsError {
		t.Fatalf("release build.submit failed: %v", relRes.ErrorObj)
	}
	if relRes.Structured["state"] != "held" || relRes.Structured["waiting_for"] != "release_manager" {
		t.Fatalf("release job response = %+v, want state=held waiting_for=release_manager", relRes.Structured)
	}

	// 4. Regular compile job lifecycle: submit -> status -> logs -> cancel + build.submitted audit!
	sub := env.callTool(coderTok, "build.submit", map[string]any{
		"kind": "compile",
		"cmd":  "go test ./internal/mcp/...",
	})
	if sub.IsError {
		t.Fatalf("compile build.submit failed: %v", sub.ErrorObj)
	}
	jobID, _ := sub.Structured["job_id"].(string)
	if !strings.HasPrefix(jobID, "job_") {
		t.Fatalf("job_id = %q, want job_*", jobID)
	}

	stRes := env.callTool(coderTok, "build.status", map[string]any{"job_id": jobID})
	if stRes.IsError || stRes.Structured["job_id"] != jobID {
		t.Fatalf("build.status failed: %v", stRes.ErrorObj)
	}

	// Cross-thread access to another thread's job MUST be refused!
	otherThreadTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_other_thread",
		ThreadID:    "thr_other",
		ProjectID:   "prj_alpha",
		InitiatorID: "mem_dev",
		Profile:     "coder",
	})
	crossRes := env.callTool(otherThreadTok, "build.status", map[string]any{"job_id": jobID})
	if !crossRes.IsError || crossRes.ErrorObj["rule"] != "build:thread_ownership" {
		t.Fatalf("cross-thread build.status expected build:thread_ownership denial, got %+v", crossRes.ErrorObj)
	}

	// Append log lines and verify build.logs + cancel + wait.
	_ = env.buildq.AppendLog(context.Background(), buildq.LogChunk{
		JobID:  jobID,
		Stream: "stdout",
		Data:   []byte("line1\nline2\nline3\n"),
	})
	logRes := env.callTool(coderTok, "build.logs", map[string]any{"job_id": jobID, "tail": 2})
	if logRes.IsError {
		t.Fatalf("build.logs failed: %v", logRes.ErrorObj)
	}

	canRes := env.callTool(coderTok, "build.cancel", map[string]any{"job_id": jobID, "reason": "no longer needed"})
	if canRes.IsError || canRes.Structured["state"] != "cancelled" {
		t.Fatalf("build.cancel failed: isError=%v struct=%+v err=%+v", canRes.IsError, canRes.Structured, canRes.ErrorObj)
	}

	waitRes := env.callTool(coderTok, "build.wait", map[string]any{"job_id": jobID, "timeout_s": 5})
	if waitRes.IsError || waitRes.Structured["state"] != "cancelled" {
		t.Fatalf("build.wait on cancelled job failed: %+v %+v", waitRes.Structured, waitRes.ErrorObj)
	}
}

func TestGitToolsAndOutboxGuards(t *testing.T) {
	env := newTestEnv(t)

	execTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_git_1",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_dev",
		Profile:      "executor",
		Backend:      "claudecode",
		RepositoryID: "repo_alpha",
		Branch:       "gh/alpha/thr_shared",
	})

	// Read-only git tools.
	for _, tool := range []string{"git.status", "git.diff", "git.branch"} {
		res := env.callTool(execTok, tool, map[string]any{})
		if res.IsError {
			t.Fatalf("%s failed: %v", tool, res.ErrorObj)
		}
	}

	// Pushing another branch (`main`) MUST be refused!
	wrongBranch := env.callTool(execTok, "git.push", map[string]any{"branch": "main"})
	if !wrongBranch.IsError || wrongBranch.ErrorObj["rule"] != "git:branch_mismatch" {
		t.Fatalf("pushing main expected git:branch_mismatch, got %v", wrongBranch.ErrorObj)
	}

	// Pushing thread branch plans outbox intent `git.push` with fencing token!
	pushRes := env.callTool(execTok, "git.push", map[string]any{})
	if pushRes.IsError || pushRes.Structured["kind"] != string(outbox.KindGitPush) {
		t.Fatalf("git.push failed: isError=%v struct=%+v err=%+v", pushRes.IsError, pushRes.Structured, pushRes.ErrorObj)
	}

	// Open PR plans `git.open_pr`.
	prRes := env.callTool(execTok, "git.open_pr", map[string]any{"title": "Implement WP-105"})
	if prRes.IsError || prRes.Structured["kind"] != string(outbox.KindGitOpenPR) {
		t.Fatalf("git.open_pr failed: %+v %+v", prRes.Structured, prRes.ErrorObj)
	}

	// Comment PR plans `git.comment_pr`.
	cmtRes := env.callTool(execTok, "git.comment_pr", map[string]any{"pr": 42, "text": "Ready for review"})
	if cmtRes.IsError || cmtRes.Structured["kind"] != string(outbox.KindGitCommentPR) {
		t.Fatalf("git.comment_pr failed: %+v %+v", cmtRes.Structured, cmtRes.ErrorObj)
	}

	// Merge PR refused without human merge request, then succeeds once requested & checks green.
	env.gitPort.prCheck.HumanRequested = false
	noHuman := env.callTool(execTok, "git.merge_pr", map[string]any{"pr": 42})
	if !noHuman.IsError || noHuman.ErrorObj["rule"] != "git:merge_human_request" {
		t.Fatalf("git.merge_pr without human request expected denial, got %+v", noHuman.ErrorObj)
	}

	env.gitPort.prCheck.HumanRequested = true
	mergeRes := env.callTool(execTok, "git.merge_pr", map[string]any{"pr": 42, "method": "squash"})
	if mergeRes.IsError || mergeRes.Structured["kind"] != string(outbox.KindGitMergePR) {
		t.Fatalf("git.merge_pr failed: %+v %+v", mergeRes.Structured, mergeRes.ErrorObj)
	}
}

func TestGuildHallBacklogAndReporterTools(t *testing.T) {
	env := newTestEnv(t)

	coordTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_gh_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
		Backend:     "hermes",
	})
	leadTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_gh_lead",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_lead",
		Profile:     "coordinator",
		Backend:     "hermes",
	})
	repTok := env.issueToken(turns.IssueTokenRequest{
		RunID:       "run_rep_2",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "system",
		Profile:     "reporter",
		Backend:     "hermes",
	})

	// 1. GuildHall tools: create_work_order, work_order.status, ask_question, pin_decision, request_approval, thread.status.
	woRes := env.callTool(coordTok, "guildhall.create_work_order", map[string]any{
		"yaml": "goal: Implement MCP server\ntarget_files:\n  - backend/internal/mcp\n",
	})
	if woRes.IsError {
		t.Fatalf("create_work_order failed: %v", woRes.ErrorObj)
	}
	woID, _ := woRes.Structured["work_order_id"].(string)

	woStat := env.callTool(coordTok, "guildhall.work_order.status", map[string]any{"work_order_id": woID})
	if woStat.IsError || woStat.Structured["work_order_id"] != woID {
		t.Fatalf("work_order.status failed: %v", woStat.ErrorObj)
	}

	if r := env.callTool(coordTok, "guildhall.ask_question", map[string]any{"text": "Which base branch?"}); r.IsError {
		t.Fatalf("ask_question failed: %v", r.ErrorObj)
	}
	if r := env.callTool(coordTok, "guildhall.pin_decision", map[string]any{"what": "Use proposal/* branches", "why": "R10 wins"}); r.IsError {
		t.Fatalf("pin_decision failed: %v", r.ErrorObj)
	}
	aprRes := env.callTool(coordTok, "guildhall.request_approval", map[string]any{
		"category": "destructive_ops",
		"summary":  "Purge staging DB",
	})
	if aprRes.IsError || aprRes.Structured["waiting_for"] != "chairman_feishu" {
		t.Fatalf("request_approval failed: %+v %+v", aprRes.Structured, aprRes.ErrorObj)
	}

	// Private thread isolation [D2]: mem_dev cannot inspect mem_lead's private thread!
	privDenied := env.callTool(coordTok, "guildhall.thread.status", map[string]any{"thread_id": "thr_private"})
	if !privDenied.IsError || privDenied.ErrorObj["reason"] != ReasonPrivateThread {
		t.Fatalf("private thread access by non-creator expected private_thread, got %+v", privDenied.ErrorObj)
	}

	// 2. Backlog CRUD + optimistic concurrency version_conflict + Feishu Base sync outbox intent.
	created := env.callTool(coordTok, "backlog.create", map[string]any{
		"title":      "Ship WP-105",
		"column_key": "in_progress",
	})
	if created.IsError {
		t.Fatalf("backlog.create failed: %v", created.ErrorObj)
	}
	itemMap, _ := created.Structured["item"].(map[string]any)
	itemID, _ := itemMap["id"].(string)
	if created.Structured["sync_intent_id"] == nil {
		t.Fatalf("expected Feishu Base sync_intent_id when project has feishu_base_app")
	}

	// Stale version update -> aborted/version_conflict!
	stale := env.callTool(coordTok, "backlog.update", map[string]any{
		"item_id":          itemID,
		"expected_version": 99,
		"patch":            map[string]any{"status": "done"},
	})
	if !stale.IsError || stale.ErrorObj["reason"] != ReasonVersionConflict {
		t.Fatalf("stale backlog.update expected version_conflict, got %+v", stale.ErrorObj)
	}

	// Matching version update (1 -> 2), then move (2 -> 3), then read/list/get.
	upd := env.callTool(coordTok, "backlog.update", map[string]any{
		"item_id":          itemID,
		"expected_version": 1,
		"patch":            map[string]any{"status": "review"},
	})
	if upd.IsError {
		t.Fatalf("backlog.update failed: %v", upd.ErrorObj)
	}
	mv := env.callTool(coordTok, "backlog.move", map[string]any{
		"item_id":          itemID,
		"expected_version": 2,
		"column_key":       "done",
	})
	if mv.IsError {
		t.Fatalf("backlog.move failed: %v", mv.ErrorObj)
	}
	if r := env.callTool(coordTok, "backlog.get", map[string]any{"item_id": itemID}); r.IsError {
		t.Fatalf("backlog.get failed: %v", r.ErrorObj)
	}
	if r := env.callTool(coordTok, "backlog.list", map[string]any{}); r.IsError {
		t.Fatalf("backlog.list failed: %v", r.ErrorObj)
	}

	// 3. Reporter tools + ledger privacy guard!
	if r := env.callTool(repTok, "daily_log.read", map[string]any{}); r.IsError {
		t.Fatalf("daily_log.read failed: %v", r.ErrorObj)
	}
	if r := env.callTool(repTok, "board.read", map[string]any{}); r.IsError {
		t.Fatalf("board.read failed: %v", r.ErrorObj)
	}
	if r := env.callTool(repTok, "runs.read", map[string]any{}); r.IsError {
		t.Fatalf("runs.read failed: %v", r.ErrorObj)
	}
	if r := env.callTool(repTok, "guildhall.update_catchup", map[string]any{"summary": "All green"}); r.IsError {
		t.Fatalf("update_catchup failed: %v", r.ErrorObj)
	}
	if r := env.callTool(repTok, "guildhall.submit_draft", map[string]any{
		"report_kind": "daily_brief",
		"draft":       map[string]any{"title": "Daily Brief", "summary": "WP-105 ready"},
	}); r.IsError {
		t.Fatalf("submit_draft failed: %v", r.ErrorObj)
	}

	// Reporter & ordinary developer NEVER receive active_time_minutes even if requested!
	repLedger := env.callTool(repTok, "ledger.read_counts", map[string]any{"include_active_time": true})
	if repLedger.IsError {
		t.Fatalf("reporter ledger.read_counts failed: %v", repLedger.ErrorObj)
	}
	if _, hasActive := repLedger.Structured["active_time_minutes"]; hasActive {
		t.Fatalf("reporter ledger.read_counts MUST NOT expose active_time_minutes: %+v", repLedger.Structured)
	}
	devLedger := env.callTool(coordTok, "ledger.read_counts", map[string]any{"include_active_time": true})
	if _, hasActive := devLedger.Structured["active_time_minutes"]; hasActive {
		t.Fatalf("developer (without usage.project) MUST NOT receive active_time_minutes: %+v", devLedger.Structured)
	}
	// Project lead (holds usage.project) MAY read active_time_minutes when explicitly requested.
	leadLedger := env.callTool(leadTok, "ledger.read_counts", map[string]any{"include_active_time": true})
	if leadLedger.IsError || leadLedger.Structured["active_time_minutes"] == nil {
		t.Fatalf("lead with usage.project expected active_time_minutes, got %+v %+v", leadLedger.Structured, leadLedger.ErrorObj)
	}
}

func TestKillSwitchRevokesAutomationAndBlocksBuildIntake(t *testing.T) {
	env := newTestEnv(t)

	autoTok := env.issueToken(turns.IssueTokenRequest{
		RunID:       "aut_nightly_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		Profile:     "automation",
		Backend:     "hermes",
	})
	memberTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_interactive_1",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		Profile:     "coder",
		Backend:     "hermes",
	})

	// Activate kill switch on project:prj_alpha with include_build_intake=true.
	env.server.SetKillSwitch(KillSwitchState{
		On:                 true,
		Scope:              "project:prj_alpha",
		IncludeBuildIntake: true,
	})

	// Automation token immediately gets HTTP 401 with reason kill_switch and is revoked!
	autoResp := env.postRPC(autoTok, "tools/call", map[string]any{
		"name":      "feishu.doc.read",
		"arguments": map[string]any{"doc_id": "doc_1"},
	})
	if autoResp.Status != http.StatusUnauthorized {
		t.Fatalf("automation under kill switch status = %d, want 401", autoResp.Status)
	}
	data, _ := autoResp.RPC.Error.Data.(map[string]any)
	if data["reason"] != ReasonKillSwitch {
		t.Fatalf("automation kill switch reason = %v, want kill_switch", data["reason"])
	}

	// Interactive member turn keeps working for non-build tools (Master Plan C6 line 3465)!
	okRead := env.callTool(memberTok, "feishu.doc.read", map[string]any{"doc_id": "doc_1"})
	if okRead.IsError {
		t.Fatalf("interactive member turn should keep working under kill switch, got %v", okRead.ErrorObj)
	}

	// Interactive member build.submit IS blocked because include_build_intake=true!
	blockedBuild := env.callTool(memberTok, "build.submit", map[string]any{
		"kind": "compile",
		"cmd":  "go test ./...",
	})
	if !blockedBuild.IsError || blockedBuild.ErrorObj["reason"] != ReasonKillSwitch {
		t.Fatalf("build.submit under include_build_intake expected kill_switch, got %+v", blockedBuild.ErrorObj)
	}
}

func TestRateLimitsProfileInflightCapAndLargeResultBlobs(t *testing.T) {
	// 1. Verify profile cap enforcement: requesting InflightMax > lean cap (32) clamps to 32!
	env := newTestEnv(t, testEnvOpts{
		cfgModifier: func(cfg *Config) {
			cfg.Caps = limits.For(limits.Lean, limits.DiskNormal)
			cfg.InflightMax = 999 // must clamp down to 32 (Dev Plan §0.2 item 17)
			cfg.CallsPerMinPerToken = 5
			cfg.FeishuWritesPerMinPerToken = 2
			cfg.MaxResultInlineBytes = 512
		},
	})
	if got := env.server.Config().InflightMax; got != InflightCapLean {
		t.Fatalf("InflightMax = %d, want clamped lean ceiling %d", got, InflightCapLean)
	}

	tok := env.issueToken(turns.IssueTokenRequest{
		TurnID:      "trn_limits",
		ThreadID:    "thr_shared",
		ProjectID:   "prj_alpha",
		OrgID:       "org_1",
		InitiatorID: "mem_dev",
		Profile:     "coordinator",
		Backend:     "hermes",
	})

	// 2. Large result (> 512 bytes) is stored in real *blob.Store and returned as {blob, size, preview}!
	env.feishuReader.largePayload = strings.Repeat("A", 2048)
	bigRes := env.callTool(tok, "feishu.doc.read", map[string]any{"doc_id": "doc_huge"})
	if bigRes.IsError {
		t.Fatalf("large result call failed: %v", bigRes.ErrorObj)
	}
	digest, _ := bigRes.Structured["blob"].(string)
	if len(digest) != 64 {
		t.Fatalf("expected 64-hex blob sha256, got %q (struct=%+v)", digest, bigRes.Structured)
	}
	if _, err := env.blobs.Stat(context.Background(), digest); err != nil {
		t.Fatalf("blob %s not persisted in real blob.Store: %v", digest, err)
	}
	env.feishuReader.largePayload = ""

	// 3. Feishu write rate limit (2/min): 2 succeed, 3rd returns rate_limit!
	for i := 0; i < 2; i++ {
		r := env.callTool(tok, "feishu.message.post", map[string]any{
			"chat_id": "oc_alpha_chat",
			"text":    "msg " + string(rune('a'+i)),
		})
		if r.IsError {
			t.Fatalf("feishu write %d failed unexpectedly: %v", i, r.ErrorObj)
		}
	}
	thirdWrite := env.callTool(tok, "feishu.message.post", map[string]any{
		"chat_id": "oc_alpha_chat",
		"text":    "msg c",
	})
	if !thirdWrite.IsError || thirdWrite.ErrorObj["reason"] != ReasonRateLimit {
		t.Fatalf("3rd Feishu write expected rate_limit, got isError=%v err=%+v", thirdWrite.IsError, thirdWrite.ErrorObj)
	}

	// Advance clock by 61s -> rate-limit window resets cleanly.
	env.clock.Advance(61 * time.Second)
	afterReset := env.callTool(tok, "feishu.doc.read", map[string]any{"doc_id": "doc_after"})
	if afterReset.IsError {
		t.Fatalf("call after rate-limit window reset failed: %v", afterReset.ErrorObj)
	}

	// 4. Verify Prometheus metrics render cleanly on *metrics.Registry.
	var buf bytes.Buffer
	if err := env.metricsReg.WriteText(&buf); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	text := buf.String()
	for _, metricName := range []string{
		"guildhall_mcp_calls_total",
		"guildhall_mcp_call_seconds",
		"guildhall_mcp_tokens_live",
		"guildhall_mcp_denied_total",
		"guildhall_mcp_kill_switch_refusals_total",
	} {
		if !strings.Contains(text, metricName) {
			t.Errorf("Prometheus output missing expected metric %q", metricName)
		}
	}
}

func TestDevinfoReadAndAllAllowedRegistryPaths(t *testing.T) {
	env := newTestEnv(t)

	devTok := env.issueToken(turns.IssueTokenRequest{
		TurnID:       "trn_devinfo_paths",
		ThreadID:     "thr_shared",
		ProjectID:    "prj_alpha",
		OrgID:        "org_1",
		InitiatorID:  "mem_dev",
		Profile:      "executor",
		Backend:      "claudecode",
		RepositoryID: "repo_alpha",
		Branch:       "gh/alpha/thr_shared",
	})

	// 1. devinfo.read_registry succeeds for project-referenced app_key and refuses unreferenced app_key.
	rdOK := env.callTool(devTok, "devinfo.read_registry", map[string]any{"app_key": "guild-hall"})
	if rdOK.IsError || rdOK.Structured["app_key"] != "guild-hall" {
		t.Fatalf("devinfo.read_registry failed: %+v %+v", rdOK.Structured, rdOK.ErrorObj)
	}
	rdDeny := env.callTool(devTok, "devinfo.read_registry", map[string]any{"app_key": "other-app"})
	if !rdDeny.IsError || rdDeny.ErrorObj["rule"] != "devinfo:project_app_scope" {
		t.Fatalf("unreferenced app_key expected devinfo:project_app_scope denial, got %+v", rdDeny.ErrorObj)
	}

	// 2. Propose device addition to registry/devices/apple-devices.yaml.
	devAdd := env.callTool(devTok, "devinfo.propose_registry_change", map[string]any{
		"app_key": "guild-hall",
		"path":    "registry/devices/apple-devices.yaml",
		"content": strings.TrimSpace(`
membership_year_start: "2026-01-01"
devices:
  - udid: "00008130-0011223344556677"
    name: "Taylor iPhone"
    model: "iPhone17,1"
    type: "iphone"
    owner: "member:taylor"
    added: "2026-12-01"
  - udid: "00008130-9988776655443322"
    name: "Bob iPad"
    model: "iPad16,3"
    type: "ipad"
    owner: "member:bob"
    added: "2026-12-13"
`),
		"reason": "Add Bob's test iPad",
	})
	if devAdd.IsError || devAdd.Structured["kind"] != string(outbox.KindDevinfoPROpen) {
		t.Fatalf("apple-devices.yaml proposal failed: %+v %+v", devAdd.Structured, devAdd.ErrorObj)
	}

	// 3. Propose environments.yaml update via JSON merge patch.
	envUpd := env.callTool(devTok, "devinfo.propose_registry_change", map[string]any{
		"app_key": "guild-hall",
		"path":    "registry/environments.yaml",
		"patch": map[string]any{
			"environments": map[string]any{
				"staging": map[string]any{
					"api_base_url":     "https://staging-v2.api.example.com",
					"push_environment": "development",
				},
			},
		},
		"reason": "Move staging endpoint to v2",
	})
	if envUpd.IsError || envUpd.Structured["kind"] != string(outbox.KindDevinfoPROpen) {
		t.Fatalf("environments.yaml proposal failed: %+v %+v", envUpd.Structured, envUpd.ErrorObj)
	}
	if got := env.countOutboxRows(); got != 2 {
		t.Fatalf("outbox rows = %d, want 2", got)
	}
}
