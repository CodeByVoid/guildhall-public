package restoredrill

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// AlertRaiser routes restore drill failure alerts strictly through internal/alerts.Service (WP-182).
type AlertRaiser interface {
	Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error)
	Clear(ctx context.Context, dedupeKey string) (alerts.Alert, bool, error)
}

type alertsAdapter struct {
	svc *alerts.Service
}

// NewAlertsAdapter wraps *alerts.Service onto AlertRaiser.
func NewAlertsAdapter(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsAdapter{svc: svc}
}

func (a alertsAdapter) Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error) {
	return a.svc.Raise(ctx, in)
}

func (a alertsAdapter) Clear(ctx context.Context, dedupeKey string) (alerts.Alert, bool, error) {
	return a.svc.Clear(ctx, dedupeKey)
}

// BackupRestorer materializes the latest backup set into destDir (decrypting/extracting as needed).
type BackupRestorer interface {
	RestoreLatest(ctx context.Context, destDir string) (RestoredSet, error)
}

// CleanupFunc deletes a scratch drill directory. Callers MUST inject internal/cleanup in production
// so this package never calls os.RemoveAll directly (forbidigo lint rule, Master Plan 12.7).
type CleanupFunc func(ctx context.Context, dir string) error

// FreeSpaceFunc reports free bytes on the filesystem containing dir.
type FreeSpaceFunc func(dir string) (uint64, error)

// LiveRowCounter reads reference row counts from the live database for growth comparison.
type LiveRowCounter interface {
	TableCounts(ctx context.Context, tables []string) (map[string]int64, error)
}

// SQLiteLiveRowCounter reads live table counts via *store.Store.
type SQLiteLiveRowCounter struct {
	Store *store.Store
}

// TableCounts queries COUNT(*) for each table in tables that exists in the live database.
func (c SQLiteLiveRowCounter) TableCounts(ctx context.Context, tables []string) (map[string]int64, error) {
	if c.Store == nil {
		return nil, nil
	}
	counts := make(map[string]int64, len(tables))
	err := c.Store.Read(ctx, func(r *store.Reader) error {
		for _, tbl := range tables {
			var n int64
			if err := r.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %q", tbl)).Scan(&n); err != nil {
				continue
			}
			counts[tbl] = n
		}
		return nil
	})
	return counts, err
}

// AuditSink records `backup.drill` audit events.
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) error
}

type auditAdapter struct {
	log *audit.Log
}

// NewAuditAdapter wraps *audit.Log onto AuditSink.
func NewAuditAdapter(l *audit.Log) AuditSink {
	if l == nil {
		return nil
	}
	return auditAdapter{log: l}
}

func (a auditAdapter) Record(ctx context.Context, actor, action, target string, details map[string]any) error {
	_, err := a.log.Record(ctx, actor, action, target, details)
	return err
}

// Deps bundles dependencies for Runner.
type Deps struct {
	ScratchRoot string
	Restorer    BackupRestorer
	Cleanup     CleanupFunc // required for cleaning scratch drill dir (never calls os.RemoveAll here)
	Alerts      AlertRaiser
	LiveCounts  LiveRowCounter
	FreeSpace   FreeSpaceFunc
	Audit       AuditSink
	Now         func() time.Time
}

// Runner executes WP-506 restore drills into an injected scratch directory.
type Runner struct {
	deps Deps
	now  func() time.Time
}

// NewRunner creates a restore drill Runner.
func NewRunner(deps Deps) (*Runner, error) {
	if strings.TrimSpace(deps.ScratchRoot) == "" {
		return nil, errors.New("restoredrill: ScratchRoot is required")
	}
	if deps.Restorer == nil {
		return nil, errors.New("restoredrill: Restorer is required")
	}
	if deps.Alerts == nil {
		return nil, errors.New("restoredrill: Alerts raiser is required")
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Runner{deps: deps, now: nowFn}, nil
}

// RunDrill restores the latest backup into `<ScratchRoot>/restore-drill/<drillID>`, verifies
// SQLite `PRAGMA integrity_check`, verifies the audit hash chain via `audit.VerifyDBPath`,
// counts core tables, verifies any Hermes memory snapshot, cleans scratch via injected CleanupFunc,
// audits `backup.drill`, and raises `restore_drill_failed` via `alerts.Service.Raise` on failure.
func (r *Runner) RunDrill(ctx context.Context, actor string) (rep DrillReport, retErr error) {
	if strings.TrimSpace(actor) == "" {
		actor = "system"
	}
	started := r.now().UTC()
	drillID := "drl_" + ulid.Make().String()
	rep = DrillReport{
		ID:          drillID,
		StartedAtMs: started.UnixMilli(),
		Result:      ResultFailed,
	}

	drillDir := filepath.Join(r.deps.ScratchRoot, "restore-drill", drillID)
	if err := os.MkdirAll(drillDir, 0o700); err != nil {
		return r.finalizeFailure(ctx, actor, rep, started, fmt.Errorf("create drill dir: %w", err))
	}

	defer func() {
		if r.deps.Cleanup != nil {
			if cerr := r.deps.Cleanup(context.WithoutCancel(ctx), drillDir); cerr == nil {
				rep.ScratchCleaned = true
			}
		}
	}()

	// 1. Restore latest backup into drillDir.
	restored, err := r.deps.Restorer.RestoreLatest(ctx, drillDir)
	if err != nil {
		rep.Checks = append(rep.Checks, CheckResult{Key: CheckRestore, Passed: false, Detail: err.Error()})
		return r.finalizeFailure(ctx, actor, rep, started, fmt.Errorf("restore latest backup: %w", err))
	}
	rep.BackupSetID = restored.BackupSetID
	rep.TargetID = restored.TargetID
	rep.Checks = append(rep.Checks, CheckResult{Key: CheckRestore, Passed: true, Detail: restored.BackupSetID})

	// 2. Disk-space guard: skip if free space < 2 * backup size (Master Plan Part 23.6).
	if r.deps.FreeSpace != nil && restored.BackupSizeBytes > 0 {
		if freeBytes, ferr := r.deps.FreeSpace(drillDir); ferr == nil {
			need := uint64(restored.BackupSizeBytes) * 2
			if freeBytes < need {
				ended := r.now().UTC()
				rep.EndedAtMs = ended.UnixMilli()
				rep.DurationMs = ended.Sub(started).Milliseconds()
				rep.Result = ResultSkippedDisk
				rep.Warning = SkipDiskWarningEN
				rep.Checks = append(rep.Checks, CheckResult{
					Key:     CheckDiskSpace,
					Passed:  false,
					Skipped: true,
					Detail:  fmt.Sprintf("%d bytes free < %d bytes needed", freeBytes, need),
				})
				r.recordAudit(ctx, actor, rep)
				return rep, nil
			}
		}
	}

	// 3. Verify SQLite PRAGMA integrity_check on the restored DB file.
	if err := runSQLiteIntegrityCheck(ctx, restored.DBPath); err != nil {
		rep.Checks = append(rep.Checks, CheckResult{Key: CheckIntegrityCheck, Passed: false, Detail: err.Error()})
		return r.finalizeFailure(ctx, actor, rep, started, fmt.Errorf("sqlite integrity_check: %w", err))
	}
	rep.Checks = append(rep.Checks, CheckResult{Key: CheckIntegrityCheck, Passed: true, Detail: "ok"})

	// 4. Verify audit hash chain using internal/audit.VerifyDBPath.
	auditRep, err := audit.VerifyDBPath(ctx, restored.DBPath, "", audit.VerifyOptions{
		AuditDir: restored.AuditDir,
	})
	if err != nil || !auditRep.OK {
		detail := "audit chain mismatch"
		if err != nil {
			detail = err.Error()
		} else if auditRep.Mismatch != nil {
			detail = auditRep.Mismatch.Detail
		}
		rep.Checks = append(rep.Checks, CheckResult{Key: CheckAuditChain, Passed: false, Detail: detail})
		return r.finalizeFailure(ctx, actor, rep, started, fmt.Errorf("audit chain verify: %s", detail))
	}
	rep.AuditChecked = auditRep.Checked
	rep.Checks = append(rep.Checks, CheckResult{
		Key:    CheckAuditChain,
		Passed: true,
		Detail: fmt.Sprintf("%d rows verified", auditRep.Checked),
	})

	// 5. Count core tables and validate against live counts if provided.
	counts, err := countRestoredTables(ctx, restored.DBPath, CoreTables)
	if err != nil {
		rep.Checks = append(rep.Checks, CheckResult{Key: CheckRowCounts, Passed: false, Detail: err.Error()})
		return r.finalizeFailure(ctx, actor, rep, started, fmt.Errorf("row count check: %w", err))
	}
	rep.TableCounts = counts
	if r.deps.LiveCounts != nil {
		liveCounts, lerr := r.deps.LiveCounts.TableCounts(ctx, CoreTables)
		if lerr == nil {
			// Verify restored audit/event tables are non-empty whenever live DB has rows.
			if liveCounts["audit"] > 0 && counts["audit"] == 0 {
				msg := fmt.Sprintf("restored audit table empty while live has %d rows", liveCounts["audit"])
				rep.Checks = append(rep.Checks, CheckResult{Key: CheckRowCounts, Passed: false, Detail: msg})
				return r.finalizeFailure(ctx, actor, rep, started, errors.New(msg))
			}
		}
	}
	rep.Checks = append(rep.Checks, CheckResult{
		Key:    CheckRowCounts,
		Passed: true,
		Detail: fmt.Sprintf("%d core tables counted", len(counts)),
	})

	// 6. Verify Hermes snapshot directory when provided.
	if strings.TrimSpace(restored.HermesDir) != "" {
		fileCount, herr := countFiles(restored.HermesDir)
		if herr != nil {
			rep.Checks = append(rep.Checks, CheckResult{Key: CheckHermesSnapshot, Passed: false, Detail: herr.Error()})
			return r.finalizeFailure(ctx, actor, rep, started, fmt.Errorf("hermes snapshot check: %w", herr))
		}
		rep.HermesFileCount = fileCount
		rep.Checks = append(rep.Checks, CheckResult{
			Key:    CheckHermesSnapshot,
			Passed: true,
			Detail: fmt.Sprintf("%d files readable", fileCount),
		})
	}

	ended := r.now().UTC()
	rep.EndedAtMs = ended.UnixMilli()
	rep.DurationMs = ended.Sub(started).Milliseconds()
	rep.Result = ResultOK

	// Auto-clear any previously open restore_drill_failed alert on clean pass.
	_, _, _ = r.deps.Alerts.Clear(ctx, restoreDrillAlertDedupeKey(rep.TargetID))
	r.recordAudit(ctx, actor, rep)
	return rep, nil
}

func (r *Runner) finalizeFailure(ctx context.Context, actor string, rep DrillReport, started time.Time, cause error) (DrillReport, error) {
	ended := r.now().UTC()
	rep.EndedAtMs = ended.UnixMilli()
	rep.DurationMs = ended.Sub(started).Milliseconds()
	rep.Result = ResultFailed
	rep.Error = cause.Error()

	subject := rep.BackupSetID
	if subject == "" {
		subject = "latest_backup"
	}
	raised, aerr := r.deps.Alerts.Raise(ctx, alerts.RaiseInput{
		Kind:       alerts.KindRestoreDrillFailed,
		Severity:   alerts.SeverityCritical,
		Source:     "restoredrill",
		SubjectRef: subject,
		DedupeKey:  restoreDrillAlertDedupeKey(rep.TargetID),
		Params: map[string]string{
			"drill_id":      rep.ID,
			"backup_set_id": subject,
			"error":         rep.Error,
		},
	})
	if aerr == nil {
		rep.AlertID = raised.Alert.ID
	}
	r.recordAudit(ctx, actor, rep)
	return rep, cause
}

func (r *Runner) recordAudit(ctx context.Context, actor string, rep DrillReport) {
	if r.deps.Audit == nil {
		return
	}
	_ = r.deps.Audit.Record(ctx, actor, AuditActionBackupDrill, rep.ID, map[string]any{
		"backup_set_id": rep.BackupSetID,
		"result":        rep.Result,
		"duration_ms":   rep.DurationMs,
		"audit_checked": rep.AuditChecked,
		"alert_id":      rep.AlertID,
		"error":         rep.Error,
	})
}

func restoreDrillAlertDedupeKey(targetID string) string {
	if strings.TrimSpace(targetID) != "" {
		return "restore_drill_failed:" + strings.TrimSpace(targetID)
	}
	return "restore_drill_failed"
}

func openReadOnlySQLite(dbPath string) (*sql.DB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("restored DB path is empty")
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, fmt.Errorf("stat restored db: %w", err)
	}
	if info.Size() == 0 {
		return nil, errors.New("restored db file is empty")
	}
	u := url.URL{
		Scheme:   "file",
		Path:     dbPath,
		RawQuery: "mode=ro&_immutable=1",
	}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, fmt.Errorf("open restored db: %w", err)
	}
	return db, nil
}

func runSQLiteIntegrityCheck(ctx context.Context, dbPath string) error {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("PRAGMA integrity_check query failed: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return fmt.Errorf("scan integrity_check: %w", err)
		}
		messages = append(messages, line)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("integrity_check rows: %w", err)
	}
	if len(messages) != 1 || strings.ToLower(strings.TrimSpace(messages[0])) != "ok" {
		return fmt.Errorf("integrity_check failed: %s", strings.Join(messages, "; "))
	}
	return nil
}

func countRestoredTables(ctx context.Context, dbPath string, tables []string) (map[string]int64, error) {
	db, err := openReadOnlySQLite(dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()

	counts := make(map[string]int64, len(tables))
	for _, tbl := range tables {
		var n int64
		if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %q", tbl)).Scan(&n); err != nil {
			return nil, fmt.Errorf("count table %s: %w", tbl, err)
		}
		counts[tbl] = n
	}
	return counts, nil
}

func countFiles(dir string) (int, error) {
	var n int
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	return n, err
}
