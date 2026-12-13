package main

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/CodeByVoid/guildhall/design/gen/tokens"
)

// Finding describes a single hardcoded design token violation.
type Finding struct {
	File   string
	Line   int
	Kind   string // "colour", "point size", "corner radius"
	Raw    string
	Tokens []string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: hardcoded %s %s matches design token(s): %s",
		f.File, f.Line, f.Kind, f.Raw, strings.Join(f.Tokens, ", "))
}

// DefaultClientRoots are the client directories scanned by default.
var DefaultClientRoots = []string{"apple", "android", "windows", "web"}

var scannedExtensions = map[string]bool{
	".swift":  true,
	".kt":     true,
	".xaml":   true,
	".cs":     true,
	".ts":     true,
	".tsx":    true,
	".svelte": true,
	".css":    true,
}

var skipDirNames = map[string]bool{
	".git":         true,
	"node_modules": true,
	"dist":         true,
	"build":        true,
	".build":       true,
	"obj":          true,
	"bin":          true,
	".gradle":      true,
	"DerivedData":  true,
}

var excludedRelPrefixes = []string{
	"apple/GuildKit/Sources/GuildKitDesign/Gen",
	"apple/GuildKit/Sources/GuildKitCore/Gen",
	"android/core/designsystem/build/generated",
	"android/core/model/build/generated",
	"windows/src/GuildHall.Design/Gen",
	"windows/src/GuildHall.Core/Gen",
	"web/src/lib/gen",
}

var excludedRelFiles = map[string]bool{
	tokens.WebTokensCSSRelPath: true,
	tokens.WebIconsSVGRelPath:  true,
	tokens.WebIconsTSRelPath:   true,
}

var (
	reHex68     = regexp.MustCompile(`(?:^|[^0-9A-Za-z_])(#(?:[0-9A-Fa-f]{8}|[0-9A-Fa-f]{6}))\b`)
	reHex3Val   = regexp.MustCompile(`(?::|=|\s|,|\()(#([0-9A-Fa-f]{3}))\b`)
	reColor0x   = regexp.MustCompile(`\b(?:Color|UIColor|NSColor)\s*\([^)]*(0[xX](?:[Ff]{2})?([0-9A-Fa-f]{6}))\b`)
	reSwiftFont = regexp.MustCompile(`(?:Font\.system|font\s*\(\s*\.system|systemFont|monospacedSystemFont)\s*\([^)]*(?:size|ofSize)\s*:\s*([0-9]+(?:\.[0-9]+)?)`)
	reSwiftFS   = regexp.MustCompile(`\.fontSize\s*\(\s*([0-9]+(?:\.[0-9]+)?)\s*\)`)
	reSwiftRad  = regexp.MustCompile(`\bcornerRadius\s*[:(]\s*([0-9]+(?:\.[0-9]+)?)`)
	reKotlinSP  = regexp.MustCompile(`\b([0-9]+(?:\.[0-9]+)?)\.sp\b`)
	reKotlinRad = regexp.MustCompile(`\bRoundedCornerShape\s*\(\s*([0-9]+(?:\.[0-9]+)?)\.dp\s*\)`)
	reXAMLFont  = regexp.MustCompile(`\bFontSize\s*=\s*"?([0-9]+(?:\.[0-9]+)?)"?`)
	reXAMLRad   = regexp.MustCompile(`\bCornerRadius\s*=\s*"([0-9]+(?:\.[0-9]+)?)"`)
	reCSSFont   = regexp.MustCompile(`\bfont-size\s*:\s*([0-9]+(?:\.[0-9]+)?)(?:px|pt)\b`)
	reJSFont    = regexp.MustCompile(`\bfontSize\s*:\s*['"]?([0-9]+(?:\.[0-9]+)?)(?:px|pt)?['"]?`)
	reCSSRad    = regexp.MustCompile(`\bborder-radius\s*:\s*([0-9]+(?:\.[0-9]+)?)(?:px|pt)\b`)
)

// Linter checks client files against a loaded TokenSet.
type Linter struct {
	colorsByHex map[string][]string
	pointSizes  map[string][]string
	radiusSizes map[string][]string
}

// NewLinter constructs a Linter from a validated TokenSet.
func NewLinter(ts *tokens.TokenSet) *Linter {
	return &Linter{
		colorsByHex: ts.ColorTokensByHex(),
		pointSizes:  ts.PointSizes(),
		radiusSizes: ts.RadiusSizes(),
	}
}

// ScanRoots walks each root relative to repoRoot (if it exists) and returns all
// findings sorted deterministically.
func (l *Linter) ScanRoots(repoRoot string, roots []string) ([]Finding, error) {
	var findings []Finding
	for _, r := range roots {
		absDir := filepath.Join(repoRoot, r)
		info, err := os.Stat(absDir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", absDir, err)
		}
		if !info.IsDir() {
			rel, _ := filepath.Rel(repoRoot, absDir)
			ff, err := l.ScanFile(absDir, filepath.ToSlash(rel))
			if err != nil {
				return nil, err
			}
			findings = append(findings, ff...)
			continue
		}
		err = filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(repoRoot, path)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if d.IsDir() {
				if skipDirNames[d.Name()] || isExcludedPrefix(relSlash) {
					return filepath.SkipDir
				}
				return nil
			}
			if excludedRelFiles[relSlash] || isExcludedPrefix(relSlash) {
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			if !scannedExtensions[ext] {
				return nil
			}
			ff, err := l.ScanFile(path, relSlash)
			if err != nil {
				return err
			}
			findings = append(findings, ff...)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", absDir, err)
		}
	}

	sort.Slice(findings, func(i, j int) bool {
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		if findings[i].Line != findings[j].Line {
			return findings[i].Line < findings[j].Line
		}
		if findings[i].Kind != findings[j].Kind {
			return findings[i].Kind < findings[j].Kind
		}
		return findings[i].Raw < findings[j].Raw
	})
	return findings, nil
}

// ScanFile scans one source file and returns any hardcoded token findings.
func (l *Linter) ScanFile(absPath, displayPath string) ([]Finding, error) {
	f, err := os.Open(absPath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", absPath, err)
	}
	defer func() { _ = f.Close() }()

	ext := strings.ToLower(filepath.Ext(absPath))
	var findings []Finding
	sc := bufio.NewScanner(f)
	// Support long lines (e.g. minified SVGs or inline strings).
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if lineNo <= 3 && strings.Contains(line, "Code generated") && strings.Contains(line, "DO NOT EDIT") {
			return nil, nil
		}
		if strings.Contains(line, "tokenlint:ignore") {
			continue
		}
		findings = append(findings, l.scanLine(displayPath, ext, lineNo, line)...)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", absPath, err)
	}
	return findings, nil
}

func (l *Linter) scanLine(file, ext string, lineNo int, line string) []Finding {
	var out []Finding
	seenOnLine := make(map[string]bool)
	add := func(kind, raw string, toks []string) {
		key := kind + ":" + raw
		if seenOnLine[key] {
			return
		}
		seenOnLine[key] = true
		out = append(out, Finding{
			File:   file,
			Line:   lineNo,
			Kind:   kind,
			Raw:    raw,
			Tokens: toks,
		})
	}

	// 1. Hex colours (#RRGGBB, #RRGGBBAA, XAML #AARRGGBB).
	for _, m := range reHex68.FindAllStringSubmatch(line, -1) {
		raw := m[1]
		if toks := l.lookupHex(raw); len(toks) > 0 {
			add("colour", raw, toks)
		}
	}
	if ext == ".css" || ext == ".svelte" || ext == ".xaml" {
		for _, m := range reHex3Val.FindAllStringSubmatch(line, -1) {
			raw := m[1]
			digits := strings.ToUpper(m[2])
			expanded := fmt.Sprintf("#%c%c%c%c%c%c",
				digits[0], digits[0], digits[1], digits[1], digits[2], digits[2])
			if toks := l.colorsByHex[expanded]; len(toks) > 0 {
				add("colour", raw, toks)
			}
		}
	}
	if ext == ".swift" || ext == ".kt" || ext == ".cs" {
		for _, m := range reColor0x.FindAllStringSubmatch(line, -1) {
			raw := m[1]
			norm := "#" + strings.ToUpper(m[2])
			if toks := l.colorsByHex[norm]; len(toks) > 0 {
				add("colour", raw, toks)
			}
		}
	}

	// 2. Hardcoded point sizes & corner radii per language syntax.
	checkPoint := func(re *regexp.Regexp) {
		for _, m := range re.FindAllStringSubmatch(line, -1) {
			norm := normalizeNumeric(m[1])
			if toks := l.pointSizes[norm]; len(toks) > 0 {
				add("point size", m[1], toks)
			}
		}
	}
	checkRadius := func(re *regexp.Regexp) {
		for _, m := range re.FindAllStringSubmatch(line, -1) {
			norm := normalizeNumeric(m[1])
			if toks := l.radiusSizes[norm]; len(toks) > 0 {
				add("corner radius", m[1], toks)
			}
		}
	}

	switch ext {
	case ".swift":
		checkPoint(reSwiftFont)
		checkPoint(reSwiftFS)
		checkRadius(reSwiftRad)
	case ".kt":
		checkPoint(reKotlinSP)
		checkRadius(reKotlinRad)
	case ".xaml", ".cs":
		checkPoint(reXAMLFont)
		checkRadius(reXAMLRad)
	case ".css", ".svelte", ".ts", ".tsx":
		checkPoint(reCSSFont)
		checkPoint(reJSFont)
		checkRadius(reCSSRad)
	}

	return out
}

func (l *Linter) lookupHex(raw string) []string {
	upper := strings.ToUpper(raw)
	if toks := l.colorsByHex[upper]; len(toks) > 0 {
		return toks
	}
	// Handle 8-digit opaque variants (#FFRRGGBB in WinUI XAML or #RRGGBBFF in CSS).
	if len(upper) == 9 {
		if strings.HasPrefix(upper, "#FF") {
			if toks := l.colorsByHex["#"+upper[3:]]; len(toks) > 0 {
				return toks
			}
		}
		if strings.HasSuffix(upper, "FF") {
			if toks := l.colorsByHex[upper[:7]]; len(toks) > 0 {
				return toks
			}
		}
	}
	return nil
}

func normalizeNumeric(s string) string {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return s
}

func isExcludedPrefix(relSlash string) bool {
	for _, p := range excludedRelPrefixes {
		if relSlash == p || strings.HasPrefix(relSlash, p+"/") {
			return true
		}
	}
	return false
}
