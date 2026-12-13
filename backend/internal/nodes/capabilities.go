package nodes

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
)

// ValidateCapability checks the Dev Plan §20.5 capability grammar:
// `key:value` where key = [a-z][a-z0-9-]* and value = [A-Za-z0-9._-]+.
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

// SanitizeCapabilities deduplicates and trims capability strings, keeping valid `key:value` tokens.
func SanitizeCapabilities(raw []string) []string {
	if len(raw) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || !ValidateCapability(trimmed) {
			continue
		}
		key := strings.ToLower(trimmed)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// NodeEffectiveCapabilities returns the full capability set advertised by a node (including os:*
// and arch:* derived from node metadata, plus capabilities and labels).
func NodeEffectiveCapabilities(n NodeRecord) []string {
	out := make([]string, 0, len(n.Capabilities)+len(n.Meta.Labels)+2)
	if n.OS != "" {
		out = append(out, "os:"+strings.ToLower(strings.TrimSpace(n.OS)))
	}
	if n.Arch != "" {
		out = append(out, "arch:"+strings.ToLower(strings.TrimSpace(n.Arch)))
	}
	out = append(out, n.Capabilities...)
	out = append(out, n.Meta.Labels...)
	return out
}

// CapabilitiesCover reports whether `have` satisfies requirement `req` (Dev Plan §20.5).
// Supports:
//   - exact match (`xcode:27.2`, `sim:iOS-27`, `android-emulator:api-36`, `windows:msbuild`)
//   - numeric/semver lower-bound comparison (`jdk:>=21`, `xcode:>=27.0`)
//   - hierarchical family match (`sim:iOS-27` covers `sim:iOS`, `xcode:27.2` covers `xcode`,
//     while `sim:iOS-26` does NOT cover `sim:iOS-27`).
func CapabilitiesCover(have []string, req string) bool {
	want := strings.ToLower(strings.TrimSpace(req))
	if want == "" {
		return true
	}

	// Lower-bound version match `key:>=ver` (Dev Plan §20.5).
	if wantKey, rest, ok := strings.Cut(want, ":>="); ok && wantKey != "" && rest != "" {
		for _, raw := range have {
			hk, hv, hok := strings.Cut(strings.ToLower(strings.TrimSpace(raw)), ":")
			if !hok || hk != wantKey {
				continue
			}
			if compareVersionStrings(hv, rest) >= 0 {
				return true
			}
		}
		return false
	}

	wantFam, wantVer := splitCapFamily(want)
	for _, raw := range have {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h == "" {
			continue
		}
		if h == want {
			return true
		}
		// Hierarchical prefix match: e.g. have "sim:ios-27" covers "sim:ios",
		// have "os:macos-26.6" covers "os:macos", have "xcode:27.2" covers "xcode".
		if strings.HasPrefix(h, want+":") || strings.HasPrefix(h, want+"-") || strings.HasPrefix(h, want+".") {
			return true
		}
		hFam, hVer := splitCapFamily(h)
		if hFam == wantFam && hVer != "" && wantVer != "" {
			if hVer == wantVer || strings.HasPrefix(hVer, wantVer+".") {
				return true
			}
		}
	}
	return false
}

// HasExactCapability checks for an exact case-insensitive `key:value` match (used for toolchain pins).
func HasExactCapability(have []string, key, value string) bool {
	want := strings.ToLower(strings.TrimSpace(key)) + ":" + strings.ToLower(strings.TrimSpace(value))
	for _, raw := range have {
		if strings.ToLower(strings.TrimSpace(raw)) == want {
			return true
		}
	}
	return false
}

// NodeMatchesDispatch strictly validates whether `node` is permitted and capable of executing `req`.
// Enforces:
//   - Never dispatch hub-only jobs (`upload`, `maintenance`, `devinfo_verify`) to any node (R9, §0.2).
//   - Never dispatch signing jobs unless `trusted_signing=true`, non-Linux, and age recipient present (R9).
//   - Node must advertise the job's Kind when explicit kinds are set (`NodeReady.Kinds` / `PinnedKinds`).
//   - Windows jobs require `windows:msbuild` or `os:windows`.
//   - All `req.Requires` capabilities must be covered by the node's advertised capabilities.
//   - All `req.ToolchainPins` must match an exact capability advertised by the node (§20.5).
func NodeMatchesDispatch(node NodeRecord, req DispatchRequest) error {
	kind := buildq.NormalizeKind(req.Kind)
	if !kind.Valid() {
		return invalidArg(fmt.Sprintf("invalid build job kind %q", req.Kind))
	}
	// R9 / Dev Plan §0.2 item 19: upload, maintenance, and devinfo_verify NEVER run on any node.
	if kind.IsHubOnly() {
		return wrapWire(ErrSigningNotAllowed, fmt.Sprintf("job kind %q is hub-only and never runs on a build node", kind), nil)
	}
	// R9: signing jobs run only on nodes explicitly marked trusted_signing (and never on Linux).
	needsSigning := req.NeedsSigning || kind == buildq.KindRelease || kind == buildq.KindSigningMaintenance
	if needsSigning {
		if node.OS == OSLinux {
			return wrapWire(ErrSigningNotAllowed, "linux build nodes cannot execute signing jobs", nil)
		}
		if !node.TrustedSigning {
			return wrapWire(ErrSigningNotAllowed, fmt.Sprintf("node %q is not marked trusted_signing", node.Name), nil)
		}
		if node.Meta.MissingAgeRecipient {
			return wrapWire(ErrSigningNotAllowed, fmt.Sprintf("node %q lacks a registered devinfo age recipient", node.Name), nil)
		}
	}

	// Kind advertisement enforcement (R27 / WP-115 Acceptance: a node never receives a job of a kind
	// it did not advertise).
	effectiveKinds := node.EffectiveKinds()
	if len(effectiveKinds) > 0 {
		matched := false
		for _, k := range effectiveKinds {
			if buildq.NormalizeKind(k) == kind {
				matched = true
				break
			}
		}
		if !matched {
			return wrapWire(ErrCapabilityMismatch,
				fmt.Sprintf("node %q did not advertise job kind %q", node.Name, kind), nil)
		}
	}

	have := NodeEffectiveCapabilities(node)

	// Windows jobs always require a Windows node advertising windows:msbuild / os:windows.
	if kind == buildq.KindWindows {
		if !CapabilitiesCover(have, "windows:msbuild") && !CapabilitiesCover(have, "os:windows") {
			return wrapWire(ErrCapabilityMismatch,
				fmt.Sprintf("node %q does not advertise windows:msbuild for windows job", node.Name), nil)
		}
	}

	// Verify all required capabilities.
	for _, r := range req.Requires {
		if !CapabilitiesCover(have, r) {
			return wrapWire(ErrCapabilityMismatch,
				fmt.Sprintf("node %q missing required capability %q", node.Name, r), nil)
		}
	}

	// Verify exact toolchain pins (Dev Plan §20.5).
	for k, v := range req.ToolchainPins {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			continue
		}
		if !HasExactCapability(node.Capabilities, k, v) {
			return wrapWire(ErrCapabilityMismatch,
				fmt.Sprintf("node %q missing exact toolchain pin %s:%s", node.Name, k, v), nil)
		}
	}

	return nil
}

func splitCapFamily(c string) (family, ver string) {
	if strings.HasPrefix(c, "windows:") {
		return c, ""
	}
	if strings.HasPrefix(c, "os:") {
		rest := strings.TrimPrefix(c, "os:")
		if idx := strings.IndexByte(rest, '-'); idx > 0 {
			return "os:" + rest[:idx], rest[idx+1:]
		}
		return c, ""
	}
	if strings.HasPrefix(c, "sim:") {
		rest := strings.TrimPrefix(c, "sim:")
		if idx := strings.IndexByte(rest, '-'); idx > 0 {
			return "sim:" + rest[:idx], rest[idx+1:]
		}
		return c, ""
	}
	if idx := strings.IndexByte(c, ':'); idx > 0 {
		return c[:idx], c[idx+1:]
	}
	return c, ""
}

// compareVersionStrings compares dotted numeric version strings (e.g. "27.2" vs "27.0", "21" vs "17").
// Returns -1 if a < b, 0 if a == b, +1 if a > b.
func compareVersionStrings(a, b string) int {
	aParts := strings.Split(strings.TrimPrefix(a, "v"), ".")
	bParts := strings.Split(strings.TrimPrefix(b, "v"), ".")
	maxLen := len(aParts)
	if len(bParts) > maxLen {
		maxLen = len(bParts)
	}
	for i := 0; i < maxLen; i++ {
		var ai, bi int
		var aStr, bStr string
		if i < len(aParts) {
			aStr = aParts[i]
		}
		if i < len(bParts) {
			bStr = bParts[i]
		}
		aNum, aErr := strconv.Atoi(aStr)
		bNum, bErr := strconv.Atoi(bStr)
		if aErr == nil && bErr == nil {
			ai, bi = aNum, bNum
			if ai < bi {
				return -1
			}
			if ai > bi {
				return 1
			}
			continue
		}
		if aStr < bStr {
			return -1
		}
		if aStr > bStr {
			return 1
		}
	}
	return 0
}
