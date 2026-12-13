package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
)

// ShimTools is the canonical list of symlink names pointing to `guild-shim` under
// `$GH/shims/` (Master Plan 12.1, 12.2, Part 20 C14, Dev Plan §4.4, WP-113).
var ShimTools = []string{
	"xcodebuild",
	"xcrun",
	"swift",
	"gradle",
	"gradlew",
	"dotnet",
	"msbuild",
	"go",
	"cargo",
	"npm",
	"pnpm",
	"yarn",
	"npx",
	"pytest",
	"python",
	"python3",
	"make",
	"tsc",
	"flutter",
	"bazel",
	"cmake",
	"emulator",
	"adb",
	"guild",
	"prettier",
	"eslint",
	"swiftformat",
	"ktlint",
	"golangci-lint",
}

type shimAction int

const (
	actionPassthrough shimAction = iota
	actionLight
	actionJob
	actionGuildCLI
)

func (a shimAction) String() string {
	switch a {
	case actionPassthrough:
		return "passthrough"
	case actionLight:
		return "light"
	case actionJob:
		return "job"
	case actionGuildCLI:
		return "guild-cli"
	default:
		return "unknown"
	}
}

type classifiedCommand struct {
	action   shimAction
	kind     buildq.Kind
	timeoutS int32
}

// installShimSymlinks creates symlinks for every tool in ShimTools inside targetDir pointing to
// shimBinary. Never calls os.RemoveAll; only replaces existing symlinks with os.Remove.
func installShimSymlinks(shimBinary, targetDir string) error {
	absBin, err := filepath.Abs(shimBinary)
	if err != nil {
		return fmt.Errorf("resolve shim binary %q: %w", shimBinary, err)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("create shim dir %q: %w", targetDir, err)
	}
	for _, name := range ShimTools {
		linkPath := filepath.Join(targetDir, name)
		if info, err := os.Lstat(linkPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				if err := os.Remove(linkPath); err != nil {
					return fmt.Errorf("replace symlink %q: %w", linkPath, err)
				}
			} else {
				return fmt.Errorf("refusing to overwrite non-symlink file %q", linkPath)
			}
		}
		if err := os.Symlink(absBin, linkPath); err != nil {
			return fmt.Errorf("create symlink %q -> %q: %w", linkPath, absBin, err)
		}
	}
	return nil
}

// classifyShimCommand classifies (tool, args) using built-in rules alone (kept for callers/tests).
func classifyShimCommand(tool string, args []string) (shimAction, buildq.Kind) {
	c := classifyCommand(tool, args, nil)
	return c.action, c.kind
}

// classifyCommand classifies (tool, args) honoring:
//  1. Built-in `guild build ...` CLI subcommand dispatch (never shadowed by project build.yml).
//  2. Project `.guildhall/build.yml` extension rules (rules, make_targets, jobs, light, passthrough).
//  3. Built-in Master Plan 12.1–12.2 & C14 classification table.
func classifyCommand(tool string, args []string, buildCfg *buildrun.BuildConfig) classifiedCommand {
	normTool := normalizeInvokedName(tool)

	// 1. `guild build <wait|status|cancel|logs>` always dispatches to the built-in CLI.
	if normTool == "guild" {
		if len(args) >= 2 && args[0] == "build" {
			return classifiedCommand{action: actionGuildCLI}
		}
		return classifiedCommand{action: actionPassthrough}
	}

	// 2. Project `.guildhall/build.yml` extension rules take precedence over built-in rules.
	if buildCfg != nil {
		if act, kind, timeoutS, matched := buildCfg.Match(normTool, args); matched {
			switch act {
			case buildrun.ActionPassthrough:
				return classifiedCommand{action: actionPassthrough}
			case buildrun.ActionLight:
				return classifiedCommand{action: actionLight, timeoutS: timeoutS}
			case buildrun.ActionJob:
				return classifiedCommand{action: actionJob, kind: kind, timeoutS: timeoutS}
			}
		}
	}

	// 3. Built-in Master Plan 12.1, 12.2 & C14 classification table.
	act, kind := classifyBuiltin(normTool, args)
	return classifiedCommand{action: act, kind: kind}
}

func classifyBuiltin(tool string, args []string) (shimAction, buildq.Kind) {
	switch tool {
	case "xcodebuild":
		return classifyXcodebuild(args)

	case "xcrun":
		return classifyXCRun(args)

	case "swift":
		return classifySwift(args)

	case "gradle", "gradlew":
		return classifyGradle(args)

	case "dotnet":
		return classifyDotnet(args)

	case "msbuild":
		return classifyMSBuild(args)

	case "go":
		return classifyGo(args)

	case "cargo":
		return classifyCargo(args)

	case "npm", "pnpm", "yarn":
		return classifyNodePkgManager(tool, args)

	case "npx":
		return classifyNpx(args)

	case "tsc":
		return classifyTSC(args)

	case "pytest":
		if hasAnyFlag(args, "--version", "-V", "--help", "-h", "--collect-only", "--co", "--fixtures") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindTest

	case "python", "python3":
		return classifyPython(args)

	case "flutter":
		return classifyFlutter(args)

	case "bazel":
		return classifyBazel(args)

	case "cmake":
		return classifyCMake(args)

	case "make":
		return classifyMake(args)

	case "emulator":
		if len(args) == 0 || hasAnyFlag(args, "-list-avds", "-version", "-help", "-h", "--help") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindUITest

	case "adb":
		// `adb shell am instrument ...` runs instrumented UI tests; other adb commands pass through.
		for i := 0; i+2 < len(args); i++ {
			if args[i] == "shell" && args[i+1] == "am" && args[i+2] == "instrument" {
				return actionJob, buildq.KindUITest
			}
		}
		return actionPassthrough, ""

	case "prettier":
		if hasAnyFlag(args, "--version", "-v", "--help", "-h") {
			return actionPassthrough, ""
		}
		if hasAnyFlag(args, "--check", "-c", "--list-different", "-l") {
			return actionLight, ""
		}
		return actionPassthrough, ""

	case "eslint":
		if len(args) == 0 || hasAnyFlag(args, "--version", "-v", "--help", "-h", "--print-config") {
			return actionPassthrough, ""
		}
		return actionLight, ""

	case "swiftformat":
		if len(args) == 0 || hasAnyFlag(args, "--version", "--help", "-h") {
			return actionPassthrough, ""
		}
		if hasAnyFlag(args, "--lint") {
			return actionLight, ""
		}
		return actionPassthrough, ""

	case "ktlint":
		if hasAnyFlag(args, "--version", "-V", "--help", "-h") {
			return actionPassthrough, ""
		}
		return actionLight, ""

	case "golangci-lint":
		if len(args) == 0 {
			return actionPassthrough, ""
		}
		if args[0] == "run" {
			return actionLight, ""
		}
		return actionPassthrough, ""

	default:
		return actionPassthrough, ""
	}
}

func classifyXcodebuild(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	hasBuildAction := false
	hasInfoFlag := false
	for _, a := range args {
		switch a {
		case "-version", "-showsdks", "-list", "-usage", "-help", "-h",
			"-checkFirstLaunchStatus", "-showBuildSettings", "-showdestinations":
			hasInfoFlag = true
		case "test", "test-without-building":
			return actionJob, buildq.KindTest
		case "archive", "-exportArchive":
			return actionJob, buildq.KindPackage
		case "build", "build-for-testing", "analyze":
			hasBuildAction = true
		}
	}
	if hasBuildAction {
		return actionJob, buildq.KindCompile
	}
	if hasInfoFlag {
		return actionPassthrough, ""
	}
	// Default xcodebuild invocation with project/scheme/workspace/target builds the target.
	return actionJob, buildq.KindCompile
}

func classifyXCRun(args []string) (shimAction, buildq.Kind) {
	// Skip leading xcrun flags like `--sdk <sdk>`, `--toolchain <tc>`, `-v`.
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--sdk", "--toolchain":
			i += 2
		case "-v", "--verbose", "--no-cache", "-k", "--kill-cache":
			i++
		case "--version", "--help", "-h", "--find", "-f", "--show-sdk-path", "--show-sdk-version",
			"--show-sdk-build-version", "--show-sdk-platform-path", "--show-sdk-platform-version":
			return actionPassthrough, ""
		default:
			if strings.HasPrefix(a, "-") {
				i++
			} else {
				goto foundSub
			}
		}
	}
foundSub:
	if i >= len(args) {
		return actionPassthrough, ""
	}
	sub := normalizeInvokedName(args[i])
	subArgs := args[i+1:]
	switch sub {
	case "xcodebuild":
		return classifyXcodebuild(subArgs)
	case "swift":
		return classifySwift(subArgs)
	case "simctl":
		if len(subArgs) == 0 {
			return actionPassthrough, ""
		}
		switch strings.ToLower(subArgs[0]) {
		case "boot", "bootstatus", "spawn", "launch", "io", "ui", "install", "uninstall":
			return actionJob, buildq.KindUITest
		default:
			// `xcrun simctl list`, `help`, `shutdown`, `erase`, etc.
			return actionPassthrough, ""
		}
	default:
		return actionPassthrough, ""
	}
}

func classifySwift(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	switch args[0] {
	case "build":
		if hasAnyFlag(args[1:], "--help", "-h") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindCompile
	case "test":
		if hasAnyFlag(args[1:], "--help", "-h", "--list-tests") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindTest
	default:
		// `swift --version`, `swift package resolve`, `swift format`, etc. (Master Plan 12.2).
		return actionPassthrough, ""
	}
}

func classifyGradle(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	if hasAnyFlag(args, "--version", "-v", "--help", "-h", "--status", "--stop") {
		return actionPassthrough, ""
	}

	var tasks []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			// Skip options taking a separate parameter.
			switch a {
			case "-p", "--project-dir", "-b", "--build-file", "-c", "--settings-file",
				"-I", "--init-script", "-g", "--gradle-user-home", "-P", "-D", "-x", "--exclude-task":
				i++
			}
			continue
		}
		tasks = append(tasks, a)
	}
	if len(tasks) == 0 {
		return actionPassthrough, ""
	}

	allPassthrough := true
	hasUITest := false
	hasTest := false
	hasPackage := false
	allLight := true

	for _, t := range tasks {
		low := strings.ToLower(t)
		base := low
		if idx := strings.LastIndexByte(base, ':'); idx >= 0 {
			base = base[idx+1:]
		}
		switch base {
		case "help", "tasks", "projects", "properties", "dependencies", "dependencyinsight", "components", "model", "wrapper":
			continue
		}
		allPassthrough = false

		switch {
		case strings.Contains(base, "connected") && strings.Contains(base, "androidtest"),
			strings.Contains(base, "manageddevice"):
			hasUITest = true
			allLight = false
		case base == "ktlintcheck" || base == "spotlesscheck" || base == "ktlint":
			// Light check candidate unless combined with heavier tasks.
		case base == "test" || base == "check" || strings.Contains(base, "unittest") || strings.HasSuffix(base, "test"):
			hasTest = true
			allLight = false
		case strings.HasPrefix(base, "bundle") || strings.HasPrefix(base, "package") ||
			strings.HasPrefix(base, "publish") || base == "assemblerelease":
			hasPackage = true
			allLight = false
		default:
			allLight = false
		}
	}

	if allPassthrough {
		return actionPassthrough, ""
	}
	if hasUITest {
		return actionJob, buildq.KindUITest
	}
	if hasPackage {
		return actionJob, buildq.KindPackage
	}
	if hasTest {
		return actionJob, buildq.KindTest
	}
	if allLight {
		return actionLight, ""
	}
	return actionJob, buildq.KindCompile
}

func classifyDotnet(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	switch strings.ToLower(args[0]) {
	case "build", "msbuild":
		if hasAnyFlag(args[1:], "--help", "-h") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindCompile
	case "test", "vstest":
		if hasAnyFlag(args[1:], "--help", "-h", "--list-tests") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindTest
	case "publish", "pack":
		if hasAnyFlag(args[1:], "--help", "-h") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindPackage
	case "format":
		if hasAnyFlag(args[1:], "--verify-no-changes") {
			return actionLight, ""
		}
		return actionPassthrough, ""
	default:
		// `dotnet --version`, `dotnet --info`, `dotnet restore`, `dotnet nuget`, etc.
		return actionPassthrough, ""
	}
}

func classifyMSBuild(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	for _, a := range args {
		low := strings.ToLower(a)
		switch low {
		case "-version", "/version", "-ver", "/ver", "-help", "/help", "-h", "/h", "-?", "/?":
			return actionPassthrough, ""
		}
	}
	return actionJob, buildq.KindWindows
}

func classifyGo(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	switch args[0] {
	case "build", "install":
		return actionJob, buildq.KindCompile
	case "test":
		return actionJob, buildq.KindTest
	case "vet":
		// Master Plan 12.1: `go vet` on a package runs as a light inline check.
		return actionLight, ""
	default:
		// go version, go env, go fmt, go list, go mod, go doc, go clean, etc.
		return actionPassthrough, ""
	}
}

func classifyCargo(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	// Skip optional `+toolchain` selector (e.g. `cargo +nightly test`).
	idx := 0
	if strings.HasPrefix(args[0], "+") {
		idx = 1
	}
	if idx >= len(args) {
		return actionPassthrough, ""
	}
	switch args[idx] {
	case "build", "b", "check", "c", "install", "rustc":
		return actionJob, buildq.KindCompile
	case "test", "t", "bench":
		return actionJob, buildq.KindTest
	case "package", "publish":
		return actionJob, buildq.KindPackage
	case "clippy":
		return actionLight, ""
	case "fmt":
		if hasAnyFlag(args[idx+1:], "--check") {
			return actionLight, ""
		}
		return actionPassthrough, ""
	default:
		return actionPassthrough, ""
	}
}

func classifyNodePkgManager(tool string, args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	sub := strings.ToLower(args[0])
	switch sub {
	case "test", "t":
		return actionJob, buildq.KindTest
	case "run", "run-script":
		if len(args) < 2 {
			return actionPassthrough, ""
		}
		return classifyNodeScript(args[1])
	case "exec", "dlx":
		if len(args) < 2 {
			return actionPassthrough, ""
		}
		return classifyNpx(args[1:])
	case "install", "i", "ci", "add", "remove", "rm", "uninstall", "update", "up",
		"ls", "list", "info", "outdated", "why", "audit", "pack", "config", "cache",
		"store", "help", "--version", "-v", "--help", "-h":
		return actionPassthrough, ""
	default:
		// pnpm and yarn allow shorthand script invocation (`pnpm build`, `yarn test`).
		if tool == "pnpm" || tool == "yarn" {
			return classifyNodeScript(sub)
		}
		return actionPassthrough, ""
	}
}

func classifyNodeScript(script string) (shimAction, buildq.Kind) {
	s := strings.ToLower(strings.TrimSpace(script))
	switch {
	case s == "build" || strings.HasPrefix(s, "build:"):
		return actionJob, buildq.KindCompile
	case s == "test" || strings.HasPrefix(s, "test:") || s == "e2e" || s == "playwright":
		return actionJob, buildq.KindTest
	case s == "preview" || s == "package-preview":
		return actionJob, buildq.KindPackagePreview
	case s == "package" || s == "release" || s == "dist":
		return actionJob, buildq.KindPackage
	case s == "lint" || strings.HasPrefix(s, "lint:") ||
		s == "typecheck" || s == "type-check" || s == "check" ||
		s == "format:check" || s == "fmt:check":
		return actionLight, ""
	default:
		return actionPassthrough, ""
	}
}

func classifyNpx(args []string) (shimAction, buildq.Kind) {
	// Skip npx flags (`-y`, `--yes`, `--no`, `-p <pkg>`, `--package <pkg>`).
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "-p", "--package", "-c", "--call":
			i += 2
		case "-y", "--yes", "--no", "-q", "--quiet", "--offline", "--prefer-offline":
			i++
		default:
			if strings.HasPrefix(a, "-") {
				i++
			} else {
				goto foundCmd
			}
		}
	}
foundCmd:
	if i >= len(args) {
		return actionPassthrough, ""
	}
	cmd := normalizeInvokedName(args[i])
	rest := args[i+1:]
	switch cmd {
	case "playwright":
		if len(rest) > 0 && rest[0] == "test" {
			return actionJob, buildq.KindTest
		}
		return actionPassthrough, ""
	case "vitest", "jest", "mocha", "cypress":
		if hasAnyFlag(rest, "--version", "-v", "--help", "-h") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindTest
	case "tsc":
		return classifyTSC(rest)
	case "eslint":
		return classifyBuiltin("eslint", rest)
	case "prettier":
		return classifyBuiltin("prettier", rest)
	case "vite", "next", "svelte-kit", "nuxt":
		if len(rest) > 0 && rest[0] == "build" {
			return actionJob, buildq.KindCompile
		}
		return actionPassthrough, ""
	case "turbo":
		if len(rest) > 0 && rest[0] == "run" && len(rest) > 1 {
			return classifyNodeScript(rest[1])
		}
		return actionPassthrough, ""
	default:
		return actionPassthrough, ""
	}
}

func classifyTSC(args []string) (shimAction, buildq.Kind) {
	if hasAnyFlag(args, "--version", "-v", "--help", "-h", "--init", "--showConfig") {
		return actionPassthrough, ""
	}
	if hasAnyFlag(args, "--noEmit") {
		// Master Plan 12.1: `tsc --noEmit` is a light check; `tsc` without `--noEmit` is a build job.
		return actionLight, ""
	}
	return actionJob, buildq.KindCompile
}

func classifyPython(args []string) (shimAction, buildq.Kind) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-m" {
			mod := strings.ToLower(args[i+1])
			rest := args[i+2:]
			switch mod {
			case "pytest":
				if hasAnyFlag(rest, "--version", "-V", "--help", "-h", "--collect-only") {
					return actionPassthrough, ""
				}
				return actionJob, buildq.KindTest
			case "unittest":
				return actionJob, buildq.KindTest
			case "ruff":
				if len(rest) > 0 && rest[0] == "check" {
					return actionLight, ""
				}
				return actionPassthrough, ""
			case "flake8", "mypy":
				return actionLight, ""
			default:
				return actionPassthrough, ""
			}
		}
		// Stop scanning once a script file or `-c` expression begins.
		if args[i] == "-c" || !strings.HasPrefix(args[i], "-") {
			break
		}
	}
	return actionPassthrough, ""
}

func classifyFlutter(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 {
		return actionPassthrough, ""
	}
	switch strings.ToLower(args[0]) {
	case "build":
		if hasAnyFlag(args[1:], "--help", "-h") {
			return actionPassthrough, ""
		}
		if hasAnyFlag(args[1:], "--release") {
			return actionJob, buildq.KindPackage
		}
		return actionJob, buildq.KindCompile
	case "test":
		if hasAnyFlag(args[1:], "--help", "-h") {
			return actionPassthrough, ""
		}
		return actionJob, buildq.KindTest
	case "drive":
		return actionJob, buildq.KindUITest
	case "analyze":
		return actionLight, ""
	default:
		return actionPassthrough, ""
	}
}

func classifyBazel(args []string) (shimAction, buildq.Kind) {
	// Skip startup flags before command.
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		i++
	}
	if i >= len(args) {
		return actionPassthrough, ""
	}
	switch strings.ToLower(args[i]) {
	case "build", "run":
		return actionJob, buildq.KindCompile
	case "test", "coverage":
		return actionJob, buildq.KindTest
	default:
		// version, info, query, cquery, aquery, help, clean, shutdown
		return actionPassthrough, ""
	}
}

func classifyCMake(args []string) (shimAction, buildq.Kind) {
	if len(args) == 0 || hasAnyFlag(args, "--version", "-version", "--help", "-h", "-help") {
		return actionPassthrough, ""
	}
	if hasAnyFlag(args, "--install") {
		return actionJob, buildq.KindPackage
	}
	if hasAnyFlag(args, "--build") {
		return actionJob, buildq.KindCompile
	}
	if hasAnyFlag(args, "-E", "-P", "--find-package", "--system-information") {
		return actionPassthrough, ""
	}
	return actionJob, buildq.KindCompile
}

func classifyMake(args []string) (shimAction, buildq.Kind) {
	if hasAnyFlag(args, "--version", "-v", "--help", "-h", "-n", "--dry-run", "--just-print", "-q", "--question", "-p") {
		return actionPassthrough, ""
	}
	targets := buildrun.ExtractMakeTargets(args)
	if len(targets) == 0 {
		return actionPassthrough, ""
	}
	var (
		bestAct  = actionPassthrough
		bestKind buildq.Kind
	)
	promote := func(act shimAction, kind buildq.Kind) {
		if act > bestAct {
			bestAct = act
			bestKind = kind
		}
	}
	for _, t := range targets {
		switch strings.ToLower(t) {
		case "test", "check", "unit-test", "integration-test", "tests":
			promote(actionJob, buildq.KindTest)
		case "build", "all", "compile", "install":
			promote(actionJob, buildq.KindCompile)
		case "package", "dist", "release":
			promote(actionJob, buildq.KindPackage)
		case "lint", "vet", "fmt-check":
			promote(actionLight, "")
		}
	}
	return bestAct, bestKind
}

func hasAnyFlag(args []string, flags ...string) bool {
	for _, a := range args {
		for _, f := range flags {
			if a == f {
				return true
			}
		}
	}
	return false
}
