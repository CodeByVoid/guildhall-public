package restoredrill_test

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/restoredrill"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

type fixtureBackupRestorer struct {
	setID      string
	sourceDB   string
	corrupt    bool
	hermesFile bool
}

func (f fixtureBackupRestorer) RestoreLatest(_ context.Context, destDir string) (restoredrill.RestoredSet, error) {
	dstDB := filepath.Join(destDir, "guild.db")
	if f.corrupt {
		// Write corrupted non-SQLite bytes to simulate a damaged backup archive/DB.
		if err := os.WriteFile(dstDB, []byte("CORRUPTED-BACKUP-NOT-A-VALID-SQLITE-DATABASE-HEADER-0000"), 0o600); err != nil {
			return restoredrill.RestoredSet{}, err
		}
		return restoredrill.RestoredSet{
			BackupSetID:     f.setID,
			DBPath:          dstDB,
			BackupSizeBytes: 56,
		}, nil
	}

	in, err := os.Open(f.sourceDB)
	if err != nil {
		return restoredrill.RestoredSet{}, err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dstDB, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return restoredrill.RestoredSet{}, err
	}
	n, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return restoredrill.RestoredSet{}, copyErr
	}
	if closeErr != nil {
		return restoredrill.RestoredSet{}, closeErr
	}

	var hermesDir string
	if f.hermesFile {
		hermesDir = filepath.Join(destDir, "hermes")
		if err := os.MkdirAll(hermesDir, 0o700); err != nil {
			return restoredrill.RestoredSet{}, err
		}
		if err := os.WriteFile(filepath.Join(hermesDir, "memory.json"), []byte(`{"entries":1}`), 0o600); err != nil {
			return restoredrill.RestoredSet{}, err
		}
	}
	return restoredrill.RestoredSet{
		BackupSetID:     f.setID,
		DBPath:          dstDB,
		HermesDir:       hermesDir,
		BackupSizeBytes: n,
	}, nil
}

func setupDrillEnv(t *testing.T, now time.Time) (*store.Store, *audit.Log, *alerts.Service, *testkit.FakeClock, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live-guild.db")
	clk := testkit.NewClock(now)

	st, err := store.Open(ctx, store.Options{
		Path:           dbPath,
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	aud, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO member (id, feishu_open_id, name, status, language) VALUES
			  ('mem_primary', 'ou_primary', 'Primary OnDuty', 'active', 'en'),
			  ('mem_admin1',  'ou_admin1',  'Hub Admin',      'active', 'en')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `
			INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES
			  ('mem_primary', 'developer',   'all', 'init', ?, 'seed'),
			  ('mem_admin1',  'super_admin', 'all', 'init', ?, 'seed')`, nowMs, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_admin1', ?)`, nowMs); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("onduty.New: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_admin1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Ops On-Duty",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "09:00",
			Enabled:                true,
			WeeklyStartDate:        now.AddDate(0, 0, -1).Format("2006-01-02"),
			WeeklyPrimaryMemberIDs: []string{"mem_primary"},
			WeeklyBackupMemberIDs:  []string{"mem_admin1"},
		},
	}); err != nil {
		t.Fatalf("SaveOnDutyRoster: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("alerts.New: %v", err)
	}

	// Write a clean audit entry so the hash chain is non-empty and verifiable.
	if _, err := aud.Record(ctx, "mem_admin1", "hub.started", "hub", map[string]any{"version": "1.0.0"}); err != nil {
		t.Fatalf("seed audit record: %v", err)
	}

	// Create a clean consistent SQLite snapshot using VACUUM INTO (must run outside a transaction).
	snapPath := filepath.Join(dir, "clean-backup.db")
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite for snapshot: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `VACUUM INTO ?`, snapPath); err != nil {
		_ = rawDB.Close()
		t.Fatalf("VACUUM INTO backup fixture: %v", err)
	}
	_ = rawDB.Close()

	return st, aud, alSvc, clk, snapPath
}

// TestWP506AcceptanceCorruptedBackupFailsAndRaisesAlert verifies Dev Plan §22.8 WP-506:
//  1. A valid backup passes PRAGMA integrity_check, audit hash chain verify, row counts,
//     Hermes snapshot check, invokes injected cleanup, and formats weekly report summary.
//  2. A corrupted backup fixture fails the drill and raises `restore_drill_failed` (critical)
//     to the on-duty primary through alerts.Service!
func TestWP506AcceptanceCorruptedBackupFailsAndRaisesAlert(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 5, 30, 0, 0, time.UTC) // First Sunday of Dec 2026
	st, aud, alSvc, clk, cleanSnapPath := setupDrillEnv(t, now)

	cleanedPaths := []string{}
	cleanupFn := func(_ context.Context, dir string) error {
		cleanedPaths = append(cleanedPaths, dir)
		return nil // temp root is cleaned automatically by t.TempDir()
	}

	// 1. Passing restore drill against clean backup fixture.
	okRunner, err := restoredrill.NewRunner(restoredrill.Deps{
		ScratchRoot: t.TempDir(),
		Restorer: fixtureBackupRestorer{
			setID:      "bkp_20261206_ok",
			sourceDB:   cleanSnapPath,
			hermesFile: true,
		},
		Cleanup:    cleanupFn,
		Alerts:     restoredrill.NewAlertsAdapter(alSvc),
		LiveCounts: restoredrill.SQLiteLiveRowCounter{Store: st},
		Audit:      restoredrill.NewAuditAdapter(aud),
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRunner(ok): %v", err)
	}
	okRep, err := okRunner.RunDrill(ctx, "scheduler")
	if err != nil {
		t.Fatalf("passing drill failed unexpectedly: %v (rep=%+v)", err, okRep)
	}
	if okRep.Result != restoredrill.ResultOK || !okRep.ScratchCleaned || okRep.AuditChecked < 1 || okRep.HermesFileCount != 1 {
		t.Fatalf("unexpected passing DrillReport: %+v", okRep)
	}
	if okRep.TableCounts["member"] != 2 {
		t.Fatalf("expected member count 2 in restored DB, got %+v", okRep.TableCounts)
	}

	// Verify bilingual weekly report summary.
	nextDrill := restoredrill.ComputeNextDrillTime(now.Add(time.Minute), scheduler.WindowConfig{
		Enabled: true, Start: "02:00", End: "06:00", Days: scheduler.AllDays(), TZ: "UTC",
	}, true, time.UTC)
	wk := restoredrill.FormatWeeklyReport(okRep, nextDrill, feishu.LocaleEN)
	if !strings.Contains(wk.SummaryEN, "bkp_20261206_ok") || !strings.Contains(wk.SummaryZH, "恢复演练通过") {
		t.Fatalf("unexpected weekly report summary: %+v", wk)
	}

	// 2. Acceptance: Corrupted backup fixture FAILS drill and raises `restore_drill_failed` to on-duty!
	corruptRunner, err := restoredrill.NewRunner(restoredrill.Deps{
		ScratchRoot: t.TempDir(),
		Restorer: fixtureBackupRestorer{
			setID:   "bkp_20261206_corrupt",
			corrupt: true,
		},
		Cleanup:    cleanupFn,
		Alerts:     restoredrill.NewAlertsAdapter(alSvc),
		LiveCounts: restoredrill.SQLiteLiveRowCounter{Store: st},
		Audit:      restoredrill.NewAuditAdapter(aud),
		Now:        clk.Now,
	})
	if err != nil {
		t.Fatalf("NewRunner(corrupt): %v", err)
	}

	failRep, drillErr := corruptRunner.RunDrill(ctx, "scheduler")
	if drillErr == nil {
		t.Fatalf("expected corrupted backup drill to fail, got nil error (rep=%+v)", failRep)
	}
	if failRep.Result != restoredrill.ResultFailed || failRep.AlertID == "" || !failRep.ScratchCleaned {
		t.Fatalf("unexpected failed DrillReport: %+v", failRep)
	}
	if len(cleanedPaths) != 2 {
		t.Fatalf("expected injected CleanupFunc called for both drills, got %d", len(cleanedPaths))
	}

	// Verify `restore_drill_failed` alert exists in alerts.Service and is routed to on-duty primary!
	list, err := alSvc.ListAlerts(ctx, "mem_admin1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	if len(list.Alerts) != 1 {
		t.Fatalf("expected 1 open alert, got %d: %+v", len(list.Alerts), list.Alerts)
	}
	al := list.Alerts[0]
	if al.Kind != alerts.KindRestoreDrillFailed || al.Severity != alerts.SeverityCritical || al.RoutedTo != "mem_primary" {
		t.Fatalf("unexpected alert: %+v", al)
	}
}

func TestWP506FirstSundayDynamicSchedule(t *testing.T) {
	// 1. Custom enabled exclusive window ending at 06:00 -> drill runs at 06:30 on first Sunday.
	winCustom := scheduler.WindowConfig{
		Enabled: true,
		Start:   "02:00",
		End:     "06:00",
		Days:    scheduler.AllDays(),
		TZ:      "UTC",
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) // Tuesday Dec 1, 2026 -> first Sunday is Dec 6.
	next := restoredrill.ComputeNextDrillTime(now, winCustom, true, time.UTC)
	want := time.Date(2026, 12, 6, 6, 30, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("custom window next drill = %v, want %v", next, want)
	}

	// 2. Midnight-crossing window ending at 03:00 -> drill runs at 03:30 on first Sunday.
	winCross := scheduler.WindowConfig{
		Enabled: true,
		Start:   "23:00",
		End:     "03:00",
		Days:    scheduler.AllDays(),
		TZ:      "UTC",
	}
	nextCross := restoredrill.ComputeNextDrillTime(now, winCross, true, time.UTC)
	wantCross := time.Date(2026, 12, 6, 3, 30, 0, 0, time.UTC)
	if !nextCross.Equal(wantCross) {
		t.Fatalf("midnight-crossing window next drill = %v, want %v", nextCross, wantCross)
	}

	// 3. Window disabled -> fallback 05:30 on first Sunday (after Dec 6 advances to Jan 3, 2027).
	afterDecFirstSun := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	nextDisabled := restoredrill.ComputeNextDrillTime(afterDecFirstSun, scheduler.WindowConfig{Enabled: false}, false, time.UTC)
	wantJan := time.Date(2027, 1, 3, 5, 30, 0, 0, time.UTC)
	if !nextDisabled.Equal(wantJan) {
		t.Fatalf("disabled window next drill = %v, want %v", nextDisabled, wantJan)
	}
}
