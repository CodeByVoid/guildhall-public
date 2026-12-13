package winbuild

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/profile"
)

const (
	nodeChannelSubprotocol = "guildhall.node.v1"
	nodePathRegister       = "/node/v1/register"
	nodePathWS             = "/node/v1/ws"
	nodePathJobsPrefix     = "/node/v1/jobs/"
	nodeWSReadLimit        = 4 << 20
	nodeWSWriteTimeout     = 10 * time.Second
)

// ErrNodeNotEnrolled is returned when a remote build node has no local credentials/config yet.
var ErrNodeNotEnrolled = errors.New("winbuild: build node is not enrolled")

// ErrNodeRevoked is returned when the hub revokes this node's client certificate.
var ErrNodeRevoked = errors.New("winbuild: build node revoked by hub")

// ErrHubPinMismatch is returned when the hub TLS certificate chain does not match the pinned SPKI hash.
var ErrHubPinMismatch = errors.New("winbuild: hub TLS certificate pin mismatch")

// NodeLayout holds the standard directory paths for a cross-built remote build node.
type NodeLayout struct {
	Home           string
	JobsDir        string
	CacheDir       string
	CacheReposDir  string
	RunDir         string
	LogsDir        string
	CertsDir       string
	ClientCertPath string
	ClientKeyPath  string
	CACertPath     string
	HubPinPath     string
	ConfigPath     string
}

// DefaultNodeHomeDir resolves the default node home directory (honoring GUILDHALL_NODE_HOME).
func DefaultNodeHomeDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("GUILDHALL_NODE_HOME")); env != "" {
		return filepath.Abs(env)
	}
	if runtime.GOOS == "windows" {
		return filepath.Abs(`C:\GuildNode`)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("winbuild: resolve user home dir: %w", err)
	}
	return filepath.Join(home, "GuildHallNode"), nil
}

// ResolveNodeHomeDir returns homeFlag if non-empty, else DefaultNodeHomeDir.
func ResolveNodeHomeDir(homeFlag string) (string, error) {
	if s := strings.TrimSpace(homeFlag); s != "" {
		return filepath.Abs(s)
	}
	return DefaultNodeHomeDir()
}

// NodeLayoutFor returns the canonical paths under homeDir.
func NodeLayoutFor(homeDir string) NodeLayout {
	clean := filepath.Clean(homeDir)
	return NodeLayout{
		Home:           clean,
		JobsDir:        filepath.Join(clean, "jobs"),
		CacheDir:       filepath.Join(clean, "cache"),
		CacheReposDir:  filepath.Join(clean, "cache", "repos"),
		RunDir:         filepath.Join(clean, "run"),
		LogsDir:        filepath.Join(clean, "run", "logs"),
		CertsDir:       filepath.Join(clean, "certs"),
		ClientCertPath: filepath.Join(clean, "certs", "client.crt"),
		ClientKeyPath:  filepath.Join(clean, "certs", "client.key"),
		CACertPath:     filepath.Join(clean, "certs", "ca.crt"),
		HubPinPath:     filepath.Join(clean, "certs", "hub.pin"),
		ConfigPath:     filepath.Join(clean, "node.yaml"),
	}
}

// EnsureNodeLayout creates the node directory structure with strict 0700 permissions on certs/.
func EnsureNodeLayout(l NodeLayout) error {
	for _, d := range []struct {
		p string
		m os.FileMode
	}{
		{l.Home, 0o750},
		{l.JobsDir, 0o750},
		{l.CacheDir, 0o750},
		{l.CacheReposDir, 0o750},
		{l.RunDir, 0o750},
		{l.LogsDir, 0o750},
		{l.CertsDir, 0o700},
	} {
		if err := os.MkdirAll(d.p, d.m); err != nil {
			return fmt.Errorf("winbuild: mkdir %q: %w", d.p, err)
		}
	}
	return nil
}

// RemoteNodeConfig is stored as `<home>/node.yaml` (mode 0600; never contains private keys/tokens).
type RemoteNodeConfig struct {
	NodeID         string   `yaml:"node_id"`
	Name           string   `yaml:"name"`
	HubURL         string   `yaml:"hub_url"`
	HubPin         string   `yaml:"hub_pin"`
	OS             string   `yaml:"os"`
	Arch           string   `yaml:"arch"`
	CertSHA256     string   `yaml:"cert_sha256,omitempty"`
	CertNotAfter   int64    `yaml:"cert_not_after,omitempty"`
	HeartbeatS     int32    `yaml:"heartbeat_s,omitempty"`
	TrustedSigning bool     `yaml:"trusted_signing"`
	CacheCapBytes  int64    `yaml:"cache_cap_bytes,omitempty"`
	DiskGuardPct   float64  `yaml:"disk_guard_pct,omitempty"`
	Labels         []string `yaml:"labels,omitempty"`
	Capabilities   []string `yaml:"capabilities,omitempty"`
}

// RemoteEnrollOptions configures pure-Go remote build-node enrollment.
type RemoteEnrollOptions struct {
	HomeDir        string
	HubURL         string
	HubPin         string
	Token          string
	Name           string
	OS             string
	Arch           string
	Version        string
	TrustedSigning bool
	CacheCapBytes  int64
	DiskGuardPct   float64
	Labels         []string
	Capabilities   []string // optional override (auto-probed when empty)
	Now            func() time.Time
}

// RemoteEnrollResult summarizes a completed enrollment (contains zero secret key or token material).
type RemoteEnrollResult struct {
	NodeID       string   `json:"node_id"`
	Name         string   `json:"name"`
	OS           string   `json:"os"`
	Arch         string   `json:"arch"`
	HubURL       string   `json:"hub_url"`
	HubPin       string   `json:"hub_pin"`
	CertSHA256   string   `json:"cert_sha256"`
	CertNotAfter int64    `json:"cert_not_after"`
	HomeDir      string   `json:"home_dir"`
	Capabilities []string `json:"capabilities"`
}

// RemoteNodeStatusReport summarizes local enrollment, certificate expiry, disk, and service state.
type RemoteNodeStatusReport struct {
	Enrolled         bool              `json:"enrolled"`
	HomeDir          string            `json:"home_dir"`
	NodeID           string            `json:"node_id,omitempty"`
	Name             string            `json:"name,omitempty"`
	OS               string            `json:"os,omitempty"`
	Arch             string            `json:"arch,omitempty"`
	HubURL           string            `json:"hub_url,omitempty"`
	CertSHA256       string            `json:"cert_sha256,omitempty"`
	CertExpiresAtUTC string            `json:"cert_expires_at_utc,omitempty"`
	CertStatus       string            `json:"cert_status"`
	TrustedSigning   bool              `json:"trusted_signing"`
	Capabilities     []string          `json:"capabilities"`
	Disk             DiskStat          `json:"disk"`
	DiskUsedPct      float64           `json:"disk_used_pct"`
	Service          ServiceStatusInfo `json:"service"`
}

// NormalizeHubURL validates and normalizes a hub URL to canonical HTTPS + WSS endpoints.
func NormalizeHubURL(raw string) (httpBase, wsURL string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("winbuild: --hub URL is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", fmt.Errorf("winbuild: invalid hub URL %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
	default:
		return "", "", fmt.Errorf("winbuild: hub URL %q must use https:// or wss://", raw)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", "", fmt.Errorf("winbuild: hub URL %q missing host", raw)
	}
	return "https://" + u.Host, "wss://" + u.Host + nodePathWS, nil
}

// VerifyHubPin validates the peer certificate chain against expectedPin (SPKI SHA-256 hex or base64,
// or `cert-sha256:<hex>`), matching internal/nodes.VerifyHubPin semantics.
func VerifyHubPin(rawCerts [][]byte, expectedPin string, now func() time.Time) error {
	if len(rawCerts) == 0 {
		return fmt.Errorf("%w: server presented no certificates", ErrHubPinMismatch)
	}
	pinHex, isCertHash, err := normalizePin(expectedPin)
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
			return fmt.Errorf("%w: parse peer cert: %v", ErrHubPinMismatch, perr)
		}
		certs = append(certs, parsed)
	}

	leaf := certs[0]
	roots := x509.NewCertPool()
	intermediates := x509.NewCertPool()
	var matchedCA *x509.Certificate
	for _, cand := range certs {
		var digest [32]byte
		if isCertHash {
			digest = sha256.Sum256(cand.Raw)
		} else {
			digest = sha256.Sum256(cand.RawSubjectPublicKeyInfo)
		}
		candHex := hex.EncodeToString(digest[:])
		if subtle.ConstantTimeCompare([]byte(candHex), []byte(pinHex)) == 1 && cand.IsCA {
			matchedCA = cand
			roots.AddCert(cand)
		} else if cand != leaf {
			intermediates.AddCert(cand)
		}
	}
	if matchedCA == nil {
		return fmt.Errorf("%w: presented certificate chain does not match hub CA pin", ErrHubPinMismatch)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   now().UTC(),
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return fmt.Errorf("%w: chain verify failed: %v", ErrHubPinMismatch, err)
	}
	return nil
}

// PinnedTLSConfig returns a TLS 1.3 client config enforcing the hub CA SPKI pin and optional mTLS cert.
func PinnedTLSConfig(expectedPin string, clientCert *tls.Certificate, now func() time.Time) *tls.Config {
	cfg := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // Enforced strictly via VerifyPeerCertificate pinning.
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

func normalizePin(pin string) (hexPin string, isCertHash bool, err error) {
	p := strings.TrimSpace(pin)
	if p == "" {
		return "", false, errors.New("empty pin")
	}
	low := strings.ToLower(p)
	switch {
	case strings.HasPrefix(low, "cert-sha256:"):
		isCertHash = true
		p = p[len("cert-sha256:"):]
	case strings.HasPrefix(low, "sha256//"):
		raw, derr := base64.StdEncoding.DecodeString(p[len("sha256//"):])
		if derr != nil || len(raw) != sha256.Size {
			return "", false, errors.New("invalid base64 sha256 pin")
		}
		return hex.EncodeToString(raw), false, nil
	case strings.HasPrefix(low, "sha256:"):
		p = p[len("sha256:"):]
	case strings.HasPrefix(low, "sha256/"):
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

func generateNodeKeyAndCSR(commonName string) (keyPEM, csrPEM []byte, err error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("winbuild: generate ECDSA P-256 key: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, fmt.Errorf("winbuild: marshal private key: %w", err)
	}
	defer ZeroBytes(pkcs8)
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})

	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:         commonName,
			OrganizationalUnit: []string{"guild-node"},
		},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, priv)
	if err != nil {
		ZeroBytes(keyPEM)
		return nil, nil, fmt.Errorf("winbuild: create CSR: %w", err)
	}
	csrPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	return keyPEM, csrPEM, nil
}

// ProbePlatformCapabilities detects capabilities for the current (or overridden) OS.
func ProbePlatformCapabilities(ctx context.Context, osOverride, archOverride string) []string {
	nodeOS := canonicalOS(osOverride)
	arch := strings.TrimSpace(archOverride)
	if arch == "" {
		arch = runtime.GOARCH
	}
	switch nodeOS {
	case "windows":
		wp := &WindowsProber{Arch: arch}
		return wp.Probe(ctx).Capabilities
	case "linux":
		lp := &LinuxAndroidProber{Arch: arch}
		return lp.Probe(ctx).Capabilities
	default:
		return SanitizeCapabilities([]string{"os:" + nodeOS, "arch:" + arch})
	}
}

func canonicalOS(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		s = runtime.GOOS
	}
	switch s {
	case "darwin", "macos":
		return "macos"
	case "windows":
		return "windows"
	default:
		return "linux"
	}
}

// EnrollRemoteNode enrolls a cross-built remote node (Windows or Linux) with the hub over pinned TLS 1.3.
func EnrollRemoteNode(ctx context.Context, opts RemoteEnrollOptions) (*RemoteEnrollResult, error) {
	homeDir, err := ResolveNodeHomeDir(opts.HomeDir)
	if err != nil {
		return nil, err
	}
	httpBase, _, err := NormalizeHubURL(opts.HubURL)
	if err != nil {
		return nil, err
	}
	pin := strings.TrimSpace(opts.HubPin)
	if pin == "" {
		return nil, errors.New("winbuild: --pin / --ca-sha256 is required")
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, errors.New("winbuild: --token is required")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	layout := NodeLayoutFor(homeDir)
	if err := EnsureNodeLayout(layout); err != nil {
		return nil, err
	}

	nodeOS := canonicalOS(opts.OS)
	nodeArch := strings.TrimSpace(opts.Arch)
	if nodeArch == "" {
		nodeArch = runtime.GOARCH
	}
	// Linux nodes NEVER sign (Dev Plan §20.20 step 7: linux_node_no_signing).
	trustedSigning := opts.TrustedSigning
	if nodeOS == "linux" {
		trustedSigning = false
	}

	name := strings.TrimSpace(opts.Name)
	if name == "" {
		if hn, herr := os.Hostname(); herr == nil && strings.TrimSpace(hn) != "" {
			name = strings.TrimSpace(hn)
		} else {
			name = "guild-" + nodeOS + "-node"
		}
	}
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = DefaultNodeVersion
	}

	caps := opts.Capabilities
	if len(caps) == 0 {
		caps = ProbePlatformCapabilities(ctx, nodeOS, nodeArch)
	}
	caps = SanitizeCapabilities(caps)

	keyPEM, csrPEM, err := generateNodeKeyAndCSR(name)
	if err != nil {
		return nil, err
	}
	defer ZeroBytes(keyPEM)

	regReq := struct {
		Token        string   `json:"token"`
		Name         string   `json:"name,omitempty"`
		OS           string   `json:"os,omitempty"`
		Arch         string   `json:"arch,omitempty"`
		Version      string   `json:"version,omitempty"`
		CSRPEM       string   `json:"csr_pem"`
		Capabilities []string `json:"capabilities,omitempty"`
	}{
		Token:        token,
		Name:         name,
		OS:           nodeOS,
		Arch:         nodeArch,
		Version:      ver,
		CSRPEM:       string(csrPEM),
		Capabilities: caps,
	}
	payload, err := json.Marshal(regReq)
	if err != nil {
		return nil, err
	}

	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: PinnedTLSConfig(pin, nil, nowFn)},
		Timeout:   20 * time.Second,
	}
	defer httpClient.CloseIdleConnections()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(httpBase, "/")+nodePathRegister, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("winbuild: enroll request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("winbuild: read enroll response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("winbuild: enroll HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}

	var rr struct {
		NodeID        string `json:"node_id"`
		ClientCertPEM string `json:"client_cert_pem"`
		CACertPEM     string `json:"ca_pem"`
		CertSHA256    string `json:"cert_sha256"`
		CertNotAfter  int64  `json:"cert_not_after"`
		HeartbeatS    int32  `json:"heartbeat_s"`
	}
	if err := json.Unmarshal(rawResp, &rr); err != nil {
		return nil, fmt.Errorf("winbuild: decode enroll response: %w", err)
	}

	if err := os.WriteFile(layout.ClientKeyPath, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("winbuild: write client key: %w", err)
	}
	if err := os.WriteFile(layout.ClientCertPath, []byte(rr.ClientCertPEM), 0o600); err != nil {
		return nil, fmt.Errorf("winbuild: write client cert: %w", err)
	}
	if rr.CACertPEM != "" {
		if err := os.WriteFile(layout.CACertPath, []byte(rr.CACertPEM), 0o600); err != nil {
			return nil, fmt.Errorf("winbuild: write ca cert: %w", err)
		}
	}
	if err := os.WriteFile(layout.HubPinPath, []byte(pin+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("winbuild: write hub pin: %w", err)
	}

	capBytes := opts.CacheCapBytes
	if capBytes <= 0 {
		capBytes = DefaultCacheCapBytes
	}
	diskPct := opts.DiskGuardPct
	if diskPct <= 0 {
		diskPct = DefaultDiskGuardPct
	}
	cfg := &RemoteNodeConfig{
		NodeID:         rr.NodeID,
		Name:           name,
		HubURL:         httpBase,
		HubPin:         pin,
		OS:             nodeOS,
		Arch:           nodeArch,
		CertSHA256:     rr.CertSHA256,
		CertNotAfter:   rr.CertNotAfter,
		HeartbeatS:     rr.HeartbeatS,
		TrustedSigning: trustedSigning,
		CacheCapBytes:  capBytes,
		DiskGuardPct:   diskPct,
		Labels:         append([]string(nil), opts.Labels...),
		Capabilities:   caps,
	}
	cfgRaw, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(layout.ConfigPath, cfgRaw, 0o600); err != nil {
		return nil, fmt.Errorf("winbuild: write node.yaml: %w", err)
	}

	return &RemoteEnrollResult{
		NodeID:       rr.NodeID,
		Name:         name,
		OS:           nodeOS,
		Arch:         nodeArch,
		HubURL:       httpBase,
		HubPin:       pin,
		CertSHA256:   rr.CertSHA256,
		CertNotAfter: rr.CertNotAfter,
		HomeDir:      layout.Home,
		Capabilities: caps,
	}, nil
}

// LoadRemoteNodeConfig reads `<home>/node.yaml`.
func LoadRemoteNodeConfig(layout NodeLayout) (*RemoteNodeConfig, error) {
	raw, err := os.ReadFile(layout.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNodeNotEnrolled
		}
		return nil, err
	}
	var cfg RemoteNodeConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("winbuild: parse node.yaml: %w", err)
	}
	if strings.TrimSpace(cfg.NodeID) == "" || strings.TrimSpace(cfg.HubURL) == "" {
		return nil, ErrNodeNotEnrolled
	}
	return &cfg, nil
}

// InspectRemoteNodeStatus collects local remote-node status for `guild-buildd --node status`.
func InspectRemoteNodeStatus(ctx context.Context, homeDir, serviceName, unitDir string) (RemoteNodeStatusReport, error) {
	resolved, err := ResolveNodeHomeDir(homeDir)
	if err != nil {
		return RemoteNodeStatusReport{}, err
	}
	layout := NodeLayoutFor(resolved)
	rep := RemoteNodeStatusReport{
		HomeDir:      layout.Home,
		OS:           canonicalOS(runtime.GOOS),
		Arch:         runtime.GOARCH,
		CertStatus:   "missing",
		Capabilities: []string{},
		Service:      InspectPlatformService(ctx, serviceName, unitDir),
	}
	if ds, derr := StatDisk(layout.Home); derr == nil {
		rep.Disk = ds
		rep.DiskUsedPct = ds.UsedPct()
	}
	cfg, cerr := LoadRemoteNodeConfig(layout)
	if cerr == nil && cfg != nil {
		rep.NodeID = cfg.NodeID
		rep.Name = cfg.Name
		rep.OS = cfg.OS
		rep.Arch = cfg.Arch
		rep.HubURL = cfg.HubURL
		rep.CertSHA256 = cfg.CertSHA256
		rep.TrustedSigning = cfg.TrustedSigning
		if _, kerr := os.Stat(layout.ClientKeyPath); kerr == nil {
			if _, crerr := os.Stat(layout.ClientCertPath); crerr == nil {
				rep.Enrolled = true
			}
		}
		if cfg.CertNotAfter > 0 {
			exp := time.UnixMilli(cfg.CertNotAfter).UTC()
			rep.CertExpiresAtUTC = exp.Format(time.RFC3339)
			if exp.Before(time.Now().UTC()) {
				rep.CertStatus = "expired"
			} else {
				rep.CertStatus = "valid"
			}
		}
		if len(cfg.Capabilities) > 0 {
			rep.Capabilities = append([]string(nil), cfg.Capabilities...)
		}
	}
	if len(rep.Capabilities) == 0 {
		rep.Capabilities = ProbePlatformCapabilities(ctx, rep.OS, rep.Arch)
	}
	return rep, nil
}

// UninstallRemoteNode removes the platform service, zeroes private keys, and cleans node directories
// without ever calling os.RemoveAll.
func UninstallRemoteNode(ctx context.Context, homeDir, serviceName, unitDir string, keepCache bool) error {
	resolved, err := ResolveNodeHomeDir(homeDir)
	if err != nil {
		return err
	}
	layout := NodeLayoutFor(resolved)
	_ = UninstallPlatformService(ctx, serviceName, unitDir)
	_ = ZeroAndRemoveFile(layout.ClientKeyPath)
	for _, f := range []string{layout.ClientCertPath, layout.CACertPath, layout.HubPinPath, layout.ConfigPath} {
		_ = os.Remove(f)
	}
	_ = os.Remove(layout.CertsDir)
	for _, dir := range []string{layout.JobsDir, layout.RunDir} {
		_ = SafeRemoveTree(layout.Home, dir)
	}
	if !keepCache {
		_ = SafeRemoveTree(layout.Home, layout.CacheDir)
	}
	_ = os.Remove(layout.Home)
	return nil
}

// RemoteNodeAgentConfig configures the pure-Go remote build-node WebSocket agent used by
// cross-built Windows and Linux `cmd/guild-buildd --node run` binaries (WP-118, WP-190).
type RemoteNodeAgentConfig struct {
	HomeDir           string
	HubURLOverride    string
	Version           string
	HeartbeatInterval time.Duration
	Capabilities      []string // optional override (auto-probed when empty)
	ReadyKinds        []v1.JobKind
	CommandExec       CommandExecFunc
	SignTool          SignToolFunc
	StatDiskFn        func(path string) (DiskStat, error)
	Now               func() time.Time
	Logger            *slog.Logger
	OnConnected       func(welcome *v1.NodeWelcome)
	OnJobFinished     func(res *JobResult)
	OnOfferAction     func(jobID string, accepted bool, reason string)
}

// RemoteNodeAgent runs the mTLS WebSocket node channel and delegates job execution to the shared
// `winbuild.Runner` (WP-118 [DC]).
type RemoteNodeAgent struct {
	cfg      RemoteNodeAgentConfig
	layout   NodeLayout
	nodeCfg  *RemoteNodeConfig
	httpBase string
	wsURL    string
	tlsCert  tls.Certificate
	runner   *Runner
	now      func() time.Time
	logger   *slog.Logger
	bootID   string

	mu       sync.Mutex
	draining bool
	busy     bool
	revoked  bool
	activeCh chan struct{}
}

// NewRemoteNodeAgent loads local credentials and constructs a RemoteNodeAgent backed by winbuild.Runner.
func NewRemoteNodeAgent(cfg RemoteNodeAgentConfig) (*RemoteNodeAgent, error) {
	homeDir, err := ResolveNodeHomeDir(cfg.HomeDir)
	if err != nil {
		return nil, err
	}
	layout := NodeLayoutFor(homeDir)
	if err := EnsureNodeLayout(layout); err != nil {
		return nil, err
	}
	nodeCfg, err := LoadRemoteNodeConfig(layout)
	if err != nil {
		return nil, err
	}
	certPEM, err := os.ReadFile(layout.ClientCertPath)
	if err != nil {
		return nil, ErrNodeNotEnrolled
	}
	keyPEM, err := os.ReadFile(layout.ClientKeyPath)
	if err != nil {
		return nil, ErrNodeNotEnrolled
	}
	defer ZeroBytes(keyPEM)

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("winbuild: parse client mTLS keypair: %w", err)
	}

	rawHub := strings.TrimSpace(cfg.HubURLOverride)
	if rawHub == "" {
		rawHub = nodeCfg.HubURL
	}
	httpBase, wsURL, err := NormalizeHubURL(rawHub)
	if err != nil {
		return nil, err
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if cfg.Version == "" {
		cfg.Version = DefaultNodeVersion
	}

	// Linux nodes NEVER allow trusted signing (Dev Plan §20.20).
	trustedSigning := nodeCfg.TrustedSigning && nodeCfg.OS != "linux"
	runner, err := NewRunner(RunnerConfig{
		WorkDir:        layout.JobsDir,
		CacheDir:       layout.CacheDir,
		TrustedSigning: trustedSigning,
		SignTool:       cfg.SignTool,
		CommandExec:    cfg.CommandExec,
		Logger:         logger,
	})
	if err != nil {
		return nil, err
	}

	return &RemoteNodeAgent{
		cfg:      cfg,
		layout:   layout,
		nodeCfg:  nodeCfg,
		httpBase: httpBase,
		wsURL:    wsURL,
		tlsCert:  tlsCert,
		runner:   runner,
		now:      nowFn,
		logger:   logger,
		bootID:   fmt.Sprintf("boot_%d", nowFn().UTC().UnixNano()),
	}, nil
}

// DeriveReadyKindsForCaps returns the job kinds advertised in NodeReady for caps.
func DeriveReadyKindsForCaps(caps []string, trustedSigning bool) []v1.JobKind {
	kinds := []v1.JobKind{
		v1.JobKind_JOB_KIND_COMPILE,
		v1.JobKind_JOB_KIND_TEST,
		v1.JobKind_JOB_KIND_PACKAGE,
		v1.JobKind_JOB_KIND_PACKAGE_PREVIEW,
	}
	isLinux := false
	hasWindows := false
	hasSimOrEmu := false
	for _, c := range caps {
		low := strings.ToLower(strings.TrimSpace(c))
		switch {
		case strings.HasPrefix(low, "os:linux"):
			isLinux = true
		case low == "windows:msbuild", strings.HasPrefix(low, "os:windows"):
			hasWindows = true
		case strings.HasPrefix(low, "sim:"), strings.HasPrefix(low, "android-emulator:"):
			hasSimOrEmu = true
		}
	}
	if hasWindows {
		kinds = append(kinds, v1.JobKind_JOB_KIND_WINDOWS)
	}
	if hasSimOrEmu {
		kinds = append(kinds, v1.JobKind_JOB_KIND_UI_TEST)
	}
	if trustedSigning && !isLinux {
		kinds = append(kinds, v1.JobKind_JOB_KIND_RELEASE)
	}
	return kinds
}

// Run connects to the hub WebSocket channel and runs until ctx is cancelled or the node is revoked.
func (a *RemoteNodeAgent) Run(ctx context.Context) error {
	backoff := 500 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return nil
		}
		err := a.runSession(ctx)
		if errors.Is(err, ErrNodeRevoked) {
			return ErrNodeRevoked
		}
		if ctx.Err() != nil {
			return nil
		}
		a.logger.Warn("winbuild: node session disconnected; reconnecting", "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 15*time.Second)
	}
}

func (a *RemoteNodeAgent) runSession(ctx context.Context) error {
	tlsCfg := PinnedTLSConfig(a.nodeCfg.HubPin, &a.tlsCert, a.now)
	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: tlsCfg},
	}
	defer httpClient.CloseIdleConnections()

	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	ws, _, err := websocket.Dial(dialCtx, a.wsURL, &websocket.DialOptions{
		HTTPClient:   httpClient,
		Subprotocols: []string{nodeChannelSubprotocol},
	})
	cancelDial()
	if err != nil {
		return fmt.Errorf("dial hub %s: %w", a.wsURL, err)
	}
	ws.SetReadLimit(nodeWSReadLimit)
	defer func() { _ = ws.Close(websocket.StatusNormalClosure, "shutdown") }()

	var writeMu sync.Mutex
	sendFrame := func(fctx context.Context, fr *v1.NodeClientFrame) error {
		raw, merr := proto.Marshal(fr)
		if merr != nil {
			return merr
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		wctx, wcancel := context.WithTimeout(fctx, nodeWSWriteTimeout)
		defer wcancel()
		return ws.Write(wctx, websocket.MessageBinary, raw)
	}

	caps := a.cfg.Capabilities
	if len(caps) == 0 {
		caps = ProbePlatformCapabilities(ctx, a.nodeCfg.OS, a.nodeCfg.Arch)
	}
	caps = SanitizeCapabilities(caps)

	resProto, _ := a.sampleResourcesProto()

	// 1. Send NodeHello.
	if err := sendFrame(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Hello{
			Hello: &v1.NodeHello{
				NodeId:       a.nodeCfg.NodeID,
				Version:      a.cfg.Version,
				BootId:       a.bootID,
				Capabilities: caps,
				Resources:    resProto,
			},
		},
	}); err != nil {
		return fmt.Errorf("send NodeHello: %w", err)
	}

	// 2. Read NodeWelcome.
	_, rawWelcome, err := ws.Read(ctx)
	if err != nil {
		return fmt.Errorf("read NodeWelcome: %w", err)
	}
	var sf v1.NodeServerFrame
	if err := proto.Unmarshal(rawWelcome, &sf); err != nil {
		return fmt.Errorf("unmarshal NodeWelcome: %w", err)
	}
	welcome := sf.GetWelcome()
	if welcome == nil {
		return errors.New("expected NodeWelcome frame")
	}
	if a.cfg.OnConnected != nil {
		a.cfg.OnConnected(welcome)
	}

	// 3. Send NodeReady advertising supported kinds.
	kinds := a.cfg.ReadyKinds
	if len(kinds) == 0 {
		kinds = DeriveReadyKindsForCaps(caps, a.runner.TrustedSigning())
	}
	if err := sendFrame(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Ready{
			Ready: &v1.NodeReady{Kinds: kinds},
		},
	}); err != nil {
		return fmt.Errorf("send NodeReady: %w", err)
	}

	// 4. Periodic Heartbeat loop.
	hbInt := a.cfg.HeartbeatInterval
	if hbInt <= 0 {
		if welcome.GetHeartbeatS() > 0 {
			hbInt = time.Duration(welcome.GetHeartbeatS()) * time.Second
		} else {
			hbInt = DefaultHeartbeatInterval
		}
	}
	sessCtx, cancelSess := context.WithCancel(ctx)
	defer cancelSess()

	var hbSeq atomic.Int64
	go func() {
		ticker := time.NewTicker(hbInt)
		defer ticker.Stop()
		for {
			select {
			case <-sessCtx.Done():
				return
			case <-ticker.C:
				res, _ := a.sampleResourcesProto()
				_ = sendFrame(sessCtx, &v1.NodeClientFrame{
					Frame: &v1.NodeClientFrame_Heartbeat{
						Heartbeat: &v1.Heartbeat{
							Seq:       hbSeq.Add(1),
							Resources: res,
						},
					},
				})
			}
		}
	}()

	// 5. Main server-frame dispatch loop.
	for {
		_, raw, err := ws.Read(sessCtx)
		if err != nil {
			a.mu.Lock()
			rev := a.revoked
			a.mu.Unlock()
			if rev {
				return ErrNodeRevoked
			}
			return err
		}
		var frame v1.NodeServerFrame
		if err := proto.Unmarshal(raw, &frame); err != nil {
			continue
		}
		switch f := frame.GetFrame().(type) {
		case *v1.NodeServerFrame_Drain:
			a.mu.Lock()
			a.draining = true
			a.mu.Unlock()
		case *v1.NodeServerFrame_Revoked:
			a.mu.Lock()
			a.revoked = true
			a.mu.Unlock()
			return ErrNodeRevoked
		case *v1.NodeServerFrame_Cancel:
			if f.Cancel != nil {
				a.mu.Lock()
				if a.activeCh != nil {
					select {
					case <-a.activeCh:
					default:
						close(a.activeCh)
					}
				}
				a.mu.Unlock()
			}
		case *v1.NodeServerFrame_Offer:
			if f.Offer != nil && f.Offer.GetSpec() != nil {
				a.handleOffer(sessCtx, f.Offer, httpClient, sendFrame)
			}
		}
	}
}

func (a *RemoteNodeAgent) handleOffer(
	ctx context.Context,
	offer *v1.JobOffer,
	httpClient *http.Client,
	sendFrame func(context.Context, *v1.NodeClientFrame) error,
) {
	spec := offer.GetSpec()
	jobID := spec.GetJobId()

	decline := func(reason string) {
		_ = sendFrame(ctx, &v1.NodeClientFrame{
			Frame: &v1.NodeClientFrame_Decline{
				Decline: &v1.JobDecline{JobId: jobID, Reason: reason},
			},
		})
		if a.cfg.OnOfferAction != nil {
			a.cfg.OnOfferAction(jobID, false, reason)
		}
	}

	if spec.GetNeedsSigning() && !a.runner.TrustedSigning() {
		decline(ReasonSigningNotAllowed)
		return
	}

	if _, ds := a.sampleResourcesProto(); ds.TotalBytes > 0 {
		guardPct := a.nodeCfg.DiskGuardPct
		if guardPct <= 0 {
			guardPct = DefaultDiskGuardPct
		}
		if ds.UsedPct() >= guardPct {
			decline("disk_guard")
			return
		}
	}

	a.mu.Lock()
	if a.draining {
		a.mu.Unlock()
		decline("draining")
		return
	}
	if a.busy {
		a.mu.Unlock()
		decline("busy")
		return
	}
	a.busy = true
	cancelCh := make(chan struct{})
	a.activeCh = cancelCh
	a.mu.Unlock()

	if err := sendFrame(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Accept{
			Accept: &v1.JobAccept{JobId: jobID},
		},
	}); err != nil {
		a.mu.Lock()
		a.busy = false
		a.activeCh = nil
		a.mu.Unlock()
		return
	}
	if a.cfg.OnOfferAction != nil {
		a.cfg.OnOfferAction(jobID, true, "")
	}

	go func() {
		defer func() {
			a.mu.Lock()
			a.busy = false
			a.activeCh = nil
			a.mu.Unlock()
		}()
		a.executeAcceptedJob(ctx, spec, httpClient, cancelCh, sendFrame)
	}()
}

func (a *RemoteNodeAgent) executeAcceptedJob(
	ctx context.Context,
	spec *v1.JobSpec,
	httpClient *http.Client,
	cancelCh <-chan struct{},
	sendFrame func(context.Context, *v1.NodeClientFrame) error,
) {
	jobID := spec.GetJobId()
	safeID := SanitizeFilePart(jobID, "job")
	prepDir := filepath.Join(a.layout.JobsDir, safeID+"-prep")
	srcDir := filepath.Join(prepDir, "src")
	artPreserveDir := filepath.Join(prepDir, "artifacts")
	defer func() {
		_ = SafeRemoveTree(a.layout.JobsDir, prepDir)
	}()

	_ = os.MkdirAll(srcDir, 0o750)

	// 1. Download git bundle + checkout if Commit is specified.
	if commit := strings.TrimSpace(spec.GetCommit()); commit != "" {
		if err := a.fetchBundleWorktree(ctx, httpClient, spec, prepDir, srcDir); err != nil {
			a.sendJobResult(ctx, sendFrame, &JobResult{
				JobID:     jobID,
				ExitCode:  1,
				Outcome:   OutcomeFailed,
				EndReason: ReasonPrepareFailed,
				Summary:   err.Error(),
			}, nil)
			return
		}
	}

	// 2. Download & apply optional patch blob.
	if patchSHA := strings.TrimSpace(spec.GetPatchBlob()); patchSHA != "" {
		if err := a.fetchAndApplyPatch(ctx, httpClient, jobID, patchSHA, prepDir, srcDir); err != nil {
			a.sendJobResult(ctx, sendFrame, &JobResult{
				JobID:     jobID,
				ExitCode:  1,
				Outcome:   OutcomeFailed,
				EndReason: ReasonPrepareFailed,
				Summary:   err.Error(),
			}, nil)
			return
		}
	}

	// 3. Execute via SHARED winbuild.Runner (WP-118 [DC]!).
	var logSeq atomic.Int64
	res, _ := a.runner.Execute(ctx, JobRequest{
		JobID:          jobID,
		Kind:           spec.GetKind().String(),
		Command:        spec.GetCommand(),
		CwdRel:         spec.GetCwdRel(),
		SourceDir:      srcDir,
		TimeoutS:       spec.GetTimeoutS(),
		ArtifactGlobs:  spec.GetArtifactGlobs(),
		ResultParsers:  spec.GetResultParsers(),
		ToolchainPins:  spec.GetToolchainPins(),
		TrustedSigning: spec.GetNeedsSigning(),
	}, nil, RunHooks{
		PreserveArtifactsDir: artPreserveDir,
		CancelCh:             cancelCh,
		OnLogChunk: func(lctx context.Context, chunk LogChunk) error {
			st := v1.LogStream_LOG_STREAM_STDOUT
			if chunk.Stream == "stderr" {
				st = v1.LogStream_LOG_STREAM_STDERR
			}
			return sendFrame(lctx, &v1.NodeClientFrame{
				Frame: &v1.NodeClientFrame_Log{
					Log: &v1.LogBatch{
						JobId:  jobID,
						Seq:    logSeq.Add(1),
						Stream: st,
						Data:   []byte(chunk.Data),
					},
				},
			})
		},
	})
	if res == nil {
		res = &JobResult{
			JobID:     jobID,
			ExitCode:  1,
			Outcome:   OutcomeFailed,
			EndReason: ReasonPrepareFailed,
			Summary:   "runner returned nil result",
		}
	}

	// 4. Upload collected artifacts over mTLS side channel with X-Guild-SHA256.
	var pbArtifacts []*v1.Artifact
	for _, art := range res.Artifacts {
		if art.AbsPath == "" {
			continue
		}
		if err := a.uploadArtifact(ctx, httpClient, jobID, art); err != nil {
			if res.Outcome == OutcomeSucceeded {
				res.Outcome = OutcomeFailed
				res.ExitCode = 1
				res.EndReason = ReasonArtifactFailed
				res.Summary = fmt.Sprintf("artifact upload failed: %v", err)
			}
			break
		}
		pbArtifacts = append(pbArtifacts, &v1.Artifact{
			Name:           art.Name,
			Sha256:         art.SHA256,
			SizeBytes:      art.SizeBytes,
			RetentionClass: "artifact",
		})
	}

	a.sendJobResult(ctx, sendFrame, res, pbArtifacts)
	if a.cfg.OnJobFinished != nil {
		a.cfg.OnJobFinished(res)
	}
}

func (a *RemoteNodeAgent) sendJobResult(
	ctx context.Context,
	sendFrame func(context.Context, *v1.NodeClientFrame) error,
	res *JobResult,
	pbArtifacts []*v1.Artifact,
) {
	outcome := v1.NodeJobOutcome_NODE_JOB_OUTCOME_FAILED
	switch res.Outcome {
	case OutcomeSucceeded:
		outcome = v1.NodeJobOutcome_NODE_JOB_OUTCOME_SUCCEEDED
	case OutcomeCancelled:
		outcome = v1.NodeJobOutcome_NODE_JOB_OUTCOME_CANCELLED
	case OutcomeTimedOut:
		outcome = v1.NodeJobOutcome_NODE_JOB_OUTCOME_TIMED_OUT
	}
	_ = sendFrame(ctx, &v1.NodeClientFrame{
		Frame: &v1.NodeClientFrame_Result{
			Result: &v1.JobResult{
				JobId:     res.JobID,
				ExitCode:  res.ExitCode,
				Outcome:   outcome,
				Summary:   res.Summary,
				Artifacts: pbArtifacts,
				EndReason: res.EndReason,
			},
		},
	})
}

func (a *RemoteNodeAgent) fetchBundleWorktree(ctx context.Context, httpClient *http.Client, spec *v1.JobSpec, prepDir, srcDir string) error {
	jobID := spec.GetJobId()
	endpoint := strings.TrimRight(a.httpBase, "/") + nodePathJobsPrefix + jobID + "/bundle"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download bundle: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("download bundle HTTP %d", resp.StatusCode)
	}

	bundleFile := filepath.Join(prepDir, "source.bundle")
	f, err := os.OpenFile(bundleFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(f, io.LimitReader(resp.Body, DefaultMaxArchiveBytes+1))
	_ = f.Close()
	if cerr != nil {
		return cerr
	}
	defer func() { _ = os.Remove(bundleFile) }()

	gotSHA, _, err := HashFileSHA256(bundleFile)
	if err != nil {
		return err
	}
	if want := strings.ToLower(strings.TrimSpace(spec.GetBundleSha256())); want != "" && gotSHA != want {
		return fmt.Errorf("bundle sha256 mismatch (got %s, want %s)", gotSHA, want)
	}

	repoID := SanitizeFilePart(spec.GetRepoId(), "default")
	mirrorPath := filepath.Join(a.layout.CacheReposDir, repoID+".git")
	if _, err := os.Stat(filepath.Join(mirrorPath, "HEAD")); err != nil {
		_ = os.MkdirAll(filepath.Dir(mirrorPath), 0o750)
		if out, gerr := exec.CommandContext(ctx, "git", "init", "--bare", mirrorPath).CombinedOutput(); gerr != nil {
			return fmt.Errorf("git init --bare: %w (%s)", gerr, strings.TrimSpace(string(out)))
		}
	}
	if out, gerr := exec.CommandContext(ctx, "git", "-C", mirrorPath, "bundle", "verify", bundleFile).CombinedOutput(); gerr != nil {
		return fmt.Errorf("git bundle verify: %w (%s)", gerr, strings.TrimSpace(string(out)))
	}
	safeJobID := SanitizeFilePart(jobID, "job")
	ref := "refs/guildhall/jobs/" + safeJobID
	if _, gerr := exec.CommandContext(ctx, "git", "-C", mirrorPath, "fetch", "--no-tags", bundleFile, ref+":"+ref).CombinedOutput(); gerr != nil {
		if out2, gerr2 := exec.CommandContext(ctx, "git", "-C", mirrorPath, "fetch", "--no-tags", bundleFile, "+refs/*:refs/guildhall/imported/*").CombinedOutput(); gerr2 != nil {
			return fmt.Errorf("git fetch bundle: %w (%s)", gerr2, strings.TrimSpace(string(out2)))
		}
	}
	// Remove empty srcDir created beforehand so `git worktree add` populates it cleanly.
	_ = os.Remove(srcDir)
	if out, gerr := exec.CommandContext(ctx, "git", "-C", mirrorPath, "worktree", "add", "--detach", srcDir, spec.GetCommit()).CombinedOutput(); gerr != nil {
		return fmt.Errorf("git worktree add: %w (%s)", gerr, strings.TrimSpace(string(out)))
	}
	return nil
}

func (a *RemoteNodeAgent) fetchAndApplyPatch(ctx context.Context, httpClient *http.Client, jobID, expectedSHA, prepDir, srcDir string) error {
	endpoint := strings.TrimRight(a.httpBase, "/") + nodePathJobsPrefix + jobID + "/patch"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download patch HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != strings.ToLower(expectedSHA) {
		return errors.New("patch sha256 mismatch")
	}
	if len(raw) == 0 {
		return nil
	}
	patchFile := filepath.Join(prepDir, "job.patch")
	if err := os.WriteFile(patchFile, raw, 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(patchFile) }()
	if out, gerr := exec.CommandContext(ctx, "git", "-C", srcDir, "apply", "--binary", patchFile).CombinedOutput(); gerr != nil {
		return fmt.Errorf("git apply --binary: %w (%s)", gerr, strings.TrimSpace(string(out)))
	}
	return nil
}

func (a *RemoteNodeAgent) uploadArtifact(ctx context.Context, httpClient *http.Client, jobID string, art ArtifactInfo) error {
	f, err := os.Open(art.AbsPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	endpoint := strings.TrimRight(a.httpBase, "/") + nodePathJobsPrefix + jobID + "/artifacts/" + SanitizeFilePart(art.Name, "artifact")
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, f)
	if err != nil {
		return err
	}
	req.ContentLength = art.SizeBytes
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(HeaderArtifactSHA256, art.SHA256)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("upload artifact HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (a *RemoteNodeAgent) sampleResourcesProto() (*v1.NodeResources, DiskStat) {
	statFn := a.cfg.StatDiskFn
	if statFn == nil {
		statFn = StatDisk
	}
	ds, _ := statFn(a.layout.Home)
	mem, _ := profile.SystemProbe().MemBytes()
	return &v1.NodeResources{
		CpuCores:       int32(runtime.NumCPU()),
		MemBytes:       int64(mem),
		DiskFreeBytes:  ds.FreeBytes,
		DiskTotalBytes: ds.TotalBytes,
		NodeTimeMs:     a.now().UTC().UnixMilli(),
	}, ds
}
