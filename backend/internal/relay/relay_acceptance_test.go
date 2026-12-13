package relay_test

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// TestAcceptance1_TenConcurrentSendersDeterministicOrder verifies WP-101 Acceptance 1:
// 10 concurrent senders posting to one shared thread receive one strictly deterministic,
// gapless total order verified identically across RPC acks, SQLite message rows, SQLite events,
// and reducers.ReduceThread.
func TestAcceptance1_TenConcurrentSendersDeterministicOrder(t *testing.T) {
	env := newTestEnv(t, envOpts{
		cfg: relay.Config{
			Profile: limits.Standard, // queue cap 50 so 10 senders x 3 msgs = 30 all queue cleanly
		},
	})

	// Seed 10 concurrent project members in Alpha.
	const numSenders = 10
	const msgsPerSender = 3
	const totalMsgs = numSenders * msgsPerSender
	senderIDs := make([]string, numSenders)
	senderNames := make([]string, numSenders)

	err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		nowMs := env.now().UnixMilli()
		for i := 0; i < numSenders; i++ {
			id := fmt.Sprintf("mem_01SENDER0000000000000%02d", i)
			name := fmt.Sprintf("SenderPerson%02d", i)
			senderIDs[i] = id
			senderNames[i] = name
			if _, err := w.ExecContext(env.ctx,
				`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES (?, ?, ?, 'en', 'active')`,
				id, fmt.Sprintf("ou_sender_%02d", i), name); err != nil {
				return err
			}
			if _, err := w.ExecContext(env.ctx,
				`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES (?, 'member', 'all', 'seed', ?, 'test')`,
				id, nowMs); err != nil {
				return err
			}
			if _, err := w.ExecContext(env.ctx,
				`INSERT INTO project_member (project_id, member_id) VALUES (?, ?)`,
				testProjA, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed 10 senders: %v", err)
	}

	created, err := env.svc.CreateThread(ctxAs(senderIDs[0]), &v1.CreateThreadRequest{
		ProjectId:  proto.String(testProjA),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:      "10-sender concurrency thread",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thr := created.GetThread()

	// Fire all 10 senders concurrently behind a start barrier.
	startCh := make(chan struct{})
	type ackResult struct {
		msg *v1.Message
		err error
	}
	resCh := make(chan ackResult, totalMsgs)
	var wg sync.WaitGroup
	for sIdx := 0; sIdx < numSenders; sIdx++ {
		sender := senderIDs[sIdx]
		wg.Add(1)
		go func(idx int, mid string) {
			defer wg.Done()
			<-startCh
			for m := 0; m < msgsPerSender; m++ {
				resp, serr := env.svc.SendMessage(ctxAs(mid), &v1.SendMessageRequest{
					Thread:      thr.GetId(),
					ClientMsgId: fmt.Sprintf("cm_%02d_%02d", idx, m),
					Text:        fmt.Sprintf("concurrent prompt from slot %d #%d", idx, m),
					Mode:        v1.MessageMode_MESSAGE_MODE_QUEUE,
				})
				if serr != nil {
					resCh <- ackResult{err: serr}
					return
				}
				resCh <- ackResult{msg: resp.GetMessage()}
			}
		}(sIdx, sender)
	}
	close(startCh)
	wg.Wait()
	close(resCh)

	acks := make([]*v1.Message, 0, totalMsgs)
	for r := range resCh {
		if r.err != nil {
			t.Fatalf("concurrent SendMessage failed: %v", r.err)
		}
		acks = append(acks, r.msg)
	}
	if len(acks) != totalMsgs {
		t.Fatalf("got %d acks, want %d", len(acks), totalMsgs)
	}

	// Sort acks by seq and assert strictly gapless 1..totalMsgs.
	sort.Slice(acks, func(i, j int) bool { return acks[i].GetSeq() < acks[j].GetSeq() })
	for i, m := range acks {
		wantSeq := int64(i + 1)
		if m.GetSeq() != wantSeq {
			t.Fatalf("ack[%d].Seq = %d, want %d (gapless total order violated)", i, m.GetSeq(), wantSeq)
		}
	}

	// Replay every committed thread event through reducers.ReduceThread and verify 100% agreement!
	state, events := replayThreadThroughReducer(t, env.store, thr)
	if len(events) != totalMsgs {
		t.Fatalf("event count = %d, want %d", len(events), totalMsgs)
	}
	if state.LastSeq != int64(totalMsgs) {
		t.Fatalf("reduced LastSeq = %d, want %d", state.LastSeq, totalMsgs)
	}
	if len(state.Messages) != totalMsgs || len(state.Queued) != totalMsgs {
		t.Fatalf("reduced messages=%d queued=%d, want %d/%d", len(state.Messages), len(state.Queued), totalMsgs, totalMsgs)
	}
	if state.Thread.QueuedMessages != int32(totalMsgs) {
		t.Fatalf("reduced Thread.QueuedMessages = %d, want %d", state.Thread.QueuedMessages, totalMsgs)
	}
	for i, m := range acks {
		rm := state.Messages[i]
		qm := state.Queued[i]
		if rm.ID != m.GetId() || rm.Seq != m.GetSeq() || rm.SenderID != m.GetSenderId() || rm.Text != m.GetText() {
			t.Fatalf("reduced Messages[%d] = %+v, want %+v", i, rm, m)
		}
		if qm.ID != m.GetId() || qm.Seq != m.GetSeq() {
			t.Fatalf("reduced Queued[%d] = %+v, want ID=%s Seq=%d", i, qm, m.GetId(), m.GetSeq())
		}
	}

	// Verify SQLite GetHistory returns the exact same deterministic order.
	hist, err := env.svc.GetHistory(ctxAs(senderIDs[0]), &v1.GetHistoryRequest{
		Thread: thr.GetId(),
		Limit:  100,
	})
	if err != nil {
		t.Fatalf("GetHistory: %v", err)
	}
	if len(hist.GetMessages()) != totalMsgs || hist.GetHasMore() {
		t.Fatalf("GetHistory len=%d hasMore=%v, want %d/false", len(hist.GetMessages()), hist.GetHasMore(), totalMsgs)
	}
	for i, m := range acks {
		if hist.GetMessages()[i].GetId() != m.GetId() || hist.GetMessages()[i].GetSeq() != m.GetSeq() {
			t.Fatalf("history[%d] mismatch: got (%s,%d) want (%s,%d)",
				i, hist.GetMessages()[i].GetId(), hist.GetMessages()[i].GetSeq(), m.GetId(), m.GetSeq())
		}
	}

	// Verify multi-sender conflict hint was attached on Offer and contains ZERO sender names or IDs!
	lastOffer, ok := env.turns.lastOffer()
	if !ok {
		t.Fatalf("expected TurnScheduler.Offer calls")
	}
	if lastOffer.ConflictHint == "" {
		t.Fatalf("expected non-empty multi-sender ConflictHint on Offer")
	}
	for i := 0; i < numSenders; i++ {
		if strings.Contains(lastOffer.ConflictHint, senderIDs[i]) || strings.Contains(lastOffer.ConflictHint, senderNames[i]) {
			t.Fatalf("ConflictHint leaked sender identity: %q", lastOffer.ConflictHint)
		}
	}
}

// TestAcceptance2_EditAndWithdrawQueuedLifecycleAndRace verifies WP-101 Acceptance 2:
// - EditQueuedMessage and WithdrawQueuedMessage succeed by sender while queued.
// - Both fail for another member (permission_denied/role).
// - Both fail after turn starts (aborted/version_conflict carrying IN_TURN message).
// - Concurrent race between WithdrawQueuedMessage and ClaimQueuedBatchTx always has strictly one winner.
func TestAcceptance2_EditAndWithdrawQueuedLifecycleAndRace(t *testing.T) {
	env := newTestEnv(t)

	created, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId:  proto.String(testProjA),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_SHARED,
		Title:      "Edit & Withdraw Lifecycle",
	})
	if err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	thr := created.GetThread()

	// Alice queues two messages; Bob queues one.
	m1Resp, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: thr.GetId(), ClientMsgId: "c1", Text: "original prompt 1",
	})
	if err != nil {
		t.Fatalf("SendMessage m1: %v", err)
	}
	m2Resp, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread: thr.GetId(), ClientMsgId: "c2", Text: "original prompt 2",
	})
	if err != nil {
		t.Fatalf("SendMessage m2: %v", err)
	}
	m1 := m1Resp.GetMessage()
	m2 := m2Resp.GetMessage()

	// Another member (Bob) cannot edit or withdraw Alice's queued message.
	_, err = env.svc.EditQueuedMessage(ctxAs(memBob), &v1.EditQueuedMessageRequest{
		MessageId: m1.GetId(), Text: "bob hijack",
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)

	_, err = env.svc.WithdrawQueuedMessage(ctxAs(memBob), &v1.WithdrawQueuedMessageRequest{
		MessageId: m1.GetId(),
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)

	// Even a project lead or admin cannot edit/withdraw another sender's queued message!
	_, err = env.svc.EditQueuedMessage(ctxAs(memLead), &v1.EditQueuedMessageRequest{
		MessageId: m1.GetId(), Text: "lead edit",
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)

	_, err = env.svc.WithdrawQueuedMessage(ctxAs(memLead), &v1.WithdrawQueuedMessageRequest{
		MessageId: m1.GetId(),
	})
	assertWireError(t, err, connect.CodePermissionDenied, api.ReasonRole)

	// Sender (Alice) edits m1 while queued -> succeeds, preserves original seq!
	editResp, err := env.svc.EditQueuedMessage(ctxAs(memAlice), &v1.EditQueuedMessageRequest{
		IdempotencyKey: "edit_1",
		MessageId:      m1.GetId(),
		Text:           "edited prompt 1",
	})
	if err != nil {
		t.Fatalf("EditQueuedMessage by sender: %v", err)
	}
	if editResp.GetMessage().GetText() != "edited prompt 1" || editResp.GetMessage().GetSeq() != m1.GetSeq() {
		t.Fatalf("edited message = %+v, want text='edited prompt 1' seq=%d", editResp.GetMessage(), m1.GetSeq())
	}

	// Sender (Alice) withdraws m2 while queued -> succeeds, state = WITHDRAWN.
	wdResp, err := env.svc.WithdrawQueuedMessage(ctxAs(memAlice), &v1.WithdrawQueuedMessageRequest{
		IdempotencyKey: "wd_2",
		MessageId:      m2.GetId(),
	})
	if err != nil {
		t.Fatalf("WithdrawQueuedMessage by sender: %v", err)
	}
	if wdResp.GetMessage().GetState() != v1.MessageState_MESSAGE_STATE_WITHDRAWN {
		t.Fatalf("withdrawn state = %v, want WITHDRAWN", wdResp.GetMessage().GetState())
	}

	// Verify reducer state reflects edit on m1 and withdrawal of m2 cleanly.
	state, _ := replayThreadThroughReducer(t, env.store, thr)
	if len(state.Queued) != 1 || state.Queued[0].ID != m1.GetId() || state.Queued[0].Text != "edited prompt 1" {
		t.Fatalf("reduced queued after edit+withdraw = %+v", state.Queued)
	}

	// Turn starts on m1 (moves m1 to IN_TURN via ClaimQueuedBatchTx).
	batch, claimed, err := env.svc.ClaimQueuedBatchTx(env.ctx, thr.GetId(), "trn_01ACTIVE")
	if err != nil || !claimed {
		t.Fatalf("ClaimQueuedBatchTx: claimed=%v err=%v", claimed, err)
	}
	if len(batch.Messages) != 1 || batch.Messages[0].GetId() != m1.GetId() {
		t.Fatalf("claimed batch = %+v, want m1", batch)
	}

	// After turn starts: BOTH EditQueuedMessage and WithdrawQueuedMessage by sender MUST FAIL!
	_, err = env.svc.EditQueuedMessage(ctxAs(memAlice), &v1.EditQueuedMessageRequest{
		MessageId: m1.GetId(), Text: "too late edit",
	})
	det := assertWireError(t, err, connect.CodeAborted, api.ReasonVersionConflict)
	if det.GetCurrentEntityType() != "guildhall.v1.Message" {
		t.Fatalf("edit conflict CurrentEntityType = %q", det.GetCurrentEntityType())
	}
	var curMsg v1.Message
	if uerr := proto.Unmarshal(det.GetCurrentEntity(), &curMsg); uerr != nil || curMsg.GetState() != v1.MessageState_MESSAGE_STATE_IN_TURN {
		t.Fatalf("edit conflict entity = (%+v, err=%v), want IN_TURN", &curMsg, uerr)
	}

	_, err = env.svc.WithdrawQueuedMessage(ctxAs(memAlice), &v1.WithdrawQueuedMessageRequest{
		MessageId: m1.GetId(),
	})
	assertWireError(t, err, connect.CodeAborted, api.ReasonVersionConflict)

	// Race test: WithdrawQueuedMessage vs ClaimQueuedBatchTx — strictly one MUST win every single time!
	for iter := 0; iter < 20; iter++ {
		sent, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
			Thread:      thr.GetId(),
			ClientMsgId: fmt.Sprintf("race_%d", iter),
			Text:        fmt.Sprintf("race prompt %d", iter),
		})
		if err != nil {
			t.Fatalf("race iter %d SendMessage: %v", iter, err)
		}
		raceMsgID := sent.GetMessage().GetId()

		gate := make(chan struct{})
		var (
			wg       sync.WaitGroup
			wdErr    error
			claimOK  bool
			claimErr error
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-gate
			_, wdErr = env.svc.WithdrawQueuedMessage(ctxAs(memAlice), &v1.WithdrawQueuedMessageRequest{
				MessageId: raceMsgID,
			})
		}()
		go func() {
			defer wg.Done()
			<-gate
			_, claimOK, claimErr = env.svc.ClaimQueuedBatchTx(env.ctx, thr.GetId(), fmt.Sprintf("trn_race_%d", iter))
		}()
		close(gate)
		wg.Wait()

		if claimErr != nil {
			t.Fatalf("race iter %d ClaimQueuedBatchTx unexpected err: %v", iter, claimErr)
		}
		wdSucceeded := (wdErr == nil)
		if wdSucceeded == claimOK {
			t.Fatalf("race iter %d: BOTH or NEITHER won! withdrawSucceeded=%v claimSucceeded=%v wdErr=%v",
				iter, wdSucceeded, claimOK, wdErr)
		}
		if !wdSucceeded {
			assertWireError(t, wdErr, connect.CodeAborted, api.ReasonVersionConflict)
		}
	}
}

// TestAcceptance3_PrivateThreadCreatorOnlyAcrossEveryRPC verifies WP-101 Acceptance 3 and §0.2 items 7 & 22:
// An admin, a super_admin, AND the owner (plus executive & release_manager) each receive
// `permission_denied/private_thread` on another member's private thread across EVERY SINGLE
// ThreadService RPC, and ListThreads never leaks private threads to any non-creator.
func TestAcceptance3_PrivateThreadCreatorOnlyAcrossEveryRPC(t *testing.T) {
	env := newTestEnv(t, envOpts{withOutbox: true})

	const secretTitle = "TopSecret-Alice-Private-Salary-Notes"
	const secretText = "Confidential private text nobody else may read"

	// Alice creates a private thread inside project Alpha (worst case: project-scoped private thread).
	privResp, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		ProjectId:  proto.String(testProjA),
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
		Title:      secretTitle,
	})
	if err != nil {
		t.Fatalf("Alice CreateThread(private): %v", err)
	}
	privThr := privResp.GetThread()

	// Alice sends a queued prompt, adds a comment, pins a decision, edits catch-up card.
	msgResp, err := env.svc.SendMessage(ctxAs(memAlice), &v1.SendMessageRequest{
		Thread:      privThr.GetId(),
		ClientMsgId: "alice_priv_1",
		Text:        secretText,
	})
	if err != nil {
		t.Fatalf("Alice SendMessage(private): %v", err)
	}
	privMsg := msgResp.GetMessage()

	if _, err := env.svc.AddComment(ctxAs(memAlice), &v1.AddCommentRequest{
		ThreadId: privThr.GetId(), Text: "alice private comment",
	}); err != nil {
		t.Fatalf("Alice AddComment: %v", err)
	}
	if _, err := env.svc.PinDecision(ctxAs(memAlice), &v1.PinDecisionRequest{
		ThreadId: privThr.GetId(), MessageId: privMsg.GetId(), What: "private decision",
	}); err != nil {
		t.Fatalf("Alice PinDecision: %v", err)
	}
	if _, err := env.svc.EditCatchUpCard(ctxAs(memAlice), &v1.EditCatchUpCardRequest{
		ThreadId: privThr.GetId(), Text: "private summary", ExpectedVersion: 0,
	}); err != nil {
		t.Fatalf("Alice EditCatchUpCard: %v", err)
	}

	// Also seed a side_effect, a Held release sign-off request, and a second Interrupted private thread for Alice.
	const privSideEffectID = "sfx_01PRIV000000000000000001"
	const privSignOffID = "apr_01PRIV000000000000000001"
	const privJobID = "job_01PRIV000000000000000001"
	nowMs := env.now().UnixMilli()
	if err := env.store.Tx(env.ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(env.ctx, `
			INSERT INTO side_effect (id, origin_kind, origin_id, thread_id, initiator_id, kind, target, idem_key, payload_blob, state, attempts, created_at, updated_at)
			VALUES (?, 'turn', 'trn_priv', ?, ?, 'git.push', 'origin/priv', 'idem_priv_se', '{}', 'Uncertain', 1, ?, ?)`,
			privSideEffectID, privThr.GetId(), memAlice, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(env.ctx, `
			INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
			VALUES (?, '', 'release', ?, 'pending', ?)`,
			privSignOffID, privJobID, nowMs+int64(24*time.Hour/time.Millisecond)); err != nil {
			return err
		}
		if _, err := w.ExecContext(env.ctx, `
			INSERT INTO build_job (id, kind, project_id, thread_id, turn_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s, approval_ref_id)
			VALUES (?, 'release', ?, ?, 'trn_priv', ?, 'normal', 'Held', ?, 'fastlane release', 600, ?)`,
			privJobID, testProjA, privThr.GetId(), memAlice, nowMs, privSignOffID); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed private side_effect and signoff: %v", err)
	}

	// Also create a private scratch thread (no project_id) for Alice to verify scratch threads too.
	scratchResp, err := env.svc.CreateThread(ctxAs(memAlice), &v1.CreateThreadRequest{
		Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
		Title:      "Alice Private Scratch",
	})
	if err != nil {
		t.Fatalf("Alice CreateThread(scratch): %v", err)
	}
	scratchThr := scratchResp.GetThread()

	// Make sure every single RPC method on guildhallv1connect.ThreadServiceHandler is covered!
	handlerType := reflect.TypeFor[guildhallv1connect.ThreadServiceHandler]()
	allMethods := make([]string, 0, handlerType.NumMethod())
	for i := 0; i < handlerType.NumMethod(); i++ {
		allMethods = append(allMethods, handlerType.Method(i).Name)
	}
	sort.Strings(allMethods)

	// Privileged non-creators: admin, super_admin, owner (+ executive, release_manager, project lead!).
	nonCreators := []struct {
		label    string
		memberID string
	}{
		{"admin", memAdmin},
		{"super_admin", memSuperAdmin},
		{"owner", memOwner},
		{"executive", memExec},
		{"release_manager", memRM},
		{"project_lead", memLead},
	}

	testedMethods := make(map[string]bool)

	for _, nc := range nonCreators {
		nc := nc
		t.Run("non_creator_"+nc.label, func(t *testing.T) {
			ctx := ctxAs(nc.memberID)

			// 1. ListThreads: must NEVER leak either Alice's project-private or scratch-private thread.
			testedMethods["ListThreads"] = true
			for _, req := range []*v1.ListThreadsRequest{
				{},
				{ProjectId: testProjA},
				{PrivateOnly: true},
				{Query: secretTitle},
				{Query: "Alice"},
			} {
				lr, lerr := env.svc.ListThreads(ctx, req)
				if lerr != nil {
					t.Fatalf("%s ListThreads(%+v) unexpected err: %v", nc.label, req, lerr)
				}
				for _, th := range lr.GetThreads() {
					if th.GetId() == privThr.GetId() || th.GetId() == scratchThr.GetId() {
						t.Fatalf("PRIVACY BREACH: %s saw Alice's private thread %s in ListThreads(%+v)",
							nc.label, th.GetId(), req)
					}
				}
			}

			// 2. CreateThread: creates caller's own private scratch thread; cannot access Alice's.
			testedMethods["CreateThread"] = true
			ownResp, cerr := env.svc.CreateThread(ctx, &v1.CreateThreadRequest{
				Visibility: v1.ThreadVisibility_THREAD_VISIBILITY_PRIVATE,
				Title:      nc.label + " own scratch",
			})
			if cerr != nil || ownResp.GetThread().GetCreatorId() != nc.memberID {
				t.Fatalf("%s CreateThread own scratch failed: %v", nc.label, cerr)
			}

			// 3..23: EVERY thread/entity-targeting RPC MUST return permission_denied/private_thread!
			checks := []struct {
				method string
				call   func() error
			}{
				{"GetThread", func() error {
					_, e := env.svc.GetThread(ctx, &v1.GetThreadRequest{ThreadId: privThr.GetId()})
					return e
				}},
				{"BranchThread", func() error {
					_, e := env.svc.BranchThread(ctx, &v1.BranchThreadRequest{FromThread: privThr.GetId(), Title: "hijack"})
					return e
				}},
				{"RenameThread", func() error {
					_, e := env.svc.RenameThread(ctx, &v1.RenameThreadRequest{ThreadId: privThr.GetId(), Title: "hijack"})
					return e
				}},
				{"MarkDone", func() error {
					_, e := env.svc.MarkDone(ctx, &v1.MarkDoneRequest{ThreadId: privThr.GetId()})
					return e
				}},
				{"MoveToProject", func() error {
					_, e := env.svc.MoveToProject(ctx, &v1.MoveToProjectRequest{Thread: privThr.GetId(), Project: testProjA, Confirm: true})
					return e
				}},
				{"SendMessage", func() error {
					_, e := env.svc.SendMessage(ctx, &v1.SendMessageRequest{Thread: privThr.GetId(), ClientMsgId: "nc_" + nc.label, Text: "peek"})
					return e
				}},
				{"EditQueuedMessage", func() error {
					_, e := env.svc.EditQueuedMessage(ctx, &v1.EditQueuedMessageRequest{MessageId: privMsg.GetId(), Text: "overwrite"})
					return e
				}},
				{"WithdrawQueuedMessage", func() error {
					_, e := env.svc.WithdrawQueuedMessage(ctx, &v1.WithdrawQueuedMessageRequest{MessageId: privMsg.GetId()})
					return e
				}},
				{"StopTurn", func() error {
					_, e := env.svc.StopTurn(ctx, &v1.StopTurnRequest{ThreadId: privThr.GetId()})
					return e
				}},
				{"Continue", func() error {
					_, e := env.svc.Continue(ctx, &v1.ContinueRequest{Thread: privThr.GetId()})
					return e
				}},
				{"Restart", func() error {
					_, e := env.svc.Restart(ctx, &v1.RestartRequest{Thread: privThr.GetId()})
					return e
				}},
				{"ResolveSideEffect", func() error {
					_, e := env.svc.ResolveSideEffect(ctx, &v1.ResolveSideEffectRequest{
						Id:     privSideEffectID,
						Action: v1.SideEffectAction_SIDE_EFFECT_ACTION_DISCARD,
					})
					return e
				}},
				{"AddComment", func() error {
					_, e := env.svc.AddComment(ctx, &v1.AddCommentRequest{ThreadId: privThr.GetId(), Text: "comment"})
					return e
				}},
				{"React", func() error {
					_, e := env.svc.React(ctx, &v1.ReactRequest{MessageId: privMsg.GetId(), Emoji: "👍"})
					return e
				}},
				{"PinDecision", func() error {
					_, e := env.svc.PinDecision(ctx, &v1.PinDecisionRequest{ThreadId: privThr.GetId(), MessageId: privMsg.GetId(), What: "dec"})
					return e
				}},
				{"StarPrompt", func() error {
					_, e := env.svc.StarPrompt(ctx, &v1.StarPromptRequest{MessageId: privMsg.GetId()})
					return e
				}},
				{"GetCatchUpCard", func() error {
					_, e := env.svc.GetCatchUpCard(ctx, &v1.GetCatchUpCardRequest{ThreadId: privThr.GetId()})
					return e
				}},
				{"EditCatchUpCard", func() error {
					_, e := env.svc.EditCatchUpCard(ctx, &v1.EditCatchUpCardRequest{ThreadId: privThr.GetId(), Text: "edited", ExpectedVersion: 1})
					return e
				}},
				{"Tag", func() error {
					_, e := env.svc.Tag(ctx, &v1.TagRequest{Thread: privThr.GetId(), MemberIds: []string{memAlice}})
					return e
				}},
				{"GetHistory", func() error {
					_, e := env.svc.GetHistory(ctx, &v1.GetHistoryRequest{Thread: privThr.GetId(), Limit: 20})
					return e
				}},
				{"SignOffRelease", func() error {
					_, e := env.svc.SignOffRelease(ctx, &v1.SignOffReleaseRequest{
						RequestId: privSignOffID,
						Decision:  v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF,
					})
					return e
				}},
			}

			for _, chk := range checks {
				testedMethods[chk.method] = true
				err := chk.call()
				assertWireError(t, err, connect.CodePermissionDenied, api.ReasonPrivateThread)
			}

			// Also verify scratch private thread (project_id == NULL) rejects GetThread with private_thread.
			_, serr := env.svc.GetThread(ctx, &v1.GetThreadRequest{ThreadId: scratchThr.GetId()})
			assertWireError(t, serr, connect.CodePermissionDenied, api.ReasonPrivateThread)
		})
	}

	// Verify 100% of ThreadServiceHandler methods were tested via reflection!
	for _, m := range allMethods {
		if !testedMethods[m] {
			t.Fatalf("ThreadServiceHandler method %q was NOT covered in private-thread isolation test!", m)
		}
	}

	// Verify audit rows NEVER recorded Alice's private thread title or message text!
	if err := env.store.Read(env.ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(env.ctx, `SELECT action, COALESCE(details, '') FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var actions []string
		for rows.Next() {
			var act, det string
			if err := rows.Scan(&act, &det); err != nil {
				return err
			}
			actions = append(actions, act)
			if strings.Contains(det, secretTitle) || strings.Contains(det, secretText) {
				t.Fatalf("AUDIT LEAK: action %q details leaked private title/text: %s", act, det)
			}
		}
		if !slices.Contains(actions, "thread.private_created") {
			t.Fatalf("expected thread.private_created audit action, got %v", actions)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("inspect audit table: %v", err)
	}
}
