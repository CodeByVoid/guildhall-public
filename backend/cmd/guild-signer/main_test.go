package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const cliCanarySecret = "CANARY_SIGNING_SECRET_VALUE_987654321"

func TestCLI_PrepareCleanupRecoverServe_E2E(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "hub.db"),
		CacheSizeBytes: 8 << 20,
		MmapSizeBytes:  16 << 20,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{Dir: filepath.Join(dir, "audit"), SegmentFsync: -1})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	// Generate ephemeral age keypair and write mode-0600 identity file.
	kp, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair: %v", err)
	}
	defer kp.Identity.Zero()

	idPath := filepath.Join(dir, "hub-age.txt")
	if err := os.WriteFile(idPath, []byte(kp.Identity.Value()+"\n"), 0o600); err != nil {
		t.Fatalf("write identity file: %v", err)
	}

	// Build local devinfo directory fixture with SOPS-encrypted canary.
	devinfoDir := filepath.Join(dir, "devinfo-repo")
	codec := signer.NewSOPSAGECodec()
	encMatch, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"MATCH_PASSWORD": cliCanarySecret,
	}, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("encrypt match-password: %v", err)
	}
	writeFile(t, filepath.Join(devinfoDir, "registry/apps/demo.yaml"), []byte(`key: demo
display_name:
  en: Demo
  zh-Hans: 演示
owners: [member:mem_rm]
apple:
  team_id: ABCDE12345
  bundle_ids: { ios: com.demo.app }
  match_types: [appstore]
versioning:
  marketing: "1.0.0"
  build_counter: demo
environments: [prod]
`))
	writeFile(t, filepath.Join(devinfoDir, "apple/match-password.sops.yaml"), encMatch)

	const commitSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	nowMs := time.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `INSERT INTO member (id, feishu_open_id, name, status, language) VALUES ('mem_rm', 'ou_rm', 'RM', 'active', 'en')`); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, cmd, timeout_s) VALUES ('job_v1', 'devinfo_verify', 'mem_rm', 'normal', 'Succeeded', ?, 'verify', 600)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO devinfo_pins (team_id, commit_sha, pinned_by, pinned_at, verify_job_id) VALUES ('default', ?, 'mem_rm', ?, 'job_v1')`, commitSHA, nowMs); err != nil {
			return err
		}
		_, err := w.ExecContext(ctx, `INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s, route, needs_signing, signing) VALUES ('job_cli_01', 'release', 'proj_1', 'mem_rm', 'normal', 'Running', ?, 'xcodebuild', 1800, 'hub', 1, '{"app_key":"demo","platform":"apple"}')`, nowMs)
		return err
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	bearerTok := secrets.NewSecret("cli_signerd_bearer_token_test")
	tokFile := filepath.Join(dir, "signerd.token")
	if err := os.WriteFile(tokFile, []byte(bearerTok.Value()+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	hub, err := signer.NewHubService(signer.HubOptions{
		Store:           st,
		Audit:           auditLog,
		RegistryFetcher: &signer.DirRepoFetcher{Dir: devinfoDir, CommitSHA: commitSHA},
		SignerdToken:    bearerTok,
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}
	hubSrv := httptest.NewServer(hub.InternalHTTPHandler())
	t.Cleanup(hubSrv.Close)

	sockDir, err := os.MkdirTemp("/tmp", "ghcli-*")
	if err != nil {
		t.Fatalf("MkdirTemp sockDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	redactorSock := filepath.Join(sockDir, "red.sock")
	scrubber := signer.NewLogScrubber()
	redSrv, err := signer.ListenRedactorSocket(redactorSock, scrubber)
	if err != nil {
		t.Fatalf("ListenRedactorSocket: %v", err)
	}
	t.Cleanup(func() { _ = redSrv.Close() })

	ramRoot := filepath.Join(dir, "ramdisks")
	stateDir := filepath.Join(dir, "state")

	// 1. Run `guild-signer prepare --job job_cli_01 --app demo --kind release`
	var stdout, stderr bytes.Buffer
	rc := Run(ctx, []string{
		"prepare",
		"--job", "job_cli_01",
		"--app", "demo",
		"--kind", "release",
		"--platform", "apple",
		"--guildd-url", hubSrv.URL,
		"--token-file", tokFile,
		"--devinfo-dir", devinfoDir,
		"--identity-file", idPath,
		"--ramdisk-root", ramRoot,
		"--state-dir", stateDir,
		"--redactor-socket", redactorSock,
	}, Runtime{Stdout: &stdout, Stderr: &stderr})
	if rc != ExitOK {
		t.Fatalf("CLI prepare exited %d: stderr=%s", rc, stderr.String())
	}
	if strings.Contains(stdout.String(), cliCanarySecret) || strings.Contains(stderr.String(), cliCanarySecret) {
		t.Fatalf("LEAK: canary secret appeared in CLI output!")
	}
	var prepRes signer.PrepareResult
	if err := json.Unmarshal(stdout.Bytes(), &prepRes); err != nil {
		t.Fatalf("parse prepare JSON: %v (raw=%s)", err, stdout.String())
	}
	if prepRes.JobID != "job_cli_01" || !prepRes.RedactorDelivered || len(prepRes.Files) != 1 {
		t.Fatalf("unexpected CLI PrepareResult: %+v", prepRes)
	}

	// Verify log scrubbing works with fingerprints delivered by CLI.
	scrubbed := scrubber.Scrub("job_cli_01", []byte("build log: "+cliCanarySecret+"\n"))
	if bytes.Contains(scrubbed, []byte(cliCanarySecret)) {
		t.Fatalf("CLI-delivered fingerprints failed to scrub canary")
	}

	// 2. Run `guild-signer cleanup --job job_cli_01`
	stdout.Reset()
	stderr.Reset()
	rc = Run(ctx, []string{
		"cleanup",
		"--job", "job_cli_01",
		"--guildd-url", hubSrv.URL,
		"--token-file", tokFile,
		"--ramdisk-root", ramRoot,
		"--state-dir", stateDir,
		"--redactor-socket", redactorSock,
	}, Runtime{Stdout: &stdout, Stderr: &stderr})
	if rc != ExitOK {
		t.Fatalf("CLI cleanup exited %d: stderr=%s", rc, stderr.String())
	}
	sess, err := hub.GetSession(ctx, "job_cli_01")
	if err != nil || sess.State != signer.SessionStateCleaned {
		t.Fatalf("session after CLI cleanup = %+v (err=%v), want cleaned", sess, err)
	}

	// 3. Plant interrupted session and run `guild-signer cleanup --all-interrupted` and `guild-signer recover`.
	if _, err := hub.OpenSession(ctx, "job_cli_int", ""); err != nil {
		t.Fatalf("OpenSession interrupted: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	rc = Run(ctx, []string{
		"cleanup",
		"--all-interrupted",
		"--guildd-url", hubSrv.URL,
		"--token-file", tokFile,
		"--ramdisk-root", ramRoot,
		"--state-dir", stateDir,
	}, Runtime{Stdout: &stdout, Stderr: &stderr})
	if rc != ExitOK {
		t.Fatalf("CLI cleanup --all-interrupted exited %d: stderr=%s", rc, stderr.String())
	}
	sessInt, _ := hub.GetSession(ctx, "job_cli_int")
	if sessInt.State != signer.SessionStateCleaned {
		t.Fatalf("interrupted session state = %q, want cleaned", sessInt.State)
	}

	// 4. Test `guild-signer serve --socket ...` delegated by `guild-signer recover --signerd-socket ...`.
	serveCtx, serveCancel := context.WithCancel(ctx)
	signerdSock := filepath.Join(sockDir, "signerd.sock")
	serveDone := make(chan int, 1)
	go func() {
		var sOut, sErr bytes.Buffer
		serveDone <- Run(serveCtx, []string{
			"serve",
			"--socket", signerdSock,
			"--guildd-url", hubSrv.URL,
			"--token-file", tokFile,
			"--devinfo-dir", devinfoDir,
			"--identity-file", idPath,
			"--ramdisk-root", ramRoot,
			"--state-dir", stateDir,
		}, Runtime{Stdout: &sOut, Stderr: &sErr})
	}()

	// Wait briefly for signerd socket to come up.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(signerdSock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	stdout.Reset()
	stderr.Reset()
	rc = Run(ctx, []string{
		"recover",
		"--signerd-socket", signerdSock,
	}, Runtime{Stdout: &stdout, Stderr: &stderr})
	if rc != ExitOK {
		t.Fatalf("CLI recover via signerd-socket exited %d: stderr=%s", rc, stderr.String())
	}

	serveCancel()
	if sRC := <-serveDone; sRC != ExitOK {
		t.Fatalf("serve exited %d, want 0", sRC)
	}
}

func TestCLI_PolicyAndUsageRefusals(t *testing.T) {
	ctx := context.Background()
	var out, errBuf bytes.Buffer

	// Refuses raw age identity secret in argv (ExitPolicy = 7).
	rc := Run(ctx, []string{
		"prepare", "--job", "job_1", "--app", "demo", "--kind", "release",
		"--ticket", "AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
	}, Runtime{Stdout: &out, Stderr: &errBuf})
	if rc != ExitPolicy {
		t.Fatalf("secret in argv exit code = %d, want %d", rc, ExitPolicy)
	}

	// Mutually exclusive --job and --all-interrupted -> ExitUsage (2).
	errBuf.Reset()
	rc = Run(ctx, []string{"cleanup", "--job", "job_1", "--all-interrupted"}, Runtime{Stdout: &out, Stderr: &errBuf})
	if rc != ExitUsage {
		t.Fatalf("mutually exclusive cleanup flags exit code = %d, want %d", rc, ExitUsage)
	}

	// Unknown subcommand -> ExitUsage (2).
	errBuf.Reset()
	rc = Run(ctx, []string{"bogus"}, Runtime{Stdout: &out, Stderr: &errBuf})
	if rc != ExitUsage {
		t.Fatalf("unknown subcommand exit code = %d, want %d", rc, ExitUsage)
	}
}

func writeFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}
