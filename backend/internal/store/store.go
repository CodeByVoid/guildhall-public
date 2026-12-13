package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store/migrations"
)

var (
	// ErrBusy: a write waited longer than Options.BusyAfter in the queue (C1 maps it to
	// unavailable/store_busy).
	ErrBusy = errors.New("store: write queue busy")
	// ErrClosed: the store is closed.
	ErrClosed = errors.New("store: closed")
)

// CommittedEvent is an event row after its transaction committed.
type CommittedEvent struct {
	Topic   string
	Seq     int64
	Type    string
	Payload []byte
	At      int64 // ms UTC
}

// Store is the hub database: one writer goroutine and a pool of read-only connections.
type Store struct {
	opts    Options
	writeDB *sql.DB
	wconn   *sql.Conn
	readDB  *sql.DB

	mu     sync.RWMutex // guards closed and sends on reqs
	closed bool
	reqs   chan *txReq

	hooksMu sync.RWMutex
	hooks   []func([]CommittedEvent)

	writerDone chan struct{}
	closeOnce  sync.Once
	closeErr   error
}

// Open opens (or creates) the database, checks it, applies pending migrations and starts the writer.
func Open(ctx context.Context, opts Options) (*Store, error) {
	o, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(o.Path), 0o700); err != nil {
		return nil, fmt.Errorf("store: create database directory: %w", err)
	}
	s := &Store{opts: o, reqs: make(chan *txReq, o.WriteQueue), writerDone: make(chan struct{})}
	if err := s.openWriter(ctx); err != nil {
		return nil, errors.Join(err, s.closeDBs())
	}
	all, err := migrations.All()
	if err != nil {
		return nil, errors.Join(err, s.closeDBs())
	}
	if err := migrate(ctx, s.wconn, all, latest(all), o); err != nil {
		return nil, errors.Join(err, s.closeDBs())
	}
	s.readDB = openReaderDB(o)
	if err := s.readDB.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("store: open reader pool: %w", err), s.closeDBs())
	}
	go s.runWriter()
	return s, nil
}

func (s *Store) openWriter(ctx context.Context) error {
	s.writeDB = openWriterDB(s.opts)
	conn, err := s.writeDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: open writer connection to %s: %w", s.opts.Path, err)
	}
	s.wconn = conn
	var mode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("store: read journal_mode: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("store: journal_mode is %q, want wal", mode)
	}
	var check string
	if err := conn.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil {
		return fmt.Errorf("store: quick_check: %w", err)
	}
	if check != "ok" {
		return fmt.Errorf("store: quick_check failed: %s", check)
	}
	return nil
}

// Read runs fn in a read-only transaction on a pooled reader (a consistent WAL snapshot).
func (s *Store) Read(ctx context.Context, fn func(r *Reader) error) error {
	if s.isClosed() {
		return ErrClosed
	}
	tx, err := s.readDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin read: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // read-only: rollback just ends the snapshot
	return fn(&Reader{tx: tx})
}

// Path returns the database file path configured on Open.
func (s *Store) Path() string { return s.opts.Path }

// Ping round-trips through the writer goroutine (the guildd watchdog uses it).
func (s *Store) Ping(ctx context.Context) error {
	return s.Tx(ctx, func(*Writer) error { return nil })
}

// OnCommit registers fn to receive committed events in seq order. fn runs on the writer goroutine:
// it must return quickly and must not call Tx.
func (s *Store) OnCommit(fn func([]CommittedEvent)) {
	s.hooksMu.Lock()
	defer s.hooksMu.Unlock()
	s.hooks = append(s.hooks, fn)
}

// Close stops accepting writes, lets the writer finish what is queued and closes every connection.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		close(s.reqs)
		s.mu.Unlock()
		<-s.writerDone
		s.closeErr = s.closeDBs()
	})
	return s.closeErr
}

func (s *Store) isClosed() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.closed
}

func (s *Store) closeDBs() error {
	// Readers first: the writer must be the last connection so SQLite checkpoints and removes the WAL.
	var errs []error
	if s.readDB != nil {
		errs = append(errs, s.readDB.Close())
	}
	if s.wconn != nil {
		errs = append(errs, s.wconn.Close())
	}
	if s.writeDB != nil {
		errs = append(errs, s.writeDB.Close())
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("store: close: %w", err)
	}
	return nil
}

// Reader is a read-only transaction.
type Reader struct{ tx *sql.Tx }

// QueryContext runs a query in the read snapshot.
func (r *Reader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return r.tx.QueryContext(ctx, query, args...)
}

// QueryRowContext runs a single-row query in the read snapshot.
func (r *Reader) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return r.tx.QueryRowContext(ctx, query, args...)
}

func nowMs(now func() time.Time) int64 { return now().UnixMilli() }
