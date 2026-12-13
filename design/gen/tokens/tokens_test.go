package tokens

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func repoDesignPaths(t *testing.T) (string, string) {
	t.Helper()
	tokensPath := filepath.Join("..", "..", "tokens.json")
	iconsDir := filepath.Join("..", "..", "icons")
	return tokensPath, iconsDir
}

func TestLoadAndValidateRepoTokens(t *testing.T) {
	tokensPath, iconsDir := repoDesignPaths(t)

	ts, err := Load(tokensPath)
	if err != nil {
		t.Fatalf("Load tokens.json: %v", err)
	}
	if got := ts.Colors.Light["brand"]["primary"]; got != "#4F46E5" {
		t.Errorf("light brand.primary = %q, want #4F46E5", got)
	}
	if got := ts.Colors.Light["brand"]["primaryTint"]; got != "#EEF2FF" {
		t.Errorf("light brand.primaryTint = %q, want #EEF2FF", got)
	}
	if got := ts.Radii["card"]; got != 10 {
		t.Errorf("radii.card = %d, want 10", got)
	}
	if got := ts.Radii["button"]; got != 7 {
		t.Errorf("radii.button = %d, want 7", got)
	}
	if got := ts.Radii["tag"]; got != 5 {
		t.Errorf("radii.tag = %d, want 5", got)
	}

	ic, err := LoadIcons(iconsDir)
	if err != nil {
		t.Fatalf("LoadIcons: %v", err)
	}
	if len(ic.Icons) < 25 {
		t.Errorf("expected at least 25 icons, got %d", len(ic.Icons))
	}
	customCount := 0
	for _, icon := range ic.Icons {
		if icon.SFSymbol == "" {
			customCount++
		}
	}
	if customCount == 0 {
		t.Errorf("expected at least one custom icon without SF Symbol to exercise PDF asset pipeline")
	}
}

func TestWCAGContrastLightAndDark(t *testing.T) {
	tokensPath, _ := repoDesignPaths(t)
	ts, err := Load(tokensPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	results, err := CheckContrast(ts)
	if err != nil {
		t.Fatalf("CheckContrast failed: %v", err)
	}
	if len(results) < 60 {
		t.Fatalf("expected >= 60 checked pairs (light+dark), got %d", len(results))
	}
	t.Logf("verified %d light/dark semantic contrast pairs all >= %.1f:1", len(results), MinContrastAA)
}

func TestGenerateAllOutputsValidAndDeterministic(t *testing.T) {
	tokensPath, iconsDir := repoDesignPaths(t)
	tmp1 := t.TempDir()
	tmp2 := t.TempDir()

	written1, err := GenerateAll(tmp1, tokensPath, iconsDir)
	if err != nil {
		t.Fatalf("GenerateAll run 1: %v", err)
	}
	written2, err := GenerateAll(tmp2, tokensPath, iconsDir)
	if err != nil {
		t.Fatalf("GenerateAll run 2: %v", err)
	}
	if len(written1) != len(written2) {
		t.Fatalf("non-deterministic file count: %d vs %d", len(written1), len(written2))
	}

	for i, rel := range written1 {
		if rel != written2[i] {
			t.Fatalf("file list mismatch at %d: %s vs %s", i, rel, written2[i])
		}
		b1, err := os.ReadFile(filepath.Join(tmp1, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read run1 %s: %v", rel, err)
		}
		b2, err := os.ReadFile(filepath.Join(tmp2, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read run2 %s: %v", rel, err)
		}
		if !bytes.Equal(b1, b2) {
			t.Errorf("non-deterministic output for %s", rel)
		}
	}

	// Verify all four primary token outputs exist and are well-formed.
	checkExists := []string{
		SwiftTokensRelPath,
		SwiftIconsRelPath,
		KotlinTokensRelPath,
		KotlinIconsRelPath,
		XAMLTokensRelPath,
		XAMLIconsRelPath,
		WebTokensCSSRelPath,
		WebIconsSVGRelPath,
		WebIconsTSRelPath,
	}
	for _, rel := range checkExists {
		p := filepath.Join(tmp1, filepath.FromSlash(rel))
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected generated file %s: %v", rel, err)
		}
		if len(data) == 0 {
			t.Errorf("generated file %s is empty", rel)
		}
	}

	// Validate XML well-formedness for XAML, SVG sprite, and every Android drawable.
	xmlFiles := []string{XAMLTokensRelPath, XAMLIconsRelPath, WebIconsSVGRelPath}
	for _, rel := range written1 {
		if strings.HasSuffix(rel, ".xml") {
			xmlFiles = append(xmlFiles, rel)
		}
	}
	for _, rel := range xmlFiles {
		data, err := os.ReadFile(filepath.Join(tmp1, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read xml %s: %v", rel, err)
		}
		var doc any
		if err := xml.Unmarshal(data, &doc); err != nil {
			t.Errorf("invalid XML in %s: %v", rel, err)
		}
	}

	// Validate generated Apple PDF assets have valid PDF 1.4 header, xref, and EOF.
	pdfCount := 0
	for _, rel := range written1 {
		if strings.HasSuffix(rel, ".pdf") {
			pdfCount++
			data, err := os.ReadFile(filepath.Join(tmp1, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatalf("read pdf %s: %v", rel, err)
			}
			if !bytes.HasPrefix(data, []byte("%PDF-1.4\n")) || !bytes.Contains(data, []byte("%%EOF\n")) {
				t.Errorf("invalid PDF structure in %s", rel)
			}
		}
	}
	if pdfCount == 0 {
		t.Errorf("expected generated PDF assets for custom icons without SF Symbols")
	}
}

// TestChangingPrimaryUpdatesAllFourPlatforms verifies WP-011 Acceptance:
// "changing primary in tokens.json changes all four"
func TestChangingPrimaryUpdatesAllFourPlatforms(t *testing.T) {
	tokensPath, iconsDir := repoDesignPaths(t)
	origBytes, err := os.ReadFile(tokensPath)
	if err != nil {
		t.Fatalf("read tokens.json: %v", err)
	}

	dirBefore := t.TempDir()
	if _, err := GenerateAll(dirBefore, tokensPath, iconsDir); err != nil {
		t.Fatalf("GenerateAll before: %v", err)
	}

	// Mutate light brand.primary to a different WCAG-compliant primary (#2563EB).
	var raw map[string]any
	if err := json.Unmarshal(origBytes, &raw); err != nil {
		t.Fatalf("unmarshal tokens.json: %v", err)
	}
	colors := raw["colors"].(map[string]any)
	light := colors["light"].(map[string]any)
	brand := light["brand"].(map[string]any)
	brand["primary"] = "#1D4ED8"

	mutatedBytes, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		t.Fatalf("marshal mutated tokens: %v", err)
	}
	mutatedPath := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(mutatedPath, mutatedBytes, 0o644); err != nil {
		t.Fatalf("write mutated tokens: %v", err)
	}

	dirAfter := t.TempDir()
	if _, err := GenerateAll(dirAfter, mutatedPath, iconsDir); err != nil {
		t.Fatalf("GenerateAll after mutation: %v", err)
	}

	targets := []struct {
		rel      string
		wantNew  string
		wantPrev string
	}{
		{SwiftTokensRelPath, "0x1D4ED8", "0x4F46E5"},
		{KotlinTokensRelPath, "0xFF1D4ED8", "0xFF4F46E5"},
		{XAMLTokensRelPath, "#FF1D4ED8", "#FF4F46E5"},
		{WebTokensCSSRelPath, "#1D4ED8", "#4F46E5"},
	}

	for _, tc := range targets {
		before, err := os.ReadFile(filepath.Join(dirBefore, filepath.FromSlash(tc.rel)))
		if err != nil {
			t.Fatalf("read before %s: %v", tc.rel, err)
		}
		after, err := os.ReadFile(filepath.Join(dirAfter, filepath.FromSlash(tc.rel)))
		if err != nil {
			t.Fatalf("read after %s: %v", tc.rel, err)
		}
		if bytes.Equal(before, after) {
			t.Errorf("%s did not change when brand.primary changed", tc.rel)
		}
		if !strings.Contains(string(before), tc.wantPrev) {
			t.Errorf("%s before missing %s", tc.rel, tc.wantPrev)
		}
		if !strings.Contains(string(after), tc.wantNew) {
			t.Errorf("%s after missing %s", tc.rel, tc.wantNew)
		}
	}
}

func TestValidationRejectsBrokenTokens(t *testing.T) {
	tokensPath, _ := repoDesignPaths(t)
	origBytes, err := os.ReadFile(tokensPath)
	if err != nil {
		t.Fatalf("read tokens.json: %v", err)
	}

	t.Run("missing dark key", func(t *testing.T) {
		var raw map[string]any
		_ = json.Unmarshal(origBytes, &raw)
		delete(raw["colors"].(map[string]any)["dark"].(map[string]any)["brand"].(map[string]any), "primary")
		b, _ := json.Marshal(raw)
		if _, err := Parse(b); err == nil {
			t.Fatalf("expected error for missing dark key")
		}
	})

	t.Run("off-grid spacing", func(t *testing.T) {
		var raw map[string]any
		_ = json.Unmarshal(origBytes, &raw)
		raw["spacing"].(map[string]any)["bad"] = 5
		b, _ := json.Marshal(raw)
		if _, err := Parse(b); err == nil {
			t.Fatalf("expected error for off-grid spacing value 5")
		}
	})

	t.Run("low contrast fails check", func(t *testing.T) {
		var raw map[string]any
		_ = json.Unmarshal(origBytes, &raw)
		raw["colors"].(map[string]any)["light"].(map[string]any)["brand"].(map[string]any)["primary"] = "#D1D5DB"
		b, _ := json.Marshal(raw)
		ts, err := Parse(b)
		if err != nil {
			t.Fatalf("Parse unexpectedly failed: %v", err)
		}
		if _, err := CheckContrast(ts); err == nil {
			t.Fatalf("expected contrast failure for #FFFFFF on #D1D5DB")
		}
	})
}
