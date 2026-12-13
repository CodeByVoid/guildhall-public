package checklist

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.yaml.in/yaml/v3"
)

// AllKinds returns the three WP-194 guided checklist kinds in canonical order.
func AllKinds() []Kind {
	return []Kind{KindAddApp, KindAddReleaseManager, KindRemoveReleaseManager}
}

// DefaultDefinitionsDir resolves `<repo>/ops/checklists` from the caller source path or working directory.
func DefaultDefinitionsDir() string {
	if _, file, _, ok := runtime.Caller(0); ok {
		// file = <repo>/backend/internal/checklist/loader.go -> up 4 levels to <repo>/ops/checklists
		cand := filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "ops", "checklists"))
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			return cand
		}
	}
	for _, rel := range []string{"ops/checklists", "../ops/checklists", "../../ops/checklists"} {
		if info, err := os.Stat(rel); err == nil && info.IsDir() {
			if abs, err := filepath.Abs(rel); err == nil {
				return abs
			}
			return rel
		}
	}
	return filepath.Join("ops", "checklists")
}

// LoadDefinition reads and validates `<kind>.yaml`.
// When dir is non-empty, it reads strictly from dir.
// When dir is empty, it prefers an on-disk `ops/checklists` directory when present and
// falls back to the compile-time embedded defaults so `-trimpath` standalone installs work
// outside the source repository.
func LoadDefinition(dir string, kind Kind) (*Definition, error) {
	if !kind.Valid() {
		return nil, newError(ErrInvalidArgument, fmt.Sprintf("unknown checklist kind %q", kind), nil)
	}

	var (
		raw    []byte
		source string
		err    error
	)
	trimmedDir := strings.TrimSpace(dir)
	if trimmedDir != "" {
		source = filepath.Join(trimmedDir, string(kind)+".yaml")
		raw, err = os.ReadFile(source)
		if err != nil {
			return nil, fmt.Errorf("checklist: read definition %s: %w", source, err)
		}
	} else {
		diskPath := filepath.Join(DefaultDefinitionsDir(), string(kind)+".yaml")
		if diskRaw, diskErr := os.ReadFile(diskPath); diskErr == nil {
			source = diskPath
			raw = diskRaw
		} else {
			source = "embedded:defaults/" + string(kind) + ".yaml"
			raw, err = embeddedDefinitions.ReadFile("defaults/" + string(kind) + ".yaml")
			if err != nil {
				return nil, fmt.Errorf("checklist: read definition %s: %w", source, err)
			}
		}
	}

	var def Definition
	if err := yaml.Unmarshal(raw, &def); err != nil {
		return nil, fmt.Errorf("checklist: parse definition %s: %w", source, err)
	}
	if err := validateDefinition(&def, kind, source); err != nil {
		return nil, err
	}
	return &def, nil
}

// LoadAllDefinitions loads and validates all three WP-194 checklist YAML files.
// Passing an empty dir loads from an on-disk ops/checklists directory if available, or
// from the compile-time embedded defaults.
func LoadAllDefinitions(dir string) (map[Kind]*Definition, error) {
	out := make(map[Kind]*Definition, len(AllKinds()))
	for _, k := range AllKinds() {
		def, err := LoadDefinition(dir, k)
		if err != nil {
			return nil, err
		}
		out[k] = def
	}
	return out, nil
}

func validateDefinition(def *Definition, expectedKind Kind, path string) error {
	if def.SchemaVersion != 1 {
		return fmt.Errorf("checklist: %s: unsupported schema_version %d", path, def.SchemaVersion)
	}
	if def.Kind != expectedKind {
		return fmt.Errorf("checklist: %s: kind=%q does not match filename kind %q", path, def.Kind, expectedKind)
	}
	if strings.TrimSpace(def.TitleEN) == "" || strings.TrimSpace(def.TitleZH) == "" {
		return fmt.Errorf("checklist: %s: title_en and title_zh are required", path)
	}
	if len(def.Steps) == 0 {
		return fmt.Errorf("checklist: %s: at least one step is required", path)
	}
	seen := make(map[string]bool, len(def.Steps))
	for i, st := range def.Steps {
		key := strings.TrimSpace(st.Key)
		if key == "" {
			return fmt.Errorf("checklist: %s: step[%d] missing key", path, i)
		}
		if seen[key] {
			return fmt.Errorf("checklist: %s: duplicate step key %q", path, key)
		}
		seen[key] = true
		if strings.TrimSpace(st.TitleEN) == "" || strings.TrimSpace(st.TitleZH) == "" {
			return fmt.Errorf("checklist: %s: step %q requires title_en and title_zh", path, key)
		}
		if strings.TrimSpace(st.WhatItDoesEN) == "" || strings.TrimSpace(st.WhatItDoesZH) == "" {
			return fmt.Errorf("checklist: %s: step %q requires what_it_does_en and what_it_does_zh", path, key)
		}
		if strings.TrimSpace(st.Detector) == "" {
			return fmt.Errorf("checklist: %s: step %q requires detector", path, key)
		}
		if containsRawSecret(st.Command) {
			return fmt.Errorf("checklist: %s: step %q command appears to contain raw secret material", path, key)
		}
	}
	return nil
}

func containsRawSecret(cmd string) bool {
	if strings.Contains(cmd, "-----BEGIN") || strings.Contains(cmd, "AGE-SECRET-KEY-1") {
		return true
	}
	return false
}

// RenderPlaceholders replaces `{name}` placeholders in tmpl with non-empty values from vars.
// Unknown placeholders are left untouched so the operator sees what must still be filled in.
func RenderPlaceholders(tmpl string, vars map[string]string) string {
	if tmpl == "" || len(vars) == 0 {
		return strings.TrimSpace(tmpl)
	}
	out := tmpl
	for k, v := range vars {
		if strings.TrimSpace(v) == "" {
			continue
		}
		out = strings.ReplaceAll(out, "{"+k+"}", v)
	}
	return strings.TrimSpace(out)
}
