package tokens

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	defaultGitHubAPIBase = "https://api.github.com"
	defaultGitHubTimeout = 15 * time.Second
)

// GitHubHTTPConfig configures HTTPGitHubAppClient.
type GitHubHTTPConfig struct {
	APIBase    string
	HTTPClient *http.Client
	Now        func() time.Time
}

// HTTPGitHubAppClient mints narrowed single-repository installation access tokens via
// POST /app/installations/<id>/access_tokens using an RS256 GitHub App JWT (Master Plan C8, R10).
type HTTPGitHubAppClient struct {
	apiBase string
	http    *http.Client
	now     func() time.Time
}

// NewHTTPGitHubAppClient constructs an HTTPGitHubAppClient targeting cfg.APIBase.
func NewHTTPGitHubAppClient(cfg GitHubHTTPConfig) (*HTTPGitHubAppClient, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if base == "" {
		base = defaultGitHubAPIBase
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("invalid github api_base %q", cfg.APIBase), err)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultGitHubTimeout}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &HTTPGitHubAppClient{
		apiBase: base,
		http:    hc,
		now:     now,
	}, nil
}

// MintInstallationToken signs a short-lived RS256 App JWT from params.PrivateKeyPEM and requests a
// single-repository installation token with the narrowest requested permissions.
func (c *HTTPGitHubAppClient) MintInstallationToken(ctx context.Context, params GitHubMintParams) (GitHubInstallationToken, error) {
	if params.AppID == "" || params.InstallationID <= 0 {
		return GitHubInstallationToken{}, newError(ErrInvalidArgument, "github app_id and installation_id are required", nil)
	}
	if params.PrivateKeyPEM.IsEmpty() {
		return GitHubInstallationToken{}, newError(ErrInvalidArgument, "github app private key is required", nil)
	}
	if params.Repository == "" {
		return GitHubInstallationToken{}, newError(ErrInvalidArgument, "single target repository is required", nil)
	}

	pemBytes := params.PrivateKeyPEM.Bytes()
	defer secrets.ZeroBytes(pemBytes)
	privKey, err := parseRSAPrivateKey(pemBytes)
	if err != nil {
		return GitHubInstallationToken{}, newError(ErrInvalidArgument, "invalid GitHub App RSA private key", nil)
	}

	jwtStr, err := signGitHubAppJWT(params.AppID, privKey, c.now().UTC())
	if err != nil {
		return GitHubInstallationToken{}, fmt.Errorf("tokens: sign github app jwt: %w", err)
	}
	jwtSec := secrets.NewSecret(jwtStr)
	defer jwtSec.Zero()

	// Narrow to strictly one repository (Master Plan C8, R10).
	repoName := params.Repository
	if _, name, ok := strings.Cut(repoName, "/"); ok && name != "" {
		repoName = name
	}
	payload := map[string]any{
		"repositories": []string{repoName},
		"permissions":  params.Permissions,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return GitHubInstallationToken{}, fmt.Errorf("tokens: marshal github mint payload: %w", err)
	}

	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", c.apiBase, params.InstallationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return GitHubInstallationToken{}, newError(ErrGitHubUnavailable, "build github mint request failed", nil)
	}
	req.Header.Set("Authorization", "Bearer "+jwtSec.Value())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.http.Do(req)
	if err != nil {
		safeMsg := secrets.ScrubString(err.Error(), jwtSec, params.PrivateKeyPEM)
		return GitHubInstallationToken{}, newError(ErrGitHubUnavailable, "github token mint failed: "+safeMsg, nil)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenRespBytes))
	if err != nil {
		return GitHubInstallationToken{}, newError(ErrGitHubUnavailable, "read github mint response failed", nil)
	}
	defer secrets.ZeroBytes(rawResp)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return GitHubInstallationToken{}, newError(ErrGitHubUnavailable, fmt.Sprintf("github installation token HTTP %d", resp.StatusCode), nil)
	}

	var parsed struct {
		Token       string            `json:"token"`
		ExpiresAt   string            `json:"expires_at"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := json.Unmarshal(rawResp, &parsed); err != nil || parsed.Token == "" {
		return GitHubInstallationToken{}, newError(ErrGitHubUnavailable, "decode github installation token failed", nil)
	}
	exp, err := time.Parse(time.RFC3339, parsed.ExpiresAt)
	if err != nil {
		exp = c.now().UTC().Add(time.Hour)
	}
	return GitHubInstallationToken{
		Token:       secrets.NewSecret(parsed.Token),
		ExpiresAt:   exp.UTC(),
		Repository:  params.Repository,
		Permissions: parsed.Permissions,
	}, nil
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return rsaKey, nil
}

func signGitHubAppJWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": appID,
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
