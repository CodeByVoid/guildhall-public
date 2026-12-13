package stream

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
)

func TestSlowConsumerGetsResyncWhileHealthyClientsUnaffected(t *testing.T) {
	for _, prof := range []limits.Name{limits.Lean, limits.Standard} {
		t.Run(string(prof), func(t *testing.T) {
			caps := limits.For(prof, limits.DiskNormal)
			st := openTestStore(t, prof, time.Now)
			reg := metrics.NewRegistry(metrics.Options{BootID: "boot_bp", Profile: string(prof), Version: "0.1.0"})
			v := newStaticVerifier()
			v.add("tok_slow", identity.Session{MemberID: "mem_slow", DeviceID: "dev_slow"})
			v.add("tok_fast", identity.Session{MemberID: "mem_fast", DeviceID: "dev_fast"})

			ts := newTestServer(t, Config{
				BootID:   "boot_bp",
				Caps:     caps,
				Store:    st,
				Verifier: v,
				Metrics:  reg.Stream(),
			})

			cSlow := dialWS(t, ts.wsURL)
			cSlow.hello("tok_slow", "dev_slow")
			cSlow.subscribe("thread:thr_flood", 0)
			_ = cSlow.readFrame(3 * time.Second) // Snapshot thr_flood
			cSlow.subscribe("thread:thr_quiet", 0)
			_ = cSlow.readFrame(3 * time.Second) // Snapshot thr_quiet

			cFast := dialWS(t, ts.wsURL)
			cFast.hello("tok_fast", "dev_fast")
			cFast.subscribe("thread:thr_flood", 0)
			_ = cFast.readFrame(3 * time.Second) // Snapshot thr_flood

			// Concurrently drain cFast so it stays completely healthy.
			const payloadSize = 32 * 1024
			// Enough data to exceed both kernel socket buffer + StreamSendBufferBytes (512 KiB lean / 1 MiB standard).
			const floodEvents = 140
			fastDone := make(chan error, 1)
			go func() {
				for want := int64(1); want <= floodEvents; want++ {
					sf, err := cFast.readFrameErr(10 * time.Second)
					if err != nil {
						fastDone <- fmt.Errorf("fast read at %d: %w", want, err)
						return
					}
					ev := sf.GetEvent()
					if ev == nil || ev.GetSeq() != want {
						fastDone <- fmt.Errorf("fast client got %T (seq=%v), want Event seq %d",
							sf.GetFrame(), ev.GetSeq(), want)
						return
					}
				}
				fastDone <- nil
			}()

			// Also publish one event on thr_quiet before the flood starts.
			mustAppendEvent(t, st, "thread:thr_quiet", "message.added", &v1.MessagePayload{
				Message: &v1.Message{Id: "quiet_1", ThreadId: "thr_quiet", Seq: 1, Text: "quiet ok"},
			})

			// Do NOT read from cSlow while flooding thr_flood (~4.5 MiB total > send buffer + TCP buffer).
			bigText := strings.Repeat("x", payloadSize)
			for i := 1; i <= floodEvents; i++ {
				mustAppendEvent(t, st, "thread:thr_flood", "message.added", &v1.MessagePayload{
					Message: &v1.Message{
						Id:       fmt.Sprintf("flood_%03d", i),
						ThreadId: "thr_flood",
						Seq:      int64(i),
						Text:     bigText,
					},
				})
			}

			// Healthy client must receive all floodEvents gaplessly with zero resyncs.
			if err := <-fastDone; err != nil {
				t.Fatalf("healthy client failed: %v", err)
			}

			// Now drain cSlow: it MUST receive the quiet event (untouched) AND Resync(thr_flood, slow_consumer)!
			var (
				gotQuiet      bool
				gotFloodResyn bool
			)
			deadline := time.Now().Add(8 * time.Second)
			for (!gotQuiet || !gotFloodResyn) && time.Now().Before(deadline) {
				sf, err := cSlow.readFrameErr(2 * time.Second)
				if err != nil {
					t.Fatalf("slow client read failed before receiving resync (gotQuiet=%v gotFloodResyn=%v): %v",
						gotQuiet, gotFloodResyn, err)
				}
				switch f := sf.GetFrame().(type) {
				case *v1.ServerFrame_Event:
					if f.Event.GetTopic() == "thread:thr_quiet" && f.Event.GetSeq() == 1 {
						gotQuiet = true
					}
				case *v1.ServerFrame_Resync:
					if f.Resync.GetTopic() == "thread:thr_flood" && f.Resync.GetReason() == "slow_consumer" {
						gotFloodResyn = true
					}
					if f.Resync.GetTopic() == "thread:thr_quiet" {
						t.Fatalf("healthy topic thread:thr_quiet must not get Resync")
					}
				}
			}
			if !gotQuiet {
				t.Fatalf("slow consumer lost healthy topic thread:thr_quiet event")
			}
			if !gotFloodResyn {
				t.Fatalf("slow consumer did not receive Resync(slow_consumer) for thread:thr_flood")
			}

			// Slow consumer re-subscribes from_seq=0 -> receives Snapshot and resumes live events.
			cSlow.subscribe("thread:thr_flood", 0)
			var gotSnap bool
			for i := 0; i < 10; i++ {
				sf := cSlow.readFrame(3 * time.Second)
				if s := sf.GetSnapshot(); s != nil && s.GetTopic() == "thread:thr_flood" && s.GetSeq() == floodEvents {
					gotSnap = true
					break
				}
			}
			if !gotSnap {
				t.Fatalf("expected Snapshot at seq %d after slow-consumer resubscribe", floodEvents)
			}
		})
	}
}

func TestSlowConsumerClosed4008AfterMoreThan3Resyncs(t *testing.T) {
	// Test both the unit-level queue threshold and end-to-end 4008 close via WebSocket.
	caps := limits.For(limits.Lean, limits.DiskNormal)
	// Lower send buffer override (still <= profile cap per §0.2 item 17) so 4 overflows happen fast.
	lowerCaps, refusals, err := limits.ApplyOverrides(caps, map[string]string{
		"stream.send_buffer_bytes": "16KiB",
	})
	if err != nil || len(refusals) > 0 {
		t.Fatalf("ApplyOverrides: err=%v refusals=%v", err, refusals)
	}

	v := newStaticVerifier()
	v.add("tok_s", identity.Session{MemberID: "mem_s", DeviceID: "dev_s"})

	ts := newTestServer(t, Config{
		BootID:           "boot_4008",
		Caps:             lowerCaps,
		Verifier:         v,
		SlowResyncLimit:  3,
		SlowResyncWindow: 60 * time.Second,
	})

	c := dialWS(t, ts.wsURL)
	c.hello("tok_s", "dev_s")
	// Subscribe to 4 topics so each topic can independently overflow once (> 3 resyncs in 60 s).
	topics := []string{"thread:t1", "thread:t2", "thread:t3", "thread:t4"}
	for _, top := range topics {
		c.subscribe(top, 0)
		_ = c.readFrame(2 * time.Second) // Snapshot
	}

	// Pause reading from c while flooding all 4 topics to trigger 4 slow_consumer resyncs (> 3 -> 4008).
	bigPayload := strings.Repeat("Z", 12*1024)
	for round := 0; round < 40; round++ {
		for _, top := range topics {
			_ = ts.hub.Publish(context.Background(), top, "message.added", &v1.MessagePayload{
				Message: &v1.Message{Id: fmt.Sprintf("m_%d", round), ThreadId: top, Text: bigPayload},
			})
		}
	}

	code := c.readClose(5 * time.Second)
	if code != CloseSlowConsumer {
		t.Fatalf("close code after >3 slow resyncs = %d, want %d", code, CloseSlowConsumer)
	}
}
