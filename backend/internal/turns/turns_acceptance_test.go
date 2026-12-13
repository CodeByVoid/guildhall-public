package turns_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// TestAcceptance1_LeanCapsSeventhTurnWaitsAndAutoStarts verifies WP-102 Acceptance 1:
// With `lean` caps (6 concurrent turns), starting 7 concurrent turns makes the 7th wait with
// `turn.waiting{reason: agent_slot, n_ahead: 1}` ("Waiting for an agent slot · 1 ahead") and
// start automatically as soon as one finishes. Also verifies 8th turn has n_ahead=2 -> 1.
func TestAcceptance1_LeanCapsSeventhTurnWaitsAndAutoStarts(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_, prjID, members := seedBasicWorkspace(t, st)

	fc := testkit.NewClock(testkit.DefaultClockStart)
	hermesFake := newFakeAdapter(adapters.KindHermes, true)

	leanCaps := limits.For(limits.Lean, limits.DiskNormal)
	if leanCaps.AgentTurnsTotal() != 6 || leanCaps.HermesRuns() != 6 {
		t.Fatalf("unexpected lean caps: agent_turns=%d hermes_runs=%d", leanCaps.AgentTurnsTotal(), leanCaps.HermesRuns())
	}

	sched := mustNewScheduler(t, turns.Config{
		Caps:   leanCaps,
		BootID: "boot_acc1",
	}, turns.Deps{
		Store:    st,
		Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
		Clock:    fc,
	})

	// Start 6 concurrent turns filling every lean agent_turn & hermes_run slot.
	threads := make([]string, 8)
	for i := 0; i < 6; i++ {
		tid := seedThread(t, st, threadSeedOpts{
			ID:        fmt.Sprintf("thr_lean_%d", i+1),
			ProjectID: prjID,
			CreatorID: members[i],
		})
		threads[i] = tid
		seedQueuedMessage(t, st, tid, members[i], fmt.Sprintf("task %d", i+1), fc.UnixMilli()+int64(i))

		res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid})
		if err != nil {
			t.Fatalf("Offer thread %d: %v", i+1, err)
		}
		if !res.Started || res.TurnID == "" {
			t.Fatalf("thread %d expected Started=true, got %+v", i+1, res)
		}
	}

	// Wait until all 6 turns have started on the adapter.
	for i := 0; i < 6; i++ {
		tid := threads[i]
		waitForCondition(t, 2*time.Second, "turn started on adapter for "+tid, func() bool {
			return hermesFake.TurnForThread(tid) != nil
		})
	}

	stats := sched.Stats()
	if stats.Pools.AgentTurnsUsed != 6 || stats.Pools.HermesRunsUsed != 6 {
		t.Fatalf("expected 6/6 pools used, got %+v", stats.Pools)
	}

	// Offer 7th concurrent turn -> MUST wait with reason=agent_slot, n_ahead=1.
	threads[6] = seedThread(t, st, threadSeedOpts{
		ID:        "thr_lean_7",
		ProjectID: prjID,
		CreatorID: members[6],
	})
	seedQueuedMessage(t, st, threads[6], members[6], "task 7", fc.UnixMilli()+100)

	res7, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: threads[6]})
	if err != nil {
		t.Fatalf("Offer thread 7: %v", err)
	}
	if res7.Started {
		t.Fatalf("expected 7th turn to wait on lean caps, got Started=true (turn %s)", res7.TurnID)
	}
	if res7.WaitingReason != turns.WaitReasonAgentSlot {
		t.Fatalf("7th turn WaitingReason = %q, want %q", res7.WaitingReason, turns.WaitReasonAgentSlot)
	}

	evs7 := readThreadEvents(t, st, threads[6])
	var waitEv7 *v1.TurnWaiting
	for _, ev := range evs7 {
		if tw := ev.GetTurnWaiting(); tw != nil {
			waitEv7 = tw
		}
	}
	if waitEv7 == nil {
		t.Fatalf("expected turn.waiting event on thread 7, got %d events", len(evs7))
	}
	if waitEv7.GetReason() != turns.WaitReasonAgentSlot {
		t.Fatalf("turn.waiting.reason = %q, want %q", waitEv7.GetReason(), turns.WaitReasonAgentSlot)
	}
	if waitEv7.GetDetail() == nil || waitEv7.GetDetail().NAhead == nil || waitEv7.GetDetail().GetNAhead() != 1 {
		t.Fatalf("turn.waiting.detail.n_ahead = %v, want 1", waitEv7.GetDetail())
	}
	if got := turns.FormatAgentSlotWaitText(int(waitEv7.GetDetail().GetNAhead())); got != "Waiting for an agent slot · 1 ahead" {
		t.Fatalf("formatted wait text = %q, want %q", got, "Waiting for an agent slot · 1 ahead")
	}
	if waitEv7.GetDetail().EtaAt != nil {
		t.Fatalf("expected no eta_at with <3 samples, got %d", waitEv7.GetDetail().GetEtaAt())
	}

	// Offer 8th concurrent turn -> MUST wait with n_ahead=2.
	threads[7] = seedThread(t, st, threadSeedOpts{
		ID:        "thr_lean_8",
		ProjectID: prjID,
		CreatorID: members[7],
	})
	seedQueuedMessage(t, st, threads[7], members[7], "task 8", fc.UnixMilli()+200)
	res8, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: threads[7]})
	if err != nil {
		t.Fatalf("Offer thread 8: %v", err)
	}
	if res8.Started || res8.WaitingReason != turns.WaitReasonAgentSlot {
		t.Fatalf("expected 8th turn waiting on agent_slot, got %+v", res8)
	}
	evs8 := readThreadEvents(t, st, threads[7])
	var waitEv8 *v1.TurnWaiting
	for _, ev := range evs8 {
		if tw := ev.GetTurnWaiting(); tw != nil {
			waitEv8 = tw
		}
	}
	if waitEv8 == nil || waitEv8.GetDetail().GetNAhead() != 2 {
		t.Fatalf("expected 8th turn n_ahead=2, got %+v", waitEv8)
	}

	// Finish turn 1 -> 7th turn MUST start automatically, and 8th turn MUST drop from n_ahead=2 to n_ahead=1!
	hermesFake.TurnForThread(threads[0]).Complete("done 1")

	waitForCondition(t, 2*time.Second, "7th turn starts automatically after turn 1 completes", func() bool {
		return hermesFake.TurnForThread(threads[6]) != nil
	})

	// 8th turn should now show n_ahead=1.
	waitForCondition(t, 2*time.Second, "8th turn updates n_ahead to 1", func() bool {
		evs := readThreadEvents(t, st, threads[7])
		var last *v1.TurnWaiting
		for _, ev := range evs {
			if tw := ev.GetTurnWaiting(); tw != nil {
				last = tw
			}
		}
		return last != nil && last.GetDetail().GetNAhead() == 1
	})

	// Complete remaining turns and assert pools drain back to 0.
	for i := 1; i < 6; i++ {
		hermesFake.TurnForThread(threads[i]).Complete(fmt.Sprintf("done %d", i+1))
	}
	hermesFake.TurnForThread(threads[6]).Complete("done 7")
	waitForCondition(t, 2*time.Second, "8th turn starts", func() bool {
		return hermesFake.TurnForThread(threads[7]) != nil
	})
	hermesFake.TurnForThread(threads[7]).Complete("done 8")

	waitForCondition(t, 2*time.Second, "all pools return to 0", func() bool {
		p := sched.Stats().Pools
		return p.AgentTurnsUsed == 0 && p.HermesRunsUsed == 0
	})
}

// TestAcceptance2_MemberTurnAlwaysBeforeReporter verifies WP-102 Acceptance 2:
// A reporter run NEVER starts while a member turn is waiting, even if the reporter arrived
// earlier or at the exact same timestamp.
func TestAcceptance2_MemberTurnAlwaysBeforeReporter(t *testing.T) {
	ctx := context.Background()

	t.Run("reporter_arrives_first_member_still_wins", func(t *testing.T) {
		st := openTestStore(t)
		orgID, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		hermesFake := newFakeAdapter(adapters.KindHermes, true)

		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Lean, limits.DiskNormal),
			BootID: "boot_acc2a",
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
			Clock:    fc,
		})

		// Fill all 6 lean Hermes/agent slots with member turns.
		threads := make([]string, 7)
		for i := 0; i < 6; i++ {
			tid := seedThread(t, st, threadSeedOpts{
				ID:        fmt.Sprintf("thr_m_%d", i+1),
				ProjectID: prjID,
				CreatorID: members[i],
			})
			threads[i] = tid
			seedQueuedMessage(t, st, tid, members[i], "member work", fc.UnixMilli())
			res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid})
			if err != nil || !res.Started {
				t.Fatalf("Offer member %d: res=%+v err=%v", i+1, res, err)
			}
			waitForCondition(t, 2*time.Second, "start "+tid, func() bool {
				return hermesFake.TurnForThread(tid) != nil
			})
		}

		// Reporter arrives FIRST at t+1s.
		fc.Advance(1 * time.Second)
		repHandle, err := sched.StartRun(ctx, turns.RunRequest{
			Kind:        turns.RunKindReporter,
			RefID:       "rpt_daily_1",
			ProjectID:   prjID,
			OrgID:       orgID,
			InitiatorID: "system",
			Prompt:      "Generate 18:00 report",
		})
		if err != nil {
			t.Fatalf("StartRun reporter: %v", err)
		}
		if repHandle.Started {
			t.Fatalf("expected reporter to wait while all 6 slots are full")
		}

		// Member turn M7 arrives LATER at t+5s (must STILL jump ahead of reporter!).
		fc.Advance(4 * time.Second)
		threads[6] = seedThread(t, st, threadSeedOpts{
			ID:        "thr_m_7",
			ProjectID: prjID,
			CreatorID: members[6],
		})
		seedQueuedMessage(t, st, threads[6], members[6], "urgent member question", fc.UnixMilli())
		res7, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: threads[6]})
		if err != nil || res7.Started {
			t.Fatalf("expected M7 to wait while 6 slots full, got res=%+v err=%v", res7, err)
		}

		// Free ONE slot -> M7 MUST start, reporter MUST stay waiting!
		hermesFake.TurnForThread(threads[0]).Complete("done 1")

		waitForCondition(t, 2*time.Second, "M7 starts ahead of earlier reporter", func() bool {
			return hermesFake.TurnForThread(threads[6]) != nil
		})
		if hermesFake.TurnForThread(repHandle.RunID) != nil {
			t.Fatalf("INVARIANT VIOLATION: reporter %s started before waiting member turn M7!", repHandle.RunID)
		}

		// Free a SECOND slot -> now no member turn is waiting, so reporter starts cleanly!
		hermesFake.TurnForThread(threads[1]).Complete("done 2")
		waitForCondition(t, 2*time.Second, "reporter starts once no member turn waits", func() bool {
			return hermesFake.TurnForThread(repHandle.RunID) != nil
		})

		// Verify strict start order: M7 appears strictly before repHandle.RunID.
		order := hermesFake.StartOrder()
		idxM7, idxRep := -1, -1
		for i, id := range order {
			if id == threads[6] {
				idxM7 = i
			}
			if id == repHandle.RunID {
				idxRep = i
			}
		}
		if idxM7 == -1 || idxRep == -1 || idxM7 >= idxRep {
			t.Fatalf("expected M7 before reporter in start order, got %v (idxM7=%d, idxRep=%d)", order, idxM7, idxRep)
		}

		// Complete all remaining turns & reporter.
		hermesFake.TurnForThread(repHandle.RunID).Complete("report draft ready")
		outcome := <-repHandle.Done
		if outcome.State != turns.StateCompleted {
			t.Fatalf("reporter outcome = %+v, want Completed", outcome)
		}
		for i := 2; i < 7; i++ {
			hermesFake.TurnForThread(threads[i]).Complete("done")
		}
	})

	t.Run("reporter_blocked_while_coding_member_turn_waits_and_same_timestamp", func(t *testing.T) {
		st := openTestStore(t)
		orgID, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		hermesFake := newFakeAdapter(adapters.KindHermes, true)
		claudeFake := newFakeAdapter(adapters.KindClaudeCode, true)

		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Lean, limits.DiskNormal),
			BootID: "boot_acc2b",
		}, turns.Deps{
			Store: st,
			Adapters: turns.AdapterMap{
				adapters.KindHermes:     hermesFake,
				adapters.KindClaudeCode: claudeFake,
			},
			Clock: fc,
		})

		// Start 1 Claude Code turn (takes lean's 1/1 Claude Code slot; Hermes slots are 0/6!).
		thrCC1 := seedThread(t, st, threadSeedOpts{
			ID: "thr_cc_1", ProjectID: prjID, CreatorID: members[0], BackendOverride: adapters.KindClaudeCode,
		})
		seedQueuedMessage(t, st, thrCC1, members[0], "edit 1", fc.UnixMilli())
		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: thrCC1}); err != nil || !res.Started {
			t.Fatalf("Offer CC1: res=%+v err=%v", res, err)
		}
		waitForCondition(t, 2*time.Second, "CC1 starts", func() bool { return claudeFake.TurnForThread(thrCC1) != nil })

		// Offer 2nd Claude Code member turn at same timestamp -> waits for Claude slot.
		thrCC2 := seedThread(t, st, threadSeedOpts{
			ID: "thr_cc_2", ProjectID: prjID, CreatorID: members[1], BackendOverride: adapters.KindClaudeCode,
		})
		seedQueuedMessage(t, st, thrCC2, members[1], "edit 2", fc.UnixMilli())
		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: thrCC2}); err != nil || res.Started {
			t.Fatalf("expected CC2 to wait, got res=%+v err=%v", res, err)
		}

		// Submit reporter run at exact same timestamp -> MUST NOT start while member turn CC2 waits!
		repHandle, err := sched.StartRun(ctx, turns.RunRequest{
			Kind:        turns.RunKindReporter,
			RefID:       "rpt_same_ts",
			ProjectID:   prjID,
			OrgID:       orgID,
			InitiatorID: "system",
			Prompt:      "Morning brief",
		})
		if err != nil {
			t.Fatalf("StartRun reporter: %v", err)
		}
		if repHandle.Started {
			t.Fatalf("INVARIANT VIOLATION: reporter started while member turn CC2 is waiting!")
		}

		// Complete CC1 -> CC2 is admitted -> no member turns waiting -> reporter starts too!
		claudeFake.TurnForThread(thrCC1).Complete("cc1 done")
		waitForCondition(t, 2*time.Second, "CC2 starts", func() bool { return claudeFake.TurnForThread(thrCC2) != nil })
		waitForCondition(t, 2*time.Second, "reporter starts after no member turn waits", func() bool {
			return hermesFake.TurnForThread(repHandle.RunID) != nil
		})
		claudeFake.TurnForThread(thrCC2).Complete("cc2 done")
		hermesFake.TurnForThread(repHandle.RunID).Complete("brief done")
		<-repHandle.Done
	})
}

// TestAcceptance3_V6NullableBudgetUnlimitedAndHardStop verifies WP-102 Acceptance 3 [V6] (R50, Q6):
//   - Thread with all budget caps null (Unlimited) runs past 100,000+ tokens with ZERO CheckBudget
//     calls, ZERO budget_cap events/warnings, while metering continues cleanly in SQLite `usage`.
//   - Thread with a 1,000-token cap stops cleanly with `budget_cap`.
//   - Also verifies SQLite `thread.budget_cap_micro` and `budget` table caps stop cleanly with `budget_cap`.
func TestAcceptance3_V6NullableBudgetUnlimitedAndHardStop(t *testing.T) {
	ctx := context.Background()

	t.Run("all_caps_null_runs_past_100k_tokens_with_zero_checks", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		hermesFake := newFakeAdapter(adapters.KindHermes, true)
		budgets := &countingBudgetChecker{inner: turns.NewNullableBudgetChecker(st)}

		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Lean, limits.DiskNormal),
			BootID: "boot_acc3_unlim",
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
			Budgets:  budgets,
			Clock:    fc,
		})

		// Thread has NULL budget_cap_micro, and no rows exist in `budget` table (all null = Unlimited).
		tid := seedThread(t, st, threadSeedOpts{
			ID: "thr_unlimited", ProjectID: prjID, CreatorID: members[0], BudgetCapMicro: nil,
		})
		seedQueuedMessage(t, st, tid, members[0], "big refactor", fc.UnixMilli())

		res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid})
		if err != nil || !res.Started {
			t.Fatalf("Offer: res=%+v err=%v", res, err)
		}
		waitForCondition(t, 2*time.Second, "turn started", func() bool { return hermesFake.TurnForThread(tid) != nil })
		ft := hermesFake.TurnForThread(tid)

		// Emit 12 usage chunks totaling 120,000 tokens (100,000+!) and $60 (60_000_000 micro).
		for i := 0; i < 12; i++ {
			ft.Send(adapters.AdapterEvent{
				Kind: "agent.usage",
				Usage: &adapters.Usage{
					TokensIn:  8_000,
					TokensOut: 2_000,
					CostMicro: 5_000_000,
				},
			})
		}
		ft.Complete("all done after 120k tokens")

		waitForCondition(t, 2*time.Second, "turn completed", func() bool {
			return sched.Stats().Pools.AgentTurnsUsed == 0
		})

		// V6 R50 invariant: CheckBudget MUST NEVER have been called when all caps are null!
		if got := budgets.checkBudgetCalls.Load(); got != 0 {
			t.Fatalf("CheckBudget called %d times with all-null budgets; want 0 (R50)", got)
		}
		if budgets.hasAnyCapCalls.Load() < 12 {
			t.Fatalf("expected HasAnyCap checked on admission + usage events, got %d", budgets.hasAnyCapCalls.Load())
		}

		// Verify turn ended Completed with zero budget_cap events.
		evs := readThreadEvents(t, st, tid)
		var ended *v1.Turn
		for _, ev := range evs {
			if tw := ev.GetTurnWaiting(); tw != nil && tw.GetReason() == "budget_cap" {
				t.Fatalf("unexpected budget_cap turn.waiting event on unlimited thread")
			}
			if te := ev.GetTurnEnded(); te != nil {
				ended = te.GetTurn()
			}
		}
		if ended == nil {
			t.Fatalf("missing turn.ended event")
		}
		if ended.GetState() != v1.TurnState_TURN_STATE_COMPLETED {
			t.Fatalf("turn state = %s, want COMPLETED (end_reason=%q)", ended.GetState(), ended.GetEndReason())
		}
		if ended.GetEndReason() != "" {
			t.Fatalf("expected empty end_reason, got %q", ended.GetEndReason())
		}
		if ended.GetTokensIn() != 96_000 || ended.GetTokensOut() != 24_000 {
			t.Fatalf("turn tokens = (%d in, %d out), want (96000, 24000)", ended.GetTokensIn(), ended.GetTokensOut())
		}

		// Verify usage metering continued in SQLite `usage` table.
		var totalTokens int64
		err = st.Read(ctx, func(r *store.Reader) error {
			return r.QueryRowContext(ctx, `SELECT COALESCE(SUM(tokens_in + tokens_out), 0) FROM usage WHERE turn_id = ?`, res.TurnID).Scan(&totalTokens)
		})
		if err != nil {
			t.Fatalf("query usage: %v", err)
		}
		if totalTokens != 120_000 {
			t.Fatalf("SQLite usage total tokens = %d, want 120000", totalTokens)
		}
	})

	t.Run("thread_with_1000_token_cap_stops_cleanly_with_budget_cap", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		hermesFake := newFakeAdapter(adapters.KindHermes, true)

		nullableChecker := turns.NewNullableBudgetChecker(st)
		budgets := &countingBudgetChecker{inner: nullableChecker}

		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Lean, limits.DiskNormal),
			BootID: "boot_acc3_cap",
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
			Budgets:  budgets,
			Clock:    fc,
		})

		tid := seedThread(t, st, threadSeedOpts{
			ID: "thr_capped_1000", ProjectID: prjID, CreatorID: members[0],
		})
		// Set explicit 1,000-token cap on this thread.
		nullableChecker.SetCap("thread", tid, "month", nil, int64Ptr(1_000))

		seedQueuedMessage(t, st, tid, members[0], "work under 1k token cap", fc.UnixMilli())
		res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid})
		if err != nil || !res.Started {
			t.Fatalf("Offer: res=%+v err=%v", res, err)
		}
		waitForCondition(t, 2*time.Second, "turn started", func() bool { return hermesFake.TurnForThread(tid) != nil })
		ft := hermesFake.TurnForThread(tid)

		// Step 1: 400 tokens -> still under 1,000 cap (turn keeps running).
		ft.Send(adapters.AdapterEvent{
			Kind:  "agent.usage",
			Usage: &adapters.Usage{TokensIn: 300, TokensOut: 100, CostMicro: 400},
		})
		// Step 2: +400 = 800 tokens -> still under 1,000 cap.
		ft.Send(adapters.AdapterEvent{
			Kind:  "agent.usage",
			Usage: &adapters.Usage{TokensIn: 300, TokensOut: 100, CostMicro: 400},
		})
		// Step 3: +300 = 1,100 tokens >= 1,000 cap -> MUST stop cleanly with budget_cap!
		ft.Send(adapters.AdapterEvent{
			Kind:  "agent.usage",
			Usage: &adapters.Usage{TokensIn: 200, TokensOut: 100, CostMicro: 300},
		})

		waitForCondition(t, 2*time.Second, "turn stopped by budget_cap", func() bool {
			return sched.Stats().Pools.AgentTurnsUsed == 0
		})

		if !ft.WasInterrupted() {
			t.Fatalf("expected adapter.Interrupt to be called when budget_cap exceeded")
		}
		if budgets.checkBudgetCalls.Load() == 0 {
			t.Fatalf("expected CheckBudget to be called when non-null cap is set")
		}

		evs := readThreadEvents(t, st, tid)
		var ended *v1.Turn
		for _, ev := range evs {
			if te := ev.GetTurnEnded(); te != nil {
				ended = te.GetTurn()
			}
		}
		if ended == nil {
			t.Fatalf("missing turn.ended event")
		}
		if ended.GetState() != v1.TurnState_TURN_STATE_STOPPED {
			t.Fatalf("turn state = %s, want STOPPED", ended.GetState())
		}
		if ended.GetEndReason() != turns.EndReasonBudgetCap {
			t.Fatalf("turn end_reason = %q, want %q", ended.GetEndReason(), turns.EndReasonBudgetCap)
		}
	})

	t.Run("sqlite_budget_cap_micro_on_thread_and_member_stops_cleanly", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		hermesFake := newFakeAdapter(adapters.KindHermes, true)

		// Default SQLite budget checker (Deps.Budgets == nil) still enforces SQLite caps!
		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Lean, limits.DiskNormal),
			BootID: "boot_acc3_sql",
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
			Clock:    fc,
		})

		// Set member cap in SQLite `budget` table (2,000 micro).
		if err := st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx,
				`INSERT INTO budget (scope_kind, scope_id, period, cap_micro) VALUES ('member', ?, 'month', 2000)`,
				members[0])
			return err
		}); err != nil {
			t.Fatalf("insert member budget: %v", err)
		}

		tid := seedThread(t, st, threadSeedOpts{
			ID: "thr_member_cap", ProjectID: prjID, CreatorID: members[0],
		})
		seedQueuedMessage(t, st, tid, members[0], "member cap test", fc.UnixMilli())

		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid}); err != nil || !res.Started {
			t.Fatalf("Offer: res=%+v err=%v", res, err)
		}
		waitForCondition(t, 2*time.Second, "turn started", func() bool { return hermesFake.TurnForThread(tid) != nil })
		ft := hermesFake.TurnForThread(tid)
		ft.Send(adapters.AdapterEvent{
			Kind:  "agent.usage",
			Usage: &adapters.Usage{TokensIn: 500, TokensOut: 500, CostMicro: 2500},
		})

		waitForCondition(t, 2*time.Second, "turn stopped by member budget_cap", func() bool {
			return sched.Stats().Pools.AgentTurnsUsed == 0
		})
		evs := readThreadEvents(t, st, tid)
		var ended *v1.Turn
		for _, ev := range evs {
			if te := ev.GetTurnEnded(); te != nil {
				ended = te.GetTurn()
			}
		}
		if ended == nil || ended.GetState() != v1.TurnState_TURN_STATE_STOPPED || ended.GetEndReason() != turns.EndReasonBudgetCap {
			t.Fatalf("expected STOPPED/budget_cap, got %+v", ended)
		}
	})
}

// TestExecutorCapsAndLeanCodexACPSharedSlot verifies Part 21.5 / R46 / R56 executor caps:
//   - Lean: ExecutorProcessesTotal=2 (1 Claude Code + 1 shared Codex/ACP slot; Codex+ACP <= 1).
//   - Standard: ExecutorProcessesTotal=6 (CodexACPShareSlot=false; Codex and ACP run concurrently).
func TestExecutorCapsAndLeanCodexACPSharedSlot(t *testing.T) {
	ctx := context.Background()

	t.Run("lean_codex_and_acp_share_second_slot", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)

		claudeFake := newFakeAdapter(adapters.KindClaudeCode, true)
		codexFake := newFakeAdapter(adapters.KindCodex, true)
		acpFake := newFakeAdapter(adapters.KindACP, true)

		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Lean, limits.DiskNormal),
			BootID: "boot_exec_lean",
		}, turns.Deps{
			Store: st,
			Adapters: turns.AdapterMap{
				adapters.KindClaudeCode: claudeFake,
				adapters.KindCodex:      codexFake,
				adapters.KindACP:        acpFake,
			},
			Clock: fc,
		})

		// Slot 1: Claude Code.
		tCC := seedThread(t, st, threadSeedOpts{ID: "thr_cc", ProjectID: prjID, CreatorID: members[0], BackendOverride: adapters.KindClaudeCode})
		seedQueuedMessage(t, st, tCC, members[0], "cc work", fc.UnixMilli())
		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tCC}); err != nil || !res.Started {
			t.Fatalf("CC offer: res=%+v err=%v", res, err)
		}
		waitForCondition(t, 2*time.Second, "CC starts", func() bool { return claudeFake.TurnForThread(tCC) != nil })

		// Slot 2: Codex.
		tCodex := seedThread(t, st, threadSeedOpts{ID: "thr_codex", ProjectID: prjID, CreatorID: members[1], BackendOverride: adapters.KindCodex})
		seedQueuedMessage(t, st, tCodex, members[1], "codex work", fc.UnixMilli())
		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tCodex}); err != nil || !res.Started {
			t.Fatalf("Codex offer: res=%+v err=%v", res, err)
		}
		waitForCondition(t, 2*time.Second, "Codex starts", func() bool { return codexFake.TurnForThread(tCodex) != nil })

		// Free Slot 1 (Claude Code finishes) so ExecutorTotalUsed drops to 1/2,
		// while Codex STILL holds Slot 2!
		claudeFake.TurnForThread(tCC).Complete("cc finished")
		waitForCondition(t, 2*time.Second, "CC released", func() bool {
			return sched.Stats().Pools.ClaudeUsed == 0 && sched.Stats().Pools.CodexUsed == 1
		})

		// Offer ACP turn -> MUST wait on shared slot with Codex even though ExecutorTotalUsed is 1/2!
		tACP := seedThread(t, st, threadSeedOpts{ID: "thr_acp", ProjectID: prjID, CreatorID: members[2], BackendOverride: adapters.KindACP})
		seedQueuedMessage(t, st, tACP, members[2], "acp work", fc.UnixMilli())
		resACP, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tACP})
		if err != nil {
			t.Fatalf("ACP offer: %v", err)
		}
		if resACP.Started {
			t.Fatalf("expected ACP turn to wait while Codex holds lean shared slot")
		}
		evsACP := readThreadEvents(t, st, tACP)
		var waitACP *v1.TurnWaiting
		for _, ev := range evsACP {
			if tw := ev.GetTurnWaiting(); tw != nil {
				waitACP = tw
			}
		}
		if waitACP == nil || waitACP.GetDetail().GetActionKey() != turns.ActionKeySharedSlot {
			t.Fatalf("expected turn.wait.sharedSlot action key, got %+v", waitACP)
		}

		// Complete Codex -> ACP starts immediately on the shared slot!
		codexFake.TurnForThread(tCodex).Complete("codex finished")
		waitForCondition(t, 2*time.Second, "ACP acquires shared slot after Codex ends", func() bool {
			return acpFake.TurnForThread(tACP) != nil
		})
		acpFake.TurnForThread(tACP).Complete("acp finished")
		waitForCondition(t, 2*time.Second, "pools drained", func() bool {
			return sched.Stats().Pools.ExecutorTotalUsed == 0
		})
	})

	t.Run("standard_profile_runs_codex_and_acp_concurrently_and_allows_10_turns", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)

		hermesFake := newFakeAdapter(adapters.KindHermes, true)
		codexFake := newFakeAdapter(adapters.KindCodex, true)
		acpFake := newFakeAdapter(adapters.KindACP, true)

		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Standard, limits.DiskNormal),
			BootID: "boot_exec_std",
		}, turns.Deps{
			Store: st,
			Adapters: turns.AdapterMap{
				adapters.KindHermes: hermesFake,
				adapters.KindCodex:  codexFake,
				adapters.KindACP:    acpFake,
			},
			Clock: fc,
		})

		// On standard (16 GB): Codex + ACP run simultaneously (CodexACPShareSlot == false),
		// plus 8 Hermes turns = 10 total concurrent agent turns!
		tCodex := seedThread(t, st, threadSeedOpts{ID: "thr_std_codex", ProjectID: prjID, CreatorID: members[0], BackendOverride: adapters.KindCodex})
		seedQueuedMessage(t, st, tCodex, members[0], "codex", fc.UnixMilli())
		tACP := seedThread(t, st, threadSeedOpts{ID: "thr_std_acp", ProjectID: prjID, CreatorID: members[1], BackendOverride: adapters.KindACP})
		seedQueuedMessage(t, st, tACP, members[1], "acp", fc.UnixMilli())

		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tCodex}); err != nil || !res.Started {
			t.Fatalf("std codex: res=%+v err=%v", res, err)
		}
		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tACP}); err != nil || !res.Started {
			t.Fatalf("std acp should run concurrently with codex on standard: res=%+v err=%v", res, err)
		}

		// Plus 8 Hermes turns = 10/10 AgentTurnsTotal and 8/8 HermesRuns.
		hThreads := make([]string, 8)
		for i := 0; i < 8; i++ {
			tid := seedThread(t, st, threadSeedOpts{ID: fmt.Sprintf("thr_std_h_%d", i), ProjectID: prjID, CreatorID: members[i]})
			hThreads[i] = tid
			seedQueuedMessage(t, st, tid, members[i], "chat", fc.UnixMilli())
			if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid}); err != nil || !res.Started {
				t.Fatalf("std hermes %d: res=%+v err=%v", i, res, err)
			}
		}

		if p := sched.Stats().Pools; p.AgentTurnsUsed != 10 || p.HermesRunsUsed != 8 || p.CodexUsed != 1 || p.ACPUsed != 1 {
			t.Fatalf("unexpected standard pool counts: %+v", p)
		}

		// 11th turn must wait.
		t11 := seedThread(t, st, threadSeedOpts{ID: "thr_std_11", ProjectID: prjID, CreatorID: members[9]})
		seedQueuedMessage(t, st, t11, members[9], "chat 11", fc.UnixMilli())
		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: t11}); err != nil || res.Started {
			t.Fatalf("expected 11th turn to wait on standard caps, got res=%+v err=%v", res, err)
		}
	})
}
