package targets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// Kind identifies an off-site backup target driver (R41, migration 0003_v6.sql backup_target.kind).
type Kind string

const (
	KindExternalDisk Kind = "external_disk"
	KindNAS          Kind = "nas"
	KindS3           Kind = "s3"
	KindGit          Kind = "git"
)

// Valid reports whether k is a supported backup target kind.
func (k Kind) Valid() bool {
	switch k {
	case KindExternalDisk, KindNAS, KindS3, KindGit:
		return true
	default:
		return false
	}
}

// GitAuthKind identifies how a Git target authenticates (R40, R41).
type GitAuthKind string

const (
	GitAuthSSHDeployKey GitAuthKind = "ssh_deploy_key"
	GitAuthHTTPSToken   GitAuthKind = "https_token"
)

// Canonical check statuses for TestConnection results (Master Plan C22).
type CheckStatus string

const (
	CheckPass    CheckStatus = "pass"
	CheckFail    CheckStatus = "fail"
	CheckWarn    CheckStatus = "warn"
	CheckSkipped CheckStatus = "skipped"
)

// DefaultProbeBytes is the default 1 MiB probe file size for TestConnection (Master Plan C22).
const DefaultProbeBytes = 1 << 20

// DefaultGitMaxSetBytes is the 200 MiB size cap for Git backup targets (Dev Plan §3.4).
const DefaultGitMaxSetBytes = 200 << 20

// DefaultGitChunkBytes is the 50 MiB split threshold for Git backup targets (Master Plan C22).
const DefaultGitChunkBytes = 50 << 20

// Sentinel errors returned by target drivers.
var (
	ErrInvalidConfig  = errors.New("url_invalid")
	ErrSecretRequired = errors.New("secret_required")
	ErrVolumeMismatch = errors.New("targets: mounted volume UUID does not match configured target")
	ErrUnreachable    = errors.New("targets: target unreachable")
	ErrAuthFailed     = errors.New("targets: authentication failed")
	ErrNotFound       = errors.New("targets: object not found")
	ErrSetTooLarge    = errors.New("targets: set exceeds maximum size for git target")
	ErrUnknownKind    = errors.New("targets: unknown target kind")
)

// ExternalDiskConfig holds non-secret settings for an external_disk target (Master Plan C22).
type ExternalDiskConfig struct {
	MountPath  string `json:"mount_path"`
	VolumeUUID string `json:"volume_uuid,omitempty"`
}

// NASConfig holds non-secret settings for a nas target (SMB or NFS; Master Plan C22).
type NASConfig struct {
	Protocol string `json:"protocol"`           // "smb" or "nfs"
	Path     string `json:"path"`               // smb://host/share/folder or host:/export/folder
	Username string `json:"username,omitempty"` // SMB username (password lives in secrets store)
}

// S3Config holds non-secret settings for an S3-compatible target (Master Plan C22).
type S3Config struct {
	Endpoint    string `json:"endpoint"`
	Bucket      string `json:"bucket"`
	Prefix      string `json:"prefix,omitempty"`
	Region      string `json:"region,omitempty"`
	AccessKeyID string `json:"access_key_id"`
	PathStyle   bool   `json:"path_style,omitempty"`
}

// GitConfig holds non-secret settings for a git backup target (Master Plan C22).
type GitConfig struct {
	URL          string      `json:"url"`
	AuthKind     GitAuthKind `json:"auth_kind,omitempty"`
	SSHPublicKey string      `json:"ssh_public_key,omitempty"`
	HostKeyPin   string      `json:"host_key_pin,omitempty"`
	MaxSetBytes  int64       `json:"max_set_bytes,omitempty"`
}

// TargetSpec describes one configured off-site target without any secret values.
type TargetSpec struct {
	ID           string
	Name         string
	Kind         Kind
	HubID        string
	ConfigJSON   string
	ExternalDisk *ExternalDiskConfig
	NAS          *NASConfig
	S3           *S3Config
	Git          *GitConfig
}

// Credentials carries decrypted write-only secrets for a target call.
// Secret values are wrapped in secrets.Secret so they can never leak through fmt, JSON, or slog.
type Credentials struct {
	// Value holds the target's primary secret (S3 secret access key, SMB password,
	// Git HTTPS token, or Git SSH private key PEM/OpenSSH).
	Value secrets.Secret
}

// Zero overwrites secret bytes in memory.
func (c *Credentials) Zero() {
	if c == nil {
		return
	}
	c.Value.Zero()
}

// Scrub replaces any stored secret material in text with "[redacted]".
func (c Credentials) Scrub(text string) string {
	return secrets.ScrubString(text, c.Value)
}

// ProbeOptions controls TestConnection behavior.
type ProbeOptions struct {
	// ProbeBytes overrides the default 1 MiB probe file size when > 0.
	ProbeBytes int
	// MinFreeBytes sets the free-space warning threshold (e.g. 2 * newest nightly set).
	MinFreeBytes uint64
}

// CheckResult is one ordered check in a TestConnection result (Master Plan C22).
type CheckResult struct {
	Check      string      `json:"check"`
	Status     CheckStatus `json:"status"`
	DurationMs int64       `json:"duration_ms"`
	Message    string      `json:"message,omitempty"`
	Detail     string      `json:"detail,omitempty"`
}

// TestResult aggregates all checks from one connectivity, backup, or restore test.
type TestResult struct {
	OK        bool          `json:"ok"`
	CheckedAt int64         `json:"checked_at"`
	Checks    []CheckResult `json:"checks"`
	Summary   string        `json:"summary,omitempty"`
}

// ObjectInfo describes one object stored on a backup target.
type ObjectInfo struct {
	Key        string `json:"key"`
	Size       int64  `json:"size"`
	ModifiedAt int64  `json:"modified_at,omitempty"` // ms UTC when available
}

// DirRemover deletes a scratch directory tree. In production this is backed by cleanup.Deleter.Delete.
type DirRemover func(ctx context.Context, path string) error

// Driver implements off-site backup storage and connectivity tests for one target Kind.
type Driver interface {
	Kind() Kind
	TestConnection(ctx context.Context, spec TargetSpec, creds Credentials, opts ProbeOptions) TestResult
	PutObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, r io.Reader, size int64) error
	GetObject(ctx context.Context, spec TargetSpec, creds Credentials, key string, w io.Writer) error
	ListObjects(ctx context.Context, spec TargetSpec, creds Credentials, prefix string) ([]ObjectInfo, error)
	DeleteObject(ctx context.Context, spec TargetSpec, creds Credentials, key string) error
}

// Registry maps each target Kind to its concrete Driver.
type Registry struct {
	mu      sync.RWMutex
	drivers map[Kind]Driver
}

// NewRegistry builds an empty driver Registry.
func NewRegistry() *Registry {
	return &Registry{drivers: make(map[Kind]Driver)}
}

// DefaultRegistry returns a Registry populated with all four v6 target drivers
// (external_disk, nas, s3, git).
func DefaultRegistry(opts DefaultRegistryOptions) *Registry {
	r := NewRegistry()
	r.Register(NewExternalDiskDriver(opts.ExternalDisk))
	r.Register(NewNASDriver(opts.NAS))
	r.Register(NewS3Driver(opts.S3))
	r.Register(NewGitDriver(opts.Git))
	return r
}

// DefaultRegistryOptions configures the built-in target drivers.
type DefaultRegistryOptions struct {
	ExternalDisk ExternalDiskOptions
	NAS          NASOptions
	S3           S3Options
	Git          GitOptions
}

// Register binds d for d.Kind().
func (r *Registry) Register(d Driver) {
	if d == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers[d.Kind()] = d
}

// Lookup returns the registered Driver for kind.
func (r *Registry) Lookup(kind Kind) (Driver, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[kind]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownKind, kind)
	}
	return d, nil
}

// ParseConfig decodes spec.ConfigJSON into the typed config struct matching spec.Kind if not already set.
func ParseConfig(spec *TargetSpec) error {
	if spec == nil {
		return fmt.Errorf("%w: nil target spec", ErrInvalidConfig)
	}
	if !spec.Kind.Valid() {
		return fmt.Errorf("%w: unknown kind %q", ErrUnknownKind, spec.Kind)
	}
	switch spec.Kind {
	case KindExternalDisk:
		if spec.ExternalDisk == nil {
			var cfg ExternalDiskConfig
			if err := json.Unmarshal([]byte(spec.ConfigJSON), &cfg); err != nil {
				return fmt.Errorf("%w: decode external_disk config: %v", ErrInvalidConfig, err)
			}
			spec.ExternalDisk = &cfg
		}
		return ValidateExternalDiskConfig(*spec.ExternalDisk)
	case KindNAS:
		if spec.NAS == nil {
			var cfg NASConfig
			if err := json.Unmarshal([]byte(spec.ConfigJSON), &cfg); err != nil {
				return fmt.Errorf("%w: decode nas config: %v", ErrInvalidConfig, err)
			}
			spec.NAS = &cfg
		}
		return ValidateNASConfig(*spec.NAS)
	case KindS3:
		if spec.S3 == nil {
			var cfg S3Config
			if err := json.Unmarshal([]byte(spec.ConfigJSON), &cfg); err != nil {
				return fmt.Errorf("%w: decode s3 config: %v", ErrInvalidConfig, err)
			}
			spec.S3 = &cfg
		}
		return ValidateS3Config(*spec.S3)
	case KindGit:
		if spec.Git == nil {
			var cfg GitConfig
			if err := json.Unmarshal([]byte(spec.ConfigJSON), &cfg); err != nil {
				return fmt.Errorf("%w: decode git config: %v", ErrInvalidConfig, err)
			}
			spec.Git = &cfg
		}
		return ValidateGitConfig(*spec.Git)
	default:
		return fmt.Errorf("%w: %q", ErrUnknownKind, spec.Kind)
	}
}

// EncodeConfig validates and JSON-encodes the typed config on spec.
func EncodeConfig(spec TargetSpec) (string, error) {
	if err := ParseConfig(&spec); err != nil {
		return "", err
	}
	var v any
	switch spec.Kind {
	case KindExternalDisk:
		v = spec.ExternalDisk
	case KindNAS:
		v = spec.NAS
	case KindS3:
		v = spec.S3
	case KindGit:
		v = spec.Git
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("targets: marshal %s config: %w", spec.Kind, err)
	}
	return string(raw), nil
}

// ValidateExternalDiskConfig validates non-secret fields for external_disk.
func ValidateExternalDiskConfig(cfg ExternalDiskConfig) error {
	mp := strings.TrimSpace(cfg.MountPath)
	if mp == "" || !filepath.IsAbs(mp) {
		return fmt.Errorf("%w: external_disk mount_path must be an absolute path", ErrInvalidConfig)
	}
	return nil
}

// ValidateNASConfig validates non-secret fields for nas.
func ValidateNASConfig(cfg NASConfig) error {
	proto := strings.ToLower(strings.TrimSpace(cfg.Protocol))
	if proto != "smb" && proto != "nfs" {
		return fmt.Errorf("%w: nas protocol must be smb or nfs", ErrInvalidConfig)
	}
	p := strings.TrimSpace(cfg.Path)
	if p == "" {
		return fmt.Errorf("%w: nas path is required", ErrInvalidConfig)
	}
	if proto == "smb" {
		u, err := url.Parse(p)
		if err != nil || (u.Scheme != "smb" && u.Scheme != "cifs") || u.Host == "" || strings.Trim(u.Path, "/") == "" {
			return fmt.Errorf("%w: smb path must look like smb://host/share[/folder]", ErrInvalidConfig)
		}
	} else {
		// NFS: host:/export/path or nfs://host/export/path
		if strings.HasPrefix(p, "nfs://") {
			u, err := url.Parse(p)
			if err != nil || u.Host == "" || strings.Trim(u.Path, "/") == "" {
				return fmt.Errorf("%w: nfs URL must include host and export path", ErrInvalidConfig)
			}
		} else {
			host, exp, ok := strings.Cut(p, ":")
			if !ok || strings.TrimSpace(host) == "" || !strings.HasPrefix(exp, "/") {
				return fmt.Errorf("%w: nfs path must look like host:/export/path", ErrInvalidConfig)
			}
		}
	}
	return nil
}

var s3BucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// ValidateS3Config validates non-secret fields for s3 (Master Plan C22).
func ValidateS3Config(cfg S3Config) error {
	ep := strings.TrimSpace(cfg.Endpoint)
	u, err := url.Parse(ep)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%w: s3 endpoint must be a valid http or https URL", ErrInvalidConfig)
	}
	if !s3BucketRe.MatchString(cfg.Bucket) || strings.Contains(cfg.Bucket, "..") {
		return fmt.Errorf("%w: invalid s3 bucket name %q", ErrInvalidConfig, cfg.Bucket)
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" {
		return fmt.Errorf("%w: s3 access_key_id is required", ErrInvalidConfig)
	}
	return nil
}

// ValidateGitConfig validates non-secret fields for git.
func ValidateGitConfig(cfg GitConfig) error {
	raw := strings.TrimSpace(cfg.URL)
	if raw == "" {
		return fmt.Errorf("%w: git url is required", ErrInvalidConfig)
	}
	// Accept https://, http:// (for local tests), ssh://, file://, scp-style git@host:path, or local absolute path (tests).
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "ssh://") || strings.HasPrefix(raw, "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("%w: invalid git url: %v", ErrInvalidConfig, err)
		}
		if u.Scheme != "file" && u.Host == "" {
			return fmt.Errorf("%w: git url must include host", ErrInvalidConfig)
		}
	} else if strings.Contains(raw, ":") && !filepath.IsAbs(raw) {
		host, repoPath, ok := strings.Cut(raw, ":")
		if !ok || strings.TrimSpace(host) == "" || strings.TrimSpace(repoPath) == "" {
			return fmt.Errorf("%w: invalid scp-style git url", ErrInvalidConfig)
		}
	} else if !filepath.IsAbs(raw) {
		return fmt.Errorf("%w: unsupported git url %q", ErrInvalidConfig, raw)
	}
	if cfg.AuthKind != "" && cfg.AuthKind != GitAuthSSHDeployKey && cfg.AuthKind != GitAuthHTTPSToken {
		return fmt.Errorf("%w: invalid git auth_kind %q", ErrInvalidConfig, cfg.AuthKind)
	}
	return nil
}

// cleanObjectKey normalizes a POSIX slash-separated object key and rejects path traversal.
func cleanObjectKey(key string) (string, error) {
	key = strings.TrimSpace(key)
	key = strings.TrimPrefix(key, "/")
	if key == "" || strings.Contains(key, `\`) {
		return "", fmt.Errorf("%w: invalid object key %q", ErrInvalidConfig, key)
	}
	parts := strings.Split(key, "/")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", fmt.Errorf("%w: invalid segment in object key %q", ErrInvalidConfig, key)
		}
		clean = append(clean, p)
	}
	return strings.Join(clean, "/"), nil
}

// hubNamespace builds the target-side namespace "guildhall/<hub_id>" (Master Plan C22).
func hubNamespace(hubID string) string {
	id := strings.TrimSpace(hubID)
	if id == "" {
		id = "default"
	}
	return "guildhall/" + id
}

func safeProbeBytes(opts ProbeOptions) int {
	if opts.ProbeBytes > 0 {
		return opts.ProbeBytes
	}
	return DefaultProbeBytes
}
