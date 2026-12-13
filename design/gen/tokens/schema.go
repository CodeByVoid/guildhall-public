package tokens

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// TokenSet represents design/tokens.json, the single source of truth for
// Guild Hall colours (light and dark), typography, spacing, radii, elevation
// and motion.
type TokenSet struct {
	Version    string                    `json:"version"`
	Meta       Meta                      `json:"meta"`
	Colors     ColorThemes               `json:"colors"`
	Typography Typography                `json:"typography"`
	Spacing    map[string]int            `json:"spacing"`
	Radii      map[string]int            `json:"radii"`
	Elevation  map[string]ElevationToken `json:"elevation"`
	Motion     Motion                    `json:"motion"`
}

// Meta carries provenance and grid constants for tokens.json.
type Meta struct {
	Spec   string `json:"spec"`
	GridPx int    `json:"gridPx"`
}

// ColorThemes holds paired light and dark semantic colour palettes.
type ColorThemes struct {
	Light map[string]map[string]string `json:"light"`
	Dark  map[string]map[string]string `json:"dark"`
}

// Typography holds font families, weights, and desktop/mobile type scales.
type Typography struct {
	FontFamilies map[string]FontFamily         `json:"fontFamilies"`
	Weights      map[string]int                `json:"weights"`
	Scales       map[string]map[string]TypeDef `json:"scales"`
}

// FontFamily describes a cross-platform font stack.
type FontFamily struct {
	CSS    string `json:"css"`
	XAML   string `json:"xaml"`
	Design string `json:"design"` // "default" or "monospaced"
}

// TypeDef describes one step in a type scale.
type TypeDef struct {
	Size          int     `json:"size"`
	LineHeight    int     `json:"lineHeight"`
	Weight        string  `json:"weight"`
	Family        string  `json:"family"`
	LetterSpacing float64 `json:"letterSpacing"`
}

// ElevationToken describes shadow/elevation parameters across platforms.
type ElevationToken struct {
	Y            int     `json:"y"`
	Blur         int     `json:"blur"`
	Spread       int     `json:"spread"`
	LightOpacity float64 `json:"lightOpacity"`
	DarkOpacity  float64 `json:"darkOpacity"`
	Dp           int     `json:"dp"`
}

// Motion defines transition durations and easing curves.
type Motion struct {
	DurationsMs map[string]int    `json:"durationsMs"`
	Easings     map[string]string `json:"easings"`
}

// ColorEntry is a single flattened, paired light/dark colour token.
type ColorEntry struct {
	Group    string
	Key      string
	DotName  string
	LightHex string
	DarkHex  string
}

// TypeEntry is a single ordered entry in a type scale.
type TypeEntry struct {
	Key string
	Def TypeDef
}

// IntEntry is a single ordered key/value integer token.
type IntEntry struct {
	Key   string
	Value int
}

// ElevationEntry is a single ordered elevation token.
type ElevationEntry struct {
	Key   string
	Token ElevationToken
}

var (
	hexColorRe = regexp.MustCompile(`^#[0-9A-Fa-f]{6}([0-9A-Fa-f]{2})?$`)

	canonicalColorGroups = []string{
		"brand", "text", "surface", "border", "status", "accent", "terminal", "chip",
	}
	canonicalTypeKeys = []string{
		"display", "titleLarge", "title", "headline", "body", "bodyCompact",
		"label", "caption", "micro", "mono", "monoSmall",
	}
	canonicalRadiiKeys = []string{
		"none", "tag", "button", "input", "card", "modal", "pill",
	}
	canonicalElevationKeys = []string{
		"none", "sm", "md", "lg",
	}
	canonicalDurationKeys = []string{
		"instant", "fast", "normal", "slow", "statusAppear",
	}
	canonicalWeightKeys = []string{
		"regular", "medium", "semibold", "bold",
	}
)

// Load reads, decodes and validates a design/tokens.json file.
func Load(path string) (*TokenSet, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read tokens %s: %w", path, err)
	}
	ts, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse tokens %s: %w", path, err)
	}
	return ts, nil
}

// Parse decodes and validates JSON bytes into a TokenSet.
func Parse(data []byte) (*TokenSet, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var ts TokenSet
	if err := dec.Decode(&ts); err != nil {
		return nil, fmt.Errorf("decode tokens json: %w", err)
	}
	if err := ts.Validate(); err != nil {
		return nil, err
	}
	return &ts, nil
}

// Validate checks structural invariants, light/dark parity, hex syntax,
// 4 px spacing grid alignment, and required DP §14.2 tokens.
func (ts *TokenSet) Validate() error {
	if strings.TrimSpace(ts.Version) == "" {
		return fmt.Errorf("tokens version must be non-empty")
	}
	if ts.Meta.GridPx != 4 {
		return fmt.Errorf("meta.gridPx must be 4 (Dev Plan §14.2), got %d", ts.Meta.GridPx)
	}

	// Required colour groups & parity between light and dark.
	for _, g := range canonicalColorGroups {
		if _, ok := ts.Colors.Light[g]; !ok {
			return fmt.Errorf("colors.light missing required group %q", g)
		}
		if _, ok := ts.Colors.Dark[g]; !ok {
			return fmt.Errorf("colors.dark missing required group %q", g)
		}
	}
	if err := checkMapKeysParity("colors", ts.Colors.Light, ts.Colors.Dark); err != nil {
		return err
	}
	for group, lightMap := range ts.Colors.Light {
		darkMap := ts.Colors.Dark[group]
		if err := checkStringMapParity("colors."+group, lightMap, darkMap); err != nil {
			return err
		}
		for k, v := range lightMap {
			if !hexColorRe.MatchString(v) {
				return fmt.Errorf("colors.light.%s.%s invalid hex %q", group, k, v)
			}
			lightMap[k] = strings.ToUpper(v)
		}
		for k, v := range darkMap {
			if !hexColorRe.MatchString(v) {
				return fmt.Errorf("colors.dark.%s.%s invalid hex %q", group, k, v)
			}
			darkMap[k] = strings.ToUpper(v)
		}
	}

	// Required anchor tokens per Dev Plan §14.2 / V6-13 / §19.
	requiredColors := [][2]string{
		{"brand", "primary"},
		{"brand", "primaryTint"},
		{"brand", "onPrimary"},
		{"text", "primary"},
		{"text", "secondary"},
		{"text", "muted"},
		{"surface", "canvas"},
		{"surface", "primary"},
		{"border", "default"},
		{"status", "success"},
		{"status", "waiting"},
		{"status", "warning"},
		{"status", "failed"},
		{"status", "critical"},
		{"status", "info"},
		{"accent", "ai"},
		{"accent", "comment"},
		{"terminal", "background"},
		{"terminal", "text"},
		{"chip", "neutralBg"},
		{"chip", "neutralText"},
		{"chip", "neutralBorder"},
	}
	for _, rc := range requiredColors {
		if _, ok := ts.Colors.Light[rc[0]][rc[1]]; !ok {
			return fmt.Errorf("missing required color token %s.%s", rc[0], rc[1])
		}
	}

	// Typography checks.
	for _, fam := range []string{"sans", "mono"} {
		ff, ok := ts.Typography.FontFamilies[fam]
		if !ok || strings.TrimSpace(ff.CSS) == "" || strings.TrimSpace(ff.XAML) == "" {
			return fmt.Errorf("typography.fontFamilies.%s must define css and xaml stacks", fam)
		}
	}
	for _, w := range canonicalWeightKeys {
		val, ok := ts.Typography.Weights[w]
		if !ok || val < 100 || val > 900 {
			return fmt.Errorf("typography.weights.%s invalid (%d)", w, val)
		}
	}
	desktop, okD := ts.Typography.Scales["desktop"]
	mobile, okM := ts.Typography.Scales["mobile"]
	if !okD || !okM {
		return fmt.Errorf("typography.scales must define both desktop and mobile")
	}
	if err := checkTypeMapParity("typography.scales", desktop, mobile); err != nil {
		return err
	}
	for scaleName, scale := range ts.Typography.Scales {
		for k, def := range scale {
			if def.Size <= 0 {
				return fmt.Errorf("typography.scales.%s.%s size must be > 0", scaleName, k)
			}
			if def.LineHeight < def.Size {
				return fmt.Errorf("typography.scales.%s.%s lineHeight (%d) < size (%d)", scaleName, k, def.LineHeight, def.Size)
			}
			if _, ok := ts.Typography.Weights[def.Weight]; !ok {
				return fmt.Errorf("typography.scales.%s.%s unknown weight %q", scaleName, k, def.Weight)
			}
			if _, ok := ts.Typography.FontFamilies[def.Family]; !ok {
				return fmt.Errorf("typography.scales.%s.%s unknown family %q", scaleName, k, def.Family)
			}
		}
	}

	// Spacing 4 px grid check.
	if len(ts.Spacing) == 0 {
		return fmt.Errorf("spacing must not be empty")
	}
	for k, v := range ts.Spacing {
		if v < 0 || v%ts.Meta.GridPx != 0 {
			return fmt.Errorf("spacing.%s (%d) must be a non-negative multiple of %d", k, v, ts.Meta.GridPx)
		}
	}

	// Radii check (DP §14.2: card, button, tag).
	for _, req := range []string{"card", "button", "tag"} {
		v, ok := ts.Radii[req]
		if !ok || v <= 0 {
			return fmt.Errorf("radii.%s must be present and > 0", req)
		}
	}
	for k, v := range ts.Radii {
		if v < 0 {
			return fmt.Errorf("radii.%s (%d) must be >= 0", k, v)
		}
	}

	// Elevation & motion checks.
	if len(ts.Elevation) == 0 {
		return fmt.Errorf("elevation must not be empty")
	}
	for k, ev := range ts.Elevation {
		if ev.Blur < 0 || ev.Dp < 0 || ev.LightOpacity < 0 || ev.LightOpacity > 1 || ev.DarkOpacity < 0 || ev.DarkOpacity > 1 {
			return fmt.Errorf("elevation.%s has invalid values", k)
		}
	}
	if len(ts.Motion.DurationsMs) == 0 || len(ts.Motion.Easings) == 0 {
		return fmt.Errorf("motion durationsMs and easings must not be empty")
	}
	for k, ms := range ts.Motion.DurationsMs {
		if ms < 0 {
			return fmt.Errorf("motion.durationsMs.%s (%d) must be >= 0", k, ms)
		}
	}

	return nil
}

func checkMapKeysParity(prefix string, a, b map[string]map[string]string) error {
	for k := range a {
		if _, ok := b[k]; !ok {
			return fmt.Errorf("%s: group %q present in light but missing in dark", prefix, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			return fmt.Errorf("%s: group %q present in dark but missing in light", prefix, k)
		}
	}
	return nil
}

func checkStringMapParity(prefix string, a, b map[string]string) error {
	for k := range a {
		if _, ok := b[k]; !ok {
			return fmt.Errorf("%s: key %q present in light but missing in dark", prefix, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			return fmt.Errorf("%s: key %q present in dark but missing in light", prefix, k)
		}
	}
	return nil
}

func checkTypeMapParity(prefix string, a, b map[string]TypeDef) error {
	for k := range a {
		if _, ok := b[k]; !ok {
			return fmt.Errorf("%s: key %q present in desktop but missing in mobile", prefix, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			return fmt.Errorf("%s: key %q present in mobile but missing in desktop", prefix, k)
		}
	}
	return nil
}

// OrderedColors returns all paired colour tokens in deterministic order.
func (ts *TokenSet) OrderedColors() []ColorEntry {
	groups := orderedKeys(ts.Colors.Light, canonicalColorGroups)
	var out []ColorEntry
	for _, g := range groups {
		keys := sortedStringKeys(ts.Colors.Light[g])
		for _, k := range keys {
			out = append(out, ColorEntry{
				Group:    g,
				Key:      k,
				DotName:  g + "." + k,
				LightHex: strings.ToUpper(ts.Colors.Light[g][k]),
				DarkHex:  strings.ToUpper(ts.Colors.Dark[g][k]),
			})
		}
	}
	return out
}

// OrderedScale returns the ordered typography entries for "desktop" or "mobile".
func (ts *TokenSet) OrderedScale(name string) []TypeEntry {
	m := ts.Typography.Scales[name]
	keys := orderedKeys(m, canonicalTypeKeys)
	out := make([]TypeEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, TypeEntry{Key: k, Def: m[k]})
	}
	return out
}

// OrderedSpacing returns spacing entries sorted by ascending pixel value, then key.
func (ts *TokenSet) OrderedSpacing() []IntEntry {
	out := make([]IntEntry, 0, len(ts.Spacing))
	for k, v := range ts.Spacing {
		out = append(out, IntEntry{Key: k, Value: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Value != out[j].Value {
			return out[i].Value < out[j].Value
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// OrderedRadii returns radii entries in canonical order.
func (ts *TokenSet) OrderedRadii() []IntEntry {
	keys := orderedKeys(ts.Radii, canonicalRadiiKeys)
	out := make([]IntEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, IntEntry{Key: k, Value: ts.Radii[k]})
	}
	return out
}

// OrderedElevation returns elevation tokens in canonical order.
func (ts *TokenSet) OrderedElevation() []ElevationEntry {
	keys := orderedKeys(ts.Elevation, canonicalElevationKeys)
	out := make([]ElevationEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, ElevationEntry{Key: k, Token: ts.Elevation[k]})
	}
	return out
}

// OrderedDurations returns motion durations in canonical order.
func (ts *TokenSet) OrderedDurations() []IntEntry {
	keys := orderedKeys(ts.Motion.DurationsMs, canonicalDurationKeys)
	out := make([]IntEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, IntEntry{Key: k, Value: ts.Motion.DurationsMs[k]})
	}
	return out
}

// OrderedWeights returns font weight tokens in canonical order.
func (ts *TokenSet) OrderedWeights() []IntEntry {
	keys := orderedKeys(ts.Typography.Weights, canonicalWeightKeys)
	out := make([]IntEntry, 0, len(keys))
	for _, k := range keys {
		out = append(out, IntEntry{Key: k, Value: ts.Typography.Weights[k]})
	}
	return out
}

// OrderedEasings returns motion easing names sorted alphabetically.
func (ts *TokenSet) OrderedEasings() []string {
	return sortedStringKeys(ts.Motion.Easings)
}

// ColorTokensByHex maps normalized uppercase hex colour values ("#RRGGBB" or
// "#RRGGBBAA") across both light and dark themes to sorted token dot names.
func (ts *TokenSet) ColorTokensByHex() map[string][]string {
	byHex := make(map[string]map[string]struct{})
	add := func(hexVal, tokenName string) {
		h := strings.ToUpper(hexVal)
		if byHex[h] == nil {
			byHex[h] = make(map[string]struct{})
		}
		byHex[h][tokenName] = struct{}{}
	}
	for _, c := range ts.OrderedColors() {
		add(c.LightHex, "color."+c.DotName)
		add(c.DarkHex, "color."+c.DotName)
	}
	out := make(map[string][]string, len(byHex))
	for h, set := range byHex {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		sort.Strings(names)
		out[h] = names
	}
	return out
}

// PointSizes maps integer point size strings (e.g. "14") to sorted typography
// token names that define that size.
func (ts *TokenSet) PointSizes() map[string][]string {
	bySize := make(map[string]map[string]struct{})
	for _, scaleName := range []string{"desktop", "mobile"} {
		for _, entry := range ts.OrderedScale(scaleName) {
			key := strconv.Itoa(entry.Def.Size)
			if bySize[key] == nil {
				bySize[key] = make(map[string]struct{})
			}
			bySize[key]["typography."+scaleName+"."+entry.Key] = struct{}{}
		}
	}
	out := make(map[string][]string, len(bySize))
	for sz, set := range bySize {
		names := make([]string, 0, len(set))
		for n := range set {
			names = append(names, n)
		}
		sort.Strings(names)
		out[sz] = names
	}
	return out
}

// RadiusSizes maps non-zero radius pixel strings (e.g. "5", "7", "10", "14")
// to sorted radii token names. Zero is excluded to avoid noisy lint matches on
// intentional zero corner resets.
func (ts *TokenSet) RadiusSizes() map[string][]string {
	byRadius := make(map[string][]string)
	for _, r := range ts.OrderedRadii() {
		if r.Value <= 0 {
			continue
		}
		key := strconv.Itoa(r.Value)
		byRadius[key] = append(byRadius[key], "radii."+r.Key)
	}
	for k := range byRadius {
		sort.Strings(byRadius[k])
	}
	return byRadius
}

// HexToRGBA parses "#RRGGBB" or "#RRGGBBAA" into 8-bit channels.
func HexToRGBA(hex string) (r, g, b, a uint8, err error) {
	if !hexColorRe.MatchString(hex) {
		return 0, 0, 0, 0, fmt.Errorf("invalid hex colour %q", hex)
	}
	s := hex[1:]
	rv, _ := strconv.ParseUint(s[0:2], 16, 8)
	gv, _ := strconv.ParseUint(s[2:4], 16, 8)
	bv, _ := strconv.ParseUint(s[4:6], 16, 8)
	av := uint64(0xFF)
	if len(s) == 8 {
		av, _ = strconv.ParseUint(s[6:8], 16, 8)
	}
	return uint8(rv), uint8(gv), uint8(bv), uint8(av), nil
}

// HexToARGBUint32 returns 0xAARRGGBB suitable for Compose Color(0xAARRGGBB) and XAML #AARRGGBB.
func HexToARGBUint32(hex string) (uint32, error) {
	r, g, b, a, err := HexToRGBA(hex)
	if err != nil {
		return 0, err
	}
	return uint32(a)<<24 | uint32(r)<<16 | uint32(g)<<8 | uint32(b), nil
}

// HexToXAML returns "#AARRGGBB" uppercase for WinUI XAML Color elements.
func HexToXAML(hex string) (string, error) {
	v, err := HexToARGBUint32(hex)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("#%08X", v), nil
}

// CamelCase joins identifiers into lowerCamelCase (e.g. "brand", "primaryTint" -> "brandPrimaryTint").
func CamelCase(parts ...string) string {
	words := splitWords(parts...)
	if len(words) == 0 {
		return ""
	}
	var b strings.Builder
	for i, w := range words {
		if i == 0 {
			b.WriteString(strings.ToLower(w))
		} else {
			b.WriteString(capitalize(w))
		}
	}
	return b.String()
}

// PascalCase joins identifiers into UpperCamelCase (e.g. "build-node" -> "BuildNode").
func PascalCase(parts ...string) string {
	words := splitWords(parts...)
	var b strings.Builder
	for _, w := range words {
		b.WriteString(capitalize(w))
	}
	return b.String()
}

// KebabCase joins identifiers into kebab-case (e.g. "brand", "primaryTint" -> "brand-primary-tint").
func KebabCase(parts ...string) string {
	words := splitWords(parts...)
	for i, w := range words {
		words[i] = strings.ToLower(w)
	}
	return strings.Join(words, "-")
}

// SnakeCase joins identifiers into snake_case (e.g. "build-node" -> "build_node").
func SnakeCase(parts ...string) string {
	words := splitWords(parts...)
	for i, w := range words {
		words[i] = strings.ToLower(w)
	}
	return strings.Join(words, "_")
}

func splitWords(parts ...string) []string {
	var out []string
	for _, p := range parts {
		var cur []rune
		flush := func() {
			if len(cur) > 0 {
				out = append(out, string(cur))
				cur = nil
			}
		}
		runes := []rune(p)
		for i, r := range runes {
			if r == '-' || r == '_' || r == '.' || unicode.IsSpace(r) {
				flush()
				continue
			}
			if i > 0 && unicode.IsUpper(r) && len(cur) > 0 {
				prev := cur[len(cur)-1]
				if unicode.IsLower(prev) || unicode.IsDigit(prev) {
					flush()
				}
			}
			cur = append(cur, r)
		}
		flush()
	}
	return out
}

func capitalize(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(strings.ToLower(s))
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

func orderedKeys[V any](m map[string]V, preferred []string) []string {
	seen := make(map[string]bool, len(m))
	out := make([]string, 0, len(m))
	for _, k := range preferred {
		if _, ok := m[k]; ok {
			out = append(out, k)
			seen[k] = true
		}
	}
	var rest []string
	for k := range m {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func sortedStringKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
