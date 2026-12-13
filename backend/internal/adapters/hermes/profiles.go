package hermes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"

	connect "connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/adapters"
)

// Normative Hermes profile names (Master Plan 3.4 & Part 20 C5.1).
const (
	ProfileCoordinator        = "coordinator"
	ProfileCoder              = "coder"
	ProfileReporter           = "reporter"
	ProfileCoordinatorStaging = "coordinator-staging"
)

// Loopback defaults for Hermes configuration (Dev Plan §3.3, Master Plan C5).
const (
	DefaultHost      = "127.0.0.1"
	PortMin          = 8640
	PortMax          = 8659
	DefaultMCPURL    = "http://127.0.0.1:8481/mcp"
	DefaultProxyURL  = "http://127.0.0.1:8482"
	SessionKeyHeader = "X-Hermes-Session-Key"
	MCPTokenHeader   = "X-Guildhall-MCP-Token"
	RunIDHeader      = "X-Hermes-Run-Id"
	DefaultModelName = "default"
	DefaultEffort    = "medium"
	ReporterEffort   = "low"
)

// ValidProfiles returns the four normative Hermes profile names in canonical order.
func ValidProfiles() []string {
	return []string{
		ProfileCoordinator,
		ProfileCoder,
		ProfileReporter,
		ProfileCoordinatorStaging,
	}
}

// IsValidProfile reports whether name is one of the normative Hermes profiles.
func IsValidProfile(name string) bool {
	return slices.Contains(ValidProfiles(), name)
}

// ProfileForRole maps a SessionSpec role/profile string to a canonical Hermes profile name.
func ProfileForRole(profile, role string) (string, error) {
	candidate := strings.TrimSpace(profile)
	if candidate == "" {
		candidate = strings.TrimSpace(role)
	}
	if candidate == "" {
		return ProfileCoordinator, nil
	}
	if !IsValidProfile(candidate) {
		return "", adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("unknown Hermes profile %q", candidate), nil)
	}
	return candidate, nil
}

// ProfileRenderParams supplies non-secret template parameters for ops/hermes/profiles/<profile>/config.yaml.tmpl.
// Secret credential values must NEVER be placed in any field of ProfileRenderParams.
type ProfileRenderParams struct {
	Profile           string
	OrgID             string
	Port              int
	MaxConcurrentRuns int
	Model             string
	Effort            string
	ProviderVendor    string
	MCPURL            string
	ProxyURL          string
	HermesHome        string
	SkillsDir         string
	MemoryDir         string
}

// ProfileConfig is the strict parsed schema of a rendered .hermes-<profile>-<org>/config.yaml file.
type ProfileConfig struct {
	Version      int                 `yaml:"version"`
	Profile      string              `yaml:"profile"`
	OrgID        string              `yaml:"org_id"`
	Server       ProfileServerConfig `yaml:"server"`
	Model        ProfileModelConfig  `yaml:"model"`
	MCP          ProfileMCPConfig    `yaml:"mcp"`
	Proxy        ProfileProxyConfig  `yaml:"proxy"`
	Storage      ProfileStorage      `yaml:"storage"`
	Capabilities ProfileCapabilities `yaml:"capabilities"`
	Cron         ProfileCronConfig   `yaml:"cron"`
}

// ProfileServerConfig configures the local loopback Hermes API server.
type ProfileServerConfig struct {
	Host              string `yaml:"host"`
	Port              int    `yaml:"port"`
	SessionHeader     string `yaml:"session_header"`
	MaxConcurrentRuns int    `yaml:"max_concurrent_runs"`
}

// ProfileModelConfig configures model selection (never credentials).
type ProfileModelConfig struct {
	Name           string `yaml:"name"`
	Effort         string `yaml:"effort"`
	ProviderVendor string `yaml:"provider_vendor"`
	AuthSource     string `yaml:"auth_source"`
}

// ProfileMCPConfig configures the Guild Hall MCP endpoint and profile tool allowlist.
type ProfileMCPConfig struct {
	URL          string   `yaml:"url"`
	Auth         string   `yaml:"auth"`
	AllowedTools []string `yaml:"allowed_tools"`
}

// ProfileProxyConfig configures the local egress allowlisting proxy.
type ProfileProxyConfig struct {
	HTTPProxy  string `yaml:"http_proxy"`
	HTTPSProxy string `yaml:"https_proxy"`
}

// ProfileStorage configures per-(profile, org) directories under HERMES_HOME.
type ProfileStorage struct {
	HermesHome string `yaml:"hermes_home"`
	SkillsDir  string `yaml:"skills_dir"`
	MemoryDir  string `yaml:"memory_dir"`
}

// ProfileCapabilities restricts what a Hermes profile may execute (Master Plan 3.4 & C5.1).
type ProfileCapabilities struct {
	Terminal                 bool   `yaml:"terminal"`
	TerminalBackend          string `yaml:"terminal_backend"`
	WebSearch                bool   `yaml:"web_search"`
	KanbanOrchestrator       bool   `yaml:"kanban_orchestrator"`
	KanbanWorker             bool   `yaml:"kanban_worker"`
	FeishuWrites             bool   `yaml:"feishu_writes"`
	Staging                  bool   `yaml:"staging"`
	AllowedInExclusiveWindow bool   `yaml:"allowed_in_exclusive_window"`
}

// ProfileCronConfig ensures Hermes internal cron never delivers external side effects (Master Plan 3.4).
type ProfileCronConfig struct {
	InternalMaintenanceOnly bool `yaml:"internal_maintenance_only"`
	ExternalDelivery        bool `yaml:"external_delivery"`
}

// ProfileRenderer loads, renders, validates, and writes per-(profile, org) Hermes configs.
type ProfileRenderer struct {
	TemplatesDir string // directory containing <profile>/config.yaml.tmpl (ops/hermes/profiles)
	HomesBaseDir string // parent directory where .hermes-<profile>-<org>/ directories live
}

// HermesHomeDir returns the per-(profile, org) home directory path `<base>/.hermes-<profile>-<org>`.
func (r ProfileRenderer) HermesHomeDir(profile, orgID string) (string, error) {
	if !IsValidProfile(profile) {
		return "", adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("invalid Hermes profile %q", profile), nil)
	}
	if err := validateSegment("org_id", orgID); err != nil {
		return "", err
	}
	base := strings.TrimSpace(r.HomesBaseDir)
	if base == "" {
		return "", adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"hermes homes base dir is required", nil)
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return "", fmt.Errorf("hermes: abs homes base dir: %w", err)
	}
	return filepath.Join(absBase, fmt.Sprintf(".hermes-%s-%s", profile, orgID)), nil
}

// RenderBytes renders and strictly validates the YAML for params without touching the filesystem.
func (r ProfileRenderer) RenderBytes(params ProfileRenderParams) ([]byte, ProfileConfig, error) {
	norm, err := normalizeRenderParams(params)
	if err != nil {
		return nil, ProfileConfig{}, err
	}
	tmplPath := filepath.Join(r.TemplatesDir, norm.Profile, "config.yaml.tmpl")
	rawTmpl, err := os.ReadFile(tmplPath)
	if err != nil {
		return nil, ProfileConfig{}, fmt.Errorf("hermes: read profile template %s: %w", tmplPath, err)
	}
	funcs := template.FuncMap{
		"yaml": quoteYAMLString,
	}
	t, err := template.New(norm.Profile + "/config.yaml.tmpl").Funcs(funcs).Option("missingkey=error").Parse(string(rawTmpl))
	if err != nil {
		return nil, ProfileConfig{}, fmt.Errorf("hermes: parse profile template %s: %w", tmplPath, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, norm); err != nil {
		return nil, ProfileConfig{}, fmt.Errorf("hermes: execute profile template %s: %w", tmplPath, err)
	}
	rendered := buf.Bytes()
	cfg, err := ValidateProfileYAML(rendered, norm.Profile)
	if err != nil {
		return nil, ProfileConfig{}, err
	}
	return rendered, cfg, nil
}

// RenderToHome renders, validates, and atomically writes `.hermes-<profile>-<org>/config.yaml`
// with directory permissions 0700 and file permissions 0600. It returns the home dir, config file
// path, and parsed ProfileConfig.
func (r ProfileRenderer) RenderToHome(params ProfileRenderParams) (hermesHome, configPath string, cfg ProfileConfig, err error) {
	homeDir := strings.TrimSpace(params.HermesHome)
	if homeDir == "" {
		homeDir, err = r.HermesHomeDir(params.Profile, params.OrgID)
		if err != nil {
			return "", "", ProfileConfig{}, err
		}
	} else {
		homeDir, err = filepath.Abs(homeDir)
		if err != nil {
			return "", "", ProfileConfig{}, fmt.Errorf("hermes: abs hermes home: %w", err)
		}
	}
	params.HermesHome = homeDir
	if strings.TrimSpace(params.SkillsDir) == "" {
		params.SkillsDir = filepath.Join(homeDir, "skills")
	}
	if strings.TrimSpace(params.MemoryDir) == "" {
		params.MemoryDir = filepath.Join(homeDir, "memory")
	}

	rendered, cfg, err := r.RenderBytes(params)
	if err != nil {
		return "", "", ProfileConfig{}, err
	}

	// Create .hermes-<profile>-<org>, skills/, memory/ strictly with mode 0700.
	for _, dir := range []string{homeDir, params.SkillsDir, params.MemoryDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", ProfileConfig{}, fmt.Errorf("hermes: mkdir %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", "", ProfileConfig{}, fmt.Errorf("hermes: chmod 0700 %s: %w", dir, err)
		}
	}

	dst := filepath.Join(homeDir, "config.yaml")
	if err := writeFileAtomic0600(dst, rendered); err != nil {
		return "", "", ProfileConfig{}, fmt.Errorf("hermes: write config %s: %w", dst, err)
	}
	return homeDir, dst, cfg, nil
}

func normalizeRenderParams(p ProfileRenderParams) (ProfileRenderParams, error) {
	if !IsValidProfile(p.Profile) {
		return ProfileRenderParams{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("invalid Hermes profile %q", p.Profile), nil)
	}
	if err := validateSegment("org_id", p.OrgID); err != nil {
		return ProfileRenderParams{}, err
	}
	if p.Port < PortMin || p.Port > PortMax {
		return ProfileRenderParams{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("hermes port %d outside allowed range %d-%d", p.Port, PortMin, PortMax), nil)
	}
	if p.MaxConcurrentRuns <= 0 {
		return ProfileRenderParams{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"max_concurrent_runs must be positive", nil)
	}
	p.Model = strings.TrimSpace(p.Model)
	if p.Model == "" {
		p.Model = DefaultModelName
	}
	if hasControlChars(p.Model) {
		return ProfileRenderParams{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"model contains control characters", nil)
	}
	p.Effort = strings.ToLower(strings.TrimSpace(p.Effort))
	if p.Effort == "" {
		if p.Profile == ProfileReporter {
			p.Effort = ReporterEffort
		} else {
			p.Effort = DefaultEffort
		}
	}
	if p.Effort != "low" && p.Effort != "medium" && p.Effort != "high" {
		return ProfileRenderParams{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("invalid reasoning effort %q (want low, medium, or high)", p.Effort), nil)
	}
	p.ProviderVendor = strings.TrimSpace(p.ProviderVendor)
	if hasControlChars(p.ProviderVendor) {
		return ProfileRenderParams{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"provider_vendor contains control characters", nil)
	}
	if strings.TrimSpace(p.MCPURL) == "" {
		p.MCPURL = DefaultMCPURL
	}
	if err := validateLoopbackHTTPURL("mcp_url", p.MCPURL); err != nil {
		return ProfileRenderParams{}, err
	}
	if strings.TrimSpace(p.ProxyURL) == "" {
		p.ProxyURL = DefaultProxyURL
	}
	if err := validateLoopbackHTTPURL("proxy_url", p.ProxyURL); err != nil {
		return ProfileRenderParams{}, err
	}
	if strings.TrimSpace(p.HermesHome) == "" {
		return ProfileRenderParams{}, adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			"hermes_home is required", nil)
	}
	if strings.TrimSpace(p.SkillsDir) == "" {
		p.SkillsDir = filepath.Join(p.HermesHome, "skills")
	}
	if strings.TrimSpace(p.MemoryDir) == "" {
		p.MemoryDir = filepath.Join(p.HermesHome, "memory")
	}
	return p, nil
}

// secretPatternRe matches credential material that must NEVER appear in rendered config or plist files.
var secretPatternRe = regexp.MustCompile(`(?i)(sk-[a-z0-9_-]{12,}|gh[pousr]_[a-z0-9_]{12,}|xox[baprs]-[a-z0-9-]{10,}|-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----|Bearer\s+[A-Za-z0-9._~+/=-]{8,})`)

// forbiddenSecretKeys are YAML keys that must never appear in Hermes config files.
var forbiddenSecretKeys = map[string]struct{}{
	"api_key":       {},
	"apikey":        {},
	"secret":        {},
	"secret_key":    {},
	"password":      {},
	"private_key":   {},
	"oauth_token":   {},
	"access_token":  {},
	"refresh_token": {},
	"bearer_token":  {},
	"authorization": {},
	"token":         {},
}

// ValidateProfileYAML strictly parses YAML bytes into ProfileConfig (rejecting unknown keys,
// secret keys/patterns, non-loopback endpoints, and profile capability violations).
func ValidateProfileYAML(data []byte, expectedProfile string) (ProfileConfig, error) {
	if err := RejectSecretMaterial(data); err != nil {
		return ProfileConfig{}, err
	}

	// Walk YAML AST first to catch any forbidden secret keys at any depth.
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return ProfileConfig{}, fmt.Errorf("hermes: invalid profile YAML: %w", err)
	}
	if err := checkNoForbiddenYAMLKeys(&doc); err != nil {
		return ProfileConfig{}, err
	}

	var cfg ProfileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return ProfileConfig{}, fmt.Errorf("hermes: decode strict profile YAML: %w", err)
	}

	if cfg.Version != 1 {
		return ProfileConfig{}, fmt.Errorf("hermes: unsupported config version %d (want 1)", cfg.Version)
	}
	if !IsValidProfile(cfg.Profile) {
		return ProfileConfig{}, fmt.Errorf("hermes: invalid profile %q in config", cfg.Profile)
	}
	if expectedProfile != "" && cfg.Profile != expectedProfile {
		return ProfileConfig{}, fmt.Errorf("hermes: config profile %q does not match expected %q", cfg.Profile, expectedProfile)
	}
	if err := validateSegment("org_id", cfg.OrgID); err != nil {
		return ProfileConfig{}, err
	}
	if cfg.Server.Host != DefaultHost {
		return ProfileConfig{}, fmt.Errorf("hermes: server.host must be %q, got %q", DefaultHost, cfg.Server.Host)
	}
	if cfg.Server.Port < PortMin || cfg.Server.Port > PortMax {
		return ProfileConfig{}, fmt.Errorf("hermes: server.port %d outside %d-%d", cfg.Server.Port, PortMin, PortMax)
	}
	if cfg.Server.SessionHeader != SessionKeyHeader {
		return ProfileConfig{}, fmt.Errorf("hermes: server.session_header must be %q, got %q", SessionKeyHeader, cfg.Server.SessionHeader)
	}
	if cfg.Server.MaxConcurrentRuns <= 0 {
		return ProfileConfig{}, errors.New("hermes: server.max_concurrent_runs must be positive")
	}
	if cfg.Model.AuthSource != "env" {
		return ProfileConfig{}, fmt.Errorf("hermes: model.auth_source must be %q, got %q", "env", cfg.Model.AuthSource)
	}
	if cfg.MCP.Auth != "per_turn_bearer" {
		return ProfileConfig{}, fmt.Errorf("hermes: mcp.auth must be %q, got %q", "per_turn_bearer", cfg.MCP.Auth)
	}
	if err := validateLoopbackHTTPURL("mcp.url", cfg.MCP.URL); err != nil {
		return ProfileConfig{}, err
	}
	if err := validateLoopbackHTTPURL("proxy.http_proxy", cfg.Proxy.HTTPProxy); err != nil {
		return ProfileConfig{}, err
	}
	if err := validateLoopbackHTTPURL("proxy.https_proxy", cfg.Proxy.HTTPSProxy); err != nil {
		return ProfileConfig{}, err
	}
	if !cfg.Cron.InternalMaintenanceOnly || cfg.Cron.ExternalDelivery {
		return ProfileConfig{}, errors.New("hermes: cron must be internal_maintenance_only with external_delivery=false (Master Plan 3.4)")
	}
	if cfg.Capabilities.FeishuWrites {
		return ProfileConfig{}, errors.New("hermes: direct feishu_writes must be false (Feishu writes go through Guild Hall MCP outbox)")
	}

	// Enforce per-profile security boundaries (Master Plan 3.4 & C5.1).
	switch cfg.Profile {
	case ProfileCoordinator:
		if cfg.Capabilities.Terminal {
			return ProfileConfig{}, errors.New("hermes: coordinator profile must not enable terminal")
		}
		if cfg.Capabilities.Staging {
			return ProfileConfig{}, errors.New("hermes: coordinator profile must not set staging=true")
		}
	case ProfileCoordinatorStaging:
		if cfg.Capabilities.Terminal {
			return ProfileConfig{}, errors.New("hermes: coordinator-staging profile must not enable terminal")
		}
		if !cfg.Capabilities.Staging {
			return ProfileConfig{}, errors.New("hermes: coordinator-staging profile must set staging=true")
		}
		if cfg.Capabilities.AllowedInExclusiveWindow {
			return ProfileConfig{}, errors.New("hermes: coordinator-staging must not be allowed in exclusive window (C5.1)")
		}
	case ProfileCoder:
		if !cfg.Capabilities.Terminal || cfg.Capabilities.TerminalBackend != "local" {
			return ProfileConfig{}, errors.New("hermes: coder profile must use local terminal backend (no containers, §0.2 item 4)")
		}
	case ProfileReporter:
		if cfg.Capabilities.Terminal {
			return ProfileConfig{}, errors.New("hermes: reporter profile must not enable terminal")
		}
		if cfg.Capabilities.WebSearch {
			return ProfileConfig{}, errors.New("hermes: reporter profile must not enable web_search")
		}
		if cfg.Capabilities.AllowedInExclusiveWindow {
			return ProfileConfig{}, errors.New("hermes: reporter profile must not be allowed in exclusive window")
		}
		for _, tool := range cfg.MCP.AllowedTools {
			if strings.HasPrefix(tool, "feishu.") || strings.HasPrefix(tool, "git.") || strings.HasPrefix(tool, "build.") {
				return ProfileConfig{}, fmt.Errorf("hermes: reporter profile must not allow tool %q", tool)
			}
		}
	}

	return cfg, nil
}

// RejectSecretMaterial scans rendered file bytes for credential patterns that must never be written to disk.
func RejectSecretMaterial(data []byte) error {
	if secretPatternRe.Match(data) {
		return errors.New("hermes: secret credential pattern detected in rendered config/plist")
	}
	return nil
}

func checkNoForbiddenYAMLKeys(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := strings.ToLower(strings.TrimSpace(node.Content[i].Value))
			if _, forbidden := forbiddenSecretKeys[k]; forbidden {
				return fmt.Errorf("hermes: forbidden secret key %q in config YAML", node.Content[i].Value)
			}
			if err := checkNoForbiddenYAMLKeys(node.Content[i+1]); err != nil {
				return err
			}
		}
		return nil
	}
	for _, child := range node.Content {
		if err := checkNoForbiddenYAMLKeys(child); err != nil {
			return err
		}
	}
	return nil
}

func validateSegment(field, val string) error {
	if val == "" || len(val) > 128 || val == "." || val == ".." {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("%s is invalid", field), nil)
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_'
		if !ok {
			return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
				fmt.Sprintf("%s contains disallowed character", field), nil)
		}
	}
	return nil
}

func validateLoopbackHTTPURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() != DefaultHost || u.Port() == "" {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("%s must be a loopback http://127.0.0.1:<port> URL", field), err)
	}
	if u.User != nil {
		return adapters.NewError(adapters.ErrInvalidArgument, connect.CodeInvalidArgument, "",
			fmt.Sprintf("%s must not contain embedded userinfo/credentials", field), nil)
	}
	return nil
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// quoteYAMLString safely encodes a Go string as a double-quoted JSON/YAML scalar.
func quoteYAMLString(s string) (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func writeFileAtomic0600(dst string, data []byte) error {
	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".tmp-hermes-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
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
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return err
	}
	ok = true
	return nil
}
