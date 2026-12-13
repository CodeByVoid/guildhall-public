package reports_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// ---------- test fixtures & fakes ----------

type testEnv struct {
	t      *testing.T
	store  *store.Store
	clock  *testkit.FakeClock
	audit  *audit.Log
	outbox *outbox.Engine
	reg    *metrics.Registry
	met    *reports.RegistryMetrics
}

func newTestEnv(t *testing.T, start time.Time) *testEnv {
	t.Helper()
	if start.IsZero() {
		start = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC) // Monday
	}
	clk := testkit.NewClock(start)
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	dbPath := filepath.Join(t.TempDir(), "reports.sqlite")
	st, err := store.Open(context.Background(), store.Options{
		Path: dbPath,
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(t.TempDir(), "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit log: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	obReg := outbox.DefaultRegistry()
	_ = obReg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(func(_ context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
		return outbox.ExecResult{Summary: "sent:" + req.SideEffect.Target}, nil
	}))
	obEng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: obReg,
		Audit:    outbox.NewAuditSink(auditLog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("open outbox engine: %v", err)
	}

	mReg := metrics.NewRegistry(metrics.Options{})
	rMet, err := reports.NewRegistryMetrics(mReg)
	if err != nil {
		t.Fatalf("register reports metrics: %v", err)
	}

	return &testEnv{
		t:      t,
		store:  st,
		clock:  clk,
		audit:  auditLog,
		outbox: obEng,
		reg:    mReg,
		met:    rMet,
	}
}

func (e *testEnv) seedOrgAndProject(orgID, projID, projName, feishuGroupID string) {
	e.t.Helper()
	nowMs := e.clock.Now().UTC().UnixMilli()
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(),
			`INSERT OR IGNORE INTO organization (id, name, kind, created_at) VALUES (?, ?, 'company', ?)`,
			orgID, "Org "+orgID, nowMs,
		); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(),
			`INSERT OR IGNORE INTO project (id, org_id, name, stage, default_backend, feishu_group_id, created_at)
			 VALUES (?, ?, ?, 'Development', 'hermes', ?, ?)`,
			projID, orgID, projName, feishuGroupID, nowMs,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed org/project: %v", err)
	}
}

func (e *testEnv) seedThread(threadID, projID, visibility, creatorID, title, status string, updatedAt int64) {
	e.t.Helper()
	if updatedAt == 0 {
		updatedAt = e.clock.Now().UTC().UnixMilli()
	}
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		var projArg any
		if projID != "" {
			projArg = projID
		}
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, last_seq, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, 'feat/wp129', 0, ?, ?)`,
			threadID, projArg, visibility, creatorID, title, status, updatedAt, updatedAt,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed thread %s: %v", threadID, err)
	}
}

func (e *testEnv) seedMessage(threadID, msgID string, seq int64, senderID, kind, text string, createdAt int64) {
	e.t.Helper()
	if createdAt == 0 {
		createdAt = e.clock.Now().UTC().UnixMilli()
	}
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, 'queue', 'answered', ?, '[]', ?)`,
			msgID, threadID, seq, senderID, "cmsg_"+msgID, kind, text, createdAt,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(),
			`INSERT INTO topic_seq (topic, last_seq) VALUES (?, ?)
			 ON CONFLICT(topic) DO UPDATE SET last_seq = MAX(last_seq, excluded.last_seq)`,
			"thread:"+threadID, seq,
		); err != nil {
			return err
		}
		_, err := w.ExecContext(context.Background(),
			`UPDATE thread SET last_seq = MAX(last_seq, ?), updated_at = MAX(updated_at, ?) WHERE id = ?`,
			seq, createdAt, threadID,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed message %s: %v", msgID, err)
	}
}

func (e *testEnv) seedTurn(threadID, turnID, initiatorID, state string, startedAt, endedAt int64) {
	e.t.Helper()
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO turn (id, thread_id, initiator_id, cosender_ids, state, backend, profile, model, started_at, ended_at, tokens_in, tokens_out)
			 VALUES (?, ?, ?, '[]', ?, 'hermes', 'coordinator', 'claude-sonnet-4-5', ?, ?, 120, 80)`,
			turnID, threadID, initiatorID, state, startedAt, endedAt,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed turn %s: %v", turnID, err)
	}
}

func (e *testEnv) seedBuildJob(jobID, projID, threadID, initiatorID, kind, state, summary string, enqueuedAt int64) {
	e.t.Helper()
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO build_job (id, kind, project_id, thread_id, initiator_id, priority, state, enqueued_at, ended_at, cmd, timeout_s, exit_code, summary, resource_class, route)
			 VALUES (?, ?, ?, ?, ?, 'interactive', ?, ?, ?, 'go test ./...', 300, 0, ?, 'standard', 'hub')`,
			jobID, kind, projID, threadID, initiatorID, state, enqueuedAt, enqueuedAt+5000, summary,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed build_job %s: %v", jobID, err)
	}
}

func (e *testEnv) seedPR(repoID string, number int, threadID, state, reviewCheck string) {
	e.t.Helper()
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state, review_check)
			 VALUES (?, ?, ?, '["mem_alice"]', ?, ?)`,
			repoID, number, threadID, state, reviewCheck,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed pr_record: %v", err)
	}
}

func (e *testEnv) seedDecision(decID, threadID, what, why, who string, at int64) {
	e.t.Helper()
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO decision (id, thread_id, what, why, who, at) VALUES (?, ?, ?, ?, ?, ?)`,
			decID, threadID, what, why, who, at,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed decision: %v", err)
	}
}

func (e *testEnv) seedDailyLog(id, projID, day, kind, ref, body string) {
	e.t.Helper()
	err := e.store.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO daily_log_entry (id, project_id, day, kind, ref, body) VALUES (?, ?, ?, ?, ?, ?)`,
			id, projID, day, kind, ref, body,
		)
		return err
	})
	if err != nil {
		e.t.Fatalf("seed daily_log_entry: %v", err)
	}
}

type fakeMemoryGuard struct {
	mu    sync.RWMutex
	level mempressure.Level
}

func (g *fakeMemoryGuard) Set(l mempressure.Level) {
	g.mu.Lock()
	g.level = l
	g.mu.Unlock()
}

func (g *fakeMemoryGuard) Status() mempressure.Status {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return mempressure.Status{Level: g.level}
}

type fakeExclusiveWindow struct {
	mu     sync.RWMutex
	active bool
}

func (w *fakeExclusiveWindow) Set(v bool) {
	w.mu.Lock()
	w.active = v
	w.mu.Unlock()
}

func (w *fakeExclusiveWindow) IsExclusiveWindowActive(context.Context) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.active
}

type fakeMemberTurns struct {
	mu      sync.RWMutex
	waiting bool
}

func (m *fakeMemberTurns) Set(v bool) {
	m.mu.Lock()
	m.waiting = v
	m.mu.Unlock()
}

func (m *fakeMemberTurns) HasWaitingMemberTurns() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.waiting
}

type fakeAlerts struct {
	mu     sync.Mutex
	raised []reports.Alert
}

func (a *fakeAlerts) Raise(_ context.Context, al reports.Alert) error {
	a.mu.Lock()
	a.raised = append(a.raised, al)
	a.mu.Unlock()
	return nil
}

func (a *fakeAlerts) List() []reports.Alert {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]reports.Alert(nil), a.raised...)
}

func repoPromptsDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "ops", "prompts", "reports"))
}

// ---------- unit & integration tests ----------

func TestPromptTemplatesDiskParity(t *testing.T) {
	dir := repoPromptsDir(t)
	diskReg, err := reports.LoadTemplatesFromDir(dir)
	if err != nil {
		t.Fatalf("LoadTemplatesFromDir(%q) failed: %v", dir, err)
	}
	defaultReg := reports.DefaultTemplates()

	for _, kind := range reports.AllReportKinds() {
		diskT, err := diskReg.Get(kind, 0)
		if err != nil {
			t.Fatalf("disk template missing for %s: %v", kind, err)
		}
		defT, err := defaultReg.Get(kind, 0)
		if err != nil {
			t.Fatalf("default template missing for %s: %v", kind, err)
		}
		if diskT.Version != defT.Version ||
			diskT.Role != "reporter" ||
			diskT.TokenCap != defT.TokenCap ||
			diskT.InputTokenBudget != defT.InputTokenBudget ||
			diskT.SchemaID != defT.SchemaID ||
			diskT.Body != defT.Body {
			t.Fatalf("template parity mismatch for %s:\ndisk=%+v\ndef=%+v", kind, diskT, defT)
		}
		if len(diskT.RequiredFields) != len(defT.RequiredFields) {
			t.Fatalf("required_fields mismatch for %s", kind)
		}
		for i := range diskT.RequiredFields {
			if diskT.RequiredFields[i] != defT.RequiredFields[i] {
				t.Fatalf("required_fields[%d] mismatch for %s: %q != %q", i, kind, diskT.RequiredFields[i], defT.RequiredFields[i])
			}
		}

		// Verify token cap override works.
		overridden, err := diskReg.Get(kind, 321)
		if err != nil || overridden.TokenCap != 321 {
			t.Fatalf("token cap override failed for %s: got %d err=%v", kind, overridden.TokenCap, err)
		}
	}

	// Verify malformed template fails parsing.
	if _, err := reports.ParseTemplate("bad.md", []byte("no frontmatter")); err == nil {
		t.Fatal("expected error for template missing frontmatter")
	}
	if _, err := reports.ParseTemplate("bad_role.md", []byte("---\nid: catchup_card\nversion: 1\nrole: coder\ntoken_cap: 100\ninput_token_budget: 1000\nschema_id: x\nrequired_fields: [summary]\n---\nbody")); err == nil {
		t.Fatal("expected error for non-reporter role in template")
	}
}

func TestSchemaValidationAllKinds(t *testing.T) {
	filter := feishu.NewOutputFilter(nil)

	t.Run("catchup_card valid + secret scrubbing", func(t *testing.T) {
		raw := `{
			"summary": "Implemented reports with token sk-ant-secretvalue1234567890 on hub.example.ts.net",
			"status": "in_progress",
			"goal": "Ship WP-129",
			"done": ["Template loader"],
			"open": ["Verify evening handoff"],
			"decisions": ["Use cuc_<seq> pointer"],
			"blockers": [],
			"files": ["backend/internal/reports/service.go"],
			"next_steps": ["Run race tests"]
		}`
		vd, err := reports.ValidateDraft(reports.KindCatchUpCard, raw, 1200, filter, "WP-129", "2026-12-14")
		if err != nil {
			t.Fatalf("expected valid catchup_card, got error: %v", err)
		}
		if strings.Contains(vd.CatchUp.Summary, "sk-ant-") || strings.Contains(vd.CatchUp.Summary, "ts.net") {
			t.Fatalf("secret or internal host leaked into summary: %q", vd.CatchUp.Summary)
		}
		if !strings.Contains(vd.RenderedText, "**Decisions**") || !strings.Contains(vd.RenderedText, "**Next Steps**") {
			t.Fatalf("rendered markdown missing sections:\n%s", vd.RenderedText)
		}
	})

	t.Run("catchup_card rejects invalid status, missing fields, unknown fields, markdown fences, over token cap", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      string
			tokenCap int
			wantErr  error
		}{
			{
				name:     "markdown fences",
				raw:      "```json\n{\"summary\":\"x\",\"status\":\"idle\",\"decisions\":[],\"blockers\":[],\"next_steps\":[]}\n```",
				tokenCap: 500,
				wantErr:  reports.ErrSchemaValidation,
			},
			{
				name:     "missing required arrays",
				raw:      `{"summary":"x","status":"idle"}`,
				tokenCap: 500,
				wantErr:  reports.ErrSchemaValidation,
			},
			{
				name:     "invalid status",
				raw:      `{"summary":"x","status":"banana","decisions":[],"blockers":[],"next_steps":[]}`,
				tokenCap: 500,
				wantErr:  reports.ErrSchemaValidation,
			},
			{
				name:     "unknown top-level field",
				raw:      `{"summary":"x","status":"idle","decisions":[],"blockers":[],"next_steps":[],"extra":1}`,
				tokenCap: 500,
				wantErr:  reports.ErrSchemaValidation,
			},
			{
				name:     "null array",
				raw:      `{"summary":"x","status":"idle","decisions":null,"blockers":[],"next_steps":[]}`,
				tokenCap: 500,
				wantErr:  reports.ErrSchemaValidation,
			},
			{
				name:     "token cap exceeded",
				raw:      `{"summary":"` + strings.Repeat("word ", 100) + `","status":"idle","decisions":[],"blockers":[],"next_steps":[]}`,
				tokenCap: 10,
				wantErr:  reports.ErrTokenCapExceeded,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := reports.ValidateDraft(reports.KindCatchUpCard, tc.raw, tc.tokenCap, filter, "", "")
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("case %s: got err=%v, want %v", tc.name, err, tc.wantErr)
				}
			})
		}
	})

	t.Run("evening_handoff rejects member_handover note_kind", func(t *testing.T) {
		raw := `{"note_kind":"member_handover","done_today":[],"in_progress":[],"blockers":[],"open_prs":[],"tomorrow_next":[]}`
		if _, err := reports.ValidateDraft(reports.KindEveningHandoff, raw, 1500, filter, "T", "2026-12-14"); !errors.Is(err, reports.ErrSchemaValidation) {
			t.Fatalf("expected schema error for member_handover note_kind, got %v", err)
		}
		valid := `{"done_today":["Built schema"],"in_progress":["Testing"],"blockers":[],"open_prs":["repo#42 (open)"],"tomorrow_next":["Merge"]}`
		vd, err := reports.ValidateDraft(reports.KindEveningHandoff, valid, 1500, filter, "Build Pipeline", "2026-12-14")
		if err != nil {
			t.Fatalf("expected valid evening_handoff, got %v", err)
		}
		if vd.EveningHandoff.NoteKind != reports.NoteKindThreadNote {
			t.Fatalf("expected normalized note_kind=%q, got %q", reports.NoteKindThreadNote, vd.EveningHandoff.NoteKind)
		}
	})

	t.Run("morning_brief, daily_summary, weekly_summary valid", func(t *testing.T) {
		mb := `{"date":"2026-12-14","headline":"Steady progress","highlights":["WP-129"],"blockers":[],"active_threads":["thr_1"],"upcoming":["WP-201"]}`
		if _, err := reports.ValidateDraft(reports.KindMorningBrief, mb, 2500, filter, "", "2026-12-14"); err != nil {
			t.Fatalf("morning_brief invalid: %v", err)
		}
		ds := `{"date":"2026-12-14","summary":"Built reporter","completed":["Templates"],"in_progress":["Tests"],"blockers":[],"next_up":["Verify"]}`
		if _, err := reports.ValidateDraft(reports.KindDailySummary, ds, 1500, filter, "", "2026-12-14"); err != nil {
			t.Fatalf("daily_summary invalid: %v", err)
		}
		ws := `{"week":"2026-W50","summary":"Strong week","shipped":["WP-129"],"in_progress":["WP-201"],"risks":[],"ops_summary":{"queue_wait":"p95 12s","routes":"hub: 10, cloud: runner-a: 2"},"next_week":["Mobile"]}`
		if _, err := reports.ValidateDraft(reports.KindWeeklySummary, ws, 4000, filter, "", "2026-12-14"); err != nil {
			t.Fatalf("weekly_summary invalid: %v", err)
		}
	})
}

func TestDeterministicNoModelInputBuilder(t *testing.T) {
	env := newTestEnv(t, time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_chat_1")

	nowMs := env.clock.Now().UTC().UnixMilli()
	env.seedThread("thr_shared", "prj_1", "shared", "mem_alice", "Reporter Pipeline", "running", nowMs)
	env.seedThread("thr_private", "prj_1", "private", "mem_bob", "SECRET PRIVATE NOTES", "running", nowMs)

	// Messages containing sender IDs and secrets.
	env.seedMessage("thr_shared", "msg_1", 1, "mem_alice", "prompt", "Deploy key ghp_0123456789abcdef012345 on macmini.ts.net", nowMs-60000)
	env.seedMessage("thr_shared", "msg_2", 2, "agent", "agent", "Using sk-ant-supersecretkey999999 for test", nowMs-30000)
	env.seedMessage("thr_private", "msg_p1", 1, "mem_bob", "prompt", "PRIVATE_SCRATCH_ONLY_CONTENT", nowMs-10000)

	env.seedTurn("thr_shared", "trn_1", "mem_alice", "completed", nowMs-55000, nowMs-35000)
	env.seedBuildJob("job_1", "prj_1", "thr_shared", "mem_alice", "test", "passed", "all green", nowMs-25000)
	env.seedBuildJob("job_priv", "prj_1", "thr_private", "mem_bob", "test", "passed", "PRIVATE_JOB_SUMMARY", nowMs-20000)
	env.seedPR("repo_1", 42, "thr_shared", "open", "passed")
	env.seedPR("repo_1", 99, "thr_private", "open", "pending")
	env.seedDecision("dec_1", "thr_shared", "Keep cuc_<seq> format", "Matches ADR 0120", "mem_alice", nowMs-15000)
	env.seedDecision("dec_priv", "thr_private", "PRIVATE_DECISION_SECRET", "Never leak", "mem_bob", nowMs-12000)
	env.seedDailyLog("dlg_1", "prj_1", "2026-12-14", "pr", "repo_1#42", "Opened PR #42")

	builder := reports.NewInputBuilder(env.store, feishu.NewOutputFilter(nil), time.UTC)

	// 1. Determinism: identical calls yield byte-for-byte identical JSON without any model call.
	in1, err := builder.BuildCatchUpInput(context.Background(), "thr_shared", 6000, env.clock.Now())
	if err != nil {
		t.Fatalf("BuildCatchUpInput #1: %v", err)
	}
	in2, err := builder.BuildCatchUpInput(context.Background(), "thr_shared", 6000, env.clock.Now())
	if err != nil {
		t.Fatalf("BuildCatchUpInput #2: %v", err)
	}
	if string(in1.JSON) != string(in2.JSON) {
		t.Fatalf("BuildCatchUpInput is not deterministic:\n%s\nvs\n%s", in1.JSON, in2.JSON)
	}
	raw := string(in1.JSON)

	// 2. Zero sender identity (Dev Plan §0.2 item 5).
	for _, forbidden := range []string{"mem_alice", "mem_bob", "sender_id", "initiator_id", "cosender_ids", "creator_id"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("sender/member identity %q leaked into input JSON: %s", forbidden, raw)
		}
	}
	// 3. Secret & internal host scrubbing.
	for _, secret := range []string{"ghp_0123456789abcdef012345", "sk-ant-supersecretkey999999", "macmini.ts.net"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("secret %q leaked into input JSON: %s", secret, raw)
		}
	}
	if !strings.Contains(raw, feishu.RedactedMarker) {
		t.Fatalf("expected %s marker in scrubbed input JSON: %s", feishu.RedactedMarker, raw)
	}

	// 4. Private threads are strictly rejected for BuildCatchUpInput & BuildEveningHandoffInput.
	if _, err := builder.BuildCatchUpInput(context.Background(), "thr_private", 6000, env.clock.Now()); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for private thread catch-up, got %v", err)
	}
	if _, err := builder.BuildEveningHandoffInput(context.Background(), "thr_private", "2026-12-14", 6000); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for private thread evening handoff, got %v", err)
	}

	// 5. Project report input strictly excludes private threads, private jobs, private PRs, and private decisions.
	projIn, err := builder.BuildProjectReportInput(context.Background(), reports.KindMorningBrief, "prj_1", "2026-12-14", "2026-12-14", 8000)
	if err != nil {
		t.Fatalf("BuildProjectReportInput: %v", err)
	}
	projRaw := string(projIn.JSON)
	for _, leaked := range []string{"thr_private", "SECRET PRIVATE NOTES", "PRIVATE_JOB_SUMMARY", "PRIVATE_DECISION_SECRET", "99"} {
		if strings.Contains(projRaw, leaked) {
			t.Fatalf("private thread data %q leaked into project report input: %s", leaked, projRaw)
		}
	}
	if !strings.Contains(projRaw, "thr_shared") || !strings.Contains(projRaw, "Matches ADR 0120") {
		t.Fatalf("expected shared thread data in project report input: %s", projRaw)
	}

	// 6. Tight input budget triggers deterministic truncation dropping oldest messages first.
	for i := int64(3); i <= 20; i++ {
		env.seedMessage("thr_shared", "msg_extra_"+string(rune('a'+i)), i, "mem_alice", "prompt", strings.Repeat("payload-text-", 30), nowMs+i*1000)
	}
	truncIn, err := builder.BuildCatchUpInput(context.Background(), "thr_shared", 250, env.clock.Now())
	if err != nil {
		t.Fatalf("BuildCatchUpInput truncated: %v", err)
	}
	if !truncIn.Truncated {
		t.Fatalf("expected Truncated=true under tight input budget")
	}
}

func TestManualCatchUpCardGetEditOptimisticLockAndPrivacy(t *testing.T) {
	env := newTestEnv(t, time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC))
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_chat_1")
	nowMs := env.clock.Now().UTC().UnixMilli()
	env.seedThread("thr_shared", "prj_1", "shared", "mem_alice", "Shared Feature", "idle", nowMs)
	env.seedThread("thr_priv", "prj_1", "private", "mem_alice", "Private Scratch", "idle", nowMs)
	env.seedMessage("thr_shared", "msg_1", 1, "mem_alice", "prompt", "Initial prompt", nowMs)

	runner := reports.ReporterRunnerFunc(func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		return reports.RunResult{
			RawOutput: `{"summary":"Auth refactor underway","status":"in_progress","decisions":["Use OAuth PKCE"],"blockers":[],"next_steps":["Add unit tests"]}`,
			TokensIn:  100,
			TokensOut: 50,
			CostMicro: 250,
			Model:     "claude-sonnet-4-5",
		}, nil
	})

	svc, err := reports.New(reports.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
	}, reports.Deps{
		Store:   env.store,
		Runner:  runner,
		Audit:   reports.NewAuditSink(env.audit),
		Metrics: env.met,
		Clock:   env.clock,
	})
	if err != nil {
		t.Fatalf("reports.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Automated run creates version 1.
	saved, err := svc.RunCatchUpCard(context.Background(), "thr_shared", reports.TriggerManual, reports.RunOptions{})
	if err != nil {
		t.Fatalf("RunCatchUpCard: %v", err)
	}
	if saved.Version != 1 || saved.UpdatedBy != "reporter" || saved.CoversUpToSeq != 1 {
		t.Fatalf("unexpected saved card metadata: %+v", saved)
	}
	if saved.Structured == nil || saved.Structured.Summary != "Auth refactor underway" {
		t.Fatalf("missing structured catch-up fields: %+v", saved.Structured)
	}

	// GetCatchUpCard enriches structured fields from report row.
	got, err := svc.GetCatchUpCard(context.Background(), "mem_bob", "thr_shared")
	if err != nil {
		t.Fatalf("GetCatchUpCard shared: %v", err)
	}
	if got.Version != 1 || got.Structured == nil || len(got.Structured.Decisions) != 1 {
		t.Fatalf("unexpected GetCatchUpCard result: %+v", got)
	}

	// Stale expected_version fails with canonical aborted/version_conflict carrying current CatchUpCard.
	_, err = svc.EditCatchUpCard(context.Background(), reports.EditCatchUpCardInput{
		ThreadID:        "thr_shared",
		ActorID:         "mem_alice",
		Text:            "Stale edit",
		ExpectedVersion: 0,
	})
	if !errors.Is(err, reports.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}
	var re *reports.Error
	if !errors.As(err, &re) || re.Code != connect.CodeAborted || re.Reason != api.ReasonVersionConflict {
		t.Fatalf("expected aborted/version_conflict wire error, got %+v", re)
	}
	if re.CurrentEntityType != "guildhall.v1.CatchUpCard" || len(re.CurrentEntity) == 0 {
		t.Fatalf("expected serialized current CatchUpCard in ErrorDetail, got type=%q len=%d", re.CurrentEntityType, len(re.CurrentEntity))
	}
	var curProto v1.CatchUpCard
	if err := proto.Unmarshal(re.CurrentEntity, &curProto); err != nil || curProto.GetVersion() != 1 {
		t.Fatalf("unmarshal CurrentEntity failed: err=%v card=%+v", err, &curProto)
	}

	// Matching expected_version=1 succeeds -> version=2, reduces cleanly through reducers.ReduceThread.
	edited, err := svc.EditCatchUpCard(context.Background(), reports.EditCatchUpCardInput{
		ThreadID:        "thr_shared",
		ActorID:         "mem_alice",
		Text:            "Manual edit with secret sk-ant-shouldscrub123456",
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("EditCatchUpCard valid: %v", err)
	}
	if edited.Version != 2 || edited.UpdatedBy != "mem_alice" {
		t.Fatalf("unexpected edited card: %+v", edited)
	}
	if strings.Contains(edited.Text, "sk-ant-") {
		t.Fatalf("secret was not scrubbed on manual edit: %q", edited.Text)
	}

	// Verify private thread isolation: creator succeeds, non-creator (even admin) denied.
	if _, err := svc.GetCatchUpCard(context.Background(), "mem_admin", "thr_priv"); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for non-creator GetCatchUpCard, got %v", err)
	}
	if _, err := svc.EditCatchUpCard(context.Background(), reports.EditCatchUpCardInput{
		ThreadID: "thr_priv", ActorID: "mem_admin", Text: "nope", ExpectedVersion: 0,
	}); !errors.Is(err, reports.ErrPrivateThread) {
		t.Fatalf("expected ErrPrivateThread for non-creator EditCatchUpCard, got %v", err)
	}
	if _, err := svc.EditCatchUpCard(context.Background(), reports.EditCatchUpCardInput{
		ThreadID: "thr_priv", ActorID: "mem_alice", Text: "creator note", ExpectedVersion: 0,
	}); err != nil {
		t.Fatalf("creator EditCatchUpCard on private thread failed: %v", err)
	}
}

type fakeHermesAdapter struct {
	mu          sync.Mutex
	lastSpec    adapters.SessionSpec
	lastInput   adapters.TurnInput
	responseTxt string
}

func (f *fakeHermesAdapter) Kind() string { return adapters.KindHermes }
func (f *fakeHermesAdapter) Capabilities() adapters.Caps {
	return adapters.Caps{RunsPerProcess: 6, ProcessScope: adapters.ProcessScopeProfileOrg}
}
func (f *fakeHermesAdapter) EnsureSession(_ context.Context, spec adapters.SessionSpec) (adapters.SessionRef, error) {
	f.mu.Lock()
	f.lastSpec = spec
	f.mu.Unlock()
	return adapters.SessionRef{
		ID:      "thr_" + spec.ThreadID,
		OrgID:   spec.OrgID,
		Profile: spec.Profile,
		Model:   spec.Model,
	}, nil
}
func (f *fakeHermesAdapter) StartTurn(_ context.Context, ref adapters.SessionRef, input adapters.TurnInput) (adapters.TurnHandle, error) {
	f.mu.Lock()
	f.lastInput = input
	f.mu.Unlock()
	return adapters.TurnHandle{TurnID: input.TurnID, RunID: "hrun_1", Session: ref}, nil
}
func (f *fakeHermesAdapter) Steer(context.Context, adapters.TurnHandle, string) error { return nil }
func (f *fakeHermesAdapter) Interrupt(context.Context, adapters.TurnHandle) error     { return nil }
func (f *fakeHermesAdapter) Hibernate(context.Context, adapters.SessionRef) error     { return nil }
func (f *fakeHermesAdapter) Close(context.Context, adapters.SessionRef) error         { return nil }
func (f *fakeHermesAdapter) StopIdle(context.Context, time.Duration) int              { return 0 }
func (f *fakeHermesAdapter) Events(_ adapters.TurnHandle) <-chan adapters.AdapterEvent {
	ch := make(chan adapters.AdapterEvent, 3)
	ch <- adapters.AdapterEvent{
		Kind:    "agent.text.final",
		Payload: &v1.AgentText{Text: f.responseTxt},
	}
	ch <- adapters.AdapterEvent{
		Kind: "agent.usage",
		Usage: &adapters.Usage{
			TokensIn:  210,
			TokensOut: 95,
			CostMicro: 1500,
			AccountID: "acct_1",
			Model:     "claude-sonnet-4-5",
		},
	}
	ch <- adapters.AdapterEvent{
		Kind:    "turn.ended",
		Outcome: &adapters.TurnOutcome{State: "completed"},
	}
	close(ch)
	return ch
}

func TestHermesAdapterRunnerBridgeAndUsageMetering(t *testing.T) {
	env := newTestEnv(t, time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	env.seedOrgAndProject("org_acme", "prj_1", "GuildHall", "oc_chat_1")
	nowMs := env.clock.Now().UTC().UnixMilli()
	env.seedThread("thr_1", "prj_1", "shared", "mem_alice", "Bridge Test", "idle", nowMs)
	env.seedMessage("thr_1", "msg_1", 1, "mem_alice", "prompt", "Build reporter bridge", nowMs)

	fakeAdapter := &fakeHermesAdapter{
		responseTxt: `{"summary":"Bridge ready","status":"ready_for_review","decisions":["Use reporter profile"],"blockers":[],"next_steps":["Merge"]}`,
	}
	hermesRunner := &reports.HermesAdapterRunner{
		Adapter:      fakeAdapter,
		DefaultOrgID: "org_fallback",
		DefaultModel: "claude-sonnet-4-5",
	}

	svc, err := reports.New(reports.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
	}, reports.Deps{
		Store:   env.store,
		Runner:  hermesRunner,
		Audit:   reports.NewAuditSink(env.audit),
		Metrics: env.met,
		Clock:   env.clock,
	})
	if err != nil {
		t.Fatalf("reports.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	card, err := svc.RunCatchUpCard(context.Background(), "thr_1", reports.TriggerManual, reports.RunOptions{})
	if err != nil {
		t.Fatalf("RunCatchUpCard via HermesAdapterRunner: %v", err)
	}
	if card.Structured == nil || card.Structured.Summary != "Bridge ready" {
		t.Fatalf("unexpected card: %+v", card)
	}

	fakeAdapter.mu.Lock()
	spec := fakeAdapter.lastSpec
	input := fakeAdapter.lastInput
	fakeAdapter.mu.Unlock()

	if spec.Role != "reporter" || spec.Profile != "reporter" {
		t.Fatalf("expected Hermes role/profile='reporter', got role=%q profile=%q", spec.Role, spec.Profile)
	}
	if spec.OrgID != "org_acme" {
		t.Fatalf("expected project org_acme, got %q", spec.OrgID)
	}
	if strings.Contains(input.Text, "mem_alice") {
		t.Fatalf("sender identity leaked into Hermes TurnInput: %s", input.Text)
	}

	// Verify SQLite usage row billed to project org with run_id and system run record.
	var orgID, model string
	var tokIn, tokOut, cost int64
	err = env.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(),
			`SELECT org_id, model, tokens_in, tokens_out, cost_micro FROM usage WHERE run_id = ?`, card.RunID,
		).Scan(&orgID, &model, &tokIn, &tokOut, &cost)
	})
	if err != nil {
		t.Fatalf("read usage row: %v", err)
	}
	if orgID != "org_acme" || tokIn != 210 || tokOut != 95 || cost != 1500 {
		t.Fatalf("unexpected usage row: org=%q model=%q in=%d out=%d cost=%d", orgID, model, tokIn, tokOut, cost)
	}
}

func TestProjectReportsWP201HooksAndGates(t *testing.T) {
	env := newTestEnv(t, time.Date(2026, 12, 14, 8, 30, 0, 0, time.UTC))
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_chat_brief")
	nowMs := env.clock.Now().UTC().UnixMilli()
	env.seedThread("thr_1", "prj_1", "shared", "mem_alice", "Active Work", "running", nowMs)
	env.seedDailyLog("dlg_1", "prj_1", "2026-12-14", "run", "run_prev", "Completed nightly verification")

	killOn := false
	win := &fakeExclusiveWindow{}
	memberTurns := &fakeMemberTurns{}

	runner := reports.ReporterRunnerFunc(func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		switch req.Kind {
		case reports.KindMorningBrief:
			return reports.RunResult{RawOutput: `{"date":"2026-12-14","headline":"All systems nominal","highlights":["Nightly passed"],"blockers":[],"active_threads":["Active Work"],"upcoming":["WP-129"]}`}, nil
		case reports.KindDailySummary:
			return reports.RunResult{RawOutput: `{"date":"2026-12-14","summary":"Productive morning","completed":["Nightly"],"in_progress":["WP-129"],"blockers":[],"next_up":["Evening handoff"]}`}, nil
		case reports.KindWeeklySummary:
			return reports.RunResult{RawOutput: `{"week":"2026-W50","summary":"Milestone week","shipped":["WP-129"],"in_progress":["WP-201"],"risks":[],"ops_summary":{"queue_wait":"p95 10s","routes":"hub: 5"},"next_week":["Mobile"]}`}, nil
		default:
			return reports.RunResult{}, errors.New("unexpected kind")
		}
	})

	svc, err := reports.New(reports.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
	}, reports.Deps{
		Store:           env.store,
		Runner:          runner,
		ExclusiveWindow: win,
		MemberTurns:     memberTurns,
		KillSwitch:      func(_ context.Context, _ string) bool { return killOn },
		Outbox:          reports.NewOutboxPort(env.outbox),
		Audit:           reports.NewAuditSink(env.audit),
		Metrics:         env.met,
		Clock:           env.clock,
	})
	if err != nil {
		t.Fatalf("reports.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// P13 kill switch blocks immediately.
	killOn = true
	if _, err := svc.RunProjectReport(context.Background(), reports.KindMorningBrief, "prj_1", "2026-12-14", "2026-12-14", reports.RunOptions{}); !errors.Is(err, reports.ErrKillSwitch) {
		t.Fatalf("expected ErrKillSwitch, got %v", err)
	}
	killOn = false

	// Exclusive window blocks in immediate mode.
	win.Set(true)
	if _, err := svc.RunProjectReport(context.Background(), reports.KindMorningBrief, "prj_1", "2026-12-14", "2026-12-14", reports.RunOptions{}); !errors.Is(err, reports.ErrExclusiveWindow) {
		t.Fatalf("expected ErrExclusiveWindow, got %v", err)
	}
	win.Set(false)

	// Waiting member turns cause reporter to yield.
	memberTurns.Set(true)
	if _, err := svc.RunProjectReport(context.Background(), reports.KindMorningBrief, "prj_1", "2026-12-14", "2026-12-14", reports.RunOptions{}); !errors.Is(err, reports.ErrMemberTurnWaiting) {
		t.Fatalf("expected ErrMemberTurnWaiting, got %v", err)
	}
	memberTurns.Set(false)

	// All three WP-201 report hooks succeed and persist into `report` + outbox.
	for _, kind := range []reports.ReportKind{reports.KindMorningBrief, reports.KindDailySummary, reports.KindWeeklySummary} {
		rec, err := svc.RunProjectReport(context.Background(), kind, "prj_1", "2026-12-14", "2026-12-14", reports.RunOptions{})
		if err != nil {
			t.Fatalf("RunProjectReport(%s): %v", kind, err)
		}
		if rec.State != reports.StateReady || rec.Markdown == "" {
			t.Fatalf("unexpected report record for %s: %+v", kind, rec)
		}
		loaded, err := svc.GetReport(context.Background(), kind, "project:prj_1", "2026-12-14")
		if err != nil || loaded.ID != rec.ID {
			t.Fatalf("GetReport(%s) mismatch: got %+v err=%v", kind, loaded, err)
		}
	}

	// Verify reducers.ReduceThread compatibility on catchup.updated event encoding.
	rawEv, err := stream.EncodePayload("catchup.updated", &v1.CatchUpPayload{
		Card: &v1.CatchUpCard{ThreadId: "thr_1", Text: "hello", Version: 1, UpdatedBy: "reporter", CoversUpToSeq: 5},
	}, "idem_1")
	if err != nil {
		t.Fatalf("EncodePayload catchup.updated: %v", err)
	}
	decoded := stream.DecodeCommittedEvent("thread:thr_1", store.CommittedEvent{
		Topic: "thread:thr_1", Seq: 6, Type: "catchup.updated", Payload: rawEv, At: nowMs,
	})
	st := reducers.ReduceThread(reducers.NewThreadState("thread:thr_1"), &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: "thread:thr_1",
				Seq:   5,
				State: &v1.Snapshot_Thread{
					Thread: &v1.ThreadSnapshot{
						Thread: &v1.Thread{Id: "thr_1", LastSeq: 5},
					},
				},
			},
		},
	})
	st = reducers.ReduceThread(st, &v1.ServerFrame{Frame: &v1.ServerFrame_Event{Event: decoded}})
	if st.CatchUp == nil || st.CatchUp.Text != "hello" || st.CatchUp.Version != 1 || st.CatchUp.CoversUpToEq != 5 {
		t.Fatalf("ReduceThread failed to apply catchup.updated: %+v", st.CatchUp)
	}
}

func TestStoreOnCommitHookMetricsAuditChainAndWeekendSchedule(t *testing.T) {
	// Friday 2026-12-18 18:05:00 UTC -> next workday 18:00 must skip Saturday/Sunday to Monday 2026-12-21 18:00.
	env := newTestEnv(t, time.Date(2026, 12, 18, 18, 5, 0, 0, time.UTC))
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_chat_1")
	nowMs := env.clock.Now().UTC().UnixMilli()
	env.seedThread("thr_shared", "prj_1", "shared", "mem_alice", "Hook Thread", "idle", nowMs)
	env.seedThread("thr_priv", "prj_1", "private", "mem_alice", "Private Hook Thread", "idle", nowMs)
	env.seedMessage("thr_shared", "msg_1", 1, "mem_alice", "prompt", "hello shared", nowMs)
	env.seedMessage("thr_priv", "msg_p1", 1, "mem_alice", "prompt", "hello private", nowMs)

	var seenShared, seenPrivate, seenHandoff atomic.Int32
	runner := reports.ReporterRunnerFunc(func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		if req.ThreadID == "thr_priv" {
			seenPrivate.Add(1)
		}
		if req.Kind == reports.KindEveningHandoff {
			seenHandoff.Add(1)
			return reports.RunResult{
				RawOutput: `{"done_today":["Shipped"],"in_progress":[],"blockers":[],"open_prs":[],"tomorrow_next":["Review"]}`,
			}, nil
		}
		seenShared.Add(1)
		return reports.RunResult{
			RawOutput: `{"summary":"Committed event updated card","status":"idle","decisions":[],"blockers":[],"next_steps":["Done"]}`,
		}, nil
	})

	svc, err := reports.New(reports.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: time.UTC,
	}, reports.Deps{
		Store:   env.store,
		Runner:  runner,
		Outbox:  reports.NewOutboxPort(env.outbox),
		Audit:   reports.NewAuditSink(env.audit),
		Metrics: env.met,
		Clock:   env.clock,
	})
	if err != nil {
		t.Fatalf("reports.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Wire store.OnCommit hook directly.
	env.store.OnCommit(svc.HandleCommittedEvents)

	// Append `turn.ended` events for both shared and private threads.
	if err := env.store.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.AppendEvent(context.Background(), "thread:thr_shared", "turn.ended", []byte{}); err != nil {
			return err
		}
		_, err := w.AppendEvent(context.Background(), "thread:thr_priv", "turn.ended", []byte{})
		return err
	}); err != nil {
		t.Fatalf("append turn.ended events: %v", err)
	}

	env.clock.Advance(60 * time.Second)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
	if seenShared.Load() != 1 {
		t.Fatalf("expected 1 catchup run for shared thread via OnCommit hook, got %d", seenShared.Load())
	}
	if seenPrivate.Load() != 0 {
		t.Fatalf("private thread turn.ended must NEVER invoke ReporterRunner, got %d", seenPrivate.Load())
	}

	// Verify Prometheus metrics exported on metrics.Registry.
	var promBuf bytes.Buffer
	if err := env.reg.WriteText(&promBuf); err != nil {
		t.Fatalf("WriteText metrics: %v", err)
	}
	promText := promBuf.String()
	if !strings.Contains(promText, `guild_reporter_runs_total{job="catchup_card",result="succeeded"} 1`) {
		t.Fatalf("missing guild_reporter_runs_total metric:\n%s", promText)
	}
	if !strings.Contains(promText, "guild_reporter_wait_seconds") {
		t.Fatalf("missing guild_reporter_wait_seconds metric:\n%s", promText)
	}

	// Verify audit hash chain integrity across all records written by reports.
	vr, err := audit.Verify(context.Background(), env.store)
	if err != nil || !vr.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v report=%+v", vr.OK, err, vr)
	}

	// Verify weekend skipping on built-in 18:00 schedule: Friday 18:06 -> Saturday/Sunday 18:00 should NOT fire,
	// Monday 2026-12-21 18:00 fires.
	svc.StartEveningHandoffSchedule(context.Background())

	// Seed activity for Monday morning, advance across Saturday & Sunday 18:00 -> 0 handoffs.
	env.clock.Set(time.Date(2026, 12, 20, 20, 0, 0, 0, time.UTC)) // Sunday 20:00
	_ = svc.WaitIdle(context.Background())
	if seenHandoff.Load() != 0 {
		t.Fatalf("evening handoff must not run on Saturday/Sunday when EveningHandoffAllDays=false, got %d", seenHandoff.Load())
	}

	monMorning := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC).UnixMilli()
	env.seedMessage("thr_shared", "msg_mon", 99, "mem_alice", "prompt", "Monday work", monMorning)
	env.clock.Set(time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)) // Monday 18:00
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle Monday 18:00: %v", err)
	}
	if seenHandoff.Load() != 1 {
		t.Fatalf("expected evening handoff on Monday 18:00, got %d", seenHandoff.Load())
	}
}
