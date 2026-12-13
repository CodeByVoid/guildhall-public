package buildrun

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// BuildAction describes how guild-shim handles a command (Dev Plan §4.4, Master Plan C14).
type BuildAction string

const (
	ActionPassthrough BuildAction = "passthrough"
	ActionLight       BuildAction = "light"
	ActionJob         BuildAction = "job"
)

// BuildRule defines one custom classification entry in `.guildhall/build.yml`.
type BuildRule struct {
	Match    string      `yaml:"match"`
	Action   string      `yaml:"action"` // "passthrough" | "light" | "job:<kind>" | "job"
	Kind     buildq.Kind `yaml:"kind,omitempty"`
	TimeoutS int32       `yaml:"timeout_s,omitempty"`
}

// JobMatchRule is a shorthand `.guildhall/build.yml` entry mapping a command prefix to a job kind.
type JobMatchRule struct {
	Match    string      `yaml:"match"`
	Kind     buildq.Kind `yaml:"kind"`
	TimeoutS int32       `yaml:"timeout_s,omitempty"`
}

// ToolOverride applies optional non-secret argument or environment overrides for a tool.
type ToolOverride struct {
	Binary string            `yaml:"binary,omitempty"`
	Args   []string          `yaml:"args,omitempty"`
	Env    map[string]string `yaml:"env,omitempty"`
}

// TestReportSpec declares a test result file path/glob and format in `.guildhall/build.yml`.
type TestReportSpec struct {
	Path   string `yaml:"path"`
	Format string `yaml:"format,omitempty"` // "xcresult" | "junit" | "trx" | "go_test_json"
}

// BuildConfig represents `.guildhall/build.yml` at a repository root (Master Plan 12.1–12.2,
// Dev Plan §4.4, R25, ADR 0185).
type BuildConfig struct {
	Version       int                     `yaml:"version,omitempty"`
	Rules         []BuildRule             `yaml:"rules,omitempty"`
	Light         []string                `yaml:"light,omitempty"`
	Passthrough   []string                `yaml:"passthrough,omitempty"`
	Jobs          []JobMatchRule          `yaml:"jobs,omitempty"`
	MakeTargets   map[string]string       `yaml:"make_targets,omitempty"`
	InlineAllow   []string                `yaml:"inline_allow,omitempty"`
	ToolOverrides map[string]ToolOverride `yaml:"tool_overrides,omitempty"`
	TestReports   []TestReportSpec        `yaml:"test_reports,omitempty"`
}

// GuildYAML captures the subset of root `guild.yaml` relevant to buildrun and guild-shim (R25).
type GuildYAML struct {
	Toolchains map[string]string `yaml:"toolchains,omitempty"`
	Build      struct {
		Heavy   []string          `yaml:"heavy,omitempty"`
		Pin     map[string]string `yaml:"pin,omitempty"`
		Classes map[string]string `yaml:"classes,omitempty"`
	} `yaml:"build,omitempty"`
	Resources struct {
		Heavy []string          `yaml:"heavy,omitempty"`
		Class map[string]string `yaml:"class,omitempty"`
	} `yaml:"resources,omitempty"`
	Nodes map[string]string `yaml:"nodes,omitempty"`
}

// FindRepoRoot walks upward from dir to locate the repository root containing `.guildhall/`,
// `guild.yaml`, or `.git`. Returns cleaned dir if none is found.
func FindRepoRoot(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	cur := filepath.Clean(abs)
	for {
		for _, marker := range []string{
			filepath.Join(cur, ".guildhall"),
			filepath.Join(cur, "guild.yaml"),
			filepath.Join(cur, ".git"),
		} {
			if _, err := os.Stat(marker); err == nil {
				return cur
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		cur = parent
	}
}

// LoadBuildConfig loads `.guildhall/build.yml` (or `.yaml`) from repoRoot.
// Returns (nil, nil) if neither file exists.
func LoadBuildConfig(repoRoot string) (*BuildConfig, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, nil
	}
	for _, rel := range []string{
		filepath.Join(".guildhall", "build.yml"),
		filepath.Join(".guildhall", "build.yaml"),
	} {
		p := filepath.Join(repoRoot, rel)
		raw, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("buildrun: read %s: %w", p, err)
		}
		cfg, perr := ParseBuildConfig(raw)
		if perr != nil {
			return nil, fmt.Errorf("buildrun: parse %s: %w", p, perr)
		}
		return cfg, nil
	}
	return nil, nil
}

// ParseBuildConfig parses YAML bytes into a validated BuildConfig.
func ParseBuildConfig(data []byte) (*BuildConfig, error) {
	var cfg BuildConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("invalid build.yml: %w", err)
	}
	// Validate declared rules eagerly so misconfigured actions fail loudly.
	for i, r := range cfg.Rules {
		if strings.TrimSpace(r.Match) == "" {
			return nil, fmt.Errorf("build.yml rules[%d]: match is required", i)
		}
		if _, _, err := parseRuleAction(r.Action, r.Kind); err != nil {
			return nil, fmt.Errorf("build.yml rules[%d] (%q): %w", i, r.Match, err)
		}
	}
	for i, j := range cfg.Jobs {
		if strings.TrimSpace(j.Match) == "" {
			return nil, fmt.Errorf("build.yml jobs[%d]: match is required", i)
		}
		k := buildq.NormalizeKind(j.Kind)
		if k == "" {
			k = buildq.KindCompile
		}
		if !k.Valid() {
			return nil, fmt.Errorf("build.yml jobs[%d] (%q): unknown job kind %q", i, j.Match, j.Kind)
		}
	}
	for target, rawAct := range cfg.MakeTargets {
		if _, _, err := parseMakeTargetAction(rawAct); err != nil {
			return nil, fmt.Errorf("build.yml make_targets[%q]: %w", target, err)
		}
	}
	return &cfg, nil
}

// Match evaluates `.guildhall/build.yml` extension rules against (tool, args).
// Precedence: rules -> make_targets (when tool == "make") -> jobs -> light -> passthrough.
func (c *BuildConfig) Match(tool string, args []string) (action BuildAction, kind buildq.Kind, timeoutS int32, matched bool) {
	if c == nil {
		return "", "", 0, false
	}
	normTool := normalizeToolKey(tool)
	tokens := make([]string, 0, 1+len(args))
	tokens = append(tokens, normTool)
	tokens = append(tokens, args...)

	// 1. Explicit ordered rules.
	for _, r := range c.Rules {
		if matchCommandPattern(r.Match, tokens) {
			act, k, err := parseRuleAction(r.Action, r.Kind)
			if err == nil {
				return act, k, r.TimeoutS, true
			}
		}
	}

	// 2. Project-listed make targets (Master Plan 12.1).
	if normTool == "make" && len(c.MakeTargets) > 0 {
		targets := ExtractMakeTargets(args)
		var (
			bestAct  BuildAction
			bestKind buildq.Kind
			found    bool
		)
		for _, t := range targets {
			rawAct, ok := c.MakeTargets[t]
			if !ok {
				// Wildcard key fallback.
				for pat, v := range c.MakeTargets {
					if strings.ContainsAny(pat, "*?") {
						if m, _ := filepath.Match(pat, t); m {
							rawAct = v
							ok = true
							break
						}
					}
				}
			}
			if !ok {
				continue
			}
			act, k, err := parseMakeTargetAction(rawAct)
			if err != nil {
				continue
			}
			if !found || actionSeverity(act) > actionSeverity(bestAct) {
				bestAct = act
				bestKind = k
				found = true
			}
		}
		if found {
			return bestAct, bestKind, 0, true
		}
	}

	// 3. Shorthand job rules.
	for _, j := range c.Jobs {
		if matchCommandPattern(j.Match, tokens) {
			k := buildq.NormalizeKind(j.Kind)
			if k == "" {
				k = buildq.KindCompile
			}
			return ActionJob, k, j.TimeoutS, true
		}
	}

	// 4. Shorthand light-check allowlist.
	for _, pat := range c.Light {
		if matchCommandPattern(pat, tokens) {
			return ActionLight, "", 0, true
		}
	}

	// 5. Shorthand passthrough list.
	for _, pat := range c.Passthrough {
		if matchCommandPattern(pat, tokens) {
			return ActionPassthrough, "", 0, true
		}
	}

	return "", "", 0, false
}

// ToolOverrideFor returns the configured override for tool, if any.
func (c *BuildConfig) ToolOverrideFor(tool string) (ToolOverride, bool) {
	if c == nil || len(c.ToolOverrides) == 0 {
		return ToolOverride{}, false
	}
	key := normalizeToolKey(tool)
	if ov, ok := c.ToolOverrides[key]; ok {
		return ov, true
	}
	for k, ov := range c.ToolOverrides {
		if strings.EqualFold(k, key) {
			return ov, true
		}
	}
	return ToolOverride{}, false
}

// LoadGuildYAML loads root `guild.yaml` (or `guild.yml`) if present.
func LoadGuildYAML(repoRoot string) (*GuildYAML, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, nil
	}
	for _, name := range []string{"guild.yaml", "guild.yml"} {
		p := filepath.Join(repoRoot, name)
		raw, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("buildrun: read %s: %w", p, err)
		}
		var g GuildYAML
		if err := yaml.Unmarshal(raw, &g); err != nil {
			return nil, fmt.Errorf("buildrun: parse %s: %w", p, err)
		}
		return &g, nil
	}
	return nil, nil
}

// PinnedNodeFor returns any node pin declared in guild.yaml for kind.
func (g *GuildYAML) PinnedNodeFor(kind buildq.Kind) string {
	if g == nil {
		return ""
	}
	k := string(buildq.NormalizeKind(kind))
	if pin := strings.TrimSpace(g.Build.Pin[k]); pin != "" {
		return pin
	}
	if pin := strings.TrimSpace(g.Nodes[k]); pin != "" {
		return pin
	}
	return ""
}

// LoadProjectToolchains merges toolchain version pins from (lowest to highest precedence):
//  1. `.mise.toml` (`[tools]`)
//  2. `guild.yaml` (`toolchains:`)
//  3. `.guildhall/toolchains.yml` (Dev Plan §4.5 step 3)
func LoadProjectToolchains(repoRoot string) (map[string]string, error) {
	if strings.TrimSpace(repoRoot) == "" {
		return nil, nil
	}
	pins := make(map[string]string)

	// 1. `.mise.toml`
	misePath := filepath.Join(repoRoot, ".mise.toml")
	if raw, err := os.ReadFile(misePath); err == nil {
		for k, v := range parseMiseTools(raw) {
			pins[canonicalToolchainKey(k)] = v
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("buildrun: read %s: %w", misePath, err)
	}

	// 2. `guild.yaml`
	gy, err := LoadGuildYAML(repoRoot)
	if err != nil {
		return nil, err
	}
	if gy != nil {
		for k, v := range gy.Toolchains {
			if tv := strings.TrimSpace(v); tv != "" {
				pins[canonicalToolchainKey(k)] = tv
			}
		}
	}

	// 3. `.guildhall/toolchains.yml` (highest precedence)
	for _, rel := range []string{
		filepath.Join(".guildhall", "toolchains.yml"),
		filepath.Join(".guildhall", "toolchains.yaml"),
	} {
		p := filepath.Join(repoRoot, rel)
		raw, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("buildrun: read %s: %w", p, err)
		}
		parsed, perr := parseToolchainsYML(raw)
		if perr != nil {
			return nil, fmt.Errorf("buildrun: parse %s: %w", p, perr)
		}
		for k, v := range parsed {
			pins[canonicalToolchainKey(k)] = v
		}
		break
	}

	if len(pins) == 0 {
		return nil, nil
	}
	return pins, nil
}

func parseToolchainsYML(raw []byte) (map[string]string, error) {
	var top map[string]any
	if err := yaml.Unmarshal(raw, &top); err != nil {
		return nil, err
	}
	out := make(map[string]string)
	for k, v := range top {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || lk == "version" {
			continue
		}
		if lk == "tools" || lk == "toolchains" {
			if sub, ok := v.(map[string]any); ok {
				for sk, sv := range sub {
					if s := scalarString(sv); s != "" {
						out[canonicalToolchainKey(sk)] = s
					}
				}
			}
			continue
		}
		if s := scalarString(v); s != "" {
			out[canonicalToolchainKey(lk)] = s
		}
	}
	return out, nil
}

func scalarString(v any) string {
	switch tv := v.(type) {
	case string:
		return strings.TrimSpace(tv)
	case int, int64, uint64, float64:
		return strings.TrimSpace(fmt.Sprint(tv))
	default:
		return ""
	}
}

// parseMiseTools extracts `key = "version"` (and inline table `key = { version = "..." }`) entries
// under the `[tools]` section of `.mise.toml` without requiring an external TOML dependency.
func parseMiseTools(raw []byte) map[string]string {
	out := make(map[string]string)
	sc := bufio.NewScanner(bytes.NewReader(raw))
	inTools := false
	for sc.Scan() {
		line := strings.TrimSpace(stripTOMLComment(sc.Text()))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			inTools = strings.EqualFold(sec, "tools")
			continue
		}
		if !inTools {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.Trim(strings.TrimSpace(line[:eq]), `"'`)
		val := strings.TrimSpace(line[eq+1:])
		if key == "" || val == "" {
			continue
		}
		ver := extractTOMLVersion(val)
		if ver != "" {
			out[key] = ver
		}
	}
	return out
}

func stripTOMLComment(s string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble {
				return s[:i]
			}
		}
	}
	return s
}

func extractTOMLVersion(val string) string {
	val = strings.TrimSpace(val)
	if strings.HasPrefix(val, "{") && strings.HasSuffix(val, "}") {
		inner := val[1 : len(val)-1]
		for _, part := range strings.Split(inner, ",") {
			kv := strings.SplitN(part, "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "version") {
				return strings.Trim(strings.TrimSpace(kv[1]), `"'`)
			}
		}
		return ""
	}
	if strings.HasPrefix(val, "[") {
		// Array of versions: take the first listed pin.
		inner := strings.Trim(val, "[] ")
		if first, _, _ := strings.Cut(inner, ","); first != "" {
			return strings.Trim(strings.TrimSpace(first), `"'`)
		}
		return ""
	}
	return strings.Trim(val, `"'`)
}

// ExtractMakeTargets parses non-option target names from a `make` argument slice.
func ExtractMakeTargets(args []string) []string {
	var targets []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			targets = append(targets, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			// Skip option arguments that take a separate value token.
			switch a {
			case "-C", "-f", "-I", "-o", "-W", "-l", "--directory", "--file", "--makefile", "--include-dir":
				i++
			case "-j", "--jobs":
				// `-j 4` consumes the numeric arg if next token looks like a number.
				if i+1 < len(args) && isAllDigits(args[i+1]) {
					i++
				}
			}
			continue
		}
		if strings.Contains(a, "=") {
			// Variable override like `GOFLAGS=-v`.
			continue
		}
		targets = append(targets, a)
	}
	return targets
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseRuleAction(rawAction string, fallbackKind buildq.Kind) (BuildAction, buildq.Kind, error) {
	act := strings.ToLower(strings.TrimSpace(rawAction))
	switch {
	case act == "passthrough":
		return ActionPassthrough, "", nil
	case act == "light":
		return ActionLight, "", nil
	case act == "job":
		k := buildq.NormalizeKind(fallbackKind)
		if k == "" {
			k = buildq.KindCompile
		}
		if !k.Valid() {
			return "", "", fmt.Errorf("unknown job kind %q", fallbackKind)
		}
		return ActionJob, k, nil
	case strings.HasPrefix(act, "job:"):
		k := buildq.NormalizeKind(buildq.Kind(strings.TrimPrefix(act, "job:")))
		if !k.Valid() {
			return "", "", fmt.Errorf("unknown job kind %q", rawAction)
		}
		return ActionJob, k, nil
	default:
		return "", "", fmt.Errorf("unknown action %q (want passthrough, light, or job:<kind>)", rawAction)
	}
}

func parseMakeTargetAction(raw string) (BuildAction, buildq.Kind, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "passthrough":
		return ActionPassthrough, "", nil
	case "light":
		return ActionLight, "", nil
	}
	if strings.HasPrefix(s, "job:") {
		return parseRuleAction(s, "")
	}
	k := buildq.NormalizeKind(buildq.Kind(s))
	if k.Valid() {
		return ActionJob, k, nil
	}
	return "", "", fmt.Errorf("unknown make_targets value %q", raw)
}

func actionSeverity(a BuildAction) int {
	switch a {
	case ActionJob:
		return 3
	case ActionLight:
		return 2
	case ActionPassthrough:
		return 1
	default:
		return 0
	}
}

func matchCommandPattern(pattern string, cmdTokens []string) bool {
	patTokens := buildq.SplitCommand(strings.TrimSpace(pattern))
	if len(patTokens) == 0 || len(cmdTokens) < len(patTokens) {
		return false
	}
	for i, pt := range patTokens {
		ct := cmdTokens[i]
		if i == 0 {
			pt = normalizeToolKey(pt)
			ct = normalizeToolKey(ct)
		}
		if strings.ContainsAny(pt, "*?") {
			m, err := filepath.Match(strings.ToLower(pt), strings.ToLower(ct))
			if err != nil || !m {
				return false
			}
		} else if !strings.EqualFold(pt, ct) {
			return false
		}
	}
	return true
}

func canonicalToolchainKey(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case "java", "openjdk", "temurin":
		return "jdk"
	case "golang":
		return "go"
	case "nodejs":
		return "node"
	case "android", "android-sdk":
		return "android_sdk"
	default:
		return k
	}
}
