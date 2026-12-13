package devinfo

import (
	"embed"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

//go:embed schemas/*.schema.json
var embeddedSchemasFS embed.FS

// SchemaNames lists all canonical guild-devinfo JSON Schema filenames embedded in this package.
var SchemaNames = []string{
	"app.schema.json",
	"asc-key-meta.schema.json",
	"credentials.schema.json",
	"devices.schema.json",
	"environments.schema.json",
	"guild-yaml.schema.json",
	"recipients.schema.json",
	"sops.schema.json",
	"team.schema.json",
}

// EmbeddedSchema returns the raw JSON Schema 2020-12 bytes for name (e.g. "app.schema.json").
func EmbeddedSchema(name string) ([]byte, error) {
	clean := path.Clean(name)
	if strings.Contains(clean, "/") || strings.Contains(clean, "..") {
		return nil, fmt.Errorf("invalid schema name %q", name)
	}
	return embeddedSchemasFS.ReadFile("schemas/" + clean)
}

// AllEmbeddedSchemas returns a map of schema filename to raw JSON bytes.
func AllEmbeddedSchemas() (map[string][]byte, error) {
	out := make(map[string][]byte, len(SchemaNames))
	for _, name := range SchemaNames {
		b, err := EmbeddedSchema(name)
		if err != nil {
			return nil, fmt.Errorf("read embedded schema %s: %w", name, err)
		}
		out[name] = b
	}
	return out, nil
}

// Canonical regexes matching Dev Plan §21.5 JSON Schemas and internal/mcp/tools_devinfo.go.
var (
	ReAppKey         = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)
	ReMemberRef      = regexp.MustCompile(`^member:[a-z0-9_-]+$`)
	ReAppleTeamID    = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	ReBundleID       = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	ReAndroidAppID   = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	ReWinIdentity    = regexp.MustCompile(`^[A-Za-z0-9]+\.[A-Za-z0-9]+$`)
	ReWinCert        = regexp.MustCompile(`^windows/signing/[a-z0-9-]+$`)
	ReWinSignMode    = regexp.MustCompile(`^(pfx|token-on-node:[A-Za-z0-9 ._'-]+)$`)
	ReSemVer         = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	ReASCAppID       = regexp.MustCompile(`^[0-9]{6,12}$`)
	RePlayAccount    = regexp.MustCompile(`^[a-z0-9-]+$`)
	RePlayDevID      = regexp.MustCompile(`^[0-9]{1,32}$`)
	ReSecretPathRef  = regexp.MustCompile(`^(apple|android|windows|test-accounts)/[A-Za-z0-9._/-]+\.sops(\.ya?ml|\.json)?$`)
	ReCapability     = regexp.MustCompile(`^(push|keychain-sharing|sign-in-with-apple|in-app-purchase|background-modes:[a-z-]+|app-groups:group\.[A-Za-z0-9.-]+|associated-domains:(applinks|webcredentials):[A-Za-z0-9.-]+|icloud:[A-Za-z0-9.-]+|healthkit|network-extensions:[a-z-]+)$`)
	ReTeamDomain     = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	ReDate           = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	ReRotateEvery    = regexp.MustCompile(`^(never|[1-9][0-9]*d)$`)
	ReCredentialID   = regexp.MustCompile(`^[a-z0-9][a-z0-9/_-]{1,127}$`)
	ReRecipientName  = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	ReAgeRecipient   = regexp.MustCompile(`^(age1[0-9a-z]{58}|age1yubikey1[0-9a-z]{40,96})$`)
	ReUUID           = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	ReUDIDLegacy     = regexp.MustCompile(`^[0-9A-Fa-f]{40}$`)
	ReUDIDModern     = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{16}$`)
	ReUDIDMacUUID    = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)
	ReNodePin        = regexp.MustCompile(`^node:.+$`)
	ReSecretIDSimple = regexp.MustCompile(`^[a-z0-9][a-z0-9/_-]{1,127}$`)
)

// ValidCredentialKinds enumerates allowed credentials.yaml kind values (Dev Plan §21.5 + R23).
var ValidCredentialKinds = []string{
	"match-password",
	"asc-api-key",
	"apns-key",
	"sparkle-key",
	"android-upload-keystore",
	"android-keystore-props",
	"play-service-account",
	"firebase-config",
	"windows-pfx",
	"windows-pfx-props",
	"windows-test-pfx",
	"partner-center",
	"test-accounts",
	"apple-cert",
}

// ValidDeviceTypes enumerates allowed Apple device types (Dev Plan §21.4).
var ValidDeviceTypes = []string{
	"iphone", "ipad", "mac", "appletv", "watch", "vision",
}

// ValidRecipientRoles enumerates allowed recipient roles (Dev Plan §21.5 + R9).
var ValidRecipientRoles = []string{
	"hub", "release_manager", "break_glass", "build_node",
}

// ValidUDID reports whether udid matches a recognized Apple UDID format.
func ValidUDID(udid string) bool {
	return ReUDIDLegacy.MatchString(udid) || ReUDIDModern.MatchString(udid) || ReUDIDMacUUID.MatchString(udid)
}

// ParseDate parses a strict YYYY-MM-DD calendar date in UTC.
func ParseDate(s string) (time.Time, error) {
	if !ReDate.MatchString(s) {
		return time.Time{}, fmt.Errorf("invalid date %q: expected YYYY-MM-DD", s)
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid calendar date %q: %w", s, err)
	}
	return t.UTC(), nil
}

// parseYAMLMap parses raw YAML bytes into a generic map[string]any, normalizing
// yaml.v3 dates/values consistently with JSON Schema validation.
func parseYAMLMap(raw []byte) (map[string]any, error) {
	var node yaml.Node
	if err := yaml.Unmarshal(raw, &node); err != nil {
		return nil, err
	}
	if node.Kind == 0 || len(node.Content) == 0 {
		return nil, fmt.Errorf("empty YAML document")
	}
	doc, err := yamlNodeToPlain(node.Content[0])
	if err != nil {
		return nil, err
	}
	m, ok := doc.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("YAML document must be a mapping object")
	}
	return m, nil
}

// yamlNodeToPlain converts a yaml.Node to plain Go types (map[string]any, []any, string, bool, int64, float64, nil),
// keeping ISO YYYY-MM-DD date scalars as strings (matching JSON Schema string date fields) and catching duplicate keys.
func yamlNodeToPlain(n *yaml.Node) (any, error) {
	if n == nil {
		return nil, nil
	}
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) == 0 {
			return nil, nil
		}
		return yamlNodeToPlain(n.Content[0])
	case yaml.AliasNode:
		return yamlNodeToPlain(n.Alias)
	case yaml.MappingNode:
		out := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			kNode := n.Content[i]
			vNode := n.Content[i+1]
			key := kNode.Value
			if _, exists := out[key]; exists {
				return nil, fmt.Errorf("duplicate YAML mapping key %q at line %d", key, kNode.Line)
			}
			val, err := yamlNodeToPlain(vNode)
			if err != nil {
				return nil, err
			}
			out[key] = val
		}
		return out, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, item := range n.Content {
			val, err := yamlNodeToPlain(item)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!null":
			return nil, nil
		case "!!bool":
			var b bool
			if err := n.Decode(&b); err != nil {
				return nil, err
			}
			return b, nil
		case "!!int":
			var iv int64
			if err := n.Decode(&iv); err != nil {
				return nil, err
			}
			return iv, nil
		case "!!float":
			var fv float64
			if err := n.Decode(&fv); err != nil {
				return nil, err
			}
			return fv, nil
		case "!!timestamp":
			// Preserve raw YAML date string (e.g. 2026-12-20) so schema string validators see YYYY-MM-DD.
			return n.Value, nil
		default:
			return n.Value, nil
		}
	default:
		return nil, fmt.Errorf("unsupported YAML node kind %d", n.Kind)
	}
}

func asStringSlice(v any) ([]string, bool) {
	switch x := v.(type) {
	case []string:
		return x, true
	case []any:
		out := make([]string, 0, len(x))
		for _, elem := range x {
			s, ok := elem.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

func validateHTTPSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.Scheme == "https" && u.Host != ""
}

// ValidateTeamYAML validates raw registry/team.yaml bytes against team.schema.json.
func ValidateTeamYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	return validateTeamDoc(doc)
}

func validateTeamDoc(doc map[string]any) []string {
	var errs []string
	allowed := map[string]bool{
		"org_name": true, "team_domain": true, "apple": true,
		"google": true, "microsoft": true, "contacts": true, "timestamp_url": true,
	}
	for k := range doc {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}

	if s, ok := doc["org_name"].(string); !ok || strings.TrimSpace(s) == "" || len([]rune(s)) > 120 {
		errs = append(errs, "org_name must be a non-empty string (<= 120 chars)")
	}
	if s, ok := doc["team_domain"].(string); !ok || !ReTeamDomain.MatchString(s) {
		errs = append(errs, "team_domain must be a valid lowercase domain name")
	}
	if s, ok := doc["timestamp_url"].(string); !ok || !validateHTTPSURL(s) {
		errs = append(errs, "timestamp_url must be a valid https URL")
	}

	// apple.teams
	appleMap, ok := doc["apple"].(map[string]any)
	if !ok {
		errs = append(errs, "apple object is required")
	} else {
		for k := range appleMap {
			if k != "teams" {
				errs = append(errs, fmt.Sprintf("apple has unknown property %q", k))
			}
		}
		teams, ok := appleMap["teams"].([]any)
		if !ok {
			errs = append(errs, "apple.teams must be an array")
		} else {
			seenTeam := make(map[string]bool, len(teams))
			for i, rawTeam := range teams {
				tm, ok := rawTeam.(map[string]any)
				if !ok {
					errs = append(errs, fmt.Sprintf("apple.teams[%d] must be an object", i))
					continue
				}
				tAllowed := map[string]bool{
					"team_id": true, "name": true, "account_holder": true,
					"membership_expires": true, "asc_key_id": true,
				}
				for k := range tm {
					if !tAllowed[k] {
						errs = append(errs, fmt.Sprintf("apple.teams[%d] has unknown property %q", i, k))
					}
				}
				if tid, ok := tm["team_id"].(string); !ok || !ReAppleTeamID.MatchString(tid) {
					errs = append(errs, fmt.Sprintf("apple.teams[%d].team_id must match ^[A-Z0-9]{10}$", i))
				} else if seenTeam[tid] {
					errs = append(errs, fmt.Sprintf("apple.teams[%d].team_id %q is duplicated", i, tid))
				} else {
					seenTeam[tid] = true
				}
				if name, ok := tm["name"].(string); !ok || strings.TrimSpace(name) == "" {
					errs = append(errs, fmt.Sprintf("apple.teams[%d].name is required", i))
				}
				if ah, ok := tm["account_holder"].(string); !ok || strings.TrimSpace(ah) == "" {
					errs = append(errs, fmt.Sprintf("apple.teams[%d].account_holder is required", i))
				}
				if exp, ok := tm["membership_expires"].(string); !ok {
					errs = append(errs, fmt.Sprintf("apple.teams[%d].membership_expires is required", i))
				} else if _, err := ParseDate(exp); err != nil {
					errs = append(errs, fmt.Sprintf("apple.teams[%d].membership_expires: %v", i, err))
				}
				if keyID, exists := tm["asc_key_id"]; exists && keyID != nil {
					if s, ok := keyID.(string); !ok || !ReAppleTeamID.MatchString(s) {
						errs = append(errs, fmt.Sprintf("apple.teams[%d].asc_key_id must match ^[A-Z0-9]{10}$", i))
					}
				}
			}
		}
	}

	// google (optional under V6 Q39; strictly validated when present)
	if rawGoogle, exists := doc["google"]; exists && rawGoogle != nil {
		gm, ok := rawGoogle.(map[string]any)
		if !ok {
			errs = append(errs, "google must be an object")
		} else {
			for k := range gm {
				if k != "play_developer_id" && k != "owner" {
					errs = append(errs, fmt.Sprintf("google has unknown property %q", k))
				}
			}
			if id, ok := gm["play_developer_id"].(string); !ok || !RePlayDevID.MatchString(id) {
				errs = append(errs, "google.play_developer_id must be a numeric string")
			}
			if own, exists := gm["owner"]; exists && own != nil {
				if s, ok := own.(string); !ok || strings.TrimSpace(s) == "" {
					errs = append(errs, "google.owner must be a non-empty string")
				}
			}
		}
	}

	// microsoft (optional)
	if rawMS, exists := doc["microsoft"]; exists && rawMS != nil {
		mm, ok := rawMS.(map[string]any)
		if !ok {
			errs = append(errs, "microsoft must be an object")
		} else {
			for k := range mm {
				if k != "seller_id" && k != "owner" {
					errs = append(errs, fmt.Sprintf("microsoft has unknown property %q", k))
				}
			}
			if sid, exists := mm["seller_id"]; exists && sid != nil {
				if s, ok := sid.(string); !ok || strings.TrimSpace(s) == "" {
					errs = append(errs, "microsoft.seller_id must be a non-empty string")
				}
			}
		}
	}

	// contacts
	contacts, ok := doc["contacts"].([]any)
	if !ok || len(contacts) == 0 {
		errs = append(errs, "contacts must be a non-empty array")
	} else {
		for i, rawC := range contacts {
			cm, ok := rawC.(map[string]any)
			if !ok {
				errs = append(errs, fmt.Sprintf("contacts[%d] must be an object", i))
				continue
			}
			for k := range cm {
				if k != "member" && k != "role" {
					errs = append(errs, fmt.Sprintf("contacts[%d] has unknown property %q", i, k))
				}
			}
			if mem, ok := cm["member"].(string); !ok || !ReMemberRef.MatchString(mem) {
				errs = append(errs, fmt.Sprintf("contacts[%d].member must match ^member:[a-z0-9_-]+$", i))
			}
			if role, ok := cm["role"].(string); !ok || strings.TrimSpace(role) == "" {
				errs = append(errs, fmt.Sprintf("contacts[%d].role is required", i))
			}
		}
	}

	sort.Strings(errs)
	return errs
}

// ValidateAppYAML validates raw registry/apps/<key>.yaml bytes against app.schema.json.
// If expectedKey is non-empty, key must equal expectedKey.
func ValidateAppYAML(raw []byte, expectedKey string) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	return validateAppDoc(doc, expectedKey)
}

var allowedAppTopKeys = map[string]bool{
	"key":               true,
	"display_name":      true,
	"owners":            true,
	"apple":             true,
	"android":           true,
	"windows":           true,
	"versioning":        true,
	"environments":      true,
	"heavy_clean_build": true,
	"test_accounts":     true,
	"public_fields":     true,
}

func validateAppDoc(doc map[string]any, expectedKey string) []string {
	var errs []string
	for k := range doc {
		if !allowedAppTopKeys[k] {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}

	keyStr, ok := doc["key"].(string)
	if !ok || !ReAppKey.MatchString(keyStr) {
		errs = append(errs, "key must match ^[a-z][a-z0-9-]{2,30}$")
	} else if expectedKey != "" && keyStr != expectedKey {
		errs = append(errs, fmt.Sprintf("key %q does not match expected key %q", keyStr, expectedKey))
	}

	// display_name
	dn, ok := doc["display_name"].(map[string]any)
	if !ok {
		errs = append(errs, "display_name object is required")
	} else {
		for k := range dn {
			if k != "en" && k != "zh-Hans" {
				errs = append(errs, fmt.Sprintf("display_name has unknown property %q", k))
			}
		}
		for _, lang := range []string{"en", "zh-Hans"} {
			v, ok := dn[lang].(string)
			if !ok || strings.TrimSpace(v) == "" || len([]rune(v)) > 30 {
				errs = append(errs, fmt.Sprintf("display_name.%s must be a non-empty string (<= 30 chars)", lang))
			}
		}
	}

	// owners
	owners, ok := asStringSlice(doc["owners"])
	if !ok || len(owners) == 0 {
		errs = append(errs, "owners must be a non-empty array of member:<id>")
	} else {
		seen := make(map[string]bool, len(owners))
		for _, o := range owners {
			if !ReMemberRef.MatchString(o) {
				errs = append(errs, fmt.Sprintf("invalid owner %q (must match ^member:[a-z0-9_-]+$)", o))
			}
			if seen[o] {
				errs = append(errs, fmt.Sprintf("duplicate owner %q", o))
			}
			seen[o] = true
		}
	}

	// versioning
	ver, ok := doc["versioning"].(map[string]any)
	if !ok {
		errs = append(errs, "versioning object is required")
	} else {
		for k := range ver {
			if k != "marketing" && k != "build_counter" {
				errs = append(errs, fmt.Sprintf("versioning has unknown property %q", k))
			}
		}
		mkt, ok := ver["marketing"].(string)
		if !ok || !ReSemVer.MatchString(mkt) {
			errs = append(errs, "versioning.marketing must be valid SemVer MAJOR.MINOR.PATCH")
		}
		bc, ok := ver["build_counter"].(string)
		if !ok || !ReAppKey.MatchString(bc) {
			errs = append(errs, "versioning.build_counter must match ^[a-z][a-z0-9-]{2,30}$")
		}
	}

	// environments
	envs, ok := asStringSlice(doc["environments"])
	if !ok || len(envs) == 0 {
		errs = append(errs, "environments must be a non-empty array of dev|staging|prod")
	} else {
		seen := make(map[string]bool, len(envs))
		for _, e := range envs {
			if e != "dev" && e != "staging" && e != "prod" {
				errs = append(errs, fmt.Sprintf("invalid environment %q", e))
			}
			if seen[e] {
				errs = append(errs, fmt.Sprintf("duplicate environment %q", e))
			}
			seen[e] = true
		}
	}

	_, hasApple := doc["apple"]
	_, hasAndroid := doc["android"]
	_, hasWindows := doc["windows"]
	if !hasApple && !hasAndroid && !hasWindows {
		errs = append(errs, "at least one of apple, android, or windows must be configured")
	}

	if hasApple {
		errs = append(errs, validateAppleSection(doc["apple"])...)
	}
	if hasAndroid {
		errs = append(errs, validateAndroidSection(doc["android"])...)
	}
	if hasWindows {
		errs = append(errs, validateWindowsSection(doc["windows"])...)
	}
	if hb, exists := doc["heavy_clean_build"]; exists {
		if _, ok := hb.(bool); !ok {
			errs = append(errs, "heavy_clean_build must be a boolean")
		}
	}
	if ta, exists := doc["test_accounts"]; exists {
		if s, ok := ta.(string); !ok || !ReSecretPathRef.MatchString(s) {
			errs = append(errs, "test_accounts must be a valid encrypted .sops path")
		}
	}
	if pf, exists := doc["public_fields"]; exists {
		list, ok := asStringSlice(pf)
		if !ok {
			errs = append(errs, "public_fields must be an array of strings")
		} else {
			seen := make(map[string]bool, len(list))
			for _, f := range list {
				if strings.TrimSpace(f) == "" {
					errs = append(errs, "public_fields entries must be non-empty strings")
				}
				if seen[f] {
					errs = append(errs, fmt.Sprintf("duplicate public_fields entry %q", f))
				}
				seen[f] = true
			}
		}
	}

	sort.Strings(errs)
	return errs
}

func validateAppleSection(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{"apple must be an object"}
	}
	allowed := map[string]bool{
		"team_id": true, "bundle_ids": true, "extensions": true, "capabilities": true,
		"asc_app_id": true, "match_types": true, "export_methods": true,
		"apns_key": true, "macos_distribution": true,
	}
	var errs []string
	for k := range m {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("apple has unknown property %q", k))
		}
	}
	if tid, ok := m["team_id"].(string); !ok || !ReAppleTeamID.MatchString(tid) {
		errs = append(errs, "apple.team_id must match ^[A-Z0-9]{10}$")
	}
	bids, ok := m["bundle_ids"].(map[string]any)
	if !ok || len(bids) == 0 {
		errs = append(errs, "apple.bundle_ids must be a non-empty object")
	} else {
		validPlatforms := map[string]bool{"ios": true, "macos": true, "tvos": true, "watchos": true, "visionos": true}
		for plat, rawID := range bids {
			if !validPlatforms[plat] {
				errs = append(errs, fmt.Sprintf("apple.bundle_ids has unknown platform %q", plat))
				continue
			}
			idStr, ok := rawID.(string)
			if !ok || len(idStr) > 155 || !ReBundleID.MatchString(idStr) {
				errs = append(errs, fmt.Sprintf("apple.bundle_ids.%s %q is not a valid bundle ID", plat, idStr))
			}
		}
	}
	if exts, exists := m["extensions"]; exists {
		extSlice, ok := exts.([]any)
		if !ok {
			errs = append(errs, "apple.extensions must be an array")
		} else {
			validExtTypes := []string{"notification-service", "notification-content", "widget", "share", "intents", "app-clip", "watch-app"}
			validPlats := []string{"ios", "macos", "tvos", "watchos", "visionos"}
			for i, rawExt := range extSlice {
				em, ok := rawExt.(map[string]any)
				if !ok {
					errs = append(errs, fmt.Sprintf("apple.extensions[%d] must be an object", i))
					continue
				}
				for k := range em {
					if k != "id" && k != "type" && k != "platforms" {
						errs = append(errs, fmt.Sprintf("apple.extensions[%d] has unknown property %q", i, k))
					}
				}
				if idStr, ok := em["id"].(string); !ok || len(idStr) > 155 || !ReBundleID.MatchString(idStr) {
					errs = append(errs, fmt.Sprintf("apple.extensions[%d].id is not a valid bundle ID", i))
				}
				if typ, ok := em["type"].(string); !ok || !slices.Contains(validExtTypes, typ) {
					errs = append(errs, fmt.Sprintf("apple.extensions[%d].type %q is invalid", i, typ))
				}
				if plats, hasPlats := em["platforms"]; hasPlats {
					pl, ok := asStringSlice(plats)
					if !ok {
						errs = append(errs, fmt.Sprintf("apple.extensions[%d].platforms must be a string array", i))
					} else {
						for _, p := range pl {
							if !slices.Contains(validPlats, p) {
								errs = append(errs, fmt.Sprintf("apple.extensions[%d].platforms has invalid value %q", i, p))
							}
						}
					}
				}
			}
		}
	}
	mts, ok := asStringSlice(m["match_types"])
	if !ok || len(mts) == 0 {
		errs = append(errs, "apple.match_types must be a non-empty array")
	} else {
		validMT := []string{"development", "adhoc", "appstore", "enterprise", "developer_id"}
		seen := make(map[string]bool, len(mts))
		for _, mt := range mts {
			if !slices.Contains(validMT, mt) {
				errs = append(errs, fmt.Sprintf("apple.match_types has invalid value %q", mt))
			}
			if seen[mt] {
				errs = append(errs, fmt.Sprintf("apple.match_types has duplicate value %q", mt))
			}
			seen[mt] = true
		}
	}
	if ems, exists := m["export_methods"]; exists {
		list, ok := asStringSlice(ems)
		if !ok {
			errs = append(errs, "apple.export_methods must be an array of strings")
		} else {
			validEM := []string{"app-store-connect", "release-testing", "debugging", "developer-id", "enterprise"}
			seen := make(map[string]bool, len(list))
			for _, em := range list {
				if !slices.Contains(validEM, em) {
					errs = append(errs, fmt.Sprintf("apple.export_methods has invalid value %q", em))
				}
				if seen[em] {
					errs = append(errs, fmt.Sprintf("apple.export_methods has duplicate value %q", em))
				}
				seen[em] = true
			}
		}
	}
	if caps, exists := m["capabilities"]; exists {
		list, ok := asStringSlice(caps)
		if !ok {
			errs = append(errs, "apple.capabilities must be an array of strings")
		} else {
			seen := make(map[string]bool, len(list))
			for _, c := range list {
				if !ReCapability.MatchString(c) {
					errs = append(errs, fmt.Sprintf("apple.capabilities entry %q is invalid", c))
				}
				if seen[c] {
					errs = append(errs, fmt.Sprintf("apple.capabilities has duplicate entry %q", c))
				}
				seen[c] = true
			}
		}
	}
	if asc, exists := m["asc_app_id"]; exists {
		if s, ok := asc.(string); !ok || !ReASCAppID.MatchString(s) {
			errs = append(errs, "apple.asc_app_id must match ^[0-9]{6,12}$")
		}
	}
	if apns, exists := m["apns_key"]; exists {
		if s, ok := apns.(string); !ok || !ReSecretPathRef.MatchString(s) {
			errs = append(errs, "apple.apns_key must be a valid encrypted .sops path")
		}
	}
	if md, exists := m["macos_distribution"]; exists {
		list, ok := asStringSlice(md)
		if !ok {
			errs = append(errs, "apple.macos_distribution must be an array of strings")
		} else {
			for _, d := range list {
				if d != "app-store" && d != "developer-id" {
					errs = append(errs, fmt.Sprintf("apple.macos_distribution has invalid value %q", d))
				}
			}
		}
	}
	return errs
}

func validateAndroidSection(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{"android must be an object"}
	}
	allowed := map[string]bool{
		"application_id": true, "upload_keystore": true, "upload_keystore_props": true,
		"play_app_signing": true, "play_account": true, "play_track_staging": true,
		"play_track_prod": true, "firebase": true,
	}
	var errs []string
	for k := range m {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("android has unknown property %q", k))
		}
	}
	if appID, ok := m["application_id"].(string); !ok || !ReAndroidAppID.MatchString(appID) {
		errs = append(errs, "android.application_id must be a valid lowercase dotted package ID")
	}
	if ks, ok := m["upload_keystore"].(string); !ok || !ReSecretPathRef.MatchString(ks) {
		errs = append(errs, "android.upload_keystore must be a valid encrypted .sops path")
	}
	if ksp, exists := m["upload_keystore_props"]; exists {
		if s, ok := ksp.(string); !ok || !ReSecretPathRef.MatchString(s) {
			errs = append(errs, "android.upload_keystore_props must be a valid encrypted .sops path")
		}
	}
	if pa, exists := m["play_account"]; exists {
		if s, ok := pa.(string); !ok || !RePlayAccount.MatchString(s) {
			errs = append(errs, "android.play_account must match ^[a-z0-9-]+$")
		}
	}
	if pas, exists := m["play_app_signing"]; exists {
		if s, ok := pas.(string); !ok || (s != "enrolled" && s != "pending") {
			errs = append(errs, "android.play_app_signing must be enrolled or pending")
		}
	}
	if pts, exists := m["play_track_staging"]; exists {
		if s, ok := pts.(string); !ok || (s != "internal" && s != "alpha" && s != "beta") {
			errs = append(errs, "android.play_track_staging must be internal, alpha, or beta")
		}
	}
	if ptp, exists := m["play_track_prod"]; exists {
		if s, ok := ptp.(string); !ok || s != "production" {
			errs = append(errs, "android.play_track_prod must be production")
		}
	}
	if fb, exists := m["firebase"]; exists {
		fbm, ok := fb.(map[string]any)
		if !ok {
			errs = append(errs, "android.firebase must be an object")
		} else {
			for envKey, rawP := range fbm {
				if envKey != "dev" && envKey != "staging" && envKey != "prod" {
					errs = append(errs, fmt.Sprintf("android.firebase has unknown environment %q", envKey))
					continue
				}
				if s, ok := rawP.(string); !ok || !ReSecretPathRef.MatchString(s) {
					errs = append(errs, fmt.Sprintf("android.firebase.%s must be a valid encrypted .sops path", envKey))
				}
			}
		}
	}
	return errs
}

func validateWindowsSection(v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{"windows must be an object"}
	}
	allowed := map[string]bool{
		"identity_name": true, "signing_cert": true, "signing_mode": true,
		"distribution": true, "partner_center": true,
	}
	var errs []string
	for k := range m {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("windows has unknown property %q", k))
		}
	}
	if idName, ok := m["identity_name"].(string); !ok || !ReWinIdentity.MatchString(idName) {
		errs = append(errs, `windows.identity_name must match ^[A-Za-z0-9]+\.[A-Za-z0-9]+$`)
	}
	if dist, ok := m["distribution"].(string); !ok || (dist != "sideload" && dist != "store") {
		errs = append(errs, "windows.distribution must be sideload or store")
	}
	if cert, exists := m["signing_cert"]; exists {
		if s, ok := cert.(string); !ok || !ReWinCert.MatchString(s) {
			errs = append(errs, "windows.signing_cert must match ^windows/signing/[a-z0-9-]+$")
		}
	}
	if sm, exists := m["signing_mode"]; exists {
		if s, ok := sm.(string); !ok || !ReWinSignMode.MatchString(s) {
			errs = append(errs, "windows.signing_mode must be pfx or token-on-node:<name>")
		}
	}
	if pc, exists := m["partner_center"]; exists {
		if s, ok := pc.(string); !ok || !ReSecretPathRef.MatchString(s) {
			errs = append(errs, "windows.partner_center must be a valid encrypted .sops path")
		}
	}
	return errs
}

// ValidateCredentialsYAML validates registry/credentials.yaml against credentials.schema.json.
func ValidateCredentialsYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	var errs []string
	for k := range doc {
		if k != "secrets" {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}
	rawSecrets, ok := doc["secrets"].([]any)
	if !ok {
		return append(errs, "secrets array is required")
	}
	allowed := map[string]bool{
		"id": true, "kind": true, "path": true, "companion": true,
		"owner": true, "created": true, "expires": true,
		"rotate_every": true, "used_by": true, "last_rotated": true,
	}
	seenID := make(map[string]bool, len(rawSecrets))
	seenPath := make(map[string]bool, len(rawSecrets))
	for i, item := range rawSecrets {
		sm, ok := item.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("secrets[%d] must be an object", i))
			continue
		}
		for k := range sm {
			if !allowed[k] {
				errs = append(errs, fmt.Sprintf("secrets[%d] has unknown property %q", i, k))
			}
		}
		id, _ := sm["id"].(string)
		if !ReCredentialID.MatchString(id) {
			errs = append(errs, fmt.Sprintf("secrets[%d].id %q must match ^[a-z0-9][a-z0-9/_-]{1,127}$", i, id))
		} else if seenID[id] {
			errs = append(errs, fmt.Sprintf("secrets[%d].id %q is duplicated", i, id))
		} else {
			seenID[id] = true
		}

		kind, _ := sm["kind"].(string)
		if !slices.Contains(ValidCredentialKinds, kind) {
			errs = append(errs, fmt.Sprintf("secrets[%d].kind %q is invalid", i, kind))
		}

		p, _ := sm["path"].(string)
		if strings.TrimSpace(p) == "" {
			errs = append(errs, fmt.Sprintf("secrets[%d].path is required", i))
		} else if kind != "apple-cert" {
			if !ReSecretPathRef.MatchString(p) {
				errs = append(errs, fmt.Sprintf("secrets[%d].path %q must be a valid encrypted .sops path", i, p))
			}
			if seenPath[p] {
				errs = append(errs, fmt.Sprintf("secrets[%d].path %q is duplicated", i, p))
			}
			seenPath[p] = true
		} else if !strings.HasPrefix(p, "match/") {
			errs = append(errs, fmt.Sprintf("secrets[%d].path %q for kind apple-cert must start with match/", i, p))
		}

		if comp, exists := sm["companion"]; exists && comp != nil {
			if cs, ok := comp.(string); !ok || !ReSecretPathRef.MatchString(cs) {
				errs = append(errs, fmt.Sprintf("secrets[%d].companion must be a valid encrypted .sops path", i))
			}
		}

		if own, ok := sm["owner"].(string); !ok || !ReMemberRef.MatchString(own) {
			errs = append(errs, fmt.Sprintf("secrets[%d].owner must match ^member:[a-z0-9_-]+$", i))
		}
		if created, ok := sm["created"].(string); !ok {
			errs = append(errs, fmt.Sprintf("secrets[%d].created is required", i))
		} else if _, err := ParseDate(created); err != nil {
			errs = append(errs, fmt.Sprintf("secrets[%d].created: %v", i, err))
		}
		if exp, ok := sm["expires"].(string); !ok {
			errs = append(errs, fmt.Sprintf("secrets[%d].expires is required", i))
		} else if exp != "never" {
			if _, err := ParseDate(exp); err != nil {
				errs = append(errs, fmt.Sprintf("secrets[%d].expires: must be \"never\" or YYYY-MM-DD", i))
			}
		}
		if rot, ok := sm["rotate_every"].(string); !ok || !ReRotateEvery.MatchString(rot) {
			errs = append(errs, fmt.Sprintf("secrets[%d].rotate_every must be \"never\" or <N>d", i))
		}
		if lr, ok := sm["last_rotated"].(string); !ok {
			errs = append(errs, fmt.Sprintf("secrets[%d].last_rotated is required", i))
		} else if _, err := ParseDate(lr); err != nil {
			errs = append(errs, fmt.Sprintf("secrets[%d].last_rotated: %v", i, err))
		}

		usedBy, ok := asStringSlice(sm["used_by"])
		if !ok || len(usedBy) == 0 {
			errs = append(errs, fmt.Sprintf("secrets[%d].used_by must be a non-empty array of app keys or \"*\"", i))
		} else {
			seenUsed := make(map[string]bool, len(usedBy))
			for _, u := range usedBy {
				if u != "*" && !ReAppKey.MatchString(u) {
					errs = append(errs, fmt.Sprintf("secrets[%d].used_by entry %q must be \"*\" or valid app key", i, u))
				}
				if seenUsed[u] {
					errs = append(errs, fmt.Sprintf("secrets[%d].used_by entry %q is duplicated", i, u))
				}
				seenUsed[u] = true
			}
		}
	}
	sort.Strings(errs)
	return errs
}

// ValidateDevicesYAML validates registry/devices/apple-devices.yaml against devices.schema.json.
func ValidateDevicesYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	var errs []string
	for k := range doc {
		if k != "membership_year_start" && k != "devices" {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}
	if mys, ok := doc["membership_year_start"].(string); !ok {
		errs = append(errs, "membership_year_start is required")
	} else if _, err := ParseDate(mys); err != nil {
		errs = append(errs, fmt.Sprintf("membership_year_start: %v", err))
	}

	rawDevices, ok := doc["devices"].([]any)
	if !ok {
		return append(errs, "devices array is required")
	}
	allowed := map[string]bool{
		"udid": true, "model": true, "type": true, "name": true,
		"owner": true, "added": true, "removed": true,
	}
	for i, item := range rawDevices {
		dm, ok := item.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("devices[%d] must be an object", i))
			continue
		}
		for k := range dm {
			if !allowed[k] {
				errs = append(errs, fmt.Sprintf("devices[%d] has unknown property %q", i, k))
			}
		}
		if udid, ok := dm["udid"].(string); !ok || len(udid) < 16 || len(udid) > 64 {
			errs = append(errs, fmt.Sprintf("devices[%d].udid must be a string (16..64 chars)", i))
		}
		if model, ok := dm["model"].(string); !ok || strings.TrimSpace(model) == "" {
			errs = append(errs, fmt.Sprintf("devices[%d].model is required", i))
		}
		if typ, ok := dm["type"].(string); !ok || !slices.Contains(ValidDeviceTypes, typ) {
			errs = append(errs, fmt.Sprintf("devices[%d].type %q is invalid", i, typ))
		}
		if name, ok := dm["name"].(string); !ok || strings.TrimSpace(name) == "" {
			errs = append(errs, fmt.Sprintf("devices[%d].name is required", i))
		}
		if own, ok := dm["owner"].(string); !ok || !ReMemberRef.MatchString(own) {
			errs = append(errs, fmt.Sprintf("devices[%d].owner must match ^member:[a-z0-9_-]+$", i))
		}
		if added, ok := dm["added"].(string); !ok {
			errs = append(errs, fmt.Sprintf("devices[%d].added is required", i))
		} else if _, err := ParseDate(added); err != nil {
			errs = append(errs, fmt.Sprintf("devices[%d].added: %v", i, err))
		}
		if rem, exists := dm["removed"]; exists && rem != nil {
			s, ok := rem.(string)
			if !ok {
				errs = append(errs, fmt.Sprintf("devices[%d].removed must be null or YYYY-MM-DD", i))
			} else if _, err := ParseDate(s); err != nil {
				errs = append(errs, fmt.Sprintf("devices[%d].removed: %v", i, err))
			}
		}
	}
	sort.Strings(errs)
	return errs
}

// ValidateEnvironmentsYAML validates registry/environments.yaml against environments.schema.json.
func ValidateEnvironmentsYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	var errs []string
	for k := range doc {
		if k != "environments" {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}
	envMap, ok := doc["environments"].(map[string]any)
	if !ok || len(envMap) == 0 {
		return append(errs, "environments must be a non-empty object with keys dev|staging|prod")
	}
	allowed := map[string]bool{
		"api_base_url": true, "push_environment": true,
		"firebase_project_id": true, "store_track": true,
	}
	for envName, rawEnv := range envMap {
		if envName != "dev" && envName != "staging" && envName != "prod" {
			errs = append(errs, fmt.Sprintf("unknown environment %q", envName))
			continue
		}
		em, ok := rawEnv.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("environments.%s must be an object", envName))
			continue
		}
		for k := range em {
			if !allowed[k] {
				errs = append(errs, fmt.Sprintf("environments.%s has unknown property %q", envName, k))
			}
		}
		if apiURL, ok := em["api_base_url"].(string); !ok || !validateHTTPSURL(apiURL) {
			errs = append(errs, fmt.Sprintf("environments.%s.api_base_url must be a valid https URL", envName))
		}
		if pushEnv, ok := em["push_environment"].(string); !ok || (pushEnv != "development" && pushEnv != "production") {
			errs = append(errs, fmt.Sprintf("environments.%s.push_environment must be development or production", envName))
		}
		if fb, exists := em["firebase_project_id"]; exists && fb != nil {
			if s, ok := fb.(string); !ok || strings.TrimSpace(s) == "" {
				errs = append(errs, fmt.Sprintf("environments.%s.firebase_project_id must be a non-empty string", envName))
			}
		}
		st, exists := em["store_track"]
		if !exists || st == nil {
			errs = append(errs, fmt.Sprintf("environments.%s.store_track is required", envName))
		} else {
			switch x := st.(type) {
			case string:
				if strings.TrimSpace(x) == "" {
					errs = append(errs, fmt.Sprintf("environments.%s.store_track must be non-empty", envName))
				}
			case map[string]any:
				if len(x) == 0 {
					errs = append(errs, fmt.Sprintf("environments.%s.store_track object must be non-empty", envName))
				}
				for tk, tv := range x {
					if tk != "apple" && tk != "android" && tk != "windows" {
						errs = append(errs, fmt.Sprintf("environments.%s.store_track has unknown platform %q", envName, tk))
					}
					if ts, ok := tv.(string); !ok || strings.TrimSpace(ts) == "" {
						errs = append(errs, fmt.Sprintf("environments.%s.store_track.%s must be a non-empty string", envName, tk))
					}
				}
			default:
				errs = append(errs, fmt.Sprintf("environments.%s.store_track must be a string or object", envName))
			}
		}
	}
	sort.Strings(errs)
	return errs
}

// ValidateRecipientsYAML validates keys/recipients.yaml against recipients.schema.json.
func ValidateRecipientsYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	var errs []string
	for k := range doc {
		if k != "recipients" {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}
	rawRecs, ok := doc["recipients"].([]any)
	if !ok || len(rawRecs) == 0 {
		return append(errs, "recipients must be a non-empty array")
	}
	allowed := map[string]bool{
		"name": true, "age": true, "role": true,
		"member": true, "holder": true, "added": true,
	}
	seenName := make(map[string]bool, len(rawRecs))
	seenAge := make(map[string]bool, len(rawRecs))
	for i, item := range rawRecs {
		rm, ok := item.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("recipients[%d] must be an object", i))
			continue
		}
		for k := range rm {
			if !allowed[k] {
				errs = append(errs, fmt.Sprintf("recipients[%d] has unknown property %q", i, k))
			}
		}
		name, _ := rm["name"].(string)
		if !ReRecipientName.MatchString(name) {
			errs = append(errs, fmt.Sprintf("recipients[%d].name %q must match ^[a-z][a-z0-9-]{1,31}$", i, name))
		} else if seenName[name] {
			errs = append(errs, fmt.Sprintf("recipients[%d].name %q is duplicated", i, name))
		} else {
			seenName[name] = true
		}

		ageKey, _ := rm["age"].(string)
		if !ReAgeRecipient.MatchString(ageKey) {
			errs = append(errs, fmt.Sprintf("recipients[%d].age is not a valid age public key", i))
		} else if seenAge[ageKey] {
			errs = append(errs, fmt.Sprintf("recipients[%d].age is duplicated", i))
		} else {
			seenAge[ageKey] = true
		}

		role, _ := rm["role"].(string)
		if !slices.Contains(ValidRecipientRoles, role) {
			errs = append(errs, fmt.Sprintf("recipients[%d].role %q is invalid", i, role))
		}

		mem, hasMem := rm["member"]
		if role == "release_manager" {
			if ms, ok := mem.(string); !ok || !ReMemberRef.MatchString(ms) {
				errs = append(errs, fmt.Sprintf("recipients[%d].member is required for role release_manager and must match ^member:[a-z0-9_-]+$", i))
			}
		} else if hasMem && mem != nil {
			if ms, ok := mem.(string); !ok || !ReMemberRef.MatchString(ms) {
				errs = append(errs, fmt.Sprintf("recipients[%d].member must match ^member:[a-z0-9_-]+$", i))
			}
		}

		if added, ok := rm["added"].(string); !ok {
			errs = append(errs, fmt.Sprintf("recipients[%d].added is required", i))
		} else if _, err := ParseDate(added); err != nil {
			errs = append(errs, fmt.Sprintf("recipients[%d].added: %v", i, err))
		}
	}
	sort.Strings(errs)
	return errs
}

// ValidateSOPSConfigYAML validates .sops.yaml against sops.schema.json.
func ValidateSOPSConfigYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	var errs []string
	for k := range doc {
		if k != "creation_rules" {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}
	rawRules, ok := doc["creation_rules"].([]any)
	if !ok || len(rawRules) == 0 {
		return append(errs, "creation_rules must be a non-empty array")
	}
	allowed := map[string]bool{
		"path_regex": true, "age": true, "encrypted_regex": true, "unencrypted_regex": true,
	}
	for i, item := range rawRules {
		rm, ok := item.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("creation_rules[%d] must be an object", i))
			continue
		}
		for k := range rm {
			if !allowed[k] {
				errs = append(errs, fmt.Sprintf("creation_rules[%d] has unknown property %q", i, k))
			}
		}
		pr, ok := rm["path_regex"].(string)
		if !ok || strings.TrimSpace(pr) == "" {
			errs = append(errs, fmt.Sprintf("creation_rules[%d].path_regex is required", i))
		} else if _, err := regexp.Compile(pr); err != nil {
			errs = append(errs, fmt.Sprintf("creation_rules[%d].path_regex invalid regex: %v", i, err))
		}

		ageStr, ok := rm["age"].(string)
		if !ok || strings.TrimSpace(ageStr) == "" {
			errs = append(errs, fmt.Sprintf("creation_rules[%d].age is required", i))
		} else {
			recs := ParseAgeRecipientCSV(ageStr)
			if len(recs) == 0 {
				errs = append(errs, fmt.Sprintf("creation_rules[%d].age must list at least one recipient", i))
			}
			for _, r := range recs {
				if !ReAgeRecipient.MatchString(r) {
					errs = append(errs, fmt.Sprintf("creation_rules[%d].age contains invalid recipient", i))
				}
			}
		}
		if er, exists := rm["encrypted_regex"]; exists && er != nil {
			if s, ok := er.(string); !ok {
				errs = append(errs, fmt.Sprintf("creation_rules[%d].encrypted_regex must be a string", i))
			} else if _, err := regexp.Compile(s); err != nil {
				errs = append(errs, fmt.Sprintf("creation_rules[%d].encrypted_regex invalid regex: %v", i, err))
			}
		}
		if ur, exists := rm["unencrypted_regex"]; exists && ur != nil {
			if s, ok := ur.(string); !ok {
				errs = append(errs, fmt.Sprintf("creation_rules[%d].unencrypted_regex must be a string", i))
			} else if _, err := regexp.Compile(s); err != nil {
				errs = append(errs, fmt.Sprintf("creation_rules[%d].unencrypted_regex invalid regex: %v", i, err))
			}
		}
	}
	sort.Strings(errs)
	return errs
}

// ValidateASCKeyMetaYAML validates apple/asc-api-keys/<id>.meta.yaml against asc-key-meta.schema.json.
func ValidateASCKeyMetaYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	var errs []string
	allowed := map[string]bool{"issuer_id": true, "key_id": true, "role": true}
	for k := range doc {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}
	if iid, ok := doc["issuer_id"].(string); !ok || !ReUUID.MatchString(iid) {
		errs = append(errs, "issuer_id must be a valid UUID")
	}
	if kid, ok := doc["key_id"].(string); !ok || !ReAppleTeamID.MatchString(kid) {
		errs = append(errs, "key_id must match ^[A-Z0-9]{10}$")
	}
	validRoles := []string{"ci-app-manager", "admin-break-glass", "app-manager", "admin"}
	if role, ok := doc["role"].(string); !ok || !slices.Contains(validRoles, role) {
		errs = append(errs, fmt.Sprintf("role %q is invalid", role))
	}
	sort.Strings(errs)
	return errs
}

// ValidateGuildYAML validates an app repository's root guild.yaml against guild-yaml.schema.json.
func ValidateGuildYAML(raw []byte) []string {
	doc, err := parseYAMLMap(raw)
	if err != nil {
		return []string{fmt.Sprintf("invalid YAML: %v", err)}
	}
	var errs []string
	allowed := map[string]bool{
		"schema": true, "devinfo": true, "build": true, "signing": true, "release": true,
	}
	for k := range doc {
		if !allowed[k] {
			errs = append(errs, fmt.Sprintf("unknown property %q", k))
		}
	}
	switch sc := doc["schema"].(type) {
	case int64:
		if sc != 1 {
			errs = append(errs, "schema must be 1")
		}
	default:
		errs = append(errs, "schema must be integer 1")
	}
	di, ok := doc["devinfo"].(map[string]any)
	if !ok {
		errs = append(errs, "devinfo object is required")
	} else {
		for k := range di {
			if k != "app" {
				errs = append(errs, fmt.Sprintf("devinfo has unknown property %q", k))
			}
		}
		if appKey, ok := di["app"].(string); !ok || !ReAppKey.MatchString(appKey) {
			errs = append(errs, "devinfo.app must match ^[a-z][a-z0-9-]{2,30}$")
		}
	}
	if rawBuild, exists := doc["build"]; exists && rawBuild != nil {
		bm, ok := rawBuild.(map[string]any)
		if !ok {
			errs = append(errs, "build must be an object")
		} else {
			for k := range bm {
				if k != "classes" && k != "heavy_clean_build" && k != "pin" {
					errs = append(errs, fmt.Sprintf("build has unknown property %q", k))
				}
			}
			if cls, exists := bm["classes"]; exists && cls != nil {
				cm, ok := cls.(map[string]any)
				if !ok {
					errs = append(errs, "build.classes must be an object")
				} else {
					for jk, jv := range cm {
						s, ok := jv.(string)
						if !ok || (s != "light" && s != "standard" && s != "heavy") {
							errs = append(errs, fmt.Sprintf("build.classes.%s must be light, standard, or heavy", jk))
						}
					}
				}
			}
			if hb, exists := bm["heavy_clean_build"]; exists {
				if _, ok := hb.(bool); !ok {
					errs = append(errs, "build.heavy_clean_build must be a boolean")
				}
			}
			if pins, exists := bm["pin"]; exists && pins != nil {
				pm, ok := pins.(map[string]any)
				if !ok {
					errs = append(errs, "build.pin must be an object")
				} else {
					for pk, pv := range pm {
						if s, ok := pv.(string); !ok || !ReNodePin.MatchString(s) {
							errs = append(errs, fmt.Sprintf("build.pin.%s must match ^node:.+$", pk))
						}
					}
				}
			}
		}
	}
	if rawSig, exists := doc["signing"]; exists && rawSig != nil {
		sm, ok := rawSig.(map[string]any)
		if !ok {
			errs = append(errs, "signing must be an object")
		} else {
			sAllowed := map[string]bool{
				"protected_branches": true, "release_tags": true,
				"ios": true, "macos": true, "tvos": true, "android": true, "windows": true,
			}
			for k := range sm {
				if !sAllowed[k] {
					errs = append(errs, fmt.Sprintf("signing has unknown property %q", k))
				}
			}
		}
	}
	if rawRel, exists := doc["release"]; exists && rawRel != nil {
		rm, ok := rawRel.(map[string]any)
		if !ok {
			errs = append(errs, "release must be an object")
		} else {
			for k := range rm {
				if k != "checklist" {
					errs = append(errs, fmt.Sprintf("release has unknown property %q", k))
				}
			}
		}
	}
	sort.Strings(errs)
	return errs
}

// ValidateEmbeddedSchemasSelfCheck verifies all embedded schema files parse as valid JSON Schema 2020-12 documents.
func ValidateEmbeddedSchemasSelfCheck() error {
	for _, name := range SchemaNames {
		raw, err := EmbeddedSchema(name)
		if err != nil {
			return err
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("embedded schema %s is invalid JSON: %w", name, err)
		}
		if sc, _ := doc["$schema"].(string); sc != "https://json-schema.org/draft/2020-12/schema" {
			return fmt.Errorf("embedded schema %s has unexpected $schema %q", name, sc)
		}
		if id, _ := doc["$id"].(string); id == "" {
			return fmt.Errorf("embedded schema %s missing $id", name)
		}
	}
	return nil
}

// ParseAgeRecipientCSV splits a SOPS `.sops.yaml` age field (comma and/or newline separated)
// into a clean, deduplicated slice of age public keys.
func ParseAgeRecipientCSV(raw string) []string {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	seen := make(map[string]bool, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
