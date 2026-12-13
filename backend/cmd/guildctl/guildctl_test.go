package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

func repoLaunchdDir(t *testing.T) string {
	t.Helper()
	p := filepath.Join("..", "..", "..", "ops", "launchd")
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(abs, guilddPlistTmpl)); err != nil {
		t.Fatalf("launchd templates missing at %s: %v", abs, err)
	}
	return abs
}

func freeLoopbackAddr(t *testing.T) string {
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

func TestPlistTemplatesRenderAndLint(t *testing.T) {
	tmplDir := repoLaunchdDir(t)
	outDir := t.TempDir()

	// 1. Default hub paths per R2 and Master Plan 11.5.
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"plist", "render",
		"--templates", tmplDir,
		"--out", outDir,
		"--gomemlimit", "140MiB",
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("plist render exit=%d stderr=%s", code, stderr.String())
	}

	guilddPlist, err := os.ReadFile(filepath.Join(outDir, "com.guildhall.guildd.plist"))
	if err != nil {
		t.Fatal(err)
	}
	builddPlist, err := os.ReadFile(filepath.Join(outDir, "com.guildhall.buildd.plist"))
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"<string>com.guildhall.guildd</string>",
		"<string>/Users/guildhall/GuildHall/bin/guildd</string>",
		"<string>/Users/guildhall/GuildHall/config/guildd.yaml</string>",
		"<key>KeepAlive</key>\n\t<true/>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>ThrottleInterval</key>\n\t<integer>10</integer>",
		"<key>ProcessType</key>\n\t<string>Interactive</string>",
		"<key>NumberOfFiles</key>\n\t\t<integer>8192</integer>",
		"<key>GOMEMLIMIT</key>\n\t\t<string>140MiB</string>",
	} {
		if !strings.Contains(string(guilddPlist), want) {
			t.Errorf("guildd plist missing %q:\n%s", want, guilddPlist)
		}
	}
	for _, want := range []string{
		"<string>com.guildhall.buildd</string>",
		"<string>/Users/guildhall/GuildHall/bin/guild-buildd</string>",
		"<string>/Users/guildhall/GuildHall/run/buildd.sock</string>",
		"<key>ProcessType</key>\n\t<string>Standard</string>",
	} {
		if !strings.Contains(string(builddPlist), want) {
			t.Errorf("buildd plist missing %q:\n%s", want, builddPlist)
		}
	}

	// 2. Lint rendered plists via CLI (includes plutil -lint on darwin).
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"plist", "lint",
		filepath.Join(outDir, "com.guildhall.guildd.plist"),
		filepath.Join(outDir, "com.guildhall.buildd.plist"),
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("plist lint exit=%d stderr=%s", code, stderr.String())
	}
	if runtime.GOOS == "darwin" {
		for _, name := range []string{"com.guildhall.guildd.plist", "com.guildhall.buildd.plist"} {
			cmd := exec.Command("plutil", "-lint", filepath.Join(outDir, name))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("plutil -lint %s failed: %v (%s)", name, err, out)
			}
		}
	}

	// 3. XML escaping safety with '&' in path.
	specialRoot := filepath.Join(t.TempDir(), "Hub&Test")
	specialOut := t.TempDir()
	written, err := renderHubPlists(tmplDir, specialOut, specialRoot, filepath.Join(specialRoot, "config", "guildd.yaml"), "")
	if err != nil {
		t.Fatalf("render with & in path failed: %v", err)
	}
	if len(written) != 2 {
		t.Fatalf("wrote %d plists, want 2", len(written))
	}
	raw, err := os.ReadFile(written[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Hub&amp;Test") {
		t.Errorf("expected XML-escaped &amp; in plist:\n%s", raw)
	}
}

func TestInstallAndRollback(t *testing.T) {
	hubRoot := t.TempDir()
	v1Dir := t.TempDir()
	v2Dir := t.TempDir()
	plistsOut := t.TempDir()
	newsyslogOut := filepath.Join(t.TempDir(), "guildhall.conf")

	writeFakeBins := func(dir, tag string) {
		for _, name := range []string{"guildd", "guild-buildd", "guildctl", "guild-shim"} {
			content := fmt.Sprintf("#!/bin/sh\necho %s-%s\n", name, tag)
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeFakeBins(v1Dir, "v1")
	writeFakeBins(v2Dir, "v2")

	// Install v1 (with plists + newsyslog rendered to temp paths, never ~/Library/LaunchAgents).
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"install",
		"--from", v1Dir,
		"--root", hubRoot,
		"--version", "1.0.0",
		"--render-plists",
		"--templates", repoLaunchdDir(t),
		"--plists-dir", plistsOut,
		"--newsyslog-out", newsyslogOut,
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("install v1 exit=%d stderr=%s", code, stderr.String())
	}

	gotV1, err := os.ReadFile(filepath.Join(hubRoot, "bin", "guildd"))
	if err != nil || !strings.Contains(string(gotV1), "guildd-v1") {
		t.Fatalf("bin/guildd after v1 = %q err=%v", gotV1, err)
	}
	info, err := os.Stat(filepath.Join(hubRoot, "bin", "guildd"))
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("bin/guildd mode = %v, want executable", info.Mode())
	}
	if _, err := os.Stat(filepath.Join(plistsOut, "com.guildhall.guildd.plist")); err != nil {
		t.Fatalf("rendered plist missing: %v", err)
	}
	if _, err := os.Stat(newsyslogOut); err != nil {
		t.Fatalf("rendered newsyslog missing: %v", err)
	}

	// Install v2: bin/ becomes v2 and bin.prev/ holds v1.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"install", "--from", v2Dir, "--root", hubRoot, "--version", "2.0.0"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("install v2 exit=%d stderr=%s", code, stderr.String())
	}
	gotV2, err := os.ReadFile(filepath.Join(hubRoot, "bin", "guildd"))
	if err != nil || !strings.Contains(string(gotV2), "guildd-v2") {
		t.Fatalf("bin/guildd after v2 = %q err=%v", gotV2, err)
	}
	prevV1, err := os.ReadFile(filepath.Join(hubRoot, "bin.prev", "guildd"))
	if err != nil || !strings.Contains(string(prevV1), "guildd-v1") {
		t.Fatalf("bin.prev/guildd after v2 = %q err=%v", prevV1, err)
	}

	// Rollback restores v1 into bin/ and preserves v2 in bin.prev/.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"rollback", "--root", hubRoot}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("rollback exit=%d stderr=%s", code, stderr.String())
	}
	afterRollback, err := os.ReadFile(filepath.Join(hubRoot, "bin", "guildd"))
	if err != nil || !strings.Contains(string(afterRollback), "guildd-v1") {
		t.Fatalf("bin/guildd after rollback = %q err=%v", afterRollback, err)
	}
	prevAfterRollback, err := os.ReadFile(filepath.Join(hubRoot, "bin.prev", "guildd"))
	if err != nil || !strings.Contains(string(prevAfterRollback), "guildd-v2") {
		t.Fatalf("bin.prev/guildd after rollback = %q err=%v", prevAfterRollback, err)
	}

	// R2 guard: refuse guild-signer installation into $GH/bin.
	if err := os.WriteFile(filepath.Join(v2Dir, "guild-signer"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"install", "--from", v2Dir, "--root", hubRoot, "--binaries", "guild-signer"}, &stdout, &stderr)
	if code == exitOK || !strings.Contains(stderr.String(), "/opt/guildhall/bin/guild-signer") {
		t.Fatalf("install guild-signer exit=%d stderr=%q, want R2 refusal", code, stderr.String())
	}
}

func TestAuditVerifyDetectsTamperedRowExactSeq(t *testing.T) {
	hubRoot := t.TempDir()
	dbPath := filepath.Join(hubRoot, "db", "guild.db")
	auditDir := filepath.Join(hubRoot, "audit")
	cfgPath := filepath.Join(hubRoot, "guildd.yaml")
	cfgBody := fmt.Sprintf("hub:\n  root: %s\n  profile: lean\nhttp:\n  addr: 127.0.0.1:8480\nmetrics:\n  listen: 127.0.0.1:9480\n", hubRoot)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{Path: dbPath}.WithSizes(sizes))
	if err != nil {
		t.Fatal(err)
	}
	fixedDay := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
	al, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          func() time.Time { return fixedDay },
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 6; i++ {
		if _, err := al.Record(ctx, "mem_owner", "setting.changed", fmt.Sprintf("key_%d", i), map[string]any{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	if err := al.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Clean verify passes.
	var stdout, stderr bytes.Buffer
	code := run([]string{"audit", "verify", "--config", cfgPath, "--require-segments"}, &stdout, &stderr)
	if code != exitOK || !strings.Contains(stdout.String(), "checked=6") {
		t.Fatalf("clean audit verify exit=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// Rebuild segment CLI works on valid DB.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"audit", "rebuild-segment", "--config", cfgPath, "2026-12-12"}, &stdout, &stderr)
	if code != exitOK || !strings.Contains(stdout.String(), "6 records") {
		t.Fatalf("rebuild-segment exit=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}

	// Acceptance (WP-018): Tamper one SQLite audit row (seq 4) -> non-zero exit & exact seq 4 reported.
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`UPDATE audit SET target = 'key_tampered' WHERE seq = 4`); err != nil {
		_ = rawDB.Close()
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"audit", "verify", "--config", cfgPath}, &stdout, &stderr)
	if code == exitOK {
		t.Fatalf("tampered audit verify unexpectedly exited 0; stdout=%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "seq 4") {
		t.Fatalf("tampered audit verify stderr = %q, want exact 'seq 4'", stderr.String())
	}

	// JSON output also reports exact seq 4 and exits non-zero.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"audit", "verify", "--config", cfgPath, "--json"}, &stdout, &stderr)
	if code == exitOK {
		t.Fatalf("tampered audit verify --json unexpectedly exited 0")
	}
	var rep audit.VerifyReport
	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		t.Fatalf("parse json output: %v\n%s", err, stdout.String())
	}
	if rep.OK || rep.Mismatch == nil || rep.Mismatch.Seq != 4 {
		t.Fatalf("json report = %+v, want mismatch at seq 4", rep)
	}
}

func buildGuilddBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "guildd")
	cmd := exec.Command("go", "build", "-o", bin, "../guildd")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build guildd binary: %v\n%s", err, out)
	}
	return bin
}

func waitForHealthz(t *testing.T, url string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			var h struct {
				Status string `json:"status"`
				BootID string `json:"boot_id"`
			}
			decErr := json.NewDecoder(resp.Body).Decode(&h)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decErr == nil && h.Status == "ok" && h.BootID != "" {
				return h.BootID
			}
			lastErr = fmt.Errorf("status=%d health=%q decErr=%v", resp.StatusCode, h.Status, decErr)
		} else {
			lastErr = err
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("GET %s did not return 200 ok within %v (last err: %v)", url, timeout, lastErr)
	return ""
}

func TestVerifyLiveAndOfflineAndProfileDetect(t *testing.T) {
	hubRoot := t.TempDir()
	httpAddr := freeLoopbackAddr(t)
	metricsAddr := freeLoopbackAddr(t)
	cfgPath := filepath.Join(hubRoot, "config", "guildd.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgBody := fmt.Sprintf("hub:\n  root: %s\n  profile: lean\nhttp:\n  addr: %s\nmetrics:\n  listen: %s\nlog:\n  level: info\n",
		hubRoot, httpAddr, metricsAddr)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	plistsDir := filepath.Join(hubRoot, "plists")
	if _, err := renderHubPlists(repoLaunchdDir(t), plistsDir, hubRoot, cfgPath, "140MiB"); err != nil {
		t.Fatal(err)
	}

	// Offline verify passes before daemon starts.
	var stdout, stderr bytes.Buffer
	code := run([]string{
		"verify",
		"--offline",
		"--root", hubRoot,
		"--templates", repoLaunchdDir(t),
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("offline verify exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// Profile detect prints valid JSON.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"profile", "detect", "--root", hubRoot, "--json"}, &stdout, &stderr)
	if code != exitOK || !strings.Contains(stdout.String(), `"disk_class"`) {
		t.Fatalf("profile detect exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// Start real guildd and run full live `guildctl verify` with deterministic healthy disk baseline.
	guilddBin := buildGuilddBinary(t)
	cmd := exec.Command(guilddBin, "--config", cfgPath)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
	}()
	waitForHealthz(t, "http://"+httpAddr+"/healthz", 5*time.Second)

	origReader := diskUsageReader
	t.Cleanup(func() { diskUsageReader = origReader })
	diskUsageReader = func(string) (diskUsage, error) {
		return diskUsage{TotalBytes: 512 << 30, FreeBytes: 300 << 30, UsedPct: 41.4}, nil
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"verify",
		"--config", cfgPath,
		"--plists-dir", plistsDir,
	}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("live verify exit=%d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"config", "profile", "memory", "disk", "toolchains", "plists", "services", "database", "audit", "guildctl verify: OK"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("live verify output missing %q:\n%s", want, stdout.String())
		}
	}

	// Verify >=90% disk usage causes live `guildctl verify` to fail cleanly.
	diskUsageReader = func(string) (diskUsage, error) {
		return diskUsage{TotalBytes: 512 << 30, FreeBytes: 20 << 30, UsedPct: 96.1}, nil
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{
		"verify",
		"--config", cfgPath,
		"--plists-dir", plistsDir,
	}, &stdout, &stderr)
	if code == exitOK || !strings.Contains(stdout.String(), "[FAIL] disk") {
		t.Fatalf("high-disk verify exit=%d stdout=%s, want FAIL on disk", code, stdout.String())
	}
}

// TestIsolatedSupervisionRestartAfterKill9 exercises guildd restart recovery after SIGKILL (`kill -9`)
// in a completely isolated temporary supervisor harness (NEVER installing into ~/Library/LaunchAgents).
func TestIsolatedSupervisionRestartAfterKill9(t *testing.T) {
	hubRoot := t.TempDir()
	httpAddr := freeLoopbackAddr(t)
	metricsAddr := freeLoopbackAddr(t)
	cfgPath := filepath.Join(hubRoot, "guildd.yaml")
	cfgBody := fmt.Sprintf("hub:\n  root: %s\n  profile: lean\nhttp:\n  addr: %s\nmetrics:\n  listen: %s\nlog:\n  level: info\n",
		hubRoot, httpAddr, metricsAddr)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	guilddBin := buildGuilddBinary(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu       sync.Mutex
		curCmd   *exec.Cmd
		restarts int
	)
	supDone := make(chan struct{})
	go func() {
		defer close(supDone)
		for {
			if ctx.Err() != nil {
				return
			}
			c := exec.Command(guilddBin, "--config", cfgPath)
			if err := c.Start(); err != nil {
				return
			}
			mu.Lock()
			curCmd = c
			mu.Unlock()
			_ = c.Wait()
			if ctx.Err() != nil {
				return
			}
			mu.Lock()
			restarts++
			mu.Unlock()
		}
	}()

	boot1 := waitForHealthz(t, "http://"+httpAddr+"/healthz", 5*time.Second)

	// Send SIGKILL (kill -9) to guildd and measure restart time (acceptance target: <= 15 s).
	killTime := time.Now()
	mu.Lock()
	pid1 := curCmd.Process.Pid
	err := curCmd.Process.Signal(syscall.SIGKILL)
	mu.Unlock()
	if err != nil {
		t.Fatalf("kill -9 pid %d: %v", pid1, err)
	}

	var boot2 string
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + httpAddr + "/healthz")
		if err == nil {
			var h struct {
				Status string `json:"status"`
				BootID string `json:"boot_id"`
			}
			if json.NewDecoder(resp.Body).Decode(&h) == nil && resp.StatusCode == http.StatusOK && h.Status == "ok" && h.BootID != "" && h.BootID != boot1 {
				_ = resp.Body.Close()
				boot2 = h.BootID
				break
			}
			_ = resp.Body.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	restartDur := time.Since(killTime)
	if boot2 == "" {
		t.Fatalf("guildd did not restart within 15s after SIGKILL (boot1=%s)", boot1)
	}
	t.Logf("guildd restarted after kill -9 in %v (boot1=%s -> boot2=%s)", restartDur, boot1, boot2)

	// Cleanly stop supervisor and guildd.
	cancel()
	mu.Lock()
	if curCmd != nil && curCmd.Process != nil {
		_ = curCmd.Process.Signal(syscall.SIGTERM)
	}
	mu.Unlock()
	<-supDone

	// Audit chain across both boots must remain completely valid (>= 2 records, including 2 hub.started).
	var stdout, stderr bytes.Buffer
	code := run([]string{"audit", "verify", "--config", cfgPath, "--require-segments"}, &stdout, &stderr)
	if code != exitOK || !strings.Contains(stdout.String(), "audit verify: OK") || strings.Contains(stdout.String(), "checked=0") || strings.Contains(stdout.String(), "checked=1 ") {
		t.Fatalf("audit verify after kill -9 restart: exit=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}
