package relay_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func TestSendMessage_IdempotencyValidationQueueCapAndBlobs(t *testing.T) {
	env := newTestEnv(t, envOpts{
		cfg:       relay.Config{Profile: limits.Lean}, // queue_max_per_thread = 20
		withBlobs: true,
	})

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId:  proto.String(testProjA),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:      "Validation & Idempotency",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thrID := created.GetThread().GetId()

	// Upload a blob via blob.Store so attachment validation + AddRef work.
	meta1, err := env.blobs.Put(env.ctx, bytes.NewReader([]byte("hello attachment")), blob.PutOptions{Class: blob.ClassAttachment})
	if err != nil {
		t.Fatalf("blob Put: %v", err)
	}
	att1 := &v1.Attachment{
		Blob: &v1.BlobRef{
			Sha256:      meta1.SHA256,
			SizeBytes:   meta1.Size,
			ContentType: "text/plain",
			Name:        "hello.txt",
		},
	}

	// Missing blob fails validation cleanly.
	_, err = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "bad_blob",
		Text:        "with missing blob",
		Attachments: []*v1.Attachment{{Blob: &v1.BlobRef{Sha256: strings.Repeat("a", 64)}}},
	})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// >64 KiB text fails with resource_exhausted/body_too_large.
	_, err = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "too_big",
		Text:        strings.Repeat("x", relay.DefaultMaxTextBytes+1),
	})
	assertWireError(t, err, connect.CodeResourceExhausted, api.ReasonBodyTooLarge)

	// >10 attachments fails with invalid_argument.
	elevenAtts := make([]*v1.Attachment, 11)
	for i := range elevenAtts {
		elevenAtts[i] = att1
	}
	_, err = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "too_many_atts",
		Text:        "too many",
		Attachments: elevenAtts,
	})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// Valid send with attachment commits and increments blob refcount.
	first, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "dup_key_1",
		Text:        "first send",
		Attachments: []*v1.Attachment{att1},
	})
	if err != nil {
		t.Fatalf("first SendMessage: %v", err)
	}
	stAfter, err := env.blobs.Stat(env.ctx, meta1.SHA256)
	if err != nil || stAfter.Refs != 1 {
		t.Fatalf("blob refs after SendMessage = %d (err=%v), want 1", stAfter.Refs, err)
	}

	// Sequential duplicate (same sender, same client_msg_id) returns already_exists/client_msg_id with original Message!
	_, err = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "dup_key_1",
		Text:        "first send retry",
	})
	det := assertWireError(t, err, connect.CodeAlreadyExists, api.ReasonClientMsgID)
	if det.GetCurrentEntityType() != "guildhall.v1.Message" {
		t.Fatalf("duplicate CurrentEntityType = %q", det.GetCurrentEntityType())
	}
	var orig v1.Message
	if uerr := proto.Unmarshal(det.GetCurrentEntity(), &orig); uerr != nil {
		t.Fatalf("unmarshal duplicate entity: %v", uerr)
	}
	if orig.GetId() != first.GetMessage().GetId() || orig.GetSeq() != first.GetMessage().GetSeq() {
		t.Fatalf("duplicate returned (%s,%d), want (%s,%d)", orig.GetId(), orig.GetSeq(), first.GetMessage().GetId(), first.GetMessage().GetSeq())
	}

	// Different sender (Bob) CAN reuse the same client_msg_id string (scoped per sender)!
	bobResp, err := env.svc.SendMessage(ctxAs(memBob), &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "dup_key_1",
		Text:        "bob message with same cmid",
	})
	if err != nil || bobResp.GetMessage().GetSeq() != 2 {
		t.Fatalf("Bob SendMessage same client_msg_id = (%+v, %v), want seq 2", bobResp, err)
	}

	// Concurrent duplicate send from same sender: strictly 1 succeeds, rest get already_exists/client_msg_id.
	var (
		wg       sync.WaitGroup
		okCount  int
		dupCount int
		mu       sync.Mutex
	)
	gate := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			_, cerr := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
				Thread:      thrID,
				ClientMsgId: "concurrent_dup",
				Text:        "race dup",
			})
			mu.Lock()
			defer mu.Unlock()
			if cerr == nil {
				okCount++
			} else {
				assertWireError(t, cerr, connect.CodeAlreadyExists, api.ReasonClientMsgID)
				dupCount++
			}
		}()
	}
	close(gate)
	wg.Wait()
	if okCount != 1 || dupCount != 5 {
		t.Fatalf("concurrent dup: ok=%d dup=%d, want 1/5", okCount, dupCount)
	}

	// Fill remaining lean queue slots (we currently have 3 queued; lean cap is 20 -> add 17 more).
	for i := 4; i <= relay.DefaultQueueMaxLean; i++ {
		if _, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
			Thread:      thrID,
			ClientMsgId: fmt.Sprintf("fill_%d", i),
			Text:        fmt.Sprintf("fill %d", i),
		}); err != nil {
			t.Fatalf("fill %d failed: %v", i, err)
		}
	}
	// 21st queued message MUST fail with resource_exhausted/queue_full!
	_, err = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "overflow_21",
		Text:        "overflow",
	})
	assertWireError(t, err, connect.CodeResourceExhausted, api.ReasonQueueFull)

	// Non-member outsider and deactivated member are denied.
	_, err = env.svc.SendMessage(ctxAs(memOutsider), &v1.SendMessageRequest{
		Thread: thrID, ClientMsgId: "out_1", Text: "hello",
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)

	_, err = env.svc.SendMessage(ctxAs(memDeact), &v1.SendMessageRequest{
		Thread: thrID, ClientMsgId: "deact_1", Text: "hello",
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonMemberDeactivated)
}

func TestSteerTurn_SuccessUnsupportedAndIdleFallback(t *testing.T) {
	env := newTestEnv(t)

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId:  proto.String(testProjA),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:      "Steer Test",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thr := created.GetThread()

	// Strict SteerTurn on idle thread returns thread_busy_for_steer.
	_, err = env.svc.SteerTurn(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: thr.GetId(), ClientMsgId: "strict_idle", Text: "steer idle",
	})
	assertWireError(t, err, connect.CodeFailedPrecondition, api.ReasonThreadBusyForSteer)

	// C3 R5: SendMessage(MODE_STEER) when no turn is running falls back to QUEUE to start the turn.
	idleSteer, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thr.GetId(),
		ClientMsgId: "idle_as_queue",
		Text:        "start via steer mode",
		Mode:        v1.MessageMode_MESSAGE_MODE_STEER,
	})
	if err != nil {
		t.Fatalf("SendMessage(STEER on idle): %v", err)
	}
	if idleSteer.GetMessage().GetMode() != v1.MessageMode_MESSAGE_MODE_QUEUE {
		t.Fatalf("idle STEER mode = %v, want QUEUE", idleSteer.GetMessage().GetMode())
	}

	// Simulate a running turn initiated by Alice.
	const turnID = "trn_01STEER0000000000000001"
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(env.ctx, `
			INSERT INTO turn (id, thread_id, initiator_id, cosender_ids, state, backend, started_at)
			VALUES (?, ?, ?, '[]', 'Running', 'hermes', ?)`,
			turnID, thr.GetId(), memAlice, env.now().UnixMilli())
		return err
	}); err != nil {
		t.Fatalf("insert active turn: %v", err)
	}
	env.turns.setActiveTurn(relay.ActiveTurnInfo{
		TurnID:      turnID,
		ThreadID:    thr.GetId(),
		InitiatorID: memAlice,
		State:       "Running",
	})

	// Case 1: Adapter supports steer -> Bob steers Alice's running turn, recorded as co-sender!
	steerResp, err := env.svc.SendMessage(ctxAs(memBob), &v1.SendMessageRequest{
		Thread:      thr.GetId(),
		ClientMsgId: "steer_ok_1",
		Text:        "also handle nil inputs",
		Mode:        v1.MessageMode_MESSAGE_MODE_STEER,
	})
	if err != nil {
		t.Fatalf("SendMessage(STEER running): %v", err)
	}
	if steerResp.GetMessage().GetMode() != v1.MessageMode_MESSAGE_MODE_STEER ||
		steerResp.GetMessage().GetState() != v1.MessageState_MESSAGE_STATE_IN_TURN ||
		steerResp.GetMessage().GetTurnId() != turnID {
		t.Fatalf("steer message = %+v", steerResp.GetMessage())
	}
	// Verify Bob was added to turn.cosender_ids in SQLite.
	var cosenders string
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx, `SELECT cosender_ids FROM turn WHERE id = ?`, turnID).Scan(&cosenders)
	}); err != nil {
		t.Fatalf("read cosender_ids: %v", err)
	}
	if !strings.Contains(cosenders, memBob) {
		t.Fatalf("expected Bob in turn.cosender_ids, got %s", cosenders)
	}

	// Case 2: Backend returns ErrSteerUnsupported -> failed_precondition/thread_busy_for_steer,
	// and client can immediately re-send as QUEUE with the same client_msg_id!
	env.turns.mu.Lock()
	env.turns.steerErr = relay.ErrSteerUnsupported
	env.turns.mu.Unlock()

	_, err = env.svc.SendMessage(ctxAs(memBob), &v1.SendMessageRequest{
		Thread:      thr.GetId(),
		ClientMsgId: "steer_fallback_1",
		Text:        "try steering unsupported backend",
		Mode:        v1.MessageMode_MESSAGE_MODE_STEER,
	})
	assertWireError(t, err, connect.CodeFailedPrecondition, api.ReasonThreadBusyForSteer)

	// Re-send as QUEUE succeeds cleanly without duplicate client_msg_id collision!
	qRetry, err := env.svc.SendMessage(ctxAs(memBob), &v1.SendMessageRequest{
		Thread:      thr.GetId(),
		ClientMsgId: "steer_fallback_1",
		Text:        "try steering unsupported backend",
		Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
	})
	if err != nil || qRetry.GetMessage().GetState() != v1.MessageState_MESSAGE_STATE_QUEUED {
		t.Fatalf("queue retry after thread_busy_for_steer = (%+v, %v)", qRetry, err)
	}

	// Verify events reduce cleanly via ReduceThread.
	replayThreadThroughReducer(t, env.store, thr)
}

func TestStopTurn_PermissionMatrix(t *testing.T) {
	env := newTestEnv(t)

	// Add a third ordinary project member Charlie who is NOT in the running turn.
	const memCharlie = "mem_01TEST0000000000CHARLIE"
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		nowMs := env.now().UnixMilli()
		if _, err := w.ExecContext(env.ctx, `INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, 'ou_charlie', 'Charlie', 'en', 'active')`, memCharlie); err != nil {
			return err
		}
		if _, err := w.ExecContext(env.ctx, `INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES (?, 'member', 'all', 'seed', ?, 'test')`, memCharlie, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(env.ctx, `INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`, testProjA, memCharlie)
		return err
	}); err != nil {
		t.Fatalf("seed Charlie: %v", err)
	}

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId:  proto.String(testProjA),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:      "Stop Permissions",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thrID := created.GetThread().GetId()

	setTurn := func() {
		env.turns.setActiveTurn(relay.ActiveTurnInfo{
			TurnID:      "trn_stop_1",
			ThreadID:    thrID,
			InitiatorID: memAlice,
			CosenderIDs: []string{memBob},
			State:       "Running",
		})
	}

	// Denied: Charlie (other project member not in turn), Outsider, Executive.
	for _, denied := range []string{memCharlie, memOutsider, memExec} {
		setTurn()
		_, err := env.svc.StopTurn(ctxAs(denied), &v1.StopTurnRequest{ThreadId: thrID})
		assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)
	}

	// Allowed: Initiator (Alice), Co-sender (Bob), Project Lead, Admin, SuperAdmin.
	for _, allowed := range []string{memAlice, memBob, memLead, memAdmin, memSuperAdmin} {
		setTurn()
		if _, err := env.svc.StopTurn(ctxAs(allowed), &v1.StopTurnRequest{ThreadId: thrID, TurnId: "trn_stop_1"}); err != nil {
			t.Fatalf("StopTurn by %s unexpectedly failed: %v", allowed, err)
		}
	}

	// Verify 3s post-stop cooldown is active.
	if rem := env.svc.CooldownRemaining(thrID); rem <= 0 || rem > relay.DefaultStopCooldown {
		t.Fatalf("CooldownRemaining = %v, want in (0, %v]", rem, relay.DefaultStopCooldown)
	}

	// Wrong turn_id returns not_found.
	setTurn()
	_, err = env.svc.StopTurn(ctxAs(memAlice), &v1.StopTurnRequest{ThreadId: thrID, TurnId: "trn_wrong"})
	assertWireError(t, err, connect.CodeNotFound, "")
}

func TestMultiSenderConflictHint_AndMergeSameSender_R49(t *testing.T) {
	env := newTestEnv(t, envOpts{cfg: relay.Config{Profile: limits.Standard}})

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId:  proto.String(testProjA),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:      "Merge & Conflict Hint",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thrID := created.GetThread().GetId()

	// Helper to queue a message.
	send := func(member, cmid, text string) *v1.Message {
		t.Helper()
		r, err := env.svc.SendMessage(ctxAs(member), &v1.SendMessageRequest{
			Thread: thrID, ClientMsgId: cmid, Text: text,
		})
		if err != nil {
			t.Fatalf("SendMessage(%s, %s): %v (cause: %v)", member, cmid, err, errors.Unwrap(err))
		}
		return r.GetMessage()
	}

	// 1. Default R49 merge OFF: 3 queued messages from Alice -> 3 separate single-message turns, NO conflict hint!
	a1 := send(memAlice, "off_1", "step 1")
	a2 := send(memAlice, "off_2", "step 2")
	a3 := send(memAlice, "off_3", "step 3")

	hint, _, err := env.svc.ConflictHintForThread(env.ctx, thrID)
	if err != nil || hint != "" {
		t.Fatalf("same-sender ConflictHint = %q (err=%v), want empty", hint, err)
	}

	b1, ok, err := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_off_1")
	if err != nil || !ok || len(b1.Messages) != 1 || b1.Messages[0].GetId() != a1.GetId() || b1.ConflictHint != "" {
		t.Fatalf("merge OFF turn 1 = (%+v, ok=%v, err=%v)", b1, ok, err)
	}
	b2, ok, err := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_off_2")
	if err != nil || !ok || len(b2.Messages) != 1 || b2.Messages[0].GetId() != a2.GetId() {
		t.Fatalf("merge OFF turn 2 = (%+v, ok=%v, err=%v)", b2, ok, err)
	}
	b3, ok, err := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_off_3")
	if err != nil || !ok || len(b3.Messages) != 1 || b3.Messages[0].GetId() != a3.GetId() {
		t.Fatalf("merge OFF turn 3 = (%+v, ok=%v, err=%v)", b3, ok, err)
	}

	// Turning per-thread merge ON while hub policy is OFF is refused.
	if err := env.svc.SetThreadMergeSameSender(env.ctx, memLead, thrID, true); err == nil {
		t.Fatalf("expected error enabling per-thread merge while hub policy is off")
	}

	// 2. Enable hub policy `turn.queue.merge_same_sender = true` (R49).
	if _, err := env.policy.UpdatePolicyKey(env.ctx, policy.UpdatePolicyKeyInput{
		ActorID:         memSuperAdmin,
		Key:             policy.KeyMergeSameSender,
		ValueJSON:       "true",
		ExpectedVersion: env.policy.CurrentVersion().Version,
	}); err != nil {
		t.Fatalf("enable merge_same_sender: %v", err)
	}

	// Queue: A, A, B, A -> merges ONLY first two A's, emits PII-free conflict hint because B follows!
	ma1 := send(memAlice, "on_1", "alpha 1")
	ma2 := send(memAlice, "on_2", "alpha 2")
	mb1 := send(memBob, "on_3", "bob request")
	ma3 := send(memAlice, "on_4", "alpha 3")

	batchA, ok, err := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_on_1")
	if err != nil || !ok {
		t.Fatalf("ClaimQueuedBatchTx merge ON: ok=%v err=%v", ok, err)
	}
	wantSeqs := []int64{ma1.GetSeq(), ma2.GetSeq()}
	if !slices.Equal(batchA.MergedMessageSeqs, wantSeqs) {
		t.Fatalf("MergedMessageSeqs = %v, want %v", batchA.MergedMessageSeqs, wantSeqs)
	}
	if batchA.CombinedText != "alpha 1\n\nalpha 2" {
		t.Fatalf("CombinedText = %q, want %q", batchA.CombinedText, "alpha 1\n\nalpha 2")
	}
	if batchA.ConflictHint == "" || !strings.Contains(batchA.ConflictHint, "conflict") {
		t.Fatalf("expected conflict hint when B+A follow, got %q", batchA.ConflictHint)
	}
	for _, forbidden := range []string{"Alice", "Bob", memAlice, memBob, "ou_alice", "ou_bob"} {
		if strings.Contains(batchA.ConflictHint, forbidden) {
			t.Fatalf("ConflictHint leaked PII %q: %q", forbidden, batchA.ConflictHint)
		}
	}

	// Drain B and A3.
	batchB, ok, _ := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_on_2")
	if !ok || len(batchB.Messages) != 1 || batchB.Messages[0].GetId() != mb1.GetId() || batchB.ConflictHint == "" {
		t.Fatalf("expected Bob single msg with conflict hint for following Alice msg, got %+v", batchB)
	}
	batchA3, ok, _ := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_on_3")
	if !ok || len(batchA3.Messages) != 1 || batchA3.Messages[0].GetId() != ma3.GetId() || batchA3.ConflictHint != "" {
		t.Fatalf("expected Alice final msg with no remaining conflict hint, got %+v", batchA3)
	}

	// 3. 11 consecutive messages from Alice merge at most 10 (MergeMaxMessages = 10), 11th stays queued.
	for i := 1; i <= 11; i++ {
		send(memAlice, fmt.Sprintf("eleven_%d", i), fmt.Sprintf("item %d", i))
	}
	batch10, ok, err := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_10")
	if err != nil || !ok || len(batch10.Messages) != 10 || batch10.RemainingQueued != 1 {
		t.Fatalf("11 messages batch = len %d remaining %d (ok=%v err=%v), want 10/1", len(batch10.Messages), batch10.RemainingQueued, ok, err)
	}
	batch11, ok, _ := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_11")
	if !ok || len(batch11.Messages) != 1 || batch11.RemainingQueued != 0 {
		t.Fatalf("11th message batch = len %d remaining %d", len(batch11.Messages), batch11.RemainingQueued)
	}

	// 4. Red-line message stops same-sender merge cleanly!
	r1 := send(memAlice, "rl_pre", "normal task before red line")
	_ = send(memAlice, "rl_hit", "Please raise the budget cap to 1000 USD")
	_ = send(memAlice, "rl_post", "normal task after red line")

	batchPreRL, ok, err := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_pre_rl")
	if err != nil || !ok || len(batchPreRL.Messages) != 1 || batchPreRL.Messages[0].GetId() != r1.GetId() {
		t.Fatalf("expected merge to stop before red-line message, got %+v (ok=%v err=%v)", batchPreRL, ok, err)
	}
	// Head is now the red-line message: ClaimQueuedBatch must NOT claim it while waiting for Chairman Feishu approval!
	if _, claimedRL, err := env.svc.ClaimQueuedBatchTx(env.ctx, thrID, "trn_rl_blocked"); err != nil || claimedRL {
		t.Fatalf("red-line head message MUST NOT be claimed: claimed=%v err=%v", claimedRL, err)
	}

	// 5. Lead's per-thread override OFF wins over hub policy ON!
	created2, _ := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA), Title: "Per-thread override off",
	})
	thr2 := created2.GetThread().GetId()
	if err := env.svc.SetThreadMergeSameSender(env.ctx, memLead, thr2, false); err != nil {
		t.Fatalf("SetThreadMergeSameSender(false): %v", err)
	}
	for i := 1; i <= 2; i++ {
		_, _ = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
			Thread: thr2, ClientMsgId: fmt.Sprintf("ov_%d", i), Text: fmt.Sprintf("ov %d", i),
		})
	}
	ovBatch, ok, _ := env.svc.ClaimQueuedBatchTx(env.ctx, thr2, "trn_ov_1")
	if !ok || len(ovBatch.Messages) != 1 {
		t.Fatalf("per-thread merge=false should claim 1 message, got %d", len(ovBatch.Messages))
	}
}

func TestNullableBudgets_R50(t *testing.T) {
	spy := &spyBudgetChecker{
		hasCap: false,
		checkRes: relay.BudgetCheckResult{
			Allowed:       false,
			ExceededScope: &relay.BudgetScope{ScopeKind: "thread"},
		},
	}
	env := newTestEnv(t, envOpts{budgets: spy})

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA), Title: "R50 Unlimited Budget Thread",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thr := created.GetThread()
	if thr.BudgetCapMicro != nil {
		t.Fatalf("new thread BudgetCapMicro = %v, want nil (Unlimited, R50)", thr.BudgetCapMicro)
	}

	// With every budget null (Unlimited), CheckBudget MUST NEVER be called and ZERO budget_cap errors occur!
	if _, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: thr.GetId(), ClientMsgId: "unlim_1", Text: "hello unlimited",
	}); err != nil {
		t.Fatalf("SendMessage under Unlimited budget failed: %v", err)
	}
	if spy.hasCapCalls != 1 || spy.checkCalls != 0 {
		t.Fatalf("R50 violated: hasCapCalls=%d checkCalls=%d, want 1/0 (CheckBudget must never be called when unlimited)",
			spy.hasCapCalls, spy.checkCalls)
	}

	// Now set an explicit cap -> CheckBudget IS called and budget_cap blocks the send!
	spy.mu.Lock()
	spy.hasCap = true
	spy.checkRes = relay.BudgetCheckResult{
		Allowed:       false,
		Unlimited:     false,
		ExceededScope: &relay.BudgetScope{ScopeKind: "thread", ScopeID: thr.GetId()},
		CapMicro:      1_000_000,
		SpentMicro:    1_500_000,
	}
	spy.mu.Unlock()

	_, err = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: thr.GetId(), ClientMsgId: "capped_1", Text: "should fail cap",
	})
	assertWireError(t, err, connect.CodeResourceExhausted, api.ReasonBudgetCap)
	if spy.checkCalls != 1 {
		t.Fatalf("expected CheckBudget called once when cap set, got %d", spy.checkCalls)
	}

	// Also test built-in SQLite budget checker (when Budgets port is nil):
	envSQL := newTestEnv(t)
	c2, _ := envSQL.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA), Title: "SQLite Budget Check",
	})
	tid2 := c2.GetThread().GetId()
	// Insert huge usage with NULL budget_cap_micro -> still Unlimited, allowed!
	if err := envSQL.store.Tx(envSQL.ctx, func(w *store.Writer) error {
		nowMs := envSQL.now().UnixMilli()
		if _, err := w.ExecContext(envSQL.ctx, `INSERT INTO turn (id, thread_id, initiator_id, state, started_at) VALUES ('trn_u1', ?, ?, 'Completed', ?)`, tid2, memAlice, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(envSQL.ctx, `INSERT INTO usage (id, turn_id, org_id, tokens_in, tokens_out, cost_micro, at) VALUES ('usg_1', 'trn_u1', ?, 999999, 999999, 5000000, ?)`, testOrgID, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if _, err := envSQL.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: tid2, ClientMsgId: "sql_unlim", Text: "allowed when cap is NULL",
	}); err != nil {
		t.Fatalf("SQLite Unlimited budget unexpectedly blocked: %v", err)
	}
	// Set explicit thread budget_cap_micro below spent -> blocked with budget_cap!
	if err := envSQL.store.Tx(envSQL.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(envSQL.ctx, `UPDATE thread SET budget_cap_micro = 1000000 WHERE id = ?`, tid2)
		return err
	}); err != nil {
		t.Fatalf("set thread cap: %v", err)
	}
	_, err = envSQL.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: tid2, ClientMsgId: "sql_capped", Text: "blocked when cap exceeded",
	})
	assertWireError(t, err, connect.CodeResourceExhausted, api.ReasonBudgetCap)
}

func TestRedLineClassification_PlansOutboxAndDoesNotOffer(t *testing.T) {
	env := newTestEnv(t, envOpts{withOutbox: true})

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA), Title: "Red Line Thread",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thr := created.GetThread()

	// Bilingual ZH red-line prompt ("提高预算上限" matches budget_raise red-line rule).
	resp, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      thr.GetId(),
		ClientMsgId: "rl_zh_1",
		Text:        "请帮忙提高预算上限到 500 美元",
	})
	if err != nil {
		t.Fatalf("SendMessage red-line: %v (cause: %v)", err, errors.Unwrap(err))
	}
	if resp.GetMessage().GetState() != v1.MessageState_MESSAGE_STATE_QUEUED {
		t.Fatalf("red-line msg state = %v, want QUEUED", resp.GetMessage().GetState())
	}
	if env.turns.offerCount() != 0 {
		t.Fatalf("red-line message MUST NOT call TurnScheduler.Offer, got %d offers", env.turns.offerCount())
	}

	// Verify approval_ref + side_effect (feishu.approval.request) were created atomically.
	var aprCount, sfxCount int
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM approval_ref WHERE origin_id = ? AND state = 'pending'`, resp.GetMessage().GetId()).Scan(&aprCount); err != nil {
			return err
		}
		return r.QueryRowContext(env.ctx, `SELECT COUNT(*) FROM side_effect WHERE origin_id = ? AND kind = 'feishu.approval.request' AND state = 'Planned'`, resp.GetMessage().GetId()).Scan(&sfxCount)
	}); err != nil {
		t.Fatalf("query approval/outbox: %v", err)
	}
	if aprCount != 1 || sfxCount != 1 {
		t.Fatalf("aprCount=%d sfxCount=%d, want 1/1", aprCount, sfxCount)
	}

	// Verify ReduceThread applies message.added + side_effect.planned + approval.requested + turn.waiting{approval}.
	state, _ := replayThreadThroughReducer(t, env.store, thr)
	if len(state.Approvals) != 1 || state.Approvals[0].State != "pending" {
		t.Fatalf("reduced Approvals = %+v", state.Approvals)
	}
	if state.Waiting == nil || state.Waiting.Reason != "approval" {
		t.Fatalf("reduced Waiting = %+v, want reason=approval", state.Waiting)
	}
}

func TestMoveToProject_OneWayAndConfirm(t *testing.T) {
	env := newTestEnv(t)

	// Alice creates a private scratch thread.
	priv, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
		Title:      "Scratch to Share",
	})
	if err != nil {
		t.Fatalf("CreateThread(private): %v", err)
	}
	thr := priv.GetThread()

	// Without confirm=true -> rejected.
	_, err = env.svc.MoveToProject(ctxAs(memAlice), &v1.MoveToProjectRequest{
		Thread: thr.GetId(), Project: testProjA, Confirm: false,
	})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// Target project Alice doesn't belong to (testProjB) -> permission_denied/role.
	_, err = env.svc.MoveToProject(ctxAs(memAlice), &v1.MoveToProjectRequest{
		Thread: thr.GetId(), Project: testProjB, Confirm: true,
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)

	// Bob cannot see it before move.
	_, err = env.svc.GetThread(ctxAs(memBob), &v1.GetThreadRequest{ThreadId: thr.GetId()})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonPrivateThread)

	// Alice moves it with confirm=true into Alpha!
	moved, err := env.svc.MoveToProject(ctxAs(memAlice), &v1.MoveToProjectRequest{
		IdempotencyKey: "move_1",
		Thread:         thr.GetId(),
		Project:        testProjA,
		Confirm:        true,
	})
	if err != nil {
		t.Fatalf("MoveToProject: %v", err)
	}
	if moved.GetThread().GetVisibility() != v1.ThreadVisibility_THREAD_VISIBILITY_SHARED ||
		moved.GetThread().GetProjectId() != testProjA {
		t.Fatalf("moved thread = %+v", moved.GetThread())
	}

	// Now Bob CAN read and post in it!
	if _, err := env.svc.GetThread(ctxAs(memBob), &v1.GetThreadRequest{ThreadId: thr.GetId()}); err != nil {
		t.Fatalf("Bob GetThread after MoveToProject: %v", err)
	}

	// One-way invariant: trying to MoveToProject again fails with invalid_argument!
	_, err = env.svc.MoveToProject(ctxAs(memAlice), &v1.MoveToProjectRequest{
		Thread: thr.GetId(), Project: testProjA, Confirm: true,
	})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// Verify ReduceThread applied thread.moved_to_project cleanly.
	state, _ := replayThreadThroughReducer(t, env.store, thr)
	if state.Thread.Visibility != v1.ThreadVisibility_THREAD_VISIBILITY_SHARED.String() || state.Thread.ProjectID != testProjA {
		t.Fatalf("reduced thread after move = %+v", state.Thread)
	}

	// Verify ReduceProject also decodes and applies thread.moved_to_project on project:<id>.
	var projEv store.CommittedEvent
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx,
			`SELECT topic, seq, type, payload, at FROM event WHERE topic = ? AND type = 'thread.moved_to_project' LIMIT 1`,
			"project:"+testProjA).Scan(&projEv.Topic, &projEv.Seq, &projEv.Type, &projEv.Payload, &projEv.At)
	}); err != nil {
		t.Fatalf("read project moved event: %v", err)
	}
	pState := reducers.ReduceProject(reducers.NewProjectState("project:"+testProjA), &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: "project:" + testProjA,
				Seq:   projEv.Seq - 1,
				State: &v1.Snapshot_Project{Project: &v1.ProjectSnapshot{Project: &v1.Project{Id: testProjA}}},
			},
		},
	})
	pState = reducers.ReduceProject(pState, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Event{Event: stream.DecodeCommittedEvent("project:"+testProjA, projEv)},
	})
	if pState.LastOutcome != reducers.OutcomeApplied || len(pState.Threads) != 1 || pState.Threads[0].ID != thr.GetId() {
		t.Fatalf("ReduceProject after move = %+v", pState)
	}
}

func TestThreadFeatures_CompleteEndToEnd(t *testing.T) {
	env := newTestEnv(t, envOpts{withOutbox: true})

	// 1. CreateThread with first_message.
	cResp, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		IdempotencyKey: "create_1",
		ProjectId:      proto.String(testProjA),
		Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:          "Feature Thread",
		RepositoryId:   testRepoA,
		FirstMessage: &v1.SendMessageRequest{
			ClientMsgId: "fm_1",
			Text:        "first prompt",
		},
	})
	if err != nil {
		t.Fatalf("CreateThread with first_message: %v", err)
	}
	thr := cResp.GetThread()
	m1 := cResp.GetFirstMessage()
	if m1 == nil || m1.GetSeq() != 1 || thr.GetLastSeq() != 1 {
		t.Fatalf("CreateThread first_message = (%+v, thr=%+v)", m1, thr)
	}
	offersBeforeNonTurnFeatures := env.turns.offerCount()

	// 2. RenameThread.
	ren, err := env.svc.RenameThread(ctxAs(memBob), &v1.RenameThreadRequest{
		ThreadId: thr.GetId(), Title: "Renamed Feature Thread",
	})
	if err != nil || ren.GetThread().GetTitle() != "Renamed Feature Thread" {
		t.Fatalf("RenameThread = (%+v, %v)", ren, err)
	}

	// 3. AddComment (never starts a turn!).
	cmt, err := env.svc.AddComment(ctxAs(memBob), &v1.AddCommentRequest{
		ThreadId: thr.GetId(), Text: "side note for humans", ReplyToId: m1.GetId(),
	})
	if err != nil || cmt.GetMessage().GetKind() != v1.MessageKind_MESSAGE_KIND_COMMENT || cmt.GetMessage().GetReplyToId() != m1.GetId() {
		t.Fatalf("AddComment = (%+v, %v)", cmt, err)
	}

	// 4. React (add by Alice & Bob, then remove by Alice; never starts a turn!).
	r1, err := env.svc.React(ctxAs(memAlice), &v1.ReactRequest{MessageId: m1.GetId(), Emoji: "👍"})
	if err != nil || len(r1.GetReactions()) != 1 {
		t.Fatalf("React add Alice = (%+v, %v)", r1, err)
	}
	r2, err := env.svc.React(ctxAs(memBob), &v1.ReactRequest{MessageId: m1.GetId(), Emoji: "👍"})
	if err != nil || len(r2.GetReactions()[0].GetMemberIds()) != 2 {
		t.Fatalf("React add Bob = (%+v, %v)", r2, err)
	}
	r3, err := env.svc.React(ctxAs(memAlice), &v1.ReactRequest{MessageId: m1.GetId(), Emoji: "👍", Remove: true})
	if err != nil || len(r3.GetReactions()) != 1 || !slices.Equal(r3.GetReactions()[0].GetMemberIds(), []string{memBob}) {
		t.Fatalf("React remove Alice = (%+v, %v)", r3, err)
	}
	if env.turns.offerCount() != offersBeforeNonTurnFeatures {
		t.Fatalf("AddComment/React must NEVER call TurnScheduler.Offer")
	}

	// 5. PinDecision.
	decResp, err := env.svc.PinDecision(ctxAs(memAlice), &v1.PinDecisionRequest{
		ThreadId: thr.GetId(), MessageId: m1.GetId(), What: "Use SQLite WAL", Why: "Single-hub simplicity",
	})
	if err != nil || decResp.GetDecision().GetWhat() != "Use SQLite WAL" {
		t.Fatalf("PinDecision = (%+v, %v)", decResp, err)
	}

	// 6. StarPrompt (star, idempotent re-star, unstar; comment cannot be starred).
	sp1, err := env.svc.StarPrompt(ctxAs(memAlice), &v1.StarPromptRequest{MessageId: m1.GetId()})
	if err != nil || sp1.GetPromptItemId() == "" {
		t.Fatalf("StarPrompt = (%+v, %v)", sp1, err)
	}
	sp2, err := env.svc.StarPrompt(ctxAs(memAlice), &v1.StarPromptRequest{MessageId: m1.GetId()})
	if err != nil || sp2.GetPromptItemId() != sp1.GetPromptItemId() {
		t.Fatalf("idempotent StarPrompt = (%+v, %v), want %s", sp2, err, sp1.GetPromptItemId())
	}
	if _, err := env.svc.StarPrompt(ctxAs(memAlice), &v1.StarPromptRequest{MessageId: m1.GetId(), Unstar: true}); err != nil {
		t.Fatalf("Unstar prompt: %v", err)
	}
	_, err = env.svc.StarPrompt(ctxAs(memAlice), &v1.StarPromptRequest{MessageId: cmt.GetMessage().GetId()})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// 7. GetCatchUpCard / EditCatchUpCard + optimistic version conflict.
	cu0, err := env.svc.GetCatchUpCard(ctxAs(memAlice), &v1.GetCatchUpCardRequest{ThreadId: thr.GetId()})
	if err != nil || cu0.GetCard().GetVersion() != 0 {
		t.Fatalf("initial GetCatchUpCard = (%+v, %v)", cu0, err)
	}
	cu1, err := env.svc.EditCatchUpCard(ctxAs(memAlice), &v1.EditCatchUpCardRequest{
		ThreadId: thr.GetId(), Text: "v1 summary", ExpectedVersion: 0,
	})
	if err != nil || cu1.GetCard().GetVersion() != 1 || cu1.GetCard().GetText() != "v1 summary" {
		t.Fatalf("EditCatchUpCard v1 = (%+v, %v)", cu1, err)
	}
	// Stale expected_version=0 -> aborted/version_conflict carrying current CatchUpCard!
	_, err = env.svc.EditCatchUpCard(ctxAs(memBob), &v1.EditCatchUpCardRequest{
		ThreadId: thr.GetId(), Text: "stale write", ExpectedVersion: 0,
	})
	det := assertWireError(t, err, connect.CodeAborted, api.ReasonVersionConflict)
	if det.GetCurrentEntityType() != "guildhall.v1.CatchUpCard" {
		t.Fatalf("catchup conflict entity type = %q", det.GetCurrentEntityType())
	}
	cu2, err := env.svc.EditCatchUpCard(ctxAs(memBob), &v1.EditCatchUpCardRequest{
		ThreadId: thr.GetId(), Text: "v2 summary", ExpectedVersion: 1,
	})
	if err != nil || cu2.GetCard().GetVersion() != 2 {
		t.Fatalf("EditCatchUpCard v2 = (%+v, %v)", cu2, err)
	}
	cuRead, err := env.svc.GetCatchUpCard(ctxAs(memExec), &v1.GetCatchUpCardRequest{ThreadId: thr.GetId()})
	if err != nil || cuRead.GetCard().GetText() != "v2 summary" || cuRead.GetCard().GetVersion() != 2 {
		t.Fatalf("Executive read CatchUpCard = (%+v, %v)", cuRead, err)
	}
	// Executive is read-only and cannot edit catch-up card!
	_, err = env.svc.EditCatchUpCard(ctxAs(memExec), &v1.EditCatchUpCardRequest{
		ThreadId: thr.GetId(), Text: "exec edit", ExpectedVersion: 2,
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)

	// 8. GetThread returns thread, catch-up card, and decisions (and non-member admin gets metadata only).
	gtResp, err := env.svc.GetThread(ctxAs(memAlice), &v1.GetThreadRequest{ThreadId: thr.GetId()})
	if err != nil || gtResp.GetCatchUp().GetVersion() != 2 || len(gtResp.GetDecisions()) != 1 {
		t.Fatalf("GetThread = (%+v, %v)", gtResp, err)
	}
	gtAdmin, err := env.svc.GetThread(ctxAs(memAdmin), &v1.GetThreadRequest{ThreadId: thr.GetId()})
	if err != nil || gtAdmin.GetThread().GetId() != thr.GetId() || gtAdmin.GetCatchUp() != nil || len(gtAdmin.GetDecisions()) != 0 {
		t.Fatalf("non-member admin GetThread metadata-only = (%+v, %v)", gtAdmin, err)
	}

	// 9. Tag (specific + all; respects focus_until -> HELD; emits notification.added reduced by ReduceMe).
	futureFocus := env.now().Add(time.Hour).UnixMilli()
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(env.ctx, `UPDATE member SET focus_until = ? WHERE id = ?`, futureFocus, memBob)
		return err
	}); err != nil {
		t.Fatalf("set focus_until: %v", err)
	}
	tagResp, err := env.svc.Tag(ctxAs(memAlice), &v1.TagRequest{
		Thread: thr.GetId(), All: true, MessageId: m1.GetId(),
	})
	if err != nil || tagResp.GetNotified() != 3 { // Bob, Lead, RM (excludes caller Alice)
		t.Fatalf("Tag(all=true) = (%+v, %v), want 3", tagResp, err)
	}
	// Verify Bob's `me:<bob>` notification.added event reduces via reducers.ReduceMe as HELD.
	var bobMeEv store.CommittedEvent
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx,
			`SELECT topic, seq, type, payload, at FROM event WHERE topic = ? AND type = 'notification.added' ORDER BY seq DESC LIMIT 1`,
			"me:"+memBob).Scan(&bobMeEv.Topic, &bobMeEv.Seq, &bobMeEv.Type, &bobMeEv.Payload, &bobMeEv.At)
	}); err != nil {
		t.Fatalf("read me:bob notification event: %v", err)
	}
	meState := reducers.ReduceMe(reducers.NewMeState(), &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{Topic: "me", Seq: 0, State: &v1.Snapshot_Me{Me: &v1.MeSnapshot{}}},
		},
	})
	meState = reducers.ReduceMe(meState, &v1.ServerFrame{
		Frame: &v1.ServerFrame_Event{Event: stream.DecodeCommittedEvent("me", bobMeEv)},
	})
	if len(meState.Notifications) != 1 || meState.Notifications[0].State != v1.NotificationState_NOTIFICATION_STATE_HELD.String() {
		t.Fatalf("ReduceMe Bob notification = %+v, want 1 HELD", meState.Notifications)
	}

	// Creator cannot tag others into a private thread (Master Plan 8.1).
	privOwn, _ := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA), Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE, Title: "Private no-tag",
	})
	_, err = env.svc.Tag(ctxAs(memAlice), &v1.TagRequest{Thread: privOwn.GetThread().GetId(), MemberIds: []string{memBob}})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// 10. BranchThread (shared -> shared, shared -> private; private -> shared rejected).
	brShared, err := env.svc.BranchThread(ctxAs(memBob), &v1.BranchThreadRequest{
		FromThread: thr.GetId(), FromSeq: m1.GetSeq(), Title: "Branched Shared",
	})
	if err != nil || brShared.GetThread().GetParentThreadId() != thr.GetId() || brShared.GetThread().GetParentSeq() != m1.GetSeq() {
		t.Fatalf("BranchThread = (%+v, %v)", brShared, err)
	}
	_, err = env.svc.BranchThread(ctxAs(memAlice), &v1.BranchThreadRequest{
		FromThread: privOwn.GetThread().GetId(), Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
	})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// 11. MarkDone.
	doneResp, err := env.svc.MarkDone(ctxAs(memAlice), &v1.MarkDoneRequest{ThreadId: thr.GetId()})
	if err != nil || doneResp.GetThread().GetStatus() != v1.ThreadStatus_THREAD_STATUS_DONE {
		t.Fatalf("MarkDone = (%+v, %v)", doneResp, err)
	}

	// 12. ListThreads pagination & status filter.
	ltDone, err := env.svc.ListThreads(ctxAs(memAlice), &v1.ListThreadsRequest{
		ProjectId: testProjA, Status: []v1.ThreadStatus{v1.ThreadStatus_THREAD_STATUS_DONE}, PageSize: 1,
	})
	if err != nil || len(ltDone.GetThreads()) != 1 || ltDone.GetThreads()[0].GetId() != thr.GetId() {
		t.Fatalf("ListThreads(DONE) = (%+v, %v)", ltDone, err)
	}

	// 13. GetHistory pagination (`before_seq` + `has_more`).
	h1, err := env.svc.GetHistory(ctxAs(memAlice), &v1.GetHistoryRequest{Thread: thr.GetId(), Limit: 1})
	if err != nil || len(h1.GetMessages()) != 1 || !h1.GetHasMore() {
		t.Fatalf("GetHistory page 1 = (%+v, %v)", h1, err)
	}
	h2, err := env.svc.GetHistory(ctxAs(memAlice), &v1.GetHistoryRequest{
		Thread: thr.GetId(), BeforeSeq: h1.GetMessages()[0].GetSeq(), Limit: 10,
	})
	if err != nil || len(h2.GetMessages()) != 1 || h2.GetHasMore() || h2.GetMessages()[0].GetId() != m1.GetId() {
		t.Fatalf("GetHistory page 2 = (%+v, %v)", h2, err)
	}

	// 14. Continue & Restart on an Interrupted thread (matching recovery.go PascalCase 'Interrupted').
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(env.ctx, `UPDATE thread SET status = 'Interrupted' WHERE id = ?`, thr.GetId())
		return err
	}); err != nil {
		t.Fatalf("set thread Interrupted: %v", err)
	}
	contResp, err := env.svc.Continue(ctxAs(memAlice), &v1.ContinueRequest{
		Thread: thr.GetId(), Note: proto.String("checked git push"),
	})
	if err != nil || contResp.GetTurnId() != "trn_resumed_01" {
		t.Fatalf("Continue = (%+v, %v)", contResp, err)
	}
	// Continuing again when no longer interrupted fails.
	_, err = env.svc.Continue(ctxAs(memAlice), &v1.ContinueRequest{Thread: thr.GetId()})
	assertWireError(t, err, connect.CodeInvalidArgument, "")

	// Restart on Interrupted thread.
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(env.ctx, `UPDATE thread SET status = 'Interrupted' WHERE id = ?`, thr.GetId())
		return err
	}); err != nil {
		t.Fatalf("set thread Interrupted for Restart: %v", err)
	}
	restResp, err := env.svc.Restart(ctxAs(memBob), &v1.RestartRequest{Thread: thr.GetId()})
	if err != nil || restResp.GetTurnId() != "trn_resumed_01" {
		t.Fatalf("Restart = (%+v, %v)", restResp, err)
	}

	// 15. ResolveSideEffect via real outbox.Engine.
	var planned outbox.SideEffect
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		var perr error
		planned, perr = env.outbox.Plan(env.ctx, w, outbox.PlanRequest{
			OriginKind:     "turn",
			OriginID:       "trn_se_1",
			ThreadID:       thr.GetId(),
			InitiatorID:    memAlice,
			Kind:           outbox.KindGitPush,
			Target:         "origin/main",
			IdemKey:        "idem_se_1",
			Payload:        []byte(`{"ref":"main"}`),
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("plan side effect: %v", err)
	}
	resSE, err := env.svc.ResolveSideEffect(ctxAs(memAlice), &v1.ResolveSideEffectRequest{
		Id:     planned.ID,
		Action: v1.SideEffectAction_SIDE_EFFECT_ACTION_CHECKED_DONE,
	})
	if err != nil || resSE.GetSideEffect().GetState() != v1.SideEffectState_SIDE_EFFECT_STATE_CONFIRMED {
		t.Fatalf("ResolveSideEffect = (%+v, %v)", resSE, err)
	}

	// 16. SignOffRelease (R6): non-release_manager denied with release_manager_required; release_manager signs off!
	const signOffID = "apr_01REL000000000000000001"
	const relJobID = "job_01REL000000000000000001"
	nowMs := env.now().UnixMilli()
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(env.ctx, `
			INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
			VALUES (?, '', 'release', ?, 'pending', ?)`,
			signOffID, relJobID, nowMs+int64(24*time.Hour/time.Millisecond)); err != nil {
			return err
		}
		_, err := w.ExecContext(env.ctx, `
			INSERT INTO build_job (id, kind, project_id, thread_id, turn_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s, build_number, signing, approval_ref_id)
			VALUES (?, 'release', ?, ?, 'trn_rel', ?, 'normal', 'Held', ?, 'fastlane release', 600, 42, '{"app_key":"app-ios","version":"1.2.0"}', ?)`,
			relJobID, testProjA, thr.GetId(), memAlice, nowMs, signOffID)
		return err
	}); err != nil {
		t.Fatalf("seed release signoff: %v", err)
	}

	// Alice (not release_manager) gets permission_denied/release_manager_required.
	_, err = env.svc.SignOffRelease(ctxAs(memAlice), &v1.SignOffReleaseRequest{
		RequestId: signOffID, Decision: v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonReleaseManagerRequired)

	// memRM (holds release_manager) signs off -> SIGNED_OFF and build_job moves Held -> Queued!
	soResp, err := env.svc.SignOffRelease(ctxAs(memRM), &v1.SignOffReleaseRequest{
		RequestId: signOffID,
		Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
		Note:      "QA passed",
	})
	if err != nil || soResp.GetRequest().GetState() != v1.SignOffState_SIGN_OFF_STATE_SIGNED_OFF || len(soResp.GetRequest().GetSigners()) != 1 {
		t.Fatalf("SignOffRelease = (%+v, %v)", soResp, err)
	}
	var jobState string
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		return r.QueryRowContext(env.ctx, `SELECT state FROM build_job WHERE id = ?`, relJobID).Scan(&jobState)
	}); err != nil || jobState != "Queued" {
		t.Fatalf("build_job state after sign-off = %q (err=%v), want Queued", jobState, err)
	}

	// 17. Replay the ENTIRE rich thread event history through reducers.ReduceThread!
	state, _ := replayThreadThroughReducer(t, env.store, thr)
	if state.Thread.Title != "Renamed Feature Thread" {
		t.Fatalf("reduced title = %q", state.Thread.Title)
	}
	if state.CatchUp == nil || state.CatchUp.Version != 2 || state.CatchUp.Text != "v2 summary" {
		t.Fatalf("reduced catch_up = %+v", state.CatchUp)
	}
	if len(state.Decisions) != 1 || state.Decisions[0].What != "Use SQLite WAL" {
		t.Fatalf("reduced decisions = %+v", state.Decisions)
	}
	if len(state.Signoffs) != 1 || state.Signoffs[0].State != v1.SignOffState_SIGN_OFF_STATE_SIGNED_OFF.String() {
		t.Fatalf("reduced signoffs = %+v", state.Signoffs)
	}
}

func TestWithdrawAllQueued_DeactivationPreservesOtherMembers(t *testing.T) {
	env := newTestEnv(t)

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA), Title: "Deactivation Queue Test",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thr := created.GetThread()

	a1, _ := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{Thread: thr.GetId(), ClientMsgId: "d1", Text: "alice 1"})
	b1, _ := env.svc.SendMessage(ctxAs(memBob), &v1.SendMessageRequest{Thread: thr.GetId(), ClientMsgId: "d2", Text: "bob 1"})
	a2, _ := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{Thread: thr.GetId(), ClientMsgId: "d3", Text: "alice 2"})
	b2, _ := env.svc.SendMessage(ctxAs(memBob), &v1.SendMessageRequest{Thread: thr.GetId(), ClientMsgId: "d4", Text: "bob 2"})

	n, err := env.svc.WithdrawAllQueued(env.ctx, memAlice, "member_deactivated")
	if err != nil || n != 2 {
		t.Fatalf("WithdrawAllQueued = (%d, %v), want 2", n, err)
	}

	// Bob's messages keep their exact order; Alice's remain in history as WITHDRAWN!
	snap := env.svc.QueueSnapshot(thr.GetId())
	if !slices.Equal(snap, []string{b1.GetMessage().GetId(), b2.GetMessage().GetId()}) {
		t.Fatalf("QueueSnapshot after deactivation = %v, want [%s, %s]", snap, b1.GetMessage().GetId(), b2.GetMessage().GetId())
	}
	state, _ := replayThreadThroughReducer(t, env.store, thr)
	if len(state.Queued) != 2 || state.Queued[0].ID != b1.GetMessage().GetId() || state.Queued[1].ID != b2.GetMessage().GetId() {
		t.Fatalf("reduced queued after deactivation = %+v", state.Queued)
	}
	for _, m := range state.Messages {
		if m.ID == a1.GetMessage().GetId() || m.ID == a2.GetMessage().GetId() {
			if m.State != v1.MessageState_MESSAGE_STATE_WITHDRAWN.String() {
				t.Fatalf("deactivated Alice msg %s state = %q, want WITHDRAWN", m.ID, m.State)
			}
		}
	}
}

type staticTokenVerifier struct {
	sessions map[string]identity.Session
}

func (v staticTokenVerifier) VerifyAccessToken(_ context.Context, token string) (identity.Session, error) {
	if s, ok := v.sessions[token]; ok {
		return s, nil
	}
	return identity.Session{}, api.ErrUnauthenticated(api.ReasonTokenExpired, "invalid token")
}

func TestAPIServerIntegration_ConnectWireAndCanonicalErrors(t *testing.T) {
	env := newTestEnv(t)

	tokens := staticTokenVerifier{
		sessions: map[string]identity.Session{
			"tok_alice": {MemberID: memAlice, DeviceID: "dev_alice", ClientKind: identity.ClientKindMacOS},
			"tok_owner": {MemberID: memOwner, DeviceID: "dev_owner", ClientKind: identity.ClientKindMacOS},
		},
	}

	srv, err := api.NewServer(api.Config{Profile: limits.Lean}, api.Deps{
		Store:  env.store,
		Tokens: tokens,
		Now:    env.now,
	})
	if err != nil {
		t.Fatalf("api.NewServer: %v", err)
	}
	srv.Register(func(cs *connect.Server) {
		guildhallv1connect.RegisterThreadServiceHandler(cs, env.svc)
	})

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	clientFor := func(tok string) guildhallv1connect.ThreadServiceClient {
		hc := &http.Client{
			Transport: authRoundTripper{base: ts.Client().Transport, token: tok},
		}
		return guildhallv1connect.NewThreadServiceClient(
			connect.NewClient(connecthttp.NewTransport(hc, ts.URL+"/rpc")),
		)
	}

	aliceClient := clientFor("tok_alice")
	ownerClient := clientFor("tok_owner")

	// Alice creates a private thread over Connect HTTP!
	cResp, err := aliceClient.CreateThread(env.ctx, &v1.CreateThreadRequest{
		IdempotencyKey: "http_create_1",
		ProjectId:      proto.String(testProjA),
		Visibility:     v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
		Title:          "HTTP Private Thread",
	})
	if err != nil {
		t.Fatalf("HTTP CreateThread: %v", err)
	}
	thrID := cResp.GetThread().GetId()

	// Alice sends a message over Connect HTTP.
	mResp, err := aliceClient.SendMessage(env.ctx, &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "http_msg_1",
		Text:        "hello over connect",
	})
	if err != nil || mResp.GetMessage().GetSeq() != 1 {
		t.Fatalf("HTTP SendMessage: (%+v, %v)", mResp, err)
	}

	// Duplicate client_msg_id over HTTP returns already_exists/client_msg_id cleanly (never scrubbed!).
	_, err = aliceClient.SendMessage(env.ctx, &v1.SendMessageRequest{
		Thread:      thrID,
		ClientMsgId: "http_msg_1",
		Text:        "hello over connect",
	})
	if err == nil || connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("HTTP duplicate code = %v, want already_exists (err=%v)", connect.CodeOf(err), err)
	}
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonClientMsgID {
		t.Fatalf("HTTP duplicate detail = (%+v, %v), want reason=%q", det, ok, api.ReasonClientMsgID)
	}

	// Owner calling GetThread over Connect HTTP gets permission_denied/private_thread cleanly!
	_, err = ownerClient.GetThread(env.ctx, &v1.GetThreadRequest{ThreadId: thrID})
	if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("HTTP owner GetThread code = %v, want permission_denied (err=%v)", connect.CodeOf(err), err)
	}
	if det, ok := api.ExtractErrorDetail(err); !ok || det.GetReason() != api.ReasonPrivateThread {
		t.Fatalf("HTTP owner GetThread detail = (%+v, %v), want reason=%q", det, ok, api.ReasonPrivateThread)
	}
}

func TestKillSwitch_ReloadQueues_BuildSnapshot_AndPrivateAuditPrivacy(t *testing.T) {
	var killOn bool
	env := newTestEnv(t, envOpts{
		cfg: relay.Config{
			Profile:           limits.Lean,
			QueueMaxPerThread: 999, // MUST clamp to Lean cap (20); config may lower, never raise!
			MaxTextBytes:      1 << 20,
			MaxAttachments:    99,
		},
		killSwitch: func(_ context.Context, _ string) bool { return killOn },
	})

	// 1. Verify profile cap clamping (AGENTS.md §3: config may lower a cap, never raise it).
	cfg := env.svc.Config()
	if cfg.QueueMaxPerThread != relay.DefaultQueueMaxLean {
		t.Fatalf("Lean QueueMaxPerThread = %d, want %d", cfg.QueueMaxPerThread, relay.DefaultQueueMaxLean)
	}
	if cfg.MaxTextBytes != relay.DefaultMaxTextBytes {
		t.Fatalf("MaxTextBytes = %d, want %d", cfg.MaxTextBytes, relay.DefaultMaxTextBytes)
	}
	if cfg.MaxAttachments != relay.DefaultMaxAttachments {
		t.Fatalf("MaxAttachments = %d, want %d", cfg.MaxAttachments, relay.DefaultMaxAttachments)
	}

	// Lowering a cap IS respected; standard profile allows up to 50.
	svcLow, err := relay.New(env.ctx, relay.Config{
		Profile:           limits.Standard,
		QueueMaxPerThread: 5,
	}, relay.Deps{Store: env.store, Policy: env.policy})
	if err != nil {
		t.Fatalf("relay.New(low): %v", err)
	}
	if svcLow.Config().QueueMaxPerThread != 5 {
		t.Fatalf("lowered QueueMaxPerThread = %d, want 5", svcLow.Config().QueueMaxPerThread)
	}
	svcStd, err := relay.New(env.ctx, relay.Config{
		Profile:           limits.Standard,
		QueueMaxPerThread: 999,
	}, relay.Deps{Store: env.store, Policy: env.policy})
	if err != nil {
		t.Fatalf("relay.New(standard): %v", err)
	}
	if svcStd.Config().QueueMaxPerThread != relay.DefaultQueueMaxStandardPlus {
		t.Fatalf("Standard clamped QueueMaxPerThread = %d, want %d", svcStd.Config().QueueMaxPerThread, relay.DefaultQueueMaxStandardPlus)
	}

	// 2. Shared thread + queued messages + simulated hub restart (ReloadQueues) + BuildThreadSnapshot.
	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId: proto.String(testProjA),
		Title:     "Snapshot & Restart Thread",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thrID := created.GetThread().GetId()

	m1, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: thrID, ClientMsgId: "rs_1", Text: "first queued message",
	})
	if err != nil {
		t.Fatalf("SendMessage 1: %v", err)
	}
	m2, err := env.svc.SendMessage(ctxAs(memBob), &v1.SendMessageRequest{
		Thread: thrID, ClientMsgId: "rs_2", Text: "second queued message",
	})
	if err != nil {
		t.Fatalf("SendMessage 2: %v", err)
	}

	// Construct a fresh relay.Service on the same SQLite DB -> ReloadQueues rebuilds exact queue order.
	restarted, err := relay.New(env.ctx, relay.Config{Profile: limits.Lean}, relay.Deps{
		Store:  env.store,
		Policy: env.policy,
		Audit:  env.audit,
		Now:    env.now,
	})
	if err != nil {
		t.Fatalf("relay.New(restarted): %v", err)
	}
	gotQueue := restarted.QueueSnapshot(thrID)
	wantQueue := []string{m1.GetMessage().GetId(), m2.GetMessage().GetId()}
	if !slices.Equal(gotQueue, wantQueue) {
		t.Fatalf("ReloadQueues QueueSnapshot = %v, want %v", gotQueue, wantQueue)
	}

	snap, snapSeq, err := restarted.BuildThreadSnapshot(env.ctx, thrID, 50)
	if err != nil {
		t.Fatalf("BuildThreadSnapshot: %v", err)
	}
	if snap.GetThread().GetId() != thrID || snapSeq != 2 || len(snap.GetMessages()) != 2 || len(snap.GetQueued()) != 2 {
		t.Fatalf("BuildThreadSnapshot = thread:%s seq:%d msgs:%d queued:%d", snap.GetThread().GetId(), snapSeq, len(snap.GetMessages()), len(snap.GetQueued()))
	}

	// 3. KillSwitch blocks SendMessage, Continue, and Restart with failed_precondition/kill_switch.
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(env.ctx, `UPDATE thread SET status = 'Interrupted' WHERE id = ?`, thrID)
		return err
	}); err != nil {
		t.Fatalf("mark interrupted: %v", err)
	}
	killOn = true
	_, err = env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: thrID, ClientMsgId: "ks_1", Text: "blocked by kill switch",
	})
	assertWireError(t, err, connect.CodeFailedPrecondition, api.ReasonKillSwitch)
	_, err = env.svc.Continue(ctxAs(memAlice), &v1.ContinueRequest{Thread: thrID})
	assertWireError(t, err, connect.CodeFailedPrecondition, api.ReasonKillSwitch)
	_, err = env.svc.Restart(ctxAs(memAlice), &v1.RestartRequest{Thread: thrID})
	assertWireError(t, err, connect.CodeFailedPrecondition, api.ReasonKillSwitch)
	killOn = false

	// 4. Private-thread audit privacy: neither title nor message text may appear in audit table.
	const secretTitle = "TOP_SECRET_PRIVATE_TITLE_XYZ"
	const secretRenamed = "TOP_SECRET_RENAMED_TITLE_999"
	const secretPrompt = "SUPER_SECRET_PRIVATE_PROMPT_ABC"
	const secretComment = "SUPER_SECRET_PRIVATE_COMMENT_DEF"

	priv, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
		Title:      secretTitle,
	})
	if err != nil {
		t.Fatalf("CreateThread(private): %v", err)
	}
	privID := priv.GetThread().GetId()
	pm, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: privID, ClientMsgId: "priv_sec_1", Text: secretPrompt,
	})
	if err != nil {
		t.Fatalf("SendMessage(private): %v", err)
	}
	if _, err := env.svc.RenameThread(ctxAs(memAlice), &v1.RenameThreadRequest{
		ThreadId: privID, Title: secretRenamed,
	}); err != nil {
		t.Fatalf("RenameThread(private): %v", err)
	}
	if _, err := env.svc.AddComment(ctxAs(memAlice), &v1.AddCommentRequest{
		ThreadId: privID, ReplyToId: pm.GetMessage().GetId(), Text: secretComment,
	}); err != nil {
		t.Fatalf("AddComment(private): %v", err)
	}

	var auditRows int
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(env.ctx, `SELECT action, COALESCE(details, '') FROM audit WHERE target = ?`, privID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var action, details string
			if err := rows.Scan(&action, &details); err != nil {
				return err
			}
			auditRows++
			for _, forbidden := range []string{secretTitle, secretRenamed, secretPrompt, secretComment} {
				if strings.Contains(details, forbidden) {
					t.Errorf("audit row %q leaked private-thread content %q in details: %s", action, forbidden, details)
				}
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("scan audit table: %v", err)
	}
	if auditRows < 3 {
		t.Fatalf("expected >= 3 audit rows for private thread operations, got %d", auditRows)
	}
}

type authRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (a authRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	cp := r.Clone(r.Context())
	cp.Header.Set("Authorization", "Bearer "+a.token)
	base := a.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(cp)
}
