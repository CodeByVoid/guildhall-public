package stream

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func TestUnsubscribeMaxSubsAndTopicIdleDrop(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	v := newStaticVerifier()
	v.add("tok_1", identity.Session{MemberID: "mem_1", DeviceID: "dev_1"})

	ts := newTestServer(t, Config{
		BootID:                  "boot_edge",
		Caps:                    limits.For(limits.Lean, limits.DiskNormal),
		Store:                   st,
		Verifier:                v,
		MaxSubscriptionsPerConn: 2,
		TopicIdleDrop:           60 * time.Millisecond,
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_1", "dev_1")

	c.subscribe("thread:t1", 0)
	_ = c.readFrame(2 * time.Second)
	c.subscribe("thread:t2", 0)
	_ = c.readFrame(2 * time.Second)

	// 3rd subscription exceeds MaxSubscriptionsPerConn=2 -> failed_precondition/profile_limit.
	c.subscribe("thread:t3", 0)
	ef := c.readFrame(2 * time.Second).GetError()
	if ef == nil || ef.GetCode() != "failed_precondition" || ef.GetReason() != "profile_limit" {
		t.Fatalf("expected failed_precondition/profile_limit, got %+v", ef)
	}

	// Re-subscribing to an already subscribed topic is still allowed at the cap.
	c.subscribe("thread:t1", 0)
	if snap := c.readFrame(2 * time.Second).GetSnapshot(); snap == nil || snap.GetTopic() != "thread:t1" {
		t.Fatalf("expected re-subscribe snapshot on t1, got %+v", snap)
	}

	// Unsubscribe from t1 and wait past TopicIdleDrop -> topic hub is freed.
	c.unsubscribe("thread:t1")
	c.ping("after-unsub")
	mustAppendEvent(t, st, "thread:t1", "message.added", &v1.MessagePayload{
		Message: &v1.Message{Id: "m1", ThreadId: "t1", Seq: 1, Text: "while unsubbed"},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ts.hub.Stats().ActiveTopics == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := ts.hub.Stats().ActiveTopics; got != 1 {
		t.Fatalf("ActiveTopics after idle drop = %d, want 1", got)
	}

	// Re-subscribing to t1 with from_seq=0 refills from SQLite at seq=1.
	c.subscribe("thread:t1", 0)
	snap := c.readFrame(2 * time.Second).GetSnapshot()
	if snap == nil || snap.GetTopic() != "thread:t1" || snap.GetSeq() != 1 {
		t.Fatalf("expected refilled Snapshot(t1, seq=1), got %+v", snap)
	}
}

func TestConcurrentSubscribeDuringLiveDeltaStreamIsGapless(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	v := newStaticVerifier()
	for i := 0; i < 8; i++ {
		v.add(fmt.Sprintf("tok_%d", i), identity.Session{
			MemberID: fmt.Sprintf("mem_%d", i),
			DeviceID: fmt.Sprintf("dev_%d", i),
		})
	}

	ts := newTestServer(t, Config{
		BootID:         "boot_conc",
		Caps:           limits.For(limits.Lean, limits.DiskNormal),
		Store:          st,
		Verifier:       v,
		CoalesceWindow: 25 * time.Millisecond,
	})

	const totalEvents = 60
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 1; i <= totalEvents; i++ {
			typ := "agent.text.delta"
			var msg proto.Message = &v1.AgentText{TurnId: "trn_1", ItemId: "itm_1", Text: "a"}
			if i == totalEvents {
				typ = "turn.ended"
				msg = &v1.TurnPayload{Turn: &v1.Turn{Id: "trn_1", ThreadId: "thr_live", State: v1.TurnState_TURN_STATE_COMPLETED}}
			}
			raw, err := EncodePayload(typ, msg, "")
			if err != nil {
				return
			}
			_ = st.Tx(context.Background(), func(w *store.Writer) error {
				_, err := w.AppendEvent(context.Background(), "thread:thr_live", typ, raw)
				return err
			})
			time.Sleep(time.Millisecond)
		}
	}()

	// Join 8 clients at staggered times mid-stream and verify EVERY client sees gapless seqs to totalEvents.
	var readerWG sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		time.Sleep(5 * time.Millisecond)
		readerWG.Add(1)
		go func(idx int) {
			defer readerWG.Done()
			c := dialWS(t, ts.wsURL)
			c.hello(fmt.Sprintf("tok_%d", idx), fmt.Sprintf("dev_%d", idx))
			c.subscribe("thread:thr_live", 0)

			var state = reducers.NewThreadState("thread:thr_live")
			deadline := time.Now().Add(8 * time.Second)
			for state.LastSeq < totalEvents && time.Now().Before(deadline) {
				sf, err := c.readFrameErr(3 * time.Second)
				if err != nil {
					errCh <- fmt.Errorf("client %d at seq %d: %w", idx, state.LastSeq, err)
					return
				}
				prevSeq := state.LastSeq
				state = reducers.ReduceThread(state, sf)
				if state.LastOutcome == reducers.OutcomeGap {
					errCh <- fmt.Errorf("client %d observed gap after seq %d (frame %T)", idx, prevSeq, sf.GetFrame())
					return
				}
				if state.LastOutcome == reducers.OutcomeDuplicate {
					errCh <- fmt.Errorf("client %d observed duplicate at seq %d (frame %T)", idx, prevSeq, sf.GetFrame())
					return
				}
			}
			if state.LastSeq != totalEvents {
				errCh <- fmt.Errorf("client %d ended at seq %d, want %d", idx, state.LastSeq, totalEvents)
			}
		}(i)
	}

	writerWG.Wait()
	readerWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestCodecFormatsUnknownEventsAndPublishEvent(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	v := newStaticVerifier()
	v.add("tok_c", identity.Session{MemberID: "mem_c", DeviceID: "dev_c"})

	ts := newTestServer(t, Config{
		BootID:   "boot_codec",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Store:    st,
		Verifier: v,
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_c", "dev_c")
	c.subscribe("thread:thr_cod", 0)
	state := reducers.ReduceThread(reducers.NewThreadState("thread:thr_cod"), c.readFrame(2*time.Second))

	// 1. Raw protobuf submessage (not wrapped in v1.Event).
	rawSub, err := proto.Marshal(&v1.ThreadInterrupted{
		ThreadId:  "thr_cod",
		Confirmed: []string{"sfx_1"},
		Uncertain: []string{"sfx_2"},
	})
	if err != nil {
		t.Fatalf("marshal sub: %v", err)
	}
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.AppendEvent(context.Background(), "thread:thr_cod", "thread.interrupted", rawSub)
		return err
	}); err != nil {
		t.Fatalf("append raw sub: %v", err)
	}
	f1 := c.readFrame(2 * time.Second)
	if f1.GetEvent().GetThreadInterrupted() == nil || len(f1.GetEvent().GetThreadInterrupted().GetUncertain()) != 1 {
		t.Fatalf("raw submessage decode failed: %+v", f1.GetEvent())
	}
	state = reducers.ReduceThread(state, f1)

	// 2. JSON payload from recovery (`thread.interrupted`).
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.AppendEvent(context.Background(), "thread:thr_cod", "thread.interrupted",
			[]byte(`{"thread_id":"thr_cod","confirmed":["sfx_3"],"uncertain":[]}`))
		return err
	}); err != nil {
		t.Fatalf("append json: %v", err)
	}
	f2 := c.readFrame(2 * time.Second)
	if f2.GetEvent().GetThreadInterrupted() == nil || len(f2.GetEvent().GetThreadInterrupted().GetConfirmed()) != 1 {
		t.Fatalf("JSON thread.interrupted decode failed: %+v", f2.GetEvent())
	}
	state = reducers.ReduceThread(state, f2)

	// 3. Unknown future event type (Dev Plan §2.5 forward compatibility): delivered with Type intact.
	if err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.AppendEvent(context.Background(), "thread:thr_cod", "future.v9.event", []byte(`{"x":1}`))
		return err
	}); err != nil {
		t.Fatalf("append unknown: %v", err)
	}
	f3 := c.readFrame(2 * time.Second)
	if f3.GetEvent().GetType() != "future.v9.event" || f3.GetEvent().GetSeq() != 3 {
		t.Fatalf("unknown future event not preserved: %+v", f3.GetEvent())
	}
	state = reducers.ReduceThread(state, f3)
	if state.LastOutcome != reducers.OutcomeUnknownEvent || state.LastSeq != 3 {
		t.Fatalf("expected OutcomeUnknownEvent at seq 3, got %+v", state.BaseState)
	}

	// 4. Typed PublishEvent helper preserves idempotency_key.
	seq, err := ts.hub.PublishEvent(context.Background(), "thread:thr_cod", &v1.Event{
		Type:           "message.added",
		IdempotencyKey: "idem_xyz",
		Payload: &v1.Event_MessageAdded{
			MessageAdded: &v1.MessagePayload{
				Message: &v1.Message{Id: "msg_4", ThreadId: "thr_cod", Seq: 4, Text: "typed"},
			},
		},
	})
	if err != nil || seq != 4 {
		t.Fatalf("PublishEvent: seq=%d err=%v", seq, err)
	}
	f4 := c.readFrame(2 * time.Second)
	if f4.GetEvent().GetIdempotencyKey() != "idem_xyz" || f4.GetEvent().GetMessageAdded().GetMessage().GetText() != "typed" {
		t.Fatalf("PublishEvent frame mismatch: %+v", f4.GetEvent())
	}
}
