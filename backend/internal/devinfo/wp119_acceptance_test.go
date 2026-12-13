//go:build cgo

package devinfo

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/stream"
	"github.com/CodeByVoid/guildhall/backend/internal/stream/reducers"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// =========================================================================
// WP-119 Integration Harness: Real SQLite, Audit, Policy, BuildQ, Outbox,
// Secrets, TokenBroker, Local Bare Git Repo, and Scoped Fake GitHub HTTP API
// =========================================================================

type recordedMintedToken struct {
	InstallationID int64
	Token          string
	Repositories   []string
	Permissions    map[string]string
}

type recordedCommitStatus struct {
	Owner       string
	Repo        string
	SHA         string
	State       string
	Context     string
	Description string
	TokenPerms  map[string]string
	TokenRepos  []string
}

type fakeDevinfoPR struct {
	Number  int
	Title   string
	Body    string
	State   string
	HeadRef string
	HeadSHA string
	BaseRef string
	BaseSHA string
	HTMLURL string
	Labels  []string
}

// fakeDevinfoGitHubServer implements GitHub App installation token minting + PR + labels + commit status APIs,
// enforcing exact Bearer token permission scopes so tests prove `devinfo-verify` requests ONLY `statuses: write`.
type fakeDevinfoGitHubServer struct {
	srv *httptest.Server

	mu              sync.Mutex
	mintedByToken   map[string]recordedMintedToken
	mintedList      []recordedMintedToken
	prs             map[string][]*fakeDevinfoPR // "owner/repo" -> PRs
	statuses        []recordedCommitStatus
	createPRStatus  int // optional forced HTTP status for POST /pulls (e.g. 500 or 422)
	createPRCalls   int
	statusCalls     int
	seq             atomic.Int64
	prNumberCounter atomic.Int64
}

func newFakeDevinfoGitHubServer(t *testing.T) *fakeDevinfoGitHubServer {
	t.Helper()
	fg := &fakeDevinfoGitHubServer{
		mintedByToken: make(map[string]recordedMintedToken),
		prs:           make(map[string][]*fakeDevinfoPR),
	}
	fg.srv = httptest.NewServer(http.HandlerFunc(fg.serveHTTP))
	t.Cleanup(fg.srv.Close)
	return fg
}

func (g *fakeDevinfoGitHubServer) URL() string { return g.srv.URL }

func (g *fakeDevinfoGitHubServer) AddOpenPR(owner, repo string, pr *fakeDevinfoPR) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if pr.Number == 0 {
		pr.Number = int(g.prNumberCounter.Add(1))
	}
	if pr.State == "" {
		pr.State = "open"
	}
	if pr.HTMLURL == "" {
		pr.HTMLURL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, pr.Number)
	}
	key := owner + "/" + repo
	g.prs[key] = append(g.prs[key], pr)
}

func (g *fakeDevinfoGitHubServer) UpdatePRHead(owner, repo string, number int, newSHA string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, pr := range g.prs[owner+"/"+repo] {
		if pr.Number == number {
			pr.HeadSHA = newSHA
		}
	}
}

func (g *fakeDevinfoGitHubServer) SetCreatePRHTTPStatus(code int) {
	g.mu.Lock()
	g.createPRStatus = code
	g.mu.Unlock()
}

func (g *fakeDevinfoGitHubServer) Statuses() []recordedCommitStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]recordedCommitStatus, len(g.statuses))
	copy(out, g.statuses)
	return out
}

func (g *fakeDevinfoGitHubServer) MintedTokens() []recordedMintedToken {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]recordedMintedToken, len(g.mintedList))
	copy(out, g.mintedList)
	return out
}

func (g *fakeDevinfoGitHubServer) OpenPRs(owner, repo string) []fakeDevinfoPR {
	g.mu.Lock()
	defer g.mu.Unlock()
	src := g.prs[owner+"/"+repo]
	out := make([]fakeDevinfoPR, 0, len(src))
	for _, p := range src {
		cp := *p
		cp.Labels = append([]string(nil), p.Labels...)
		out = append(out, cp)
	}
	return out
}

func (g *fakeDevinfoGitHubServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/app/installations/") && strings.HasSuffix(p, "/access_tokens"):
		g.handleMint(w, r)
	case strings.HasPrefix(p, "/repos/"):
		g.handleRepo(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (g *fakeDevinfoGitHubServer) handleMint(w http.ResponseWriter, r *http.Request) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if parts := strings.Split(auth, "."); len(parts) != 3 {
		writeTestJSON(w, http.StatusUnauthorized, map[string]any{"message": "missing RS256 app JWT"})
		return
	}
	trimmed := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/app/installations/"), "/access_tokens")
	instID, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || instID <= 0 {
		writeTestJSON(w, http.StatusBadRequest, map[string]any{"message": "bad installation id"})
		return
	}
	var req struct {
		Repositories []string          `json:"repositories"`
		Permissions  map[string]string `json:"permissions"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)

	tok := fmt.Sprintf("ghs_devinfo_test_%d_%d", instID, g.seq.Add(1))
	perms := make(map[string]string, len(req.Permissions))
	for k, v := range req.Permissions {
		perms[k] = v
	}
	rec := recordedMintedToken{
		InstallationID: instID,
		Token:          tok,
		Repositories:   append([]string(nil), req.Repositories...),
		Permissions:    perms,
	}
	g.mu.Lock()
	g.mintedByToken[tok] = rec
	g.mintedList = append(g.mintedList, rec)
	g.mu.Unlock()

	writeTestJSON(w, http.StatusCreated, map[string]any{
		"token":       tok,
		"expires_at":  testNow.Add(time.Hour).Format(time.RFC3339),
		"permissions": perms,
	})
}

func (g *fakeDevinfoGitHubServer) lookupBearer(r *http.Request) (recordedMintedToken, bool) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	g.mu.Lock()
	defer g.mu.Unlock()
	rec, ok := g.mintedByToken[tok]
	return rec, ok
}

func (g *fakeDevinfoGitHubServer) handleRepo(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	if len(parts) < 3 {
		http.NotFound(w, r)
		return
	}
	owner, repo := parts[0], parts[1]
	sub := parts[2:]
	key := owner + "/" + repo

	tokRec, hasTok := g.lookupBearer(r)

	switch {
	// GET /repos/{owner}/{repo}/pulls
	case len(sub) == 1 && sub[0] == "pulls" && r.Method == http.MethodGet:
		if !hasTok {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"message": "missing bearer token"})
			return
		}
		g.mu.Lock()
		list := g.prs[key]
		out := make([]map[string]any, 0, len(list))
		for _, pr := range list {
			if pr.State != "open" {
				continue
			}
			labels := make([]map[string]string, 0, len(pr.Labels))
			for _, l := range pr.Labels {
				labels = append(labels, map[string]string{"name": l})
			}
			out = append(out, map[string]any{
				"number":   pr.Number,
				"title":    pr.Title,
				"body":     pr.Body,
				"state":    pr.State,
				"html_url": pr.HTMLURL,
				"head":     map[string]string{"ref": pr.HeadRef, "sha": pr.HeadSHA},
				"base":     map[string]string{"ref": pr.BaseRef, "sha": pr.BaseSHA},
				"labels":   labels,
			})
		}
		g.mu.Unlock()
		writeTestJSON(w, http.StatusOK, out)

	// POST /repos/{owner}/{repo}/pulls
	case len(sub) == 1 && sub[0] == "pulls" && r.Method == http.MethodPost:
		if !hasTok || tokRec.Permissions["pull_requests"] != "write" {
			writeTestJSON(w, http.StatusForbidden, map[string]any{"message": "token lacks pull_requests:write"})
			return
		}
		var req struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Head  string `json:"head"`
			Base  string `json:"base"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeTestJSON(w, http.StatusBadRequest, map[string]any{"message": "bad json"})
			return
		}
		g.mu.Lock()
		g.createPRCalls++
		forced := g.createPRStatus
		if forced != 0 {
			g.mu.Unlock()
			writeTestJSON(w, forced, map[string]any{"message": fmt.Sprintf("simulated HTTP %d", forced)})
			return
		}
		for _, existing := range g.prs[key] {
			if existing.State == "open" && existing.HeadRef == req.Head {
				g.mu.Unlock()
				writeTestJSON(w, http.StatusUnprocessableEntity, map[string]any{"message": "A pull request already exists"})
				return
			}
		}
		num := int(g.prNumberCounter.Add(1))
		pr := &fakeDevinfoPR{
			Number:  num,
			Title:   req.Title,
			Body:    req.Body,
			State:   "open",
			HeadRef: req.Head,
			BaseRef: req.Base,
			HTMLURL: fmt.Sprintf("https://github.com/%s/%s/pull/%d", owner, repo, num),
		}
		g.prs[key] = append(g.prs[key], pr)
		g.mu.Unlock()

		writeTestJSON(w, http.StatusCreated, map[string]any{
			"number":   pr.Number,
			"title":    pr.Title,
			"body":     pr.Body,
			"state":    pr.State,
			"html_url": pr.HTMLURL,
			"head":     map[string]string{"ref": pr.HeadRef},
			"base":     map[string]string{"ref": pr.BaseRef},
		})

	// POST /repos/{owner}/{repo}/issues/{number}/labels
	case len(sub) == 3 && sub[0] == "issues" && sub[2] == "labels" && r.Method == http.MethodPost:
		if !hasTok {
			writeTestJSON(w, http.StatusUnauthorized, map[string]any{"message": "missing bearer token"})
			return
		}
		num, _ := strconv.Atoi(sub[1])
		var req struct {
			Labels []string `json:"labels"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
		g.mu.Lock()
		for _, pr := range g.prs[key] {
			if pr.Number == num {
				for _, l := range req.Labels {
					if !slices.Contains(pr.Labels, l) {
						pr.Labels = append(pr.Labels, l)
					}
				}
			}
		}
		g.mu.Unlock()
		writeTestJSON(w, http.StatusOK, []any{})

	// POST /repos/{owner}/{repo}/statuses/{sha}
	case len(sub) == 2 && sub[0] == "statuses" && r.Method == http.MethodPost:
		if !hasTok || tokRec.Permissions["statuses"] != "write" {
			writeTestJSON(w, http.StatusForbidden, map[string]any{"message": "token lacks statuses:write"})
			return
		}
		var req struct {
			State       string `json:"state"`
			Context     string `json:"context"`
			Description string `json:"description"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeTestJSON(w, http.StatusBadRequest, map[string]any{"message": "bad json"})
			return
		}
		permsCopy := make(map[string]string, len(tokRec.Permissions))
		for k, v := range tokRec.Permissions {
			permsCopy[k] = v
		}
		g.mu.Lock()
		g.statusCalls++
		g.statuses = append(g.statuses, recordedCommitStatus{
			Owner:       owner,
			Repo:        repo,
			SHA:         sub[1],
			State:       req.State,
			Context:     req.Context,
			Description: req.Description,
			TokenPerms:  permsCopy,
			TokenRepos:  append([]string(nil), tokRec.Repositories...),
		})
		g.mu.Unlock()
		writeTestJSON(w, http.StatusCreated, map[string]any{
			"state":       req.State,
			"context":     req.Context,
			"description": req.Description,
		})

	default:
		http.NotFound(w, r)
	}
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type spyAlertSink struct {
	mu       sync.Mutex
	raised   []AlertOccurrence
	resolved []string
}

func (s *spyAlertSink) Raise(_ context.Context, occ AlertOccurrence) error {
	s.mu.Lock()
	s.raised = append(s.raised, occ)
	s.mu.Unlock()
	return nil
}

func (s *spyAlertSink) Resolve(_ context.Context, dedupeKey, _ string) error {
	s.mu.Lock()
	s.resolved = append(s.resolved, dedupeKey)
	s.mu.Unlock()
	return nil
}

func (s *spyAlertSink) Raised() []AlertOccurrence {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]AlertOccurrence, len(s.raised))
	copy(out, s.raised)
	return out
}

func (s *spyAlertSink) Resolved() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.resolved))
	copy(out, s.resolved)
	return out
}

type wp119Harness struct {
	t           *testing.T
	rootDir     string
	remoteBare  string
	seedWorkDir string
	st          *store.Store
	auditLog    *audit.Log
	policyEng   *policy.Engine
	buildQueue  *buildq.Queue
	outboxEng   *outbox.Engine
	secretsSt   *secrets.Store
	broker      *tokens.Broker
	fakeGH      *fakeDevinfoGitHubServer
	alerts      *spyAlertSink
	svc         *HubService
	handler     *SigningHandler
	deepFn      func(ctx context.Context, commitSHA string, matchCommits map[string]string) (*VerifyReport, error)

	eventsMu sync.Mutex
	events   []store.CommittedEvent
}

func newWP119Harness(t *testing.T) *wp119Harness {
	t.Helper()
	ctx := context.Background()
	rootDir := t.TempDir()

	// 1. Open real SQLite store with all migrations (0001_init, 0002_v5, 0003_v6) using 8 GB lean profile sizes (R46).
	leanCaps := limits.For(limits.Lean, limits.DiskNormal)
	st, err := store.Open(ctx, store.Options{
		Path: filepath.Join(rootDir, "guildhall.sqlite"),
		Now:  func() time.Time { return testNow },
	}.WithSizes(store.ProfileSizes{
		CacheSizeBytes: int64(leanCaps.SQLiteCacheBytes()),
		MmapSizeBytes:  int64(leanCaps.SQLiteMmapBytes()),
	}))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// 2. Real hash-chained audit log.
	auditLog, err := audit.Open(st, audit.Options{
		Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("audit.Open: %v", err)
	}

	// 3. Seed members and roles (mem_admin, mem_rm, mem_dev).
	nowMs := testNow.UnixMilli()
	if err := st.Tx(ctx, func(w *store.Writer) error {
		for _, m := range []struct {
			id, openID, name, gitName, gitEmail, ghLogin string
		}{
			{"mem_admin", "ou_admin", "Alice Admin", "Alice Admin", "alice@example.com", "alice-admin"},
			{"mem_rm", "ou_rm", "Bob Release", "Bob Release", "bob@example.com", "bob-rm"},
			{"mem_dev", "ou_dev", "Carol Dev", "Carol Dev", "carol@example.com", "carol-dev"},
		} {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO member (id, feishu_open_id, name, language, git_name, git_email, github_login, status)
				VALUES (?, ?, ?, 'en', ?, ?, ?, 'active')`,
				m.id, m.openID, m.name, m.gitName, m.gitEmail, m.ghLogin,
			); err != nil {
				return err
			}
		}
		for _, rg := range []struct {
			memberID, role, scope string
		}{
			{"mem_admin", "member", "all"},
			{"mem_admin", "admin", "all"},
			{"mem_rm", "member", "all"},
			{"mem_rm", "release_manager", "all"},
			{"mem_dev", "member", "all"},
			{"mem_dev", "developer", "all"},
		} {
			if _, err := w.ExecContext(ctx, `
				INSERT INTO role_grant (member_id, role, scope, granted_by, at, reason)
				VALUES (?, ?, ?, 'system', ?, 'wp119 test seed')`,
				rg.memberID, rg.role, rg.scope, nowMs,
			); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed members/roles: %v", err)
	}

	// 4. Real policy.Engine backed by SQLite role_grant.
	policyEng, err := policy.New(ctx, policy.Options{
		Store: st,
		Now:   func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	// 5. Real buildq.Queue (8 GB baseline lean profile, R46).
	bq, err := buildq.New(ctx, buildq.Config{
		Caps:   limits.For(limits.Lean, limits.DiskNormal),
		LogDir: filepath.Join(rootDir, "job-logs"),
		BootID: "boot_wp119_test",
	}, buildq.Deps{
		Store: st,
		Audit: buildq.AuditLogAdapter{Log: auditLog},
		Now:   func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("buildq.New: %v", err)
	}
	t.Cleanup(func() { _ = bq.Close() })

	// 6. Real secrets.Store (in-memory master key, never touching macOS login keychain) + real tokens.Broker + RSA test key.
	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatalf("rand masterKey: %v", err)
	}
	secStore, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(rootDir, "secrets"),
		Keychain: secrets.NewMemoryKeychainProvider(masterKey),
		Now:      func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("secrets.Open: %v", err)
	}

	fakeGH := newFakeDevinfoGitHubServer(t)
	ghAppClient, err := tokens.NewHTTPGitHubAppClient(tokens.GitHubHTTPConfig{
		APIBase: fakeGH.URL(),
		Now:     func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubAppClient: %v", err)
	}
	broker, err := tokens.New(secStore, tokens.Config{
		DevinfoRepo: "guild-devinfo",
		GitHubApps: map[tokens.GitHubAppKind]tokens.GitHubAppConfig{
			tokens.GitHubAppDevinfo: {
				AppID:          "119001",
				InstallationID: 777119,
			},
		},
	}, tokens.Deps{
		GitHubAppClient: ghAppClient,
		Audit:           tokens.AuditLogSink(auditLog),
		Now:             func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("tokens.NewBroker: %v", err)
	}

	// Generate an ephemeral RSA-2048 private key in memory for signing RS256 App JWTs in tests.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})
	keySec := secrets.NewSecretBytes(pemBytes)
	if err := broker.StoreGitHubAppKey(ctx, tokens.GitHubAppDevinfo, keySec); err != nil {
		t.Fatalf("StoreGitHubAppKey: %v", err)
	}
	keySec.Zero()

	// 7. Create a real local bare Git repository seeded from buildGoodDevinfoFixture (+ match/ABCDE12345).
	remoteBare := filepath.Join(rootDir, "remote", "guild-devinfo.git")
	if err := os.MkdirAll(remoteBare, 0o755); err != nil {
		t.Fatalf("mkdir remoteBare: %v", err)
	}
	runGitMust(t, remoteBare, "init", "--bare", "--initial-branch=main")

	seedDir := buildGoodDevinfoFixture(t)
	runGitMust(t, seedDir, "init", "--initial-branch=main")
	runGitMust(t, seedDir, "config", "user.name", "Seed User")
	runGitMust(t, seedDir, "config", "user.email", "seed@example.com")
	runGitMust(t, seedDir, "add", ".")
	runGitMust(t, seedDir, "commit", "-m", "initial valid devinfo fixture")
	runGitMust(t, seedDir, "remote", "add", "origin", remoteBare)
	runGitMust(t, seedDir, "push", "-u", "origin", "main")

	// Create an orphan `match/ABCDE12345` branch with match-encrypted dummy files.
	matchWork := t.TempDir()
	runGitMust(t, matchWork, "init", "--initial-branch=match/ABCDE12345")
	runGitMust(t, matchWork, "config", "user.name", "Seed User")
	runGitMust(t, matchWork, "config", "user.email", "seed@example.com")
	writeFixtureFile(t, matchWork, "certs/distribution/ABC123.cer", makeSyntheticMatchEncrypted())
	writeFixtureFile(t, matchWork, "profiles/appstore/AppStore_com.example.guildhall.mobileprovision", makeSyntheticMatchEncrypted())
	runGitMust(t, matchWork, "add", ".")
	runGitMust(t, matchWork, "commit", "-m", "seed match branch")
	runGitMust(t, matchWork, "remote", "add", "origin", remoteBare)
	runGitMust(t, matchWork, "push", "origin", "match/ABCDE12345")

	// 8. Construct HTTPDevinfoGitHubClient pointing at fakeGH.
	ghClient, err := NewHTTPDevinfoGitHubClient(GitHubClientConfig{
		APIBase: fakeGH.URL(),
	})
	if err != nil {
		t.Fatalf("NewHTTPDevinfoGitHubClient: %v", err)
	}

	alerts := &spyAlertSink{}
	h := &wp119Harness{
		t:           t,
		rootDir:     rootDir,
		remoteBare:  remoteBare,
		seedWorkDir: seedDir,
		st:          st,
		auditLog:    auditLog,
		policyEng:   policyEng,
		buildQueue:  bq,
		secretsSt:   secStore,
		broker:      broker,
		fakeGH:      fakeGH,
		alerts:      alerts,
	}

	st.OnCommit(func(evs []store.CommittedEvent) {
		h.eventsMu.Lock()
		h.events = append(h.events, evs...)
		h.eventsMu.Unlock()
	})

	svc, err := NewHubService(HubServiceConfig{
		Store:      st,
		BuildQueue: bq,
		HubRoot:    filepath.Join(rootDir, "hub"),
		Remote: &StaticRemoteProvider{
			Default: RemoteConfig{
				URL:            remoteBare,
				HostKind:       RemoteHostGitHub,
				AuthKind:       RemoteAuthGitHubApp,
				Owner:          "acme",
				Repo:           "guild-devinfo",
				AllowLocalPath: true,
			},
		},
		Secrets:  secStore,
		Tokens:   broker,
		GitHub:   ghClient,
		Policy:   policyEng,
		AuditLog: auditLog,
		Alerts:   alerts,
		DeepVerifier: DeepVerifierFunc(func(ctx context.Context, commitSHA string, matchCommits map[string]string) (*VerifyReport, error) {
			if h.deepFn != nil {
				return h.deepFn(ctx, commitSHA, matchCommits)
			}
			return &VerifyReport{OK: true}, nil
		}),
		Now: func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("NewHubService: %v", err)
	}
	h.svc = svc
	h.handler = NewSigningHandler(svc)

	// 9. Real outbox.Engine with devinfo.pr_open registered.
	reg := outbox.DefaultRegistry()
	if err := svc.RegisterOutboxHandlers(reg); err != nil {
		t.Fatalf("RegisterOutboxHandlers: %v", err)
	}
	obEng, err := outbox.New(st, outbox.Config{
		Caps:     limits.For(limits.Lean, limits.DiskNormal),
		Registry: reg,
		Audit:    outbox.NewAuditSink(auditLog),
		RetryMax: -1, // deterministic single-attempt execution in tests
		Now:      func() time.Time { return testNow },
	})
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}
	t.Cleanup(obEng.Stop)
	h.outboxEng = obEng

	return h
}

func (h *wp119Harness) remoteHeadSHA(ref string) string {
	h.t.Helper()
	return strings.TrimSpace(runGitMust(h.t, h.remoteBare, "rev-parse", ref))
}

func (h *wp119Harness) pushCommitToBranch(branch string, mutate func(dir string), msg string) string {
	h.t.Helper()
	cloneDir := h.t.TempDir()
	runGitMust(h.t, cloneDir, "clone", "--branch", "main", h.remoteBare, ".")
	runGitMust(h.t, cloneDir, "config", "user.name", "Test Author")
	runGitMust(h.t, cloneDir, "config", "user.email", "author@example.com")
	if branch != "main" {
		runGitMust(h.t, cloneDir, "checkout", "-b", branch)
	}
	mutate(cloneDir)
	runGitMust(h.t, cloneDir, "add", "-A")
	runGitMust(h.t, cloneDir, "commit", "-m", msg)
	sha := strings.TrimSpace(runGitMust(h.t, cloneDir, "rev-parse", "HEAD"))
	runGitMust(h.t, cloneDir, "push", "--force", "origin", branch)
	return sha
}

func (h *wp119Harness) committedEvents(topic string) []store.CommittedEvent {
	h.eventsMu.Lock()
	defer h.eventsMu.Unlock()
	var out []store.CommittedEvent
	for _, ev := range h.events {
		if ev.Topic == topic {
			out = append(out, ev)
		}
	}
	return out
}

func runGitMust(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %s failed: %v\nstderr: %s", args, dir, err, stderr.String())
	}
	return out.String()
}

func ctxWithMember(memberID string) context.Context {
	return identity.WithSession(context.Background(), identity.Session{
		MemberID: memberID,
		DeviceID: "dev_wp119",
	})
}

// =========================================================================
// Test 1: 60 s Open PR Poller + `devinfo-verify` Status (`statuses: write` ONLY)
// =========================================================================

func TestWP119_PRPoller_PlaintextP8FailsAndCleanPRPassesWithNarrowStatusesWriteToken(t *testing.T) {
	ctx := context.Background()
	h := newWP119Harness(t)
	mainSHA := h.remoteHeadSHA("refs/heads/main")

	// Synthetic planted marker that MUST NEVER appear in status descriptions, alerts, audits, or logs.
	const plantedMarker = "SYNTHETIC_PLANTED_P8_MARKER_99887766"
	plantedP8 := "-----BEGIN PRIVATE KEY-----\n" + plantedMarker + "\n-----END PRIVATE KEY-----\n"

	// PR #1: adds a plaintext .p8 file.
	badSHA := h.pushCommitToBranch("proposal/bad-plaintext-p8", func(dir string) {
		writeFixtureFile(t, dir, "apple/asc-api-keys/LEAKED99.p8", []byte(plantedP8))
	}, "accidentally add plaintext p8")
	h.fakeGH.AddOpenPR("acme", "guild-devinfo", &fakeDevinfoPR{
		Number:  101,
		Title:   "Add ASC key",
		HeadRef: "proposal/bad-plaintext-p8",
		HeadSHA: badSHA,
		BaseRef: "main",
		BaseSHA: mainSHA,
	})

	// PR #2: clean registry bump.
	cleanSHA := h.pushCommitToBranch("proposal/clean-bump", func(dir string) {
		p := filepath.Join(dir, "registry", "apps", "guild-hall.yaml")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read app yaml: %v", err)
		}
		updated := strings.Replace(string(raw), `marketing: "1.4.0"`, `marketing: "1.5.0"`, 1)
		writeFixtureFile(t, dir, "registry/apps/guild-hall.yaml", []byte(updated))
	}, "bump guild-hall marketing version to 1.5.0")
	h.fakeGH.AddOpenPR("acme", "guild-devinfo", &fakeDevinfoPR{
		Number:  102,
		Title:   "[proposal] Bump guild-hall to 1.5.0",
		HeadRef: "proposal/clean-bump",
		HeadSHA: cleanSHA,
		BaseRef: "main",
		BaseSHA: mainSHA,
	})

	poller := h.svc.PRPoller()
	if poller.Interval() != 60*time.Second {
		t.Fatalf("expected default poll interval 60s, got %v", poller.Interval())
	}

	rep, err := poller.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(rep.Checked) != 2 {
		t.Fatalf("expected 2 PR outcomes, got %d", len(rep.Checked))
	}

	// Verify PR #101 (plaintext .p8) failed, posted failing `devinfo-verify` status, and raised alert.
	badOut := rep.Checked[0]
	if badOut.PRNumber != 101 || badOut.Passed || !badOut.StatusPosted || !badOut.AlertRaised || badOut.Skipped {
		t.Fatalf("unexpected PR #101 outcome: %+v", badOut)
	}
	if badOut.VerifyJobID == "" {
		t.Fatalf("expected real build_job ID for PR #101 verify")
	}

	// Verify PR #102 (clean) passed, posted passing `devinfo-verify` status, and raised NO alert.
	cleanOut := rep.Checked[1]
	if cleanOut.PRNumber != 102 || !cleanOut.Passed || !cleanOut.StatusPosted || cleanOut.AlertRaised || cleanOut.Skipped {
		t.Fatalf("unexpected PR #102 outcome: %+v", cleanOut)
	}

	// Inspect recorded GitHub commit statuses & exact installation token permissions!
	statuses := h.fakeGH.Statuses()
	if len(statuses) != 2 {
		t.Fatalf("expected 2 commit statuses posted, got %d", len(statuses))
	}
	for _, st := range statuses {
		if st.Context != "devinfo-verify" {
			t.Fatalf("expected status context %q, got %q", "devinfo-verify", st.Context)
		}
		// CRITICAL (WP-119, R10): status token MUST have strictly `statuses: write` ONLY!
		if len(st.TokenPerms) != 1 || st.TokenPerms["statuses"] != "write" {
			t.Fatalf("status check token permissions must be strictly {statuses:write} only, got %v", st.TokenPerms)
		}
		if len(st.TokenRepos) != 1 || st.TokenRepos[0] != "guild-devinfo" {
			t.Fatalf("status token must target single repo guild-devinfo, got %v", st.TokenRepos)
		}
		// Zero secret values echoed!
		if strings.Contains(st.Description, plantedMarker) || strings.Contains(st.Description, "BEGIN PRIVATE KEY") {
			t.Fatalf("secret value leaked in GitHub status description: %q", st.Description)
		}
	}
	if statuses[0].SHA != badSHA || statuses[0].State != "failure" {
		t.Fatalf("expected failure status for bad PR %s, got %+v", badSHA, statuses[0])
	}
	if !strings.Contains(statuses[0].Description, CodePlaintextKey) {
		t.Fatalf("expected DV012 finding code in failing description, got %q", statuses[0].Description)
	}
	if statuses[1].SHA != cleanSHA || statuses[1].State != "success" {
		t.Fatalf("expected success status for clean PR %s, got %+v", cleanSHA, statuses[1])
	}

	// Verify alert raised for PR #101 with zero secret values.
	raised := h.alerts.Raised()
	if len(raised) != 1 {
		t.Fatalf("expected 1 devinfo_verify_failed alert, got %d: %+v", len(raised), raised)
	}
	if raised[0].Kind != AlertKindDevinfoVerifyFailed || raised[0].Severity != AlertSeverityCritical {
		t.Fatalf("unexpected alert kind/severity: %+v", raised[0])
	}
	alertJSON, _ := json.Marshal(raised[0])
	if strings.Contains(string(alertJSON), plantedMarker) || strings.Contains(string(alertJSON), "BEGIN PRIVATE KEY") {
		t.Fatalf("secret value leaked in alert payload: %s", string(alertJSON))
	}

	// Verify both verify runs persisted as `devinfo_verify` light jobs in SQLite `build_job` with zero secret leakage.
	for _, jobID := range []string{badOut.VerifyJobID, cleanOut.VerifyJobID} {
		job, gerr := h.buildQueue.GetJob(ctx, jobID)
		if gerr != nil {
			t.Fatalf("GetJob(%s): %v", jobID, gerr)
		}
		if job.Kind != buildq.KindDevinfoVerify || job.ResourceClass != buildq.ClassLight || job.Route != buildq.RouteHub {
			t.Fatalf("expected devinfo_verify light hub job, got kind=%s class=%s route=%s", job.Kind, job.ResourceClass, job.Route)
		}
		logData, _, _, _ := h.buildQueue.GetJobLog(ctx, jobID, 0, 1<<20)
		if strings.Contains(string(logData), plantedMarker) || strings.Contains(job.Summary, plantedMarker) {
			t.Fatalf("secret value leaked in build_job log or summary")
		}
	}

	// Second poll on unchanged SHAs MUST skip both PRs (no extra statuses posted).
	rep2, err := poller.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce #2: %v", err)
	}
	for _, o := range rep2.Checked {
		if !o.Skipped {
			t.Fatalf("expected PR #%d unchanged SHA to be skipped, got %+v", o.PRNumber, o)
		}
	}
	if len(h.fakeGH.Statuses()) != 2 {
		t.Fatalf("expected no additional statuses on unchanged PRs, got %d", len(h.fakeGH.Statuses()))
	}

	// Force-push PR #101 with a commit that adds AND deletes a plaintext .p8 in PR history -> MUST STILL FAIL (--scan-range)!
	cloneDir := t.TempDir()
	runGitMust(t, cloneDir, "clone", "--branch", "main", h.remoteBare, ".")
	runGitMust(t, cloneDir, "config", "user.name", "Test Author")
	runGitMust(t, cloneDir, "config", "user.email", "author@example.com")
	runGitMust(t, cloneDir, "checkout", "-b", "proposal/bad-plaintext-p8")
	writeFixtureFile(t, cloneDir, "apple/asc-api-keys/TEMP.p8", []byte(plantedP8))
	runGitMust(t, cloneDir, "add", "-A")
	runGitMust(t, cloneDir, "commit", "-m", "oops add key")
	if err := os.Remove(filepath.Join(cloneDir, "apple/asc-api-keys/TEMP.p8")); err != nil {
		t.Fatalf("remove temp p8: %v", err)
	}
	runGitMust(t, cloneDir, "add", "-A")
	runGitMust(t, cloneDir, "commit", "-m", "delete key later")
	historyLeakSHA := strings.TrimSpace(runGitMust(t, cloneDir, "rev-parse", "HEAD"))
	runGitMust(t, cloneDir, "push", "--force", "origin", "proposal/bad-plaintext-p8")
	h.fakeGH.UpdatePRHead("acme", "guild-devinfo", 101, historyLeakSHA)

	rep3, err := poller.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce #3 (history leak): %v", err)
	}
	if rep3.Checked[0].Skipped || rep3.Checked[0].Passed || !rep3.Checked[0].StatusPosted {
		t.Fatalf("expected PR #101 commit-then-delete history leak to fail via --scan-range, got %+v", rep3.Checked[0])
	}

	// Now force-push PR #101 cleanly from main (rewritten clean history) -> MUST re-verify, pass, and resolve alert!
	rebasedCleanSHA := h.pushCommitToBranch("proposal/bad-plaintext-p8", func(dir string) {
		p := filepath.Join(dir, "registry", "apps", "guild-hall.yaml")
		raw, _ := os.ReadFile(p)
		updated := strings.Replace(string(raw), `marketing: "1.4.0"`, `marketing: "1.4.1"`, 1)
		writeFixtureFile(t, dir, "registry/apps/guild-hall.yaml", []byte(updated))
	}, "clean rebased proposal")
	h.fakeGH.UpdatePRHead("acme", "guild-devinfo", 101, rebasedCleanSHA)

	rep4, err := poller.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce #4 (clean force-push): %v", err)
	}
	if rep4.Checked[0].Skipped || !rep4.Checked[0].Passed || !rep4.Checked[0].StatusPosted {
		t.Fatalf("expected PR #101 clean force-push to pass, got %+v", rep4.Checked[0])
	}
	if !slices.Contains(h.alerts.Resolved(), "devinfo_verify_failed:pr:101") {
		t.Fatalf("expected PR #101 alert to be resolved on green force-push, resolved=%v", h.alerts.Resolved())
	}

	// Verify audit chain integrity and ensure zero secret markers in SQLite audit table.
	auditRep, err := audit.Verify(ctx, h.st)
	if err != nil || !auditRep.OK {
		t.Fatalf("audit.Verify failed: rep=%+v err=%v", auditRep, err)
	}
	assertNoSecretInAudit(t, h.st, plantedMarker)
}

// =========================================================================
// Test 2: UseLatestDevinfo Pin Gate, Audit Chain, Stream Event, RBAC & Multi-Team
// =========================================================================

func TestWP119_UseLatestDevinfo_PinGateAuditStreamAndRBAC(t *testing.T) {
	ctx := context.Background()
	h := newWP119Harness(t)
	mainSHA1 := h.remoteHeadSHA("refs/heads/main")
	matchSHA1 := h.remoteHeadSHA("refs/heads/match/ABCDE12345")

	// 1. RBAC checks via real policy.Engine through SigningHandler.
	if _, err := h.handler.UseLatestDevinfo(ctxWithMember("mem_dev"), &v1.UseLatestDevinfoRequest{}); err == nil {
		t.Fatalf("developer must be denied UseLatestDevinfo")
	} else {
		var ce *connect.Error
		if !errors.As(err, &ce) || ce.Code() != connect.CodePermissionDenied {
			t.Fatalf("expected PermissionDenied for developer, got %v", err)
		}
	}
	if _, err := h.handler.UseLatestDevinfo(ctxWithMember("mem_rm"), &v1.UseLatestDevinfoRequest{}); err == nil {
		t.Fatalf("release_manager must be denied UseLatestDevinfo (admin-only per Master Plan 22.10/22.15)")
	}
	// Release manager IS allowed read-only GetSigningOverview and GetDevinfoRemote (`devinfo.screen`).
	if _, err := h.handler.GetSigningOverview(ctxWithMember("mem_rm"), &v1.GetSigningOverviewRequest{}); err != nil {
		t.Fatalf("release_manager should be allowed GetSigningOverview: %v", err)
	}

	// 2. Green `main` -> UseLatestDevinfo advances pin, writes hash-chained `devinfo.pin_changed`, emits `signing.event`.
	resp1, err := h.handler.UseLatestDevinfo(ctxWithMember("mem_admin"), &v1.UseLatestDevinfoRequest{
		IdempotencyKey: "idem-pin-1",
		ExpectedCommit: mainSHA1,
	})
	if err != nil {
		t.Fatalf("UseLatestDevinfo (green main #1): %v", err)
	}
	if resp1.GetVerifyJobId() == "" || resp1.GetPin().GetCommitSha() != mainSHA1 {
		t.Fatalf("unexpected UseLatestDevinfo response: %+v", resp1)
	}

	// Verify persisted SQLite `devinfo_pins` row including `match_commits` per Apple team!
	pin1, err := h.svc.Pins().GetPin(ctx, DefaultTeamID)
	if err != nil {
		t.Fatalf("GetPin: %v", err)
	}
	if pin1.CommitSHA != mainSHA1 || pin1.PinnedBy != "mem_admin" || pin1.VerifyJobID != resp1.GetVerifyJobId() {
		t.Fatalf("unexpected persisted pin: %+v", pin1)
	}
	gotMatchSHA, ok := pin1.MatchCommitForTeam("ABCDE12345")
	if !ok || gotMatchSHA != matchSHA1 {
		t.Fatalf("expected match_commits[ABCDE12345]=%s, got %q (ok=%v)", matchSHA1, gotMatchSHA, ok)
	}

	// Verify `signing.event` stream event on topic `signing` decodes cleanly and reduces through reducers.ReduceSigning!
	sigEvents := h.committedEvents(TopicSigning)
	if len(sigEvents) != 1 {
		t.Fatalf("expected 1 committed event on topic signing, got %d", len(sigEvents))
	}
	wireEv := stream.DecodeCommittedEvent(TopicSigning, sigEvents[0])
	if wireEv == nil {
		t.Fatalf("stream.DecodeCommittedEvent returned nil")
	}
	if wireEv.GetType() != EventSigningEvent || wireEv.GetIdempotencyKey() != "idem-pin-1" {
		t.Fatalf("unexpected decoded signing event: type=%q idem=%q", wireEv.GetType(), wireEv.GetIdempotencyKey())
	}
	redState := reducers.NewSigningState()
	redState = reducers.ReduceSigning(redState, &v1.ServerFrame{Frame: &v1.ServerFrame_Event{Event: wireEv}})
	if redState.LastOutcome != reducers.OutcomeApplied || len(redState.RecentEvents) != 1 || redState.RecentEvents[0].CommitSHA != mainSHA1 {
		t.Fatalf("expected signing reducer to apply pin event cleanly, got %+v", redState)
	}

	// Verify SigningHandler.GetSigningOverview & ListRecipients reflect pinned state.
	overview, err := h.handler.GetSigningOverview(ctxWithMember("mem_rm"), &v1.GetSigningOverviewRequest{})
	if err != nil {
		t.Fatalf("GetSigningOverview: %v", err)
	}
	if overview.GetPin().GetCommitSha() != mainSHA1 || overview.GetVerify().GetState() != v1.TestState_TEST_STATE_PASSED {
		t.Fatalf("unexpected overview: pin=%+v verify=%+v", overview.GetPin(), overview.GetVerify())
	}
	if len(overview.GetRecipients()) != 3 {
		t.Fatalf("expected 3 recipients from pinned commit, got %d", len(overview.GetRecipients()))
	}

	// 3. Push a broken commit (plaintext .p8) onto `main`.
	badMainSHA := h.pushCommitToBranch("main", func(dir string) {
		writeFixtureFile(t, dir, "apple/asc-api-keys/BROKEN.p8", []byte("-----BEGIN PRIVATE KEY-----\nDO_NOT_PIN_THIS\n-----END PRIVATE KEY-----\n"))
	}, "break main with plaintext p8")

	// Stale expected_commit MUST fail with `aborted/version_conflict`.
	_, err = h.handler.UseLatestDevinfo(ctxWithMember("mem_admin"), &v1.UseLatestDevinfoRequest{
		ExpectedCommit: mainSHA1,
	})
	if err == nil {
		t.Fatalf("expected version_conflict for stale expected_commit")
	}
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeAborted {
		t.Fatalf("expected CodeAborted version_conflict, got %v", err)
	}

	// Matching expected_commit on broken `main` MUST fail verify, REFUSE to move pin, and raise `devinfo_verify_failed`!
	_, err = h.handler.UseLatestDevinfo(ctxWithMember("mem_admin"), &v1.UseLatestDevinfoRequest{
		ExpectedCommit: badMainSHA,
	})
	if err == nil {
		t.Fatalf("expected UseLatestDevinfo to fail on broken main")
	}
	if !errors.As(err, &ce) || ce.Code() != connect.CodeFailedPrecondition {
		t.Fatalf("expected CodeFailedPrecondition, got %v", err)
	}
	pinAfterFail, err := h.svc.Pins().GetPin(ctx, DefaultTeamID)
	if err != nil {
		t.Fatalf("GetPin after failure: %v", err)
	}
	if pinAfterFail.CommitSHA != mainSHA1 {
		t.Fatalf("pin MUST NOT move on failed verify! want %s, got %s", mainSHA1, pinAfterFail.CommitSHA)
	}
	raised := h.alerts.Raised()
	if len(raised) == 0 || raised[len(raised)-1].Kind != AlertKindDevinfoVerifyFailed {
		t.Fatalf("expected devinfo_verify_failed alert on broken main, got %+v", raised)
	}

	// 4. Push a fixed commit onto `main` -> UseLatestDevinfo advances pin from mainSHA1 -> mainSHA2!
	mainSHA2 := h.pushCommitToBranch("main", func(dir string) {
		_ = os.Remove(filepath.Join(dir, "apple", "asc-api-keys", "BROKEN.p8"))
		p := filepath.Join(dir, "registry", "apps", "guild-hall.yaml")
		raw, _ := os.ReadFile(p)
		updated := strings.Replace(string(raw), `marketing: "1.4.0"`, `marketing: "2.0.0"`, 1)
		writeFixtureFile(t, dir, "registry/apps/guild-hall.yaml", []byte(updated))
	}, "remove plaintext p8 and bump to 2.0.0")

	resp2, err := h.handler.UseLatestDevinfo(ctxWithMember("mem_admin"), &v1.UseLatestDevinfoRequest{
		IdempotencyKey: "idem-pin-2",
		ExpectedCommit: mainSHA2,
	})
	if err != nil {
		t.Fatalf("UseLatestDevinfo (fixed main #2): %v", err)
	}
	if resp2.GetPin().GetCommitSha() != mainSHA2 {
		t.Fatalf("expected pin advanced to %s, got %s", mainSHA2, resp2.GetPin().GetCommitSha())
	}
	if !slices.Contains(h.alerts.Resolved(), "devinfo_verify_failed:team:default") {
		t.Fatalf("expected team alert to resolve after green UseLatestDevinfo")
	}

	// Verify per-team pin scoping (`team_id = "ABCDE12345"`).
	teamRes, err := h.svc.UseLatestDevinfo(ctx, UseLatestInput{
		TeamID:  "ABCDE12345",
		ActorID: "mem_admin",
	})
	if err != nil {
		t.Fatalf("UseLatestDevinfo(team=ABCDE12345): %v", err)
	}
	if teamRes.Pin.TeamID != "ABCDE12345" || teamRes.Pin.CommitSHA != mainSHA2 {
		t.Fatalf("unexpected Apple-team scoped pin: %+v", teamRes.Pin)
	}
	allPins, err := h.svc.Pins().ListPins(ctx)
	if err != nil || len(allPins) != 2 {
		t.Fatalf("expected 2 pins (default + ABCDE12345), got %d (err=%v)", len(allPins), err)
	}

	// Verify `devinfo.pin_changed` audit rows (old/new SHA, team, actor) and full hash chain integrity!
	pinAuditCount := countAuditActions(t, h.st, AuditActionPinChanged)
	if pinAuditCount != 3 {
		t.Fatalf("expected 3 devinfo.pin_changed audit rows (2 default + 1 ABCDE12345, zero for failed verify), got %d", pinAuditCount)
	}
	auditRep, err := audit.Verify(ctx, h.st)
	if err != nil || !auditRep.OK {
		t.Fatalf("audit.Verify failed: rep=%+v err=%v", auditRep, err)
	}
}

// =========================================================================
// Test 3: Scheduled Nightly (04:15) & Weekly Deep (Monday 06:00) Verify
// =========================================================================

func TestWP119_ScheduledNightlyAndWeeklyDeepVerify(t *testing.T) {
	ctx := context.Background()
	h := newWP119Harness(t)

	// Wire real scheduler.Scheduler and register all three devinfo C20 handlers cleanly.
	sched, err := scheduler.New(scheduler.Config{
		Store:    h.st,
		Clock:    scheduler.NewFakeClock(testNow),
		Features: &scheduler.FeatureFlags{DevinfoConfigured: true},
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	if err := h.svc.RegisterScheduledHandlers(sched); err != nil {
		t.Fatalf("RegisterScheduledHandlers: %v", err)
	}

	// Pin clean main first.
	pinRes, err := h.svc.UseLatestDevinfo(ctx, UseLatestInput{ActorID: "mem_admin"})
	if err != nil {
		t.Fatalf("UseLatestDevinfo: %v", err)
	}

	// 1. Nightly 04:15 verify passes on clean pinned commit and publishes `devinfo-verify` status with `statuses: write` only.
	nightlyOut, err := h.svc.RunNightlyVerify(ctx, DefaultTeamID)
	if err != nil || nightlyOut.Report == nil || !nightlyOut.Report.OK || !nightlyOut.StatusPosted {
		t.Fatalf("expected clean nightly verify with posted status, got out=%+v err=%v", nightlyOut, err)
	}
	if nightlyOut.CommitSHA != pinRes.Pin.CommitSHA {
		t.Fatalf("nightly verify ran on %s, want pinned %s", nightlyOut.CommitSHA, pinRes.Pin.CommitSHA)
	}
	statuses := h.fakeGH.Statuses()
	if len(statuses) != 1 || statuses[0].State != "success" || len(statuses[0].TokenPerms) != 1 || statuses[0].TokenPerms["statuses"] != "write" {
		t.Fatalf("unexpected nightly verify status / perms: %+v", statuses)
	}

	// 2. Monday 06:00 deep verify detects expired cert via DeepVerifier -> raises `devinfo_verify_failed` critical alert.
	h.deepFn = func(_ context.Context, _ string, _ map[string]string) (*VerifyReport, error) {
		return finalizeReport([]Finding{{
			Code:    CodeExpired,
			Rule:    RuleExpired,
			Level:   LevelError,
			Path:    "match/ABCDE12345",
			Message: "distribution certificate notAfter is in the past",
		}}, true), nil
	}
	deepFailOut, err := h.svc.RunWeeklyDeepVerify(ctx, DefaultTeamID)
	if err != nil {
		t.Fatalf("RunWeeklyDeepVerify unexpected transport error: %v", err)
	}
	if deepFailOut.Report == nil || deepFailOut.Report.OK || !deepFailOut.AlertRaised || !deepFailOut.StatusPosted {
		t.Fatalf("expected deep verify failure to raise alert and post failing status, got %+v", deepFailOut)
	}
	st := h.svc.GetVerifyStatus(ctx, DefaultTeamID)
	if st.State != VerifyStateFailed || st.LastDeepVerifyAt == nil || st.LastVerifyAt == nil {
		t.Fatalf("expected failed VerifyStatus with LastDeepVerifyAt populated, got %+v", st)
	}

	// 3. Recovery: deep verify passes -> resolves alert and sets status back to passed.
	h.deepFn = func(_ context.Context, _ string, _ map[string]string) (*VerifyReport, error) {
		return &VerifyReport{OK: true}, nil
	}
	deepPassOut, err := h.svc.RunWeeklyDeepVerify(ctx, DefaultTeamID)
	if err != nil || deepPassOut.Report == nil || !deepPassOut.Report.OK || !deepPassOut.AlertResolved {
		t.Fatalf("expected deep verify recovery pass + alert resolution, got out=%+v err=%v", deepPassOut, err)
	}

	// Hydrating from SQLite `build_job` on a cold PinRepository also recovers LastVerifyAt & LastDeepVerifyAt.
	hydrated, err := h.svc.Pins().LatestVerifyStatus(ctx)
	if err != nil || hydrated.State != VerifyStatePassed || hydrated.LastVerifyAt == nil || hydrated.LastDeepVerifyAt == nil {
		t.Fatalf("expected hydrated verify status from SQLite build_job, got %+v (err=%v)", hydrated, err)
	}
}

// =========================================================================
// Test 4: Outbox `devinfo.pr_open` — Push, PR, Idempotency, Uncertain & Defense-in-Depth
// =========================================================================

func TestWP119_OutboxDevinfoPROpen_PushPRIdempotencyUncertainAndSecretRefusal(t *testing.T) {
	ctx := context.Background()
	h := newWP119Harness(t)

	// Read current valid registry/apps/guild-hall.yaml and prepare a clean marketing version bump.
	appRaw, err := os.ReadFile(filepath.Join(h.seedWorkDir, "registry", "apps", "guild-hall.yaml"))
	if err != nil {
		t.Fatalf("read app yaml: %v", err)
	}
	bumpedYAML := strings.Replace(string(appRaw), `marketing: "1.4.0"`, `marketing: "1.6.0"`, 1)

	// 1. Happy path: plan + execute `devinfo.pr_open` through real outbox.Engine.
	goodPayload := PROpenPayload{
		AppKey:        "guild-hall",
		Path:          "registry/apps/guild-hall.yaml",
		Branch:        "proposal/trn_wp119-1",
		Title:         "[proposal] Bump guild-hall marketing version to 1.6.0",
		Reason:        "Prepare 1.6.0 release train",
		ContentYAML:   bumpedYAML,
		ThreadID:      "thr_01WP119",
		TurnID:        "trn_01WP119",
		InitiatorID:   "mem_dev",
		CosenderIDs:   []string{"mem_rm"},
		GitHubApp:     string(tokens.GitHubAppDevinfo),
		GitHubPurpose: string(tokens.PurposeDevinfoPROpen),
		Labels:        []string{"guild-hall", "agent-proposal"},
	}
	seGood := planAndExecuteOutbox(t, h, goodPayload, "devinfo:guild-hall", "idem-pr-good-1")
	if seGood.State != outbox.StateConfirmed {
		t.Fatalf("expected StateConfirmed for clean proposal, got %s (result=%q)", seGood.State, seGood.Result)
	}

	// Verify branch was pushed to real bare Git repo with Master Plan 9.2 trailers and author/committer!
	pushedSHA := h.remoteHeadSHA("refs/heads/proposal/trn_wp119-1")
	if pushedSHA == "" {
		t.Fatalf("expected branch proposal/trn_wp119-1 on remote bare repo")
	}
	commitLog := runGitMust(t, h.remoteBare, "show", "-s", "--format=%an|%ae|%cn|%ce%n%B", pushedSHA)
	if !strings.Contains(commitLog, "Carol Dev|carol@example.com|Guild Hall Hub|hub@guildhall.invalid") {
		t.Fatalf("unexpected commit attribution:\n%s", commitLog)
	}
	for _, trailer := range []string{
		"Co-authored-by: Bob Release <bob@example.com>",
		"Guild-Hall-Initiated-By: carol@example.com (feishu:ou_dev)",
		"Guild-Hall-Thread: thr_01WP119",
		"Guild-Hall-Turn: trn_01WP119",
		"Guild-Hall-Backend: devinfo-proposal",
	} {
		if !strings.Contains(commitLog, trailer) {
			t.Fatalf("missing Master Plan 9.2 trailer %q in commit:\n%s", trailer, commitLog)
		}
	}

	// Verify PR was opened on fake GitHub with labels `guild-hall`, `agent-proposal` and NO secrets in `.git/config`!
	prs := h.fakeGH.OpenPRs("acme", "guild-devinfo")
	if len(prs) != 1 || prs[0].HeadRef != "proposal/trn_wp119-1" {
		t.Fatalf("expected 1 open PR for proposal/trn_wp119-1, got %+v", prs)
	}
	if !slices.Contains(prs[0].Labels, "guild-hall") || !slices.Contains(prs[0].Labels, "agent-proposal") {
		t.Fatalf("expected guild-hall and agent-proposal labels, got %v", prs[0].Labels)
	}
	mirrorCfg, err := os.ReadFile(filepath.Join(h.svc.Mirror().BarePath(), "config"))
	if err != nil {
		t.Fatalf("read mirror git config: %v", err)
	}
	if strings.Contains(string(mirrorCfg), "ghs_") || strings.Contains(string(mirrorCfg), "x-access-token") {
		t.Fatalf("token leaked into bare mirror .git/config:\n%s", string(mirrorCfg))
	}

	// Verify `guildhall-devinfo` minted a token with `contents: write` + `pull_requests: write` for devinfo_pr_open.
	sawPROpenToken := false
	for _, mt := range h.fakeGH.MintedTokens() {
		if mt.Permissions["contents"] == "write" && mt.Permissions["pull_requests"] == "write" {
			sawPROpenToken = true
		}
	}
	if !sawPROpenToken {
		t.Fatalf("expected guildhall-devinfo token minted with contents:write + pull_requests:write, got %+v", h.fakeGH.MintedTokens())
	}

	// 2. Idempotency: re-executing the same proposal branch confirms cleanly WITHOUT creating a duplicate PR!
	seIdem := planAndExecuteOutbox(t, h, goodPayload, "devinfo:guild-hall", "idem-pr-good-2")
	if seIdem.State != outbox.StateConfirmed {
		t.Fatalf("expected idempotent StateConfirmed on existing branch/PR, got %s (%s)", seIdem.State, seIdem.Result)
	}
	if len(h.fakeGH.OpenPRs("acme", "guild-devinfo")) != 1 {
		t.Fatalf("expected still 1 PR after idempotent replay, got %d", len(h.fakeGH.OpenPRs("acme", "guild-devinfo")))
	}

	// Read-only outbox Checker confirms existing PR without mutating state.
	chkRes, err := h.outboxEng.CheckSideEffect(ctx, seGood.ID)
	if err != nil || !chkRes.Found {
		t.Fatalf("expected read-only Check to find existing PR, got %+v (err=%v)", chkRes, err)
	}

	// 3. Crash-safe Uncertain handling on HTTP 500 from GitHub PR create!
	h.fakeGH.SetCreatePRHTTPStatus(http.StatusInternalServerError)
	uncPayload := goodPayload
	uncPayload.Branch = "proposal/trn_wp119-500"
	uncPayload.ContentYAML = strings.Replace(string(appRaw), `marketing: "1.4.0"`, `marketing: "1.7.0"`, 1)
	seUnc := planAndExecuteOutbox(t, h, uncPayload, "devinfo:uncertain-test", "idem-pr-500")
	if seUnc.State != outbox.StateUncertain {
		t.Fatalf("expected StateUncertain on ambiguous HTTP 500 during PR create, got %s (result=%q)", seUnc.State, seUnc.Result)
	}
	// Read-only Checker reports branch was pushed but PR was not found (without mutating anything).
	chkUnc, err := h.outboxEng.CheckSideEffect(ctx, seUnc.ID)
	if err != nil || chkUnc.Found || !strings.Contains(chkUnc.Summary, "pushed") {
		t.Fatalf("expected read-only Check to report pushed branch without PR, got %+v (err=%v)", chkUnc, err)
	}
	h.fakeGH.SetCreatePRHTTPStatus(0)

	// Re-executing on that already-pushed branch (after human RUN_AGAIN) succeeds idempotently without push conflict!
	seAfterPush := planAndExecuteOutbox(t, h, uncPayload, "devinfo:after-push", "idem-pr-after-push")
	if seAfterPush.State != outbox.StateConfirmed {
		t.Fatalf("expected StateConfirmed reusing already-pushed proposal branch, got %s (%s)", seAfterPush.State, seAfterPush.Result)
	}

	// 4. Defense-in-depth refusals: direct injection of forbidden secret paths, invalid branches,
	//    plaintext secrets, secret-ref mutations, and verify-failing YAML MUST all fail permanently with ZERO pushes!
	badCases := []struct {
		name    string
		payload PROpenPayload
	}{
		{
			name: "android_keystore_path",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "android/keystores/evil.jks", Branch: "proposal/sec-1",
				ContentYAML: "fake: true\n", InitiatorID: "mem_dev",
			},
		},
		{
			name: "apple_p8_path",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "apple/asc-api-keys/BAD.p8", Branch: "proposal/sec-2",
				ContentYAML: "fake: true\n", InitiatorID: "mem_dev",
			},
		},
		{
			name: "age_secret_path_traversal",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "../secrets/hub.age", Branch: "proposal/sec-3",
				ContentYAML: "fake: true\n", InitiatorID: "mem_dev",
			},
		},
		{
			name: "windows_pfx_path",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "windows/signing/app.pfx", Branch: "proposal/sec-4",
				ContentYAML: "fake: true\n", InitiatorID: "mem_dev",
			},
		},
		{
			name: "recipients_yaml_forbidden",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "keys/recipients.yaml", Branch: "proposal/sec-5",
				ContentYAML: "recipients: []\n", InitiatorID: "mem_dev",
			},
		},
		{
			name: "push_to_main_refused",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "registry/apps/guild-hall.yaml", Branch: "main",
				ContentYAML: bumpedYAML, InitiatorID: "mem_dev",
			},
		},
		{
			name: "plaintext_pem_in_registry_yaml",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "registry/apps/guild-hall.yaml", Branch: "proposal/sec-6",
				ContentYAML: bumpedYAML + "\n# -----BEGIN PRIVATE KEY-----\n", InitiatorID: "mem_dev",
			},
		},
		{
			name: "secret_ref_field_mutation_refused",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "registry/apps/guild-hall.yaml", Branch: "proposal/sec-7",
				ContentYAML: strings.Replace(string(appRaw), "android/keystores/guild-hall-upload.jks.sops", "android/keystores/hijacked.jks.sops", 1),
				InitiatorID: "mem_dev",
			},
		},
		{
			name: "schema_invalid_caught_by_pre_push_verify",
			payload: PROpenPayload{
				AppKey: "guild-hall", Path: "registry/apps/guild-hall.yaml", Branch: "proposal/sec-8",
				ContentYAML: strings.Replace(string(appRaw), `marketing: "1.4.0"`, `marketing: "not-semver"`, 1),
				InitiatorID: "mem_dev",
			},
		},
	}

	prsBeforeBad := len(h.fakeGH.OpenPRs("acme", "guild-devinfo"))
	for i, tc := range badCases {
		se := planAndExecuteOutbox(t, h, tc.payload, fmt.Sprintf("devinfo:bad-%d", i), fmt.Sprintf("idem-bad-%d", i))
		if se.State != outbox.StateFailed {
			t.Fatalf("case %s: expected StateFailed (permanent refusal), got %s (result=%q)", tc.name, se.State, se.Result)
		}
		// Ensure the refused branch was NEVER pushed (except `main` which already existed).
		if tc.payload.Branch != "main" {
			cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+tc.payload.Branch)
			cmd.Dir = h.remoteBare
			if cmd.Run() == nil {
				t.Fatalf("case %s: refused branch %q MUST NOT be pushed to remote", tc.name, tc.payload.Branch)
			}
		}
	}
	if len(h.fakeGH.OpenPRs("acme", "guild-devinfo")) != prsBeforeBad {
		t.Fatalf("refused proposals must never open PRs")
	}

	// Verify audit chain stays valid across all outbox & devinfo events!
	auditRep, err := audit.Verify(ctx, h.st)
	if err != nil || !auditRep.OK {
		t.Fatalf("audit.Verify failed: rep=%+v err=%v", auditRep, err)
	}
}

func planAndExecuteOutbox(t *testing.T, h *wp119Harness, payload PROpenPayload, target, idemKey string) outbox.SideEffect {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal PROpenPayload: %v", err)
	}
	var planned outbox.SideEffect
	if err := h.st.Tx(ctx, func(w *store.Writer) error {
		var perr error
		planned, perr = h.outboxEng.Plan(ctx, w, outbox.PlanRequest{
			OriginKind:     "turn",
			OriginID:       payload.TurnID,
			InitiatorID:    payload.InitiatorID,
			Kind:           outbox.KindDevinfoPROpen,
			Target:         target,
			IdemKey:        idemKey,
			Payload:        raw,
			ManualDispatch: true,
		})
		return perr
	}); err != nil {
		t.Fatalf("outbox.Plan(%s): %v", idemKey, err)
	}
	res, err := h.outboxEng.Execute(ctx, planned.ID)
	if err != nil {
		// Expected on permanent failure or uncertain; reload row to inspect persisted state.
		got, gerr := h.outboxEng.Get(ctx, planned.ID)
		if gerr != nil {
			t.Fatalf("outbox.Get(%s): %v", planned.ID, gerr)
		}
		return got
	}
	return res
}

// =========================================================================
// Test 5: V6 Devinfo Remote Settings Provider, URL Validation & Pinned Registry Reads
// =========================================================================

type mapSettingsGetter struct {
	vals map[string]string
}

func (m mapSettingsGetter) GetRawJSON(_ context.Context, key string) (string, int64, bool, error) {
	v, ok := m.vals[key]
	return v, 3, ok, nil
}

func TestWP119_V6DevinfoRemoteSettingsAndPinnedReads(t *testing.T) {
	ctx := context.Background()

	// 1. SettingsRemoteProvider decodes `devinfo.remote` JSON for any Git host (GitLab/Gitea/Generic/GitHub).
	prov := &SettingsRemoteProvider{
		Getter: mapSettingsGetter{
			vals: map[string]string{
				SettingKeyDevinfoRemote: `{"url":"https://gitlab.example.com/team/guild-devinfo.git","host_kind":"gitlab","auth_kind":"https_token","read_secret_ref":"devinfo/read_token","write_secret_ref":"devinfo/write_token"}`,
			},
		},
	}
	cfg, err := prov.GetDevinfoRemote(ctx, DefaultTeamID)
	if err != nil {
		t.Fatalf("SettingsRemoteProvider: %v", err)
	}
	if cfg.EffectiveHostKind() != RemoteHostGitLab || cfg.EffectiveAuthKind() != RemoteAuthHTTPSToken || cfg.Version != 3 {
		t.Fatalf("unexpected decoded remote: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid GitLab HTTPS URL failed validation: %v", err)
	}

	// Proto conversion MUST NEVER return secrets (only SecretSet: true).
	protoRemote := cfg.ToProto()
	if !protoRemote.GetSecretSet() || protoRemote.GetUrl() != cfg.URL {
		t.Fatalf("unexpected proto remote: %+v", protoRemote)
	}

	// 2. Embedded credentials in URL MUST be refused (Dev Plan §21.16).
	for _, badURL := range []string{
		"https://alice:ghp_secret123@github.com/acme/guild-devinfo.git",
		"ssh://git:supersecret@gitlab.example.com/acme/guild-devinfo.git",
		"git:pass@github.com:acme/guild-devinfo.git",
		"ftp://example.com/guild-devinfo.git",
	} {
		rc := RemoteConfig{URL: badURL}
		if err := rc.Validate(); err == nil {
			t.Fatalf("expected Validate() to refuse %q", badURL)
		}
	}

	// Valid SSH SCP & HTTPS URLs pass validation.
	for _, okURL := range []string{
		"https://github.com/acme/guild-devinfo.git",
		"git@gitea.internal:acme/guild-devinfo.git",
		"ssh://git@git.example.com:2222/acme/guild-devinfo.git",
	} {
		rc := RemoteConfig{URL: okURL}
		if err := rc.Validate(); err != nil {
			t.Fatalf("expected valid URL %q to pass Validate(), got %v", okURL, err)
		}
	}

	// 3. GetDevinfoRemote RPC & ReadRegistryFileAtPin enforce non-secret boundary.
	h := newWP119Harness(t)
	if _, err := h.svc.UseLatestDevinfo(ctx, UseLatestInput{ActorID: "mem_admin"}); err != nil {
		t.Fatalf("UseLatestDevinfo: %v", err)
	}
	remResp, err := h.handler.GetDevinfoRemote(ctxWithMember("mem_rm"), &v1.GetDevinfoRemoteRequest{})
	if err != nil || remResp.GetRemote() == nil || !remResp.GetRemote().GetSecretSet() {
		t.Fatalf("GetDevinfoRemote RPC failed: resp=%+v err=%v", remResp, err)
	}

	raw, commit, found, err := h.svc.ReadRegistryFileAtPin(ctx, DefaultTeamID, "registry/apps/guild-hall.yaml")
	if err != nil || !found || commit == "" || !strings.Contains(string(raw), "key: guild-hall") {
		t.Fatalf("ReadRegistryFileAtPin(app): found=%v commit=%q err=%v", found, commit, err)
	}
	if _, _, _, err := h.svc.ReadRegistryFileAtPin(ctx, DefaultTeamID, "apple/asc-api-keys/AB12CD34EF.p8.sops"); !errors.Is(err, ErrProposalPathNotAllowed) {
		t.Fatalf("ReadRegistryFileAtPin MUST refuse encrypted secret paths, got err=%v", err)
	}
}

func countAuditActions(t *testing.T, st *store.Store, action string) int {
	t.Helper()
	var n int
	if err := st.Read(context.Background(), func(r *store.Reader) error {
		return r.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit WHERE action = ?`, action).Scan(&n)
	}); err != nil {
		t.Fatalf("count audit %s: %v", action, err)
	}
	return n
}

func assertNoSecretInAudit(t *testing.T, st *store.Store, secretMarker string) {
	t.Helper()
	if err := st.Read(context.Background(), func(r *store.Reader) error {
		rows, err := r.QueryContext(context.Background(), `SELECT seq, action, details FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var seq int64
			var action string
			var details sql.NullString
			if err := rows.Scan(&seq, &action, &details); err != nil {
				return err
			}
			if strings.Contains(details.String, secretMarker) || strings.Contains(details.String, "BEGIN PRIVATE KEY") {
				t.Errorf("secret value leaked in audit row seq=%d action=%s", seq, action)
			}
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("scan audit table: %v", err)
	}
}
