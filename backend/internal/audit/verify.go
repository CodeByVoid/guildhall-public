package audit

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// MismatchKind classifies an audit chain integrity failure.
type MismatchKind string

const (
	MismatchGap             MismatchKind = "seq_gap"
	MismatchPrevHash        MismatchKind = "prev_hash_mismatch"
	MismatchHash            MismatchKind = "hash_mismatch"
	MismatchInvalidDetails  MismatchKind = "invalid_details"
	MismatchSegmentMissing  MismatchKind = "segment_missing"
	MismatchSegmentCorrupt  MismatchKind = "segment_corrupt"
	MismatchSegmentDiverged MismatchKind = "segment_diverged"
	MismatchHeadMismatch    MismatchKind = "head_mismatch"
)

// Mismatch describes the first detected integrity violation and its exact seq.
type Mismatch struct {
	Seq    int64        `json:"seq"`
	Kind   MismatchKind `json:"kind"`
	Day    string       `json:"day,omitempty"`
	Detail string       `json:"detail"`
}

// MismatchError wraps a Mismatch as a Go error so callers can inspect errors.As for exact Seq.
type MismatchError struct {
	Mismatch Mismatch
}

func (e *MismatchError) Error() string {
	if e.Mismatch.Day != "" {
		return fmt.Sprintf("audit verify failed at seq %d (%s, day %s): %s",
			e.Mismatch.Seq, e.Mismatch.Kind, e.Mismatch.Day, e.Mismatch.Detail)
	}
	return fmt.Sprintf("audit verify failed at seq %d (%s): %s",
		e.Mismatch.Seq, e.Mismatch.Kind, e.Mismatch.Detail)
}

// VerifyOptions controls optional segment cross-checking and external head-hash checks.
type VerifyOptions struct {
	AuditDir        string     // when non-empty, cross-checks segment files in AuditDir
	RequireSegments bool       // when true, a missing segment file for a checked day is a failure
	ExpectedHead    *ChainHead // when non-nil, verifies final (LastSeq, HeadHash) matches
}

// VerifyReport summarizes one verification run.
type VerifyReport struct {
	OK              bool      `json:"ok"`
	Checked         int64     `json:"checked"`
	FirstSeq        int64     `json:"first_seq,omitempty"`
	LastSeq         int64     `json:"last_seq,omitempty"`
	HeadHash        [32]byte  `json:"-"`
	HeadHashHex     string    `json:"head_hash,omitempty"`
	SegmentsChecked int       `json:"segments_checked"`
	Mismatch        *Mismatch `json:"mismatch,omitempty"`
}

// Verify verifies the entire audit chain in st from sequence 1 to head (DB only).
func Verify(ctx context.Context, st *store.Store) (VerifyReport, error) {
	return VerifyFull(ctx, st, VerifyOptions{})
}

// VerifyFull verifies the entire audit chain in st from sequence 1 to head, plus any segment files
// in opts.AuditDir and optional opts.ExpectedHead.
func VerifyFull(ctx context.Context, st *store.Store, opts VerifyOptions) (VerifyReport, error) {
	var rep VerifyReport
	err := st.Read(ctx, func(r *store.Reader) error {
		var err error
		rep, err = verifyRangeQuery(ctx, r, 1, 0, opts)
		return err
	})
	return rep, err
}

// VerifyRange verifies audit rows with seq in [fromSeq, toSeq] (toSeq == 0 means through the end).
// When fromSeq > 1, the anchor prev_hash is read from seq == fromSeq-1.
func VerifyRange(ctx context.Context, st *store.Store, fromSeq, toSeq int64, opts VerifyOptions) (VerifyReport, error) {
	if fromSeq < 1 {
		return VerifyReport{}, fmt.Errorf("audit: fromSeq must be >= 1, got %d", fromSeq)
	}
	if toSeq > 0 && toSeq < fromSeq {
		return VerifyReport{}, fmt.Errorf("audit: toSeq %d < fromSeq %d", toSeq, fromSeq)
	}
	var rep VerifyReport
	err := st.Read(ctx, func(r *store.Reader) error {
		var err error
		rep, err = verifyRangeQuery(ctx, r, fromSeq, toSeq, opts)
		return err
	})
	return rep, err
}

// VerifyDay verifies all audit records in a single UTC calendar day ("YYYY-MM-DD"), anchored to the
// immediately preceding sequence row (or genesis if the day starts at seq 1), plus its segment file.
func VerifyDay(ctx context.Context, st *store.Store, day string, opts VerifyOptions) (VerifyReport, error) {
	var rep VerifyReport
	err := st.Read(ctx, func(r *store.Reader) error {
		var err error
		rep, err = verifyDayQuery(ctx, r, day, opts)
		return err
	})
	return rep, err
}

// VerifyFromDay verifies all audit records from the start of UTC day ("YYYY-MM-DD") through the
// chain head (used by `guildctl audit verify --from YYYY-MM-DD`).
func VerifyFromDay(ctx context.Context, st *store.Store, day string, opts VerifyOptions) (VerifyReport, error) {
	var rep VerifyReport
	err := st.Read(ctx, func(r *store.Reader) error {
		var err error
		rep, err = verifyFromDayQuery(ctx, r, day, opts)
		return err
	})
	return rep, err
}

// VerifyDBPath opens a SQLite database file read-only and verifies the audit chain (full chain if
// fromDay == "", or from fromDay onward). Used by `guildctl audit verify`.
func VerifyDBPath(ctx context.Context, dbPath, fromDay string, opts VerifyOptions) (VerifyReport, error) {
	db, err := openReadOnlyDB(dbPath)
	if err != nil {
		return VerifyReport{}, err
	}
	defer func() { _ = db.Close() }()

	if fromDay == "" {
		return verifyRangeQuery(ctx, db, 1, 0, opts)
	}
	return verifyFromDayQuery(ctx, db, fromDay, opts)
}

// RebuildSegmentFromDBPath opens a SQLite database file read-only and rebuilds the segment file for day.
func RebuildSegmentFromDBPath(ctx context.Context, dbPath, auditDir, day string, closeSegment bool) (int64, error) {
	db, err := openReadOnlyDB(dbPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	return RebuildSegment(ctx, db, auditDir, day, closeSegment)
}

func openReadOnlyDB(dbPath string) (*sql.DB, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("audit: open db %s: %w", dbPath, err)
	}
	u := url.URL{Scheme: "file", Path: dbPath}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("_query_only", "1")
	q.Set("_busy_timeout", "5000")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, fmt.Errorf("audit: open db %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func verifyDayQuery(ctx context.Context, q sqlQueryer, day string, opts VerifyOptions) (VerifyReport, error) {
	startMs, endMs, err := dayBoundsMs(day)
	if err != nil {
		return VerifyReport{}, err
	}
	var minSeq, maxSeq sql.NullInt64
	if err := q.QueryRowContext(ctx,
		`SELECT MIN(seq), MAX(seq) FROM audit WHERE at >= ? AND at < ?`, startMs, endMs).Scan(&minSeq, &maxSeq); err != nil {
		return VerifyReport{}, fmt.Errorf("audit: day %s bounds: %w", day, err)
	}
	if !minSeq.Valid {
		// No DB rows on this day; still fail if a segment file exists with unexpected records!
		if opts.AuditDir != "" {
			segPath, err := SegmentPath(opts.AuditDir, day)
			if err != nil {
				return VerifyReport{}, err
			}
			if _, statErr := os.Stat(segPath); statErr == nil {
				recs, _, err := readSegmentFile(segPath)
				if err != nil {
					return VerifyReport{
						OK: false,
						Mismatch: &Mismatch{
							Seq:    0,
							Kind:   MismatchSegmentCorrupt,
							Day:    day,
							Detail: err.Error(),
						},
					}, nil
				}
				if len(recs) > 0 {
					return VerifyReport{
						OK: false,
						Mismatch: &Mismatch{
							Seq:    recs[0].Seq,
							Kind:   MismatchSegmentDiverged,
							Day:    day,
							Detail: fmt.Sprintf("segment file has %d records on %s but database has 0", len(recs), day),
						},
					}, nil
				}
			}
		}
		return VerifyReport{OK: true}, nil
	}
	return verifyRangeQuery(ctx, q, minSeq.Int64, maxSeq.Int64, opts)
}

func verifyFromDayQuery(ctx context.Context, q sqlQueryer, day string, opts VerifyOptions) (VerifyReport, error) {
	startMs, _, err := dayBoundsMs(day)
	if err != nil {
		return VerifyReport{}, err
	}
	var minSeq sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT MIN(seq) FROM audit WHERE at >= ?`, startMs).Scan(&minSeq); err != nil {
		return VerifyReport{}, fmt.Errorf("audit: from-day %s lookup: %w", day, err)
	}
	if !minSeq.Valid {
		return VerifyReport{OK: true}, nil
	}
	return verifyRangeQuery(ctx, q, minSeq.Int64, 0, opts)
}

func verifyRangeQuery(ctx context.Context, q sqlQueryer, fromSeq, toSeq int64, opts VerifyOptions) (VerifyReport, error) {
	expectedPrev := GenesisHash
	if fromSeq > 1 {
		var anchorHash []byte
		err := q.QueryRowContext(ctx, `SELECT hash FROM audit WHERE seq = ?`, fromSeq-1).Scan(&anchorHash)
		if errors.Is(err, sql.ErrNoRows) {
			return VerifyReport{
				OK: false,
				Mismatch: &Mismatch{
					Seq:    fromSeq - 1,
					Kind:   MismatchGap,
					Detail: fmt.Sprintf("anchor record seq %d missing before seq %d", fromSeq-1, fromSeq),
				},
			}, nil
		}
		if err != nil {
			return VerifyReport{}, fmt.Errorf("audit: load anchor seq %d: %w", fromSeq-1, err)
		}
		if len(anchorHash) != 32 {
			return VerifyReport{
				OK: false,
				Mismatch: &Mismatch{
					Seq:    fromSeq - 1,
					Kind:   MismatchHash,
					Detail: fmt.Sprintf("anchor seq %d has hash length %d (want 32)", fromSeq-1, len(anchorHash)),
				},
			}, nil
		}
		copy(expectedPrev[:], anchorHash)
	}

	var (
		rows *sql.Rows
		err  error
	)
	if toSeq > 0 {
		rows, err = q.QueryContext(ctx,
			`SELECT seq, at, actor, action, target, details, prev_hash, hash
			 FROM audit WHERE seq >= ? AND seq <= ? ORDER BY seq ASC`, fromSeq, toSeq)
	} else {
		rows, err = q.QueryContext(ctx,
			`SELECT seq, at, actor, action, target, details, prev_hash, hash
			 FROM audit WHERE seq >= ? ORDER BY seq ASC`, fromSeq)
	}
	if err != nil {
		return VerifyReport{}, fmt.Errorf("audit: query records: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var rep VerifyReport
	expectedSeq := fromSeq
	byDay := make(map[string][]Record)
	dayPrev := make(map[string][32]byte)

	for rows.Next() {
		rec, rawDetails, prevLen, hashLen, err := scanRecordRaw(rows)
		if err != nil {
			return VerifyReport{}, err
		}
		if rec.Seq != expectedSeq {
			rep.Mismatch = &Mismatch{
				Seq:    expectedSeq,
				Kind:   MismatchGap,
				Detail: fmt.Sprintf("expected seq %d, found seq %d", expectedSeq, rec.Seq),
			}
			return rep, nil
		}
		if prevLen != 32 {
			rep.Mismatch = &Mismatch{
				Seq:    rec.Seq,
				Kind:   MismatchPrevHash,
				Detail: fmt.Sprintf("prev_hash length %d, want 32", prevLen),
			}
			return rep, nil
		}
		if rec.PrevHash != expectedPrev {
			rep.Mismatch = &Mismatch{
				Seq:  rec.Seq,
				Kind: MismatchPrevHash,
				Detail: fmt.Sprintf("prev_hash %x does not match expected %x",
					rec.PrevHash[:8], expectedPrev[:8]),
			}
			return rep, nil
		}
		if hashLen != 32 {
			rep.Mismatch = &Mismatch{
				Seq:    rec.Seq,
				Kind:   MismatchHash,
				Detail: fmt.Sprintf("hash length %d, want 32", hashLen),
			}
			return rep, nil
		}
		canonDetails, err := CanonicalizeRawJSON([]byte(rawDetails))
		if err != nil || string(canonDetails) != rawDetails {
			detail := "details column is not canonical RFC 8785 JSON"
			if err != nil {
				detail = fmt.Sprintf("details column is invalid JSON: %v", err)
			}
			rep.Mismatch = &Mismatch{
				Seq:    rec.Seq,
				Kind:   MismatchInvalidDetails,
				Detail: detail,
			}
			return rep, nil
		}
		wantHash, _, err := ComputeHash(rec)
		if err != nil {
			rep.Mismatch = &Mismatch{
				Seq:    rec.Seq,
				Kind:   MismatchHash,
				Detail: err.Error(),
			}
			return rep, nil
		}
		if rec.Hash != wantHash {
			rep.Mismatch = &Mismatch{
				Seq:  rec.Seq,
				Kind: MismatchHash,
				Detail: fmt.Sprintf("stored hash %x does not match recomputed %x",
					rec.Hash[:8], wantHash[:8]),
			}
			return rep, nil
		}

		if rep.Checked == 0 {
			rep.FirstSeq = rec.Seq
		}
		rep.Checked++
		rep.LastSeq = rec.Seq
		rep.HeadHash = rec.Hash
		rep.HeadHashHex = hex.EncodeToString(rec.Hash[:])

		if opts.AuditDir != "" {
			day := DayString(rec.At)
			if _, ok := dayPrev[day]; !ok {
				dayPrev[day] = expectedPrev
			}
			byDay[day] = append(byDay[day], rec)
		}

		expectedPrev = rec.Hash
		expectedSeq++
	}
	if err := rows.Err(); err != nil {
		return VerifyReport{}, fmt.Errorf("audit: iterate rows: %w", err)
	}

	// If a bounded toSeq was requested and rows stopped early (or none existed), detect the gap.
	if toSeq > 0 && rep.LastSeq < toSeq {
		badSeq := fromSeq
		if rep.Checked > 0 {
			badSeq = rep.LastSeq + 1
		}
		rep.Mismatch = &Mismatch{
			Seq:    badSeq,
			Kind:   MismatchGap,
			Detail: fmt.Sprintf("range truncated: expected up to seq %d, last present seq %d", toSeq, rep.LastSeq),
		}
		return rep, nil
	}

	// Cross-check daily segment files when AuditDir is supplied.
	if opts.AuditDir != "" && len(byDay) > 0 {
		days := make([]string, 0, len(byDay))
		for d := range byDay {
			days = append(days, d)
		}
		sort.Strings(days)
		for _, day := range days {
			dbRecs := byDay[day]
			segPath, err := SegmentPath(opts.AuditDir, day)
			if err != nil {
				return VerifyReport{}, err
			}
			if _, statErr := os.Stat(segPath); errors.Is(statErr, os.ErrNotExist) {
				if opts.RequireSegments {
					rep.Mismatch = &Mismatch{
						Seq:    dbRecs[0].Seq,
						Kind:   MismatchSegmentMissing,
						Day:    day,
						Detail: fmt.Sprintf("segment file %s is missing", segPath),
					}
					return rep, nil
				}
				continue
			}
			prev := dayPrev[day]
			// A day is bounded on the left if fromSeq > 1 and dbRecs[0].Seq == fromSeq (might start mid-day);
			// bounded on the right if toSeq > 0 and dbRecs[len-1].Seq == toSeq (might end mid-day).
			partialStart := fromSeq > 1 && dbRecs[0].Seq == fromSeq
			partialEnd := toSeq > 0 && dbRecs[len(dbRecs)-1].Seq == toSeq
			segMismatch := verifySegmentMatchesDB(segPath, day, prev, dbRecs, partialStart, partialEnd)
			if segMismatch != nil {
				rep.Mismatch = segMismatch
				return rep, nil
			}
			rep.SegmentsChecked++
		}
	}

	if opts.ExpectedHead != nil {
		if rep.LastSeq != opts.ExpectedHead.Seq || rep.HeadHash != opts.ExpectedHead.Hash {
			badSeq := opts.ExpectedHead.Seq
			if rep.LastSeq != opts.ExpectedHead.Seq {
				badSeq = rep.LastSeq + 1
				if rep.LastSeq > opts.ExpectedHead.Seq {
					badSeq = opts.ExpectedHead.Seq + 1
				}
			}
			rep.Mismatch = &Mismatch{
				Seq:  badSeq,
				Kind: MismatchHeadMismatch,
				Detail: fmt.Sprintf("chain head (seq=%d hash=%x) does not match expected (seq=%d hash=%x)",
					rep.LastSeq, rep.HeadHash[:8], opts.ExpectedHead.Seq, opts.ExpectedHead.Hash[:8]),
			}
			return rep, nil
		}
	}

	rep.OK = true
	return rep, nil
}

// VerifySegmentFile verifies a single JSONL segment file's internal hash chain and optional
// segment_end trailer. If expectedPrevHash is non-nil, the first record's prev_hash must match it;
// if expectedFirstSeq > 0, the first record's seq must match it.
func VerifySegmentFile(path, day string, expectedPrevHash *[32]byte, expectedFirstSeq int64) (VerifyReport, error) {
	recs, trailer, err := readSegmentFile(path)
	if err != nil {
		return VerifyReport{
			OK: false,
			Mismatch: &Mismatch{
				Seq:    expectedFirstSeq,
				Kind:   MismatchSegmentCorrupt,
				Day:    day,
				Detail: err.Error(),
			},
		}, nil
	}
	var rep VerifyReport
	rep.SegmentsChecked = 1
	var prevHash [32]byte
	havePrev := false
	if expectedPrevHash != nil {
		prevHash = *expectedPrevHash
		havePrev = true
	}
	expectedSeq := expectedFirstSeq

	for i, rec := range recs {
		if i == 0 && expectedSeq == 0 {
			expectedSeq = rec.Seq
		}
		if rec.Seq != expectedSeq {
			rep.Mismatch = &Mismatch{
				Seq:    expectedSeq,
				Kind:   MismatchGap,
				Day:    day,
				Detail: fmt.Sprintf("segment expected seq %d, found %d", expectedSeq, rec.Seq),
			}
			return rep, nil
		}
		if havePrev && rec.PrevHash != prevHash {
			rep.Mismatch = &Mismatch{
				Seq:    rec.Seq,
				Kind:   MismatchPrevHash,
				Day:    day,
				Detail: fmt.Sprintf("segment prev_hash %x != expected %x", rec.PrevHash[:8], prevHash[:8]),
			}
			return rep, nil
		}
		wantHash, _, err := ComputeHash(rec)
		if err != nil || rec.Hash != wantHash {
			detail := fmt.Sprintf("segment hash %x != recomputed %x", rec.Hash[:8], wantHash[:8])
			if err != nil {
				detail = err.Error()
			}
			rep.Mismatch = &Mismatch{
				Seq:    rec.Seq,
				Kind:   MismatchHash,
				Day:    day,
				Detail: detail,
			}
			return rep, nil
		}
		if i == 0 {
			rep.FirstSeq = rec.Seq
		}
		rep.Checked++
		rep.LastSeq = rec.Seq
		rep.HeadHash = rec.Hash
		rep.HeadHashHex = hex.EncodeToString(rec.Hash[:])
		prevHash = rec.Hash
		havePrev = true
		expectedSeq++
	}
	if trailer != nil {
		if day != "" && trailer.Day != day {
			rep.Mismatch = &Mismatch{
				Seq:    rep.LastSeq,
				Kind:   MismatchSegmentCorrupt,
				Day:    day,
				Detail: fmt.Sprintf("segment_end day %q does not match file day %q", trailer.Day, day),
			}
			return rep, nil
		}
		if len(recs) == 0 || trailer.LastSeq != rep.LastSeq || trailer.LastHash != rep.HeadHash {
			rep.Mismatch = &Mismatch{
				Seq:  rep.LastSeq,
				Kind: MismatchSegmentCorrupt,
				Day:  day,
				Detail: fmt.Sprintf("segment_end (seq=%d hash=%x) does not match last record (seq=%d hash=%x)",
					trailer.LastSeq, trailer.LastHash[:8], rep.LastSeq, rep.HeadHash[:8]),
			}
			return rep, nil
		}
	}
	rep.OK = true
	return rep, nil
}

func verifySegmentMatchesDB(segPath, day string, dayPrev [32]byte, dbRecs []Record, partialStart, partialEnd bool) *Mismatch {
	var expPrev *[32]byte
	var expFirstSeq int64
	if !partialStart {
		expPrev = &dayPrev
		expFirstSeq = dbRecs[0].Seq
	}
	segRep, err := VerifySegmentFile(segPath, day, expPrev, expFirstSeq)
	if err != nil {
		return &Mismatch{Seq: dbRecs[0].Seq, Kind: MismatchSegmentCorrupt, Day: day, Detail: err.Error()}
	}
	if !segRep.OK {
		return segRep.Mismatch
	}
	segRecs, _, err := readSegmentFile(segPath)
	if err != nil {
		return &Mismatch{Seq: dbRecs[0].Seq, Kind: MismatchSegmentCorrupt, Day: day, Detail: err.Error()}
	}

	// Filter segment records to the requested seq bounds if this day is only partially inside [fromSeq, toSeq].
	startSeq := dbRecs[0].Seq
	endSeq := dbRecs[len(dbRecs)-1].Seq
	matchedSeg := segRecs
	if partialStart || partialEnd {
		matchedSeg = nil
		for _, r := range segRecs {
			if partialStart && r.Seq < startSeq {
				continue
			}
			if partialEnd && r.Seq > endSeq {
				continue
			}
			matchedSeg = append(matchedSeg, r)
		}
	}

	n := min(len(dbRecs), len(matchedSeg))
	for i := 0; i < n; i++ {
		if matchedSeg[i].Seq != dbRecs[i].Seq || matchedSeg[i].Hash != dbRecs[i].Hash ||
			matchedSeg[i].PrevHash != dbRecs[i].PrevHash || !bytes.Equal(matchedSeg[i].Details, dbRecs[i].Details) {
			return &Mismatch{
				Seq:    dbRecs[i].Seq,
				Kind:   MismatchSegmentDiverged,
				Day:    day,
				Detail: fmt.Sprintf("segment record at seq %d diverges from database row", dbRecs[i].Seq),
			}
		}
	}
	if len(matchedSeg) != len(dbRecs) {
		badSeq := dbRecs[len(dbRecs)-1].Seq
		if len(matchedSeg) < len(dbRecs) {
			badSeq = dbRecs[len(matchedSeg)].Seq
		} else if len(matchedSeg) > len(dbRecs) {
			badSeq = matchedSeg[len(dbRecs)].Seq
		}
		return &Mismatch{
			Seq:    badSeq,
			Kind:   MismatchSegmentDiverged,
			Day:    day,
			Detail: fmt.Sprintf("segment has %d records on %s, database has %d", len(matchedSeg), day, len(dbRecs)),
		}
	}
	return nil
}

func readSegmentFile(path string) ([]Record, *SegmentEnd, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	// Allow up to 4 MiB per audit line.
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var recs []Record
	var trailer *SegmentEnd
	lineNo := 0
	for sc.Scan() {
		lineNo++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		if trailer != nil {
			return nil, nil, fmt.Errorf("line %d: unexpected data after segment_end trailer", lineNo)
		}
		rec, end, err := ParseSegmentLine(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		if end != nil {
			trailer = end
			continue
		}
		recs = append(recs, *rec)
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	return recs, trailer, nil
}

func scanRecord(rows *sql.Rows) (Record, error) {
	rec, _, _, _, err := scanRecordRaw(rows)
	return rec, err
}

func scanRecordRaw(rows *sql.Rows) (Record, string, int, int, error) {
	var (
		rec        Record
		rawDetails string
		prevBytes  []byte
		hashBytes  []byte
	)
	if err := rows.Scan(&rec.Seq, &rec.At, &rec.Actor, &rec.Action, &rec.Target, &rawDetails, &prevBytes, &hashBytes); err != nil {
		return Record{}, "", 0, 0, fmt.Errorf("audit: scan row: %w", err)
	}
	rec.Details = json.RawMessage(rawDetails)
	if len(prevBytes) == 32 {
		copy(rec.PrevHash[:], prevBytes)
	}
	if len(hashBytes) == 32 {
		copy(rec.Hash[:], hashBytes)
	}
	return rec, rawDetails, len(prevBytes), len(hashBytes), nil
}

// NightlyVerifier implements the scheduled verification hooks of Master Plan C11 & R12:
// daily previous-day verification (04:30) and weekly full-chain verification (Sunday 05:00).
// The scheduler invokes RunDaily / RunWeeklyFull.
type NightlyVerifier struct {
	Store           *store.Store
	Log             *Log // optional; used to append audit.verify_failed on mismatch
	AuditDir        string
	RequireSegments bool
	Metrics         metrics.AuditRecorder
	Logger          *slog.Logger
	Now             func() time.Time
	// OnFailure is called on any integrity mismatch so alerts (WP-182) can raise critical audit_verify_failed.
	OnFailure func(ctx context.Context, scope string, rep VerifyReport)
}

// RunDaily verifies the previous UTC day (table + segment file) per Master Plan C11 / R12 (04:30).
func (v *NightlyVerifier) RunDaily(ctx context.Context) (VerifyReport, error) {
	now := v.clock()
	prevDay := now.UTC().AddDate(0, 0, -1).Format("2006-01-02")
	opts := VerifyOptions{AuditDir: v.AuditDir, RequireSegments: v.RequireSegments}
	rep, err := VerifyDay(ctx, v.Store, prevDay, opts)
	return v.handleOutcome(ctx, "daily:"+prevDay, rep, err)
}

// RunWeeklyFull verifies the complete audit chain from seq 1 to head per Master Plan C11 / R12 (Sunday 05:00).
func (v *NightlyVerifier) RunWeeklyFull(ctx context.Context) (VerifyReport, error) {
	opts := VerifyOptions{AuditDir: v.AuditDir, RequireSegments: v.RequireSegments}
	rep, err := VerifyFull(ctx, v.Store, opts)
	return v.handleOutcome(ctx, "weekly:full", rep, err)
}

func (v *NightlyVerifier) clock() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *NightlyVerifier) handleOutcome(ctx context.Context, scope string, rep VerifyReport, err error) (VerifyReport, error) {
	logger := v.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if err != nil {
		if v.Metrics != nil {
			v.Metrics.IncVerifyFailure()
		}
		logger.Error("audit verification errored", "scope", scope, "err", err)
		return rep, err
	}
	if rep.OK {
		if v.Metrics != nil {
			v.Metrics.SetVerifyLastSuccess(float64(v.clock().Unix()))
		}
		logger.Info("audit verification passed",
			"scope", scope, "checked", rep.Checked, "last_seq", rep.LastSeq, "segments", rep.SegmentsChecked)
		return rep, nil
	}

	if v.Metrics != nil {
		v.Metrics.IncVerifyFailure()
	}
	m := *rep.Mismatch
	logger.Error("audit verification failed",
		"scope", scope, "seq", m.Seq, "kind", m.Kind, "day", m.Day, "detail", m.Detail)

	if v.Log != nil {
		// Best-effort audit record per C11 failure mode table (never auto-repair the chain).
		_, _ = v.Log.Append(ctx, Entry{
			Actor:  "guildhall-hub",
			Action: "audit.verify_failed",
			Target: scope,
			Details: map[string]any{
				"scope":  scope,
				"seq":    m.Seq,
				"kind":   string(m.Kind),
				"day":    m.Day,
				"detail": m.Detail,
			},
		})
	}
	if v.OnFailure != nil {
		v.OnFailure(ctx, scope, rep)
	}
	return rep, &MismatchError{Mismatch: m}
}
