package winbuild

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

// CmdRunner executes a host command during toolchain probing (injectable for deterministic tests).
type CmdRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultProbeCmdRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// WindowsToolchainReport summarizes installed Windows build toolchains detected by WindowsProber.
type WindowsToolchainReport struct {
	OS              string   `json:"os"`
	Arch            string   `json:"arch"`
	VSInstallPath   string   `json:"vs_install_path,omitempty"`
	VSVersion       string   `json:"vs_version,omitempty"`
	MSBuildPath     string   `json:"msbuild_path,omitempty"`
	MSBuildVersion  string   `json:"msbuild_version,omitempty"`
	DotNetSDKs      []string `json:"dotnet_sdks,omitempty"`
	WindowsSDKs     []string `json:"windows_sdks,omitempty"`
	WindowsAppSDK   bool     `json:"windows_app_sdk"`
	MakeAppxPath    string   `json:"makeappx_path,omitempty"`
	SignToolPath    string   `json:"signtool_path,omitempty"`
	GitVersion      string   `json:"git_version,omitempty"`
	Capabilities    []string `json:"capabilities"`
	MissingRequired []string `json:"missing_required,omitempty"`
}

// WindowsProber inspects Visual Studio Build Tools (`vswhere`), MSBuild, Windows App SDK /
// Windows SDK (`makeappx.exe`), `.NET LTS` SDKs (`dotnet --list-sdks`), `signtool.exe`, and `git`
// to advertise canonical capabilities (`os:windows`, `arch:<arch>`, `windows:msbuild`,
// `windows:msix`, `windows-sdk:<ver>`, `dotnet:<major>`) per Dev Plan §20.11 & WP-118.
type WindowsProber struct {
	RunCmd   CmdRunner
	LookPath func(file string) (string, error)
	StatPath func(path string) (os.FileInfo, error)
	ReadDir  func(dir string) ([]os.DirEntry, error)
	Getenv   func(key string) string
	Arch     string
}

func (p *WindowsProber) runCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	if p.RunCmd != nil {
		return p.RunCmd(ctx, name, args...)
	}
	return defaultProbeCmdRunner(ctx, name, args...)
}

func (p *WindowsProber) lookPath(file string) (string, error) {
	if p.LookPath != nil {
		return p.LookPath(file)
	}
	return exec.LookPath(file)
}

func (p *WindowsProber) statPath(path string) (os.FileInfo, error) {
	if p.StatPath != nil {
		return p.StatPath(path)
	}
	return os.Stat(path)
}

func (p *WindowsProber) readDir(dir string) ([]os.DirEntry, error) {
	if p.ReadDir != nil {
		return p.ReadDir(dir)
	}
	return os.ReadDir(dir)
}

func (p *WindowsProber) getenv(key string) string {
	if p.Getenv != nil {
		return p.Getenv(key)
	}
	return os.Getenv(key)
}

var (
	reDotnetSDKLine   = regexp.MustCompile(`(?m)^([0-9]+)\.[0-9]+\.[0-9]+`)
	reMSBuildVersion  = regexp.MustCompile(`([0-9]+\.[0-9]+(?:\.[0-9]+)*)`)
	reWinSDKDir       = regexp.MustCompile(`^10\.0\.([0-9]+)\.[0-9]+$`)
	reJavaVersionLine = regexp.MustCompile(`(?i)version\s+"?([0-9]+)(?:\.[0-9._-]+)?"?`)
	reAndroidPlatform = regexp.MustCompile(`platforms;android-([0-9]+)`)
	reAndroidDirAPI   = regexp.MustCompile(`^android-([0-9]+)$`)
	reGoVersionLine   = regexp.MustCompile(`go([0-9]+\.[0-9]+)(?:\.[0-9]+)?`)
)

// Probe detects installed Windows build tools and produces normalized Guild Hall capabilities.
func (p *WindowsProber) Probe(ctx context.Context) WindowsToolchainReport {
	arch := strings.TrimSpace(p.Arch)
	if arch == "" {
		arch = runtime.GOARCH
	}

	rep := WindowsToolchainReport{
		OS:   "windows",
		Arch: arch,
	}
	caps := []string{
		"os:windows",
		"arch:" + arch,
	}

	// 1. Visual Studio Build Tools via vswhere.exe.
	vswherePath := p.findVSWhere()
	if vswherePath != "" {
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := p.runCmd(tctx, vswherePath,
			"-latest", "-products", "*",
			"-requires", "Microsoft.Component.MSBuild",
			"-property", "installationPath")
		cancel()
		if err == nil {
			rep.VSInstallPath = firstNonEmptyLine(string(out))
		}
		tctx2, cancel2 := context.WithTimeout(ctx, 5*time.Second)
		vout, verr := p.runCmd(tctx2, vswherePath,
			"-latest", "-products", "*",
			"-requires", "Microsoft.Component.MSBuild",
			"-property", "installationVersion")
		cancel2()
		if verr == nil {
			rep.VSVersion = firstNonEmptyLine(string(vout))
		}
	}

	// 2. MSBuild (inside VS installation or on PATH).
	if msb := p.findMSBuild(rep.VSInstallPath); msb != "" {
		rep.MSBuildPath = msb
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := p.runCmd(tctx, msb, "-nologo", "-version")
		cancel()
		if err == nil {
			rep.MSBuildVersion = parseMSBuildVersion(string(out))
			caps = append(caps, "windows:msbuild")
		} else if rep.VSInstallPath != "" {
			// vswhere already confirmed Microsoft.Component.MSBuild.
			caps = append(caps, "windows:msbuild")
		}
	} else {
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if out, err := p.runCmd(tctx, "msbuild", "-nologo", "-version"); err == nil {
			rep.MSBuildPath = "msbuild"
			rep.MSBuildVersion = parseMSBuildVersion(string(out))
			caps = append(caps, "windows:msbuild")
		}
		cancel()
	}

	// 3. .NET LTS SDKs (`dotnet --list-sdks`).
	{
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := p.runCmd(tctx, "dotnet", "--list-sdks")
		cancel()
		if err == nil {
			sdks := ParseDotNetSDKMajors(string(out))
			rep.DotNetSDKs = sdks
			for _, major := range sdks {
				caps = append(caps, "dotnet:"+major)
			}
		}
	}

	// 4. Windows SDK & Windows App SDK / MSIX (`makeappx.exe`, `Windows Kits\10\bin`).
	sdkVersions, makeAppx, signTool := p.probeWindowsKits(arch)
	rep.WindowsSDKs = sdkVersions
	for _, v := range sdkVersions {
		caps = append(caps, "windows-sdk:"+v)
	}
	if makeAppx == "" {
		if found, err := p.lookPath("makeappx.exe"); err == nil {
			makeAppx = found
		} else if found, err := p.lookPath("makeappx"); err == nil {
			makeAppx = found
		}
	}
	if makeAppx != "" {
		rep.MakeAppxPath = makeAppx
		rep.WindowsAppSDK = true
		caps = append(caps, "windows:msix")
	}
	if signTool == "" {
		if found, err := p.lookPath("signtool.exe"); err == nil {
			signTool = found
		} else if found, err := p.lookPath("signtool"); err == nil {
			signTool = found
		}
	}
	if signTool != "" {
		rep.SignToolPath = signTool
		caps = append(caps, "windows:signtool")
	}

	// Check explicit Windows App SDK workload indicator when VS is installed.
	if !rep.WindowsAppSDK && rep.VSInstallPath != "" {
		// Check if Windows App SDK NuGet or VS workload folder exists.
		if p.hasWindowsAppSDK(rep.VSInstallPath) {
			rep.WindowsAppSDK = true
		}
	}

	// 5. Git.
	{
		tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, err := p.runCmd(tctx, "git", "--version")
		cancel()
		if err == nil {
			rep.GitVersion = firstNonEmptyLine(string(out))
		}
	}

	rep.Capabilities = SanitizeCapabilities(caps)
	if !containsCap(rep.Capabilities, "windows:msbuild") {
		rep.MissingRequired = append(rep.MissingRequired, "windows:msbuild")
	}
	if len(rep.DotNetSDKs) == 0 {
		rep.MissingRequired = append(rep.MissingRequired, "dotnet")
	}
	return rep
}

func (p *WindowsProber) findVSWhere() string {
	candidates := []string{}
	if pf86 := strings.TrimSpace(p.getenv("ProgramFiles(x86)")); pf86 != "" {
		candidates = append(candidates, filepath.Join(pf86, "Microsoft Visual Studio", "Installer", "vswhere.exe"))
	}
	candidates = append(candidates, `C:\Program Files (x86)\Microsoft Visual Studio\Installer\vswhere.exe`)
	for _, c := range candidates {
		if fi, err := p.statPath(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	if lp, err := p.lookPath("vswhere.exe"); err == nil {
		return lp
	}
	if lp, err := p.lookPath("vswhere"); err == nil {
		return lp
	}
	return ""
}

func (p *WindowsProber) findMSBuild(vsInstall string) string {
	if vsInstall != "" {
		for _, sub := range []string{
			filepath.Join(vsInstall, "MSBuild", "Current", "Bin", "amd64", "MSBuild.exe"),
			filepath.Join(vsInstall, "MSBuild", "Current", "Bin", "arm64", "MSBuild.exe"),
			filepath.Join(vsInstall, "MSBuild", "Current", "Bin", "MSBuild.exe"),
		} {
			if fi, err := p.statPath(sub); err == nil && !fi.IsDir() {
				return sub
			}
		}
	}
	for _, name := range []string{"msbuild.exe", "MSBuild.exe", "msbuild"} {
		if lp, err := p.lookPath(name); err == nil {
			return lp
		}
	}
	return ""
}

func (p *WindowsProber) probeWindowsKits(arch string) (sdks []string, makeAppx, signTool string) {
	kitsRoots := []string{}
	if pf86 := strings.TrimSpace(p.getenv("ProgramFiles(x86)")); pf86 != "" {
		kitsRoots = append(kitsRoots, filepath.Join(pf86, "Windows Kits", "10", "bin"))
	}
	if envRoot := strings.TrimSpace(p.getenv("WindowsSdkDir")); envRoot != "" {
		kitsRoots = append(kitsRoots, filepath.Join(envRoot, "bin"))
	}
	kitsRoots = append(kitsRoots, `C:\Program Files (x86)\Windows Kits\10\bin`)

	kitArch := "x64"
	if strings.EqualFold(arch, "arm64") {
		kitArch = "arm64"
	}

	seen := make(map[string]struct{})
	for _, binRoot := range kitsRoots {
		entries, err := p.readDir(binRoot)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			if !reWinSDKDir.MatchString(name) {
				continue
			}
			if _, dup := seen[name]; !dup {
				seen[name] = struct{}{}
				sdks = append(sdks, name)
			}
			for _, archDir := range []string{kitArch, "x64", "arm64"} {
				if makeAppx == "" {
					cand := filepath.Join(binRoot, name, archDir, "makeappx.exe")
					if fi, serr := p.statPath(cand); serr == nil && !fi.IsDir() {
						makeAppx = cand
					}
				}
				if signTool == "" {
					cand := filepath.Join(binRoot, name, archDir, "signtool.exe")
					if fi, serr := p.statPath(cand); serr == nil && !fi.IsDir() {
						signTool = cand
					}
				}
			}
		}
	}
	sort.Strings(sdks)
	return sdks, makeAppx, signTool
}

func (p *WindowsProber) hasWindowsAppSDK(vsInstall string) bool {
	if strings.TrimSpace(p.getenv("WindowsAppSDKDir")) != "" {
		return true
	}
	cand := filepath.Join(vsInstall, "Common7", "IDE", "Extensions", "Microsoft", "WindowsAppSDK")
	if fi, err := p.statPath(cand); err == nil && fi.IsDir() {
		return true
	}
	return false
}

// LinuxAndroidReport summarizes installed Linux Android-only node toolchains (WP-190 step 2, Dev Plan §20.20).
type LinuxAndroidReport struct {
	OS           string   `json:"os"`
	Arch         string   `json:"arch"`
	JDKMajors    []string `json:"jdk_majors,omitempty"`
	AndroidAPIs  []string `json:"android_apis,omitempty"`
	GoVersion    string   `json:"go_version,omitempty"`
	Capabilities []string `json:"capabilities"`
}

// LinuxAndroidProber probes JDK (e.g. JDK 21) and Android SDK command-line tools on Linux nodes
// (Android-only builds, NO emulator advertised per WP-190 step 2).
type LinuxAndroidProber struct {
	RunCmd  CmdRunner
	ReadDir func(dir string) ([]os.DirEntry, error)
	Getenv  func(key string) string
	Arch    string
}

func (p *LinuxAndroidProber) runCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	if p.RunCmd != nil {
		return p.RunCmd(ctx, name, args...)
	}
	return defaultProbeCmdRunner(ctx, name, args...)
}

func (p *LinuxAndroidProber) readDir(dir string) ([]os.DirEntry, error) {
	if p.ReadDir != nil {
		return p.ReadDir(dir)
	}
	return os.ReadDir(dir)
}

func (p *LinuxAndroidProber) getenv(key string) string {
	if p.Getenv != nil {
		return p.Getenv(key)
	}
	return os.Getenv(key)
}

// Probe inspects JDK, Android SDK command-line tools (platforms/android-*), and Go on Linux.
func (p *LinuxAndroidProber) Probe(ctx context.Context) LinuxAndroidReport {
	arch := strings.TrimSpace(p.Arch)
	if arch == "" {
		arch = runtime.GOARCH
	}
	rep := LinuxAndroidReport{
		OS:   "linux",
		Arch: arch,
	}
	caps := []string{
		"os:linux",
		"arch:" + arch,
		"gui:no",
	}

	// 1. JDK (`java -version`).
	{
		tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, err := p.runCmd(tctx, "java", "-version")
		cancel()
		if err == nil {
			if major := ParseJavaVersionMajor(string(out)); major != "" {
				rep.JDKMajors = []string{major}
				caps = append(caps, "jdk:"+major)
			}
		}
	}

	// 2. Android SDK (`sdkmanager --list_installed` + ANDROID_HOME/platforms scan).
	apiSeen := make(map[string]struct{})
	addAPI := func(api string) {
		if api == "" {
			return
		}
		if _, dup := apiSeen[api]; dup {
			return
		}
		apiSeen[api] = struct{}{}
		rep.AndroidAPIs = append(rep.AndroidAPIs, api)
		caps = append(caps, "android-sdk:"+api)
	}

	{
		tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		out, err := p.runCmd(tctx, "sdkmanager", "--list_installed")
		cancel()
		if err == nil {
			for _, api := range ParseSDKManagerAPIs(string(out)) {
				addAPI(api)
			}
		}
	}
	for _, envVar := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		sdkRoot := strings.TrimSpace(p.getenv(envVar))
		if sdkRoot == "" {
			continue
		}
		if entries, err := p.readDir(filepath.Join(sdkRoot, "platforms")); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				if m := reAndroidDirAPI.FindStringSubmatch(e.Name()); len(m) >= 2 {
					addAPI(m[1])
				}
			}
		}
	}
	sort.Strings(rep.AndroidAPIs)

	// 3. Optional Go version.
	{
		tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, err := p.runCmd(tctx, "go", "version")
		cancel()
		if err == nil {
			if m := reGoVersionLine.FindStringSubmatch(string(out)); len(m) >= 2 {
				rep.GoVersion = m[1]
				caps = append(caps, "go:"+m[1])
			}
		}
	}

	rep.Capabilities = SanitizeCapabilities(caps)
	return rep
}

// ParseDotNetSDKMajors extracts deduplicated sorted major versions from `dotnet --list-sdks`.
func ParseDotNetSDKMajors(out string) []string {
	matches := reDotnetSDKLine.FindAllStringSubmatch(out, -1)
	seen := make(map[string]struct{})
	var majors []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		if _, dup := seen[m[1]]; dup {
			continue
		}
		seen[m[1]] = struct{}{}
		majors = append(majors, m[1])
	}
	sort.Strings(majors)
	return majors
}

// ParseJavaVersionMajor extracts the major JDK version (e.g. "21") from `java -version` output.
func ParseJavaVersionMajor(out string) string {
	m := reJavaVersionLine.FindStringSubmatch(out)
	if len(m) < 2 || m[1] == "1" {
		return ""
	}
	return m[1]
}

// ParseSDKManagerAPIs extracts Android API levels (e.g. "36") from `sdkmanager --list_installed`.
func ParseSDKManagerAPIs(out string) []string {
	matches := reAndroidPlatform.FindAllStringSubmatch(out, -1)
	seen := make(map[string]struct{})
	var apis []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		if _, dup := seen[m[1]]; dup {
			continue
		}
		seen[m[1]] = struct{}{}
		apis = append(apis, m[1])
	}
	sort.Strings(apis)
	return apis
}

func parseMSBuildVersion(out string) string {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if m := reMSBuildVersion.FindStringSubmatch(line); len(m) >= 2 {
			return m[1]
		}
	}
	return ""
}

// ValidateCapability verifies Dev Plan §20.5 capability token grammar (`key:value`).
func ValidateCapability(capStr string) bool {
	k, v, ok := strings.Cut(strings.TrimSpace(capStr), ":")
	if !ok || k == "" || v == "" {
		return false
	}
	if k[0] < 'a' || k[0] > 'z' {
		return false
	}
	for i := 1; i < len(k); i++ {
		c := k[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// SanitizeCapabilities filters to valid `key:value` tokens and deduplicates case-insensitively.
func SanitizeCapabilities(raw []string) []string {
	if len(raw) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, c := range raw {
		trimmed := strings.TrimSpace(c)
		if !ValidateCapability(trimmed) {
			continue
		}
		low := strings.ToLower(trimmed)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func containsCap(caps []string, want string) bool {
	for _, c := range caps {
		if strings.EqualFold(c, want) {
			return true
		}
	}
	return false
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}
