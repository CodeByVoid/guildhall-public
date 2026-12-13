package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

type testEnv struct {
	t           *testing.T
	dir         string
	clock       *testkit.FakeClock
	store       *store.Store
	audit       *audit.Log
	policy      *policy.Engine
	tokenStore  *turns.TokenStore
	outboxReg   *outbox.Registry
	outbox      *outbox.Engine
	blobs       *blob.Store
	buildq      *buildq.Queue
	metricsReg  *metrics.Registry
	promMetrics *PromMetrics
	fallback    *SQLiteFallbackStore

	feishuTokens *fakeFeishuTokenBroker
	feishuReader *fakeFeishuReader
	projectScope *fakeProjectScope
	buildSigning *fakeBuildSigningChecker
	buildNodes   []buildq.NodeInfo
	gitPort      *fakeGitPort
	devinfoPort  *fakeDevinfoPort

	server *Server
	ts     *httptest.Server
}

type testEnvOpts struct {
	cfgModifier func(*Config)
	startOutbox bool
}

func newTestEnv(t *testing.T, opts ...testEnvOpts) *testEnv {
	t.Helper()
	var opt testEnvOpts
	if len(opts) > 0 {
		opt = opts[0]
	}

	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))
	ctx := context.Background()

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(dir, "guildhall.db"),
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	metReg := metrics.NewRegistry(metrics.Options{BootID: "boot_test", Profile: "lean", Version: "test"})
	promMet, err := RegisterMetrics(metReg)
	if err != nil {
		t.Fatalf("RegisterMetrics: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Metrics:      metReg.Audit(),
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	// TokenStore uses real policy permission resolver; let mcp.Server emit mcp.token_refused.
	tokStore := turns.NewTokenStore(turns.PolicyPermissionResolver{Engine: pol}, nil, clk)

	bs, err := blob.Open(st, blob.Config{
		Root: filepath.Join(dir, "blobs"),
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}

	obReg := outbox.DefaultRegistry()
	obEng, err := outbox.New(st, outbox.Config{
		Caps:      limits.For(limits.Lean, limits.DiskNormal),
		Registry:  obReg,
		BlobStore: bs,
		Now:       clk.Now,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	if opt.startOutbox {
		if err := obEng.Start(ctx); err != nil {
			t.Fatalf("outbox.Start: %v", err)
		}
		t.Cleanup(obEng.Stop)
	}

	var envRef *testEnv
	bq, err := buildq.New(ctx, buildq.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_test",
		LogDir: filepath.Join(dir, "logs"),
	}, buildq.Deps{
		Store: st,
		Blobs: bs,
		Nodes: buildq.NodeDirectoryFunc(func(context.Context) ([]buildq.NodeInfo, error) {
			if envRef == nil {
				return nil, nil
			}
			return envRef.buildNodes, nil
		}),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })

	fb := NewSQLiteFallbackStore(st, clk.Now)

	feishuTok := &fakeFeishuTokenBroker{
		tokens: map[string]string{
			"mem_dev":   "u-feishu-dev-secret-token-1234567890",
			"mem_lead":  "u-feishu-lead-secret-token-1234567890",
			"mem_basic": "u-feishu-basic-secret-token-1234567890",
		},
	}
	feishuRd := &fakeFeishuReader{}
	projScope := &fakeProjectScope{allowedChats: map[string]map[string]bool{
		"prj_alpha": {"oc_alpha_chat": true},
	}}
	buildSign := &fakeBuildSigningChecker{
		appByRepo:        map[string]string{"repo_alpha": "guild-hall"},
		protectedRefs:    map[string]bool{"main": true, "v1.4.0": true},
		confirmedAccount: map[string]bool{"apple": true, "google_play": true},
		playInternal:     false,
		windowsProvider:  "none",
	}
	gitP := &fakeGitPort{
		pushCheck: GitPushCheckResult{
			LockResource: "branch:repo_alpha:gh/alpha/thr_1",
			FencingToken: 7,
			CommitSHAs:   []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		},
		prCheck: GitPRCheckResult{
			RepositoryID:      "repo_alpha",
			PRNumber:          42,
			BelongsToThread:   true,
			HumanRequested:    true,
			RequiredChecksOK:  true,
			ReviewCheckStatus: "success",
			LockResource:      "branch:repo_alpha:gh/alpha/thr_1",
			FencingToken:      7,
		},
	}
	devinfoP := newFakeDevinfoPort()

	cfg := Config{
		ListenAddr:         "127.0.0.1:8481",
		Caps:               limits.For(limits.Lean, limits.DiskNormal),
		DisableOutboxWait:  !opt.startOutbox,
		OutboxWait:         2 * time.Second,
		OutboxPollInterval: 5 * time.Millisecond,
	}
	if opt.cfgModifier != nil {
		opt.cfgModifier(&cfg)
	}

	srv, err := NewServer(cfg, Deps{
		Tokens:       tokStore,
		Policy:       pol,
		Audit:        AuditLogAdapter(aud),
		Outbox:       OutboxEngineAdapter(st, obEng),
		Blobs:        BlobStoreAdapter(bs),
		Metrics:      promMet,
		Clock:        clk,
		FeishuTokens: feishuTok,
		FeishuReader: feishuRd,
		ProjectScope: projScope,
		ThreadInfo:   fb,
		GuildHall:    fb,
		BuildQueue:   bq,
		BuildSigning: buildSign,
		Git:          gitP,
		Backlog:      fb,
		Reporter:     fb,
		Devinfo:      devinfoP,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	env := &testEnv{
		t:            t,
		dir:          dir,
		clock:        clk,
		store:        st,
		audit:        aud,
		policy:       pol,
		tokenStore:   tokStore,
		outboxReg:    obReg,
		outbox:       obEng,
		blobs:        bs,
		buildq:       bq,
		metricsReg:   metReg,
		promMetrics:  promMet,
		fallback:     fb,
		feishuTokens: feishuTok,
		feishuReader: feishuRd,
		projectScope: projScope,
		buildSigning: buildSign,
		gitPort:      gitP,
		devinfoPort:  devinfoP,
		server:       srv,
		ts:           ts,
	}
	envRef = env
	env.seedFixtures()
	return env
}

func (e *testEnv) seedFixtures() {
	e.t.Helper()
	ctx := context.Background()
	nowMs := e.clock.Now().UTC().UnixMilli()
	err := e.store.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES (?, ?, ?, ?)`, []any{"org_1", "Acme", "company", nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, feishu_group_id, feishu_base_app, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				[]any{"prj_alpha", "org_1", "Alpha", "active", "hermes", "oc_alpha_chat", "app_base_alpha", nowMs}},
			{`INSERT INTO repository (id, project_id, remote_url, default_branch, bare_path) VALUES (?, ?, ?, ?, ?)`,
				[]any{"repo_alpha", "prj_alpha", "https://github.com/acme/alpha.git", "main", "/tmp/alpha.git"}},

			// Members: lead, developer, basic member, executive (read-only), deactivated member.
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`, []any{"mem_lead", "ou_lead", "Lead Alice"}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`, []any{"mem_dev", "ou_dev", "Dev Bob"}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`, []any{"mem_basic", "ou_basic", "Member Carol"}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`, []any{"mem_exec", "ou_exec", "Exec Dave"}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'deactivated')`, []any{"mem_deact", "ou_deact", "Former Eve"}},

			// Role grants (V6-1)
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, 'member', 'all', 'system', ?)`, []any{"mem_lead", nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, 'lead', 'project:prj_alpha', 'system', ?)`, []any{"mem_lead", nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, 'member', 'all', 'system', ?)`, []any{"mem_dev", nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, 'developer', 'project:prj_alpha', 'system', ?)`, []any{"mem_dev", nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, 'member', 'all', 'system', ?)`, []any{"mem_basic", nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES (?, 'executive', 'all', 'system', ?)`, []any{"mem_exec", nowMs}},

			// Project membership
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_lead')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_dev')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_alpha', 'mem_basic')`, nil},

			// Shared and private threads
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, repository_id, branch, last_seq, created_at, updated_at)
			  VALUES ('thr_shared', 'prj_alpha', 'shared', 'mem_dev', 'Shared Thread', 'Active', 'repo_alpha', 'gh/alpha/thr_shared', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_private', NULL, 'private', 'mem_lead', 'Lead Secret Notes', 'Active', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO turn (id, thread_id, initiator_id, cosender_ids, state, backend, profile, started_at)
			  VALUES ('trn_1', 'thr_shared', 'mem_dev', '[]', 'Running', 'hermes', 'coordinator', ?)`, []any{nowMs}},

			// Daily log, run, and ledger buckets for reporter tests
			{`INSERT INTO daily_log_entry (id, project_id, day, kind, ref, body) VALUES ('dlg_1', 'prj_alpha', '2026-12-13', 'commit', 'abc123', 'Implemented MCP server')`, nil},
			{`INSERT INTO run (id, kind, ref_id, initiator_id, state, started_at, summary) VALUES ('run_1', 'report', 'prj_alpha', 'system', 'Completed', ?, 'Daily brief ready')`, []any{nowMs}},
			{`INSERT INTO ledger_bucket (member_id, bucket_start, active, prompts, turns) VALUES ('mem_dev', ?, 45, 12, 8)`, []any{nowMs - 3600_000}},
			{`INSERT INTO ledger_bucket (member_id, bucket_start, active, prompts, turns) VALUES ('mem_lead', ?, 30, 5, 4)`, []any{nowMs - 1800_000}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.sql, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		e.t.Fatalf("seedFixtures: %v", err)
	}
}

func (e *testEnv) issueToken(req turns.IssueTokenRequest) string {
	e.t.Helper()
	if req.TurnID == "" && req.RunID == "" {
		req.TurnID = "trn_test"
	}
	sec, _, err := e.tokenStore.Issue(context.Background(), req)
	if err != nil {
		e.t.Fatalf("tokenStore.Issue: %v", err)
	}
	return sec.Value()
}

type httpRPCResp struct {
	Status int
	Body   []byte
	RPC    jsonRPCResponse
}

func (e *testEnv) postRaw(token string, body []byte) httpRPCResp {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.ts.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		e.t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("Do: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("ReadAll: %v", err)
	}
	out := httpRPCResp{Status: resp.StatusCode, Body: raw}
	if len(raw) > 0 && raw[0] == '{' {
		_ = json.Unmarshal(raw, &out.RPC)
	}
	return out
}

func (e *testEnv) postRPC(token, method string, params any) httpRPCResp {
	e.t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		e.t.Fatalf("marshal rpc: %v", err)
	}
	return e.postRaw(token, raw)
}

type decodedToolCall struct {
	HTTPStatus int
	IsError    bool
	Structured map[string]any
	ErrorObj   map[string]any
	RawText    string
	RPCError   *jsonRPCError
}

func (e *testEnv) callTool(token, toolName string, args map[string]any) decodedToolCall {
	e.t.Helper()
	resp := e.postRPC(token, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	out := decodedToolCall{
		HTTPStatus: resp.Status,
		RPCError:   resp.RPC.Error,
	}
	if resp.RPC.Result != nil {
		b, _ := json.Marshal(resp.RPC.Result)
		var tr mcpToolCallResult
		if err := json.Unmarshal(b, &tr); err == nil {
			out.IsError = tr.IsError
			if len(tr.Content) > 0 {
				out.RawText = tr.Content[0].Text
			}
			if m, ok := tr.StructuredContent.(map[string]any); ok {
				out.Structured = m
				if eo, ok := m["error"].(map[string]any); ok {
					out.ErrorObj = eo
				}
			}
		}
	}
	return out
}

func (e *testEnv) listToolNames(token string) (int, []string) {
	e.t.Helper()
	resp := e.postRPC(token, "tools/list", map[string]any{})
	if resp.Status != http.StatusOK || resp.RPC.Result == nil {
		return resp.Status, nil
	}
	b, _ := json.Marshal(resp.RPC.Result)
	var parsed struct {
		Tools []MCPToolDescriptor `json:"tools"`
	}
	_ = json.Unmarshal(b, &parsed)
	names := make([]string, 0, len(parsed.Tools))
	for _, t := range parsed.Tools {
		names = append(names, t.Name)
	}
	return resp.Status, names
}

func (e *testEnv) queryAllAuditRows() []audit.Record {
	e.t.Helper()
	var rows []audit.Record
	err := e.store.Read(context.Background(), func(r *store.Reader) error {
		q, err := r.QueryContext(context.Background(), `SELECT seq, at, actor, action, target, details FROM audit ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = q.Close() }()
		for q.Next() {
			var rec audit.Record
			var det string
			if err := q.Scan(&rec.Seq, &rec.At, &rec.Actor, &rec.Action, &rec.Target, &det); err != nil {
				return err
			}
			rec.Details = json.RawMessage(det)
			rows = append(rows, rec)
		}
		return q.Err()
	})
	if err != nil {
		e.t.Fatalf("queryAllAuditRows: %v", err)
	}
	return rows
}

func (e *testEnv) countOutboxRows() int {
	e.t.Helper()
	list, err := e.outbox.List(context.Background(), outbox.ListFilter{})
	if err != nil {
		e.t.Fatalf("outbox.List: %v", err)
	}
	return len(list)
}

// =========================================================================
// External service fakes (only external services mocked, per AGENTS.md §4)
// =========================================================================

type fakeFeishuTokenBroker struct {
	mu     sync.Mutex
	tokens map[string]string
	errFor map[string]error
}

func (f *fakeFeishuTokenBroker) GetFeishuUserToken(_ context.Context, memberID string) (tokens.FeishuHandout, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.errFor != nil {
		if err, ok := f.errFor[memberID]; ok {
			return tokens.FeishuHandout{}, err
		}
	}
	raw, ok := f.tokens[memberID]
	if !ok {
		return tokens.FeishuHandout{}, tokens.ErrTokenNotFound
	}
	return tokens.FeishuHandout{
		MemberID: memberID,
		Token:    secrets.NewSecret(raw),
	}, nil
}

type fakeFeishuReader struct {
	mu           sync.Mutex
	lastMemberID string
	lastTokenLen int
	largePayload string
}

func (f *fakeFeishuReader) record(tok tokens.FeishuHandout) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastMemberID = tok.MemberID
	f.lastTokenLen = len(tok.Token.Value())
}

func (f *fakeFeishuReader) QueryBase(_ context.Context, tok tokens.FeishuHandout, in FeishuBaseQueryInput) (any, error) {
	f.record(tok)
	return map[string]any{"app_token": in.AppToken, "table_id": in.TableID, "records": []any{map[string]any{"id": "rec_1"}}}, nil
}

func (f *fakeFeishuReader) ReadDoc(_ context.Context, tok tokens.FeishuHandout, docID string) (any, error) {
	f.record(tok)
	content := "Document body for " + docID
	if f.largePayload != "" {
		content = f.largePayload
	}
	return map[string]any{"doc_id": docID, "content": content}, nil
}

func (f *fakeFeishuReader) SearchDrive(_ context.Context, tok tokens.FeishuHandout, in FeishuDriveSearchInput) (any, error) {
	f.record(tok)
	return map[string]any{"query": in.Query, "files": []any{map[string]any{"token": "drv_1", "name": "Design.docx"}}}, nil
}

func (f *fakeFeishuReader) ReadCalendar(_ context.Context, tok tokens.FeishuHandout, in FeishuCalendarReadInput) (any, error) {
	f.record(tok)
	return map[string]any{"events": []any{map[string]any{"id": "evt_1", "start": in.StartTime}}}, nil
}

func (f *fakeFeishuReader) ReadTasks(_ context.Context, tok tokens.FeishuHandout, _ FeishuTasksReadInput) (any, error) {
	f.record(tok)
	return map[string]any{"tasks": []any{map[string]any{"id": "tsk_1", "summary": "Ship WP-105"}}}, nil
}

func (f *fakeFeishuReader) ReadChat(_ context.Context, tok tokens.FeishuHandout, in FeishuChatReadInput) (any, error) {
	f.record(tok)
	return map[string]any{"chat_id": in.ChatID, "name": "Alpha Team"}, nil
}

func (f *fakeFeishuReader) ReadMessages(_ context.Context, tok tokens.FeishuHandout, in FeishuChatReadInput) (any, error) {
	f.record(tok)
	return map[string]any{"chat_id": in.ChatID, "messages": []any{map[string]any{"id": "om_1", "text": "hello"}}}, nil
}

type fakeProjectScope struct {
	allowedChats map[string]map[string]bool
}

func (f *fakeProjectScope) ChatInProjectScope(_ context.Context, projectID, chatID string) (bool, error) {
	if m, ok := f.allowedChats[projectID]; ok {
		return m[chatID], nil
	}
	return false, nil
}

type fakeBuildSigningChecker struct {
	appByRepo        map[string]string
	protectedRefs    map[string]bool
	confirmedAccount map[string]bool
	playInternal     bool
	windowsProvider  string
}

func (f *fakeBuildSigningChecker) AppKeyForRepo(_ context.Context, repoID, _ string) (string, error) {
	return f.appByRepo[repoID], nil
}

func (f *fakeBuildSigningChecker) IsProtectedOrReleaseRef(_ context.Context, _, ref string) (bool, error) {
	return f.protectedRefs[ref], nil
}

func (f *fakeBuildSigningChecker) DeveloperAccountConfirmed(_ context.Context, platform string) (bool, error) {
	return f.confirmedAccount[platform], nil
}

func (f *fakeBuildSigningChecker) PlayInternalEnabled(_ context.Context) (bool, error) {
	return f.playInternal, nil
}

func (f *fakeBuildSigningChecker) WindowsSigningProvider(_ context.Context) (string, error) {
	return f.windowsProvider, nil
}

type fakeGitPort struct {
	pushCheck   GitPushCheckResult
	pushErr     error
	openPRNum   int
	openPRURL   string
	openPRFound bool
	prCheck     GitPRCheckResult
}

func (f *fakeGitPort) Status(_ context.Context, repoID, _, branch string) (GitStatusResult, error) {
	return GitStatusResult{RepositoryID: repoID, Branch: branch, HeadSHA: "1234567", Clean: true}, nil
}

func (f *fakeGitPort) Diff(_ context.Context, _ GitDiffInput) (string, error) {
	return "diff --git a/main.go b/main.go\n+fmt.Println(\"ok\")\n", nil
}

func (f *fakeGitPort) Branch(_ context.Context, in GitBranchInput) (any, error) {
	return map[string]any{"branch": in.ThreadBranch, "action": in.Action}, nil
}

func (f *fakeGitPort) VerifyPush(_ context.Context, _ GitPushCheckInput) (GitPushCheckResult, error) {
	return f.pushCheck, f.pushErr
}

func (f *fakeGitPort) FindOpenPRForBranch(_ context.Context, _, _ string) (int, string, bool, error) {
	return f.openPRNum, f.openPRURL, f.openPRFound, nil
}

func (f *fakeGitPort) VerifyPR(_ context.Context, _, _, _ string, prNumber int, _ bool) (GitPRCheckResult, error) {
	res := f.prCheck
	if res.PRNumber == 0 {
		res.PRNumber = prNumber
	}
	return res, nil
}

type fakeDevinfoPort struct {
	projectApps map[string]map[string]bool
	files       map[string]string
	commit      string
}

func newFakeDevinfoPort() *fakeDevinfoPort {
	return &fakeDevinfoPort{
		projectApps: map[string]map[string]bool{
			"prj_alpha": {"guild-hall": true},
		},
		commit: "deadbeef1234567890",
		files: map[string]string{
			"registry/apps/guild-hall.yaml": strings.TrimSpace(`
key: guild-hall
display_name:
  en: Guild Hall
  zh-Hans: 百工坊
owners:
  - member:taylor
apple:
  team_id: ABCDE12345
  bundle_ids:
    ios: com.example.guildhall
    macos: com.example.guildhall.mac
  capabilities:
    - push
  match_types:
    - development
    - appstore
android:
  application_id: com.example.guildhall
  upload_keystore: android/keystores/guild-hall-upload.jks.sops
windows:
  identity_name: Example.GuildHall
  distribution: sideload
versioning:
  marketing: "1.4.0"
  build_counter: guild-hall
environments:
  - dev
  - staging
  - prod
`),
			"registry/devices/apple-devices.yaml": strings.TrimSpace(`
membership_year_start: "2026-01-01"
devices:
  - udid: "00008130-0011223344556677"
    name: "Taylor iPhone"
    model: "iPhone17,1"
    type: "iphone"
    owner: "member:taylor"
    added: "2026-12-01"
`),
			"registry/environments.yaml": strings.TrimSpace(`
environments:
  dev:
    api_base_url: "https://dev.api.example.com"
    push_environment: "development"
  staging:
    api_base_url: "https://staging.api.example.com"
    push_environment: "development"
  prod:
    api_base_url: "https://api.example.com"
    push_environment: "production"
`),
		},
	}
}

func (f *fakeDevinfoPort) ProjectAllowsAppKey(_ context.Context, projectID, appKey string) (bool, error) {
	if m, ok := f.projectApps[projectID]; ok {
		return m[appKey], nil
	}
	return false, nil
}

func (f *fakeDevinfoPort) ReadRegistryFile(_ context.Context, p string) ([]byte, string, bool, error) {
	if content, ok := f.files[p]; ok {
		return []byte(content), f.commit, true, nil
	}
	return nil, f.commit, false, nil
}
