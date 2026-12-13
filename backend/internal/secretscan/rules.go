package secretscan

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Rule defines a single secret-detection pattern compatible with gitleaks rules.
type Rule struct {
	ID          string
	Description string
	Regex       *regexp.Regexp
	SecretGroup int     // capture group index containing the secret (0 = full match)
	MinEntropy  float64 // minimum Shannon entropy (bits/char) when > 0
	Keywords    []string
	Allowlist   Allowlist
}

// Allowlist excludes matching file paths, lines/values, or stopwords from findings.
type Allowlist struct {
	Description string
	Paths       []*regexp.Regexp
	Regexes     []*regexp.Regexp
	Stopwords   []string
}

// Config holds the parsed scanning rules and global allowlist (for example from .gitleaks.toml).
type Config struct {
	Title      string
	UseDefault bool
	Rules      []Rule
	Allowlist  Allowlist
}

// DefaultRules returns Guild Hall's built-in gitleaks-compatible secret ruleset.
func DefaultRules() []Rule {
	return []Rule{
		{
			ID:          "aws-access-token",
			Description: "AWS Access Key ID",
			Regex:       regexp.MustCompile(`\b(?:A3T[A-Z0-9]|AKIA|ASIA|ABIA|ACCA)[A-Z2-7]{16}\b`),
			SecretGroup: 0,
			Keywords:    []string{"akia", "asia", "abia", "acca", "a3t"},
		},
		{
			ID:          "aws-secret-access-key",
			Description: "AWS Secret Access Key",
			Regex:       regexp.MustCompile(`(?i)(?:aws[_-]?secret[_-]?(?:access[_-]?)?key)\s*[:=]\s*["']?([A-Za-z0-9/+=]{40})["']?`),
			SecretGroup: 1,
			MinEntropy:  3.6,
			Keywords:    []string{"aws"},
		},
		{
			ID:          "github-pat",
			Description: "GitHub Personal Access Token",
			Regex:       regexp.MustCompile(`\bghp_[0-9a-zA-Z]{36}\b`),
			SecretGroup: 0,
			Keywords:    []string{"ghp_"},
		},
		{
			ID:          "github-fine-grained-pat",
			Description: "GitHub Fine-Grained Personal Access Token",
			Regex:       regexp.MustCompile(`\bgithub_pat_[0-9a-zA-Z_]{82}\b`),
			SecretGroup: 0,
			Keywords:    []string{"github_pat_"},
		},
		{
			ID:          "github-oauth",
			Description: "GitHub OAuth Access Token",
			Regex:       regexp.MustCompile(`\bgho_[0-9a-zA-Z]{36}\b`),
			SecretGroup: 0,
			Keywords:    []string{"gho_"},
		},
		{
			ID:          "github-app-token",
			Description: "GitHub App Installation or User Token",
			Regex:       regexp.MustCompile(`\b(?:ghu|ghs)_[0-9a-zA-Z]{36}\b`),
			SecretGroup: 0,
			Keywords:    []string{"ghu_", "ghs_"},
		},
		{
			ID:          "private-key",
			Description: "PEM-encoded Private Key",
			Regex:       regexp.MustCompile(`-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----`),
			SecretGroup: 0,
			Keywords:    []string{"private key-----"},
		},
		{
			ID:          "age-secret-key",
			Description: "age X25519 Private Identity Key",
			Regex:       regexp.MustCompile(`\bAGE-SECRET-KEY-1[0-9A-Z]{58}\b`),
			SecretGroup: 0,
			Keywords:    []string{"age-secret-key-1"},
		},
		{
			ID:          "slack-access-token",
			Description: "Slack Bot/User/App Access Token",
			Regex:       regexp.MustCompile(`\bxox(?:b|p|a|o|r|s)-[0-9A-Za-z-]{10,}\b`),
			SecretGroup: 0,
			Keywords:    []string{"xox"},
		},
		{
			ID:          "slack-webhook-url",
			Description: "Slack Incoming Webhook URL",
			Regex:       regexp.MustCompile(`https://hooks\.slack\.com/services/T[a-zA-Z0-9_]+/B[a-zA-Z0-9_]+/[a-zA-Z0-9_]+`),
			SecretGroup: 0,
			Keywords:    []string{"hooks.slack.com"},
		},
		{
			ID:          "feishu-webhook-token",
			Description: "Feishu / Lark Custom Bot Webhook URL",
			Regex:       regexp.MustCompile(`https://open\.(?:feishu\.cn|larksuite\.com)/open-apis/bot/v2/hook/[0-9a-fA-F-]{16,}`),
			SecretGroup: 0,
			Keywords:    []string{"open-apis/bot/v2/hook/"},
		},
		{
			ID:          "feishu-app-secret",
			Description: "Feishu / Lark App Secret",
			Regex:       regexp.MustCompile(`(?i)(?:feishu|lark)[_-]?app[_-]?secret\s*[:=]\s*["']?([A-Za-z0-9_-]{24,64})["']?`),
			SecretGroup: 1,
			MinEntropy:  3.3,
			Keywords:    []string{"feishu", "lark"},
		},
		{
			ID:          "generic-api-key",
			Description: "Generic High-Entropy API Key or Secret Token",
			Regex:       regexp.MustCompile(`(?i)(?:api[_-]?key|secret[_-]?key|access[_-]?token|auth[_-]?token|client[_-]?secret|bearer[_-]?token)\s*[:=]\s*["']?([A-Za-z0-9_/+=-]{20,128})["']?`),
			SecretGroup: 1,
			MinEntropy:  3.5,
			Keywords:    []string{"api", "secret", "token"},
		},
	}
}

// DefaultConfig returns the built-in Guild Hall secret-scanning configuration.
func DefaultConfig() *Config {
	return &Config{
		Title:      "Guild Hall default secret-scanning policy",
		UseDefault: true,
		Rules:      DefaultRules(),
		Allowlist: Allowlist{
			Description: "Built-in allowlist for SOPS encrypted envelopes and generated fixtures",
			Regexes: []*regexp.Regexp{
				regexp.MustCompile(`ENC\[AES256_GCM,data:[A-Za-z0-9+/=]+,iv:[A-Za-z0-9+/=]+,tag:[A-Za-z0-9+/=]+,type:[a-z]+\]`),
			},
			Stopwords: []string{
				"changeme",
				"your_api_key_here",
				"placeholder",
				"example_only",
			},
		},
	}
}

// LoadConfigFile parses a gitleaks-compatible .gitleaks.toml file.
// When useDefault is true (or omitted under [extend]), custom rules are appended
// onto (or override by ID) DefaultRules.
func LoadConfigFile(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("secretscan: read config %q: %w", path, err)
	}
	return ParseGitleaksTOML(raw)
}

type rawRule struct {
	id          string
	description string
	regex       string
	secretGroup int
	entropy     float64
	keywords    []string
	allowPaths  []string
	allowRegex  []string
	allowStops  []string
}

// ParseGitleaksTOML parses a subset of gitleaks v8 TOML syntax covering title,
// [extend], [allowlist], [[rules]], and [rules.allowlist].
func ParseGitleaksTOML(raw []byte) (*Config, error) {
	cfg := &Config{UseDefault: true}

	var (
		section    string
		curRule    *rawRule
		rawRules   []*rawRule
		globalPath []string
		globalRx   []string
		globalStop []string
		globalDesc string
	)

	// Collapse multi-line bracketed arrays into single logical lines before key=value parsing.
	lines, err := joinTOMLMultilineArrays(string(raw))
	if err != nil {
		return nil, fmt.Errorf("secretscan: parse toml: %w", err)
	}

	for lineNo, line := range lines {
		clean := strings.TrimSpace(stripTOMLComment(line))
		if clean == "" {
			continue
		}
		if strings.HasPrefix(clean, "[[") && strings.HasSuffix(clean, "]]") {
			name := strings.TrimSpace(clean[2 : len(clean)-2])
			switch name {
			case "rules":
				r := &rawRule{}
				rawRules = append(rawRules, r)
				curRule = r
				section = "rules"
			case "allowlists":
				section = "allowlist"
			default:
				section = name
			}
			continue
		}
		if strings.HasPrefix(clean, "[") && strings.HasSuffix(clean, "]") {
			section = strings.TrimSpace(clean[1 : len(clean)-1])
			continue
		}

		eq := strings.IndexByte(clean, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("secretscan: invalid toml statement at logical line %d: %q", lineNo+1, clean)
		}
		key := strings.TrimSpace(clean[:eq])
		val := strings.TrimSpace(clean[eq+1:])

		switch section {
		case "":
			if key == "title" {
				s, err := parseTOMLString(val)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse title: %w", err)
				}
				cfg.Title = s
			}
		case "extend":
			if key == "useDefault" {
				b, err := strconv.ParseBool(val)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse extend.useDefault: %w", err)
				}
				cfg.UseDefault = b
			}
		case "allowlist":
			if err := applyAllowlistKV(key, val, &globalDesc, &globalPath, &globalRx, &globalStop); err != nil {
				return nil, err
			}
		case "rules":
			if curRule == nil {
				continue
			}
			switch key {
			case "id":
				s, err := parseTOMLString(val)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse rule id: %w", err)
				}
				curRule.id = s
			case "description":
				s, err := parseTOMLString(val)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse rule description: %w", err)
				}
				curRule.description = s
			case "regex":
				s, err := parseTOMLString(val)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse rule regex: %w", err)
				}
				curRule.regex = s
			case "secretGroup":
				n, err := strconv.Atoi(val)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse rule secretGroup: %w", err)
				}
				curRule.secretGroup = n
			case "entropy":
				f, err := strconv.ParseFloat(val, 64)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse rule entropy: %w", err)
				}
				curRule.entropy = f
			case "keywords":
				arr, err := parseTOMLStringArray(val)
				if err != nil {
					return nil, fmt.Errorf("secretscan: parse rule keywords: %w", err)
				}
				curRule.keywords = append(curRule.keywords, arr...)
			}
		case "rules.allowlist":
			if curRule == nil {
				continue
			}
			var unusedDesc string
			if err := applyAllowlistKV(key, val, &unusedDesc, &curRule.allowPaths, &curRule.allowRegex, &curRule.allowStops); err != nil {
				return nil, err
			}
		}
	}

	globalAL, err := compileAllowlist(globalDesc, globalPath, globalRx, globalStop)
	if err != nil {
		return nil, err
	}
	cfg.Allowlist = globalAL

	var rules []Rule
	byID := make(map[string]int)
	if cfg.UseDefault {
		for _, r := range DefaultRules() {
			byID[r.ID] = len(rules)
			rules = append(rules, r)
		}
	}
	for _, rr := range rawRules {
		if strings.TrimSpace(rr.id) == "" {
			return nil, fmt.Errorf("secretscan: rule missing id")
		}
		if strings.TrimSpace(rr.regex) == "" {
			return nil, fmt.Errorf("secretscan: rule %q missing regex", rr.id)
		}
		re, err := regexp.Compile(rr.regex)
		if err != nil {
			return nil, fmt.Errorf("secretscan: compile rule %q regex: %w", rr.id, err)
		}
		al, err := compileAllowlist("", rr.allowPaths, rr.allowRegex, rr.allowStops)
		if err != nil {
			return nil, fmt.Errorf("secretscan: rule %q allowlist: %w", rr.id, err)
		}
		kw := make([]string, 0, len(rr.keywords))
		for _, k := range rr.keywords {
			kw = append(kw, strings.ToLower(k))
		}
		compiled := Rule{
			ID:          rr.id,
			Description: rr.description,
			Regex:       re,
			SecretGroup: rr.secretGroup,
			MinEntropy:  rr.entropy,
			Keywords:    kw,
			Allowlist:   al,
		}
		if idx, exists := byID[compiled.ID]; exists {
			rules[idx] = compiled
		} else {
			byID[compiled.ID] = len(rules)
			rules = append(rules, compiled)
		}
	}
	cfg.Rules = rules
	return cfg, nil
}

func applyAllowlistKV(key, val string, desc *string, paths, regexes, stops *[]string) error {
	switch key {
	case "description":
		s, err := parseTOMLString(val)
		if err != nil {
			return fmt.Errorf("secretscan: parse allowlist description: %w", err)
		}
		*desc = s
	case "paths":
		arr, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("secretscan: parse allowlist paths: %w", err)
		}
		*paths = append(*paths, arr...)
	case "regexes":
		arr, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("secretscan: parse allowlist regexes: %w", err)
		}
		*regexes = append(*regexes, arr...)
	case "stopwords":
		arr, err := parseTOMLStringArray(val)
		if err != nil {
			return fmt.Errorf("secretscan: parse allowlist stopwords: %w", err)
		}
		*stops = append(*stops, arr...)
	}
	return nil
}

func compileAllowlist(desc string, paths, regexes, stops []string) (Allowlist, error) {
	al := Allowlist{Description: desc}
	for _, p := range paths {
		re, err := regexp.Compile(p)
		if err != nil {
			return Allowlist{}, fmt.Errorf("compile allowlist path %q: %w", p, err)
		}
		al.Paths = append(al.Paths, re)
	}
	for _, r := range regexes {
		re, err := regexp.Compile(r)
		if err != nil {
			return Allowlist{}, fmt.Errorf("compile allowlist regex %q: %w", r, err)
		}
		al.Regexes = append(al.Regexes, re)
	}
	for _, s := range stops {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" {
			al.Stopwords = append(al.Stopwords, s)
		}
	}
	return al, nil
}

func (a Allowlist) matchesPath(filePath string) bool {
	for _, re := range a.Paths {
		if re.MatchString(filePath) {
			return true
		}
	}
	return false
}

func (a Allowlist) matchesValueOrLine(secret, line string) bool {
	for _, re := range a.Regexes {
		if re.MatchString(secret) || re.MatchString(line) {
			return true
		}
	}
	low := strings.ToLower(secret)
	for _, stop := range a.Stopwords {
		if strings.Contains(low, stop) {
			return true
		}
	}
	return false
}

// ShannonEntropy computes Shannon entropy in bits per byte for s.
func ShannonEntropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	n := float64(len(s))
	var ent float64
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		ent -= p * math.Log2(p)
	}
	return ent
}

// MaskSecret redacts a detected secret so raw credentials never appear in findings,
// commit refusal errors, thread messages, or audit details.
func MaskSecret(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) <= 8 {
		return "****"
	}
	return s[:4] + "****"
}

func joinTOMLMultilineArrays(src string) ([]string, error) {
	sc := bufio.NewScanner(strings.NewReader(src))
	var out []string
	var buf strings.Builder
	bracketDepth := 0

	for sc.Scan() {
		line := stripTOMLComment(sc.Text())
		trimmed := strings.TrimSpace(line)
		if bracketDepth == 0 {
			if trimmed == "" {
				continue
			}
			// Section headers are single lines.
			if strings.HasPrefix(trimmed, "[") {
				out = append(out, trimmed)
				continue
			}
			buf.Reset()
			buf.WriteString(trimmed)
			bracketDepth = countTOMLBracketDelta(trimmed)
			if bracketDepth <= 0 {
				out = append(out, buf.String())
				bracketDepth = 0
			}
		} else {
			if trimmed != "" {
				buf.WriteByte(' ')
				buf.WriteString(trimmed)
				bracketDepth += countTOMLBracketDelta(trimmed)
			}
			if bracketDepth <= 0 {
				out = append(out, buf.String())
				bracketDepth = 0
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if bracketDepth > 0 {
		return nil, fmt.Errorf("unclosed TOML array")
	}
	return out, nil
}

func stripTOMLComment(line string) string {
	const (
		quoteNone = iota
		quoteSingle
		quoteDouble
		quoteTripleSingle
		quoteTripleDouble
	)
	state := quoteNone
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		switch state {
		case quoteDouble:
			switch ch {
			case '\\':
				escaped = true
			case '"':
				state = quoteNone
			}
		case quoteSingle:
			if ch == '\'' {
				state = quoteNone
			}
		case quoteTripleDouble:
			if ch == '\\' {
				escaped = true
			} else if i+2 < len(line) && line[i:i+3] == `"""` {
				state = quoteNone
				i += 2
			}
		case quoteTripleSingle:
			if i+2 < len(line) && line[i:i+3] == `'''` {
				state = quoteNone
				i += 2
			}
		case quoteNone:
			if i+2 < len(line) && line[i:i+3] == `'''` {
				state = quoteTripleSingle
				i += 2
			} else if i+2 < len(line) && line[i:i+3] == `"""` {
				state = quoteTripleDouble
				i += 2
			} else if ch == '"' {
				state = quoteDouble
			} else if ch == '\'' {
				state = quoteSingle
			} else if ch == '#' {
				return line[:i]
			}
		}
	}
	return line
}

func countTOMLBracketDelta(s string) int {
	const (
		quoteNone = iota
		quoteSingle
		quoteDouble
		quoteTripleSingle
		quoteTripleDouble
	)
	state := quoteNone
	escaped := false
	delta := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		switch state {
		case quoteDouble:
			switch ch {
			case '\\':
				escaped = true
			case '"':
				state = quoteNone
			}
		case quoteSingle:
			if ch == '\'' {
				state = quoteNone
			}
		case quoteTripleDouble:
			if ch == '\\' {
				escaped = true
			} else if i+2 < len(s) && s[i:i+3] == `"""` {
				state = quoteNone
				i += 2
			}
		case quoteTripleSingle:
			if i+2 < len(s) && s[i:i+3] == `'''` {
				state = quoteNone
				i += 2
			}
		case quoteNone:
			if i+2 < len(s) && s[i:i+3] == `'''` {
				state = quoteTripleSingle
				i += 2
			} else if i+2 < len(s) && s[i:i+3] == `"""` {
				state = quoteTripleDouble
				i += 2
			} else if ch == '"' {
				state = quoteDouble
			} else if ch == '\'' {
				state = quoteSingle
			} else if ch == '[' {
				delta++
			} else if ch == ']' {
				delta--
			}
		}
	}
	return delta
}

func parseTOMLString(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if len(s) >= 6 && strings.HasPrefix(s, `'''`) && strings.HasSuffix(s, `'''`) {
		return s[3 : len(s)-3], nil
	}
	if len(s) >= 6 && strings.HasPrefix(s, `"""`) && strings.HasSuffix(s, `"""`) {
		inner := s[3 : len(s)-3]
		u, err := strconv.Unquote(`"` + strings.ReplaceAll(inner, `"`, `\"`) + `"`)
		if err != nil {
			return inner, nil
		}
		return u, nil
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		// TOML literal string (no escaping).
		return s[1 : len(s)-1], nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		u, err := strconv.Unquote(s)
		if err != nil {
			return "", err
		}
		return u, nil
	}
	return "", fmt.Errorf("expected quoted TOML string, got %q", raw)
}

func parseTOMLStringArray(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, fmt.Errorf("expected TOML array, got %q", raw)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return nil, nil
	}
	var out []string
	var cur strings.Builder
	const (
		quoteNone = iota
		quoteSingle
		quoteDouble
		quoteTripleSingle
		quoteTripleDouble
	)
	state := quoteNone
	escaped := false

	flush := func() error {
		token := strings.TrimSpace(cur.String())
		cur.Reset()
		if token == "" {
			return nil
		}
		str, err := parseTOMLString(token)
		if err != nil {
			return err
		}
		out = append(out, str)
		return nil
	}

	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		switch state {
		case quoteDouble:
			cur.WriteByte(ch)
			switch ch {
			case '\\':
				escaped = true
			case '"':
				state = quoteNone
			}
		case quoteSingle:
			cur.WriteByte(ch)
			if ch == '\'' {
				state = quoteNone
			}
		case quoteTripleDouble:
			if ch == '\\' {
				cur.WriteByte(ch)
				escaped = true
			} else if i+2 < len(inner) && inner[i:i+3] == `"""` {
				cur.WriteString(`"""`)
				state = quoteNone
				i += 2
			} else {
				cur.WriteByte(ch)
			}
		case quoteTripleSingle:
			if i+2 < len(inner) && inner[i:i+3] == `'''` {
				cur.WriteString(`'''`)
				state = quoteNone
				i += 2
			} else {
				cur.WriteByte(ch)
			}
		case quoteNone:
			if i+2 < len(inner) && inner[i:i+3] == `'''` {
				cur.WriteString(`'''`)
				state = quoteTripleSingle
				i += 2
			} else if i+2 < len(inner) && inner[i:i+3] == `"""` {
				cur.WriteString(`"""`)
				state = quoteTripleDouble
				i += 2
			} else if ch == '"' {
				state = quoteDouble
				cur.WriteByte(ch)
			} else if ch == '\'' {
				state = quoteSingle
				cur.WriteByte(ch)
			} else if ch == ',' {
				if err := flush(); err != nil {
					return nil, err
				}
			} else {
				cur.WriteByte(ch)
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}
