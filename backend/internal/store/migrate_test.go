package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/store/migrations"
)

// v6Tables and v6Columns are the WP-013 step 6 / R52 / Dev Plan §3.5.1 list.
var v6Tables = []string{
	"hub_owner", "ownership_transfer", "two_person_request", "on_duty_roster", "on_duty_slot", "alert",
	"handover", "handover_item", "privacy_notice", "privacy_ack", "client_error", "archive_remote",
	"archive_push_state", "backup_target", "cloud_runner", "developer_account", "checklist_run",
	"checklist_step", "hub_setting",
}

var v6Columns = map[string][]string{
	"member":      {"status", "provisioned_by", "department_id", "feishu_union_id", "crash_reports"},
	"role_grant":  {"expires_at", "reason"},
	"wall_device": {"mode", "ambient_start", "app_version"},
	"build_job":   {"eta_at"},
}

// v5 tables and columns (WP-013 step 3, R17).
var v5Tables = []string{"devinfo_pins", "signing_events", "build_counters", "credential_expiries", "build_nodes"}

var v5Columns = map[string][]string{
	"build_job": {"resource_class", "route", "ran_on", "node_id", "wait_reason", "needs_signing",
		"devinfo_commit", "build_number", "retry_of", "end_reason", "signing_summary"},
}

// settingDefaults are the WP-013 step 6 defaults, as JSON.
var settingDefaults = map[string]string{
	"buildq.exclusive_window":            `{"enabled":true,"start":"01:00","end":"05:00","days":["mon","tue","wed","thu","fri","sat","sun"],"tz":"hub_local"}`,
	"turn.queue.merge_same_sender":       `false`,
	"diagnostics.crash_reports.enabled":  `true`,
	"diagnostics.retention_days":         `90`,
	"privacy.prompt_retention_days":      `180`,
	"privacy.active_time.enabled":        `true`,
	"signing.windows.provider":           `"none"`,
	"distribution.android.play_internal": `false`,
}

var budgetColumn = regexp.MustCompile(`budget|cap_micro|spend_cap`)

type column struct {
	name    string
	notNull bool
	dflt    sql.NullString
}

type dbq interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func tableNames(t *testing.T, q dbq) []string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), "SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func columns(t *testing.T, q dbq, table string) map[string]column {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), "SELECT name, \"notnull\", dflt_value FROM pragma_table_info(?)", table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]column{}
	for rows.Next() {
		var c column
		if err := rows.Scan(&c.name, &c.notNull, &c.dflt); err != nil {
			t.Fatal(err)
		}
		out[c.name] = c
	}
	return out
}

// checkV6Schema runs the WP-013 acceptance checks on a fully migrated store.
func checkV6Schema(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	err := s.Read(ctx, func(r *Reader) error {
		tables := map[string]bool{}
		for _, n := range tableNames(t, r) {
			tables[n] = true
		}
		for _, n := range append(append([]string{}, v5Tables...), v6Tables...) {
			if !tables[n] {
				t.Errorf("table %s missing", n)
			}
		}
		for _, set := range []map[string][]string{v5Columns, v6Columns} {
			for table, cols := range set {
				have := columns(t, r, table)
				for _, c := range cols {
					if _, ok := have[c]; !ok {
						t.Errorf("column %s.%s missing", table, c)
					}
				}
			}
		}
		checkBudgetColumns(t, r, tables)
		checkSettingDefaults(t, r)
		checkForeignKeys(t, r)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var versions []int
	err = s.Read(ctx, func(r *Reader) error {
		rows, err := r.QueryContext(ctx, "SELECT version FROM schema_migrations ORDER BY version")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				return err
			}
			versions = append(versions, v)
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(versions, []int{1, 2, 3, 4}) {
		t.Errorf("schema_migrations versions = %v, want [1 2 3 4]", versions)
	}
}

// checkBudgetColumns: every budget column is nullable with no default (R50) and holds no value.
func checkBudgetColumns(t *testing.T, r *Reader, tables map[string]bool) {
	t.Helper()
	found := 0
	for table := range tables {
		for name, c := range columns(t, r, table) {
			if !budgetColumn.MatchString(name) {
				continue
			}
			found++
			if c.notNull || c.dflt.Valid {
				t.Errorf("budget column %s.%s: notnull=%v default=%v, want nullable without default", table, name, c.notNull, c.dflt)
			}
			var nonNull int
			if err := r.QueryRowContext(context.Background(), "SELECT count(*) FROM "+table+" WHERE "+name+" IS NOT NULL").Scan(&nonNull); err != nil {
				t.Fatal(err)
			}
			if nonNull != 0 {
				t.Errorf("budget column %s.%s has %d non-null rows, want all null", table, name, nonNull)
			}
		}
	}
	if found < 3 { // thread.budget_cap_micro, budget.cap_micro, cloud_runner.spend_cap_micro
		t.Errorf("found %d budget columns, want at least 3", found)
	}
}

func checkSettingDefaults(t *testing.T, r *Reader) {
	t.Helper()
	for key, want := range settingDefaults {
		var got string
		if err := r.QueryRowContext(context.Background(), "SELECT value_json FROM hub_setting WHERE key = ?", key).Scan(&got); err != nil {
			t.Errorf("setting %s: %v", key, err)
			continue
		}
		var g, w any
		if err := json.Unmarshal([]byte(got), &g); err != nil {
			t.Errorf("setting %s: stored value %q is not JSON: %v", key, got, err)
		}
		if err := json.Unmarshal([]byte(want), &w); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(g, w) {
			t.Errorf("setting %s = %s, want %s", key, got, want)
		}
	}
}

func checkForeignKeys(t *testing.T, r *Reader) {
	t.Helper()
	if err := foreignKeyCheck(context.Background(), r); err != nil {
		t.Error(err)
	}
}

func insertWall(t *testing.T, s *Store, id string) string {
	t.Helper()
	ctx := context.Background()
	if err := s.Tx(ctx, func(w *Writer) error {
		_, err := w.ExecContext(ctx, "INSERT INTO wall_device (id, name) VALUES (?, 'new wall')", id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.Read(ctx, func(r *Reader) error {
		return r.QueryRowContext(ctx, "SELECT mode FROM wall_device WHERE id = ?", id).Scan(&mode)
	}); err != nil {
		t.Fatal(err)
	}
	return mode
}

func TestMigrateEmptyDatabase(t *testing.T) {
	o := testOptions(t, "lean")
	s := openTest(t, o)
	checkV6Schema(t, s)
	if mode := insertWall(t, s, "wal_new"); mode != "full" {
		t.Errorf("new wall_device mode = %q, want full", mode)
	}
	if entries, _ := os.ReadDir(o.BackupDir); len(entries) != 0 {
		t.Errorf("an empty database got a pre-migration backup: %v", entries)
	}
	if lang := readString(t, s, "SELECT dflt_value FROM pragma_table_info('member') WHERE name = 'language'"); lang != "'zh-Hans'" {
		t.Errorf("member.language default = %s, want 'zh-Hans'", lang)
	}
}

func readString(t *testing.T, s *Store, query string, args ...any) string {
	t.Helper()
	var v string
	err := s.Read(context.Background(), func(r *Reader) error {
		return r.QueryRowContext(context.Background(), query, args...).Scan(&v)
	})
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

// migrateTo opens the database file without the writer goroutine and applies migrations up to target.
func migrateTo(t *testing.T, o Options, target int, fixture string) {
	t.Helper()
	o, err := o.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(strings.TrimSuffix(o.Path, "/guild.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	db := openWriterDB(o)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	all, err := migrations.All()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, conn, all, target, o); err != nil {
		t.Fatalf("migrate to %d: %v", target, err)
	}
	if fixture != "" {
		if _, err := conn.ExecContext(ctx, fixture); err != nil {
			t.Fatalf("fixture at %d: %v", target, err)
		}
	}
}

// v4Fixture is written at version 1 (before 0002 maps the locale).
const v4Fixture = `
INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Team', 'company', 1);
INSERT INTO member (id, feishu_open_id, name, language, status) VALUES
  ('mem_owner', 'ou_1', 'Owner', 'zh-CN', 'active'),
  ('mem_exec', 'ou_2', 'Exec', 'en', 'active'),
  ('mem_rm', 'ou_3', 'Release', 'en', 'whatever'),
  ('mem_gone', 'ou_4', 'Gone', 'en', 'disabled');
INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'P', 'build', 1);
INSERT INTO thread (id, project_id, visibility, creator_id, status, budget_cap_micro) VALUES
  ('thr_1', 'prj_1', 'shared', 'mem_owner', 'open', 0),
  ('thr_2', NULL, 'private', 'mem_exec', 'open', NULL);
INSERT INTO budget (scope_kind, scope_id, period, cap_micro) VALUES ('project', 'prj_1', 'month', 0);
INSERT INTO wall_device (id, name, scope, mode) VALUES
  ('wal_nomode', 'Lobby', 'all', NULL),
  ('wal_summary', 'Office', 'all', 'summary');
`

// v5Fixture is written at version 2.
const v5Fixture = `
INSERT INTO role_grant (member_id, role, scope, granted_by, at) VALUES
  ('mem_owner', 'owner', 'all', 'guildctl-init', 1000),
  ('mem_owner', 'admin', 'all', 'guildctl-init', 1000),
  ('mem_exec', 'executive', 'project:prj_1', 'mem_owner', 2000),
  ('mem_rm', 'release_manager', 'project:prj_1', 'mem_owner', 3000);
INSERT INTO build_job (id, kind, priority, state, enqueued_at, cmd, timeout_s, resource_class, route, node_id, signing_summary)
  VALUES ('job_1', 'package', 'normal', 'Succeeded', 1, 'make', 60, 'heavy', 'node:nod_1', 'nod_1', 'Signed with: x');
INSERT INTO build_nodes (id, name, owner_member_id, os, capabilities_json, trusted_signing, token_hash, last_seen_at, state,
  arch, version, token_expires_at, cert_sha256, cert_not_after, boot_id, resources_json, created_by, created_at, version_row)
  VALUES ('nod_1', 'mac-1', 'mem_owner', 'macos', '["ios"]', 1, NULL, 5, 'online',
  'arm64', '1.0', 6, 'abc', 7, 'boot', '{"mem":8}', 'mem_owner', 8, 3);
INSERT INTO devinfo_pins (team_id, commit_sha, pinned_by, pinned_at, verify_job_id) VALUES ('default', 'c0ffee', 'mem_owner', 9, 'job_1');
`

func TestMigrateV5Database(t *testing.T) {
	o := testOptions(t, "lean")
	migrateTo(t, o, 1, v4Fixture)
	migrateTo(t, o, 2, v5Fixture)
	s := openTest(t, o) // applies 0003 after a backup
	checkV6Schema(t, s)

	if !hasBackup(t, o.BackupDir, "guild-pre-0003-") {
		t.Error("no pre-migration backup guild-pre-0003-* before 0003 ran")
	}
	if got := readString(t, s, "SELECT member_id FROM hub_owner WHERE id = 1"); got != "mem_owner" {
		t.Errorf("hub_owner = %s, want mem_owner", got)
	}
	if n := readInt(t, s, "SELECT since FROM hub_owner"); n != 1000 {
		t.Errorf("hub_owner.since = %d, want the v5 grant time 1000", n)
	}
	checkGrants(t, s)
	if mode := readString(t, s, "SELECT mode FROM wall_device WHERE id = 'wal_nomode'"); mode != "full" {
		t.Errorf("v5 wall without mode = %q, want full", mode)
	}
	if mode := readString(t, s, "SELECT mode FROM wall_device WHERE id = 'wal_summary'"); mode != "summary" {
		t.Errorf("v5 wall with summary = %q, want summary kept", mode)
	}
	if mode := insertWall(t, s, "wal_new"); mode != "full" {
		t.Errorf("new wall_device mode = %q, want full", mode)
	}
	checkMembers(t, s)
	checkNodeKept(t, s)
	if n := readInt(t, s, "SELECT count(*) FROM budget"); n != 0 {
		t.Errorf("budget rows with placeholder cap 0 = %d, want removed", n)
	}
	if got := readString(t, s, "SELECT signing_summary FROM build_job WHERE id = 'job_1'"); got != "Signed with: x" {
		t.Errorf("build_job v5 column lost: %q", got)
	}
}

func hasBackup(t *testing.T, dir, prefix string) bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read backup dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			return true
		}
	}
	return false
}

func checkGrants(t *testing.T, s *Store) {
	t.Helper()
	cases := []struct {
		query string
		want  int64
	}{
		{"SELECT count(*) FROM role_grant WHERE role = 'owner'", 0},
		{"SELECT count(*) FROM role_grant WHERE member_id = 'mem_owner' AND role = 'super_admin' AND scope = 'all' AND reason IS NOT NULL", 1},
		{"SELECT count(*) FROM role_grant WHERE member_id = 'mem_owner' AND role = 'admin'", 1},
		{"SELECT count(*) FROM role_grant WHERE role = 'executive' AND scope <> 'all'", 0},
		{"SELECT count(*) FROM role_grant WHERE member_id = 'mem_exec' AND role = 'executive' AND scope = 'all'", 1},
		{"SELECT count(*) FROM role_grant WHERE role = 'release_manager' AND scope <> 'all'", 0},
		{"SELECT count(*) FROM role_grant WHERE member_id = 'mem_rm' AND role = 'release_manager' AND scope = 'all'", 1},
	}
	for _, c := range cases {
		if got := readInt(t, s, c.query); got != c.want {
			t.Errorf("%s = %d, want %d", c.query, got, c.want)
		}
	}
	ctx := context.Background()
	err := s.Tx(ctx, func(w *Writer) error {
		_, err := w.ExecContext(ctx, "INSERT INTO role_grant (member_id, role, scope) VALUES ('mem_exec', 'owner', 'all')")
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "role_invalid") {
		t.Errorf("inserting role owner: err = %v, want role_invalid", err)
	}
}

func checkMembers(t *testing.T, s *Store) {
	t.Helper()
	want := map[string]string{"mem_owner": "active", "mem_exec": "active", "mem_rm": "active", "mem_gone": "deactivated"}
	for id, status := range want {
		if got := readString(t, s, "SELECT status FROM member WHERE id = ?", id); got != status {
			t.Errorf("member %s status = %s, want %s", id, got, status)
		}
	}
	if got := readString(t, s, "SELECT language FROM member WHERE id = 'mem_owner'"); got != "zh-Hans" {
		t.Errorf("v4 zh-CN member language = %s, want zh-Hans (R22)", got)
	}
	ctx := context.Background()
	err := s.Tx(ctx, func(w *Writer) error {
		_, err := w.ExecContext(ctx, "INSERT INTO member (id, feishu_open_id, name, status) VALUES ('mem_x', 'ou_x', 'X', 'bogus')")
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "member_status_invalid") {
		t.Errorf("inserting member status bogus: err = %v, want member_status_invalid", err)
	}
}

func checkNodeKept(t *testing.T, s *Store) {
	t.Helper()
	got := readString(t, s, `SELECT json_array(name, owner_member_id, os, capabilities_json, trusted_signing, token_hash,
		last_seen_at, state, arch, version, token_expires_at, cert_sha256, cert_not_after, boot_id, resources_json,
		created_by, created_at, version_row) FROM build_nodes WHERE id = 'nod_1'`)
	want := `["mac-1","mem_owner","macos","[\"ios\"]",1,null,5,"online","arm64","1.0",6,"abc",7,"boot","{\"mem\":8}","mem_owner",8,3]`
	if got != want {
		t.Errorf("build node after rebuild = %s\nwant %s", got, want)
	}
	ctx := context.Background()
	err := s.Tx(ctx, func(w *Writer) error {
		_, err := w.ExecContext(ctx, `INSERT INTO build_nodes (id, name, owner_member_id, os, state, created_at)
			VALUES ('nod_2', 'linux-1', 'mem_owner', 'linux', 'pending', 1)`)
		return err
	})
	if err != nil {
		t.Errorf("v6 linux build node refused: %v", err)
	}
}

func TestMigrateRefusesChangedOrUnknownMigrations(t *testing.T) {
	for name, tamper := range map[string]string{
		"changed": "UPDATE schema_migrations SET sha256 = 'x' WHERE version = 2",
		"unknown": "INSERT INTO schema_migrations (version, applied_at, sha256) VALUES (999, 0, 'x')",
	} {
		t.Run(name, func(t *testing.T) {
			o := testOptions(t, "lean")
			migrateTo(t, o, 3, tamper)
			s, err := Open(context.Background(), o)
			if err == nil {
				_ = s.Close()
				t.Fatal("Open succeeded on a tampered schema_migrations")
			}
		})
	}
}

func TestMigrationWithForeignKeyViolationRollsBack(t *testing.T) {
	o := testOptions(t, "lean")
	migrateTo(t, o, 4, "")
	o, _ = o.withDefaults()
	db := openWriterDB(o)
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	bad := migrations.Migration{Version: 5, Name: "0005_bad.sql", SQL: `
		CREATE TABLE probe (id TEXT PRIMARY KEY);
		INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_missing', 1);`}
	err = applyMigration(ctx, conn, bad, o)
	if err == nil || !strings.Contains(err.Error(), "foreign_key_check") {
		t.Fatalf("applyMigration err = %v, want a foreign_key_check failure", err)
	}
	var n int
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'probe'").Scan(&n); err != nil || n != 0 {
		t.Fatalf("probe table exists after the failed migration (n=%d, err=%v)", n, err)
	}
	if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations WHERE version = 5").Scan(&n); err != nil || n != 0 {
		t.Fatalf("failed migration recorded (n=%d, err=%v)", n, err)
	}
	var fk int
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys after a failed migration = %d (err %v), want 1", fk, err)
	}
}

func TestMigration0004BackfillsProjectVersion(t *testing.T) {
	o := testOptions(t, "lean")
	migrateTo(t, o, 3, `
		INSERT INTO organization (id, name, kind, created_at) VALUES ('org_m4', 'Mig4 Org', 'company', 1000);
		INSERT INTO project (id, org_id, name, stage, default_backend, created_at) VALUES ('prj_m4', 'org_m4', 'Pre-v4 Project', 'active', 'hermes', 1000);
	`)
	s := openTest(t, o)
	if !hasBackup(t, o.BackupDir, "guild-pre-0004-") {
		t.Error("no pre-migration backup guild-pre-0004-* before 0004 ran")
	}
	if ver := readInt(t, s, "SELECT version FROM project WHERE id = 'prj_m4'"); ver != 1 {
		t.Fatalf("migrated project version = %d, want 1", ver)
	}
}

func TestReopenAppliesNothing(t *testing.T) {
	o := testOptions(t, "lean")
	s, err := Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, o)
	if n := readInt(t, s, "SELECT count(*) FROM schema_migrations"); n != 4 {
		t.Fatalf("schema_migrations rows = %d, want 4", n)
	}
	if entries, _ := os.ReadDir(o.BackupDir); len(entries) != 0 {
		t.Errorf("reopen without pending migrations wrote a backup: %v", entries)
	}
}
