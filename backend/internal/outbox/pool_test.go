package outbox_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func TestWorkerPoolBoundedByProfileCaps(t *testing.T) {
	cases := []struct {
		name           string
		caps           limits.Caps
		override       int
		wantWorkers    int
		distinctTarget int
	}{
		{
			name:           "lean_default_2",
			caps:           limits.For(limits.Lean, limits.DiskNormal),
			wantWorkers:    2,
			distinctTarget: 6,
		},
		{
			name:           "lean_raise_clamped_to_2",
			caps:           limits.For(limits.Lean, limits.DiskNormal),
			override:       8,
			wantWorkers:    2,
			distinctTarget: 6,
		},
		{
			name:           "lean_lower_allowed_1",
			caps:           limits.For(limits.Lean, limits.DiskNormal),
			override:       1,
			wantWorkers:    1,
			distinctTarget: 4,
		},
		{
			name:           "standard_default_4",
			caps:           limits.For(limits.Standard, limits.DiskNormal),
			wantWorkers:    4,
			distinctTarget: 8,
		},
		{
			name:           "plus_default_4_and_clamped",
			caps:           limits.For(limits.Plus, limits.DiskNormal),
			override:       16,
			wantWorkers:    4,
			distinctTarget: 8,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := openTestStore(t)

			var (
				inFlight   atomic.Int32
				maxSeen    atomic.Int32
				barrierHit atomic.Int32
				releaseCh  = make(chan struct{})
				once       sync.Once
			)

			reg := outbox.DefaultRegistry()
			if err := reg.RegisterExecutor(outbox.KindFeishuMessagePost, outbox.ExecutorFunc(
				func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
					cur := inFlight.Add(1)
					for {
						prev := maxSeen.Load()
						if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
							break
						}
					}
					if int(barrierHit.Add(1)) >= tc.wantWorkers {
						// Give extra time for any rogue extra worker to enter if concurrency weren't capped.
						time.Sleep(25 * time.Millisecond)
						once.Do(func() { close(releaseCh) })
					}
					select {
					case <-releaseCh:
					case <-ctx.Done():
						inFlight.Add(-1)
						return outbox.ExecResult{}, ctx.Err()
					}
					inFlight.Add(-1)
					return outbox.ExecResult{Summary: "ok"}, nil
				},
			)); err != nil {
				t.Fatalf("RegisterExecutor: %v", err)
			}

			eng, err := outbox.New(st, outbox.Config{
				Caps:     tc.caps,
				Workers:  tc.override,
				Registry: reg,
			})
			if err != nil {
				t.Fatalf("outbox.New: %v", err)
			}
			if eng.Workers() != tc.wantWorkers {
				t.Fatalf("Workers() = %d, want %d", eng.Workers(), tc.wantWorkers)
			}
			if err := eng.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer eng.Stop()

			ids := make([]string, 0, tc.distinctTarget)
			for i := 0; i < tc.distinctTarget; i++ {
				se := planTx(t, st, eng, outbox.PlanRequest{
					Kind:    outbox.KindFeishuMessagePost,
					Target:  fmt.Sprintf("chat:oc_%d", i),
					Payload: []byte(fmt.Sprintf(`{"n":%d}`, i)),
				})
				ids = append(ids, se.ID)
			}

			for _, id := range ids {
				waitForState(t, eng, id, outbox.StateConfirmed, 5*time.Second)
			}
			if got := int(maxSeen.Load()); got != tc.wantWorkers {
				t.Fatalf("max concurrent workers = %d, want exactly %d", got, tc.wantWorkers)
			}
		})
	}
}

func TestPerTargetStrictFIFOAndCrossTargetParallelism(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	var (
		mu             sync.Mutex
		orderByTarget  = make(map[string][]string)
		activeByTarget = make(map[string]int)
		maxByTarget    = make(map[string]int)
		crossOverlap   atomic.Bool
		totalActive    atomic.Int32
	)

	reg := outbox.DefaultRegistry()
	if err := reg.RegisterExecutor(outbox.KindGitPush, outbox.ExecutorFunc(
		func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			target := req.SideEffect.Target
			mu.Lock()
			activeByTarget[target]++
			if activeByTarget[target] > maxByTarget[target] {
				maxByTarget[target] = activeByTarget[target]
			}
			mu.Unlock()

			if totalActive.Add(1) >= 2 {
				crossOverlap.Store(true)
			}
			time.Sleep(15 * time.Millisecond)
			totalActive.Add(-1)

			mu.Lock()
			orderByTarget[target] = append(orderByTarget[target], req.SideEffect.OriginID)
			activeByTarget[target]--
			mu.Unlock()
			return outbox.ExecResult{Summary: "pushed:" + req.SideEffect.OriginID}, nil
		},
	)); err != nil {
		t.Fatalf("RegisterExecutor: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Standard, limits.DiskNormal),
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	// Interleave 5 pushes to repo:alpha and 5 pushes to repo:beta.
	var ids []string
	for i := 1; i <= 5; i++ {
		seA := planTx(t, st, eng, outbox.PlanRequest{
			Kind:     outbox.KindGitPush,
			Target:   "repo:alpha",
			OriginID: fmt.Sprintf("a%d", i),
			Payload:  []byte(fmt.Sprintf(`{"seq":%d}`, i)),
		})
		seB := planTx(t, st, eng, outbox.PlanRequest{
			Kind:     outbox.KindGitPush,
			Target:   "repo:beta",
			OriginID: fmt.Sprintf("b%d", i),
			Payload:  []byte(fmt.Sprintf(`{"seq":%d}`, i)),
		})
		ids = append(ids, seA.ID, seB.ID)
	}

	for _, id := range ids {
		waitForState(t, eng, id, outbox.StateConfirmed, 5*time.Second)
	}

	mu.Lock()
	defer mu.Unlock()
	if !crossOverlap.Load() {
		t.Fatalf("expected different targets to execute concurrently")
	}
	for _, tgt := range []string{"repo:alpha", "repo:beta"} {
		if maxByTarget[tgt] != 1 {
			t.Fatalf("target %s max concurrent = %d, want 1 (strict serial)", tgt, maxByTarget[tgt])
		}
	}
	wantA := []string{"a1", "a2", "a3", "a4", "a5"}
	wantB := []string{"b1", "b2", "b3", "b4", "b5"}
	if fmt.Sprint(orderByTarget["repo:alpha"]) != fmt.Sprint(wantA) {
		t.Fatalf("repo:alpha order = %v, want %v", orderByTarget["repo:alpha"], wantA)
	}
	if fmt.Sprint(orderByTarget["repo:beta"]) != fmt.Sprint(wantB) {
		t.Fatalf("repo:beta order = %v, want %v", orderByTarget["repo:beta"], wantB)
	}
}

func TestTargetPausedOnUncertainAndResumedOnResolution(t *testing.T) {
	for _, action := range []outbox.Action{
		outbox.ActionCheckAndMarkDone,
		outbox.ActionDiscard,
		outbox.ActionRunAgain,
	} {
		t.Run(string(action), func(t *testing.T) {
			ctx := context.Background()
			st := openTestStore(t)

			var (
				mu          sync.Mutex
				order       []string
				failOnceID  string
				firstHit    atomic.Bool
				otherDoneCh = make(chan struct{})
			)

			reg := outbox.DefaultRegistry()
			if err := reg.Register(outbox.KindSpec{
				Kind:                  outbox.KindGitPush,
				SupportsRemoteIdemKey: false,
				DefaultTimeout:        30 * time.Millisecond,
				Executor: outbox.ExecutorFunc(func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
					mu.Lock()
					isFirst := req.SideEffect.ID == failOnceID && !firstHit.Swap(true)
					mu.Unlock()
					if isFirst {
						// Block until timeout so intent #1 becomes Uncertain.
						<-ctx.Done()
						return outbox.ExecResult{}, ctx.Err()
					}
					mu.Lock()
					label := req.SideEffect.OriginID
					if req.SideEffect.RetryOf != "" {
						label += "_retry"
					}
					order = append(order, label)
					mu.Unlock()
					if req.SideEffect.Target == "repo:other" {
						close(otherDoneCh)
					}
					return outbox.ExecResult{Summary: "ok:" + label}, nil
				}),
			}); err != nil {
				t.Fatalf("Register: %v", err)
			}

			eng, err := outbox.New(st, outbox.Config{
				Caps:     limits.For(limits.Standard, limits.DiskNormal),
				Registry: reg,
			})
			if err != nil {
				t.Fatalf("outbox.New: %v", err)
			}

			// Plan #1 before Start so failOnceID is set deterministically.
			se1 := planTx(t, st, eng, outbox.PlanRequest{
				Kind:     outbox.KindGitPush,
				Target:   "repo:app",
				OriginID: "step1",
				Payload:  []byte(`{"step":1}`),
			})
			mu.Lock()
			failOnceID = se1.ID
			mu.Unlock()

			if err := eng.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer eng.Stop()

			// Wait for #1 to time out and become Uncertain.
			waitForState(t, eng, se1.ID, outbox.StateUncertain, 2*time.Second)

			// Plan #2 on the SAME blocked target and #X on a DIFFERENT target.
			se2 := planTx(t, st, eng, outbox.PlanRequest{
				Kind:     outbox.KindGitPush,
				Target:   "repo:app",
				OriginID: "step2",
				Payload:  []byte(`{"step":2}`),
			})
			seOther := planTx(t, st, eng, outbox.PlanRequest{
				Kind:     outbox.KindGitPush,
				Target:   "repo:other",
				OriginID: "other",
				Payload:  []byte(`{"step":"other"}`),
			})

			// Other target completes immediately.
			select {
			case <-otherDoneCh:
			case <-time.After(2 * time.Second):
				t.Fatalf("repo:other did not finish while repo:app was blocked")
			}
			waitForState(t, eng, seOther.ID, outbox.StateConfirmed, 2*time.Second)

			// Confirm #2 is still waiting (Planned) because #1 is Uncertain.
			time.Sleep(60 * time.Millisecond)
			got2, err := eng.Get(ctx, se2.ID)
			if err != nil || got2.State != outbox.StatePlanned {
				t.Fatalf("se2 state while target blocked = %s (err=%v), want Planned", got2.State, err)
			}
			ts, err := eng.TargetStatus(ctx, "repo:app")
			if err != nil || !ts.Blocked || ts.BlockingUncertainID != se1.ID {
				t.Fatalf("TargetStatus = %+v, err=%v", ts, err)
			}

			// Resolve #1 with the action under test.
			res, err := eng.ResolveSideEffect(ctx, se1.ID, action, "mem_alice", "human decision")
			if err != nil {
				t.Fatalf("ResolveSideEffect(%s): %v", action, err)
			}

			// #2 must now wake up and confirm!
			waitForState(t, eng, se2.ID, outbox.StateConfirmed, 3*time.Second)
			if action == outbox.ActionRunAgain {
				if res.Retry == nil {
					t.Fatalf("RunAgain returned nil Retry")
				}
				waitForState(t, eng, res.Retry.ID, outbox.StateConfirmed, 3*time.Second)
			}

			mu.Lock()
			gotOrder := append([]string(nil), order...)
			mu.Unlock()

			if action == outbox.ActionRunAgain {
				// Retry of step1 MUST execute strictly before step2!
				want := []string{"other", "step1_retry", "step2"}
				if fmt.Sprint(gotOrder) != fmt.Sprint(want) {
					t.Fatalf("RunAgain order = %v, want %v", gotOrder, want)
				}
			} else {
				want := []string{"other", "step2"}
				if fmt.Sprint(gotOrder) != fmt.Sprint(want) {
					t.Fatalf("%s order = %v, want %v", action, gotOrder, want)
				}
			}
		})
	}
}

func TestNoticeIntentsDoNotBlockOrWait(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	reg := outbox.DefaultRegistry()
	var timeoutFirst atomic.Bool
	if err := reg.Register(outbox.KindSpec{
		Kind:                  outbox.KindFeishuMessagePost,
		SupportsRemoteIdemKey: true,
		RetryOn5xxWithIdemKey: true,
		AllowsNoticeNonBlock:  true,
		DefaultTimeout:        30 * time.Millisecond,
		Executor: outbox.ExecutorFunc(func(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
			if req.SideEffect.OriginID == "alert_1" && !timeoutFirst.Swap(true) {
				<-ctx.Done()
				return outbox.ExecResult{}, ctx.Err()
			}
			if req.SideEffect.OriginID == "normal_uncertain" {
				<-ctx.Done()
				return outbox.ExecResult{}, ctx.Err()
			}
			return outbox.ExecResult{Summary: "sent:" + req.SideEffect.OriginID}, nil
		}),
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	eng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg,
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	if err := eng.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Stop()

	// Reject Notice=true on non-Feishu kind.
	err = st.Tx(ctx, func(w *store.Writer) error {
		_, perr := eng.Plan(ctx, w, outbox.PlanRequest{
			Kind:   outbox.KindGitPush,
			Target: "repo:app",
			Notice: true,
		})
		return perr
	})
	if err == nil {
		t.Fatalf("expected error for Notice=true on git.push")
	}

	target := "user:ou_oncall"

	// 1. Alert card notice #1 times out -> Uncertain.
	alert1 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:     outbox.KindFeishuMessagePost,
		Target:   target,
		OriginID: "alert_1",
		Payload:  []byte(`{"notice":1,"alert":"disk_85"}`),
	})
	if !alert1.Notice {
		t.Fatalf("expected alert1.Notice=true from JSON notice=1")
	}
	waitForState(t, eng, alert1.ID, outbox.StateUncertain, 2*time.Second)

	// 2. Later alert card notice #2 to the SAME member MUST NOT be blocked by Uncertain alert #1 (C19 [V6]).
	alert2 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:     outbox.KindFeishuMessagePost,
		Target:   target,
		OriginID: "alert_2",
		Notice:   true,
		Payload:  []byte(`{"alert":"ups_battery"}`),
	})
	waitForState(t, eng, alert2.ID, outbox.StateConfirmed, 2*time.Second)

	// 3. Normal non-notice message to the SAME target is ALSO not blocked by Uncertain alert #1.
	normal1 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:     outbox.KindFeishuMessagePost,
		Target:   target,
		OriginID: "normal_ok",
		Payload:  []byte(`{"text":"hello"}`),
	})
	waitForState(t, eng, normal1.ID, outbox.StateConfirmed, 2*time.Second)

	// 4. Conversely, when a non-notice intent on target becomes Uncertain, a notice=1 intent STILL runs without waiting.
	normalUnc := planTx(t, st, eng, outbox.PlanRequest{
		Kind:     outbox.KindFeishuMessagePost,
		Target:   target,
		OriginID: "normal_uncertain",
		Payload:  []byte(`{"text":"may hang"}`),
	})
	waitForState(t, eng, normalUnc.ID, outbox.StateUncertain, 2*time.Second)

	alert3 := planTx(t, st, eng, outbox.PlanRequest{
		Kind:     outbox.KindFeishuMessagePost,
		Target:   target,
		OriginID: "alert_3",
		Notice:   true,
		Payload:  []byte(`{"alert":"critical_mem"}`),
	})
	waitForState(t, eng, alert3.ID, outbox.StateConfirmed, 2*time.Second)
}
