package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	LocaleEN     = "en"
	LocaleZhHans = "zh-Hans"
)

// Catalog holds one loaded locale's translation entries.
type Catalog struct {
	Locale  string
	Path    string
	Keys    []string          // sorted keys
	Entries map[string]string // key -> ICU MessageFormat template
	Lines   map[string]int    // key -> 1-based line number in YAML
}

// GlossaryTerm represents a canonical bilingual term and optional rules.
type GlossaryTerm struct {
	ID          string   `yaml:"id"`
	Era         string   `yaml:"era"`
	EN          string   `yaml:"en"`
	ENAliases   []string `yaml:"en_aliases"`
	ENForbidden []string `yaml:"en_forbidden"`
	ZhHans      string   `yaml:"zh-Hans"`
	ZhAliases   []string `yaml:"zh_aliases"`
	ZhForbidden []string `yaml:"zh_forbidden"`
	EnforcePair bool     `yaml:"enforce_pair"`
	KeyPrefixes []string `yaml:"key_prefixes"`
	Notes       string   `yaml:"notes"`
}

// Glossary holds the parsed i18n/glossary.yaml file.
type Glossary struct {
	Version int            `yaml:"version"`
	Locales []string       `yaml:"locales"`
	Terms   []GlossaryTerm `yaml:"terms"`
}

// Bundle contains both catalogs and the glossary loaded from an i18n directory.
type Bundle struct {
	I18nDir       string
	EN            *Catalog
	ZhHans        *Catalog
	Glossary      *Glossary
	UnexpectedMsg []string // unexpected files found under i18n/messages/
}

// LoadBundle loads i18n/messages/{en,zh-Hans}.yaml and i18n/glossary.yaml from i18nDir.
func LoadBundle(i18nDir string) (*Bundle, error) {
	msgDir := filepath.Join(i18nDir, "messages")
	entries, err := os.ReadDir(msgDir)
	if err != nil {
		return nil, fmt.Errorf("read messages directory %s: %w", msgDir, err)
	}

	var unexpected []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		if name != "en.yaml" && name != "zh-Hans.yaml" {
			unexpected = append(unexpected, name)
		}
	}
	sort.Strings(unexpected)

	enCat, err := LoadCatalog(LocaleEN, filepath.Join(msgDir, "en.yaml"))
	if err != nil {
		return nil, err
	}
	zhCat, err := LoadCatalog(LocaleZhHans, filepath.Join(msgDir, "zh-Hans.yaml"))
	if err != nil {
		return nil, err
	}
	glossary, err := LoadGlossary(filepath.Join(i18nDir, "glossary.yaml"))
	if err != nil {
		return nil, err
	}

	return &Bundle{
		I18nDir:       i18nDir,
		EN:            enCat,
		ZhHans:        zhCat,
		Glossary:      glossary,
		UnexpectedMsg: unexpected,
	}, nil
}

// LoadCatalog parses a flat YAML key-value catalog and rejects duplicate keys or non-scalar values.
func LoadCatalog(locale, path string) (*Catalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read catalog %s: %w", path, err)
	}
	return ParseCatalogBytes(locale, path, data)
}

// ParseCatalogBytes parses a flat YAML catalog from raw bytes.
func ParseCatalogBytes(locale, path string, data []byte) (*Catalog, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse YAML %s: %w", path, err)
	}

	cat := &Catalog{
		Locale:  locale,
		Path:    path,
		Entries: make(map[string]string),
		Lines:   make(map[string]int),
	}

	if doc.Kind == 0 || len(doc.Content) == 0 {
		return cat, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: top-level YAML node must be a flat mapping of keys to strings", path)
	}
	if len(root.Content)%2 != 0 {
		return nil, fmt.Errorf("%s: malformed YAML mapping", path)
	}

	for i := 0; i < len(root.Content); i += 2 {
		kNode := root.Content[i]
		vNode := root.Content[i+1]
		if kNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("%s:%d: key must be a scalar string", path, kNode.Line)
		}
		if vNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("%s:%d: key %q value must be a flat scalar string (nested maps are disallowed; see ADR 0065)", path, vNode.Line, kNode.Value)
		}
		key := kNode.Value
		if prevLine, dup := cat.Lines[key]; dup {
			return nil, fmt.Errorf("%s:%d: duplicate key %q (first defined at line %d)", path, kNode.Line, key, prevLine)
		}
		cat.Entries[key] = vNode.Value
		cat.Lines[key] = kNode.Line
		cat.Keys = append(cat.Keys, key)
	}

	sort.Strings(cat.Keys)
	return cat, nil
}

// LoadGlossary parses i18n/glossary.yaml with strict known-field checking.
func LoadGlossary(path string) (*Glossary, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read glossary %s: %w", path, err)
	}
	return ParseGlossaryBytes(path, data)
}

// ParseGlossaryBytes parses glossary YAML from raw bytes.
func ParseGlossaryBytes(path string, data []byte) (*Glossary, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var g Glossary
	if err := dec.Decode(&g); err != nil {
		return nil, fmt.Errorf("parse glossary %s: %w", path, err)
	}
	return &g, nil
}
