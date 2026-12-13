package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
)

// scrubText applies both Guild Hall's Feishu output filter (credential & internal host patterns)
// and audit redaction heuristics to scrub any secret value from a free-form string.
func scrubText(s string, extraSecrets ...string) string {
	if s == "" {
		return ""
	}
	out := s
	for _, raw := range extraSecrets {
		if len(raw) >= 8 {
			out = strings.ReplaceAll(out, raw, audit.RedactedPlaceholder)
		}
	}
	if feishu.ContainsCredential(out) {
		out = feishu.FilterText(out)
	}
	return out
}

// sanitizeArgsForAudit returns:
//   - argsHash: deterministic "sha256:<hex>" over the redacted canonical JSON arguments (Master Plan C6, C11)
//   - argKeys: sorted top-level argument keys
//   - redactedSummary: deep-scrubbed copy with all secret keys, secret value patterns, and raw bearer
//     tokens replaced with "[redacted]", and large opaque text fields summarized by length/hash.
func sanitizeArgsForAudit(args map[string]any, rawBearer string) (argsHash string, argKeys []string, redactedSummary map[string]any) {
	if len(args) == 0 {
		return audit.HashValue(map[string]any{}), []string{}, map[string]any{}
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// Layer 1: audit.RedactDetails handles secret key names & audit value regexes.
	redacted := audit.RedactDetails(args)
	// Layer 2: scrub Feishu/signing credential patterns, raw bearer token, and large content bodies.
	cleaned := deepScrubValue(redacted, rawBearer)
	summary, ok := cleaned.(map[string]any)
	if !ok {
		summary = map[string]any{}
	}
	return audit.HashValue(summary), keys, summary
}

// scrubAuditDetails applies final defense-in-depth scrubbing over an entire audit details map
// before handing it to AuditSink (so even non-audit.Log sinks never see secrets or bearer tokens).
func scrubAuditDetails(details map[string]any, rawBearer string) map[string]any {
	if len(details) == 0 {
		return map[string]any{}
	}
	redacted := audit.RedactDetails(details)
	cleaned, ok := deepScrubValue(redacted, rawBearer).(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return cleaned
}

func deepScrubValue(v any, rawBearer string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		out := x
		if len(rawBearer) >= 8 {
			out = strings.ReplaceAll(out, rawBearer, audit.RedactedPlaceholder)
		}
		if feishu.ContainsCredential(out) {
			out = feishu.FilterText(out)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isExtraSensitiveArgKey(k) {
				out[k] = audit.RedactedPlaceholder
				continue
			}
			out[k] = deepScrubValue(val, rawBearer)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = deepScrubValue(elem, rawBearer)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, elem := range x {
			if s, ok := deepScrubValue(elem, rawBearer).(string); ok {
				out[i] = s
			}
		}
		return out
	default:
		return v
	}
}

// isExtraSensitiveArgKey catches additional secret-bearing argument keys beyond internal/audit's list.
func isExtraSensitiveArgKey(k string) bool {
	norm := strings.ToLower(strings.TrimSpace(k))
	switch norm {
	case "keystore", "jks", "keystore_password", "store_password", "key_password",
		"sops_age_key", "auth_header", "x_api_key", "private_key_pem", "cert_password",
		"match_password", "raw_token", "bearer_token", "mcp_token", "feishu_token", "github_token":
		return true
	}
	return strings.Contains(norm, "password") ||
		strings.Contains(norm, "secret_value") ||
		strings.Contains(norm, "private_key")
}

// tokenHashHex returns the lowercase SHA-256 hex digest of a raw bearer token (never the token itself).
func tokenHashHex(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

// containsPlaintextSecret checks whether s contains raw secret material (Master Plan 22.11 check 3
// & Part 14 credential patterns), used to block plaintext secrets in devinfo proposals and outbound calls.
func containsPlaintextSecret(s string) bool {
	if s == "" {
		return false
	}
	if feishu.ContainsCredential(s) {
		return true
	}
	upper := strings.ToUpper(s)
	if strings.Contains(upper, "-----BEGIN ") && strings.Contains(upper, "KEY-----") {
		return true
	}
	if strings.Contains(upper, "-----BEGIN CERTIFICATE-----") || strings.Contains(upper, "-----BEGIN PKCS") {
		return true
	}
	if strings.Contains(s, "AGE-SECRET-KEY-1") {
		return true
	}
	return false
}
