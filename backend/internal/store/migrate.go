package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/store/migrations"
)

// schema_migrations DDL as Master Plan C9 names it. The runner creates it before 0001 because it needs
// the table to know which files are applied.
const schemaMigrationsDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
  version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL, sha256 TEXT NOT NULL)`

func latest(all []migrations.Migration) int {
	if len(all) == 0 {
		return 0
	}
	return all[len(all)-1].Version
}

func sum(sqlText string) string {
	h := sha256.Sum256([]byte(sqlText))
	return hex.EncodeToString(h[:])
}

// migrate applies every migration with a version up to target that the database does not have yet.
// It refuses a database with unknown or changed migrations (forward-only, never edited).
func migrate(ctx context.Context, conn *sql.Conn, all []migrations.Migration, target int, o Options) error {
	if _, err := conn.ExecContext(ctx, schemaMigrationsDDL); err != nil {
		return fmt.Errorf("store: create schema_migrations: %w", err)
	}
	applied, err := appliedMigrations(ctx, conn)
	if err != nil {
		return err
	}
	pending, err := pendingMigrations(all, applied, target)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	if len(applied) > 0 {
		if err := backupBeforeMigration(ctx, conn, o, pending[0].Version); err != nil {
			return err
		}
	}
	for _, m := range pending {
		if err := applyMigration(ctx, conn, m, o); err != nil {
			return err
		}
		o.Logger.Info("store migration applied", "version", m.Version, "name", m.Name)
	}
	return nil
}

func appliedMigrations(ctx context.Context, conn *sql.Conn) (map[int]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT version, sha256 FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("store: read schema_migrations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[int]string{}
	for rows.Next() {
		var v int
		var h string
		if err := rows.Scan(&v, &h); err != nil {
			return nil, fmt.Errorf("store: scan schema_migrations: %w", err)
		}
		out[v] = h
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read schema_migrations: %w", err)
	}
	return out, nil
}

func pendingMigrations(all []migrations.Migration, applied map[int]string, target int) ([]migrations.Migration, error) {
	known := map[int]migrations.Migration{}
	for _, m := range all {
		known[m.Version] = m
	}
	for v, h := range applied {
		m, ok := known[v]
		if !ok {
			return nil, fmt.Errorf("store: database has migration %d that this binary does not know (newer database?)", v)
		}
		if sum(m.SQL) != h {
			return nil, fmt.Errorf("store: migration %s changed after it was applied (migrations are never edited)", m.Name)
		}
	}
	var pending []migrations.Migration
	for _, m := range all {
		if m.Version > target {
			break
		}
		if _, done := applied[m.Version]; done {
			if len(pending) > 0 {
				return nil, fmt.Errorf("store: migration %s is applied but an earlier one is not", m.Name)
			}
			continue
		}
		pending = append(pending, m)
	}
	return pending, nil
}

// backupBeforeMigration copies the database with VACUUM INTO before any pending migration runs.
func backupBeforeMigration(ctx context.Context, conn *sql.Conn, o Options, firstVersion int) error {
	if o.BackupDir == "" {
		return nil
	}
	if err := os.MkdirAll(o.BackupDir, 0o700); err != nil {
		return fmt.Errorf("store: create pre-migration backup directory: %w", err)
	}
	dst := filepath.Join(o.BackupDir, fmt.Sprintf("guild-pre-%04d-%d.db", firstVersion, nowMs(o.Now)))
	if _, err := conn.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return fmt.Errorf("store: pre-migration backup to %s: %w", dst, err)
	}
	o.Logger.Info("store pre-migration backup written", "path", dst)
	return nil
}

// applyMigration runs one file in one transaction with foreign keys off, checks foreign keys before
// commit (SQLite's table-rebuild procedure, Dev Plan §3.5.1) and turns them on again.
func applyMigration(ctx context.Context, conn *sql.Conn, m migrations.Migration, o Options) (err error) {
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("store: migration %s: foreign_keys off: %w", m.Name, err)
	}
	defer func() {
		if _, ferr := conn.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON"); ferr != nil {
			err = errors.Join(err, fmt.Errorf("store: migration %s: foreign_keys on: %w", m.Name, ferr))
		}
	}()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: migration %s: begin: %w", m.Name, err)
	}
	if err := applyInTx(ctx, tx, m, o); err != nil {
		return errors.Join(err, tx.Rollback())
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: migration %s: commit: %w", m.Name, err)
	}
	return nil
}

func applyInTx(ctx context.Context, tx *sql.Tx, m migrations.Migration, o Options) error {
	if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
		return fmt.Errorf("store: migration %s: %w", m.Name, err)
	}
	if err := foreignKeyCheck(ctx, tx); err != nil {
		return fmt.Errorf("store: migration %s: %w", m.Name, err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations (version, applied_at, sha256) VALUES (?, ?, ?)",
		m.Version, nowMs(o.Now), sum(m.SQL)); err != nil {
		return fmt.Errorf("store: migration %s: record: %w", m.Name, err)
	}
	return nil
}

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// foreignKeyCheck fails when PRAGMA foreign_key_check reports any row.
func foreignKeyCheck(ctx context.Context, q queryer) error {
	rows, err := q.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var found []string
	for rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("foreign_key_check: scan: %w", err)
		}
		if len(found) < 10 {
			found = append(found, fmt.Sprintf("%s rowid %d -> %s", table, rowid.Int64, parent))
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("foreign_key_check: %w", err)
	}
	if len(found) > 0 {
		return fmt.Errorf("foreign_key_check found violations: %s", strings.Join(found, "; "))
	}
	return nil
}
