package main

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// LintError describes one validation failure in the translation catalog or glossary.
type LintError struct {
	Rule    string
	File    string
	Key     string
	Line    int
	Message string
}

func (e LintError) Error() string {
	loc := e.File
	if e.Line > 0 {
		loc = fmt.Sprintf("%s:%d", e.File, e.Line)
	}
	if e.Key != "" {
		return fmt.Sprintf("[%s] %s (%s): %s", e.Rule, loc, e.Key, e.Message)
	}
	return fmt.Sprintf("[%s] %s: %s", e.Rule, loc, e.Message)
}

var (
	// Valid stable dot-separated identifier key (never English prose).
	validKeyRE = regexp.MustCompile(`^[a-z][a-zA-Z0-9_]*(\.[a-zA-Z0-9_]+)+$`)

	// [V6] WP-012 step 2a mandatory clock-time pattern:
	// matches \b0?[0-9]:[0-5][0-9]\b or \b[12][0-9]:[0-5][0-9]\b.
	clockTimeRE = regexp.MustCompile(`\b(?:0?[0-9]:[0-5][0-9]|[12][0-9]:[0-5][0-9])\b`)

	// DP §14.3: literal 01:00 or 05:00 forbidden in any catalog value.
	defaultWindowLiteralRE = regexp.MustCompile(`\b(?:01:00|05:00)\b`)

	// Key prefixes where any literal clock time is forbidden (WP-012 step 2a, WP-230 step 3, DP §14.3, MP C35).
	noClockTimePrefixes = []string{
		"turn.wait.",
		"job.wait.",
		"hub.window.",
		"hub.status.",
		"wall.footer.",
		"window.",
		"admin.window.",
		"schedule.window.",
	}

	// RequiredV6GlossaryTerms lists all 13 mandatory v6 glossary terms from WP-230 step 4
	// (DP Appendix v6, §14.3). Every term must appear in i18n/glossary.yaml (as en or en_aliases)
	// with non-empty en, zh-Hans, and zh_forbidden synonyms.
	RequiredV6GlossaryTerms = []string{
		"super_admin",
		"owner designation",
		"on-duty",
		"handover",
		"alert inbox",
		"emergency action",
		"archive remote",
		"backup target",
		"cloud runner",
		"developer account",
		"Windows signing provider",
		"8 GB baseline",
		"E level",
	}

	// Forbidden key prefixes representing unconditional/default budget warnings, banners, alerts,
	// waits, or stops that must never leak when nullable budgets are unset (Q6, WP-199, WP-230 step 5, R50).
	forbiddenNullBudgetKeyPrefixes = []string{
		"budget.warn",
		"budget.banner",
		"budget.wait",
		"budget.stop",
		"budget.alert",
		"budget.default",
	}
)

// LintBundle runs all WP-012 / DP §14.3 / R22 / R37 / R46 lint checks on a loaded Bundle.
func LintBundle(b *Bundle) []LintError {
	var errs []LintError

	// 1. Forbidden locale files (R22: never zh-CN).
	for _, name := range b.UnexpectedMsg {
		if strings.Contains(strings.ToLower(name), "zh-cn") {
			errs = append(errs, LintError{
				Rule:    "locale-id",
				File:    "messages/" + name,
				Message: "locale id zh-CN is forbidden (R22); use zh-Hans.yaml",
			})
		} else {
			errs = append(errs, LintError{
				Rule:    "locale-id",
				File:    "messages/" + name,
				Message: "unexpected message catalog file; only en.yaml and zh-Hans.yaml are supported",
			})
		}
	}

	// 2. Validate glossary schema and locale IDs.
	errs = append(errs, lintGlossary(b.Glossary)...)

	// 3. Key format, non-empty values, and en <-> zh-Hans parity.
	allKeysMap := make(map[string]struct{}, len(b.EN.Keys)+len(b.ZhHans.Keys))
	for _, k := range b.EN.Keys {
		allKeysMap[k] = struct{}{}
	}
	for _, k := range b.ZhHans.Keys {
		allKeysMap[k] = struct{}{}
	}
	allKeys := make([]string, 0, len(allKeysMap))
	for k := range allKeysMap {
		allKeys = append(allKeys, k)
	}
	sort.Strings(allKeys)

	for _, key := range allKeys {
		enVal, hasEN := b.EN.Entries[key]
		zhVal, hasZH := b.ZhHans.Entries[key]

		if hasEN && !validKeyRE.MatchString(key) {
			errs = append(errs, LintError{
				Rule:    "key-format",
				File:    "messages/en.yaml",
				Key:     key,
				Line:    b.EN.Lines[key],
				Message: "key must be a stable dot-separated identifier (never English prose)",
			})
		}
		if hasZH && !hasEN && !validKeyRE.MatchString(key) {
			errs = append(errs, LintError{
				Rule:    "key-format",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    b.ZhHans.Lines[key],
				Message: "key must be a stable dot-separated identifier (never English prose)",
			})
		}

		if hasEN && !hasZH {
			errs = append(errs, LintError{
				Rule:    "missing-key",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Message: "key present in en.yaml is missing in zh-Hans.yaml",
			})
			continue
		}
		if hasZH && !hasEN {
			errs = append(errs, LintError{
				Rule:    "missing-key",
				File:    "messages/en.yaml",
				Key:     key,
				Message: "key present in zh-Hans.yaml is missing in en.yaml",
			})
			continue
		}

		if strings.TrimSpace(enVal) == "" {
			errs = append(errs, LintError{
				Rule:    "empty-value",
				File:    "messages/en.yaml",
				Key:     key,
				Line:    b.EN.Lines[key],
				Message: "translation value must not be empty",
			})
		}
		if strings.TrimSpace(zhVal) == "" {
			errs = append(errs, LintError{
				Rule:    "empty-value",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    b.ZhHans.Lines[key],
				Message: "translation value must not be empty",
			})
		}

		// 4. Parse ICU MessageFormat for both locales.
		enAST, enErr := ParseICU(enVal)
		if enErr != nil {
			errs = append(errs, LintError{
				Rule:    "icu-syntax",
				File:    "messages/en.yaml",
				Key:     key,
				Line:    b.EN.Lines[key],
				Message: fmt.Sprintf("invalid ICU MessageFormat: %v", enErr),
			})
		}
		zhAST, zhErr := ParseICU(zhVal)
		if zhErr != nil {
			errs = append(errs, LintError{
				Rule:    "icu-syntax",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    b.ZhHans.Lines[key],
				Message: fmt.Sprintf("invalid ICU MessageFormat: %v", zhErr),
			})
		}
		if enErr != nil || zhErr != nil {
			continue
		}

		// 5. Placeholder parity between en and zh-Hans.
		errs = append(errs, lintPlaceholders(key, b.EN.Lines[key], b.ZhHans.Lines[key], enAST, zhAST)...)

		// 6. Hardcoded window clock-time checks (WP-012 step 2a, DP §14.3, §16.11, R13, R37).
		enLiteral := JoinedLiteralText(enAST)
		zhLiteral := JoinedLiteralText(zhAST)
		errs = append(errs, lintClockTimes(key, b.EN.Lines[key], b.ZhHans.Lines[key], enLiteral, zhLiteral)...)

		// 7. No zh-CN literal in catalog values (R22).
		if strings.Contains(enLiteral, "zh-CN") {
			errs = append(errs, LintError{
				Rule:    "locale-id",
				File:    "messages/en.yaml",
				Key:     key,
				Line:    b.EN.Lines[key],
				Message: "value references forbidden locale id zh-CN; use zh-Hans (R22)",
			})
		}
		if strings.Contains(zhLiteral, "zh-CN") {
			errs = append(errs, LintError{
				Rule:    "locale-id",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    b.ZhHans.Lines[key],
				Message: "value references forbidden locale id zh-CN; use zh-Hans (R22)",
			})
		}

		// 8. Glossary consistency checks.
		if b.Glossary != nil {
			errs = append(errs, lintGlossaryEntry(key, b.EN.Lines[key], b.ZhHans.Lines[key], enLiteral, zhLiteral, b.Glossary)...)
		}
	}

	// 9. Budget null / Unlimited invariant checks (Q6, WP-199, WP-230 step 5, R50).
	errs = append(errs, lintBudgetNullRules(b)...)

	sort.Slice(errs, func(i, j int) bool {
		if errs[i].File != errs[j].File {
			return errs[i].File < errs[j].File
		}
		if errs[i].Line != errs[j].Line {
			return errs[i].Line < errs[j].Line
		}
		if errs[i].Key != errs[j].Key {
			return errs[i].Key < errs[j].Key
		}
		if errs[i].Rule != errs[j].Rule {
			return errs[i].Rule < errs[j].Rule
		}
		return errs[i].Message < errs[j].Message
	})

	return errs
}

func lintGlossary(g *Glossary) []LintError {
	var errs []LintError
	if g == nil {
		return []LintError{{
			Rule:    "glossary-schema",
			File:    "glossary.yaml",
			Message: "glossary is missing",
		}}
	}
	if g.Version <= 0 {
		errs = append(errs, LintError{
			Rule:    "glossary-schema",
			File:    "glossary.yaml",
			Message: "glossary version must be >= 1",
		})
	}
	hasEN := false
	hasZhHans := false
	for _, loc := range g.Locales {
		switch loc {
		case LocaleEN:
			hasEN = true
		case LocaleZhHans:
			hasZhHans = true
		default:
			errs = append(errs, LintError{
				Rule:    "locale-id",
				File:    "glossary.yaml",
				Message: fmt.Sprintf("unsupported or forbidden locale %q (use only en and zh-Hans per R22)", loc),
			})
		}
	}
	if !hasEN || !hasZhHans {
		errs = append(errs, LintError{
			Rule:    "glossary-schema",
			File:    "glossary.yaml",
			Message: "glossary locales must include both en and zh-Hans",
		})
	}

	seenIDs := make(map[string]bool, len(g.Terms))
	validEras := map[string]bool{"v3": true, "v4": true, "v5": true, "v6": true}
	for _, t := range g.Terms {
		if strings.TrimSpace(t.ID) == "" {
			errs = append(errs, LintError{
				Rule:    "glossary-schema",
				File:    "glossary.yaml",
				Message: "glossary term has empty id",
			})
			continue
		}
		if seenIDs[t.ID] {
			errs = append(errs, LintError{
				Rule:    "glossary-schema",
				File:    "glossary.yaml",
				Key:     t.ID,
				Message: "duplicate glossary term id",
			})
		}
		seenIDs[t.ID] = true
		if !validEras[t.Era] {
			errs = append(errs, LintError{
				Rule:    "glossary-schema",
				File:    "glossary.yaml",
				Key:     t.ID,
				Message: fmt.Sprintf("invalid era %q (expected v3, v4, v5, or v6)", t.Era),
			})
		}
		if strings.TrimSpace(t.EN) == "" || strings.TrimSpace(t.ZhHans) == "" {
			errs = append(errs, LintError{
				Rule:    "glossary-schema",
				File:    "glossary.yaml",
				Key:     t.ID,
				Message: "glossary term must specify both en and zh-Hans",
			})
		}
	}

	errs = append(errs, lintRequiredV6Glossary(g)...)
	return errs
}

func lintRequiredV6Glossary(g *Glossary) []LintError {
	if g == nil {
		return nil
	}
	byEnglish := make(map[string]GlossaryTerm, len(g.Terms)*2)
	for _, t := range g.Terms {
		byEnglish[strings.ToLower(strings.TrimSpace(t.EN))] = t
		for _, alias := range t.ENAliases {
			byEnglish[strings.ToLower(strings.TrimSpace(alias))] = t
		}
	}

	var errs []LintError
	for _, req := range RequiredV6GlossaryTerms {
		term, ok := byEnglish[strings.ToLower(req)]
		if !ok {
			errs = append(errs, LintError{
				Rule:    "glossary-required-v6",
				File:    "glossary.yaml",
				Key:     req,
				Message: fmt.Sprintf("missing mandatory WP-230 v6 glossary term %q", req),
			})
			continue
		}
		if len(term.ZhForbidden) == 0 {
			errs = append(errs, LintError{
				Rule:    "glossary-required-v6",
				File:    "glossary.yaml",
				Key:     term.ID,
				Message: fmt.Sprintf("mandatory WP-230 v6 glossary term %q (%s) must define zh_forbidden synonyms", req, term.ID),
			})
		}
	}
	return errs
}

func lintBudgetNullRules(b *Bundle) []LintError {
	var errs []LintError

	// Verify budget.unlimited exact canonical wording when present (required in full repo check).
	if enVal, ok := b.EN.Entries["budget.unlimited"]; ok && enVal != "Unlimited" {
		errs = append(errs, LintError{
			Rule:    "budget-null-unlimited",
			File:    "messages/en.yaml",
			Key:     "budget.unlimited",
			Line:    b.EN.Lines["budget.unlimited"],
			Message: fmt.Sprintf("budget.unlimited must be %q (got %q) per R50 / Q6", "Unlimited", enVal),
		})
	}
	if zhVal, ok := b.ZhHans.Entries["budget.unlimited"]; ok && zhVal != "不限" {
		errs = append(errs, LintError{
			Rule:    "budget-null-unlimited",
			File:    "messages/zh-Hans.yaml",
			Key:     "budget.unlimited",
			Line:    b.ZhHans.Lines["budget.unlimited"],
			Message: fmt.Sprintf("budget.unlimited must be %q (got %q) per R50 / Q6", "不限", zhVal),
		})
	}

	// Reject unconditional/default budget warning, banner, alert, wait, or stop keys (Q6, WP-199).
	checkCat := func(cat *Catalog, file string) {
		for _, key := range cat.Keys {
			lower := strings.ToLower(key)
			for _, prefix := range forbiddenNullBudgetKeyPrefixes {
				if lower == prefix || strings.HasPrefix(lower, prefix+".") || strings.HasPrefix(lower, prefix+"_") {
					errs = append(errs, LintError{
						Rule:    "budget-null-unlimited",
						File:    file,
						Key:     key,
						Line:    cat.Lines[key],
						Message: fmt.Sprintf("unconditional budget warning/banner/wait/stop key %q is forbidden when budgets default to null/Unlimited (Q6, WP-199, R50)", key),
					})
					break
				}
			}
		}
	}
	checkCat(b.EN, "messages/en.yaml")
	checkCat(b.ZhHans, "messages/zh-Hans.yaml")
	return errs
}

func lintPlaceholders(key string, enLine, zhLine int, enAST, zhAST []ICUNode) []LintError {
	var errs []LintError
	enPh, _ := ExtractPlaceholders(enAST)
	zhPh, _ := ExtractPlaceholders(zhAST)

	for name, ep := range enPh {
		zp, ok := zhPh[name]
		if !ok {
			errs = append(errs, LintError{
				Rule:    "placeholder-parity",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    zhLine,
				Message: fmt.Sprintf("missing ICU placeholder {%s} present in en.yaml", name),
			})
			continue
		}
		if ep.Kind != zp.Kind {
			errs = append(errs, LintError{
				Rule:    "placeholder-parity",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    zhLine,
				Message: fmt.Sprintf("placeholder {%s} has kind %q in zh-Hans.yaml but %q in en.yaml", name, zp.Kind, ep.Kind),
			})
		}
		if ep.Kind == PlaceholderSelect && zp.Kind == PlaceholderSelect && !slices.Equal(ep.SelectKeys, zp.SelectKeys) {
			errs = append(errs, LintError{
				Rule:    "placeholder-parity",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    zhLine,
				Message: fmt.Sprintf("select placeholder {%s} cases %v do not match en.yaml cases %v", name, zp.SelectKeys, ep.SelectKeys),
			})
		}
	}
	for name := range zhPh {
		if _, ok := enPh[name]; !ok {
			errs = append(errs, LintError{
				Rule:    "placeholder-parity",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    zhLine,
				Message: fmt.Sprintf("extra ICU placeholder {%s} not present in en.yaml", name),
			})
		}
	}
	_ = enLine
	return errs
}

func hasNoClockTimePrefix(key string) bool {
	for _, p := range noClockTimePrefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func lintClockTimes(key string, enLine, zhLine int, enLiteral, zhLiteral string) []LintError {
	var errs []LintError
	if hasNoClockTimePrefix(key) {
		if m := clockTimeRE.FindString(enLiteral); m != "" {
			errs = append(errs, LintError{
				Rule:    "no-hardcoded-window-time",
				File:    "messages/en.yaml",
				Key:     key,
				Line:    enLine,
				Message: fmt.Sprintf("hardcoded clock time %q is forbidden under %s; use {start}, {end}, or {countdown} (R13, R37)", m, key),
			})
		}
		if m := clockTimeRE.FindString(zhLiteral); m != "" {
			errs = append(errs, LintError{
				Rule:    "no-hardcoded-window-time",
				File:    "messages/zh-Hans.yaml",
				Key:     key,
				Line:    zhLine,
				Message: fmt.Sprintf("hardcoded clock time %q is forbidden under %s; use {start}, {end}, or {countdown} (R13, R37)", m, key),
			})
		}
		return errs
	}

	// Outside window prefixes, DP §14.3 still forbids literal 01:00 or 05:00 anywhere.
	if m := defaultWindowLiteralRE.FindString(enLiteral); m != "" {
		errs = append(errs, LintError{
			Rule:    "no-hardcoded-window-time",
			File:    "messages/en.yaml",
			Key:     key,
			Line:    enLine,
			Message: fmt.Sprintf("literal default window time %q is forbidden anywhere in catalog; use {start} or {end} (DP §14.3)", m),
		})
	}
	if m := defaultWindowLiteralRE.FindString(zhLiteral); m != "" {
		errs = append(errs, LintError{
			Rule:    "no-hardcoded-window-time",
			File:    "messages/zh-Hans.yaml",
			Key:     key,
			Line:    zhLine,
			Message: fmt.Sprintf("literal default window time %q is forbidden anywhere in catalog; use {start} or {end} (DP §14.3)", m),
		})
	}
	return errs
}

func lintGlossaryEntry(key string, enLine, zhLine int, enLiteral, zhLiteral string, g *Glossary) []LintError {
	var errs []LintError
	for _, term := range g.Terms {
		// Scoped terms (e.g. alert acknowledge vs privacy notice read) apply only to matching key prefixes.
		if len(term.KeyPrefixes) > 0 && !matchesAnyPrefix(key, term.KeyPrefixes) {
			continue
		}

		// Forbidden English synonyms / legacy terms (e.g. "Lean hub").
		for _, badEN := range term.ENForbidden {
			if containsEnglishPhrase(enLiteral, badEN) {
				errs = append(errs, LintError{
					Rule:    "glossary-forbidden",
					File:    "messages/en.yaml",
					Key:     key,
					Line:    enLine,
					Message: fmt.Sprintf("uses forbidden English term %q (glossary %q requires %q)", badEN, term.ID, term.EN),
				})
			}
		}

		// Forbidden Chinese synonyms / legacy terms (e.g. "精简档", "发布经理").
		for _, badZH := range term.ZhForbidden {
			if strings.Contains(zhLiteral, badZH) {
				errs = append(errs, LintError{
					Rule:    "glossary-forbidden",
					File:    "messages/zh-Hans.yaml",
					Key:     key,
					Line:    zhLine,
					Message: fmt.Sprintf("uses forbidden Chinese term %q (glossary %q requires %q)", badZH, term.ID, term.ZhHans),
				})
			}
		}

		// Canonical en <-> zh-Hans pair consistency.
		if !term.EnforcePair {
			continue
		}
		if matchesTermEnglish(enLiteral, term) {
			if !matchesTermChinese(zhLiteral, term) {
				errs = append(errs, LintError{
					Rule:    "glossary-consistency",
					File:    "messages/zh-Hans.yaml",
					Key:     key,
					Line:    zhLine,
					Message: fmt.Sprintf("en.yaml uses glossary term %q (%s), so zh-Hans.yaml must contain %q", term.EN, term.ID, term.ZhHans),
				})
			}
		}
	}
	return errs
}

func matchesAnyPrefix(key string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

func matchesTermEnglish(text string, term GlossaryTerm) bool {
	if containsEnglishPhrase(text, term.EN) {
		return true
	}
	for _, alias := range term.ENAliases {
		if containsEnglishPhrase(text, alias) {
			return true
		}
	}
	return false
}

func matchesTermChinese(text string, term GlossaryTerm) bool {
	if strings.Contains(text, term.ZhHans) {
		return true
	}
	for _, alias := range term.ZhAliases {
		if strings.Contains(text, alias) {
			return true
		}
	}
	return false
}

// containsEnglishPhrase checks case-insensitive whole-word/phrase membership in text.
func containsEnglishPhrase(text, phrase string) bool {
	if phrase == "" {
		return false
	}
	lowerText := strings.ToLower(text)
	lowerPhrase := strings.ToLower(phrase)

	offset := 0
	for {
		idx := strings.Index(lowerText[offset:], lowerPhrase)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(lowerPhrase)

		leftOK := start == 0 || !isWordChar(rune(lowerText[start-1]))
		rightOK := end == len(lowerText) || !isWordChar(rune(lowerText[end]))
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}
