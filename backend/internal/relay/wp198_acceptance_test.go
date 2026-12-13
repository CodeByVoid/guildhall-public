package relay_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// simulatedTurnScheduler models a real turn scheduler with one active turn per thread:
// while busy, Offer leaves messages queued; when CompleteActiveTurn runs, CompleteTurnAndOfferNext
// offers the next head message/batch and the scheduler claims it via ClaimQueuedBatchTx.
type simulatedTurnScheduler struct {
	mu      sync.Mutex
	svc     *relay.Service
	busy    map[string]string // threadID -> active turnID
	started []relay.TurnBatch
	nextSeq int
}

func newSimulatedTurnScheduler() *simulatedTurnScheduler {
	return &simulatedTurnScheduler{
		busy: make(map[string]string),
	}
}

func (s *simulatedTurnScheduler) Offer(ctx context.Context, req relay.OfferRequest) (relay.OfferResult, error) {
	s.mu.Lock()
	if active, ok := s.busy[req.ThreadID]; ok && active != "" {
		s.mu.Unlock()
		return relay.OfferResult{Started: false, WaitingReason: "thread_busy"}, nil
	}
	s.nextSeq++
	turnID := fmt.Sprintf("trn_wp198_%03d", s.nextSeq)
	s.busy[req.ThreadID] = turnID
	svc := s.svc
	s.mu.Unlock()

	batch, claimed, err := svc.ClaimQueuedBatchTx(ctx, req.ThreadID, turnID)
	if err != nil || !claimed {
		s.mu.Lock()
		delete(s.busy, req.ThreadID)
		s.mu.Unlock()
		return relay.OfferResult{Started: false}, err
	}
	s.mu.Lock()
	s.started = append(s.started, batch)
	s.mu.Unlock()
	return relay.OfferResult{Started: true, TurnID: turnID}, nil
}

func (s *simulatedTurnScheduler) Steer(context.Context, string, relay.SteerMessage) error {
	return relay.ErrSteerUnsupported
}

func (s *simulatedTurnScheduler) Stop(context.Context, string, string, string) error { return nil }

func (s *simulatedTurnScheduler) Resume(context.Context, string, relay.ResumeMode, string, string) (string, error) {
	return "", nil
}

func (s *simulatedTurnScheduler) CompleteActiveTurn(ctx context.Context, threadID string) (relay.OfferResult, error) {
	s.mu.Lock()
	turnID := s.busy[threadID]
	delete(s.busy, threadID)
	svc := s.svc
	s.mu.Unlock()
	if turnID == "" {
		return relay.OfferResult{}, nil
	}
	return svc.CompleteTurnAndOfferNext(ctx, threadID, turnID)
}

func (s *simulatedTurnScheduler) SetBusy(threadID, turnID string) {
	s.mu.Lock()
	s.busy[threadID] = turnID
	s.mu.Unlock()
}

func (s *simulatedTurnScheduler) StartedBatches() []relay.TurnBatch {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]relay.TurnBatch, len(s.started))
	copy(out, s.started)
	return out
}

func (s *simulatedTurnScheduler) ResetStarted() {
	s.mu.Lock()
	s.started = nil
	s.mu.Unlock()
}

// policyAuditAdapter bridges *audit.Log onto policy.TxAuditSink for WP-198 end-to-end audit verification.
type wp198PolicyAuditAdapter struct {
	log *audit.Log
}

func (a wp198PolicyAuditAdapter) Record(ctx context.Context, ev policy.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

func (a wp198PolicyAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev policy.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   ev.Actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

// TestWP198_MergeQueuedMessagesAcceptance verifies all four WP-198 acceptance criteria (a)–(d):
//   - (a) Policy OFF (default): 3 queued messages from one sender start 3 separate turns.
//   - (b) Policy ON: queued messages [A1, A2, B1, A3] start turns [A1+A2], [B1], [A3] in order
//     while the timeline keeps 4 separate messages with distinct seq values.
//   - (c) EditQueuedMessage & WithdrawQueuedMessage work individually until the merged turn starts;
//     withdrawing A2 leaves [A1] with edited text.
//   - (d) Toggling `turn.queue.merge_same_sender` writes `policy.updated` audit entries with old &
//     new values and passes `audit.Verify`.
func TestWP198_MergeQueuedMessagesAcceptance(t *testing.T) {
	sched := newSimulatedTurnScheduler()
	env := newTestEnv(t)

	// Re-wire policy.Engine with real hash-chained audit.Log so policy.updated writes into SQLite audit table!
	polEng, err := policy.New(env.ctx, policy.Options{
		Store: env.store,
		Audit: wp198PolicyAuditAdapter{log: env.audit},
		Now:   env.now,
	})
	if err != nil {
		t.Fatalf("new audited policy engine: %v", err)
	}
	svc, err := relay.New(env.ctx, relay.Config{}, relay.Deps{
		Store:  env.store,
		Policy: polEng,
		Turns:  sched,
		Audit:  env.audit,
		Now:    env.now,
	})
	if err != nil {
		t.Fatalf("new relay service: %v", err)
	}
	sched.svc = svc

	// Verify default hub policy is OFF (Q16 / R49).
	if st := svc.GetMergeSameSenderPolicy(env.ctx, ""); st.HubEnabled || st.Effective {
		t.Fatalf("default merge policy = %+v, want HubEnabled=false Effective=false", st)
	}

	// Non-admin member cannot toggle `turn.queue.merge_same_sender`.
	if _, err := svc.SetMergeSameSenderPolicy(env.ctx, memAlice, true, 0); err == nil {
		t.Fatalf("expected permission error when non-admin toggles merge_same_sender")
	}

	// Helper to send a queued message.
	send := func(threadID, member, cmid, text string) *v1.Message {
		t.Helper()
		resp, err := svc.SendMessage(ctxAs(member), &v1.SendMessageRequest{
			Thread:      threadID,
			ClientMsgId: cmid,
			Text:        text,
			Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
		})
		if err != nil {
			t.Fatalf("SendMessage(%s, %s): %v", member, cmid, err)
		}
		return resp.GetMessage()
	}

	// =========================================================================
	// (a) Policy OFF (default): 3 queued messages from Alice -> 3 separate turns
	// =========================================================================
	crA, err := svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA),
		Title:     "WP-198 Acceptance (a) Off",
	})
	if err != nil {
		t.Fatalf("CreateThread (a): %v", err)
	}
	thrA := crA.GetThread().GetId()

	// Hold an active running turn so the next 3 messages queue behind it.
	sched.SetBusy(thrA, "trn_initial_a")
	off1 := send(thrA, memAlice, "wp198_off_1", "first task")
	off2 := send(thrA, memAlice, "wp198_off_2", "second task")
	off3 := send(thrA, memAlice, "wp198_off_3", "third task")

	// Complete active turn, then each subsequent turn -> drains 3 separate single-message turns!
	for range 4 {
		if _, err := sched.CompleteActiveTurn(env.ctx, thrA); err != nil {
			t.Fatalf("CompleteActiveTurn (a): %v", err)
		}
	}
	batchesOff := sched.StartedBatches()
	if len(batchesOff) != 3 {
		t.Fatalf("policy OFF started %d turns, want 3: %+v", len(batchesOff), batchesOff)
	}
	wantOffIDs := []string{off1.GetId(), off2.GetId(), off3.GetId()}
	for i, b := range batchesOff {
		if len(b.Messages) != 1 || b.Messages[0].GetId() != wantOffIDs[i] {
			t.Fatalf("policy OFF turn %d = %+v, want single message %s", i+1, b.Messages, wantOffIDs[i])
		}
	}

	// =========================================================================
	// (d) Enable policy (`false -> true`) and verify `policy.updated` audit entry
	// =========================================================================
	updatedOn, err := svc.SetMergeSameSenderPolicy(env.ctx, memSuperAdmin, true, 0)
	if err != nil {
		t.Fatalf("SetMergeSameSenderPolicy(true): %v", err)
	}
	if updatedOn.Key != relay.PolicyKeyMergeSameSender || updatedOn.ValueJSON != "true" {
		t.Fatalf("updated policy state = %+v, want true", updatedOn)
	}
	if st := svc.GetMergeSameSenderPolicy(env.ctx, thrA); !st.HubEnabled || !st.Effective {
		t.Fatalf("merge policy after enable = %+v, want enabled", st)
	}

	// =========================================================================
	// (b) Policy ON: [A1, A2, B1, A3] -> turns [A1+A2], [B1], [A3], 4 timeline msgs
	// =========================================================================
	sched.ResetStarted()
	crB, err := svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA),
		Title:     "WP-198 Acceptance (b) On",
	})
	if err != nil {
		t.Fatalf("CreateThread (b): %v", err)
	}
	thrB := crB.GetThread().GetId()

	sched.SetBusy(thrB, "trn_initial_b")
	a1 := send(thrB, memAlice, "wp198_a1", "A1: implement parser")
	a2 := send(thrB, memAlice, "wp198_a2", "A2: add unit tests")
	b1 := send(thrB, memBob, "wp198_b1", "B1: update README")
	a3 := send(thrB, memAlice, "wp198_a3", "A3: run linter")

	// PreviewNextTurnBatch shows [A1+A2] before the turn starts without mutating queue state.
	prevBatch, ok, err := svc.PreviewNextTurnBatch(env.ctx, thrB)
	if err != nil || !ok || !slices.Equal(prevBatch.MergedMessageSeqs, []int64{a1.GetSeq(), a2.GetSeq()}) {
		t.Fatalf("PreviewNextTurnBatch = (%+v, ok=%v, err=%v), want [A1, A2]", prevBatch, ok, err)
	}

	// Drain all queued turns by completing each active turn in sequence.
	for range 4 {
		if _, err := sched.CompleteActiveTurn(env.ctx, thrB); err != nil {
			t.Fatalf("CompleteActiveTurn (b): %v", err)
		}
	}

	batchesOn := sched.StartedBatches()
	if len(batchesOn) != 3 {
		t.Fatalf("policy ON started %d turns, want 3 ([A1+A2], [B1], [A3]): %+v", len(batchesOn), batchesOn)
	}
	// Turn 1: [A1+A2]
	if !slices.Equal(batchesOn[0].MergedMessageSeqs, []int64{a1.GetSeq(), a2.GetSeq()}) ||
		batchesOn[0].InitiatorID != memAlice ||
		batchesOn[0].CombinedText != "A1: implement parser\n\nA2: add unit tests" {
		t.Fatalf("turn 1 = %+v, want [A1+A2] by Alice", batchesOn[0])
	}
	// Turn 2: [B1]
	if !slices.Equal(batchesOn[1].MergedMessageSeqs, []int64{b1.GetSeq()}) ||
		batchesOn[1].InitiatorID != memBob ||
		batchesOn[1].CombinedText != "B1: update README" {
		t.Fatalf("turn 2 = %+v, want [B1] by Bob", batchesOn[1])
	}
	// Turn 3: [A3]
	if !slices.Equal(batchesOn[2].MergedMessageSeqs, []int64{a3.GetSeq()}) ||
		batchesOn[2].InitiatorID != memAlice ||
		batchesOn[2].CombinedText != "A3: run linter" {
		t.Fatalf("turn 3 = %+v, want [A3] by Alice", batchesOn[2])
	}

	// Verify the timeline (GetHistory) STILL stores and renders ALL 4 messages separately with distinct seqs!
	hist, err := svc.GetHistory(ctxAs(memAlice), &v1.GetHistoryRequest{Thread: thrB, Limit: 20})
	if err != nil {
		t.Fatalf("GetHistory (b): %v", err)
	}
	if len(hist.GetMessages()) != 4 {
		t.Fatalf("timeline has %d messages, want 4 distinct messages", len(hist.GetMessages()))
	}
	wantTimeline := []struct {
		id     string
		seq    int64
		sender string
		text   string
	}{
		{a1.GetId(), a1.GetSeq(), memAlice, "A1: implement parser"},
		{a2.GetId(), a2.GetSeq(), memAlice, "A2: add unit tests"},
		{b1.GetId(), b1.GetSeq(), memBob, "B1: update README"},
		{a3.GetId(), a3.GetSeq(), memAlice, "A3: run linter"},
	}
	for i, w := range wantTimeline {
		got := hist.GetMessages()[i]
		if got.GetId() != w.id || got.GetSeq() != w.seq || got.GetSenderId() != w.sender || got.GetText() != w.text {
			t.Fatalf("timeline[%d] = %+v, want %+v", i, got, w)
		}
		if got.GetState() != v1.MessageState_MESSAGE_STATE_ANSWERED {
			t.Fatalf("timeline[%d] state = %v, want ANSWERED", i, got.GetState())
		}
	}
	// A1 and A2 share Turn 1's turn_id; B1 has Turn 2's turn_id; A3 has Turn 3's turn_id.
	if hist.GetMessages()[0].GetTurnId() == "" ||
		hist.GetMessages()[0].GetTurnId() != hist.GetMessages()[1].GetTurnId() ||
		hist.GetMessages()[1].GetTurnId() == hist.GetMessages()[2].GetTurnId() ||
		hist.GetMessages()[2].GetTurnId() == hist.GetMessages()[3].GetTurnId() {
		t.Fatalf("unexpected turn_ids across timeline: [%s, %s, %s, %s]",
			hist.GetMessages()[0].GetTurnId(), hist.GetMessages()[1].GetTurnId(),
			hist.GetMessages()[2].GetTurnId(), hist.GetMessages()[3].GetTurnId())
	}

	// =========================================================================
	// (c) Edit A1 and withdraw A2 before merged turn starts -> leaves [A1] edited
	// =========================================================================
	sched.ResetStarted()
	crC, err := svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA),
		Title:     "WP-198 Acceptance (c) Edit/Withdraw",
	})
	if err != nil {
		t.Fatalf("CreateThread (c): %v", err)
	}
	thrC := crC.GetThread().GetId()

	sched.SetBusy(thrC, "trn_initial_c")
	cA1 := send(thrC, memAlice, "wp198_c_a1", "original A1")
	cA2 := send(thrC, memAlice, "wp198_c_a2", "to be withdrawn A2")

	// Edit A1 while queued.
	if _, err := svc.EditQueuedMessage(ctxAs(memAlice), &v1.EditQueuedMessageRequest{
		MessageId: cA1.GetId(),
		Text:      "edited A1 before merge",
	}); err != nil {
		t.Fatalf("EditQueuedMessage(A1): %v", err)
	}
	// Withdraw A2 while queued.
	if _, err := svc.WithdrawQueuedMessage(ctxAs(memAlice), &v1.WithdrawQueuedMessageRequest{
		MessageId: cA2.GetId(),
	}); err != nil {
		t.Fatalf("WithdrawQueuedMessage(A2): %v", err)
	}

	// Complete active turn -> merged turn starts with ONLY edited [A1]!
	if _, err := sched.CompleteActiveTurn(env.ctx, thrC); err != nil {
		t.Fatalf("CompleteActiveTurn (c): %v", err)
	}
	batchesC := sched.StartedBatches()
	if len(batchesC) != 1 || len(batchesC[0].Messages) != 1 ||
		batchesC[0].Messages[0].GetId() != cA1.GetId() ||
		batchesC[0].CombinedText != "edited A1 before merge" {
		t.Fatalf("expected only edited [A1] after withdrawing A2, got %+v", batchesC)
	}

	// Once turn started (A1 is IN_TURN), editing or withdrawing A1 is refused with version_conflict.
	_, editAfterErr := svc.EditQueuedMessage(ctxAs(memAlice), &v1.EditQueuedMessageRequest{
		MessageId: cA1.GetId(),
		Text:      "too late",
	})
	assertWireError(t, editAfterErr, connect.CodeAborted, api.ReasonVersionConflict)
	_, withdrawAfterErr := svc.WithdrawQueuedMessage(ctxAs(memAlice), &v1.WithdrawQueuedMessageRequest{
		MessageId: cA1.GetId(),
	})
	assertWireError(t, withdrawAfterErr, connect.CodeAborted, api.ReasonVersionConflict)

	// =========================================================================
	// (d) Toggle back OFF and verify `policy.updated` audit chain + settings integration
	// =========================================================================
	if _, err := svc.SetMergeSameSenderPolicy(env.ctx, memSuperAdmin, false, updatedOn.Version); err != nil {
		t.Fatalf("SetMergeSameSenderPolicy(false): %v", err)
	}

	var policyUpdatedRows []map[string]any
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(env.ctx, `SELECT details FROM audit WHERE action = 'policy.updated' ORDER BY seq ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				return err
			}
			policyUpdatedRows = append(policyUpdatedRows, m)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("query policy.updated audit rows: %v", err)
	}

	foundFalseToTrue := false
	foundTrueToFalse := false
	for _, det := range policyUpdatedRows {
		if det["key"] == relay.PolicyKeyMergeSameSender {
			if det["old_value"] == false && det["new_value"] == true {
				foundFalseToTrue = true
			}
			if det["old_value"] == true && det["new_value"] == false {
				foundTrueToFalse = true
			}
		}
	}
	if !foundFalseToTrue || !foundTrueToFalse {
		t.Fatalf("missing expected policy.updated audit rows (false->true=%v, true->false=%v): %+v",
			foundFalseToTrue, foundTrueToFalse, policyUpdatedRows)
	}

	// Verify settings.Registry live override also drives relay merge policy and emits policy.updated!
	reg, err := settings.New(env.store, settings.Options{
		AuditLog: env.audit,
		Now:      env.now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}
	polWithSettings, err := policy.New(env.ctx, policy.Options{
		Store:    env.store,
		Settings: reg,
		Audit:    wp198PolicyAuditAdapter{log: env.audit},
		Now:      env.now,
	})
	if err != nil {
		t.Fatalf("policy.New with settings: %v", err)
	}
	svcWithSettings, err := relay.New(env.ctx, relay.Config{}, relay.Deps{
		Store:  env.store,
		Policy: polWithSettings,
		Audit:  env.audit,
		Now:    env.now,
	})
	if err != nil {
		t.Fatalf("relay.New with settings: %v", err)
	}
	if svcWithSettings.GetMergeSameSenderPolicy(env.ctx, "").Effective {
		t.Fatalf("expected seeded settings default false")
	}
	if _, err := reg.Set(env.ctx, settings.SetInput{
		ActorID:         memSuperAdmin,
		Roles:           []identity.Role{identity.RoleSuperAdmin},
		Key:             settings.KeyMergeSameSender,
		ValueJSON:       "true",
		ExpectedVersion: 1,
	}); err != nil {
		t.Fatalf("settings.Set merge_same_sender=true: %v", err)
	}
	if !svcWithSettings.GetMergeSameSenderPolicy(env.ctx, "").Effective {
		t.Fatalf("expected live settings.Registry override true to activate merge policy")
	}

	// Verify full hash-chained audit integrity!
	vres, err := audit.Verify(env.ctx, env.store)
	if err != nil || !vres.OK {
		t.Fatalf("audit.Verify = (%+v, %v), want OK", vres, err)
	}

	// Verify no sender PII ever leaked into CombinedText.
	for _, b := range batchesOn {
		for _, pii := range []string{memAlice, memBob, "Alice", "Bob"} {
			if strings.Contains(b.CombinedText, pii) || strings.Contains(b.ConflictHint, pii) {
				t.Fatalf("sender PII %q leaked into batch text/hint: %+v", pii, b)
			}
		}
	}
}
