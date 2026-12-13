package notify

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultFCMBaseURL is Google's Firebase Cloud Messaging HTTP v1 base URL.
	DefaultFCMBaseURL = "https://fcm.googleapis.com"
	// DefaultFCMScope is the OAuth2 scope required by FCM HTTP v1.
	DefaultFCMScope = "https://www.googleapis.com/auth/firebase.messaging"
	// DefaultFCMRefreshMargin refreshes cached OAuth2 access tokens 5 minutes before expiry.
	DefaultFCMRefreshMargin = 5 * time.Minute
	// fcmJWTGrantType is the RFC 7523 OAuth2 JWT bearer grant type.
	fcmJWTGrantType = "urn:ietf:params:oauth:grant-type:jwt-bearer"
)

// FCMConfig configures FCMSender.
type FCMConfig struct {
	BaseURL            string
	TokenURI           string // optional override (defaults to service account token_uri)
	TokenRefreshMargin time.Duration
	HTTPClient         *http.Client
	KeyProvider        KeyProvider
	Now                func() time.Time
	Logger             *slog.Logger
}

// FCMSender sends Android push notifications via Firebase Cloud Messaging HTTP v1 using pure-Go
// RS256 OAuth2 service-account token exchange, with keys loaded strictly via KeyProvider (WP-223).
type FCMSender struct {
	baseURL       string
	tokenOverride string
	refreshMargin time.Duration
	client        *http.Client
	keys          KeyProvider
	now           func() time.Time
	logger        *slog.Logger

	mu             sync.Mutex
	creds          *FCMCredentials
	accessToken    string
	accessTokenExp time.Time
	closed         bool
}

// NewFCMSender creates an FCM HTTP v1 sender backed by cfg.KeyProvider.
func NewFCMSender(cfg FCMConfig) *FCMSender {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		baseURL = DefaultFCMBaseURL
	}
	margin := cfg.TokenRefreshMargin
	if margin <= 0 {
		margin = DefaultFCMRefreshMargin
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &FCMSender{
		baseURL:       baseURL,
		tokenOverride: strings.TrimSpace(cfg.TokenURI),
		refreshMargin: margin,
		client:        httpClient,
		keys:          cfg.KeyProvider,
		now:           nowFn,
		logger:        logger,
	}
}

// Close zeroes all in-memory RSA service-account key bytes and clears cached OAuth2 tokens.
func (f *FCMSender) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	if f.creds != nil {
		f.creds.Zero()
		f.creds = nil
	}
	f.accessToken = ""
	f.accessTokenExp = time.Time{}
	return nil
}

// DeliverFCM sends one push notification via FCM HTTP v1.
// Returns ErrUnregisteredToken when FCM reports UNREGISTERED / 404 NOT_FOUND.
func (f *FCMSender) DeliverFCM(ctx context.Context, deviceToken string, payload PushPayload) error {
	if f == nil || f.keys == nil {
		return ErrProviderNotConfigured
	}
	tok := strings.TrimSpace(deviceToken)
	if tok == "" {
		return wrapWire(ErrInvalidArgument, "FCM device token is empty", nil)
	}

	accessTok, projectID, err := f.oauthAccessToken(ctx, false)
	if err != nil {
		return err
	}

	status, errCode, statusStr, err := f.postFCM(ctx, projectID, accessTok, tok, payload)
	if err != nil {
		return err
	}
	if status == http.StatusUnauthorized {
		accessTok, projectID, err = f.oauthAccessToken(ctx, true)
		if err != nil {
			return err
		}
		status, errCode, statusStr, err = f.postFCM(ctx, projectID, accessTok, tok, payload)
		if err != nil {
			return err
		}
	}

	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound ||
		strings.EqualFold(errCode, "UNREGISTERED") ||
		strings.EqualFold(statusStr, "NOT_FOUND"):
		return fmt.Errorf("%w: fcm status=%d code=%s", ErrUnregisteredToken, status, errCode)
	default:
		return fmt.Errorf("%w: fcm status=%d code=%s status_str=%s", ErrDeliveryFailed, status, errCode, statusStr)
	}
}

func (f *FCMSender) oauthAccessToken(ctx context.Context, forceRefresh bool) (accessToken, projectID string, err error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return "", "", fmt.Errorf("%w: FCM sender closed", ErrKeyUnavailable)
	}
	if f.creds == nil {
		creds, loadErr := f.keys.LoadFCMKey(ctx)
		if loadErr != nil {
			f.mu.Unlock()
			return "", "", loadErr
		}
		if creds == nil || creds.PrivateKey() == nil {
			f.mu.Unlock()
			return "", "", fmt.Errorf("%w: FCM key provider returned empty key", ErrKeyUnavailable)
		}
		f.creds = creds
	}

	now := f.now().UTC()
	if !forceRefresh && f.accessToken != "" && now.Add(f.refreshMargin).Before(f.accessTokenExp) {
		tok, proj := f.accessToken, f.creds.ProjectID
		f.mu.Unlock()
		return tok, proj, nil
	}

	tokenURI := f.tokenOverride
	if tokenURI == "" {
		tokenURI = f.creds.TokenURI
	}
	if tokenURI == "" {
		tokenURI = DefaultFCMTokenURI
	}
	assertion, signErr := SignFCMAssertionJWT(f.creds.ClientEmail, f.creds.PrivateKeyID, tokenURI, f.creds.PrivateKey(), now)
	projID := f.creds.ProjectID
	f.mu.Unlock()

	if signErr != nil {
		return "", "", signErr
	}

	form := url.Values{}
	form.Set("grant_type", fcmJWTGrantType)
	form.Set("assertion", assertion)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", fmt.Errorf("notify: build FCM OAuth2 token request: %w", err)
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded")

	resp, err := f.client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("%w: FCM OAuth2 token exchange: %v", ErrDeliveryFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("%w: FCM OAuth2 status=%d", ErrDeliveryFailed, resp.StatusCode)
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(rawResp, &tokenResp); err != nil || strings.TrimSpace(tokenResp.AccessToken) == "" {
		return "", "", fmt.Errorf("%w: invalid FCM OAuth2 token response", ErrDeliveryFailed)
	}
	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}

	f.mu.Lock()
	if !f.closed {
		f.accessToken = tokenResp.AccessToken
		f.accessTokenExp = now.Add(ttl)
	}
	f.mu.Unlock()
	return tokenResp.AccessToken, projID, nil
}

func (f *FCMSender) postFCM(
	ctx context.Context,
	projectID, accessToken, deviceToken string,
	payload PushPayload,
) (status int, fcmErrCode, fcmStatus string, err error) {
	endpoint := fmt.Sprintf("%s/v1/projects/%s/messages:send", f.baseURL, url.PathEscape(projectID))
	bodyBytes, err := buildFCMJSON(deviceToken, payload)
	if err != nil {
		return 0, "", "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, "", "", fmt.Errorf("notify: build FCM request: %w", err)
	}
	req.Header.Set("authorization", "Bearer "+accessToken)
	req.Header.Set("content-type", "application/json")

	resp, err := f.client.Do(req)
	if err != nil {
		return 0, "", "", fmt.Errorf("%w: FCM HTTP v1 request: %v", ErrDeliveryFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 32*1024))
	var fcmErr struct {
		Error struct {
			Status  string `json:"status"`
			Details []struct {
				ErrorCode string `json:"errorCode"`
			} `json:"details"`
		} `json:"error"`
	}
	if len(rawResp) > 0 {
		_ = json.Unmarshal(rawResp, &fcmErr)
	}
	code := ""
	for _, d := range fcmErr.Error.Details {
		if d.ErrorCode != "" {
			code = d.ErrorCode
			break
		}
	}
	return resp.StatusCode, code, fcmErr.Error.Status, nil
}

type fcmEnvelope struct {
	Message fcmPayload `json:"message"`
}

type fcmPayload struct {
	Token        string            `json:"token"`
	Notification *fcmNotification  `json:"notification,omitempty"`
	Data         map[string]string `json:"data"`
	Android      *fcmAndroidConfig `json:"android,omitempty"`
}

type fcmNotification struct {
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
}

type fcmAndroidConfig struct {
	Priority     string                 `json:"priority"`
	CollapseKey  string                 `json:"collapse_key,omitempty"`
	Notification *fcmAndroidNotifConfig `json:"notification,omitempty"`
}

type fcmAndroidNotifConfig struct {
	ChannelID string `json:"channel_id,omitempty"`
}

func buildFCMJSON(deviceToken string, p PushPayload) ([]byte, error) {
	channelID := p.AndroidChannelID
	if channelID == "" {
		if p.AlertID != "" || p.Kind == EventAlertRouted {
			channelID = "guildhall_alerts"
		} else {
			channelID = "guildhall_messages"
		}
	}
	data := map[string]string{
		"kind":      string(p.Kind),
		"deep_link": p.DeepLink,
		"private":   strconv.FormatBool(p.Private),
	}
	if p.NotificationID != "" {
		data["notification_id"] = p.NotificationID
	}
	if p.ThreadID != "" {
		data["thread_id"] = p.ThreadID
	}
	if p.Seq > 0 {
		data["seq"] = strconv.FormatInt(p.Seq, 10)
	}
	if p.AlertID != "" {
		data["alert_id"] = p.AlertID
	}
	if p.AlertKind != "" {
		data["alert_kind"] = p.AlertKind
	}
	if p.Severity != "" {
		data["severity"] = p.Severity
	}
	if p.EscalationLevel > 0 || p.AlertID != "" {
		data["escalation_level"] = strconv.FormatInt(int64(p.EscalationLevel), 10)
	}

	env := fcmEnvelope{
		Message: fcmPayload{
			Token: deviceToken,
			Notification: &fcmNotification{
				Title: p.Title,
				Body:  p.Body,
			},
			Data: data,
			Android: &fcmAndroidConfig{
				Priority:    "HIGH",
				CollapseKey: p.CollapseID,
				Notification: &fcmAndroidNotifConfig{
					ChannelID: channelID,
				},
			},
		},
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("notify: marshal FCM payload: %w", err)
	}
	return b, nil
}

// SignFCMAssertionJWT builds a pure-Go RS256 OAuth2 JWT assertion for Google's token endpoint.
func SignFCMAssertionJWT(clientEmail, keyID, audience string, priv *rsa.PrivateKey, now time.Time) (string, error) {
	if strings.TrimSpace(clientEmail) == "" || strings.TrimSpace(audience) == "" || priv == nil {
		return "", fmt.Errorf("%w: FCM OAuth2 JWT requires client_email, audience, and RSA private key", ErrKeyUnavailable)
	}
	hdr := map[string]string{
		"alg": "RS256",
		"typ": "JWT",
	}
	if strings.TrimSpace(keyID) != "" {
		hdr["kid"] = keyID
	}
	headerBytes, err := json.Marshal(hdr)
	if err != nil {
		return "", fmt.Errorf("notify: encode FCM JWT header: %w", err)
	}
	iat := now.UTC().Unix()
	claimsBytes, err := json.Marshal(struct {
		Iss   string `json:"iss"`
		Scope string `json:"scope"`
		Aud   string `json:"aud"`
		Iat   int64  `json:"iat"`
		Exp   int64  `json:"exp"`
	}{
		Iss:   clientEmail,
		Scope: DefaultFCMScope,
		Aud:   audience,
		Iat:   iat,
		Exp:   iat + 3600,
	})
	if err != nil {
		return "", fmt.Errorf("notify: encode FCM JWT claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("notify: sign FCM RS256 JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// VerifyFCMAssertionJWT cryptographically verifies an RS256 Google OAuth2 assertion against pub.
func VerifyFCMAssertionJWT(assertion string, pub *rsa.PublicKey) (iss, aud, scope string, iat, exp int64, err error) {
	if pub == nil {
		return "", "", "", 0, 0, errors.New("notify: RSA public key is required")
	}
	parts := strings.Split(strings.TrimSpace(assertion), ".")
	if len(parts) != 3 {
		return "", "", "", 0, 0, errors.New("notify: malformed JWT assertion")
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", "", 0, 0, fmt.Errorf("notify: decode FCM JWT header: %w", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerRaw, &hdr); err != nil {
		return "", "", "", 0, 0, fmt.Errorf("notify: parse FCM JWT header: %w", err)
	}
	if hdr.Alg != "RS256" {
		return "", "", "", 0, 0, fmt.Errorf("notify: unexpected FCM JWT alg %q", hdr.Alg)
	}

	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", "", 0, 0, fmt.Errorf("notify: decode FCM JWT claims: %w", err)
	}
	var clm struct {
		Iss   string `json:"iss"`
		Scope string `json:"scope"`
		Aud   string `json:"aud"`
		Iat   int64  `json:"iat"`
		Exp   int64  `json:"exp"`
	}
	if err := json.Unmarshal(claimsRaw, &clm); err != nil {
		return "", "", "", 0, 0, fmt.Errorf("notify: parse FCM JWT claims: %w", err)
	}

	sigRaw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", "", "", 0, 0, fmt.Errorf("notify: decode FCM JWT signature: %w", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sigRaw); err != nil {
		return "", "", "", 0, 0, fmt.Errorf("notify: verify FCM RS256 signature: %w", err)
	}
	return clm.Iss, clm.Aud, clm.Scope, clm.Iat, clm.Exp, nil
}
