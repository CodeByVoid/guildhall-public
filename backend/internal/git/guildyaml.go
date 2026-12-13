package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// GuildYAMLFile is the canonical repository-root filename (R25, Dev Plan §21.11.1).
const GuildYAMLFile = "guild.yaml"

var (
	// Dev Plan §21.5 app.schema.json key pattern.
	appKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

	validJobKinds = map[string]struct{}{
		"compile":             {},
		"test":                {},
		"ui-test":             {},
		"package":             {},
		"package-preview":     {},
		"windows":             {},
		"maintenance":         {},
		"release":             {},
		"upload":              {},
		"signing_maintenance": {},
		"devinfo-verify":      {},
	}

	validResourceClasses = map[string]struct{}{
		"light":    {},
		"standard": {},
		"heavy":    {},
	}

	validAndroidArtifacts = map[string]struct{}{
		"bundle": {},
		"apk":    {},
		"both":   {},
	}

	validWindowsPackages = map[string]struct{}{
		"msix": {},
		"exe":  {},
		"zip":  {},
	}
)

// GuildConfig represents a parsed and validated repository-root `guild.yaml`
// (Dev Plan §21.11.1, Master Plan Part 20.0 R25, Part 20 C10).
// When `guild.yaml` is absent, ReadGuildYAML returns a default config with Present == false.
type GuildConfig struct {
	Present bool          `yaml:"-"`
	Schema  int           `yaml:"schema"`
	Devinfo DevinfoConfig `yaml:"devinfo"`
	Build   BuildConfig   `yaml:"build"`
	Signing SigningConfig `yaml:"signing"`
	Release ReleaseConfig `yaml:"release"`
}

// DevinfoConfig identifies the application in `guild-devinfo/registry/apps/`.
type DevinfoConfig struct {
	App string `yaml:"app"`
}

// BuildConfig holds per-repository resource-class overrides, heavy-build flags/targets,
// and build-node pins (R25, Dev Plan §19.6–§19.7, §21.11.1, Master Plan C12).
type BuildConfig struct {
	Classes         map[string]string `yaml:"classes"`
	HeavyCleanBuild bool              `yaml:"heavy_clean_build"`
	// Heavy holds targets explicitly marked heavy (Master Plan C12: `build.heavy: [target]`),
	// or may be set as a boolean shorthand for heavy_clean_build (R25).
	Heavy []string          `yaml:"-"`
	Pin   map[string]string `yaml:"pin"`
}

// SigningConfig holds protected branch/release tag globs and per-platform signing targets.
type SigningConfig struct {
	ProtectedBranches []string              `yaml:"protected_branches"`
	ReleaseTags       []string              `yaml:"release_tags"`
	IOS               *AppleSigningConfig   `yaml:"ios"`
	MacOS             *AppleSigningConfig   `yaml:"macos"`
	TVOS              *AppleSigningConfig   `yaml:"tvos"`
	Android           *AndroidSigningConfig `yaml:"android"`
	Windows           *WindowsSigningConfig `yaml:"windows"`
}

// AppleSigningConfig describes an Apple signing target (iOS, macOS, or tvOS).
type AppleSigningConfig struct {
	Workspace     string `yaml:"workspace"`
	Project       string `yaml:"project"`
	Scheme        string `yaml:"scheme"`
	Configuration string `yaml:"configuration"`
	Notarize      bool   `yaml:"notarize"`
}

// AndroidSigningConfig describes an Android signing target (Dev Plan §21.11.1 [V6]).
type AndroidSigningConfig struct {
	ProjectDir string `yaml:"project_dir"`
	Module     string `yaml:"module"`
	Artifact   string `yaml:"artifact"` // bundle | apk | both (default: both)
}

// WindowsSigningConfig describes a Windows packaging/signing target.
type WindowsSigningConfig struct {
	Project string `yaml:"project"`
	Package string `yaml:"package"` // msix | exe | zip
}

// ReleaseConfig holds release checklist settings.
type ReleaseConfig struct {
	Checklist string `yaml:"checklist"`
}

// rawGuildYAML is the strict YAML decoding target with KnownFields(true).
type rawGuildYAML struct {
	Schema  *int            `yaml:"schema"`
	Devinfo *DevinfoConfig  `yaml:"devinfo"`
	Build   *rawBuildConfig `yaml:"build"`
	Signing *rawSigningYAML `yaml:"signing"`
	Release *ReleaseConfig  `yaml:"release"`
}

type rawBuildConfig struct {
	Classes         map[string]string `yaml:"classes"`
	HeavyCleanBuild *bool             `yaml:"heavy_clean_build"`
	Heavy           yaml.Node         `yaml:"heavy"`
	Pin             map[string]string `yaml:"pin"`
}

type rawSigningYAML struct {
	ProtectedBranches stringOrSlice         `yaml:"protected_branches"`
	ReleaseTags       stringOrSlice         `yaml:"release_tags"`
	IOS               *AppleSigningConfig   `yaml:"ios"`
	MacOS             *AppleSigningConfig   `yaml:"macos"`
	TVOS              *AppleSigningConfig   `yaml:"tvos"`
	Android           *AndroidSigningConfig `yaml:"android"`
	Windows           *WindowsSigningConfig `yaml:"windows"`
}

// stringOrSlice accepts either a YAML list of strings (`["v*"]`) or a single string (`"v*"`, C10).
type stringOrSlice []string

func (s *stringOrSlice) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		var single string
		if err := value.Decode(&single); err != nil {
			return err
		}
		*s = []string{single}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := value.Decode(&list); err != nil {
			return err
		}
		*s = list
		return nil
	default:
		return fmt.Errorf("expected string or sequence of strings")
	}
}

// DefaultGuildConfig returns clean defaults used when a repository does not contain `guild.yaml`.
// Per Dev Plan §21.11.1, a repository without `guild.yaml` cannot run signing kinds
// (SigningConfigured() returns false).
func DefaultGuildConfig() *GuildConfig {
	return &GuildConfig{
		Present: false,
		Schema:  1,
		Build: BuildConfig{
			Classes: map[string]string{},
			Pin:     map[string]string{},
		},
		Signing: SigningConfig{
			ReleaseTags: []string{"v*"},
		},
		Release: ReleaseConfig{
			Checklist: "default",
		},
	}
}

// ParseGuildYAML strictly parses and validates the contents of a `guild.yaml` file.
func ParseGuildYAML(data []byte) (*GuildConfig, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%w: empty guild.yaml (schema: 1 and devinfo.app are required)", ErrInvalidGuildYAML)
	}

	var raw rawGuildYAML
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("%w: parse YAML: %w", ErrInvalidGuildYAML, err)
	}
	// Reject multi-document YAML files.
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%w: unexpected trailing YAML document", ErrInvalidGuildYAML)
	}

	if raw.Schema == nil || *raw.Schema != 1 {
		got := 0
		if raw.Schema != nil {
			got = *raw.Schema
		}
		return nil, fmt.Errorf("%w: schema must be 1 (got %d)", ErrInvalidGuildYAML, got)
	}

	if raw.Devinfo == nil || strings.TrimSpace(raw.Devinfo.App) == "" {
		return nil, fmt.Errorf("%w: devinfo.app is required", ErrInvalidGuildYAML)
	}
	appKey := strings.TrimSpace(raw.Devinfo.App)
	if !appKeyPattern.MatchString(appKey) {
		return nil, fmt.Errorf("%w: devinfo.app %q must match %s", ErrInvalidGuildYAML, appKey, appKeyPattern.String())
	}

	cfg := DefaultGuildConfig()
	cfg.Present = true
	cfg.Schema = 1
	cfg.Devinfo.App = appKey

	if raw.Build != nil {
		if err := parseAndValidateBuild(raw.Build, &cfg.Build); err != nil {
			return nil, err
		}
	}

	if raw.Signing != nil {
		if err := parseAndValidateSigning(raw.Signing, &cfg.Signing); err != nil {
			return nil, err
		}
	}

	if raw.Release != nil && strings.TrimSpace(raw.Release.Checklist) != "" {
		cfg.Release.Checklist = strings.TrimSpace(raw.Release.Checklist)
	}

	return cfg, nil
}

func parseAndValidateBuild(raw *rawBuildConfig, dst *BuildConfig) error {
	if raw.HeavyCleanBuild != nil {
		dst.HeavyCleanBuild = *raw.HeavyCleanBuild
	}
	if raw.Heavy.Kind != 0 {
		switch raw.Heavy.Kind {
		case yaml.ScalarNode:
			if raw.Heavy.Tag != "!!bool" {
				return fmt.Errorf("%w: build.heavy must be a boolean or list of target names", ErrInvalidGuildYAML)
			}
			var flag bool
			if err := raw.Heavy.Decode(&flag); err != nil {
				return fmt.Errorf("%w: invalid build.heavy bool: %w", ErrInvalidGuildYAML, err)
			}
			if raw.HeavyCleanBuild != nil && *raw.HeavyCleanBuild != flag {
				return fmt.Errorf("%w: conflicting build.heavy (%v) and build.heavy_clean_build (%v)",
					ErrInvalidGuildYAML, flag, *raw.HeavyCleanBuild)
			}
			dst.HeavyCleanBuild = flag
		case yaml.SequenceNode:
			var targets []string
			if err := raw.Heavy.Decode(&targets); err != nil {
				return fmt.Errorf("%w: invalid build.heavy list: %w", ErrInvalidGuildYAML, err)
			}
			for i, t := range targets {
				trimmed := strings.TrimSpace(t)
				if trimmed == "" || hasForbiddenLineChars(trimmed) {
					return fmt.Errorf("%w: build.heavy[%d] must be a non-empty target name", ErrInvalidGuildYAML, i)
				}
				dst.Heavy = append(dst.Heavy, trimmed)
			}
		default:
			return fmt.Errorf("%w: build.heavy must be a boolean or list of target names", ErrInvalidGuildYAML)
		}
	}

	for kind, class := range raw.Classes {
		if _, ok := validJobKinds[kind]; !ok {
			return fmt.Errorf("%w: build.classes contains unknown job kind %q", ErrInvalidGuildYAML, kind)
		}
		if _, ok := validResourceClasses[class]; !ok {
			return fmt.Errorf("%w: build.classes.%s has invalid class %q (want light|standard|heavy)",
				ErrInvalidGuildYAML, kind, class)
		}
		dst.Classes[kind] = class
	}

	for kind, pin := range raw.Pin {
		if _, ok := validJobKinds[kind]; !ok {
			return fmt.Errorf("%w: build.pin contains unknown job kind %q", ErrInvalidGuildYAML, kind)
		}
		nodeName, ok := strings.CutPrefix(pin, "node:")
		if !ok || strings.TrimSpace(nodeName) == "" || hasForbiddenLineChars(pin) {
			return fmt.Errorf("%w: build.pin.%s %q must match ^node:.+$", ErrInvalidGuildYAML, kind, pin)
		}
		dst.Pin[kind] = pin
	}

	return nil
}

func parseAndValidateSigning(raw *rawSigningYAML, dst *SigningConfig) error {
	if len(raw.ProtectedBranches) > 0 {
		dst.ProtectedBranches = make([]string, 0, len(raw.ProtectedBranches))
		for i, g := range raw.ProtectedBranches {
			g = strings.TrimSpace(g)
			if g == "" {
				return fmt.Errorf("%w: signing.protected_branches[%d] is empty", ErrInvalidGuildYAML, i)
			}
			if _, err := path.Match(g, "main"); err != nil {
				return fmt.Errorf("%w: signing.protected_branches[%d] invalid glob %q: %w", ErrInvalidGuildYAML, i, g, err)
			}
			dst.ProtectedBranches = append(dst.ProtectedBranches, g)
		}
	}

	if len(raw.ReleaseTags) > 0 {
		dst.ReleaseTags = make([]string, 0, len(raw.ReleaseTags))
		for i, g := range raw.ReleaseTags {
			g = strings.TrimSpace(g)
			if g == "" {
				return fmt.Errorf("%w: signing.release_tags[%d] is empty", ErrInvalidGuildYAML, i)
			}
			if _, err := path.Match(g, "v1.0.0"); err != nil {
				return fmt.Errorf("%w: signing.release_tags[%d] invalid glob %q: %w", ErrInvalidGuildYAML, i, g, err)
			}
			dst.ReleaseTags = append(dst.ReleaseTags, g)
		}
	}

	if raw.IOS != nil {
		if err := validateAppleSigning("ios", raw.IOS); err != nil {
			return err
		}
		cp := *raw.IOS
		dst.IOS = &cp
	}
	if raw.MacOS != nil {
		if err := validateAppleSigning("macos", raw.MacOS); err != nil {
			return err
		}
		cp := *raw.MacOS
		dst.MacOS = &cp
	}
	if raw.TVOS != nil {
		if err := validateAppleSigning("tvos", raw.TVOS); err != nil {
			return err
		}
		cp := *raw.TVOS
		dst.TVOS = &cp
	}
	if raw.Android != nil {
		cp := *raw.Android
		if strings.TrimSpace(cp.ProjectDir) == "" || strings.TrimSpace(cp.Module) == "" {
			return fmt.Errorf("%w: signing.android requires project_dir and module", ErrInvalidGuildYAML)
		}
		if strings.TrimSpace(cp.Artifact) == "" {
			// Dev Plan §21.11.1 [V6]: default is "both" (APK + AAB).
			cp.Artifact = "both"
		}
		if _, ok := validAndroidArtifacts[cp.Artifact]; !ok {
			return fmt.Errorf("%w: signing.android.artifact %q must be bundle|apk|both", ErrInvalidGuildYAML, cp.Artifact)
		}
		dst.Android = &cp
	}
	if raw.Windows != nil {
		cp := *raw.Windows
		if strings.TrimSpace(cp.Project) == "" {
			return fmt.Errorf("%w: signing.windows requires project", ErrInvalidGuildYAML)
		}
		if strings.TrimSpace(cp.Package) == "" {
			cp.Package = "msix"
		}
		if _, ok := validWindowsPackages[cp.Package]; !ok {
			return fmt.Errorf("%w: signing.windows.package %q must be msix|exe|zip", ErrInvalidGuildYAML, cp.Package)
		}
		dst.Windows = &cp
	}

	return nil
}

func validateAppleSigning(platform string, cfg *AppleSigningConfig) error {
	if strings.TrimSpace(cfg.Scheme) == "" {
		return fmt.Errorf("%w: signing.%s requires scheme", ErrInvalidGuildYAML, platform)
	}
	if strings.TrimSpace(cfg.Workspace) == "" && strings.TrimSpace(cfg.Project) == "" {
		return fmt.Errorf("%w: signing.%s requires workspace or project", ErrInvalidGuildYAML, platform)
	}
	if strings.TrimSpace(cfg.Configuration) == "" {
		cfg.Configuration = "Release"
	}
	return nil
}

// ReadGuildYAML reads and validates `<repoDir>/guild.yaml`. When the file does not exist,
// DefaultGuildConfig() (Present == false) is returned with nil error.
func ReadGuildYAML(repoDir string) (*GuildConfig, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, fmt.Errorf("%w: repoDir is required", ErrInvalidArgument)
	}
	p := filepath.Join(repoDir, GuildYAMLFile)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultGuildConfig(), nil
		}
		return nil, fmt.Errorf("git: read %s: %w", p, err)
	}
	return ParseGuildYAML(data)
}

// ReadGuildYAML reads and validates `guild.yaml` at ref (e.g. "HEAD", "origin/main", or commit SHA)
// directly from repoID's bare mirror without checking out a worktree. When `guild.yaml` does not
// exist at ref, DefaultGuildConfig() (Present == false) is returned with nil error.
func (s *Service) ReadGuildYAML(ctx context.Context, repoID, ref string) (*GuildConfig, error) {
	repo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return nil, err
	}
	targetRef := strings.TrimSpace(ref)
	if targetRef == "" {
		targetRef = s.resolveDefaultStartPoint(ctx, repo)
	}
	// Check whether guild.yaml exists in targetRef before calling `git show` so a missing file
	// returns clean defaults while an invalid ref still returns an error.
	if _, err := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", targetRef+"^{commit}"); err != nil {
		return nil, fmt.Errorf("%w: ref %q in repository %s", ErrNotFound, targetRef, repoID)
	}
	spec := targetRef + ":" + GuildYAMLFile
	if _, err := s.runGitUnbounded(ctx, repo.BarePath, "cat-file", "-e", spec); err != nil {
		return DefaultGuildConfig(), nil
	}
	out, err := s.runGitUnbounded(ctx, repo.BarePath, "show", spec)
	if err != nil {
		return nil, fmt.Errorf("git: show %s: %w", spec, err)
	}
	return ParseGuildYAML([]byte(out))
}

// SigningConfigured reports whether `guild.yaml` is present with a valid devinfo.app key
// (Dev Plan §21.11.1: repositories without guild.yaml cannot run signing kinds).
func (c *GuildConfig) SigningConfigured() bool {
	return c != nil && c.Present && c.Devinfo.App != ""
}

// RequireSigning returns ErrSigningNotConfigured (`signing_not_configured`) when `guild.yaml`
// is absent or missing a signing configuration for platform (when platform != "").
func (c *GuildConfig) RequireSigning(platform string) error {
	if !c.SigningConfigured() {
		return fmt.Errorf("%w: repository has no guild.yaml", ErrSigningNotConfigured)
	}
	if platform != "" && !c.PlatformSigningConfigured(platform) {
		return fmt.Errorf("%w: platform %q not configured in guild.yaml", ErrSigningNotConfigured, platform)
	}
	return nil
}

// PlatformSigningConfigured reports whether platform ("ios", "macos", "tvos", "android", "windows")
// has a signing block in guild.yaml.
func (c *GuildConfig) PlatformSigningConfigured(platform string) bool {
	if !c.SigningConfigured() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "ios":
		return c.Signing.IOS != nil
	case "macos":
		return c.Signing.MacOS != nil
	case "tvos":
		return c.Signing.TVOS != nil
	case "android":
		return c.Signing.Android != nil
	case "windows":
		return c.Signing.Windows != nil
	default:
		return false
	}
}

// PinForKind returns the pinned node name (without the "node:" prefix) for kind, if configured.
func (c *GuildConfig) PinForKind(kind string) (string, bool) {
	if c == nil || c.Build.Pin == nil {
		return "", false
	}
	raw, ok := c.Build.Pin[kind]
	if !ok {
		return "", false
	}
	nodeName, ok := strings.CutPrefix(raw, "node:")
	if !ok || strings.TrimSpace(nodeName) == "" {
		return "", false
	}
	return strings.TrimSpace(nodeName), true
}

// ClassOverrideForKind returns the explicit resource class override (`light|standard|heavy`) for
// kind from `build.classes`, if present.
func (c *GuildConfig) ClassOverrideForKind(kind string) (string, bool) {
	if c == nil || c.Build.Classes == nil {
		return "", false
	}
	rc, ok := c.Build.Classes[kind]
	return rc, ok
}

// IsHeavyTarget reports whether target is listed under `build.heavy` (Master Plan C12).
func (c *GuildConfig) IsHeavyTarget(target string) bool {
	if c == nil || target == "" {
		return false
	}
	for _, h := range c.Build.Heavy {
		if h == target {
			return true
		}
	}
	return false
}

// IsProtectedRef reports whether ref matches `signing.protected_branches` or `signing.release_tags`
// (Master Plan C10 `IsProtected`, Dev Plan §21.11.1).
func (c *GuildConfig) IsProtectedRef(ref string) bool {
	if c == nil {
		return false
	}
	r := strings.TrimSpace(ref)
	if r == "" {
		return false
	}
	if tag, ok := strings.CutPrefix(r, "refs/tags/"); ok {
		return matchAnyGlob(c.Signing.ReleaseTags, tag)
	}
	if branch, ok := strings.CutPrefix(r, "refs/heads/"); ok {
		return matchAnyGlob(c.Signing.ProtectedBranches, branch)
	}
	return matchAnyGlob(c.Signing.ProtectedBranches, r) || matchAnyGlob(c.Signing.ReleaseTags, r)
}

// IsProtected reports whether ref matches repoID's `guild.yaml` protected branches or release tags
// (Master Plan C10).
func (s *Service) IsProtected(ctx context.Context, repoID, ref string) (bool, error) {
	cfg, err := s.ReadGuildYAML(ctx, repoID, "")
	if err != nil {
		return false, err
	}
	return cfg.IsProtectedRef(ref), nil
}

func matchAnyGlob(patterns []string, value string) bool {
	for _, pat := range patterns {
		if ok, err := path.Match(pat, value); err == nil && ok {
			return true
		}
	}
	return false
}
