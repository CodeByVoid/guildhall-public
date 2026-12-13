package buildrun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

// ErrToolNotFound is returned when a requested toolchain executable cannot be resolved safely.
var ErrToolNotFound = errors.New("buildrun: real toolchain binary not found")

// ErrToolchainMissing is returned when a project pins a toolchain version that is not installed
// in ops/toolchains.lock.yaml (Dev Plan §4.5 step 3, Master Plan C13).
var ErrToolchainMissing = errors.New("buildrun: pinned toolchain missing")

// ToolchainMissingError carries the missing toolchain name, pinned version, and admin install hint.
type ToolchainMissingError struct {
	Tool        string
	Version     string
	InstallHint string
}

func (e *ToolchainMissingError) Error() string {
	if e.Version != "" {
		return fmt.Sprintf("toolchain %s@%s is not installed (run: %s)", e.Tool, e.Version, e.InstallHint)
	}
	return fmt.Sprintf("toolchain %s is not installed (run: %s)", e.Tool, e.InstallHint)
}

func (e *ToolchainMissingError) Unwrap() error { return ErrToolchainMissing }

// ToolchainEntry describes one pinned toolchain binary or SDK in ops/toolchains.lock.yaml.
type ToolchainEntry struct {
	Name         string            `yaml:"name,omitempty"`
	Version      string            `yaml:"version,omitempty"`
	Path         string            `yaml:"path,omitempty"`
	BinDir       string            `yaml:"bin_dir,omitempty"`
	DeveloperDir string            `yaml:"developer_dir,omitempty"`
	JavaHome     string            `yaml:"java_home,omitempty"`
	AndroidHome  string            `yaml:"android_home,omitempty"`
	GoRoot       string            `yaml:"goroot,omitempty"`
	Env          map[string]string `yaml:"env,omitempty"`
	Profiles     []string          `yaml:"profiles,omitempty"`
}

// ToolchainLock parses ops/toolchains.lock.yaml in map form (`tools: {go: {path: ...}}`),
// list form (`toolchains: [{name: go, version: ..., path: ...}]`), and/or version-indexed form
// (`versions: {xcode: {"27.2": {developer_dir: ...}}}`).
type ToolchainLock struct {
	Version    int                                  `yaml:"version,omitempty"`
	Tools      map[string]ToolchainEntry            `yaml:"tools,omitempty"`
	Toolchains []ToolchainEntry                     `yaml:"toolchains,omitempty"`
	Versions   map[string]map[string]ToolchainEntry `yaml:"versions,omitempty"`
}

// SelectedToolchains holds the resolved environment variables, PATH directories, and binary paths
// chosen for a job's project toolchain pins (Dev Plan §4.5 step 3, Master Plan C13).
type SelectedToolchains struct {
	Env      map[string]string
	PathDirs []string
	Binaries map[string]string
	Pinned   map[string]string
}

// LoadToolchainLock loads and parses a toolchains.lock.yaml file.
func LoadToolchainLock(path string) (*ToolchainLock, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("buildrun: read toolchains lock %q: %w", path, err)
	}
	return ParseToolchainLock(raw)
}

// ParseToolchainLock parses YAML bytes into a ToolchainLock.
func ParseToolchainLock(data []byte) (*ToolchainLock, error) {
	var lock ToolchainLock
	if err := yaml.Unmarshal(data, &lock); err != nil {
		return nil, fmt.Errorf("buildrun: parse toolchains lock: %w", err)
	}
	if lock.Tools == nil {
		lock.Tools = make(map[string]ToolchainEntry)
	}
	for _, entry := range lock.Toolchains {
		name := strings.ToLower(strings.TrimSpace(entry.Name))
		if name != "" && hasToolchainLocation(entry) {
			if _, exists := lock.Tools[name]; !exists {
				lock.Tools[name] = entry
			}
		}
	}
	for rawName, byVer := range lock.Versions {
		name := strings.ToLower(strings.TrimSpace(rawName))
		if name == "" {
			continue
		}
		for ver, entry := range byVer {
			if entry.Name == "" {
				entry.Name = name
			}
			if entry.Version == "" {
				entry.Version = ver
			}
			if _, exists := lock.Tools[name]; !exists && hasToolchainLocation(entry) {
				lock.Tools[name] = entry
			}
		}
	}
	return &lock, nil
}

func hasToolchainLocation(e ToolchainEntry) bool {
	return strings.TrimSpace(e.Path) != "" ||
		strings.TrimSpace(e.BinDir) != "" ||
		strings.TrimSpace(e.DeveloperDir) != "" ||
		strings.TrimSpace(e.JavaHome) != "" ||
		strings.TrimSpace(e.AndroidHome) != "" ||
		strings.TrimSpace(e.GoRoot) != ""
}

// Lookup returns the configured absolute binary path for tool, if present in the lockfile.
func (l *ToolchainLock) Lookup(tool string) (string, bool) {
	if l == nil {
		return "", false
	}
	key := normalizeToolKey(tool)
	if entry, ok := l.Tools[key]; ok && strings.TrimSpace(entry.Path) != "" {
		return strings.TrimSpace(entry.Path), true
	}
	// Case-insensitive scan fallback for map keys.
	for k, entry := range l.Tools {
		if strings.EqualFold(k, key) && strings.TrimSpace(entry.Path) != "" {
			return strings.TrimSpace(entry.Path), true
		}
	}
	return "", false
}

// LookupVersion searches all lockfile sections (`versions`, `toolchains`, `tools`) for a toolchain
// entry matching tool (with aliases like jdk/java, xcode/xcodebuild) and pinned version.
func (l *ToolchainLock) LookupVersion(tool, version string) (ToolchainEntry, bool) {
	if l == nil {
		return ToolchainEntry{}, false
	}
	wantTool := canonicalToolchainKey(normalizeToolKey(tool))
	wantVer := strings.TrimSpace(version)

	candidates := l.entriesForTool(wantTool)
	if len(candidates) == 0 {
		return ToolchainEntry{}, false
	}
	if wantVer == "" {
		return candidates[0], true
	}

	// Pass 1: exact version match (including stripped vendor prefix like openjdk-21.0.2).
	for _, c := range candidates {
		if versionExactMatch(c.Version, wantVer) {
			return c, true
		}
	}
	// Pass 2: semver prefix match (e.g. pin "1.26" matches "1.26.5", pin "21" matches "21.0.2").
	for _, c := range candidates {
		if versionPrefixMatch(c.Version, wantVer) {
			return c, true
		}
	}
	return ToolchainEntry{}, false
}

func (l *ToolchainLock) entriesForTool(canon string) []ToolchainEntry {
	var out []ToolchainEntry
	matchesTool := func(name string) bool {
		n := canonicalToolchainKey(normalizeToolKey(name))
		if n == canon {
			return true
		}
		if canon == "xcode" && n == "xcodebuild" {
			return true
		}
		if canon == "xcodebuild" && n == "xcode" {
			return true
		}
		return false
	}

	// 1. Version-indexed map (sorted deterministically).
	for rawName, byVer := range l.Versions {
		if !matchesTool(rawName) {
			continue
		}
		vers := make([]string, 0, len(byVer))
		for v := range byVer {
			vers = append(vers, v)
		}
		sort.Strings(vers)
		for _, v := range vers {
			e := byVer[v]
			if e.Name == "" {
				e.Name = rawName
			}
			if e.Version == "" {
				e.Version = v
			}
			if hasToolchainLocation(e) {
				out = append(out, e)
			}
		}
	}

	// 2. List form entries.
	for _, e := range l.Toolchains {
		if matchesTool(e.Name) && hasToolchainLocation(e) {
			out = append(out, e)
		}
	}

	// 3. Map form entries.
	keys := make([]string, 0, len(l.Tools))
	for k := range l.Tools {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if matchesTool(k) {
			e := l.Tools[k]
			if e.Name == "" {
				e.Name = k
			}
			if hasToolchainLocation(e) {
				out = append(out, e)
			}
		}
	}
	return out
}

// SelectToolchains validates and resolves project toolchain pins against lock (Dev Plan §4.5 step 3,
// Master Plan C13). Missing pinned toolchains fail with *ToolchainMissingError.
func SelectToolchains(pins map[string]string, lock *ToolchainLock) (*SelectedToolchains, error) {
	sel := &SelectedToolchains{
		Env:      make(map[string]string),
		Binaries: make(map[string]string),
		Pinned:   make(map[string]string),
	}
	if len(pins) == 0 {
		return sel, nil
	}

	keys := make([]string, 0, len(pins))
	for k := range pins {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	seenDir := make(map[string]bool)
	addDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" || d == "." || seenDir[d] {
			return
		}
		seenDir[d] = true
		sel.PathDirs = append(sel.PathDirs, d)
	}

	for _, rawTool := range keys {
		ver := strings.TrimSpace(pins[rawTool])
		if ver == "" {
			continue
		}
		canon := canonicalToolchainKey(rawTool)
		sel.Pinned[canon] = ver

		entry, found := lock.LookupVersion(canon, ver)
		if !found && lock == nil && canon == "xcode" {
			// Standard macOS Xcode path fallback when no lockfile is configured (Master Plan C13).
			devDir := fmt.Sprintf("/Applications/Xcode-%s.app/Contents/Developer", ver)
			if st, err := os.Stat(devDir); err == nil && st.IsDir() {
				entry = ToolchainEntry{
					Name:         "xcode",
					Version:      ver,
					DeveloperDir: devDir,
					BinDir:       filepath.Join(devDir, "usr", "bin"),
				}
				found = true
			}
		}
		if !found {
			return nil, &ToolchainMissingError{
				Tool:        canon,
				Version:     ver,
				InstallHint: fmt.Sprintf("guildctl toolchain install %s@%s", canon, ver),
			}
		}

		// Populate toolchain-specific environment variables and binary/PATH entries.
		switch canon {
		case "xcode":
			devDir := strings.TrimSpace(entry.DeveloperDir)
			if devDir == "" && strings.TrimSpace(entry.Path) != "" {
				// Infer DEVELOPER_DIR when path points to .../Contents/Developer/usr/bin/xcodebuild
				if idx := strings.Index(entry.Path, "Contents/Developer"); idx > 0 {
					devDir = entry.Path[:idx+len("Contents/Developer")]
				}
			}
			if devDir != "" {
				sel.Env["DEVELOPER_DIR"] = devDir
				addDir(filepath.Join(devDir, "usr", "bin"))
			}
			if strings.TrimSpace(entry.Path) != "" {
				sel.Binaries["xcodebuild"] = strings.TrimSpace(entry.Path)
				addDir(filepath.Dir(entry.Path))
			}

		case "jdk":
			javaHome := strings.TrimSpace(entry.JavaHome)
			if javaHome == "" && strings.TrimSpace(entry.Path) != "" {
				// Infer JAVA_HOME from .../bin/java or directory path.
				if filepath.Base(filepath.Dir(entry.Path)) == "bin" {
					javaHome = filepath.Dir(filepath.Dir(entry.Path))
				} else {
					javaHome = entry.Path
				}
			}
			if javaHome != "" {
				sel.Env["JAVA_HOME"] = javaHome
				addDir(filepath.Join(javaHome, "bin"))
			}

		case "android_sdk":
			androidHome := strings.TrimSpace(entry.AndroidHome)
			if androidHome == "" {
				androidHome = strings.TrimSpace(entry.Path)
			}
			if androidHome != "" {
				sel.Env["ANDROID_HOME"] = androidHome
				sel.Env["ANDROID_SDK_ROOT"] = androidHome
				addDir(filepath.Join(androidHome, "platform-tools"))
				addDir(filepath.Join(androidHome, "cmdline-tools", "latest", "bin"))
			}

		case "go":
			if gr := strings.TrimSpace(entry.GoRoot); gr != "" {
				sel.Env["GOROOT"] = gr
				addDir(filepath.Join(gr, "bin"))
			}
			if strings.TrimSpace(entry.Path) != "" {
				sel.Binaries["go"] = strings.TrimSpace(entry.Path)
				addDir(filepath.Dir(entry.Path))
			}

		default:
			if strings.TrimSpace(entry.Path) != "" {
				sel.Binaries[canon] = strings.TrimSpace(entry.Path)
				addDir(filepath.Dir(entry.Path))
			}
		}

		if bd := strings.TrimSpace(entry.BinDir); bd != "" {
			addDir(bd)
		}
		for ek, ev := range entry.Env {
			if !shouldStripEnvKey(ek) {
				sel.Env[ek] = ev
			}
		}
	}

	return sel, nil
}

func versionExactMatch(have, want string) bool {
	h := normalizeVersionToken(have)
	w := normalizeVersionToken(want)
	if h == "" || w == "" {
		return false
	}
	return strings.EqualFold(h, w) || strings.EqualFold(strings.TrimSpace(have), strings.TrimSpace(want))
}

func versionPrefixMatch(have, want string) bool {
	h := normalizeVersionToken(have)
	w := normalizeVersionToken(want)
	if h == "" || w == "" {
		return false
	}
	return strings.HasPrefix(h, w+".") || strings.HasPrefix(h, w+"-")
}

func normalizeVersionToken(v string) string {
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(s, "v")
	for _, pref := range []string{"openjdk-", "temurin-", "zulu-", "corretto-", "go"} {
		if strings.HasPrefix(strings.ToLower(s), pref) && len(s) > len(pref) {
			rest := s[len(pref):]
			if rest[0] >= '0' && rest[0] <= '9' {
				return rest
			}
		}
	}
	return s
}

// ResolveOptions configures safe resolution of a real toolchain binary without recursing into shims.
type ResolveOptions struct {
	LockPath    string              // optional explicit path to toolchains.lock.yaml
	Lock        *ToolchainLock      // optional pre-parsed lockfile
	Selected    *SelectedToolchains // optional project-selected pinned binaries
	ExcludeDirs []string            // directories to exclude (e.g. shim directory)
	SelfPath    string              // path to current binary (checked via os.SameFile to prevent recursion)
	Env         []string            // optional env slice (nil reads os.Getenv)
}

// ResolveRealBinary resolves the real executable path for tool:
//  1. Project-selected pinned binary (from .guildhall/toolchains.yml / guild.yaml / .mise.toml).
//  2. Pinned path from ops/toolchains.lock.yaml (if configured and executable, never self).
//  3. Explicit override env var GUILDHALL_REAL_<TOOL> (for tests / custom installs, never self).
//  4. Filtered PATH scan strictly excluding shim directories and any file matching SelfPath.
func ResolveRealBinary(tool string, opts ResolveOptions) (string, error) {
	key := normalizeToolKey(tool)
	if key == "" {
		return "", fmt.Errorf("%w: empty tool name", ErrToolNotFound)
	}

	var selfInfo os.FileInfo
	if opts.SelfPath != "" {
		if st, err := os.Stat(opts.SelfPath); err == nil {
			selfInfo = st
		}
	}

	excluded := buildExcludeSet(opts.ExcludeDirs, opts.SelfPath)

	isSafeCandidate := func(p string) bool {
		if p == "" {
			return false
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return false
		}
		st, err := os.Stat(abs)
		if err != nil || st.IsDir() {
			return false
		}
		if runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
			return false
		}
		if selfInfo != nil && os.SameFile(st, selfInfo) {
			return false
		}
		if isDirExcluded(filepath.Dir(abs), excluded) {
			return false
		}
		return true
	}

	// 1. Project-selected pinned binary.
	if opts.Selected != nil {
		if p, ok := opts.Selected.Binaries[key]; ok && p != "" {
			if isSafeCandidate(p) {
				return p, nil
			}
			return "", fmt.Errorf("%w: selected toolchain binary %q for %q is not executable", ErrToolNotFound, p, tool)
		}
	}

	// 2. Lockfile lookup (Dev Plan §4.4 step 1).
	lock := opts.Lock
	if lock == nil && opts.LockPath != "" {
		loaded, err := LoadToolchainLock(opts.LockPath)
		if err == nil {
			lock = loaded
		}
	}
	if lock != nil {
		if p, ok := lock.Lookup(key); ok {
			if isSafeCandidate(p) {
				return p, nil
			}
			return "", fmt.Errorf("%w: lockfile path %q for %q is missing, non-executable, or points to shim", ErrToolNotFound, p, tool)
		}
	}

	// 3. Explicit env override GUILDHALL_REAL_<TOOL>.
	envKey := "GUILDHALL_REAL_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(key))
	if override := strings.TrimSpace(lookupEnv(opts.Env, envKey)); override != "" {
		if isSafeCandidate(override) {
			return override, nil
		}
	}

	// If tool itself is already an absolute path (and safe), allow it.
	if filepath.IsAbs(tool) && isSafeCandidate(tool) {
		return filepath.Clean(tool), nil
	}

	// Check project-selected PathDirs first before system PATH.
	if opts.Selected != nil {
		for _, dir := range opts.Selected.PathDirs {
			if isDirExcluded(dir, excluded) {
				continue
			}
			cand := filepath.Join(dir, tool)
			if isSafeCandidate(cand) {
				return cand, nil
			}
		}
	}

	// 4. Fallback PATH search strictly excluding shim directories and self.
	rawPath := lookupEnv(opts.Env, "PATH")
	for _, dir := range filepath.SplitList(rawPath) {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		if isDirExcluded(dir, excluded) {
			continue
		}
		cand := filepath.Join(dir, tool)
		if isSafeCandidate(cand) {
			return cand, nil
		}
	}

	return "", fmt.Errorf("%w: %q", ErrToolNotFound, tool)
}

// FilterShimPATH returns a PATH string with all excluded/shim directories removed.
func FilterShimPATH(rawPath string, excludeDirs ...string) string {
	excluded := buildExcludeSet(excludeDirs, "")
	parts := filepath.SplitList(rawPath)
	kept := make([]string, 0, len(parts))
	for _, dir := range parts {
		d := strings.TrimSpace(dir)
		if d == "" {
			continue
		}
		if isDirExcluded(d, excluded) {
			continue
		}
		// Always exclude Guild Hall's shims directory by convention (Master Plan 12.2 / C13).
		if strings.EqualFold(filepath.Base(filepath.Clean(d)), "shims") {
			continue
		}
		kept = append(kept, d)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func normalizeToolKey(tool string) string {
	s := strings.TrimSpace(tool)
	if s == "" {
		return ""
	}
	base := filepath.Base(s)
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".bat")
	return strings.ToLower(base)
}

func buildExcludeSet(dirs []string, selfPath string) map[string]struct{} {
	set := make(map[string]struct{})
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		if abs, err := filepath.Abs(d); err == nil {
			set[filepath.Clean(abs)] = struct{}{}
			if eval, err := filepath.EvalSymlinks(abs); err == nil {
				set[filepath.Clean(eval)] = struct{}{}
			}
		}
	}
	for _, d := range dirs {
		add(d)
	}
	if selfPath != "" {
		add(filepath.Dir(selfPath))
		if eval, err := filepath.EvalSymlinks(selfPath); err == nil {
			add(filepath.Dir(eval))
		}
	}
	return set
}

func isDirExcluded(dir string, excluded map[string]struct{}) bool {
	if len(excluded) == 0 {
		return false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	clean := filepath.Clean(abs)
	if _, ok := excluded[clean]; ok {
		return true
	}
	if eval, err := filepath.EvalSymlinks(clean); err == nil {
		if _, ok := excluded[filepath.Clean(eval)]; ok {
			return true
		}
	}
	return false
}

func lookupEnv(env []string, key string) string {
	if env == nil {
		return os.Getenv(key)
	}
	prefix := key + "="
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, prefix); ok {
			return after
		}
	}
	return ""
}
