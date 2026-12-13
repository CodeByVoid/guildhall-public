package nodes

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// HubCA manages the dedicated Hub Node CA (ECDSA P-256), the hub's TLS server leaf certificate,
// and issuance of mTLS client certificates for enrolled build nodes (Dev Plan §20.3, R8, WP-115).
//
// Private keys are persisted ONLY through SecretStore (encrypted at rest via internal/secrets)
// and are never written plaintext to disk or logged.
type HubCA struct {
	mu sync.RWMutex

	caCert     *x509.Certificate
	caCertPEM  []byte
	caKey      *ecdsa.PrivateKey
	caPool     *x509.CertPool
	caSPKIHex  string
	caSPKIB64  string
	caCertHash string

	serverCert    tls.Certificate
	serverLeaf    *x509.Certificate
	serverSPKIHex string

	clientCertTTL time.Duration
	now           func() time.Time
}

// LoadOrInitCA loads an existing Hub Node CA + server leaf certificate from secretStore, or
// generates fresh ECDSA P-256 credentials and stores them encrypted under SecretRefCAKey /
// SecretRefCACert / SecretRefServerKey / SecretRefServerCert.
func LoadOrInitCA(ctx context.Context, secretStore SecretStore, cfg Config, now func() time.Time) (*HubCA, error) {
	if secretStore == nil {
		return nil, errors.New("nodes: secret store is required for Hub Node CA")
	}
	if now == nil {
		now = time.Now
	}
	cfg = cfg.withDefaults()

	hasCAKey, err := secretStore.Exists(SecretRefCAKey)
	if err != nil {
		return nil, fmt.Errorf("nodes: check CA key secret: %w", err)
	}
	hasCACert, err := secretStore.Exists(SecretRefCACert)
	if err != nil {
		return nil, fmt.Errorf("nodes: check CA cert secret: %w", err)
	}

	var (
		caKey     *ecdsa.PrivateKey
		caCert    *x509.Certificate
		caCertPEM []byte
	)

	if hasCAKey && hasCACert {
		caKey, caCert, caCertPEM, err = loadCAFromSecrets(ctx, secretStore)
		if err != nil {
			return nil, err
		}
	} else {
		caKey, caCert, caCertPEM, err = generateAndStoreCA(ctx, secretStore, cfg.CACertTTL, now)
		if err != nil {
			return nil, err
		}
	}

	hasSrvKey, err := secretStore.Exists(SecretRefServerKey)
	if err != nil {
		return nil, fmt.Errorf("nodes: check server key secret: %w", err)
	}
	hasSrvCert, err := secretStore.Exists(SecretRefServerCert)
	if err != nil {
		return nil, fmt.Errorf("nodes: check server cert secret: %w", err)
	}

	var (
		srvTLSCert tls.Certificate
		srvLeaf    *x509.Certificate
	)
	if hasSrvKey && hasSrvCert {
		srvTLSCert, srvLeaf, err = loadServerCertFromSecrets(ctx, secretStore, caCert)
		if err != nil {
			return nil, err
		}
	} else {
		srvTLSCert, srvLeaf, err = generateAndStoreServerCert(ctx, secretStore, caKey, caCert, cfg, now)
		if err != nil {
			return nil, err
		}
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	caSPKI := sha256.Sum256(caCert.RawSubjectPublicKeyInfo)
	caHash := sha256.Sum256(caCert.Raw)
	srvSPKI := sha256.Sum256(srvLeaf.RawSubjectPublicKeyInfo)

	return &HubCA{
		caCert:        caCert,
		caCertPEM:     append([]byte(nil), caCertPEM...),
		caKey:         caKey,
		caPool:        pool,
		caSPKIHex:     hex.EncodeToString(caSPKI[:]),
		caSPKIB64:     base64.StdEncoding.EncodeToString(caSPKI[:]),
		caCertHash:    hex.EncodeToString(caHash[:]),
		serverCert:    srvTLSCert,
		serverLeaf:    srvLeaf,
		serverSPKIHex: hex.EncodeToString(srvSPKI[:]),
		clientCertTTL: cfg.ClientCertTTL,
		now:           now,
	}, nil
}

// CASPKISHA256 returns the lowercase 64-hex SHA-256 digest of the Hub Node CA's SubjectPublicKeyInfo
// (the canonical pin embedded in enrollment install commands per Dev Plan §20.3).
func (c *HubCA) CASPKISHA256() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.caSPKIHex
}

// CASPKIBase64 returns the base64-encoded SHA-256 digest of the Hub Node CA's SPKI (for curl --pinnedpubkey).
func (c *HubCA) CASPKIBase64() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.caSPKIB64
}

// CACertSHA256 returns the lowercase 64-hex SHA-256 digest of the Hub Node CA DER certificate.
func (c *HubCA) CACertSHA256() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.caCertHash
}

// ServerSPKISHA256 returns the lowercase 64-hex SHA-256 digest of the hub server leaf certificate SPKI.
func (c *HubCA) ServerSPKISHA256() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverSPKIHex
}

// CACertPEM returns a copy of the Hub Node CA certificate PEM.
func (c *HubCA) CACertPEM() []byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return append([]byte(nil), c.caCertPEM...)
}

// CertPool returns the x509.CertPool containing the Hub Node CA.
func (c *HubCA) CertPool() *x509.CertPool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.caPool
}

// ServerTLSCert returns the hub server tls.Certificate carrying the full [leaf, ca] chain.
func (c *HubCA) ServerTLSCert() tls.Certificate {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverCert
}

// VerifyClientCert verifies that leaf chains to this Hub Node CA, is valid at now(), and has
// ExtKeyUsageClientAuth. Returns the authenticated nodeID (CN) and lowercase hex cert SHA-256.
func (c *HubCA) VerifyClientCert(leaf *x509.Certificate) (nodeID string, certSHA256 string, err error) {
	if leaf == nil {
		return "", "", errors.New("nodes: missing client certificate")
	}
	c.mu.RLock()
	pool := c.caPool
	now := c.now
	c.mu.RUnlock()

	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:       pool,
		CurrentTime: now().UTC(),
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return "", "", fmt.Errorf("nodes: verify client certificate: %w", err)
	}
	cn := strings.TrimSpace(leaf.Subject.CommonName)
	if cn == "" {
		return "", "", errors.New("nodes: client certificate missing common name")
	}
	sum := sha256.Sum256(leaf.Raw)
	return cn, hex.EncodeToString(sum[:]), nil
}

// IssueClientCert validates csrPEM (signature and ECDSA/Ed25519 key type) and signs a client
// certificate with CN=nodeID, OU=guild-node, valid for ClientCertTTL.
func (c *HubCA) IssueClientCert(nodeID string, csrPEM []byte) (certPEM []byte, certSHA256 string, notAfterMs int64, err error) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, "", 0, invalidArg("node_id is required")
	}
	csr, err := parseAndValidateCSR(csrPEM)
	if err != nil {
		return nil, "", 0, err
	}

	c.mu.RLock()
	caCert := c.caCert
	caKey := c.caKey
	ttl := c.clientCertTTL
	now := c.now
	c.mu.RUnlock()

	serial, err := randomSerialNumber()
	if err != nil {
		return nil, "", 0, fmt.Errorf("nodes: generate client cert serial: %w", err)
	}
	issuedAt := now().UTC()
	notAfter := issuedAt.Add(ttl)

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:         nodeID,
			OrganizationalUnit: []string{"guild-node"},
			Organization:       []string{"Guild Hall"},
		},
		NotBefore:             issuedAt.Add(-1 * time.Minute),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, csr.PublicKey, caKey)
	if err != nil {
		return nil, "", 0, fmt.Errorf("nodes: sign client certificate: %w", err)
	}
	sum := sha256.Sum256(der)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return pemBytes, hex.EncodeToString(sum[:]), notAfter.UnixMilli(), nil
}

// CertSHA256Hex returns the lowercase 64-hex SHA-256 fingerprint of a parsed certificate.
func CertSHA256Hex(cert *x509.Certificate) string {
	if cert == nil {
		return ""
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// VerifyHubPin validates a peer certificate chain presented during TLS handshake against expectedPin.
// The chain must verify up to a presented CA certificate (valid at now) whose SPKI SHA-256 (or
// certificate DER SHA-256 when prefixed with "cert-sha256:") matches expectedPin in constant time.
func VerifyHubPin(rawCerts [][]byte, expectedPin string, now func() time.Time) error {
	if len(rawCerts) == 0 {
		return fmt.Errorf("%w: server presented no certificates", ErrHubPinMismatch)
	}
	pinNorm, isCertHash, err := normalizePin(expectedPin)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrHubPinMismatch, err)
	}
	if now == nil {
		now = time.Now
	}

	certs := make([]*x509.Certificate, 0, len(rawCerts))
	for _, raw := range rawCerts {
		parsed, perr := x509.ParseCertificate(raw)
		if perr != nil {
			return fmt.Errorf("%w: parse peer certificate: %v", ErrHubPinMismatch, perr)
		}
		certs = append(certs, parsed)
	}

	leaf := certs[0]
	roots := x509.NewCertPool()
	intermediates := x509.NewCertPool()
	var matchedCA *x509.Certificate

	for _, candidate := range certs {
		var digest [32]byte
		if isCertHash {
			digest = sha256.Sum256(candidate.Raw)
		} else {
			digest = sha256.Sum256(candidate.RawSubjectPublicKeyInfo)
		}
		candHex := hex.EncodeToString(digest[:])
		if subtle.ConstantTimeCompare([]byte(candHex), []byte(pinNorm)) == 1 {
			if candidate.IsCA {
				matchedCA = candidate
				roots.AddCert(candidate)
			}
		} else if candidate != leaf {
			intermediates.AddCert(candidate)
		}
	}

	if matchedCA == nil {
		return fmt.Errorf("%w: presented chain does not match expected hub CA pin", ErrHubPinMismatch)
	}

	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now().UTC(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return fmt.Errorf("%w: server certificate chain verification failed: %v", ErrHubPinMismatch, err)
	}
	return nil
}

// PinnedTLSConfig builds a TLS 1.3 client tls.Config that pins the hub's CA SPKI SHA-256 (or
// cert-sha256:...) via VerifyPeerCertificate and optionally presents a client mTLS certificate.
func PinnedTLSConfig(expectedPin string, clientCert *tls.Certificate, now func() time.Time) *tls.Config {
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // Verification is strictly enforced in VerifyPeerCertificate against the pinned Hub CA.
		Time:               now,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return VerifyHubPin(rawCerts, expectedPin, now)
		},
	}
	if clientCert != nil {
		cfg.Certificates = []tls.Certificate{*clientCert}
	}
	return cfg
}

// GenerateNodeKeyAndCSR generates a fresh ECDSA P-256 keypair and PKCS#10 CSR PEM for a build node.
func GenerateNodeKeyAndCSR(commonName string) (key crypto.Signer, keyPEM []byte, csrPEM []byte, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: generate node ECDSA key: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: marshal node key: %w", err)
	}
	defer secrets.ZeroBytes(pkcs8)
	keyPEMBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:         commonName,
			OrganizationalUnit: []string{"guild-node"},
		},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, priv)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: create node CSR: %w", err)
	}
	csrPEMBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	return priv, keyPEMBytes, csrPEMBytes, nil
}

func normalizePin(pin string) (hexPin string, isCertHash bool, err error) {
	p := strings.TrimSpace(pin)
	if p == "" {
		return "", false, errors.New("empty pin")
	}
	switch {
	case strings.HasPrefix(strings.ToLower(p), "cert-sha256:"):
		isCertHash = true
		p = p[len("cert-sha256:"):]
	case strings.HasPrefix(strings.ToLower(p), "sha256//"):
		raw, derr := base64.StdEncoding.DecodeString(p[len("sha256//"):])
		if derr != nil || len(raw) != sha256.Size {
			return "", false, errors.New("invalid base64 sha256 pin")
		}
		return hex.EncodeToString(raw), false, nil
	case strings.HasPrefix(strings.ToLower(p), "sha256:"):
		p = p[len("sha256:"):]
	case strings.HasPrefix(strings.ToLower(p), "sha256/"):
		p = p[len("sha256/"):]
	}
	p = strings.ToLower(strings.TrimSpace(p))
	if len(p) != 64 {
		return "", false, errors.New("pin must be 64 hex chars")
	}
	if _, err := hex.DecodeString(p); err != nil {
		return "", false, errors.New("pin is not valid hex")
	}
	return p, isCertHash, nil
}

func parseAndValidateCSR(csrPEM []byte) (*x509.CertificateRequest, error) {
	if len(csrPEM) == 0 {
		return nil, fmt.Errorf("%w: empty CSR", ErrCSRInvalid)
	}
	blk, _ := pem.Decode(csrPEM)
	if blk == nil || (blk.Type != "CERTIFICATE REQUEST" && blk.Type != "NEW CERTIFICATE REQUEST") {
		return nil, fmt.Errorf("%w: invalid PEM block", ErrCSRInvalid)
	}
	csr, err := x509.ParseCertificateRequest(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: parse CSR: %v", ErrCSRInvalid, err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("%w: signature verification failed: %v", ErrCSRInvalid, err)
	}
	switch pub := csr.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if pub.Curve != elliptic.P256() && pub.Curve != elliptic.P384() {
			return nil, fmt.Errorf("%w: ECDSA key must use P-256 or P-384", ErrCSRInvalid)
		}
	case ed25519.PublicKey:
		// Allowed.
	default:
		return nil, fmt.Errorf("%w: unsupported CSR public key type %T (must be ECDSA P-256/P-384 or Ed25519)", ErrCSRInvalid, csr.PublicKey)
	}
	return csr, nil
}

func generateAndStoreCA(ctx context.Context, secretStore SecretStore, ttl time.Duration, now func() time.Time) (*ecdsa.PrivateKey, *x509.Certificate, []byte, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: generate Hub Node CA key: %w", err)
	}
	serial, err := randomSerialNumber()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: generate CA serial: %w", err)
	}
	issuedAt := now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "Guild Hall Node CA",
			Organization: []string{"Guild Hall"},
		},
		NotBefore:             issuedAt.Add(-1 * time.Minute),
		NotAfter:              issuedAt.Add(ttl),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: create Hub Node CA cert: %w", err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: parse created CA cert: %w", err)
	}
	caCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	pkcs8, err := x509.MarshalPKCS8PrivateKey(caKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: marshal CA private key: %w", err)
	}
	defer secrets.ZeroBytes(pkcs8)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	defer secrets.ZeroBytes(keyPEM)

	keySec := secrets.NewSecretBytes(keyPEM)
	defer keySec.Zero()
	if err := secretStore.Put(ctx, SecretRefCAKey, keySec); err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: store CA private key: %w", err)
	}
	certSec := secrets.NewSecretBytes(caCertPEM)
	defer certSec.Zero()
	if err := secretStore.Put(ctx, SecretRefCACert, certSec); err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: store CA cert: %w", err)
	}
	return caKey, caCert, caCertPEM, nil
}

func loadCAFromSecrets(ctx context.Context, secretStore SecretStore) (*ecdsa.PrivateKey, *x509.Certificate, []byte, error) {
	keySec, err := secretStore.Get(ctx, SecretRefCAKey)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: load CA private key: %w", err)
	}
	defer keySec.Zero()
	keyPEM := keySec.Bytes()
	defer secrets.ZeroBytes(keyPEM)

	caKey, err := parseECDSAPrivateKeyPEM(keyPEM)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: parse CA private key: %w", err)
	}

	certSec, err := secretStore.Get(ctx, SecretRefCACert)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: load CA cert: %w", err)
	}
	defer certSec.Zero()
	certPEM := certSec.Bytes()

	caCert, err := parseCertPEM(certPEM)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("nodes: parse CA cert: %w", err)
	}
	return caKey, caCert, certPEM, nil
}

func generateAndStoreServerCert(
	ctx context.Context,
	secretStore SecretStore,
	caKey *ecdsa.PrivateKey,
	caCert *x509.Certificate,
	cfg Config,
	now func() time.Time,
) (tls.Certificate, *x509.Certificate, error) {
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: generate server key: %w", err)
	}
	serial, err := randomSerialNumber()
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: generate server serial: %w", err)
	}

	dnsNames := []string{"localhost"}
	seenDNS := map[string]struct{}{"localhost": {}}
	for _, d := range cfg.ServerDNSNames {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if _, ok := seenDNS[d]; !ok {
			seenDNS[d] = struct{}{}
			dnsNames = append(dnsNames, d)
		}
	}

	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	for _, rawIP := range cfg.ServerIPs {
		if ip := net.ParseIP(strings.TrimSpace(rawIP)); ip != nil {
			ips = append(ips, ip)
		}
	}
	if host, _, err := net.SplitHostPort(cfg.ListenAddr); err == nil && host != "" {
		if ip := net.ParseIP(host); ip != nil {
			ips = append(ips, ip)
		} else if _, ok := seenDNS[host]; !ok {
			dnsNames = append(dnsNames, host)
		}
	}

	issuedAt := now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "guildd-nodes",
			Organization: []string{"Guild Hall"},
		},
		DNSNames:              dnsNames,
		IPAddresses:           ips,
		NotBefore:             issuedAt.Add(-1 * time.Minute),
		NotAfter:              issuedAt.Add(cfg.ServerCertTTL),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: sign server cert: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: parse server cert: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	pkcs8, err := x509.MarshalPKCS8PrivateKey(srvKey)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: marshal server key: %w", err)
	}
	defer secrets.ZeroBytes(pkcs8)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	defer secrets.ZeroBytes(keyPEM)

	keySec := secrets.NewSecretBytes(keyPEM)
	defer keySec.Zero()
	if err := secretStore.Put(ctx, SecretRefServerKey, keySec); err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: store server key: %w", err)
	}
	certSec := secrets.NewSecretBytes(certPEM)
	defer certSec.Zero()
	if err := secretStore.Put(ctx, SecretRefServerCert, certSec); err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: store server cert: %w", err)
	}

	tlsCert := tls.Certificate{
		Certificate: [][]byte{der, caCert.Raw},
		PrivateKey:  srvKey,
		Leaf:        leaf,
	}
	return tlsCert, leaf, nil
}

func loadServerCertFromSecrets(ctx context.Context, secretStore SecretStore, caCert *x509.Certificate) (tls.Certificate, *x509.Certificate, error) {
	keySec, err := secretStore.Get(ctx, SecretRefServerKey)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: load server key: %w", err)
	}
	defer keySec.Zero()
	keyPEM := keySec.Bytes()
	defer secrets.ZeroBytes(keyPEM)

	srvKey, err := parseECDSAPrivateKeyPEM(keyPEM)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: parse server key: %w", err)
	}

	certSec, err := secretStore.Get(ctx, SecretRefServerCert)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: load server cert: %w", err)
	}
	defer certSec.Zero()
	certPEM := certSec.Bytes()

	leaf, err := parseCertPEM(certPEM)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("nodes: parse server cert: %w", err)
	}
	tlsCert := tls.Certificate{
		Certificate: [][]byte{leaf.Raw, caCert.Raw},
		PrivateKey:  srvKey,
		Leaf:        leaf,
	}
	return tlsCert, leaf, nil
}

func parseECDSAPrivateKeyPEM(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil {
		return nil, errors.New("invalid PEM")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("expected ECDSA private key, got %T", k)
		}
		return ec, nil
	}
	return x509.ParseECPrivateKey(blk.Bytes)
}

func parseCertPEM(pemBytes []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(pemBytes)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("invalid certificate PEM")
	}
	return x509.ParseCertificate(blk.Bytes)
}

func randomSerialNumber() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, err
	}
	if n.Sign() <= 0 {
		n = big.NewInt(1)
	}
	return n, nil
}
