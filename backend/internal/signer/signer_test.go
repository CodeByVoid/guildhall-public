package signer_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1/guildhallv1connect"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

const (
	canarySecret        = "CANARY_SIGNING_SECRET_VALUE_987654321"
	canaryASCKeyBody    = "CANARY_ASC_P8_SECRET_MATERIAL_555666777"
	unallowlistedSecret = "UNALLOWLISTED_SECRET_MUST_NOT_DECRYPT_12345"
	pinnedDevinfoSHA    = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
)

type recordingAlertRaiser struct {
	mu     sync.Mutex
	events []signer.AlertEvent
}

func (r *recordingAlertRaiser) RaiseAlert(_ context.Context, ev signer.AlertEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *recordingAlertRaiser) list() []signer.AlertEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]signer.AlertEvent(nil), r.events...)
}

type recordingGitHubAppClient struct {
	mu     sync.Mutex
	calls  []tokens.GitHubMintParams
	tokVal string
}

func (c *recordingGitHubAppClient) MintInstallationToken(_ context.Context, params tokens.GitHubMintParams) (tokens.GitHubInstallationToken, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, params)
	val := c.tokVal
	if val == "" {
		val = "ghs_test_devinfo_ro_token_1234567890"
	}
	return tokens.GitHubInstallationToken{
		Token:       secrets.NewSecret(val),
		ExpiresAt:   time.Now().Add(time.Hour),
		Repository:  params.Repository,
		Permissions: params.Permissions,
	}, nil
}

type testHarness struct {
	t           *testing.T
	dir         string
	st          *store.Store
	auditLog    *audit.Log
	auditDir    string
	settingsReg *settings.Registry
	tokenBroker *tokens.Broker
	ghClient    *recordingGitHubAppClient
	alerts      *recordingAlertRaiser
	fetcher     *signer.MemoryRepoFetcher
	hub         *signer.HubService
	hubServer   *httptest.Server
	hubToken    secrets.Secret
	ageRecip    string
	ageIdentity *signer.MemoryAgeIdentityProvider
	ramDisk     *signer.EphemeralRAMDiskManager
	keychain    *signer.FakeKeychainCleaner
	sessions    *signer.LocalSessionStore
	engine      *signer.Engine
	clock       *fakeClock
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestHarness(t *testing.T) *testHarness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	clk := &fakeClock{now: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "hub.db"),
		CacheSizeBytes: 8 << 20,
		MmapSizeBytes:  16 << 20,
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditDir := filepath.Join(dir, "audit")
	auditLog, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	settingsReg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("settings.New: %v", err)
	}

	// Real encrypted secrets store + real tokens.Broker exercising R10 two-app isolation.
	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("rand master key: %v", err)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: secrets.NewMemoryKeychainProvider(masterKey),
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	ghClient := &recordingGitHubAppClient{}
	broker, err := tokens.New(secStore, tokens.Config{
		DevinfoRepo: "guild-devinfo",
		GitHubApps: map[tokens.GitHubAppKind]tokens.GitHubAppConfig{
			tokens.GitHubAppDevinfo: {AppID: "app_devinfo_1", InstallationID: 4242},
		},
	}, tokens.Deps{
		GitHubAppClient: ghClient,
		Audit:           tokens.AuditLogSink(auditLog),
		Now:             clk.Now,
	})
	if err != nil {
		t.Fatalf("tokens.New: %v", err)
	}
	t.Cleanup(func() { _ = broker.Close() })
	if err := broker.StoreGitHubAppKey(ctx, tokens.GitHubAppDevinfo, secrets.NewSecret("SYNTHETIC_TEST_APP_KEY_DATA")); err != nil {
		t.Fatalf("StoreGitHubAppKey: %v", err)
	}

	// Generate ephemeral synthetic age keypair dynamically (never committed).
	kp, err := signer.GenerateAgeKeyPair()
	if err != nil {
		t.Fatalf("GenerateAgeKeyPair: %v", err)
	}
	t.Cleanup(func() { kp.Identity.Zero() })

	// Encrypt dummy canary secrets into a valid SOPS/age devinfo fixture repo.
	codec := signer.NewSOPSAGECodec()
	matchPwdSOPS, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"MATCH_PASSWORD": canarySecret,
	}, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("EncryptStructuredYAML match-password: %v", err)
	}
	if _, findings := devinfo.ParseSOPSFile("apple/match-password.sops.yaml", matchPwdSOPS); len(findings) != 0 {
		t.Fatalf("encrypted match-password failed devinfo.ParseSOPSFile: %+v", findings)
	}

	ascKeySOPS, err := codec.EncryptBinary(ctx, []byte(canaryASCKeyBody), []string{kp.Recipient})
	if err != nil {
		t.Fatalf("EncryptBinary asc key: %v", err)
	}
	if _, findings := devinfo.ParseSOPSFile("apple/asc-api-keys/KEY1234567.p8.sops", ascKeySOPS); len(findings) != 0 {
		t.Fatalf("encrypted asc key failed devinfo.ParseSOPSFile: %+v", findings)
	}

	unallowlistedAPNsSOPS, err := codec.EncryptBinary(ctx, []byte(unallowlistedSecret), []string{kp.Recipient})
	if err != nil {
		t.Fatalf("EncryptBinary apns: %v", err)
	}
	androidKeystoreSOPS, err := codec.EncryptBinary(ctx, []byte("ANDROID_KEYSTORE_CANARY_888999000"), []string{kp.Recipient})
	if err != nil {
		t.Fatalf("EncryptBinary android keystore: %v", err)
	}
	androidPropsSOPS, err := codec.EncryptStructuredYAML(ctx, map[string]any{
		"store_password": "ANDROID_STORE_PASS_CANARY_777888",
		"key_alias":      "upload",
		"key_password":   "ANDROID_KEY_PASS_CANARY_777888",
	}, []string{kp.Recipient})
	if err != nil {
		t.Fatalf("EncryptStructuredYAML android props: %v", err)
	}

	fetcher := signer.NewMemoryRepoFetcher()
	fetcher.RequireToken = true
	fetcher.PutCommit(pinnedDevinfoSHA, map[string][]byte{
		"registry/team.yaml": []byte(`org_name: Demo Org
team_domain: demo.example
apple:
  teams:
    - team_id: ABCDE12345
      name: Demo Org
      account_holder: member:mem_rm
      membership_expires: "2027-06-30"
      asc_key_id: KEY1234567
contacts:
  - member: member:mem_rm
    role: release_manager
timestamp_url: https://timestamp.example.com
`),
		"registry/apps/demo.yaml": []byte(`key: demo
display_name:
  en: Demo App
  zh-Hans: 演示应用
owners:
  - member:mem_rm
apple:
  team_id: ABCDE12345
  bundle_ids:
    ios: com.demo.app
    macos: com.demo.app.mac
  match_types: [development, appstore]
  apns_key: apple/apns/APNS999999.p8.sops
android:
  application_id: com.demo.app
  upload_keystore: android/keystores/demo-upload.jks.sops
  upload_keystore_props: android/keystores/demo-upload.sops.yaml
  play_account: demo-play
windows:
  identity_name: Demo.App
  signing_cert: windows/signing/demo-codesign
  distribution: sideload
versioning:
  marketing: "1.0.0"
  build_counter: demo
environments: [dev, staging, prod]
`),
		"apple/match-password.sops.yaml":          matchPwdSOPS,
		"apple/asc-api-keys/KEY1234567.p8.sops":   ascKeySOPS,
		"apple/apns/APNS999999.p8.sops":           unallowlistedAPNsSOPS,
		"android/keystores/demo-upload.jks.sops":  androidKeystoreSOPS,
		"android/keystores/demo-upload.sops.yaml": androidPropsSOPS,
	})

	alerts := &recordingAlertRaiser{}
	hubToken := secrets.NewSecret("guildsign_bearer_test_secret_token_v1")

	hub, err := signer.NewHubService(signer.HubOptions{
		Store:           st,
		Audit:           auditLog,
		Settings:        settingsReg,
		TokenBroker:     broker,
		RegistryFetcher: fetcher,
		MasterKey:       masterKey,
		SignerdToken:    hubToken,
		Alerts:          alerts,
		Now:             clk.Now,
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}

	// Seed member, verify job, and devinfo pin in SQLite.
	seedMemberAndPin(t, st, "mem_rm", "job_verify_1", pinnedDevinfoSHA, clk.Now().UnixMilli())

	hubSrv := httptest.NewServer(hub.InternalHTTPHandler())
	t.Cleanup(hubSrv.Close)

	hubClient := signer.NewHubHTTPClient(hubSrv.URL, hubToken, hubSrv.Client())
	t.Cleanup(hubClient.Zero)

	ramDisk, err := signer.NewEphemeralRAMDiskManager(filepath.Join(dir, "ramdisks"))
	if err != nil {
		t.Fatalf("NewEphemeralRAMDiskManager: %v", err)
	}
	sessStore, err := signer.NewLocalSessionStore(filepath.Join(dir, "state"))
	if err != nil {
		t.Fatalf("NewLocalSessionStore: %v", err)
	}
	kc := &signer.FakeKeychainCleaner{}
	ageProv := signer.NewMemoryAgeIdentityProvider(kp.Identity)
	t.Cleanup(ageProv.Zero)

	eng, err := signer.NewEngine(signer.EngineDeps{
		Hub:             hubClient,
		Fetcher:         fetcher,
		Identity:        ageProv,
		Decryptor:       codec,
		RAMDisk:         ramDisk,
		Keychain:        kc,
		Sessions:        sessStore,
		TicketPublicKey: hub.TicketPublicKey(),
		Now:             clk.Now,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	return &testHarness{
		t:           t,
		dir:         dir,
		st:          st,
		auditLog:    auditLog,
		auditDir:    auditDir,
		settingsReg: settingsReg,
		tokenBroker: broker,
		ghClient:    ghClient,
		alerts:      alerts,
		fetcher:     fetcher,
		hub:         hub,
		hubServer:   hubSrv,
		hubToken:    hubToken,
		ageRecip:    kp.Recipient,
		ageIdentity: ageProv,
		ramDisk:     ramDisk,
		keychain:    kc,
		sessions:    sessStore,
		engine:      eng,
		clock:       clk,
	}
}

func seedMemberAndPin(t *testing.T, st *store.Store, memberID, verifyJobID, commitSHA string, nowMs int64) {
	t.Helper()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		if _, err := w.ExecContext(context.Background(),
			`INSERT OR IGNORE INTO member (id, feishu_open_id, name, status, language)
			 VALUES (?, ?, ?, 'active', 'en')`,
			memberID, "ou_"+memberID, "Release Manager",
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(),
			`INSERT OR IGNORE INTO build_job (id, kind, initiator_id, priority, state, enqueued_at, cmd, timeout_s)
			 VALUES (?, 'devinfo_verify', ?, 'normal', 'Succeeded', ?, 'devinfo verify', 600)`,
			verifyJobID, memberID, nowMs,
		); err != nil {
			return err
		}
		if _, err := w.ExecContext(context.Background(),
			`INSERT OR REPLACE INTO devinfo_pins (team_id, commit_sha, pinned_by, pinned_at, verify_job_id)
			 VALUES ('default', ?, ?, ?, ?)`,
			commitSHA, memberID, nowMs, verifyJobID,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seedMemberAndPin: %v", err)
	}
}

func seedBuildJob(t *testing.T, st *store.Store, id, kind, state, route, nodeID string, needsSigning int, signingJSON string) {
	t.Helper()
	nowMs := time.Now().UTC().UnixMilli()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO build_job (
				id, kind, project_id, initiator_id, priority, state, enqueued_at, cmd,
				src_commit, timeout_s, route, node_id, needs_signing, signing
			) VALUES (?, ?, 'proj_demo', 'mem_rm', 'normal', ?, ?, 'xcodebuild archive', 'deadbeef1234', 1800, ?, ?, ?, ?)`,
			id, kind, state, nowMs, route, nullStr(nodeID), needsSigning, nullStr(signingJSON),
		)
		return err
	})
	if err != nil {
		t.Fatalf("seedBuildJob %s: %v", id, err)
	}
}

func seedBuildNode(t *testing.T, st *store.Store, nodeID, name, state string, trusted int) {
	t.Helper()
	nowMs := time.Now().UTC().UnixMilli()
	err := st.Tx(context.Background(), func(w *store.Writer) error {
		_, err := w.ExecContext(context.Background(),
			`INSERT INTO build_nodes (id, name, owner_member_id, os, capabilities_json, trusted_signing, state, created_at)
			 VALUES (?, ?, 'mem_rm', 'macos', '["xcode"]', ?, ?, ?)`,
			nodeID, name, trusted, state, nowMs,
		)
		return err
	})
	if err != nil {
		t.Fatalf("seedBuildNode %s: %v", nodeID, err)
	}
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// TestWP031_Acceptance_DummySecret_PrepareRedactAuditCleanup proves the WP-031 E2E acceptance criteria:
//  1. Encrypt dummy canary secrets into a devinfo fixture repo and pin its commit.
//  2. `prepare --job job_01 --app demo --kind release` fetches the pinned commit using a narrowed
//     `guildhall-devinfo` `contents: read` token (R10), decrypts ONLY allowlisted files into the
//     ephemeral mode-0700 RAM disk (mode-0600 files), never decrypts un-allowlisted files.
//  3. Redactor receives exact `(sha256, byte_length, rk64)` fingerprints (ZERO plaintext) over the
//     job's private mode-0600 Unix domain socket and scrubs the canary (raw, base64, hex, split across
//     chunk boundaries) from `logs/` so grepping `logs/` finds 0 occurrences of the canary.
//  4. `signing.decrypt` hash-chained audit record + `signing_events` row list file paths ONLY and
//     contain 0 canary bytes anywhere in SQLite or JSONL audit segments.
//  5. `cleanup --job job_01` detaches the RAM disk completely (`ListMounted` empty), deletes temp
//     keychain, sets `signing_session.state == "cleaned"`, and appends `signing.cleanup` audit.
func TestWP031_Acceptance_DummySecret_PrepareRedactAuditCleanup(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	// Seed an active running release job in the hub slot.
	seedBuildJob(t, h.st, "job_01", "release", "Running", "hub", "", 1, `{"app_key":"demo","platform":"apple","method":"app-store"}`)

	// Issue a single-use Ed25519 signing ticket.
	spec, err := h.hub.GetSigningJobSpec(ctx, "job_01")
	if err != nil {
		t.Fatalf("GetSigningJobSpec: %v", err)
	}
	issued, err := h.hub.IssueTicket(ctx, signer.IssueTicketInput{
		JobID:         "job_01",
		AppKey:        "demo",
		Kind:          "release",
		Platform:      "apple",
		Files:         spec.Files,
		DevinfoCommit: spec.DevinfoCommit,
		InitiatorID:   "mem_rm",
	})
	if err != nil {
		t.Fatalf("IssueTicket: %v", err)
	}

	// Start private mode-0600 Unix domain socket for build log redactor.
	redactorSock := shortTempSocketPath(t, "red-job01.sock")
	scrubber := signer.NewLogScrubber()
	redactorSrv, err := signer.ListenRedactorSocket(redactorSock, scrubber)
	if err != nil {
		t.Fatalf("ListenRedactorSocket: %v", err)
	}
	t.Cleanup(func() { _ = redactorSrv.Close() })

	// Assert redactor socket permissions are strictly 0600.
	sockInfo, err := os.Lstat(redactorSock)
	if err != nil {
		t.Fatalf("stat redactor socket: %v", err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("redactor socket mode = %04o, want 0600", sockInfo.Mode().Perm())
	}

	// Execute `prepare --job job_01 --app demo --kind release`.
	prepRes, err := h.engine.Prepare(ctx, signer.PrepareRequest{
		JobID:              "job_01",
		AppKey:             "demo",
		Kind:               "release",
		Platform:           "apple",
		Ticket:             issued.Token,
		RedactorSocketPath: redactorSock,
	})
	if err != nil {
		t.Fatalf("Engine.Prepare: %v", err)
	}

	// Verify R10 token broker minted ONLY `guildhall-devinfo` with `contents: read`.
	if len(h.ghClient.calls) == 0 {
		t.Fatalf("expected at least one GitHub App installation token mint")
	}
	for _, call := range h.ghClient.calls {
		if call.App != tokens.GitHubAppDevinfo {
			t.Fatalf("minted token for wrong GitHub App %q, want %q", call.App, tokens.GitHubAppDevinfo)
		}
		if call.Repository != "guild-devinfo" {
			t.Fatalf("minted token for wrong repo %q, want guild-devinfo", call.Repository)
		}
		if len(call.Permissions) != 1 || call.Permissions["contents"] != "read" {
			t.Fatalf("minted token permissions = %+v, want {contents: read} ONLY", call.Permissions)
		}
	}

	// Verify ONLY exact allowlisted files exist inside the RAM disk (mode 0600).
	wantFiles := []string{
		"apple/asc-api-keys/KEY1234567.p8.sops",
		"apple/match-password.sops.yaml",
	}
	if strings.Join(prepRes.Files, ",") != strings.Join(wantFiles, ",") {
		t.Fatalf("prepared files = %v, want %v", prepRes.Files, wantFiles)
	}
	if !prepRes.RedactorDelivered || prepRes.FingerprintCount == 0 {
		t.Fatalf("expected redactor fingerprints delivered, got delivered=%v count=%d", prepRes.RedactorDelivered, prepRes.FingerprintCount)
	}
	if scrubber.FingerprintCount("job_01") == 0 {
		t.Fatalf("log scrubber received 0 fingerprints over private socket")
	}

	// Inspect RAM disk contents and permissions.
	mpInfo, err := os.Stat(prepRes.MountPoint)
	if err != nil {
		t.Fatalf("stat RAM disk mountpoint: %v", err)
	}
	if mpInfo.Mode().Perm() != 0o700 {
		t.Fatalf("RAM disk mountpoint mode = %04o, want 0700", mpInfo.Mode().Perm())
	}
	decMatch, err := os.ReadFile(filepath.Join(prepRes.MountPoint, "apple/match-password.sops.yaml"))
	if err != nil {
		t.Fatalf("read decrypted match-password from RAM disk: %v", err)
	}
	if !bytes.Contains(decMatch, []byte(canarySecret)) {
		t.Fatalf("decrypted match-password in RAM disk missing expected secret")
	}
	fileInfo, _ := os.Stat(filepath.Join(prepRes.MountPoint, "apple/match-password.sops.yaml"))
	if fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("decrypted secret file mode = %04o, want 0600", fileInfo.Mode().Perm())
	}

	// Un-allowlisted files MUST NOT be decrypted into the RAM disk!
	for _, forbidden := range []string{
		"apple/apns/APNS999999.p8.sops",
		"android/keystores/demo-upload.jks.sops",
		"android/keystores/demo-upload.sops.yaml",
	} {
		if _, err := os.Stat(filepath.Join(prepRes.MountPoint, filepath.FromSlash(forbidden))); !os.IsNotExist(err) {
			t.Fatalf("forbidden un-allowlisted file %q exists in RAM disk!", forbidden)
		}
	}

	// Verify signing_session state is `ready`.
	sess, err := h.hub.GetSession(ctx, "job_01")
	if err != nil {
		t.Fatalf("GetSession(job_01): %v", err)
	}
	if sess.State != signer.SessionStateReady {
		t.Fatalf("signing_session state = %q, want %q", sess.State, signer.SessionStateReady)
	}

	// Simulate build logs written to `logs/job_01.log` through ScrubWriter with raw, base64, hex,
	// and chunk-boundary-split copies of BOTH canary secrets.
	logsDir := filepath.Join(h.dir, "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	logPath := filepath.Join(logsDir, "job_01.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("create log file: %v", err)
	}
	sw := signer.NewScrubWriter(logFile, scrubber, "job_01")

	canaryB64 := base64.StdEncoding.EncodeToString([]byte(canarySecret))
	canaryHex := hex.EncodeToString([]byte(canarySecret))
	splitIdx := len(canarySecret) / 2

	chunks := []string{
		"step 1: xcodebuild archive starting for demo\n",
		"leaked raw: " + canarySecret + "\n",
		"leaked b64: " + canaryB64 + "\n",
		"leaked hex: " + canaryHex + "\n",
		"leaked asc: " + canaryASCKeyBody + "\n",
		"split boundary: " + canarySecret[:splitIdx],
		canarySecret[splitIdx:] + " end-split\n",
		"step 2: archive succeeded cleanly\n",
	}
	for _, ch := range chunks {
		if _, err := sw.Write([]byte(ch)); err != nil {
			t.Fatalf("ScrubWriter.Write: %v", err)
		}
	}
	if err := sw.Flush(); err != nil {
		t.Fatalf("ScrubWriter.Flush: %v", err)
	}
	_ = logFile.Close()

	// Grep `logs/` directory: 0 occurrences of any canary secret or its encodings!
	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	for name, needle := range map[string]string{
		"raw canary":    canarySecret,
		"base64 canary": canaryB64,
		"hex canary":    canaryHex,
		"asc canary":    canaryASCKeyBody,
		"unallowlisted": unallowlistedSecret,
	} {
		if bytes.Contains(logBytes, []byte(needle)) {
			t.Fatalf("LEAK: %s appeared in build log %s!\nlog:\n%s", name, logPath, string(logBytes))
		}
	}
	if !bytes.Contains(logBytes, []byte("step 2: archive succeeded cleanly")) {
		t.Fatalf("normal build log line was corrupted:\n%s", string(logBytes))
	}
	if !bytes.Contains(logBytes, []byte("[redacted:apple/match-password.sops.yaml]")) {
		t.Fatalf("expected redaction marker in build log:\n%s", string(logBytes))
	}

	// Verify PrepareResult JSON contains zero canary bytes.
	prepJSON, _ := json.Marshal(prepRes)
	if bytes.Contains(prepJSON, []byte(canarySecret)) || bytes.Contains(prepJSON, []byte(canaryASCKeyBody)) {
		t.Fatalf("LEAK: canary secret appeared in PrepareResult JSON")
	}

	// Verify signing.decrypt audit row + signing_events list file paths ONLY and zero secret bytes.
	events, err := h.hub.ListSigningEvents(ctx, 10)
	if err != nil {
		t.Fatalf("ListSigningEvents: %v", err)
	}
	if len(events) != 1 || events[0].JobID != "job_01" || events[0].Result != "ok" {
		t.Fatalf("unexpected signing_events: %+v", events)
	}
	if strings.Join(events[0].Files, ",") != strings.Join(wantFiles, ",") {
		t.Fatalf("signing_events.files = %v, want %v", events[0].Files, wantFiles)
	}

	// Execute `cleanup --job job_01`.
	cleanRes, err := h.engine.Cleanup(ctx, signer.CleanupRequest{
		JobID:              "job_01",
		RedactorSocketPath: redactorSock,
	})
	if err != nil {
		t.Fatalf("Engine.Cleanup: %v", err)
	}
	if cleanRes.State != signer.SessionStateCleaned || !cleanRes.RAMDiskDetached || !cleanRes.KeychainDeleted {
		t.Fatalf("unexpected CleanupResult: %+v", cleanRes)
	}

	// RAM disk must be completely detached/absent.
	mounted, err := h.ramDisk.ListMounted(ctx)
	if err != nil {
		t.Fatalf("ListMounted: %v", err)
	}
	if len(mounted) != 0 {
		t.Fatalf("expected 0 mounted RAM disks after cleanup, got %+v", mounted)
	}
	if _, err := os.Stat(prepRes.MountPoint); !os.IsNotExist(err) {
		t.Fatalf("RAM disk mount directory still exists after cleanup: %s", prepRes.MountPoint)
	}

	// Redactor fingerprints cleared on cleanup.
	if scrubber.FingerprintCount("job_01") != 0 {
		t.Fatalf("expected 0 fingerprints in scrubber after cleanup, got %d", scrubber.FingerprintCount("job_01"))
	}

	// signing_session state must be `cleaned` with closed_at set.
	sess, err = h.hub.GetSession(ctx, "job_01")
	if err != nil {
		t.Fatalf("GetSession after cleanup: %v", err)
	}
	if sess.State != signer.SessionStateCleaned || sess.ClosedAt == nil {
		t.Fatalf("signing_session after cleanup = %+v, want cleaned + closed_at", sess)
	}

	// Cleanup must be idempotent.
	if _, err := h.engine.Cleanup(ctx, signer.CleanupRequest{JobID: "job_01"}); err != nil {
		t.Fatalf("second idempotent Cleanup failed: %v", err)
	}

	// Verify audit hash chain integrity AND zero canary bytes in SQLite audit & JSONL segment files!
	if err := h.auditLog.Sync(); err != nil {
		t.Fatalf("auditLog.Sync: %v", err)
	}
	verifyRes, err := audit.VerifyFull(ctx, h.st, audit.VerifyOptions{AuditDir: h.auditDir})
	if err != nil {
		t.Fatalf("auditLog.VerifyFull error: %v", err)
	}
	if !verifyRes.OK {
		t.Fatalf("audit hash chain invalid: %+v", verifyRes)
	}

	var decryptAuditCount, cleanupAuditCount int
	err = h.st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT action, details FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var action, details string
			if err := rows.Scan(&action, &details); err != nil {
				return err
			}
			if strings.Contains(details, canarySecret) || strings.Contains(details, canaryASCKeyBody) {
				t.Fatalf("LEAK: canary secret appeared in audit row action=%s details=%s", action, details)
			}
			switch action {
			case signer.AuditActionDecrypt:
				decryptAuditCount++
				var dm map[string]any
				if err := json.Unmarshal([]byte(details), &dm); err != nil {
					t.Fatalf("unmarshal signing.decrypt details: %v", err)
				}
				rawFiles, _ := dm["files"].([]any)
				if len(rawFiles) != len(wantFiles) {
					t.Fatalf("signing.decrypt audit files = %v, want %v", rawFiles, wantFiles)
				}
			case signer.AuditActionCleanup:
				cleanupAuditCount++
			}
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("inspect audit table: %v", err)
	}
	if decryptAuditCount != 1 {
		t.Fatalf("signing.decrypt audit rows = %d, want 1", decryptAuditCount)
	}
	if cleanupAuditCount < 1 {
		t.Fatalf("signing.cleanup audit rows = %d, want >= 1", cleanupAuditCount)
	}

	// Walk audit JSONL segment files and state dir: ZERO canary bytes anywhere on regular disk!
	assertDirContainsNoNeedle(t, h.auditDir, canarySecret)
	assertDirContainsNoNeedle(t, h.auditDir, canaryASCKeyBody)
	assertDirContainsNoNeedle(t, filepath.Join(h.dir, "state"), canarySecret)
	assertDirContainsNoNeedle(t, filepath.Join(h.dir, "state"), canaryASCKeyBody)
}

// TestWP031_Acceptance_CleanupAllInterrupted_AndAlertOnFailure proves crash recovery:
//  1. 2 interrupted signing sessions (`open`, `ready`) + 1 orphaned RAM disk mount + stale keychain.
//  2. `cleanup --all-interrupted` detaches all mounts, cleans all sessions, leaves zero leaks.
//  3. Simulated detach error marks `cleanup_incomplete` and fires `signing_cleanup_failed` alert.
func TestWP031_Acceptance_CleanupAllInterrupted_AndAlertOnFailure(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	// Plant 2 interrupted sessions in SQLite + local session files + RAM disks.
	for i, tc := range []struct {
		jobID string
		state string
	}{
		{"job_crash_1", signer.SessionStateOpen},
		{"job_crash_2", signer.SessionStateReady},
	} {
		if _, err := h.hub.OpenSession(ctx, tc.jobID, ""); err != nil {
			t.Fatalf("OpenSession(%s): %v", tc.jobID, err)
		}
		if tc.state == signer.SessionStateReady {
			if err := h.hub.MarkSessionReady(ctx, tc.jobID); err != nil {
				t.Fatalf("MarkSessionReady(%s): %v", tc.jobID, err)
			}
		}
		disk, err := h.ramDisk.Create(ctx, tc.jobID, signer.DefaultRAMDiskSectors)
		if err != nil {
			t.Fatalf("Create RAM disk %s: %v", tc.jobID, err)
		}
		// Write dummy file inside RAM disk to verify wipe.
		if err := os.WriteFile(filepath.Join(disk.MountPoint, "secret.bin"), []byte("LEFT_AFTER_CRASH_SECRET"), 0o600); err != nil {
			t.Fatalf("write crash dummy: %v", err)
		}
		if err := h.sessions.Save(signer.LocalSessionRecord{
			JobID:        tc.jobID,
			AppKey:       "demo",
			Kind:         "release",
			RAMDevice:    disk.Device,
			VolumeName:   disk.VolumeName,
			MountPoint:   disk.MountPoint,
			ProfileUUIDs: []string{fmt.Sprintf("uuid-profile-%d", i+1)},
			OpenedAt:     h.clock.Now().UnixMilli(),
		}); err != nil {
			t.Fatalf("Save local session %s: %v", tc.jobID, err)
		}
	}

	// Plant a 3rd orphaned RAM disk with NO database session row + a stale temp keychain.
	orphanDisk, err := h.ramDisk.PlantOrphan(ctx, "job_orphan_3")
	if err != nil {
		t.Fatalf("PlantOrphan: %v", err)
	}
	h.keychain.StaleKeychains = append(h.keychain.StaleKeychains, "guild-job-job_stale_kc.keychain-db")

	// Verify 3 mounts exist prior to recovery.
	beforeMounts, _ := h.ramDisk.ListMounted(ctx)
	if len(beforeMounts) != 3 {
		t.Fatalf("expected 3 mounts before recovery, got %d", len(beforeMounts))
	}

	recRes, err := h.engine.CleanupAllInterrupted(ctx)
	if err != nil {
		t.Fatalf("CleanupAllInterrupted failed: %v", err)
	}
	if !recRes.AllClean || recRes.IncompleteCount != 0 {
		t.Fatalf("expected AllClean recovery, got %+v", recRes)
	}
	if len(recRes.CleanedJobs) != 3 {
		t.Fatalf("expected 3 cleaned jobs (2 sessions + 1 orphan), got %d (%+v)", len(recRes.CleanedJobs), recRes.CleanedJobs)
	}

	// Zero mounted RAM disks, zero interrupted sessions, zero local session files, zero stale keychains.
	afterMounts, _ := h.ramDisk.ListMounted(ctx)
	if len(afterMounts) != 0 {
		t.Fatalf("expected 0 mounts after recovery, got %+v", afterMounts)
	}
	if _, err := os.Stat(orphanDisk.MountPoint); !os.IsNotExist(err) {
		t.Fatalf("orphan mount directory still exists: %s", orphanDisk.MountPoint)
	}
	remainingSessions, err := h.hub.ListInterruptedSessions(ctx)
	if err != nil {
		t.Fatalf("ListInterruptedSessions: %v", err)
	}
	if len(remainingSessions) != 0 {
		t.Fatalf("expected 0 interrupted DB sessions, got %+v", remainingSessions)
	}
	localRem, _ := h.sessions.ListAll()
	if len(localRem) != 0 {
		t.Fatalf("expected 0 local session files, got %+v", localRem)
	}
	staleRem, _ := h.keychain.ListStaleKeychains(ctx)
	if len(staleRem) != 0 {
		t.Fatalf("expected 0 stale keychains, got %+v", staleRem)
	}

	// --- Simulated detach failure: marks `cleanup_incomplete` and fires `signing_cleanup_failed` alert ---
	if _, err := h.hub.OpenSession(ctx, "job_stuck_4", ""); err != nil {
		t.Fatalf("OpenSession(job_stuck_4): %v", err)
	}
	if _, err := h.ramDisk.Create(ctx, "job_stuck_4", signer.DefaultRAMDiskSectors); err != nil {
		t.Fatalf("Create RAM disk job_stuck_4: %v", err)
	}
	h.ramDisk.SetDetachError("job_stuck_4", errors.New("resource busy: device locked"))

	failRec, err := h.engine.CleanupAllInterrupted(ctx)
	if !errors.Is(err, signer.ErrSignerCleanupFailed) {
		t.Fatalf("expected ErrSignerCleanupFailed on detach failure, got err=%v res=%+v", err, failRec)
	}
	if failRec.AllClean || failRec.IncompleteCount != 1 {
		t.Fatalf("expected IncompleteCount=1, got %+v", failRec)
	}

	stuckSess, err := h.hub.GetSession(ctx, "job_stuck_4")
	if err != nil {
		t.Fatalf("GetSession(job_stuck_4): %v", err)
	}
	if stuckSess.State != signer.SessionStateCleanupIncomplete {
		t.Fatalf("job_stuck_4 state = %q, want %q", stuckSess.State, signer.SessionStateCleanupIncomplete)
	}

	// Verify signing_cleanup_failed critical alert fired!
	foundAlert := false
	for _, a := range h.alerts.list() {
		if a.Kind == signer.AlertKindCleanupFailed && a.SubjectRef == "job_stuck_4" && a.Severity == "critical" {
			foundAlert = true
			break
		}
	}
	if !foundAlert {
		t.Fatalf("expected critical signing_cleanup_failed alert for job_stuck_4, got %+v", h.alerts.list())
	}

	// Clear simulated error and re-run recovery: stuck session now transitions cleanly to `cleaned`.
	h.ramDisk.SetDetachError("job_stuck_4", nil)
	if retryRes, err := h.engine.CleanupAllInterrupted(ctx); err != nil || !retryRes.AllClean {
		t.Fatalf("retry CleanupAllInterrupted failed: err=%v res=%+v", err, retryRes)
	}
	stuckSess, _ = h.hub.GetSession(ctx, "job_stuck_4")
	if stuckSess.State != signer.SessionStateCleaned {
		t.Fatalf("job_stuck_4 state after retry = %q, want cleaned", stuckSess.State)
	}
}

// TestWP031_SecurityAndIsolation covers ticket expiry/reuse/forgery, InternalSignerService
// bearer auth and active-job/node gating, un-allowlisted paths, and redactor socket mode checks.
func TestWP031_SecurityAndIsolation(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	// --- 1. Ticket security: expired, reused, forged, job-mismatch ---
	seedBuildJob(t, h.st, "job_sec_1", "release", "Running", "hub", "", 1, `{"app_key":"demo","platform":"apple"}`)

	// Valid ticket -> first redeem succeeds, second redeem (reuse) MUST fail + alert.
	t1, err := h.hub.IssueTicket(ctx, signer.IssueTicketInput{
		JobID:         "job_sec_1",
		AppKey:        "demo",
		Kind:          "release",
		Platform:      "apple",
		Files:         []string{"apple/match-password.sops.yaml"},
		DevinfoCommit: pinnedDevinfoSHA,
		TTL:           5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("IssueTicket t1: %v", err)
	}
	if _, err := h.hub.RedeemTicket(ctx, t1.Token, "job_sec_1"); err != nil {
		t.Fatalf("first RedeemTicket failed: %v", err)
	}
	if _, err := h.hub.RedeemTicket(ctx, t1.Token, "job_sec_1"); !errors.Is(err, signer.ErrSigningTicketInvalid) {
		t.Fatalf("reused ticket error = %v, want ErrSigningTicketInvalid", err)
	}

	// Expired ticket MUST fail.
	tExp, err := h.hub.IssueTicket(ctx, signer.IssueTicketInput{
		JobID:         "job_sec_1",
		AppKey:        "demo",
		Kind:          "release",
		Files:         []string{"apple/match-password.sops.yaml"},
		DevinfoCommit: pinnedDevinfoSHA,
		TTL:           1 * time.Minute,
	})
	if err != nil {
		t.Fatalf("IssueTicket tExp: %v", err)
	}
	h.clock.Advance(2 * time.Minute)
	if _, err := h.hub.RedeemTicket(ctx, tExp.Token, "job_sec_1"); !errors.Is(err, signer.ErrSigningTicketInvalid) {
		t.Fatalf("expired ticket error = %v, want ErrSigningTicketInvalid", err)
	}

	// Forged ticket (signed with wrong Ed25519 key) MUST fail.
	_, roguePriv, _ := signer.GenerateTicketKeypair()
	forgedTok, err := signer.SignTicketToken(signer.TicketClaims{
		ID:            signer.NewTicketID(h.clock.Now()),
		JobID:         "job_sec_1",
		AppKey:        "demo",
		Kind:          "release",
		DevinfoCommit: pinnedDevinfoSHA,
		IssuedAt:      h.clock.Now().UnixMilli(),
		ExpiresAt:     h.clock.Now().Add(5 * time.Minute).UnixMilli(),
	}, roguePriv)
	if err != nil {
		t.Fatalf("SignTicketToken forged: %v", err)
	}
	if _, err := h.hub.RedeemTicket(ctx, forgedTok, "job_sec_1"); !errors.Is(err, signer.ErrSigningTicketInvalid) {
		t.Fatalf("forged ticket error = %v, want ErrSigningTicketInvalid", err)
	}

	// Job mismatch MUST fail.
	tMismatch, err := h.hub.IssueTicket(ctx, signer.IssueTicketInput{
		JobID:         "job_sec_1",
		AppKey:        "demo",
		Kind:          "release",
		Files:         []string{"apple/match-password.sops.yaml"},
		DevinfoCommit: pinnedDevinfoSHA,
	})
	if err != nil {
		t.Fatalf("IssueTicket tMismatch: %v", err)
	}
	if _, err := h.hub.RedeemTicket(ctx, tMismatch.Token, "job_other_99"); !errors.Is(err, signer.ErrSigningTicketInvalid) {
		t.Fatalf("job-mismatch ticket error = %v, want ErrSigningTicketInvalid", err)
	}

	// --- 2. InternalSignerService.GetSigningJob bearer auth + job/node gating ---
	unauthedClient := guildhallv1connect.NewInternalSignerServiceClient(
		connect.NewClient(connecthttp.NewTransport(h.hubServer.Client(), h.hubServer.URL)),
	)
	if _, err := unauthedClient.GetSigningJob(ctx, &v1.GetSigningJobRequest{JobId: "job_sec_1"}); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated GetSigningJob code = %v, want unauthenticated", connect.CodeOf(err))
	}

	// Wrong bearer token refused.
	wrongTokClient := signer.NewHubHTTPClient(h.hubServer.URL, secrets.NewSecret("wrong_bearer_token"), h.hubServer.Client())
	defer wrongTokClient.Zero()
	if _, err := wrongTokClient.GetSigningJobSpec(ctx, "job_sec_1"); !errors.Is(err, signer.ErrUnauthenticated) {
		t.Fatalf("wrong bearer token error = %v, want ErrUnauthenticated", err)
	}

	// Non-signing job refused (`compile`, and `package` without `needs_signing`).
	seedBuildJob(t, h.st, "job_compile", "compile", "Running", "hub", "", 0, "")
	if _, err := h.hub.GetSigningJobSpec(ctx, "job_compile"); !errors.Is(err, signer.ErrSigningNotAllowed) {
		t.Fatalf("compile job error = %v, want ErrSigningNotAllowed", err)
	}
	seedBuildJob(t, h.st, "job_pkg_unsigned", "package", "Running", "hub", "", 0, `{"app_key":"demo","platform":"apple"}`)
	if _, err := h.hub.GetSigningJobSpec(ctx, "job_pkg_unsigned"); !errors.Is(err, signer.ErrSigningNotAllowed) {
		t.Fatalf("unsigned package job error = %v, want ErrSigningNotAllowed", err)
	}

	// Inactive signing job (`Queued`, `Held`, `Succeeded`) refused.
	for _, stName := range []string{"Queued", "Held", "Succeeded", "Interrupted"} {
		jid := "job_state_" + strings.ToLower(stName)
		seedBuildJob(t, h.st, jid, "release", stName, "hub", "", 1, `{"app_key":"demo","platform":"apple"}`)
		if _, err := h.hub.GetSigningJobSpec(ctx, jid); !errors.Is(err, signer.ErrSigningNotAllowed) {
			t.Fatalf("inactive job state=%s error = %v, want ErrSigningNotAllowed", stName, err)
		}
	}

	// Cloud runner route refused.
	seedBuildJob(t, h.st, "job_cloud", "release", "Running", "cloud:gh_1", "", 1, `{"app_key":"demo","platform":"apple"}`)
	if _, err := h.hub.GetSigningJobSpec(ctx, "job_cloud"); !errors.Is(err, signer.ErrSigningNotAllowedHere) {
		t.Fatalf("cloud signing job error = %v, want ErrSigningNotAllowedHere", err)
	}

	// Untrusted node refused; trusted online node allowed for `release` but refused for `upload` (R9).
	seedBuildNode(t, h.st, "nod_untrusted", "mac-untrusted", "online", 0)
	seedBuildNode(t, h.st, "nod_trusted", "mac-trusted", "online", 1)
	seedBuildNode(t, h.st, "nod_offline", "mac-offline", "offline", 1)

	seedBuildJob(t, h.st, "job_nod_untrusted", "release", "Running", "node:nod_untrusted", "nod_untrusted", 1, `{"app_key":"demo","platform":"apple"}`)
	if _, err := h.hub.GetSigningJobSpec(ctx, "job_nod_untrusted"); !errors.Is(err, signer.ErrSigningNodeNotTrusted) {
		t.Fatalf("untrusted node error = %v, want ErrSigningNodeNotTrusted", err)
	}
	seedBuildJob(t, h.st, "job_nod_offline", "release", "Running", "node:nod_offline", "nod_offline", 1, `{"app_key":"demo","platform":"apple"}`)
	if _, err := h.hub.GetSigningJobSpec(ctx, "job_nod_offline"); !errors.Is(err, signer.ErrSigningNodeNotTrusted) {
		t.Fatalf("offline trusted node error = %v, want ErrSigningNodeNotTrusted", err)
	}
	seedBuildJob(t, h.st, "job_nod_upload", "upload", "Running", "node:nod_trusted", "nod_trusted", 1, `{"app_key":"demo","platform":"apple"}`)
	if _, err := h.hub.GetSigningJobSpec(ctx, "job_nod_upload"); !errors.Is(err, signer.ErrSigningNotAllowedHere) {
		t.Fatalf("upload on node error = %v, want ErrSigningNotAllowedHere (R9)", err)
	}
	seedBuildJob(t, h.st, "job_nod_ok", "release", "Running", "node:nod_trusted", "nod_trusted", 1, `{"app_key":"demo","platform":"apple"}`)
	nodSpec, err := h.hub.GetSigningJobSpec(ctx, "job_nod_ok")
	if err != nil {
		t.Fatalf("trusted node release job failed: %v", err)
	}
	if nodSpec.NodeID != "nod_trusted" || nodSpec.DevinfoCommit != pinnedDevinfoSHA {
		t.Fatalf("unexpected trusted node spec: %+v", nodSpec)
	}

	// --- 3. Un-allowlisted file path & path traversal refused ---
	if _, err := h.engine.Prepare(ctx, signer.PrepareRequest{
		JobID:          "job_sec_1",
		AppKey:         "demo",
		Kind:           "release",
		Platform:       "apple",
		RequestedFiles: []string{"apple/apns/APNS999999.p8.sops"},
	}); !errors.Is(err, signer.ErrDevinfoPathNotAllowed) {
		t.Fatalf("un-allowlisted file error = %v, want ErrDevinfoPathNotAllowed", err)
	}
	for _, bad := range []string{
		"../keys/recipients.yaml",
		"apple/../../etc/passwd.sops",
		"/etc/passwd.sops",
		"registry/apps/demo.yaml",
		"apple/plain-unencrypted.p8",
	} {
		if err := signer.ValidateDevinfoPath(bad); !errors.Is(err, signer.ErrDevinfoPathNotAllowed) {
			t.Fatalf("ValidateDevinfoPath(%q) = %v, want ErrDevinfoPathNotAllowed", bad, err)
		}
	}

	// --- 4. Insecure redactor socket permissions (0644) refused ---
	badSock := shortTempSocketPath(t, "bad-red.sock")
	srvBad, err := signer.ListenRedactorSocket(badSock, signer.NewLogScrubber())
	if err != nil {
		t.Fatalf("ListenRedactorSocket bad: %v", err)
	}
	defer func() { _ = srvBad.Close() }()
	if err := os.Chmod(badSock, 0o644); err != nil {
		t.Fatalf("chmod 0644: %v", err)
	}
	if err := signer.SendRedactorFingerprints(ctx, badSock, "job_sec_1", 12345, nil); err == nil {
		t.Fatalf("expected SendRedactorFingerprints to refuse mode-0644 socket")
	}

	// --- 5. Locked hub age identity fails cleanly with rollback and zero leftover mounts ---
	h.ageIdentity.SetLocked(true)
	if _, err := h.engine.Prepare(ctx, signer.PrepareRequest{
		JobID:    "job_sec_1",
		AppKey:   "demo",
		Kind:     "release",
		Platform: "apple",
	}); !errors.Is(err, signer.ErrSignerKeyUnavailable) {
		t.Fatalf("locked keychain error = %v, want ErrSignerKeyUnavailable", err)
	}
	mounts, _ := h.ramDisk.ListMounted(ctx)
	if len(mounts) != 0 {
		t.Fatalf("failed prepare leaked mounted RAM disks: %+v", mounts)
	}
	h.ageIdentity.SetLocked(false)

	// --- 6. DecryptedSecret formatting/logging NEVER leaks raw secret bytes ---
	ds := &signer.DecryptedSecret{
		Path:      "apple/match-password.sops.yaml",
		Plaintext: []byte(canarySecret),
		Values:    [][]byte{[]byte(canarySecret)},
	}
	formatted := fmt.Sprintf("%s %v %#v", ds, ds, ds)
	if strings.Contains(formatted, canarySecret) {
		t.Fatalf("LEAK: DecryptedSecret formatting exposed plaintext: %s", formatted)
	}
	jBytes, _ := json.Marshal(ds)
	if bytes.Contains(jBytes, []byte(canarySecret)) {
		t.Fatalf("LEAK: DecryptedSecret JSON exposed plaintext: %s", string(jBytes))
	}
	ds.Zero()

	// --- 7. NextBuildNumber monotonicity ---
	n1, err := h.hub.NextBuildNumber(ctx, "demo", "job_sec_1")
	if err != nil || n1 != 1 {
		t.Fatalf("NextBuildNumber #1 = %d, err=%v", n1, err)
	}
	n2, err := h.hub.NextBuildNumber(ctx, "demo", "job_sec_1")
	if err != nil || n2 != 2 {
		t.Fatalf("NextBuildNumber #2 = %d, err=%v", n2, err)
	}
}

// TestWP031_SignerdUnixSocket_RoundTripAndStartupRecover verifies `signerd` (`guild-signer serve`)
// Unix domain socket server, peer UID enforcement, startup crash recovery, and client prepare/cleanup.
func TestWP031_SignerdUnixSocket_RoundTripAndStartupRecover(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t)

	// Plant an interrupted session before starting signerd to prove startup auto-recovery!
	if _, err := h.hub.OpenSession(ctx, "job_pre_boot", ""); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	if _, err := h.ramDisk.Create(ctx, "job_pre_boot", signer.DefaultRAMDiskSectors); err != nil {
		t.Fatalf("Create pre-boot RAM disk: %v", err)
	}

	myUID := uint32(os.Getuid())
	sockPath := shortTempSocketPath(t, "signerd.sock")
	srv, err := signer.StartSignerd(ctx, signer.SignerdOptions{
		SocketPath:     sockPath,
		SocketMode:     0o600,
		AllowedPeerUID: &myUID,
		Engine:         h.engine,
	})
	if err != nil {
		t.Fatalf("StartSignerd: %v", err)
	}
	defer func() { _ = srv.Close(ctx) }()

	// Verify startup recovery cleaned job_pre_boot automatically!
	if srv.StartupRecovery() == nil || !srv.StartupRecovery().AllClean {
		t.Fatalf("expected clean startup recovery, got %+v", srv.StartupRecovery())
	}
	preSess, err := h.hub.GetSession(ctx, "job_pre_boot")
	if err != nil || preSess.State != signer.SessionStateCleaned {
		t.Fatalf("pre-boot session = %+v (err=%v), want cleaned", preSess, err)
	}

	// Client prepare + cleanup over signerd Unix socket.
	seedBuildJob(t, h.st, "job_sock_1", "release", "Running", "hub", "", 1, `{"app_key":"demo","platform":"android"}`)
	client := signer.NewSignerdClient(sockPath)
	if err := client.Health(ctx); err != nil {
		t.Fatalf("SignerdClient.Health: %v", err)
	}
	prep, err := client.Prepare(ctx, signer.PrepareRequest{
		JobID:    "job_sock_1",
		AppKey:   "demo",
		Kind:     "release",
		Platform: "android",
	})
	if err != nil {
		t.Fatalf("SignerdClient.Prepare: %v", err)
	}
	if len(prep.Files) != 2 {
		t.Fatalf("android release prepared files = %v, want 2 (keystore + props)", prep.Files)
	}

	clean, err := client.Cleanup(ctx, signer.CleanupRequest{JobID: "job_sock_1"})
	if err != nil || clean.State != signer.SessionStateCleaned {
		t.Fatalf("SignerdClient.Cleanup = %+v err=%v", clean, err)
	}
}

// TestWP031_GitRepoFetcher_RealBareGit verifies real `git` bare mirror fetch of an exact pinned
// commit and object-store reads (`git show <sha>:<path>`) with zero loose working-tree copies.
func TestWP031_GitRepoFetcher_RealBareGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	srcRepo := filepath.Join(dir, "remote-devinfo")
	if err := os.MkdirAll(filepath.Join(srcRepo, "registry/apps"), 0o755); err != nil {
		t.Fatalf("mkdir src: %v", err)
	}
	runCmd := func(args ...string) string {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = srcRepo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %s (%v)", args, string(out), err)
		}
		return strings.TrimSpace(string(out))
	}
	runCmd("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(srcRepo, "registry/apps/demo.yaml"), []byte("key: demo\n"), 0o644); err != nil {
		t.Fatalf("write demo.yaml: %v", err)
	}
	runCmd("add", ".")
	runCmd("commit", "-m", "pin v1")
	sha1 := runCmd("rev-parse", "HEAD")

	// Advance HEAD to a newer commit — fetcher MUST still return sha1's exact bytes!
	if err := os.WriteFile(filepath.Join(srcRepo, "registry/apps/demo.yaml"), []byte("key: demo-newer\n"), 0o644); err != nil {
		t.Fatalf("write newer demo.yaml: %v", err)
	}
	runCmd("add", ".")
	runCmd("commit", "-m", "unpinned v2")

	mirrorDir := filepath.Join(dir, "mirror.git")
	fetcher := &signer.GitRepoFetcher{
		RemoteURL: "file://" + srcRepo,
		MirrorDir: mirrorDir,
	}
	snap, err := fetcher.FetchCommit(ctx, sha1, secrets.Secret{})
	if err != nil {
		t.Fatalf("GitRepoFetcher.FetchCommit(%s): %v", sha1, err)
	}
	if snap.CommitSHA() != sha1 {
		t.Fatalf("snap.CommitSHA = %s, want %s", snap.CommitSHA(), sha1)
	}
	got, err := snap.ReadFile("registry/apps/demo.yaml")
	if err != nil {
		t.Fatalf("snap.ReadFile: %v", err)
	}
	if string(got) != "key: demo\n" {
		t.Fatalf("pinned file content = %q, want %q", string(got), "key: demo\n")
	}
	// Bare mirror must have no checked-out working tree copy of registry/apps/demo.yaml.
	if _, err := os.Stat(filepath.Join(mirrorDir, "registry/apps/demo.yaml")); !os.IsNotExist(err) {
		t.Fatalf("bare mirror unexpectedly contains loose file copy")
	}
}

func shortTempSocketPath(t *testing.T, name string) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "ghs-*")
	if err != nil {
		t.Fatalf("MkdirTemp socket dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return filepath.Join(d, name)
}

func assertDirContainsNoNeedle(t *testing.T, root, needle string) {
	t.Helper()
	err := filepath.Walk(root, func(p string, info os.FileInfo, werr error) error {
		if werr != nil || info == nil || info.IsDir() {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if bytes.Contains(raw, []byte(needle)) {
			t.Fatalf("LEAK: secret needle found on disk in %s", p)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("walk %s: %v", root, err)
	}
}
