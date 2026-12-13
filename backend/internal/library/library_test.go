package library_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/automation"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/library"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type libEnv struct {
	ctx     context.Context
	clk     *testkit.FakeClock
	st      *store.Store
	alog    *audit.Log
	pol     *policy.Engine
	autoSvc *automation.Service
	svc     *library.Service
	handler *library.Handler
}

func newLibEnv(t *testing.T) *libEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))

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

	autoSvc, err := automation.New(st, automation.Config{Location: time.UTC}, automation.Deps{
		Policy: automation.NewPolicyAuthorizer(pol),
		Audit:  automation.NewAuditLogSink(alog),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("automation.New: %v", err)
	}

	svc, err := library.New(st, library.Config{}, library.Deps{
		Policy:      library.NewPolicyAuthorizer(pol),
		Audit:       library.NewAuditLogSink(alog),
		Automations: library.NewAutomationDraftCreator(autoSvc),
		Now:         clk.Now,
	})
	if err != nil {
		t.Fatalf("library.New: %v", err)
	}

	nowMs := clk.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Org One', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_1', 'org_1', 'Project One', 'dev', 'hermes', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_owner', 'ou_owner', 'Owner', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_alice', 'ou_alice', 'Alice', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_bob', 'ou_bob', 'Bob', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'super_admin', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_owner', 'member', 'all', 'seed', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'member', 'all', 'mem_owner', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_alice', 'builder', 'project:prj_1', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_alice', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_bob', 'member', 'all', 'mem_admin', ?, 'seed')`, []any{nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_1', 'mem_alice')`, nil},
			{`INSERT INTO project_member (project_id, member_id) VALUES ('prj_1', 'mem_bob')`, nil},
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

	return &libEnv{
		ctx:     ctx,
		clk:     clk,
		st:      st,
		alog:    alog,
		pol:     pol,
		autoSvc: autoSvc,
		svc:     svc,
		handler: library.NewHandler(svc),
	}
}

func TestLibraryTemplateCRUDVersioningSearchAndInstantiation(t *testing.T) {
	e := newLibEnv(t)

	// Create project-scoped prompt template.
	pTpl, err := e.svc.CreateTemplate(e.ctx, library.CreateTemplateInput{
		ActorID:     "mem_alice",
		Kind:        library.TemplateKindPrompt,
		ScopeKind:   library.ScopeKindProject,
		ScopeID:     "prj_1",
		Name:        "Code Review Prompt",
		Description: "Standard PR review checklist",
		Body:        "Review PR {{pr_number}} focusing on {{focus_area}}.",
		Tags:        []string{"Review", "PR", "review"},
	})
	if err != nil {
		t.Fatalf("CreateTemplate prompt: %v", err)
	}
	if pTpl.Version != 1 || len(pTpl.Tags) != 2 || len(pTpl.Variables) != 2 {
		t.Fatalf("unexpected created prompt template: %+v", pTpl)
	}

	// Update template -> v2 with history snapshot; stale version fails with ErrVersionConflict.
	if _, err := e.svc.UpdateTemplate(e.ctx, library.UpdateTemplateInput{
		ActorID:         "mem_alice",
		ID:              pTpl.ID,
		ExpectedVersion: 99,
		Body:            "Stale",
	}); !errors.Is(err, library.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}

	pTplV2, err := e.svc.UpdateTemplate(e.ctx, library.UpdateTemplateInput{
		ActorID:         "mem_alice",
		ID:              pTpl.ID,
		ExpectedVersion: 1,
		Body:            "Review PR {{pr_number}} focusing on {{focus_area}} and tests.",
		Tags:            []string{"review", "pr", "quality"},
	})
	if err != nil {
		t.Fatalf("UpdateTemplate: %v", err)
	}
	if pTplV2.Version != 2 || len(pTplV2.History) != 1 || pTplV2.History[0].Version != 1 {
		t.Fatalf("expected version 2 with v1 in history, got %+v", pTplV2)
	}

	// Create org-scoped workflow template (admin only).
	wfBody := `{"triggers":[{"kind":"manual"}],"steps":[{"id":"s1","name":"Check","kind":"hermes","prompt":"Check {{service}} health"}]}`
	if _, err := e.svc.CreateTemplate(e.ctx, library.CreateTemplateInput{
		ActorID:   "mem_bob",
		Kind:      library.TemplateKindWorkflow,
		ScopeKind: library.ScopeKindOrg,
		ScopeID:   "org_1",
		Name:      "Denied Org WF",
		Body:      wfBody,
	}); !errors.Is(err, library.ErrRoleDenied) {
		t.Fatalf("expected ErrRoleDenied for plain member creating org template, got %v", err)
	}

	wfTpl, err := e.svc.CreateTemplate(e.ctx, library.CreateTemplateInput{
		ActorID:   "mem_admin",
		Kind:      library.TemplateKindWorkflow,
		ScopeKind: library.ScopeKindOrg,
		ScopeID:   "org_1",
		Name:      "Service Health Workflow",
		Body:      wfBody,
		Tags:      []string{"ops", "health"},
	})
	if err != nil {
		t.Fatalf("CreateTemplate workflow: %v", err)
	}

	// Search by tag & query including org templates for prj_1.
	found, err := e.svc.SearchTemplates(e.ctx, library.SearchTemplatesInput{
		ActorID:    "mem_alice",
		ScopeKind:  library.ScopeKindProject,
		ScopeID:    "prj_1",
		IncludeOrg: true,
		Tags:       []string{"ops"},
		Query:      "health",
	})
	if err != nil || len(found.Templates) != 1 || found.Templates[0].ID != wfTpl.ID {
		t.Fatalf("SearchTemplates unexpected: %+v err=%v", found, err)
	}

	// Instantiate prompt template into a new shared thread (missing variable fails).
	if _, err := e.svc.InstantiateIntoThread(e.ctx, library.InstantiateThreadInput{
		ActorID:    "mem_alice",
		TemplateID: pTpl.ID,
		ProjectID:  "prj_1",
		Variables:  map[string]string{"pr_number": "42"},
	}); !errors.Is(err, library.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for missing variable, got %v", err)
	}

	instThr, err := e.svc.InstantiateIntoThread(e.ctx, library.InstantiateThreadInput{
		ActorID:    "mem_alice",
		TemplateID: pTpl.ID,
		ProjectID:  "prj_1",
		Variables:  map[string]string{"pr_number": "42", "focus_area": "concurrency"},
	})
	if err != nil {
		t.Fatalf("InstantiateIntoThread: %v", err)
	}
	if !strings.Contains(instThr.RenderedText, "PR 42") || instThr.ReuseCount != 1 || instThr.ThreadID == "" {
		t.Fatalf("unexpected thread instantiation: %+v", instThr)
	}

	// Instantiate workflow template into a real Draft automation in prj_1!
	instAut, err := e.svc.InstantiateIntoAutomation(e.ctx, library.InstantiateAutomationInput{
		ActorID:    "mem_alice",
		TemplateID: wfTpl.ID,
		ProjectID:  "prj_1",
		Variables:  map[string]string{"service": "guildd"},
	})
	if err != nil {
		t.Fatalf("InstantiateIntoAutomation: %v", err)
	}
	if instAut.AutomationID == "" || instAut.State != automation.StateDraft || instAut.ReuseCount != 1 {
		t.Fatalf("unexpected automation instantiation: %+v", instAut)
	}

	// Verify Connect RPC ListAgents, ListSkills, ListPrompts, GetPromptStats.
	authCtx := identity.WithSession(e.ctx, identity.Session{MemberID: "mem_alice"})
	agentsResp, err := e.handler.ListAgents(authCtx, &v1.ListAgentsRequest{ProjectId: "prj_1"})
	if err != nil || len(agentsResp.GetAgents()) < 3 {
		t.Fatalf("ListAgents unexpected: %+v err=%v", agentsResp, err)
	}
	skillsResp, err := e.handler.ListSkills(authCtx, &v1.ListSkillsRequest{ProjectId: "prj_1"})
	if err != nil || len(skillsResp.GetSkills()) < 2 {
		t.Fatalf("ListSkills unexpected: %+v err=%v", skillsResp, err)
	}
	promptsResp, err := e.handler.ListPrompts(authCtx, &v1.ListPromptsRequest{ProjectId: "prj_1", Query: "concurrency"})
	if err != nil {
		t.Fatalf("ListPrompts: %v", err)
	}
	_ = promptsResp

	if err := e.svc.RecordPromptOutcome(e.ctx, pTpl.ID, instThr.ThreadID, false, true); err != nil {
		t.Fatalf("RecordPromptOutcome: %v", err)
	}
	statsResp, err := e.handler.GetPromptStats(authCtx, &v1.GetPromptStatsRequest{PromptItemId: pTpl.ID})
	if err != nil {
		t.Fatalf("GetPromptStats: %v", err)
	}
	if statsResp.GetPrompt().GetReuseCount() != 1 || statsResp.GetPrompt().GetSuccessCount() != 1 || statsResp.GetSuccessRate() != 1.0 {
		t.Fatalf("unexpected GetPromptStats: %+v", statsResp)
	}
	if len(statsResp.GetRecentThreadIds()) != 1 || statsResp.GetRecentThreadIds()[0] != instThr.ThreadID {
		t.Fatalf("expected recent_thread_ids=[%s], got %v", instThr.ThreadID, statsResp.GetRecentThreadIds())
	}

	// Delete template cleanly.
	if err := e.svc.DeleteTemplate(e.ctx, "mem_alice", pTpl.ID, pTplV2.Version); err != nil {
		t.Fatalf("DeleteTemplate: %v", err)
	}
	if _, err := e.svc.GetTemplate(e.ctx, "mem_alice", pTpl.ID); !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestP12PromptStatisticsExcludesPrivateThreadsForAllRolesIncludingOwner(t *testing.T) {
	e := newLibEnv(t)
	nowMs := e.clk.Now().UTC().UnixMilli()
	privateSecretText := "TOP_SECRET_PRIVATE_PROMPT_NEVER_LEAK_998877"

	// Seed 2 shared threads (with 3 turns of known tokens & latencies) and 1 private thread
	// (with distinctive secret text, huge tokens, huge latency, and a starred prompt_item).
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_sh_1', 'prj_1', 'shared', 'mem_alice', 'Shared 1', 'open', 2, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			  VALUES ('thr_priv_secret', NULL, 'private', 'mem_alice', 'Alice Private', 'open', 1, ?, ?)`, []any{nowMs, nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
			  VALUES ('msg_sh_1', 'thr_sh_1', 1, 'mem_alice', 'cm1', 'prompt', 'ask', 'sent', 'Explain buildq routing', ?)`, []any{nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
			  VALUES ('msg_sh_2', 'thr_sh_1', 2, 'mem_bob', 'cm2', 'prompt', 'ask', 'sent', 'Check handover checklist', ?)`, []any{nowMs}},
			{`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, created_at)
			  VALUES ('msg_priv_1', 'thr_priv_secret', 1, 'mem_alice', 'cm3', 'prompt', 'ask', 'sent', ?, ?)`, []any{privateSecretText, nowMs}},
			// Shared turns: latencies 1000ms, 2000ms, 5000ms => exact median = 2000ms!
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, model, started_at, ended_at, tokens_in, tokens_out, cost_micro)
			  VALUES ('trn_sh_1', 'thr_sh_1', 'mem_alice', 'completed', 'hermes', 'claude-sonnet', ?, ?, 100, 50, 1000)`, []any{nowMs, nowMs + 1000}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, model, started_at, ended_at, tokens_in, tokens_out, cost_micro)
			  VALUES ('trn_sh_2', 'thr_sh_1', 'mem_bob', 'completed', 'hermes', 'claude-sonnet', ?, ?, 300, 150, 3000)`, []any{nowMs, nowMs + 2000}},
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, model, started_at, ended_at, tokens_in, tokens_out, cost_micro)
			  VALUES ('trn_sh_3', 'thr_sh_1', 'mem_alice', 'failed', 'codex', 'gpt-5', ?, ?, 500, 250, 5000)`, []any{nowMs, nowMs + 5000}},
			// Private turn with extreme values (999999 tokens, 999999ms latency) that MUST NOT affect stats!
			{`INSERT INTO turn (id, thread_id, initiator_id, state, backend, model, started_at, ended_at, tokens_in, tokens_out, cost_micro)
			  VALUES ('trn_priv_1', 'thr_priv_secret', 'mem_alice', 'completed', 'hermes', 'private-only-model', ?, ?, 999999, 888888, 777777)`, []any{nowMs, nowMs + 999999}},
			// Starred prompts: one shared, one private.
			{`INSERT INTO prompt_item (id, project_id, message_id, starred_by, reuse_count, success_count)
			  VALUES ('prm_sh_1', 'prj_1', 'msg_sh_1', 'mem_alice', 4, 3)`, nil},
			{`INSERT INTO prompt_item (id, project_id, message_id, starred_by, reuse_count, success_count)
			  VALUES ('prm_priv_1', NULL, 'msg_priv_1', 'mem_alice', 99, 99)`, nil},
			// Feedback: 1 positive on shared, 1 negative on private (must be ignored!).
			{`INSERT INTO feedback (message_id, member_id, rating, note) VALUES ('msg_sh_1', 'mem_bob', 1, 'great')`, nil},
			{`INSERT INTO feedback (message_id, member_id, rating, note) VALUES ('msg_priv_1', 'mem_alice', -1, 'private note')`, nil},
			// Ledger bucket counts.
			{`INSERT INTO ledger_bucket (member_id, bucket_start, active, prompts, turns) VALUES ('mem_alice', ?, 1, 5, 4)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(e.ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed stats db: %v", err)
	}

	// Owner and super_admin MUST receive permission_denied/private_thread on private prompt_item!
	if _, err := e.svc.GetPromptStats(e.ctx, "mem_owner", "prm_priv_1"); !errors.Is(err, library.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for owner reading private prompt stats, got %v", err)
	}
	if _, err := e.svc.GetPromptStats(e.ctx, "mem_admin", "prm_priv_1"); !errors.Is(err, library.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for admin reading private prompt stats, got %v", err)
	}

	// Project ListPrompts MUST NOT contain private prompt even for creator, owner, or admin!
	for _, viewer := range []string{"mem_alice", "mem_owner", "mem_admin"} {
		listed, err := e.svc.ListPrompts(e.ctx, library.ListPromptsInput{ActorID: viewer, ProjectID: "prj_1"})
		if err != nil {
			t.Fatalf("ListPrompts(%s): %v", viewer, err)
		}
		for _, p := range listed.Prompts {
			if p.ID == "prm_priv_1" || strings.Contains(p.Text, privateSecretText) {
				t.Fatalf("private prompt leaked into project ListPrompts for %s: %+v", viewer, p)
			}
		}
	}

	// P12 QueryPromptStatistics for owner & alice MUST exclude ALL private thread metrics!
	for _, viewer := range []string{"mem_owner", "mem_alice"} {
		stats, err := e.svc.QueryPromptStatistics(e.ctx, library.PromptStatsFilter{
			ActorID:   viewer,
			ProjectID: "prj_1",
		})
		if err != nil {
			t.Fatalf("QueryPromptStatistics(%s): %v", viewer, err)
		}
		if stats.TotalSharedPrompts != 2 {
			t.Fatalf("TotalSharedPrompts = %d, want 2", stats.TotalSharedPrompts)
		}
		if stats.TotalSharedTurns != 3 || stats.CompletedTurns != 2 || stats.FailedTurns != 1 {
			t.Fatalf("turn counts unexpected: total=%d completed=%d failed=%d", stats.TotalSharedTurns, stats.CompletedTurns, stats.FailedTurns)
		}
		if stats.Tokens.TotalIn != 900 || stats.Tokens.TotalOut != 450 || stats.Tokens.P50In != 300 || stats.Tokens.MaxIn != 500 {
			t.Fatalf("token distribution leaked private turn or wrong: %+v", stats.Tokens)
		}
		if _, leakedModel := stats.ByModel["private-only-model"]; leakedModel {
			t.Fatalf("private model leaked into ByModel: %+v", stats.ByModel)
		}
		if stats.MedianLatencyMs != 2000.0 || stats.LatencySampleCount != 3 {
			t.Fatalf("median latency = %v (samples=%d), want 2000 (samples=3)", stats.MedianLatencyMs, stats.LatencySampleCount)
		}
		if stats.PositiveFeedbackCount != 1 || stats.NegativeFeedbackCount != 0 {
			t.Fatalf("feedback counts leaked private thread: +%d -%d", stats.PositiveFeedbackCount, stats.NegativeFeedbackCount)
		}
		if stats.StarredPromptCount != 1 || stats.TotalTemplateReuses != 4 || stats.TotalTemplateSuccess != 3 {
			t.Fatalf("template usage leaked private prompt: %+v", stats)
		}
		raw, _ := json.Marshal(stats)
		if strings.Contains(string(raw), privateSecretText) || strings.Contains(string(raw), "thr_priv_secret") || strings.Contains(string(raw), "prm_priv_1") {
			t.Fatalf("private thread data leaked into P12 JSON payload: %s", string(raw))
		}
	}
}

func TestLibraryPrivateThreadInstantiationAndPagination(t *testing.T) {
	e := newLibEnv(t)
	nowMs := e.clk.Now().UTC().UnixMilli()

	// Seed a private thread owned by Alice.
	if err := e.st.Tx(e.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(e.ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, last_seq, created_at, updated_at)
			VALUES ('thr_alice_priv', NULL, 'private', 'mem_alice', 'Alice Scratch', 'open', 0, ?, ?)`, nowMs, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed private thread: %v", err)
	}

	tpl, err := e.svc.CreateTemplate(e.ctx, library.CreateTemplateInput{
		ActorID:   "mem_alice",
		Kind:      library.TemplateKindPrompt,
		ScopeKind: library.ScopeKindProject,
		ScopeID:   "prj_1",
		Name:      "Scratch Prompt",
		Body:      "Analyze {{topic}}",
		Tags:      []string{"analysis"},
	})
	if err != nil {
		t.Fatalf("CreateTemplate: %v", err)
	}

	// Bob CANNOT instantiate into Alice's private thread!
	if _, err := e.svc.InstantiateIntoThread(e.ctx, library.InstantiateThreadInput{
		ActorID:    "mem_bob",
		TemplateID: tpl.ID,
		ThreadID:   "thr_alice_priv",
		Variables:  map[string]string{"topic": "latency"},
	}); !errors.Is(err, library.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for Bob instantiating into Alice's private thread, got %v", err)
	}

	// Alice CAN instantiate into her own private thread, AND thr_alice_priv MUST NOT appear in recent_thread_ids!
	res, err := e.svc.InstantiateIntoThread(e.ctx, library.InstantiateThreadInput{
		ActorID:    "mem_alice",
		TemplateID: tpl.ID,
		ThreadID:   "thr_alice_priv",
		Variables:  map[string]string{"topic": "latency"},
	})
	if err != nil || res.ThreadID != "thr_alice_priv" || res.ReuseCount != 1 {
		t.Fatalf("Alice private instantiation failed: %+v err=%v", res, err)
	}
	stats, err := e.svc.GetPromptStats(e.ctx, "mem_bob", tpl.ID)
	if err != nil {
		t.Fatalf("GetPromptStats: %v", err)
	}
	for _, tid := range stats.RecentThreadIDs {
		if tid == "thr_alice_priv" {
			t.Fatalf("private thread ID leaked into GetPromptStats.RecentThreadIDs: %v", stats.RecentThreadIDs)
		}
	}

	// Pagination over multiple templates works deterministically.
	for i := 0; i < 3; i++ {
		if _, err := e.svc.CreateTemplate(e.ctx, library.CreateTemplateInput{
			ActorID:   "mem_alice",
			Kind:      library.TemplateKindPrompt,
			ScopeKind: library.ScopeKindProject,
			ScopeID:   "prj_1",
			Name:      "Paged Prompt " + string(rune('A'+i)),
			Body:      "Body " + string(rune('A'+i)),
			Tags:      []string{"paged"},
		}); err != nil {
			t.Fatalf("CreateTemplate paged %d: %v", i, err)
		}
	}
	p1, err := e.svc.SearchTemplates(e.ctx, library.SearchTemplatesInput{
		ActorID:   "mem_alice",
		ScopeKind: library.ScopeKindProject,
		ScopeID:   "prj_1",
		Tags:      []string{"paged"},
		PageSize:  2,
	})
	if err != nil || len(p1.Templates) != 2 || p1.NextPageToken == "" {
		t.Fatalf("page 1 unexpected: %+v err=%v", p1, err)
	}
	p2, err := e.svc.SearchTemplates(e.ctx, library.SearchTemplatesInput{
		ActorID:   "mem_alice",
		ScopeKind: library.ScopeKindProject,
		ScopeID:   "prj_1",
		Tags:      []string{"paged"},
		PageToken: p1.NextPageToken,
		PageSize:  2,
	})
	if err != nil || len(p2.Templates) != 1 || p2.NextPageToken != "" {
		t.Fatalf("page 2 unexpected: %+v err=%v", p2, err)
	}
}
