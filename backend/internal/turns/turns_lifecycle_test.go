package turns_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/turns"
)

// TestBranchLockAcquireHeartbeatContentionAndRelease tests:
//   - Code turns acquire branch locks via locks.Manager, renew every 15 s (verified with simulated clock
//     advancing past 60 s lease without expiring!), and release cleanly on turn end.
//   - Second code turn on the same (repo, branch) emits lock.waiting + turn.waiting{lock_held} and
//     acquires monotonically advancing fencing_token+1 once the first turn ends.
//   - Lazy lock mode acquires strictly on WriteIntent adapter event.
//   - Lock loss during heartbeat transitions the turn cleanly to Failed with end_reason `lock_lost`.
func TestBranchLockAcquireHeartbeatContentionAndRelease(t *testing.T) {
	ctx := context.Background()

	t.Run("eager_acquire_15s_heartbeat_contention_and_release", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		lockClk := newAlignedLockClock(fc)

		lockMgr, err := locks.New(st, "boot_lock_1", locks.Options{
			Clock: lockClk,
		})
		if err != nil {
			t.Fatalf("locks.New: %v", err)
		}
		if lockMgr.Lease() != 60*time.Second || lockMgr.HeartbeatInterval() != 15*time.Second {
			t.Fatalf("unexpected lock defaults: lease=%s hb=%s", lockMgr.Lease(), lockMgr.HeartbeatInterval())
		}

		claudeFake := newFakeAdapter(adapters.KindClaudeCode, true)
		sched := mustNewScheduler(t, turns.Config{
			Caps:   limits.For(limits.Standard, limits.DiskNormal),
			BootID: "boot_lock_1",
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindClaudeCode: claudeFake},
			Locks:    lockMgr,
			Clock:    fc,
		})

		t1 := seedThread(t, st, threadSeedOpts{
			ID: "thr_lock_1", ProjectID: prjID, CreatorID: members[0],
			BackendOverride: adapters.KindClaudeCode, RepositoryID: "rep_api", Branch: "feat/auth",
		})
		seedQueuedMessage(t, st, t1, members[0], "edit auth.go", fc.UnixMilli())

		res1, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: t1})
		if err != nil || !res1.Started {
			t.Fatalf("Offer t1: res=%+v err=%v", res1, err)
		}
		waitForCondition(t, 2*time.Second, "t1 starts on adapter", func() bool {
			return claudeFake.TurnForThread(t1) != nil
		})

		resName, tok1, held := sched.TurnLockInfo(res1.TurnID)
		wantRes := locks.BranchResource("rep_api", "feat/auth")
		if !held || resName != wantRes || tok1 != 1 {
			t.Fatalf("TurnLockInfo = (%q, %d, %v), want (%q, 1, true)", resName, tok1, held, wantRes)
		}

		// Advance clock 5 times by 15 s (= 75 s, well past the 60 s lease!) — the 15 s heartbeat
		// goroutine must keep renewing the lock so Check() stays valid!
		for i := 0; i < 5; i++ {
			fc.Advance(15 * time.Second)
			// Yield briefly so the heartbeat goroutine processes the tick and schedules the next one.
			time.Sleep(15 * time.Millisecond)
		}
		if err := lockMgr.Check(ctx, wantRes, tok1); err != nil {
			t.Fatalf("expected lock to stay alive via 15s heartbeats after 75s, got: %v", err)
		}

		// Start a second code turn on the SAME (rep_api, feat/auth) -> must wait on lock_held!
		t2 := seedThread(t, st, threadSeedOpts{
			ID: "thr_lock_2", ProjectID: prjID, CreatorID: members[1],
			BackendOverride: adapters.KindClaudeCode, RepositoryID: "rep_api", Branch: "feat/auth",
		})
		seedQueuedMessage(t, st, t2, members[1], "also edit auth.go", fc.UnixMilli())
		res2, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: t2})
		if err != nil || !res2.Started {
			t.Fatalf("Offer t2: res=%+v err=%v", res2, err)
		}

		waitForCondition(t, 2*time.Second, "t2 emits lock.waiting and turn.waiting{lock_held}", func() bool {
			evs := readThreadEvents(t, st, t2)
			var sawLockWait, sawTurnWait bool
			for _, ev := range evs {
				if lw := ev.GetLockWaiting(); lw != nil && lw.GetResource() == wantRes && lw.GetHolderTurnId() == res1.TurnID {
					sawLockWait = true
				}
				if tw := ev.GetTurnWaiting(); tw != nil && tw.GetReason() == turns.WaitReasonLockHeld && tw.GetDetail().GetLockResource() == wantRes {
					sawTurnWait = true
				}
			}
			return sawLockWait && sawTurnWait
		})

		// t2 MUST NOT have started on the adapter while t1 still holds the branch lock.
		if claudeFake.TurnForThread(t2) != nil {
			t.Fatalf("t2 started on adapter while t1 still holds branch lock")
		}

		// Complete t1 -> releases lock (lock.released), wakes t2 -> acquires fencing token 2!
		claudeFake.TurnForThread(t1).Complete("t1 edits done")

		waitForCondition(t, 2*time.Second, "t2 acquires lock and starts", func() bool {
			return claudeFake.TurnForThread(t2) != nil
		})
		resName2, tok2, held2 := sched.TurnLockInfo(res2.TurnID)
		if !held2 || resName2 != wantRes || tok2 != tok1+1 {
			t.Fatalf("t2 TurnLockInfo = (%q, %d, %v), want (%q, %d, true)", resName2, tok2, held2, wantRes, tok1+1)
		}

		// Old fencing token 1 is now stale and refused!
		if err := lockMgr.Check(ctx, wantRes, tok1); !errors.Is(err, locks.ErrStaleFencingToken) {
			t.Fatalf("expected stale fencing token for tok1, got %v", err)
		}

		// Complete t2 -> releases lock cleanly!
		claudeFake.TurnForThread(t2).Complete("t2 edits done")
		waitForCondition(t, 2*time.Second, "all turns finished and lock released", func() bool {
			list, _ := lockMgr.List(ctx)
			return len(list) == 0 && sched.Stats().Pools.AgentTurnsUsed == 0
		})

		// Verify lock.acquired + lock.released events on t1.
		var sawAcq, sawRel bool
		for _, ev := range readThreadEvents(t, st, t1) {
			if la := ev.GetLockAcquired(); la != nil && la.GetFencingToken() == 1 {
				sawAcq = true
			}
			if lr := ev.GetLockReleased(); lr != nil && lr.GetFencingToken() == 1 {
				sawRel = true
			}
		}
		if !sawAcq || !sawRel {
			t.Fatalf("expected both lock.acquired and lock.released on t1 (acq=%v rel=%v)", sawAcq, sawRel)
		}
	})

	t.Run("lazy_branch_lock_acquires_on_write_intent_and_handles_lock_loss", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		lockClk := newAlignedLockClock(fc)

		lockMgr, err := locks.New(st, "boot_lock_lazy", locks.Options{Clock: lockClk})
		if err != nil {
			t.Fatalf("locks.New: %v", err)
		}

		claudeFake := newFakeAdapter(adapters.KindClaudeCode, true)
		sched := mustNewScheduler(t, turns.Config{
			Caps:           limits.For(limits.Standard, limits.DiskNormal),
			BootID:         "boot_lock_lazy",
			LazyBranchLock: true,
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindClaudeCode: claudeFake},
			Locks:    lockMgr,
			Clock:    fc,
		})

		tid := seedThread(t, st, threadSeedOpts{
			ID: "thr_lazy_1", ProjectID: prjID, CreatorID: members[0],
			BackendOverride: adapters.KindClaudeCode, RepositoryID: "rep_ui", Branch: "feat/lazy",
		})
		seedQueuedMessage(t, st, tid, members[0], "inspect then edit", fc.UnixMilli())

		res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid})
		if err != nil || !res.Started {
			t.Fatalf("Offer: res=%+v err=%v", res, err)
		}
		waitForCondition(t, 2*time.Second, "lazy turn started", func() bool {
			return claudeFake.TurnForThread(tid) != nil
		})
		ft := claudeFake.TurnForThread(tid)

		// Before WriteIntent: no lock held yet!
		if _, _, held := sched.TurnLockInfo(res.TurnID); held {
			t.Fatalf("expected lazy lock NOT held before WriteIntent")
		}

		// Emit WriteIntent tool event -> acquires lock!
		ft.Send(adapters.AdapterEvent{
			Kind:        "agent.tool.started",
			WriteIntent: true,
			Payload: &v1.AgentTool{
				TurnId: res.TurnID,
				CallId: "call_w1",
				Tool:   "edit_file",
				Title:  "Edit handler.go",
				State:  "running",
			},
		})
		waitForCondition(t, 2*time.Second, "lazy lock acquired on WriteIntent", func() bool {
			_, _, held := sched.TurnLockInfo(res.TurnID)
			return held
		})

		// Simulate lock expiry / takeover: jump clock past 60s lease in one jump so the next
		// heartbeat sees ErrStaleFencingToken -> turn MUST fail cleanly with `lock_lost`!
		fc.Advance(70 * time.Second)

		waitForCondition(t, 2*time.Second, "turn fails cleanly with lock_lost", func() bool {
			return sched.Stats().Pools.AgentTurnsUsed == 0
		})
		var ended *v1.Turn
		for _, ev := range readThreadEvents(t, st, tid) {
			if te := ev.GetTurnEnded(); te != nil {
				ended = te.GetTurn()
			}
		}
		if ended == nil || ended.GetState() != v1.TurnState_TURN_STATE_FAILED || ended.GetEndReason() != turns.EndReasonLockLost {
			t.Fatalf("expected FAILED/lock_lost, got %+v", ended)
		}
	})
}

// TestInactivityTimeoutTenMinutesAndBuildJobSuppression verifies:
//   - Default 10-minute inactivity timeout kills unresponsive executors with `inactivity_timeout`
//     and records `turn.killed_inactive` audit entry.
//   - Receiving an adapter event resets the 10-minute timer.
//   - Having a pending build job suppresses inactivity kill until the build job completes.
func TestInactivityTimeoutTenMinutesAndBuildJobSuppression(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_, prjID, members := seedBasicWorkspace(t, st)
	fc := testkit.NewClock(testkit.DefaultClockStart)
	auditSink := &fakeAuditSink{}
	bq := newFakeBuildQueue()
	hermesFake := newFakeAdapter(adapters.KindHermes, true)

	// Notice: InactivityTimeout is NOT overridden — tests the REAL 10-minute default deterministically via FakeClock!
	sched := mustNewScheduler(t, turns.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_inact",
	}, turns.Deps{
		Store:      st,
		Adapters:   turns.AdapterMap{adapters.KindHermes: hermesFake},
		BuildQueue: bq,
		Audit:      auditSink,
		Clock:      fc,
	})

	tid := seedThread(t, st, threadSeedOpts{ID: "thr_inact", ProjectID: prjID, CreatorID: members[0]})
	seedQueuedMessage(t, st, tid, members[0], "long task", fc.UnixMilli())

	res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid})
	if err != nil || !res.Started {
		t.Fatalf("Offer: res=%+v err=%v", res, err)
	}
	waitForCondition(t, 2*time.Second, "turn started", func() bool { return hermesFake.TurnForThread(tid) != nil })
	ft := hermesFake.TurnForThread(tid)
	waitForCondition(t, 2*time.Second, "inactivity timer armed", func() bool { return fc.PendingTimers() >= 2 })

	// 1. Advance 9 min -> turn still running.
	fc.Advance(9 * time.Minute)
	time.Sleep(15 * time.Millisecond)
	if sched.Stats().Pools.AgentTurnsUsed != 1 {
		t.Fatalf("turn killed prematurely after 9m")
	}

	// 2. Emit event -> resets 10m timer! Advance another 9 min -> still running!
	ft.Send(adapters.AdapterEvent{
		Kind:    "agent.text.delta",
		Payload: &v1.AgentText{TurnId: res.TurnID, ItemId: "txt_1", Text: "still working..."},
	})
	waitForCondition(t, 2*time.Second, "delta processed", func() bool {
		for _, ev := range readThreadEvents(t, st, tid) {
			if ev.GetAgentTextDelta() != nil {
				return true
			}
		}
		return false
	})
	fc.Advance(9 * time.Minute)
	time.Sleep(15 * time.Millisecond)
	if sched.Stats().Pools.AgentTurnsUsed != 1 {
		t.Fatalf("turn killed prematurely after reset + 9m")
	}

	// 3. Pending build job suppresses inactivity kill past 10 min!
	bq.SetPending(res.TurnID, 1)
	fc.Advance(10 * time.Minute)
	time.Sleep(25 * time.Millisecond)
	if sched.Stats().Pools.AgentTurnsUsed != 1 {
		t.Fatalf("turn killed despite pending build job")
	}

	// 4. Clear pending build job and advance 10 min -> MUST kill with inactivity_timeout!
	bq.SetPending(res.TurnID, 0)
	fc.Advance(10 * time.Minute)

	waitForCondition(t, 2*time.Second, "turn killed on 10m inactivity", func() bool {
		return sched.Stats().Pools.AgentTurnsUsed == 0
	})

	if !ft.WasInterrupted() {
		t.Fatalf("expected adapter.Interrupt on inactivity kill")
	}
	var ended *v1.Turn
	for _, ev := range readThreadEvents(t, st, tid) {
		if te := ev.GetTurnEnded(); te != nil {
			ended = te.GetTurn()
		}
	}
	if ended == nil || ended.GetState() != v1.TurnState_TURN_STATE_FAILED || ended.GetEndReason() != turns.EndReasonInactivityTimeout {
		t.Fatalf("expected FAILED/inactivity_timeout, got %+v", ended)
	}
	if killed := auditSink.FindAction("turn.killed_inactive"); len(killed) != 1 {
		t.Fatalf("expected 1 turn.killed_inactive audit entry, got %d", len(killed))
	}
}

// TestPerTurnMCPTokenEntropyIntersectionAndRevocation verifies:
//   - 32 cryptographically random bytes per running turn (base64url == 43 chars, decodes to 32 bytes).
//   - Bound to narrowest permission intersection of initiator (lead) and co-sender (member) — narrowed
//     immediately when co-sender steers mid-turn!
//   - ZERO sender identity leaks in SessionSpec, TurnInput, Steer text, or raw MCP token (§0.2 item 5).
//   - VerifyTurnToken & BuildqTurnVerifier both succeed while running and fail immediately on turn end
//     with ErrTokenRevoked + `mcp.token_refused` audit.
func TestPerTurnMCPTokenEntropyIntersectionAndRevocation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	orgID := "org_tok_1"
	prjID := "prj_tok_1"
	seedOrg(t, st, orgID, "Token Org")
	seedProject(t, st, prjID, orgID, "Token Project", adapters.KindHermes)

	// Alice = project lead (can build_mode, build.request, project.members, thread.ask_shared).
	// Bob = plain member (can thread.ask_shared, CANNOT turn.build_mode or project.members).
	seedMember(t, st, "mem_alice", "Alice Lead")
	seedMember(t, st, "mem_bob", "Bob Member")
	seedProjectMember(t, st, prjID, "mem_alice")
	seedProjectMember(t, st, prjID, "mem_bob")
	seedRoleGrant(t, st, "mem_alice", "lead", "project:"+prjID)
	seedRoleGrant(t, st, "mem_bob", "member", "all")

	polEng, err := policy.New(context.Background(), policy.Options{Store: st})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	fc := testkit.NewClock(testkit.DefaultClockStart)
	auditSink := &fakeAuditSink{}
	hermesFake := newFakeAdapter(adapters.KindHermes, true)

	sched := mustNewScheduler(t, turns.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_tok",
	}, turns.Deps{
		Store:    st,
		Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
		Policy:   polEng,
		Audit:    auditSink,
		Clock:    fc,
	})

	tid := seedThread(t, st, threadSeedOpts{
		ID: "thr_tok_1", ProjectID: prjID, CreatorID: "mem_alice",
		RepositoryID: "rep_tok", Branch: "main", WorktreePath: "/tmp/wt_tok",
	})
	seedQueuedMessage(t, st, tid, "mem_alice", "Check deployment pipeline", fc.UnixMilli())

	res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid})
	if err != nil || !res.Started {
		t.Fatalf("Offer: res=%+v err=%v", res, err)
	}
	waitForCondition(t, 2*time.Second, "turn started", func() bool { return hermesFake.TurnForThread(tid) != nil })
	ft := hermesFake.TurnForThread(tid)

	rawToken := ft.input.MCPToken.Value()
	if rawToken == "" {
		t.Fatalf("expected non-empty MCPToken passed to adapter")
	}
	// Verify 32 cryptographically random bytes (base64.RawURLEncoding = 43 chars).
	decoded, err := base64.RawURLEncoding.DecodeString(rawToken)
	if err != nil {
		t.Fatalf("token not valid base64url: %v", err)
	}
	if len(decoded) != turns.TokenBytes {
		t.Fatalf("token entropy bytes = %d, want %d", len(decoded), turns.TokenBytes)
	}

	// Verify ZERO sender identity in adapter payloads or token (§0.2 item 5).
	for _, forbidden := range []string{"mem_alice", "Alice Lead", "mem_bob", "Bob Member", "ou_mem_alice"} {
		if hermesFake.AllPayloadsContain(forbidden) {
			t.Fatalf("SENDER IDENTITY LEAK: adapter payload contained %q!", forbidden)
		}
		if strings.Contains(rawToken, forbidden) || strings.Contains(string(decoded), forbidden) {
			t.Fatalf("SENDER IDENTITY LEAK: raw MCP token contained %q!", forbidden)
		}
	}

	// Verify initial binding (Alice = lead): has turn.build_mode, build.request, project.members.
	binding1, err := sched.VerifyTurnToken(ctx, rawToken)
	if err != nil {
		t.Fatalf("VerifyTurnToken (initial): %v", err)
	}
	if binding1.TurnID != res.TurnID || binding1.ThreadID != tid || binding1.InitiatorID != "mem_alice" {
		t.Fatalf("unexpected initial binding: %+v", binding1)
	}
	if !binding1.AllowsPermission("thread.ask_shared") || !binding1.AllowsPermission("turn.build_mode") || !binding1.AllowsPermission("project.members") {
		t.Fatalf("expected lead permissions for Alice, got %v", binding1.AllowedPermissions)
	}

	// Verify BuildqTurnVerifier works for WP-022 guild-shim!
	bqClaims, err := sched.BuildqTurnVerifier().VerifyTurnToken(ctx, rawToken)
	if err != nil {
		t.Fatalf("BuildqTurnVerifier.VerifyTurnToken: %v", err)
	}
	if bqClaims.TurnID != res.TurnID || bqClaims.ThreadID != tid || bqClaims.InitiatorID != "mem_alice" || bqClaims.WorkDir != "/tmp/wt_tok" {
		t.Fatalf("unexpected buildq TurnClaims: %+v", bqClaims)
	}

	// Bob (plain member) steers the running turn -> permissions MUST immediately narrow to intersection!
	if err := sched.Steer(ctx, tid, relay.SteerMessage{
		MessageID: "msg_steer_bob",
		SenderID:  "mem_bob",
		Text:      "Also check staging health endpoint",
	}); err != nil {
		t.Fatalf("Steer by Bob: %v", err)
	}
	// Verify steer text did NOT leak Bob's identity to the adapter!
	if hermesFake.AllPayloadsContain("mem_bob") || hermesFake.AllPayloadsContain("Bob Member") {
		t.Fatalf("SENDER IDENTITY LEAK after steer!")
	}

	binding2, err := sched.VerifyTurnToken(ctx, rawToken)
	if err != nil {
		t.Fatalf("VerifyTurnToken (after Bob steer): %v", err)
	}
	if len(binding2.CosenderIDs) != 1 || binding2.CosenderIDs[0] != "mem_bob" {
		t.Fatalf("expected CosenderIDs=[mem_bob], got %v", binding2.CosenderIDs)
	}
	if !binding2.AllowsPermission("thread.ask_shared") {
		t.Fatalf("expected shared permission thread.ask_shared retained in intersection, got %v", binding2.AllowedPermissions)
	}
	if binding2.AllowsPermission("turn.build_mode") || binding2.AllowsPermission("project.members") || binding2.AllowsPermission("build.request") {
		t.Fatalf("expected lead/developer permissions REMOVED after member steer, got %v", binding2.AllowedPermissions)
	}

	// Complete the turn -> token MUST be revoked immediately!
	ft.Complete("pipeline checked")
	waitForCondition(t, 2*time.Second, "turn finished", func() bool { return sched.Stats().Pools.AgentTurnsUsed == 0 })

	if _, err := sched.VerifyTurnToken(ctx, rawToken); !errors.Is(err, turns.ErrTokenRevoked) {
		t.Fatalf("expected ErrTokenRevoked after turn ended, got %v", err)
	}
	if _, err := sched.BuildqTurnVerifier().VerifyTurnToken(ctx, rawToken); err == nil {
		t.Fatalf("expected BuildqTurnVerifier to reject revoked token")
	}

	refused := auditSink.FindAction("mcp.token_refused")
	if len(refused) < 1 {
		t.Fatalf("expected mcp.token_refused audit entry on revoked token presentation")
	}
	// Ensure raw token never leaked into audit details.
	for _, r := range refused {
		if strings.Contains(fmt.Sprint(r.Details), rawToken) {
			t.Fatalf("RAW TOKEN LEAKED IN AUDIT DETAILS!")
		}
	}
}

// TestCodingTurnsPausedExclusiveWindowAndMemoryGuard verifies:
//   - SetCodingTurnsPaused(true, "exclusive_window", "22:00", "02:00") pauses NEW coding turns
//     with configured window start/end (never hardcoded "01:00"/"05:00"!), NEVER kills already-running
//     coding turns (R14), and allows chat/ask (Hermes coordinator) turns to keep running!
//   - Unpausing immediately starts waiting coding turns.
//   - Memory guard critical and disk guard thresholds pause admissions without killing running turns.
func TestCodingTurnsPausedExclusiveWindowAndMemoryGuard(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_, prjID, members := seedBasicWorkspace(t, st)
	// 22:30 UTC (inside configured 22:00-02:00 crossing-midnight window!).
	fc := testkit.NewClock(time.Date(2026, 12, 13, 22, 30, 0, 0, time.UTC))

	hermesFake := newFakeAdapter(adapters.KindHermes, true)
	claudeFake := newFakeAdapter(adapters.KindClaudeCode, true)

	sched := mustNewScheduler(t, turns.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		BootID:   "boot_win",
		Location: time.UTC,
	}, turns.Deps{
		Store: st,
		Adapters: turns.AdapterMap{
			adapters.KindHermes:     hermesFake,
			adapters.KindClaudeCode: claudeFake,
		},
		Clock: fc,
	})

	// 1. Start a running Claude Code turn BEFORE pausing.
	tRunning := seedThread(t, st, threadSeedOpts{
		ID: "thr_cc_running", ProjectID: prjID, CreatorID: members[0], BackendOverride: adapters.KindClaudeCode,
	})
	seedQueuedMessage(t, st, tRunning, members[0], "already running code turn", fc.UnixMilli())
	if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tRunning}); err != nil || !res.Started {
		t.Fatalf("Offer running coding turn: res=%+v err=%v", res, err)
	}
	waitForCondition(t, 2*time.Second, "running CC turn started", func() bool { return claudeFake.TurnForThread(tRunning) != nil })

	// 2. Pause coding turns for configured 22:00-02:00 exclusive window (crossing midnight!).
	sched.SetCodingTurnsPaused(true, turns.WaitReasonExclusiveWindow, "22:00", "02:00")

	// Running turn MUST NOT be killed (R14)!
	if claudeFake.TurnForThread(tRunning).WasInterrupted() {
		t.Fatalf("R14 VIOLATION: SetCodingTurnsPaused killed an already-running coding turn!")
	}
	if sched.RunningCodingTurns() != 1 || sched.WindowDrained() {
		t.Fatalf("expected 1 running coding turn and WindowDrained=false")
	}

	// 3. Offer a NEW coding turn -> MUST wait with exclusive_window carrying 22:00 / 02:00!
	tNewCoding := seedThread(t, st, threadSeedOpts{
		ID: "thr_cc_new", ProjectID: prjID, CreatorID: members[1], BackendOverride: adapters.KindClaudeCode,
	})
	seedQueuedMessage(t, st, tNewCoding, members[1], "new coding request", fc.UnixMilli())
	resNew, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tNewCoding})
	if err != nil {
		t.Fatalf("Offer new coding turn: %v", err)
	}
	if resNew.Started || resNew.WaitingReason != turns.WaitReasonExclusiveWindow {
		t.Fatalf("expected new coding turn waiting with exclusive_window, got %+v", resNew)
	}

	// Verify configured window timestamps: 2026-12-13 22:00 UTC -> 2026-12-14 02:00 UTC (never 01:00/05:00!).
	wantStart := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC).UnixMilli()
	wantEnd := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC).UnixMilli()
	var waitEv *v1.TurnWaiting
	for _, ev := range readThreadEvents(t, st, tNewCoding) {
		if tw := ev.GetTurnWaiting(); tw != nil {
			waitEv = tw
		}
	}
	if waitEv == nil || waitEv.GetDetail() == nil {
		t.Fatalf("missing turn.waiting detail for exclusive_window")
	}
	if waitEv.GetDetail().GetWindowStartAt() != wantStart || waitEv.GetDetail().GetWindowEndAt() != wantEnd {
		t.Fatalf("window timestamps = (%d, %d), want (%d, %d)",
			waitEv.GetDetail().GetWindowStartAt(), waitEv.GetDetail().GetWindowEndAt(), wantStart, wantEnd)
	}
	if waitEv.GetDetail().GetEtaAt() != wantEnd {
		t.Fatalf("exclusive_window eta_at = %d, want %d", waitEv.GetDetail().GetEtaAt(), wantEnd)
	}
	waitingSummary := sched.WaitingTurnsForMember(members[1])
	if len(waitingSummary) != 1 || waitingSummary[0].WindowStart != "22:00" || waitingSummary[0].WindowEnd != "02:00" {
		t.Fatalf("expected configured placeholders 22:00/02:00 in WaitingTurnsForMember, got %+v", waitingSummary)
	}

	// 4. Offer a NEW chat/ask turn (Hermes coordinator) -> MUST start and complete while coding is paused!
	tChat := seedThread(t, st, threadSeedOpts{
		ID: "thr_chat_ok", ProjectID: prjID, CreatorID: members[2], BackendOverride: adapters.KindHermes,
	})
	seedQueuedMessage(t, st, tChat, members[2], "Quick question during window", fc.UnixMilli())
	resChat, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tChat})
	if err != nil || !resChat.Started {
		t.Fatalf("chat/ask turn MUST keep running during exclusive_window pause, got res=%+v err=%v", resChat, err)
	}
	waitForCondition(t, 2*time.Second, "chat turn starts during window", func() bool {
		return hermesFake.TurnForThread(tChat) != nil
	})
	hermesFake.TurnForThread(tChat).Complete("Here is your answer!")

	// 5. Running coding turn finishes -> WindowDrained becomes true, while tNewCoding still waits!
	claudeFake.TurnForThread(tRunning).Complete("first coding turn finished")
	waitForCondition(t, 2*time.Second, "window drained", func() bool { return sched.WindowDrained() })
	if claudeFake.TurnForThread(tNewCoding) != nil {
		t.Fatalf("paused coding turn started before window ended")
	}

	// 6. Unpause -> waiting coding turn starts immediately!
	sched.SetCodingTurnsPaused(false, "", "", "")
	waitForCondition(t, 2*time.Second, "waiting coding turn starts after unpause", func() bool {
		return claudeFake.TurnForThread(tNewCoding) != nil
	})
	claudeFake.TurnForThread(tNewCoding).Complete("second coding turn finished")
	waitForCondition(t, 2*time.Second, "pools drained", func() bool { return sched.Stats().Pools.AgentTurnsUsed == 0 })

	// 7. Memory guard critical pauses ALL new turns with memory_guard; clearing lets them start!
	sched.SetMemoryGuard(mempressure.LevelCritical, 120)
	tMem := seedThread(t, st, threadSeedOpts{ID: "thr_mem_wait", ProjectID: prjID, CreatorID: members[3]})
	seedQueuedMessage(t, st, tMem, members[3], "chat during memory critical", fc.UnixMilli())
	resMem, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tMem})
	if err != nil || resMem.Started || resMem.WaitingReason != turns.WaitReasonMemoryGuard {
		t.Fatalf("expected memory_guard wait under LevelCritical, got res=%+v err=%v", resMem, err)
	}
	sched.SetMemoryGuard(mempressure.LevelNormal, 0)
	waitForCondition(t, 2*time.Second, "turn starts after memory guard clears", func() bool {
		return hermesFake.TurnForThread(tMem) != nil
	})
	hermesFake.TurnForThread(tMem).Complete("memory recovered")

	// 8. Disk guard Level3 (>=90%) pauses worktree-writing turns while letting chat turns run.
	sched.SetDiskGuard(disk.Level3, 92)
	tDiskCode := seedThread(t, st, threadSeedOpts{
		ID: "thr_disk_code", ProjectID: prjID, CreatorID: members[4],
		BackendOverride: adapters.KindClaudeCode, RepositoryID: "rep_d", Branch: "main",
	})
	seedQueuedMessage(t, st, tDiskCode, members[4], "code edit at 92% disk", fc.UnixMilli())
	resDisk, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tDiskCode})
	if err != nil || resDisk.Started || resDisk.WaitingReason != turns.WaitReasonDiskGuard {
		t.Fatalf("expected disk_guard wait at Level3 for code turn, got res=%+v err=%v", resDisk, err)
	}
	sched.SetDiskGuard(disk.LevelNormal, 50)
	waitForCondition(t, 2*time.Second, "disk code turn starts after disk clears", func() bool {
		return claudeFake.TurnForThread(tDiskCode) != nil
	})
	claudeFake.TurnForThread(tDiskCode).Complete("done")
}

// TestETAComputationWithThreeSamples verifies R48 / WP-196:
//   - Fewer than 3 duration samples -> `eta_at` is nil/absent.
//   - At least 3 duration samples -> `eta_at` is computed from the median of completed turns.
func TestETAComputationWithThreeSamples(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_, prjID, members := seedBasicWorkspace(t, st)
	fc := testkit.NewClock(testkit.DefaultClockStart)
	hermesFake := newFakeAdapter(adapters.KindHermes, true)

	sched := mustNewScheduler(t, turns.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_eta",
	}, turns.Deps{
		Store:    st,
		Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
		Clock:    fc,
	})

	// Seed 2 samples (< 3): ETA must still be nil.
	sched.RecordTurnDuration(adapters.KindHermes, 10*time.Second)
	sched.RecordTurnDuration(adapters.KindHermes, 20*time.Second)

	// Fill all 6 lean slots at t = T0.
	runningThreads := make([]string, 6)
	for i := 0; i < 6; i++ {
		tid := seedThread(t, st, threadSeedOpts{ID: fmt.Sprintf("thr_eta_run_%d", i), ProjectID: prjID, CreatorID: members[i]})
		runningThreads[i] = tid
		seedQueuedMessage(t, st, tid, members[i], "run", fc.UnixMilli())
		if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid}); err != nil || !res.Started {
			t.Fatalf("Offer %d: res=%+v err=%v", i, res, err)
		}
		waitForCondition(t, 2*time.Second, "start "+tid, func() bool { return hermesFake.TurnForThread(tid) != nil })
	}

	// Offer 7th turn with only 2 samples -> eta_at MUST be nil.
	tWait1 := seedThread(t, st, threadSeedOpts{ID: "thr_eta_wait_1", ProjectID: prjID, CreatorID: members[6]})
	seedQueuedMessage(t, st, tWait1, members[6], "wait 1", fc.UnixMilli())
	_, _ = sched.Offer(ctx, relay.OfferRequest{ThreadID: tWait1})
	for _, ev := range readThreadEvents(t, st, tWait1) {
		if tw := ev.GetTurnWaiting(); tw != nil && tw.GetDetail().EtaAt != nil {
			t.Fatalf("expected nil eta_at with only 2 samples, got %d", tw.GetDetail().GetEtaAt())
		}
	}

	// Add 3rd sample (30 s -> sorted [10s, 20s, 30s], median = 20 s) and advance clock 5 s (remaining = 15 s).
	sched.RecordTurnDuration(adapters.KindHermes, 30*time.Second)
	fc.Advance(5 * time.Second)

	tWait2 := seedThread(t, st, threadSeedOpts{ID: "thr_eta_wait_2", ProjectID: prjID, CreatorID: members[7]})
	seedQueuedMessage(t, st, tWait2, members[7], "wait 2", fc.UnixMilli())
	_, _ = sched.Offer(ctx, relay.OfferRequest{ThreadID: tWait2})

	wantETA := fc.Now().UTC().Add(15 * time.Second).UnixMilli()
	var gotETA *int64
	for _, ev := range readThreadEvents(t, st, tWait2) {
		if tw := ev.GetTurnWaiting(); tw != nil && tw.GetDetail() != nil {
			gotETA = tw.GetDetail().EtaAt
		}
	}
	if gotETA == nil {
		t.Fatalf("expected non-nil eta_at once >= 3 duration samples exist")
	}
	if *gotETA != wantETA {
		t.Fatalf("eta_at = %d, want %d (diff %dms)", *gotETA, wantETA, *gotETA-wantETA)
	}

	for _, tid := range runningThreads {
		hermesFake.TurnForThread(tid).Complete("done")
	}
}

// TestRelayIntegrationAndReducersReduceThreadCompatibility verifies end-to-end integration of:
//   - real *relay.Service plugged directly into *turns.Scheduler (zero glue!)
//   - real *store.Store with OnCommit listener
//   - real *locks.Manager, *policy.Engine, *audit.Log, *metrics.Registry
//   - EVERY committed `thread:<id>` event decoded via `stream.DecodeCommittedEvent` and fed into
//     `reducers.ReduceThread`, asserting clean reduction with zero ignored/unknown/resync frames!
func TestRelayIntegrationAndReducersReduceThreadCompatibility(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	orgID, prjID, members := seedBasicWorkspace(t, st)
	fc := testkit.NewClock(testkit.DefaultClockStart)

	al, err := audit.Open(st, audit.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = al.Close() })

	polEng, err := policy.New(context.Background(), policy.Options{Store: st})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	lockMgr, err := locks.New(st, "boot_e2e", locks.Options{Clock: newAlignedLockClock(fc)})
	if err != nil {
		t.Fatalf("locks.New: %v", err)
	}
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_e2e", Profile: "lean"})
	turnsMetrics, err := turns.RegisterMetrics(reg)
	if err != nil {
		t.Fatalf("turns.RegisterMetrics: %v", err)
	}

	hermesFake := newFakeAdapter(adapters.KindHermes, true)
	sched := mustNewScheduler(t, turns.Config{
		Caps:         limits.For(limits.Lean, limits.DiskNormal),
		BootID:       "boot_e2e",
		DefaultOrgID: orgID,
	}, turns.Deps{
		Store:    st,
		Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
		Locks:    lockMgr,
		Policy:   polEng,
		Audit:    turns.AuditLogSink{Log: al},
		TxAudit:  turns.AuditLogSink{Log: al},
		Metrics:  turnsMetrics,
		Clock:    fc,
	})

	relaySvc, err := relay.New(context.Background(), relay.Config{Profile: limits.Lean}, relay.Deps{
		Store:  st,
		Policy: polEng,
		Turns:  sched,
		Audit:  al,
		Now:    fc.Now,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	sched.SetBatchClaimer(relaySvc)

	// Record every committed event via real store.OnCommit!
	var (
		evMu      sync.Mutex
		committed []store.CommittedEvent
	)
	st.OnCommit(func(evs []store.CommittedEvent) {
		evMu.Lock()
		committed = append(committed, evs...)
		evMu.Unlock()
	})

	// Create a code thread via SQLite (or relay) and send a prompt + steer via relay.Service!
	tid := seedThread(t, st, threadSeedOpts{
		ID: "thr_e2e_1", ProjectID: prjID, CreatorID: members[0],
		RepositoryID: "rep_e2e", Branch: "feat/e2e",
	})
	topic := "thread:" + tid

	aliceCtx := identity.WithSession(ctx, identity.Session{MemberID: members[0], DeviceID: "dev_1"})
	bobCtx := identity.WithSession(ctx, identity.Session{MemberID: members[1], DeviceID: "dev_2"})

	sendResp, err := relaySvc.SendMessage(aliceCtx, &v1.SendMessageRequest{
		Thread:      tid,
		ClientMsgId: "cmsg_e2e_1",
		Text:        "Implement /healthz endpoint",
		Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
	})
	if err != nil {
		t.Fatalf("relay.SendMessage: %v", err)
	}
	if sendResp.GetQueuePosition() != 0 {
		t.Fatalf("expected immediate turn start (queue_position=0), got %d", sendResp.GetQueuePosition())
	}

	waitForCondition(t, 2*time.Second, "turn started on adapter", func() bool {
		return hermesFake.TurnForThread(tid) != nil
	})
	ft := hermesFake.TurnForThread(tid)

	// Steer mid-turn by Bob through real relay.Service!
	if _, err := relaySvc.SendMessage(bobCtx, &v1.SendMessageRequest{
		Thread:      tid,
		ClientMsgId: "cmsg_e2e_steer",
		Text:        "Include JSON status field too",
		Mode:        v1.MessageMode_MESSAGE_MODE_STEER,
	}); err != nil {
		t.Fatalf("relay.SendMessage (STEER): %v", err)
	}

	// Stream deltas, tool call, usage, and completion!
	ft.Send(adapters.AdapterEvent{
		Kind:    "agent.text.delta",
		Payload: &v1.AgentText{TurnId: ft.turnID, ItemId: "txt_1", Text: "Added "},
	})
	ft.Send(adapters.AdapterEvent{
		Kind:    "agent.text.delta",
		Payload: &v1.AgentText{TurnId: ft.turnID, ItemId: "txt_1", Text: "/healthz with JSON status."},
	})
	ft.Send(adapters.AdapterEvent{
		Kind:  "agent.usage",
		Usage: &adapters.Usage{TokensIn: 1200, TokensOut: 300, CostMicro: 450},
	})
	ft.Send(adapters.AdapterEvent{
		Kind: "turn.ended",
		Payload: &v1.TurnPayload{
			Turn: &v1.Turn{Id: ft.turnID, State: v1.TurnState_TURN_STATE_COMPLETED},
		},
		Outcome: &adapters.TurnOutcome{State: "completed"},
	})
	ft.Close()

	waitForCondition(t, 2*time.Second, "turn ended and lock released", func() bool {
		evMu.Lock()
		defer evMu.Unlock()
		for _, ce := range committed {
			if ce.Topic == topic && ce.Type == "lock.released" {
				return true
			}
		}
		return false
	})

	// Feed initial snapshot + EVERY committed event for thread:<id> into reducers.ReduceThread!
	state := reducers.NewThreadState(topic)
	state = reducers.ReduceThread(state, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: topic,
				Seq:   0,
				State: &v1.Snapshot_Thread{
					Thread: &v1.ThreadSnapshot{
						Thread: &v1.Thread{
							Id:           tid,
							ProjectId:    prjID,
							Visibility:   v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
							CreatorId:    members[0],
							Status:       v1.ThreadStatus_THREAD_STATUS_IDLE,
							RepositoryId: "rep_e2e",
							Branch:       "feat/e2e",
						},
					},
				},
			},
		},
	})

	evMu.Lock()
	var threadEvs []store.CommittedEvent
	for _, ce := range committed {
		if ce.Topic == topic {
			threadEvs = append(threadEvs, ce)
		}
	}
	evMu.Unlock()

	if len(threadEvs) < 7 {
		t.Fatalf("expected >= 7 committed thread events, got %d", len(threadEvs))
	}

	var seenTypes []string
	for _, ce := range threadEvs {
		decoded := stream.DecodeCommittedEvent(topic, ce)
		seenTypes = append(seenTypes, decoded.GetType())
		state = reducers.ReduceThread(state, &v1.ServerFrame{
			Frame: &v1.ServerFrame_Event{Event: decoded},
		})
		if state.LastOutcome != reducers.OutcomeApplied {
			t.Fatalf("ReduceThread failed on seq=%d type=%q: outcome=%s needs_resync=%v",
				ce.Seq, ce.Type, state.LastOutcome, state.NeedsResync)
		}
	}

	if state.RunningTurn != nil {
		t.Fatalf("expected RunningTurn == nil after completion, got %+v", state.RunningTurn)
	}
	if state.LastTurn == nil || state.LastTurn.State != v1.TurnState_TURN_STATE_COMPLETED.String() {
		t.Fatalf("expected LastTurn COMPLETED, got %+v", state.LastTurn)
	}
	if state.LastTurn.TokensIn != 1200 || state.LastTurn.TokensOut != 300 || state.LastTurn.CostMicro != 450 {
		t.Fatalf("unexpected LastTurn usage: %+v", state.LastTurn)
	}
	if len(state.Locks) != 0 {
		t.Fatalf("expected all locks released in reduced state, got %+v", state.Locks)
	}
	if state.Thread.Status != v1.ThreadStatus_THREAD_STATUS_IDLE.String() {
		t.Fatalf("expected final thread status IDLE, got %s", state.Thread.Status)
	}
	if len(state.Queued) != 0 {
		t.Fatalf("expected empty queue, got %d", len(state.Queued))
	}
	// Verify agent final message was compacted and stored!
	foundAgentMsg := false
	for _, m := range state.Messages {
		if m.Kind == v1.MessageKind_MESSAGE_KIND_AGENT.String() && m.Text == "Added /healthz with JSON status." {
			foundAgentMsg = true
		}
	}
	if !foundAgentMsg {
		t.Fatalf("expected compacted agent.text.final message in reduced ThreadState; events=%v", seenTypes)
	}

	// Verify StopAllFor (V6-3 deactivation) stops running turns cleanly.
	tid2 := seedThread(t, st, threadSeedOpts{ID: "thr_e2e_deact", ProjectID: prjID, CreatorID: members[0]})
	seedQueuedMessage(t, st, tid2, members[0], "turn before deactivation", fc.UnixMilli())
	if res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid2}); err != nil || !res.Started {
		t.Fatalf("Offer deact thread: res=%+v err=%v", res, err)
	}
	waitForCondition(t, 2*time.Second, "deact turn started", func() bool { return hermesFake.TurnForThread(tid2) != nil })
	stoppedN, err := sched.StopAllFor(ctx, members[0], turns.EndReasonMemberDeactivated)
	if err != nil || stoppedN != 1 {
		t.Fatalf("StopAllFor = (%d, %v), want (1, nil)", stoppedN, err)
	}
	waitForCondition(t, 2*time.Second, "deact turn stopped", func() bool { return sched.Stats().Pools.AgentTurnsUsed == 0 })
	var deactEnd *v1.Turn
	for _, ev := range readThreadEvents(t, st, tid2) {
		if te := ev.GetTurnEnded(); te != nil {
			deactEnd = te.GetTurn()
		}
	}
	if deactEnd == nil || deactEnd.GetState() != v1.TurnState_TURN_STATE_STOPPED || deactEnd.GetEndReason() != turns.EndReasonMemberDeactivated {
		t.Fatalf("expected STOPPED/member_deactivated, got %+v", deactEnd)
	}
}

// TestPropertySimulationAllProfiles stress-tests concurrency invariants under -race across all
// three hub profiles (`lean`, `standard`, `plus`):
//   - <= 1 live turn per thread at all times
//   - pool usage NEVER exceeds `limits.Caps`
//   - all offered turns & reporter runs eventually complete cleanly and pools drain to 0.
func TestPropertySimulationAllProfiles(t *testing.T) {
	ctx := context.Background()
	for _, prof := range []limits.Name{limits.Lean, limits.Standard, limits.Plus} {
		t.Run(string(prof), func(t *testing.T) {
			st := openTestStore(t)
			orgID, prjID, members := seedBasicWorkspace(t, st)
			caps := limits.For(prof, limits.DiskNormal)

			hermesFake := newFakeAdapter(adapters.KindHermes, true)
			hermesFake.onStart = func(ft *fakeTurnHandle) {
				time.Sleep(5 * time.Millisecond)
				ft.Complete("ok")
			}

			sched := mustNewScheduler(t, turns.Config{
				Caps:         caps,
				BootID:       "boot_prop_" + string(prof),
				DefaultOrgID: orgID,
			}, turns.Deps{
				Store:    st,
				Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
			})

			// Create 18 threads across 10 members and offer concurrently alongside 3 reporter runs.
			const numThreads = 18
			threads := make([]string, numThreads)
			for i := 0; i < numThreads; i++ {
				m := members[i%len(members)]
				tid := seedThread(t, st, threadSeedOpts{
					ID:        fmt.Sprintf("thr_%s_%02d", prof, i),
					ProjectID: prjID,
					CreatorID: m,
				})
				threads[i] = tid
				seedQueuedMessage(t, st, tid, m, fmt.Sprintf("prompt %d", i), time.Now().UTC().UnixMilli()+int64(i))
			}

			var wg sync.WaitGroup
			repHandles := make([]turns.RunHandle, 3)
			var repMu sync.Mutex

			for i := 0; i < numThreads; i++ {
				wg.Add(1)
				go func(tid string) {
					defer wg.Done()
					if _, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tid}); err != nil {
						t.Errorf("Offer %s: %v", tid, err)
					}
					p := sched.Stats().Pools
					if p.AgentTurnsUsed > caps.AgentTurnsTotal() {
						t.Errorf("AgentTurnsUsed %d > cap %d", p.AgentTurnsUsed, caps.AgentTurnsTotal())
					}
					if p.HermesRunsUsed > caps.HermesRuns() {
						t.Errorf("HermesRunsUsed %d > cap %d", p.HermesRunsUsed, caps.HermesRuns())
					}
					if p.ReporterRunsUsed > caps.ReporterRuns() {
						t.Errorf("ReporterRunsUsed %d > cap %d", p.ReporterRunsUsed, caps.ReporterRuns())
					}
				}(threads[i])
			}
			for r := 0; r < 3; r++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					h, err := sched.StartRun(ctx, turns.RunRequest{
						Kind:        turns.RunKindReporter,
						RefID:       fmt.Sprintf("rpt_%d", idx),
						ProjectID:   prjID,
						OrgID:       orgID,
						InitiatorID: "system",
						Prompt:      "report",
					})
					if err != nil {
						t.Errorf("StartRun %d: %v", idx, err)
						return
					}
					repMu.Lock()
					repHandles[idx] = h
					repMu.Unlock()
				}(r)
			}
			wg.Wait()

			// Wait for all 3 reporters to finish.
			for _, h := range repHandles {
				select {
				case out := <-h.Done:
					if out.State != turns.StateCompleted {
						t.Fatalf("reporter %s ended %s (%s)", h.RunID, out.State, out.EndReason)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("timed out waiting for reporter %s", h.RunID)
				}
			}

			// Wait for all 18 threads to complete and pools to drain to 0.
			waitForCondition(t, 10*time.Second, "all property simulation turns drain to 0", func() bool {
				stats := sched.Stats()
				return stats.Pools.AgentTurnsUsed == 0 &&
					stats.Pools.HermesRunsUsed == 0 &&
					stats.Pools.ReporterRunsUsed == 0 &&
					len(stats.Waiting) == 0
			})

			// Verify adapter peak concurrency never exceeded HermesRuns cap!
			if peak := int(hermesFake.peakActive.Load()); peak > caps.HermesRuns() {
				t.Fatalf("profile %s: peak concurrent Hermes runs %d exceeded cap %d", prof, peak, caps.HermesRuns())
			}

			// Verify every thread completed its turn cleanly.
			for _, tid := range threads {
				var completed int
				for _, ev := range readThreadEvents(t, st, tid) {
					if te := ev.GetTurnEnded(); te != nil && te.GetTurn().GetState() == v1.TurnState_TURN_STATE_COMPLETED {
						completed++
					}
				}
				if completed != 1 {
					t.Fatalf("thread %s completed %d turns, want 1", tid, completed)
				}
			}
		})
	}
}

type fakeHermesWindowCtrl struct {
	mu     sync.Mutex
	states []bool
}

func (f *fakeHermesWindowCtrl) SetExclusiveWindow(_ context.Context, active bool) int {
	f.mu.Lock()
	f.states = append(f.states, active)
	f.mu.Unlock()
	return 0
}

func (f *fakeHermesWindowCtrl) States() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]bool, len(f.states))
	copy(out, f.states)
	return out
}

// TestResumeContinueRestartAndStopTurnWithBuildCancel exercises full relay.Service -> turns.Scheduler
// StopTurn (cancelling pending build jobs + revoking token + releasing lock) and interrupted-thread
// Continue (preserving executor_session + injecting note without sender identity) & Restart (clearing
// executor_session).
func TestResumeContinueRestartAndStopTurnWithBuildCancel(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	orgID, prjID, members := seedBasicWorkspace(t, st)
	fc := testkit.NewClock(testkit.DefaultClockStart)

	al, err := audit.Open(st, audit.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = al.Close() })

	polEng, err := policy.New(context.Background(), policy.Options{Store: st})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	bq := newFakeBuildQueue()
	hermesFake := newFakeAdapter(adapters.KindHermes, true)

	sched := mustNewScheduler(t, turns.Config{
		Caps:         limits.For(limits.Lean, limits.DiskNormal),
		BootID:       "boot_res",
		DefaultOrgID: orgID,
	}, turns.Deps{
		Store:      st,
		Adapters:   turns.AdapterMap{adapters.KindHermes: hermesFake},
		BuildQueue: bq,
		Policy:     polEng,
		Audit:      turns.AuditLogSink{Log: al},
		TxAudit:    turns.AuditLogSink{Log: al},
		Clock:      fc,
	})

	relaySvc, err := relay.New(context.Background(), relay.Config{Profile: limits.Lean}, relay.Deps{
		Store:  st,
		Policy: polEng,
		Turns:  sched,
		Audit:  al,
		Now:    fc.Now,
	})
	if err != nil {
		t.Fatalf("relay.New: %v", err)
	}
	sched.SetBatchClaimer(relaySvc)

	aliceCtx := identity.WithSession(ctx, identity.Session{MemberID: members[0], DeviceID: "dev_1"})

	// 1. StopTurn via relay.Service: cancels build jobs, revokes MCP token, emits STOPPED/user_stop!
	tidStop := seedThread(t, st, threadSeedOpts{ID: "thr_stop_1", ProjectID: prjID, CreatorID: members[0]})
	if _, err := relaySvc.SendMessage(aliceCtx, &v1.SendMessageRequest{
		Thread:      tidStop,
		ClientMsgId: "cmsg_stop_1",
		Text:        "Run heavy analysis",
		Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
	}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	waitForCondition(t, 2*time.Second, "stop target turn running", func() bool {
		return hermesFake.TurnForThread(tidStop) != nil
	})
	ftStop := hermesFake.TurnForThread(tidStop)
	bq.SetPending(ftStop.turnID, 2)

	if _, err := relaySvc.StopTurn(aliceCtx, &v1.StopTurnRequest{
		ThreadId: tidStop,
		TurnId:   ftStop.turnID,
	}); err != nil {
		t.Fatalf("relay.StopTurn: %v", err)
	}

	waitForCondition(t, 2*time.Second, "stopped turn drains", func() bool {
		return sched.Stats().Pools.AgentTurnsUsed == 0
	})
	if !ftStop.WasInterrupted() {
		t.Fatalf("expected adapter Interrupt on StopTurn")
	}
	if _, err := sched.VerifyTurnToken(ctx, ftStop.input.MCPToken.Value()); !errors.Is(err, turns.ErrTokenRevoked) {
		t.Fatalf("expected MCP token revoked on StopTurn, got %v", err)
	}
	bq.mu.Lock()
	cancelledTurnIDs := append([]string(nil), bq.cancelled...)
	bq.mu.Unlock()
	if len(cancelledTurnIDs) == 0 || cancelledTurnIDs[0] != ftStop.turnID {
		t.Fatalf("expected BuildQueue.CancelTurnJobs(%s), got %v", ftStop.turnID, cancelledTurnIDs)
	}
	var stoppedTurn *v1.Turn
	for _, ev := range readThreadEvents(t, st, tidStop) {
		if te := ev.GetTurnEnded(); te != nil {
			stoppedTurn = te.GetTurn()
		}
	}
	if stoppedTurn == nil || stoppedTurn.GetState() != v1.TurnState_TURN_STATE_STOPPED || stoppedTurn.GetEndReason() != turns.EndReasonStoppedByUser {
		t.Fatalf("expected STOPPED/user_stop, got %+v", stoppedTurn)
	}

	// 2. Continue via relay.Continue: preserves executor_session and passes resume note without sender identity!
	tidCont := seedThread(t, st, threadSeedOpts{
		ID: "thr_cont_1", ProjectID: prjID, CreatorID: members[0], Status: "interrupted",
	})
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE thread SET executor_session = 'sess_prev_123' WHERE id = ?`, tidCont)
		return err
	}); err != nil {
		t.Fatalf("seed executor_session: %v", err)
	}
	seedQueuedMessage(t, st, tidCont, members[0], "finish remaining step", fc.UnixMilli())

	note := "Double-check migration checksum"
	contResp, err := relaySvc.Continue(aliceCtx, &v1.ContinueRequest{
		Thread: tidCont,
		Note:   &note,
	})
	if err != nil {
		t.Fatalf("relay.Continue: %v", err)
	}
	if contResp.GetTurnId() == "" {
		t.Fatalf("expected non-empty turn_id from Continue")
	}
	waitForCondition(t, 2*time.Second, "continued turn started", func() bool {
		return hermesFake.TurnForThread(tidCont) != nil
	})
	ftCont := hermesFake.TurnForThread(tidCont)
	if ftCont.spec.ExistingSessionID != "sess_prev_123" {
		t.Fatalf("Continue must preserve ExistingSessionID 'sess_prev_123', got %q", ftCont.spec.ExistingSessionID)
	}
	if !strings.Contains(ftCont.input.SystemContext, note) {
		t.Fatalf("Continue SystemContext %q missing resume note %q", ftCont.input.SystemContext, note)
	}
	if strings.Contains(ftCont.input.SystemContext, members[0]) {
		t.Fatalf("Continue SystemContext leaked sender identity: %q", ftCont.input.SystemContext)
	}
	ftCont.Complete("Continued cleanly.")
	waitForCondition(t, 2*time.Second, "continued turn completes", func() bool {
		return sched.Stats().Pools.AgentTurnsUsed == 0
	})

	// 3. Restart via relay.Restart: clears executor_session and starts a fresh session!
	tidRestart := seedThread(t, st, threadSeedOpts{
		ID: "thr_restart_1", ProjectID: prjID, CreatorID: members[0], Status: "interrupted",
	})
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE thread SET executor_session = 'sess_stale_999' WHERE id = ?`, tidRestart)
		return err
	}); err != nil {
		t.Fatalf("seed executor_session: %v", err)
	}
	seedQueuedMessage(t, st, tidRestart, members[0], "start fresh", fc.UnixMilli())

	if _, err := relaySvc.Restart(aliceCtx, &v1.RestartRequest{Thread: tidRestart}); err != nil {
		t.Fatalf("relay.Restart: %v", err)
	}
	waitForCondition(t, 2*time.Second, "restarted turn started", func() bool {
		return hermesFake.TurnForThread(tidRestart) != nil
	})
	ftRestart := hermesFake.TurnForThread(tidRestart)
	if ftRestart.spec.ExistingSessionID != "" {
		t.Fatalf("Restart must clear ExistingSessionID, got %q", ftRestart.spec.ExistingSessionID)
	}
	ftRestart.Complete("Fresh start done.")
	waitForCondition(t, 2*time.Second, "restarted turn completes", func() bool {
		return sched.Stats().Pools.AgentTurnsUsed == 0
	})
}

// TestManualExclusiveWindowKillSwitchAndLoweredOverrides verifies:
//   - EnterExclusiveWindow(Manual=true, StartedByName="Alice", Start="23:15", End="03:45") notifies
//     HermesWindowController, reports WindowDrained()=false until coding turns finish (even if chat
//     turns keep running), emits started_by_name + turn.wait.heavyWindowManual, and never hardcodes 01:00/05:00.
//   - SetKillSwitch stops running automation runs with `kill_switch` & revokes their tokens while
//     leaving member turns untouched; clearing resumes queued automation runs.
//   - limits.ApplyOverrides lowering caps.agent_turns_total (e.g. 6 -> 3) is strictly honored.
func TestManualExclusiveWindowKillSwitchAndLoweredOverrides(t *testing.T) {
	ctx := context.Background()

	t.Run("manual_exclusive_window_drain_and_hermes_controller", func(t *testing.T) {
		st := openTestStore(t)
		orgID, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(time.Date(2026, 6, 10, 23, 20, 0, 0, time.UTC))

		hermesFake := newFakeAdapter(adapters.KindHermes, true)
		claudeFake := newFakeAdapter(adapters.KindClaudeCode, true)
		winCtrl := &fakeHermesWindowCtrl{}

		sched := mustNewScheduler(t, turns.Config{
			Caps:         limits.For(limits.Standard, limits.DiskNormal),
			BootID:       "boot_manwin",
			DefaultOrgID: orgID,
			Location:     time.UTC,
		}, turns.Deps{
			Store:        st,
			Adapters:     turns.AdapterMap{adapters.KindHermes: hermesFake, adapters.KindClaudeCode: claudeFake},
			HermesWindow: winCtrl,
			Clock:        fc,
		})

		codeRunning := seedThread(t, st, threadSeedOpts{
			ID: "thr_mw_code1", ProjectID: prjID, CreatorID: members[0], BackendOverride: adapters.KindClaudeCode,
		})
		codeQueued := seedThread(t, st, threadSeedOpts{
			ID: "thr_mw_code2", ProjectID: prjID, CreatorID: members[1], BackendOverride: adapters.KindClaudeCode,
		})
		chatRunning := seedThread(t, st, threadSeedOpts{
			ID: "thr_mw_chat", ProjectID: prjID, CreatorID: members[2], BackendOverride: adapters.KindHermes,
		})
		seedQueuedMessage(t, st, codeRunning, members[0], "running coding turn", fc.UnixMilli())
		seedQueuedMessage(t, st, chatRunning, members[2], "chat question", fc.UnixMilli())

		if _, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: codeRunning}); err != nil {
			t.Fatalf("Offer codeRunning: %v", err)
		}
		if _, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: chatRunning}); err != nil {
			t.Fatalf("Offer chatRunning: %v", err)
		}
		waitForCondition(t, 2*time.Second, "code and chat running", func() bool {
			return claudeFake.TurnForThread(codeRunning) != nil && hermesFake.TurnForThread(chatRunning) != nil
		})

		startedAtMs := fc.UnixMilli()
		sched.EnterExclusiveWindow(ctx, turns.WindowInfo{
			Start:         "23:15",
			End:           "03:45",
			Manual:        true,
			StartedByName: "Alice",
			StartedAt:     &startedAtMs,
		})
		if states := winCtrl.States(); len(states) != 1 || !states[0] {
			t.Fatalf("expected HermesWindowController.SetExclusiveWindow(true), got %v", states)
		}
		if sched.WindowDrained() {
			t.Fatalf("expected WindowDrained()=false while coding turn is still running")
		}

		// New coding turn MUST wait with manual attribution and configured window timestamps.
		seedQueuedMessage(t, st, codeQueued, members[1], "new coding turn", fc.UnixMilli())
		res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: codeQueued})
		if err != nil || res.Started || res.WaitingReason != turns.WaitReasonExclusiveWindow {
			t.Fatalf("expected codeQueued waiting exclusive_window, got res=%+v err=%v", res, err)
		}
		var detail *v1.TurnWaitingDetail
		for _, ev := range readThreadEvents(t, st, codeQueued) {
			if tw := ev.GetTurnWaiting(); tw != nil {
				detail = tw.GetDetail()
			}
		}
		if detail == nil {
			t.Fatalf("missing TurnWaitingDetail on manual exclusive window")
		}
		if detail.GetStartedByName() != "Alice" {
			t.Fatalf("expected started_by_name='Alice', got %q", detail.GetStartedByName())
		}
		if detail.GetActionKey() != turns.ActionKeyHeavyWindowManual {
			t.Fatalf("expected action_key=%q, got %q", turns.ActionKeyHeavyWindowManual, detail.GetActionKey())
		}
		wantEnd := time.Date(2026, 6, 11, 3, 45, 0, 0, time.UTC).UnixMilli()
		if detail.GetWindowEndAt() != wantEnd {
			t.Fatalf("window_end_at=%d, want %d (03:45 UTC)", detail.GetWindowEndAt(), wantEnd)
		}

		// Finish running coding turn while chat turn is STILL running -> WindowDrained() MUST become true!
		claudeFake.TurnForThread(codeRunning).Complete("Coding done before window open.")
		waitForCondition(t, 2*time.Second, "window drained while chat keeps running", func() bool {
			return sched.WindowDrained()
		})
		if sched.Stats().Pools.HermesRunsUsed != 1 {
			t.Fatalf("chat turn should still be running when window drains")
		}

		// Leave window -> HermesWindowController notified and queued coding turn starts immediately!
		sched.LeaveExclusiveWindow(ctx)
		if states := winCtrl.States(); len(states) != 2 || states[1] {
			t.Fatalf("expected HermesWindowController.SetExclusiveWindow(false), got %v", states)
		}
		waitForCondition(t, 2*time.Second, "codeQueued starts after LeaveExclusiveWindow", func() bool {
			return claudeFake.TurnForThread(codeQueued) != nil
		})
		claudeFake.TurnForThread(codeQueued).Complete("Queued coding done.")
		hermesFake.TurnForThread(chatRunning).Complete("Chat done.")
		waitForCondition(t, 2*time.Second, "all turns finish", func() bool {
			return sched.Stats().Pools.AgentTurnsUsed == 0
		})
	})

	t.Run("kill_switch_stops_automation_only_and_resumes_when_cleared", func(t *testing.T) {
		st := openTestStore(t)
		orgID, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		hermesFake := newFakeAdapter(adapters.KindHermes, true)

		sched := mustNewScheduler(t, turns.Config{
			Caps:         limits.For(limits.Lean, limits.DiskNormal),
			BootID:       "boot_ks",
			DefaultOrgID: orgID,
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
			Clock:    fc,
		})

		// Start 1 member turn + 1 automation run.
		memTID := seedThread(t, st, threadSeedOpts{ID: "thr_ks_mem", ProjectID: prjID, CreatorID: members[0]})
		seedQueuedMessage(t, st, memTID, members[0], "member work", fc.UnixMilli())
		if _, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: memTID}); err != nil {
			t.Fatalf("Offer member: %v", err)
		}
		auto1, err := sched.StartRun(ctx, turns.RunRequest{
			Kind: turns.RunKindAutomation, RefID: "rule_1", ProjectID: prjID, OrgID: orgID,
			InitiatorID: "system", Prompt: "automated check 1",
		})
		if err != nil || !auto1.Started {
			t.Fatalf("StartRun auto1: h=%+v err=%v", auto1, err)
		}
		waitForCondition(t, 2*time.Second, "member and auto1 running", func() bool {
			return hermesFake.TurnForThread(memTID) != nil && hermesFake.TurnForThread(auto1.RunID) != nil
		})
		auto1Handle := hermesFake.TurnForThread(auto1.RunID)
		auto1Token := auto1Handle.input.MCPToken.Value()

		// Activate global kill switch -> stops auto1 immediately, revokes its token, leaves member running!
		stopped := sched.SetKillSwitch(ctx, "all", true)
		if stopped != 1 {
			t.Fatalf("expected SetKillSwitch to stop 1 automation run, got %d", stopped)
		}
		select {
		case out := <-auto1.Done:
			if out.State != turns.StateStopped || out.EndReason != turns.EndReasonKillSwitch {
				t.Fatalf("expected auto1 STOPPED/kill_switch, got %+v", out)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for auto1 to stop on kill_switch")
		}
		if _, err := sched.VerifyTurnToken(ctx, auto1Token); !errors.Is(err, turns.ErrTokenRevoked) {
			t.Fatalf("expected auto1 token revoked by kill switch, got %v", err)
		}
		if hermesFake.TurnForThread(memTID).WasInterrupted() {
			t.Fatalf("kill switch MUST NOT interrupt member turn")
		}

		// New automation run while kill switch is active -> waits with kill_switch.
		auto2, err := sched.StartRun(ctx, turns.RunRequest{
			Kind: turns.RunKindAutomation, RefID: "rule_2", ProjectID: prjID, OrgID: orgID,
			InitiatorID: "system", Prompt: "automated check 2",
		})
		if err != nil || auto2.Started || auto2.WaitingReason != turns.WaitReasonKillSwitch {
			t.Fatalf("expected auto2 waiting with kill_switch, got h=%+v err=%v", auto2, err)
		}

		// Clear kill switch -> auto2 starts automatically!
		sched.SetKillSwitch(ctx, "all", false)
		waitForCondition(t, 2*time.Second, "auto2 starts after kill switch cleared", func() bool {
			return hermesFake.TurnForThread(auto2.RunID) != nil
		})
		hermesFake.TurnForThread(auto2.RunID).Complete("Auto 2 done.")
		hermesFake.TurnForThread(memTID).Complete("Member done.")
		waitForCondition(t, 2*time.Second, "all drained", func() bool {
			return sched.Stats().Pools.AgentTurnsUsed == 0
		})
	})

	t.Run("lowered_cap_override_strictly_enforced", func(t *testing.T) {
		st := openTestStore(t)
		_, prjID, members := seedBasicWorkspace(t, st)
		fc := testkit.NewClock(testkit.DefaultClockStart)
		hermesFake := newFakeAdapter(adapters.KindHermes, true)

		loweredCaps, refused, err := limits.ApplyOverrides(
			limits.For(limits.Lean, limits.DiskNormal),
			map[string]string{"caps.agent_turns_total": "3"},
		)
		if err != nil || len(refused) != 0 || loweredCaps.AgentTurnsTotal() != 3 {
			t.Fatalf("ApplyOverrides: caps=%d refused=%v err=%v", loweredCaps.AgentTurnsTotal(), refused, err)
		}

		sched := mustNewScheduler(t, turns.Config{
			Caps:   loweredCaps,
			BootID: "boot_ovr",
		}, turns.Deps{
			Store:    st,
			Adapters: turns.AdapterMap{adapters.KindHermes: hermesFake},
			Clock:    fc,
		})

		tids := make([]string, 4)
		for i := range 4 {
			tids[i] = seedThread(t, st, threadSeedOpts{
				ID: fmt.Sprintf("thr_ovr_%d", i), ProjectID: prjID, CreatorID: members[i%len(members)],
			})
			seedQueuedMessage(t, st, tids[i], members[i%len(members)], fmt.Sprintf("task %d", i), fc.UnixMilli()+int64(i))
			res, err := sched.Offer(ctx, relay.OfferRequest{ThreadID: tids[i]})
			if err != nil {
				t.Fatalf("Offer %d: %v", i, err)
			}
			if i < 3 && !res.Started {
				t.Fatalf("turn %d should start under lowered cap 3", i)
			}
			if i == 3 && (res.Started || res.WaitingReason != turns.WaitReasonAgentSlot) {
				t.Fatalf("4th turn should wait with agent_slot under lowered cap 3, got %+v", res)
			}
		}

		for i := range 3 {
			waitForCondition(t, 2*time.Second, "turn started", func() bool { return hermesFake.TurnForThread(tids[i]) != nil })
		}
		hermesFake.TurnForThread(tids[0]).Complete("Done 0.")
		waitForCondition(t, 2*time.Second, "4th turn starts when 1st finishes", func() bool {
			return hermesFake.TurnForThread(tids[3]) != nil
		})
		for _, i := range []int{1, 2, 3} {
			hermesFake.TurnForThread(tids[i]).Complete("Done.")
		}
		waitForCondition(t, 2*time.Second, "all drained", func() bool {
			return sched.Stats().Pools.AgentTurnsUsed == 0
		})
	})
}
