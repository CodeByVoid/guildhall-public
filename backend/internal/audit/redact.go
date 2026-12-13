package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

// RedactedPlaceholder replaces secret or forbidden values in audit details (Dev Plan §16.11, C11).
const RedactedPlaceholder = "[redacted]"

// safeKeys are metadata keys that look superficially like credential keys but carry only non-secret
// identifiers, hashes, booleans or public material (Master Plan C11, Dev Plan §16.11).
var safeKeys = map[string]bool{
	"secret_ref":           true,
	"secret_set":           true,
	"secret_changed":       true,
	"credential_changed":   true,
	"credential_id":        true,
	"token_hash":           true,
	"token_ref":            true,
	"token_id":             true,
	"token_expires_at":     true,
	"key":                  true,
	"setting_key":          true,
	"dedupe_key":           true,
	"display_key":          true,
	"coalesce_key":         true,
	"counter_key":          true,
	"idempotency_key":      true,
	"public_key":           true,
	"ssh_public_key":       true,
	"host_key_fingerprint": true,
	"host_key_pinned":      true,
	"stack_hash":           true,
	"match_sha256":         true,
	"key_id":               true,
	"api_key_ref":          true,
	"access_key_id":        true,
}

// secretExactKeys are keys whose values are always secrets or forbidden content (C11, §16.11).
var secretExactKeys = map[string]bool{
	"secret":               true,
	"secrets":              true,
	"password":             true,
	"passwd":               true,
	"passphrase":           true,
	"token":                true,
	"access_token":         true,
	"refresh_token":        true,
	"api_key":              true,
	"apikey":               true,
	"private_key":          true,
	"deploy_key":           true,
	"ssh_key":              true,
	"ssh_private_key":      true,
	"signing_key":          true,
	"age_key":              true,
	"age_identity":         true,
	"master_key":           true,
	"client_secret":        true,
	"webhook_secret":       true,
	"secret_access_key":    true,
	"authorization":        true,
	"bearer":               true,
	"cookie":               true,
	"credential":           true,
	"credentials":          true,
	"pfx":                  true,
	"p12":                  true,
	"p8":                   true,
	"message_text":         true,
	"prompt_text":          true,
	"privacy_notice_text":  true,
	"crash_stack":          true,
	"stack_trace":          true,
	"private_thread_title": true,
}

// secretKeySuffixes catch compound secret field names unless explicitly listed in safeKeys.
var secretKeySuffixes = []string{
	"_secret",
	"_password",
	"_passwd",
	"_passphrase",
	"_token",
	"_api_key",
	"_private_key",
	"_deploy_key",
	"_signing_key",
	"_credential",
	"_credentials",
}

// hashedArgKeys have their values replaced with a SHA-256 digest per C11 ("tool argument values
// (hashed instead)").
var hashedArgKeys = map[string]bool{
	"tool_args":      true,
	"tool_arguments": true,
}

// secretValuePatterns catch credential values embedded anywhere in string fields as defense in depth.
var secretValuePatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
	regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]{20,}`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{16,}\b`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}\b`),
	regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/-]{16,}=*`),
}

// RedactDetails returns a deep-redacted copy of details suitable for audit storage.
// Nil input returns an empty non-nil map so details always canonicalizes to `{}`.
func RedactDetails(details map[string]any) map[string]any {
	out := make(map[string]any, len(details))
	for k, v := range details {
		out[k] = redactEntry(k, v)
	}
	return out
}

func redactEntry(key string, v any) any {
	norm := strings.ToLower(strings.TrimSpace(key))
	if hashedArgKeys[norm] {
		return HashValue(v)
	}
	if isSecretKey(norm) {
		return RedactedPlaceholder
	}
	return redactValue(v)
}

func redactValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if looksLikeSecret(x) {
			return RedactedPlaceholder
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = redactEntry(k, val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = redactValue(elem)
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = redactValue(elem)
		}
		return out
	default:
		return v
	}
}

func isSecretKey(norm string) bool {
	if safeKeys[norm] {
		return false
	}
	if secretExactKeys[norm] {
		return true
	}
	for _, suf := range secretKeySuffixes {
		if strings.HasSuffix(norm, suf) {
			return true
		}
	}
	return false
}

func looksLikeSecret(s string) bool {
	for _, pat := range secretValuePatterns {
		if pat.MatchString(s) {
			return true
		}
	}
	return false
}

// HashValue returns a deterministic "sha256:<hex>" digest of v's RFC 8785 canonical JSON.
// Used for tool argument hashing per Master Plan C11.
func HashValue(v any) string {
	canon, err := CanonicalJSON(v)
	if err != nil {
		// Fall back to empty digest rather than leaking raw data.
		sum := sha256.Sum256(nil)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Domain returns the action prefix before the first '.' (used for guildhall_audit_records_total{domain}).
func Domain(action string) string {
	if d, _, ok := strings.Cut(action, "."); ok && d != "" {
		return d
	}
	if action != "" {
		return action
	}
	return "unknown"
}

// IsSecurityAction reports whether an audit action belongs to C11's security class (whose details
// only super_admins may see in P20 and ExportAudit).
func IsSecurityAction(action string, details map[string]any) bool {
	switch action {
	case "auth.refresh_reuse",
		"auth.device_revoked",
		"policy.denied",
		"token.github_minted",
		"signing.decrypt",
		"archive.remote_saved",
		"backup.target_saved",
		"hub.age_identity_rotated",
		"hub.identity_changed",
		"audit.verify_failed",
		"audit.exported":
		return true
	case "role.granted", "role.revoked":
		if role, _ := details["role"].(string); role == "admin" || role == "executive" || role == "super_admin" {
			return true
		}
		return false
	}
	if strings.HasPrefix(action, "two_person.") || strings.HasPrefix(action, "twoperson.") || strings.HasPrefix(action, "ownership.") {
		return true
	}
	return false
}
