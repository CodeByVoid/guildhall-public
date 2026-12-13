package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// DefaultIdempotencyTTL is the 24-hour response cache window (Dev Plan §2.3, Master Plan C1).
	DefaultIdempotencyTTL = 24 * time.Hour
	// DefaultIdempotencyPruneInterval is the hourly expiry sweep interval (Master Plan C1).
	DefaultIdempotencyPruneInterval = time.Hour

	idempotencyRecordVersion = 1
)

// IdempotencyLookupStatus describes the outcome of checking SQLite table `idempotency`.
type IdempotencyLookupStatus int

const (
	IdemMiss IdempotencyLookupStatus = iota
	IdemHit
	IdemMismatch
)

type idempotencyRecord struct {
	Version      int    `json:"v"`
	Procedure    string `json:"procedure"`
	RequestHash  string `json:"req_hash"`
	ResponseBody []byte `json:"resp_bytes"`
}

// IdempotencyConfig configures IdempotencyStore.
type IdempotencyConfig struct {
	TTL time.Duration    // <= 0 uses DefaultIdempotencyTTL (24 h)
	Now func() time.Time // nil uses time.Now
}

type inFlightEntry struct {
	done chan struct{}
}

// IdempotencyStore persists RPC mutation responses in SQLite table `idempotency` (0001_init.sql),
// keyed by (member_id, procedure, idempotency_key) with request payload hashing and 24-hour TTL.
// Concurrent requests sharing the same composite key are serialized so the underlying handler runs
// at most once.
type IdempotencyStore struct {
	st  *store.Store
	ttl time.Duration
	now func() time.Time

	inflightMu sync.Mutex
	inflight   map[string]*inFlightEntry
}

// NewIdempotencyStore constructs an IdempotencyStore backed by st.
func NewIdempotencyStore(st *store.Store, cfg IdempotencyConfig) (*IdempotencyStore, error) {
	if st == nil {
		return nil, errors.New("api: store is required for IdempotencyStore")
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultIdempotencyTTL
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &IdempotencyStore{
		st:       st,
		ttl:      ttl,
		now:      now,
		inflight: make(map[string]*inFlightEntry),
	}, nil
}

// CompositeKey encodes (memberID, procedure, idemKey) into a collision-free primary key string for
// SQLite `idempotency.key`.
func CompositeKey(memberID, procedure, idemKey string) string {
	return "v1:" +
		strconv.Itoa(len(memberID)) + ":" + memberID + ":" +
		strconv.Itoa(len(procedure)) + ":" + procedure + ":" +
		idemKey
}

// HashProtoRequest computes a deterministic SHA-256 hex digest of a protobuf request message.
func HashProtoRequest(msg proto.Message) (string, error) {
	if msg == nil {
		sum := sha256.Sum256(nil)
		return hex.EncodeToString(sum[:]), nil
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return "", fmt.Errorf("api: marshal request for idempotency hash: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// AcquireKey serializes concurrent callers sharing compositeKey. Callers must invoke the returned
// release function when finished. Returns ctx.Err() if ctx is canceled while waiting.
func (s *IdempotencyStore) AcquireKey(ctx context.Context, compositeKey string) (release func(), err error) {
	for {
		s.inflightMu.Lock()
		existing, busy := s.inflight[compositeKey]
		if !busy {
			entry := &inFlightEntry{done: make(chan struct{})}
			s.inflight[compositeKey] = entry
			s.inflightMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					s.inflightMu.Lock()
					delete(s.inflight, compositeKey)
					s.inflightMu.Unlock()
					close(entry.done)
				})
			}, nil
		}
		s.inflightMu.Unlock()

		select {
		case <-existing.done:
			// First caller finished; loop to acquire or inspect committed result.
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Lookup checks SQLite table `idempotency` for an unexpired entry matching (memberID, procedure,
// idemKey) and validates reqHash. Expired rows (>= TTL old) return IdemMiss so the caller re-executes.
func (s *IdempotencyStore) Lookup(ctx context.Context, memberID, procedure, idemKey, reqHash string) (IdempotencyLookupStatus, []byte, error) {
	key := CompositeKey(memberID, procedure, idemKey)
	var (
		rawBlob []byte
		atMs    int64
		found   bool
	)
	err := s.st.Read(ctx, func(rd *store.Reader) error {
		qerr := rd.QueryRowContext(ctx, `
			SELECT response, at FROM idempotency WHERE key = ?`, key).Scan(&rawBlob, &atMs)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("api: lookup idempotency key: %w", qerr)
		}
		found = true
		return nil
	})
	if err != nil {
		return IdemMiss, nil, err
	}
	if !found {
		return IdemMiss, nil, nil
	}

	nowMs := s.now().UTC().UnixMilli()
	if nowMs-atMs >= s.ttl.Milliseconds() {
		return IdemMiss, nil, nil
	}

	var rec idempotencyRecord
	if err := json.Unmarshal(rawBlob, &rec); err != nil {
		return IdemMiss, nil, fmt.Errorf("api: decode idempotency record: %w", err)
	}
	if rec.Version != idempotencyRecordVersion || rec.Procedure != procedure {
		return IdemMismatch, nil, nil
	}
	if rec.RequestHash != reqHash {
		return IdemMismatch, nil, nil
	}
	return IdemHit, rec.ResponseBody, nil
}

// Save persists a successful mutation response in its own store transaction.
func (s *IdempotencyStore) Save(ctx context.Context, memberID, procedure, idemKey, reqHash string, resp proto.Message) error {
	return s.st.Tx(ctx, func(w *store.Writer) error {
		return s.SaveTx(ctx, w, memberID, procedure, idemKey, reqHash, resp)
	})
}

// SaveTx persists a successful mutation response inside an existing store write transaction so the
// mutation and its idempotency row commit atomically (Master Plan C1).
func (s *IdempotencyStore) SaveTx(ctx context.Context, w *store.Writer, memberID, procedure, idemKey, reqHash string, resp proto.Message) error {
	respBytes, err := proto.MarshalOptions{Deterministic: true}.Marshal(resp)
	if err != nil {
		return fmt.Errorf("api: marshal response for idempotency: %w", err)
	}
	blob, err := json.Marshal(idempotencyRecord{
		Version:      idempotencyRecordVersion,
		Procedure:    procedure,
		RequestHash:  reqHash,
		ResponseBody: respBytes,
	})
	if err != nil {
		return fmt.Errorf("api: encode idempotency record: %w", err)
	}
	key := CompositeKey(memberID, procedure, idemKey)
	nowMs := s.now().UTC().UnixMilli()
	if _, err := w.ExecContext(ctx, `
		INSERT OR REPLACE INTO idempotency (key, member_id, response, at)
		VALUES (?, ?, ?, ?)`, key, memberID, blob, nowMs); err != nil {
		return fmt.Errorf("api: save idempotency row: %w", err)
	}
	return nil
}

// PruneExpired deletes all rows from SQLite table `idempotency` older than or equal to TTL and
// returns the number of rows deleted.
func (s *IdempotencyStore) PruneExpired(ctx context.Context) (int64, error) {
	cutoffMs := s.now().UTC().UnixMilli() - s.ttl.Milliseconds()
	var deleted int64
	err := s.st.Tx(ctx, func(w *store.Writer) error {
		res, err := w.ExecContext(ctx, `DELETE FROM idempotency WHERE at <= ?`, cutoffMs)
		if err != nil {
			return fmt.Errorf("api: prune expired idempotency rows: %w", err)
		}
		deleted, err = res.RowsAffected()
		return err
	})
	return deleted, err
}

// StartPruner runs PruneExpired periodically until ctx is canceled (Master Plan C1: swept hourly).
// Optional onError receives prune failures for logging.
func (s *IdempotencyStore) StartPruner(ctx context.Context, interval time.Duration, onError func(error)) {
	if interval <= 0 {
		interval = DefaultIdempotencyPruneInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if _, err := s.PruneExpired(ctx); err != nil && onError != nil && ctx.Err() == nil {
				onError(err)
			}
		}
	}
}

// IdempotencyHandle is attached to handler contexts when a request carries an idempotency key.
// Handlers that want strict crash-atomic persistence may call SaveTx inside their own store.Tx;
// otherwise the API interceptor saves the response automatically on Send.
type IdempotencyHandle struct {
	store     *IdempotencyStore
	memberID  string
	procedure string
	idemKey   string
	reqHash   string
	saved     atomic.Bool
}

type idempotencyHandleCtxKey struct{}

func withIdempotencyHandle(ctx context.Context, h *IdempotencyHandle) context.Context {
	return context.WithValue(ctx, idempotencyHandleCtxKey{}, h)
}

// IdempotencyFromContext returns the active IdempotencyHandle for the current RPC, if any.
func IdempotencyFromContext(ctx context.Context) (*IdempotencyHandle, bool) {
	h, ok := ctx.Value(idempotencyHandleCtxKey{}).(*IdempotencyHandle)
	return h, ok && h != nil
}

// Key returns the caller-supplied idempotency key.
func (h *IdempotencyHandle) Key() string { return h.idemKey }

// SaveTx persists resp into table `idempotency` inside the caller's existing store.Writer
// transaction and marks the response saved so the API interceptor will not write a second tx.
func (h *IdempotencyHandle) SaveTx(ctx context.Context, w *store.Writer, resp proto.Message) error {
	if err := h.store.SaveTx(ctx, w, h.memberID, h.procedure, h.idemKey, h.reqHash, resp); err != nil {
		return err
	}
	w.AfterCommit(func() {
		h.saved.Store(true)
	})
	return nil
}

func (h *IdempotencyHandle) wasSaved() bool { return h.saved.Load() }
