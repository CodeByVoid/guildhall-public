package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestP1_7_StandaloneTrimpathInstallStartHealthzAndRollback builds real -trimpath guildd and
// guildctl binaries, installs them via `guildctl install` into a brand-new hub root outside the
// source tree, boots guildd with cwd outside the repo, checks /healthz 200 OK, upgrades to v2,
// rolls back to v1 via `guildctl rollback`, and verifies the rolled-back guildd boots cleanly.
func TestP1_7_StandaloneTrimpathInstallStartHealthzAndRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping standalone -trimpath build test in -short mode")
	}

	backendDir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve backend dir: %v", err)
	}

	buildRelease := func(ver string) string {
		t.Helper()
		outDir := t.TempDir()
		ldflags := "-X main.version=" + ver
		for _, bin := range []struct {
			name string
			pkg  string
		}{
			{"guildd", "./cmd/guildd"},
			{"guildctl", "./cmd/guildctl"},
		} {
			cmd := exec.Command("go", "build", "-trimpath", "-ldflags", ldflags, "-o", filepath.Join(outDir, bin.name), bin.pkg)
			cmd.Dir = backendDir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go build -trimpath %s (%s): %v\n%s", bin.pkg, ver, err, out)
			}
		}
		return outDir
	}

	v1BinDir := buildRelease("1.0.0-standalone")
	v2BinDir := buildRelease("1.0.1-standalone")

	// Fresh hub root completely outside the source tree (t.TempDir()).
	hubRoot := t.TempDir()
	cfgDir := filepath.Join(hubRoot, "config")
	if err := os.MkdirAll(cfgDir, 0o750); err != nil {
		t.Fatal(err)
	}

	pickAddr := func() string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("pick free port: %v", err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		return addr
	}

	httpAddr := pickAddr()
	metricsAddr := pickAddr()
	cfgPath := filepath.Join(cfgDir, "guildd.yaml")
	cfgYAML := fmt.Sprintf(`hub:
  root: %q
  profile: lean
  disk_class: small
http:
  addr: %q
metrics:
  listen: %q
store:
  path: %q
  backup_dir: %q
audit:
  dir: %q
log:
  file: %q
  level: info
`, hubRoot, httpAddr, metricsAddr,
		filepath.Join(hubRoot, "data", "guildhall.db"),
		filepath.Join(hubRoot, "backups"),
		filepath.Join(hubRoot, "audit"),
		filepath.Join(hubRoot, "logs", "guildd.log"),
	)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o640); err != nil {
		t.Fatal(err)
	}

	// 1. Install v1 using compiled guildctl from outside the source tree.
	installV1 := exec.Command(filepath.Join(v1BinDir, "guildctl"),
		"install", "--from", v1BinDir, "--root", hubRoot, "--version", "1.0.0-standalone")
	installV1.Dir = hubRoot
	if out, err := installV1.CombinedOutput(); err != nil {
		t.Fatalf("guildctl install v1: %v\n%s", err, out)
	}

	installedGuildd := filepath.Join(hubRoot, "bin", "guildd")
	installedGuildctl := filepath.Join(hubRoot, "bin", "guildctl")

	checkVersion := func(want string) {
		t.Helper()
		cmd := exec.Command(installedGuildd, "--version")
		cmd.Dir = hubRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("guildd --version: %v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != want {
			t.Fatalf("guildd --version = %q, want %q", got, want)
		}
	}
	checkVersion("1.0.0-standalone")

	// Helper: boot the installed -trimpath guildd with cwd=hubRoot (outside source tree!),
	// verify /healthz returns 200 OK with valid JSON, and cleanly stop with SIGTERM.
	startAndVerifyHealth := func(label string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		var stderrBuf bytes.Buffer
		proc := exec.CommandContext(ctx, installedGuildd, "--config", cfgPath)
		proc.Dir = hubRoot
		proc.Stdout = &stderrBuf
		proc.Stderr = &stderrBuf
		if err := proc.Start(); err != nil {
			t.Fatalf("%s: start guildd: %v", label, err)
		}

		procDone := make(chan error, 1)
		go func() { procDone <- proc.Wait() }()

		hc := &http.Client{Timeout: 2 * time.Second}
		healthURL := "http://" + httpAddr + "/healthz"
		deadline := time.Now().Add(12 * time.Second)
		var healthy bool
		var lastErr string
		for time.Now().Before(deadline) {
			select {
			case err := <-procDone:
				t.Fatalf("%s: guildd exited prematurely (%v):\n%s", label, err, stderrBuf.String())
			default:
			}
			resp, err := hc.Get(healthURL)
			if err == nil {
				raw, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var body map[string]any
					if jerr := json.Unmarshal(raw, &body); jerr == nil && body["boot_id"] != "" {
						healthy = true
						break
					}
					lastErr = fmt.Sprintf("200 invalid body: %s", raw)
				} else {
					lastErr = fmt.Sprintf("status=%d body=%s", resp.StatusCode, raw)
				}
			} else {
				lastErr = err.Error()
			}
			time.Sleep(150 * time.Millisecond)
		}
		if !healthy {
			_ = proc.Process.Signal(syscall.SIGTERM)
			<-procDone
			t.Fatalf("%s: /healthz never became 200 OK (last=%s)\nguildd output:\n%s", label, lastErr, stderrBuf.String())
		}

		// Graceful SIGTERM shutdown.
		if err := proc.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("%s: send SIGTERM: %v", label, err)
		}
		select {
		case err := <-procDone:
			if err != nil {
				t.Fatalf("%s: guildd shutdown error: %v\n%s", label, err, stderrBuf.String())
			}
		case <-time.After(10 * time.Second):
			_ = proc.Process.Kill()
			t.Fatalf("%s: guildd SIGTERM shutdown timed out", label)
		}
	}

	// 2. Start & health-check v1 outside source tree!
	startAndVerifyHealth("v1-standalone")

	// 3. Upgrade to v2 via guildctl install (rotates bin -> bin.prev).
	installV2 := exec.Command(installedGuildctl,
		"install", "--from", v2BinDir, "--root", hubRoot, "--version", "1.0.1-standalone")
	installV2.Dir = hubRoot
	if out, err := installV2.CombinedOutput(); err != nil {
		t.Fatalf("guildctl install v2: %v\n%s", err, out)
	}
	checkVersion("1.0.1-standalone")
	startAndVerifyHealth("v2-standalone")

	// 4. Roll back to v1 via guildctl rollback and verify both audit report and live /healthz.
	rbCmd := exec.Command(installedGuildctl,
		"rollback", "--root", hubRoot, "--config", cfgPath, "--json")
	rbCmd.Dir = hubRoot
	rbOut, err := rbCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("guildctl rollback: %v\n%s", err, rbOut)
	}
	var rep rollbackReport
	if err := json.Unmarshal(rbOut, &rep); err != nil {
		t.Fatalf("decode rollback JSON: %v\nraw=%s", err, rbOut)
	}
	if rep.FromVersion != "1.0.1-standalone" || rep.ToVersion != "1.0.0-standalone" || !rep.Audited {
		t.Fatalf("unexpected rollback report: %+v", rep)
	}
	checkVersion("1.0.0-standalone")
	startAndVerifyHealth("v1-after-rollback")
}
