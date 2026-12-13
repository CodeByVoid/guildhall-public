package buildq

import (
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/limits"
)

// ClassifyOverrides carries optional project-level overrides from guild.yaml (Dev Plan §19.6, R7, R25).
type ClassifyOverrides struct {
	// KindClasses maps a JobKind to an explicit ResourceClass (`build.classes.<kind>`).
	KindClasses map[Kind]ResourceClass
	// HeavyCleanBuild elevates clean builds (`xcodebuild clean build`, `gradlew clean assemble*`,
	// `--rerun-tasks`) to heavy (`build.heavy` / `heavy_clean_build: true`).
	HeavyCleanBuild bool
	// HeavyTargets lists command substrings or scheme/target names flagged heavy in `guild.yaml`
	// (`build.heavy`, Master Plan Part 21.7, C12).
	HeavyTargets []string
	// PinToNode maps a job kind to a pinned node ID, node name, or `"any"` (`build.pin.<kind>`, R7, R25).
	PinToNode map[Kind]string
}

// Classification captures the full classifier output for one submitted job (Dev Plan §19.6, §19.16, C12).
type Classification struct {
	Class        ResourceClass
	HeavyType    string
	JobTypeID    string
	Requires     []string
	NodeRequired bool
	IsWindows    bool
	NeedsSigning bool
	PinnedNode   string
}

// ClassifyResourceClass computes a job's resource class from its kind and command string per
// Dev Plan §19.6 and Master Plan Part 20 C12.
//
// Resolution order (first match wins):
//  1. Built-in kind + tool/command rules (e.g. `go build` -> light, `xcodebuild build` -> standard,
//     `xcodebuild test` with simulator destination -> heavy).
//  2. Unknown commands default to `standard` (Dev Plan §19.6 rule 3).
func ClassifyResourceClass(kind Kind, command string) ResourceClass {
	tokens := SplitCommand(command)
	tool, args := extractToolAndArgs(tokens)
	return Classify(kind, tool, args, nil)
}

// Classify computes the resource class from kind, tool name, arguments, and optional guild.yaml
// overrides. The shim never decides resource class; this function is the single classifier (C12).
func Classify(kind Kind, tool string, args []string, overrides *ClassifyOverrides) ResourceClass {
	kind = NormalizeKind(kind)
	normTool := normalizeToolName(tool)
	if normTool == "" && len(args) > 0 {
		normTool, args = extractToolAndArgs(args)
	}

	// 1. Project guild.yaml overrides (Dev Plan §19.6 step 1, Master Plan 21.7).
	if overrides != nil {
		if rc, ok := overrides.KindClasses[kind]; ok && validResourceClass(rc) {
			return rc
		}
		if overrides.HeavyCleanBuild && isCleanBuild(normTool, args) {
			return ClassHeavy
		}
		if len(overrides.HeavyTargets) > 0 && matchesHeavyTarget(normTool, args, overrides.HeavyTargets) {
			return ClassHeavy
		}
	}

	// 2. Always-heavy and always-light kinds (Master Plan C12 table).
	switch kind {
	case KindUITest, KindWindows:
		return ClassHeavy
	case KindMaintenance, KindUpload, KindSigningMaintenance, KindDevinfoVerify:
		return ClassLight
	}

	// 3. Kind + tool/command built-in classification (Dev Plan §19.6, Master Plan C12).
	switch kind {
	case KindCompile, "":
		return classifyCompile(normTool, args)
	case KindTest:
		return classifyTest(normTool, args)
	case KindPackage, KindPackagePreview:
		return classifyPackage(normTool, args)
	case KindRelease:
		if isWindowsTool(normTool) {
			return ClassHeavy
		}
		return ClassStandard
	default:
		return ClassStandard
	}
}

// ClassifyDetail produces the complete classification: resource class, heavy job type,
// job type ID, required capabilities, signing flag, node pin, and 8 GB `node_required` flag.
func ClassifyDetail(
	kind Kind,
	tool string,
	args []string,
	spec *SubmitSpec,
	caps limits.Caps,
	nodeRequiredMap map[string]bool,
) Classification {
	kind = NormalizeKind(kind)
	normTool := normalizeToolName(tool)
	if normTool == "" && len(args) > 0 {
		normTool, args = extractToolAndArgs(args)
	}

	var overrides *ClassifyOverrides
	var projectID, platform, pinnedNode string
	var explicitNodeReq, explicitSigning bool
	var extraRequires []string
	var signing *SigningInfo
	var appKey, channel string
	if spec != nil {
		overrides = spec.Overrides
		projectID = spec.ProjectID
		platform = strings.ToLower(strings.TrimSpace(spec.Platform))
		pinnedNode = strings.TrimSpace(spec.PinnedNode)
		explicitNodeReq = spec.NodeRequired
		explicitSigning = spec.NeedsSigning
		extraRequires = spec.Requires
		signing = spec.Signing
		appKey = spec.AppKey
		channel = spec.Channel
	}
	if pinnedNode == "" && overrides != nil && len(overrides.PinToNode) > 0 {
		if pin, ok := overrides.PinToNode[kind]; ok {
			pinnedNode = strings.TrimSpace(pin)
		}
	}

	isWindows := kind == KindWindows ||
		platform == "windows" ||
		((kind == KindPackage || kind == KindPackagePreview || kind == KindRelease) && isWindowsTool(normTool))

	rc := Classify(kind, normTool, args, overrides)
	if isWindows && (kind == KindPackage || kind == KindPackagePreview || kind == KindRelease) {
		// Windows packaging/release is always heavy (Master Plan C12 table).
		rc = ClassHeavy
	}

	heavyType := ""
	if rc == ClassHeavy {
		heavyType = resolveHeavyType(kind, normTool, args, isWindows)
	}

	jobTypeID := heavyType
	if heavyType != "" && projectID != "" {
		jobTypeID = projectID + ":" + heavyType
	}

	needsSigning := explicitSigning ||
		kind == KindRelease ||
		kind == KindUpload ||
		kind == KindSigningMaintenance
	if !needsSigning && kind == KindPackage {
		if signing != nil && signing.Label != "unsigned" && signing.Method != "none" {
			needsSigning = true
		} else if appKey != "" && channel != "" && !isWindows {
			needsSigning = true
		}
	}

	nodeRequired := false
	if caps.RouteHeavyOffHub() {
		// Dev Plan §4.11 & R56: `node_required` applies ONLY on 8 GB lean hubs.
		if heavyType == HeavyTypeAndroidEmulator && !caps.EmulatorOnHub() {
			// R56: Android emulator NEVER runs on an 8 GB hub.
			nodeRequired = true
		}
		if explicitNodeReq && rc == ClassHeavy {
			nodeRequired = true
		}
		if rc == ClassHeavy && len(nodeRequiredMap) > 0 {
			if isMarkedNodeRequired(nodeRequiredMap, projectID, kind, heavyType, jobTypeID) {
				nodeRequired = true
			}
		}
	}

	reqs := deriveRequires(kind, normTool, args, heavyType, isWindows, extraRequires)

	return Classification{
		Class:        rc,
		HeavyType:    heavyType,
		JobTypeID:    jobTypeID,
		Requires:     reqs,
		NodeRequired: nodeRequired,
		IsWindows:    isWindows,
		NeedsSigning: needsSigning,
		PinnedNode:   pinnedNode,
	}
}

func isMarkedNodeRequired(m map[string]bool, projectID string, kind Kind, heavyType, jobTypeID string) bool {
	if jobTypeID != "" && m[jobTypeID] {
		return true
	}
	if heavyType != "" && m[heavyType] {
		return true
	}
	if projectID != "" && kind != "" && m[projectID+":"+string(kind)] {
		return true
	}
	if kind != "" && m[string(kind)] {
		return true
	}
	return false
}

func resolveHeavyType(kind Kind, tool string, args []string, isWindows bool) string {
	if isWindows {
		return HeavyTypeWindows
	}
	if hasAndroidInstrumentedTask(args) || containsFoldAny(args, "android-emulator", "emulator") {
		return HeavyTypeAndroidEmulator
	}
	if containsFoldAny(args, "screenshot", "screenshots") {
		return HeavyTypeScreenshots
	}
	if kind == KindUITest {
		return HeavyTypeAppleUITest
	}
	if tool == "xcodebuild" && hasSimulatorDestination(args) {
		if dest := simulatorDestination(args); strings.Contains(strings.ToLower(dest), "tvos") {
			return HeavyTypeTVOSSimTest
		}
		return HeavyTypeIOSSimTest
	}
	if isCleanBuild(tool, args) {
		switch tool {
		case "xcodebuild":
			return HeavyTypeXcodeCleanBuild
		case "gradle", "gradlew":
			return HeavyTypeGradleCleanBuild
		}
	}
	return HeavyTypeCustom
}

func deriveRequires(kind Kind, tool string, args []string, heavyType string, isWindows bool, extra []string) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(capStr string) {
		capStr = strings.TrimSpace(capStr)
		if capStr == "" {
			return
		}
		if _, ok := seen[capStr]; ok {
			return
		}
		seen[capStr] = struct{}{}
		out = append(out, capStr)
	}

	if isWindows {
		add("os:windows")
		add("windows:msbuild")
	} else {
		switch heavyType {
		case HeavyTypeAndroidEmulator:
			add("android-emulator")
		case HeavyTypeTVOSSimTest:
			add("os:macos")
			add("xcode")
			add(simulatorCapability(args, "tvOS"))
		case HeavyTypeIOSSimTest:
			add("os:macos")
			add("xcode")
			add(simulatorCapability(args, "iOS"))
		case HeavyTypeAppleUITest:
			add("os:macos")
			add("xcode")
			if dest := simulatorDestination(args); strings.Contains(strings.ToLower(dest), "tvos") {
				add(simulatorCapability(args, "tvOS"))
			} else {
				add(simulatorCapability(args, "iOS"))
			}
		default:
			switch tool {
			case "xcodebuild":
				add("os:macos")
				add("xcode")
			case "swift":
				add("os:macos")
			case "gradle", "gradlew":
				add("jdk")
			}
		}
	}
	for _, r := range extra {
		add(r)
	}
	_ = kind
	return out
}

func simulatorCapability(args []string, family string) string {
	dest := simulatorDestination(args)
	if dest == "" {
		return "sim:" + family
	}
	// Parse optional `OS=27.2` -> `sim:iOS-27`.
	for _, part := range strings.Split(dest, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "OS") {
			ver := strings.TrimSpace(kv[1])
			if dot := strings.IndexByte(ver, '.'); dot > 0 {
				ver = ver[:dot]
			}
			if ver != "" && !strings.EqualFold(ver, "latest") {
				return "sim:" + family + "-" + ver
			}
		}
	}
	return "sim:" + family
}

func matchesHeavyTarget(tool string, args []string, targets []string) bool {
	full := strings.ToLower(strings.TrimSpace(MarshalCommand(tool, args)))
	for _, t := range targets {
		needle := strings.ToLower(strings.TrimSpace(t))
		if needle != "" && strings.Contains(full, needle) {
			return true
		}
	}
	return false
}

func classifyCompile(tool string, args []string) ResourceClass {
	switch tool {
	case "go", "cargo", "tsc", "swiftformat", "ktlint", "eslint", "prettier", "golangci-lint":
		return ClassLight
	case "npm", "pnpm", "yarn":
		// Dev Plan §19.6: `npm|pnpm run build` (web/Vite) is light; unknown defaults to standard.
		if hasSubcommand(args, "build") {
			return ClassLight
		}
		return ClassStandard
	case "devinfo":
		if len(args) > 0 && args[0] == "verify" {
			return ClassLight
		}
		return ClassStandard
	case "xcodebuild", "swift", "gradle", "gradlew", "dotnet", "msbuild":
		return ClassStandard
	default:
		// Dev Plan §19.6 rule 3: unknown commands default to standard.
		return ClassStandard
	}
}

func classifyTest(tool string, args []string) ResourceClass {
	switch tool {
	case "xcodebuild":
		if hasSimulatorDestination(args) {
			return ClassHeavy
		}
		return ClassStandard
	case "gradle", "gradlew":
		if hasAndroidInstrumentedTask(args) {
			return ClassHeavy
		}
		if hasGradleUnitTestTask(args) {
			return ClassLight
		}
		return ClassStandard
	case "go", "swift", "pytest", "cargo":
		return ClassLight
	case "python", "python3":
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-m" && args[i+1] == "pytest" {
				return ClassLight
			}
		}
		return ClassStandard
	case "npm", "pnpm", "yarn":
		if containsFoldAny(args, "playwright", "cypress", "puppeteer") {
			return ClassStandard
		}
		return ClassLight
	case "npx":
		if containsFoldAny(args, "playwright") {
			return ClassStandard
		}
		return ClassStandard
	case "dotnet", "msbuild":
		return ClassStandard
	default:
		return ClassStandard
	}
}

func classifyPackage(tool string, args []string) ResourceClass {
	if isWindowsTool(tool) {
		return ClassHeavy
	}
	switch tool {
	case "npm", "pnpm", "yarn":
		if hasSubcommand(args, "build") || hasSubcommand(args, "preview") {
			return ClassLight
		}
		return ClassStandard
	default:
		return ClassStandard
	}
}

func validResourceClass(rc ResourceClass) bool {
	return rc == ClassLight || rc == ClassStandard || rc == ClassHeavy
}

func isWindowsTool(tool string) bool {
	return tool == "msbuild"
}

func isCleanBuild(tool string, args []string) bool {
	for _, a := range args {
		low := strings.ToLower(a)
		if low == "--rerun-tasks" {
			return true
		}
	}
	switch tool {
	case "xcodebuild":
		hasClean := false
		hasBuild := false
		for _, a := range args {
			low := strings.ToLower(a)
			if low == "clean" {
				hasClean = true
			}
			if low == "build" || low == "archive" || low == "test" {
				hasBuild = true
			}
		}
		return hasClean && hasBuild
	case "gradle", "gradlew":
		hasClean := false
		hasAssemble := false
		for _, a := range args {
			low := strings.ToLower(a)
			if low == "clean" {
				hasClean = true
			}
			if strings.Contains(low, "assemble") || strings.Contains(low, "bundle") || strings.Contains(low, "build") {
				hasAssemble = true
			}
		}
		return hasClean && hasAssemble
	default:
		return false
	}
}

func simulatorDestination(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := ""
		if a == "-destination" && i+1 < len(args) {
			val = args[i+1]
		} else if after, ok := strings.CutPrefix(a, "-destination="); ok {
			val = after
		}
		if val == "" {
			continue
		}
		if strings.Contains(strings.ToLower(val), "simulator") {
			return val
		}
	}
	return ""
}

func hasSimulatorDestination(args []string) bool {
	return simulatorDestination(args) != ""
}

func hasAndroidInstrumentedTask(args []string) bool {
	for _, a := range args {
		low := strings.ToLower(a)
		if strings.Contains(low, "connectedandroidtest") ||
			strings.Contains(low, "androidtest") ||
			strings.Contains(low, "manageddevice") {
			return true
		}
	}
	return false
}

func hasGradleUnitTestTask(args []string) bool {
	for _, a := range args {
		low := strings.ToLower(a)
		if low == "test" || strings.HasSuffix(low, ":test") || strings.Contains(low, "unittest") {
			return true
		}
	}
	return false
}

func hasSubcommand(args []string, target string) bool {
	for _, a := range args {
		if strings.EqualFold(a, target) {
			return true
		}
	}
	return false
}

func containsFoldAny(args []string, needles ...string) bool {
	for _, a := range args {
		low := strings.ToLower(a)
		for _, n := range needles {
			if strings.Contains(low, n) {
				return true
			}
		}
	}
	return false
}

func normalizeToolName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	base := filepath.Base(s)
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".bat")
	return strings.ToLower(base)
}

func extractToolAndArgs(tokens []string) (string, []string) {
	// Skip leading KEY=VALUE environment assignments (e.g. CGO_ENABLED=0 go build ./...).
	i := 0
	for i < len(tokens) {
		tok := tokens[i]
		if tok == "env" {
			i++
			continue
		}
		if eq := strings.IndexByte(tok, '='); eq > 0 && !strings.HasPrefix(tok, "-") {
			i++
			continue
		}
		break
	}
	if i >= len(tokens) {
		return "", nil
	}
	return normalizeToolName(tokens[i]), tokens[i+1:]
}

// SplitCommand tokenizes a shell-like command string, honoring single quotes, double quotes,
// and backslash escapes.
func SplitCommand(cmd string) []string {
	var out []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	hasToken := false

	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			hasToken = true
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(c)
			}
			hasToken = true
			continue
		}
		if inDouble {
			switch c {
			case '"':
				inDouble = false
			case '\\':
				escaped = true
			default:
				cur.WriteByte(c)
			}
			hasToken = true
			continue
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			if hasToken {
				out = append(out, cur.String())
				cur.Reset()
				hasToken = false
			}
		case '\'':
			inSingle = true
			hasToken = true
		case '"':
			inDouble = true
			hasToken = true
		case '\\':
			escaped = true
			hasToken = true
		default:
			cur.WriteByte(c)
			hasToken = true
		}
	}
	if hasToken {
		out = append(out, cur.String())
	}
	return out
}
