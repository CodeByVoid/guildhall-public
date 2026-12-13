package audit

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// SegmentEnd is the closing trailer line appended when a UTC day segment rolls over (Master Plan C11).
type SegmentEnd struct {
	Day      string   `json:"segment_end"`
	LastSeq  int64    `json:"last_seq"`
	LastHash [32]byte `json:"-"`
}

// DayString returns the UTC calendar day ("YYYY-MM-DD") for a millisecond UTC timestamp.
func DayString(atMs int64) string {
	return time.UnixMilli(atMs).UTC().Format("2006-01-02")
}

// SegmentPath returns "<dir>/YYYY/MM/DD.jsonl" after validating day is strictly "YYYY-MM-DD".
func SegmentPath(dir, day string) (string, error) {
	t, err := time.Parse("2006-01-02", day)
	if err != nil || t.Format("2006-01-02") != day {
		return "", fmt.Errorf("audit: invalid day %q (want YYYY-MM-DD)", day)
	}
	return filepath.Join(dir, t.Format("2006"), t.Format("01"), t.Format("02")+".jsonl"), nil
}

// FormatSegmentLine serializes a Record as a single RFC 8785 canonical JSON line (without trailing \n).
func FormatSegmentLine(rec Record) ([]byte, error) {
	rawDetails := rec.Details
	if len(rawDetails) == 0 {
		rawDetails = json.RawMessage("{}")
	}
	canonDetails, err := CanonicalizeRawJSON(rawDetails)
	if err != nil {
		return nil, err
	}
	obj := map[string]any{
		"seq":       rec.Seq,
		"at":        rec.At,
		"actor":     rec.Actor,
		"action":    rec.Action,
		"target":    rec.Target,
		"details":   json.RawMessage(canonDetails),
		"prev_hash": hex.EncodeToString(rec.PrevHash[:]),
		"hash":      hex.EncodeToString(rec.Hash[:]),
	}
	return CanonicalJSON(obj)
}

// FormatSegmentEndLine serializes a closing segment_end trailer line (without trailing \n).
func FormatSegmentEndLine(end SegmentEnd) ([]byte, error) {
	obj := map[string]any{
		"segment_end": end.Day,
		"last_seq":    end.LastSeq,
		"last_hash":   hex.EncodeToString(end.LastHash[:]),
	}
	return CanonicalJSON(obj)
}

type wireSegmentLine struct {
	// Record fields
	Seq      *int64          `json:"seq"`
	At       *int64          `json:"at"`
	Actor    *string         `json:"actor"`
	Action   *string         `json:"action"`
	Target   *string         `json:"target"`
	Details  json.RawMessage `json:"details"`
	PrevHash string          `json:"prev_hash"`
	Hash     string          `json:"hash"`

	// Trailer fields
	SegmentEnd string `json:"segment_end"`
	LastSeq    *int64 `json:"last_seq"`
	LastHash   string `json:"last_hash"`
}

// ParseSegmentLine decodes one JSONL line as either a Record or a SegmentEnd trailer.
func ParseSegmentLine(line []byte) (*Record, *SegmentEnd, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var w wireSegmentLine
	if err := dec.Decode(&w); err != nil {
		return nil, nil, fmt.Errorf("decode json: %w", err)
	}
	if w.SegmentEnd != "" {
		if w.LastSeq == nil {
			return nil, nil, errors.New("segment_end missing last_seq")
		}
		h, err := decodeHash32(w.LastHash)
		if err != nil {
			return nil, nil, fmt.Errorf("segment_end last_hash: %w", err)
		}
		return nil, &SegmentEnd{
			Day:      w.SegmentEnd,
			LastSeq:  *w.LastSeq,
			LastHash: h,
		}, nil
	}
	if w.Seq == nil || w.At == nil || w.Actor == nil || w.Action == nil || w.Target == nil {
		return nil, nil, errors.New("record line missing required fields")
	}
	prev, err := decodeHash32(w.PrevHash)
	if err != nil {
		return nil, nil, fmt.Errorf("record prev_hash: %w", err)
	}
	hash, err := decodeHash32(w.Hash)
	if err != nil {
		return nil, nil, fmt.Errorf("record hash: %w", err)
	}
	details := w.Details
	if len(details) == 0 {
		details = json.RawMessage("{}")
	}
	return &Record{
		Seq:      *w.Seq,
		At:       *w.At,
		Actor:    *w.Actor,
		Action:   *w.Action,
		Target:   *w.Target,
		Details:  details,
		PrevHash: prev,
		Hash:     hash,
	}, nil, nil
}

func decodeHash32(s string) ([32]byte, error) {
	var out [32]byte
	if len(s) != 64 || strings.ToLower(s) != s {
		return out, fmt.Errorf("want 64 lowercase hex chars, got %q", s)
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return out, fmt.Errorf("invalid hex hash: %w", err)
	}
	copy(out[:], b)
	return out, nil
}

type segmentWriter struct {
	dir    string
	logger *slog.Logger

	mu       sync.Mutex
	curDay   string
	file     *os.File
	lastSeq  int64
	lastHash [32]byte
	hasLast  bool
	dirty    bool
	closed   bool

	stopCh chan struct{}
	doneCh chan struct{}
}

func newSegmentWriter(dir string, fsyncEvery time.Duration, logger *slog.Logger) *segmentWriter {
	sw := &segmentWriter{
		dir:    dir,
		logger: logger,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	if fsyncEvery > 0 {
		go sw.fsyncLoop(fsyncEvery)
	} else {
		close(sw.doneCh)
	}
	return sw
}

func (sw *segmentWriter) fsyncLoop(every time.Duration) {
	defer close(sw.doneCh)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-sw.stopCh:
			return
		case <-t.C:
			if err := sw.sync(); err != nil {
				sw.logger.Warn("audit segment fsync failed", "err", err)
			}
		}
	}
}

func (sw *segmentWriter) append(rec Record) error {
	line, err := FormatSegmentLine(rec)
	if err != nil {
		return err
	}
	day := DayString(rec.At)

	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.closed {
		return errors.New("audit: segment writer closed")
	}

	if sw.file != nil && day != sw.curDay {
		// Day rolled over: emit segment_end trailer for the completed day before switching.
		if sw.hasLast && day > sw.curDay {
			if endLine, err := FormatSegmentEndLine(SegmentEnd{
				Day:      sw.curDay,
				LastSeq:  sw.lastSeq,
				LastHash: sw.lastHash,
			}); err == nil {
				_, _ = sw.file.Write(append(endLine, '\n'))
			}
		}
		_ = sw.file.Sync()
		_ = sw.file.Close()
		sw.file = nil
		sw.dirty = false
	}

	if sw.file == nil {
		p, err := SegmentPath(sw.dir, day)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return fmt.Errorf("audit: mkdir %s: %w", filepath.Dir(p), err)
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
		if err != nil {
			return fmt.Errorf("audit: open segment %s: %w", p, err)
		}
		sw.file = f
		sw.curDay = day
	}

	if _, err := sw.file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("audit: write segment %s: %w", sw.curDay, err)
	}
	sw.lastSeq = rec.Seq
	sw.lastHash = rec.Hash
	sw.hasLast = true
	sw.dirty = true
	return nil
}

func (sw *segmentWriter) sync() error {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.file == nil || !sw.dirty {
		return nil
	}
	if err := sw.file.Sync(); err != nil {
		return err
	}
	sw.dirty = false
	return nil
}

func (sw *segmentWriter) close() error {
	sw.mu.Lock()
	if sw.closed {
		sw.mu.Unlock()
		return nil
	}
	sw.closed = true
	close(sw.stopCh)
	sw.mu.Unlock()

	<-sw.doneCh

	sw.mu.Lock()
	defer sw.mu.Unlock()
	if sw.file == nil {
		return nil
	}
	var errs []error
	if sw.dirty {
		if err := sw.file.Sync(); err != nil {
			errs = append(errs, err)
		}
	}
	if err := sw.file.Close(); err != nil {
		errs = append(errs, err)
	}
	sw.file = nil
	sw.dirty = false
	return errors.Join(errs...)
}

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// RebuildSegment rebuilds <auditDir>/YYYY/MM/DD.jsonl from the verified audit table rows for the
// given UTC day (Master Plan C11: `guildctl audit rebuild-segment <day>`).
// If closeSegment is true, appends the closing segment_end trailer line.
func RebuildSegment(ctx context.Context, q sqlQueryer, auditDir, day string, closeSegment bool) (int64, error) {
	if auditDir == "" {
		return 0, errors.New("audit: auditDir is required")
	}
	dst, err := SegmentPath(auditDir, day)
	if err != nil {
		return 0, err
	}
	startMs, endMs, err := dayBoundsMs(day)
	if err != nil {
		return 0, err
	}

	// Verify the day's DB rows before writing out a segment file so we never bless tampered rows.
	rep, err := verifyDayQuery(ctx, q, day, VerifyOptions{})
	if err != nil {
		return 0, err
	}
	if !rep.OK {
		return 0, &MismatchError{Mismatch: *rep.Mismatch}
	}

	rows, err := q.QueryContext(ctx,
		`SELECT seq, at, actor, action, target, details, prev_hash, hash
		 FROM audit WHERE at >= ? AND at < ? ORDER BY seq ASC`, startMs, endMs)
	if err != nil {
		return 0, fmt.Errorf("audit: query day %s: %w", day, err)
	}
	defer func() { _ = rows.Close() }()

	var buf bytes.Buffer
	var count int64
	var last Record
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return 0, err
		}
		line, err := FormatSegmentLine(rec)
		if err != nil {
			return 0, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
		last = rec
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, fmt.Errorf("audit: no records for day %s", day)
	}
	if closeSegment {
		endLine, err := FormatSegmentEndLine(SegmentEnd{
			Day:      day,
			LastSeq:  last.Seq,
			LastHash: last.Hash,
		})
		if err != nil {
			return 0, err
		}
		buf.Write(endLine)
		buf.WriteByte('\n')
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return 0, fmt.Errorf("audit: mkdir %s: %w", filepath.Dir(dst), err)
	}
	tmp := dst + ".rebuild.tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return 0, fmt.Errorf("audit: create temp segment: %w", err)
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("audit: write temp segment: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("audit: sync temp segment: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return 0, fmt.Errorf("audit: replace segment %s: %w", dst, err)
	}
	return count, nil
}

func dayBoundsMs(day string) (int64, int64, error) {
	t, err := time.Parse("2006-01-02", day)
	if err != nil || t.Format("2006-01-02") != day {
		return 0, 0, fmt.Errorf("audit: invalid day %q (want YYYY-MM-DD)", day)
	}
	start := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return start.UnixMilli(), start.AddDate(0, 0, 1).UnixMilli(), nil
}
