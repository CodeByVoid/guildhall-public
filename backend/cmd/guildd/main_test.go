package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

type health = api.HealthResponse

// TestMain lets a test start this binary as guildd itself (GUILDD_TEST_EXEC=1), so the healthz test
// runs a real process with real flags, config, signals and exit code.
func TestMain(m *testing.M) {
	if os.Getenv("GUILDD_TEST_EXEC") == "1" {
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func writeConfig(t *testing.T, root, addr string) string {
	t.Helper()
	p := filepath.Join(root, "test.yaml")
	body := fmt.Sprintf("hub:\n  root: %s\n  profile: lean\nhttp:\n  addr: %s\nmetrics:\n  listen: 127.0.0.1:0\nlog:\n  level: debug\n", root, addr)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func getHealth(url string) (int, health, error) {
	resp, err := http.Get(url)
	if err != nil {
		return 0, health{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return resp.StatusCode, h, err
	}
	return resp.StatusCode, h, nil
}

// Acceptance (WP-013): `guildd --config test.yaml` starts and /healthz returns 200 in under 2 s with an
// empty database; SIGTERM shuts it down cleanly.
func TestGuilddServesHealthzWithin2s(t *testing.T) {
	root := t.TempDir()
	addr := freeAddr(t)
	cfgPath := writeConfig(t, root, addr)
	cmd := exec.Command(os.Args[0], "--config", cfgPath)
	cmd.Env = append(os.Environ(), "GUILDD_TEST_EXEC=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var (
		code int
		h    health
		err  error
	)
	for time.Since(start) < 2*time.Second {
		if code, h, err = getHealth("http://" + addr + "/healthz"); err == nil && code == http.StatusOK {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	elapsed := time.Since(start)
	if code != http.StatusOK {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("no 200 from /healthz within 2 s (last code %d, err %v); stderr:\n%s", code, err, stderr.String())
	}
	t.Logf("/healthz 200 after %v: %+v", elapsed, h)
	if h.Status != "ok" || h.Version != "dev" {
		t.Errorf("health = %+v, want status ok, version dev", h)
	}
	if _, err := ulid.ParseStrict(h.BootID); err != nil {
		t.Errorf("boot_id %q is not a ULID: %v", h.BootID, err)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("guildd exit after SIGTERM: %v; stderr:\n%s", err, stderr.String())
	}
	checkLogFile(t, filepath.Join(root, "logs", "guildd.log"), h.BootID)
	if _, err := os.Stat(filepath.Join(root, "db", "guild.db")); err != nil {
		t.Errorf("database not created: %v", err)
	}
}

// checkLogFile: every line is JSON and carries the boot ID; start, ready and stop are logged.
func checkLogFile(t *testing.T, path, bootID string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	msgs := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("log line is not JSON: %q", sc.Text())
		}
		if line["boot_id"] != bootID {
			t.Errorf("log line without boot_id %s: %q", bootID, sc.Text())
		}
		msgs[fmt.Sprint(line["msg"])] = true
	}
	for _, m := range []string{"guildd starting", "guildd ready", "guildd stopped"} {
		if !msgs[m] {
			t.Errorf("log has no %q line", m)
		}
	}
}

func TestRunRejectsBadConfigAndFlags(t *testing.T) {
	root := t.TempDir()
	bad := filepath.Join(root, "bad.yaml")
	if err := os.WriteFile(bad, []byte("http:\n  addr: 0.0.0.0:8480\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"--config", bad}, &out, &errOut); code != exitFailure || !strings.Contains(errOut.String(), "http.addr") {
		t.Errorf("bad config: code %d stderr %q", code, errOut.String())
	}
	errOut.Reset()
	if code := run([]string{"--nope"}, &out, &errOut); code != exitUsage {
		t.Errorf("unknown flag: code %d", code)
	}
	if code := run([]string{"--version"}, &out, &errOut); code != exitOK || strings.TrimSpace(out.String()) != "dev" {
		t.Errorf("--version: code %d out %q", code, out.String())
	}
}

func startDaemon(t *testing.T, mutate func(d *daemon)) (*daemon, string, context.CancelFunc, chan error) {
	t.Helper()
	root := t.TempDir()
	cfg, err := config.Load(writeConfig(t, root, "127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	d := newDaemon(cfg, slog.New(slog.DiscardHandler))
	addrCh := make(chan string, 1)
	d.onListen = func(a net.Addr) { addrCh <- a.String() }
	mutate(d)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case addr := <-addrCh:
		return d, addr, cancel, done
	case err := <-done:
		cancel()
		t.Fatalf("daemon stopped before listening: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("daemon did not start listening")
	}
	return nil, "", cancel, done
}

// The watchdog fires when the main loop stops ticking: here the store writer is wedged, so the
// loop's round trip never completes.
func TestWatchdogFiresWhenMainLoopStalls(t *testing.T) {
	fired := make(chan time.Duration, 1)
	d, _, cancel, done := startDaemon(t, func(d *daemon) {
		d.watchdogTimeout = 300 * time.Millisecond
		d.loopInterval = 20 * time.Millisecond
		d.onStall = func(since time.Duration) { fired <- since }
	})
	defer func() { cancel(); <-done }()

	select {
	case since := <-fired:
		t.Fatalf("watchdog fired while the loop was healthy (since %v)", since)
	case <-time.After(600 * time.Millisecond):
	}

	release := make(chan struct{})
	go func() { _ = d.store.Tx(context.Background(), func(*store.Writer) error { <-release; return nil }) }()
	defer close(release)
	select {
	case since := <-fired:
		if since < d.watchdogTimeout {
			t.Fatalf("watchdog fired after %v, before the %v timeout", since, d.watchdogTimeout)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("watchdog did not fire while the store writer was wedged")
	}
}

func TestWatchdogUnit(t *testing.T) {
	fired := make(chan time.Duration, 1)
	w := newWatchdog(50*time.Millisecond, func(s time.Duration) { fired <- s })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	stopTicks := time.After(200 * time.Millisecond)
ticking:
	for {
		select {
		case <-fired:
			t.Fatal("fired while ticking")
		case <-stopTicks:
			break ticking
		case <-time.After(10 * time.Millisecond):
			w.Tick()
		}
	}
	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatal("did not fire after ticks stopped")
	}
}

func TestHealthzInProcess(t *testing.T) {
	d, addr, cancel, done := startDaemon(t, func(*daemon) {})
	code, h, err := getHealth("http://" + addr + "/healthz")
	if err != nil || code != http.StatusOK || h.BootID != d.bootID {
		t.Fatalf("healthz: code %d health %+v err %v", code, h, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v after cancel", err)
	}
}

func TestGuilddServesMetricsAndRecordsAudit(t *testing.T) {
	mAddrCh := make(chan string, 1)
	d, _, cancel, done := startDaemon(t, func(d *daemon) {
		d.onMetricsListen = func(a net.Addr) { mAddrCh <- a.String() }
	})
	mAddr := <-mAddrCh
	resp, err := http.Get("http://" + mAddr + "/metrics")
	if err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		cancel()
		<-done
		t.Fatalf("/metrics status = %d", resp.StatusCode)
	}
	text := string(body)
	for _, want := range []string{
		`boot_id="` + d.bootID + `"`,
		"guildhall_store_commits_total",
		`guildhall_audit_records_total{domain="hub"}`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("/metrics missing %q:\n%s", want, text)
		}
	}
	var startedCount int
	if err := d.store.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit WHERE action = 'hub.started'`).Scan(&startedCount)
	}); err != nil || startedCount != 1 {
		t.Fatalf("hub.started audit count = %d, err=%v", startedCount, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v after cancel", err)
	}

	// Verify the hash-chained audit log and daily segment file cleanly.
	rep, err := audit.VerifyDBPath(context.Background(), d.cfg.Store.Path, "", audit.VerifyOptions{
		AuditDir:        d.cfg.Audit.Dir,
		RequireSegments: true,
	})
	if err != nil || !rep.OK || rep.Checked < 1 {
		t.Fatalf("audit verify after boot = %+v, err=%v", rep, err)
	}
}
