package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder collects OnCommit calls.
type recorder struct {
	mu    sync.Mutex
	calls [][]CommittedEvent
}

func (r *recorder) hook(evs []CommittedEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]CommittedEvent(nil), evs...))
}

func (r *recorder) all() []CommittedEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []CommittedEvent
	for _, c := range r.calls {
		out = append(out, c...)
	}
	return out
}

func (r *recorder) sizes() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]int, len(r.calls))
	for i, c := range r.calls {
		out[i] = len(c)
	}
	return out
}

func appendOne(s *Store, topic, payload string) error {
	return s.Tx(context.Background(), func(w *Writer) error {
		_, err := w.AppendEvent(context.Background(), topic, "test.event", []byte(payload))
		return err
	})
}

func TestWriterOrdering(t *testing.T) {
	o := testOptions(t, "lean")
	o.BatchWindow = time.Millisecond
	s := openTest(t, o)
	rec := &recorder{}
	s.OnCommit(rec.hook)

	const producers, perProducer = 10, 50
	var wg sync.WaitGroup
	errs := make(chan error, producers)
	for p := range producers {
		wg.Go(func() {
			for i := range perProducer {
				err := s.Tx(context.Background(), func(w *Writer) error {
					payload := []byte(fmt.Sprintf("%d:%d", p, i))
					if _, err := w.AppendEvent(context.Background(), "shared", "test.event", payload); err != nil {
						return err
					}
					_, err := w.AppendEvent(context.Background(), fmt.Sprintf("p%d", p), "test.event", payload)
					return err
				})
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	events := rec.all()
	lastSeq := map[string]int64{}
	lastIdx := map[int]int{}
	for _, e := range events {
		if e.Seq != lastSeq[e.Topic]+1 {
			t.Fatalf("topic %s: seq %d after %d (gap or reorder in OnCommit)", e.Topic, e.Seq, lastSeq[e.Topic])
		}
		lastSeq[e.Topic] = e.Seq
		if e.Topic != "shared" {
			continue
		}
		var p, i int
		if _, err := fmt.Sscanf(string(e.Payload), "%d:%d", &p, &i); err != nil {
			t.Fatal(err)
		}
		if prev, ok := lastIdx[p]; ok && i != prev+1 {
			t.Fatalf("producer %d: event %d committed after %d", p, i, prev)
		}
		lastIdx[p] = i
	}
	if lastSeq["shared"] != producers*perProducer {
		t.Fatalf("shared topic last seq = %d, want %d", lastSeq["shared"], producers*perProducer)
	}
	if n := readInt(t, s, "SELECT count(*) FROM event"); n != 2*producers*perProducer {
		t.Fatalf("event rows = %d, want %d", n, 2*producers*perProducer)
	}
	if n := readInt(t, s, "SELECT last_seq FROM topic_seq WHERE topic = 'shared'"); n != producers*perProducer {
		t.Fatalf("topic_seq shared = %d", n)
	}
}

func TestWriterBatchesAt64Events(t *testing.T) {
	o := testOptions(t, "lean")
	o.BatchWindow = time.Hour // only the event count may close a group
	s := openTest(t, o)
	rec := &recorder{}
	s.OnCommit(rec.hook)

	var wg sync.WaitGroup
	for i := range 128 {
		wg.Go(func() {
			if err := appendOne(s, "batch", fmt.Sprint(i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got := rec.sizes(); len(got) != 2 || got[0] != 64 || got[1] != 64 {
		t.Fatalf("commit groups = %v, want [64 64]", got)
	}
}

func TestWriterFlushesEventsAfterWindow(t *testing.T) {
	o := testOptions(t, "lean")
	o.BatchWindow = 80 * time.Millisecond
	s := openTest(t, o)
	rec := &recorder{}
	s.OnCommit(rec.hook)

	start := time.Now()
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := appendOne(s, "w", "first"); err != nil {
			t.Error(err)
		}
	})
	time.Sleep(20 * time.Millisecond)
	wg.Go(func() {
		if err := appendOne(s, "w", "second"); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	if elapsed := time.Since(start); elapsed < o.BatchWindow {
		t.Fatalf("event group committed after %v, before the %v window", elapsed, o.BatchWindow)
	}
	if got := rec.sizes(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("commit groups = %v, want one group of 2 events", got)
	}
}

func TestWriterCommitsAtOnceWithoutEvents(t *testing.T) {
	o := testOptions(t, "lean")
	o.BatchWindow = time.Hour
	s := openTest(t, o)
	start := time.Now()
	if err := s.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("event-less Tx took %v, want an immediate commit", elapsed)
	}
}

func TestTxErrorRollsBackOnlyItsOwnWrites(t *testing.T) {
	o := testOptions(t, "lean")
	o.BatchWindow = 150 * time.Millisecond
	s := openTest(t, o)
	rec := &recorder{}
	s.OnCommit(rec.hook)
	ctx := context.Background()
	insert := func(topic string, fail bool) error {
		return s.Tx(ctx, func(w *Writer) error {
			if _, err := w.AppendEvent(ctx, topic, "test.event", nil); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx, "INSERT INTO build_counters (counter_key, next_value, updated_at) VALUES (?, 1, 0)", topic); err != nil {
				return err
			}
			if fail {
				return errors.New("boom")
			}
			return nil
		})
	}
	var wg sync.WaitGroup
	results := make([]error, 3)
	for i, name := range []string{"a", "b", "c"} {
		wg.Go(func() { results[i] = insert(name, name == "b") })
		time.Sleep(10 * time.Millisecond)
	}
	wg.Wait()
	if results[0] != nil || results[2] != nil || results[1] == nil || results[1].Error() != "boom" {
		t.Fatalf("results = %v, want nil, boom, nil", results)
	}
	if n := readInt(t, s, "SELECT count(*) FROM build_counters WHERE counter_key IN ('a','c')"); n != 2 {
		t.Fatalf("rows of a and c = %d, want 2", n)
	}
	if n := readInt(t, s, "SELECT count(*) FROM build_counters WHERE counter_key = 'b'"); n != 0 {
		t.Fatal("the failed Tx's row was committed")
	}
	if n := readInt(t, s, "SELECT count(*) FROM topic_seq WHERE topic = 'b'"); n != 0 {
		t.Fatal("the failed Tx's seq allocation was committed")
	}
	if got := rec.sizes(); len(got) != 1 || got[0] != 2 {
		t.Fatalf("commit groups = %v, want one group with the 2 surviving events", got)
	}
}

func TestTxPanicBecomesError(t *testing.T) {
	s := openTest(t, testOptions(t, "lean"))
	err := s.Tx(context.Background(), func(*Writer) error { panic("bad") })
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("err = %v, want panic error", err)
	}
	if err := s.Ping(context.Background()); err != nil {
		t.Fatalf("writer dead after a panic: %v", err)
	}
}

func TestErrBusyWhenQueuedTooLong(t *testing.T) {
	o := testOptions(t, "lean")
	o.BusyAfter = 50 * time.Millisecond
	o.WriteQueue = 1
	s := openTest(t, o)
	ctx := context.Background()
	release := make(chan struct{})
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = s.Tx(ctx, func(*Writer) error { close(started); <-release; return nil })
	})
	<-started
	queued := make(chan error, 1)
	go func() { queued <- s.Ping(ctx) }() // fills the 1-slot queue and waits there
	time.Sleep(10 * time.Millisecond)
	if err := s.Ping(ctx); !errors.Is(err, ErrBusy) {
		t.Fatalf("send to a full queue: err = %v, want ErrBusy", err)
	}
	time.Sleep(60 * time.Millisecond)
	close(release)
	wg.Wait()
	if err := <-queued; !errors.Is(err, ErrBusy) {
		t.Fatalf("request queued > BusyAfter: err = %v, want ErrBusy", err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatalf("Ping after the stall: %v", err)
	}
}

func TestClosedStoreRefusesWork(t *testing.T) {
	s, err := Open(context.Background(), testOptions(t, "lean"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Tx after Close: %v, want ErrClosed", err)
	}
	if err := s.Read(context.Background(), func(*Reader) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read after Close: %v, want ErrClosed", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestAppendEventOutsideTxIsRefused(t *testing.T) {
	s := openTest(t, testOptions(t, "lean"))
	var kept *Writer
	if err := s.Tx(context.Background(), func(w *Writer) error { kept = w; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := kept.AppendEvent(context.Background(), "t", "x", nil); err == nil {
		t.Fatal("AppendEvent after the Tx returned succeeded")
	}
}

func TestAfterCommitRunsOnlyOnCommit(t *testing.T) {
	s := openTest(t, testOptions(t, "lean"))
	ctx := context.Background()
	var ran []string
	if err := s.Tx(ctx, func(w *Writer) error {
		w.AfterCommit(func() { ran = append(ran, "ok1") })
		w.AfterCommit(func() { ran = append(ran, "ok2") })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Tx(ctx, func(w *Writer) error {
		w.AfterCommit(func() { ran = append(ran, "rolled-back") })
		return errors.New("abort")
	}); err == nil {
		t.Fatal("expected error")
	}
	if !slices.Equal(ran, []string{"ok1", "ok2"}) {
		t.Fatalf("afterCommit ran = %v, want [ok1 ok2]", ran)
	}
}
