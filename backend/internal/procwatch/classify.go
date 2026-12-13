package procwatch

import (
	"path/filepath"
	"strings"
)

// ClassifyOptions tunes heavy build tool detection (Master Plan 12.2, Part 20 C14).
type ClassifyOptions struct {
	ShimsDir          string   // processes executed from inside ShimsDir are guild-shim, never bypasses
	InlineAllow       []string // lead-configured build.yml inline_allow exemptions
	ClangSiblingCount int      // number of sibling clang/clang++ processes (heavy when > 4)
}

// ClassifyHeavyTool reports whether p is a heavy build tool started directly outside guild-buildd
// and returns the canonical tool label used in Prometheus metrics, audit logs, and thread notices.
func ClassifyHeavyTool(p ProcessInfo, opts ClassifyOptions) (tool string, heavy bool) {
	execPath, base, argv := extractCommandTokens(p)
	if base == "" {
		return "", false
	}

	// Never flag guild-shim symlinks inside $GH/shims or Guild Hall's own binaries.
	if opts.ShimsDir != "" && isUnderDir(execPath, opts.ShimsDir) {
		return "", false
	}
	if isGuildHallManagedBinary(base) {
		return "", false
	}
	if matchesInlineAllow(base, execPath, p.Args, opts.InlineAllow) {
		return "", false
	}

	lowerBase := strings.ToLower(base)
	rest := argv[1:]
	sub := firstSubcommand(rest)

	switch {
	case lowerBase == "xcodebuild":
		if isVersionOrHelpOnly(rest) || hasFlag(rest, "-showsdks") {
			return "", false
		}
		return "xcodebuild", true

	case lowerBase == "swift-frontend" || lowerBase == "swiftc":
		if isVersionOrHelpOnly(rest) {
			return "", false
		}
		return lowerBase, true

	case lowerBase == "swift":
		switch sub {
		case "build", "test", "run":
			return "swift", true
		case "package":
			pkgSub := secondSubcommand(rest)
			switch pkgSub {
			case "", "resolve", "dump-package", "show-dependencies", "describe", "init", "clean":
				return "", false
			default:
				return "swift", true
			}
		default:
			return "", false
		}

	case lowerBase == "gradle" || lowerBase == "gradlew":
		if isVersionOrHelpOnly(rest) {
			return "", false
		}
		return "gradle", true

	case lowerBase == "java" || lowerBase == "java.exe":
		joined := strings.Join(rest, " ")
		switch {
		case strings.Contains(joined, "GradleDaemon"),
			strings.Contains(joined, "GradleWrapperMain"),
			strings.Contains(joined, "org.gradle.launcher"),
			strings.Contains(joined, "org.gradle.wrapper"):
			return "gradle", true
		case strings.Contains(joined, "KotlinCompileDaemon"),
			strings.Contains(joined, "kotlin-daemon"):
			return "kotlin-daemon", true
		default:
			return "", false
		}

	case lowerBase == "kotlin-daemon" || lowerBase == "kotlinc":
		if isVersionOrHelpOnly(rest) {
			return "", false
		}
		return lowerBase, true

	case lowerBase == "msbuild" || lowerBase == "msbuild.exe":
		if isVersionOrHelpOnly(rest) {
			return "", false
		}
		return "msbuild", true

	case lowerBase == "dotnet" || lowerBase == "dotnet.exe":
		switch sub {
		case "build", "test", "publish", "pack", "run", "msbuild", "vstest":
			return "dotnet", true
		default:
			return "", false
		}

	case lowerBase == "cargo":
		switch sub {
		case "build", "b", "test", "t", "check", "c", "clippy", "run", "r", "bench", "doc", "package", "publish", "install":
			return "cargo", true
		default:
			return "", false
		}

	case lowerBase == "rustc":
		if isVersionOrHelpOnly(rest) || hasFlag(rest, "--print") {
			return "", false
		}
		return "rustc", true

	case lowerBase == "bazel" || lowerBase == "bazelisk":
		switch sub {
		case "build", "test", "run", "coverage", "mobile-install":
			return "bazel", true
		default:
			return "", false
		}

	case lowerBase == "flutter":
		switch sub {
		case "build", "test", "run", "drive":
			return "flutter", true
		default:
			return "", false
		}

	case lowerBase == "go":
		switch sub {
		case "build", "test", "install", "run":
			return "go", true
		default:
			return "", false
		}

	case lowerBase == "cmake":
		if isVersionOrHelpOnly(rest) {
			return "", false
		}
		return "cmake", true

	case lowerBase == "ninja":
		if isVersionOrHelpOnly(rest) {
			return "", false
		}
		return "ninja", true

	case lowerBase == "xcrun":
		if containsToken(rest, "xcodebuild") {
			return "xcodebuild", true
		}
		if containsToken(rest, "simctl") && containsToken(rest, "boot") {
			return "simctl", true
		}
		return "", false

	case lowerBase == "simctl":
		if containsToken(rest, "boot") {
			return "simctl", true
		}
		return "", false

	case lowerBase == "emulator" || strings.HasPrefix(lowerBase, "qemu-system-"):
		return "emulator", true

	case lowerBase == "vmrun":
		return "vmrun", true

	case lowerBase == "clang" || lowerBase == "clang++":
		if opts.ClangSiblingCount > 4 {
			return "clang", true
		}
		return "", false
	}

	return "", false
}

// IsExemptAncestor reports whether p is guild-buildd, guild-shim, guild-signer, or another
// Guild Hall build/signing host whose descendants must NEVER be killed by procwatch.
func IsExemptAncestor(p ProcessInfo, shimsDir string, builddPIDs map[int]bool) bool {
	if builddPIDs != nil && builddPIDs[p.PID] {
		return true
	}
	execPath, base, _ := extractCommandTokensRaw(p)
	if shimsDir != "" && isUnderDir(execPath, shimsDir) {
		return true
	}
	switch strings.ToLower(base) {
	case "guild-buildd", "guild-buildd.exe", "guild-shim", "guild-shim.exe", "guild-signer", "signerd":
		return true
	}
	return false
}

// IsXcodeApp reports whether p is the interactive Xcode.app IDE process (Master Plan 21.4 lean diet).
func IsXcodeApp(p ProcessInfo) bool {
	return strings.Contains(p.ExecPath, "Xcode.app/Contents/MacOS/Xcode") ||
		strings.Contains(p.Args, "Xcode.app/Contents/MacOS/Xcode")
}

func isClangProcess(p ProcessInfo) bool {
	_, base, _ := extractCommandTokens(p)
	lb := strings.ToLower(base)
	return lb == "clang" || lb == "clang++"
}

func isGuildHallManagedBinary(base string) bool {
	switch strings.ToLower(base) {
	case "guildd", "guildctl", "guild-buildd", "guild-buildd.exe",
		"guild-shim", "guild-shim.exe", "guild-signer", "signerd",
		"ps", "lsof":
		return true
	default:
		return false
	}
}

func extractCommandTokens(p ProcessInfo) (execPath, base string, argv []string) {
	execPath, base, argv = extractCommandTokensRaw(p)
	if len(argv) == 0 {
		return execPath, base, argv
	}

	// Unwrap `/usr/bin/env [VAR=VAL...] <tool> ...`
	if strings.EqualFold(base, "env") {
		idx := 1
		for idx < len(argv) {
			tok := argv[idx]
			if strings.HasPrefix(tok, "-") || strings.Contains(tok, "=") {
				idx++
				continue
			}
			execPath = tok
			base = filepath.Base(tok)
			argv = argv[idx:]
			break
		}
	}

	// Unwrap direct script execution like `/bin/sh /tmp/.../xcodebuild` or `/bin/bash ./gradlew assemble`
	// WITHOUT unwrapping `sh -c "..."` (for `-c`, the child binary itself is matched if spawned).
	lb := strings.ToLower(base)
	if (lb == "sh" || lb == "bash" || lb == "zsh" || lb == "dash") && len(argv) >= 2 && !strings.HasPrefix(argv[1], "-") {
		execPath = argv[1]
		base = filepath.Base(argv[1])
		argv = argv[1:]
	}

	return execPath, base, argv
}

func extractCommandTokensRaw(p ProcessInfo) (execPath, base string, argv []string) {
	trimmed := strings.TrimSpace(p.Args)
	if trimmed != "" {
		argv = splitCommandArgs(trimmed)
	}
	if p.ExecPath != "" {
		execPath = strings.TrimSpace(p.ExecPath)
		if len(argv) == 0 {
			argv = []string{execPath}
		}
	} else if len(argv) > 0 {
		execPath = argv[0]
	} else if p.Comm != "" {
		execPath = strings.TrimSpace(p.Comm)
		argv = []string{execPath}
	}
	if execPath != "" {
		base = filepath.Base(execPath)
	}
	return execPath, base, argv
}

// splitCommandArgs splits a raw `ps` command line while keeping macOS `.app/` bundle executable
// paths containing spaces (such as `/Applications/Xcode 27.app/Contents/Developer/usr/bin/xcodebuild`)
// intact as argv[0].
func splitCommandArgs(s string) []string {
	if strings.HasPrefix(s, "/") {
		if appIdx := strings.Index(s, ".app/"); appIdx > 0 {
			end := strings.IndexAny(s[appIdx:], " \t")
			if end < 0 {
				return []string{s}
			}
			execToken := s[:appIdx+end]
			tail := strings.Fields(s[appIdx+end:])
			out := make([]string, 0, 1+len(tail))
			out = append(out, execToken)
			return append(out, tail...)
		}
	}
	return strings.Fields(s)
}

func firstSubcommand(args []string) string {
	for _, a := range args {
		if a == "" || strings.HasPrefix(a, "-") {
			continue
		}
		return strings.ToLower(a)
	}
	return ""
}

func secondSubcommand(args []string) string {
	seen := 0
	for _, a := range args {
		if a == "" || strings.HasPrefix(a, "-") {
			continue
		}
		seen++
		if seen == 2 {
			return strings.ToLower(a)
		}
	}
	return ""
}

func containsToken(args []string, want string) bool {
	for _, a := range args {
		if strings.EqualFold(a, want) {
			return true
		}
	}
	return false
}

func hasFlag(args []string, want string) bool {
	for _, a := range args {
		if strings.EqualFold(a, want) {
			return true
		}
	}
	return false
}

func isVersionOrHelpOnly(args []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, a := range args {
		switch strings.ToLower(a) {
		case "-v", "-version", "--version", "-h", "-help", "--help", "version", "help":
		default:
			return false
		}
	}
	return true
}

func isUnderDir(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	cleanDir := filepath.Clean(dir)
	cleanPath := filepath.Clean(path)
	rel, err := filepath.Rel(cleanDir, cleanPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func matchesInlineAllow(base, execPath, rawArgs string, allow []string) bool {
	for _, rule := range allow {
		r := strings.TrimSpace(rule)
		if r == "" {
			continue
		}
		if strings.EqualFold(r, base) || strings.EqualFold(r, execPath) || strings.Contains(rawArgs, r) {
			return true
		}
	}
	return false
}
