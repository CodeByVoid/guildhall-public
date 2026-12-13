package release

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/mcp"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
)

var (
	defaultProtectedBranches = []string{"main", "release/*"}
	defaultReleaseTags       = []string{"v*"}
	reSemverReleaseTag       = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)
)

// RefPolicy defines the protected branch and release tag glob patterns for signing/release jobs
// (Master Plan Part 22.8 check 2, Dev Plan §21.11.1 `guild.yaml`).
type RefPolicy struct {
	ProtectedBranches []string
	ReleaseTags       []string
}

// DefaultRefPolicy returns the canonical Guild Hall protected-branch and release-tag policy.
func DefaultRefPolicy() RefPolicy {
	return RefPolicy{
		ProtectedBranches: append([]string(nil), defaultProtectedBranches...),
		ReleaseTags:       append([]string(nil), defaultReleaseTags...),
	}
}

// RefPolicyFromGuildYAML extracts signing ref globs from guild.yaml, falling back to defaults
// when omitted.
func RefPolicyFromGuildYAML(cfg *devinfo.GuildYAML) RefPolicy {
	pol := DefaultRefPolicy()
	if cfg != nil && cfg.Signing != nil {
		if len(cfg.Signing.ProtectedBranches) > 0 {
			pol.ProtectedBranches = append([]string(nil), cfg.Signing.ProtectedBranches...)
		}
		if len(cfg.Signing.ReleaseTags) > 0 {
			pol.ReleaseTags = append([]string(nil), cfg.Signing.ReleaseTags...)
		}
	}
	return pol
}

// LoadGuildYAML reads and validates `<repoDir>/guild.yaml`.
func LoadGuildYAML(repoDir string) (*devinfo.GuildYAML, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, wrapWireError(ErrInvalidArgument, "app repository directory is required", nil)
	}
	raw, err := os.ReadFile(filepath.Join(repoDir, "guild.yaml"))
	if err != nil {
		return nil, fmt.Errorf("release: read guild.yaml in %s: %w", repoDir, err)
	}
	var cfg devinfo.GuildYAML
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("release: parse guild.yaml in %s: %w", repoDir, err)
	}
	return &cfg, nil
}

// IsAllowedRef reports whether ref matches a protected branch or release tag allowed for release,
// upload, or signing jobs (Master Plan Part 22.8, WP-121 step 1).
//
// Thread branches (`gh/...`), feature branches (`feat/...`, `fix/...`), and empty refs are always
// refused. Full git ref prefixes (`refs/heads/`, `refs/tags/`) are normalized before matching.
func (p RefPolicy) IsAllowedRef(ref string) bool {
	r := strings.TrimSpace(ref)
	if r == "" {
		return false
	}

	isExplicitTag := false
	isExplicitBranch := false
	switch {
	case strings.HasPrefix(r, "refs/tags/"):
		isExplicitTag = true
		r = strings.TrimPrefix(r, "refs/tags/")
	case strings.HasPrefix(r, "refs/heads/"):
		isExplicitBranch = true
		r = strings.TrimPrefix(r, "refs/heads/")
	}
	if r == "" || strings.HasPrefix(r, "gh/") {
		return false
	}

	branches := p.ProtectedBranches
	if len(branches) == 0 {
		branches = defaultProtectedBranches
	}
	tags := p.ReleaseTags
	if len(tags) == 0 {
		tags = defaultReleaseTags
	}

	if !isExplicitTag {
		for _, pattern := range branches {
			if matchRefGlob(pattern, r) {
				return true
			}
		}
	}
	if !isExplicitBranch {
		for _, pattern := range tags {
			if matchReleaseTag(pattern, r) {
				return true
			}
		}
	}
	return false
}

func matchReleaseTag(pattern, ref string) bool {
	pat := strings.TrimSpace(pattern)
	if pat == "" {
		return false
	}
	if !matchRefGlob(pat, ref) {
		return false
	}
	// If the pattern is the generic default "v*", enforce canonical semver vMAJOR.MINOR.PATCH
	// (Master Plan Part 22.8: release tag `v<MAJOR>.<MINOR>.<PATCH>`) so arbitrary branches like
	// "v-experiment" or "vfoo" are never treated as release tags.
	if pat == "v*" {
		return reSemverReleaseTag.MatchString(ref)
	}
	return true
}

func matchRefGlob(pattern, value string) bool {
	pat := strings.TrimSpace(pattern)
	if pat == "" || value == "" {
		return false
	}
	if strings.HasSuffix(pat, "/*") {
		prefix := strings.TrimSuffix(pat, "*")
		return strings.HasPrefix(value, prefix) && len(value) > len(prefix)
	}
	ok, err := path.Match(pat, value)
	return err == nil && ok
}

// MCPBuildSigningChecker adapts Service onto mcp.BuildSigningPolicyChecker so MCP
// `build.submit kind=release|upload` enforces the exact same WP-121 ref, account, Play toggle,
// and Windows signing provider policies (Master Plan C6, R23, R44, R45).
type MCPBuildSigningChecker struct {
	svc *Service
}

var _ mcp.BuildSigningPolicyChecker = (*MCPBuildSigningChecker)(nil)

// MCPBuildSigningChecker returns an adapter implementing mcp.BuildSigningPolicyChecker.
func (s *Service) MCPBuildSigningChecker() *MCPBuildSigningChecker {
	return &MCPBuildSigningChecker{svc: s}
}

func (c *MCPBuildSigningChecker) AppKeyForRepo(ctx context.Context, repoID, _ string) (string, error) {
	if c.svc.repoLookup == nil || strings.TrimSpace(repoID) == "" {
		return "", nil
	}
	dir, err := c.svc.repoLookup.RepoDir(ctx, repoID)
	if err != nil || strings.TrimSpace(dir) == "" {
		return "", err
	}
	cfg, err := LoadGuildYAML(dir)
	if err != nil {
		return "", nil
	}
	return strings.TrimSpace(cfg.Devinfo.App), nil
}

func (c *MCPBuildSigningChecker) IsProtectedOrReleaseRef(ctx context.Context, repoID, ref string) (bool, error) {
	pol := DefaultRefPolicy()
	if c.svc.repoLookup != nil && strings.TrimSpace(repoID) != "" {
		if dir, err := c.svc.repoLookup.RepoDir(ctx, repoID); err == nil && strings.TrimSpace(dir) != "" {
			if cfg, gerr := LoadGuildYAML(dir); gerr == nil {
				pol = RefPolicyFromGuildYAML(cfg)
			}
		}
	}
	return pol.IsAllowedRef(ref), nil
}

func (c *MCPBuildSigningChecker) DeveloperAccountConfirmed(ctx context.Context, platform string) (bool, error) {
	st, err := c.svc.devAccounts.CheckDeveloperAccount(ctx, platform, "")
	if err != nil {
		return false, err
	}
	return st.IsConfirmed(), nil
}

func (c *MCPBuildSigningChecker) PlayInternalEnabled(ctx context.Context) (bool, error) {
	return c.svc.isPlayInternalEnabled(ctx)
}

func (c *MCPBuildSigningChecker) WindowsSigningProvider(ctx context.Context) (string, error) {
	return c.svc.currentWindowsProvider(ctx)
}

// isPlayInternalEnabled reads `distribution.android.play_internal` strictly via settings.Get[bool]
// (default false per V6 Q39 / R23; NEVER queries SQLite `hub_setting` directly!).
func (s *Service) isPlayInternalEnabled(ctx context.Context) (bool, error) {
	if s.settings == nil {
		return false, nil
	}
	return settings.Get[bool](ctx, s.settings, settings.KeyAndroidPlayInternal)
}

// currentWindowsProvider reads `signing.windows.provider` strictly via settings.Get[string]
// (default "none" per V6 R45; NEVER queries SQLite `hub_setting` directly!).
func (s *Service) currentWindowsProvider(ctx context.Context) (string, error) {
	if s.settings == nil {
		return signer.WindowsProviderNone, nil
	}
	prov, err := settings.Get[string](ctx, s.settings, settings.KeyWindowsSigningProvider)
	if err != nil {
		return signer.WindowsProviderNone, err
	}
	norm := signer.NormalizeWindowsProvider(prov)
	if norm == "" {
		return signer.WindowsProviderNone, nil
	}
	return norm, nil
}
