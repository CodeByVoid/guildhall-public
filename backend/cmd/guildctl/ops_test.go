package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/hubstatus"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// subprocessGuilddController manages a real guildd binary inside hubRoot/bin/guildd for upgrade/rollback tests.
type subprocessGuilddController struct {
	mu      sync.Mutex
	hubRoot string
	cfgPath string
	cmd     *exec.Cmd
	stderr  bytes.Buffer
}

func (c *subprocessGuilddController) Start(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != nil && c.cmd.Process != nil {
		return nil
	}
	c.stderr.Reset()
	bin := filepath.Join(c.hubRoot, "bin", "guildd")
	cmd := exec.Command(bin, "--config", c.cfgPath)
	cmd.Stderr = &c.stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", bin, err)
	}
	c.cmd = cmd
	return nil
}

func (c *subprocessGuilddController) Stop(_ context.Context) error {
	c.mu.Lock()
	cmd := c.cmd
	c.cmd = nil
	c.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		return nil
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		return nil
	}
}

// Acceptance (WP-130): `guildctl upgrade` on a running hub with an active turn that does not finish
// before drain timeout marks the still-running turn `Interrupted` with `end_reason == "upgrade"`,
// takes a verified pre-upgrade VACUUM INTO backup, swaps binaries keeping `bin.prev`, migrates &
// audits `hub.upgraded`, restarts cleanly, and `guildctl rollback` restores v1 & audits `hub.rolled_back`.
func TestGuildctlUpgradeAcceptanceAndRollback(t *testing.T) {
	hubRoot := t.TempDir()
	v1Dir := t.TempDir()
	v2Dir := t.TempDir()

	// Build two real guildd binaries stamped with distinct versions (1.0.0 and 2.0.0).
	buildGuildd := func(outDir, ver string) {
		t.Helper()
		cmd := exec.Command("go", "build", "-ldflags", "-X main.version="+ver, "-o", filepath.Join(outDir, "guildd"), "../guildd")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build guildd %s: %v\n%s", ver, err, out)
		}
	}
	buildGuildd(v1Dir, "1.0.0")
	buildGuildd(v2Dir, "2.0.0")

	addr := freeLoopbackAddr(t)
	cfgPath := filepath.Join(hubRoot, "config", "guildd.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o750); err != nil {
		t.Fatal(err)
	}
	cfgBody := fmt.Sprintf("hub:\n  root: %s\n  profile: lean\nhttp:\n  addr: %s\nmetrics:\n  listen: 127.0.0.1:0\n", hubRoot, addr)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Install v1 and boot real guildd v1.
	var out, errOut bytes.Buffer
	if code := run([]string{"install", "--from", v1Dir, "--root", hubRoot, "--version", "1.0.0"}, &out, &errOut); code != exitOK {
		t.Fatalf("install v1 exit=%d stderr=%s", code, errOut.String())
	}

	svc := &subprocessGuilddController{hubRoot: hubRoot, cfgPath: cfgPath}
	ctx := context.Background()
	if err := svc.Start(ctx); err != nil {
		t.Fatalf("start guildd v1: %v", err)
	}
	defer func() { _ = svc.Stop(ctx) }()

	hubURL := "http://" + addr
	if err := waitForHubHealthz(ctx, &http.Client{Timeout: time.Second}, hubURL, 5*time.Second); err != nil {
		t.Fatalf("guildd v1 healthz: %v (stderr=%s)", err, svc.stderr.String())
	}

	// Verify v1 is running via /healthz.
	checkVersion := func(want string) {
		t.Helper()
		resp, err := http.Get(hubURL + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz: %v", err)
		}
		var hz hubstatus.HealthzPayload
		_ = json.NewDecoder(resp.Body).Decode(&hz)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || hz.Version != want {
			t.Fatalf("/healthz = %d %+v, want version %s", resp.StatusCode, hz, want)
		}
	}
	checkVersion("1.0.0")

	// 2. Insert an active Running turn (does not finish before drain timeout) and a Completed turn.
	dbPath := filepath.Join(hubRoot, "db", "guild.db")
	nowMs := time.Now().UTC().UnixMilli()
	{
		u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: dbPath}).EscapedPath()}
		q := u.Query()
		q.Set("_busy_timeout", "5000")
		u.RawQuery = q.Encode()
		db, err := sql.Open("sqlite3", u.String())
		if err != nil {
			t.Fatal(err)
		}
		stmts := []string{
			fmt.Sprintf(`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_upg', 'Acme', 'company', %d)`, nowMs),
			fmt.Sprintf(`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_upg', 'org_upg', 'App', 'build', %d)`, nowMs),
			`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_upg', 'ou_upg', 'Alice', 'en', 'active')`,
			fmt.Sprintf(`INSERT INTO thread (id, project_id, visibility, creator_id, title, status, created_at, updated_at) VALUES ('thr_live', 'prj_upg', 'shared', 'mem_upg', 'Live Turn Thread', 'Running', %d, %d)`, nowMs, nowMs),
			fmt.Sprintf(`INSERT INTO turn (id, thread_id, initiator_id, state, backend, started_at) VALUES ('trn_live', 'thr_live', 'mem_upg', 'Running', 'claude_code', %d)`, nowMs),
			fmt.Sprintf(`INSERT INTO turn (id, thread_id, initiator_id, state, backend, started_at, ended_at, end_reason) VALUES ('trn_done', 'thr_live', 'mem_upg', 'Completed', 'hermes', %d, %d, '')`, nowMs-5000, nowMs-1000),
		}
		for _, s := range stmts {
			if _, err := db.ExecContext(ctx, s); err != nil {
				_ = db.Close()
				t.Fatalf("seed SQL %q: %v", s, err)
			}
		}
		_ = db.Close()
	}

	// 3. Run upgrade from v1 -> v2 with short drain timeout so trn_live hits the drain deadline.
	rep, err := executeUpgrade(ctx, upgradeOptions{
		FromDir:       v2Dir,
		HubRoot:       hubRoot,
		ConfigPath:    cfgPath,
		TargetVersion: "2.0.0",
		HubURL:        hubURL,
		DrainTimeout:  120 * time.Millisecond,
		PollInterval:  20 * time.Millisecond,
		VerifyTimeout: 5 * time.Second,
		Service:       svc,
	})
	if err != nil {
		t.Fatalf("executeUpgrade: %v (guildd stderr=%s)", err, svc.stderr.String())
	}
	if rep.FromVersion != "1.0.0" || rep.ToVersion != "2.0.0" || !rep.HealthVerified {
		t.Fatalf("unexpected upgrade report: %+v", rep)
	}
	if len(rep.InterruptedTurns) != 1 || rep.InterruptedTurns[0] != "trn_live" {
		t.Fatalf("InterruptedTurns = %v, want [trn_live]", rep.InterruptedTurns)
	}
	if rep.BackupPath == "" {
		t.Fatalf("expected pre-upgrade backup path")
	}
	if _, err := os.Stat(rep.BackupPath); err != nil {
		t.Fatalf("pre-upgrade backup missing at %s: %v", rep.BackupPath, err)
	}

	// Verify restarted guildd is now serving v2.0.0!
	checkVersion("2.0.0")

	// Verify bin.prev holds v1.0.0 manifest.
	if prevM, ok := readManifest(filepath.Join(hubRoot, "bin.prev")); !ok || prevM.Version != "1.0.0" {
		t.Fatalf("bin.prev manifest = %+v ok=%v, want 1.0.0", prevM, ok)
	}

	// Verify SQLite state: trn_live is Interrupted with end_reason='upgrade' (NOT overwritten by recovery!),
	// trn_done stays Completed, thr_live is Interrupted, and thread.interrupted event was appended.
	{
		sizes, err := store.SizesForProfile("lean")
		if err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(ctx, store.Options{Path: dbPath}.WithSizes(sizes))
		if err != nil {
			t.Fatalf("open db after upgrade: %v", err)
		}
		var liveState, liveReason, doneState, thrStatus string
		var evCount int
		err = st.Read(ctx, func(r *store.Reader) error {
			if err := r.QueryRowContext(ctx, `SELECT state, COALESCE(end_reason,'') FROM turn WHERE id = 'trn_live'`).Scan(&liveState, &liveReason); err != nil {
				return err
			}
			if err := r.QueryRowContext(ctx, `SELECT state FROM turn WHERE id = 'trn_done'`).Scan(&doneState); err != nil {
				return err
			}
			if err := r.QueryRowContext(ctx, `SELECT status FROM thread WHERE id = 'thr_live'`).Scan(&thrStatus); err != nil {
				return err
			}
			return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM event WHERE topic = 'thread:thr_live' AND type = 'thread.interrupted'`).Scan(&evCount)
		})
		_ = st.Close()
		if err != nil {
			t.Fatalf("query post-upgrade db: %v", err)
		}
		if liveState != "Interrupted" || liveReason != "upgrade" {
			t.Fatalf("trn_live state=%q end_reason=%q, want Interrupted / upgrade", liveState, liveReason)
		}
		if doneState != "Completed" {
			t.Fatalf("trn_done state=%q, want Completed", doneState)
		}
		if thrStatus != "Interrupted" || evCount != 1 {
			t.Fatalf("thr_live status=%q interrupted_events=%d, want Interrupted / 1", thrStatus, evCount)
		}
	}

	// 4. Rollback back to v1.0.0, restart, verify healthz and audit chain!
	rbRep, err := executeRollback(ctx, rollbackOptions{
		HubRoot:       hubRoot,
		ConfigPath:    cfgPath,
		HubURL:        hubURL,
		Restart:       true,
		VerifyTimeout: 5 * time.Second,
		Service:       svc,
	})
	if err != nil {
		t.Fatalf("executeRollback: %v (guildd stderr=%s)", err, svc.stderr.String())
	}
	if rbRep.FromVersion != "2.0.0" || rbRep.ToVersion != "1.0.0" || !rbRep.Audited || !rbRep.HealthVerified {
		t.Fatalf("unexpected rollback report: %+v", rbRep)
	}
	checkVersion("1.0.0")

	// Stop daemon cleanly and verify full audit chain integrity + hub.upgraded + hub.rolled_back rows.
	if err := svc.Stop(ctx); err != nil {
		t.Fatalf("stop after rollback: %v", err)
	}
	auditRep, err := audit.VerifyDBPath(ctx, dbPath, "", audit.VerifyOptions{AuditDir: filepath.Join(hubRoot, "audit")})
	if err != nil || !auditRep.OK {
		t.Fatalf("audit verify after upgrade+rollback: rep=%+v err=%v", auditRep, err)
	}
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, store.Options{Path: dbPath}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var upgCount, rbCount int
	_ = st.Read(ctx, func(r *store.Reader) error {
		_ = r.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE action = 'hub.upgraded'`).Scan(&upgCount)
		_ = r.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE action = 'hub.rolled_back'`).Scan(&rbCount)
		return nil
	})
	if upgCount != 1 || rbCount != 1 {
		t.Fatalf("audit counts hub.upgraded=%d hub.rolled_back=%d, want 1 / 1", upgCount, rbCount)
	}
}

func TestGuildctlUpgradeGracefulDrainNoInterruption(t *testing.T) {
	hubRoot := t.TempDir()
	v1Dir := t.TempDir()
	v2Dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(v1Dir, "guildd"), []byte("#!/bin/sh\necho 1.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v2Dir, "guildd"), []byte("#!/bin/sh\necho 2.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"install", "--from", v1Dir, "--root", hubRoot, "--version", "1.0.0"}, &out, &errOut); code != exitOK {
		t.Fatalf("install v1: %s", errOut.String())
	}

	// Fake hub whose active turn finishes on the second drain poll (before drain timeout).
	var polls atomic.Int32
	var interruptCalled atomic.Bool
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","version":"2.0.0"}`))
		case "/local-admin/drain":
			if r.Method == http.MethodPost {
				_ = json.NewEncoder(w).Encode(hubstatus.DrainStatus{Draining: true, ActiveTurns: 1})
				return
			}
			n := polls.Add(1)
			active := int32(1)
			if n >= 2 {
				active = 0
			}
			_ = json.NewEncoder(w).Encode(hubstatus.DrainStatus{Draining: true, ActiveTurns: active})
		case "/local-admin/drain/interrupt":
			interruptCalled.Store(true)
			_ = json.NewEncoder(w).Encode(hubstatus.DrainInterruptResult{Reason: "upgrade"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeHub.Close()

	rep, err := executeUpgrade(context.Background(), upgradeOptions{
		FromDir:       v2Dir,
		HubRoot:       hubRoot,
		TargetVersion: "2.0.0",
		HubURL:        fakeHub.URL,
		DrainTimeout:  2 * time.Second,
		PollInterval:  10 * time.Millisecond,
		Service:       noopServiceController{},
	})
	if err != nil {
		t.Fatalf("executeUpgrade graceful drain: %v", err)
	}
	if interruptCalled.Load() || len(rep.InterruptedTurns) != 0 {
		t.Fatalf("expected graceful drain with 0 interrupted turns, interruptCalled=%v turns=%v", interruptCalled.Load(), rep.InterruptedTurns)
	}
}

func TestGuildctlWatchdogCLI(t *testing.T) {
	var down atomic.Bool
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			if down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}
		if r.URL.Path == "/roster" {
			_, _ = w.Write([]byte(`{"roster_configured":true,"admins_group_id":"oc_cli_admins","primary":{"member_id":"m1","name":"CLI Primary","feishu_open_id":"ou_cli_1"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer hubSrv.Close()

	var (
		mu    sync.Mutex
		posts []string
	)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		posts = append(posts, string(raw))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()

	tmp := t.TempDir()
	rosterPath := filepath.Join(tmp, "roster.json")
	statePath := filepath.Join(tmp, "state.json")

	baseArgs := []string{
		"watchdog",
		"--hub-url", hubSrv.URL,
		"--webhook-url", hookSrv.URL,
		"--roster-url", hubSrv.URL + "/roster",
		"--roster-cache", rosterPath,
		"--state-file", statePath,
		"--offline-after", "30ms",
		"--once",
	}

	var stdout, stderr bytes.Buffer
	// 1. Healthy tick caches roster.
	if code := run(baseArgs, &stdout, &stderr); code != exitOK {
		t.Fatalf("watchdog healthy exit=%d stderr=%s", code, stderr.String())
	}
	// 2. Hub goes down: first tick starts downtime timer; wait 40ms; second tick fires offline alert!
	down.Store(true)
	stdout.Reset()
	stderr.Reset()
	if code := run(baseArgs, &stdout, &stderr); code != exitOK {
		t.Fatalf("watchdog down #1 exit=%d stderr=%s", code, stderr.String())
	}
	time.Sleep(45 * time.Millisecond)
	stdout.Reset()
	stderr.Reset()
	if code := run(baseArgs, &stdout, &stderr); code != exitOK {
		t.Fatalf("watchdog down #2 exit=%d stderr=%s", code, stderr.String())
	}
	// 3. Hub returns -> recovery notice.
	down.Store(false)
	stdout.Reset()
	stderr.Reset()
	if code := run(baseArgs, &stdout, &stderr); code != exitOK {
		t.Fatalf("watchdog recovery exit=%d stderr=%s", code, stderr.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 2 {
		t.Fatalf("expected 2 CLI watchdog posts (offline + recovery), got %d: %v", len(posts), posts)
	}
	if !strings.Contains(posts[0], "Guild Hall is offline") || !strings.Contains(posts[0], "Guild Hall 已离线") || !strings.Contains(posts[0], "ou_cli_1") || !strings.Contains(posts[0], "oc_cli_admins") {
		t.Fatalf("unexpected CLI offline post: %s", posts[0])
	}
	if !strings.Contains(posts[1], "Guild Hall is back online") || !strings.Contains(posts[1], "Guild Hall 已恢复在线") {
		t.Fatalf("unexpected CLI recovery post: %s", posts[1])
	}
}
