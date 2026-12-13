package node

import (
	"context"
	"encoding/json"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/nodes"
)

// CmdRunner executes a host command during capability or LaunchAgent probing (injectable for tests).
type CmdRunner func(ctx context.Context, env []string, name string, args ...string) ([]byte, error)

// DefaultCmdRunner executes a host command with optional environment overrides.
func DefaultCmdRunner(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = env
	}
	return cmd.CombinedOutput()
}

// ResourceSample is one point-in-time snapshot of node host resources and local activity.
type ResourceSample struct {
	Resources  *v1.NodeResources
	Disk       DiskStat
	UserActive bool
}

// ProbeResult is the full result of probing host OS, capabilities, resources, and toolchains.
type ProbeResult struct {
	OS               string
	OSVersion        string
	Arch             string
	Capabilities     []string
	Resources        *v1.NodeResources
	Disk             DiskStat
	UserActive       bool
	ToolchainEntries []buildrun.ToolchainEntry
}

// Prober probes node capabilities and host resources.
type Prober interface {
	Probe(ctx context.Context, homeDir string) (ProbeResult, error)
	SampleResources(ctx context.Context, homeDir string) (ResourceSample, error)
}

// DeriveReadyKinds returns the job kinds this node advertises in NodeReady based on its probed
// capabilities and local signing authorization (R9, R27, Dev Plan §20.5).
// Hub-only kinds (`upload`, `maintenance`, `devinfo_verify`) are NEVER advertised.
func DeriveReadyKinds(caps []string, trustedSigning bool, signerConfigured bool) []v1.JobKind {
	kinds := []v1.JobKind{
		v1.JobKind_JOB_KIND_COMPILE,
		v1.JobKind_JOB_KIND_TEST,
		v1.JobKind_JOB_KIND_PACKAGE,
		v1.JobKind_JOB_KIND_PACKAGE_PREVIEW,
	}

	isLinux := false
	hasSimOrEmu := false
	hasWindows := false
	for _, raw := range caps {
		low := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case strings.HasPrefix(low, "os:linux"):
			isLinux = true
		case strings.HasPrefix(low, "sim:"), strings.HasPrefix(low, "android-emulator:"):
			hasSimOrEmu = true
		case low == "windows:msbuild", strings.HasPrefix(low, "os:windows"):
			hasWindows = true
		}
	}

	if hasSimOrEmu {
		kinds = append(kinds, v1.JobKind_JOB_KIND_UI_TEST)
	}
	if hasWindows {
		kinds = append(kinds, v1.JobKind_JOB_KIND_WINDOWS)
	}
	if trustedSigning && signerConfigured && !isLinux {
		kinds = append(kinds,
			v1.JobKind_JOB_KIND_RELEASE,
			v1.JobKind_JOB_KIND_SIGNING_MAINTENANCE,
		)
	}
	return kinds
}

// BuildSynthesizedLock merges probed local toolchain installations with an optional explicit
// ToolchainLock so `buildrun.Executor` can honor `JobSpec.ToolchainPins` on a member Mac without
// requiring a hub-side `ops/toolchains.lock.yaml` copy.
func BuildSynthesizedLock(entries []buildrun.ToolchainEntry, base *buildrun.ToolchainLock) *buildrun.ToolchainLock {
	if len(entries) == 0 {
		return base
	}
	merged := &buildrun.ToolchainLock{
		Tools:    make(map[string]buildrun.ToolchainEntry),
		Versions: make(map[string]map[string]buildrun.ToolchainEntry),
	}
	if base != nil {
		merged.Version = base.Version
		for k, v := range base.Tools {
			merged.Tools[k] = v
		}
		merged.Toolchains = append(merged.Toolchains, base.Toolchains...)
		for k, byVer := range base.Versions {
			merged.Versions[k] = make(map[string]buildrun.ToolchainEntry, len(byVer))
			for ver, e := range byVer {
				merged.Versions[k][ver] = e
			}
		}
	}
	for _, e := range entries {
		name := strings.ToLower(strings.TrimSpace(e.Name))
		if name == "" {
			continue
		}
		merged.Toolchains = append(merged.Toolchains, e)
		if e.Version != "" {
			if merged.Versions[name] == nil {
				merged.Versions[name] = make(map[string]buildrun.ToolchainEntry)
			}
			if _, exists := merged.Versions[name][e.Version]; !exists {
				merged.Versions[name][e.Version] = e
			}
		}
		if _, exists := merged.Tools[name]; !exists {
			merged.Tools[name] = e
		}
	}
	return merged
}

var (
	reXcodeVer   = regexp.MustCompile(`(?m)^Xcode\s+([0-9]+(?:\.[0-9]+)*)`)
	reGoVer      = regexp.MustCompile(`go([0-9]+\.[0-9]+)(?:\.[0-9]+)?`)
	reSwiftVer   = regexp.MustCompile(`(?i)Swift version\s+([0-9]+\.[0-9]+)(?:\.[0-9]+)?`)
	reNodeVer    = regexp.MustCompile(`v?([0-9]+)(?:\.[0-9]+)*`)
	reJavaHomeV  = regexp.MustCompile(`(?m)^\s*([0-9]+)(?:\.[0-9._-]+)?\s*\(`)
	reAndroidAPI = regexp.MustCompile(`platforms;android-([0-9]+)`)
	reAVDTarget  = regexp.MustCompile(`(?i)android-([0-9]+)`)
	reDotnetSDK  = regexp.MustCompile(`(?m)^([0-9]+)\.[0-9]+\.[0-9]+`)
	reHIDIdle    = regexp.MustCompile(`"HIDIdleTime"\s*=\s*([0-9]+)`)
)

// ParseXcodeVersion extracts the version string (e.g. "27.2") from `xcodebuild -version`.
func ParseXcodeVersion(out string) string {
	m := reXcodeVer.FindStringSubmatch(out)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}

type simctlRuntimesPayload struct {
	Runtimes []struct {
		Name        string `json:"name"`
		Identifier  string `json:"identifier"`
		Version     string `json:"version"`
		Platform    string `json:"platform"`
		IsAvailable bool   `json:"isAvailable"`
	} `json:"runtimes"`
}

// ParseSimctlRuntimes parses `xcrun simctl list runtimes -j` into `sim:<Platform>-<Major>`
// capabilities (Dev Plan §20.5), filtering strictly to available runtimes.
func ParseSimctlRuntimes(raw []byte) []string {
	var payload simctlRuntimesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var caps []string
	for _, rt := range payload.Runtimes {
		if !rt.IsAvailable {
			continue
		}
		plat := strings.TrimSpace(rt.Platform)
		if plat == "" {
			switch {
			case strings.Contains(rt.Identifier, "iOS-"), strings.HasPrefix(rt.Name, "iOS "):
				plat = "iOS"
			case strings.Contains(rt.Identifier, "tvOS-"), strings.HasPrefix(rt.Name, "tvOS "):
				plat = "tvOS"
			case strings.Contains(rt.Identifier, "watchOS-"), strings.HasPrefix(rt.Name, "watchOS "):
				plat = "watchOS"
			case strings.Contains(rt.Identifier, "visionOS-"), strings.HasPrefix(rt.Name, "visionOS "):
				plat = "visionOS"
			}
		}
		if plat == "" {
			continue
		}
		major := majorVersionPart(rt.Version)
		if major == "" {
			continue
		}
		capStr := "sim:" + plat + "-" + major
		if !nodes.ValidateCapability(capStr) {
			continue
		}
		key := strings.ToLower(capStr)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		caps = append(caps, capStr)
	}
	sort.Strings(caps)
	return caps
}

// ParseSDKManagerPackages parses `sdkmanager --list_installed` into `android-sdk:<api>` capabilities.
func ParseSDKManagerPackages(out string) []string {
	matches := reAndroidAPI.FindAllStringSubmatch(out, -1)
	seen := make(map[string]struct{})
	var caps []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		capStr := "android-sdk:" + m[1]
		if _, dup := seen[capStr]; dup {
			continue
		}
		seen[capStr] = struct{}{}
		caps = append(caps, capStr)
	}
	sort.Strings(caps)
	return caps
}

// ParseAVDConfigAPI extracts the Android API level from an AVD `config.ini` or `<avd>.ini` file.
func ParseAVDConfigAPI(content string) string {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		low := strings.ToLower(line)
		if strings.HasPrefix(low, "target=") || strings.HasPrefix(low, "image.sysdir.1=") {
			if m := reAVDTarget.FindStringSubmatch(line); len(m) >= 2 {
				return m[1]
			}
		}
	}
	return ""
}

// ParseJavaHomeV parses `/usr/libexec/java_home -V` output into `jdk:<major>` capabilities.
func ParseJavaHomeV(out string) []string {
	matches := reJavaHomeV.FindAllStringSubmatch(out, -1)
	seen := make(map[string]struct{})
	var caps []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		major := m[1]
		if major == "1" {
			continue
		}
		capStr := "jdk:" + major
		if _, dup := seen[capStr]; dup {
			continue
		}
		seen[capStr] = struct{}{}
		caps = append(caps, capStr)
	}
	sort.Strings(caps)
	return caps
}

// ParseGoVersion parses `go version` output into `<major>.<minor>` (e.g. "1.26").
func ParseGoVersion(out string) string {
	m := reGoVer.FindStringSubmatch(out)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// ParseSwiftVersion parses `swift --version` output into `<major>.<minor>` (e.g. "6.2").
func ParseSwiftVersion(out string) string {
	m := reSwiftVer.FindStringSubmatch(out)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// ParseNodeVersion parses `node -v` output into major version (e.g. "24").
func ParseNodeVersion(out string) string {
	m := reNodeVer.FindStringSubmatch(strings.TrimSpace(out))
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// ParseDotnetSDKs parses `dotnet --list-sdks` into `dotnet:<major>` capabilities.
func ParseDotnetSDKs(out string) []string {
	matches := reDotnetSDK.FindAllStringSubmatch(out, -1)
	seen := make(map[string]struct{})
	var caps []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		capStr := "dotnet:" + m[1]
		if _, dup := seen[capStr]; dup {
			continue
		}
		seen[capStr] = struct{}{}
		caps = append(caps, capStr)
	}
	sort.Strings(caps)
	return caps
}

// ParseHIDIdleSeconds parses macOS `ioreg -c IOHIDSystem` output for console HID idle time in seconds.
func ParseHIDIdleSeconds(out string) (float64, bool) {
	m := reHIDIdle.FindStringSubmatch(out)
	if len(m) < 2 {
		return 0, false
	}
	ns, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || ns < 0 {
		return 0, false
	}
	return float64(ns) / float64(time.Second), true
}

func majorVersionPart(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	parts := strings.Split(v, ".")
	if len(parts) == 0 {
		return ""
	}
	if _, err := strconv.Atoi(parts[0]); err != nil {
		return ""
	}
	return parts[0]
}
