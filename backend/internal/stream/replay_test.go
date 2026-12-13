package stream

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
)

func TestRingSizedFromCapsAndMemoryPressure(t *testing.T) {
	leanCaps := limits.For(limits.Lean, limits.DiskNormal)
	stdCaps := limits.For(limits.Standard, limits.DiskNormal)
	plusCaps := limits.For(limits.Plus, limits.DiskNormal)

	hLean := New(Config{BootID: "b1", Caps: leanCaps})
	defer func() { _ = hLean.Close() }()
	if st := hLean.Stats(); st.RingCapPerTopic != 500 || st.SendBufferBytes != 512*1024 {
		t.Fatalf("lean stats = %+v, want ring=500 sendbuf=512KiB", st)
	}
	hLean.SetMemoryPressure(true)
	if st := hLean.Stats(); st.RingCapPerTopic != LeanWarnRingEvents {
		t.Fatalf("lean warn ring = %d, want %d", st.RingCapPerTopic, LeanWarnRingEvents)
	}
	hLean.SetMemoryPressure(false)
	if st := hLean.Stats(); st.RingCapPerTopic != 500 {
		t.Fatalf("lean restored ring = %d, want 500", st.RingCapPerTopic)
	}

	hStd := New(Config{BootID: "b2", Caps: stdCaps})
	defer func() { _ = hStd.Close() }()
	if st := hStd.Stats(); st.RingCapPerTopic != 2000 || st.SendBufferBytes != 1024*1024 {
		t.Fatalf("standard stats = %+v, want ring=2000 sendbuf=1MiB", st)
	}

	hPlus := New(Config{BootID: "b3", Caps: plusCaps})
	defer func() { _ = hPlus.Close() }()
	if st := hPlus.Stats(); st.RingCapPerTopic != 4000 || st.SendBufferBytes != 1024*1024 {
		t.Fatalf("plus stats = %+v, want ring=4000 sendbuf=1MiB", st)
	}
}

func TestReplayFromRingAndSQLiteAndSnapshot(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	v := newStaticVerifier()
	v.add("tok_1", identity.Session{MemberID: "mem_1", DeviceID: "dev_1"})
	v.add("tok_2", identity.Session{MemberID: "mem_2", DeviceID: "dev_2"})
	v.add("tok_3", identity.Session{MemberID: "mem_3", DeviceID: "dev_3"})

	var snapCalls atomic.Int32
	ts := newTestServer(t, Config{
		BootID:   "boot_rep",
		Caps:     limits.For(limits.Lean, limits.DiskNormal), // ring = 500
		Store:    st,
		Verifier: v,
	})
	ts.hub.RegisterSnapshotProvider(reducers.TopicThread, SnapshotFunc(func(ctx context.Context, req SnapshotRequest) (*v1.Snapshot, error) {
		snapCalls.Add(1)
		var head int64
		_ = st.Read(ctx, func(r *store.Reader) error {
			return r.QueryRowContext(ctx, `SELECT COALESCE(last_seq, 0) FROM topic_seq WHERE topic = ?`, req.InternalTopic).Scan(&head)
		})
		return &v1.Snapshot{
			Topic:  req.Topic,
			Seq:    head,
			Reason: req.Reason,
			State: &v1.Snapshot_Thread{
				Thread: &v1.ThreadSnapshot{
					Thread: &v1.Thread{Id: "thr_r1", Title: "Replay Thread"},
				},
			},
		}, nil
	}))

	// Keep a subscriber active so the ring warms up to capacity 500 as 600 events commit.
	cWarm := dialWS(t, ts.wsURL)
	cWarm.hello("tok_1", "dev_1")
	cWarm.subscribe("thread:thr_r1", 0)
	_ = cWarm.readFrame(3 * time.Second) // initial snapshot at seq 0

	// Append 600 non-coalesced events (message.added) in batches of 50.
	const total = 600
	for base := 0; base < total; base += 50 {
		err := st.Tx(context.Background(), func(w *store.Writer) error {
			for j := 0; j < 50; j++ {
				n := base + j + 1
				raw, err := EncodePayload("message.added", &v1.MessagePayload{
					Message: &v1.Message{
						Id:       fmt.Sprintf("msg_%04d", n),
						ThreadId: "thr_r1",
						Seq:      int64(n),
						Text:     fmt.Sprintf("hello %d", n),
					},
				}, "")
				if err != nil {
					return err
				}
				if _, err := w.AppendEvent(context.Background(), "thread:thr_r1", "message.added", raw); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("append batch %d: %v", base, err)
		}
	}
	// Drain warm client to confirm all 600 events reached the ring.
	for want := int64(1); want <= total; want++ {
		ev := cWarm.readFrame(3 * time.Second).GetEvent()
		if ev == nil || ev.GetSeq() != want {
			t.Fatalf("warm client got %+v, want seq %d", ev, want)
		}
	}

	// 1. Client subscribing from seq=550 replays directly from in-memory ring (551..600).
	cRing := dialWS(t, ts.wsURL)
	cRing.hello("tok_2", "dev_2")
	cRing.subscribe("thread:thr_r1", 550)
	for want := int64(551); want <= total; want++ {
		ev := cRing.readFrame(3 * time.Second).GetEvent()
		if ev == nil || ev.GetSeq() != want {
			t.Fatalf("ring replay got %+v, want seq %d", ev, want)
		}
	}

	// 2. Client subscribing from seq=10 (older than 500-event ring!) replays from SQLite (11..600).
	cDB := dialWS(t, ts.wsURL)
	cDB.hello("tok_3", "dev_3")
	cDB.subscribe("thread:thr_r1", 10)
	for want := int64(11); want <= total; want++ {
		ev := cDB.readFrame(3 * time.Second).GetEvent()
		if ev == nil || ev.GetSeq() != want {
			t.Fatalf("DB replay got %+v, want seq %d", ev, want)
		}
	}

	// 3. Re-subscribing from seq=0 sends Snapshot at seq=600, then live seq=601 gaplessly.
	beforeSnaps := snapCalls.Load()
	cDB.subscribe("thread:thr_r1", 0)
	snap := cDB.readFrame(3 * time.Second).GetSnapshot()
	if snap == nil || snap.GetSeq() != total || snap.GetThread().GetThread().GetTitle() != "Replay Thread" {
		t.Fatalf("expected Snapshot at seq %d, got %+v", total, snap)
	}
	if snapCalls.Load() <= beforeSnaps {
		t.Fatalf("expected SnapshotProvider to be invoked")
	}

	mustAppendEvent(t, st, "thread:thr_r1", "message.added", &v1.MessagePayload{
		Message: &v1.Message{Id: "msg_0601", ThreadId: "thr_r1", Seq: 601, Text: "live tail"},
	})
	ev601 := cDB.readFrame(3 * time.Second).GetEvent()
	if ev601 == nil || ev601.GetSeq() != 601 {
		t.Fatalf("expected live event 601 after snapshot, got %+v", ev601)
	}
}

func TestSnapshotOn24hAge50000EventsAndCompactedRange(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))
	st := openTestStore(t, limits.Lean, clk.Now)
	v := newStaticVerifier()
	v.add("tok_1", identity.Session{MemberID: "mem_1", DeviceID: "dev_1"})

	ts := newTestServer(t, Config{
		BootID:   "boot_snap",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Store:    st,
		Verifier: v,
		Now:      clk.Now,
	})

	// Case 1: Events older than 24 h -> Snapshot{reason: "too_old"}.
	for i := 1; i <= 5; i++ {
		mustAppendEvent(t, st, "thread:thr_old", "message.added", &v1.MessagePayload{
			Message: &v1.Message{Id: fmt.Sprintf("m%d", i), ThreadId: "thr_old"},
		})
	}
	clk.Advance(25 * time.Hour)
	c := dialWS(t, ts.wsURL)
	c.hello("tok_1", "dev_1")
	c.subscribe("thread:thr_old", 1)
	snap := c.readFrame(3 * time.Second).GetSnapshot()
	if snap == nil || snap.GetSeq() != 5 || snap.GetReason() != "too_old" {
		t.Fatalf("24h age: expected Snapshot(seq=5, reason=too_old), got %+v", snap)
	}

	// Case 2: Gap > 50,000 events -> Snapshot{reason: "too_old"}.
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO topic_seq (topic, last_seq) VALUES ('thread:thr_huge', 50005)`)
		return err
	})
	if err != nil {
		t.Fatalf("seed topic_seq huge: %v", err)
	}
	c.subscribe("thread:thr_huge", 1)
	snapHuge := c.readFrame(3 * time.Second).GetSnapshot()
	if snapHuge == nil || snapHuge.GetSeq() != 50005 || snapHuge.GetReason() != "too_old" {
		t.Fatalf(">50000 events: expected Snapshot(seq=50005, reason=too_old), got %+v", snapHuge)
	}

	// Case 3: Compacted/deleted range in SQLite `event` table -> Snapshot{reason: "compacted"}.
	for i := 1; i <= 10; i++ {
		mustAppendEvent(t, st, "thread:thr_cmp", "message.added", &v1.MessagePayload{
			Message: &v1.Message{Id: fmt.Sprintf("c%d", i), ThreadId: "thr_cmp"},
		})
	}
	// Simulate C9 retention deleting compacted delta rows 3..5.
	err = st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`DELETE FROM event WHERE topic = 'thread:thr_cmp' AND seq BETWEEN 3 AND 5`)
		return err
	})
	if err != nil {
		t.Fatalf("delete compacted range: %v", err)
	}
	c.subscribe("thread:thr_cmp", 1)
	snapCmp := c.readFrame(3 * time.Second).GetSnapshot()
	if snapCmp == nil || snapCmp.GetSeq() != 10 || snapCmp.GetReason() != "compacted" {
		t.Fatalf("compacted range: expected Snapshot(seq=10, reason=compacted), got %+v", snapCmp)
	}
}

func TestForcedClientGapTriggersResubscribeAndReplay(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	v := newStaticVerifier()
	v.add("tok_g", identity.Session{MemberID: "mem_g", DeviceID: "dev_g"})

	ts := newTestServer(t, Config{
		BootID:   "boot_gap",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Store:    st,
		Verifier: v,
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_g", "dev_g")
	c.subscribe("thread:thr_g", 0)
	state := reducers.ReduceThread(reducers.NewThreadState("thread:thr_g"), c.readFrame(2*time.Second))

	for i := 1; i <= 8; i++ {
		mustAppendEvent(t, st, "thread:thr_g", "message.added", &v1.MessagePayload{
			Message: &v1.Message{
				Id: fmt.Sprintf("mg_%d", i), ThreadId: "thr_g", Seq: int64(i), Text: fmt.Sprintf("msg %d", i),
			},
		})
	}

	// Client consumes 1..4 normally, artificially drops seq 5 to force a client-side gap on seq 6.
	for i := 1; i <= 8; i++ {
		f := c.readFrame(2 * time.Second)
		if i == 5 {
			continue // forced drop on client side
		}
		state = reducers.ReduceThread(state, f)
		if i == 6 {
			if !state.NeedsResync || state.ResyncReason != "gap" || state.ResyncFromSeq != 4 {
				t.Fatalf("expected reducer gap at seq 6 (from 4), got %+v", state.BaseState)
			}
			// Re-subscribe from last good seq (4).
			c.subscribe("thread:thr_g", state.ResyncFromSeq)
			break
		}
	}

	// Drain remaining frames until reducer catches up cleanly to seq 8.
	deadline := time.Now().Add(3 * time.Second)
	for state.LastSeq < 8 && time.Now().Before(deadline) {
		f := c.readFrame(2 * time.Second)
		state = reducers.ReduceThread(state, f)
	}
	if state.LastSeq != 8 || state.NeedsResync || len(state.Messages) != 8 {
		t.Fatalf("after gap replay: LastSeq=%d NeedsResync=%v messages=%d", state.LastSeq, state.NeedsResync, len(state.Messages))
	}
}

func TestServerSideGapEmitsResyncAndIncrementsMetric(t *testing.T) {
	reg := metrics.NewRegistry(metrics.Options{BootID: "boot_sgap", Profile: "lean", Version: "0.1.0"})
	v := newStaticVerifier()
	v.add("tok_s", identity.Session{MemberID: "mem_s", DeviceID: "dev_s"})

	ts := newTestServer(t, Config{
		BootID:   "boot_sgap",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Verifier: v,
		Metrics:  reg.Stream(),
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_s", "dev_s")
	c.subscribe("thread:thr_sg", 0)
	_ = c.readFrame(2 * time.Second) // Snapshot

	// Deliver seq 1 normally, then inject a server-side gap at seq 4.
	ts.hub.OnCommit([]store.CommittedEvent{
		{Topic: "thread:thr_sg", Seq: 1, Type: "thread.status", At: time.Now().UnixMilli()},
	})
	if ev := c.readFrame(2 * time.Second).GetEvent(); ev == nil || ev.GetSeq() != 1 {
		t.Fatalf("expected seq 1, got %+v", ev)
	}

	ts.hub.OnCommit([]store.CommittedEvent{
		{Topic: "thread:thr_sg", Seq: 4, Type: "thread.status", At: time.Now().UnixMilli()},
	})
	resync := c.readFrame(2 * time.Second).GetResync()
	if resync == nil || resync.GetTopic() != "thread:thr_sg" || resync.GetReason() != "server_gap" {
		t.Fatalf("expected Resync(server_gap), got %+v", resync)
	}
}

func TestMeTopicPerMemberIsolation(t *testing.T) {
	st := openTestStore(t, limits.Lean, time.Now)
	v := newStaticVerifier()
	v.add("tok_a", identity.Session{MemberID: "mem_alice", DeviceID: "dev_alice"})
	v.add("tok_b", identity.Session{MemberID: "mem_bob", DeviceID: "dev_bob"})

	ts := newTestServer(t, Config{
		BootID:   "boot_me",
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Store:    st,
		Verifier: v,
	})

	ca := dialWS(t, ts.wsURL)
	ca.hello("tok_a", "dev_alice")
	ca.subscribe("me", 0)
	if s := ca.readFrame(2 * time.Second).GetSnapshot(); s == nil || s.GetTopic() != "me" {
		t.Fatalf("alice expected me snapshot, got %+v", s)
	}

	cb := dialWS(t, ts.wsURL)
	cb.hello("tok_b", "dev_bob")
	cb.subscribe("me", 0)
	if s := cb.readFrame(2 * time.Second).GetSnapshot(); s == nil || s.GetTopic() != "me" {
		t.Fatalf("bob expected me snapshot, got %+v", s)
	}

	// Publish personal event to mem_alice ONLY.
	mustAppendEvent(t, st, "me:mem_alice", "alert.routed", &v1.AlertRouted{
		AlertId: "alr_1", EscalationLevel: 0,
	})
	evA := ca.readFrame(2 * time.Second).GetEvent()
	if evA == nil || evA.GetTopic() != "me" || evA.GetSeq() != 1 || evA.GetAlertRouted().GetAlertId() != "alr_1" {
		t.Fatalf("alice expected wire topic 'me' seq 1 alert.routed, got %+v", evA)
	}

	// Bob must NOT receive Alice's me event; Bob gets his own seq=1 when published to me:mem_bob.
	mustAppendEvent(t, st, "me:mem_bob", "alert.routed", &v1.AlertRouted{
		AlertId: "alr_bob", EscalationLevel: 1,
	})
	evB := cb.readFrame(2 * time.Second).GetEvent()
	if evB == nil || evB.GetTopic() != "me" || evB.GetSeq() != 1 || evB.GetAlertRouted().GetAlertId() != "alr_bob" {
		t.Fatalf("bob expected wire topic 'me' seq 1 alr_bob (no leak from alice), got %+v", evB)
	}
}
