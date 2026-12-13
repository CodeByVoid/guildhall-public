package nodes

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

// --- Test Harness & Doubles ---

type staticKeychain struct {
	key []byte
}

func (k staticKeychain) LoadMasterKey(context.Context) ([]byte, error) {
	out := make([]byte, len(k.key))
	copy(out, k.key)
	return out, nil
}

type fakeRoleChecker struct {
	mu    sync.Mutex
	roles map[string]map[identity.Role]bool
}

func newFakeRoleChecker() *fakeRoleChecker {
	return &fakeRoleChecker{roles: make(map[string]map[identity.Role]bool)}
}

func (r *fakeRoleChecker) Grant(memberID string, role identity.Role) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.roles[memberID] == nil {
		r.roles[memberID] = make(map[identity.Role]bool)
	}
	r.roles[memberID][role] = true
}

func (r *fakeRoleChecker) HasRole(_ context.Context, memberID string, role identity.Role, _ string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.roles[memberID][role], nil
}

type recordingAlertSink struct {
	mu       sync.Mutex
	raised   []Alert
	resolved []struct {
		dedupeKey  string
		resolvedBy string
	}
}

func (s *recordingAlertSink) Raise(_ context.Context, a Alert) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.raised = append(s.raised, a)
	return nil
}

func (s *recordingAlertSink) Resolve(_ context.Context, dedupeKey, resolvedBy string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolved = append(s.resolved, struct {
		dedupeKey  string
		resolvedBy string
	}{dedupeKey: dedupeKey, resolvedBy: resolvedBy})
	return nil
}

func (s *recordingAlertSink) Raised() []Alert {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Alert(nil), s.raised...)
}

func (s *recordingAlertSink) ResolvedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.resolved)
}

type recordingCallbacks struct {
	// Track late results too in recordingCallbacks.
	mu          sync.Mutex
	accepted    []string
	declined    map[string]string
	logs        map[string][]byte
	results     map[string]*v1.JobResult
	resultLogs  map[string]string
	lateResults map[string]bool
	interrupted []struct {
		jobID  string
		nodeID string
		reason string
	}
}

func newRecordingCallbacks() *recordingCallbacks {
	return &recordingCallbacks{
		declined:    make(map[string]string),
		logs:        make(map[string][]byte),
		results:     make(map[string]*v1.JobResult),
		resultLogs:  make(map[string]string),
		lateResults: make(map[string]bool),
	}
}

func (c *recordingCallbacks) OnJobAccepted(_ context.Context, jobID, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accepted = append(c.accepted, jobID)
	return nil
}

func (c *recordingCallbacks) OnJobDeclined(_ context.Context, jobID, _, reason string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.declined[jobID] = reason
	return nil
}

func (c *recordingCallbacks) OnJobProgress(_ context.Context, _, _ string, _ v1.JobPhase, _ *int32, _ string) error {
	return nil
}

func (c *recordingCallbacks) OnJobLog(_ context.Context, jobID, _ string, _ int64, _ v1.LogStream, data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs[jobID] = append(c.logs[jobID], data...)
	return nil
}

func (c *recordingCallbacks) OnJobResult(_ context.Context, jobID, _ string, res *v1.JobResult, logBlobSHA string, late bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.results[jobID] = res
	c.resultLogs[jobID] = logBlobSHA
	c.lateResults[jobID] = late
	return nil
}

func (c *recordingCallbacks) OnJobInterrupted(_ context.Context, jobID, nodeID, reason string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interrupted = append(c.interrupted, struct {
		jobID  string
		nodeID string
		reason string
	}{jobID: jobID, nodeID: nodeID, reason: reason})
	return nil
}

func (c *recordingCallbacks) InterruptedList() []struct {
	jobID  string
	nodeID string
	reason string
} {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]struct {
		jobID  string
		nodeID string
		reason string
	}, len(c.interrupted))
	copy(out, c.interrupted)
	return out
}

type testEnv struct {
	t        *testing.T
	dir      string
	clock    *testkit.FakeClock
	st       *store.Store
	secStore *secrets.Store
	blobs    *blob.Store
	aud      *audit.Log
	roles    *fakeRoleChecker
	alerts   *recordingAlertSink
	cbs      *recordingCallbacks
	mgr      *Manager
}

func newTestEnv(t *testing.T, mutCfg func(*Config), mutDeps func(*Deps)) *testEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC))

	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("store.SizesForProfile: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(dir, "guildhall.db"),
		Now:  clk.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Seed admin, super_admin, and member rows required by build_nodes.owner_member_id FK.
	if err := st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct{ id, openID, name string }{
			{"mem_admin", "ou_admin", "Admin Lin"},
			{"mem_super", "ou_super", "Super Boss"},
			{"mem_dev", "ou_dev", "Dev Chen"},
		} {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, language, status)
				VALUES (?, ?, ?, 'en', 'active')`, m.id, m.openID, m.name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed members: %v", err)
	}

	masterKey := make([]byte, secrets.MasterKeySize)
	for i := range masterKey {
		masterKey[i] = byte(i + 1)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: staticKeychain{key: masterKey},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	blobStore, err := blob.Open(st, blob.Config{
		Root: filepath.Join(dir, "blobs"),
		Now:  clk.Now,
	})
	if err != nil {
		t.Fatalf("blob.Open: %v", err)
	}

	aud, err := audit.Open(st, audit.Options{Now: clk.Now, SegmentFsync: -1})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}

	roles := newFakeRoleChecker()
	roles.Grant("mem_admin", identity.RoleAdmin)
	roles.Grant("mem_super", identity.RoleSuperAdmin)
	roles.Grant("mem_super", identity.RoleAdmin)

	alerts := &recordingAlertSink{}
	cbs := newRecordingCallbacks()

	cfg := Config{
		ListenAddr:           "127.0.0.1:0",
		HubBootID:            "boot_hub_test_1",
		BundleDir:            filepath.Join(dir, "bundles"),
		LivenessTickInterval: -1, // deterministic clock-driven evaluation in tests
	}
	if mutCfg != nil {
		mutCfg(&cfg)
	}

	deps := Deps{
		Store:   st,
		Secrets: secStore,
		Blobs:   blobStore,
		Audit:   AuditLogAdapter{Log: aud},
		Alerts:  alerts,
		Jobs:    cbs,
		Roles:   roles,
		Now:     clk.Now,
	}
	if mutDeps != nil {
		mutDeps(&deps)
	}

	mgr, err := New(ctx, cfg, deps)
	if err != nil {
		t.Fatalf("nodes.New: %v", err)
	}
	if err := mgr.Start(ctx); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Close(shutCtx)
	})

	return &testEnv{
		t:        t,
		dir:      dir,
		clock:    clk,
		st:       st,
		secStore: secStore,
		blobs:    blobStore,
		aud:      aud,
		roles:    roles,
		alerts:   alerts,
		cbs:      cbs,
		mgr:      mgr,
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func mustRunGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Guild Test",
		"GIT_AUTHOR_EMAIL=test@guildhall.local",
		"GIT_COMMITTER_NAME=Guild Test",
		"GIT_COMMITTER_EMAIL=test@guildhall.local",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func createTestBareRepoWithTwoCommits(t *testing.T) (barePath, commit1, commit2 string, samplePatch []byte) {
	t.Helper()
	base := t.TempDir()
	work := filepath.Join(base, "work")
	bare := filepath.Join(base, "repo.git")
	if err := os.MkdirAll(work, 0o750); err != nil {
		t.Fatal(err)
	}
	mustRunGitCmd(t, work, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte("version 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRunGitCmd(t, work, "add", "hello.txt")
	mustRunGitCmd(t, work, "commit", "-m", "initial commit")
	commit1 = mustRunGitCmd(t, work, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte("version 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "feature.txt"), []byte("new feature\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRunGitCmd(t, work, "add", ".")
	mustRunGitCmd(t, work, "commit", "-m", "second commit")
	commit2 = mustRunGitCmd(t, work, "rev-parse", "HEAD")

	// Produce a real uncommitted patch diff to attach as patch_blob.
	if err := os.WriteFile(filepath.Join(work, "hello.txt"), []byte("version 2 + uncommitted patch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patchStr := mustRunGitCmd(t, work, "diff")
	samplePatch = []byte(patchStr + "\n")

	mustRunGitCmd(t, base, "clone", "--bare", work, bare)
	return bare, commit1, commit2, samplePatch
}

// --- Tests ---

func TestListenAddrValidationAndCAEncryptedStorage(t *testing.T) {
	// Reject wildcard and public addresses; allow loopback and (opt-in) Tailscale addresses.
	for _, bad := range []string{"0.0.0.0:8483", ":8483", "[::]:8483", "203.0.113.10:8483", "100.64.0.5:8483"} {
		if err := validateListenAddr(bad, false); !errors.Is(err, ErrInvalidListenAddr) {
			t.Errorf("validateListenAddr(%q, false) = %v, want ErrInvalidListenAddr", bad, err)
		}
	}
	for _, ok := range []string{"127.0.0.1:8483", "127.0.0.1:0", "[::1]:8483", "localhost:8483"} {
		if err := validateListenAddr(ok, false); err != nil {
			t.Errorf("validateListenAddr(%q, false) unexpected error: %v", ok, err)
		}
	}
	if err := validateListenAddr("100.100.5.7:8483", true); err != nil {
		t.Errorf("validateListenAddr(tailnet, true) unexpected error: %v", err)
	}
	if err := validateListenAddr("0.0.0.0:8483", true); !errors.Is(err, ErrInvalidListenAddr) {
		t.Errorf("validateListenAddr(0.0.0.0, true) = %v, want ErrInvalidListenAddr", err)
	}

	env := newTestEnv(t, nil, nil)
	ctx := context.Background()

	// Verify CA & server keys are stored encrypted via internal/secrets (no plaintext private key on disk).
	for _, ref := range []string{SecretRefCAKey, SecretRefCACert, SecretRefServerKey, SecretRefServerCert} {
		exists, err := env.secStore.Exists(ref)
		if err != nil || !exists {
			t.Fatalf("expected secret %q to exist (exists=%v, err=%v)", ref, exists, err)
		}
	}
	rawKeyFile, err := os.ReadFile(filepath.Join(env.dir, "secrets", "nodes", "ca.key.enc"))
	if err != nil {
		t.Fatalf("read encrypted ca key file: %v", err)
	}
	if bytes.Contains(rawKeyFile, []byte("PRIVATE KEY")) {
		t.Fatalf("CA private key must NEVER be stored plaintext on disk")
	}

	origPin := env.mgr.HubPin()
	// Create & enroll a node, then restart Manager against the same store & secrets store.
	created, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Restart Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatalf("CreateBuildNode: %v", err)
	}

	// Verify plaintext token is NOT stored in SQLite build_nodes.token_hash or audit table.
	var storedTokenHash string
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT token_hash FROM build_nodes WHERE id = ?`, created.GetNode().GetId()).Scan(&storedTokenHash)
	}); err != nil {
		t.Fatalf("read token_hash: %v", err)
	}
	if storedTokenHash == created.GetOneTimeToken() || storedTokenHash != hashTokenHex(created.GetOneTimeToken()) {
		t.Fatalf("build_nodes.token_hash must store SHA-256 hash only, got %q", storedTokenHash)
	}
	var auditLeak int
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE details LIKE ?`, "%"+created.GetOneTimeToken()+"%").Scan(&auditLeak)
	}); err != nil {
		t.Fatalf("check audit for token leak: %v", err)
	}
	if auditLeak != 0 {
		t.Fatalf("one-time enrollment token leaked into audit table")
	}

	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), origPin, RegisterRequest{
		Token:   created.GetOneTimeToken(),
		Name:    "Restart Mac",
		OS:      OSMacOS,
		Arch:    "arm64",
		Version: "1.0.0",
	}, env.clock.Now)
	if err != nil {
		t.Fatalf("EnrollNode: %v", err)
	}

	// Restart hub Manager against the same SQLite + encrypted secrets store.
	if err := env.mgr.Close(ctx); err != nil {
		t.Fatalf("Close first manager: %v", err)
	}
	mgr2, err := New(ctx, Config{
		ListenAddr:           "127.0.0.1:0",
		LivenessTickInterval: -1,
	}, Deps{
		Store:   env.st,
		Secrets: env.secStore,
		Blobs:   env.blobs,
		Audit:   AuditLogAdapter{Log: env.aud},
		Now:     env.clock.Now,
	})
	if err != nil {
		t.Fatalf("New after restart: %v", err)
	}
	if err := mgr2.Start(ctx); err != nil {
		t.Fatalf("Start after restart: %v", err)
	}
	defer func() { _ = mgr2.Close(ctx) }()

	if mgr2.HubPin() != origPin {
		t.Fatalf("CA pin changed across hub restart: got %s, want %s", mgr2.HubPin(), origPin)
	}

	// Existing mTLS client certificate still connects cleanly after restart.
	fn := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID: creds.NodeID,
		Name:   "Restart Mac",
		Clock:  env.clock.Now,
	})
	if err := fn.Connect(ctx, mgr2.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatalf("mTLS connect after hub restart failed: %v", err)
	}
	fn.Disconnect()
}

func TestEnrollmentPinningTokenExpiryReuseAndRateLimit(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	ctx := context.Background()

	// 1. CreateBuildNode for macOS + duplicate name rejection.
	resp, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name:   "Lin's Mac Studio",
		Os:     v1.NodeOs_NODE_OS_MACOS,
		Labels: []string{"office", "ios"},
	})
	if err != nil {
		t.Fatalf("CreateBuildNode: %v", err)
	}
	nodeID := resp.GetNode().GetId()
	if !strings.HasPrefix(nodeID, NodeIDPrefix) {
		t.Fatalf("expected nod_ prefix, got %q", nodeID)
	}
	if resp.GetNode().GetState() != v1.NodeState_NODE_STATE_PENDING {
		t.Fatalf("expected pending state, got %v", resp.GetNode().GetState())
	}
	if !strings.HasPrefix(resp.GetOneTimeToken(), TokenPrefix) {
		t.Fatalf("expected gnt_ token prefix, got %q", resp.GetOneTimeToken())
	}
	wantExp := env.clock.Now().UTC().Add(30 * time.Minute).UnixMilli()
	if resp.GetTokenExpiresAt() != wantExp {
		t.Fatalf("token_expires_at = %d, want %d (+30m)", resp.GetTokenExpiresAt(), wantExp)
	}
	if !strings.Contains(resp.GetInstallCommand(), env.mgr.CA().CASPKISHA256()) ||
		!strings.Contains(resp.GetInstallCommand(), resp.GetOneTimeToken()) {
		t.Fatalf("install command missing CA pin or token: %s", resp.GetInstallCommand())
	}

	// Duplicate name returns already_exists/node_name_taken.
	if _, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Lin's Mac Studio",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	}); !errors.Is(err, ErrNodeNameTaken) {
		t.Fatalf("duplicate node name err = %v, want ErrNodeNameTaken", err)
	}

	// 2. Enrollment with WRONG hub cert SHA-256 pin fails client TLS verification BEFORE sending token.
	wrongPin := "sha256:" + strings.Repeat("a", 64)
	_, err = EnrollNode(ctx, env.mgr.BaseURL(), wrongPin, RegisterRequest{
		Token: resp.GetOneTimeToken(),
		Name:  "Lin's Mac Studio",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if !errors.Is(err, ErrHubPinMismatch) {
		t.Fatalf("wrong pin enrollment err = %v, want ErrHubPinMismatch", err)
	}

	// 3. Enrollment with wrong token fails 401 token_invalid.
	_, err = EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: "gnt_wrongtokenvalue",
		Name:  "Lin's Mac Studio",
		OS:    OSMacOS,
	}, env.clock.Now)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized || httpErr.Reason != ReasonTokenInvalidHTTP {
		t.Fatalf("wrong token err = %v, want 401 token_invalid", err)
	}

	// 4. Enrollment with unsupported RSA CSR fails 400 csr_invalid (token still unconsumed).
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaCSRDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: "bad-rsa"},
	}, rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaCSRPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: rsaCSRDER})
	_, err = EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token:  resp.GetOneTimeToken(),
		Name:   "Lin's Mac Studio",
		OS:     OSMacOS,
		CSRPEM: string(rsaCSRPEM),
	}, env.clock.Now)
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusBadRequest || httpErr.Reason != ReasonCSRInvalidHTTP {
		t.Fatalf("RSA CSR err = %v, want 400 csr_invalid", err)
	}

	// 5. Enrollment with valid pin + valid one-time token succeeds and issues a 1-year client cert.
	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token:        resp.GetOneTimeToken(),
		Name:         "Lin's Mac Studio",
		OS:           OSMacOS,
		Arch:         "arm64",
		Version:      "0.1.0",
		Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
	}, env.clock.Now)
	if err != nil {
		t.Fatalf("valid enrollment failed: %v", err)
	}
	if creds.NodeID != nodeID {
		t.Fatalf("enrolled nodeID = %q, want %q", creds.NodeID, nodeID)
	}
	wantNotAfter := env.clock.Now().UTC().Add(365 * 24 * time.Hour).UnixMilli()
	if creds.CertNotAfter != wantNotAfter {
		t.Fatalf("client cert NotAfter = %d, want %d (1 year)", creds.CertNotAfter, wantNotAfter)
	}
	leafCert, err := parseCertPEM(creds.CertPEM)
	if err != nil {
		t.Fatalf("parse issued client cert: %v", err)
	}
	if leafCert.Subject.CommonName != nodeID {
		t.Fatalf("client cert CN = %q, want %q", leafCert.Subject.CommonName, nodeID)
	}

	// Verify DB state transitioned pending -> registered and token_hash is now NULL.
	var dbState string
	var dbTokenHash sql.NullString
	var dbCertSHA sql.NullString
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT state, token_hash, cert_sha256 FROM build_nodes WHERE id = ?`, nodeID).
			Scan(&dbState, &dbTokenHash, &dbCertSHA)
	}); err != nil {
		t.Fatal(err)
	}
	if dbState != StateRegistered {
		t.Fatalf("db state = %q, want %q", dbState, StateRegistered)
	}
	if dbTokenHash.Valid {
		t.Fatalf("token_hash must be NULL after single use, got %q", dbTokenHash.String)
	}
	if dbCertSHA.String != creds.CertSHA256 {
		t.Fatalf("db cert_sha256 = %q, want %q", dbCertSHA.String, creds.CertSHA256)
	}

	// 6. Token reuse fails with 409 token_used.
	_, err = EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: resp.GetOneTimeToken(),
		Name:  "Lin's Mac Studio",
		OS:    OSMacOS,
	}, env.clock.Now)
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusConflict || httpErr.Reason != ReasonTokenUsedHTTP {
		t.Fatalf("reused token err = %v, want 409 token_used", err)
	}

	// 7. Unauthenticated mTLS endpoint request (without client cert) rejected with 401.
	noCertClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: PinnedTLSConfig(env.mgr.HubPin(), nil, env.clock.Now)},
	}
	noCertResp, err := noCertClient.Get(env.mgr.BaseURL() + PathWS)
	if err != nil {
		t.Fatalf("GET /node/v1/ws without cert: %v", err)
	}
	_ = noCertResp.Body.Close()
	if noCertResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /node/v1/ws without client cert status = %d, want 401", noCertResp.StatusCode)
	}

	// 8. Expired token (> 30 min via fake clock) fails with 401 token_expired.
	expNode, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Expired Win PC",
		Os:   v1.NodeOs_NODE_OS_WINDOWS,
	})
	if err != nil {
		t.Fatalf("CreateBuildNode(win): %v", err)
	}
	env.clock.Advance(31 * time.Minute)
	_, err = EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: expNode.GetOneTimeToken(),
		Name:  "Expired Win PC",
		OS:    OSWindows,
	}, env.clock.Now)
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized || httpErr.Reason != ReasonTokenExpiredHTTP {
		t.Fatalf("expired token err = %v, want 401 token_expired", err)
	}

	// 9. Per-IP enrollment failure rate-limit (5 failures in 10 min -> 429 rate_limited for 1h).
	for i := 0; i < 4; i++ {
		_, _ = EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
			Token: "gnt_bad_attempt",
			OS:    OSLinux,
		}, env.clock.Now)
	}
	_, err = EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: "gnt_after_limit",
		OS:    OSLinux,
	}, env.clock.Now)
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusTooManyRequests || httpErr.Reason != ReasonRateLimit {
		t.Fatalf("rate-limited enrollment err = %v, want 429 rate_limit", err)
	}
	// After 1 hour block expires, requests are evaluated again.
	env.clock.Advance(61 * time.Minute)
	_, err = EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: "gnt_after_unblock",
		OS:    OSLinux,
	}, env.clock.Now)
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized {
		t.Fatalf("post-unblock enrollment err = %v, want 401 token_invalid", err)
	}
}

func TestRevokeBuildNodeDropsActiveAndRefusesReconnect(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	ctx := context.Background()

	created, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Revocable Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: created.GetOneTimeToken(),
		Name:  "Revocable Mac",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	fn := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Revocable Mac",
		Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		Clock:        env.clock.Now,
	})
	// Slow job so it is still running when RevokeBuildNode fires.
	fn.SetDefaultPlan(testkit.FakeNodeJobPlan{
		LogChunks:  []string{"chunk1\n", "chunk2\n"},
		ChunkDelay: 2 * time.Second,
	})
	if err := fn.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatalf("FakeNode.Connect: %v", err)
	}
	defer fn.Disconnect()

	waitUntil(t, 2*time.Second, "node online with ready kinds", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == StateOnline && len(rec.Meta.ReadyKinds) == 1
	})

	disp, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:    "job_revoke_01",
		Kind:     buildq.KindCompile,
		Requires: []string{"xcode:27.2"},
		Command:  "swift build",
	})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}

	// Revoke node: must drop active connection immediately, interrupt running job, refuse next mTLS connect.
	revResp, err := env.mgr.RevokeBuildNode(ctx, "mem_admin", &v1.RevokeBuildNodeRequest{
		Id:     creds.NodeID,
		Reason: "laptop lost",
	})
	if err != nil {
		t.Fatalf("RevokeBuildNode: %v", err)
	}
	if revResp.GetNode().GetState() != v1.NodeState_NODE_STATE_REVOKED {
		t.Fatalf("revoked node state = %v, want REVOKED", revResp.GetNode().GetState())
	}

	waitUntil(t, 2*time.Second, "fake node receives NodeRevoked frame", fn.Revoked)

	select {
	case comp := <-disp.Done:
		if !comp.Interrupted || comp.EndReason != ReasonNodeCertRevoked {
			t.Fatalf("job completion = %+v, want Interrupted with %q", comp, ReasonNodeCertRevoked)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for running job interruption on revoke")
	}

	interrupted := env.cbs.InterruptedList()
	if len(interrupted) != 1 || interrupted[0].jobID != "job_revoke_01" || interrupted[0].reason != ReasonNodeCertRevoked {
		t.Fatalf("unexpected OnJobInterrupted callbacks: %+v", interrupted)
	}

	// Next mTLS WebSocket connection with the revoked certificate MUST be refused immediately!
	fn2 := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID: creds.NodeID,
		Name:   "Revocable Mac",
		Clock:  env.clock.Now,
	})
	if err := fn2.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err == nil {
		fn2.Disconnect()
		t.Fatalf("expected revoked node mTLS reconnect to be refused, but it succeeded")
	}

	// Deleting the revoked node removes build_nodes row while build_node_revoked stays permanently.
	if _, err := env.mgr.DeleteBuildNode(ctx, "mem_admin", &v1.DeleteBuildNodeRequest{
		Id:          creds.NodeID,
		ConfirmName: "Revocable Mac",
	}); err != nil {
		t.Fatalf("DeleteBuildNode: %v", err)
	}
	if err := fn2.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err == nil {
		fn2.Disconnect()
		t.Fatalf("expected revoked certificate to remain refused even after DeleteBuildNode")
	}
}

func TestCapabilityMismatchSigningGuardsAndSingleSlotConcurrency(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	ctx := context.Background()

	// Unit checks for capability grammar and `>=` version matching (§20.5).
	if !ValidateCapability("xcode:27.2") || !ValidateCapability("android-emulator:api-36") || ValidateCapability("BAD:1") {
		t.Fatalf("ValidateCapability failed sanity checks")
	}
	if !CapabilitiesCover([]string{"jdk:21", "xcode:27.2", "sim:iOS-27"}, "jdk:>=21") {
		t.Fatalf("expected jdk:21 to cover jdk:>=21")
	}
	if CapabilitiesCover([]string{"jdk:17"}, "jdk:>=21") {
		t.Fatalf("expected jdk:17 NOT to cover jdk:>=21")
	}
	if CapabilitiesCover([]string{"sim:iOS-26"}, "sim:iOS-27") {
		t.Fatalf("expected sim:iOS-26 NOT to cover sim:iOS-27")
	}

	// Enroll macOS node advertising xcode:27.2 + sim:iOS-27 and ReadyKinds=[COMPILE, TEST, PACKAGE].
	created, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Studio M4",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: created.GetOneTimeToken(),
		Name:  "Studio M4",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	fn := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Studio M4",
		Capabilities: []string{"xcode:27.2", "sim:iOS-27", "jdk:21"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE, v1.JobKind_JOB_KIND_TEST, v1.JobKind_JOB_KIND_PACKAGE},
		Clock:        env.clock.Now,
	})
	if err := fn.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}
	defer fn.Disconnect()

	waitUntil(t, 2*time.Second, "node ready kinds persisted", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == StateOnline && len(rec.Meta.ReadyKinds) == 3
	})

	// 1. Kind not advertised in NodeReady (`ui-test`) MUST be refused; node never receives it.
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:    "job_wrong_kind",
		Kind:     buildq.KindUITest,
		Requires: []string{"sim:iOS-27"},
	}); !errors.Is(err, ErrCapabilityMismatch) {
		t.Fatalf("unadvertised kind err = %v, want ErrCapabilityMismatch", err)
	}

	// 2. Capability not advertised (`windows:msbuild` / `android-emulator:api-36`) MUST be refused.
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:    "job_wrong_cap",
		Kind:     buildq.KindTest,
		Requires: []string{"android-emulator:api-36"},
	}); !errors.Is(err, ErrCapabilityMismatch) {
		t.Fatalf("missing capability err = %v, want ErrCapabilityMismatch", err)
	}

	// 3. Exact toolchain pin mismatch (`xcode:26.0` vs `xcode:27.2`) MUST be refused.
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:         "job_wrong_pin",
		Kind:          buildq.KindCompile,
		ToolchainPins: map[string]string{"xcode": "26.0"},
	}); !errors.Is(err, ErrCapabilityMismatch) {
		t.Fatalf("toolchain pin mismatch err = %v, want ErrCapabilityMismatch", err)
	}

	// 4. Signing job refused on untrusted node (R9).
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:        "job_signing_untrusted",
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		Requires:     []string{"xcode:27.2"},
	}); !errors.Is(err, ErrSigningNotAllowed) {
		t.Fatalf("signing on untrusted node err = %v, want ErrSigningNotAllowed", err)
	}

	// Verify node received ZERO offers from all 4 rejected dispatches.
	if got := fn.AcceptedJobs(); len(got) != 0 {
		t.Fatalf("rejected jobs should never reach node, got accepted: %v", got)
	}

	// 5. Enable trusted_signing (super_admin only); regular admin must be rejected.
	if _, err := env.mgr.SetNodeTrustedSigning(ctx, "mem_admin", &v1.SetNodeTrustedSigningRequest{
		Id:             creds.NodeID,
		TrustedSigning: true,
	}); !errors.Is(err, ErrSuperAdminOnly) {
		t.Fatalf("non-super_admin SetNodeTrustedSigning err = %v, want ErrSuperAdminOnly", err)
	}
	if _, err := env.mgr.SetNodeTrustedSigning(ctx, "mem_super", &v1.SetNodeTrustedSigningRequest{
		Id:             creds.NodeID,
		TrustedSigning: true,
	}); err != nil {
		t.Fatalf("super_admin SetNodeTrustedSigning: %v", err)
	}

	// 6. `upload` jobs MUST STILL be refused even on a trusted_signing=true node (R9, §0.2).
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:        "job_upload_forbidden",
		Kind:         buildq.KindUpload,
		NeedsSigning: true,
	}); !errors.Is(err, ErrSigningNotAllowed) {
		t.Fatalf("upload job on trusted node err = %v, want ErrSigningNotAllowed", err)
	}

	// 7. Linux node refuses trusted_signing=true.
	linuxNode, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Android Linux Box",
		Os:   v1.NodeOs_NODE_OS_LINUX,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.SetNodeTrustedSigning(ctx, "mem_super", &v1.SetNodeTrustedSigningRequest{
		Id:             linuxNode.GetNode().GetId(),
		TrustedSigning: true,
	}); !errors.Is(err, ErrSigningNotAllowed) {
		t.Fatalf("Linux SetNodeTrustedSigning err = %v, want ErrSigningNotAllowed", err)
	}

	// 8. Max 1 concurrent job per node enforced strictly!
	fn.EnqueuePlan(
		testkit.FakeNodeJobPlan{
			LogChunks:  []string{"slot-1 step 1\n", "slot-1 step 2\n"},
			ChunkDelay: 120 * time.Millisecond,
			ExitCode:   0,
			Outcome:    v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
			Summary:    "job 1 done",
		},
		testkit.FakeNodeJobPlan{
			LogChunks:  []string{"slot-2 ok\n"},
			ChunkDelay: 5 * time.Millisecond,
			ExitCode:   0,
			Outcome:    v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
			Summary:    "job 2 done",
		},
	)

	job1, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:         "job_slot_1",
		Kind:          buildq.KindPackage,
		NeedsSigning:  true,
		Requires:      []string{"xcode:27.2", "jdk:>=21"},
		ToolchainPins: map[string]string{"xcode": "27.2"},
		Command:       "xcodebuild archive",
	})
	if err != nil {
		t.Fatalf("DispatchJob(job_slot_1): %v", err)
	}

	// While job_slot_1 is running, a second concurrent dispatch to the same node MUST fail with ErrNodeBusy.
	if _, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:    "job_slot_2_blocked",
		Kind:     buildq.KindCompile,
		Requires: []string{"xcode:27.2"},
	}); !errors.Is(err, ErrNodeBusy) {
		t.Fatalf("second concurrent dispatch err = %v, want ErrNodeBusy", err)
	}

	// Wait for job_slot_1 to finish, then job_slot_2 succeeds cleanly.
	select {
	case comp1 := <-job1.Done:
		if comp1.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
			t.Fatalf("job1 outcome = %v, want SUCCEEDED", comp1.Outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for job_slot_1")
	}

	job2, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:    "job_slot_2",
		Kind:     buildq.KindCompile,
		Requires: []string{"xcode:27.2"},
	})
	if err != nil {
		t.Fatalf("DispatchJob(job_slot_2) after slot freed: %v", err)
	}
	select {
	case comp2 := <-job2.Done:
		if comp2.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
			t.Fatalf("job2 outcome = %v, want SUCCEEDED", comp2.Outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for job_slot_2")
	}
}

func TestHeartbeatOfflineGraceInterruptedAndNodeOfflineAlert(t *testing.T) {
	var (
		queuedMu    sync.Mutex
		queuedCount int
	)
	env := newTestEnv(t, nil, func(d *Deps) {
		d.PinnedJobCounter = PinnedJobCounterFunc(func(_ context.Context, _ string) (int, error) {
			queuedMu.Lock()
			defer queuedMu.Unlock()
			return queuedCount, nil
		})
	})
	ctx := context.Background()

	created, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Heartbeat Node",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: created.GetOneTimeToken(),
		Name:  "Heartbeat Node",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	fn := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Heartbeat Node",
		Capabilities: []string{"xcode:27.2"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		Clock:        env.clock.Now,
	})
	if err := fn.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 2*time.Second, "node online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == StateOnline
	})

	// 1. At +25 s without heartbeat: still online.
	env.clock.Advance(25 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	rec, _ := env.mgr.GetNodeRecord(ctx, creds.NodeID)
	if rec.State != StateOnline {
		t.Fatalf("at 25s expected online, got %q", rec.State)
	}

	// Send heartbeat at +25 s -> extends liveness window another 30 s.
	if err := fn.SendHeartbeat(ctx); err != nil {
		t.Fatalf("SendHeartbeat: %v", err)
	}
	waitUntil(t, 2*time.Second, "heartbeat processed", func() bool {
		env.mgr.mu.Lock()
		s := env.mgr.sessions[creds.NodeID]
		env.mgr.mu.Unlock()
		return s != nil && s.lastSeen() == env.clock.Now().UTC().UnixMilli()
	})
	env.clock.Advance(25 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	rec, _ = env.mgr.GetNodeRecord(ctx, creds.NodeID)
	if rec.State != StateOnline {
		t.Fatalf("25s after heartbeat expected online, got %q", rec.State)
	}

	// Advance another 6 s (total 31 s since last heartbeat) -> transitions to offline!
	env.clock.Advance(6 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	rec, _ = env.mgr.GetNodeRecord(ctx, creds.NodeID)
	if rec.State != StateOffline {
		t.Fatalf("at 31s without heartbeat expected offline, got %q", rec.State)
	}
	fn.Disconnect()

	// 2. Reconnect, run a job, disconnect mid-job -> stays in grace <= 120s, Interrupted > 120s!
	fn2 := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Heartbeat Node",
		Capabilities: []string{"xcode:27.2"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		Clock:        env.clock.Now,
	})
	fn2.SetDefaultPlan(testkit.FakeNodeJobPlan{
		LogChunks:    []string{"line 1\n", "line 2\n"},
		ChunkDelay:   10 * time.Millisecond,
		DisconnectAt: 1, // abrupt disconnect after first log chunk
	})
	if err := fn2.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "node back online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == StateOnline
	})

	disp, err := env.mgr.DispatchJob(ctx, creds.NodeID, DispatchRequest{
		JobID:    "job_grace_01",
		Kind:     buildq.KindCompile,
		Requires: []string{"xcode:27.2"},
	})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}

	// Wait for abrupt mid-job disconnect to mark node offline while keeping job in 120s grace.
	waitUntil(t, 2*time.Second, "node offline after mid-job disconnect", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds.NodeID)
		return err == nil && rec.State == StateOffline
	})
	fn2.Disconnect()

	// At +115 s: still in grace, job NOT interrupted yet.
	env.clock.Advance(115 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	if len(env.cbs.InterruptedList()) != 0 {
		t.Fatalf("job should still be in grace at 115s, got interrupted: %+v", env.cbs.InterruptedList())
	}

	// At +121 s (> 120 s): job marked Interrupted via OnJobInterrupted callback (never auto-replayed).
	env.clock.Advance(6 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case comp := <-disp.Done:
		if !comp.Interrupted || comp.EndReason != ReasonNodeOffline {
			t.Fatalf("expected Interrupted/node_offline, got %+v", comp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job_grace_01 Interrupted completion")
	}
	if got := env.cbs.InterruptedList(); len(got) != 1 || got[0].jobID != "job_grace_01" {
		t.Fatalf("expected exactly 1 OnJobInterrupted callback, got %+v", got)
	}

	// 3. V6 `node_offline` alert: > 5 minutes offline while jobs pinned to it are queued.
	// At 4m50s (already 121s elapsed, advance 169s = 290s total): even with queued jobs, no alert yet.
	queuedMu.Lock()
	queuedCount = 2
	queuedMu.Unlock()
	env.clock.Advance(169 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	if len(env.alerts.Raised()) != 0 {
		t.Fatalf("expected 0 alerts at 4m50s, got %+v", env.alerts.Raised())
	}

	// Advance 15s -> 5m05s (> 5 min) with 2 queued pinned jobs -> raises `node_offline` alert!
	env.clock.Advance(15 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	raised := env.alerts.Raised()
	if len(raised) != 1 {
		t.Fatalf("expected 1 node_offline alert after >5m, got %d (%+v)", len(raised), raised)
	}
	if raised[0].Kind != "node_offline" || raised[0].Severity != "warning" ||
		raised[0].SubjectRef != creds.NodeID || raised[0].DedupeKey != "node_offline:"+creds.NodeID {
		t.Fatalf("unexpected alert fields: %+v", raised[0])
	}
	if raised[0].Params["waiting_jobs"] != 2 {
		t.Fatalf("expected waiting_jobs=2, got %v", raised[0].Params["waiting_jobs"])
	}

	// Calling EvaluateLiveness again within 30 min dedupe window does NOT spam duplicate alerts.
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	if len(env.alerts.Raised()) != 1 {
		t.Fatalf("expected dedupe to keep alert count at 1, got %d", len(env.alerts.Raised()))
	}

	// Reconnecting resolves the open node_offline alert automatically!
	fn3 := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Heartbeat Node",
		Capabilities: []string{"xcode:27.2"},
		Clock:        env.clock.Now,
	})
	if err := fn3.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}
	defer fn3.Disconnect()
	waitUntil(t, 2*time.Second, "node_offline alert auto-resolved on reconnect", func() bool {
		return env.alerts.ResolvedCount() == 1
	})
}

func TestGitBundleDispatchPatchLogAndArtifactBlobStreaming(t *testing.T) {
	barePath, commit1, commit2, samplePatch := createTestBareRepoWithTwoCommits(t)

	env := newTestEnv(t, nil, func(d *Deps) {
		d.Repos = RepoResolverFunc(func(_ context.Context, repoID string) (string, error) {
			if repoID == "repo_app" {
				return barePath, nil
			}
			return "", errors.New("unknown repo")
		})
	})
	ctx := context.Background()

	// Enroll two nodes: primary macOS node and a second unrelated node (to verify cross-node isolation).
	n1, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Bundle Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	creds1, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: n1.GetOneTimeToken(),
		Name:  "Bundle Mac",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	n2, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Other Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	creds2, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: n2.GetOneTimeToken(),
		Name:  "Other Mac",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	// Dial a custom full-protocol mTLS WebSocket node client that executes the real bundle,
	// patch, log streaming, and artifact upload workflow.
	ws, _, err := websocket.Dial(ctx, env.mgr.WebSocketURL(), &websocket.DialOptions{
		Subprotocols: []string{ChannelSubprotocol},
		HTTPClient:   &http.Client{Transport: &http.Transport{TLSClientConfig: creds1.TLSConfig(env.clock.Now)}},
	})
	if err != nil {
		t.Fatalf("dial node ws: %v", err)
	}
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "done") }()

	sendClient := func(fr *v1.NodeClientFrame) {
		t.Helper()
		raw, merr := proto.Marshal(fr)
		if merr != nil {
			t.Fatal(merr)
		}
		if werr := ws.Write(ctx, websocket.MessageBinary, raw); werr != nil {
			t.Fatalf("ws write: %v", werr)
		}
	}
	readServer := func() *v1.NodeServerFrame {
		t.Helper()
		_, raw, rerr := ws.Read(ctx)
		if rerr != nil {
			t.Fatalf("ws read: %v", rerr)
		}
		var sf v1.NodeServerFrame
		if uerr := proto.Unmarshal(raw, &sf); uerr != nil {
			t.Fatalf("unmarshal server frame: %v", uerr)
		}
		return &sf
	}

	// Send NodeHello advertising cached commit1 so hub produces an incremental git bundle!
	sendClient(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Hello{
			Hello: &v1.NodeHello{
				NodeId:       creds1.NodeID,
				Version:      "1.0.0",
				BootId:       "boot_n1",
				Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
				Resources: &v1.NodeResources{
					CpuCores:       12,
					MemBytes:       32 << 30,
					DiskFreeBytes:  300 << 30,
					DiskTotalBytes: 500 << 30,
					NodeTimeMs:     env.clock.Now().UTC().UnixMilli(),
				},
				CachedRepos: []*v1.CachedRepo{{RepoId: "repo_app", Tips: []string{commit1}}},
			},
		},
	})
	wel := readServer().GetWelcome()
	if wel == nil || wel.GetHeartbeatS() != 10 || wel.GetLogBatchMs() != 200 {
		t.Fatalf("unexpected NodeWelcome: %+v", wel)
	}
	sendClient(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Ready{
			Ready: &v1.NodeReady{Kinds: []v1.JobKind{v1.JobKind_JOB_KIND_UI_TEST}},
		},
	})
	waitUntil(t, 2*time.Second, "ready kinds persisted", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, creds1.NodeID)
		return err == nil && rec.State == StateOnline && len(rec.Meta.ReadyKinds) == 1
	})

	// Dispatch job asynchronously (waits for JobAccept).
	type dispRes struct {
		dj  *DispatchedJob
		err error
	}
	dispCh := make(chan dispRes, 1)
	go func() {
		dj, derr := env.mgr.DispatchJob(ctx, creds1.NodeID, DispatchRequest{
			JobID:         "job_bundle_01",
			Kind:          buildq.KindUITest,
			ResourceClass: buildq.ClassHeavy,
			RepoID:        "repo_app",
			Commit:        commit2,
			PatchBytes:    samplePatch,
			Command:       "xcodebuild test",
			Requires:      []string{"xcode:27.2", "sim:iOS-27"},
		})
		dispCh <- dispRes{dj: dj, err: derr}
	}()

	offer := readServer().GetOffer()
	if offer == nil || offer.GetSpec() == nil {
		t.Fatalf("expected JobOffer frame")
	}
	spec := offer.GetSpec()
	if spec.GetJobId() != "job_bundle_01" || spec.GetCommit() != commit2 || spec.GetBundleSha256() == "" || spec.GetPatchBlob() == "" {
		t.Fatalf("unexpected JobSpec: %+v", spec)
	}

	// Accept offer.
	sendClient(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Accept{Accept: &v1.JobAccept{JobId: spec.GetJobId()}},
	})
	dr := <-dispCh
	if dr.err != nil {
		t.Fatalf("DispatchJob returned error: %v", dr.err)
	}

	// 1. Cross-node isolation: creds2 MUST be forbidden from downloading creds1's job bundle!
	if _, _, err := DownloadJobBundle(ctx, env.mgr.BaseURL(), spec.GetJobId(), creds2, env.clock.Now); err == nil {
		t.Fatalf("expected cross-node bundle download to fail with 403")
	} else {
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != http.StatusForbidden {
			t.Fatalf("cross-node bundle err = %v, want 403", err)
		}
	}

	// 2. Download bundle over pinned mTLS and verify it using real `git bundle verify` + `git fetch`!
	bundleBytes, bundleSHA, err := DownloadJobBundle(ctx, env.mgr.BaseURL(), spec.GetJobId(), creds1, env.clock.Now)
	if err != nil {
		t.Fatalf("DownloadJobBundle: %v", err)
	}
	if bundleSHA != spec.GetBundleSha256() {
		t.Fatalf("bundle sha = %s, want %s", bundleSHA, spec.GetBundleSha256())
	}

	// Verify HTTP Range request works on bundle side channel (resumable downloads).
	rangeClient := &http.Client{Transport: &http.Transport{TLSClientConfig: creds1.TLSConfig(env.clock.Now)}}
	rangeReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, env.mgr.BaseURL()+PathJobsPrefix+spec.GetJobId()+"/bundle", nil)
	rangeReq.Header.Set("Range", "bytes=0-15")
	rangeResp, err := rangeClient.Do(rangeReq)
	if err != nil {
		t.Fatalf("range GET bundle: %v", err)
	}
	rangeData, _ := io.ReadAll(rangeResp.Body)
	_ = rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent || len(rangeData) != 16 || !bytes.Equal(rangeData, bundleBytes[:16]) {
		t.Fatalf("range response status=%d len=%d, want 206 len=16 matching prefix", rangeResp.StatusCode, len(rangeData))
	}

	// Seed a warm local mirror with commit1 and verify incremental bundle fetches commit2 cleanly!
	nodeMirror := filepath.Join(t.TempDir(), "node-mirror.git")
	mustRunGitCmd(t, filepath.Dir(nodeMirror), "init", "--bare", nodeMirror)
	mustRunGitCmd(t, nodeMirror, "fetch", barePath, commit1+":refs/heads/base")
	dlBundleFile := filepath.Join(t.TempDir(), "job.bundle")
	if err := os.WriteFile(dlBundleFile, bundleBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	mustRunGitCmd(t, nodeMirror, "bundle", "verify", dlBundleFile)
	mustRunGitCmd(t, nodeMirror, "fetch", dlBundleFile, "refs/guildhall/jobs/job_bundle_01:refs/guildhall/jobs/job_bundle_01")
	gotCommit := mustRunGitCmd(t, nodeMirror, "rev-parse", "refs/guildhall/jobs/job_bundle_01")
	if gotCommit != commit2 {
		t.Fatalf("fetched commit from bundle = %s, want %s", gotCommit, commit2)
	}

	// 3. Download patch over pinned mTLS and verify exact patch contents.
	gotPatch, _, err := DownloadJobPatch(ctx, env.mgr.BaseURL(), spec.GetJobId(), creds1, env.clock.Now)
	if err != nil {
		t.Fatalf("DownloadJobPatch: %v", err)
	}
	if !bytes.Equal(gotPatch, samplePatch) {
		t.Fatalf("downloaded patch mismatch: got %q, want %q", string(gotPatch), string(samplePatch))
	}

	// 4. Stream logs (with a duplicate seq to test idempotent deduplication) and verify LogAck frames.
	sendClient(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Log{
			Log: &v1.LogBatch{JobId: spec.GetJobId(), Seq: 1, Data: []byte("step 1: building\n"), Stream: v1.LogStream_LOG_STREAM_STDOUT},
		},
	})
	if ack := readServer().GetAck(); ack == nil || ack.GetSeq() != 1 {
		t.Fatalf("expected LogAck seq=1, got %+v", ack)
	}
	sendClient(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Log{
			Log: &v1.LogBatch{JobId: spec.GetJobId(), Seq: 2, Data: []byte("step 2: tests passed\n"), Stream: v1.LogStream_LOG_STREAM_STDOUT},
		},
	})
	if ack := readServer().GetAck(); ack == nil || ack.GetSeq() != 2 {
		t.Fatalf("expected LogAck seq=2, got %+v", ack)
	}
	// Duplicate seq 2 should still be acknowledged without duplicating log content.
	sendClient(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Log{
			Log: &v1.LogBatch{JobId: spec.GetJobId(), Seq: 2, Data: []byte("step 2: tests passed\n"), Stream: v1.LogStream_LOG_STREAM_STDOUT},
		},
	})
	if ack := readServer().GetAck(); ack == nil || ack.GetSeq() != 2 {
		t.Fatalf("expected duplicate LogAck seq=2, got %+v", ack)
	}

	// 5. Artifact upload with wrong X-Guild-SHA256 must fail with 400 hash_mismatch.
	artifactBody := []byte("fake signed ipa binary content 1234567890")
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodPut,
		env.mgr.BaseURL()+PathJobsPrefix+spec.GetJobId()+"/artifacts/app.ipa", bytes.NewReader(artifactBody))
	badReq.Header.Set("X-Guild-SHA256", strings.Repeat("0", 64))
	badResp, err := rangeClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad SHA artifact PUT status = %d, want 400", badResp.StatusCode)
	}

	// 6. Valid artifact upload streams into internal/blob.Store.
	artSHA, artSize, err := UploadJobArtifact(ctx, env.mgr.BaseURL(), spec.GetJobId(), "app.ipa", artifactBody, creds1, env.clock.Now)
	if err != nil {
		t.Fatalf("UploadJobArtifact: %v", err)
	}
	wantArtSum := sha256.Sum256(artifactBody)
	if artSHA != hex.EncodeToString(wantArtSum[:]) || artSize != int64(len(artifactBody)) {
		t.Fatalf("uploaded artifact = (%s, %d), want (%s, %d)", artSHA, artSize, hex.EncodeToString(wantArtSum[:]), len(artifactBody))
	}

	// 7. Send JobResult referencing the uploaded artifact -> verify completion, log blob, artifact blob & cleanup.
	sendClient(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Result{
			Result: &v1.JobResult{
				JobId:    spec.GetJobId(),
				ExitCode: 0,
				Outcome:  v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED,
				Summary:  "All 12 iOS UI tests passed",
				Artifacts: []*v1.Artifact{
					{Name: "app.ipa", Sha256: artSHA, SizeBytes: artSize, RetentionClass: blob.ClassArtifact},
				},
			},
		},
	})

	select {
	case comp := <-dr.dj.Done:
		if comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
			t.Fatalf("unexpected completion: %+v", comp)
		}
		if len(comp.Artifacts) != 1 || comp.Artifacts[0].SHA256 != artSHA {
			t.Fatalf("unexpected completion artifacts: %+v", comp.Artifacts)
		}
		if comp.LogBlobSHA256 == "" {
			t.Fatalf("expected persisted log blob SHA256")
		}
		// Read back log blob from real blob.Store and verify exact deduplicated log content!
		lf, lmeta, err := env.blobs.OpenFile(ctx, comp.LogBlobSHA256)
		if err != nil {
			t.Fatalf("OpenFile log blob: %v", err)
		}
		logContent, _ := io.ReadAll(lf)
		_ = lf.Close()
		wantLog := "step 1: building\nstep 2: tests passed\n"
		if string(logContent) != wantLog || lmeta.Class != blob.ClassLog {
			t.Fatalf("log blob = (%q, class=%q), want (%q, class=%q)", string(logContent), lmeta.Class, wantLog, blob.ClassLog)
		}
		// Read back artifact blob from real blob.Store!
		af, ameta, err := env.blobs.OpenFile(ctx, artSHA)
		if err != nil {
			t.Fatalf("OpenFile artifact blob: %v", err)
		}
		gotArtBytes, _ := io.ReadAll(af)
		_ = af.Close()
		if !bytes.Equal(gotArtBytes, artifactBody) || ameta.Class != blob.ClassArtifact {
			t.Fatalf("artifact blob mismatch")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for job completion")
	}

	// Verify temporary bundle file was cleaned up after completion.
	bundlePath := filepath.Join(env.dir, "bundles", "job_bundle_01.bundle")
	if _, err := os.Stat(bundlePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temporary bundle file %s to be cleaned up, stat err=%v", bundlePath, err)
	}

	// Verify ErrBundleTooLarge enforces the max bundle byte cap.
	tinyPath := filepath.Join(t.TempDir(), "tiny.bundle")
	if _, err := CreateBundle(ctx, barePath, "job_too_big", commit2, nil, tinyPath, 16); !errors.Is(err, ErrBundleTooLarge) {
		t.Fatalf("expected ErrBundleTooLarge for 16-byte cap, got %v", err)
	}
}

func TestLifecycleUpdateDrainStreamReducerAndBuildqDirectoryConformance(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	ctx := context.Background()

	// Create, enroll, and connect a heavy-capable macOS node.
	created, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name:   "Mac Mini Helper",
		Os:     v1.NodeOs_NODE_OS_MACOS,
		Labels: []string{"ios"},
	})
	if err != nil {
		t.Fatal(err)
	}
	nodeID := created.GetNode().GetId()

	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: created.GetOneTimeToken(),
		Name:  "Mac Mini Helper",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	fn := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Mac Mini Helper",
		Capabilities: []string{"xcode:27.2", "sim:iOS-27"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_UI_TEST, v1.JobKind_JOB_KIND_COMPILE},
		Clock:        env.clock.Now,
	})
	if err := fn.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}
	defer fn.Disconnect()

	waitUntil(t, 2*time.Second, "node online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, nodeID)
		return err == nil && rec.State == StateOnline && len(rec.Meta.ReadyKinds) == 2
	})

	// UpdateBuildNode: rename, labels, overflow, optimistic concurrency check.
	cur, err := env.mgr.GetBuildNode(ctx, &v1.GetBuildNodeRequest{Id: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	staleVer := cur.GetNode().GetVersionRow() - 1
	if staleVer <= 0 {
		staleVer = 999
	}
	if _, err := env.mgr.UpdateBuildNode(ctx, "mem_admin", &v1.UpdateBuildNodeRequest{
		Id:              nodeID,
		ExpectedVersion: staleVer,
		Name:            proto.String("Should Fail"),
	}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("stale expected_version err = %v, want ErrVersionConflict", err)
	}

	upd, err := env.mgr.UpdateBuildNode(ctx, "mem_admin", &v1.UpdateBuildNodeRequest{
		Id:              nodeID,
		ExpectedVersion: cur.GetNode().GetVersionRow(),
		Name:            proto.String("Mac Studio Heavy"),
		SetLabels:       true,
		Labels:          []string{"ios", "rack-a"},
		Overflow:        proto.Bool(true),
	})
	if err != nil {
		t.Fatalf("UpdateBuildNode: %v", err)
	}
	if upd.GetNode().GetName() != "Mac Studio Heavy" || !upd.GetNode().GetOverflow() {
		t.Fatalf("unexpected updated node: %+v", upd.GetNode())
	}

	// Verify buildq.NodeDirectory conformance by wiring Manager directly into a real lean buildq.Queue!
	list, err := env.mgr.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes: %v", err)
	}
	if len(list) != 1 || list[0].ID != nodeID || !list[0].IsAssignable() || !list[0].Overflow {
		t.Fatalf("unexpected buildq.NodeInfo list: %+v", list)
	}

	// Seed minimal organization, project & thread rows for buildq.Queue.Submit.
	if err := env.st.Tx(ctx, func(w *store.Writer) error {
		nowMs := env.clock.Now().UnixMilli()
		if _, err := w.ExecContext(ctx, `INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Test Org', 'company', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_1', 'org_1', 'App', 'active', ?)`, nowMs); err != nil {
			return err
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO thread (id, project_id, visibility, creator_id, status, created_at) VALUES ('thr_1', 'prj_1', 'shared', 'mem_dev', 'active', ?)`, nowMs); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	q, err := buildq.New(ctx, buildq.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		BootID: "boot_hub_test_1",
	}, buildq.Deps{
		Store: env.st,
		Blobs: env.blobs,
		Nodes: env.mgr, // Direct buildq.NodeDirectory conformance!
		Now:   env.clock.Now,
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	defer func() { _ = q.Close() }()

	job, err := q.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindUITest,
		ProjectID:   "prj_1",
		ThreadID:    "thr_1",
		InitiatorID: "mem_dev",
		Cmd:         "xcodebuild test -destination 'platform=iOS Simulator,OS=27.2'",
		Requires:    []string{"xcode:27.2", "sim:iOS-27"},
	})
	if err != nil {
		t.Fatalf("buildq.Submit heavy ui-test: %v", err)
	}
	if job.Route != buildq.RouteNodePrefix+nodeID {
		t.Fatalf("expected lean buildq to route heavy job to node:%s via NodeDirectory, got route=%q wait=%q",
			nodeID, job.Route, job.WaitReason)
	}

	// DrainBuildNode sends NodeDrain frame and makes node non-assignable in buildq.NodeDirectory.
	drResp, err := env.mgr.DrainBuildNode(ctx, "mem_admin", &v1.DrainBuildNodeRequest{
		NodeId: nodeID,
		Enable: false,
	})
	if err != nil {
		t.Fatalf("DrainBuildNode(drain): %v", err)
	}
	if drResp.GetNode().GetState() != v1.NodeState_NODE_STATE_DRAINING {
		t.Fatalf("drained state = %v, want DRAINING", drResp.GetNode().GetState())
	}
	waitUntil(t, 2*time.Second, "fake node receives NodeDrain", fn.Drained)

	listAfterDrain, err := env.mgr.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if listAfterDrain[0].IsAssignable() {
		t.Fatalf("drained node must NOT be assignable in buildq.NodeDirectory")
	}

	// Undrain/re-enable restores online + assignable.
	enResp, err := env.mgr.DrainBuildNode(ctx, "mem_admin", &v1.DrainBuildNodeRequest{
		NodeId: nodeID,
		Enable: true,
	})
	if err != nil {
		t.Fatalf("DrainBuildNode(enable): %v", err)
	}
	if enResp.GetNode().GetState() != v1.NodeState_NODE_STATE_ONLINE {
		t.Fatalf("re-enabled state = %v, want ONLINE", enResp.GetNode().GetState())
	}

	// Verify emitted `node.state` stream events on topic "hub" reduce cleanly through stream/reducers.ReduceHub.
	hubState := reducers.ReduceHub(reducers.NewHubState(), &v1.ServerFrame{
		Frame: &v1.ServerFrame_Snapshot{
			Snapshot: &v1.Snapshot{
				Topic: "hub",
				Seq:   0,
				State: &v1.Snapshot_Hub{Hub: &v1.HubSnapshot{}},
			},
		},
	})
	var eventCount int
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT seq, type, payload, at FROM event WHERE topic = 'hub' AND type = 'node.state' ORDER BY seq ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var seq, at int64
			var typ string
			var payload []byte
			if err := rows.Scan(&seq, &typ, &payload, &at); err != nil {
				return err
			}
			var ev v1.Event
			if err := proto.Unmarshal(payload, &ev); err != nil {
				return err
			}
			ev.Topic = "hub"
			ev.Seq = seq
			ev.Type = typ
			ev.At = at
			hubState = reducers.ReduceHub(hubState, &v1.ServerFrame{
				Frame: &v1.ServerFrame_Event{Event: &ev},
			})
			eventCount++
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("replay hub node.state events: %v", err)
	}
	if eventCount < 4 {
		t.Fatalf("expected >=4 node.state events, got %d", eventCount)
	}
	if len(hubState.Nodes) != 1 || hubState.Nodes[0].Name != "Mac Studio Heavy" || hubState.Nodes[0].State != v1.NodeState_NODE_STATE_ONLINE.String() {
		t.Fatalf("unexpected reduced hub node state: %+v", hubState.Nodes)
	}
}

func TestCertRenewalReconnectResumeLateResultAndSQLitePinnedAlert(t *testing.T) {
	// Uses default SQLite build_job query (Deps.PinnedJobCounter == nil) to verify production alert query!
	env := newTestEnv(t, nil, nil)
	ctx := context.Background()

	created, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Resilient Node",
		Os:   v1.NodeOs_NODE_OS_WINDOWS,
	})
	if err != nil {
		t.Fatal(err)
	}
	nodeID := created.GetNode().GetId()
	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: created.GetOneTimeToken(),
		Name:  "Resilient Node",
		OS:    OSWindows,
		Arch:  "amd64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Certificate renewal over mTLS replaces cert_sha256; old cert is refused, new cert works.
	env.clock.Advance(24 * time.Hour)
	renewed, err := RenewNodeCert(ctx, env.mgr.BaseURL(), creds, env.clock.Now)
	if err != nil {
		t.Fatalf("RenewNodeCert: %v", err)
	}
	if renewed.CertSHA256 == creds.CertSHA256 {
		t.Fatalf("expected renewed cert SHA to differ from old cert SHA")
	}
	oldFn := testkit.NewFakeNode(testkit.FakeNodeConfig{NodeID: nodeID, Name: "Resilient Node", Clock: env.clock.Now})
	if err := oldFn.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err == nil {
		oldFn.Disconnect()
		t.Fatalf("expected superseded old cert to be rejected after renewal")
	}

	// 2. Connect with renewed cert, test disk_low >= 85% and busy_local decline health reflection!
	dialNode := func(runningJobID string, diskFree, diskTotal int64) (*websocket.Conn, *v1.NodeWelcome) {
		ws, _, derr := websocket.Dial(ctx, env.mgr.WebSocketURL(), &websocket.DialOptions{
			Subprotocols: []string{ChannelSubprotocol},
			HTTPClient:   &http.Client{Transport: &http.Transport{TLSClientConfig: renewed.TLSConfig(env.clock.Now)}},
		})
		if derr != nil {
			t.Fatalf("dial node: %v", derr)
		}
		raw, _ := proto.Marshal(&v1.NodeClientFrame{
			Frame: &v1.NodeClientFrame_Hello{
				Hello: &v1.NodeHello{
					NodeId:       nodeID,
					Version:      "1.0.0",
					BootId:       "boot_win_1",
					Capabilities: []string{"windows:msbuild"},
					Resources: &v1.NodeResources{
						CpuCores:       8,
						MemBytes:       16 << 30,
						DiskFreeBytes:  diskFree,
						DiskTotalBytes: diskTotal,
						NodeTimeMs:     env.clock.Now().UTC().UnixMilli(),
					},
					RunningJobId: runningJobID,
				},
			},
		})
		if werr := ws.Write(ctx, websocket.MessageBinary, raw); werr != nil {
			t.Fatalf("write hello: %v", werr)
		}
		_, respRaw, rerr := ws.Read(ctx)
		if rerr != nil {
			t.Fatalf("read welcome: %v", rerr)
		}
		var sf v1.NodeServerFrame
		if uerr := proto.Unmarshal(respRaw, &sf); uerr != nil {
			t.Fatalf("unmarshal welcome: %v", uerr)
		}
		return ws, sf.GetWelcome()
	}

	// 90% disk used -> DiskLow=true -> IsAssignable()=false in NodeDirectory!
	wsDiskLow, _ := dialNode("", 10<<30, 100<<30)
	list, err := env.mgr.ListNodes(ctx)
	if err != nil || len(list) != 1 || !list[0].DiskLow || list[0].IsAssignable() {
		t.Fatalf("expected disk_low node to be non-assignable, got %+v (err=%v)", list, err)
	}
	_ = wsDiskLow.Close(websocket.StatusNormalClosure, "bye")

	// Healthy disk (50% free) -> online and assignable!
	ws1, _ := dialNode("", 50<<30, 100<<30)
	waitUntil(t, 2*time.Second, "node healthy online", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, nodeID)
		return err == nil && rec.State == StateOnline && !rec.Meta.DiskLow
	})

	// 3. Reconnect mid-job within 120s grace resumes log sequence without interrupting the job!
	dispCh := make(chan *DispatchedJob, 1)
	go func() {
		dj, derr := env.mgr.DispatchJob(ctx, nodeID, DispatchRequest{
			JobID:    "job_resume_1",
			Kind:     buildq.KindWindows,
			Requires: []string{"windows:msbuild"},
		})
		if derr != nil {
			t.Errorf("DispatchJob: %v", derr)
			return
		}
		dispCh <- dj
	}()
	// Read offer, accept, send 1 log batch, receive ack, then drop connection!
	_, offerRaw, err := ws1.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var offerSF v1.NodeServerFrame
	_ = proto.Unmarshal(offerRaw, &offerSF)
	if offerSF.GetOffer().GetSpec().GetJobId() != "job_resume_1" {
		t.Fatalf("unexpected offer: %+v", offerSF.GetOffer())
	}
	accRaw, _ := proto.Marshal(&v1.NodeClientFrame{Frame: &v1.NodeClientFrame_Accept{Accept: &v1.JobAccept{JobId: "job_resume_1"}}})
	_ = ws1.Write(ctx, websocket.MessageBinary, accRaw)
	dj := <-dispCh

	logRaw, _ := proto.Marshal(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Log{
			Log: &v1.LogBatch{JobId: "job_resume_1", Seq: 7, Data: []byte("before drop\n"), Stream: v1.LogStream_LOG_STREAM_STDOUT},
		},
	})
	_ = ws1.Write(ctx, websocket.MessageBinary, logRaw)
	_, ackRaw, _ := ws1.Read(ctx)
	var ackSF v1.NodeServerFrame
	_ = proto.Unmarshal(ackRaw, &ackSF)
	if ackSF.GetAck().GetSeq() != 7 {
		t.Fatalf("expected ack seq 7, got %+v", ackSF.GetAck())
	}
	// Abruptly close socket and advance 60s (within 120s grace).
	_ = ws1.Close(websocket.StatusGoingAway, "network blip")
	waitUntil(t, 2*time.Second, "node offline after blip", func() bool {
		rec, _ := env.mgr.GetNodeRecord(ctx, nodeID)
		return rec.State == StateOffline
	})
	env.clock.Advance(60 * time.Second)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	if len(env.cbs.InterruptedList()) != 0 {
		t.Fatalf("job must not be interrupted at 60s grace")
	}

	// Reconnect within grace with RunningJobId="job_resume_1" -> ResumeLogSeq must equal 7!
	ws2, wel2 := dialNode("job_resume_1", 50<<30, 100<<30)
	if wel2.GetResumeLogSeq() != 7 {
		t.Fatalf("expected ResumeLogSeq=7 on mid-job reconnect, got %d", wel2.GetResumeLogSeq())
	}
	// Finish job cleanly after resume.
	resRaw, _ := proto.Marshal(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Result{
			Result: &v1.JobResult{JobId: "job_resume_1", ExitCode: 0, Outcome: v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED, Summary: "resumed ok"},
		},
	})
	_ = ws2.Write(ctx, websocket.MessageBinary, resRaw)
	select {
	case comp := <-dj.Done:
		if comp.Interrupted || comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED {
			t.Fatalf("resumed job unexpected completion: %+v", comp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for resumed job completion")
	}

	// 4. Late result after >120s interruption + SQLite build_job pinned-job alert (>5m offline).
	dispCh2 := make(chan *DispatchedJob, 1)
	go func() {
		dj2, derr := env.mgr.DispatchJob(ctx, nodeID, DispatchRequest{
			JobID:    "job_late_1",
			Kind:     buildq.KindWindows,
			Requires: []string{"windows:msbuild"},
		})
		if derr == nil {
			dispCh2 <- dj2
		}
	}()
	_, _, _ = ws2.Read(ctx) // offer
	acc2, _ := proto.Marshal(&v1.NodeClientFrame{Frame: &v1.NodeClientFrame_Accept{Accept: &v1.JobAccept{JobId: "job_late_1"}}})
	_ = ws2.Write(ctx, websocket.MessageBinary, acc2)
	dj2 := <-dispCh2
	_ = ws2.Close(websocket.StatusGoingAway, "long outage")
	waitUntil(t, 2*time.Second, "node offline for long outage", func() bool {
		rec, _ := env.mgr.GetNodeRecord(ctx, nodeID)
		return rec.State == StateOffline
	})

	// Seed a real Queued build_job pinned to nodeID in SQLite build_job table.
	if err := env.st.Tx(ctx, func(w *store.Writer) error {
		nowMs := env.clock.Now().UnixMilli()
		_, err := w.ExecContext(ctx, `
			INSERT INTO build_job (id, kind, priority, state, enqueued_at, cmd, timeout_s, route, node_id)
			VALUES ('job_pinned_q1', 'windows', 'normal', 'Queued', ?, 'dotnet build', 1800, ?, ?)`,
			nowMs, buildq.RouteNodePrefix+nodeID, nodeID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Advance 6 minutes -> interrupts job_late_1 (>120s) AND raises node_offline alert via SQLite query (>5m)!
	env.clock.Advance(6 * time.Minute)
	if err := env.mgr.EvaluateLiveness(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case comp := <-dj2.Done:
		if !comp.Interrupted {
			t.Fatalf("expected job_late_1 Interrupted")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for job_late_1 interruption")
	}
	if raised := env.alerts.Raised(); len(raised) != 1 || raised[0].Kind != "node_offline" {
		t.Fatalf("expected SQLite-backed node_offline alert, got %+v", raised)
	}

	// Node finally returns with a late result for job_late_1 -> OnJobResult called with late=true!
	ws3, _ := dialNode("job_late_1", 50<<30, 100<<30)
	defer func() { _ = ws3.Close(websocket.StatusNormalClosure, "done") }()
	lateResRaw, _ := proto.Marshal(&v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Result{
			Result: &v1.JobResult{JobId: "job_late_1", ExitCode: 0, Outcome: v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED, Summary: "late pass"},
		},
	})
	_ = ws3.Write(ctx, websocket.MessageBinary, lateResRaw)
	waitUntil(t, 2*time.Second, "late result recorded with late=true", func() bool {
		env.cbs.mu.Lock()
		defer env.cbs.mu.Unlock()
		return env.cbs.lateResults["job_late_1"]
	})
}

func TestBusyLocalDeclineCancelJobAndListFilter(t *testing.T) {
	env := newTestEnv(t, nil, nil)
	ctx := context.Background()

	// Create two nodes (one stays pending, one enrolls & connects).
	pendingResp, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Pending Linux",
		Os:   v1.NodeOs_NODE_OS_LINUX,
	})
	if err != nil {
		t.Fatal(err)
	}
	activeResp, err := env.mgr.CreateBuildNode(ctx, "mem_admin", &v1.CreateBuildNodeTokenRequest{
		Name: "Interactive Mac",
		Os:   v1.NodeOs_NODE_OS_MACOS,
	})
	if err != nil {
		t.Fatal(err)
	}
	activeID := activeResp.GetNode().GetId()

	creds, err := EnrollNode(ctx, env.mgr.BaseURL(), env.mgr.HubPin(), RegisterRequest{
		Token: activeResp.GetOneTimeToken(),
		Name:  "Interactive Mac",
		OS:    OSMacOS,
		Arch:  "arm64",
	}, env.clock.Now)
	if err != nil {
		t.Fatal(err)
	}

	fn := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Interactive Mac",
		Capabilities: []string{"xcode:27.2"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		Clock:        env.clock.Now,
	})
	if err := fn.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}
	defer fn.Disconnect()

	waitUntil(t, 2*time.Second, "node online and assignable", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, activeID)
		return err == nil && rec.State == StateOnline && rec.ToNodeInfo().IsAssignable() && len(rec.Meta.ReadyKinds) == 1
	})

	// ListBuildNodes filtered by state returns exact subset.
	onlyPending, err := env.mgr.ListBuildNodes(ctx, &v1.ListBuildNodesRequest{
		State: []v1.NodeState{v1.NodeState_NODE_STATE_PENDING},
	})
	if err != nil || len(onlyPending.GetNodes()) != 1 || onlyPending.GetNodes()[0].GetId() != pendingResp.GetNode().GetId() {
		t.Fatalf("filtered pending ListBuildNodes = %+v (err=%v)", onlyPending.GetNodes(), err)
	}

	// Queue a busy_local decline plan: hub must reject dispatch with ErrJobDeclined and mark BusyLocal=true.
	fn.EnqueuePlan(
		testkit.FakeNodeJobPlan{DeclineReason: "busy_local"},
		testkit.FakeNodeJobPlan{
			LogChunks:  []string{"running...\n", "still running...\n"},
			ChunkDelay: 2 * time.Second,
		},
	)
	if _, err := env.mgr.DispatchJob(ctx, activeID, DispatchRequest{
		JobID:    "job_busy_decline",
		Kind:     buildq.KindCompile,
		Requires: []string{"xcode:27.2"},
	}); !errors.Is(err, ErrJobDeclined) {
		t.Fatalf("busy_local decline err = %v, want ErrJobDeclined", err)
	}

	// NodeInfo now reports BusyLocal=true and IsAssignable()=false; HealthSummary counts it unhealthy.
	infos, err := env.mgr.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var foundActive buildq.NodeInfo
	for _, info := range infos {
		if info.ID == activeID {
			foundActive = info
		}
	}
	if !foundActive.BusyLocal || foundActive.IsAssignable() {
		t.Fatalf("expected BusyLocal=true & non-assignable after busy_local decline, got %+v", foundActive)
	}
	summary, err := env.mgr.HealthSummary(ctx)
	if err != nil || summary.Online != 1 || summary.Unhealthy != 1 {
		t.Fatalf("unexpected HealthSummary: %+v (err=%v)", summary, err)
	}

	// Clear BusyLocal via reconnect/Ready and verify CancelJob cancels a running job cleanly!
	fn.Disconnect()
	fnClean := testkit.NewFakeNode(testkit.FakeNodeConfig{
		NodeID:       creds.NodeID,
		Name:         "Interactive Mac",
		Capabilities: []string{"xcode:27.2"},
		ReadyKinds:   []v1.JobKind{v1.JobKind_JOB_KIND_COMPILE},
		Clock:        env.clock.Now,
	})
	fnClean.SetDefaultPlan(testkit.FakeNodeJobPlan{
		LogChunks:  []string{"step 1\n", "step 2\n"},
		ChunkDelay: 2 * time.Second,
	})
	if err := fnClean.Connect(ctx, env.mgr.WebSocketURL(), creds.TLSConfig(env.clock.Now)); err != nil {
		t.Fatal(err)
	}
	defer fnClean.Disconnect()
	waitUntil(t, 2*time.Second, "node back online & assignable", func() bool {
		rec, err := env.mgr.GetNodeRecord(ctx, activeID)
		return err == nil && rec.ToNodeInfo().IsAssignable()
	})

	disp, err := env.mgr.DispatchJob(ctx, activeID, DispatchRequest{
		JobID:    "job_cancel_01",
		Kind:     buildq.KindCompile,
		Requires: []string{"xcode:27.2"},
	})
	if err != nil {
		t.Fatalf("DispatchJob(cancel): %v", err)
	}
	if err := env.mgr.CancelJob(ctx, "job_cancel_01", "user stopped"); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	select {
	case comp := <-disp.Done:
		if comp.Outcome != v1.NodeJobOutcome_NODE_JOB_OUTCOME_CANCELLED {
			t.Fatalf("cancelled job outcome = %v, want CANCELLED", comp.Outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancelled job completion")
	}
}
