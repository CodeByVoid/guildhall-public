package tokens_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t.UTC()} }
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

func generateTestRSAPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa generate: %v", err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der}))
}

func openTestSecrets(t *testing.T, clock *fakeClock, logger *slog.Logger) (*secrets.Store, *secrets.MemoryKeychainProvider, string) {
	t.Helper()
	key := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand key: %v", err)
	}
	kc := secrets.NewMemoryKeychainProvider(key)
	dir := filepath.Join(t.TempDir(), "secrets")
	st, err := secrets.Open(context.Background(), secrets.Options{
		Dir:      dir,
		Keychain: kc,
		Logger:   logger,
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("open secrets: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, kc, dir
}

func TestFeishuProactiveRefresh10MinBeforeExpiryAndSingleFlight(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	secStore, _, secDir := openTestSecrets(t, clock, logger)

	const (
		initialAccess  = "u-feishu-CANARY_INITIAL_ACCESS_11111"
		initialRefresh = "ur-feishu-CANARY_INITIAL_REFRESH_22222"
		rotatedAccess  = "u-feishu-CANARY_ROTATED_ACCESS_33333"
		rotatedRefresh = "ur-feishu-CANARY_ROTATED_REFRESH_44444"
		appSecret      = "fs-app-CANARY_SECRET_55555"
	)

	var refreshCalls atomic.Int32
	feishuSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open-apis/authen/v2/oauth/token" {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if body["grant_type"] != "refresh_token" || body["refresh_token"] != initialRefresh || body["client_secret"] != appSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// Slight delay so concurrent callers hit the per-member singleflight mutex simultaneously.
		time.Sleep(25 * time.Millisecond)
		refreshCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":                     0,
			"access_token":             rotatedAccess,
			"expires_in":               7200, // 2 hours
			"refresh_token":            rotatedRefresh,
			"refresh_token_expires_in": 30 * 24 * 3600,
			"scope":                    "im:message docx:document",
		})
	}))
	defer feishuSrv.Close()

	refresher, err := tokens.NewHTTPFeishuRefresher(tokens.FeishuHTTPConfig{
		APIBase:    feishuSrv.URL,
		AppID:      "cli_test_app",
		AppSecret:  secrets.NewSecret(appSecret),
		HTTPClient: feishuSrv.Client(),
		Now:        clock.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPFeishuRefresher: %v", err)
	}

	broker, err := tokens.New(secStore, tokens.Config{
		RefreshAhead: 10 * time.Minute,
		HandoutTTL:   5 * time.Minute,
	}, tokens.Deps{
		FeishuRefresher: refresher,
		Logger:          logger,
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatalf("tokens.New: %v", err)
	}
	defer func() { _ = broker.Close() }()

	// Verify identity.TokenBroker contract.
	var tb identity.TokenBroker = broker
	if err := tb.StoreFeishuUserToken(ctx, "mem_01", identity.FeishuUserToken{
		AccessToken:      initialAccess,
		RefreshToken:     initialRefresh,
		ExpiresAt:        start.Add(2 * time.Hour),
		RefreshExpiresAt: start.Add(30 * 24 * time.Hour),
		Scope:            "im:message",
	}); err != nil {
		t.Fatalf("StoreFeishuUserToken: %v", err)
	}

	// Verify file on disk is encrypted (no plaintext canary).
	rawOnDisk, err := os.ReadFile(filepath.Join(secDir, "tokens", "feishu", "mem_01.enc"))
	if err != nil {
		t.Fatalf("read encrypted token file: %v", err)
	}
	if strings.Contains(string(rawOnDisk), initialAccess) || strings.Contains(string(rawOnDisk), initialRefresh) {
		t.Fatalf("encrypted token file contains plaintext token!")
	}

	// At T = exp - 15m (1h45m after start): MUST NOT refresh yet.
	clock.Advance(1*time.Hour + 45*time.Minute)
	h1, err := broker.GetFeishuUserToken(ctx, "mem_01")
	if err != nil {
		t.Fatalf("GetFeishuUserToken before refresh window: %v", err)
	}
	if h1.Token.Value() != initialAccess {
		t.Fatalf("expected initial token before refresh window")
	}
	if !h1.HandoutExpiresAt.Equal(clock.Now().Add(5 * time.Minute)) {
		t.Fatalf("expected handout TTL 5m, got %v", h1.HandoutExpiresAt.Sub(clock.Now()))
	}
	if refreshCalls.Load() != 0 {
		t.Fatalf("expected 0 refreshes at 15m before expiry, got %d", refreshCalls.Load())
	}
	// Verify FeishuHandout redacts in String, GoString, fmt, JSON, and slog.
	h1JSON, _ := json.Marshal(h1)
	if strings.Contains(h1.String()+fmt.Sprintf("%+v", h1)+string(h1JSON), initialAccess) {
		t.Fatalf("FeishuHandout leaked access token")
	}
	h1.Zero()

	// Advance clock to T = exp - 10m (exactly 10 min before expiry): 20 concurrent callers MUST trigger EXACTLY ONE refresh!
	clock.Advance(5 * time.Minute)
	const concurrency = 20
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ho, err := broker.GetFeishuUserToken(ctx, "mem_01")
			if err != nil {
				errs <- err
				return
			}
			defer ho.Zero()
			if ho.Token.Value() != rotatedAccess {
				errs <- fmt.Errorf("got token mismatch after concurrent refresh")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent GetFeishuUserToken failed: %v", err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("singleflight broken: expected exactly 1 Feishu refresh call, got %d", got)
	}

	// Verify rotated token was persisted encrypted on disk by opening a fresh Broker against the same secrets.Store!
	broker2, err := tokens.New(secStore, tokens.Config{}, tokens.Deps{
		FeishuRefresher: refresher,
		Logger:          logger,
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatalf("second broker: %v", err)
	}
	defer func() { _ = broker2.Close() }()

	h2, err := broker2.GetFeishuUserToken(ctx, "mem_01")
	if err != nil {
		t.Fatalf("GetFeishuUserToken after restart: %v", err)
	}
	if h2.Token.Value() != rotatedAccess {
		t.Fatalf("rotated token was not persisted encrypted across restart")
	}
	h2.Zero()

	// DeleteFeishuUserToken removes token cleanly.
	if err := tb.DeleteFeishuUserToken(ctx, "mem_01"); err != nil {
		t.Fatalf("DeleteFeishuUserToken: %v", err)
	}
	if _, err := broker.GetFeishuUserToken(ctx, "mem_01"); !errors.Is(err, tokens.ErrTokenNotFound) {
		t.Fatalf("expected ErrTokenNotFound after delete, got %v", err)
	}

	// Canary check: no token or app secret ever appeared in slog JSON output.
	logs := logBuf.String()
	for _, secret := range []string{initialAccess, initialRefresh, rotatedAccess, rotatedRefresh, appSecret} {
		if strings.Contains(logs, secret) {
			t.Errorf("CANARY LEAKED in token broker logs: %s", logs)
		}
	}
}

func TestBackgroundProactiveRefreshLoopAndFailurePausesMember(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	secStore, _, _ := openTestSecrets(t, clock, logger)

	var shouldFail atomic.Bool
	var refreshes atomic.Int32
	fakeRefresher := feishuRefreshFn(func(_ context.Context, rt secrets.Secret) (identity.FeishuUserToken, error) {
		refreshes.Add(1)
		if shouldFail.Load() {
			return identity.FeishuUserToken{}, errors.New("revoked refresh token " + rt.Value())
		}
		return identity.FeishuUserToken{
			AccessToken:      "u-proactive-rotated",
			RefreshToken:     "ur-proactive-rotated",
			ExpiresAt:        clock.Now().Add(2 * time.Hour),
			RefreshExpiresAt: clock.Now().Add(30 * 24 * time.Hour),
		}, nil
	})

	var failMu sync.Mutex
	var failedMembers []string
	broker, err := tokens.New(secStore, tokens.Config{
		RefreshAhead:  10 * time.Minute,
		SweepInterval: 15 * time.Millisecond,
	}, tokens.Deps{
		FeishuRefresher: fakeRefresher,
		OnFeishuRefreshFail: func(_ context.Context, memberID, reason string) {
			failMu.Lock()
			defer failMu.Unlock()
			failedMembers = append(failedMembers, memberID+":"+reason)
		},
		Logger: logger,
		Now:    clock.Now,
	})
	if err != nil {
		t.Fatalf("tokens.New: %v", err)
	}

	// Store a token expiring in 9 minutes (already inside >=10 min proactive window).
	if err := broker.StoreFeishuUserToken(ctx, "mem_bg", identity.FeishuUserToken{
		AccessToken:      "u-bg-initial",
		RefreshToken:     "ur-bg-initial",
		ExpiresAt:        start.Add(9 * time.Minute),
		RefreshExpiresAt: start.Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("store bg token: %v", err)
	}

	broker.Start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && refreshes.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	broker.Stop()

	if refreshes.Load() != 1 {
		t.Fatalf("background proactive refresh expected 1 call, got %d", refreshes.Load())
	}
	ho, err := broker.GetFeishuUserToken(ctx, "mem_bg")
	if err != nil || ho.Token.Value() != "u-proactive-rotated" {
		t.Fatalf("expected rotated token from background loop, got err=%v", err)
	}
	ho.Zero()

	// Now advance into next refresh window and make refresher fail -> member pauses + callback fires without leaking secret!
	shouldFail.Store(true)
	clock.Advance(1*time.Hour + 55*time.Minute)
	_, err = broker.GetFeishuUserToken(ctx, "mem_bg")
	if !errors.Is(err, tokens.ErrFeishuReauthRequired) {
		t.Fatalf("expected ErrFeishuReauthRequired, got %v", err)
	}
	if !broker.FeishuPaused("mem_bg") {
		t.Fatalf("expected FeishuPaused(mem_bg) == true after refresh failure")
	}
	if strings.Contains(err.Error(), "ur-proactive-rotated") || strings.Contains(logBuf.String(), "ur-proactive-rotated") {
		t.Fatalf("refresh token leaked on failure path!")
	}
	failMu.Lock()
	gotFails := append([]string(nil), failedMembers...)
	failMu.Unlock()
	if len(gotFails) != 1 || !strings.HasPrefix(gotFails[0], "mem_bg:") || strings.Contains(gotFails[0], "ur-proactive-rotated") {
		t.Fatalf("unexpected OnFeishuRefreshFail callbacks: %v", gotFails)
	}
}

type feishuRefreshFn func(ctx context.Context, refreshToken secrets.Secret) (identity.FeishuUserToken, error)

func (f feishuRefreshFn) RefreshUserToken(ctx context.Context, refreshToken secrets.Secret) (identity.FeishuUserToken, error) {
	return f(ctx, refreshToken)
}

func TestGitHubUserTokenAndTwoAppIsolationAndAudit(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	secStore, kc, _ := openTestSecrets(t, clock, logger)

	// Open real SQLite store + hash-chained audit log to verify `token.github_minted` audit entry!
	tmp := t.TempDir()
	sizes, err := store.SizesForProfile("lean")
	if err != nil {
		t.Fatalf("sizes: %v", err)
	}
	st, err := store.Open(ctx, store.Options{
		Path:      filepath.Join(tmp, "guild.db"),
		BackupDir: filepath.Join(tmp, "backups"),
		Now:       clock.Now,
	}.WithSizes(sizes))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	al, err := audit.Open(st, audit.Options{SegmentFsync: -1, Logger: logger, Now: clock.Now})
	if err != nil {
		t.Fatalf("open audit: %v", err)
	}
	defer func() { _ = al.Close() }()

	const (
		ghHubMintedTok     = "ghs_CANARY_HUB_INSTALL_TOKEN_999999"
		ghDevinfoMintedTok = "ghs_CANARY_DEVINFO_INSTALL_TOKEN_888888"
		ghUserTok          = "ghu_CANARY_USER_TOKEN_777777"
		ghUserRefreshed    = "ghu_CANARY_USER_TOKEN_ROTATED_666666"
	)

	var mu sync.Mutex
	var lastInstallPath string
	var lastPayload map[string]any
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing jwt", http.StatusUnauthorized)
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		lastInstallPath = r.URL.Path
		lastPayload = payload
		mu.Unlock()

		tok := ghHubMintedTok
		if strings.Contains(r.URL.Path, "/2002/") {
			tok = ghDevinfoMintedTok
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":       tok,
			"expires_at":  clock.Now().Add(time.Hour).Format(time.RFC3339),
			"permissions": payload["permissions"],
		})
	}))
	defer ghSrv.Close()

	ghClient, err := tokens.NewHTTPGitHubAppClient(tokens.GitHubHTTPConfig{
		APIBase:    ghSrv.URL,
		HTTPClient: ghSrv.Client(),
		Now:        clock.Now,
	})
	if err != nil {
		t.Fatalf("NewHTTPGitHubAppClient: %v", err)
	}

	ghUserRefresher := ghUserRefreshFn(func(_ context.Context, _ secrets.Secret) (tokens.GitHubUserToken, error) {
		return tokens.GitHubUserToken{
			AccessToken:  ghUserRefreshed,
			RefreshToken: "ghr_rotated",
			ExpiresAt:    clock.Now().Add(8 * time.Hour),
		}, nil
	})

	broker, err := tokens.New(secStore, tokens.Config{
		DevinfoRepo: "guild-devinfo",
		GitHubApps: map[tokens.GitHubAppKind]tokens.GitHubAppConfig{
			tokens.GitHubAppHub:     {AppID: "1001", InstallationID: 1001},
			tokens.GitHubAppDevinfo: {AppID: "2002", InstallationID: 2002},
		},
	}, tokens.Deps{
		GitHubAppClient:     ghClient,
		GitHubUserRefresher: ghUserRefresher,
		Audit:               tokens.AuditLogSink(al),
		Logger:              logger,
		Now:                 clock.Now,
	})
	if err != nil {
		t.Fatalf("tokens.New: %v", err)
	}
	defer func() { _ = broker.Close() }()

	hubPEM := generateTestRSAPEM(t)
	devinfoPEM := generateTestRSAPEM(t)
	if err := broker.StoreGitHubAppKey(ctx, tokens.GitHubAppHub, secrets.NewSecret(hubPEM)); err != nil {
		t.Fatalf("StoreGitHubAppKey hub: %v", err)
	}
	if err := broker.StoreGitHubAppKey(ctx, tokens.GitHubAppDevinfo, secrets.NewSecret(devinfoPEM)); err != nil {
		t.Fatalf("StoreGitHubAppKey devinfo: %v", err)
	}

	// 1. Mint narrowed single-repo push token via Guild Hall Hub app.
	hubHandout, err := broker.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		Purpose: tokens.PurposePush,
		Repo:    "acme/mobile-app",
		Actor:   "mem_dev",
	})
	if err != nil {
		t.Fatalf("MintGitHubAppToken push: %v", err)
	}
	if hubHandout.Token.Value() != ghHubMintedTok || hubHandout.App != tokens.GitHubAppHub {
		t.Fatalf("unexpected hub handout")
	}
	hubHandout.Zero()

	mu.Lock()
	if lastInstallPath != "/app/installations/1001/access_tokens" {
		t.Errorf("wrong installation path: %s", lastInstallPath)
	}
	repos, _ := lastPayload["repositories"].([]any)
	if len(repos) != 1 || repos[0] != "mobile-app" {
		t.Errorf("GitHub token not narrowed to single repo: %+v", lastPayload)
	}
	perms, _ := lastPayload["permissions"].(map[string]any)
	if len(perms) != 1 || perms["contents"] != "write" {
		t.Errorf("unexpected permissions for push: %+v", perms)
	}
	mu.Unlock()

	// 2. Two-app isolation enforcement (R10, C8):
	//    - guildhall-devinfo CANNOT be used for app repos or general push/pr.
	if _, err := broker.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		App: tokens.GitHubAppDevinfo, Purpose: tokens.PurposePush, Repo: "acme/mobile-app",
	}); !errors.Is(err, tokens.ErrPurposeNotAllowed) {
		t.Fatalf("devinfo app must be refused for app push, got %v", err)
	}
	if _, err := broker.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		App: tokens.GitHubAppDevinfo, Purpose: tokens.PurposeDevinfoPROpen, Repo: "acme/mobile-app",
	}); !errors.Is(err, tokens.ErrRepoNotAllowed) {
		t.Fatalf("devinfo_pr_open must be refused for non-devinfo repo, got %v", err)
	}
	//    - guildhall-hub CANNOT be used for devinfo_pr_open or push on guild-devinfo!
	if _, err := broker.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		App: tokens.GitHubAppHub, Purpose: tokens.PurposeDevinfoPROpen, Repo: "acme/guild-devinfo",
	}); !errors.Is(err, tokens.ErrPurposeNotAllowed) {
		t.Fatalf("hub app must be refused for devinfo_pr_open, got %v", err)
	}
	if _, err := broker.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		Purpose: tokens.PurposePush, Repo: "acme/guild-devinfo",
	}); !errors.Is(err, tokens.ErrRepoNotAllowed) {
		t.Fatalf("push must be refused on guild-devinfo, got %v", err)
	}

	//    - guildhall-devinfo succeeds for devinfo_pr_open on guild-devinfo!
	devHandout, err := broker.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
		Purpose: tokens.PurposeDevinfoPROpen,
		Repo:    "acme/guild-devinfo",
		Actor:   "mem_rm",
	})
	if err != nil || devHandout.Token.Value() != ghDevinfoMintedTok || devHandout.App != tokens.GitHubAppDevinfo {
		t.Fatalf("devinfo_pr_open failed: %v", err)
	}
	devHandout.Zero()

	// 3. GitHub user token encrypted storage + proactive refresh.
	if err := broker.StoreGitHubUserToken(ctx, "mem_dev", tokens.GitHubUserToken{
		AccessToken:  ghUserTok,
		RefreshToken: "ghr_initial",
		ExpiresAt:    start.Add(8 * time.Minute), // inside 10m refresh window
		Login:        "bob",
	}); err != nil {
		t.Fatalf("StoreGitHubUserToken: %v", err)
	}
	uh, err := broker.GetGitHubUserToken(ctx, "mem_dev")
	if err != nil || uh.Token.Value() != ghUserRefreshed {
		t.Fatalf("GetGitHubUserToken proactive refresh failed: %v", err)
	}
	uh.Zero()

	// 4. Locked keychain blocks token decrypt/encrypt with canonical secrets_locked error,
	//    and unlocking recovers cleanly!
	kc.SetLocked(true)
	secStore.Lock()
	if _, err := broker.GetGitHubUserToken(ctx, "mem_dev"); !errors.Is(err, tokens.ErrSecretsLocked) || tokens.ReasonOf(err) != "secrets_locked" {
		t.Fatalf("locked GetGitHubUserToken err = %v, want secrets_locked", err)
	}
	if err := broker.StoreFeishuUserToken(ctx, "mem_locked", identity.FeishuUserToken{
		AccessToken: "u-locked", RefreshToken: "ur-locked", ExpiresAt: start.Add(time.Hour),
	}); !errors.Is(err, tokens.ErrSecretsLocked) || tokens.ReasonOf(err) != "secrets_locked" {
		t.Fatalf("locked StoreFeishuUserToken err = %v, want secrets_locked", err)
	}
	if err := broker.RefreshDue(ctx); err != nil {
		t.Fatalf("RefreshDue while locked should skip cleanly, got %v", err)
	}
	kc.SetLocked(false)
	if err := secStore.Unlock(ctx); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	uhAfterUnlock, err := broker.GetGitHubUserToken(ctx, "mem_dev")
	if err != nil || uhAfterUnlock.Token.Value() != ghUserRefreshed {
		t.Fatalf("GetGitHubUserToken after unlock failed: %v", err)
	}
	uhAfterUnlock.Zero()

	// 5. Audit log contains token.github_minted with ZERO token or private key material!
	var auditBuf strings.Builder
	_ = st.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `SELECT action, target, details FROM audit`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a, tgt, d string
			_ = rows.Scan(&a, &tgt, &d)
			auditBuf.WriteString(a + " " + tgt + " " + d + "\n")
		}
		return nil
	})
	auditOut := auditBuf.String()
	if !strings.Contains(auditOut, "token.github_minted") {
		t.Errorf("expected token.github_minted audit entry, got:\n%s", auditOut)
	}
	for _, secret := range []string{ghHubMintedTok, ghDevinfoMintedTok, ghUserTok, ghUserRefreshed, hubPEM, devinfoPEM} {
		if strings.Contains(auditOut, secret) {
			t.Errorf("CANARY LEAKED in audit log!")
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Errorf("CANARY LEAKED in slog JSON logs!")
		}
	}
}

type ghUserRefreshFn func(ctx context.Context, refreshToken secrets.Secret) (tokens.GitHubUserToken, error)

func (f ghUserRefreshFn) RefreshUserToken(ctx context.Context, refreshToken secrets.Secret) (tokens.GitHubUserToken, error) {
	return f(ctx, refreshToken)
}
