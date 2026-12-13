package audit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// GenesisHash is the 32 zero-byte prev_hash of sequence 1 (Master Plan C11).
var GenesisHash [32]byte

// DefaultSegmentFsync is the periodic fsync interval for daily segment files (C11 audit.segment_fsync).
const DefaultSegmentFsync = time.Second

// Entry is the caller-supplied input for appending one audit record.
type Entry struct {
	Actor      string         // member id, "guildhall-hub", "system", node id or wall id
	OnBehalfOf string         // optional initiator for agent actions (preserved in details["on_behalf_of"])
	Action     string         // "<domain>.<verb>" from C11 catalogue
	Target     string         // target object identifier (optional)
	Details    map[string]any // automatically redacted and canonicalized
	At         int64          // ms UTC; 0 fills from Options.Now()
}

// Record is one immutable, hash-chained row in the audit table and daily JSONL segment file.
type Record struct {
	Seq      int64           `json:"seq"`
	At       int64           `json:"at"`
	Actor    string          `json:"actor"`
	Action   string          `json:"action"`
	Target   string          `json:"target"`
	Details  json.RawMessage `json:"details"`
	PrevHash [32]byte        `json:"-"`
	Hash     [32]byte        `json:"-"`
}

// ChainHead identifies the tip of the audit hash chain.
type ChainHead struct {
	Seq  int64
	Hash [32]byte
}

// ComputeHash computes hash = SHA-256(prev_hash || canonical_json(record without hash)) per Master Plan C11,
// using RFC 8785 JSON canonicalization. It returns the 32-byte digest and the canonical JSON payload.
func ComputeHash(rec Record) ([32]byte, []byte, error) {
	rawDetails := rec.Details
	if len(rawDetails) == 0 {
		rawDetails = json.RawMessage("{}")
	}
	canonDetails, err := CanonicalizeRawJSON(rawDetails)
	if err != nil {
		return [32]byte{}, nil, fmt.Errorf("audit: seq %d details: %w", rec.Seq, err)
	}
	payload := map[string]any{
		"seq":       rec.Seq,
		"at":        rec.At,
		"actor":     rec.Actor,
		"action":    rec.Action,
		"target":    rec.Target,
		"details":   json.RawMessage(canonDetails),
		"prev_hash": hex.EncodeToString(rec.PrevHash[:]),
	}
	canon, err := CanonicalJSON(payload)
	if err != nil {
		return [32]byte{}, nil, fmt.Errorf("audit: seq %d canonical json: %w", rec.Seq, err)
	}
	h := sha256.New()
	h.Write(rec.PrevHash[:])
	h.Write(canon)
	var out [32]byte
	h.Sum(out[:0])
	return out, canon, nil
}

// Options configures Log.
type Options struct {
	// Dir is the root directory for daily JSONL segment files ($GH/audit/YYYY/MM/DD.jsonl).
	// Empty disables writing segment files (DB-only mode for unit tests).
	Dir string

	// SegmentFsync sets the background fsync interval for open segment files.
	// Zero uses DefaultSegmentFsync (1 s). Negative disables the background ticker.
	SegmentFsync time.Duration

	Metrics metrics.AuditRecorder
	Logger  *slog.Logger
	Now     func() time.Time
}

// Log appends hash-chained audit records to SQLite via store.Store and mirrors committed records
// to daily JSONL segment files.
type Log struct {
	store   *store.Store
	seg     *segmentWriter
	metrics metrics.AuditRecorder
	logger  *slog.Logger
	now     func() time.Time
}

// Open initializes an audit Log backed by st.
func Open(st *store.Store, opts Options) (*Log, error) {
	if st == nil {
		return nil, errors.New("audit: store is required")
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	fsyncEvery := opts.SegmentFsync
	if fsyncEvery == 0 {
		fsyncEvery = DefaultSegmentFsync
	}
	l := &Log{
		store:   st,
		metrics: opts.Metrics,
		logger:  opts.Logger,
		now:     opts.Now,
	}
	if opts.Dir != "" {
		l.seg = newSegmentWriter(opts.Dir, fsyncEvery, opts.Logger)
	}
	return l, nil
}

// Append writes one audit record in its own store transaction and appends it to the daily segment file
// once committed.
func (l *Log) Append(ctx context.Context, e Entry) (Record, error) {
	var rec Record
	err := l.store.Tx(ctx, func(w *store.Writer) error {
		var err error
		rec, err = l.AppendTx(ctx, w, e)
		return err
	})
	if err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Record is a convenience wrapper around Append for simple actor/action/target/details calls.
func (l *Log) Record(ctx context.Context, actor, action, target string, details map[string]any) (Record, error) {
	return l.Append(ctx, Entry{
		Actor:   actor,
		Action:  action,
		Target:  target,
		Details: details,
	})
}

// AppendTx inserts one hash-chained audit record inside an existing store write transaction so that
// a domain state change and its audit row commit or roll back atomically (Master Plan C11).
// The daily segment file write runs via Writer.AfterCommit strictly after SQLite commit succeeds.
func (l *Log) AppendTx(ctx context.Context, w *store.Writer, e Entry) (Record, error) {
	if w == nil {
		return Record{}, errors.New("audit: writer is required")
	}
	if e.Actor == "" {
		return Record{}, errors.New("audit: actor is required")
	}
	if e.Action == "" {
		return Record{}, errors.New("audit: action is required")
	}
	at := e.At
	if at == 0 {
		at = l.now().UTC().UnixMilli()
	}

	detailsMap := RedactDetails(e.Details)
	if e.OnBehalfOf != "" {
		if _, exists := detailsMap["on_behalf_of"]; !exists {
			detailsMap["on_behalf_of"] = e.OnBehalfOf
		}
	}
	canonDetails, err := CanonicalJSON(detailsMap)
	if err != nil {
		return Record{}, fmt.Errorf("audit: encode details: %w", err)
	}

	var lastSeq int64
	var lastHashBytes []byte
	prevHash := GenesisHash
	nextSeq := int64(1)

	err = w.QueryRowContext(ctx, `SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1`).Scan(&lastSeq, &lastHashBytes)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Empty table: genesis record.
	case err != nil:
		return Record{}, fmt.Errorf("audit: read chain head: %w", err)
	default:
		if len(lastHashBytes) != 32 {
			return Record{}, fmt.Errorf("audit: corrupt chain head at seq %d: hash len %d (want 32)", lastSeq, len(lastHashBytes))
		}
		copy(prevHash[:], lastHashBytes)
		nextSeq = lastSeq + 1
	}

	rec := Record{
		Seq:      nextSeq,
		At:       at,
		Actor:    e.Actor,
		Action:   e.Action,
		Target:   e.Target,
		Details:  json.RawMessage(canonDetails),
		PrevHash: prevHash,
	}
	hash, _, err := ComputeHash(rec)
	if err != nil {
		return Record{}, err
	}
	rec.Hash = hash

	_, err = w.ExecContext(ctx,
		`INSERT INTO audit (seq, at, actor, action, target, details, prev_hash, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Seq, rec.At, rec.Actor, rec.Action, rec.Target, string(rec.Details), rec.PrevHash[:], rec.Hash[:],
	)
	if err != nil {
		return Record{}, fmt.Errorf("audit: insert seq %d: %w", rec.Seq, err)
	}

	w.AfterCommit(func() {
		l.onCommitted(rec)
	})
	return rec, nil
}

func (l *Log) onCommitted(rec Record) {
	if l.metrics != nil {
		l.metrics.IncRecord(Domain(rec.Action))
	}
	if l.seg != nil {
		if err := l.seg.append(rec); err != nil {
			// Master Plan C11 failure mode: SQLite table remains the source of truth;
			// segment can be rebuilt with `guildctl audit rebuild-segment <day>`.
			l.logger.Error("audit segment write failed (table remains authoritative)",
				"seq", rec.Seq, "err", err)
		}
	}
}

// Head returns the latest chain head from SQLite, or (ChainHead{}, false, nil) if the table is empty.
func (l *Log) Head(ctx context.Context) (ChainHead, bool, error) {
	var head ChainHead
	var found bool
	err := l.store.Read(ctx, func(r *store.Reader) error {
		var h []byte
		err := r.QueryRowContext(ctx, `SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1`).Scan(&head.Seq, &h)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(h) != 32 {
			return fmt.Errorf("audit: head seq %d hash length %d, want 32", head.Seq, len(h))
		}
		copy(head.Hash[:], h)
		found = true
		return nil
	})
	return head, found, err
}

// Sync flushes and fsyncs the currently open segment file, if any.
func (l *Log) Sync() error {
	if l.seg == nil {
		return nil
	}
	return l.seg.sync()
}

// Close stops background fsyncing and cleanly fsyncs and closes the segment file.
func (l *Log) Close() error {
	if l.seg == nil {
		return nil
	}
	return l.seg.close()
}
