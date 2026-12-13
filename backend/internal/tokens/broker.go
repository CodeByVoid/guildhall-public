package tokens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	// DefaultRefreshAhead matches Master Plan C8 `tokens.feishu_refresh_ahead` and WP-019 Acceptance
	// ("token refresh happens >= 10 min before expiry").
	DefaultRefreshAhead = 10 * time.Minute
	// DefaultHandoutTTL matches Master Plan C8 `tokens.handout_ttl`.
	DefaultHandoutTTL = 5 * time.Minute
	// DefaultSweepInterval is the background proactive refresh check period.
	DefaultSweepInterval = time.Minute
	// DefaultDevinfoRepo is the canonical repository name for guildhall-devinfo (R10).
	DefaultDevinfoRepo = "guild-devinfo"

	feishuTokenPrefix     = "tokens/feishu"
	githubUserTokenPrefix = "tokens/github/user"
	githubAppKeyPrefix    = "github/app"
)

// Config configures the token Broker.
type Config struct {
	// RefreshAhead controls how far ahead of expiry tokens are proactively refreshed (default 10m).
	RefreshAhead time.Duration
	// HandoutTTL bounds in-process MCP token handouts (default 5m, C8).
	HandoutTTL time.Duration
	// SweepInterval controls the background refresh loop cadence (default 1m).
	SweepInterval time.Duration
	// DevinfoRepo identifies the guild-devinfo repository (default "guild-devinfo", R10).
	DevinfoRepo string
	// GitHubApps configures the two GitHub Apps ("guildhall-hub" and "guildhall-devinfo", R10).
	GitHubApps map[GitHubAppKind]GitHubAppConfig
}

// Deps holds injectable collaborators for Broker.
type Deps struct {
	FeishuRefresher     FeishuRefresher
	GitHubUserRefresher GitHubUserRefresher
	GitHubAppClient     GitHubAppClient
	Audit               AuditSink
	Metrics             MetricsRecorder
	OnFeishuRefreshFail FeishuRefreshFailureHook
	Logger              *slog.Logger
	Now                 func() time.Time
}

// storedFeishuToken is encrypted as JSON inside $GH/secrets/tokens/feishu/<member_id>.enc.
type storedFeishuToken struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresAtMs      int64  `json:"expires_at_ms"`
	RefreshExpiresMs int64  `json:"refresh_expires_ms"`
	Scope            string `json:"scope,omitempty"`
}

// storedGitHubUserToken is encrypted as JSON inside $GH/secrets/tokens/github/user/<member_id>.enc.
type storedGitHubUserToken struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	ExpiresAtMs      int64  `json:"expires_at_ms,omitempty"`
	RefreshExpiresMs int64  `json:"refresh_expires_ms,omitempty"`
	Scope            string `json:"scope,omitempty"`
	Login            string `json:"login,omitempty"`
}

type feishuMeta struct {
	expiresAt time.Time
	scope     string
	paused    bool
}

type githubUserMeta struct {
	expiresAt       time.Time
	hasRefreshToken bool
}

type cachedInstallToken struct {
	token       secrets.Secret
	expiresAt   time.Time
	permissions map[string]string
}

// GitHubMintRequest asks Broker to mint a single-repository GitHub App installation token.
type GitHubMintRequest struct {
	// App optionally asserts which GitHub App to use; if empty, Broker chooses the only allowed App
	// for Purpose (R10). Passing the wrong App for Purpose returns ErrPurposeNotAllowed.
	App     GitHubAppKind
	Purpose GitHubPurpose
	Repo    string // single repository name (e.g. "acme/app" or "guild-devinfo")
	Actor   string // audit actor (e.g. member ID or "guildhall-hub")
}

// Broker implements identity.TokenBroker and manages encrypted Feishu user tokens, GitHub user
// tokens, and single-repository GitHub App installation tokens with single-flight proactive refresh.
type Broker struct {
	secrets       *secrets.Store
	refreshAhead  time.Duration
	handoutTTL    time.Duration
	sweepInterval time.Duration
	devinfoRepo   string
	apps          map[GitHubAppKind]GitHubAppConfig
	deps          Deps
	logger        *slog.Logger
	now           func() time.Time

	mu          sync.RWMutex
	feishuIndex map[string]feishuMeta
	ghUserIndex map[string]githubUserMeta
	ghAppCache  map[string]cachedInstallToken

	// Per-key single-flight mutexes ensure concurrent callers never double-refresh.
	locksMu    sync.Mutex
	keyLocks   map[string]*sync.Mutex
	loopMu     sync.Mutex
	loopCancel context.CancelFunc
	loopWG     sync.WaitGroup
}

// Compile-time verification that Broker implements identity.TokenBroker (WP-015).
var _ identity.TokenBroker = (*Broker)(nil)

// New constructs a token Broker backed by encrypted secrets store sec.
func New(sec *secrets.Store, cfg Config, deps Deps) (*Broker, error) {
	if sec == nil {
		return nil, newError(ErrInvalidArgument, "secrets store is required", nil)
	}
	refreshAhead := cfg.RefreshAhead
	if refreshAhead <= 0 {
		refreshAhead = DefaultRefreshAhead
	}
	handoutTTL := cfg.HandoutTTL
	if handoutTTL <= 0 {
		handoutTTL = DefaultHandoutTTL
	}
	sweep := cfg.SweepInterval
	if sweep <= 0 {
		sweep = DefaultSweepInterval
	}
	devinfoRepo := strings.TrimSpace(cfg.DevinfoRepo)
	if devinfoRepo == "" {
		devinfoRepo = DefaultDevinfoRepo
	}
	if deps.Audit == nil {
		deps.Audit = nopAuditSink{}
	}
	if deps.Metrics == nil {
		deps.Metrics = nopMetrics{}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}

	apps := make(map[GitHubAppKind]GitHubAppConfig, len(cfg.GitHubApps))
	for k, v := range cfg.GitHubApps {
		if v.PrivateKeyRef == "" {
			v.PrivateKeyRef = githubAppKeyPrefix + "/" + string(k)
		}
		apps[k] = v
	}

	return &Broker{
		secrets:       sec,
		refreshAhead:  refreshAhead,
		handoutTTL:    handoutTTL,
		sweepInterval: sweep,
		devinfoRepo:   devinfoRepo,
		apps:          apps,
		deps:          deps,
		logger:        logger,
		now:           now,
		feishuIndex:   make(map[string]feishuMeta),
		ghUserIndex:   make(map[string]githubUserMeta),
		ghAppCache:    make(map[string]cachedInstallToken),
		keyLocks:      make(map[string]*sync.Mutex),
	}, nil
}

// Start launches the background proactive token refresh loop. Safe to call once; Stop terminates it.
func (b *Broker) Start(ctx context.Context) {
	b.loopMu.Lock()
	defer b.loopMu.Unlock()
	if b.loopCancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	b.loopCancel = cancel
	b.loopWG.Add(1)
	go func() {
		defer b.loopWG.Done()
		_ = b.RefreshDue(runCtx)
		ticker := time.NewTicker(b.sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				_ = b.RefreshDue(runCtx)
			}
		}
	}()
}

// Stop terminates the background refresh loop and zeros any cached installation tokens.
func (b *Broker) Stop() {
	b.loopMu.Lock()
	cancel := b.loopCancel
	b.loopCancel = nil
	b.loopMu.Unlock()
	if cancel != nil {
		cancel()
		b.loopWG.Wait()
	}

	b.mu.Lock()
	for k, entry := range b.ghAppCache {
		entry.token.Zero()
		delete(b.ghAppCache, k)
	}
	b.mu.Unlock()
}

// Close stops the background refresh loop and clears cached secrets.
func (b *Broker) Close() error {
	b.Stop()
	return nil
}

func (b *Broker) lockFor(key string) *sync.Mutex {
	b.locksMu.Lock()
	defer b.locksMu.Unlock()
	m, ok := b.keyLocks[key]
	if !ok {
		m = &sync.Mutex{}
		b.keyLocks[key] = m
	}
	return m
}

// ---------- Feishu User Tokens (implements identity.TokenBroker) ----------

// StoreFeishuUserToken encrypts and stores a member's Feishu OAuth tokens under $GH/secrets/.
// Implements identity.TokenBroker.
func (b *Broker) StoreFeishuUserToken(ctx context.Context, memberID string, tok identity.FeishuUserToken) error {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return newError(ErrInvalidArgument, "member_id is required", nil)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return newError(ErrInvalidArgument, "Feishu access token is required", nil)
	}
	ref := feishuSecretRef(memberID)
	if err := b.writeFeishuToken(ctx, ref, tok); err != nil {
		return err
	}
	b.mu.Lock()
	b.feishuIndex[memberID] = feishuMeta{
		expiresAt: tok.ExpiresAt.UTC(),
		scope:     tok.Scope,
		paused:    false,
	}
	b.mu.Unlock()
	b.logger.Info("stored encrypted Feishu user token", "member_id", memberID, "expires_at", tok.ExpiresAt.UTC().UnixMilli())
	return nil
}

// DeleteFeishuUserToken removes a member's encrypted Feishu token (e.g. on deactivation, C7 -> C8).
// Implements identity.TokenBroker.
func (b *Broker) DeleteFeishuUserToken(ctx context.Context, memberID string) error {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return newError(ErrInvalidArgument, "member_id is required", nil)
	}
	b.mu.Lock()
	delete(b.feishuIndex, memberID)
	b.mu.Unlock()
	if err := b.secrets.Delete(ctx, feishuSecretRef(memberID)); err != nil {
		return fmt.Errorf("tokens: delete feishu token for %s: %w", memberID, err)
	}
	b.logger.Info("deleted Feishu user token", "member_id", memberID)
	return nil
}

// FeishuPaused reports whether a member's Feishu tools are paused due to a failed token refresh (§16.9).
func (b *Broker) FeishuPaused(memberID string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.feishuIndex[memberID].paused
}

// GetFeishuUserToken returns a short-lived FeishuHandout for memberID, proactively refreshing the
// token via single-flight per-member locking whenever now + RefreshAhead >= ExpiresAt (>= 10 min
// before expiry by default).
func (b *Broker) GetFeishuUserToken(ctx context.Context, memberID string) (FeishuHandout, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return FeishuHandout{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	tok, err := b.readFeishuToken(ctx, memberID)
	if err != nil {
		return FeishuHandout{}, err
	}

	now := b.now().UTC()
	if b.needsRefresh(now, tok.ExpiresAt) {
		refreshed, rerr := b.refreshFeishuSingleFlight(ctx, memberID)
		if rerr != nil {
			return FeishuHandout{}, rerr
		}
		tok = refreshed
		now = b.now().UTC()
	}

	return b.buildFeishuHandout(memberID, tok, now), nil
}

func (b *Broker) refreshFeishuSingleFlight(ctx context.Context, memberID string) (identity.FeishuUserToken, error) {
	mu := b.lockFor("feishu:" + memberID)
	mu.Lock()
	defer mu.Unlock()

	// Re-read inside lock: another concurrent caller may have just rotated and persisted the token.
	cur, err := b.readFeishuToken(ctx, memberID)
	if err != nil {
		return identity.FeishuUserToken{}, err
	}
	now := b.now().UTC()
	if !b.needsRefresh(now, cur.ExpiresAt) {
		return cur, nil
	}
	if b.deps.FeishuRefresher == nil {
		return b.handleFeishuRefreshFailure(ctx, memberID, "feishu refresher not configured", nil)
	}
	if strings.TrimSpace(cur.RefreshToken) == "" {
		return b.handleFeishuRefreshFailure(ctx, memberID, "no refresh token available", nil)
	}
	if !cur.RefreshExpiresAt.IsZero() && !now.Before(cur.RefreshExpiresAt) {
		return b.handleFeishuRefreshFailure(ctx, memberID, "refresh token expired", nil)
	}

	refSec := secrets.NewSecret(cur.RefreshToken)
	defer refSec.Zero()

	rotated, err := b.deps.FeishuRefresher.RefreshUserToken(ctx, refSec)
	if err != nil {
		safeReason := secrets.ScrubString(err.Error(), refSec, secrets.NewSecret(cur.AccessToken))
		return b.handleFeishuRefreshFailure(ctx, memberID, safeReason, err)
	}
	if strings.TrimSpace(rotated.AccessToken) == "" {
		return b.handleFeishuRefreshFailure(ctx, memberID, "refresher returned empty access token", nil)
	}
	if rotated.RefreshToken == "" {
		rotated.RefreshToken = cur.RefreshToken
	}
	if rotated.Scope == "" {
		rotated.Scope = cur.Scope
	}

	if err := b.writeFeishuToken(ctx, feishuSecretRef(memberID), rotated); err != nil {
		return identity.FeishuUserToken{}, err
	}
	b.mu.Lock()
	b.feishuIndex[memberID] = feishuMeta{
		expiresAt: rotated.ExpiresAt.UTC(),
		scope:     rotated.Scope,
		paused:    false,
	}
	b.mu.Unlock()
	b.deps.Metrics.IncTokenRefresh("feishu", "ok")
	b.logger.Info("refreshed Feishu user token", "member_id", memberID, "expires_at", rotated.ExpiresAt.UTC().UnixMilli())
	return rotated, nil
}

func (b *Broker) handleFeishuRefreshFailure(ctx context.Context, memberID, reason string, cause error) (identity.FeishuUserToken, error) {
	b.mu.Lock()
	meta := b.feishuIndex[memberID]
	meta.paused = true
	b.feishuIndex[memberID] = meta
	b.mu.Unlock()

	b.deps.Metrics.IncTokenRefresh("feishu", "error")
	b.logger.Warn("Feishu user token refresh failed; member Feishu tools paused", "member_id", memberID, "reason", reason)
	if b.deps.OnFeishuRefreshFail != nil {
		b.deps.OnFeishuRefreshFail(ctx, memberID, reason)
	}
	return identity.FeishuUserToken{}, newError(ErrFeishuReauthRequired, "Feishu token refresh failed; sign in again ("+reason+")", cause)
}

// RefreshDue scans all stored Feishu and GitHub user tokens and proactively refreshes any token
// within RefreshAhead of expiry (>= 10 min before expiry by default).
// Safe to invoke directly in tests or from the background loop; skips cleanly when secrets are locked.
func (b *Broker) RefreshDue(ctx context.Context) error {
	if b.secrets.Locked() {
		return nil
	}
	now := b.now().UTC()
	var errs []error

	// Discover all encrypted Feishu tokens on disk so restarts immediately resume proactive refresh.
	if refs, err := b.secrets.List(feishuTokenPrefix); err == nil {
		for _, ref := range refs {
			memberID := strings.TrimPrefix(ref, feishuTokenPrefix+"/")
			if memberID == "" || memberID == ref {
				continue
			}
			b.mu.RLock()
			meta, known := b.feishuIndex[memberID]
			b.mu.RUnlock()
			if known && meta.paused {
				continue
			}
			if !known {
				tok, err := b.readFeishuToken(ctx, memberID)
				if err != nil {
					if errors.Is(err, ErrSecretsLocked) {
						return nil
					}
					continue
				}
				meta = feishuMeta{expiresAt: tok.ExpiresAt.UTC(), scope: tok.Scope}
				b.mu.Lock()
				b.feishuIndex[memberID] = meta
				b.mu.Unlock()
			}
			if b.needsRefresh(now, meta.expiresAt) {
				if _, err := b.refreshFeishuSingleFlight(ctx, memberID); err != nil {
					errs = append(errs, fmt.Errorf("feishu refresh %s: %w", memberID, err))
				}
			}
		}
	}

	// Discover all encrypted GitHub user tokens that have refresh tokens.
	if refs, err := b.secrets.List(githubUserTokenPrefix); err == nil {
		for _, ref := range refs {
			memberID := strings.TrimPrefix(ref, githubUserTokenPrefix+"/")
			if memberID == "" || memberID == ref {
				continue
			}
			tok, err := b.readGitHubUserToken(ctx, memberID)
			if err != nil {
				if errors.Is(err, ErrSecretsLocked) {
					return nil
				}
				continue
			}
			if tok.RefreshToken != "" && !tok.ExpiresAt.IsZero() && b.needsRefresh(now, tok.ExpiresAt) {
				if _, err := b.refreshGitHubUserSingleFlight(ctx, memberID); err != nil {
					errs = append(errs, fmt.Errorf("github user refresh %s: %w", memberID, err))
				}
			}
		}
	}

	return errors.Join(errs...)
}

func (b *Broker) needsRefresh(now, expiresAt time.Time) bool {
	if expiresAt.IsZero() {
		return false
	}
	return !now.Add(b.refreshAhead).Before(expiresAt)
}

func (b *Broker) buildFeishuHandout(memberID string, tok identity.FeishuUserToken, now time.Time) FeishuHandout {
	handoutExp := now.Add(b.handoutTTL)
	if !tok.ExpiresAt.IsZero() && tok.ExpiresAt.Before(handoutExp) {
		handoutExp = tok.ExpiresAt.UTC()
	}
	return FeishuHandout{
		MemberID:         memberID,
		Token:            secrets.NewSecret(tok.AccessToken),
		Scope:            tok.Scope,
		ExpiresAt:        tok.ExpiresAt.UTC(),
		HandoutExpiresAt: handoutExp.UTC(),
	}
}

func (b *Broker) writeFeishuToken(ctx context.Context, ref string, tok identity.FeishuUserToken) error {
	payload := storedFeishuToken{
		AccessToken:      tok.AccessToken,
		RefreshToken:     tok.RefreshToken,
		ExpiresAtMs:      tok.ExpiresAt.UTC().UnixMilli(),
		RefreshExpiresMs: tok.RefreshExpiresAt.UTC().UnixMilli(),
		Scope:            tok.Scope,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("tokens: encode feishu token: %w", err)
	}
	defer secrets.ZeroBytes(raw)
	sec := secrets.NewSecretBytes(raw)
	defer sec.Zero()
	if err := b.secrets.Put(ctx, ref, sec); err != nil {
		if errors.Is(err, secrets.ErrLocked) {
			return ErrSecretsLocked
		}
		return fmt.Errorf("tokens: store feishu token: %w", err)
	}
	return nil
}

func (b *Broker) readFeishuToken(ctx context.Context, memberID string) (identity.FeishuUserToken, error) {
	sec, err := b.secrets.Get(ctx, feishuSecretRef(memberID))
	if err != nil {
		if errors.Is(err, secrets.ErrLocked) {
			return identity.FeishuUserToken{}, ErrSecretsLocked
		}
		if errors.Is(err, secrets.ErrNotFound) {
			return identity.FeishuUserToken{}, newError(ErrTokenNotFound, fmt.Sprintf("no Feishu user token for member %s", memberID), nil)
		}
		return identity.FeishuUserToken{}, fmt.Errorf("tokens: read feishu token: %w", err)
	}
	defer sec.Zero()
	raw := sec.Bytes()
	defer secrets.ZeroBytes(raw)

	var payload storedFeishuToken
	if err := json.Unmarshal(raw, &payload); err != nil {
		return identity.FeishuUserToken{}, fmt.Errorf("tokens: decode feishu token: %w", err)
	}
	tok := identity.FeishuUserToken{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		Scope:        payload.Scope,
	}
	if payload.ExpiresAtMs > 0 {
		tok.ExpiresAt = time.UnixMilli(payload.ExpiresAtMs).UTC()
	}
	if payload.RefreshExpiresMs > 0 {
		tok.RefreshExpiresAt = time.UnixMilli(payload.RefreshExpiresMs).UTC()
	}
	return tok, nil
}

func feishuSecretRef(memberID string) string { return feishuTokenPrefix + "/" + memberID }

// ---------- GitHub User Tokens (Encrypted at Rest) ----------

// StoreGitHubUserToken encrypts and persists a member's optional GitHub user token in secrets/.
func (b *Broker) StoreGitHubUserToken(ctx context.Context, memberID string, tok GitHubUserToken) error {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return newError(ErrInvalidArgument, "member_id is required", nil)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return newError(ErrInvalidArgument, "GitHub access token is required", nil)
	}
	if err := b.writeGitHubUserToken(ctx, githubUserSecretRef(memberID), tok); err != nil {
		return err
	}
	b.mu.Lock()
	b.ghUserIndex[memberID] = githubUserMeta{
		expiresAt:       tok.ExpiresAt.UTC(),
		hasRefreshToken: tok.RefreshToken != "",
	}
	b.mu.Unlock()
	b.logger.Info("stored encrypted GitHub user token", "member_id", memberID)
	return nil
}

// DeleteGitHubUserToken removes a member's encrypted GitHub user token.
func (b *Broker) DeleteGitHubUserToken(ctx context.Context, memberID string) error {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return newError(ErrInvalidArgument, "member_id is required", nil)
	}
	b.mu.Lock()
	delete(b.ghUserIndex, memberID)
	b.mu.Unlock()
	if err := b.secrets.Delete(ctx, githubUserSecretRef(memberID)); err != nil {
		return fmt.Errorf("tokens: delete github user token for %s: %w", memberID, err)
	}
	return nil
}

// GetGitHubUserToken returns a short-lived GitHubHandout for memberID, proactively refreshing if
// the token has a refresh token and is within RefreshAhead of expiry.
func (b *Broker) GetGitHubUserToken(ctx context.Context, memberID string) (GitHubHandout, error) {
	memberID = strings.TrimSpace(memberID)
	if memberID == "" {
		return GitHubHandout{}, newError(ErrInvalidArgument, "member_id is required", nil)
	}
	tok, err := b.readGitHubUserToken(ctx, memberID)
	if err != nil {
		return GitHubHandout{}, err
	}
	now := b.now().UTC()
	if !tok.ExpiresAt.IsZero() && b.needsRefresh(now, tok.ExpiresAt) {
		if tok.RefreshToken != "" && b.deps.GitHubUserRefresher != nil {
			refreshed, rerr := b.refreshGitHubUserSingleFlight(ctx, memberID)
			if rerr != nil {
				return GitHubHandout{}, rerr
			}
			tok = refreshed
			now = b.now().UTC()
		} else if !now.Before(tok.ExpiresAt) {
			return GitHubHandout{}, ErrGitHubReauthRequired
		}
	}

	handoutExp := now.Add(b.handoutTTL)
	if !tok.ExpiresAt.IsZero() && tok.ExpiresAt.Before(handoutExp) {
		handoutExp = tok.ExpiresAt.UTC()
	}
	return GitHubHandout{
		MemberID:         memberID,
		Token:            secrets.NewSecret(tok.AccessToken),
		ExpiresAt:        tok.ExpiresAt.UTC(),
		HandoutExpiresAt: handoutExp.UTC(),
	}, nil
}

func (b *Broker) refreshGitHubUserSingleFlight(ctx context.Context, memberID string) (GitHubUserToken, error) {
	mu := b.lockFor("github_user:" + memberID)
	mu.Lock()
	defer mu.Unlock()

	cur, err := b.readGitHubUserToken(ctx, memberID)
	if err != nil {
		return GitHubUserToken{}, err
	}
	now := b.now().UTC()
	if cur.ExpiresAt.IsZero() || !b.needsRefresh(now, cur.ExpiresAt) {
		return cur, nil
	}
	if b.deps.GitHubUserRefresher == nil || cur.RefreshToken == "" {
		return GitHubUserToken{}, ErrGitHubReauthRequired
	}
	refSec := secrets.NewSecret(cur.RefreshToken)
	defer refSec.Zero()

	rotated, err := b.deps.GitHubUserRefresher.RefreshUserToken(ctx, refSec)
	if err != nil {
		b.deps.Metrics.IncTokenRefresh("github_user", "error")
		safeMsg := secrets.ScrubString(err.Error(), refSec, secrets.NewSecret(cur.AccessToken))
		return GitHubUserToken{}, newError(ErrGitHubReauthRequired, "GitHub user token refresh failed: "+safeMsg, err)
	}
	if rotated.RefreshToken == "" {
		rotated.RefreshToken = cur.RefreshToken
	}
	if err := b.writeGitHubUserToken(ctx, githubUserSecretRef(memberID), rotated); err != nil {
		return GitHubUserToken{}, err
	}
	b.mu.Lock()
	b.ghUserIndex[memberID] = githubUserMeta{
		expiresAt:       rotated.ExpiresAt.UTC(),
		hasRefreshToken: rotated.RefreshToken != "",
	}
	b.mu.Unlock()
	b.deps.Metrics.IncTokenRefresh("github_user", "ok")
	return rotated, nil
}

func (b *Broker) writeGitHubUserToken(ctx context.Context, ref string, tok GitHubUserToken) error {
	payload := storedGitHubUserToken{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		Scope:        tok.Scope,
		Login:        tok.Login,
	}
	if !tok.ExpiresAt.IsZero() {
		payload.ExpiresAtMs = tok.ExpiresAt.UTC().UnixMilli()
	}
	if !tok.RefreshExpiresAt.IsZero() {
		payload.RefreshExpiresMs = tok.RefreshExpiresAt.UTC().UnixMilli()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("tokens: encode github user token: %w", err)
	}
	defer secrets.ZeroBytes(raw)
	sec := secrets.NewSecretBytes(raw)
	defer sec.Zero()
	if err := b.secrets.Put(ctx, ref, sec); err != nil {
		if errors.Is(err, secrets.ErrLocked) {
			return ErrSecretsLocked
		}
		return fmt.Errorf("tokens: store github user token: %w", err)
	}
	return nil
}

func (b *Broker) readGitHubUserToken(ctx context.Context, memberID string) (GitHubUserToken, error) {
	sec, err := b.secrets.Get(ctx, githubUserSecretRef(memberID))
	if err != nil {
		if errors.Is(err, secrets.ErrLocked) {
			return GitHubUserToken{}, ErrSecretsLocked
		}
		if errors.Is(err, secrets.ErrNotFound) {
			return GitHubUserToken{}, newError(ErrTokenNotFound, fmt.Sprintf("no GitHub user token for member %s", memberID), nil)
		}
		return GitHubUserToken{}, fmt.Errorf("tokens: read github user token: %w", err)
	}
	defer sec.Zero()
	raw := sec.Bytes()
	defer secrets.ZeroBytes(raw)

	var payload storedGitHubUserToken
	if err := json.Unmarshal(raw, &payload); err != nil {
		return GitHubUserToken{}, fmt.Errorf("tokens: decode github user token: %w", err)
	}
	tok := GitHubUserToken{
		AccessToken:  payload.AccessToken,
		RefreshToken: payload.RefreshToken,
		Scope:        payload.Scope,
		Login:        payload.Login,
	}
	if payload.ExpiresAtMs > 0 {
		tok.ExpiresAt = time.UnixMilli(payload.ExpiresAtMs).UTC()
	}
	if payload.RefreshExpiresMs > 0 {
		tok.RefreshExpiresAt = time.UnixMilli(payload.RefreshExpiresMs).UTC()
	}
	return tok, nil
}

func githubUserSecretRef(memberID string) string { return githubUserTokenPrefix + "/" + memberID }

// ---------- GitHub App Installation Tokens (Two Isolated Apps, R10 & C8) ----------

// StoreGitHubAppKey encrypts and stores a GitHub App's PEM private key under $GH/secrets/.
func (b *Broker) StoreGitHubAppKey(ctx context.Context, app GitHubAppKind, pemKey secrets.Secret) error {
	if app != GitHubAppHub && app != GitHubAppDevinfo {
		return newError(ErrInvalidArgument, fmt.Sprintf("unknown GitHub App %q", app), nil)
	}
	if pemKey.IsEmpty() {
		return newError(ErrInvalidArgument, "GitHub App private key is required", nil)
	}
	ref := b.appPrivateKeyRef(app)
	if err := b.secrets.Put(ctx, ref, pemKey); err != nil {
		if errors.Is(err, secrets.ErrLocked) {
			return ErrSecretsLocked
		}
		return fmt.Errorf("tokens: store github app key %s: %w", app, err)
	}
	return nil
}

// MintGitHubAppToken enforces R10/C8 two-app isolation and single-repository permission narrowing,
// minting (or returning a fresh cached) installation access token and auditing `token.github_minted`
// without ever logging or auditing the token value.
func (b *Broker) MintGitHubAppToken(ctx context.Context, req GitHubMintRequest) (GitHubHandout, error) {
	repo := strings.TrimSpace(req.Repo)
	if repo == "" || strings.ContainsAny(repo, "*, \t\n") {
		return GitHubHandout{}, newError(ErrInvalidArgument, "exactly one target repository must be named", nil)
	}

	app, perms, err := b.resolveGitHubAppPolicy(req.App, req.Purpose, repo)
	if err != nil {
		return GitHubHandout{}, err
	}

	cfg, ok := b.apps[app]
	if !ok || cfg.AppID == "" || cfg.InstallationID <= 0 {
		return GitHubHandout{}, newError(ErrInvalidArgument, fmt.Sprintf("GitHub App %q is not configured", app), nil)
	}
	if b.deps.GitHubAppClient == nil {
		return GitHubHandout{}, newError(ErrGitHubUnavailable, "GitHub App client is not configured", nil)
	}

	cacheKey := fmt.Sprintf("%s|%s|%s", app, repo, req.Purpose)
	now := b.now().UTC()
	if cached, hit := b.getCachedInstallToken(cacheKey, now); hit {
		return b.buildGitHubAppHandout(app, req.Purpose, repo, cached, now), nil
	}

	mu := b.lockFor("ghapp:" + cacheKey)
	mu.Lock()
	defer mu.Unlock()

	now = b.now().UTC()
	if cached, hit := b.getCachedInstallToken(cacheKey, now); hit {
		return b.buildGitHubAppHandout(app, req.Purpose, repo, cached, now), nil
	}

	privKey, err := b.secrets.Get(ctx, b.appPrivateKeyRef(app))
	if err != nil {
		if errors.Is(err, secrets.ErrLocked) {
			return GitHubHandout{}, ErrSecretsLocked
		}
		if errors.Is(err, secrets.ErrNotFound) {
			return GitHubHandout{}, newError(ErrTokenNotFound, fmt.Sprintf("private key not stored for GitHub App %s", app), nil)
		}
		return GitHubHandout{}, fmt.Errorf("tokens: load github app key %s: %w", app, err)
	}
	defer privKey.Zero()

	minted, err := b.deps.GitHubAppClient.MintInstallationToken(ctx, GitHubMintParams{
		App:            app,
		AppID:          cfg.AppID,
		InstallationID: cfg.InstallationID,
		PrivateKeyPEM:  privKey,
		Repository:     repo,
		Permissions:    maps.Clone(perms),
	})
	if err != nil {
		b.deps.Metrics.IncTokenRefresh("github_app", "error")
		return GitHubHandout{}, err
	}

	entry := cachedInstallToken{
		token:       secrets.NewSecretBytes(minted.Token.Bytes()),
		expiresAt:   minted.ExpiresAt.UTC(),
		permissions: maps.Clone(perms),
	}
	minted.Token.Zero()

	b.mu.Lock()
	if prev, existed := b.ghAppCache[cacheKey]; existed {
		prev.token.Zero()
	}
	b.ghAppCache[cacheKey] = entry
	b.mu.Unlock()

	b.deps.Metrics.IncTokenRefresh("github_app", "ok")
	actor := req.Actor
	if actor == "" {
		actor = "guildhall-hub"
	}
	if aerr := b.deps.Audit.Record(ctx, AuditEvent{
		Actor:  actor,
		Action: "token.github_minted",
		Target: repo,
		Details: map[string]any{
			"app":         string(app),
			"purpose":     string(req.Purpose),
			"repo":        repo,
			"permissions": maps.Clone(perms),
			"expires_at":  entry.expiresAt.UnixMilli(),
		},
	}); aerr != nil {
		b.logger.Warn("tokens: audit token.github_minted failed", "repo", repo, "err", aerr)
	}
	b.logger.Info("minted GitHub App installation token", "app", app, "purpose", req.Purpose, "repo", repo)
	return b.buildGitHubAppHandout(app, req.Purpose, repo, entry, b.now().UTC()), nil
}

func (b *Broker) getCachedInstallToken(cacheKey string, now time.Time) (cachedInstallToken, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	entry, ok := b.ghAppCache[cacheKey]
	if !ok || entry.token.IsEmpty() {
		return cachedInstallToken{}, false
	}
	if b.needsRefresh(now, entry.expiresAt) {
		return cachedInstallToken{}, false
	}
	return cachedInstallToken{
		token:       secrets.NewSecretBytes(entry.token.Bytes()),
		expiresAt:   entry.expiresAt,
		permissions: maps.Clone(entry.permissions),
	}, true
}

func (b *Broker) buildGitHubAppHandout(app GitHubAppKind, purpose GitHubPurpose, repo string, entry cachedInstallToken, now time.Time) GitHubHandout {
	handoutExp := now.Add(b.handoutTTL)
	if !entry.expiresAt.IsZero() && entry.expiresAt.Before(handoutExp) {
		handoutExp = entry.expiresAt
	}
	return GitHubHandout{
		App:              app,
		Purpose:          purpose,
		Repository:       repo,
		Permissions:      maps.Clone(entry.permissions),
		Token:            secrets.NewSecretBytes(entry.token.Bytes()),
		ExpiresAt:        entry.expiresAt,
		HandoutExpiresAt: handoutExp.UTC(),
	}
}

func (b *Broker) appPrivateKeyRef(app GitHubAppKind) string {
	if cfg, ok := b.apps[app]; ok && cfg.PrivateKeyRef != "" {
		return cfg.PrivateKeyRef
	}
	return githubAppKeyPrefix + "/" + string(app)
}

// resolveGitHubAppPolicy enforces R10 and Master Plan C8:
//   - "guildhall-hub" operates on app repos (push/pr/status) and read-only devinfo_read on guild-devinfo.
//   - "guildhall-devinfo" operates ONLY on guild-devinfo for devinfo_pr_open, devinfo_signing_maintenance,
//     and devinfo_status — NEVER on app repositories and NEVER for general push/pr purposes.
func (b *Broker) resolveGitHubAppPolicy(requestedApp GitHubAppKind, purpose GitHubPurpose, repo string) (GitHubAppKind, map[string]string, error) {
	isDevinfo := b.isDevinfoRepo(repo)

	var requiredApp GitHubAppKind
	var perms map[string]string

	switch purpose {
	case PurposePush:
		if isDevinfo {
			return "", nil, newError(ErrRepoNotAllowed, "purpose push is forbidden on guild-devinfo", nil)
		}
		requiredApp = GitHubAppHub
		perms = map[string]string{"contents": "write"}
	case PurposePR:
		if isDevinfo {
			return "", nil, newError(ErrRepoNotAllowed, "purpose pr is forbidden on guild-devinfo (use devinfo_pr_open)", nil)
		}
		requiredApp = GitHubAppHub
		perms = map[string]string{"contents": "write", "pull_requests": "write"}
	case PurposeStatus:
		if isDevinfo {
			return "", nil, newError(ErrRepoNotAllowed, "purpose status is for app repos (use devinfo_status)", nil)
		}
		requiredApp = GitHubAppHub
		perms = map[string]string{"statuses": "write"}
	case PurposeDevinfoRead:
		if !isDevinfo {
			return "", nil, newError(ErrRepoNotAllowed, "purpose devinfo_read is restricted to guild-devinfo", nil)
		}
		// R10: guildhall-devinfo has contents read on guild-devinfo; C8 also allows hub read-only if requested.
		if requestedApp == GitHubAppHub {
			requiredApp = GitHubAppHub
		} else {
			requiredApp = GitHubAppDevinfo
		}
		perms = map[string]string{"contents": "read"}
	case PurposeDevinfoPROpen:
		if !isDevinfo {
			return "", nil, newError(ErrRepoNotAllowed, "purpose devinfo_pr_open is restricted to guild-devinfo", nil)
		}
		requiredApp = GitHubAppDevinfo
		perms = map[string]string{"contents": "write", "pull_requests": "write"}
	case PurposeDevinfoSigningMaintenance:
		if !isDevinfo {
			return "", nil, newError(ErrRepoNotAllowed, "purpose devinfo_signing_maintenance is restricted to guild-devinfo", nil)
		}
		requiredApp = GitHubAppDevinfo
		perms = map[string]string{"contents": "write"}
	case PurposeDevinfoStatus:
		if !isDevinfo {
			return "", nil, newError(ErrRepoNotAllowed, "purpose devinfo_status is restricted to guild-devinfo", nil)
		}
		requiredApp = GitHubAppDevinfo
		perms = map[string]string{"statuses": "write"}
	default:
		return "", nil, newError(ErrInvalidArgument, fmt.Sprintf("unknown GitHub token purpose %q", purpose), nil)
	}

	if requestedApp != "" && requestedApp != requiredApp {
		return "", nil, newError(ErrPurposeNotAllowed,
			fmt.Sprintf("GitHub App %q is not permitted for purpose %q (requires %q)", requestedApp, purpose, requiredApp), nil)
	}
	return requiredApp, perms, nil
}

func (b *Broker) isDevinfoRepo(repo string) bool {
	norm := strings.ToLower(strings.TrimSpace(repo))
	target := strings.ToLower(b.devinfoRepo)
	if norm == target {
		return true
	}
	if _, name, ok := strings.Cut(norm, "/"); ok {
		return name == target
	}
	return false
}
