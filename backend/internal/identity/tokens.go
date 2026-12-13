package identity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Token lifetimes fixed by Dev Plan §2.2 step 4 and Master Plan C1.
const (
	DefaultAccessTokenTTL  = 15 * time.Minute
	DefaultRefreshTokenTTL = 30 * 24 * time.Hour

	accessTokenPrefix  = "gh1"
	refreshTokenPrefix = "ghr1"
)

// ClientKind is the platform recorded on each device row (Master Plan C1, common.proto).
type ClientKind string

const (
	ClientKindUnspecified ClientKind = ""
	ClientKindMacOS       ClientKind = "macos"
	ClientKindWindows     ClientKind = "windows"
	ClientKindIOS         ClientKind = "ios"
	ClientKindIPadOS      ClientKind = "ipados"
	ClientKindAndroid     ClientKind = "android"
	ClientKindH5          ClientKind = "h5"
	ClientKindTVOS        ClientKind = "tvos"
	ClientKindWebWall     ClientKind = "web_wall"
	ClientKindGuildctl    ClientKind = "guildctl"
)

// ValidClientKind reports whether k is a known client kind.
func ValidClientKind(k ClientKind) bool {
	switch k {
	case ClientKindMacOS, ClientKindWindows, ClientKindIOS, ClientKindIPadOS,
		ClientKindAndroid, ClientKindH5, ClientKindTVOS, ClientKindWebWall, ClientKindGuildctl:
		return true
	default:
		return false
	}
}

// RedirectKind determines where /auth/feishu/callback redirects after exchanging the Feishu code.
type RedirectKind string

const (
	RedirectKindAppScheme RedirectKind = "app_scheme"
	RedirectKindLoopback  RedirectKind = "loopback"
	RedirectKindH5        RedirectKind = "h5"
	RedirectKindReauth    RedirectKind = "reauth"
)

// Session is the verified caller identity returned by VerifyAccessToken and propagated via context
// for stream (WP-016) and api (WP-017).
type Session struct {
	MemberID     string
	DeviceID     string
	RolesVersion int64
	ClientKind   ClientKind
	ExpiresAt    time.Time
	ReauthAt     *time.Time
}

type sessionCtxKey struct{}

// WithSession attaches a verified Session to ctx.
func WithSession(ctx context.Context, sess Session) context.Context {
	return context.WithValue(ctx, sessionCtxKey{}, sess)
}

// SessionFromContext retrieves the verified Session attached to ctx.
func SessionFromContext(ctx context.Context) (Session, bool) {
	sess, ok := ctx.Value(sessionCtxKey{}).(Session)
	return sess, ok
}

// ExtractBearerToken parses an HTTP "Authorization: Bearer <token>" header value.
func ExtractBearerToken(header string) (string, bool) {
	header = strings.TrimSpace(header)
	if len(header) < len("Bearer ")+1 {
		return "", false
	}
	if !strings.EqualFold(header[:len("Bearer ")], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(header[len("Bearer "):])
	if tok == "" {
		return "", false
	}
	return tok, true
}

// deriveSubkey derives a 32-byte domain-separated HMAC subkey from a master/session key.
func deriveSubkey(master []byte, domain string) []byte {
	mac := hmac.New(sha256.New, master)
	_, _ = mac.Write([]byte("guildhall:identity:v1:"))
	_, _ = mac.Write([]byte(domain))
	return mac.Sum(nil)
}

// mintAccessToken creates a self-verifying access token in Master Plan C1 format:
// gh1.<device_id>.<expires_ms>.<mac>, where mac = HMAC-SHA256(accessKey, device_id || expires_ms || roles_version).
func mintAccessToken(accessKey []byte, deviceID string, expiresAt time.Time, rolesVersion int64) string {
	expMs := expiresAt.UnixMilli()
	sig := computeAccessMAC(accessKey, deviceID, expMs, rolesVersion)
	return accessTokenPrefix + "." + deviceID + "." + strconv.FormatInt(expMs, 10) + "." +
		base64.RawURLEncoding.EncodeToString(sig)
}

func computeAccessMAC(accessKey []byte, deviceID string, expiresMs, rolesVersion int64) []byte {
	mac := hmac.New(sha256.New, accessKey)
	_, _ = mac.Write([]byte(accessTokenPrefix))
	_, _ = mac.Write([]byte{'|'})
	_, _ = mac.Write([]byte(deviceID))
	_, _ = mac.Write([]byte{'|'})
	_, _ = mac.Write([]byte(strconv.FormatInt(expiresMs, 10)))
	_, _ = mac.Write([]byte{'|'})
	_, _ = mac.Write([]byte(strconv.FormatInt(rolesVersion, 10)))
	return mac.Sum(nil)
}

type parsedAccessToken struct {
	deviceID  string
	expiresMs int64
	mac       []byte
}

func parseAccessToken(tok string) (parsedAccessToken, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 4 || parts[0] != accessTokenPrefix || parts[1] == "" {
		return parsedAccessToken{}, false
	}
	expMs, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || expMs <= 0 {
		return parsedAccessToken{}, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(sig) != sha256.Size {
		return parsedAccessToken{}, false
	}
	return parsedAccessToken{
		deviceID:  parts[1],
		expiresMs: expMs,
		mac:       sig,
	}, true
}

// mintRefreshToken creates a device-bound, hub-authenticated opaque refresh token:
// ghr1.<device_id>.<expires_ms>.<nonce>.<mac>.
// The HMAC lets Refresh distinguish a genuine previously-issued (rotated) token for a device
// (which triggers theft/reuse revocation even across hub restarts) from random garbage.
func mintRefreshToken(refreshKey []byte, deviceID string, expiresAt time.Time) (string, string, error) {
	nonce, err := randomURLToken(32)
	if err != nil {
		return "", "", fmt.Errorf("identity: generate refresh nonce: %w", err)
	}
	expMs := expiresAt.UnixMilli()
	sig := computeRefreshMAC(refreshKey, deviceID, expMs, nonce)
	tok := refreshTokenPrefix + "." + deviceID + "." + strconv.FormatInt(expMs, 10) + "." + nonce + "." +
		base64.RawURLEncoding.EncodeToString(sig)
	return tok, hashToken(tok), nil
}

func computeRefreshMAC(refreshKey []byte, deviceID string, expiresMs int64, nonce string) []byte {
	mac := hmac.New(sha256.New, refreshKey)
	_, _ = mac.Write([]byte(refreshTokenPrefix))
	_, _ = mac.Write([]byte{'|'})
	_, _ = mac.Write([]byte(deviceID))
	_, _ = mac.Write([]byte{'|'})
	_, _ = mac.Write([]byte(strconv.FormatInt(expiresMs, 10)))
	_, _ = mac.Write([]byte{'|'})
	_, _ = mac.Write([]byte(nonce))
	return mac.Sum(nil)
}

type parsedRefreshToken struct {
	deviceID  string
	expiresMs int64
	nonce     string
}

func parseAndVerifyRefreshToken(refreshKey []byte, tok string) (parsedRefreshToken, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 5 || parts[0] != refreshTokenPrefix || parts[1] == "" || parts[3] == "" {
		return parsedRefreshToken{}, false
	}
	expMs, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || expMs <= 0 {
		return parsedRefreshToken{}, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil || len(sig) != sha256.Size {
		return parsedRefreshToken{}, false
	}
	want := computeRefreshMAC(refreshKey, parts[1], expMs, parts[3])
	if !hmac.Equal(sig, want) {
		return parsedRefreshToken{}, false
	}
	return parsedRefreshToken{
		deviceID:  parts[1],
		expiresMs: expMs,
		nonce:     parts[3],
	}, true
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func equalHash(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// GeneratePKCE generates an RFC 7636 S256 verifier (43 chars) and challenge.
func GeneratePKCE() (verifier, challenge string, err error) {
	verifier, err = randomURLToken(32)
	if err != nil {
		return "", "", fmt.Errorf("identity: generate PKCE verifier: %w", err)
	}
	return verifier, ComputeS256Challenge(verifier), nil
}

// ComputeS256Challenge returns BASE64URL-NOPAD(SHA256(verifier)) per RFC 7636.
func ComputeS256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// VerifyS256 checks that verifier matches challenge under PKCE S256.
func VerifyS256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || challenge == "" {
		return false
	}
	got := ComputeS256Challenge(verifier)
	if len(got) != len(challenge) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

func randomURLToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// NormalizeLocale enforces R22: zh-Hans everywhere, mapping zh-CN/zh_CN/zh to zh-Hans.
func NormalizeLocale(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "zh-Hans"
	}
	lower := strings.ToLower(strings.ReplaceAll(s, "_", "-"))
	switch {
	case lower == "zh" || lower == "zh-cn" || lower == "zh-hans" || strings.HasPrefix(lower, "zh-hans-"):
		return "zh-Hans"
	case lower == "en" || strings.HasPrefix(lower, "en-"):
		return "en"
	default:
		return s
	}
}

// validDeviceID ensures device_id is safe for the dot-delimited token format (gh1.<device_id>....).
func validDeviceID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}
