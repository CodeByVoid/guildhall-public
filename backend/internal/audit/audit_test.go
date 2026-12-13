package audit_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "db", "guild.db")
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), store.Options{Path: dbPath}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, dir
}

func TestAppendVerifyChainAndDailySegments(t *testing.T) {
	st, dir := openTestStore(t)
	auditDir := filepath.Join(dir, "audit")
	reg := metrics.NewRegistry(metrics.Options{})

	cur := time.Date(2026, 12, 11, 23, 59, 0, 0, time.UTC)
	log, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: 25 * time.Millisecond,
		Metrics:      reg.Audit(),
		Now:          func() time.Time { return cur },
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	r1, err := log.Append(ctx, audit.Entry{
		Actor:  "mem_01",
		Action: "setting.changed",
		Target: "hub.profile",
		Details: map[string]any{
			"key":       "hub.profile",
			"old_value": "auto",
			"new_value": "lean",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Seq != 1 || r1.PrevHash != audit.GenesisHash {
		t.Fatalf("r1 = %+v, want seq=1 genesis prev_hash", r1)
	}

	r2, err := log.Append(ctx, audit.Entry{
		Actor:      "guildhall-hub",
		OnBehalfOf: "mem_02",
		Action:     "mcp.call",
		Target:     "feishu.doc.read",
		Details: map[string]any{
			"tool":      "feishu.doc.read",
			"tool_args": map[string]any{"doc_id": "doc_123", "secret_arg": "do-not-store"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r2.Seq != 2 || r2.PrevHash != r1.Hash {
		t.Fatalf("r2 linkage broken: seq=%d prev=%x want=%x", r2.Seq, r2.PrevHash, r1.Hash)
	}

	// Advance clock to next UTC day to trigger rollover and segment_end trailer.
	cur = time.Date(2026, 12, 12, 0, 5, 0, 0, time.UTC)
	r3, err := log.Record(ctx, "mem_01", "role.granted", "mem_02", map[string]any{
		"role":  "developer",
		"scope": "project:prj_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if r3.Seq != 3 || r3.PrevHash != r2.Hash {
		t.Fatalf("r3 linkage broken")
	}

	if err := log.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify day 1 segment has segment_end trailer and day 2 segment exists.
	seg1, err := audit.SegmentPath(auditDir, "2026-12-11")
	if err != nil {
		t.Fatal(err)
	}
	seg1Bytes, err := os.ReadFile(seg1)
	if err != nil {
		t.Fatalf("read day 1 segment: %v", err)
	}
	if !strings.Contains(string(seg1Bytes), `"segment_end":"2026-12-11"`) {
		t.Errorf("day 1 segment missing segment_end trailer:\n%s", seg1Bytes)
	}
	if strings.Contains(string(seg1Bytes), "do-not-store") {
		t.Errorf("tool_args raw value leaked into segment:\n%s", seg1Bytes)
	}

	// Full verification with segment cross-check and expected head passes.
	rep, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{
		AuditDir:        auditDir,
		RequireSegments: true,
		ExpectedHead:    &audit.ChainHead{Seq: r3.Seq, Hash: r3.Hash},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Checked != 3 || rep.SegmentsChecked != 2 || rep.LastSeq != 3 {
		t.Fatalf("unexpected verify report: %+v", rep)
	}

	// VerifyRange on [2, 3] also passes.
	rrep, err := audit.VerifyRange(ctx, st, 2, 3, audit.VerifyOptions{AuditDir: auditDir})
	if err != nil || !rrep.OK || rrep.Checked != 2 {
		t.Fatalf("VerifyRange(2,3) = %+v, err=%v", rrep, err)
	}

	// VerifyDay on 2026-12-11 and 2026-12-12 both pass.
	for _, day := range []string{"2026-12-11", "2026-12-12"} {
		drep, err := audit.VerifyDay(ctx, st, day, audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
		if err != nil || !drep.OK {
			t.Fatalf("VerifyDay(%s) = %+v, err=%v", day, drep, err)
		}
	}
}

func TestAppendTxRollsBackAtomicallyWithNoSegmentLeak(t *testing.T) {
	st, dir := openTestStore(t)
	auditDir := filepath.Join(dir, "audit")
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	log, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()

	ctx := context.Background()
	if _, err := log.Record(ctx, "mem_1", "hub.started", "hub", nil); err != nil {
		t.Fatal(err)
	}

	// Failed transaction rolls back the audit insert AND never writes to segment file.
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := log.AppendTx(ctx, w, audit.Entry{
			Actor:  "mem_1",
			Action: "setting.changed",
			Target: "bad",
		}); err != nil {
			return err
		}
		return errors.New("simulated business error")
	})
	if err == nil {
		t.Fatal("expected rollback error")
	}

	r2, err := log.Record(ctx, "mem_1", "hub.recovered", "hub", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Seq != 2 {
		t.Fatalf("seq after rollback = %d, want 2 (no gap)", r2.Seq)
	}
	if err := log.Sync(); err != nil {
		t.Fatal(err)
	}

	rep, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
	if err != nil || !rep.OK || rep.Checked != 2 {
		t.Fatalf("VerifyFull after rollback = %+v, err=%v", rep, err)
	}
}

func TestRedactionStripsCanarySecretsAndPreservesSafeMetadata(t *testing.T) {
	st, dir := openTestStore(t)
	auditDir := filepath.Join(dir, "audit")
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	log, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()

	canaries := []string{
		"CANARY_PASS_998877",
		"ghp_1234567890abcdefghijklmnopQRSTUV",
		"sk-ant-api03-SECRETVALUE1234567890",
		"AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
		"CANARY_PRIVATE_THREAD_TITLE",
		"CANARY_MESSAGE_BODY",
	}

	rec, err := log.Append(context.Background(), audit.Entry{
		Actor:  "mem_admin",
		Action: "backup.target_saved",
		Target: "tgt_1",
		Details: map[string]any{
			"key":                  "backup.target",
			"secret_ref":           "secrets/backup/tgt_1",
			"credential_changed":   true,
			"password":             canaries[0],
			"note_with_gh":         "pushed using " + canaries[1],
			"nested":               map[string]any{"api_key": canaries[2], "stack_hash": "abc123"},
			"list":                 []any{"safe", canaries[3]},
			"private_thread_title": canaries[4],
			"message_text":         canaries[5],
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := log.Sync(); err != nil {
		t.Fatal(err)
	}

	// Verify no canary appears in the returned record details OR in the segment file.
	segPath, err := audit.SegmentPath(auditDir, "2026-12-12")
	if err != nil {
		t.Fatal(err)
	}
	segData, err := os.ReadFile(segPath)
	if err != nil {
		t.Fatal(err)
	}
	combined := string(rec.Details) + "\n" + string(segData)
	for _, c := range canaries {
		if strings.Contains(combined, c) {
			t.Errorf("canary secret %q leaked into audit output:\n%s", c, combined)
		}
	}

	// Verify safe metadata fields remain intact.
	var parsed map[string]any
	if err := json.Unmarshal(rec.Details, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["secret_ref"] != "secrets/backup/tgt_1" {
		t.Errorf("secret_ref lost: %v", parsed["secret_ref"])
	}
	if parsed["key"] != "backup.target" {
		t.Errorf("key lost: %v", parsed["key"])
	}
	if parsed["password"] != audit.RedactedPlaceholder {
		t.Errorf("password = %v, want %q", parsed["password"], audit.RedactedPlaceholder)
	}
	nested := parsed["nested"].(map[string]any)
	if nested["stack_hash"] != "abc123" || nested["api_key"] != audit.RedactedPlaceholder {
		t.Errorf("nested = %v", nested)
	}
}

func TestTamperDetectionReportsExactSeq(t *testing.T) {
	ctx := context.Background()

	seed := func(t *testing.T) (*store.Store, string, string, []audit.Record) {
		t.Helper()
		st, dir := openTestStore(t)
		auditDir := filepath.Join(dir, "audit")
		now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
		log, err := audit.Open(st, audit.Options{
			Dir:          auditDir,
			SegmentFsync: -1,
			Now:          func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		var recs []audit.Record
		for i := 1; i <= 5; i++ {
			rec, err := log.Record(ctx, fmt.Sprintf("mem_%d", i), "setting.changed", "k", map[string]any{"n": i})
			if err != nil {
				t.Fatal(err)
			}
			recs = append(recs, rec)
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}
		return st, dir, auditDir, recs
	}

	t.Run("alter row payload reports exact seq", func(t *testing.T) {
		st, _, _, _ := seed(t)
		// Directly tamper row 3 in SQLite.
		err := st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `UPDATE audit SET actor = 'attacker' WHERE seq = 3`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := audit.Verify(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || rep.Mismatch == nil || rep.Mismatch.Seq != 3 || rep.Mismatch.Kind != audit.MismatchHash {
			t.Fatalf("got report %+v, want failure at seq 3 hash_mismatch", rep)
		}
	})

	t.Run("alter details whitespace reports exact seq", func(t *testing.T) {
		st, _, _, _ := seed(t)
		err := st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `UPDATE audit SET details = '{ "n": 4 }' WHERE seq = 4`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := audit.Verify(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || rep.Mismatch == nil || rep.Mismatch.Seq != 4 || rep.Mismatch.Kind != audit.MismatchInvalidDetails {
			t.Fatalf("got report %+v, want failure at seq 4 invalid_details", rep)
		}
	})

	t.Run("delete middle row reports exact missing seq", func(t *testing.T) {
		st, _, _, _ := seed(t)
		err := st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `DELETE FROM audit WHERE seq = 2`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := audit.Verify(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || rep.Mismatch == nil || rep.Mismatch.Seq != 2 || rep.Mismatch.Kind != audit.MismatchGap {
			t.Fatalf("got report %+v, want failure at seq 2 seq_gap", rep)
		}
	})

	t.Run("reorder swapped rows reports first affected seq", func(t *testing.T) {
		st, _, _, recs := seed(t)
		// Swap rows 2 and 3 content + hashes while keeping seq numbers 2 and 3.
		err := st.Tx(ctx, func(w *store.Writer) error {
			if _, err := w.ExecContext(ctx, `UPDATE audit SET actor=?, prev_hash=?, hash=? WHERE seq=2`,
				recs[2].Actor, recs[2].PrevHash[:], recs[2].Hash[:]); err != nil {
				return err
			}
			_, err := w.ExecContext(ctx, `UPDATE audit SET actor=?, prev_hash=?, hash=? WHERE seq=3`,
				recs[1].Actor, recs[1].PrevHash[:], recs[1].Hash[:])
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		rep, err := audit.Verify(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || rep.Mismatch == nil || rep.Mismatch.Seq != 2 {
			t.Fatalf("got report %+v, want failure at seq 2", rep)
		}
	})

	t.Run("tamper segment file detected and rebuilt", func(t *testing.T) {
		st, dir, auditDir, _ := seed(t)
		segPath, err := audit.SegmentPath(auditDir, "2026-12-12")
		if err != nil {
			t.Fatal(err)
		}
		orig, err := os.ReadFile(segPath)
		if err != nil {
			t.Fatal(err)
		}
		corrupted := strings.Replace(string(orig), `"mem_4"`, `"mem_X"`, 1)
		if err := os.WriteFile(segPath, []byte(corrupted), 0o640); err != nil {
			t.Fatal(err)
		}
		rep, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
		if err != nil {
			t.Fatal(err)
		}
		if rep.OK || rep.Mismatch == nil || rep.Mismatch.Seq != 4 {
			t.Fatalf("segment tamper got %+v, want failure at seq 4", rep)
		}

		// Rebuild segment from verified DB rows repairs the segment cleanly.
		dbPath := filepath.Join(dir, "db", "guild.db")
		n, err := audit.RebuildSegmentFromDBPath(ctx, dbPath, auditDir, "2026-12-12", true)
		if err != nil {
			t.Fatal(err)
		}
		if n != 5 {
			t.Fatalf("rebuilt %d rows, want 5", n)
		}
		rep2, err := audit.VerifyDBPath(ctx, dbPath, "", audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
		if err != nil || !rep2.OK || rep2.Checked != 5 {
			t.Fatalf("VerifyDBPath after rebuild = %+v, err=%v", rep2, err)
		}
	})

	t.Run("tail deletion detected via ExpectedHead and segment cross-check", func(t *testing.T) {
		st, _, auditDir, recs := seed(t)
		err := st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `DELETE FROM audit WHERE seq = 5`)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		// Against ExpectedHead:
		repHead, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{
			ExpectedHead: &audit.ChainHead{Seq: recs[4].Seq, Hash: recs[4].Hash},
		})
		if err != nil || repHead.OK || repHead.Mismatch == nil || repHead.Mismatch.Seq != 5 || repHead.Mismatch.Kind != audit.MismatchHeadMismatch {
			t.Fatalf("head check = %+v, err=%v, want seq 5 head_mismatch", repHead, err)
		}
		// Against segment file:
		repSeg, err := audit.VerifyFull(ctx, st, audit.VerifyOptions{AuditDir: auditDir, RequireSegments: true})
		if err != nil || repSeg.OK || repSeg.Mismatch == nil || repSeg.Mismatch.Seq != 5 || repSeg.Mismatch.Kind != audit.MismatchSegmentDiverged {
			t.Fatalf("segment check = %+v, err=%v, want seq 5 segment_diverged", repSeg, err)
		}
	})
}

func TestNightlyVerifierHooksAndMetrics(t *testing.T) {
	st, dir := openTestStore(t)
	auditDir := filepath.Join(dir, "audit")
	reg := metrics.NewRegistry(metrics.Options{})

	yesterday := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 12, 4, 30, 0, 0, time.UTC)

	log, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Metrics:      reg.Audit(),
		Now:          func() time.Time { return yesterday },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()

	ctx := context.Background()
	if _, err := log.Record(ctx, "mem_1", "hub.started", "hub", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Record(ctx, "mem_1", "setting.changed", "k", map[string]any{"old": 1, "new": 2}); err != nil {
		t.Fatal(err)
	}
	if err := log.Sync(); err != nil {
		t.Fatal(err)
	}

	var failedScope string
	var failedSeq int64
	verifier := &audit.NightlyVerifier{
		Store:           st,
		Log:             log,
		AuditDir:        auditDir,
		RequireSegments: true,
		Metrics:         reg.Audit(),
		Now:             func() time.Time { return today },
		OnFailure: func(_ context.Context, scope string, rep audit.VerifyReport) {
			failedScope = scope
			if rep.Mismatch != nil {
				failedSeq = rep.Mismatch.Seq
			}
		},
	}

	rep, err := verifier.RunDaily(ctx)
	if err != nil || !rep.OK || rep.Checked != 2 {
		t.Fatalf("RunDaily clean = %+v, err=%v", rep, err)
	}

	// Tamper seq 2 and run weekly full verify.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `UPDATE audit SET target = 'tampered' WHERE seq = 2`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = verifier.RunWeeklyFull(ctx)
	var merr *audit.MismatchError
	if !errors.As(err, &merr) || merr.Mismatch.Seq != 2 {
		t.Fatalf("RunWeeklyFull err = %v, want MismatchError at seq 2", err)
	}
	if failedScope != "weekly:full" || failedSeq != 2 {
		t.Fatalf("OnFailure got (%q, %d), want (weekly:full, 2)", failedScope, failedSeq)
	}

	// Confirm audit.verify_failed record was appended (seq 3).
	var action string
	err = st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT action FROM audit WHERE seq = 3`).Scan(&action)
	})
	if err != nil || action != "audit.verify_failed" {
		t.Fatalf("seq 3 action = %q (err=%v), want audit.verify_failed", action, err)
	}
}

func TestProfileAuditSinkIntegration(t *testing.T) {
	st, dir := openTestStore(t)
	log, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit"), SegmentFsync: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()

	sink := log.ProfileSink()
	if err := sink.Record(context.Background(), profile.AuditEvent{
		Action: "hub.profile_refused",
		Actor:  "system",
		Detail: map[string]any{"wanted": "plus", "hardware": "lean"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := log.Sync(); err != nil {
		t.Fatal(err)
	}

	rep, err := audit.VerifyFull(context.Background(), st, audit.VerifyOptions{
		AuditDir:        filepath.Join(dir, "audit"),
		RequireSegments: true,
	})
	if err != nil || !rep.OK || rep.Checked != 1 {
		t.Fatalf("VerifyFull = %+v, err=%v", rep, err)
	}
}

func TestConcurrentAppendsProduceValidChain(t *testing.T) {
	st, dir := openTestStore(t)
	auditDir := filepath.Join(dir, "audit")
	log, err := audit.Open(st, audit.Options{Dir: auditDir, SegmentFsync: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 6
	const perWorker = 15
	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if _, err := log.Record(context.Background(), fmt.Sprintf("mem_%d", id), "turn.started", "thr_1",
					map[string]any{"worker": id, "iter": i}); err != nil {
					errCh <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}

	rep, err := audit.VerifyFull(context.Background(), st, audit.VerifyOptions{
		AuditDir:        auditDir,
		RequireSegments: true,
	})
	if err != nil || !rep.OK || rep.Checked != workers*perWorker {
		t.Fatalf("VerifyFull concurrent = %+v, err=%v", rep, err)
	}
}

func TestSecurityActionClassification(t *testing.T) {
	if !audit.IsSecurityAction("auth.refresh_reuse", nil) {
		t.Error("auth.refresh_reuse must be security class")
	}
	if !audit.IsSecurityAction("two_person.confirmed", nil) {
		t.Error("two_person.confirmed must be security class")
	}
	if !audit.IsSecurityAction("role.granted", map[string]any{"role": "super_admin"}) {
		t.Error("role.granted super_admin must be security class")
	}
	if audit.IsSecurityAction("role.granted", map[string]any{"role": "developer"}) {
		t.Error("role.granted developer should not be security class")
	}
	if audit.IsSecurityAction("setting.changed", nil) {
		t.Error("setting.changed should not be security class")
	}
}

// VerifyDBPath works even when opened independently via database/sql directly on the SQLite file.
func TestVerifyDBPathDirectSQLTamper(t *testing.T) {
	st, dir := openTestStore(t)
	dbPath := filepath.Join(dir, "db", "guild.db")
	log, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit"), SegmentFsync: -1})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for i := 1; i <= 4; i++ {
		if _, err := log.Record(ctx, "mem_1", "build.submitted", fmt.Sprintf("job_%d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Open SQLite directly like an external tamper tool and modify seq 3.
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE audit SET target = 'job_hacked' WHERE seq = 3`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	rep, err := audit.VerifyDBPath(ctx, dbPath, "", audit.VerifyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.Mismatch == nil || rep.Mismatch.Seq != 3 {
		t.Fatalf("VerifyDBPath = %+v, want mismatch at seq 3", rep)
	}
}
