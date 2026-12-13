package buildrun

import (
	"bytes"
	"regexp"
)

var (
	rePEMPrivateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	reGitHubToken   = regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b|\bgithub_pat_[A-Za-z0-9_]{20,}\b`)
	reVendorAPIKey  = regexp.MustCompile(`\bsk-(?:ant|proj)-[A-Za-z0-9_-]{16,}\b`)
	reTurnToken     = regexp.MustCompile(`\bght1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b`)
)

// ScrubLogBytes redacts obvious secret patterns (PEM private keys, GitHub/vendor tokens, turn
// tokens) before build logs leave guild-buildd (Master Plan C13). Normal build output passes
// through untouched without allocation when no marker bytes are present.
func ScrubLogBytes(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	if !bytes.Contains(data, []byte("PRIVATE KEY")) &&
		!bytes.Contains(data, []byte("ghp_")) &&
		!bytes.Contains(data, []byte("gho_")) &&
		!bytes.Contains(data, []byte("ghu_")) &&
		!bytes.Contains(data, []byte("ghs_")) &&
		!bytes.Contains(data, []byte("ghr_")) &&
		!bytes.Contains(data, []byte("github_pat_")) &&
		!bytes.Contains(data, []byte("sk-ant-")) &&
		!bytes.Contains(data, []byte("sk-proj-")) &&
		!bytes.Contains(data, []byte("ght1.")) {
		return data
	}
	out := rePEMPrivateKey.ReplaceAll(data, []byte("[REDACTED:PRIVATE_KEY]"))
	out = reGitHubToken.ReplaceAll(out, []byte("[REDACTED:TOKEN]"))
	out = reVendorAPIKey.ReplaceAll(out, []byte("[REDACTED:API_KEY]"))
	out = reTurnToken.ReplaceAll(out, []byte("[REDACTED:TURN_TOKEN]"))
	return out
}
