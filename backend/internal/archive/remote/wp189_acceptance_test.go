package remote_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/archive/remote"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/onduty"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/testkit"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// --- Test Fakes: Real Local Git Smart HTTP Server & Pure-Go SSH Git Server ---

type gitHTTPServer struct {
	mu       sync.RWMutex
	repos    map[string]string // "/repo.git" -> bare repo path on disk
	rwTokens map[string]bool
	roTokens map[string]bool
	offline  bool
	srv      *httptest.Server
	caFile   string
}

func newGitHTTPServer(t *testing.T, useTLS bool) *gitHTTPServer {
	t.Helper()
	g := &gitHTTPServer{
		repos:    make(map[string]string),
		rwTokens: make(map[string]bool),
		roTokens: make(map[string]bool),
	}
	handler := http.HandlerFunc(g.serveHTTP)
	if useTLS {
		g.srv = httptest.NewTLSServer(handler)
		cert := g.srv.Certificate()
		caPath := filepath.Join(t.TempDir(), "test-ca.pem")
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
			t.Fatalf("write test CA file: %v", err)
		}
		g.caFile = caPath
	} else {
		g.srv = httptest.NewServer(handler)
	}
	t.Cleanup(func() { g.srv.Close() })
	return g
}

func (g *gitHTTPServer) AddRepo(t *testing.T, urlPath string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "remote-"+strings.Trim(strings.ReplaceAll(urlPath, "/", "_"), "_"))
	runGitCmd(t, "", "init", "--bare", "-q", bare)
	g.mu.Lock()
	g.repos[urlPath] = bare
	g.mu.Unlock()
	return bare
}

func (g *gitHTTPServer) SetTokens(rw, ro []string) {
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

func (g *gitHTTPServer) SetOffline(v bool) {
	g.mu.Lock()
	g.offline = v
	g.mu.Unlock()
}

func (g *gitHTTPServer) URL() string { return g.srv.URL }

func (g *gitHTTPServer) HTTPClient() *http.Client {
	if g.caFile == "" {
		return g.srv.Client()
	}
	pool := x509.NewCertPool()
	pool.AddCert(g.srv.Certificate())
	tr := g.srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.RootCAs = pool
	return &http.Client{Transport: tr, Timeout: 15 * time.Second}
}

func (g *gitHTTPServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	offline := g.offline
	g.mu.RUnlock()
	if offline {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	// Authenticate Basic auth token (password holds token).
	_, pass, ok := r.BasicAuth()
	if !ok {
		w.Header().Set("WWW-Authenticate", `Basic realm="guildhall-git"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	g.mu.RLock()
	isRW := g.rwTokens[pass]
	isRO := g.roTokens[pass]
	g.mu.RUnlock()
	if !isRW && !isRO {
		w.Header().Set("WWW-Authenticate", `Basic realm="guildhall-git"`)
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}

	// Resolve repo and git smart HTTP operation.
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
	if service != "git-upload-pack" && service != "git-receive-pack" {
		http.Error(w, "unsupported service", http.StatusForbidden)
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
			http.Error(w, "git advertise-refs failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", fmt.Sprintf("application/x-%s-advertisement", service))
		w.Header().Set("Cache-Control", "no-cache")
		pkt := fmt.Sprintf("# service=%s\n", service)
		_, _ = fmt.Fprintf(w, "%04x%s0000", len(pkt)+4, pkt)
		_, _ = w.Write(out)
		return
	}

	var body io.Reader = r.Body
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, "bad gzip body", http.StatusBadRequest)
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

// Pure-Go in-process SSH Git server backed by real git-upload-pack / git-receive-pack.
type gitSSHServer struct {
	mu       sync.RWMutex
	hostKey  ssh.Signer
	repos    map[string]string // "/repo.git" -> bare repo path
	rwKeys   map[string]bool   // fingerprint -> true
	roKeys   map[string]bool   // fingerprint -> true
	listener net.Listener
	closed   bool
	wg       sync.WaitGroup
}

func newGitSSHServer(t *testing.T) *gitSSHServer {
	t.Helper()
	signer := mustGenerateHostSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh server: %v", err)
	}
	s := &gitSSHServer{
		hostKey:  signer,
		repos:    make(map[string]string),
		rwKeys:   make(map[string]bool),
		roKeys:   make(map[string]bool),
		listener: ln,
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() { s.Stop() })
	return s
}

func mustGenerateHostSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new ssh host signer: %v", err)
	}
	return signer
}

func (s *gitSSHServer) Addr() string { return s.listener.Addr().String() }

func (s *gitSSHServer) HostFingerprint() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return ssh.FingerprintSHA256(s.hostKey.PublicKey())
}

func (s *gitSSHServer) RotateHostKey(t *testing.T) string {
	t.Helper()
	next := mustGenerateHostSigner(t)
	s.mu.Lock()
	s.hostKey = next
	s.mu.Unlock()
	return ssh.FingerprintSHA256(next.PublicKey())
}

func (s *gitSSHServer) AddRepo(t *testing.T, urlPath string) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "ssh-remote-"+strings.Trim(strings.ReplaceAll(urlPath, "/", "_"), "_"))
	runGitCmd(t, "", "init", "--bare", "-q", bare)
	s.mu.Lock()
	s.repos[urlPath] = bare
	s.mu.Unlock()
	return bare
}

func (s *gitSSHServer) AuthorizeKey(t *testing.T, pubAuthorized string, writable bool) {
	t.Helper()
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(pubAuthorized))
	if err != nil {
		t.Fatalf("parse authorized key: %v", err)
	}
	fp := ssh.FingerprintSHA256(pub)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rwKeys, fp)
	delete(s.roKeys, fp)
	if writable {
		s.rwKeys[fp] = true
	} else {
		s.roKeys[fp] = true
	}
}

func (s *gitSSHServer) ClearAuthorizedKeys() {
	s.mu.Lock()
	s.rwKeys = make(map[string]bool)
	s.roKeys = make(map[string]bool)
	s.mu.Unlock()
}

func (s *gitSSHServer) Stop() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	_ = s.listener.Close()
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *gitSSHServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.handleConn(c)
		}(conn)
	}
}

func (s *gitSSHServer) handleConn(rawConn net.Conn) {
	defer func() { _ = rawConn.Close() }()

	s.mu.RLock()
	hostSigner := s.hostKey
	s.mu.RUnlock()

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			fp := ssh.FingerprintSHA256(key)
			s.mu.RLock()
			isRW := s.rwKeys[fp]
			isRO := s.roKeys[fp]
			s.mu.RUnlock()
			if !isRW && !isRO {
				return nil, fmt.Errorf("unauthorized ssh key %s", fp)
			}
			mode := "ro"
			if isRW {
				mode = "rw"
			}
			return &ssh.Permissions{Extensions: map[string]string{"mode": mode}}, nil
		},
	}
	cfg.AddHostKey(hostSigner)

	sc, chans, reqs, err := ssh.NewServerConn(rawConn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	go ssh.DiscardRequests(reqs)

	mode := "ro"
	if sc.Permissions != nil {
		mode = sc.Permissions.Extensions["mode"]
	}

	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			_ = newChan.Reject(ssh.UnknownChannelType, "unsupported channel")
			continue
		}
		ch, chReqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(ch, chReqs, mode)
	}
}

func (s *gitSSHServer) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request, mode string) {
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
		rawCmd := strings.TrimSpace(string(req.Payload[4 : 4+cmdLen]))
		_ = req.Reply(true, nil)

		exitCode := s.execGitCommand(ch, rawCmd, mode)
		var statusBuf [4]byte
		binary.BigEndian.PutUint32(statusBuf[:], uint32(exitCode))
		_, _ = ch.SendRequest("exit-status", false, statusBuf[:])
		return
	}
}

func (s *gitSSHServer) execGitCommand(ch ssh.Channel, rawCmd, mode string) int {
	// Parse `git-upload-pack '/repo.git'` or `git-receive-pack '/repo.git'`.
	parts := strings.SplitN(rawCmd, " ", 2)
	if len(parts) != 2 {
		_, _ = io.WriteString(ch.Stderr(), "invalid git command\n")
		return 1
	}
	verb := strings.TrimSpace(parts[0])
	repoArg := strings.Trim(strings.TrimSpace(parts[1]), "'\"")
	if !strings.HasPrefix(repoArg, "/") {
		repoArg = "/" + repoArg
	}
	if verb == "git-receive-pack" && mode != "rw" {
		_, _ = io.WriteString(ch.Stderr(), "permission denied: read-only deploy key\n")
		return 1
	}
	if verb != "git-upload-pack" && verb != "git-receive-pack" {
		_, _ = io.WriteString(ch.Stderr(), "unsupported command: "+verb+"\n")
		return 1
	}

	s.mu.RLock()
	bareDir, ok := s.repos[repoArg]
	s.mu.RUnlock()
	if !ok {
		_, _ = io.WriteString(ch.Stderr(), "repository not found: "+repoArg+"\n")
		return 1
	}

	subCmd := strings.TrimPrefix(verb, "git-")
	cmd := exec.Command("git", subCmd, bareDir)
	cmd.Stdin = ch
	cmd.Stdout = ch
	cmd.Stderr = ch.Stderr()
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return 1
	}
	return 0
}

// --- Shared Harness ---

type memKeychain struct{ key []byte }

func (m memKeychain) LoadMasterKey(context.Context) ([]byte, error) {
	cp := make([]byte, len(m.key))
	copy(cp, m.key)
	return cp, nil
}

type archiveTestEnv struct {
	t         *testing.T
	ctx       context.Context
	hubRoot   string
	clock     *testkit.FakeClock
	store     *store.Store
	secrets   *secrets.Store
	audit     *audit.Log
	policy    *policy.Engine
	twoperson *twoperson.Manager
	onduty    *onduty.Service
	alerts    *alerts.Service
	deleter   *cleanup.Deleter
	metrics   *metrics.Registry
	logBuf    *bytes.Buffer
	svc       *remote.Service
	rpc       *remote.AdminHandler
}

type archiveEnvOpts struct {
	twoSuperAdmins bool
	httpClient     *http.Client
	gitCAFile      string
	lookupHost     remote.LookupHostFunc
}

func newArchiveTestEnv(t *testing.T, opts archiveEnvOpts) *archiveTestEnv {
	t.Helper()
	ctx := context.Background()
	hubRoot := t.TempDir()
	clk := testkit.NewClock(time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC))

	st, err := store.Open(ctx, store.Options{
		Path:           filepath.Join(hubRoot, "db", "guild.db"),
		CacheSizeBytes: 8 << 20,
		Now:            clk.Now,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	auditDir := filepath.Join(hubRoot, "audit")
	aud, err := audit.Open(st, audit.Options{
		Dir:          auditDir,
		SegmentFsync: -1,
		Now:          clk.Now,
	})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	t.Cleanup(func() { _ = aud.Close() })

	masterKey := make([]byte, secrets.MasterKeySize)
	for i := range masterKey {
		masterKey[i] = byte(i + 1)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(hubRoot, "secrets"),
		Keychain: memKeychain{key: masterKey},
		Now:      clk.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = secStore.Close() })

	pol, err := policy.New(ctx, policy.Options{Store: st, Now: clk.Now})
	if err != nil {
		t.Fatalf("new policy: %v", err)
	}

	nowMs := clk.UnixMilli()
	err = st.Tx(ctx, func(w *store.Writer) error {
		for _, stmt := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO organization (id, name, kind, created_at) VALUES ('org_1', 'Guild Org', 'company', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_alpha', 'org_1', 'alpha', 'active', ?)`, []any{nowMs}},
			{`INSERT INTO project (id, org_id, name, stage, created_at) VALUES ('prj_beta', 'org_1', 'beta', 'active', ?)`, []any{nowMs}},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_sa1', 'ou_sa1', 'Owner SA1', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_admin', 'ou_admin', 'Plain Admin', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_onduty', 'ou_onduty', 'OnDuty Primary', 'en', 'active')`, nil},
			{`INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_member', 'ou_member', 'Regular Member', 'en', 'active')`, nil},
			{`INSERT INTO hub_owner (id, member_id, since) VALUES (1, 'mem_sa1', ?)`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_sa1', 'super_admin', 'all', 'seed', ?, 'owner')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_admin', 'admin', 'all', 'mem_sa1', ?, 'admin')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_onduty', 'developer', 'project:prj_alpha', 'mem_sa1', ?, 'dev')`, []any{nowMs}},
			{`INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_member', 'member', 'all', 'mem_sa1', ?, 'member')`, []any{nowMs}},
		} {
			if _, err := w.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
				return err
			}
		}
		if opts.twoSuperAdmins {
			if _, err := w.ExecContext(ctx, `INSERT INTO member (id, feishu_open_id, name, language, status) VALUES ('mem_sa2', 'ou_sa2', 'Second SA2', 'en', 'active')`); err != nil {
				return err
			}
			if _, err := w.ExecContext(ctx, `INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason) VALUES ('mem_sa2', 'super_admin', 'all', 'mem_sa1', ?, 'second sa')`, nowMs); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed db: %v", err)
	}

	tpMgr, err := twoperson.New(st, pol, twoperson.Options{
		Audit: twopersonAuditAdapter{log: aud},
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new twoperson: %v", err)
	}

	odSvc, err := onduty.New(st, onduty.Config{HubLocation: time.UTC}, onduty.Deps{
		Roles: onduty.NewPolicyRoleChecker(pol),
		Audit: onduty.NewAuditLogSink(aud),
		Now:   clk.Now,
	})
	if err != nil {
		t.Fatalf("new onduty: %v", err)
	}
	if _, err := odSvc.SaveOnDutyRoster(ctx, onduty.SaveRosterInput{
		ActorID:    "mem_sa1",
		ClientKind: string(identity.ClientKindMacOS),
		Roster: onduty.Roster{
			Name:                   "Primary Ops",
			Timezone:               "UTC",
			Rotation:               onduty.RotationWeekly,
			HandoffTime:            "00:00",
			Enabled:                true,
			WeeklyStartDate:        "2026-06-01",
			WeeklyPrimaryMemberIDs: []string{"mem_onduty"},
			WeeklyBackupMemberIDs:  []string{"mem_sa1"},
		},
	}); err != nil {
		t.Fatalf("save onduty roster: %v", err)
	}

	alSvc, err := alerts.New(st, alerts.Config{}, alerts.Deps{
		OnDuty: alerts.NewOnDutyReader(odSvc),
		Roles:  alerts.NewPolicyRoleDirectory(pol),
		Audit:  alerts.NewAuditLogSink(aud),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("new alerts: %v", err)
	}

	del, err := cleanup.NewDeleter(cleanup.DeleterOptions{HubRoot: hubRoot})
	if err != nil {
		t.Fatalf("new cleanup deleter: %v", err)
	}

	reg := metrics.NewRegistry(metrics.Options{})
	remMet, err := remote.NewRegistryMetrics(reg)
	if err != nil {
		t.Fatalf("new archive remote metrics: %v", err)
	}

	logBuf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	svc, err := remote.New(remote.Config{
		HubRoot:    hubRoot,
		Store:      st,
		Secrets:    secStore,
		Policy:     pol,
		TwoPerson:  tpMgr,
		Deleter:    del,
		Alerts:     remote.NewAlertsServiceRaiser(alSvc),
		Audit:      remote.NewAuditSink(aud),
		Metrics:    remMet,
		HTTPClient: opts.httpClient,
		GitCAFile:  opts.gitCAFile,
		LookupHost: opts.lookupHost,
		Now:        clk.Now,
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("new archive remote service: %v", err)
	}

	return &archiveTestEnv{
		t:         t,
		ctx:       ctx,
		hubRoot:   hubRoot,
		clock:     clk,
		store:     st,
		secrets:   secStore,
		audit:     aud,
		policy:    pol,
		twoperson: tpMgr,
		onduty:    odSvc,
		alerts:    alSvc,
		deleter:   del,
		metrics:   reg,
		logBuf:    logBuf,
		svc:       svc,
		rpc:       remote.NewAdminHandler(svc),
	}
}

type twopersonAuditAdapter struct{ log *audit.Log }

func (a twopersonAuditAdapter) Record(ctx context.Context, ev twoperson.AuditEvent) error {
	_, err := a.log.Append(ctx, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

func (a twopersonAuditAdapter) RecordTx(ctx context.Context, w *store.Writer, ev twoperson.AuditEvent) error {
	_, err := a.log.AppendTx(ctx, w, audit.Entry{Actor: ev.Actor, Action: ev.Action, Target: ev.Target, Details: ev.Detail})
	return err
}

func sessionCtx(memberID string, kind identity.ClientKind) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID:   memberID,
		DeviceID:   "dev_test_" + memberID,
		ClientKind: kind,
	})
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@guildhall.local",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@guildhall.local",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func createLocalArchiveRepo(t *testing.T, archiveDir, slug, filename, content string) string {
	t.Helper()
	repoDir := filepath.Join(archiveDir, slug+".git")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir local archive repo: %v", err)
	}
	runGitCmd(t, repoDir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, filename), []byte(content), 0o600); err != nil {
		t.Fatalf("write archive file: %v", err)
	}
	runGitCmd(t, repoDir, "add", ".")
	runGitCmd(t, repoDir, "commit", "-q", "-m", "stage archive "+filename)
	return repoDir
}

func assertNoConnectivityTestRefs(t *testing.T, bareRepo string) {
	t.Helper()
	out := runGitCmd(t, bareRepo, "for-each-ref", "refs/guildhall/connectivity-test")
	if strings.TrimSpace(out) != "" {
		t.Fatalf("leftover connectivity-test refs in bare repo %s:\n%s", bareRepo, out)
	}
}

func assertCheckState(t *testing.T, checks []*v1.TestCheck, key string, want v1.CheckState) *v1.TestCheck {
	t.Helper()
	for _, c := range checks {
		if c.GetKey() == key {
			if c.GetState() != want {
				t.Fatalf("check %q state = %v, want %v (error=%q)", key, c.GetState(), want, c.GetErrorText())
			}
			return c
		}
	}
	t.Fatalf("check %q not found in %+v", key, checks)
	return nil
}

func assertNoSecretLeak(t *testing.T, env *archiveTestEnv, needle string, rpcPayloads ...proto.Message) {
	t.Helper()
	if needle == "" {
		t.Fatal("empty secret needle")
	}
	// 1. Scan serialized RPC responses.
	for i, msg := range rpcPayloads {
		if msg == nil {
			continue
		}
		raw, _ := protojson.Marshal(msg)
		if strings.Contains(string(raw), needle) {
			t.Fatalf("secret leaked in RPC response #%d: %s", i, string(raw))
		}
	}
	// 2. Scan slog log output.
	if strings.Contains(env.logBuf.String(), needle) {
		t.Fatalf("secret leaked in logs:\n%s", env.logBuf.String())
	}
	// 3. Scan SQLite tables (archive_remote, archive_push_state, audit, two_person_request, event).
	err := env.store.Read(env.ctx, func(r *store.Reader) error {
		for _, q := range []string{
			`SELECT COALESCE(url,'') || ' ' || COALESCE(secret_ref,'') || ' ' || COALESCE(ssh_public_key,'') || ' ' || COALESCE(last_test_result,'') FROM archive_remote`,
			`SELECT COALESCE(last_error,'') FROM archive_push_state`,
			`SELECT COALESCE(details,'') FROM audit`,
			`SELECT payload_json || ' ' || COALESCE(result,'') FROM two_person_request`,
			`SELECT CAST(payload AS TEXT) FROM event`,
		} {
			rows, err := r.QueryContext(env.ctx, q)
			if err != nil {
				return err
			}
			for rows.Next() {
				var text string
				if serr := rows.Scan(&text); serr != nil {
					_ = rows.Close()
					return serr
				}
				if strings.Contains(text, needle) {
					_ = rows.Close()
					t.Fatalf("secret leaked in SQLite query %q: %s", q, text)
				}
			}
			_ = rows.Close()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan sqlite for secret leak: %v", err)
	}
	// 4. Scan audit JSONL segments on disk.
	auditDir := filepath.Join(env.hubRoot, "audit")
	_ = filepath.WalkDir(auditDir, func(path string, d os.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr == nil && strings.Contains(string(raw), needle) {
			t.Fatalf("secret leaked in audit segment %s", path)
		}
		return nil
	})
}

func assertAuditChainAndActions(t *testing.T, env *archiveTestEnv, wantActions ...string) {
	t.Helper()
	rep, err := audit.Verify(env.ctx, env.store)
	if err != nil || !rep.OK {
		t.Fatalf("audit.Verify failed: ok=%v err=%v rep=%+v", rep.OK, err, rep)
	}
	seen := map[string]bool{}
	err = env.store.Read(env.ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(env.ctx, `SELECT action FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a string
			if serr := rows.Scan(&a); serr != nil {
				return serr
			}
			seen[a] = true
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("query audit actions: %v", err)
	}
	for _, want := range wantActions {
		if !seen[want] {
			t.Fatalf("expected audit action %q to be recorded; seen=%v", want, seen)
		}
	}
}

// --- WP-189 Acceptance Tests ---

func TestWP189_ArchiveRemote_HTTPSConnectivityAndSecretScan(t *testing.T) {
	gitSrv := newGitHTTPServer(t, true) // Real TLS HTTPS Git Smart HTTP server!
	bareRepo := gitSrv.AddRepo(t, "/archive/alpha.git")

	const (
		rwToken = "ghp_WP189SecretReadWriteToken9999999999"
		roToken = "ghp_WP189SecretReadOnlyToken8888888888"
		badTok  = "ghp_WP189WrongToken7777777777777777777"
	)
	gitSrv.SetTokens([]string{rwToken}, []string{roToken})

	env := newArchiveTestEnv(t, archiveEnvOpts{
		httpClient: gitSrv.HTTPClient(),
		gitCAFile:  gitSrv.caFile,
		lookupHost: func(_ context.Context, host string) ([]string, error) {
			if host == "nonexistent.invalid" {
				return nil, errors.New("no such host: nonexistent.invalid")
			}
			return []string{"127.0.0.1"}, nil
		},
	})
	saCtx := sessionCtx("mem_sa1", identity.ClientKindMacOS)

	// Unconfigured remote returns nil.
	getResp, err := env.rpc.GetArchiveRemote(saCtx, &v1.GetArchiveRemoteRequest{})
	if err != nil || getResp.GetRemote() != nil {
		t.Fatalf("GetArchiveRemote unconfigured = (%+v, %v), want nil", getResp, err)
	}

	// Validation: repo_per_project without {project} fails with template_missing_project.
	_, err = env.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		Url:      gitSrv.URL() + "/archive/static.git",
		AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:    proto.String(rwToken),
		Layout:   v1.ArchiveLayout_ARCHIVE_LAYOUT_REPO_PER_PROJECT,
	})
	if remote.ReasonOf(err) != remote.ReasonTemplateMissingProject {
		// Connect error detail check.
		var ce *connect.Error
		if !errors.As(err, &ce) || ce.Code() != connect.CodeInvalidArgument {
			t.Fatalf("expected invalid_argument/template_missing_project, got %v", err)
		}
	}

	// (a1) Wrong host fails at DNS and skips tcp_tls, auth, read, write.
	dnsResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{
		UseSaved: false,
		Draft: &v1.GitRemoteDraft{
			Url:      "https://nonexistent.invalid/archive.git",
			AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
			Token:    rwToken,
		},
	})
	if err != nil {
		t.Fatalf("TestArchiveRemote DNS draft error: %v", err)
	}
	if dnsResp.GetResult().GetState() != v1.TestState_TEST_STATE_FAILED {
		t.Fatalf("expected FAILED on bad host, got %v", dnsResp.GetResult().GetState())
	}
	dnsChk := assertCheckState(t, dnsResp.GetResult().GetChecks(), remote.CheckDNS, v1.CheckState_CHECK_STATE_FAIL)
	if dnsChk.GetErrorText() == "" {
		t.Fatal("expected non-empty error text on DNS failure")
	}
	assertCheckState(t, dnsResp.GetResult().GetChecks(), remote.CheckTLS, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, dnsResp.GetResult().GetChecks(), remote.CheckAuth, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, dnsResp.GetResult().GetChecks(), remote.CheckRead, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, dnsResp.GetResult().GetChecks(), remote.CheckWrite, v1.CheckState_CHECK_STATE_SKIPPED)

	// (a1b) Untrusted HTTPS TLS cert fails at tcp_tls and skips auth, read, write.
	untrustedEnv := newArchiveTestEnv(t, archiveEnvOpts{}) // default HTTPClient rejects self-signed test TLS cert
	tlsFailResp, err := untrustedEnv.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{
		UseSaved: false,
		Draft: &v1.GitRemoteDraft{
			Url:      gitSrv.URL() + "/archive/alpha.git",
			AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
			Token:    rwToken,
		},
	})
	if err != nil {
		t.Fatalf("TestArchiveRemote bad TLS draft error: %v", err)
	}
	assertCheckState(t, tlsFailResp.GetResult().GetChecks(), remote.CheckDNS, v1.CheckState_CHECK_STATE_PASS)
	tlsChk := assertCheckState(t, tlsFailResp.GetResult().GetChecks(), remote.CheckTLS, v1.CheckState_CHECK_STATE_FAIL)
	if tlsChk.GetErrorText() == "" {
		t.Fatal("expected non-empty error text on TLS handshake failure")
	}
	assertCheckState(t, tlsFailResp.GetResult().GetChecks(), remote.CheckAuth, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, tlsFailResp.GetResult().GetChecks(), remote.CheckRead, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, tlsFailResp.GetResult().GetChecks(), remote.CheckWrite, v1.CheckState_CHECK_STATE_SKIPPED)

	// (a2) Wrong token fails at Authentication (dns + tcp_tls PASS, auth FAIL, read + write SKIPPED).
	authFailResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{
		UseSaved: false,
		Draft: &v1.GitRemoteDraft{
			Url:      gitSrv.URL() + "/archive/alpha.git",
			AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
			Token:    badTok,
		},
	})
	if err != nil {
		t.Fatalf("TestArchiveRemote bad token error: %v", err)
	}
	assertCheckState(t, authFailResp.GetResult().GetChecks(), remote.CheckDNS, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, authFailResp.GetResult().GetChecks(), remote.CheckTLS, v1.CheckState_CHECK_STATE_PASS)
	authChk := assertCheckState(t, authFailResp.GetResult().GetChecks(), remote.CheckAuth, v1.CheckState_CHECK_STATE_FAIL)
	if authChk.GetErrorText() == "" {
		t.Fatal("expected non-empty error text on auth failure")
	}
	assertCheckState(t, authFailResp.GetResult().GetChecks(), remote.CheckRead, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, authFailResp.GetResult().GetChecks(), remote.CheckWrite, v1.CheckState_CHECK_STATE_SKIPPED)

	// (a3) Read-only token passes dns, tcp_tls, auth, read and FAILS at write.
	roResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{
		UseSaved: false,
		Draft: &v1.GitRemoteDraft{
			Url:      gitSrv.URL() + "/archive/alpha.git",
			AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
			Token:    roToken,
		},
	})
	if err != nil {
		t.Fatalf("TestArchiveRemote read-only token error: %v", err)
	}
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckDNS, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckTLS, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckAuth, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckRead, v1.CheckState_CHECK_STATE_PASS)
	wChk := assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckWrite, v1.CheckState_CHECK_STATE_FAIL)
	if wChk.GetErrorText() == "" {
		t.Fatal("expected non-empty error text on write failure")
	}

	// (a4) Save repo_per_project remote with valid read-write HTTPS token and run TestArchiveRemote (use_saved=true).
	saveResp, err := env.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		UrlTemplate: gitSrv.URL() + "/archive/{project}.git",
		AuthKind:    v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:       proto.String(rwToken),
		Layout:      v1.ArchiveLayout_ARCHIVE_LAYOUT_REPO_PER_PROJECT,
	})
	if err != nil {
		t.Fatalf("SaveArchiveRemote: %v", err)
	}
	if !saveResp.GetRemote().GetSecretSet() {
		t.Fatal("expected secret_set=true after saving HTTPS token")
	}

	passResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestArchiveRemote valid saved remote: %v", err)
	}
	if passResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected PASSED, got %v (%+v)", passResp.GetResult().GetState(), passResp.GetResult().GetChecks())
	}
	for _, k := range []string{remote.CheckDNS, remote.CheckTLS, remote.CheckAuth, remote.CheckRead, remote.CheckWrite} {
		assertCheckState(t, passResp.GetResult().GetChecks(), k, v1.CheckState_CHECK_STATE_PASS)
	}
	// Zero leftover connectivity-test refs!
	assertNoConnectivityTestRefs(t, bareRepo)

	afterGet, err := env.rpc.GetArchiveRemote(saCtx, &v1.GetArchiveRemoteRequest{})
	if err != nil {
		t.Fatalf("GetArchiveRemote after test: %v", err)
	}
	if afterGet.GetRemote().GetStatus() != v1.ArchiveRemoteStatus_ARCHIVE_REMOTE_STATUS_OK {
		t.Fatalf("expected status OK after passing test, got %v", afterGet.GetRemote().GetStatus())
	}

	// (c) Secret scan: tokens MUST NEVER appear in any RPC response, log, SQLite table, or audit segment.
	for _, tok := range []string{rwToken, roToken, badTok} {
		assertNoSecretLeak(t, env, tok, dnsResp, authFailResp, roResp, saveResp, passResp, afterGet)
	}
	assertAuditChainAndActions(t, env, remote.AuditSettingChanged, remote.AuditArchiveRemoteSave, remote.AuditArchiveTest)
}

func TestWP189_ArchiveRemote_SSHHostKeyPinningAndRotation(t *testing.T) {
	sshSrv := newGitSSHServer(t)
	bareRepo := sshSrv.AddRepo(t, "/archive.git")

	env := newArchiveTestEnv(t, archiveEnvOpts{})
	saCtx := sessionCtx("mem_sa1", identity.ClientKindMacOS)

	remoteURL := fmt.Sprintf("ssh://git@%s/archive.git", sshSrv.Addr())
	saveResp, err := env.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		Url:            remoteURL,
		AuthKind:       v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY,
		GenerateSshKey: true,
		Layout:         v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		BranchTemplate: "archive/{project}",
	})
	if err != nil {
		t.Fatalf("SaveArchiveRemote ssh_deploy_key: %v", err)
	}
	pubKey := saveResp.GetRemote().GetSshPublicKey()
	if !strings.HasPrefix(pubKey, "ssh-ed25519 ") {
		t.Fatalf("expected generated OpenSSH ed25519 public key, got %q", pubKey)
	}
	if !saveResp.GetRemote().GetSecretSet() {
		t.Fatal("expected secret_set=true for generated deploy key")
	}

	// Extract private key material from secrets store only for secret-leak scanning!
	savedDom, err := env.svc.Get(env.ctx)
	if err != nil || savedDom == nil {
		t.Fatalf("svc.Get: %v", err)
	}
	privSec, err := env.secrets.Get(env.ctx, savedDom.SecretRef)
	if err != nil {
		t.Fatalf("load generated private key for scan: %v", err)
	}
	privKeyBody := strings.TrimSpace(privSec.Value())
	privSec.Zero()
	if !strings.Contains(privKeyBody, "BEGIN OPENSSH PRIVATE KEY") {
		t.Fatalf("expected OpenSSH private key in secrets store")
	}
	// Take an interior non-header slice of the private key for secret leak scanning.
	privLines := strings.Split(privKeyBody, "\n")
	privSample := privLines[len(privLines)/2]

	// (a) Before authorizing deploy key on SSH server: dns PASS, ssh_host_key PASS, auth FAIL!
	unauthResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestArchiveRemote unauthorized ssh key: %v", err)
	}
	assertCheckState(t, unauthResp.GetResult().GetChecks(), remote.CheckDNS, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, unauthResp.GetResult().GetChecks(), remote.CheckHostKey, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, unauthResp.GetResult().GetChecks(), remote.CheckAuth, v1.CheckState_CHECK_STATE_FAIL)
	assertCheckState(t, unauthResp.GetResult().GetChecks(), remote.CheckRead, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, unauthResp.GetResult().GetChecks(), remote.CheckWrite, v1.CheckState_CHECK_STATE_SKIPPED)

	// Host key must NOT be pinned yet after a failed test.
	getBeforePin, _ := env.rpc.GetArchiveRemote(saCtx, &v1.GetArchiveRemoteRequest{})
	if getBeforePin.GetRemote().GetHostKeyFingerprint() != "" {
		t.Fatalf("host key must not be pinned before first success; got %q", getBeforePin.GetRemote().GetHostKeyFingerprint())
	}

	// Read-only deploy key passes dns, ssh_host_key, auth, read and FAILS at write.
	sshSrv.AuthorizeKey(t, pubKey, false)
	roResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestArchiveRemote ro ssh key: %v", err)
	}
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckDNS, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckHostKey, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckAuth, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckRead, v1.CheckState_CHECK_STATE_PASS)
	assertCheckState(t, roResp.GetResult().GetChecks(), remote.CheckWrite, v1.CheckState_CHECK_STATE_FAIL)

	// (b) Authorize read-write deploy key -> ALL checks pass, host key PINNED, zero test refs left!
	sshSrv.AuthorizeKey(t, pubKey, true)
	passResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestArchiveRemote rw ssh key: %v", err)
	}
	if passResp.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected SSH TestArchiveRemote PASSED, got %+v", passResp.GetResult())
	}
	hkChk := assertCheckState(t, passResp.GetResult().GetChecks(), remote.CheckHostKey, v1.CheckState_CHECK_STATE_PASS)
	wantFP := sshSrv.HostFingerprint()
	if hkChk.GetFacts()["fingerprint"] != wantFP || hkChk.GetFacts()["pinned"] != "true" {
		t.Fatalf("expected pinned fingerprint %s, got facts=%+v", wantFP, hkChk.GetFacts())
	}
	assertNoConnectivityTestRefs(t, bareRepo)

	getAfterPin, err := env.rpc.GetArchiveRemote(saCtx, &v1.GetArchiveRemoteRequest{})
	if err != nil {
		t.Fatalf("GetArchiveRemote after pin: %v", err)
	}
	if getAfterPin.GetRemote().GetHostKeyFingerprint() != wantFP {
		t.Fatalf("GetArchiveRemote HostKeyFingerprint = %q, want %q", getAfterPin.GetRemote().GetHostKeyFingerprint(), wantFP)
	}

	// Verify real stage archive push over SSH succeeds using the pinned host key!
	createLocalArchiveRepo(t, filepath.Join(env.hubRoot, "archive"), "alpha", "ssh-stage-1.md", "# SSH Archive\n")
	sshPushRes, err := env.svc.PushProject(env.ctx, remote.PushProjectInput{ProjectID: "prj_alpha"})
	if err != nil || sshPushRes.CommitSHA == "" {
		t.Fatalf("PushProject over SSH = (%+v, %v)", sshPushRes, err)
	}
	gotSSHHead := runGitCmd(t, bareRepo, "rev-parse", "refs/heads/archive/alpha")
	if gotSSHHead != sshPushRes.CommitSHA {
		t.Fatalf("SSH remote refs/heads/archive/alpha = %s, want %s", gotSSHHead, sshPushRes.CommitSHA)
	}

	// Rotate server SSH host key -> next TestArchiveRemote MUST FAIL at ssh_host_key!
	newFP := sshSrv.RotateHostKey(t)
	if newFP == wantFP {
		t.Fatal("rotated host key fingerprint unexpectedly matched old key")
	}
	rotResp, err := env.rpc.TestArchiveRemote(saCtx, &v1.TestArchiveRemoteRequest{UseSaved: true})
	if err != nil {
		t.Fatalf("TestArchiveRemote after host key rotation: %v", err)
	}
	if rotResp.GetResult().GetState() != v1.TestState_TEST_STATE_FAILED {
		t.Fatalf("expected FAILED after host key rotation, got %v", rotResp.GetResult().GetState())
	}
	assertCheckState(t, rotResp.GetResult().GetChecks(), remote.CheckDNS, v1.CheckState_CHECK_STATE_PASS)
	failHK := assertCheckState(t, rotResp.GetResult().GetChecks(), remote.CheckHostKey, v1.CheckState_CHECK_STATE_FAIL)
	if !strings.Contains(failHK.GetErrorText(), wantFP) || !strings.Contains(failHK.GetErrorText(), newFP) {
		t.Fatalf("expected host key mismatch error naming both fingerprints (%s, %s), got %q", wantFP, newFP, failHK.GetErrorText())
	}
	assertCheckState(t, rotResp.GetResult().GetChecks(), remote.CheckAuth, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, rotResp.GetResult().GetChecks(), remote.CheckRead, v1.CheckState_CHECK_STATE_SKIPPED)
	assertCheckState(t, rotResp.GetResult().GetChecks(), remote.CheckWrite, v1.CheckState_CHECK_STATE_SKIPPED)

	// (c) Secret scan: SSH private key MUST NEVER appear anywhere.
	assertNoSecretLeak(t, env, "BEGIN OPENSSH PRIVATE KEY", saveResp, unauthResp, roResp, passResp, getAfterPin, rotResp)
	assertNoSecretLeak(t, env, privSample, saveResp, unauthResp, roResp, passResp, getAfterPin, rotResp)
	assertAuditChainAndActions(t, env, remote.AuditSettingChanged, remote.AuditArchiveRemoteSave, remote.AuditArchiveTest)
}

func TestWP189_ArchiveRemote_PushLayoutsAlertsAndLag(t *testing.T) {
	gitSrv := newGitHTTPServer(t, false)
	singleBare := gitSrv.AddRepo(t, "/all-archives.git")
	const tok = "ghp_ArchivePushToken1234567890123456"
	gitSrv.SetTokens([]string{tok}, nil)

	env := newArchiveTestEnv(t, archiveEnvOpts{httpClient: gitSrv.HTTPClient()})
	saCtx := sessionCtx("mem_sa1", identity.ClientKindMacOS)

	// Save single_repo archive remote (branch archive/{project}).
	if _, err := env.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		Url:            gitSrv.URL() + "/all-archives.git",
		AuthKind:       v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:          proto.String(tok),
		Layout:         v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		BranchTemplate: "archive/{project}",
	}); err != nil {
		t.Fatalf("SaveArchiveRemote single_repo: %v", err)
	}

	// Create local stage archive repo under $GH/archive/alpha.git.
	archiveDir := filepath.Join(env.hubRoot, "archive")
	localRepo := createLocalArchiveRepo(t, archiveDir, "alpha", "stage-1.md", "# Stage 1 archive\n")

	// Initial push succeeds and lands on refs/heads/archive/alpha!
	pr, err := env.svc.PushProject(env.ctx, remote.PushProjectInput{
		ProjectID: "prj_alpha",
		Actor:     "system",
	})
	if err != nil {
		t.Fatalf("PushProject single_repo: %v", err)
	}
	if pr.Branch != "archive/alpha" || pr.LagSeconds != 0 || pr.CommitSHA == "" {
		t.Fatalf("unexpected PushResult: %+v", pr)
	}
	remoteHead := runGitCmd(t, singleBare, "rev-parse", "refs/heads/archive/alpha")
	if remoteHead != pr.CommitSHA {
		t.Fatalf("remote refs/heads/archive/alpha = %s, want %s", remoteHead, pr.CommitSHA)
	}

	// (e1) Add another stage archive commit, STOP the Git remote -> PushProject fails and raises archive_push_failed to on-duty primary!
	if err := os.WriteFile(filepath.Join(localRepo, "stage-2.md"), []byte("# Stage 2\n"), 0o600); err != nil {
		t.Fatalf("write stage-2: %v", err)
	}
	runGitCmd(t, localRepo, "add", ".")
	runGitCmd(t, localRepo, "commit", "-q", "-m", "stage archive 2")

	gitSrv.SetOffline(true)
	failRes, pushErr := env.svc.PushProject(env.ctx, remote.PushProjectInput{ProjectID: "prj_alpha"})
	if pushErr == nil || failRes.Error == "" {
		t.Fatalf("expected push failure while Git remote offline, got res=%+v err=%v", failRes, pushErr)
	}

	openAlerts, err := env.alerts.ListAlerts(env.ctx, "mem_sa1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts: %v", err)
	}
	foundPushFailed := false
	for _, al := range openAlerts.Alerts {
		if al.Kind == alerts.KindArchivePushFailed {
			foundPushFailed = true
			if al.RoutedTo != "mem_onduty" {
				t.Fatalf("archive_push_failed routed_to = %q, want on-duty primary mem_onduty", al.RoutedTo)
			}
		}
	}
	if !foundPushFailed {
		t.Fatalf("expected open archive_push_failed alert; got %+v", openAlerts.Alerts)
	}

	// (e2) Advance fake clock +25 hours -> CheckLag raises archive_lag to on-duty primary!
	env.clock.Advance(25 * time.Hour)
	lagRep, err := env.svc.CheckLag(env.ctx)
	if err != nil {
		t.Fatalf("CheckLag +25h: %v", err)
	}
	if !lagRep.AlertRaised || lagRep.AlertSeverity != "warning" || lagRep.LagSeconds < 25*3600 {
		t.Fatalf("expected archive_lag warning after 25h, got %+v", lagRep)
	}

	openAlerts, err = env.alerts.ListAlerts(env.ctx, "mem_sa1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts after lag: %v", err)
	}
	foundLag := false
	for _, al := range openAlerts.Alerts {
		if al.Kind == alerts.KindArchiveLag {
			foundLag = true
			if al.RoutedTo != "mem_onduty" {
				t.Fatalf("archive_lag routed_to = %q, want on-duty primary mem_onduty", al.RoutedTo)
			}
		}
	}
	if !foundLag {
		t.Fatalf("expected open archive_lag alert; got %+v", openAlerts.Alerts)
	}

	// (e3) Bring Git remote back online -> next push clears lag and resolves BOTH alerts!
	gitSrv.SetOffline(false)
	recovRes, err := env.svc.PushProject(env.ctx, remote.PushProjectInput{ProjectID: "prj_alpha"})
	if err != nil {
		t.Fatalf("PushProject recovery: %v", err)
	}
	if recovRes.LagSeconds != 0 {
		t.Fatalf("expected lag_seconds=0 after recovery push, got %d", recovRes.LagSeconds)
	}

	remAfter, err := env.svc.Get(env.ctx)
	if err != nil || remAfter == nil || remAfter.Status != remote.StatusOK || remAfter.LagSeconds == nil || *remAfter.LagSeconds != 0 {
		t.Fatalf("expected remote status=ok lag=0 after recovery, got %+v err=%v", remAfter, err)
	}
	openAfter, err := env.alerts.ListAlerts(env.ctx, "mem_sa1", alerts.ListFilter{State: alerts.StateOpen})
	if err != nil {
		t.Fatalf("ListAlerts after recovery: %v", err)
	}
	if len(openAfter.Alerts) != 0 {
		t.Fatalf("expected archive alerts resolved after recovery push, still open: %+v", openAfter.Alerts)
	}

	// Diverged remote: push an independent commit to remote directly -> PushProject refuses to force push and raises critical alert.
	divWork := t.TempDir()
	runGitCmd(t, divWork, "clone", "-q", singleBare, ".")
	runGitCmd(t, divWork, "checkout", "-q", "archive/alpha")
	if err := os.WriteFile(filepath.Join(divWork, "remote-only.md"), []byte("remote change\n"), 0o600); err != nil {
		t.Fatalf("write remote-only: %v", err)
	}
	runGitCmd(t, divWork, "add", ".")
	runGitCmd(t, divWork, "commit", "-q", "-m", "remote divergence")
	runGitCmd(t, divWork, "push", "-q", "origin", "archive/alpha")

	if err := os.WriteFile(filepath.Join(localRepo, "local-diverged.md"), []byte("local change\n"), 0o600); err != nil {
		t.Fatalf("write local-diverged: %v", err)
	}
	runGitCmd(t, localRepo, "add", ".")
	runGitCmd(t, localRepo, "commit", "-q", "-m", "local divergence")

	divRes, divErr := env.svc.PushProject(env.ctx, remote.PushProjectInput{ProjectID: "prj_alpha"})
	if !errors.Is(divErr, remote.ErrArchiveRemoteDiverged) || !divRes.Diverged {
		t.Fatalf("expected ErrArchiveRemoteDiverged, got res=%+v err=%v", divRes, divErr)
	}

	// Also verify repo_per_project layout pushes to expanded URL template!
	perProjSrv := newGitHTTPServer(t, false)
	betaBare := perProjSrv.AddRepo(t, "/repos/beta.git")
	perProjSrv.SetTokens([]string{tok}, nil)
	envPerProj := newArchiveTestEnv(t, archiveEnvOpts{httpClient: perProjSrv.HTTPClient()})
	if _, err := envPerProj.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		UrlTemplate: perProjSrv.URL() + "/repos/{project}.git",
		AuthKind:    v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:       proto.String(tok),
		Layout:      v1.ArchiveLayout_ARCHIVE_LAYOUT_REPO_PER_PROJECT,
	}); err != nil {
		t.Fatalf("SaveArchiveRemote repo_per_project: %v", err)
	}
	createLocalArchiveRepo(t, filepath.Join(envPerProj.hubRoot, "archive"), "beta", "stage-1.md", "beta archive\n")
	betaRes, err := envPerProj.svc.PushProject(envPerProj.ctx, remote.PushProjectInput{ProjectID: "prj_beta"})
	if err != nil {
		t.Fatalf("PushProject repo_per_project: %v", err)
	}
	gotBetaHead := runGitCmd(t, betaBare, "rev-parse", "refs/heads/main")
	if gotBetaHead != betaRes.CommitSHA {
		t.Fatalf("beta remote HEAD = %s, want %s", gotBetaHead, betaRes.CommitSHA)
	}

	assertNoSecretLeak(t, env, tok)
	assertAuditChainAndActions(t, env, remote.AuditArchivePushed, remote.AuditArchivePushFailed)
}

func TestWP189_ArchiveRemote_TwoPersonSoloAndMultiAdmin(t *testing.T) {
	gitSrv := newGitHTTPServer(t, false)
	gitSrv.AddRepo(t, "/archive.git")
	gitSrv.AddRepo(t, "/archive-v2.git")
	const (
		tok1 = "ghp_ArchiveInitialToken111111111111"
		tok2 = "ghp_ArchiveRotatedToken222222222222"
		tok3 = "ghp_ArchiveMultiSAToken333333333333"
	)
	gitSrv.SetTokens([]string{tok1}, nil)

	// --- Scenario 1: Lone admin (single super_admin/owner) -> 10-minute solo-mode delay ---
	soloEnv := newArchiveTestEnv(t, archiveEnvOpts{twoSuperAdmins: false, httpClient: gitSrv.HTTPClient()})
	sa1Ctx := sessionCtx("mem_sa1", identity.ClientKindMacOS)
	mobileCtx := sessionCtx("mem_sa1", identity.ClientKindIOS)
	memberCtx := sessionCtx("mem_member", identity.ClientKindMacOS)

	// Plain member denied on read.
	if _, err := soloEnv.rpc.GetArchiveRemote(memberCtx, &v1.GetArchiveRemoteRequest{}); err == nil {
		t.Fatal("expected plain member GetArchiveRemote to be denied")
	}

	// Mobile/H5 refused on mutation (desktop_required).
	_, mobErr := soloEnv.rpc.SaveArchiveRemote(mobileCtx, &v1.SaveArchiveRemoteRequest{
		Url:      gitSrv.URL() + "/archive.git",
		AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:    proto.String(tok1),
		Layout:   v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
	})
	var ce *connect.Error
	if !errors.As(mobErr, &ce) || ce.Code() != connect.CodePermissionDenied {
		t.Fatalf("expected desktop_required on iOS SaveArchiveRemote, got %v", mobErr)
	}

	// Initial save succeeds immediately.
	initResp, err := soloEnv.rpc.SaveArchiveRemote(sa1Ctx, &v1.SaveArchiveRemoteRequest{
		Url:      gitSrv.URL() + "/archive.git",
		AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:    proto.String(tok1),
		Layout:   v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
	})
	if err != nil || initResp.GetTwoPerson() != nil || initResp.GetRemote().GetVersion() != 1 {
		t.Fatalf("initial save = (%+v, %v)", initResp, err)
	}

	// Mobile/H5 read succeeds.
	if r, rerr := soloEnv.rpc.GetArchiveRemote(mobileCtx, &v1.GetArchiveRemoteRequest{}); rerr != nil || r.GetRemote() == nil {
		t.Fatalf("expected mobile GetArchiveRemote read to succeed, got (%+v, %v)", r, rerr)
	}

	// Changing URL + token on already-saved remote as lone admin -> TWO_PERSON_STATE_SOLO_DELAYED (+10m)!
	soloChangeResp, err := soloEnv.rpc.SaveArchiveRemote(sa1Ctx, &v1.SaveArchiveRemoteRequest{
		Url:             gitSrv.URL() + "/archive-v2.git",
		AuthKind:        v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:           proto.String(tok2),
		Layout:          v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("solo credential replace: %v", err)
	}
	tp := soloChangeResp.GetTwoPerson()
	if tp == nil || tp.GetState() != v1.TwoPersonState_TWO_PERSON_STATE_SOLO_DELAYED || tp.SoloDueAt == nil {
		t.Fatalf("expected TWO_PERSON_STATE_SOLO_DELAYED with solo_due_at, got %+v", tp)
	}
	if soloChangeResp.GetRemote().GetUrl() != gitSrv.URL()+"/archive.git" {
		t.Fatalf("active remote must remain unchanged during 10m solo delay; got %q", soloChangeResp.GetRemote().GetUrl())
	}

	// Initiator cannot self-confirm even during solo_delayed.
	if _, cerr := soloEnv.twoperson.Confirm(soloEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tp.GetTwoPersonRequestId(),
		ActorID:    "mem_sa1",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(cerr, twoperson.ErrSelfConfirm) {
		t.Fatalf("expected ErrSelfConfirm on self-confirm, got %v", cerr)
	}

	// Before 10m elapses, Sweep does NOT execute.
	soloEnv.clock.Advance(9 * time.Minute)
	repBefore, err := soloEnv.twoperson.Sweep(soloEnv.ctx)
	if err != nil || len(repBefore.SoloExecutedIDs) != 0 {
		t.Fatalf("expected no solo execution at +9m, got rep=%+v err=%v", repBefore, err)
	}

	// After +10m1s, Sweep executes atomically!
	soloEnv.clock.Advance(61 * time.Second)
	repAfter, err := soloEnv.twoperson.Sweep(soloEnv.ctx)
	if err != nil || len(repAfter.SoloExecutedIDs) != 1 {
		t.Fatalf("expected solo execution after +10m, got rep=%+v err=%v", repAfter, err)
	}

	afterSolo, err := soloEnv.rpc.GetArchiveRemote(sa1Ctx, &v1.GetArchiveRemoteRequest{})
	if err != nil {
		t.Fatalf("GetArchiveRemote after solo sweep: %v", err)
	}
	if afterSolo.GetRemote().GetUrl() != gitSrv.URL()+"/archive-v2.git" || afterSolo.GetRemote().GetVersion() != 2 {
		t.Fatalf("expected updated url and version 2 after solo delay, got %+v", afterSolo.GetRemote())
	}

	// Switch server to accept ONLY tok2 and verify TestArchiveRemote passes with the newly promoted token!
	gitSrv.SetTokens([]string{tok2}, nil)
	testSolo, err := soloEnv.rpc.TestArchiveRemote(sa1Ctx, &v1.TestArchiveRemoteRequest{UseSaved: true})
	if err != nil || testSolo.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected TestArchiveRemote PASSED with rotated tok2, got (%+v, %v)", testSolo, err)
	}

	assertNoSecretLeak(t, soloEnv, tok1, initResp, soloChangeResp, afterSolo, testSolo)
	assertNoSecretLeak(t, soloEnv, tok2, initResp, soloChangeResp, afterSolo, testSolo)
	assertAuditChainAndActions(t, soloEnv, remote.AuditSettingChanged, remote.AuditArchiveRemoteSave, remote.AuditArchiveTest)

	// --- Scenario 2: Two super_admins (sa1, sa2) -> requires 2nd super_admin approval ---
	gitSrv.SetTokens([]string{tok1}, nil)
	multiEnv := newArchiveTestEnv(t, archiveEnvOpts{twoSuperAdmins: true, httpClient: gitSrv.HTTPClient()})

	if _, err := multiEnv.rpc.SaveArchiveRemote(sa1Ctx, &v1.SaveArchiveRemoteRequest{
		Url:      gitSrv.URL() + "/archive.git",
		AuthKind: v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:    proto.String(tok1),
		Layout:   v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
	}); err != nil {
		t.Fatalf("multiEnv initial save: %v", err)
	}

	// sa1 replaces token -> enters PENDING (not solo_delayed).
	pendResp, err := multiEnv.rpc.SaveArchiveRemote(sa1Ctx, &v1.SaveArchiveRemoteRequest{
		Url:             gitSrv.URL() + "/archive-v2.git",
		AuthKind:        v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:           proto.String(tok3),
		Layout:          v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		ExpectedVersion: 1,
	})
	if err != nil {
		t.Fatalf("multiEnv replace request: %v", err)
	}
	tpMulti := pendResp.GetTwoPerson()
	if tpMulti == nil || tpMulti.GetState() != v1.TwoPersonState_TWO_PERSON_STATE_PENDING {
		t.Fatalf("expected TWO_PERSON_STATE_PENDING with 2 super_admins, got %+v", tpMulti)
	}

	// Self-confirm by sa1 refused with self_confirm.
	if _, cerr := multiEnv.twoperson.Confirm(multiEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tpMulti.GetTwoPersonRequestId(),
		ActorID:    "mem_sa1",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(cerr, twoperson.ErrSelfConfirm) {
		t.Fatalf("expected ErrSelfConfirm from sa1, got %v", cerr)
	}

	// Plain admin (not super_admin) refused with super_admin_only.
	if _, cerr := multiEnv.twoperson.Confirm(multiEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tpMulti.GetTwoPersonRequestId(),
		ActorID:    "mem_admin",
		ClientKind: identity.ClientKindMacOS,
	}); !errors.Is(cerr, twoperson.ErrSuperAdminOnly) {
		t.Fatalf("expected ErrSuperAdminOnly from plain admin, got %v", cerr)
	}

	// Second super_admin (sa2) confirms -> executes atomically!
	confirmed, err := multiEnv.twoperson.Confirm(multiEnv.ctx, twoperson.ConfirmInput{
		RequestID:  tpMulti.GetTwoPersonRequestId(),
		ActorID:    "mem_sa2",
		ClientKind: identity.ClientKindMacOS,
	})
	if err != nil || confirmed.State != twoperson.StateDone {
		t.Fatalf("sa2 confirm = (%+v, %v), want StateDone", confirmed, err)
	}

	afterMulti, err := multiEnv.rpc.GetArchiveRemote(sa1Ctx, &v1.GetArchiveRemoteRequest{})
	if err != nil {
		t.Fatalf("GetArchiveRemote after sa2 confirm: %v", err)
	}
	if afterMulti.GetRemote().GetUrl() != gitSrv.URL()+"/archive-v2.git" || afterMulti.GetRemote().GetVersion() != 2 {
		t.Fatalf("expected updated url and version 2 after sa2 confirm, got %+v", afterMulti.GetRemote())
	}

	// Switch server to accept ONLY tok3 and verify TestArchiveRemote passes!
	gitSrv.SetTokens([]string{tok3}, nil)
	testMulti, err := multiEnv.rpc.TestArchiveRemote(sa1Ctx, &v1.TestArchiveRemoteRequest{UseSaved: true})
	if err != nil || testMulti.GetResult().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("expected TestArchiveRemote PASSED with tok3, got (%+v, %v)", testMulti, err)
	}

	assertNoSecretLeak(t, multiEnv, tok1, pendResp, afterMulti, testMulti)
	assertNoSecretLeak(t, multiEnv, tok3, pendResp, afterMulti, testMulti)
	assertAuditChainAndActions(t, multiEnv, remote.AuditSettingChanged, remote.AuditArchiveRemoteSave, remote.AuditArchiveTest)
}

func TestWP189_ArchiveRemote_VersionConflict(t *testing.T) {
	gitSrv := newGitHTTPServer(t, false)
	gitSrv.AddRepo(t, "/archive.git")
	const tok = "ghp_VersionConflictToken1234567890"
	gitSrv.SetTokens([]string{tok}, nil)

	env := newArchiveTestEnv(t, archiveEnvOpts{httpClient: gitSrv.HTTPClient()})
	saCtx := sessionCtx("mem_sa1", identity.ClientKindMacOS)

	if _, err := env.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		Url:            gitSrv.URL() + "/archive.git",
		AuthKind:       v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Token:          proto.String(tok),
		Layout:         v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		BranchTemplate: "archive/{project}",
	}); err != nil {
		t.Fatalf("initial save: %v", err)
	}

	// Non-credential update (branch_template) bumps version to 2 immediately.
	r2, err := env.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		Url:             gitSrv.URL() + "/archive.git",
		AuthKind:        v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Layout:          v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		BranchTemplate:  "stages/{project}",
		ExpectedVersion: 1,
	})
	if err != nil || r2.GetRemote().GetVersion() != 2 {
		t.Fatalf("non-credential update = (%+v, %v), want v2", r2, err)
	}

	// Stale expected_version=1 returns aborted/version_conflict.
	_, verr := env.rpc.SaveArchiveRemote(saCtx, &v1.SaveArchiveRemoteRequest{
		Url:             gitSrv.URL() + "/archive.git",
		AuthKind:        v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN,
		Layout:          v1.ArchiveLayout_ARCHIVE_LAYOUT_SINGLE_REPO,
		BranchTemplate:  "other/{project}",
		ExpectedVersion: 1,
	})
	var ce *connect.Error
	if !errors.As(verr, &ce) || ce.Code() != connect.CodeAborted {
		t.Fatalf("expected CodeAborted/version_conflict, got %v", verr)
	}
	assertNoSecretLeak(t, env, tok, r2)
}

// Keep unused imports check satisfied cleanly.
var _ = base64.StdEncoding
