package releasegate

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
)

// MinWCAGNormalTextContrast is the WCAG 2.1 AA minimum contrast ratio for normal text (4.5:1).
const MinWCAGNormalTextContrast = 4.5

// ContrastPairResult records the measured WCAG 2.1 contrast ratio for one foreground/background pair.
type ContrastPairResult struct {
	Theme      string  `json:"theme"`
	Name       string  `json:"name"`
	Foreground string  `json:"foreground"`
	Background string  `json:"background"`
	Ratio      float64 `json:"ratio"`
	Threshold  float64 `json:"threshold"`
	Passed     bool    `json:"passed"`
}

// ContrastReport summarizes contrast evaluation across design tokens.
type ContrastReport struct {
	Passed    bool                 `json:"passed"`
	Threshold float64              `json:"threshold"`
	MinRatio  float64              `json:"min_ratio"`
	Pairs     []ContrastPairResult `json:"pairs"`
	Failures  []ContrastPairResult `json:"failures,omitempty"`
}

type rgb struct {
	r, g, b, a float64
}

// ParseHexColor parses #RRGGBB or #RRGGBBAA hex color strings into normalized [0,1] sRGB channels.
func ParseHexColor(hexStr string) (r, g, b, a float64, err error) {
	s := strings.TrimSpace(hexStr)
	s = strings.TrimPrefix(s, "#")
	if len(s) != 6 && len(s) != 8 {
		return 0, 0, 0, 0, fmt.Errorf("releasegate: invalid hex color %q", hexStr)
	}
	rv, err := strconv.ParseUint(s[0:2], 16, 8)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("releasegate: invalid red channel in %q: %w", hexStr, err)
	}
	gv, err := strconv.ParseUint(s[2:4], 16, 8)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("releasegate: invalid green channel in %q: %w", hexStr, err)
	}
	bv, err := strconv.ParseUint(s[4:6], 16, 8)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("releasegate: invalid blue channel in %q: %w", hexStr, err)
	}
	av := uint64(255)
	if len(s) == 8 {
		av, err = strconv.ParseUint(s[6:8], 16, 8)
		if err != nil {
			return 0, 0, 0, 0, fmt.Errorf("releasegate: invalid alpha channel in %q: %w", hexStr, err)
		}
	}
	return float64(rv) / 255.0, float64(gv) / 255.0, float64(bv) / 255.0, float64(av) / 255.0, nil
}

// ContrastRatio computes the WCAG 2.1 contrast ratio (1.0 to 21.0) between two hex colors.
// If fgHex has an alpha channel < 1.0, it is alpha-composited over bgHex first.
func ContrastRatio(fgHex, bgHex string) (float64, error) {
	fr, fg, fb, fa, err := ParseHexColor(fgHex)
	if err != nil {
		return 0, err
	}
	br, bg, bb, _, err := ParseHexColor(bgHex)
	if err != nil {
		return 0, err
	}
	// Alpha composite foreground over opaque background.
	cFg := rgb{
		r: fr*fa + br*(1-fa),
		g: fg*fa + bg*(1-fa),
		b: fb*fa + bb*(1-fa),
		a: 1,
	}
	cBg := rgb{r: br, g: bg, b: bb, a: 1}

	l1 := relativeLuminance(cFg)
	l2 := relativeLuminance(cBg)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	ratio := (l1 + 0.05) / (l2 + 0.05)
	return math.Round(ratio*100) / 100, nil
}

func relativeLuminance(c rgb) float64 {
	return 0.2126*linearizeSRGB(c.r) + 0.7152*linearizeSRGB(c.g) + 0.0722*linearizeSRGB(c.b)
}

func linearizeSRGB(ch float64) float64 {
	if ch <= 0.03928 {
		return ch / 12.92
	}
	return math.Pow((ch+0.055)/1.055, 2.4)
}

type tokensDoc struct {
	Colors map[string]map[string]map[string]string `json:"colors"`
}

// CheckTokensContrastFile loads design/tokens.json from path and verifies all semantic
// foreground/background pairs across light and dark themes meet minRatio (default 4.5:1).
func CheckTokensContrastFile(tokensPath string, minRatio float64) (*ContrastReport, error) {
	raw, err := os.ReadFile(tokensPath)
	if err != nil {
		return nil, fmt.Errorf("releasegate: read tokens file %q: %w", tokensPath, err)
	}
	return CheckTokensContrast(raw, minRatio)
}

// CheckTokensContrast evaluates semantic foreground/background pairs in design/tokens.json
// across every theme (light and dark) against WCAG 2.1 AA contrast threshold (default 4.5:1).
func CheckTokensContrast(tokensJSON []byte, minRatio float64) (*ContrastReport, error) {
	if minRatio <= 0 {
		minRatio = MinWCAGNormalTextContrast
	}
	var doc tokensDoc
	if err := json.Unmarshal(tokensJSON, &doc); err != nil {
		return nil, fmt.Errorf("releasegate: parse tokens json: %w", err)
	}
	if len(doc.Colors) == 0 {
		return nil, fmt.Errorf("releasegate: tokens json has no colors section")
	}

	type tokenPair struct {
		name  string
		fgGrp string
		fgKey string
		bgGrp string
		bgKey string
	}
	pairSpecs := []tokenPair{
		{"text.primary/surface.primary", "text", "primary", "surface", "primary"},
		{"text.primary/surface.canvas", "text", "primary", "surface", "canvas"},
		{"text.primary/surface.secondary", "text", "primary", "surface", "secondary"},
		{"text.primary/surface.elevated", "text", "primary", "surface", "elevated"},
		{"text.secondary/surface.primary", "text", "secondary", "surface", "primary"},
		{"text.secondary/surface.canvas", "text", "secondary", "surface", "canvas"},
		{"brand.onPrimary/brand.primary", "brand", "onPrimary", "brand", "primary"},
		{"status.success/status.successTint", "status", "success", "status", "successTint"},
		{"status.waiting/status.waitingTint", "status", "waiting", "status", "waitingTint"},
		{"status.warning/status.warningTint", "status", "warning", "status", "warningTint"},
		{"status.failed/status.failedTint", "status", "failed", "status", "failedTint"},
		{"status.critical/status.criticalTint", "status", "critical", "status", "criticalTint"},
		{"status.info/status.infoTint", "status", "info", "status", "infoTint"},
		{"accent.ai/accent.aiTint", "accent", "ai", "accent", "aiTint"},
		{"accent.comment/accent.commentTint", "accent", "comment", "accent", "commentTint"},
		{"terminal.text/terminal.background", "terminal", "text", "terminal", "background"},
		{"terminal.text/terminal.surface", "terminal", "text", "terminal", "surface"},
		{"chip.neutral", "chip", "neutralText", "chip", "neutralBg"},
		{"chip.roleAdmin", "chip", "roleAdminText", "chip", "roleAdminBg"},
		{"chip.roleSuperAdmin", "chip", "roleSuperAdminText", "chip", "roleSuperAdminBg"},
		{"chip.roleExecutive", "chip", "roleExecutiveText", "chip", "roleExecutiveBg"},
		{"chip.roleReleaseManager", "chip", "roleReleaseManagerText", "chip", "roleReleaseManagerBg"},
		{"chip.roleLead", "chip", "roleLeadText", "chip", "roleLeadBg"},
		{"chip.roleDeveloper", "chip", "roleDeveloperText", "chip", "roleDeveloperBg"},
		{"chip.roleBuilder", "chip", "roleBuilderText", "chip", "roleBuilderBg"},
	}

	themes := make([]string, 0, len(doc.Colors))
	for t := range doc.Colors {
		themes = append(themes, t)
	}
	sort.Strings(themes)

	rep := &ContrastReport{
		Passed:    true,
		Threshold: minRatio,
		MinRatio:  21.0,
	}

	for _, theme := range themes {
		palette := doc.Colors[theme]
		for _, spec := range pairSpecs {
			fgHex := palette[spec.fgGrp][spec.fgKey]
			bgHex := palette[spec.bgGrp][spec.bgKey]
			if fgHex == "" || bgHex == "" {
				continue
			}
			ratio, err := ContrastRatio(fgHex, bgHex)
			if err != nil {
				return nil, fmt.Errorf("releasegate: %s %s: %w", theme, spec.name, err)
			}
			passed := ratio >= minRatio
			res := ContrastPairResult{
				Theme:      theme,
				Name:       spec.name,
				Foreground: fgHex,
				Background: bgHex,
				Ratio:      ratio,
				Threshold:  minRatio,
				Passed:     passed,
			}
			rep.Pairs = append(rep.Pairs, res)
			if ratio < rep.MinRatio {
				rep.MinRatio = ratio
			}
			if !passed {
				rep.Passed = false
				rep.Failures = append(rep.Failures, res)
			}
		}
	}

	if len(rep.Pairs) == 0 {
		return nil, fmt.Errorf("releasegate: no semantic foreground/background pairs found in tokens json")
	}
	return rep, nil
}
