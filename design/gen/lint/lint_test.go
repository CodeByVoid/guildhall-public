package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/design/gen/tokens"
)

func loadRepoTokens(t *testing.T) *tokens.TokenSet {
	t.Helper()
	ts, err := tokens.Load(filepath.Join("..", "..", "tokens.json"))
	if err != nil {
		t.Fatalf("load repo tokens.json: %v", err)
	}
	return ts
}

func writeTestFile(t *testing.T, root, rel, body string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// TestLinterPlantedSwiftPrimaryHex covers WP-011 Acceptance:
// "the linter fails on a planted #4F46E5 in a Swift file."
func TestLinterPlantedSwiftPrimaryHex(t *testing.T) {
	ts := loadRepoTokens(t)
	tmp := t.TempDir()

	writeTestFile(t, tmp, "apple/GuildHallMac/BadButton.swift", `import SwiftUI

struct BadButton: View {
    let accent = "#4F46E5"
    var body: some View {
        Text("Run")
            .font(.system(size: 14))
            .cornerRadius(10)
    }
}
`)

	linter := NewLinter(ts)
	findings, err := linter.ScanRoots(tmp, DefaultClientRoots)
	if err != nil {
		t.Fatalf("ScanRoots: %v", err)
	}
	if len(findings) != 3 {
		t.Fatalf("expected 3 findings (hex, point size, corner radius), got %d: %v", len(findings), findings)
	}

	if findings[0].Line != 4 || findings[0].Kind != "colour" || findings[0].Raw != "#4F46E5" {
		t.Errorf("unexpected finding[0]: %+v", findings[0])
	}
	if !strings.Contains(findings[0].String(), "color.brand.primary") {
		t.Errorf("expected suggestion color.brand.primary in %q", findings[0].String())
	}

	if findings[1].Line != 7 || findings[1].Kind != "point size" || findings[1].Raw != "14" {
		t.Errorf("unexpected finding[1]: %+v", findings[1])
	}
	if !strings.Contains(findings[1].String(), "typography.desktop.body") {
		t.Errorf("expected suggestion typography.desktop.body in %q", findings[1].String())
	}

	if findings[2].Line != 8 || findings[2].Kind != "corner radius" || findings[2].Raw != "10" {
		t.Errorf("unexpected finding[2]: %+v", findings[2])
	}
	if !strings.Contains(findings[2].String(), "radii.card") {
		t.Errorf("expected suggestion radii.card in %q", findings[2].String())
	}
}

func TestLinterMultiPlatformViolations(t *testing.T) {
	ts := loadRepoTokens(t)
	tmp := t.TempDir()

	writeTestFile(t, tmp, "android/app/BadCard.kt", `package com.guildhall.app
val primary = Color(0xFF4F46E5)
val size = 15.sp
val shape = RoundedCornerShape(7.dp)
`)
	writeTestFile(t, tmp, "windows/src/GuildHall.App/BadView.xaml", `<Border Background="#FF4F46E5" CornerRadius="5">
  <TextBlock FontSize="22" Foreground="#111827" />
</Border>
`)
	writeTestFile(t, tmp, "web/src/app/BadBanner.svelte", `<style>
  .banner {
    color: #b91c1c;
    font-size: 13px;
    border-radius: 10px;
  }
</style>
`)

	linter := NewLinter(ts)
	findings, err := linter.ScanRoots(tmp, DefaultClientRoots)
	if err != nil {
		t.Fatalf("ScanRoots: %v", err)
	}

	wantCount := 10 // 3 kotlin + 4 xaml + 3 svelte
	if len(findings) != wantCount {
		var lines []string
		for _, f := range findings {
			lines = append(lines, f.String())
		}
		t.Fatalf("expected %d findings, got %d:\n%s", wantCount, len(findings), strings.Join(lines, "\n"))
	}
}

func TestLinterCleanFilesAndExclusions(t *testing.T) {
	ts := loadRepoTokens(t)
	tmp := t.TempDir()

	// Clean handwritten client files referencing generated tokens only.
	writeTestFile(t, tmp, "apple/GuildHallMac/GoodButton.swift", `import SwiftUI

struct GoodButton: View {
    let retries = 14
    let customTint = "#123456" // non-token hex
    let waived = "#4F46E5" // tokenlint:ignore intentional demo swatch
    var body: some View {
        Text("Run")
            .foregroundStyle(Color.ghBrandPrimary)
            .font(.ghBody)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button))
    }
}
`)
	writeTestFile(t, tmp, "web/src/app/GoodBanner.css", `.banner {
  color: var(--gh-color-brand-primary);
  font-size: var(--gh-type-body-size);
  border-radius: var(--gh-radius-card);
  border-radius: 0px;
}
`)

	// Generated outputs MUST be excluded even though they contain #4F46E5 and 14px.
	if _, err := tokens.GenerateAll(tmp, filepath.Join("..", "..", "tokens.json"), filepath.Join("..", "..", "icons")); err != nil {
		t.Fatalf("GenerateAll: %v", err)
	}

	linter := NewLinter(ts)
	findings, err := linter.ScanRoots(tmp, DefaultClientRoots)
	if err != nil {
		t.Fatalf("ScanRoots: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected 0 findings on clean + generated files, got %d: %v", len(findings), findings)
	}
}

func TestLinterPassesOnRealRepo(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	ts := loadRepoTokens(t)
	linter := NewLinter(ts)
	findings, err := linter.ScanRoots(repoRoot, DefaultClientRoots)
	if err != nil {
		t.Fatalf("ScanRoots on repo: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected 0 findings on repo, got %v", findings)
	}
}

func TestLinterCLIExitCode(t *testing.T) {
	tmp := t.TempDir()
	tokensPath, err := filepath.Abs(filepath.Join("..", "..", "tokens.json"))
	if err != nil {
		t.Fatalf("abs tokens: %v", err)
	}

	// Clean directory exits 0.
	writeTestFile(t, tmp, "apple/GuildHallMac/Clean.swift", "import SwiftUI\nlet c = Color.ghBrandPrimary\n")
	cmd := exec.Command("go", "run", ".", "-root", tmp, "-tokens", tokensPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("expected exit 0 on clean dir, got %v:\n%s", err, out)
	}

	// Planted #4F46E5 in a Swift file exits non-zero with file:line and token name.
	writeTestFile(t, tmp, "apple/GuildHallMac/Planted.swift", "let bad = \"#4F46E5\"\n")
	cmd = exec.Command("go", "run", ".", "-root", tmp, "-tokens", tokensPath)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit on planted #4F46E5, got exit 0:\n%s", out)
	}
	msg := string(out)
	if !strings.Contains(msg, "apple/GuildHallMac/Planted.swift:1:") || !strings.Contains(msg, "color.brand.primary") {
		t.Errorf("expected file:line and color.brand.primary in stderr, got:\n%s", msg)
	}
}
