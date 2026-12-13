package devinfo

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

var (
	secretPrefixes = []string{
		"apple/",
		"android/",
		"windows/",
		"test-accounts/",
	}

	reSOPSEncValue = regexp.MustCompile(`^ENC\[AES256_GCM,`)
)

// SOPSMetadata holds the parsed unencrypted metadata block of a SOPS file.
type SOPSMetadata struct {
	Recipients       []string
	MAC              string
	Version          string
	LastModified     string
	EncryptedRegex   string
	UnencryptedRegex string
}

// IsSecretPrefixPath reports whether relPath lives under a secret-holding directory
// (apple/, android/, windows/, test-accounts/).
func IsSecretPrefixPath(relPath string) bool {
	p := path.Clean(strings.TrimPrefix(relPath, "./"))
	for _, pref := range secretPrefixes {
		if strings.HasPrefix(p, pref) {
			return true
		}
	}
	return false
}

// IsAllowedPlainInSecretPrefix reports whether relPath is an explicitly allowed
// non-secret file inside a secret directory (Master Plan Part 22.5, Dev Plan §21.4.1):
//   - *.meta.yaml
//   - apple/export-options/*.plist
//   - apple/entitlements/*.entitlements
//   - .gitkeep
func IsAllowedPlainInSecretPrefix(relPath string) bool {
	p := path.Clean(strings.TrimPrefix(relPath, "./"))
	base := path.Base(p)
	if base == ".gitkeep" {
		return true
	}
	if strings.HasSuffix(p, ".meta.yaml") {
		return true
	}
	if strings.HasPrefix(p, "apple/export-options/") && strings.HasSuffix(p, ".plist") {
		return true
	}
	if strings.HasPrefix(p, "apple/entitlements/") && strings.HasSuffix(p, ".entitlements") {
		return true
	}
	return false
}

// IsSOPSFilename reports whether relPath uses a canonical SOPS filename suffix
// (.sops, .sops.yaml, .sops.yml, or .sops.json).
func IsSOPSFilename(relPath string) bool {
	low := strings.ToLower(relPath)
	return strings.HasSuffix(low, ".sops") ||
		strings.HasSuffix(low, ".sops.yaml") ||
		strings.HasSuffix(low, ".sops.yml") ||
		strings.HasSuffix(low, ".sops.json")
}

// ParseSOPSFile inspects a SOPS-encrypted file (.sops, .sops.yaml, .sops.yml, .sops.json)
// without any decryption key, returning its parsed SOPS metadata and any DV010/DV011 findings.
func ParseSOPSFile(relPath string, raw []byte) (*SOPSMetadata, []Finding) {
	var findings []Finding
	low := strings.ToLower(relPath)

	var doc map[string]any
	switch {
	case strings.HasSuffix(low, ".sops.json"):
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, []Finding{{
				Code:    CodeNotEncrypted,
				Rule:    RuleNotEncrypted,
				Level:   LevelError,
				Path:    relPath,
				Message: fmt.Sprintf("SOPS JSON file is malformed or not SOPS-encrypted: %v", err),
			}}
		}
	case strings.HasSuffix(low, ".sops.yaml"), strings.HasSuffix(low, ".sops.yml"):
		m, err := parseYAMLMap(raw)
		if err != nil {
			return nil, []Finding{{
				Code:    CodeNotEncrypted,
				Rule:    RuleNotEncrypted,
				Level:   LevelError,
				Path:    relPath,
				Message: fmt.Sprintf("SOPS YAML file is malformed or not SOPS-encrypted: %v", err),
			}}
		}
		doc = m
	case strings.HasSuffix(low, ".sops"):
		// Binary SOPS output is JSON (default) or YAML carrying top-level "data" and "sops".
		if err := json.Unmarshal(raw, &doc); err != nil {
			m, yErr := parseYAMLMap(raw)
			if yErr != nil {
				return nil, []Finding{{
					Code:    CodeNotEncrypted,
					Rule:    RuleNotEncrypted,
					Level:   LevelError,
					Path:    relPath,
					Message: "binary .sops file lacks valid SOPS JSON/YAML envelope",
				}}
			}
			doc = m
		}
	default:
		return nil, []Finding{{
			Code:    CodeNotEncrypted,
			Rule:    RuleNotEncrypted,
			Level:   LevelError,
			Path:    relPath,
			Message: "file under secret directory does not have a .sops, .sops.yaml, or .sops.json suffix",
		}}
	}

	rawSOPS, ok := doc["sops"].(map[string]any)
	if !ok || len(rawSOPS) == 0 {
		return nil, []Finding{{
			Code:    CodeNotEncrypted,
			Rule:    RuleNotEncrypted,
			Level:   LevelError,
			Path:    relPath,
			Message: "file is missing SOPS metadata block (sops:)",
		}}
	}

	meta := &SOPSMetadata{}
	meta.MAC, _ = rawSOPS["mac"].(string)
	meta.Version, _ = rawSOPS["version"].(string)
	meta.LastModified, _ = rawSOPS["lastmodified"].(string)
	meta.EncryptedRegex, _ = rawSOPS["encrypted_regex"].(string)
	meta.UnencryptedRegex, _ = rawSOPS["unencrypted_regex"].(string)

	if !reSOPSEncValue.MatchString(meta.MAC) {
		findings = append(findings, Finding{
			Code:    CodeNotEncrypted,
			Rule:    RuleNotEncrypted,
			Level:   LevelError,
			Path:    relPath,
			Message: "SOPS metadata is missing a valid ENC[AES256_GCM,...] mac field",
		})
	}
	if strings.TrimSpace(meta.Version) == "" {
		findings = append(findings, Finding{
			Code:    CodeNotEncrypted,
			Rule:    RuleNotEncrypted,
			Level:   LevelError,
			Path:    relPath,
			Message: "SOPS metadata is missing version field",
		})
	}

	rawAge, ok := rawSOPS["age"].([]any)
	if !ok || len(rawAge) == 0 {
		findings = append(findings, Finding{
			Code:    CodeNotEncrypted,
			Rule:    RuleNotEncrypted,
			Level:   LevelError,
			Path:    relPath,
			Message: "SOPS metadata is missing age recipients list (sops.age)",
		})
	} else {
		seen := make(map[string]bool, len(rawAge))
		for i, item := range rawAge {
			am, ok := item.(map[string]any)
			if !ok {
				findings = append(findings, Finding{
					Code:    CodeNotEncrypted,
					Rule:    RuleNotEncrypted,
					Level:   LevelError,
					Path:    relPath,
					Message: fmt.Sprintf("sops.age[%d] must be an object", i),
				})
				continue
			}
			rec, _ := am["recipient"].(string)
			rec = strings.TrimSpace(rec)
			if !ReAgeRecipient.MatchString(rec) {
				findings = append(findings, Finding{
					Code:    CodeNotEncrypted,
					Rule:    RuleNotEncrypted,
					Level:   LevelError,
					Path:    relPath,
					Message: fmt.Sprintf("sops.age[%d].recipient is not a valid age public key", i),
				})
				continue
			}
			enc, _ := am["enc"].(string)
			if strings.TrimSpace(enc) == "" {
				findings = append(findings, Finding{
					Code:    CodeNotEncrypted,
					Rule:    RuleNotEncrypted,
					Level:   LevelError,
					Path:    relPath,
					Message: fmt.Sprintf("sops.age[%d].enc encrypted data key is empty", i),
				})
			}
			if !seen[rec] {
				seen[rec] = true
				meta.Recipients = append(meta.Recipients, rec)
			}
		}
		sort.Strings(meta.Recipients)
	}

	// Verify all non-sops leaf values are encrypted (DV011).
	var unencRe, encRe *regexp.Regexp
	if meta.UnencryptedRegex != "" {
		unencRe, _ = regexp.Compile(meta.UnencryptedRegex)
	}
	if meta.EncryptedRegex != "" {
		encRe, _ = regexp.Compile(meta.EncryptedRegex)
	}

	hasPayload := false
	for k, v := range doc {
		if k == "sops" {
			continue
		}
		hasPayload = true
		checkSOPSEncryptedLeaves(relPath, k, k, v, unencRe, encRe, &findings)
	}
	if !hasPayload {
		findings = append(findings, Finding{
			Code:    CodeNotEncrypted,
			Rule:    RuleNotEncrypted,
			Level:   LevelError,
			Path:    relPath,
			Message: "SOPS file has no encrypted payload keys outside sops metadata",
		})
	}

	return meta, findings
}

func checkSOPSEncryptedLeaves(relPath, keyPath, leafKey string, val any, unencRe, encRe *regexp.Regexp, findings *[]Finding) {
	if unencRe != nil && unencRe.MatchString(leafKey) {
		return
	}
	if encRe != nil && !encRe.MatchString(leafKey) {
		return
	}
	switch x := val.(type) {
	case nil:
		return
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			checkSOPSEncryptedLeaves(relPath, keyPath+"."+k, k, x[k], unencRe, encRe, findings)
		}
	case []any:
		for i, elem := range x {
			checkSOPSEncryptedLeaves(relPath, fmt.Sprintf("%s[%d]", keyPath, i), leafKey, elem, unencRe, encRe, findings)
		}
	case string:
		if !reSOPSEncValue.MatchString(x) {
			*findings = append(*findings, Finding{
				Code:    CodePlaintextValue,
				Rule:    RulePlaintextValue,
				Level:   LevelError,
				Path:    relPath,
				Message: fmt.Sprintf("field %q is not SOPS-encrypted (expected ENC[AES256_GCM,...])", keyPath),
			})
		}
	default:
		// Numbers/booleans in a SOPS file indicate an unencrypted scalar leaf.
		*findings = append(*findings, Finding{
			Code:    CodePlaintextValue,
			Rule:    RulePlaintextValue,
			Level:   LevelError,
			Path:    relPath,
			Message: fmt.Sprintf("field %q is an unencrypted scalar value (expected ENC[AES256_GCM,...])", keyPath),
		})
	}
}

// MatchCreationRule returns the first .sops.yaml creation rule matching relPath (SOPS semantics).
func MatchCreationRule(cfg *SOPSConfig, relPath string) (*SOPSCreationRule, error) {
	if cfg == nil {
		return nil, fmt.Errorf("missing .sops.yaml configuration")
	}
	clean := path.Clean(strings.TrimPrefix(relPath, "./"))
	for i := range cfg.CreationRules {
		re, err := regexp.Compile(cfg.CreationRules[i].PathRegex)
		if err != nil {
			return nil, fmt.Errorf("compile creation_rules[%d].path_regex: %w", i, err)
		}
		if re.MatchString(clean) {
			return &cfg.CreationRules[i], nil
		}
	}
	return nil, nil
}
