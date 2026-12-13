package node

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// Operational defaults for a Guild Hall build node (Dev Plan §20, WP-116, ADR 0225).
const (
	LaunchAgentLabel = "com.guildhall.buildnode"

	DefaultHomeDirName       = "GuildHallNode"
	DefaultCacheCapBytes     = int64(30) << 30 // 30 GiB [DC] (WP-116 step 2)
	DefaultDiskGuardPct      = 85.0            // Refuse job offers at >= 85% disk usage (R26, WP-116)
	DefaultCertRenewBefore   = 30 * 24 * time.Hour
	DefaultHeartbeatInterval = 10 * time.Second
	DefaultReprobeInterval   = 6 * time.Hour
	DefaultLogBatchInterval  = 200 * time.Millisecond
	DefaultSigningHubGrace   = 120 * time.Second
	DefaultMaxLogBufferBytes = 64 << 20 // 64 MiB unacked log buffer (§20.8)
	DefaultMaxBundleBytes    = nodes.DefaultMaxBundleBytes
	DefaultMaxArtifactBytes  = nodes.DefaultMaxArtifactBytes
	DefaultMaxJobArtifacts   = nodes.DefaultMaxJobArtifactsBytes

	EnvNodeHome = "GUILDHALL_NODE_HOME"
)

// Sentinel errors returned by internal/node operations.
var (
	ErrNotEnrolled = errors.New("node: not enrolled (run `guild-buildd --node enroll` first)")
	ErrNodeRevoked = errors.New("node: revoked by hub")
)

// Layout holds all canonical paths under a node home directory (default ~/GuildHallNode).
type Layout struct {
	Home           string
	JobsDir        string
	CacheDir       string
	CacheReposDir  string
	RunDir         string
	ExecDir        string
	BundlesDir     string
	LogsDir        string
	HealthFile     string
	CertsDir       string
	ClientCertPath string
	ClientKeyPath  string
	CACertPath     string
	HubPinPath     string
	ConfigPath     string
}

// DefaultHomeDir resolves the default node home directory (`~/GuildHallNode`), respecting
// `GUILDHALL_NODE_HOME` when set.
func DefaultHomeDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv(EnvNodeHome)); env != "" {
		return filepath.Abs(env)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("node: determine user home directory: %w", err)
	}
	return filepath.Join(home, DefaultHomeDirName), nil
}

// ResolveHomeDir returns homeFlag if non-empty (cleaned and absolute), otherwise DefaultHomeDir().
func ResolveHomeDir(homeFlag string) (string, error) {
	if trimmed := strings.TrimSpace(homeFlag); trimmed != "" {
		if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
			uh, err := os.UserHomeDir()
			if err != nil {
				return "", fmt.Errorf("node: expand ~: %w", err)
			}
			if trimmed == "~" {
				trimmed = uh
			} else {
				trimmed = filepath.Join(uh, trimmed[2:])
			}
		}
		return filepath.Abs(trimmed)
	}
	return DefaultHomeDir()
}

// LayoutFor returns the canonical directory and file layout for homeDir.
func LayoutFor(homeDir string) Layout {
	clean := filepath.Clean(homeDir)
	return Layout{
		Home:           clean,
		JobsDir:        filepath.Join(clean, "jobs"),
		CacheDir:       filepath.Join(clean, "cache"),
		CacheReposDir:  filepath.Join(clean, "cache", "repos"),
		RunDir:         filepath.Join(clean, "run"),
		ExecDir:        filepath.Join(clean, "run", "exec"),
		BundlesDir:     filepath.Join(clean, "run", "bundles"),
		LogsDir:        filepath.Join(clean, "run", "logs"),
		HealthFile:     filepath.Join(clean, "run", "health.json"),
		CertsDir:       filepath.Join(clean, "certs"),
		ClientCertPath: filepath.Join(clean, "certs", "client.crt"),
		ClientKeyPath:  filepath.Join(clean, "certs", "client.key"),
		CACertPath:     filepath.Join(clean, "certs", "ca.crt"),
		HubPinPath:     filepath.Join(clean, "certs", "hub.pin"),
		ConfigPath:     filepath.Join(clean, "node.yaml"),
	}
}

// EnsureLayout creates the node directory hierarchy with strict permissions (`certs/` 0700)
// and disables Spotlight indexing on macOS (Dev Plan §20.10 step 5).
func EnsureLayout(l Layout) error {
	dirs := []struct {
		path string
		mode os.FileMode
	}{
		{l.Home, 0o750},
		{l.JobsDir, 0o750},
		{l.CacheDir, 0o750},
		{l.CacheReposDir, 0o750},
		{l.RunDir, 0o750},
		{l.ExecDir, 0o750},
		{l.BundlesDir, 0o750},
		{l.LogsDir, 0o750},
		{l.CertsDir, 0o700},
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d.path, d.mode); err != nil {
			return fmt.Errorf("node: create directory %q: %w", d.path, err)
		}
		if d.mode == 0o700 {
			_ = os.Chmod(d.path, 0o700)
		}
	}
	if runtime.GOOS == "darwin" {
		marker := filepath.Join(l.Home, ".metadata_never_index")
		if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
			_ = os.WriteFile(marker, nil, 0o644)
		}
	}
	return nil
}

// Config is persisted in `<home>/node.yaml` (mode 0600). It stores only non-secret node
// configuration and certificate metadata — never private keys or enrollment tokens.
type Config struct {
	NodeID            string   `yaml:"node_id"`
	Name              string   `yaml:"name"`
	HubURL            string   `yaml:"hub_url"`
	HubPin            string   `yaml:"hub_pin"`
	OS                string   `yaml:"os"`
	Arch              string   `yaml:"arch"`
	CertSHA256        string   `yaml:"cert_sha256,omitempty"`
	CertNotAfter      int64    `yaml:"cert_not_after,omitempty"`
	HeartbeatS        int32    `yaml:"heartbeat_s,omitempty"`
	TrustedSigning    bool     `yaml:"trusted_signing"`
	SignerBinary      string   `yaml:"signer_binary,omitempty"`
	CacheCapBytes     int64    `yaml:"cache_cap_bytes,omitempty"`
	DiskGuardPct      float64  `yaml:"disk_guard_pct,omitempty"`
	RunWhenUserActive *bool    `yaml:"run_when_user_active,omitempty"`
	Labels            []string `yaml:"labels,omitempty"`
	ExtraCapabilities []string `yaml:"extra_capabilities,omitempty"`
}

// EffectiveCacheCapBytes returns the configured cache cap or DefaultCacheCapBytes (30 GiB).
func (c *Config) EffectiveCacheCapBytes() int64 {
	if c == nil || c.CacheCapBytes <= 0 {
		return DefaultCacheCapBytes
	}
	return c.CacheCapBytes
}

// EffectiveDiskGuardPct returns the configured disk guard percentage or DefaultDiskGuardPct (85%).
func (c *Config) EffectiveDiskGuardPct() float64 {
	if c == nil || c.DiskGuardPct <= 0 {
		return DefaultDiskGuardPct
	}
	return c.DiskGuardPct
}

// EffectiveRunWhenUserActive returns whether jobs may run while a local user is active (default true).
func (c *Config) EffectiveRunWhenUserActive() bool {
	if c == nil || c.RunWhenUserActive == nil {
		return true
	}
	return *c.RunWhenUserActive
}

// SigningAllowed reports whether this node is locally permitted to accept signing jobs (R9).
// Requires BOTH explicit `trusted_signing: true` AND an existing executable `signer_binary`.
func (c *Config) SigningAllowed() bool {
	if c == nil || !c.TrustedSigning {
		return false
	}
	bin := strings.TrimSpace(c.SignerBinary)
	if bin == "" {
		return false
	}
	info, err := os.Stat(bin)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
		return false
	}
	return true
}

// LoadConfig reads `<home>/node.yaml`. Returns ErrNotEnrolled when the file does not exist.
func LoadConfig(l Layout) (*Config, error) {
	raw, err := os.ReadFile(l.ConfigPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotEnrolled
		}
		return nil, fmt.Errorf("node: read config %q: %w", l.ConfigPath, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("node: parse config %q: %w", l.ConfigPath, err)
	}
	if strings.TrimSpace(cfg.NodeID) == "" || strings.TrimSpace(cfg.HubURL) == "" {
		return nil, fmt.Errorf("node: config %q is missing node_id or hub_url", l.ConfigPath)
	}
	if cfg.CacheCapBytes <= 0 {
		cfg.CacheCapBytes = DefaultCacheCapBytes
	}
	if cfg.DiskGuardPct <= 0 {
		cfg.DiskGuardPct = DefaultDiskGuardPct
	}
	return &cfg, nil
}

// SaveConfig atomically writes `<home>/node.yaml` with mode 0600.
func SaveConfig(l Layout, cfg *Config) error {
	if cfg == nil {
		return errors.New("node: nil config")
	}
	if err := EnsureLayout(l); err != nil {
		return err
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("node: marshal config: %w", err)
	}
	return atomicWriteFile(l.ConfigPath, raw, 0o600)
}

// SaveCredentials persists mTLS client cert, private key, hub CA cert, and hub pin into `<home>/certs/`
// with strict 0700 directory and 0600 file modes. Never logs secret material.
func SaveCredentials(l Layout, creds *nodes.EnrolledCredentials) error {
	if creds == nil {
		return errors.New("node: nil credentials")
	}
	if len(creds.CertPEM) == 0 || len(creds.KeyPEM) == 0 {
		return errors.New("node: credentials missing client certificate or key")
	}
	if err := EnsureLayout(l); err != nil {
		return err
	}
	if err := atomicWriteFile(l.ClientKeyPath, creds.KeyPEM, 0o600); err != nil {
		return fmt.Errorf("node: save client key: %w", err)
	}
	if err := atomicWriteFile(l.ClientCertPath, creds.CertPEM, 0o600); err != nil {
		return fmt.Errorf("node: save client cert: %w", err)
	}
	if len(creds.CACertPEM) > 0 {
		if err := atomicWriteFile(l.CACertPath, creds.CACertPEM, 0o600); err != nil {
			return fmt.Errorf("node: save CA cert: %w", err)
		}
	}
	if strings.TrimSpace(creds.HubPin) != "" {
		if err := atomicWriteFile(l.HubPinPath, []byte(strings.TrimSpace(creds.HubPin)+"\n"), 0o600); err != nil {
			return fmt.Errorf("node: save hub pin: %w", err)
		}
	}
	return nil
}

// LoadCredentials loads the node's mTLS keypair, CA certificate, and hub pin from `<home>/certs/`.
func LoadCredentials(l Layout, cfg *Config) (*nodes.EnrolledCredentials, error) {
	certPEM, err := os.ReadFile(l.ClientCertPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotEnrolled
		}
		return nil, fmt.Errorf("node: read client cert: %w", err)
	}
	keyPEM, err := os.ReadFile(l.ClientKeyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotEnrolled
		}
		return nil, fmt.Errorf("node: read client key: %w", err)
	}
	caPEM, _ := os.ReadFile(l.CACertPath)

	hubPin := ""
	if cfg != nil {
		hubPin = strings.TrimSpace(cfg.HubPin)
	}
	if pinBytes, perr := os.ReadFile(l.HubPinPath); perr == nil && strings.TrimSpace(string(pinBytes)) != "" {
		hubPin = strings.TrimSpace(string(pinBytes))
	}
	if hubPin == "" {
		return nil, errors.New("node: missing hub certificate pin")
	}

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("node: parse client mTLS keypair: %w", err)
	}

	certSHA, notAfter, cn, err := inspectCertPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("node: inspect client certificate: %w", err)
	}

	nodeID := cn
	hbS := int32(DefaultHeartbeatInterval / time.Second)
	if cfg != nil {
		if strings.TrimSpace(cfg.NodeID) != "" {
			nodeID = strings.TrimSpace(cfg.NodeID)
		}
		if cfg.HeartbeatS > 0 {
			hbS = cfg.HeartbeatS
		}
	}

	return &nodes.EnrolledCredentials{
		NodeID:       nodeID,
		ClientCert:   tlsCert,
		CertPEM:      certPEM,
		KeyPEM:       keyPEM,
		CACertPEM:    caPEM,
		CertSHA256:   certSHA,
		CertNotAfter: notAfter,
		HeartbeatS:   hbS,
		HubPin:       hubPin,
	}, nil
}

// EnrollOptions configures one-time node enrollment against hub `POST /node/v1/register`.
type EnrollOptions struct {
	HomeDir        string
	HubURL         string
	HubPin         string
	Token          string
	Name           string
	OS             string
	Version        string
	TrustedSigning bool
	SignerBinary   string
	CacheCapBytes  int64
	DiskGuardPct   float64
	Labels         []string
	Prober         Prober
	Now            func() time.Time
}

// EnrollResult summarizes a completed enrollment (contains no secret key or token material).
type EnrollResult struct {
	NodeID       string   `json:"node_id"`
	Name         string   `json:"name"`
	HubURL       string   `json:"hub_url"`
	HubPin       string   `json:"hub_pin"`
	CertSHA256   string   `json:"cert_sha256"`
	CertNotAfter int64    `json:"cert_not_after"`
	HomeDir      string   `json:"home_dir"`
	Capabilities []string `json:"capabilities"`
}

// Enroll generates an ECDSA P-256 keypair + CSR, authenticates to the hub over pinned TLS 1.3
// using the one-time token, and persists mTLS credentials + `node.yaml` with mode 0600/0700.
func Enroll(ctx context.Context, opts EnrollOptions) (*EnrollResult, error) {
	homeDir, err := ResolveHomeDir(opts.HomeDir)
	if err != nil {
		return nil, err
	}
	httpBase, _, err := NormalizeHubURL(opts.HubURL)
	if err != nil {
		return nil, err
	}
	pin := strings.TrimSpace(opts.HubPin)
	if pin == "" {
		return nil, errors.New("node: --pin / --ca-sha256 is required")
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, errors.New("node: --token is required")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	layout := LayoutFor(homeDir)
	if err := EnsureLayout(layout); err != nil {
		return nil, err
	}

	prober := opts.Prober
	if prober == nil {
		prober = NewSystemProber()
	}
	probeRes, err := prober.Probe(ctx, layout.Home)
	if err != nil {
		// Fall back to minimal OS/arch probe if optional host commands fail.
		probeRes = ProbeResult{
			OS:           canonicalNodeOS(runtime.GOOS),
			Arch:         runtime.GOARCH,
			Capabilities: []string{"os:" + canonicalNodeOS(runtime.GOOS), "arch:" + runtime.GOARCH},
		}
	}

	nodeOS := strings.ToLower(strings.TrimSpace(opts.OS))
	if nodeOS == "" {
		nodeOS = probeRes.OS
	}
	if nodeOS == "" {
		nodeOS = canonicalNodeOS(runtime.GOOS)
	}
	nodeArch := probeRes.Arch
	if nodeArch == "" {
		nodeArch = runtime.GOARCH
	}

	nodeName := strings.TrimSpace(opts.Name)
	if nodeName == "" {
		if hn, herr := os.Hostname(); herr == nil && strings.TrimSpace(hn) != "" {
			nodeName = strings.TrimSpace(hn)
		} else {
			nodeName = "guild-node"
		}
	}
	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = "0.2.0"
	}

	caps := nodes.SanitizeCapabilities(probeRes.Capabilities)
	creds, err := nodes.EnrollNode(ctx, httpBase, pin, nodes.RegisterRequest{
		Token:        token,
		Name:         nodeName,
		OS:           nodeOS,
		Arch:         nodeArch,
		Version:      ver,
		Capabilities: caps,
	}, nowFn)
	if err != nil {
		return nil, fmt.Errorf("node: enroll with hub: %w", err)
	}
	defer secrets.ZeroBytes(creds.KeyPEM)

	if err := SaveCredentials(layout, creds); err != nil {
		return nil, err
	}

	capBytes := opts.CacheCapBytes
	if capBytes <= 0 {
		capBytes = DefaultCacheCapBytes
	}
	diskPct := opts.DiskGuardPct
	if diskPct <= 0 {
		diskPct = DefaultDiskGuardPct
	}
	runActive := true
	cfg := &Config{
		NodeID:            creds.NodeID,
		Name:              nodeName,
		HubURL:            httpBase,
		HubPin:            pin,
		OS:                nodeOS,
		Arch:              nodeArch,
		CertSHA256:        creds.CertSHA256,
		CertNotAfter:      creds.CertNotAfter,
		HeartbeatS:        creds.HeartbeatS,
		TrustedSigning:    opts.TrustedSigning,
		SignerBinary:      strings.TrimSpace(opts.SignerBinary),
		CacheCapBytes:     capBytes,
		DiskGuardPct:      diskPct,
		RunWhenUserActive: &runActive,
		Labels:            append([]string(nil), opts.Labels...),
	}
	if err := SaveConfig(layout, cfg); err != nil {
		return nil, err
	}

	return &EnrollResult{
		NodeID:       creds.NodeID,
		Name:         nodeName,
		HubURL:       httpBase,
		HubPin:       pin,
		CertSHA256:   creds.CertSHA256,
		CertNotAfter: creds.CertNotAfter,
		HomeDir:      layout.Home,
		Capabilities: caps,
	}, nil
}

// NormalizeHubURL normalizes a hub URL (`https://host:8483`, `host:8483`, or `wss://host:8483/...`)
// into canonical HTTPS base URL and WSS node channel URL. Insecure plaintext HTTP/WS is rejected.
func NormalizeHubURL(raw string) (httpBase string, wsURL string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("node: --hub URL is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", fmt.Errorf("node: invalid hub URL %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
	default:
		return "", "", fmt.Errorf("node: hub URL %q must use https:// or wss:// (TLS 1.3 required)", raw)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", "", fmt.Errorf("node: hub URL %q missing host", raw)
	}
	httpBase = "https://" + u.Host
	wsURL = "wss://" + u.Host + nodes.PathWS
	return httpBase, wsURL, nil
}

// NewNodeDeleter creates a guarded *cleanup.Deleter rooted at homeDir so all directory tree
// deletions stay inside `<home>` without ever calling os.RemoveAll directly.
func NewNodeDeleter(homeDir string, logger *slog.Logger) (*cleanup.Deleter, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if err := os.MkdirAll(homeDir, 0o750); err != nil {
		return nil, fmt.Errorf("node: ensure home dir: %w", err)
	}
	return cleanup.NewDeleter(cleanup.DeleterOptions{
		HubRoot: homeDir,
		Logger:  logger,
	})
}

func inspectCertPEM(certPEM []byte) (shaHex string, notAfterMs int64, cn string, err error) {
	blk, _ := pem.Decode(certPEM)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return "", 0, "", errors.New("invalid certificate PEM")
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return "", 0, "", err
	}
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:]), cert.NotAfter.UTC().UnixMilli(), strings.TrimSpace(cert.Subject.CommonName), nil
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanupTmp = false
	_ = os.Chmod(path, mode)
	return nil
}

func zeroAndRemoveFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= 1<<20 {
		if f, ferr := os.OpenFile(path, os.O_WRONLY, 0); ferr == nil {
			zeros := make([]byte, info.Size())
			_, _ = f.WriteAt(zeros, 0)
			_ = f.Sync()
			_ = f.Close()
		}
	}
	return os.Remove(path)
}

func canonicalNodeOS(goos string) string {
	switch strings.ToLower(strings.TrimSpace(goos)) {
	case "darwin", "macos":
		return nodes.OSMacOS
	case "windows":
		return nodes.OSWindows
	default:
		return nodes.OSLinux
	}
}

func sanitizePathID(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return fallback
	}
	return out
}
