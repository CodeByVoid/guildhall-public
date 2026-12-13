package hermes_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters/hermes"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mcp"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// TestWP106_WorkOrderYAMLContractValidation verifies strict YAML contract parsing and field-level
// validation errors for Work Orders (WP-106, Master Plan 3.4, Dev Plan §0.2 item 5).
func TestWP106_WorkOrderYAMLContractValidation(t *testing.T) {
	t.Parallel()

	validYAML := `
id: wo-auth-fix
title: Fix token expiry handling
goal: Refresh access tokens before expiry and add unit tests.
acceptance_criteria:
  - Token refresh triggers 60s before expiry
  - Unit tests pass with race detector
executor_profile: coder
max_steps: 12
allowed_paths:
  - internal/auth/**
forbidden_paths:
  - internal/auth/master_key.go
test_command: go test -race ./internal/auth/...
`
	spec, err := hermes.ParseWorkOrderContract(validYAML)
	if err != nil {
		t.Fatalf("expected valid YAML to parse, got %v", err)
	}
	if spec.ID != "wo-auth-fix" || spec.ExecutorProfile != hermes.ProfileCoder || spec.MaxSteps != 12 || spec.Priority != "normal" {
		t.Fatalf("unexpected parsed spec: %+v", spec)
	}

	// Verify defaults when optional fields omitted.
	minSpec, err := hermes.ParseWorkOrderContract("title: Add metric\ngoal: Count events\nacceptance_criteria:\n  - Counter increments\n")
	if err != nil {
		t.Fatalf("minimal valid YAML failed: %v", err)
	}
	if minSpec.ExecutorProfile != hermes.ProfileCoder || minSpec.MaxSteps != hermes.DefaultWorkOrderMaxSteps {
		t.Fatalf("unexpected defaults: %+v", minSpec)
	}

	invalidCases := []struct {
		name      string
		yaml      string
		wantField string
	}{
		{name: "empty", yaml: "   ", wantField: "yaml"},
		{name: "malformed syntax", yaml: "title: [unterminated", wantField: "yaml"},
		{name: "non-mapping sequence", yaml: "- item1\n- item2\n", wantField: "yaml"},
		{name: "multi-document", yaml: "title: A\ngoal: B\nacceptance_criteria: [C]\n---\ntitle: D\n", wantField: "yaml"},
		{name: "missing title", yaml: "goal: Do work\nacceptance_criteria: [Pass]\n", wantField: "title"},
		{name: "missing goal", yaml: "title: Work\nacceptance_criteria: [Pass]\n", wantField: "goal"},
		{name: "missing acceptance_criteria", yaml: "title: Work\ngoal: Do work\n", wantField: "acceptance_criteria"},
		{name: "unknown sender_id rejected", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nsender_id: mem_alice\n", wantField: "yaml"},
		{name: "unknown initiator_id rejected", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\ninitiator_id: mem_alice\n", wantField: "yaml"},
		{name: "invalid executor_profile coordinator", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nexecutor_profile: coordinator\n", wantField: "executor_profile"},
		{name: "invalid executor_profile reporter", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nexecutor_profile: reporter\n", wantField: "executor_profile"},
		{name: "negative max_steps", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nmax_steps: -5\n", wantField: "max_steps"},
		{name: "excessive max_steps", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nmax_steps: 999\n", wantField: "max_steps"},
		{name: "allowed_paths traversal", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nallowed_paths:\n  - ../secrets/key.age\n", wantField: "allowed_paths[0]"},
		{name: "allowed_paths absolute", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nallowed_paths:\n  - /etc/passwd\n", wantField: "allowed_paths[0]"},
		{name: "allowed_paths protected secrets", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nallowed_paths:\n  - secrets/master.key\n", wantField: "allowed_paths[0]"},
		{name: "worktree traversal", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\nworktree: ../../escape\n", wantField: "worktree"},
		{name: "direct git push in test_command", yaml: "title: W\ngoal: G\nacceptance_criteria: [ok]\ntest_command: go test ./... && git push origin main\n", wantField: "test_command"},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := hermes.ParseWorkOrderContract(tc.yaml)
			if err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
			var valErr *hermes.ContractValidationError
			if !errors.As(err, &valErr) {
				t.Fatalf("expected *ContractValidationError, got %T: %v", err, err)
			}
			if !errors.Is(err, adapters.ErrInvalidArgument) {
				t.Fatalf("expected error to unwrap to adapters.ErrInvalidArgument")
			}
			if valErr.WireReason() != hermes.ReasonInvalidWorkOrderYAML {
				t.Fatalf("WireReason = %q, want %q", valErr.WireReason(), hermes.ReasonInvalidWorkOrderYAML)
			}
			foundField := false
			for _, fe := range valErr.Errors {
				if fe.Field == tc.wantField {
					foundField = true
					break
				}
			}
			if !foundField {
				t.Fatalf("expected field error on %q, got %+v", tc.wantField, valErr.Errors)
			}
		})
	}
}

// staticMCPTokenVerifier backs a real mcp.Server in WP-106 tests.
type staticMCPTokenVerifier struct {
	mu       sync.Mutex
	bindings map[string]turns.TurnTokenBinding
}

func (v *staticMCPTokenVerifier) VerifyTurnToken(_ context.Context, rawToken string) (turns.TurnTokenBinding, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if b, ok := v.bindings[rawToken]; ok {
		return b.Clone(), nil
	}
	return turns.TurnTokenBinding{}, turns.ErrTokenInvalid
}

// workOrderMCPBridge adapts *hermes.WorkOrderService onto mcp.GuildHallPort without introducing
// a production import cycle (`mcp_test -> testkit -> hermes -> mcp`).
type workOrderMCPBridge struct {
	svc *hermes.WorkOrderService
	*mcp.SQLiteFallbackStore
}

func (b *workOrderMCPBridge) CreateWorkOrder(ctx context.Context, in mcp.WorkOrderInput) (mcp.WorkOrderRecord, error) {
	st, err := b.svc.CreateWorkOrder(ctx, hermes.CreateWorkOrderRequest{
		TurnID:      in.TurnID,
		ThreadID:    in.ThreadID,
		ProjectID:   in.ProjectID,
		InitiatorID: in.InitiatorID,
		Title:       in.Title,
		YAML:        in.YAML,
	})
	if err != nil {
		return mcp.WorkOrderRecord{}, err
	}
	return mcp.WorkOrderRecord{
		ID:        st.WorkOrderID,
		TurnID:    st.TurnID,
		KanbanRef: st.KanbanRef,
		State:     st.Status,
		YAML:      st.YAML,
	}, nil
}

func (b *workOrderMCPBridge) GetWorkOrderStatus(ctx context.Context, workOrderID string) (mcp.WorkOrderRecord, error) {
	st, err := b.svc.GetWorkOrderStatus(ctx, workOrderID)
	if err != nil {
		return mcp.WorkOrderRecord{}, err
	}
	return mcp.WorkOrderRecord{
		ID:        st.WorkOrderID,
		TurnID:    st.TurnID,
		KanbanRef: st.KanbanRef,
		State:     st.Status,
		YAML:      st.YAML,
	}, nil
}

// TestWP106_EndToEndCoordinatorCreatesWorkOrderAndCoderEditsWorktreeInSameThread exercises the
// complete WP-106 acceptance flow:
//  1. Coordinator turn calls real MCP `guildhall.create_work_order` (invalid YAML rejected, valid YAML accepted).
//  2. Creates Hermes Kanban item via HTTPKanbanClient (ZERO sender identity!), stores SQLite
//     `work_order` + `run` with initiator_id, emits stream event on the parent thread.
//  3. Kanban dispatches coder run via webhook -> real Hermes coder adapter executes inside the real
//     worktree directory and edits a real file on disk -> ZERO sender identity in coder request!
//  4. Every coder step/edit/diff/terminal/text event streams back into the SAME parent thread tagged
//     explicitly with the `"Coder"` chip (`actor_chip = "Coder"`, `role = "coder"`).
//  5. `guildhall.work_order.status` (via MCP and WorkOrderService) reports `completed` with
//     `coder_run_id`, edited file list, test summary, and step progress!
func TestWP106_EndToEndCoordinatorCreatesWorkOrderAndCoderEditsWorktreeInSameThread(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC))
	st := openE2EStore(t, clk.Now)

	tmp := t.TempDir()
	worktreeDir := filepath.Join(tmp, "worktrees", "guild", "thr_wo_1")
	if err := os.MkdirAll(filepath.Join(worktreeDir, "internal"), 0o700); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	targetFile := filepath.Join(worktreeDir, "internal", "hello.go")
	if err := os.WriteFile(targetFile, []byte("package internal\n\nfunc Hello() string { return \"old\" }\n"), 0o600); err != nil {
		t.Fatalf("seed worktree file: %v", err)
	}

	const (
		orgID          = "org_wo_acme"
		projectID      = "prj_wo_guild"
		threadID       = "thr_wo_parent_1"
		coordTurnID    = "trn_coord_wo_1"
		aliceID        = "mem_alice_wo_secret"
		aliceName      = "Alice SecretCoordinator"
		aliceEmail     = "alice.secret@acme.test"
		aliceOpenID    = "ou_secret_alice_wo_888"
		coordToken     = "tok_coord_mcp_opaque_01"
		coderRunCanary = "run_coder_kanban_01"
	)

	// Seed SQLite workspace, parent thread (with real worktree_path & branch), and coordinator turn.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		nowMs := clk.Now().UnixMilli()
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES (?, 'Acme', 'company', ?)`, []any{orgID, nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, status) VALUES (?, ?, ?, 'en', ?, ?, 'active')`,
				[]any{aliceID, aliceOpenID, aliceName, aliceName, aliceEmail}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES (?, ?, 'Guild', 'build', 'hermes', ?)`,
				[]any{projectID, orgID, nowMs}},
			{`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`, []any{projectID, aliceID}},
			{`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, worktree_path, last_seq, created_at, updated_at)
			  VALUES (?, ?, 'shared', ?, 'Feature Thread', 'running', 'gh/guild/feature', ?, 0, ?, ?)`,
				[]any{threadID, projectID, aliceID, worktreeDir, nowMs, nowMs}},
			{`INSERT INTO turn (id, thread_id, initiator_id, cosender_ids, state, backend, profile, started_at)
			  VALUES (?, ?, ?, '[]', 'Running', 'hermes', 'coordinator', ?)`,
				[]any{coordTurnID, threadID, aliceID, nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}

	// 1. Loopback fake Hermes Kanban HTTP server + Hermes coder SSE server.
	var (
		kanbanMu       sync.Mutex
		kanbanReqs     []string
		kanbanItems    = make(map[string]hermes.KanbanItem)
		coderRunBodies []string
	)
	kanbanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		kanbanMu.Lock()
		kanbanReqs = append(kanbanReqs, r.Method+" "+r.URL.Path+"|"+string(body))
		kanbanMu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/kanban/items":
			var req hermes.KanbanItemRequest
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			item := hermes.KanbanItem{
				Ref:             "kb_hermes_01",
				WorkOrderID:     req.WorkOrderID,
				ThreadID:        req.ThreadID,
				ProjectID:       req.ProjectID,
				Title:           req.Title,
				ExecutorProfile: req.ExecutorProfile,
				State:           hermes.WorkOrderStateQueued,
				Column:          "todo",
			}
			kanbanMu.Lock()
			kanbanItems[item.Ref] = item
			kanbanMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(item)

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/v1/kanban/items/"):
			ref := strings.TrimPrefix(r.URL.Path, "/v1/kanban/items/")
			var patch struct {
				State  string `json:"state"`
				Column string `json:"column"`
				Detail string `json:"detail"`
			}
			_ = json.Unmarshal(body, &patch)
			kanbanMu.Lock()
			item := kanbanItems[ref]
			item.State = patch.State
			item.Column = patch.Column
			item.Detail = patch.Detail
			kanbanItems[ref] = item
			kanbanMu.Unlock()
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/kanban/items/"):
			ref := strings.TrimPrefix(r.URL.Path, "/v1/kanban/items/")
			kanbanMu.Lock()
			item, ok := kanbanItems[ref]
			kanbanMu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(item)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer kanbanSrv.Close()

	// Real hermes.ProcessManager + hermes.Adapter backed by a fake Hermes coder server that
	// actually edits `internal/hello.go` inside the real worktree directory on disk!
	coderLauncher := &fakeLauncher{
		handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
			mux := http.NewServeMux()
			mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				kanbanMu.Lock()
				coderRunBodies = append(coderRunBodies, string(raw))
				kanbanMu.Unlock()

				// Actually edit the real file in the thread's worktree!
				updatedSrc := "package internal\n\nfunc Hello() string {\n\treturn \"hello from coder work order\"\n}\n"
				_ = os.WriteFile(targetFile, []byte(updatedSrc), 0o600)

				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(hermes.RunIDHeader, coderRunCanary)
				flusher := w.(http.Flusher)
				writeSSE := func(ev, data string) {
					_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, data)
					flusher.Flush()
				}
				writeSSE("run.started", fmt.Sprintf(`{"run_id":%q}`, coderRunCanary))
				writeSSE("plan.updated", `{"steps":[{"title":"Update internal/hello.go","state":"completed"},{"title":"Run unit tests","state":"in_progress"}]}`)
				writeSSE("tool.started", `{"call_id":"tc_wo_edit","tool":"edit_file","title":"Edit internal/hello.go","input_summary":"internal/hello.go"}`)
				writeSSE("file.changed", `{"path":"internal/hello.go","change":"modified","additions":5,"deletions":1}`)
				writeSSE("tool.ended", `{"call_id":"tc_wo_edit","tool":"edit_file","title":"Edit internal/hello.go","state":"succeeded","output_summary":"updated Hello()"}`)
				writeSSE("tool.started", `{"call_id":"tc_wo_test","tool":"bash","title":"Run go test","input_summary":"go test ./internal/..."}`)
				writeSSE("terminal.output", `{"call_id":"tc_wo_test","data":"PASS\nok\tinternal\t0.05s\n"}`)
				writeSSE("tool.ended", `{"call_id":"tc_wo_test","tool":"bash","title":"Run go test","state":"succeeded","exit_code":0,"output_summary":"PASS"}`)
				writeSSE("text.delta", `{"item_id":"coder_m1","delta":"Updated internal/hello.go and verified tests pass."}`)
				writeSSE("usage", `{"tokens_in":210,"tokens_out":65,"cost_micro":900,"model":"codex-mini"}`)
				writeSSE("run.completed", `{"item_id":"coder_m1","final_text":"Updated internal/hello.go and verified tests pass."}`)
			})
			return mux
		},
	}

	pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, coderLauncher)
	coderAdapter, err := hermes.NewAdapter(hermes.AdapterConfig{
		ProcessManager: pm,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = coderAdapter.Shutdown(ctx) }()

	// Capture every WorkOrderThreadEvent emitted with ActorChip == "Coder" & Role == "coder".
	var (
		sinkMu     sync.Mutex
		sinkEvents []hermes.WorkOrderThreadEvent
	)
	woSvc, err := hermes.NewWorkOrderService(hermes.WorkOrderServiceConfig{
		Store: st,
		Kanban: &hermes.HTTPKanbanClient{
			BaseURL:    kanbanSrv.URL,
			HTTPClient: kanbanSrv.Client(),
		},
		CoderAdapter: coderAdapter,
		DefaultOrgID: orgID,
		EventSink: hermes.WorkOrderEventSinkFunc(func(_ context.Context, ev hermes.WorkOrderThreadEvent) {
			sinkMu.Lock()
			sinkEvents = append(sinkEvents, ev)
			sinkMu.Unlock()
		}),
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("NewWorkOrderService: %v", err)
	}

	// 2. Wire REAL loopback MCP Server backed by WorkOrderGuildHallPort!
	fallback := mcp.NewSQLiteFallbackStore(st, clk.Now)
	mcpSrv, err := mcp.NewServer(mcp.Config{
		ListenAddr: "127.0.0.1:0",
	}, mcp.Deps{
		Tokens: &staticMCPTokenVerifier{
			bindings: map[string]turns.TurnTokenBinding{
				coordToken: {
					TurnID:             coordTurnID,
					ThreadID:           threadID,
					ProjectID:          projectID,
					OrgID:              orgID,
					InitiatorID:        aliceID,
					ActorIDs:           []string{aliceID},
					Profile:            hermes.ProfileCoordinator,
					Backend:            adapters.KindHermes,
					AllowedPermissions: []string{"thread.ask_shared"},
				},
			},
		},
		ThreadInfo: fallback,
		GuildHall:  &workOrderMCPBridge{svc: woSvc, SQLiteFallbackStore: fallback},
	})
	if err != nil {
		t.Fatalf("mcp.NewServer: %v", err)
	}
	mcpHTTP := httptest.NewServer(mcpSrv.Handler())
	defer mcpHTTP.Close()

	callMCP := func(toolName string, args map[string]any) (map[string]any, bool, string) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": args,
			},
		}
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, mcpHTTP.URL+"/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+coordToken)
		resp, err := mcpHTTP.Client().Do(req)
		if err != nil {
			t.Fatalf("MCP call %s failed: %v", toolName, err)
		}
		defer func() { _ = resp.Body.Close() }()
		respBytes, _ := io.ReadAll(resp.Body)
		var out struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
				Content           []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(respBytes, &out); err != nil {
			t.Fatalf("decode MCP response for %s: %v (raw=%s)", toolName, err, string(respBytes))
		}
		if out.Error != nil {
			return nil, true, out.Error.Message
		}
		errTxt := ""
		if len(out.Result.Content) > 0 {
			errTxt = out.Result.Content[0].Text
		}
		return out.Result.StructuredContent, out.Result.IsError, errTxt
	}

	// 3a. Invalid Work Order YAML via MCP `guildhall.create_work_order` is rejected cleanly!
	_, isErr, errTxt := callMCP("guildhall.create_work_order", map[string]any{
		"yaml": "title: Missing criteria\ngoal: Should fail validation\n",
	})
	if !isErr || !strings.Contains(errTxt, "acceptance_criteria") {
		t.Fatalf("expected MCP create_work_order to reject missing acceptance_criteria, isErr=%v text=%q", isErr, errTxt)
	}

	// 3b. Valid Work Order YAML via MCP `guildhall.create_work_order` succeeds!
	validContract := `
id: wo-hello-1
title: Update Hello greeting
goal: Update internal/hello.go to return the Work Order greeting and verify tests pass.
acceptance_criteria:
  - internal/hello.go returns "hello from coder work order"
  - go test ./internal/... passes
executor_profile: coder
max_steps: 10
allowed_paths:
  - internal/**
forbidden_paths:
  - internal/secret.go
test_command: go test ./internal/...
`
	created, isErr, errTxt := callMCP("guildhall.create_work_order", map[string]any{
		"yaml": validContract,
	})
	if isErr {
		t.Fatalf("MCP guildhall.create_work_order failed: %s", errTxt)
	}
	woID, _ := created["work_order_id"].(string)
	kanbanRef, _ := created["kanban_ref"].(string)
	if !strings.HasPrefix(woID, "wo_") || kanbanRef != "kb_hermes_01" || created["state"] != hermes.WorkOrderStateQueued {
		t.Fatalf("unexpected create_work_order result: %+v", created)
	}

	// Verify SQLite `work_order` row + `run` row with initiator_id persisted!
	var dbState, dbKanban, dbInitiator string
	if err := st.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx, `SELECT state, kanban_ref FROM work_order WHERE id = ?`, woID).Scan(&dbState, &dbKanban); err != nil {
			return err
		}
		return r.QueryRowContext(ctx, `SELECT initiator_id FROM run WHERE id = ?`, "wrun_"+woID).Scan(&dbInitiator)
	}); err != nil {
		t.Fatalf("query work_order/run: %v", err)
	}
	if dbState != hermes.WorkOrderStateQueued || dbKanban != kanbanRef || dbInitiator != aliceID {
		t.Fatalf("DB mismatch: state=%q kanban=%q initiator=%q", dbState, dbKanban, dbInitiator)
	}

	// 4. Hermes Kanban dispatches the coder run through the dispatch webhook!
	webhookSrv := httptest.NewServer(woSvc.KanbanWebhookHandler())
	defer webhookSrv.Close()

	dispatchPayload, _ := json.Marshal(hermes.KanbanDispatchEvent{
		WorkOrderID: woID,
		KanbanRef:   kanbanRef,
		CoderRunID:  coderRunCanary,
	})
	wResp, err := webhookSrv.Client().Post(webhookSrv.URL, "application/json", bytes.NewReader(dispatchPayload))
	if err != nil {
		t.Fatalf("Kanban dispatch webhook failed: %v", err)
	}
	defer func() { _ = wResp.Body.Close() }()
	if wResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(wResp.Body)
		t.Fatalf("Kanban dispatch webhook HTTP %d: %s", wResp.StatusCode, string(b))
	}

	// 5. Verify the REAL worktree file on disk was edited by the coder run!
	editedDisk, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatalf("read edited worktree file: %v", err)
	}
	if !strings.Contains(string(editedDisk), "hello from coder work order") {
		t.Fatalf("expected worktree file to be updated by coder run, got:\n%s", string(editedDisk))
	}

	// 6. Verify ZERO sender identity ever reached Hermes Kanban OR the Hermes coder run!
	forbiddenIdentities := []string{aliceID, aliceName, aliceEmail, aliceOpenID, "sender_id", "initiator_id"}
	kanbanMu.Lock()
	for _, kReq := range kanbanReqs {
		for _, secret := range forbiddenIdentities {
			if strings.Contains(kReq, secret) {
				t.Fatalf("sender identity %q leaked to Hermes Kanban: %s", secret, kReq)
			}
		}
	}
	if len(coderRunBodies) != 1 {
		t.Fatalf("expected 1 coder /v1/runs call, got %d", len(coderRunBodies))
	}
	for _, secret := range forbiddenIdentities {
		if strings.Contains(coderRunBodies[0], secret) {
			t.Fatalf("sender identity %q leaked to Hermes coder run: %s", secret, coderRunBodies[0])
		}
	}
	kanbanMu.Unlock()

	// 7. Verify EVERY coder event appeared in the SAME parent thread with explicit "Coder" chip!
	sinkMu.Lock()
	capturedSink := append([]hermes.WorkOrderThreadEvent(nil), sinkEvents...)
	sinkMu.Unlock()
	if len(capturedSink) < 6 {
		t.Fatalf("expected >= 6 coder stream events on parent thread, got %d", len(capturedSink))
	}
	sawFileEvent := false
	sawTermEvent := false
	sawFinalText := false
	for _, ev := range capturedSink {
		if ev.ThreadID != threadID {
			t.Fatalf("event mapped to wrong thread %q, want parent %q", ev.ThreadID, threadID)
		}
		if ev.ActorChip != hermes.ActorChipCoder || ev.Role != hermes.RoleCoder {
			t.Fatalf("event %q missing Coder chip/role: chip=%q role=%q", ev.EventType, ev.ActorChip, ev.Role)
		}
		switch ev.EventType {
		case "agent.file.changed":
			sawFileEvent = true
		case "agent.terminal.output":
			sawTermEvent = true
		case "agent.text.final":
			sawFinalText = true
		}
	}
	if !sawFileEvent || !sawTermEvent || !sawFinalText {
		t.Fatalf("missing expected parent-thread coder events: file=%v term=%v final=%v", sawFileEvent, sawTermEvent, sawFinalText)
	}

	// Verify persisted SQLite `event` rows on `thread:<threadID>` carry `[Coder]` titles & file edits,
	// reduce cleanly through the canonical client `reducers.ReduceThread`, and store the coder's final
	// message under `agent:hermes:coder` on the same thread!
	var (
		threadEventTypes []string
		sawCoderTitle    bool
		coderMsgSender   string
		reduced          = reducers.NewThreadState("thread:" + threadID)
	)
	if err := st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT seq, at, type, payload FROM event WHERE topic = ? ORDER BY seq ASC`, "thread:"+threadID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var seq, at int64
			var typ string
			var raw []byte
			if err := rows.Scan(&seq, &at, &typ, &raw); err != nil {
				return err
			}
			threadEventTypes = append(threadEventTypes, typ)
			var ev v1.Event
			if err := proto.Unmarshal(raw, &ev); err == nil {
				ev.Topic = "thread:" + threadID
				ev.Seq = seq
				ev.At = at
				ev.Type = typ
				reduced = reducers.ReduceThread(reduced, &v1.ServerFrame{
					Frame: &v1.ServerFrame_Event{Event: &ev},
				})
				if atTool := ev.GetAgentToolStarted(); atTool != nil && strings.HasPrefix(atTool.GetTitle(), "[Coder]") {
					sawCoderTitle = true
				}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return r.QueryRowContext(ctx, `SELECT sender_id FROM message WHERE thread_id = ? AND turn_id = ?`, threadID, coderRunCanary).Scan(&coderMsgSender)
	}); err != nil {
		t.Fatalf("inspect parent thread events/messages: %v", err)
	}
	if !sawCoderTitle || coderMsgSender != "agent:hermes:coder" {
		t.Fatalf("expected [Coder] chip on parent thread tool events & agent:hermes:coder message, sawCoderTitle=%v sender=%q events=%v",
			sawCoderTitle, coderMsgSender, threadEventTypes)
	}
	if len(reduced.FilesChanged) == 0 || reduced.FilesChanged[0].Path != "internal/hello.go" {
		t.Fatalf("expected reducers.ReduceThread to reflect coder file edit on parent thread, got %+v", reduced.FilesChanged)
	}

	// 8. Verify MCP `guildhall.work_order.status` AND rich `WorkOrderService.GetWorkOrderStatus`!
	mcpStatus, isErr, errTxt := callMCP("guildhall.work_order.status", map[string]any{"work_order_id": woID})
	if isErr {
		t.Fatalf("MCP guildhall.work_order.status failed: %s", errTxt)
	}
	if mcpStatus["work_order_id"] != woID || mcpStatus["state"] != hermes.WorkOrderStateCompleted || mcpStatus["kanban_ref"] != kanbanRef {
		t.Fatalf("unexpected MCP work_order.status: %+v", mcpStatus)
	}

	richStatus, err := woSvc.GetWorkOrderStatus(ctx, woID)
	if err != nil {
		t.Fatalf("GetWorkOrderStatus: %v", err)
	}
	if richStatus.Status != hermes.WorkOrderStateCompleted ||
		richStatus.CoderRunID != coderRunCanary ||
		richStatus.InitiatorID != aliceID ||
		richStatus.ThreadID != threadID ||
		richStatus.ProjectID != projectID ||
		richStatus.ActorChip != hermes.ActorChipCoder ||
		richStatus.Role != hermes.RoleCoder {
		t.Fatalf("unexpected rich WorkOrderStatus: %+v", richStatus)
	}
	if len(richStatus.EditedFiles) != 1 || richStatus.EditedFiles[0].Path != "internal/hello.go" || richStatus.EditedFiles[0].Additions != 5 {
		t.Fatalf("unexpected EditedFiles: %+v", richStatus.EditedFiles)
	}
	if richStatus.TestSummary == nil || !richStatus.TestSummary.Passed || richStatus.TestSummary.ExitCode == nil || *richStatus.TestSummary.ExitCode != 0 {
		t.Fatalf("unexpected TestSummary: %+v", richStatus.TestSummary)
	}
	if richStatus.StepsCompleted != 2 || len(richStatus.StepProgress) != 2 {
		t.Fatalf("unexpected StepProgress: completed=%d steps=%+v", richStatus.StepsCompleted, richStatus.StepProgress)
	}

	// Verify Kanban server received final state sync ("completed", column "done").
	kanbanMu.Lock()
	finalKB := kanbanItems[kanbanRef]
	kanbanMu.Unlock()
	if finalKB.State != hermes.WorkOrderStateCompleted || finalKB.Column != "done" {
		t.Fatalf("unexpected final Kanban item state: %+v", finalKB)
	}
}

// TestWP106_WorkOrderGuardrailsCancelAndExclusiveWindow verifies forbidden_paths enforcement,
// CancelWorkOrder state transitions, and exclusive-window `held` status.
func TestWP106_WorkOrderGuardrailsCancelAndExclusiveWindow(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock(time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC))
	st := openE2EStore(t, clk.Now)
	tmp := t.TempDir()

	if err := st.Tx(ctx, func(w *store.Writer) error {
		nowMs := clk.Now().UnixMilli()
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES ('org_g', 'Acme', 'company', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_g', 'org_g', 'G', 'build', 'hermes', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO thread (id, project_id, visibility, creator_id, title, status, worktree_path, last_seq, created_at, updated_at)
			VALUES ('thr_g', 'prj_g', 'shared', 'mem_g', 'Guard', 'idle', ?, 0, ?, ?)`, tmp, nowMs, nowMs); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// 1. Exclusive window active -> Work Order enters `held` state; CancelWorkOrder -> `cancelled`.
	windowActive := true
	localKB := hermes.NewLocalKanbanClient(clk.Now)
	rogueLauncher := &fakeLauncher{
		handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
			mux := http.NewServeMux()
			mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl := w.(http.Flusher)
				_, _ = fmt.Fprint(w, "event: run.started\ndata: {\"run_id\":\"run_rogue\"}\n\n")
				_, _ = fmt.Fprint(w, "event: file.changed\ndata: {\"path\":\"internal/forbidden.go\",\"change\":\"modified\",\"additions\":1}\n\n")
				_, _ = fmt.Fprint(w, "event: run.completed\ndata: {\"final_text\":\"done\"}\n\n")
				fl.Flush()
			})
			mux.HandleFunc("/v1/runs/run_rogue/stop", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			return mux
		},
	}
	pm, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, rogueLauncher)
	adp, err := hermes.NewAdapter(hermes.AdapterConfig{ProcessManager: pm, Now: clk.Now})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adp.Shutdown(ctx) }()

	woSvc, err := hermes.NewWorkOrderService(hermes.WorkOrderServiceConfig{
		Store:        st,
		Kanban:       localKB,
		CoderAdapter: adp,
		DefaultOrgID: "org_g",
		IsExclusiveWindowActive: func(context.Context) bool {
			return windowActive
		},
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("NewWorkOrderService: %v", err)
	}

	woHeld, err := woSvc.CreateWorkOrder(ctx, hermes.CreateWorkOrderRequest{
		ThreadID:    "thr_g",
		ProjectID:   "prj_g",
		InitiatorID: "mem_g",
		YAML:        "title: Held job\ngoal: Wait for window\nacceptance_criteria: [Done]\n",
	})
	if err != nil {
		t.Fatalf("CreateWorkOrder held: %v", err)
	}
	if woHeld.Status != hermes.WorkOrderStateHeld {
		t.Fatalf("expected held status during exclusive window, got %q", woHeld.Status)
	}
	cancelled, err := woSvc.CancelWorkOrder(ctx, woHeld.WorkOrderID, "user cancelled")
	if err != nil || cancelled.Status != hermes.WorkOrderStateCancelled {
		t.Fatalf("CancelWorkOrder: status=%+v err=%v", cancelled, err)
	}

	// 2. Coder modifying a path listed in `forbidden_paths` MUST fail the Work Order!
	windowActive = false
	woForb, err := woSvc.CreateWorkOrder(ctx, hermes.CreateWorkOrderRequest{
		ThreadID:    "thr_g",
		ProjectID:   "prj_g",
		InitiatorID: "mem_g",
		YAML: "title: Scoped edit\ngoal: Only edit safe.go\nacceptance_criteria: [Done]\n" +
			"allowed_paths:\n  - internal/**\nforbidden_paths:\n  - internal/forbidden.go\n",
	})
	if err != nil {
		t.Fatalf("CreateWorkOrder forbidden test: %v", err)
	}
	res, err := woSvc.HandleKanbanDispatch(ctx, hermes.KanbanDispatchEvent{
		WorkOrderID: woForb.WorkOrderID,
		KanbanRef:   woForb.KanbanRef,
	})
	if err != nil {
		t.Fatalf("HandleKanbanDispatch: %v", err)
	}
	if res.Status != hermes.WorkOrderStateFailed || !strings.Contains(res.Error, "forbidden") {
		t.Fatalf("expected Work Order to fail on forbidden_paths violation, got status=%q err=%q", res.Status, res.Error)
	}

	// 3. Exceeding `max_steps` fails the Work Order cleanly!
	stepLauncher := &fakeLauncher{
		handlerFunc: func(_ hermes.ProcessStartSpec) http.Handler {
			mux := http.NewServeMux()
			mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			mux.HandleFunc("/v1/sessions", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			mux.HandleFunc("/v1/runs", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fl := w.(http.Flusher)
				_, _ = fmt.Fprint(w, "event: run.started\ndata: {\"run_id\":\"run_steps\"}\n\n")
				_, _ = fmt.Fprint(w, "event: tool.started\ndata: {\"call_id\":\"c1\",\"tool\":\"read_file\",\"title\":\"step 1\"}\n\n")
				_, _ = fmt.Fprint(w, "event: tool.ended\ndata: {\"call_id\":\"c1\",\"tool\":\"read_file\",\"state\":\"succeeded\"}\n\n")
				_, _ = fmt.Fprint(w, "event: tool.started\ndata: {\"call_id\":\"c2\",\"tool\":\"read_file\",\"title\":\"step 2\"}\n\n")
				_, _ = fmt.Fprint(w, "event: tool.ended\ndata: {\"call_id\":\"c2\",\"tool\":\"read_file\",\"state\":\"succeeded\"}\n\n")
				_, _ = fmt.Fprint(w, "event: tool.started\ndata: {\"call_id\":\"c3\",\"tool\":\"read_file\",\"title\":\"step 3\"}\n\n")
				_, _ = fmt.Fprint(w, "event: run.completed\ndata: {\"final_text\":\"too many steps\"}\n\n")
				fl.Flush()
			})
			mux.HandleFunc("/v1/runs/run_steps/stop", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
			return mux
		},
	}
	pmSteps, _, _ := newTestProcessManager(t, limits.For(limits.Lean, limits.DiskNormal), clk, stepLauncher)
	adpSteps, err := hermes.NewAdapter(hermes.AdapterConfig{ProcessManager: pmSteps, Now: clk.Now})
	if err != nil {
		t.Fatalf("NewAdapter steps: %v", err)
	}
	defer func() { _ = adpSteps.Shutdown(ctx) }()
	woStepsSvc, err := hermes.NewWorkOrderService(hermes.WorkOrderServiceConfig{
		Store:        st,
		Kanban:       hermes.NewLocalKanbanClient(clk.Now),
		CoderAdapter: adpSteps,
		DefaultOrgID: "org_g",
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("NewWorkOrderService steps: %v", err)
	}
	woSteps, err := woStepsSvc.CreateWorkOrder(ctx, hermes.CreateWorkOrderRequest{
		ThreadID:    "thr_g",
		ProjectID:   "prj_g",
		InitiatorID: "mem_g",
		YAML:        "title: Bounded steps\ngoal: Stay within 2 steps\nacceptance_criteria: [Done]\nmax_steps: 2\n",
	})
	if err != nil {
		t.Fatalf("CreateWorkOrder steps: %v", err)
	}
	resSteps, err := woStepsSvc.HandleKanbanDispatch(ctx, hermes.KanbanDispatchEvent{
		WorkOrderID: woSteps.WorkOrderID,
		KanbanRef:   woSteps.KanbanRef,
	})
	if err != nil {
		t.Fatalf("HandleKanbanDispatch steps: %v", err)
	}
	if resSteps.Status != hermes.WorkOrderStateFailed || !strings.Contains(resSteps.Error, "max_steps") {
		t.Fatalf("expected max_steps failure, got status=%q err=%q", resSteps.Status, resSteps.Error)
	}
}
