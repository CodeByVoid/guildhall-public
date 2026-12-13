package tokens

import (
	"fmt"
	"math"
	"strings"
)

// MinContrastAA is the WCAG 2.1 AA normal-text minimum contrast ratio required
// by Dev Plan WP-230 step 8 and Master Plan Part 23.16 (A16).
const MinContrastAA = 4.5

// ContrastResult holds the computed WCAG contrast ratio for one semantic pair.
type ContrastResult struct {
	Theme    string
	FgToken  string
	BgToken  string
	FgHex    string
	BgHex    string
	Ratio    float64
	MinRatio float64
}

// ContrastRatio computes the WCAG 2.1 contrast ratio between two opaque hex
// colours (#RRGGBB). The returned value is in [1.0, 21.0].
func ContrastRatio(fgHex, bgHex string) (float64, error) {
	l1, err := relativeLuminance(fgHex)
	if err != nil {
		return 0, fmt.Errorf("fg %s: %w", fgHex, err)
	}
	l2, err := relativeLuminance(bgHex)
	if err != nil {
		return 0, fmt.Errorf("bg %s: %w", bgHex, err)
	}
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05), nil
}

func relativeLuminance(hex string) (float64, error) {
	r, g, b, a, err := HexToRGBA(hex)
	if err != nil {
		return 0, err
	}
	if a != 0xFF {
		return 0, fmt.Errorf("expected opaque colour, got %s", hex)
	}
	return 0.2126*linearize(r) + 0.7152*linearize(g) + 0.0722*linearize(b), nil
}

func linearize(c uint8) float64 {
	s := float64(c) / 255.0
	if s <= 0.04045 {
		return s / 12.92
	}
	return math.Pow((s+0.055)/1.055, 2.4)
}

// CheckContrast verifies WCAG AA >= 4.5:1 across all readable semantic text,
// status, accent, terminal and chip token pairs in both light and dark themes.
func CheckContrast(ts *TokenSet) ([]ContrastResult, error) {
	type pair struct {
		fgGroup, fgKey string
		bgGroup, bgKey string
	}
	pairs := []pair{
		// Core readable text on surfaces
		{"text", "primary", "surface", "primary"},
		{"text", "primary", "surface", "canvas"},
		{"text", "primary", "surface", "secondary"},
		{"text", "primary", "surface", "elevated"},
		{"text", "secondary", "surface", "primary"},
		{"text", "secondary", "surface", "canvas"},
		{"text", "secondary", "surface", "elevated"},

		// Brand buttons, links and tinted banners
		{"brand", "onPrimary", "brand", "primary"},
		{"brand", "primary", "surface", "primary"},
		{"brand", "primary", "brand", "primaryTint"},

		// Status text on cards and status tints
		{"status", "success", "surface", "primary"},
		{"status", "success", "status", "successTint"},
		{"status", "waiting", "surface", "primary"},
		{"status", "waiting", "status", "waitingTint"},
		{"status", "warning", "surface", "primary"},
		{"status", "warning", "status", "warningTint"},
		{"status", "failed", "surface", "primary"},
		{"status", "failed", "status", "failedTint"},
		{"status", "critical", "surface", "primary"},
		{"status", "critical", "status", "criticalTint"},
		{"status", "info", "surface", "primary"},
		{"status", "info", "status", "infoTint"},

		// AI and Comment accents
		{"accent", "ai", "surface", "primary"},
		{"accent", "ai", "accent", "aiTint"},
		{"accent", "comment", "surface", "primary"},
		{"accent", "comment", "accent", "commentTint"},

		// Terminal console text
		{"terminal", "text", "terminal", "background"},
		{"terminal", "muted", "terminal", "background"},
		{"terminal", "success", "terminal", "background"},
		{"terminal", "warning", "terminal", "background"},
		{"terminal", "error", "terminal", "background"},
		{"terminal", "accent", "terminal", "background"},

		// Profile & role chips
		{"chip", "neutralText", "chip", "neutralBg"},
		{"chip", "roleAdminText", "chip", "roleAdminBg"},
		{"chip", "roleSuperAdminText", "chip", "roleSuperAdminBg"},
		{"chip", "roleExecutiveText", "chip", "roleExecutiveBg"},
		{"chip", "roleReleaseManagerText", "chip", "roleReleaseManagerBg"},
		{"chip", "roleLeadText", "chip", "roleLeadBg"},
		{"chip", "roleDeveloperText", "chip", "roleDeveloperBg"},
		{"chip", "roleBuilderText", "chip", "roleBuilderBg"},
	}

	themes := []struct {
		name   string
		colors map[string]map[string]string
	}{
		{"light", ts.Colors.Light},
		{"dark", ts.Colors.Dark},
	}

	var results []ContrastResult
	var failures []string
	for _, th := range themes {
		for _, p := range pairs {
			fgHex := th.colors[p.fgGroup][p.fgKey]
			bgHex := th.colors[p.bgGroup][p.bgKey]
			ratio, err := ContrastRatio(fgHex, bgHex)
			if err != nil {
				return nil, fmt.Errorf("contrast %s %s.%s/%s.%s: %w", th.name, p.fgGroup, p.fgKey, p.bgGroup, p.bgKey, err)
			}
			res := ContrastResult{
				Theme:    th.name,
				FgToken:  p.fgGroup + "." + p.fgKey,
				BgToken:  p.bgGroup + "." + p.bgKey,
				FgHex:    fgHex,
				BgHex:    bgHex,
				Ratio:    ratio,
				MinRatio: MinContrastAA,
			}
			results = append(results, res)
			if ratio < MinContrastAA {
				failures = append(failures, fmt.Sprintf("%s %s (%s) on %s (%s) = %.2f:1 < %.1f:1",
					th.name, res.FgToken, fgHex, res.BgToken, bgHex, ratio, MinContrastAA))
			}
		}
	}
	if len(failures) > 0 {
		return results, fmt.Errorf("WCAG AA contrast check failed:\n  %s", strings.Join(failures, "\n  "))
	}
	return results, nil
}
