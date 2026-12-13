package signer

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const ticketKeyHKDFInfo = "guildhall.signer.ticket.ed25519.v1"

// TicketClaims are the Ed25519-signed claims embedded in a single-use signing ticket
// (Master Plan Part 20.0 R4, C17). Claims contain ONLY non-secret metadata and file paths.
type TicketClaims struct {
	ID            string   `json:"stk_id"`
	JobID         string   `json:"job_id"`
	AppKey        string   `json:"app_key"`
	Kind          string   `json:"kind"`
	Platform      string   `json:"platform,omitempty"`
	Purpose       string   `json:"purpose"`
	Files         []string `json:"files"`
	DevinfoCommit string   `json:"devinfo_commit"`
	MatchCommit   string   `json:"match_commit,omitempty"`
	NodeID        string   `json:"node_id,omitempty"`
	InitiatorID   string   `json:"initiator_id,omitempty"`
	IssuedAt      int64    `json:"issued_at"`  // ms UTC
	ExpiresAt     int64    `json:"expires_at"` // ms UTC
}

// IssueTicketInput configures issuance of one single-use signing ticket (`stk_<ulid>`).
type IssueTicketInput struct {
	JobID         string
	AppKey        string
	Kind          string
	Platform      string
	Purpose       string
	Files         []string
	DevinfoCommit string
	MatchCommit   string
	NodeID        string
	InitiatorID   string
	TTL           time.Duration // optional; defaults to HubService ticketTTL (10m)
}

// IssuedTicket is returned to guild-buildd / trusted node after ticket creation.
type IssuedTicket struct {
	Claims TicketClaims
	Token  string // Ed25519-signed wire token `gst1.<b64url(claims)>.<b64url(sig)>`
}

// DeriveTicketKeypair deterministically derives the hub's Ed25519 signing-ticket keypair
// from the 32-byte hub master key (Master Plan C17).
func DeriveTicketKeypair(masterKey []byte) (ed25519.PublicKey, ed25519.PrivateKey, error) {
	if len(masterKey) < 16 {
		return nil, nil, wrapWireError(ErrInvalidArgument, "master key must be at least 16 bytes", nil)
	}
	seed, err := hkdf.Key(sha256.New, masterKey, nil, ticketKeyHKDFInfo, ed25519.SeedSize)
	if err != nil {
		return nil, nil, fmt.Errorf("signer: derive ticket ed25519 key: %w", err)
	}
	defer secrets.ZeroBytes(seed)
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	return pub, priv, nil
}

// GenerateTicketKeypair generates a fresh ephemeral Ed25519 keypair for signing tickets.
func GenerateTicketKeypair() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("signer: generate ticket keypair: %w", err)
	}
	return pub, priv, nil
}

// NewTicketID returns a prefixed ULID signing ticket identifier (`stk_<ulid>`).
func NewTicketID(at time.Time) string {
	id, err := ulid.New(ulid.Timestamp(at.UTC()), rand.Reader)
	if err != nil {
		return "stk_" + ulid.Make().String()
	}
	return "stk_" + id.String()
}

// NewEventID returns a prefixed ULID signing event identifier (`sev_<ulid>`).
func NewEventID(at time.Time) string {
	id, err := ulid.New(ulid.Timestamp(at.UTC()), rand.Reader)
	if err != nil {
		return "sev_" + ulid.Make().String()
	}
	return "sev_" + id.String()
}

// SignTicketToken encodes claims and signs them with priv, returning `gst1.<payload>.<sig>`.
func SignTicketToken(claims TicketClaims, priv ed25519.PrivateKey) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", wrapWireError(ErrInvalidArgument, "invalid Ed25519 ticket private key", nil)
	}
	if !strings.HasPrefix(claims.ID, "stk_") {
		return "", wrapWireError(ErrInvalidArgument, "ticket id must have stk_ prefix", nil)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("signer: encode ticket claims: %w", err)
	}
	sig := ed25519.Sign(priv, payload)
	return TicketTokenPrefix +
		base64.RawURLEncoding.EncodeToString(payload) + "." +
		base64.RawURLEncoding.EncodeToString(sig), nil
}

// VerifyTicketToken cryptographically verifies an Ed25519 signing ticket and checks its expiry.
// Returns ErrSigningTicketInvalid if malformed, forged, or expired.
func VerifyTicketToken(token string, pub ed25519.PublicKey, now time.Time) (TicketClaims, string, error) {
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, TicketTokenPrefix) {
		return TicketClaims{}, "malformed", wrapWireError(ErrSigningTicketInvalid, "signing ticket has invalid prefix", nil)
	}
	if len(pub) != ed25519.PublicKeySize {
		return TicketClaims{}, "missing_key", wrapWireError(ErrSigningTicketInvalid, "ticket verification public key not configured", nil)
	}
	rest := strings.TrimPrefix(token, TicketTokenPrefix)
	payloadB64, sigB64, ok := strings.Cut(rest, ".")
	if !ok || payloadB64 == "" || sigB64 == "" || strings.Contains(sigB64, ".") {
		return TicketClaims{}, "malformed", wrapWireError(ErrSigningTicketInvalid, "signing ticket is malformed", nil)
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return TicketClaims{}, "malformed", wrapWireError(ErrSigningTicketInvalid, "signing ticket payload encoding invalid", nil)
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return TicketClaims{}, "forged", wrapWireError(ErrSigningTicketInvalid, "signing ticket signature length invalid", nil)
	}
	if !ed25519.Verify(pub, payload, sig) {
		return TicketClaims{}, "forged", wrapWireError(ErrSigningTicketInvalid, "signing ticket signature verification failed", nil)
	}

	var claims TicketClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return TicketClaims{}, "malformed", wrapWireError(ErrSigningTicketInvalid, "signing ticket claims JSON invalid", nil)
	}
	if !strings.HasPrefix(claims.ID, "stk_") || claims.JobID == "" {
		return TicketClaims{}, "malformed", wrapWireError(ErrSigningTicketInvalid, "signing ticket missing stk_id or job_id", nil)
	}
	if now.IsZero() {
		now = time.Now()
	}
	if now.UTC().UnixMilli() > claims.ExpiresAt {
		return claims, "expired", wrapWireError(ErrSigningTicketInvalid, "signing ticket has expired", nil)
	}
	return claims, "", nil
}
