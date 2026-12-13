package devaccounts_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/devaccounts"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
)

const (
	wp192FakeASCPEM = "-----BEGIN PRIVATE KEY-----\nWP192FAKEASCKEYMATERIAL0000000000000000000000000001\n-----END PRIVATE KEY-----"
	wp192FakePlaySA = `{"type":"service_account","private_key":"-----BEGIN PRIVATE KEY-----\nWP192FAKEPLAYKEY9999\n-----END PRIVATE KEY-----","client_email":"play-ci@guildhall-test.iam.gserviceaccount.com"}`
	wp192FakeToken  = "ghp_WP192DevinfoSecretToken9876543210ABCDEF"
)

// --- Fake signer RAM-disk runner proving key material never leaks & is wiped ---

type fakeRAMDiskRunner struct {
	mu      sync.Mutex
	calls   []string
	secrets map[string]string
}

func (r *fakeRAMDiskRunner) WithDecryptedCredential(ctx context.Context, devinfoPath string, fn func(ctx context.Context, material []byte) error) error {
	r.mu.Lock()
	r.calls = append(r.calls, devinfoPath)
	raw, ok := r.secrets[devinfoPath]
	r.mu.Unlock()
	if !ok {
		return fmt.Errorf("devinfo secret %q not found at pinned commit", devinfoPath)
	}
	buf := []byte(raw)
	defer secrets.ZeroBytes(buf)
	return fn(ctx, buf)
}

func (r *fakeRAMDiskRunner) Calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// --- Local real Git Smart HTTP + SSH servers for WP-192 (d) ---

type localGitHTTPServer struct {
	mu       sync.RWMutex
	repos    map[string]string
	rwTokens map[string]bool
	roTokens map[string]bool
	srv      *httptest.Server
	caFile   string
}

func newLocalGitHTTPServer(t *testing.T, useTLS bool) *localGitHTTPServer {
	t.Helper()
	g := &localGitHTTPServer{
		repos:    make(map[string]string),
		rwTokens: make(map[string]bool),
		roTokens: make(map[string]bool),
	}
	h := http.HandlerFunc(g.serveHTTP)
	if useTLS {
		g.srv = httptest.NewTLSServer(h)
		caPath := filepath.Join(t.TempDir(), "ca.pem")
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: g.srv.Certificate().Raw})
		if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
			t.Fatalf("write CA pem: %v", err)
		}
		g.caFile = caPath
	} else {
		g.srv = httptest.NewServer(h)
	}
	t.Cleanup(func() { g.srv.Close() })
	return g
}

func (g *localGitHTTPServer) AddRepo(t *testing.T, urlPath string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "bare-devinfo.git")
	runGitTest(t, "", "init", "--bare", "-q", bare)
	g.mu.Lock()
	g.repos[urlPath] = bare
	g.mu.Unlock()
	return bare
}

func (g *localGitHTTPServer) SetTokens(rw, ro []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rwTokens = make(map[string]bool, len(rw))
	for _, tok := range rw {
		g.rwTokens[tok] = true
	}
	g.roTokens = make(map[string]bool, len(ro))
	for _, tok := range ro {
		g.roTokens[tok] = true
	}
}

func (g *localGitHTTPServer) HTTPClient() *http.Client {
	if g.caFile == "" {
		return g.srv.Client()
	}
	pool := x509.NewCertPool()
	pool.AddCert(g.srv.Certificate())
	tr := g.srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.RootCAs = pool
	return &http.Client{Transport: tr, Timeout: 15 * time.Second}
}

func (g *localGitHTTPServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	_, pass, ok := r.BasicAuth()
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="devinfo"`)
		http.Error(w, "auth required", http.StatusUnauthorized)
		return
	}
	g.mu.RLock()
	isRW := g.rwTokens[pass]
	isRO := g.roTokens[pass]
	g.mu.RUnlock()
	if !isRW && !isRO {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}

	var repoKey, service string
	var isInfoRefs bool
	switch {
	case strings.HasSuffix(r.URL.Path, "/info/refs"):
		repoKey = strings.TrimSuffix(r.URL.Path, "/info/refs")
		service = r.URL.Query().Get("service")
		isInfoRefs = true
	case strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
		repoKey = strings.TrimSuffix(r.URL.Path, "/git-upload-pack")
		service = "git-upload-pack"
	case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
		repoKey = strings.TrimSuffix(r.URL.Path, "/git-receive-pack")
		service = "git-receive-pack"
	default:
		http.NotFound(w, r)
		return
	}
	if service == "git-receive-pack" && !isRW {
		http.Error(w, "read-only token cannot push", http.StatusForbidden)
		return
	}
	g.mu.RLock()
	bareDir, exists := g.repos[repoKey]
	g.mu.RUnlock()
	if !exists {
		http.NotFound(w, r)
		return
	}

	subCmd := strings.TrimPrefix(service, "git-")
	if isInfoRefs {
		cmd := exec.CommandContext(r.Context(), "git", subCmd, "--stateless-rpc", "--advertise-refs", bareDir)
		out, err := cmd.Output()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-advertisement", service))
		pkt := fmt.Sprintf("# service=%s\n", service)
		_, _ = fmt.Fprintf(w, "%04x%s0000", len(pkt)+4, pkt)
		_, _ = w.Write(out)
		return
	}

	var body io.Reader = r.Body
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, "bad gzip", http.StatusBadRequest)
			return
		}
		defer func() { _ = gz.Close() }()
		body = gz
	}
	cmd := exec.CommandContext(r.Context(), "git", subCmd, "--stateless-rpc", bareDir)
	cmd.Stdin = body
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		http.Error(w, fmt.Sprintf("git %s failed: %v %s", subCmd, err, errBuf.String()), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-result", service))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(outBuf.Bytes())
}

type localGitSSHServer struct {
	mu       sync.RWMutex
	hostKey  ssh.Signer
	repos    map[string]string
	rwKeys   map[string]bool
	listener net.Listener
	wg       sync.WaitGroup
}

func newLocalGitSSHServer(t *testing.T) *localGitSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ssh host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh host signer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh: %v", err)
	}
	s := &localGitSSHServer{
		hostKey:  hostSigner,
		repos:    make(map[string]string),
		rwKeys:   make(map[string]bool),
		listener: ln,
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() {
		_ = s.listener.Close()
		s.wg.Wait()
	})
	return s
}

func (s *localGitSSHServer) Addr() string { return s.listener.Addr().String() }

func (s *localGitSSHServer) AddRepo(t *testing.T, path string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "ssh-devinfo.git")
	runGitTest(t, "", "init", "--bare", "-q", bare)
	s.mu.Lock()
	s.repos[path] = bare
	s.mu.Unlock()
	return bare
}

func (s *localGitSSHServer) AllowPublicKey(t *testing.T, pubAuthorized string) {
	t.Helper()
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pubAuthorized))
	if err != nil {
		t.Fatalf("parse ssh authorized key: %v", err)
	}
	s.mu.Lock()
	s.rwKeys[ssh.FingerprintSHA256(pub)] = true
	s.mu.Unlock()
}

func (s *localGitSSHServer) RotateHostKey(t *testing.T) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("rotate ssh host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh host signer: %v", err)
	}
	s.mu.Lock()
	s.hostKey = signer
	s.mu.Unlock()
}

func (s *localGitSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *localGitSSHServer) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	s.mu.RLock()
	hk := s.hostKey
	s.mu.RUnlock()

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			fp := ssh.FingerprintSHA256(key)
			s.mu.RLock()
			ok := s.rwKeys[fp]
			s.mu.RUnlock()
			if !ok {
				return nil, errors.New("public key rejected")
			}
			return &ssh.Permissions{Extensions: map[string]string{"fp": fp}}, nil
		},
	}
	cfg.AddHostKey(hk)
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "unknown channel type")
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(ch, chReqs)
	}
}

func (s *localGitSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer func() { _ = ch.Close() }()
	for req := range reqs {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		if len(req.Payload) < 4 {
			_ = req.Reply(false, nil)
			return
		}
		cmdLen := binary.BigEndian.Uint32(req.Payload[:4])
		if int(4+cmdLen) > len(req.Payload) {
			_ = req.Reply(false, nil)
			return
		}
		cmdLine := string(req.Payload[4 : 4+cmdLen])
		parts := strings.Fields(cmdLine)
		if len(parts) < 2 {
			_ = req.Reply(false, nil)
			return
		}
		gitCmd := parts[0]
		repoArg := strings.Trim(parts[1], "'\"")
		if gitCmd != "git-upload-pack" && gitCmd != "git-receive-pack" {
			_ = req.Reply(false, nil)
			return
		}
		s.mu.RLock()
		bareDir, ok := s.repos[repoArg]
		s.mu.RUnlock()
		if !ok {
			_ = req.Reply(false, nil)
			return
		}
		_ = req.Reply(true, nil)
		cmd := exec.Command(gitCmd, bareDir)
		cmd.Stdin = ch
		cmd.Stdout = ch
		cmd.Stderr = ch.Stderr()
		exitCode := uint32(0)
		if err := cmd.Run(); err != nil {
			exitCode = 1
		}
		var status [4]byte
		binary.BigEndian.PutUint32(status[:], exitCode)
		_, _ = ch.SendRequest("exit-status", false, status[:])
		return
	}
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

// --- WP-192 full integration test harness ---

type wp192Env struct {
	t            *testing.T
	dir          string
	remoteFile   string
	clock        *testkit.FakeClock
	st           *store.Store
	auditLog     *audit.Log
	alertsSvc    *alerts.Service
	secretsStore *secrets.Store
	settingsReg  *settings.Registry
	policyEng    *policy.Engine
	idSvc        *identity.Service
	winSvc       *signer.WindowsSigningService
	fakeASC      *testkit.FakeAppStoreConnect
	fakePlay     *testkit.FakeAndroidPublisher
	fakeGH       *testkit.FakeGitHub
	ramDisk      *fakeRAMDiskRunner
	ghMutations  atomic.Int64
	svc          *devaccounts.Service
	rpc          *devaccounts.SigningHandler
}

type memKeychain struct{ key []byte }

func (m memKeychain) LoadMasterKey(context.Context) ([]byte, error) {
	cp := make([]byte, len(m.key))
	copy(cp, m.key)
	return cp, nil
}

type idAuditAdapter struct{ log *audit.Log }

func (a idAuditAdapter) Record(ctx context.Context, ev identity.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

func newWP192Env(t *testing.T, httpClient *http.Client, gitCAFile string) *wp192Env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	clock := testkit.NewClock(time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(dir, "db", "hub.sqlite"),
		CacheSizeBytes: 8 << 20,
		Now:            clock.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditLog, err := audit.Open(st, audit.Options{
		Dir:          filepath.Join(dir, "audit"),
		SegmentFsync: -1,
		Now:          clock.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = auditLog.Close() })

	alertsSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		Audit: alerts.NewAuditLogSink(auditLog),
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatalf("open alerts: %v", err)
	}

	secretsStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(dir, "secrets"),
		Keychain: memKeychain{key: bytes.Repeat([]byte{0x42}, secrets.MasterKeySize)},
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secretsStore.Close() })

	idSvc, err := identity.New(ctx, st, identity.ServiceConfig{
		SessionKey: bytes.Repeat([]byte{0x11}, 32),
	}, identity.Deps{
		Audit: idAuditAdapter{log: auditLog},
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatalf("open identity: %v", err)
	}

	settingsReg, err := settings.New(st, settings.Options{
		AuditLog: auditLog,
		Roles:    idSvc,
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("open settings: %v", err)
	}

	policyEng, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   clock.Now,
	})
	if err != nil {
		t.Fatalf("open policy: %v", err)
	}

	winSvc, err := signer.NewWindowsSigningService(signer.WindowsSigningServiceOptions{
		Store:    st,
		Audit:    auditLog,
		Settings: settingsReg,
		Roles:    idSvc,
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("open windows signing service: %v", err)
	}

	// Seed members and roles: super_admin (owner), admin, release_manager, developer.
	nowMs := clock.Now().UTC().UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		members := []struct {
			id, openID, name, gh string
		}{
			{"mem_owner", "ou_owner", "Owner Chen", "owner-chen"},
			{"mem_admin", "ou_admin", "Admin Lin", "admin-lin"},
			{"mem_rm", "ou_rm", "RM Alice", "rm-alice"},
			{"mem_dev", "ou_dev", "Dev Bob", "dev-bob"},
		}
		for _, m := range members {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, language, github_login, status)
				VALUES (?, ?, ?, 'en', ?, 'active')`,
				m.id, m.openID, m.name, m.gh,
			); err != nil {
				return err
			}
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_owner', ?)`, nowMs); err != nil {
			return err
		}
		grants := []struct {
			memberID, role, scope string
		}{
			{"mem_owner", "super_admin", "all"},
			{"mem_admin", "admin", "all"},
			{"mem_rm", "release_manager", "all"},
			{"mem_dev", "developer", "project:prj_1"},
			{"mem_dev", "member", "all"},
		}
		for _, g := range grants {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
				VALUES (?, ?, ?, 'init', ?, 'test seed')`,
				g.memberID, g.role, g.scope, nowMs,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed members/roles: %v", err)
	}

	fakeASC := testkit.NewFakeAppStoreConnect()
	t.Cleanup(fakeASC.Close)

	fakePlay := testkit.NewFakeAndroidPublisher()
	t.Cleanup(fakePlay.Close)

	fakeGH := testkit.NewFakeGitHub(clock.Now)
	t.Cleanup(fakeGH.Close)

	env := &wp192Env{
		t:            t,
		dir:          dir,
		remoteFile:   filepath.Join(dir, "config", "devinfo-remote.json"),
		clock:        clock,
		st:           st,
		auditLog:     auditLog,
		alertsSvc:    alertsSvc,
		secretsStore: secretsStore,
		settingsReg:  settingsReg,
		policyEng:    policyEng,
		idSvc:        idSvc,
		winSvc:       winSvc,
		fakeASC:      fakeASC,
		fakePlay:     fakePlay,
		fakeGH:       fakeGH,
		ramDisk: &fakeRAMDiskRunner{
			secrets: map[string]string{
				"apple/asc/ci-app-manager.p8.sops":            wp192FakeASCPEM,
				"android/play/main-service-account.sops.json": wp192FakePlaySA,
			},
		},
	}

	// Wrap FakeGitHub behind a spy proxy to PROVE zero write/mutation HTTP calls hit GitHub teams!
	ghProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			env.ghMutations.Add(1)
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, fakeGH.URL()+r.URL.RequestURI(), r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(ghProxy.Close)

	ascChecker := devaccounts.NewHTTPASCChecker(devaccounts.HTTPASCCheckerConfig{
		BaseURL: fakeASC.URL(),
		RAMDisk: env.ramDisk,
	})
	playChecker := devaccounts.NewHTTPPlayChecker(devaccounts.HTTPPlayCheckerConfig{
		BaseURL: fakePlay.URL(),
		RAMDisk: env.ramDisk,
	})
	ghTeamReader := devaccounts.NewHTTPGitHubTeamReader(ghProxy.URL, nil, nil)

	svc, err := devaccounts.New(devaccounts.Config{
		HubRoot:         dir,
		Store:           st,
		Settings:        settingsReg,
		Secrets:         secretsStore,
		Policy:          policyEng,
		Audit:           devaccounts.NewAuditSink(auditLog),
		Alerts:          devaccounts.NewAlertsServiceRaiser(alertsSvc),
		ASCChecker:      ascChecker,
		PlayChecker:     playChecker,
		WindowsProvider: devaccounts.NewWindowsSigningServiceAdapter(winSvc),
		GitHubTeams:     ghTeamReader,
		ReleaseManagers: devaccounts.NewIdentityReleaseManagerLister(idSvc, st),
		HTTPClient:      httpClient,
		GitCAFile:       gitCAFile,
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatalf("new devaccounts service: %v", err)
	}
	env.svc = svc
	env.rpc = devaccounts.NewSigningHandler(svc)
	return env
}

func ctxAs(memberID string, client identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		ClientKind: client,
	})
}

func extractErrorDetail(t *testing.T, err error) *v1.ErrorDetail {
	t.Helper()
	var ce *connect.Error
	if !errors.As(err, &ce) {
		t.Fatalf("expected *connect.Error, got %T (%v)", err, err)
	}
	det, _ := api.ExtractErrorDetail(ce)
	return det
}

func assertAuditChainOK(t *testing.T, st *store.Store) {
	t.Helper()
	rep, err := audit.Verify(context.Background(), st)
	if err != nil {
		t.Fatalf("audit.Verify error: %v", err)
	}
	if !rep.OK {
		t.Fatalf("audit.Verify not OK: %+v", rep)
	}
}

func assertNoSecretLeaks(t *testing.T, env *wp192Env, extras ...string) {
	t.Helper()
	ctx := context.Background()
	needles := []string{
		"WP192FAKEASCKEYMATERIAL",
		"WP192FAKEPLAYKEY9999",
		wp192FakeToken,
		"BEGIN OPENSSH PRIVATE KEY",
	}
	var corpus strings.Builder
	for _, s := range extras {
		corpus.WriteString(s)
		corpus.WriteByte('\n')
	}

	if b, err := os.ReadFile(env.remoteFile); err == nil {
		corpus.Write(b)
		corpus.WriteByte('\n')
	}

	tables := []struct {
		query string
	}{
		{`SELECT COALESCE(fields_json,'') || ' ' || COALESCE(last_check_result,'') FROM developer_account`},
		{`SELECT COALESCE(action,'') || ' ' || COALESCE(target,'') || ' ' || COALESCE(details,'') FROM audit`},
		{`SELECT COALESCE(type,'') || ' ' || CAST(payload AS TEXT) FROM event`},
		{`SELECT COALESCE(kind,'') || ' ' || COALESCE(params_json,'') || ' ' || COALESCE(note,'') FROM alert`},
		{`SELECT COALESCE(key,'') || ' ' || COALESCE(value_json,'') FROM hub_setting`},
	}
	_ = env.st.Read(ctx, func(r *store.Reader) error {
		for _, tbl := range tables {
			rows, err := r.QueryContext(ctx, tbl.query)
			if err != nil {
				t.Fatalf("scan %s: %v", tbl.query, err)
			}
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					_ = rows.Close()
					return err
				}
				corpus.WriteString(line)
				corpus.WriteByte('\n')
			}
			_ = rows.Close()
		}
		return nil
	})

	haystack := corpus.String()
	for _, needle := range needles {
		if strings.Contains(haystack, needle) {
			t.Fatalf("SECRET LEAK DETECTED: found %q in persisted state / RPC responses!", needle)
		}
	}
}

// TestWP192_AppleLifecycleCheckConfirmResetAndRevoked proves WP-192 Acceptance (a) & (f):
//   - Apple fields saved -> status "configured"
//   - Valid fake ASC check passes (via RAM-disk port, read-only GET certificates + bundleIds)
//   - Confirm records confirmed_by + confirmed_at
//   - Editing a field on a confirmed account resets status back to "configured" and clears confirmer
//   - Revoked fake ASC key fails with API error text -> status "failed" & Confirm refused (check_required)
//   - Stale check (>24h) refused with check_stale
//   - Raw PEM key pasted in asc_api_key_path refused
func TestWP192_AppleLifecycleCheckConfirmResetAndRevoked(t *testing.T) {
	env := newWP192Env(t, nil, "")
	rmCtx := ctxAs("mem_rm", identity.ClientKindMacOS)

	// Guard: raw PEM private key in asc_api_key_path MUST be refused.
	if _, err := env.rpc.SaveDeveloperAccount(rmCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE,
		Fields: &v1.SaveDeveloperAccountRequest_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION,
				TeamId:               "TEAMFAKE01",
				AccountHolderName:    "Owner Chen",
				AccountHolderAppleId: "owner@guildhall.example",
				AscApiKeyPath:        wp192FakeASCPEM,
			},
		},
	}); err == nil {
		t.Fatal("expected SaveDeveloperAccount to reject raw PEM key in asc_api_key_path")
	}

	// 1. Save Apple account -> status "configured" ("Saved, not checked").
	saveResp, err := env.rpc.SaveDeveloperAccount(rmCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE,
		Fields: &v1.SaveDeveloperAccountRequest_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION,
				TeamId:               "TEAMFAKE01",
				AccountHolderName:    "Owner Chen",
				AccountHolderAppleId: "owner@guildhall.example",
				AscApiKeyPath:        "apple/asc/ci-app-manager.p8.sops",
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveDeveloperAccount Apple: %v", err)
	}
	acct := saveResp.GetAccount()
	if acct.GetStatus() != v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIGURED {
		t.Fatalf("after save status = %v, want CONFIGURED", acct.GetStatus())
	}

	// Confirm before any check MUST fail with check_required.
	_, err = env.rpc.ConfirmDeveloperAccount(rmCtx, &v1.ConfirmDeveloperAccountRequest{Id: acct.GetId()})
	if err == nil {
		t.Fatal("expected ConfirmDeveloperAccount before check to be refused")
	}
	if det := extractErrorDetail(t, err); det == nil || det.GetReason() != devaccounts.ReasonCheckRequired {
		t.Fatalf("expected reason check_required, got %+v", det)
	}

	// 2. Check access with valid fake ASC key -> passes via RAM disk, read-only calls only!
	chkResp, err := env.rpc.CheckDeveloperAccount(rmCtx, &v1.CheckDeveloperAccountRequest{Id: acct.GetId()})
	if err != nil {
		t.Fatalf("CheckDeveloperAccount Apple: %v", err)
	}
	if chkResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected PASSED check, got %+v", chkResp.GetResult())
	}
	reqs := env.fakeASC.RecordedRequests()
	if len(reqs) != 2 || reqs[0] != "GET /v1/certificates" || reqs[1] != "GET /v1/bundleIds" {
		t.Fatalf("unexpected ASC requests = %v, want strictly read-only GET certificates + bundleIds", reqs)
	}
	if calls := env.ramDisk.Calls(); len(calls) != 1 || calls[0] != "apple/asc/ci-app-manager.p8.sops" {
		t.Fatalf("expected RAM-disk check call for asc key path, got %v", calls)
	}

	// 3. Confirm succeeds and records confirmer + timestamp.
	confResp, err := env.rpc.ConfirmDeveloperAccount(rmCtx, &v1.ConfirmDeveloperAccountRequest{Id: acct.GetId()})
	if err != nil {
		t.Fatalf("ConfirmDeveloperAccount: %v", err)
	}
	confAcct := confResp.GetAccount()
	if confAcct.GetStatus() != v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIRMED {
		t.Fatalf("after confirm status = %v, want CONFIRMED", confAcct.GetStatus())
	}
	if confAcct.GetConfirmedBy().GetMemberId() != "mem_rm" || confAcct.ConfirmedAt == nil {
		t.Fatalf("unexpected confirmed_by/at: %+v", confAcct)
	}

	// 4. Editing a field on a confirmed account MUST reset status back to CONFIGURED!
	editResp, err := env.rpc.SaveDeveloperAccount(rmCtx, &v1.SaveDeveloperAccountRequest{
		Id:              proto.String(acct.GetId()),
		Platform:        v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE,
		ExpectedVersion: confAcct.GetVersion(),
		Fields: &v1.SaveDeveloperAccountRequest_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION,
				TeamId:               "TEAMFAKE01",
				AccountHolderName:    "Owner Chen Updated",
				AccountHolderAppleId: "owner@guildhall.example",
				AscApiKeyPath:        "apple/asc/ci-app-manager.p8.sops",
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveDeveloperAccount edit confirmed: %v", err)
	}
	if editResp.GetAccount().GetStatus() != v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIGURED {
		t.Fatalf("editing confirmed account should reset status to CONFIGURED, got %v", editResp.GetAccount().GetStatus())
	}
	if editResp.GetAccount().GetConfirmedBy() != nil || editResp.GetAccount().ConfirmedAt != nil {
		t.Fatalf("editing confirmed account should clear confirmed_by/at, got %+v", editResp.GetAccount())
	}

	// 5. Stale check (>24h) refuses confirm with check_stale!
	env.clock.Advance(25 * time.Hour)
	_, err = env.rpc.ConfirmDeveloperAccount(rmCtx, &v1.ConfirmDeveloperAccountRequest{Id: acct.GetId()})
	if det := extractErrorDetail(t, err); det == nil || det.GetReason() != devaccounts.ReasonCheckStale {
		t.Fatalf("expected reason check_stale after 25h, got %+v (err=%v)", det, err)
	}

	// 6. Revoked fake ASC key -> Check fails with API error text, status FAILED, Confirm refused!
	env.fakeASC.SetFailure(http.StatusUnauthorized, "API key has been revoked by Apple")
	failChk, err := env.rpc.CheckDeveloperAccount(rmCtx, &v1.CheckDeveloperAccountRequest{Id: acct.GetId()})
	if err != nil {
		t.Fatalf("CheckDeveloperAccount revoked key returned RPC error instead of failed TestResult: %v", err)
	}
	if failChk.GetResult().GetState() != v1.TestState_TEST_STATE_FAILED {
		t.Fatalf("expected FAILED check on revoked key, got %v", failChk.GetResult().GetState())
	}
	if !strings.Contains(failChk.GetResult().GetSummary(), "API key has been revoked by Apple") {
		t.Fatalf("expected ASC API error text in summary, got %q", failChk.GetResult().GetSummary())
	}
	if failChk.GetAccount().GetStatus() != v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_FAILED {
		t.Fatalf("expected account status FAILED, got %v", failChk.GetAccount().GetStatus())
	}
	_, err = env.rpc.ConfirmDeveloperAccount(rmCtx, &v1.ConfirmDeveloperAccountRequest{Id: acct.GetId()})
	if det := extractErrorDetail(t, err); det == nil || det.GetReason() != devaccounts.ReasonCheckRequired {
		t.Fatalf("expected ConfirmDeveloperAccount refused with check_required after failed check, got %+v", det)
	}

	// Verify audit chain integrity and zero secret leaks.
	assertAuditChainOK(t, env.st)
	assertNoSecretLeaks(t, env, saveResp.String(), chkResp.String(), confResp.String(), failChk.String())
}

// TestWP192_SigningGateUnconfirmedBlocksAndConfirmedPasses proves WP-192 Acceptance (b):
// Wiring devaccounts.Service directly as buildrun.DeveloperAccountChecker blocks a macOS `package`
// job with `developer_account_unconfirmed` + P19 link when unconfirmed, and allows it once confirmed!
func TestWP192_SigningGateUnconfirmedBlocksAndConfirmedPasses(t *testing.T) {
	ctx := context.Background()
	env := newWP192Env(t, nil, "")
	rmCtx := ctxAs("mem_rm", identity.ClientKindMacOS)

	// Save Apple account (status = configured, NOT confirmed).
	saveResp, err := env.rpc.SaveDeveloperAccount(rmCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE,
		Fields: &v1.SaveDeveloperAccountRequest_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION,
				TeamId:               "TEAMFAKE01",
				AccountHolderName:    "Owner Chen",
				AccountHolderAppleId: "owner@guildhall.example",
				AscApiKeyPath:        "apple/asc/ci-app-manager.p8.sops",
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveDeveloperAccount: %v", err)
	}

	// Seed a real build_job row + construct a real buildrun.Executor wired with env.svc as DevAccounts!
	seedJob := func(jobID string) {
		nowMs := env.clock.Now().UTC().UnixMilli()
		if err := env.st.Tx(ctx, func(w *store.Writer) error {
			_, err := w.ExecContext(ctx, `
				INSERT INTO build_job (id, kind, project_id, initiator_id, priority, state, enqueued_at, cmd, timeout_s, needs_signing)
				VALUES (?, 'package', 'prj_1', 'mem_dev', 'normal', 'Running', ?, 'true', 60, 1)`,
				jobID, nowMs,
			)
			return err
		}); err != nil {
			t.Fatalf("seed build_job %s: %v", jobID, err)
		}
	}

	execWork := filepath.Join(env.dir, "exec-work")
	if err := os.MkdirAll(execWork, 0o750); err != nil {
		t.Fatalf("mkdir exec-work: %v", err)
	}

	// Stub signer spec & preparer so confirmed job finishes cleanly after passing gate!
	fakeSpec := stubSpecProvider{spec: signer.SigningJobSpec{
		JobID:         "job_conf_ok",
		AppKey:        "demo-mac",
		Platform:      "macos",
		Kind:          "package",
		DevinfoCommit: "deadbeef00000000000000000000000000000001",
		ExportMethod:  "developer-id",
		BuildNumber:   1,
	}}
	fakePrep := &stubSignerPreparer{dir: env.dir}
	executor, err := buildrun.NewExecutor(buildrun.ExecutorConfig{
		WorkRoot: execWork,
		Signing: &buildrun.SigningConfig{
			DevAccounts:    env.svc, // LIVE WP-192 devaccounts.Service!
			Settings:       env.settingsReg,
			JobSpecs:       fakeSpec,
			Preparer:       fakePrep,
			SecurityRunner: &stubSecurityRunner{},
			AppleHomeDir:   filepath.Join(env.dir, "apple-home"),
			Audit:          env.auditLog,
			Now:            env.clock.Now,
		},
	})
	if err != nil {
		t.Fatalf("NewExecutor: %v", err)
	}

	// 1. Unconfirmed Apple account MUST fail fast with developer_account_unconfirmed + P19 link!
	seedJob("job_unconf")
	var logBuf bytes.Buffer
	repUnconf := executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_unconf",
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{"-c", "echo ran"},
		Cmd:          "/bin/sh -c 'echo ran'",
		WorkDir:      execWork,
		TimeoutS:     30,
	}, buildrun.ExecutionHooks{
		OnLogChunk: func(_ context.Context, chunk buildq.LogChunk) error {
			logBuf.Write(chunk.Data)
			return nil
		},
		Signing: &buildrun.JobSigningHints{
			AppKey:       "demo-mac",
			Platform:     "macos",
			TeamID:       "TEAMFAKE01",
			ExportMethod: "developer-id",
		},
	})
	if repUnconf.EndReason != buildq.EndReasonDeveloperAccountUnconfirmed {
		t.Fatalf("unconfirmed Apple package job end_reason = %q, want %q (summary=%q)",
			repUnconf.EndReason, buildq.EndReasonDeveloperAccountUnconfirmed, repUnconf.Summary)
	}
	if !strings.Contains(logBuf.String(), devaccounts.LinkP19Signing) && !strings.Contains(repUnconf.Summary, "Developer info and signing") {
		t.Fatalf("expected P19 link/guidance in output, log=%q summary=%q", logBuf.String(), repUnconf.Summary)
	}
	if fakePrep.prepareCalls != 0 {
		t.Fatalf("signer.Prepare should NEVER be called when account is unconfirmed, got %d calls", fakePrep.prepareCalls)
	}

	// 2. Check & Confirm Apple account -> same package job passes the gate and succeeds!
	if _, err := env.rpc.CheckDeveloperAccount(rmCtx, &v1.CheckDeveloperAccountRequest{Id: saveResp.GetAccount().GetId()}); err != nil {
		t.Fatalf("CheckDeveloperAccount: %v", err)
	}
	if _, err := env.rpc.ConfirmDeveloperAccount(rmCtx, &v1.ConfirmDeveloperAccountRequest{Id: saveResp.GetAccount().GetId()}); err != nil {
		t.Fatalf("ConfirmDeveloperAccount: %v", err)
	}

	seedJob("job_conf_ok")
	repConf := executor.Execute(ctx, &buildq.ClaimedJob{
		JobID:        "job_conf_ok",
		Kind:         buildq.KindPackage,
		NeedsSigning: true,
		Tool:         "/bin/sh",
		Args:         []string{"-c", "echo signed-ok"},
		Cmd:          "/bin/sh -c 'echo signed-ok'",
		WorkDir:      execWork,
		TimeoutS:     30,
	}, buildrun.ExecutionHooks{
		Signing: &buildrun.JobSigningHints{
			AppKey:       "demo-mac",
			Platform:     "macos",
			TeamID:       "TEAMFAKE01",
			ExportMethod: "developer-id",
		},
	})
	if repConf.State != buildq.StateSucceeded {
		t.Fatalf("confirmed Apple package job state = %q (end_reason=%q summary=%q), want Succeeded",
			repConf.State, repConf.EndReason, repConf.Summary)
	}
	if fakePrep.prepareCalls != 1 {
		t.Fatalf("expected 1 signer.Prepare call after confirmation, got %d", fakePrep.prepareCalls)
	}
}

type stubSpecProvider struct {
	spec signer.SigningJobSpec
}

func (p stubSpecProvider) GetSigningJobSpec(_ context.Context, jobID string) (signer.SigningJobSpec, error) {
	s := p.spec
	s.JobID = jobID
	return s, nil
}

type stubSignerPreparer struct {
	dir          string
	prepareCalls int
}

func (s *stubSignerPreparer) Prepare(_ context.Context, req signer.PrepareRequest) (*signer.PrepareResult, error) {
	s.prepareCalls++
	mount := filepath.Join(s.dir, "ramdisk-"+req.JobID)
	_ = os.MkdirAll(mount, 0o700)
	return &signer.PrepareResult{
		JobID:        req.JobID,
		AppKey:       req.AppKey,
		Kind:         req.Kind,
		MountPoint:   mount,
		SessionState: "ready",
	}, nil
}

func (s *stubSignerPreparer) Cleanup(_ context.Context, req signer.CleanupRequest) (*signer.CleanupResult, error) {
	return &signer.CleanupResult{JobID: req.JobID, State: "cleaned", RAMDiskDetached: true, KeychainDeleted: true}, nil
}

type stubSecurityRunner struct{}

func (*stubSecurityRunner) RunSecurity(_ context.Context, _ []byte, _ ...string) ([]byte, []byte, error) {
	return nil, nil, nil
}

func (*stubSecurityRunner) RunFastlaneMatch(_ context.Context, _ []string, _ ...string) ([]byte, []byte, error) {
	return nil, nil, nil
}

func (*stubSecurityRunner) RunCodesign(_ context.Context, _ []string, _ ...string) ([]byte, []byte, error) {
	return nil, nil, nil
}

// TestWP192_GooglePlayInternalToggleRequiresConfirmedAccount proves WP-192 Acceptance (c):
//   - distribution.android.play_internal defaults to false
//   - Attempting to enable Play internal testing while Google Play account is unconfirmed fails with a field error
//   - After CheckDeveloperAccount (against FakeAndroidPublisher) + ConfirmDeveloperAccount, enabling succeeds
//     and persists via internal/settings with a `setting.changed` audit row!
func TestWP192_GooglePlayInternalToggleRequiresConfirmedAccount(t *testing.T) {
	ctx := context.Background()
	env := newWP192Env(t, nil, "")
	rmCtx := ctxAs("mem_rm", identity.ClientKindMacOS)

	// Default distribution.android.play_internal MUST be false.
	initVal, err := settings.Get[bool](ctx, env.settingsReg, settings.KeyAndroidPlayInternal)
	if err != nil || initVal {
		t.Fatalf("default distribution.android.play_internal = (%v, %v), want (false, nil)", initVal, err)
	}

	// 1. Attempting to save Google Play account WITH play_internal_enabled=true before confirmation -> refused with field error!
	_, err = env.rpc.SaveDeveloperAccount(rmCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_GOOGLE_PLAY,
		Fields: &v1.SaveDeveloperAccountRequest_GooglePlay{
			GooglePlay: &v1.GooglePlayAccountFields{
				DeveloperAccountId:  "5551234567890",
				AccountOwner:        "Owner Chen",
				ServiceAccountPath:  "android/play/main-service-account.sops.json",
				PlayInternalEnabled: true,
				CheckPackage:        "com.guildhall.android",
			},
		},
	})
	if err == nil {
		t.Fatal("expected enabling play_internal_enabled on unconfirmed Google Play account to be refused")
	}
	det := extractErrorDetail(t, err)
	if det == nil || det.GetReason() != devaccounts.ReasonDeveloperAccountUnconfirmed || len(det.GetFieldErrors()) == 0 {
		t.Fatalf("expected developer_account_unconfirmed with field_errors, got %+v", det)
	}

	// 2. Save Google Play account with play_internal_enabled=false -> succeeds with status CONFIGURED.
	saveResp, err := env.rpc.SaveDeveloperAccount(rmCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_GOOGLE_PLAY,
		Fields: &v1.SaveDeveloperAccountRequest_GooglePlay{
			GooglePlay: &v1.GooglePlayAccountFields{
				DeveloperAccountId:  "5551234567890",
				AccountOwner:        "Owner Chen",
				ServiceAccountPath:  "android/play/main-service-account.sops.json",
				PlayInternalEnabled: false,
				CheckPackage:        "com.guildhall.android",
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveDeveloperAccount Google Play: %v", err)
	}
	playID := saveResp.GetAccount().GetId()

	// SetPlayInternalEnabled(true) while still configured (not confirmed) -> refused with field error!
	if _, err := env.svc.SetPlayInternalEnabled(ctx, devaccounts.SetPlayInternalInput{
		ActorID:    "mem_rm",
		ClientKind: identity.ClientKindMacOS,
		Enabled:    true,
	}); !errors.Is(err, devaccounts.ErrDeveloperAccountUnconfirmed) {
		t.Fatalf("SetPlayInternalEnabled while unconfirmed err = %v, want ErrDeveloperAccountUnconfirmed", err)
	}

	// 3. Check access (read-only Android Publisher GET) + Confirm!
	chkResp, err := env.rpc.CheckDeveloperAccount(rmCtx, &v1.CheckDeveloperAccountRequest{Id: playID})
	if err != nil {
		t.Fatalf("CheckDeveloperAccount Google Play: %v", err)
	}
	if chkResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected Play check PASSED, got %+v", chkResp.GetResult())
	}
	for _, r := range env.fakePlay.RecordedRequests() {
		if !strings.HasPrefix(r, "GET ") {
			t.Fatalf("expected strictly read-only Play API calls, saw %q", r)
		}
	}
	if _, err := env.rpc.ConfirmDeveloperAccount(rmCtx, &v1.ConfirmDeveloperAccountRequest{Id: playID}); err != nil {
		t.Fatalf("ConfirmDeveloperAccount Google Play: %v", err)
	}

	// 4. Now enabling Play internal testing succeeds & persists in internal/settings!
	if _, err := env.svc.SetPlayInternalEnabled(ctx, devaccounts.SetPlayInternalInput{
		ActorID:    "mem_rm",
		ClientKind: identity.ClientKindMacOS,
		Enabled:    true,
	}); err != nil {
		t.Fatalf("SetPlayInternalEnabled after confirm: %v", err)
	}
	liveVal, err := settings.Get[bool](ctx, env.settingsReg, settings.KeyAndroidPlayInternal)
	if err != nil || !liveVal {
		t.Fatalf("live distribution.android.play_internal = (%v, %v), want (true, nil)", liveVal, err)
	}

	// ListDeveloperAccounts reflects live play_internal_enabled = true.
	listResp, err := env.rpc.ListDeveloperAccounts(rmCtx, &v1.ListDeveloperAccountsRequest{})
	if err != nil || len(listResp.GetAccounts()) != 1 || !listResp.GetAccounts()[0].GetGooglePlay().GetPlayInternalEnabled() {
		t.Fatalf("ListDeveloperAccounts did not reflect live play_internal_enabled=true: %+v err=%v", listResp, err)
	}

	assertAuditChainOK(t, env.st)
	assertNoSecretLeaks(t, env, saveResp.String(), chkResp.String(), listResp.String())
}

// TestWP192_DevinfoRemote6ChecksAndGitHubTeamMirrorDrift proves WP-192 Acceptance (d):
//   - SaveDevinfoRemote (super_admin only) + ordered connectivity checks against local Git HTTP & SSH servers
//   - Verifies probe ref `refs/guildhall/connectivity-test/<ts>` is pushed and immediately deleted
//   - Verifies SSH host key pinning on first pass and failure on host key rotation mismatch
//   - GitHub team mirror ON with 1 extra member raises 1 `info` alert (`devinfo.mirror.drift` EN+ZH),
//     populates GetDevinfoRemote.drift_lines, audits `devinfo.drift_reported`, and makes ZERO mutations to GitHub!
func TestWP192_DevinfoRemote6ChecksAndGitHubTeamMirrorDrift(t *testing.T) {
	ctx := context.Background()
	gitHTTP := newLocalGitHTTPServer(t, true)
	bareDir := gitHTTP.AddRepo(t, "/org/guild-devinfo.git")
	gitHTTP.SetTokens([]string{wp192FakeToken}, []string{"ro_token_only"})

	env := newWP192Env(t, gitHTTP.HTTPClient(), gitHTTP.caFile)
	ownerCtx := ctxAs("mem_owner", identity.ClientKindMacOS)
	adminCtx := ctxAs("mem_admin", identity.ClientKindMacOS)
	rmCtx := ctxAs("mem_rm", identity.ClientKindMacOS)

	remoteURL := gitHTTP.srv.URL + "/org/guild-devinfo.git"

	// Non-super_admin (admin / release_manager) MUST be refused SaveDevinfoRemote.
	if _, err := env.rpc.SaveDevinfoRemote(adminCtx, &v1.SaveDevinfoRemoteRequest{
		Url:      remoteURL,
		AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:    proto.String(wp192FakeToken),
	}); err == nil {
		t.Fatal("expected admin to be refused SaveDevinfoRemote (super_admin only)")
	}

	// Embedded credentials in URL MUST be refused.
	if _, err := env.rpc.SaveDevinfoRemote(ownerCtx, &v1.SaveDevinfoRemoteRequest{
		Url:      "https://alice:" + wp192FakeToken + "@github.com/org/guild-devinfo.git",
		AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:    proto.String(wp192FakeToken),
	}); err == nil {
		t.Fatal("expected embedded credentials in URL to be refused")
	}

	// 1. Save Devinfo Remote (HTTPS token + GitHub team mirror enabled).
	saveResp, err := env.rpc.SaveDevinfoRemote(ownerCtx, &v1.SaveDevinfoRemoteRequest{
		Url:      remoteURL,
		AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:    proto.String(wp192FakeToken),
		TeamMirror: &v1.TeamMirror{
			Enabled: true,
			Org:     "acme",
			Team:    "release-managers",
		},
	})
	if err != nil {
		t.Fatalf("SaveDevinfoRemote: %v", err)
	}
	if !saveResp.GetRemote().GetSecretSet() {
		t.Fatal("expected secret_set=true after saving HTTPS token")
	}

	// 2. TestDevinfoRemote (saved HTTPS) passes all ordered checks: dns -> tcp_tls -> auth -> read -> write!
	testResp, err := env.rpc.TestDevinfoRemote(rmCtx, &v1.TestDevinfoRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestDevinfoRemote HTTPS: %v", err)
	}
	if testResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected HTTPS TestDevinfoRemote PASSED, got %+v", testResp.GetResult())
	}
	wantHTTPSOrder := []string{devaccounts.CheckDNS, devaccounts.CheckTLS, devaccounts.CheckAuth, devaccounts.CheckRead, devaccounts.CheckWrite}
	if len(testResp.GetResult().GetChecks()) != len(wantHTTPSOrder) {
		t.Fatalf("expected %d checks, got %d", len(wantHTTPSOrder), len(testResp.GetResult().GetChecks()))
	}
	for i, wantKey := range wantHTTPSOrder {
		chk := testResp.GetResult().GetChecks()[i]
		if chk.GetKey() != wantKey || chk.GetState() != v1.CheckState_CHECK_STATE_PASS {
			t.Fatalf("check[%d] = (%s, %v), want (%s, PASS)", i, chk.GetKey(), chk.GetState(), wantKey)
		}
	}
	// Probe ref MUST have been deleted immediately on the bare Git server!
	refsOut := runGitTest(t, bareDir, "for-each-ref", "refs/guildhall/")
	if refsOut != "" {
		t.Fatalf("expected connectivity-test probe ref to be deleted, found: %q", refsOut)
	}

	// Read-only draft token passes dns, tcp_tls, auth, read and fails cleanly at write!
	roTest, err := env.rpc.TestDevinfoRemote(adminCtx, &v1.TestDevinfoRemoteRequest{
		UseSaved: false,
		Draft: &v1.GitRemoteDraft{
			Url:      remoteURL,
			AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
			Token:    "ro_token_only",
		},
	})
	if err != nil {
		t.Fatalf("TestDevinfoRemote read-only draft: %v", err)
	}
	if roTest.GetResult().GetState() != v1.TestState_TEST_STATE_FAILED {
		t.Fatalf("expected FAILED on read-only token, got %v", roTest.GetResult().GetState())
	}
	if last := roTest.GetResult().GetChecks()[4]; last.GetKey() != devaccounts.CheckWrite || last.GetState() != v1.CheckState_CHECK_STATE_FAIL {
		t.Fatalf("expected write check FAIL, got %+v", last)
	}

	// Bad auth draft fails at auth and marks read & write SKIPPED!
	badAuth, err := env.rpc.TestDevinfoRemote(adminCtx, &v1.TestDevinfoRemoteRequest{
		UseSaved: false,
		Draft: &v1.GitRemoteDraft{
			Url:      remoteURL,
			AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
			Token:    "wrong_token",
		},
	})
	if err != nil {
		t.Fatalf("TestDevinfoRemote bad auth: %v", err)
	}
	if badAuth.GetResult().GetChecks()[2].GetState() != v1.CheckState_CHECK_STATE_FAIL ||
		badAuth.GetResult().GetChecks()[3].GetState() != v1.CheckState_CHECK_STATE_SKIPPED ||
		badAuth.GetResult().GetChecks()[4].GetState() != v1.CheckState_CHECK_STATE_SKIPPED {
		t.Fatalf("expected auth FAIL + read/write SKIPPED, got %+v", badAuth.GetResult().GetChecks())
	}

	// 3. GitHub team mirror drift: Guild Hall has `rm-alice`; GitHub team has `rm-alice` + extra `stranger-eve`!
	env.fakeGH.AddTeamMembers("acme", "release-managers", []string{"rm-alice", "stranger-eve"})

	driftRep, err := env.svc.CheckTeamMirrorDrift(ctx)
	if err != nil {
		t.Fatalf("CheckTeamMirrorDrift: %v", err)
	}
	if !driftRep.Enabled || !driftRep.AlertRaised || len(driftRep.Items) != 1 {
		t.Fatalf("unexpected drift report: %+v", driftRep)
	}
	if driftRep.Items[0].Kind != "extra_in_team" || driftRep.Items[0].GitHubLogin != "stranger-eve" {
		t.Fatalf("unexpected drift item: %+v", driftRep.Items[0])
	}
	if !strings.Contains(driftRep.MessageEN, "GitHub team acme/release-managers differs from the release managers in Guild Hall:") ||
		!strings.Contains(driftRep.MessageEN, "Nothing was changed.") {
		t.Fatalf("EN drift message mismatch: %q", driftRep.MessageEN)
	}
	if !strings.Contains(driftRep.MessageZH, "GitHub 团队 acme/release-managers 与 Guild Hall 中的发布负责人不一致：") ||
		!strings.Contains(driftRep.MessageZH, "未做任何更改。") {
		t.Fatalf("ZH drift message mismatch: %q", driftRep.MessageZH)
	}
	// PROVE ZERO mutations were sent to GitHub!
	if muts := env.ghMutations.Load(); muts != 0 {
		t.Fatalf("expected ZERO mutations to GitHub team, saw %d write HTTP calls!", muts)
	}

	// Verify 1 `info` alert exists in SQLite `alert` table (raised strictly via alerts.Service!).
	var (
		alertCount int
		severity   string
		titleKey   string
		paramsJSON string
	)
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		if err := r.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert WHERE kind = 'devinfo_access_drift' AND resolved_at IS NULL`).Scan(&alertCount); err != nil {
			return err
		}
		return r.QueryRowContext(ctx, `SELECT severity, title_key, params_json FROM alert WHERE kind = 'devinfo_access_drift' AND resolved_at IS NULL LIMIT 1`).Scan(&severity, &titleKey, &paramsJSON)
	}); err != nil {
		t.Fatalf("query alert table: %v", err)
	}
	if alertCount != 1 || severity != "info" || titleKey != devaccounts.I18nMirrorDrift {
		t.Fatalf("drift alert = (count=%d severity=%q title_key=%q), want (1, info, %q)",
			alertCount, severity, titleKey, devaccounts.I18nMirrorDrift)
	}
	var params map[string]any
	if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil || params["message_zh"] == "" {
		t.Fatalf("expected bilingual params in alert, got %q", paramsJSON)
	}

	// GetDevinfoRemote carries the drift line.
	getRem, err := env.rpc.GetDevinfoRemote(rmCtx, &v1.GetDevinfoRemoteRequest{})
	if err != nil || len(getRem.GetRemote().GetDriftLines()) != 1 {
		t.Fatalf("expected 1 drift line on GetDevinfoRemote, got %+v err=%v", getRem, err)
	}

	// Clearing drift on GitHub resolves the info alert!
	env.fakeGH.AddTeamMembers("acme", "release-managers", []string{"rm-alice"})
	clearRep, err := env.svc.CheckTeamMirrorDrift(ctx)
	if err != nil || !clearRep.AlertCleared || len(clearRep.Items) != 0 {
		t.Fatalf("expected drift clear, got %+v err=%v", clearRep, err)
	}
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert WHERE kind = 'devinfo_access_drift' AND resolved_at IS NULL`).Scan(&alertCount)
	}); err != nil || alertCount != 0 {
		t.Fatalf("expected 0 open drift alerts after resolution, got %d (err=%v)", alertCount, err)
	}

	// 4. SSH deploy key generation + ssh_host_key check & pinning + rotation mismatch failure!
	sshSrv := newLocalGitSSHServer(t)
	sshBare := sshSrv.AddRepo(t, "/org/guild-devinfo.git")
	sshURL := fmt.Sprintf("ssh://git@%s/org/guild-devinfo.git", sshSrv.Addr())

	saveSSH, err := env.rpc.SaveDevinfoRemote(ownerCtx, &v1.SaveDevinfoRemoteRequest{
		Url:             sshURL,
		AuthKind:        v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY,
		GenerateSshKey:  true,
		ExpectedVersion: saveResp.GetRemote().GetVersion(),
	})
	if err != nil {
		t.Fatalf("SaveDevinfoRemote SSH: %v", err)
	}
	if !strings.HasPrefix(saveSSH.GetRemote().GetSshPublicKey(), "ssh-ed25519 ") {
		t.Fatalf("expected generated ssh-ed25519 public key, got %q", saveSSH.GetRemote().GetSshPublicKey())
	}
	sshSrv.AllowPublicKey(t, saveSSH.GetRemote().GetSshPublicKey())

	sshTest, err := env.rpc.TestDevinfoRemote(rmCtx, &v1.TestDevinfoRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestDevinfoRemote SSH: %v", err)
	}
	if sshTest.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected SSH TestDevinfoRemote PASSED, got %+v", sshTest.GetResult())
	}
	if sshTest.GetResult().GetChecks()[1].GetKey() != devaccounts.CheckHostKey ||
		sshTest.GetResult().GetChecks()[1].GetFacts()["pinned"] != "true" {
		t.Fatalf("expected ssh_host_key pinned=true on first pass, got %+v", sshTest.GetResult().GetChecks()[1])
	}
	if refs := runGitTest(t, sshBare, "for-each-ref", "refs/guildhall/"); refs != "" {
		t.Fatalf("expected SSH probe ref deleted, found %q", refs)
	}

	// Rotating SSH server host key MUST fail step 2 (`ssh_host_key`) and skip auth/read/write!
	sshSrv.RotateHostKey(t)
	sshMismatch, err := env.rpc.TestDevinfoRemote(rmCtx, &v1.TestDevinfoRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestDevinfoRemote SSH mismatch: %v", err)
	}
	if sshMismatch.GetResult().GetChecks()[1].GetKey() != devaccounts.CheckHostKey ||
		sshMismatch.GetResult().GetChecks()[1].GetState() != v1.CheckState_CHECK_STATE_FAIL ||
		sshMismatch.GetResult().GetChecks()[2].GetState() != v1.CheckState_CHECK_STATE_SKIPPED {
		t.Fatalf("expected ssh_host_key FAIL + auth SKIPPED on host key change, got %+v", sshMismatch.GetResult().GetChecks())
	}

	assertAuditChainOK(t, env.st)
	assertNoSecretLeaks(t, env, saveResp.String(), testResp.String(), saveSSH.String(), sshTest.String())
}

// TestWP192_RBACDesktopReadOnlyAndLiveWindowsSummary proves WP-192 Acceptance (e) & step 4:
//   - Ordinary developer is denied all developer account & devinfo remote RPCs
//   - H5 client can read ListDeveloperAccounts / GetDevinfoRemote, while mutations return desktop_required
//   - Windows summary reflects live `signing.windows.provider` from internal/settings / signer.WindowsSigningService
func TestWP192_RBACDesktopReadOnlyAndLiveWindowsSummary(t *testing.T) {
	ctx := context.Background()
	env := newWP192Env(t, nil, "")
	devCtx := ctxAs("mem_dev", identity.ClientKindMacOS)
	h5RmCtx := ctxAs("mem_rm", identity.ClientKindH5)
	adminCtx := ctxAs("mem_admin", identity.ClientKindMacOS)

	// 1. Ordinary developer denied view & write!
	if _, err := env.rpc.ListDeveloperAccounts(devCtx, &v1.ListDeveloperAccountsRequest{}); err == nil {
		t.Fatal("expected developer to be denied ListDeveloperAccounts")
	} else if det := extractErrorDetail(t, err); det == nil || det.GetReason() != devaccounts.ReasonRole {
		t.Fatalf("expected permission_denied/role for developer, got %+v", det)
	}
	if _, err := env.rpc.SaveDeveloperAccount(devCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE,
		Fields: &v1.SaveDeveloperAccountRequest_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION,
				TeamId:               "TEAMFAKE01",
				AccountHolderName:    "Owner Chen",
				AccountHolderAppleId: "owner@guildhall.example",
				AscApiKeyPath:        "apple/asc/ci-app-manager.p8.sops",
			},
		},
	}); err == nil {
		t.Fatal("expected developer to be denied SaveDeveloperAccount")
	}
	if _, err := env.rpc.GetDevinfoRemote(devCtx, &v1.GetDevinfoRemoteRequest{}); err == nil {
		t.Fatal("expected developer to be denied GetDevinfoRemote")
	}

	// 2. H5 client allowed read-only, refused mutations with desktop_required!
	if _, err := env.rpc.ListDeveloperAccounts(h5RmCtx, &v1.ListDeveloperAccountsRequest{}); err != nil {
		t.Fatalf("H5 release_manager should read ListDeveloperAccounts, got %v", err)
	}
	if _, err := env.rpc.SaveDeveloperAccount(h5RmCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE,
		Fields: &v1.SaveDeveloperAccountRequest_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION,
				TeamId:               "TEAMFAKE01",
				AccountHolderName:    "Owner Chen",
				AccountHolderAppleId: "owner@guildhall.example",
				AscApiKeyPath:        "apple/asc/ci-app-manager.p8.sops",
			},
		},
	}); err == nil {
		t.Fatal("expected H5 mutation to be refused with desktop_required")
	} else if det := extractErrorDetail(t, err); det == nil || det.GetReason() != devaccounts.ReasonDesktopRequired {
		t.Fatalf("expected desktop_required on H5 save, got %+v", det)
	}

	// 3. Admin can edit accounts (WP-192: release_manager & admin/super_admin edit, check, confirm).
	if _, err := env.rpc.SaveDeveloperAccount(adminCtx, &v1.SaveDeveloperAccountRequest{
		Platform: v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE,
		Fields: &v1.SaveDeveloperAccountRequest_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION,
				TeamId:               "TEAMFAKE01",
				AccountHolderName:    "Owner Chen",
				AccountHolderAppleId: "owner@guildhall.example",
				AscApiKeyPath:        "apple/asc/ci-app-manager.p8.sops",
			},
		},
	}); err != nil {
		t.Fatalf("admin SaveDeveloperAccount failed: %v", err)
	}

	// 4. Live Windows provider summary reflects internal/settings (`none` -> `self_signed_test`).
	winNone, err := env.svc.GetWindowsSummary(ctx, "mem_rm")
	if err != nil {
		t.Fatalf("GetWindowsSummary default: %v", err)
	}
	if winNone.Provider != settings.WindowsProviderNone || winNone.LabelKey != devaccounts.I18nWindowsLabelUnsigned || !winNone.Informational {
		t.Fatalf("unexpected default Windows summary: %+v", winNone)
	}

	entry, err := env.settingsReg.GetEntry(ctx, settings.KeyWindowsSigningProvider)
	if err != nil {
		t.Fatalf("GetEntry windows provider: %v", err)
	}
	if _, err := env.settingsReg.Set(ctx, settings.SetInput{
		Key:             settings.KeyWindowsSigningProvider,
		ValueJSON:       `"self_signed_test"`,
		ExpectedVersion: entry.Version,
		ActorID:         "mem_rm",
		Roles:           []identity.Role{identity.RoleReleaseManager},
	}); err != nil {
		t.Fatalf("set windows provider to self_signed_test: %v", err)
	}
	winTest, err := env.svc.GetWindowsSummary(ctx, "mem_rm")
	if err != nil {
		t.Fatalf("GetWindowsSummary self_signed_test: %v", err)
	}
	if winTest.Provider != settings.WindowsProviderSelfSignedTest || winTest.LabelKey != devaccounts.I18nWindowsLabelTestSigned || !winTest.Informational {
		t.Fatalf("unexpected self_signed_test Windows summary: %+v", winTest)
	}
	// Verify developer denied Windows summary too.
	if _, err := env.svc.GetWindowsSummary(ctx, "mem_dev"); !errors.Is(err, devaccounts.ErrPermissionDenied) {
		t.Fatalf("developer GetWindowsSummary err = %v, want ErrPermissionDenied", err)
	}

	// Verify audit chain OK (unused sql import guard: check audit rows > 0).
	var auditCount int
	if err := env.st.Read(ctx, func(r *store.Reader) error {
		var tmp sql.NullInt64
		_ = r.QueryRowContext(ctx, `SELECT MAX(seq) FROM audit`).Scan(&tmp)
		auditCount = int(tmp.Int64)
		return nil
	}); err != nil || auditCount == 0 {
		t.Fatalf("expected audit rows > 0, got %d (err=%v)", auditCount, err)
	}
	assertAuditChainOK(t, env.st)
}
