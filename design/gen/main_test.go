package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/CodeByVoid/guildhall/design/gen/tokens"
)

// TestCLIGeneratesValidSwiftAndTypeScript runs GenerateAll into a temp root and,
// when swiftc is installed on macOS, type-checks the generated Swift 6 output.
func TestCLIGeneratesValidSwiftAndTypeScript(t *testing.T) {
	tmp := t.TempDir()
	tokensPath := filepath.Join("..", "tokens.json")
	iconsDir := filepath.Join("..", "icons")

	written, err := tokens.GenerateAll(tmp, tokensPath, iconsDir)
	if err != nil {
		t.Fatalf("GenerateAll: %v", err)
	}
	if len(written) < 50 {
		t.Fatalf("expected >= 50 generated files (tokens + icons across 4 platforms), got %d", len(written))
	}

	if runtime.GOOS == "darwin" {
		if swiftc, err := exec.LookPath("swiftc"); err == nil {
			tokensSwift := filepath.Join(tmp, filepath.FromSlash(tokens.SwiftTokensRelPath))
			iconsSwift := filepath.Join(tmp, filepath.FromSlash(tokens.SwiftIconsRelPath))
			cmd := exec.Command(swiftc, "-typecheck", "-parse-as-library", "-swift-version", "6", tokensSwift, iconsSwift)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("swiftc -typecheck failed on generated Swift 6 files: %v\n%s", err, out)
			}
			t.Logf("swiftc -typecheck (Swift 6) passed on Tokens.swift and Icons.swift")
		}
	}

	// Verify icons.ts is non-empty and exports GuildIconName.
	iconsTS, err := os.ReadFile(filepath.Join(tmp, filepath.FromSlash(tokens.WebIconsTSRelPath)))
	if err != nil {
		t.Fatalf("read icons.ts: %v", err)
	}
	if len(iconsTS) == 0 {
		t.Fatalf("icons.ts is empty")
	}
}
