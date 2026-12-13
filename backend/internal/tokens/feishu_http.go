package tokens

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/config"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	defaultFeishuTimeout = 15 * time.Second
	maxTokenRespBytes    = 1 << 20
)

// FeishuHTTPConfig configures HTTPFeishuRefresher against Feishu OAuth v2 (default https://open.feishu.cn).
type FeishuHTTPConfig struct {
	APIBase    string
	AppID      string
	AppSecret  secrets.Secret
	HTTPClient *http.Client
	Now        func() time.Time
}

// String redacts AppSecret.
func (c FeishuHTTPConfig) String() string {
	return fmt.Sprintf("FeishuHTTPConfig{APIBase:%q, AppID:%q, AppSecret:%s}", c.APIBase, c.AppID, secrets.Redacted)
}

// HTTPFeishuRefresher calls POST /open-apis/authen/v2/oauth/token with grant_type=refresh_token.
type HTTPFeishuRefresher struct {
	apiBase   string
	appID     string
	appSecret secrets.Secret
	http      *http.Client
	now       func() time.Time
}

// NewHTTPFeishuRefresher constructs an HTTPFeishuRefresher targeting cfg.APIBase.
func NewHTTPFeishuRefresher(cfg FeishuHTTPConfig) (*HTTPFeishuRefresher, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = config.DefaultFeishuAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid feishu api_base %q", cfg.APIBase), err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultFeishuTimeout}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &HTTPFeishuRefresher{
		apiBase:   base,
		appID:     strings.TrimSpace(cfg.AppID),
		appSecret: secrets.NewSecretBytes(cfg.AppSecret.Bytes()),
		http:      hc,
		now:       now,
	}, nil
}

// RefreshUserToken rotates a Feishu user OAuth token pair. Token values never appear in errors.
func (r *HTTPFeishuRefresher) RefreshUserToken(ctx context.Context, refreshToken secrets.Secret) (identity.FeishuUserToken, error) {
	if refreshToken.IsEmpty() {
		return identity.FeishuUserToken{}, newError(ErrFeishuReauthRequired, "missing Feishu refresh token", nil)
	}
	if r.appID == "" || r.appSecret.IsEmpty() {
		return identity.FeishuUserToken{}, newError(ErrInvalidArgument, "feishu app_id and app_secret are required to refresh user tokens", nil)
	}

	reqBody := map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     r.appID,
		"client_secret": r.appSecret.Value(),
		"refresh_token": refreshToken.Value(),
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return identity.FeishuUserToken{}, fmt.Errorf("tokens: encode feishu refresh body: %w", err)
	}
	defer secrets.ZeroBytes(rawBody)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.apiBase+"/open-apis/authen/v2/oauth/token", bytes.NewReader(rawBody))
	if err != nil {
		return identity.FeishuUserToken{}, newError(ErrFeishuUnreachable, "build feishu refresh request failed", nil)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := r.http.Do(req)
	if err != nil {
		safeMsg := secrets.ScrubString(err.Error(), refreshToken, r.appSecret)
		return identity.FeishuUserToken{}, newError(ErrFeishuUnreachable, "feishu refresh request failed: "+safeMsg, nil)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenRespBytes))
	if err != nil {
		return identity.FeishuUserToken{}, newError(ErrFeishuUnreachable, "read feishu refresh response failed", nil)
	}
	defer secrets.ZeroBytes(rawResp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return identity.FeishuUserToken{}, newError(ErrFeishuReauthRequired, fmt.Sprintf("feishu token refresh HTTP %d", resp.StatusCode), nil)
	}

	var parsed struct {
		Code                  int    `json:"code"`
		Error                 string `json:"error"`
		AccessToken           string `json:"access_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshToken          string `json:"refresh_token"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		Scope                 string `json:"scope"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil {
		return identity.FeishuUserToken{}, newError(ErrFeishuUnreachable, "decode feishu refresh response failed", nil)
	}
	if parsed.Code != 0 || parsed.Error != "" || parsed.AccessToken == "" {
		return identity.FeishuUserToken{}, newError(ErrFeishuReauthRequired,
			fmt.Sprintf("feishu refresh rejected (code=%d, error=%s)", parsed.Code, parsed.Error), nil)
	}

	now := r.now().UTC()
	expIn := parsed.ExpiresIn
	if expIn <= 0 {
		expIn = 7200
	}
	refExpIn := parsed.RefreshTokenExpiresIn
	if refExpIn <= 0 {
		refExpIn = 30 * 24 * 3600
	}
	nextRefresh := parsed.RefreshToken
	if nextRefresh == "" {
		nextRefresh = refreshToken.Value()
	}
	return identity.FeishuUserToken{
		AccessToken:      parsed.AccessToken,
		RefreshToken:     nextRefresh,
		ExpiresAt:        now.Add(time.Duration(expIn) * time.Second),
		RefreshExpiresAt: now.Add(time.Duration(refExpIn) * time.Second),
		Scope:            parsed.Scope,
	}, nil
}
