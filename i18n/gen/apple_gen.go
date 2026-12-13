package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const appleOutRelPath = "apple/GuildKit/Sources/GuildKitL10n/Gen/Localizable.xcstrings"

type xcstringsCatalog struct {
	SourceLanguage string                    `json:"sourceLanguage"`
	Strings        map[string]xcstringsEntry `json:"strings"`
	Version        string                    `json:"version"`
}

type xcstringsEntry struct {
	Comment       string                           `json:"comment,omitempty"`
	Localizations map[string]xcstringsLocalization `json:"localizations"`
}

type xcstringsLocalization struct {
	StringUnit *xcstringsStringUnit `json:"stringUnit,omitempty"`
	Variations *xcstringsVariations `json:"variations,omitempty"`
}

type xcstringsStringUnit struct {
	State string `json:"state"`
	Value string `json:"value"`
}

type xcstringsVariations struct {
	Plural map[string]xcstringsLocalization `json:"plural,omitempty"`
}

// GenerateApple writes the deterministic Xcode String Catalog (.xcstrings).
func GenerateApple(root string, b *Bundle) (string, error) {
	outPath := filepath.Join(root, appleOutRelPath)
	cat := xcstringsCatalog{
		SourceLanguage: LocaleEN,
		Strings:        make(map[string]xcstringsEntry, len(b.EN.Keys)),
		Version:        "1.0",
	}

	for _, key := range b.EN.Keys {
		enRaw := b.EN.Entries[key]
		zhRaw := b.ZhHans.Entries[key]

		enAST, err := ParseICU(enRaw)
		if err != nil {
			return "", fmt.Errorf("apple gen %s (en): %w", key, err)
		}
		zhAST, err := ParseICU(zhRaw)
		if err != nil {
			return "", fmt.Errorf("apple gen %s (zh-Hans): %w", key, err)
		}

		enInfo, enOrder := ExtractPlaceholders(enAST)
		posMap := make(map[string]int, len(enOrder))
		for i, name := range enOrder {
			posMap[name] = i + 1
		}

		var comment string
		if hasSelectNode(enAST) {
			comment = "ICU select message; formatted at runtime by GuildKitL10n."
		}

		enLoc := buildAppleLocalization(enAST, enRaw, enInfo, posMap)
		zhLoc := buildAppleLocalization(zhAST, zhRaw, enInfo, posMap)

		cat.Strings[key] = xcstringsEntry{
			Comment: comment,
			Localizations: map[string]xcstringsLocalization{
				LocaleEN:     enLoc,
				LocaleZhHans: zhLoc,
			},
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cat); err != nil {
		return "", fmt.Errorf("marshal xcstrings: %w", err)
	}

	if err := writeFileDeterministic(outPath, buf.Bytes()); err != nil {
		return "", err
	}
	return outPath, nil
}

func buildAppleLocalization(nodes []ICUNode, raw string, info map[string]PlaceholderInfo, posMap map[string]int) xcstringsLocalization {
	// If the message is a single top-level plural node, emit native .xcstrings plural variations.
	if len(nodes) == 1 {
		if pn, ok := nodes[0].(PluralNode); ok {
			pluralMap := make(map[string]xcstringsLocalization, len(pn.Cases))
			pluralPos := posMap[pn.Name]
			for _, c := range pn.Cases {
				catKey := applePluralCategory(c.Selector)
				val := renderApplePattern(c.Nodes, info, posMap, pluralPos)
				pluralMap[catKey] = xcstringsLocalization{
					StringUnit: &xcstringsStringUnit{
						State: "translated",
						Value: val,
					},
				}
			}
			return xcstringsLocalization{
				Variations: &xcstringsVariations{
					Plural: pluralMap,
				},
			}
		}
	}

	// If the message contains select (unsupported natively by .xcstrings variations), preserve ICU string.
	if hasSelectNode(nodes) {
		return xcstringsLocalization{
			StringUnit: &xcstringsStringUnit{
				State: "translated",
				Value: raw,
			},
		}
	}

	return xcstringsLocalization{
		StringUnit: &xcstringsStringUnit{
			State: "translated",
			Value: renderApplePattern(nodes, info, posMap, 0),
		},
	}
}

func applePluralCategory(selector string) string {
	switch selector {
	case "=0", "zero":
		return "zero"
	case "=1", "one":
		return "one"
	case "=2", "two":
		return "two"
	case "few", "many", "other":
		return selector
	default:
		return "other"
	}
}

func renderApplePattern(nodes []ICUNode, info map[string]PlaceholderInfo, posMap map[string]int, poundPos int) string {
	hasFormat := len(posMap) > 0 || poundPos > 0
	var sb strings.Builder
	for _, n := range nodes {
		switch v := n.(type) {
		case TextNode:
			if hasFormat {
				sb.WriteString(strings.ReplaceAll(v.Value, "%", "%%"))
			} else {
				sb.WriteString(v.Value)
			}
		case PoundNode:
			sb.WriteString("%")
			sb.WriteString(strconv.Itoa(poundPos))
			sb.WriteString("$lld")
		case ArgNode:
			pos := posMap[v.Name]
			spec := "@"
			if p, ok := info[v.Name]; ok && (p.Kind == PlaceholderNumber || p.Kind == PlaceholderPlural) {
				spec = "lld"
			}
			sb.WriteString("%")
			sb.WriteString(strconv.Itoa(pos))
			sb.WriteString("$")
			sb.WriteString(spec)
		}
	}
	return sb.String()
}

func hasSelectNode(nodes []ICUNode) bool {
	for _, n := range nodes {
		switch v := n.(type) {
		case SelectNode:
			return true
		case PluralNode:
			for _, c := range v.Cases {
				if hasSelectNode(c.Nodes) {
					return true
				}
			}
		}
	}
	return false
}

func writeFileDeterministic(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
