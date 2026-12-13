package notify

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

// DefaultFCMTokenURI is Google's OAuth2 token endpoint for FCM HTTP v1.
const DefaultFCMTokenURI = "https://oauth2.googleapis.com/token"

// APNsMeta mirrors plain metadata file `apple/apns/<key-id>.meta.yaml` in guild-devinfo
// (Master Plan Part 22 [DC]). Contains zero secret material.
type APNsMeta struct {
	KeyID        string   `yaml:"key_id" json:"key_id"`
	TeamID       string   `yaml:"team_id" json:"team_id"`
	Topic        string   `yaml:"topic" json:"topic"`
	Environments []string `yaml:"environments" json:"environments"`
}

// APNsCredentials holds a decrypted APNs ES256 token-signing key strictly in memory of the notify
// helper. All string/JSON/log formatters redact it so raw key material never enters logs, audit
// records, or RPC responses (WP-223 [DC]).
type APNsCredentials struct {
	KeyID        string
	TeamID       string
	Topic        string
	Environments []string

	privateKey *ecdsa.PrivateKey
	rawKey     secrets.Secret
}

var (
	_ fmt.Stringer           = (*APNsCredentials)(nil)
	_ fmt.GoStringer         = (*APNsCredentials)(nil)
	_ fmt.Formatter          = (*APNsCredentials)(nil)
	_ encoding.TextMarshaler = (*APNsCredentials)(nil)
	_ json.Marshaler         = (*APNsCredentials)(nil)
	_ slog.LogValuer         = (*APNsCredentials)(nil)
)

// PrivateKey returns the in-memory ECDSA P-256 signing key.
func (c *APNsCredentials) PrivateKey() *ecdsa.PrivateKey {
	if c == nil {
		return nil
	}
	return c.privateKey
}

// Zero overwrites all raw private key bytes in memory and clears the ECDSA key reference.
func (c *APNsCredentials) Zero() {
	if c == nil {
		return
	}
	c.rawKey.Zero()
	c.privateKey = nil
}

// String redacts APNsCredentials.
func (*APNsCredentials) String() string { return secrets.Redacted }

// GoString redacts APNsCredentials.
func (*APNsCredentials) GoString() string { return secrets.Redacted }

// Format redacts APNsCredentials.
func (*APNsCredentials) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, secrets.Redacted) }

// MarshalText redacts APNsCredentials.
func (*APNsCredentials) MarshalText() ([]byte, error) { return []byte(secrets.Redacted), nil }

// MarshalJSON redacts APNsCredentials.
func (*APNsCredentials) MarshalJSON() ([]byte, error) { return json.Marshal(secrets.Redacted) }

// LogValue redacts APNsCredentials in slog output.
func (*APNsCredentials) LogValue() slog.Value { return slog.StringValue(secrets.Redacted) }

// FCMCredentials holds a decrypted Firebase service-account RS256 key strictly in memory of the
// notify helper. All string/JSON/log formatters redact it (WP-223 [DC]).
type FCMCredentials struct {
	ProjectID    string
	ClientEmail  string
	TokenURI     string
	PrivateKeyID string

	privateKey *rsa.PrivateKey
	rawKey     secrets.Secret
}

var (
	_ fmt.Stringer           = (*FCMCredentials)(nil)
	_ fmt.GoStringer         = (*FCMCredentials)(nil)
	_ fmt.Formatter          = (*FCMCredentials)(nil)
	_ encoding.TextMarshaler = (*FCMCredentials)(nil)
	_ json.Marshaler         = (*FCMCredentials)(nil)
	_ slog.LogValuer         = (*FCMCredentials)(nil)
)

// PrivateKey returns the in-memory RSA signing key for OAuth2 JWT assertions.
func (c *FCMCredentials) PrivateKey() *rsa.PrivateKey {
	if c == nil {
		return nil
	}
	return c.privateKey
}

// Zero overwrites all private key bytes and RSA big.Int words in memory.
func (c *FCMCredentials) Zero() {
	if c == nil {
		return
	}
	c.rawKey.Zero()
	if c.privateKey != nil {
		zeroBigInt(c.privateKey.D)
		for _, p := range c.privateKey.Primes {
			zeroBigInt(p)
		}
		zeroBigInt(c.privateKey.Precomputed.Dp)
		zeroBigInt(c.privateKey.Precomputed.Dq)
		zeroBigInt(c.privateKey.Precomputed.Qinv)
		c.privateKey = nil
	}
}

// String redacts FCMCredentials.
func (*FCMCredentials) String() string { return secrets.Redacted }

// GoString redacts FCMCredentials.
func (*FCMCredentials) GoString() string { return secrets.Redacted }

// Format redacts FCMCredentials.
func (*FCMCredentials) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, secrets.Redacted) }

// MarshalText redacts FCMCredentials.
func (*FCMCredentials) MarshalText() ([]byte, error) { return []byte(secrets.Redacted), nil }

// MarshalJSON redacts FCMCredentials.
func (*FCMCredentials) MarshalJSON() ([]byte, error) { return json.Marshal(secrets.Redacted) }

// LogValue redacts FCMCredentials in slog output.
func (*FCMCredentials) LogValue() slog.Value { return slog.StringValue(secrets.Redacted) }

func zeroBigInt(n *big.Int) {
	if n == nil {
		return
	}
	words := n.Bits()
	for i := range words {
		words[i] = 0
	}
	n.SetInt64(0)
}

// KeyProvider loads APNs and FCM credentials strictly via guild-signer / isolated in-memory
// channels (WP-223 [DC]). Implementations MUST NEVER read push signing keys from guildd
// environment variables.
type KeyProvider interface {
	LoadAPNsKey(ctx context.Context) (*APNsCredentials, error)
	LoadFCMKey(ctx context.Context) (*FCMCredentials, error)
}

// ParseAPNsKeyPEM parses an APNs PKCS#8 ES256 (P-256) `.p8` private key strictly in memory.
func ParseAPNsKeyPEM(meta APNsMeta, pemBytes []byte) (*APNsCredentials, error) {
	if strings.TrimSpace(meta.KeyID) == "" || strings.TrimSpace(meta.TeamID) == "" {
		return nil, wrapWire(ErrInvalidArgument, "APNs metadata requires key_id and team_id", nil)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("%w: APNs .p8 key is not valid PEM", ErrKeyUnavailable)
	}
	var ecKey *ecdsa.PrivateKey
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		k, ok := parsed.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%w: APNs .p8 PKCS#8 key is not ECDSA", ErrKeyUnavailable)
		}
		ecKey = k
	} else if parsedEC, ecErr := x509.ParseECPrivateKey(block.Bytes); ecErr == nil {
		ecKey = parsedEC
	} else {
		return nil, fmt.Errorf("%w: parse APNs .p8 private key: %v", ErrKeyUnavailable, err)
	}
	if ecKey.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: APNs key must use P-256 curve", ErrKeyUnavailable)
	}
	return &APNsCredentials{
		KeyID:        strings.TrimSpace(meta.KeyID),
		TeamID:       strings.TrimSpace(meta.TeamID),
		Topic:        strings.TrimSpace(meta.Topic),
		Environments: append([]string(nil), meta.Environments...),
		privateKey:   ecKey,
		rawKey:       secrets.NewSecretBytes(pemBytes),
	}, nil
}

// ParseFCMServiceAccountJSON parses a Firebase / Google Cloud service account JSON payload
// strictly in memory (Master Plan Part 22 `android/firebase/`).
func ParseFCMServiceAccountJSON(raw []byte) (*FCMCredentials, error) {
	var doc struct {
		ProjectID    string `json:"project_id"`
		ClientEmail  string `json:"client_email"`
		PrivateKey   string `json:"private_key"`
		PrivateKeyID string `json:"private_key_id"`
		TokenURI     string `json:"token_uri"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: parse FCM service account JSON: %v", ErrKeyUnavailable, err)
	}
	if strings.TrimSpace(doc.ProjectID) == "" || strings.TrimSpace(doc.ClientEmail) == "" || strings.TrimSpace(doc.PrivateKey) == "" {
		return nil, fmt.Errorf("%w: FCM service account requires project_id, client_email, and private_key", ErrKeyUnavailable)
	}

	pemBuf := []byte(doc.PrivateKey)
	defer secrets.ZeroBytes(pemBuf)

	block, _ := pem.Decode(pemBuf)
	if block == nil {
		return nil, fmt.Errorf("%w: FCM private_key is not valid PEM", ErrKeyUnavailable)
	}
	var rsaKey *rsa.PrivateKey
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		k, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%w: FCM PKCS#8 private_key is not RSA", ErrKeyUnavailable)
		}
		rsaKey = k
	} else if parsedRSA, rErr := x509.ParsePKCS1PrivateKey(block.Bytes); rErr == nil {
		rsaKey = parsedRSA
	} else {
		return nil, fmt.Errorf("%w: parse FCM RSA private key: %v", ErrKeyUnavailable, err)
	}

	tokenURI := strings.TrimSpace(doc.TokenURI)
	if tokenURI == "" {
		tokenURI = DefaultFCMTokenURI
	}
	return &FCMCredentials{
		ProjectID:    strings.TrimSpace(doc.ProjectID),
		ClientEmail:  strings.TrimSpace(doc.ClientEmail),
		TokenURI:     tokenURI,
		PrivateKeyID: strings.TrimSpace(doc.PrivateKeyID),
		privateKey:   rsaKey,
		rawKey:       secrets.NewSecretBytes(raw),
	}, nil
}

// DevinfoCiphertextReader reads pinned encrypted files and plain metadata from guild-devinfo.
type DevinfoCiphertextReader func(ctx context.Context, relPath string) ([]byte, error)

// AgeIdentityLoader supplies the guild-signer age identity from keychain/helper memory (never env).
type AgeIdentityLoader func(ctx context.Context) (secrets.Secret, error)

// SignerKeyProviderConfig configures SignerKeyProvider to decrypt APNs `.p8.sops` and FCM
// service-account `.sops.json` files strictly via signer.Decryptor into helper memory (WP-223 [DC]).
type SignerKeyProviderConfig struct {
	Decryptor    signer.Decryptor // defaults to signer.NewSOPSAGECodec()
	ReadFile     DevinfoCiphertextReader
	LoadIdentity AgeIdentityLoader

	// Optional APNs paths in guild-devinfo (`apple/apns/<key-id>.p8.sops` + `.meta.yaml`).
	APNsKeyPath  string
	APNsMetaPath string
	APNsMeta     *APNsMeta // optional pre-parsed non-secret metadata

	// Optional FCM service-account path in guild-devinfo (`android/firebase/...sops.json`).
	FCMServiceAccountPath string
}

// SignerKeyProvider decrypts push keys on demand through guild-signer's pure-Go SOPS/age decryptor
// without ever placing key bytes into environment variables, temp files, or logs.
type SignerKeyProvider struct {
	cfg SignerKeyProviderConfig
}

// NewSignerKeyProvider creates an isolated guild-signer-backed KeyProvider.
func NewSignerKeyProvider(cfg SignerKeyProviderConfig) *SignerKeyProvider {
	if cfg.Decryptor == nil {
		cfg.Decryptor = signer.NewSOPSAGECodec()
	}
	return &SignerKeyProvider{cfg: cfg}
}

// LoadAPNsKey decrypts the APNs `.p8.sops` file via signer.Decryptor and wipes intermediate buffers.
func (p *SignerKeyProvider) LoadAPNsKey(ctx context.Context) (*APNsCredentials, error) {
	if p == nil || strings.TrimSpace(p.cfg.APNsKeyPath) == "" {
		return nil, ErrProviderNotConfigured
	}
	if p.cfg.ReadFile == nil || p.cfg.LoadIdentity == nil {
		return nil, fmt.Errorf("%w: signer key provider missing reader or identity loader", ErrKeyUnavailable)
	}

	var meta APNsMeta
	if p.cfg.APNsMeta != nil {
		meta = *p.cfg.APNsMeta
	} else if strings.TrimSpace(p.cfg.APNsMetaPath) != "" {
		rawMeta, err := p.cfg.ReadFile(ctx, p.cfg.APNsMetaPath)
		if err != nil {
			return nil, fmt.Errorf("%w: read APNs metadata %s: %v", ErrKeyUnavailable, p.cfg.APNsMetaPath, err)
		}
		if err := yaml.Unmarshal(rawMeta, &meta); err != nil {
			return nil, fmt.Errorf("%w: parse APNs metadata %s: %v", ErrKeyUnavailable, p.cfg.APNsMetaPath, err)
		}
	}

	ciphertext, err := p.cfg.ReadFile(ctx, p.cfg.APNsKeyPath)
	if err != nil {
		return nil, fmt.Errorf("%w: read APNs encrypted key %s: %v", ErrKeyUnavailable, p.cfg.APNsKeyPath, err)
	}
	id, err := p.cfg.LoadIdentity(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: load signer age identity: %v", ErrKeyUnavailable, err)
	}
	defer id.Zero()

	dec, err := p.cfg.Decryptor.Decrypt(ctx, p.cfg.APNsKeyPath, ciphertext, id)
	if err != nil {
		return nil, fmt.Errorf("%w: decrypt APNs key %s: %v", ErrKeyUnavailable, p.cfg.APNsKeyPath, err)
	}
	defer dec.Zero()

	return ParseAPNsKeyPEM(meta, dec.Plaintext)
}

// LoadFCMKey decrypts the FCM service-account `.sops.json` via signer.Decryptor and wipes buffers.
func (p *SignerKeyProvider) LoadFCMKey(ctx context.Context) (*FCMCredentials, error) {
	if p == nil || strings.TrimSpace(p.cfg.FCMServiceAccountPath) == "" {
		return nil, ErrProviderNotConfigured
	}
	if p.cfg.ReadFile == nil || p.cfg.LoadIdentity == nil {
		return nil, fmt.Errorf("%w: signer key provider missing reader or identity loader", ErrKeyUnavailable)
	}

	ciphertext, err := p.cfg.ReadFile(ctx, p.cfg.FCMServiceAccountPath)
	if err != nil {
		return nil, fmt.Errorf("%w: read FCM encrypted key %s: %v", ErrKeyUnavailable, p.cfg.FCMServiceAccountPath, err)
	}
	id, err := p.cfg.LoadIdentity(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: load signer age identity: %v", ErrKeyUnavailable, err)
	}
	defer id.Zero()

	dec, err := p.cfg.Decryptor.Decrypt(ctx, p.cfg.FCMServiceAccountPath, ciphertext, id)
	if err != nil {
		return nil, fmt.Errorf("%w: decrypt FCM key %s: %v", ErrKeyUnavailable, p.cfg.FCMServiceAccountPath, err)
	}
	defer dec.Zero()

	return ParseFCMServiceAccountJSON(dec.Plaintext)
}

// HelperChannelKeyProvider receives decrypted push keys directly from guild-signer over an
// in-memory *signer.DecryptedSecret channel inside a dedicated notify helper process, ensuring
// guildd never sees the decrypted key in its environment, config, or memory (WP-223 [DC]).
type HelperChannelKeyProvider struct {
	mu       sync.Mutex
	apnsMeta APNsMeta
	apnsCh   <-chan *signer.DecryptedSecret
	fcmCh    <-chan *signer.DecryptedSecret
	apnsDone bool
	fcmDone  bool
}

// NewHelperChannelKeyProvider builds a channel-backed KeyProvider for the notify helper boundary.
func NewHelperChannelKeyProvider(apnsMeta APNsMeta, apnsCh, fcmCh <-chan *signer.DecryptedSecret) *HelperChannelKeyProvider {
	return &HelperChannelKeyProvider{
		apnsMeta: apnsMeta,
		apnsCh:   apnsCh,
		fcmCh:    fcmCh,
	}
}

// LoadAPNsKey receives one *signer.DecryptedSecret from apnsCh, parses it, and zeroes the message.
func (h *HelperChannelKeyProvider) LoadAPNsKey(ctx context.Context) (*APNsCredentials, error) {
	h.mu.Lock()
	ch := h.apnsCh
	done := h.apnsDone
	h.mu.Unlock()

	if ch == nil {
		return nil, ErrProviderNotConfigured
	}
	if done {
		return nil, fmt.Errorf("%w: APNs helper channel already consumed", ErrKeyUnavailable)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case dec, ok := <-ch:
		if !ok || dec == nil {
			return nil, fmt.Errorf("%w: APNs helper channel closed without key", ErrKeyUnavailable)
		}
		defer dec.Zero()
		h.mu.Lock()
		h.apnsDone = true
		h.mu.Unlock()
		return ParseAPNsKeyPEM(h.apnsMeta, dec.Plaintext)
	}
}

// LoadFCMKey receives one *signer.DecryptedSecret from fcmCh, parses it, and zeroes the message.
func (h *HelperChannelKeyProvider) LoadFCMKey(ctx context.Context) (*FCMCredentials, error) {
	h.mu.Lock()
	ch := h.fcmCh
	done := h.fcmDone
	h.mu.Unlock()

	if ch == nil {
		return nil, ErrProviderNotConfigured
	}
	if done {
		return nil, fmt.Errorf("%w: FCM helper channel already consumed", ErrKeyUnavailable)
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case dec, ok := <-ch:
		if !ok || dec == nil {
			return nil, fmt.Errorf("%w: FCM helper channel closed without key", ErrKeyUnavailable)
		}
		defer dec.Zero()
		h.mu.Lock()
		h.fcmDone = true
		h.mu.Unlock()
		return ParseFCMServiceAccountJSON(dec.Plaintext)
	}
}

var (
	_ KeyProvider = (*SignerKeyProvider)(nil)
	_ KeyProvider = (*HelperChannelKeyProvider)(nil)
)

// Ensure unused errors import is kept clean if needed.
var _ = errors.Is
