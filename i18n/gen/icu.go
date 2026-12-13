package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ICUNode is a node in a parsed ICU MessageFormat message.
type ICUNode interface {
	icuNode()
}

// TextNode is literal text.
type TextNode struct {
	Value string
}

func (TextNode) icuNode() {}

// PoundNode represents `#` inside a plural branch.
type PoundNode struct{}

func (PoundNode) icuNode() {}

// ArgNode represents `{name}` or `{name, type}` or `{name, type, style}`.
type ArgNode struct {
	Name  string
	Type  string // "", "number", "date", "time"
	Style string
}

func (ArgNode) icuNode() {}

// CaseBranch is one branch inside a plural or select argument.
type CaseBranch struct {
	Selector string // e.g., "=0", "one", "other", "lean"
	Nodes    []ICUNode
}

// PluralNode represents `{name, plural, [offset:N] selector {body} ...}`.
type PluralNode struct {
	Name   string
	Offset int
	Cases  []CaseBranch
}

func (PluralNode) icuNode() {}

// SelectNode represents `{name, select, selector {body} ...}`.
type SelectNode struct {
	Name  string
	Cases []CaseBranch
}

func (SelectNode) icuNode() {}

// PlaceholderKind describes the ICU type of a placeholder variable.
type PlaceholderKind string

const (
	PlaceholderSimple PlaceholderKind = "simple"
	PlaceholderNumber PlaceholderKind = "number"
	PlaceholderDate   PlaceholderKind = "date"
	PlaceholderTime   PlaceholderKind = "time"
	PlaceholderPlural PlaceholderKind = "plural"
	PlaceholderSelect PlaceholderKind = "select"
)

// PlaceholderInfo summarizes a placeholder's usage in a message.
type PlaceholderInfo struct {
	Name       string
	Kind       PlaceholderKind
	SelectKeys []string // sorted non-"other" + "other" keys when Kind == PlaceholderSelect
}

var (
	icuVarNameRE        = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	icuSelectSelectorRE = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	icuPluralExactRE    = regexp.MustCompile(`^=[0-9]+$`)
)

var validPluralKeywords = map[string]bool{
	"zero":  true,
	"one":   true,
	"two":   true,
	"few":   true,
	"many":  true,
	"other": true,
}

// ParseICU parses an ICU MessageFormat string into an AST.
func ParseICU(input string) ([]ICUNode, error) {
	p := &icuParser{src: input}
	nodes, err := p.parsePattern(false, false)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.src) {
		return nil, fmt.Errorf("unexpected trailing character %q at offset %d", p.src[p.pos], p.pos)
	}
	return nodes, nil
}

type icuParser struct {
	src string
	pos int
}

func (p *icuParser) parsePattern(stopAtBrace, inPlural bool) ([]ICUNode, error) {
	var nodes []ICUNode
	var text strings.Builder

	flushText := func() {
		if text.Len() > 0 {
			nodes = append(nodes, TextNode{Value: text.String()})
			text.Reset()
		}
	}

	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		switch ch {
		case '\'':
			// Standard ICU quoting:
			// '' -> literal '
			// ' followed by { or } (or # inside plural) begins a quoted literal until the next unescaped '
			// Otherwise ' is a plain literal apostrophe (e.g. "can't", "hub's").
			if p.pos+1 < len(p.src) && p.src[p.pos+1] == '\'' {
				text.WriteByte('\'')
				p.pos += 2
				continue
			}
			if p.pos+1 < len(p.src) {
				next := p.src[p.pos+1]
				if next == '{' || next == '}' || (inPlural && next == '#') {
					p.pos++ // skip opening '
					closed := false
					for p.pos < len(p.src) {
						if p.src[p.pos] == '\'' {
							if p.pos+1 < len(p.src) && p.src[p.pos+1] == '\'' {
								text.WriteByte('\'')
								p.pos += 2
								continue
							}
							p.pos++ // skip closing '
							closed = true
							break
						}
						text.WriteByte(p.src[p.pos])
						p.pos++
					}
					if !closed {
						return nil, fmt.Errorf("unterminated ICU quoted literal")
					}
					continue
				}
			}
			text.WriteByte('\'')
			p.pos++
		case '#':
			if inPlural {
				flushText()
				nodes = append(nodes, PoundNode{})
				p.pos++
			} else {
				text.WriteByte('#')
				p.pos++
			}
		case '}':
			if stopAtBrace {
				flushText()
				return nodes, nil
			}
			return nil, fmt.Errorf("unexpected '}' at offset %d", p.pos)
		case '{':
			flushText()
			arg, err := p.parseArgument()
			if err != nil {
				return nil, err
			}
			nodes = append(nodes, arg)
		default:
			text.WriteByte(ch)
			p.pos++
		}
	}

	if stopAtBrace {
		return nil, fmt.Errorf("unterminated '{' block")
	}
	flushText()
	return nodes, nil
}

func (p *icuParser) skipSpaces() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\r', '\n':
			p.pos++
		default:
			return
		}
	}
}

func (p *icuParser) readTokenUntil(delims string) string {
	start := p.pos
	for p.pos < len(p.src) && !strings.ContainsRune(delims, rune(p.src[p.pos])) {
		p.pos++
	}
	return strings.TrimSpace(p.src[start:p.pos])
}

func (p *icuParser) parseArgument() (ICUNode, error) {
	startOffset := p.pos
	p.pos++ // consume '{'
	p.skipSpaces()

	name := p.readTokenUntil(",}")
	if !icuVarNameRE.MatchString(name) {
		return nil, fmt.Errorf("invalid ICU placeholder name %q at offset %d", name, startOffset)
	}
	p.skipSpaces()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("unterminated placeholder {%s at offset %d", name, startOffset)
	}
	if p.src[p.pos] == '}' {
		p.pos++
		return ArgNode{Name: name}, nil
	}
	if p.src[p.pos] != ',' {
		return nil, fmt.Errorf("expected ',' or '}' after placeholder %q at offset %d", name, p.pos)
	}
	p.pos++ // consume ','
	p.skipSpaces()

	argType := p.readTokenUntil(",}")
	p.skipSpaces()
	if p.pos >= len(p.src) {
		return nil, fmt.Errorf("unterminated placeholder {%s, %s", name, argType)
	}

	switch argType {
	case "number", "date", "time":
		var style string
		if p.src[p.pos] == ',' {
			p.pos++
			p.skipSpaces()
			style = p.readTokenUntil("}")
		}
		if p.pos >= len(p.src) || p.src[p.pos] != '}' {
			return nil, fmt.Errorf("expected '}' closing {%s, %s}", name, argType)
		}
		p.pos++
		return ArgNode{Name: name, Type: argType, Style: style}, nil

	case "plural":
		if p.src[p.pos] != ',' {
			return nil, fmt.Errorf("expected ',' after plural in {%s, plural, ...}", name)
		}
		p.pos++
		return p.parsePlural(name)

	case "select":
		if p.src[p.pos] != ',' {
			return nil, fmt.Errorf("expected ',' after select in {%s, select, ...}", name)
		}
		p.pos++
		return p.parseSelect(name)

	default:
		return nil, fmt.Errorf("unsupported ICU argument type %q in placeholder %q", argType, name)
	}
}

func (p *icuParser) parsePlural(name string) (PluralNode, error) {
	node := PluralNode{Name: name}
	seen := make(map[string]bool)

	p.skipSpaces()
	if strings.HasPrefix(p.src[p.pos:], "offset:") {
		p.pos += len("offset:")
		offStr := p.readTokenUntil(" \t\r\n{}")
		off, err := strconv.Atoi(offStr)
		if err != nil || off < 0 {
			return node, fmt.Errorf("invalid plural offset %q in {%s, plural}", offStr, name)
		}
		node.Offset = off
	}

	for {
		p.skipSpaces()
		if p.pos >= len(p.src) {
			return node, fmt.Errorf("unterminated plural block for %q", name)
		}
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		selector := p.readTokenUntil(" \t\r\n{")
		if selector == "" {
			return node, fmt.Errorf("expected plural selector in %q at offset %d", name, p.pos)
		}
		if !validPluralKeywords[selector] && !icuPluralExactRE.MatchString(selector) {
			return node, fmt.Errorf("invalid plural selector %q in %q", selector, name)
		}
		if seen[selector] {
			return node, fmt.Errorf("duplicate plural selector %q in %q", selector, name)
		}
		seen[selector] = true

		p.skipSpaces()
		if p.pos >= len(p.src) || p.src[p.pos] != '{' {
			return node, fmt.Errorf("expected '{' after plural selector %q in %q", selector, name)
		}
		p.pos++ // consume '{'
		branchNodes, err := p.parsePattern(true, true)
		if err != nil {
			return node, fmt.Errorf("plural %q branch %q: %w", name, selector, err)
		}
		if p.pos >= len(p.src) || p.src[p.pos] != '}' {
			return node, fmt.Errorf("unterminated plural branch %q in %q", selector, name)
		}
		p.pos++ // consume '}'
		node.Cases = append(node.Cases, CaseBranch{Selector: selector, Nodes: branchNodes})
	}

	if !seen["other"] {
		return node, fmt.Errorf("plural %q is missing required 'other' branch", name)
	}
	return node, nil
}

func (p *icuParser) parseSelect(name string) (SelectNode, error) {
	node := SelectNode{Name: name}
	seen := make(map[string]bool)

	for {
		p.skipSpaces()
		if p.pos >= len(p.src) {
			return node, fmt.Errorf("unterminated select block for %q", name)
		}
		if p.src[p.pos] == '}' {
			p.pos++
			break
		}
		selector := p.readTokenUntil(" \t\r\n{")
		if !icuSelectSelectorRE.MatchString(selector) {
			return node, fmt.Errorf("invalid select selector %q in %q", selector, name)
		}
		if seen[selector] {
			return node, fmt.Errorf("duplicate select selector %q in %q", selector, name)
		}
		seen[selector] = true

		p.skipSpaces()
		if p.pos >= len(p.src) || p.src[p.pos] != '{' {
			return node, fmt.Errorf("expected '{' after select selector %q in %q", selector, name)
		}
		p.pos++ // consume '{'
		branchNodes, err := p.parsePattern(true, false)
		if err != nil {
			return node, fmt.Errorf("select %q branch %q: %w", name, selector, err)
		}
		if p.pos >= len(p.src) || p.src[p.pos] != '}' {
			return node, fmt.Errorf("unterminated select branch %q in %q", selector, name)
		}
		p.pos++ // consume '}'
		node.Cases = append(node.Cases, CaseBranch{Selector: selector, Nodes: branchNodes})
	}

	if !seen["other"] {
		return node, fmt.Errorf("select %q is missing required 'other' branch", name)
	}
	return node, nil
}

// ExtractPlaceholders walks an ICU AST and returns placeholder metadata keyed by variable name,
// along with placeholders in deterministic first-seen order.
func ExtractPlaceholders(nodes []ICUNode) (map[string]PlaceholderInfo, []string) {
	info := make(map[string]PlaceholderInfo)
	var order []string
	record := func(p PlaceholderInfo) {
		existing, exists := info[p.Name]
		if !exists {
			order = append(order, p.Name)
			info[p.Name] = p
			return
		}
		// Promote simple -> specific (e.g. if a variable appears both in plural and plain {n}).
		if existing.Kind == PlaceholderSimple && p.Kind != PlaceholderSimple {
			info[p.Name] = p
		}
	}

	var walk func([]ICUNode)
	walk = func(ns []ICUNode) {
		for _, n := range ns {
			switch v := n.(type) {
			case ArgNode:
				kind := PlaceholderSimple
				switch v.Type {
				case "number":
					kind = PlaceholderNumber
				case "date":
					kind = PlaceholderDate
				case "time":
					kind = PlaceholderTime
				}
				record(PlaceholderInfo{Name: v.Name, Kind: kind})
			case PluralNode:
				record(PlaceholderInfo{Name: v.Name, Kind: PlaceholderPlural})
				for _, c := range v.Cases {
					walk(c.Nodes)
				}
			case SelectNode:
				keys := make([]string, 0, len(v.Cases))
				for _, c := range v.Cases {
					keys = append(keys, c.Selector)
				}
				sort.Strings(keys)
				record(PlaceholderInfo{Name: v.Name, Kind: PlaceholderSelect, SelectKeys: keys})
				for _, c := range v.Cases {
					walk(c.Nodes)
				}
			}
		}
	}
	walk(nodes)
	return info, order
}

// CollectLiteralTexts returns all human-visible literal text spans across an ICU AST
// (excluding placeholder names and ICU keywords).
func CollectLiteralTexts(nodes []ICUNode) []string {
	var out []string
	var walk func([]ICUNode)
	walk = func(ns []ICUNode) {
		for _, n := range ns {
			switch v := n.(type) {
			case TextNode:
				out = append(out, v.Value)
			case PluralNode:
				for _, c := range v.Cases {
					walk(c.Nodes)
				}
			case SelectNode:
				for _, c := range v.Cases {
					walk(c.Nodes)
				}
			}
		}
	}
	walk(nodes)
	return out
}

// JoinedLiteralText concatenates all literal segments separated by spaces for term/pattern checks.
func JoinedLiteralText(nodes []ICUNode) string {
	return strings.Join(CollectLiteralTexts(nodes), " ")
}
