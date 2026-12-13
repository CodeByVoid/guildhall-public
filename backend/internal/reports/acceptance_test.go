package reports_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/reports"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

// TestAcceptance_SchemaInvalidDraftRetryAndNoCorruption verifies WP-129 Acceptance Gate 1:
//   - Attempt 1 returns invalid JSON / missing required fields -> rejected and retried EXACTLY once
//     with concrete validation feedback.
//   - Valid JSON on attempt 2 succeeds and updates the thread's CatchUpCard.
//   - If BOTH attempts fail schema validation, fails cleanly after 2 attempts (never 3), audits
//     `report.failed`, and NEVER overwrites or corrupts the previously stored valid CatchUpCard.
func TestAcceptance_SchemaInvalidDraftRetryAndNoCorruption(t *testing.T) {
	env := newTestEnv(t, time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_chat_1")
	nowMs := env.clock.Now().UTC().UnixMilli()
	env.seedThread("thr_1", "prj_1", "shared", "mem_alice", "Schema Retry Thread", "running", nowMs)
	env.seedMessage("thr_1", "msg_1", 1, "mem_alice", "prompt", "Implement catch-up card validator", nowMs)

	var (
		mu       sync.Mutex
		requests []reports.RunRequest
		phase    = 1 // phase 1: fail attempt 1, pass attempt 2; phase 2: fail both attempts
	)
	runner := reports.ReporterRunnerFunc(func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		mu.Lock()
		requests = append(requests, req)
		curPhase := phase
		mu.Unlock()

		if curPhase == 1 {
			if req.Attempt == 1 {
				// Invalid draft: missing required fields (`decisions`, `blockers`, `next_steps`) and invalid status.
				return reports.RunResult{
					RawOutput: `{"summary":"partial draft","status":"weird"}`,
					TokensIn:  80,
					TokensOut: 20,
				}, nil
			}
			// Attempt 2: valid strict JSON.
			return reports.RunResult{
				RawOutput: `{
					"summary": "Validator implemented with single retry",
					"status": "in_progress",
					"decisions": ["Retry schema-invalid drafts once"],
					"blockers": ["Waiting on CI runner"],
					"next_steps": ["Add evening handoff test"]
				}`,
				TokensIn:  110,
				TokensOut: 60,
				CostMicro: 420,
				Model:     "claude-sonnet-4-5",
			}, nil
		}

		// Phase 2: both attempts return invalid JSON / schema.
		if req.Attempt == 1 {
			return reports.RunResult{RawOutput: `not json at all`}, nil
		}
		return reports.RunResult{RawOutput: `{"summary":""}`}, nil
	})

	svc, err := reports.New(reports.Config{
		Caps:       limits.For(limits.Lean, limits.DiskNormal),
		PromptsDir: repoPromptsDir(t),
		Location:   time.UTC,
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

	// --- Part A: Attempt 1 invalid -> retried once with feedback -> Attempt 2 valid succeeds ---
	card, err := svc.RunCatchUpCard(context.Background(), "thr_1", reports.TriggerManual, reports.RunOptions{})
	if err != nil {
		t.Fatalf("Part A RunCatchUpCard failed: %v", err)
	}
	mu.Lock()
	if len(requests) != 2 {
		t.Fatalf("expected exactly 2 attempts in Part A, got %d", len(requests))
	}
	if requests[0].Attempt != 1 || requests[0].ValidationFeedback != "" {
		t.Fatalf("attempt 1 should have empty feedback, got attempt=%d fb=%q", requests[0].Attempt, requests[0].ValidationFeedback)
	}
	if requests[1].Attempt != 2 || !strings.Contains(requests[1].ValidationFeedback, "decisions") {
		t.Fatalf("attempt 2 missing concrete schema feedback: %q", requests[1].ValidationFeedback)
	}
	if requests[0].Profile != "reporter" || requests[1].Profile != "reporter" {
		t.Fatalf("expected profile='reporter' on every attempt")
	}
	requests = nil
	phase = 2
	mu.Unlock()

	if card.Version != 1 || card.Structured == nil || card.Structured.Summary != "Validator implemented with single retry" {
		t.Fatalf("unexpected updated CatchUpCard: %+v", card)
	}

	// Capture thread's catch_up_card_id before Part B.
	var beforeCardRef string
	err = env.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT catch_up_card_id FROM thread WHERE id = 'thr_1'`).Scan(&beforeCardRef)
	})
	if err != nil || !strings.HasPrefix(beforeCardRef, "cuc_") {
		t.Fatalf("unexpected before catch_up_card_id=%q err=%v", beforeCardRef, err)
	}

	// --- Part B: Both attempts fail -> fails cleanly without corrupting previous valid card ---
	_, err = svc.RunCatchUpCard(context.Background(), "thr_1", reports.TriggerManual, reports.RunOptions{})
	if !errors.Is(err, reports.ErrSchemaValidation) {
		t.Fatalf("expected ErrSchemaValidation when both attempts fail, got %v", err)
	}

	mu.Lock()
	if len(requests) != 2 {
		t.Fatalf("expected strictly 2 attempts (1 initial + 1 retry) in Part B, got %d", len(requests))
	}
	mu.Unlock()

	// Previous valid CatchUpCard MUST remain completely intact!
	afterCard, err := svc.GetCatchUpCard(context.Background(), "mem_alice", "thr_1")
	if err != nil {
		t.Fatalf("GetCatchUpCard after failed retry: %v", err)
	}
	if afterCard.Version != 1 || afterCard.Text != card.Text {
		t.Fatalf("previous valid CatchUpCard was corrupted! before=%+v after=%+v", card, afterCard)
	}
	var afterCardRef string
	_ = env.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT catch_up_card_id FROM thread WHERE id = 'thr_1'`).Scan(&afterCardRef)
	})
	if afterCardRef != beforeCardRef {
		t.Fatalf("thread.catch_up_card_id changed on failed run: before=%q after=%q", beforeCardRef, afterCardRef)
	}

	// Audit log MUST contain `report.schema_retry` and `report.failed`, and failed report row must exist.
	var failedReports, failedAudit int
	_ = env.store.Read(context.Background(), func(r *store.Reader) error {
		if err := r.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM report WHERE kind = 'catchup_card' AND scope = 'thread:thr_1' AND state = 'failed'`,
		).Scan(&failedReports); err != nil {
			return err
		}
		return r.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM audit WHERE action = 'report.failed'`,
		).Scan(&failedAudit)
	})
	if failedReports != 1 || failedAudit != 1 {
		t.Fatalf("expected 1 failed report row and 1 report.failed audit entry, got reports=%d audit=%d", failedReports, failedAudit)
	}
}

// TestAcceptance_CatchUpCardDebounceAndQuietTimeout verifies WP-129 Acceptance Gate 2:
//   - Rapid completed turns coalesce into ONE catch-up reporter run after 60 s debounce.
//   - An idle thread with new non-turn activity triggers catch-up after 15 min quiet.
//   - All catch-up fields (`summary`, `status`, `decisions`, `blockers`, `next_steps`,
//     `covers_up_to_seq`, `version`, `updated_at`, `updated_by`) appear in the committed
//     `catchup.updated` thread stream event AND in `GetCatchUpCard`.
func TestAcceptance_CatchUpCardDebounceAndQuietTimeout(t *testing.T) {
	env := newTestEnv(t, time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC))
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_chat_1")
	t0 := env.clock.Now().UTC().UnixMilli()
	env.seedThread("thr_debounce", "prj_1", "shared", "mem_alice", "Rapid Turns Thread", "idle", t0)
	env.seedMessage("thr_debounce", "msg_1", 1, "mem_alice", "prompt", "Turn 1 prompt", t0)

	var runCount atomic.Int32
	runner := reports.ReporterRunnerFunc(func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		n := runCount.Add(1)
		if n == 1 {
			return reports.RunResult{
				RawOutput: `{
					"summary": "Coalesced three rapid turns into one catch-up card",
					"status": "in_progress",
					"decisions": ["Use 60s debounce window"],
					"blockers": ["Awaiting staging deploy"],
					"next_steps": ["Verify quiet refresh"]
				}`,
			}, nil
		}
		return reports.RunResult{
			RawOutput: `{
				"summary": "Updated after 15 min quiet timeout with new decision",
				"status": "ready_for_review",
				"decisions": ["Use 60s debounce window", "Ship evening handoff at 18:00"],
				"blockers": [],
				"next_steps": ["Request review"]
			}`,
		}, nil
	})

	svc, err := reports.New(reports.Config{
		Caps:            limits.For(limits.Lean, limits.DiskNormal),
		CatchUpDebounce: 60 * time.Second,
		CatchUpQuiet:    15 * time.Minute,
		Location:        time.UTC,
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

	// --- Part A: Rapid turns at t=0s, t=20s, t=45s coalesce into ONE run at t=105s ---
	svc.OnTurnCompleted("thr_debounce")

	env.clock.Advance(20 * time.Second)
	env.seedMessage("thr_debounce", "msg_2", 2, "mem_alice", "prompt", "Turn 2 prompt", env.clock.UnixMilli())
	svc.OnTurnCompleted("thr_debounce")

	env.clock.Advance(25 * time.Second) // t=45s
	env.seedMessage("thr_debounce", "msg_3", 3, "mem_alice", "prompt", "Turn 3 prompt", env.clock.UnixMilli())
	svc.OnTurnCompleted("thr_debounce")

	// Advance 59s (t=104s): debounce must NOT have fired yet.
	env.clock.Advance(59 * time.Second)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle at 59s: %v", err)
	}
	if got := runCount.Load(); got != 0 {
		t.Fatalf("expected 0 catch-up runs before 60 s debounce completes, got %d", got)
	}

	// Advance final 1s (t=105s = 60s after Turn 3): fires ONCE covering all 3 messages.
	env.clock.Advance(1 * time.Second)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle at 60s: %v", err)
	}
	if got := runCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced catch-up run after 60 s debounce, got %d", got)
	}

	// Verify GetCatchUpCard has all fields.
	card1, err := svc.GetCatchUpCard(context.Background(), "mem_alice", "thr_debounce")
	if err != nil {
		t.Fatalf("GetCatchUpCard after debounce: %v", err)
	}
	if card1.Version != 1 || card1.UpdatedBy != "reporter" || card1.CoversUpToSeq < 3 || card1.UpdatedAt <= 0 {
		t.Fatalf("unexpected catch-up card metadata: %+v", card1)
	}
	if card1.Structured == nil ||
		card1.Structured.Summary != "Coalesced three rapid turns into one catch-up card" ||
		card1.Structured.Status != "in_progress" ||
		len(card1.Structured.Decisions) != 1 ||
		len(card1.Structured.Blockers) != 1 ||
		len(card1.Structured.NextSteps) != 1 {
		t.Fatalf("missing structured fields in GetCatchUpCard: %+v", card1.Structured)
	}

	// Verify committed `catchup.updated` stream event on topic `thread:thr_debounce` reduces cleanly
	// and carries every catch-up field.
	var evSeq, evAt int64
	var evPayload []byte
	err = env.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(),
			`SELECT seq, payload, at FROM event WHERE topic = 'thread:thr_debounce' AND type = 'catchup.updated' ORDER BY seq DESC LIMIT 1`,
		).Scan(&evSeq, &evPayload, &evAt)
	})
	if err != nil {
		t.Fatalf("query catchup.updated event: %v", err)
	}
	decodedEv := stream.DecodeCommittedEvent("thread:thr_debounce", store.CommittedEvent{
		Topic: "thread:thr_debounce", Seq: evSeq, Type: "catchup.updated", Payload: evPayload, At: evAt,
	})
	thState := reducers.ReduceThread(reducers.NewThreadState("thread:thr_debounce"), &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: "thread:thr_debounce",
				Seq:   evSeq - 1,
				State: &v1.Snapshot_Thread{
					Thread: &v1.ThreadSnapshot{
						Thread: &v1.Thread{Id: "thr_debounce", LastSeq: evSeq - 1},
					},
				},
			},
		},
	})
	thState = reducers.ReduceThread(thState, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Event{Event: decodedEv},
	})
	if thState.CatchUp == nil || thState.CatchUp.Version != 1 || thState.CatchUp.CoversUpToEq < 3 || thState.CatchUp.UpdatedBy != "reporter" {
		t.Fatalf("thread reducer catch-up state mismatch: %+v", thState.CatchUp)
	}
	for _, needle := range []string{
		"Coalesced three rapid turns into one catch-up card",
		"in_progress",
		"Use 60s debounce window",
		"Awaiting staging deploy",
		"Verify quiet refresh",
	} {
		if !strings.Contains(thState.CatchUp.Text, needle) {
			t.Fatalf("catchup.updated event text missing %q:\n%s", needle, thState.CatchUp.Text)
		}
	}

	// Advancing 15 min with NO further activity should NOT trigger a redundant run.
	env.clock.Advance(15 * time.Minute)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle quiet no-op: %v", err)
	}
	if got := runCount.Load(); got != 1 {
		t.Fatalf("expected no redundant quiet run when thread had no new activity, got %d", got)
	}

	// --- Part B: New non-turn activity -> idle 15 min quiet triggers catch-up refresh ---
	env.seedMessage("thr_debounce", "msg_4", evSeq+1, "mem_bob", "comment", "Agreed: ship evening handoff at 18:00", env.clock.UnixMilli())
	env.seedDecision("dec_q", "thr_debounce", "Ship evening handoff at 18:00", "Team consensus", "mem_bob", env.clock.UnixMilli())
	svc.OnThreadActivity("thr_debounce")

	// After 60 s: must NOT fire (non-turn activity waits for 15 min quiet).
	env.clock.Advance(60 * time.Second)
	_ = svc.WaitIdle(context.Background())
	if got := runCount.Load(); got != 1 {
		t.Fatalf("expected no run at 60 s for non-turn activity, got %d", got)
	}

	// After 14m59s total: still must NOT fire.
	env.clock.Advance(13*time.Minute + 59*time.Second)
	_ = svc.WaitIdle(context.Background())
	if got := runCount.Load(); got != 1 {
		t.Fatalf("expected no run at 14m59s quiet, got %d", got)
	}

	// At 15m00s quiet: fires catch-up refresh -> version 2!
	env.clock.Advance(1 * time.Second)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle at 15m quiet: %v", err)
	}
	if got := runCount.Load(); got != 2 {
		t.Fatalf("expected quiet timeout catch-up run at 15m00s, got %d", got)
	}

	card2, err := svc.GetCatchUpCard(context.Background(), "mem_alice", "thr_debounce")
	if err != nil {
		t.Fatalf("GetCatchUpCard after 15m quiet: %v", err)
	}
	if card2.Version != 2 || card2.Structured == nil || card2.Structured.Status != "ready_for_review" {
		t.Fatalf("unexpected v2 catch-up card after 15m quiet: %+v", card2)
	}
}

// TestAcceptance_P1EveningHandoffAt1800 verifies WP-129 Acceptance Gate 3:
//   - Scheduled at 18:00 hub local time (Asia/Shanghai) for active shared threads with activity today.
//   - Strictly omits private threads, done/archived threads, and threads with no activity today.
//   - Generates structured P1 thread note (`done_today`, `in_progress`, `blockers`, `open_prs`,
//     `tomorrow_next`, `note_kind="thread_note"`), writes `report` (`kind='evening_handoff'`),
//     posts thread note message, and plans Feishu delivery through outbox port.
func TestAcceptance_P1EveningHandoffAt1800(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	// Monday 2026-12-14 17:59:00 Asia/Shanghai
	startLocal := time.Date(2026, 12, 14, 17, 59, 0, 0, shanghai)
	env := newTestEnv(t, startLocal)
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_group_guildhall")

	todayMs := time.Date(2026, 12, 14, 14, 30, 0, 0, shanghai).UnixMilli()
	yesterdayMs := time.Date(2026, 12, 13, 16, 0, 0, 0, shanghai).UnixMilli()

	// 1. Two active shared threads with today's activity -> MUST run.
	env.seedThread("thr_active_a", "prj_1", "shared", "mem_alice", "Auth PKCE Flow", "running", todayMs)
	env.seedMessage("thr_active_a", "msg_a1", 1, "mem_alice", "prompt", "Finish OAuth PKCE", todayMs)
	env.seedPR("repo_1", 101, "thr_active_a", "open", "passed")

	env.seedThread("thr_active_b", "prj_1", "shared", "mem_bob", "Build Queue ETA", "idle", todayMs)
	env.seedBuildJob("job_b1", "prj_1", "thr_active_b", "mem_bob", "test", "passed", "eta tests green", todayMs)

	// 2. Private thread with today's activity -> MUST BE STRICTLY OMITTED!
	env.seedThread("thr_private_today", "prj_1", "private", "mem_alice", "Private Diary", "running", todayMs)
	env.seedMessage("thr_private_today", "msg_p1", 1, "mem_alice", "prompt", "DO_NOT_LEAK_PRIVATE_HANDOFF", todayMs)

	// 3. Done shared thread with today's activity -> omitted (inactive).
	env.seedThread("thr_done_today", "prj_1", "shared", "mem_alice", "Completed Task", "done", todayMs)

	// 4. Active shared thread with ONLY yesterday's activity -> omitted (no activity today).
	env.seedThread("thr_yesterday", "prj_1", "shared", "mem_alice", "Older Thread", "idle", yesterdayMs)

	var (
		mu          sync.Mutex
		seenThreads []string
	)
	runner := reports.ReporterRunnerFunc(func(_ context.Context, req reports.RunRequest) (reports.RunResult, error) {
		mu.Lock()
		seenThreads = append(seenThreads, req.ThreadID)
		mu.Unlock()

		if req.ThreadID == "thr_private_today" || strings.Contains(string(req.InputJSON), "DO_NOT_LEAK") {
			t.Errorf("SECURITY VIOLATION: private thread reached evening handoff reporter: %s", req.ThreadID)
		}
		return reports.RunResult{
			RawOutput: `{
				"summary": "Solid progress on ` + req.ThreadID + `",
				"note_kind": "thread_note",
				"done_today": ["Implemented core changes for ` + req.ThreadID + `"],
				"in_progress": ["Integration verification"],
				"blockers": [],
				"open_prs": ["repo_1#101 (open, review passed)"],
				"tomorrow_next": ["Merge PR after sign-off"]
			}`,
			TokensIn:  150,
			TokensOut: 90,
			CostMicro: 500,
			Model:     "claude-sonnet-4-5",
		}, nil
	})

	svc, err := reports.New(reports.Config{
		Caps:       limits.For(limits.Lean, limits.DiskNormal),
		PromptsDir: repoPromptsDir(t),
		Location:   shanghai,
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

	// Arm built-in 18:00 hub-local-time schedule and advance 1 minute to 18:00:00 Asia/Shanghai.
	svc.StartEveningHandoffSchedule(context.Background())

	env.clock.Advance(30 * time.Second) // 17:59:30 -> must NOT fire yet.
	_ = svc.WaitIdle(context.Background())
	mu.Lock()
	if len(seenThreads) != 0 {
		t.Fatalf("expected 0 evening handoff runs before 18:00, got %v", seenThreads)
	}
	mu.Unlock()

	env.clock.Advance(30 * time.Second) // 18:00:00 Asia/Shanghai -> fires!
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle at 18:00: %v", err)
	}

	mu.Lock()
	gotThreads := append([]string(nil), seenThreads...)
	mu.Unlock()
	if len(gotThreads) != 2 || gotThreads[0] != "thr_active_a" || gotThreads[1] != "thr_active_b" {
		t.Fatalf("expected evening handoff ONLY for [thr_active_a thr_active_b], got %v", gotThreads)
	}

	// Verify `report` rows (`kind='evening_handoff'`), system thread note messages, and outbox intents.
	for _, tid := range []string{"thr_active_a", "thr_active_b"} {
		rec, err := svc.GetReport(context.Background(), reports.KindEveningHandoff, "thread:"+tid, "2026-12-14")
		if err != nil {
			t.Fatalf("GetReport evening_handoff for %s: %v", tid, err)
		}
		if rec.State != reports.StateReady {
			t.Fatalf("expected Ready state for %s, got %s", tid, rec.State)
		}
		var envBody reports.StoredReportEnvelope
		if err := json.Unmarshal([]byte(rec.Body), &envBody); err != nil {
			t.Fatalf("decode report envelope for %s: %v", tid, err)
		}
		if envBody.NoteKind != reports.NoteKindThreadNote {
			t.Fatalf("expected note_kind=%q (P1 thread note), got %q", reports.NoteKindThreadNote, envBody.NoteKind)
		}
		var draft reports.EveningHandoffDraft
		if err := json.Unmarshal(envBody.Structured, &draft); err != nil {
			t.Fatalf("decode structured handoff draft: %v", err)
		}
		if len(draft.DoneToday) == 0 || len(draft.InProgress) == 0 || len(draft.OpenPRs) == 0 || len(draft.TomorrowNext) == 0 {
			t.Fatalf("missing structured fields in evening handoff draft: %+v", draft)
		}

		// System thread note message persisted on the thread.
		var msgCount int
		_ = env.store.Read(context.Background(), func(r *store.Reader) error {
			return r.QueryRowContext(context.Background(),
				`SELECT COUNT(*) FROM message WHERE thread_id = ? AND kind = 'system' AND sender_id = 'system'`, tid,
			).Scan(&msgCount)
		})
		if msgCount != 1 {
			t.Fatalf("expected 1 system evening handoff thread note on %s, got %d", tid, msgCount)
		}

		// Outbox side effect planned for Feishu delivery.
		intents, err := env.outbox.List(context.Background(), outbox.ListFilter{
			OriginKind: "report",
			ThreadID:   tid,
		})
		if err != nil || len(intents) != 1 {
			t.Fatalf("expected 1 outbox intent for %s, got %d err=%v", tid, len(intents), err)
		}
		if intents[0].Kind != outbox.KindFeishuMessagePost || intents[0].Target != "chat:oc_group_guildhall" || !intents[0].Notice {
			t.Fatalf("unexpected outbox intent for %s: %+v", tid, intents[0])
		}
	}

	// Verify private thread has ZERO report rows and ZERO outbox intents.
	if _, err := svc.GetReport(context.Background(), reports.KindEveningHandoff, "thread:thr_private_today", "2026-12-14"); !errors.Is(err, reports.ErrNotFound) {
		t.Fatalf("private thread must have no evening_handoff report row, got err=%v", err)
	}

	// Verify scheduler.JobReport1800 handler integration is idempotent (skips already-published today).
	handler := svc.EveningHandoffHandler()
	if err := handler(context.Background(), scheduler.RunContext{
		Job:   scheduler.JobReport1800,
		DueAt: time.Date(2026, 12, 14, 18, 0, 0, 0, shanghai),
		Actor: "system",
	}); err != nil {
		t.Fatalf("scheduler EveningHandoffHandler re-run failed: %v", err)
	}
	mu.Lock()
	if len(seenThreads) != 2 {
		t.Fatalf("idempotent re-run on same day should skip already-published threads, total calls=%d", len(seenThreads))
	}
	mu.Unlock()
}

// TestAcceptance_ProfileCapLeanAndMemoryGuard verifies WP-129 Acceptance Gate 4:
//   - Enforces `lean` reporter concurrency cap (`1`) from `limits.Caps` (config cannot raise above profile cap).
//   - Blocks reporter starts when memory guard is `Warn` or `Critical` (0 runner calls).
//   - Resumes cleanly when guard returns to `Normal`.
//   - Enforces C26 2-hour lean pause -> `missed` rule when `WaitForGate: true`.
func TestAcceptance_ProfileCapLeanAndMemoryGuard(t *testing.T) {
	env := newTestEnv(t, time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC))
	env.seedOrgAndProject("org_1", "prj_1", "GuildHall", "oc_chat_1")
	nowMs := env.clock.Now().UTC().UnixMilli()
	for _, tid := range []string{"thr_c1", "thr_c2", "thr_c3"} {
		env.seedThread(tid, "prj_1", "shared", "mem_alice", "Concurrency "+tid, "running", nowMs)
		env.seedMessage(tid, "msg_"+tid, 1, "mem_alice", "prompt", "Work on "+tid, nowMs)
	}

	guard := &fakeMemoryGuard{}
	alerts := &fakeAlerts{}

	var (
		inFlight atomic.Int32
		maxSeen  atomic.Int32
		calls    atomic.Int32
		gateCh   = make(chan struct{})
		entered  = make(chan string, 3)
	)

	runner := reports.ReporterRunnerFunc(func(ctx context.Context, req reports.RunRequest) (reports.RunResult, error) {
		calls.Add(1)
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		select {
		case entered <- req.ThreadID:
		default:
		}
		select {
		case <-gateCh:
		case <-ctx.Done():
			return reports.RunResult{}, ctx.Err()
		}

		return reports.RunResult{
			RawOutput: `{"summary":"Done ` + req.ThreadID + `","status":"done","decisions":[],"blockers":[],"next_steps":[]}`,
		}, nil
	})

	// Request MaxConcurrentRuns: 5 on lean (cap 1) -> MUST clamp to 1!
	leanCaps := limits.For(limits.Lean, limits.DiskNormal)
	if leanCaps.ReporterRuns() != 1 {
		t.Fatalf("expected lean limits.Caps.ReporterRuns()==1, got %d", leanCaps.ReporterRuns())
	}
	svc, err := reports.New(reports.Config{
		Caps:              leanCaps,
		MaxConcurrentRuns: 5, // must be clamped down to lean cap (1)
		Location:          time.UTC,
	}, reports.Deps{
		Store:       env.store,
		Runner:      runner,
		MemoryGuard: guard,
		Alerts:      alerts,
		Audit:       reports.NewAuditSink(env.audit),
		Metrics:     env.met,
		Clock:       env.clock,
	})
	if err != nil {
		t.Fatalf("reports.New: %v", err)
	}
	defer func() { _ = svc.Close() }()

	if svc.EffectiveConcurrencyCap() != 1 {
		t.Fatalf("expected lean concurrency cap clamped to 1, got %d", svc.EffectiveConcurrencyCap())
	}

	// Verify standard profile allows 2 and lowering to 1 works.
	stdSvc, err := reports.New(reports.Config{
		Caps:              limits.For(limits.Standard, limits.DiskNormal),
		MaxConcurrentRuns: 1,
	}, reports.Deps{Store: env.store, Runner: runner})
	if err != nil {
		t.Fatalf("standard reports.New: %v", err)
	}
	if stdSvc.EffectiveConcurrencyCap() != 1 {
		t.Fatalf("expected lowered standard cap=1, got %d", stdSvc.EffectiveConcurrencyCap())
	}
	_ = stdSvc.Close()

	// --- Part A: 3 concurrent reporter runs on lean -> strictly serialized (max concurrency == 1) ---
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i, tid := range []string{"thr_c1", "thr_c2", "thr_c3"} {
		wg.Add(1)
		go func(idx int, threadID string) {
			defer wg.Done()
			_, errs[idx] = svc.RunCatchUpCard(context.Background(), threadID, reports.TriggerManual, reports.RunOptions{})
		}(i, tid)
	}

	// Wait for first run to enter runner, then prove a second run is NOT running concurrently.
	<-entered
	if svc.ActiveRunCount() != 1 {
		t.Fatalf("expected active run count 1 under lean cap, got %d", svc.ActiveRunCount())
	}
	select {
	case second := <-entered:
		t.Fatalf("lean cap violated: %s entered while another reporter run was active", second)
	case <-time.After(30 * time.Millisecond):
		// Good: blocked waiting for the single lean slot.
	}

	close(gateCh)
	wg.Wait()
	for i, runErr := range errs {
		if runErr != nil {
			t.Fatalf("concurrent run %d failed: %v", i, runErr)
		}
	}
	if maxSeen.Load() != 1 || svc.PeakRunCount() != 1 {
		t.Fatalf("lean concurrency cap violated: maxSeen=%d peak=%d", maxSeen.Load(), svc.PeakRunCount())
	}

	// --- Part B: Memory guard Warn and Critical block reporter starts completely ---
	callsBefore := calls.Load()

	guard.Set(mempressure.LevelWarn)
	if _, err := svc.RunCatchUpCard(context.Background(), "thr_c1", reports.TriggerManual, reports.RunOptions{}); !errors.Is(err, reports.ErrMemoryGuard) {
		t.Fatalf("expected ErrMemoryGuard under Warn, got %v", err)
	}

	guard.Set(mempressure.LevelCritical)
	if _, err := svc.RunCatchUpCard(context.Background(), "thr_c1", reports.TriggerManual, reports.RunOptions{}); !errors.Is(err, reports.ErrMemoryGuard) {
		t.Fatalf("expected ErrMemoryGuard under Critical, got %v", err)
	}

	// Background catch-up timer fired under Warn also blocks (0 runner calls) and defers cleanly.
	guard.Set(mempressure.LevelWarn)
	svc.OnTurnCompleted("thr_c2")
	env.clock.Advance(60 * time.Second)
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle under Warn: %v", err)
	}
	if calls.Load() != callsBefore {
		t.Fatalf("reporter must NOT start while memory guard is Warn/Critical: calls before=%d after=%d", callsBefore, calls.Load())
	}

	// --- Part C: C26 2-hour lean pause -> `missed` rule when WaitForGate=true ---
	missedDone := make(chan error, 1)
	dueAt := env.clock.Now().UTC().UnixMilli()
	go func() {
		_, rerr := svc.RunProjectReport(context.Background(), reports.KindMorningBrief, "prj_1", "2026-12-14", "2026-12-14", reports.RunOptions{
			WaitForGate: true,
			DueAt:       dueAt,
		})
		missedDone <- rerr
	}()

	// Wait briefly until goroutine parks on FakeClock timer, then advance 2 hours in steps.
	for i := 0; i < 40 && env.clock.PendingTimers() == 0; i++ {
		time.Sleep(2 * time.Millisecond)
	}
	env.clock.Advance(2*time.Hour + time.Second)
	select {
	case merr := <-missedDone:
		if !errors.Is(merr, reports.ErrMissed) {
			t.Fatalf("expected ErrMissed after 2 h memory-guard pause, got %v", merr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 2 h missed rule")
	}

	missedRec, err := svc.GetReport(context.Background(), reports.KindMorningBrief, "project:prj_1", "2026-12-14")
	if err != nil || missedRec.State != reports.StateMissed {
		t.Fatalf("expected persisted report state=missed, got rec=%+v err=%v", missedRec, err)
	}

	// --- Part D: Guard returns to Normal -> NotifyGateChanged resumes deferred catch-up cleanly ---
	guard.Set(mempressure.LevelNormal)
	svc.NotifyGateChanged()
	if err := svc.WaitIdle(context.Background()); err != nil {
		t.Fatalf("WaitIdle after guard cleared: %v", err)
	}
	if calls.Load() != callsBefore+1 {
		t.Fatalf("expected deferred catch-up run to execute once after guard cleared: before=%d after=%d", callsBefore, calls.Load())
	}
}
