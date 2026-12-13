package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// DefaultReauthTTL is the freshness window for H5 Feishu re-authentication (5 min, Dev Plan §2.2 step 9, R36).
	DefaultReauthTTL = 5 * time.Minute
	// DefaultReauthClockSkew is the allowed server/client clock skew for mobile signed reauth proofs (60 s, Dev Plan §2.2 step 9).
	DefaultReauthClockSkew = 60 * time.Second
)

// ReauthSigningPayload returns the canonical byte slice signed by mobile device P-256 Secure Enclave /
// Android Keystore keys for emergency actions: "<procedure>|<idempotency_key>|<unix_ms>" (Dev Plan §2.2 step 9).
func ReauthSigningPayload(procedure, idempotencyKey string, unixMs int64) []byte {
	return []byte(procedure + "|" + idempotencyKey + "|" + strconv.FormatInt(unixMs, 10))
}

// RequireFreshReauth enforces that the caller in ctx has a fresh re-authentication proof within
// maxAge (default DefaultReauthTTL = 5 min) for emergency actions (R36).
//
// Desktop (macos/windows) and guildctl sessions are exempt per Dev Plan §2.2 step 9 and Master Plan C1.
// For H5, it verifies identity.Session.ReauthAt; for mobile (iOS/iPadOS/Android), it verifies the
// ReauthProof attached by the API reauth gate (or fails with unauthenticated/reauth_required).
func RequireFreshReauth(ctx context.Context, now time.Time, maxAge time.Duration) error {
	sess, ok := identity.SessionFromContext(ctx)
	if !ok {
		return ErrUnauthenticated(ReasonTokenExpired, "missing authentication")
	}
	if !IsMobileOrH5Client(sess.ClientKind) {
		return nil
	}
	if maxAge <= 0 {
		maxAge = DefaultReauthTTL
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowUTC := now.UTC()

	// If the reauth interceptor already verified a proof on this request, check its freshness.
	if proof, hasProof := ReauthProofFromContext(ctx); hasProof {
		if isWithinFreshWindow(proof.At, nowUTC, maxAge, DefaultReauthClockSkew) {
			return nil
		}
		return ErrReauthRequired("")
	}

	// H5 sessions may also satisfy freshness directly via identity.Session.ReauthAt.
	if sess.ClientKind == identity.ClientKindH5 && sess.ReauthAt != nil {
		if isWithinFreshWindow(*sess.ReauthAt, nowUTC, maxAge, DefaultReauthClockSkew) {
			return nil
		}
	}
	return ErrReauthRequired("")
}

// ReauthVerifierConfig configures VerifyEmergencyReauth.
type ReauthVerifierConfig struct {
	KeyLoader DeviceReauthKeyLoader
	TTL       time.Duration // H5 session reauth_at window (default 5 min)
	ClockSkew time.Duration // mobile proof timestamp tolerance (default 60 s)
	Now       func() time.Time
}

// VerifyEmergencyReauth verifies a mobile or H5 emergency-action re-authentication proof per
// Dev Plan §2.2 step 9 and R36. Desktop and guildctl clients require no proof and return ok.
func VerifyEmergencyReauth(
	ctx context.Context,
	cfg ReauthVerifierConfig,
	sess identity.Session,
	procedure, idempotencyKey string,
	reauth *v1.Reauth,
) (ReauthProof, error) {
	if !IsMobileOrH5Client(sess.ClientKind) {
		return ReauthProof{}, nil
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = DefaultReauthTTL
	}
	skew := cfg.ClockSkew
	if skew <= 0 {
		skew = DefaultReauthClockSkew
	}

	// H5 uses a fresh Feishu REAUTH login recorded in Session.ReauthAt (< 5 min old).
	if sess.ClientKind == identity.ClientKindH5 {
		if sess.ReauthAt == nil || !isWithinFreshWindow(*sess.ReauthAt, now, ttl, skew) {
			return ReauthProof{}, ErrReauthRequired(procedure)
		}
		return ReauthProof{Method: "feishu", At: sess.ReauthAt.UTC()}, nil
	}

	// iOS, iPadOS, Android use P-256 hardware-backed signatures over procedure|idempotency_key|unix_ms.
	if reauth == nil || reauth.GetUnixMs() <= 0 || len(reauth.GetSignature()) == 0 || idempotencyKey == "" {
		return ReauthProof{}, ErrReauthRequired(procedure)
	}
	proofTime := time.UnixMilli(reauth.GetUnixMs()).UTC()
	diff := now.Sub(proofTime)
	if diff < 0 {
		diff = -diff
	}
	if diff > skew {
		return ReauthProof{}, ErrReauthRequired(procedure)
	}
	if cfg.KeyLoader == nil {
		return ReauthProof{}, ErrReauthRequired(procedure)
	}
	pubDER, err := cfg.KeyLoader.ReauthPublicKey(ctx, sess.DeviceID)
	if err != nil || len(pubDER) == 0 {
		return ReauthProof{}, ErrReauthRequired(procedure)
	}
	pubKey, err := parseP256SPKI(pubDER)
	if err != nil {
		return ReauthProof{}, ErrReauthRequired(procedure)
	}
	payload := ReauthSigningPayload(procedure, idempotencyKey, reauth.GetUnixMs())
	digest := sha256.Sum256(payload)
	if !verifyP256Signature(pubKey, digest[:], reauth.GetSignature()) {
		return ReauthProof{}, ErrReauthRequired(procedure)
	}
	return ReauthProof{Method: "device_key", At: proofTime}, nil
}

func isWithinFreshWindow(at, now time.Time, maxAge, futureSkew time.Duration) bool {
	if at.IsZero() {
		return false
	}
	if at.After(now.Add(futureSkew)) {
		return false
	}
	return now.Sub(at) <= maxAge
}

func parseP256SPKI(spkiDER []byte) (*ecdsa.PublicKey, error) {
	parsed, err := x509.ParsePKIXPublicKey(spkiDER)
	if err != nil {
		return nil, err
	}
	pub, ok := parsed.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("api: reauth public key is not ECDSA P-256")
	}
	return pub, nil
}

// verifyP256Signature accepts both standard ASN.1 DER signatures and 64-byte IEEE P1363 raw (r||s)
// signatures (CryptoKit / Android Keystore output either encoding).
func verifyP256Signature(pub *ecdsa.PublicKey, digest, sig []byte) bool {
	if ecdsa.VerifyASN1(pub, digest, sig) {
		return true
	}
	if len(sig) == 64 {
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(pub, digest, r, s)
	}
	return false
}

type sqlDeviceReauthKeyLoader struct {
	st *store.Store
}

// NewSQLDeviceReauthKeyLoader returns a DeviceReauthKeyLoader backed by SQLite table `device`.
func NewSQLDeviceReauthKeyLoader(st *store.Store) DeviceReauthKeyLoader {
	if st == nil {
		return nil
	}
	return &sqlDeviceReauthKeyLoader{st: st}
}

func (l *sqlDeviceReauthKeyLoader) ReauthPublicKey(ctx context.Context, deviceID string) ([]byte, error) {
	if deviceID == "" {
		return nil, nil
	}
	var encoded sql.NullString
	err := l.st.Read(ctx, func(rd *store.Reader) error {
		qerr := rd.QueryRowContext(ctx, `
			SELECT reauth_pubkey FROM device WHERE id = ? AND revoked_at IS NULL`, deviceID).
			Scan(&encoded)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		return qerr
	})
	if err != nil {
		return nil, fmt.Errorf("api: load reauth_pubkey for %s: %w", deviceID, err)
	}
	if !encoded.Valid || encoded.String == "" {
		return nil, nil
	}
	der, err := base64.StdEncoding.DecodeString(encoded.String)
	if err != nil {
		return nil, fmt.Errorf("api: decode reauth_pubkey for %s: %w", deviceID, err)
	}
	return der, nil
}
