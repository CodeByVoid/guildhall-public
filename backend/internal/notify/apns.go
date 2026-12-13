package notify

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	// DefaultAPNsProductionURL is Apple's HTTP/2 production APNs endpoint.
	DefaultAPNsProductionURL = "https://api.push.apple.com"
	// DefaultAPNsSandboxURL is Apple's HTTP/2 sandbox APNs endpoint.
	DefaultAPNsSandboxURL = "https://api.sandbox.push.apple.com"
	// DefaultAPNsTokenTTL caches ES256 provider JWTs for 50 minutes (Apple allows up to 60 minutes).
	DefaultAPNsTokenTTL = 50 * time.Minute
	// DefaultAPNsTopic is the default Guild Hall iOS bundle identifier.
	DefaultAPNsTopic = "com.example.guildhall"
)

// APNsConfig configures APNsSender.
type APNsConfig struct {
	ProductionBaseURL string
	SandboxBaseURL    string
	DefaultTopic      string
	TokenTTL          time.Duration
	HTTPClient        *http.Client
	KeyProvider       KeyProvider
	Now               func() time.Time
	Logger            *slog.Logger
}

// APNsSender sends push notifications over HTTP/2 to Apple Push Notification service using a
// pure-Go ES256 provider token (JWT) loaded exclusively from KeyProvider (WP-223 [DC]).
type APNsSender struct {
	prodBaseURL string
	sandBaseURL string
	topic       string
	tokenTTL    time.Duration
	client      *http.Client
	keys        KeyProvider
	now         func() time.Time
	logger      *slog.Logger

	mu          sync.Mutex
	creds       *APNsCredentials
	cachedJWT   string
	jwtIssuedAt time.Time
	closed      bool
}

// NewAPNsSender constructs an HTTP/2 APNs sender. Keys are loaded lazily from cfg.KeyProvider
// (strictly via guild-signer / isolated helper memory, never from guildd env vars).
func NewAPNsSender(cfg APNsConfig) *APNsSender {
	prodURL := strings.TrimRight(strings.TrimSpace(cfg.ProductionBaseURL), "/")
	if prodURL == "" {
		prodURL = DefaultAPNsProductionURL
	}
	sandURL := strings.TrimRight(strings.TrimSpace(cfg.SandboxBaseURL), "/")
	if sandURL == "" {
		sandURL = DefaultAPNsSandboxURL
	}
	topic := strings.TrimSpace(cfg.DefaultTopic)
	if topic == "" {
		topic = DefaultAPNsTopic
	}
	ttl := cfg.TokenTTL
	if ttl <= 0 {
		ttl = DefaultAPNsTokenTTL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		tr := &http.Transport{
			ForceAttemptHTTP2: true,
		}
		httpClient = &http.Client{
			Transport: tr,
			Timeout:   10 * time.Second,
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &APNsSender{
		prodBaseURL: prodURL,
		sandBaseURL: sandURL,
		topic:       topic,
		tokenTTL:    ttl,
		client:      httpClient,
		keys:        cfg.KeyProvider,
		now:         nowFn,
		logger:      logger,
	}
}

// Close zeroes all in-memory APNs signing key bytes and clears any cached provider JWT.
func (a *APNsSender) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	if a.creds != nil {
		a.creds.Zero()
		a.creds = nil
	}
	a.cachedJWT = ""
	a.jwtIssuedAt = time.Time{}
	return nil
}

// DeliverAPNs sends one push payload over HTTP/2 to deviceToken in the given environment.
// Returns ErrUnregisteredToken when APNs responds with 410 Gone or Unregistered/BadDeviceToken.
func (a *APNsSender) DeliverAPNs(ctx context.Context, deviceToken, environment string, payload PushPayload) error {
	if a == nil || a.keys == nil {
		return ErrProviderNotConfigured
	}
	tok := strings.TrimSpace(deviceToken)
	if tok == "" {
		return wrapWire(ErrInvalidArgument, "APNs device token is empty", nil)
	}

	jwtToken, topic, err := a.bearerToken(ctx, false)
	if err != nil {
		return err
	}

	status, reason, err := a.postAPNs(ctx, tok, environment, jwtToken, topic, payload)
	if err != nil {
		return err
	}
	if status == http.StatusForbidden && reason == "ExpiredProviderToken" {
		jwtToken, topic, err = a.bearerToken(ctx, true)
		if err != nil {
			return err
		}
		status, reason, err = a.postAPNs(ctx, tok, environment, jwtToken, topic, payload)
		if err != nil {
			return err
		}
	}

	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusGone ||
		strings.EqualFold(reason, "Unregistered") ||
		strings.EqualFold(reason, "BadDeviceToken"):
		return fmt.Errorf("%w: apns status=%d reason=%s", ErrUnregisteredToken, status, reason)
	default:
		return fmt.Errorf("%w: apns status=%d reason=%s", ErrDeliveryFailed, status, reason)
	}
}

func (a *APNsSender) bearerToken(ctx context.Context, forceRefresh bool) (jwtToken, topic string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed {
		return "", "", fmt.Errorf("%w: APNs sender closed", ErrKeyUnavailable)
	}
	if a.creds == nil {
		creds, loadErr := a.keys.LoadAPNsKey(ctx)
		if loadErr != nil {
			return "", "", loadErr
		}
		if creds == nil || creds.PrivateKey() == nil {
			return "", "", fmt.Errorf("%w: APNs key provider returned empty key", ErrKeyUnavailable)
		}
		a.creds = creds
	}

	topic = a.creds.Topic
	if topic == "" {
		topic = a.topic
	}
	now := a.now().UTC()
	if !forceRefresh && a.cachedJWT != "" && now.Sub(a.jwtIssuedAt) < a.tokenTTL {
		return a.cachedJWT, topic, nil
	}

	signed, err := SignAPNsJWT(a.creds.KeyID, a.creds.TeamID, a.creds.PrivateKey(), now)
	if err != nil {
		return "", "", err
	}
	a.cachedJWT = signed
	a.jwtIssuedAt = now
	return signed, topic, nil
}

func (a *APNsSender) postAPNs(
	ctx context.Context,
	deviceToken, environment, jwtToken, topic string,
	payload PushPayload,
) (int, string, error) {
	baseURL := a.prodBaseURL
	if strings.EqualFold(strings.TrimSpace(environment), EnvSandbox) {
		baseURL = a.sandBaseURL
	}
	endpoint := baseURL + "/3/device/" + url.PathEscape(deviceToken)

	bodyBytes, err := buildAPNsJSON(payload)
	if err != nil {
		return 0, "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, "", fmt.Errorf("notify: build APNs request: %w", err)
	}
	req.Header.Set("authorization", "bearer "+jwtToken)
	req.Header.Set("apns-topic", topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-id", formatAPNsUUID())
	req.Header.Set("content-type", "application/json")
	if strings.TrimSpace(payload.CollapseID) != "" {
		req.Header.Set("apns-collapse-id", payload.CollapseID)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("%w: APNs HTTP/2 request: %v", ErrDeliveryFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	var apnsErr struct {
		Reason string `json:"reason"`
	}
	if len(respBody) > 0 {
		_ = json.Unmarshal(respBody, &apnsErr)
	}
	return resp.StatusCode, apnsErr.Reason, nil
}

type apnsEnvelope struct {
	APS       apnsAPS       `json:"aps"`
	GuildHall apnsGuildHall `json:"guildhall"`
}

type apnsAPS struct {
	Alert             apnsAlert `json:"alert"`
	Sound             string    `json:"sound,omitempty"`
	InterruptionLevel string    `json:"interruption-level,omitempty"`
	MutableContent    int       `json:"mutable-content,omitempty"`
	ThreadID          string    `json:"thread-id,omitempty"`
}

type apnsAlert struct {
	Title    string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"`
	Body     string `json:"body,omitempty"`
}

type apnsGuildHall struct {
	NotificationID  string `json:"notification_id,omitempty"`
	Kind            string `json:"kind"`
	DeepLink        string `json:"deep_link"`
	ThreadID        string `json:"thread_id,omitempty"`
	Seq             int64  `json:"seq,omitempty"`
	AlertID         string `json:"alert_id,omitempty"`
	AlertKind       string `json:"alert_kind,omitempty"`
	Severity        string `json:"severity,omitempty"`
	EscalationLevel int32  `json:"escalation_level,omitempty"`
	Private         bool   `json:"private"`
}

func buildAPNsJSON(p PushPayload) ([]byte, error) {
	interruption := p.InterruptionLevel
	if interruption == "" {
		if p.Critical {
			interruption = "time-sensitive"
		} else {
			interruption = "active"
		}
	}
	mutableContent := 1
	if p.Private {
		// D2: private-thread push notifications never fetch or display private text on lock screens.
		mutableContent = 0
	}
	threadGroup := p.ThreadID
	if threadGroup == "" && p.AlertID != "" {
		threadGroup = "alert:" + p.AlertID
	}
	env := apnsEnvelope{
		APS: apnsAPS{
			Alert: apnsAlert{
				Title:    p.Title,
				Subtitle: p.Subtitle,
				Body:     p.Body,
			},
			Sound:             "default",
			InterruptionLevel: interruption,
			MutableContent:    mutableContent,
			ThreadID:          threadGroup,
		},
		GuildHall: apnsGuildHall{
			NotificationID:  p.NotificationID,
			Kind:            string(p.Kind),
			DeepLink:        p.DeepLink,
			ThreadID:        p.ThreadID,
			Seq:             p.Seq,
			AlertID:         p.AlertID,
			AlertKind:       p.AlertKind,
			Severity:        p.Severity,
			EscalationLevel: p.EscalationLevel,
			Private:         p.Private,
		},
	}
	b, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("notify: marshal APNs payload: %w", err)
	}
	return b, nil
}

// SignAPNsJWT builds a pure-Go ES256 (ECDSA P-256 + SHA-256, IEEE P1363 64-byte R||S) APNs
// provider authentication token per Apple's Token-Based Connection Trust specification.
func SignAPNsJWT(keyID, teamID string, priv *ecdsa.PrivateKey, now time.Time) (string, error) {
	if strings.TrimSpace(keyID) == "" || strings.TrimSpace(teamID) == "" || priv == nil {
		return "", fmt.Errorf("%w: APNs JWT signing requires key_id, team_id, and private key", ErrKeyUnavailable)
	}
	headerBytes, err := json.Marshal(struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}{
		Alg: "ES256",
		Kid: keyID,
	})
	if err != nil {
		return "", fmt.Errorf("notify: encode APNs JWT header: %w", err)
	}
	claimsBytes, err := json.Marshal(struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
	}{
		Iss: teamID,
		Iat: now.UTC().Unix(),
	})
	if err != nil {
		return "", fmt.Errorf("notify: encode APNs JWT claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)

	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return "", fmt.Errorf("notify: sign APNs ES256 JWT: %w", err)
	}

	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	defer secrets.ZeroBytes(sig)

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// VerifyAPNsJWT cryptographically verifies an APNs ES256 JWT against pub and returns (kid, iss, iat).
func VerifyAPNsJWT(token string, pub *ecdsa.PublicKey) (kid, iss string, iat int64, err error) {
	if pub == nil {
		return "", "", 0, errors.New("notify: public key is required")
	}
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return "", "", 0, errors.New("notify: malformed JWT")
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", 0, fmt.Errorf("notify: decode JWT header: %w", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerRaw, &hdr); err != nil {
		return "", "", 0, fmt.Errorf("notify: parse JWT header: %w", err)
	}
	if hdr.Alg != "ES256" {
		return "", "", 0, fmt.Errorf("notify: unexpected APNs JWT alg %q", hdr.Alg)
	}

	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", 0, fmt.Errorf("notify: decode JWT claims: %w", err)
	}
	var clm struct {
		Iss string `json:"iss"`
		Iat int64  `json:"iat"`
	}
	if err := json.Unmarshal(claimsRaw, &clm); err != nil {
		return "", "", 0, fmt.Errorf("notify: parse JWT claims: %w", err)
	}

	sigRaw, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigRaw) != 64 {
		return "", "", 0, errors.New("notify: invalid ES256 JWT signature length")
	}
	r := new(big.Int).SetBytes(sigRaw[:32])
	s := new(big.Int).SetBytes(sigRaw[32:])

	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, digest[:], r, s) {
		return "", "", 0, errors.New("notify: invalid ES256 JWT signature")
	}
	return hdr.Kid, clm.Iss, clm.Iat, nil
}

func formatAPNsUUID() string {
	id := ulid.Make()
	b := id[:]
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
