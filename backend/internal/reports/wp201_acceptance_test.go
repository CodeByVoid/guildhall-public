package reports_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// ---------- WP-201 full-stack test harness ----------

type capturedCardDelivery struct {
	SideEffectID string
	Target       string
	Payload      feishu.OutboxMessagePayload
	RawCardJSON  string
}

type wp201Harness struct {
	t          *testing.T
	loc        *time.Location
	clock      *testkit.FakeClock
	store      *store.Store
	audit      *audit.Log
	settings   *settings.Registry
	policy     *policy.Engine
	outbox     *outbox.Engine
	alerts     *alerts.Service
	scheduler  *scheduler.Scheduler
	idem       *api.IdempotencyStore
	memGuard   *fakeMemoryGuard
	runner     *capturingReporterRunner
	svc        *reports.Service
	briefRPC   *reports.BriefHandler
	teamRPC    *reports.TeamHandler
	verifier   *staticTokenVerifier
	deliverMu  sync.Mutex
	deliveries []capturedCardDelivery
}

type schedAuditAdapter struct {
	log *audit.Log
}

func (a schedAuditAdapter) Record(ctx context.Context, ev scheduler.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

type staticTokenVerifier struct {
	tokens map[string]identity.Session
}

func (v *staticTokenVerifier) VerifyAccessToken(_ context.Context, rawToken string) (identity.Session, error) {
	if s, ok := v.tokens[rawToken]; ok {
		return s, nil
	}
	return identity.Session{}, errors.New("invalid token")
}

type capturingReporterRunner struct {
	mu                sync.Mutex
	requests          []reports.RunRequest
	hallucinateBudget bool
}

func (r *capturingReporterRunner) Run(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	hallucinate := r.hallucinateBudget
	r.mu.Unlock()

	switch req.Kind {
	case reports.KindMorningBrief:
		var in reports.MorningBriefInput
		_ = json.Unmarshal(req.InputJSON, &in)
		raw, _ := json.Marshal(reports.MorningBriefDraft{
			Date:          in.Date,
			Headline:      fmt.Sprintf("Morning brief for %s (%d projects)", in.Date, len(in.Projects)),
			Highlights:    []string{"Shared pipeline green", fmt.Sprintf("%d active threads", len(in.ActiveThreads))},
			Blockers:      []string{},
			ActiveThreads: []string{"thr_shared_alpha"},
			Upcoming:      []string{"Review pending build artifacts"},
			Metrics:       map[string]any{"projects": len(in.Projects)},
		})
		return reports.RunResult{
			RawOutput:         string(raw),
			TokensIn:          160,
			TokensOut:         95,
			CostMicro:         1200,
			Model:             "claude-sonnet-4",
			ProviderAccountID: "pa_test",
		}, nil

	case reports.KindDailyUpdate:
		var in reports.DailyUpdateInput
		_ = json.Unmarshal(req.InputJSON, &in)
		raw, _ := json.Marshal(reports.DailySummaryDraft{
			Date:       in.Day,
			Summary:    fmt.Sprintf("Personal update draft for %s (%d builds)", in.Day, len(in.BuildJobs)),
			Completed:  []string{"Updated shared thread work"},
			InProgress: []string{"Continued verification"},
			Blockers:   []string{},
			NextUp:     []string{"Finish review"},
		})
		return reports.RunResult{
			RawOutput:         string(raw),
			TokensIn:          110,
			TokensOut:         70,
			CostMicro:         800,
			Model:             "claude-sonnet-4",
			ProviderAccountID: "pa_test",
		}, nil

	case reports.KindDailySummary:
		var in reports.DailyLeadReportInput
		_ = json.Unmarshal(req.InputJSON, &in)
		day := in.Date
		if day == "" {
			var pIn reports.ProjectReportInput
			_ = json.Unmarshal(req.InputJSON, &pIn)
			day = pIn.ToDay
		}
		raw, _ := json.Marshal(reports.DailySummaryDraft{
			Date:       day,
			Summary:    fmt.Sprintf("18:00 lead rollup for %s (%d shared threads)", day, len(in.Threads)),
			Completed:  []string{"Completed scheduled engineering milestones"},
			InProgress: []string{"Ongoing PR verification"},
			Blockers:   []string{},
			NextUp:     []string{"Next workday plan"},
		})
		return reports.RunResult{
			RawOutput:         string(raw),
			TokensIn:          140,
			TokensOut:         85,
			CostMicro:         1000,
			Model:             "claude-sonnet-4",
			ProviderAccountID: "pa_test",
		}, nil

	case reports.KindEveningHandoff:
		raw, _ := json.Marshal(reports.EveningHandoffDraft{
			Summary:      "End-of-day handoff summary for shared thread",
			NoteKind:     "thread_note",
			DoneToday:    []string{"Committed shared implementation"},
			InProgress:   []string{"Integration checks"},
			Blockers:     []string{},
			OpenPRs:      []string{"PR #101"},
			TomorrowNext: []string{"Merge once green"},
		})
		return reports.RunResult{
			RawOutput:         string(raw),
			TokensIn:          100,
			TokensOut:         60,
			CostMicro:         700,
			Model:             "claude-sonnet-4",
			ProviderAccountID: "pa_test",
		}, nil

	case reports.KindWeeklySummary:
		var in reports.WeeklyReportInput
		_ = json.Unmarshal(req.InputJSON, &in)
		opsMap := map[string]any{
			"total_builds": in.OpsSummary.TotalBuilds,
		}
		if hallucinate {
			// Intentionally try to hallucinate a budget key to prove V6 Q6/R50 defense-in-depth strips it.
			opsMap["budget_status"] = "Hallucinated budget $999"
		}
		raw, _ := json.Marshal(reports.WeeklySummaryDraft{
			Week:       in.Week,
			Summary:    fmt.Sprintf("Weekly engineering & operations summary for %s", in.Week),
			Shipped:    []string{"Delivered Alpha shared features"},
			InProgress: []string{"Hardening release builds"},
			Risks:      []string{"Track expiring signing profiles"},
			OpsSummary: opsMap,
			NextWeek:   []string{"Ship next milestone"},
		})
		return reports.RunResult{
			RawOutput:         string(raw),
			TokensIn:          220,
			TokensOut:         130,
			CostMicro:         1800,
			Model:             "claude-sonnet-4",
			ProviderAccountID: "pa_test",
		}, nil

	default:
		return reports.RunResult{}, fmt.Errorf("unexpected report kind %q", req.Kind)
	}
}

func (r *capturingReporterRunner) Requests() []reports.RunRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]reports.RunRequest, len(r.requests))
	copy(out, r.requests)
	return out
}

func newWP201Harness(t *testing.T, start time.Time, locale feishu.Locale) *wp201Harness {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	if start.IsZero() {
		// Monday 2026-12-14 07:55 Asia/Shanghai
		start = time.Date(2026, 12, 14, 7, 55, 0, 0, loc)
	} else {
		start = start.In(loc)
	}
	if locale == "" {
		locale = feishu.LocaleEN
	}

	clk := testkit.NewClock(start)
	sizes, err := store.SizesForProfile(string(limits.Lean))
	if err != nil {
		t.Fatalf("SizesForProfile: %v", err)
	}
	st, err := store.Open(context.Background(), store.Options{
		Path: filepath.Join(t.TempDir(), "wp201.sqlite"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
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

	h := &wp201Harness{
		t:        t,
		loc:      loc,
		clock:    clk,
		store:    st,
		audit:    auditLog,
		memGuard: &fakeMemoryGuard{},
		runner:   &capturingReporterRunner{},
		verifier: &staticTokenVerifier{tokens: make(map[string]identity.Session)},
	}

	// Outbox with Feishu card validator executor.
	obReg := outbox.DefaultRegistry()
	_ = obReg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(func(_ context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
		var payload feishu.OutboxMessagePayload
		if uerr := json.Unmarshal(req.Payload, &payload); uerr != nil {
			return outbox.ExecResult{}, fmt.Errorf("decode feishu outbox payload: %w", uerr)
		}
		var cardRaw string
		if payload.MsgType == "interactive" && payload.Card != nil {
			cardBytes, merr := json.Marshal(payload.Card)
			if merr != nil {
				return outbox.ExecResult{}, fmt.Errorf("marshal feishu card: %w", merr)
			}
			cardRaw = string(cardBytes)
			if verr := feishu.ValidateCardJSON(cardBytes); verr != nil {
				return outbox.ExecResult{}, fmt.Errorf("invalid feishu card JSON: %w", verr)
			}
		}
		h.deliverMu.Lock()
		h.deliveries = append(h.deliveries, capturedCardDelivery{
			SideEffectID: req.SideEffect.ID,
			Target:       req.SideEffect.Target,
			Payload:      payload,
			RawCardJSON:  cardRaw,
		})
		h.deliverMu.Unlock()
		return outbox.ExecResult{Summary: "feishu_sent:" + req.SideEffect.Target}, nil
	}))
	obEng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: obReg,
		Audit:    outbox.NewAuditSink(auditLog),
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("new outbox: %v", err)
	}
	h.outbox = obEng

	settingsReg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("new settings registry: %v", err)
	}
	h.settings = settingsReg

	polEng, err := policy.New(context.Background(), policy.Options{
		Store: st,
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new policy engine: %v", err)
	}
	h.policy = polEng

	alertSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		Roles:  alerts.NewPolicyRoleDirectory(polEng),
		Outbox: alerts.NewFeishuOutboxPlanner(obEng, feishu.DeepLinkConfig{}),
		Audit:  alerts.NewAuditLogSink(auditLog),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts service: %v", err)
	}
	h.alerts = alertSvc

	idemStore, err := api.NewIdempotencyStore(st, api.IdempotencyConfig{
		Now: clk.Now,
	})
	if err != nil {
		t.Fatalf("new idempotency store: %v", err)
	}
	h.idem = idemStore

	sched, err := scheduler.New(scheduler.Config{
		Store:    st,
		BootID:   "boot_wp201_1",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Location: loc,
		Clock:    clk,
		Alerts:   alerts.NewSchedulerSink(alertSvc),
		Audit:    schedAuditAdapter{log: auditLog},
	})
	if err != nil {
		t.Fatalf("new scheduler: %v", err)
	}
	h.scheduler = sched

	mReg := metrics.NewRegistry(metrics.Options{})
	rMet, err := reports.NewRegistryMetrics(mReg)
	if err != nil {
		t.Fatalf("register reports metrics: %v", err)
	}

	svc, err := reports.New(reports.Config{
		Caps:                limits.For(limits.Lean, limits.DiskNormal),
		Location:            loc,
		DefaultOrgID:        "org_main",
		CardLocale:          locale,
		BriefFeishuChatID:   "oc_team_brief",
		DefaultFeishuChatID: "oc_team_brief",
	}, reports.Deps{
		Store:       st,
		Runner:      h.runner,
		Clock:       clk,
		Audit:       reports.NewAuditSink(auditLog),
		Alerts:      alerts.NewReportsSink(alertSvc),
		Outbox:      reports.NewOutboxPort(obEng),
		MemoryGuard: h.memGuard,
		Policy:      polEng,
		Settings:    settingsReg,
		Scheduler:   sched,
		Idempotency: idemStore,
		Verifier:    h.verifier,
		Metrics:     rMet,
	})
	if err != nil {
		t.Fatalf("new reports service: %v", err)
	}
	if err := svc.RegisterSchedulerHandlers(sched); err != nil {
		t.Fatalf("RegisterSchedulerHandlers: %v", err)
	}
	h.svc = svc
	h.briefRPC = reports.NewBriefHandler(svc)
	h.teamRPC = reports.NewTeamHandler(svc)
	return h
}

func (h *wp201Harness) drainOutbox(ctx context.Context) int {
	h.t.Helper()
	planned, err := h.outbox.List(ctx, outbox.ListFilter{
		States: []outbox.State{outbox.StatePlanned},
		Limit:  200,
	})
	if err != nil {
		h.t.Fatalf("list planned outbox rows: %v", err)
	}
	executed := 0
	for _, se := range planned {
		if _, err := h.outbox.Execute(ctx, se.ID); err != nil {
			h.t.Fatalf("execute outbox %s (%s): %v", se.ID, se.Kind, err)
		}
		executed++
	}
	return executed
}

func (h *wp201Harness) getDeliveries() []capturedCardDelivery {
	h.deliverMu.Lock()
	defer h.deliverMu.Unlock()
	out := make([]capturedCardDelivery, len(h.deliveries))
	copy(out, h.deliveries)
	return out
}

func (h *wp201Harness) seedBaseOrg(ctx context.Context) {
	h.t.Helper()
	nowMs := h.clock.Now().UTC().UnixMilli()
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		stmts := []struct {
			q    string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_main', 'Guild Hall Inc', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, feishu_group_id, created_at)
			  VALUES ('prj_alpha', 'org_main', 'Alpha Core', 'Development', 'hermes', 'oc_alpha', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, default_backend, feishu_group_id, created_at)
			  VALUES ('prj_beta', 'org_main', 'Beta Studio', 'Beta', 'hermes', 'oc_beta', ?)`, []any{nowMs}},
		}
		for _, s := range stmts {
			if _, err := w.ExecContext(ctx, s.q, s.args...); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("seedBaseOrg: %v", err)
	}
}

func (h *wp201Harness) seedMember(ctx context.Context, id, name, deptID, status string, focusUntil *int64) {
	h.t.Helper()
	if status == "" {
		status = "active"
	}
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		var deptArg any
		if deptID != "" {
			deptArg = deptID
		}
		var focusArg any
		if focusUntil != nil {
			focusArg = *focusUntil
		}
		_, err := w.ExecContext(ctx, `
			INSERT INTO member (id, feishu_open_id, name, language, status, focus_until, department_id)
			VALUES (?, ?, ?, 'en', ?, ?, ?)`,
			id, "ou_"+id, name, status, focusArg, deptArg,
		)
		return err
	})
	if err != nil {
		h.t.Fatalf("seedMember %s: %v", id, err)
	}
	h.verifier.tokens["tok_"+id] = identity.Session{
		MemberID: id,
		DeviceID: "dev_" + id,
	}
}

func (h *wp201Harness) grantRole(ctx context.Context, memberID, role, scope string) {
	h.t.Helper()
	nowMs := h.clock.Now().UTC().UnixMilli()
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
			VALUES (?, ?, ?, 'system', ?, 'wp201 test')`,
			memberID, role, scope, nowMs,
		)
		return err
	})
	if err != nil {
		h.t.Fatalf("grantRole %s %s %s: %v", memberID, role, scope, err)
	}
}

func (h *wp201Harness) setHubOwner(ctx context.Context, memberID string) {
	h.t.Helper()
	nowMs := h.clock.Now().UTC().UnixMilli()
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT OR REPLACE INTO hub_owner (id, member_id, since) VALUES (1, ?, ?)`,
			memberID, nowMs,
		)
		return err
	})
	if err != nil {
		h.t.Fatalf("setHubOwner: %v", err)
	}
}

func (h *wp201Harness) addProjectMember(ctx context.Context, projectID, memberID, role string) {
	h.t.Helper()
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT OR REPLACE INTO project_member (project_id, member_id, role_override) VALUES (?, ?, ?)`,
			projectID, memberID, role,
		)
		return err
	})
	if err != nil {
		h.t.Fatalf("addProjectMember: %v", err)
	}
}

func (h *wp201Harness) seedThreadWithActivity(
	ctx context.Context,
	threadID, projectID, visibility, creatorID, title, messageText string,
	at time.Time,
	usageCostMicro int64,
) {
	h.t.Helper()
	ts := at.UTC().UnixMilli()
	err := h.store.Tx(ctx, func(w *store.Writer) error {
		var projArg any
		if projectID != "" {
			projArg = projectID
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO thread (id, project_id, visibility, creator_id, title, status, branch, last_seq, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, 'active', 'main', 1, ?, ?)`,
			threadID, projArg, visibility, creatorID, title, ts, ts,
		); err != nil {
			return err
		}
		msgID := "msg_" + threadID
		if _, err := w.ExecContext(ctx, `
			INSERT INTO message (id, thread_id, seq, sender_id, client_msg_id, kind, mode, state, text, attachments, created_at)
			VALUES (?, ?, 1, ?, ?, 'prompt', 'queue', 'answered', ?, '[]', ?)`,
			msgID, threadID, creatorID, "cmsg_"+msgID, messageText, ts,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO topic_seq (topic, last_seq) VALUES (?, 1)
			ON CONFLICT(topic) DO UPDATE SET last_seq = MAX(last_seq, excluded.last_seq)`,
			"thread:"+threadID,
		); err != nil {
			return err
		}
		turnID := "trn_" + threadID
		if _, err := w.ExecContext(ctx, `
			INSERT INTO turn (id, thread_id, initiator_id, cosender_ids, state, backend, profile, model, started_at, ended_at, tokens_in, tokens_out)
			VALUES (?, ?, ?, '[]', 'completed', 'hermes', 'coordinator', 'claude-sonnet-4', ?, ?, 500, 200)`,
			turnID, threadID, creatorID, ts, ts+60_000,
		); err != nil {
			return err
		}
		if usageCostMicro > 0 {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO usage (id, turn_id, org_id, provider_account_id, model, tokens_in, tokens_out, cost_micro, at)
				VALUES (?, ?, 'org_main', 'pa_test', 'claude-sonnet-4', 500, 200, ?, ?)`,
				"usg_"+threadID, turnID, usageCostMicro, ts,
			); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("seedThreadWithActivity %s: %v", threadID, err)
	}
}

func (h *wp201Harness) ctxFor(memberID string) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID: memberID,
		DeviceID: "dev_" + memberID,
	})
}

func assertContainsNone(t *testing.T, label, haystack string, forbidden ...string) {
	t.Helper()
	lower := strings.ToLower(haystack)
	for _, needle := range forbidden {
		if needle == "" {
			continue
		}
		if strings.Contains(lower, strings.ToLower(needle)) {
			t.Errorf("%s leaked forbidden substring %q (snippet: %.300s)", label, needle, haystack)
		}
	}
}

func extractConnectReason(err error) string {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return ""
	}
	for _, d := range ce.Details() {
		var ed v1.ErrorDetail
		if proto.Unmarshal(d.Value, &ed) == nil && ed.GetReason() != "" {
			return ed.GetReason()
		}
	}
	return ""
}

// ---------- Acceptance Test 1: Fake Week Run (Mon–Fri) + V5/V6 Weekly Report & Q6 Budgets ----------

func TestWP201_FakeWeekRun_MonToFri_AndWeeklyBudgets(t *testing.T) {
	ctx := context.Background()
	loc, _ := time.LoadLocation("Asia/Shanghai")
	// Start Monday 2026-12-14 07:55 Asia/Shanghai
	mondayStart := time.Date(2026, 12, 14, 7, 55, 0, 0, loc)
	h := newWP201Harness(t, mondayStart, feishu.LocaleEN)
	h.runner.hallucinateBudget = true // verify Q6 defense-in-depth strips model-hallucinated budget keys when Unlimited

	h.seedBaseOrg(ctx)
	h.seedMember(ctx, "mem_owner", "Owner Alice", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_admin", "Admin Bob", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_lead", "Lead Carol", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_dev1", "Dev Dave", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_dev2", "Dev Eve", "dept_prod", "active", nil)

	h.setHubOwner(ctx, "mem_owner")
	h.grantRole(ctx, "mem_owner", "super_admin", "all")
	h.grantRole(ctx, "mem_admin", "admin", "all")
	h.grantRole(ctx, "mem_lead", "lead", "project:prj_alpha")
	h.grantRole(ctx, "mem_lead", "dept_lead", "department:dept_eng")
	h.grantRole(ctx, "mem_dev1", "developer", "project:prj_alpha")
	h.grantRole(ctx, "mem_dev2", "developer", "project:prj_beta")

	h.addProjectMember(ctx, "prj_alpha", "mem_owner", "lead")
	h.addProjectMember(ctx, "prj_alpha", "mem_lead", "lead")
	h.addProjectMember(ctx, "prj_alpha", "mem_dev1", "developer")
	h.addProjectMember(ctx, "prj_beta", "mem_dev2", "developer")

	// Dynamically configure exclusive window to 02:00–06:00 (NEVER default 01:00–05:00!) via settings.Registry.
	winJSON := `{"enabled":true,"start":"02:00","end":"06:00","days":["mon","tue","wed","thu","fri","sat","sun"],"tz":"hub_local"}`
	if _, err := h.settings.Set(ctx, settings.SetInput{
		Key:             settings.KeyExclusiveWindow,
		ValueJSON:       winJSON,
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
		Confirm:         true,
	}); err != nil {
		t.Fatalf("update exclusive window setting: %v", err)
	}

	// Private thread secret canaries (D2): MUST NEVER appear in ANY brief, update, 18:00 report, or weekly report!
	privateCanaries := []string{
		"thr_priv_dev1",
		"thr_priv_owner",
		"TOPSECRET_PRIVATE_TITLE_999",
		"SECRET_PRIVATE_SALARY_DISCUSSION_888",
		"OWNER_CONFIDENTIAL_BOARD_MEMO_777",
		"OWNER_PRIVATE_MSG_666",
		"job_priv_secret",
		"dec_priv_secret",
	}

	// Seed shared + private threads & operational V5/V6 telemetry.
	monMorning := time.Date(2026, 12, 14, 7, 30, 0, 0, loc)
	h.seedThreadWithActivity(ctx, "thr_shared_alpha", "prj_alpha", "shared", "mem_dev1",
		"Alpha Shared API Feature", "Implemented shared streaming endpoints", monMorning, 5_000_000)
	h.seedThreadWithActivity(ctx, "thr_shared_beta", "prj_beta", "shared", "mem_dev2",
		"Beta Shared UI Polish", "Refined team cards", monMorning, 2_000_000)
	// Private threads (member & owner) with high fake spend that MUST be excluded from weekly TotalSpendMicro!
	h.seedThreadWithActivity(ctx, "thr_priv_dev1", "prj_alpha", "private", "mem_dev1",
		"TOPSECRET_PRIVATE_TITLE_999", "SECRET_PRIVATE_SALARY_DISCUSSION_888", monMorning, 99_000_000)
	h.seedThreadWithActivity(ctx, "thr_priv_owner", "prj_alpha", "private", "mem_owner",
		"OWNER_CONFIDENTIAL_BOARD_MEMO_777", "OWNER_PRIVATE_MSG_666", monMorning, 88_000_000)

	// Seed V5 + V6 ops rows: build nodes, cloud runner, build jobs across all routes, swap-wear,
	// 30d vs 60d credential expiries, on-duty slot, backup target, archive remote, client crashes,
	// pending approval, private job & private decision (to prove exclusion).
	tueNoon := time.Date(2026, 12, 15, 12, 0, 0, 0, loc)
	wedNoon := time.Date(2026, 12, 16, 12, 0, 0, 0, loc)
	thuNoon := time.Date(2026, 12, 17, 12, 0, 0, 0, loc)
	friDay := time.Date(2026, 12, 18, 17, 0, 0, 0, loc)

	if err := h.store.Tx(ctx, func(w *store.Writer) error {
		nowMs := monMorning.UTC().UnixMilli()
		// Build node (`mac-studio-1`) & enabled cloud runner (`gha-macos-ci`) with NULL spend_cap_micro (Unlimited).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO build_nodes (id, name, owner_member_id, os, capabilities_json, trusted_signing, state, created_by, created_at)
			VALUES ('nod_studio1', 'mac-studio-1', 'mem_admin', 'macos', '["ios_build"]', 1, 'online', 'mem_admin', ?)`,
			nowMs,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO cloud_runner (id, name, provider, repository, labels_json, cost_per_minute_note, spend_cap_micro, enabled, created_by, created_at)
			VALUES ('clr_gha1', 'gha-macos-ci', 'github_actions', 'org/repo', '["macos-15"]', '$0.08/min', NULL, 1, 'mem_admin', ?)`,
			nowMs,
		); err != nil {
			return err
		}

		// Build jobs across hub, node:nod_studio1, cloud:clr_gha1, window (heavy_window), plus 1 private thread job (excluded).
		jobs := []struct {
			id, proj, thr, init, kind, state, route, waitReason, summary string
			created, started, ended                                      int64
		}{
			{"job_hub_1", "prj_alpha", "thr_shared_alpha", "mem_dev1", "go_test", "succeeded", "hub", "", "hub tests ok",
				tueNoon.UTC().UnixMilli(), tueNoon.Add(10 * time.Second).UTC().UnixMilli(), tueNoon.Add(40 * time.Second).UTC().UnixMilli()},
			{"job_node_1", "prj_alpha", "thr_shared_alpha", "mem_dev1", "ios_archive", "succeeded", "node:nod_studio1", "", "ios signed",
				wedNoon.UTC().UnixMilli(), wedNoon.Add(30 * time.Second).UTC().UnixMilli(), wedNoon.Add(180 * time.Second).UTC().UnixMilli()},
			{"job_cloud_1", "prj_alpha", "thr_shared_alpha", "mem_dev1", "macos_release", "succeeded", "cloud:clr_gha1", "", "gha build ok",
				wedNoon.Add(time.Hour).UTC().UnixMilli(), wedNoon.Add(time.Hour + 45*time.Second).UTC().UnixMilli(), wedNoon.Add(time.Hour + 10*time.Minute).UTC().UnixMilli()},
			{"job_win_1", "prj_beta", "thr_shared_beta", "mem_dev2", "android_release", "succeeded", "window", "heavy_window", "nightly heavy ok",
				thuNoon.UTC().UnixMilli(), thuNoon.Add(120 * time.Second).UTC().UnixMilli(), thuNoon.Add(5 * time.Minute).UTC().UnixMilli()},
			{"job_priv_secret", "prj_alpha", "thr_priv_dev1", "mem_dev1", "go_test", "failed", "hub", "", "TOPSECRET_PRIVATE_TITLE_999 failed",
				thuNoon.UTC().UnixMilli(), thuNoon.Add(5 * time.Second).UTC().UnixMilli(), thuNoon.Add(10 * time.Second).UTC().UnixMilli()},
		}
		for _, j := range jobs {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO build_job (id, kind, project_id, thread_id, initiator_id, priority, state, cmd, timeout_s, route, wait_reason, summary, enqueued_at, started_at, ended_at)
				VALUES (?, ?, ?, ?, ?, 'normal', ?, 'go test', 600, ?, ?, ?, ?, ?, ?)`,
				j.id, j.kind, j.proj, j.thr, j.init, j.state, j.route, j.waitReason, j.summary, j.created, j.started, j.ended,
			); err != nil {
				return err
			}
		}

		// Cloud runner metered usage (`cloud_minutes:clr_gha1` -> 18 minutes, $1.44).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO usage (id, org_id, model, tokens_in, tokens_out, cost_micro, at)
			VALUES ('usg_cloud_1', 'org_main', 'cloud_minutes:clr_gha1', 18, 0, 1440000, ?)`,
			wedNoon.UTC().UnixMilli(),
		); err != nil {
			return err
		}

		// Private decision & shared PR/decision.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO decision (id, thread_id, what, why, who, at) VALUES
			('dec_shared_1', 'thr_shared_alpha', 'Adopt Connect RPC v2', 'Typed clients', 'mem_lead', ?),
			('dec_priv_secret', 'thr_priv_dev1', 'TOPSECRET_PRIVATE_TITLE_999', 'private', 'mem_dev1', ?)`,
			tueNoon.UTC().UnixMilli(), tueNoon.UTC().UnixMilli(),
		); err != nil {
			return err
		}

		// Pending approval on shared thread.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO approval_ref (id, category, origin_id, state, deadline)
			VALUES ('apr_shared_1', 'release_sign', 'thr_shared_alpha', 'pending', ?)`,
			friDay.Add(24*time.Hour).UTC().UnixMilli(),
		); err != nil {
			return err
		}

		// Swap-wear daily metric exceeding lean cap (SwapWearDailyBytes on lean + 1 GiB).
		swapOverCap := int64(limits.For(limits.Lean, limits.DiskNormal).SwapWearDailyBytes()) + (int64(1) << 30)
		if _, err := w.ExecContext(ctx, `
			INSERT INTO metrics_daily (day, swapout_bytes, peak_swap_used, peak_compressed)
			VALUES ('2026-12-16', ?, ?, ?)`,
			swapOverCap, int64(2)<<30, int64(1)<<30,
		); err != nil {
			return err
		}

		// Credential expiries: 1 within 30d (10d from Friday), 1 beyond 30d (60d from Friday).
		if _, err := w.ExecContext(ctx, `
			INSERT INTO credential_expiries (id, kind, path, expires_at) VALUES
			('cred_10d', 'provisioning_profile', 'ios-dist-profile.mobileprovision', ?),
			('cred_60d', 'windows_pfx', 'mac-long-lived.p12', ?)`,
			friDay.AddDate(0, 0, 10).UTC().UnixMilli(),
			friDay.AddDate(0, 0, 60).UTC().UnixMilli(),
		); err != nil {
			return err
		}

		// On-duty roster & slot covering the week for Lead Carol.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO on_duty_roster (id, name, timezone, rotation, handoff_time, rotation_json, enabled, updated_at)
			VALUES ('odr_ops', 'Ops Rotation', 'Asia/Shanghai', 'weekly', '09:00', '{}', 1, ?)`, nowMs,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO on_duty_slot (id, roster_id, member_id, kind, starts_at, ends_at)
			VALUES ('ods_wk1', 'odr_ops', 'mem_lead', 'primary', ?, ?)`,
			mondayStart.UTC().UnixMilli(), friDay.Add(24*time.Hour).UTC().UnixMilli(),
		); err != nil {
			return err
		}

		// Backup target + Archive remote + Client crashes.
		if _, err := w.ExecContext(ctx, `
			INSERT INTO backup_target (id, name, kind, config_json, enabled, last_backup_at, last_restore_test_at, last_restore_test_result, created_by, created_at)
			VALUES ('bkt_nas1', 'office-nas', 'nas', '{"path":"/Volumes/NAS"}', 1, ?, ?, 'ok', 'mem_admin', ?)`,
			thuNoon.UTC().UnixMilli(), wedNoon.UTC().UnixMilli(), nowMs,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO archive_remote (id, url, auth_kind, layout, last_push_at, lag_seconds, status, updated_by, updated_at)
			VALUES (1, 'git@example.com:guild/archive.git', 'ssh_deploy_key', 'single_repo', ?, 45, 'ok', 'mem_admin', ?)`,
			thuNoon.UTC().UnixMilli(), nowMs,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO client_error (id, member_id, platform, app_version, build, kind, stack_hash, created_at) VALUES
			('cer_1', 'mem_dev1', 'macos', '1.0.0', '100', 'crash', 'hash_a', ?),
			('cer_2', 'mem_dev1', 'macos', '1.0.0', '100', 'crash', 'hash_a', ?),
			('cer_3', 'mem_dev2', 'ios', '1.0.0', '100', 'hang', 'hash_b', ?)`,
			tueNoon.UTC().UnixMilli(), wedNoon.UTC().UnixMilli(), thuNoon.UTC().UnixMilli(),
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed weekly ops data: %v", err)
	}

	// Raise real alerts via alerts.Service (strictly following AGENTS.md §4 — zero direct alert SQL writes!).
	h.clock.Set(tueNoon)
	critRes, err := h.alerts.Raise(ctx, alerts.RaiseInput{
		Kind:       "disk_low",
		Severity:   alerts.SeverityCritical,
		Source:     "mempressure",
		SubjectRef: "hub_disk",
		DedupeKey:  "disk_low:hub",
	})
	if err != nil {
		t.Fatalf("raise critical alert: %v", err)
	}
	h.clock.Advance(2 * time.Minute)
	if _, err := h.alerts.AckAlert(ctx, alerts.AckInput{
		AlertID: critRes.Alert.ID,
		ActorID: "mem_admin",
	}); err != nil {
		t.Fatalf("ack critical alert: %v", err)
	}
	// Raise a warning alert that escalates all the way to all admins via alerts.TickEscalations.
	h.clock.Set(wedNoon)
	if _, err := h.alerts.Raise(ctx, alerts.RaiseInput{
		Kind:       "node_offline",
		Severity:   alerts.SeverityWarning,
		Source:     "nodes",
		SubjectRef: "nod_studio1",
		DedupeKey:  "node_offline:nod_studio1",
	}); err != nil {
		t.Fatalf("raise warning alert: %v", err)
	}
	// Advance past initial escalation (30m) + second escalation (10m) so escalation_level reaches 2.
	h.clock.Advance(35 * time.Minute)
	if _, err := h.alerts.TickEscalations(ctx); err != nil {
		t.Fatalf("TickEscalations 1: %v", err)
	}
	h.clock.Advance(15 * time.Minute)
	if _, err := h.alerts.TickEscalations(ctx); err != nil {
		t.Fatalf("TickEscalations 2: %v", err)
	}
	// Raise an info swap-wear alert.
	if _, err := h.alerts.Raise(ctx, alerts.RaiseInput{
		Kind:       "swap_wear",
		Severity:   alerts.SeverityInfo,
		Source:     "mempressure",
		SubjectRef: "2026-12-16",
		DedupeKey:  "swap_wear:2026-12-16",
	}); err != nil {
		t.Fatalf("raise swap_wear alert: %v", err)
	}

	// Reset clock back to Monday 07:55 and simulate the ENTIRE work week Mon–Fri!
	h.clock.Set(mondayStart)
	if err := h.scheduler.Tick(ctx); err != nil {
		t.Fatalf("initial tick Mon 07:55: %v", err)
	}
	h.scheduler.WaitHandlers()
	h.drainOutbox(ctx)

	days := []time.Time{
		time.Date(2026, 12, 14, 0, 0, 0, 0, loc), // Mon
		time.Date(2026, 12, 15, 0, 0, 0, 0, loc), // Tue
		time.Date(2026, 12, 16, 0, 0, 0, 0, loc), // Wed
		time.Date(2026, 12, 17, 0, 0, 0, 0, loc), // Thu
		time.Date(2026, 12, 18, 0, 0, 0, 0, loc), // Fri
	}

	for idx, d := range days {
		dayStr := d.Format("2006-01-02")

		// 1. 08:05 Personal Daily Updates.
		h.clock.Set(time.Date(d.Year(), d.Month(), d.Day(), 8, 5, 5, 0, loc))
		if err := h.scheduler.Tick(ctx); err != nil {
			t.Fatalf("%s 08:05 tick: %v", dayStr, err)
		}
		h.scheduler.WaitHandlers()

		du, err := h.svc.GetDailyUpdate(ctx, "mem_dev1", dayStr, "")
		if err != nil {
			t.Fatalf("%s GetDailyUpdate mem_dev1: %v", dayStr, err)
		}
		if du.Confirmed {
			t.Fatalf("%s expected draft unconfirmed before confirmation", dayStr)
		}

		// On Monday and Friday, member edits & confirms their daily update; verify non-owner is refused.
		if idx == 0 || idx == 4 {
			if _, err := h.svc.ConfirmDailyUpdate(ctx, reports.ConfirmDailyUpdateInput{
				ActorID:      "mem_dev2",
				ReportID:     du.Report.ID,
				BodyMarkdown: "hijack attempt",
			}); !errors.Is(err, reports.ErrRoleDenied) {
				t.Fatalf("%s expected ErrRoleDenied for non-owner confirm, got %v", dayStr, err)
			}

			editedBody := fmt.Sprintf("Confirmed update for %s: shipped shared Alpha API checks.", dayStr)
			confirmed, err := h.svc.ConfirmDailyUpdate(ctx, reports.ConfirmDailyUpdateInput{
				ActorID:        "mem_dev1",
				ReportID:       du.Report.ID,
				BodyMarkdown:   editedBody,
				IdempotencyKey: "idem_du_" + dayStr,
			})
			if err != nil {
				t.Fatalf("%s ConfirmDailyUpdate: %v", dayStr, err)
			}
			if !confirmed.Confirmed || confirmed.Report.Markdown != editedBody {
				t.Fatalf("%s confirm mismatch: confirmed=%v markdown=%q", dayStr, confirmed.Confirmed, confirmed.Report.Markdown)
			}
			// Idempotent repeat confirmation must NOT duplicate daily_log_entry.
			var logCountBefore, logCountAfter int
			_ = h.store.Read(ctx, func(r *store.Reader) error {
				return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM daily_log_entry WHERE ref = ?`, du.Report.ID).Scan(&logCountBefore)
			})
			if _, err := h.svc.ConfirmDailyUpdate(ctx, reports.ConfirmDailyUpdateInput{
				ActorID:      "mem_dev1",
				ReportID:     du.Report.ID,
				BodyMarkdown: editedBody,
			}); err != nil {
				t.Fatalf("%s repeat ConfirmDailyUpdate: %v", dayStr, err)
			}
			_ = h.store.Read(ctx, func(r *store.Reader) error {
				return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM daily_log_entry WHERE ref = ?`, du.Report.ID).Scan(&logCountAfter)
			})
			if logCountBefore != 1 || logCountAfter != 1 {
				t.Fatalf("%s expected exactly 1 daily_log_entry for confirmed update, got before=%d after=%d", dayStr, logCountBefore, logCountAfter)
			}
		}

		// 2. 08:30 Morning Brief (P23 + Feishu Card).
		h.clock.Set(time.Date(d.Year(), d.Month(), d.Day(), 8, 30, 5, 0, loc))
		if err := h.scheduler.Tick(ctx); err != nil {
			t.Fatalf("%s 08:30 tick: %v", dayStr, err)
		}
		h.scheduler.WaitHandlers()
		h.drainOutbox(ctx)

		brief, err := h.svc.GetMorningBrief(ctx, dayStr)
		if err != nil {
			t.Fatalf("%s GetMorningBrief: %v", dayStr, err)
		}
		if brief.State != reports.StateReady {
			t.Fatalf("%s expected morning brief Ready, got %s", dayStr, brief.State)
		}
		assertContainsNone(t, dayStr+" morning_brief", brief.Markdown, privateCanaries...)

		// 3. Friday 17:00 Weekly Report.
		if d.Weekday() == time.Friday {
			h.clock.Set(time.Date(d.Year(), d.Month(), d.Day(), 17, 0, 5, 0, loc))
			if err := h.scheduler.Tick(ctx); err != nil {
				t.Fatalf("%s 17:00 tick: %v", dayStr, err)
			}
			h.scheduler.WaitHandlers()
			h.drainOutbox(ctx)
		}

		// 4. 18:00 Daily Lead Report + Evening Handoff.
		h.clock.Set(time.Date(d.Year(), d.Month(), d.Day(), 18, 0, 5, 0, loc))
		if err := h.scheduler.Tick(ctx); err != nil {
			t.Fatalf("%s 18:00 tick: %v", dayStr, err)
		}
		h.scheduler.WaitHandlers()
		h.drainOutbox(ctx)

		leadRpt, err := h.svc.GetReport(ctx, reports.KindDailySummary, "team", dayStr)
		if err != nil {
			t.Fatalf("%s 18:00 team daily_summary: %v", dayStr, err)
		}
		if leadRpt.State != reports.StateReady {
			t.Fatalf("%s 18:00 daily_summary state=%s", dayStr, leadRpt.State)
		}
		assertContainsNone(t, dayStr+" daily_summary", leadRpt.Markdown, privateCanaries...)
	}

	// Verify 5/5 workday morning briefs & 5/5 workday 18:00 team lead reports were persisted!
	briefs, err := h.svc.ListBriefs(ctx, 10)
	if err != nil {
		t.Fatalf("ListBriefs: %v", err)
	}
	if len(briefs) != 5 {
		t.Fatalf("expected 5/5 workday morning briefs, got %d", len(briefs))
	}
	leadReports, err := h.svc.ListReports(ctx, reports.KindDailySummary, "team", 10)
	if err != nil {
		t.Fatalf("ListReports daily_summary: %v", err)
	}
	if len(leadReports) != 5 {
		t.Fatalf("expected 5/5 workday 18:00 lead reports, got %d", len(leadReports))
	}

	// Verify Feishu interactive brief cards delivered for all 5 workdays!
	deliveries := h.getDeliveries()
	briefCardDays := make(map[string]bool)
	var weeklyCardUnlimited string
	for _, del := range deliveries {
		assertContainsNone(t, "feishu_delivery_"+del.SideEffectID, del.RawCardJSON+del.Payload.Text, privateCanaries...)
		if del.Payload.MsgType == "interactive" {
			for _, d := range days {
				ds := d.Format("2006-01-02")
				if strings.Contains(del.RawCardJSON, "Morning brief") && strings.Contains(del.RawCardJSON, ds) {
					briefCardDays[ds] = true
				}
			}
			if strings.Contains(del.RawCardJSON, "2026-W") {
				weeklyCardUnlimited = del.RawCardJSON
			}
		}
	}
	if len(briefCardDays) != 5 {
		t.Fatalf("expected 5/5 Feishu morning brief cards delivered via outbox, got %d (%v)", len(briefCardDays), briefCardDays)
	}
	if weeklyCardUnlimited == "" {
		t.Fatalf("expected Friday 17:00 weekly report Feishu card to be delivered via outbox")
	}

	// Verify EVERY reporter RunRequest was sender-free & private-thread-free!
	var weeklyInputUnlimited string
	for _, req := range h.runner.Requests() {
		assertContainsNone(t, fmt.Sprintf("RunRequest(%s,%s)", req.Kind, req.Scope), string(req.InputJSON), privateCanaries...)
		if strings.HasPrefix(req.Scope, "member:") {
			t.Errorf("RunRequest.Scope leaked member identity: %q", req.Scope)
		}
		if req.Kind == reports.KindDailyUpdate {
			assertContainsNone(t, "daily_update_input_sender_free", string(req.InputJSON), "mem_dev1", "mem_dev2", "Dev Dave", "Dev Eve")
		}
		if req.Kind == reports.KindWeeklySummary {
			weeklyInputUnlimited = string(req.InputJSON)
			// On-duty person names/IDs MUST NOT be passed to the model (sender-free invariant)!
			assertContainsNone(t, "weekly_input_sender_free", weeklyInputUnlimited, "mem_lead", "Lead Carol")
		}
	}
	if weeklyInputUnlimited == "" {
		t.Fatalf("expected at least one weekly_summary RunRequest")
	}

	// Verify Friday 17:00 Weekly Report (Pass 1: ALL budgets Unlimited / nil -> ZERO budget line!).
	weeklyUnlimited, err := h.svc.GetWeeklyReport(ctx, "team", "2026-12-18")
	if err != nil {
		t.Fatalf("GetWeeklyReport (unlimited): %v", err)
	}
	if weeklyUnlimited.State != reports.StateReady {
		t.Fatalf("expected weekly report Ready, got %s", weeklyUnlimited.State)
	}
	md := weeklyUnlimited.Markdown
	assertContainsNone(t, "weekly_unlimited_no_private", md, privateCanaries...)
	// V6 Q6/R50: ZERO occurrence of "budget" in InputJSON, Markdown, OR Feishu card when Unlimited!
	assertContainsNone(t, "weekly_unlimited_input_no_budget", weeklyInputUnlimited, "budget")
	assertContainsNone(t, "weekly_unlimited_markdown_no_budget", md, "budget")
	assertContainsNone(t, "weekly_unlimited_card_no_budget", weeklyCardUnlimited, "budget")
	// Dynamic exclusive window: MUST show 02:00–06:00 and NEVER hardcoded 01:00 or 05:00!
	assertContainsNone(t, "weekly_no_hardcoded_window", md+weeklyCardUnlimited, "01:00", "05:00")
	// 60d credential expiry MUST NOT appear in 30-day expiry list!
	assertContainsNone(t, "weekly_no_60d_expiry", md, "mac-long-lived.p12")

	// Assert ALL required V5 + V6 lines ARE present in Markdown (and key lines in Feishu card):
	requiredSubstrings := []string{
		"Build queue wait:",
		"p95",
		"node: mac-studio-1",
		"cloud: gha-macos-ci",
		"18 min",
		"Heavy-window runs (02:00–06:00): 1",
		"Swap-wear warnings: 1 day(s) (2026-12-16)",
		"ios-dist-profile.mobileprovision",
		"Alerts:",
		"escalated to all admins",
		"Lead Carol",
		"office-nas",
		"Archive remote: ok",
		"lag 45s",
		"macos: 2",
		"ios: 1",
	}
	for _, want := range requiredSubstrings {
		if !strings.Contains(md, want) {
			t.Errorf("weekly report Markdown missing %q\nFull Markdown:\n%s", want, md)
		}
	}
	for _, want := range []string{"cloud: gha-macos-ci", "02:00–06:00", "Swap-wear", "p95"} {
		if !strings.Contains(weeklyCardUnlimited, want) {
			t.Errorf("weekly Feishu card missing %q\nCard:\n%s", want, weeklyCardUnlimited)
		}
	}

	// Verify private-thread usage spend ($99 + $88) was excluded from metered spend ($5 + $2 + $1.44 + reporter runs < $15)!
	opsUnlimited, err := h.svc.ComputeWeeklyOpsSummary(ctx, "", "2026-12-14", "2026-12-18", friDay)
	if err != nil {
		t.Fatalf("ComputeWeeklyOpsSummary: %v", err)
	}
	if opsUnlimited.TotalSpendMicro >= 50_000_000 {
		t.Errorf("private thread usage leaked into TotalSpendMicro: got %d micro-USD", opsUnlimited.TotalSpendMicro)
	}
	if len(opsUnlimited.ConfiguredBudgets) != 0 {
		t.Errorf("expected 0 ConfiguredBudgets when Unlimited, got %+v", opsUnlimited.ConfiguredBudgets)
	}

	// Pass 2: Admin explicitly sets an org monthly budget cap ($50.00) -> weekly report MUST now include Budget!
	if err := h.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx,
			`INSERT INTO budget (scope_kind, scope_id, period, cap_micro) VALUES ('org', 'org_main', 'month', 50000000)`,
		)
		return err
	}); err != nil {
		t.Fatalf("insert explicit budget cap: %v", err)
	}

	resWithBudget, err := h.svc.RunWeeklyReport(ctx, friDay, "", reports.RunOptions{
		Force: true,
		DueAt: friDay.UTC().UnixMilli(),
	})
	if err != nil {
		t.Fatalf("RunWeeklyReport (with budget): %v", err)
	}
	h.drainOutbox(ctx)

	if len(resWithBudget.Ops.ConfiguredBudgets) != 1 {
		t.Fatalf("expected 1 ConfiguredBudget after setting cap, got %+v", resWithBudget.Ops.ConfiguredBudgets)
	}
	if resWithBudget.Ops.ConfiguredBudgets[0].SpentMicro <= 0 || resWithBudget.Ops.ConfiguredBudgets[0].SpentMicro >= 50_000_000 {
		t.Errorf("expected positive shared-only org budget spend (private excluded), got %d micro-USD", resWithBudget.Ops.ConfiguredBudgets[0].SpentMicro)
	}
	if !strings.Contains(resWithBudget.Report.Markdown, "**Budgets**") || !strings.Contains(resWithBudget.Report.Markdown, "$50.00") {
		t.Errorf("expected explicit budget section with $50.00 cap in Markdown:\n%s", resWithBudget.Report.Markdown)
	}
	// Verify latest delivered weekly card also carries the explicit budget line with shared spend & $50.00 cap.
	allDeliveries := h.getDeliveries()
	lastCard := allDeliveries[len(allDeliveries)-1].RawCardJSON
	if !strings.Contains(lastCard, "Budget (org:org_main, month):") || !strings.Contains(lastCard, "$50.00") {
		t.Errorf("expected explicit budget line in Feishu weekly card:\n%s", lastCard)
	}

	// Verify bilingual zh-Hans Feishu morning brief card renders & validates cleanly too!
	zhCard := feishu.RenderBriefCard(feishu.LocaleZhHans, feishu.DeepLinkConfig{}, feishu.BriefCardData{
		Date:           "2026-12-18",
		ActiveProjects: 2,
		LiveThreads:    2,
		Highlights:     []string{"今日进度正常"},
	})
	zhCardBytes, err := json.Marshal(zhCard)
	if err != nil {
		t.Fatalf("marshal zh-Hans brief card: %v", err)
	}
	if err := feishu.ValidateCardJSON(zhCardBytes); err != nil {
		t.Fatalf("zh-Hans brief card validation failed: %v", err)
	}
	if !strings.Contains(string(zhCardBytes), "晨间简报") {
		t.Errorf("expected zh-Hans brief card title '晨间简报', got %s", string(zhCardBytes))
	}
}

// ---------- Acceptance Test 2: Missed 08:30 Morning Brief + "Run now" ----------

func TestWP201_MissedMorningBrief_OfflineAndRunNow(t *testing.T) {
	ctx := context.Background()
	loc, _ := time.LoadLocation("Asia/Shanghai")

	t.Run("hub_offline_0800_to_0900_missed_then_run_now", func(t *testing.T) {
		t0800 := time.Date(2026, 12, 15, 8, 0, 0, 0, loc) // Tuesday 08:00
		h := newWP201Harness(t, t0800, feishu.LocaleEN)
		h.seedBaseOrg(ctx)
		h.seedMember(ctx, "mem_owner", "Owner Alice", "dept_eng", "active", nil)
		h.seedMember(ctx, "mem_dev1", "Dev Dave", "dept_eng", "active", nil)
		h.setHubOwner(ctx, "mem_owner")
		h.grantRole(ctx, "mem_owner", "super_admin", "all")
		h.addProjectMember(ctx, "prj_alpha", "mem_dev1", "developer")
		h.seedThreadWithActivity(ctx, "thr_tue_1", "prj_alpha", "shared", "mem_dev1",
			"Tuesday Shared Task", "Progress update", t0800.Add(-30*time.Minute), 1000)

		// 08:00 live tick persists watermark 08:00 in SQLite.
		if err := h.scheduler.Tick(ctx); err != nil {
			t.Fatalf("08:00 tick: %v", err)
		}
		h.scheduler.WaitHandlers()

		// Hub goes offline across 08:05 and 08:30, restarts at 09:05.
		t0905 := time.Date(2026, 12, 15, 9, 5, 0, 0, loc)
		h.clock.Set(t0905)
		schedAfterBoot, err := scheduler.New(scheduler.Config{
			Store:    h.store,
			BootID:   "boot_wp201_2",
			Caps:     limits.For(limits.Lean, limits.DiskNormal),
			Location: loc,
			Clock:    h.clock,
			Alerts:   alerts.NewSchedulerSink(h.alerts),
			Audit:    schedAuditAdapter{log: h.audit},
		})
		if err != nil {
			t.Fatalf("new restarted scheduler: %v", err)
		}
		if err := h.svc.RegisterSchedulerHandlers(schedAfterBoot); err != nil {
			t.Fatalf("RegisterSchedulerHandlers on restarted scheduler: %v", err)
		}

		missed, err := schedAfterBoot.SweepMissed(ctx)
		if err != nil {
			t.Fatalf("SweepMissed: %v", err)
		}
		foundMissedBrief := false
		for _, m := range missed {
			if m.Job == scheduler.JobMorningBrief {
				foundMissedBrief = true
			}
		}
		if !foundMissedBrief {
			t.Fatalf("expected morning_brief in missed schedules, got %+v", missed)
		}

		// BriefService.GetBrief MUST surface REPORT_STATE_MISSED with "Run now"!
		memberCtx := h.ctxFor("mem_dev1")
		getResp, err := h.briefRPC.GetBrief(memberCtx, &v1.GetBriefRequest{Date: "2026-12-15"})
		if err != nil {
			t.Fatalf("GetBrief (missed): %v", err)
		}
		if getResp.GetBrief().GetState() != v1.ReportState_REPORT_STATE_MISSED {
			t.Fatalf("expected REPORT_STATE_MISSED, got %v", getResp.GetBrief().GetState())
		}
		if !strings.Contains(strings.ToLower(getResp.GetBrief().GetBodyMarkdown()), "run now") {
			t.Errorf("expected missed brief body to mention 'Run now', got %q", getResp.GetBrief().GetBodyMarkdown())
		}

		// Trigger "Run now" via BriefService.GenerateNow!
		genResp, err := h.briefRPC.GenerateNow(memberCtx, &v1.GenerateNowRequest{
			Date:           "2026-12-15",
			IdempotencyKey: "idem_run_now_tue",
		})
		if err != nil {
			t.Fatalf("GenerateNow: %v", err)
		}
		if genResp.GetBrief().GetState() != v1.ReportState_REPORT_STATE_READY {
			t.Fatalf("expected REPORT_STATE_READY after GenerateNow, got %v", genResp.GetBrief().GetState())
		}
		h.drainOutbox(ctx)

		// Verify schedule_run transitioned to `done` for morning_brief.
		var schedState string
		if err := h.store.Read(ctx, func(r *store.Reader) error {
			return r.QueryRowContext(ctx,
				`SELECT state FROM schedule_run WHERE job = ? ORDER BY due_at DESC LIMIT 1`,
				scheduler.JobMorningBrief,
			).Scan(&schedState)
		}); err != nil {
			t.Fatalf("read schedule_run: %v", err)
		}
		if schedState != string(scheduler.StateDone) {
			t.Errorf("expected morning_brief schedule_run state 'done', got %q", schedState)
		}

		// Verify audit recorded `schedule.run_now` and `report.published`.
		var runNowAudits, pubAudits int
		_ = h.store.Read(ctx, func(r *store.Reader) error {
			_ = r.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE action = 'schedule.run_now'`).Scan(&runNowAudits)
			_ = r.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE action = 'report.published'`).Scan(&pubAudits)
			return nil
		})
		if runNowAudits == 0 || pubAudits == 0 {
			t.Errorf("expected schedule.run_now (%d) and report.published (%d) audit rows", runNowAudits, pubAudits)
		}

		// Subsequent GetBrief returns Ready, and repeat GenerateNow does not duplicate Feishu delivery!
		getAfter, err := h.briefRPC.GetBrief(memberCtx, &v1.GetBriefRequest{Date: "2026-12-15"})
		if err != nil {
			t.Fatalf("GetBrief after Run now: %v", err)
		}
		if getAfter.GetBrief().GetState() != v1.ReportState_REPORT_STATE_READY {
			t.Fatalf("expected REPORT_STATE_READY after Run now, got %v", getAfter.GetBrief().GetState())
		}
		deliveriesBefore := len(h.getDeliveries())
		genAgain, err := h.briefRPC.GenerateNow(memberCtx, &v1.GenerateNowRequest{
			Date:           "2026-12-15",
			IdempotencyKey: "idem_run_now_tue_second",
		})
		if err != nil {
			t.Fatalf("repeat GenerateNow: %v", err)
		}
		if genAgain.GetBrief().GetId() != genResp.GetBrief().GetId() {
			t.Errorf("repeat GenerateNow created duplicate brief %s != %s", genAgain.GetBrief().GetId(), genResp.GetBrief().GetId())
		}
		h.drainOutbox(ctx)
		if len(h.getDeliveries()) != deliveriesBefore {
			t.Errorf("repeat GenerateNow queued duplicate Feishu delivery (%d -> %d)", deliveriesBefore, len(h.getDeliveries()))
		}
	})

	t.Run("c26_two_hour_memory_guard_missed_then_run_now", func(t *testing.T) {
		t1040 := time.Date(2026, 12, 16, 10, 40, 0, 0, loc) // Wednesday 10:40 (2h10m after 08:30!)
		h := newWP201Harness(t, t1040, feishu.LocaleEN)
		h.seedBaseOrg(ctx)
		h.seedMember(ctx, "mem_dev1", "Dev Dave", "dept_eng", "active", nil)

		// Memory guard is Critical and DueAt is > 2h in the past -> C26 marks brief missed.
		h.memGuard.Set(mempressure.LevelCritical)
		due0830 := time.Date(2026, 12, 16, 8, 30, 0, 0, loc)
		_, err := h.svc.RunMorningBrief(ctx, due0830, reports.RunOptions{
			WaitForGate: true,
			DueAt:       due0830.UTC().UnixMilli(),
		})
		if !errors.Is(err, reports.ErrMissed) {
			t.Fatalf("expected ErrMissed after 2h memory guard delay, got %v", err)
		}

		// GetBrief reports StateMissed with "Run now".
		missedRec, err := h.svc.GetMorningBrief(ctx, "2026-12-16")
		if err != nil {
			t.Fatalf("GetMorningBrief (C26 missed): %v", err)
		}
		if missedRec.State != reports.StateMissed {
			t.Fatalf("expected StateMissed, got %s", missedRec.State)
		}
		if !strings.Contains(strings.ToLower(missedRec.Markdown), "run now") {
			t.Errorf("expected 'Run now' hint in C26 missed brief, got %q", missedRec.Markdown)
		}

		// Memory pressure clears -> "Run now" generates the brief cleanly!
		h.memGuard.Set(mempressure.LevelNormal)
		readyRec, err := h.svc.RunMorningBriefNow(ctx, "mem_dev1", "2026-12-16", "")
		if err != nil {
			t.Fatalf("RunMorningBriefNow after pressure cleared: %v", err)
		}
		if readyRec.State != reports.StateReady {
			t.Fatalf("expected StateReady, got %s", readyRec.State)
		}
	})
}

// ---------- Acceptance Test 3: TeamService Role Scoping, Privacy Toggle, and D2 Isolation ----------

func TestWP201_TeamService_RoleScoping_Privacy_And_D2Isolation(t *testing.T) {
	ctx := context.Background()
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, loc)
	h := newWP201Harness(t, now, feishu.LocaleEN)
	h.seedBaseOrg(ctx)

	futureFocus := now.Add(2 * time.Hour).UTC().UnixMilli()
	pastFocus := now.Add(-1 * time.Hour).UTC().UnixMilli()

	h.seedMember(ctx, "mem_owner", "Owner Alice", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_admin", "Admin Bob", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_exec", "Exec Frank", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_dept_lead", "DeptLead Grace", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_proj_lead", "ProjLead Heidi", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_dev_eng", "Dev Ivan", "dept_eng", "active", &futureFocus)
	h.seedMember(ctx, "mem_dev_prod", "Dev Judy", "dept_prod", "active", &pastFocus)

	h.setHubOwner(ctx, "mem_owner")
	h.grantRole(ctx, "mem_owner", "super_admin", "all")
	h.grantRole(ctx, "mem_admin", "admin", "all")
	h.grantRole(ctx, "mem_exec", "executive", "all")
	h.grantRole(ctx, "mem_dept_lead", "dept_lead", "department:dept_eng")
	h.grantRole(ctx, "mem_proj_lead", "lead", "project:prj_alpha")
	h.grantRole(ctx, "mem_dev_eng", "developer", "project:prj_alpha")
	h.grantRole(ctx, "mem_dev_prod", "developer", "project:prj_beta")

	h.addProjectMember(ctx, "prj_alpha", "mem_proj_lead", "lead")
	h.addProjectMember(ctx, "prj_alpha", "mem_dev_eng", "developer")
	h.addProjectMember(ctx, "prj_beta", "mem_dev_prod", "developer")

	// Shared activity in both departments/projects.
	h.seedThreadWithActivity(ctx, "thr_eng_shared", "prj_alpha", "shared", "mem_dev_eng",
		"Eng Shared Feature", "Public eng update", now.Add(-30*time.Minute), 1000)
	h.seedThreadWithActivity(ctx, "thr_prod_shared", "prj_beta", "shared", "mem_dev_prod",
		"Prod Shared Launch", "Public prod update", now.Add(-20*time.Minute), 1000)

	// Private threads owned by mem_dev_eng AND mem_owner (D2: even owner/super_admin NEVER sees private threads in team dashboard!).
	privCanaries := []string{
		"thr_eng_priv",
		"thr_owner_priv",
		"PRIVATE_ENG_CANARY_4242",
		"PRIVATE_OWNER_CANARY_9898",
		"SECRET_PRIVATE_BUILD_5151",
		"SECRET_PRIVATE_DECISION_6161",
	}
	h.seedThreadWithActivity(ctx, "thr_eng_priv", "prj_alpha", "private", "mem_dev_eng",
		"PRIVATE_ENG_CANARY_4242", "Private text must never leak", now.Add(-15*time.Minute), 50000)
	h.seedThreadWithActivity(ctx, "thr_owner_priv", "prj_alpha", "private", "mem_owner",
		"PRIVATE_OWNER_CANARY_9898", "Owner private notes", now.Add(-10*time.Minute), 50000)

	if err := h.store.Tx(ctx, func(w *store.Writer) error {
		ts := now.Add(-15 * time.Minute).UTC().UnixMilli()
		if _, err := w.ExecContext(ctx, `
			INSERT INTO build_job (id, kind, project_id, thread_id, initiator_id, priority, state, cmd, timeout_s, summary, enqueued_at, started_at, ended_at) VALUES
			('job_eng_shared', 'go_test', 'prj_alpha', 'thr_eng_shared', 'mem_dev_eng', 'normal', 'succeeded', 'go test', 600, 'shared ok', ?, ?, ?),
			('job_eng_priv', 'go_test', 'prj_alpha', 'thr_eng_priv', 'mem_dev_eng', 'normal', 'failed', 'go test', 600, 'SECRET_PRIVATE_BUILD_5151', ?, ?, ?)`,
			ts, ts+1000, ts+5000, ts, ts+1000, ts+5000,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO decision (id, thread_id, what, why, who, at) VALUES
			('dec_eng_shared', 'thr_eng_shared', 'Shared decision', 'team consensus', 'mem_dev_eng', ?),
			('dec_eng_priv', 'thr_eng_priv', 'SECRET_PRIVATE_DECISION_6161', 'private', 'mem_dev_eng', ?)`,
			ts, ts,
		); err != nil {
			return err
		}
		// Seed 3 active 5-minute ledger buckets (15 active minutes) for mem_dev_eng to test
		// `active_minutes` and the `privacy.active_time.enabled = false` toggle.
		b0 := now.Add(-45 * time.Minute).Truncate(5 * time.Minute).UTC().UnixMilli()
		b1 := now.Add(-30 * time.Minute).Truncate(5 * time.Minute).UTC().UnixMilli()
		b2 := now.Add(-15 * time.Minute).Truncate(5 * time.Minute).UTC().UnixMilli()
		if _, err := w.ExecContext(ctx, `
			INSERT INTO ledger_bucket (member_id, bucket_start, active, prompts, turns) VALUES
			('mem_dev_eng', ?, 1, 1, 1),
			('mem_dev_eng', ?, 1, 0, 0),
			('mem_dev_eng', ?, 1, 0, 0)`,
			b0, b1, b2,
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed team jobs/decisions: %v", err)
	}

	// Confirm a daily update for mem_dev_eng so `has_daily_update` is true.
	du, err := h.svc.DraftDailyUpdate(ctx, "mem_dev_eng", "2026-12-16", "", reports.RunOptions{Force: true})
	if err != nil {
		t.Fatalf("DraftDailyUpdate mem_dev_eng: %v", err)
	}
	if _, err := h.svc.ConfirmDailyUpdate(ctx, reports.ConfirmDailyUpdateInput{
		ActorID:      "mem_dev_eng",
		ReportID:     du.Report.ID,
		BodyMarkdown: "Eng dev confirmed today's update.",
	}); err != nil {
		t.Fatalf("ConfirmDailyUpdate mem_dev_eng: %v", err)
	}

	// 1. Org-wide roles (`super_admin`, `admin`, AND `executive` via EffectReadOnly!) see both projects & departments.
	for _, actorID := range []string{"mem_owner", "mem_admin", "mem_exec"} {
		resp, err := h.teamRPC.GetToday(h.ctxFor(actorID), &v1.GetTodayRequest{Date: "2026-12-16"})
		if err != nil {
			t.Fatalf("GetToday(%s): %v", actorID, err)
		}
		if len(resp.GetProjects()) != 2 {
			t.Errorf("%s expected 2 projects, got %d", actorID, len(resp.GetProjects()))
		}
		raw, _ := protojson.Marshal(resp)
		assertContainsNone(t, "GetToday("+actorID+")", string(raw), privCanaries...)

		// Verify mem_dev_eng has active focus_until + ONLY 1 shared prompt/turn/job (private excluded!).
		for _, m := range resp.GetMembers() {
			switch m.GetMember().GetMemberId() {
			case "mem_dev_eng":
				if m.FocusUntil == nil || m.GetFocusUntil() != futureFocus {
					t.Errorf("%s expected active focus_until=%d on mem_dev_eng, got %v", actorID, futureFocus, m.FocusUntil)
				}
				if m.GetPrompts() != 1 {
					t.Errorf("%s expected mem_dev_eng prompts=1 (private excluded!), got %d", actorID, m.GetPrompts())
				}
				if m.GetTurns() != 1 {
					t.Errorf("%s expected mem_dev_eng turns=1 (private excluded!), got %d", actorID, m.GetTurns())
				}
				if m.GetJobs() != 1 {
					t.Errorf("%s expected mem_dev_eng jobs=1 (private excluded!), got %d", actorID, m.GetJobs())
				}
				if m.GetActiveMinutes() <= 0 {
					t.Errorf("%s expected positive active_minutes when privacy.active_time.enabled=true, got %d", actorID, m.GetActiveMinutes())
				}
			case "mem_dev_prod":
				if m.FocusUntil != nil {
					t.Errorf("%s expected expired focus_until omitted on mem_dev_prod, got %v", actorID, m.GetFocusUntil())
				}
			}
		}
	}

	// 2. `dept_lead` (dept_eng) sees ONLY dept_eng/prj_alpha; denied on dept_prod, prj_beta, mem_dev_prod!
	deptResp, err := h.teamRPC.GetToday(h.ctxFor("mem_dept_lead"), &v1.GetTodayRequest{Date: "2026-12-16"})
	if err != nil {
		t.Fatalf("GetToday(dept_lead): %v", err)
	}
	if len(deptResp.GetProjects()) != 1 || deptResp.GetProjects()[0].GetProjectId() != "prj_alpha" {
		t.Errorf("dept_lead expected only prj_alpha, got %+v", deptResp.GetProjects())
	}
	for _, m := range deptResp.GetMembers() {
		if m.GetMember().GetMemberId() == "mem_dev_prod" {
			t.Errorf("dept_lead should not see dept_prod member mem_dev_prod")
		}
	}
	if _, err := h.teamRPC.GetToday(h.ctxFor("mem_dept_lead"), &v1.GetTodayRequest{
		Date:         "2026-12-16",
		DepartmentId: "dept_prod",
	}); extractConnectReason(err) != "role" {
		t.Fatalf("dept_lead requesting dept_prod expected reason=role, got err=%v", err)
	}

	// 3. Project `lead` (prj_alpha) sees ONLY prj_alpha members; denied on prj_beta & mem_dev_prod!
	projResp, err := h.teamRPC.GetToday(h.ctxFor("mem_proj_lead"), &v1.GetTodayRequest{Date: "2026-12-16"})
	if err != nil {
		t.Fatalf("GetToday(proj_lead): %v", err)
	}
	if len(projResp.GetProjects()) != 1 || projResp.GetProjects()[0].GetProjectId() != "prj_alpha" {
		t.Errorf("proj_lead expected only prj_alpha, got %+v", projResp.GetProjects())
	}
	if _, err := h.teamRPC.GetDrilldown(h.ctxFor("mem_proj_lead"), &v1.GetDrilldownRequest{
		Project: "prj_beta",
	}); extractConnectReason(err) != "role" {
		t.Fatalf("proj_lead drilldown prj_beta expected reason=role, got err=%v", err)
	}
	if _, err := h.teamRPC.GetDrilldown(h.ctxFor("mem_proj_lead"), &v1.GetDrilldownRequest{
		Person: "mem_dev_prod",
	}); extractConnectReason(err) != "role" {
		t.Fatalf("proj_lead drilldown mem_dev_prod expected reason=role, got err=%v", err)
	}

	// 4. Plain developer (`mem_dev_eng`) is denied on TeamService!
	if _, err := h.teamRPC.GetToday(h.ctxFor("mem_dev_eng"), &v1.GetTodayRequest{Date: "2026-12-16"}); extractConnectReason(err) != "role" {
		t.Fatalf("developer GetToday expected reason=role, got err=%v", err)
	}

	// 5. Authorized Drilldowns (project & person) — verify D2 private-thread exclusion even for hub_owner!
	for _, tc := range []struct {
		name  string
		actor string
		req   *v1.GetDrilldownRequest
	}{
		{"owner_project", "mem_owner", &v1.GetDrilldownRequest{Project: "prj_alpha"}},
		{"owner_person_dev", "mem_owner", &v1.GetDrilldownRequest{Person: "mem_dev_eng"}},
		{"owner_person_self", "mem_owner", &v1.GetDrilldownRequest{Person: "mem_owner"}},
		{"exec_project", "mem_exec", &v1.GetDrilldownRequest{Project: "prj_alpha"}},
		{"dept_lead_person", "mem_dept_lead", &v1.GetDrilldownRequest{Person: "mem_dev_eng"}},
		{"proj_lead_project", "mem_proj_lead", &v1.GetDrilldownRequest{Project: "prj_alpha"}},
	} {
		dd, err := h.teamRPC.GetDrilldown(h.ctxFor(tc.actor), tc.req)
		if err != nil {
			t.Fatalf("GetDrilldown(%s): %v", tc.name, err)
		}
		raw, _ := protojson.Marshal(dd)
		assertContainsNone(t, "GetDrilldown("+tc.name+")", string(raw), privCanaries...)
	}

	// 6. Toggle `privacy.active_time.enabled = false` via settings.Registry -> active_minutes MUST become 0 while counts remain!
	if _, err := h.settings.Set(ctx, settings.SetInput{
		Key:             settings.KeyActiveTimeEnabled,
		ValueJSON:       `false`,
		ExpectedVersion: 1,
		ActorID:         "mem_admin",
		Roles:           []identity.Role{identity.RoleAdmin},
		Confirm:         true,
	}); err != nil {
		t.Fatalf("disable privacy.active_time.enabled: %v", err)
	}
	noActiveResp, err := h.teamRPC.GetToday(h.ctxFor("mem_owner"), &v1.GetTodayRequest{Date: "2026-12-16"})
	if err != nil {
		t.Fatalf("GetToday with active_time disabled: %v", err)
	}
	for _, m := range noActiveResp.GetMembers() {
		if m.GetActiveMinutes() != 0 {
			t.Errorf("expected active_minutes=0 when privacy.active_time.enabled=false, got %d on %s", m.GetActiveMinutes(), m.GetMember().GetMemberId())
		}
		if m.GetMember().GetMemberId() == "mem_dev_eng" && m.GetTurns() != 1 {
			t.Errorf("expected shared counts preserved when active_time off, got turns=%d", m.GetTurns())
		}
	}

	// 7. Invalid GetDrilldown with no target -> CodeInvalidArgument.
	if _, err := h.teamRPC.GetDrilldown(h.ctxFor("mem_owner"), &v1.GetDrilldownRequest{}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty GetDrilldown expected CodeInvalidArgument, got err=%v", err)
	}
}

// ---------- Acceptance Test 4: Real Connect HTTP End-to-End (BriefService & TeamService) ----------

func TestWP201_ConnectHTTP_BriefAndTeamRPCs(t *testing.T) {
	ctx := context.Background()
	loc, _ := time.LoadLocation("Asia/Shanghai")
	now := time.Date(2026, 12, 18, 17, 30, 0, 0, loc) // Friday
	h := newWP201Harness(t, now, feishu.LocaleEN)
	h.seedBaseOrg(ctx)
	h.seedMember(ctx, "mem_owner", "Owner Alice", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_dev", "Dev Dave", "dept_eng", "active", nil)
	h.seedMember(ctx, "mem_deact", "Former Eve", "dept_eng", "deactivated", nil)
	h.setHubOwner(ctx, "mem_owner")
	h.grantRole(ctx, "mem_owner", "super_admin", "all")
	h.grantRole(ctx, "mem_dev", "developer", "project:prj_alpha")
	h.addProjectMember(ctx, "prj_alpha", "mem_dev", "developer")

	h.seedThreadWithActivity(ctx, "thr_http_shared", "prj_alpha", "shared", "mem_dev",
		"HTTP Shared Thread", "Shared body", now.Add(-2*time.Hour), 1000)
	h.seedThreadWithActivity(ctx, "thr_http_priv", "prj_alpha", "private", "mem_dev",
		"HTTP Private Thread", "Private secret body", now.Add(-1*time.Hour), 1000)

	// Pre-populate Friday reports: daily update, morning brief, 18:00 lead report, weekly report.
	du, err := h.svc.DraftDailyUpdate(ctx, "mem_dev", "2026-12-18", "", reports.RunOptions{Force: true})
	if err != nil {
		t.Fatalf("DraftDailyUpdate: %v", err)
	}
	if _, err := h.svc.RunMorningBrief(ctx, now, reports.RunOptions{Force: true}); err != nil {
		t.Fatalf("RunMorningBrief: %v", err)
	}
	if _, err := h.svc.RunDailyLeadReport(ctx, now, reports.RunOptions{Force: true}); err != nil {
		t.Fatalf("RunDailyLeadReport: %v", err)
	}
	if _, err := h.svc.RunWeeklyReport(ctx, now, "", reports.RunOptions{Force: true}); err != nil {
		t.Fatalf("RunWeeklyReport: %v", err)
	}

	cs := connect.NewServer()
	guildhallv1connect.RegisterBriefServiceHandler(cs, h.briefRPC)
	guildhallv1connect.RegisterTeamServiceHandler(cs, h.teamRPC)

	mux := http.NewServeMux()
	connecthttp.Mount(mux, cs)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	authConnectClient := func(token string) *connect.Client {
		hc := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				req2 := req.Clone(req.Context())
				if token != "" {
					req2.Header.Set("Authorization", "Bearer "+token)
				}
				return srv.Client().Transport.RoundTrip(req2)
			}),
		}
		return connect.NewClient(connecthttp.NewTransport(hc, srv.URL))
	}

	anonBrief := guildhallv1connect.NewBriefServiceClient(authConnectClient(""))
	deactBrief := guildhallv1connect.NewBriefServiceClient(authConnectClient("tok_mem_deact"))
	devBrief := guildhallv1connect.NewBriefServiceClient(authConnectClient("tok_mem_dev"))
	ownerBrief := guildhallv1connect.NewBriefServiceClient(authConnectClient("tok_mem_owner"))
	ownerTeam := guildhallv1connect.NewTeamServiceClient(authConnectClient("tok_mem_owner"))

	// 1. Unauthenticated -> CodeUnauthenticated / reason=unauthenticated.
	if _, err := anonBrief.GetBrief(ctx, &v1.GetBriefRequest{Date: "2026-12-18"}); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated GetBrief expected CodeUnauthenticated, got %v", err)
	}

	// 2. Deactivated member -> reason=member_deactivated.
	if _, err := deactBrief.GetBrief(ctx, &v1.GetBriefRequest{Date: "2026-12-18"}); extractConnectReason(err) != "member_deactivated" {
		t.Fatalf("deactivated GetBrief expected reason=member_deactivated, got %v", err)
	}

	// 3. Dev fetches brief & daily update, confirms daily update with idempotency replay & mismatch detection.
	bResp, err := devBrief.GetBrief(ctx, &v1.GetBriefRequest{Date: "2026-12-18"})
	if err != nil || bResp.GetBrief().GetState() != v1.ReportState_REPORT_STATE_READY {
		t.Fatalf("HTTP GetBrief failed: resp=%v err=%v", bResp, err)
	}
	duResp, err := devBrief.GetDailyUpdate(ctx, &v1.GetDailyUpdateRequest{Date: "2026-12-18"})
	if err != nil || duResp.GetConfirmed() {
		t.Fatalf("HTTP GetDailyUpdate failed: resp=%v err=%v", duResp, err)
	}
	confReq := &v1.ConfirmDailyUpdateRequest{
		ReportId:       du.Report.ID,
		BodyMarkdown:   "HTTP confirmed Friday update",
		IdempotencyKey: "http_idem_conf_1",
	}
	conf1, err := devBrief.ConfirmDailyUpdate(ctx, confReq)
	if err != nil || conf1.GetUpdate().GetBodyMarkdown() != "HTTP confirmed Friday update" {
		t.Fatalf("HTTP ConfirmDailyUpdate failed: resp=%v err=%v", conf1, err)
	}
	// Exact idempotency replay returns identical response.
	conf2, err := devBrief.ConfirmDailyUpdate(ctx, confReq)
	if err != nil || !proto.Equal(conf1, conf2) {
		t.Fatalf("HTTP ConfirmDailyUpdate idempotency replay mismatch: err=%v", err)
	}
	// Same idempotency key with DIFFERENT body returns CodeInvalidArgument!
	if _, err := devBrief.ConfirmDailyUpdate(ctx, &v1.ConfirmDailyUpdateRequest{
		ReportId:       du.Report.ID,
		BodyMarkdown:   "Different payload!",
		IdempotencyKey: "http_idem_conf_1",
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("idempotency mismatch expected CodeInvalidArgument, got err=%v", err)
	}

	// 4. GetReport kind aliases + scope authorization + private-thread guard!
	for _, tc := range []struct {
		kind, scope string
	}{
		{"brief", "team"},
		{"daily", "team"},
		{"weekly", "team"},
	} {
		rResp, err := ownerBrief.GetReport(ctx, &v1.GetReportRequest{Kind: tc.kind, Scope: tc.scope, Date: "2026-12-18"})
		if err != nil || rResp.GetReport().GetState() != v1.ReportState_REPORT_STATE_READY {
			t.Fatalf("HTTP GetReport(%s,%s): resp=%v err=%v", tc.kind, tc.scope, rResp, err)
		}
	}
	// Developer cannot read 18:00 team daily lead report.
	if _, err := devBrief.GetReport(ctx, &v1.GetReportRequest{Kind: "daily", Scope: "team", Date: "2026-12-18"}); extractConnectReason(err) != "role" {
		t.Fatalf("dev reading 18:00 lead report expected reason=role, got err=%v", err)
	}
	// Reading thread report on a private thread returns reason=private_thread!
	if _, err := ownerBrief.GetReport(ctx, &v1.GetReportRequest{
		Kind:  string(reports.KindEveningHandoff),
		Scope: "thread:thr_http_priv",
		Date:  "2026-12-18",
	}); extractConnectReason(err) != "private_thread" {
		t.Fatalf("GetReport on private thread expected reason=private_thread, got err=%v", err)
	}

	// 5. TeamService HTTP roundtrip.
	tResp, err := ownerTeam.GetToday(ctx, &v1.GetTodayRequest{Date: "2026-12-18"})
	if err != nil || len(tResp.GetProjects()) != 2 {
		t.Fatalf("HTTP TeamService.GetToday failed: resp=%v err=%v", tResp, err)
	}
	ddResp, err := ownerTeam.GetDrilldown(ctx, &v1.GetDrilldownRequest{
		Project: "prj_alpha",
	})
	if err != nil || len(ddResp.GetThreadIds()) != 1 || ddResp.GetThreadIds()[0] != "thr_http_shared" {
		t.Fatalf("HTTP TeamService.GetDrilldown failed: resp=%v err=%v", ddResp, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ---------- Acceptance Test 5: Static Guard Against Hardcoded Exclusive Window Times ----------

func TestWP201_NoHardcodedExclusiveWindowTimes(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir internal/reports: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		src := string(raw)
		for _, forbidden := range []string{`"01:00"`, `"05:00"`, `01:00`, `05:00`} {
			if strings.Contains(src, forbidden) {
				t.Errorf("non-test file %s contains hardcoded exclusive-window time %q (violates AGENTS.md §3 / R37)", name, forbidden)
			}
		}
	}
}
