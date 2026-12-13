package stream

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type latencyRecorder struct {
	mu        sync.Mutex
	samples   []time.Duration
	resyncs   int
	gaps      int
	published int
}

func (l *latencyRecorder) SetConnections(int)       {}
func (l *latencyRecorder) AddConnections(int)       {}
func (l *latencyRecorder) SetSubscriptions(int)     {}
func (l *latencyRecorder) IncEventsPublished(n int) { l.mu.Lock(); l.published += n; l.mu.Unlock() }
func (l *latencyRecorder) IncFrame(string)          {}
func (l *latencyRecorder) IncResync(string)         { l.mu.Lock(); l.resyncs++; l.mu.Unlock() }
func (l *latencyRecorder) IncGap()                  { l.mu.Lock(); l.gaps++; l.mu.Unlock() }
func (l *latencyRecorder) ObserveFanout(d time.Duration) {
	l.mu.Lock()
	l.samples = append(l.samples, d)
	l.mu.Unlock()
}

func (l *latencyRecorder) percentiles() (count int, p50, p95, p99, maxD time.Duration) {
	l.mu.Lock()
	cp := append([]time.Duration(nil), l.samples...)
	l.mu.Unlock()
	if len(cp) == 0 {
		return 0, 0, 0, 0, 0
	}
	slices.Sort(cp)
	at := func(pct float64) time.Duration {
		idx := int(float64(len(cp)-1) * pct)
		return cp[idx]
	}
	return len(cp), at(0.50), at(0.95), at(0.99), cp[len(cp)-1]
}

// TestAcceptance32SimulatedClientsLeanAndStandard verifies WP-016 Acceptance:
//   - 32 concurrent simulated WebSocket clients across both `lean` and `standard` profiles
//   - gapless per-topic seq delivery across all 32 clients
//   - forced client-side gap triggers re-subscribe and recovers gaplessly
//   - server-side append-to-send fan-out latency p95 <= 30 ms in both profiles
func TestAcceptance32SimulatedClientsLeanAndStandard(t *testing.T) {
	for _, prof := range []limits.Name{limits.Lean, limits.Standard} {
		t.Run(string(prof), func(t *testing.T) {
			caps := limits.For(prof, limits.DiskNormal)
			st := openTestStore(t, prof, time.Now)
			lat := &latencyRecorder{}
			v := newStaticVerifier()

			const (
				numClients      = 32
				numTopics       = 4
				eventsPerTopic  = 40
				forceGapClients = 4 // first 4 clients simulate a forced gap and re-subscribe
			)
			for i := 0; i < numClients; i++ {
				v.add(fmt.Sprintf("tok_%02d", i), identity.Session{
					MemberID:   fmt.Sprintf("mem_%02d", i),
					DeviceID:   fmt.Sprintf("dev_%02d", i),
					ClientKind: identity.ClientKindMacOS,
				})
			}

			ts := newTestServer(t, Config{
				BootID:   "boot_load_" + string(prof),
				Caps:     caps,
				Store:    st,
				Verifier: v,
				Metrics:  lat,
			})

			// Connect 32 concurrent clients; each subscribes to 2 topics (64 total subscriptions >= 60).
			clients := make([]*wsClient, numClients)
			clientTopics := make([][]string, numClients)
			for i := 0; i < numClients; i++ {
				c := dialWS(t, ts.wsURL)
				c.hello(fmt.Sprintf("tok_%02d", i), fmt.Sprintf("dev_%02d", i))
				t1 := fmt.Sprintf("thread:thr_%d", i%numTopics)
				t2 := fmt.Sprintf("thread:thr_%d", (i+1)%numTopics)
				c.subscribe(t1, 0)
				if s := c.readFrame(3 * time.Second).GetSnapshot(); s == nil || s.GetTopic() != t1 {
					t.Fatalf("client %d: expected snapshot for %s, got %+v", i, t1, s)
				}
				c.subscribe(t2, 0)
				if s := c.readFrame(3 * time.Second).GetSnapshot(); s == nil || s.GetTopic() != t2 {
					t.Fatalf("client %d: expected snapshot for %s, got %+v", i, t2, s)
				}
				clients[i] = c
				clientTopics[i] = []string{t1, t2}
			}

			if got := ts.hub.Stats(); got.Connections != numClients || got.Subscriptions != numClients*2 {
				t.Fatalf("stats = %+v, want conns=%d subs=%d", got, numClients, numClients*2)
			}

			// Start 32 concurrent client reader goroutines asserting strictly gapless seqs 1..eventsPerTopic.
			var readWG sync.WaitGroup
			errCh := make(chan error, numClients)
			for i := 0; i < numClients; i++ {
				readWG.Add(1)
				go func(idx int) {
					defer readWG.Done()
					c := clients[idx]
					lastSeq := map[string]int64{
						clientTopics[idx][0]: 0,
						clientTopics[idx][1]: 0,
					}
					forcedGapDone := idx >= forceGapClients
					gapTopic := clientTopics[idx][0]

					doneAll := func() bool {
						for _, seq := range lastSeq {
							if seq < eventsPerTopic {
								return false
							}
						}
						return true
					}

					for !doneAll() {
						sf, err := c.readFrameErr(10 * time.Second)
						if err != nil {
							errCh <- fmt.Errorf("client %d read error (lastSeq=%v): %w", idx, lastSeq, err)
							return
						}
						var evs []*v1.Event
						switch f := sf.GetFrame().(type) {
						case *v1.ServerFrame_Event:
							evs = []*v1.Event{f.Event}
						case *v1.ServerFrame_Batch:
							evs = f.Batch.GetEvents()
						default:
							continue
						}
						for _, ev := range evs {
							top := ev.GetTopic()
							want := lastSeq[top] + 1
							// Simulate one forced dropped frame at seq 15 on gapTopic for the first 4 clients.
							if !forcedGapDone && top == gapTopic && ev.GetSeq() == 15 {
								forcedGapDone = true
								// Drop seq 15 locally, then on next event we detect gap and re-subscribe from 14.
								continue
							}
							if ev.GetSeq() <= lastSeq[top] {
								continue // duplicate during re-subscribe replay is harmless per §2.4
							}
							if ev.GetSeq() != want {
								// Gap detected -> re-subscribe from last good seq (Dev Plan §2.4).
								c.send(&v1.ClientFrame{
									Frame: &v1.ClientFrame_Subscribe{
										Subscribe: &v1.Subscribe{
											Topic:   top,
											FromSeq: lastSeq[top],
										},
									},
								})
								break
							}
							lastSeq[top] = ev.GetSeq()
						}
					}
				}(i)
			}

			// Publish eventsPerTopic events concurrently across all 4 topics through real SQLite Store.
			var pubWG sync.WaitGroup
			for tIdx := 0; tIdx < numTopics; tIdx++ {
				pubWG.Add(1)
				go func(topicIdx int) {
					defer pubWG.Done()
					topic := fmt.Sprintf("thread:thr_%d", topicIdx)
					for seq := 1; seq <= eventsPerTopic; seq++ {
						raw, err := EncodePayload("message.added", &v1.MessagePayload{
							Message: &v1.Message{
								Id:       fmt.Sprintf("m_%d_%03d", topicIdx, seq),
								ThreadId: fmt.Sprintf("thr_%d", topicIdx),
								Seq:      int64(seq),
								Text:     fmt.Sprintf("payload %d-%d", topicIdx, seq),
							},
						}, "")
						if err != nil {
							errCh <- err
							return
						}
						if err := st.Tx(context.Background(), func(w *store.Writer) error {
							_, err := w.AppendEvent(context.Background(), topic, "message.added", raw)
							return err
						}); err != nil {
							errCh <- err
							return
						}
						// Light pacing to simulate interactive streaming across topics.
						if seq%10 == 0 {
							time.Sleep(2 * time.Millisecond)
						}
					}
				}(tIdx)
			}

			pubWG.Wait()
			readWG.Wait()
			close(errCh)
			for err := range errCh {
				t.Fatalf("load test failure: %v", err)
			}

			if lat.gaps != 0 {
				t.Fatalf("server reported %d unexpected gaps", lat.gaps)
			}
			if lat.resyncs != 0 {
				t.Fatalf("server reported %d unexpected resyncs", lat.resyncs)
			}
			n, p50, p95, p99, maxD := lat.percentiles()
			t.Logf("[%s] 32 clients, %d deliveries: fan-out latency p50=%v p95=%v p99=%v max=%v",
				prof, n, p50, p95, p99, maxD)
			if n < numClients*2*eventsPerTopic {
				t.Fatalf("expected >= %d fan-out observations, got %d", numClients*2*eventsPerTopic, n)
			}
			if p95 > 30*time.Millisecond {
				t.Fatalf("[%s] fan-out p95 = %v, exceeds 30ms acceptance gate", prof, p95)
			}
		})
	}
}
