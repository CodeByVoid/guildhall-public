package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type txReq struct {
	ctx      context.Context
	fn       func(w *Writer) error
	done     chan error // buffered(1): the writer never blocks on a reply
	enqueued time.Time
}

// Writer is the handle a Tx function writes through. It is valid only while that function runs.
type Writer struct {
	tx          *sql.Tx
	now         func() time.Time
	events      []CommittedEvent
	afterCommit []func()
	ended       bool
}

// AfterCommit registers fn to run on the writer goroutine strictly after the transaction commits,
// in commit order, before Tx returns. If the savepoint or commit group rolls back, fn never runs.
// fn must return quickly and must not call Store.Tx.
func (w *Writer) AfterCommit(fn func()) {
	if fn == nil || w.ended {
		return
	}
	w.afterCommit = append(w.afterCommit, fn)
}

// ExecContext runs a statement in the write transaction.
func (w *Writer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return w.tx.ExecContext(ctx, query, args...)
}

// QueryContext runs a query in the write transaction (sees its own uncommitted writes).
func (w *Writer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return w.tx.QueryContext(ctx, query, args...)
}

// QueryRowContext runs a single-row query in the write transaction.
func (w *Writer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return w.tx.QueryRowContext(ctx, query, args...)
}

// AppendEvent assigns the next seq of topic and stores the event in the same transaction as the state
// change that produced it. Subscribers see it through OnCommit only after the commit.
func (w *Writer) AppendEvent(ctx context.Context, topic, typ string, payload []byte) (int64, error) {
	if w.ended {
		return 0, errors.New("store: AppendEvent after the Tx function returned")
	}
	if topic == "" || typ == "" {
		return 0, errors.New("store: AppendEvent needs a topic and a type")
	}
	if payload == nil {
		payload = []byte{}
	}
	var seq int64
	err := w.tx.QueryRowContext(ctx, `INSERT INTO topic_seq (topic, last_seq) VALUES (?, 1)
		ON CONFLICT(topic) DO UPDATE SET last_seq = last_seq + 1 RETURNING last_seq`, topic).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("store: next seq for topic %q: %w", topic, err)
	}
	at := nowMs(w.now)
	if _, err := w.tx.ExecContext(ctx, `INSERT INTO event (topic, seq, type, payload, at) VALUES (?, ?, ?, ?, ?)`,
		topic, seq, typ, payload, at); err != nil {
		return 0, fmt.Errorf("store: append event %s/%d: %w", topic, seq, err)
	}
	w.events = append(w.events, CommittedEvent{Topic: topic, Seq: seq, Type: typ, Payload: payload, At: at})
	return seq, nil
}

// Tx runs fn on the writer goroutine inside a savepoint of the current commit group. It returns after
// the group committed (nil) or failed, or with fn's own error (fn's writes are rolled back alone).
// A request still queued after Options.BusyAfter fails with ErrBusy.
func (s *Store) Tx(ctx context.Context, fn func(w *Writer) error) error {
	if fn == nil {
		return errors.New("store: Tx needs a function")
	}
	req := &txReq{ctx: ctx, fn: fn, done: make(chan error, 1), enqueued: time.Now()}
	if err := s.enqueue(ctx, req); err != nil {
		return err
	}
	return <-req.done
}

func (s *Store) enqueue(ctx context.Context, req *txReq) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ErrClosed
	}
	t := time.NewTimer(s.opts.BusyAfter)
	defer t.Stop()
	select {
	case s.reqs <- req:
		if s.opts.Metrics != nil {
			s.opts.Metrics.SetQueueLength(len(s.reqs))
		}
		return nil
	case <-t.C:
		if s.opts.Metrics != nil {
			s.opts.Metrics.IncBusy()
		}
		return ErrBusy
	case <-ctx.Done():
		return fmt.Errorf("store: waiting for the write queue: %w", ctx.Err())
	}
}

func (s *Store) runWriter() {
	defer close(s.writerDone)
	for {
		first, ok := <-s.reqs
		if !ok {
			return
		}
		s.runGroup(first)
	}
}

// group is one SQL transaction shared by several requests.
type group struct {
	tx          *sql.Tx
	started     time.Time
	pending     []*txReq // succeeded, waiting for the commit
	events      []CommittedEvent
	afterCommit []func()
	err         error // the group itself failed; everything rolls back
}

// runGroup commits first and every request that joins before the group closes: at BatchMaxEvents
// events, at BatchWindow after it opened, or at once when no event is pending and the queue is empty.
func (s *Store) runGroup(first *txReq) {
	if s.opts.Metrics != nil {
		s.opts.Metrics.SetQueueLength(len(s.reqs))
	}
	started := time.Now()
	tx, err := s.wconn.BeginTx(context.Background(), nil)
	if err != nil {
		err = fmt.Errorf("store: begin write: %w", err)
		if s.opts.Metrics != nil {
			s.opts.Metrics.ObserveTx(time.Since(started), 0, err)
		}
		first.done <- err
		return
	}
	g := &group{tx: tx, started: started}
	s.runOne(g, first)
	window := time.NewTimer(s.opts.BatchWindow)
	defer window.Stop()
	for g.err == nil && len(g.events) < s.opts.BatchMaxEvents {
		req, ok, closeNow := s.nextJoin(window, len(g.events) > 0)
		if closeNow || !ok {
			break
		}
		if s.opts.Metrics != nil {
			s.opts.Metrics.SetQueueLength(len(s.reqs))
		}
		s.runOne(g, req)
	}
	s.finish(g)
}

// nextJoin waits for the next request of the open group. closeNow reports that the group should
// commit now; ok is false when the queue was closed.
func (s *Store) nextJoin(window *time.Timer, haveEvents bool) (req *txReq, ok, closeNow bool) {
	if !haveEvents {
		select {
		case <-window.C:
			return nil, true, true
		case req, ok = <-s.reqs:
			return req, ok, false
		default:
			return nil, true, true
		}
	}
	select {
	case <-window.C:
		return nil, true, true
	case req, ok = <-s.reqs:
		return req, ok, false
	}
}

func (s *Store) runOne(g *group, req *txReq) {
	if wait := time.Since(req.enqueued); wait > s.opts.BusyAfter {
		if s.opts.Metrics != nil {
			s.opts.Metrics.IncBusy()
		}
		req.done <- ErrBusy
		return
	}
	if err := req.ctx.Err(); err != nil {
		req.done <- fmt.Errorf("store: write cancelled before it ran: %w", err)
		return
	}
	ctx := context.Background()
	if _, err := g.tx.ExecContext(ctx, "SAVEPOINT guild_tx"); err != nil {
		g.err = fmt.Errorf("store: savepoint: %w", err)
		req.done <- g.err
		return
	}
	w := &Writer{tx: g.tx, now: s.opts.Now}
	fnErr := callFn(req, w)
	w.ended = true
	if fnErr != nil {
		if _, err := g.tx.ExecContext(ctx, "ROLLBACK TO guild_tx; RELEASE guild_tx"); err != nil {
			g.err = fmt.Errorf("store: roll back savepoint: %w", err)
			req.done <- errors.Join(fnErr, g.err)
			return
		}
		req.done <- fnErr
		return
	}
	if _, err := g.tx.ExecContext(ctx, "RELEASE guild_tx"); err != nil {
		g.err = fmt.Errorf("store: release savepoint: %w", err)
		req.done <- g.err
		return
	}
	g.pending = append(g.pending, req)
	g.events = append(g.events, w.events...)
	g.afterCommit = append(g.afterCommit, w.afterCommit...)
}

func callFn(req *txReq, w *Writer) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("store: Tx function panicked: %v", r)
		}
	}()
	return req.fn(w)
}

// finish commits (or rolls back) the group, runs the OnCommit hooks in seq order, then replies.
func (s *Store) finish(g *group) {
	err := g.err
	if err == nil {
		if cerr := g.tx.Commit(); cerr != nil {
			err = fmt.Errorf("store: commit: %w", cerr)
		}
	} else if rerr := g.tx.Rollback(); rerr != nil {
		err = errors.Join(err, fmt.Errorf("store: roll back group: %w", rerr))
	}
	if err != nil {
		s.opts.Logger.Error("store write group failed", "err", err, "requests", len(g.pending))
	} else {
		for _, fn := range g.afterCommit {
			fn()
		}
		if len(g.events) > 0 {
			s.runHooks(g.events)
		}
	}
	if s.opts.Metrics != nil {
		s.opts.Metrics.ObserveTx(time.Since(g.started), len(g.events), err)
		s.opts.Metrics.SetQueueLength(len(s.reqs))
	}
	for _, req := range g.pending {
		req.done <- err
	}
}

func (s *Store) runHooks(events []CommittedEvent) {
	s.hooksMu.RLock()
	hooks := s.hooks
	s.hooksMu.RUnlock()
	for _, h := range hooks {
		h(events)
	}
}
