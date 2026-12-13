package feishu

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	// RedactedMarker replaces credentials, tokens, internal hosts, and internal IPs (C25).
	RedactedMarker = "[redacted]"
	// SigningRedactedMarker replaces matches caught by the Layer-2 signing hash scrubber (§21.8).
	SigningRedactedMarker = "[redacted:signing]"

	// rkBase is a 64-bit odd multiplier for Rabin-Karp rolling hashes (wraparound mod 2^64).
	rkBase uint64 = 257
)

// SecretFingerprint identifies a secret form without retaining its plaintext bytes (Dev Plan §21.8).
// When HasRK64 is true, the scanner verifies the 64-bit Rabin-Karp rolling hash in O(1) before
// computing SHA-256 on the candidate window.
type SecretFingerprint struct {
	Length  int
	RK64    uint64
	HasRK64 bool
	SHA256  [32]byte
	Scope   string // optional job/session scope for cleanup via RemoveScope
}

// ComputeSecretFingerprint builds a SecretFingerprint from raw bytes without storing raw bytes.
func ComputeSecretFingerprint(raw []byte, scope string) SecretFingerprint {
	return SecretFingerprint{
		Length:  len(raw),
		RK64:    rabinKarp64(raw),
		HasRK64: true,
		SHA256:  sha256.Sum256(raw),
		Scope:   scope,
	}
}

func rabinKarp64(b []byte) uint64 {
	var h uint64
	for _, c := range b {
		h = h*rkBase + uint64(c)
	}
	return h
}

func rkPow(length int) uint64 {
	var p uint64 = 1
	for i := 1; i < length; i++ {
		p *= rkBase
	}
	return p
}

// Pattern rules matching Master Plan Part 14, C25, Dev Plan §21.8, and WP-110.
// Credential patterns are separated from internal host/IP patterns so WP-186 crash reports can
// check ContainsCredential while FilterText scrubs both credentials and internal network details.
var (
	// Credential & secret value patterns (Layer 3).
	rePEMBlock      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	rePEMHeader     = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	reAgeKey        = regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]{20,}`)
	reAPIKeySK      = regexp.MustCompile(`\bsk-(?:ant-|proj-)?[A-Za-z0-9_-]{12,}\b`)
	reGitHubToken   = regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{16,}\b`)
	reGitHubPAT     = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`)
	reSlackToken    = regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`)
	reFeishuCliID   = regexp.MustCompile(`\bcli_[A-Za-z0-9_]{8,}\b`)
	reFeishuTok     = regexp.MustCompile(`\b(?:t|u|ur)-(?:g[0-9A-Za-z]{16,}|[A-Za-z0-9]{24,})\b`)
	reGuildToken    = regexp.MustCompile(`\bghr?1\.[A-Za-z0-9_-]+\.[0-9]+\.[A-Za-z0-9_.-]+\b`)
	reAWSAccessKey  = regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)
	reAuthHeader    = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/-]{12,}=*`)
	reMatchPassword = regexp.MustCompile(`(MATCH_PASSWORD\s*=\s*)\S+`)
	reStoreKeyPass  = regexp.MustCompile(`(?i)\b((?:storePassword|keyPassword)\s*=\s*)\S+`)
	reKeytoolPass   = regexp.MustCompile(`(?i)(-(?:storepass|keypass)\s+)\S+`)
	reSigntoolPass  = regexp.MustCompile(`(?i)(signtool\b[^\r\n]*?\s/p\s+)\S+`)

	// Internal hostname & IP patterns.
	reTailscaleHost = regexp.MustCompile(`(?i)\b[a-z0-9](?:[a-z0-9-]*\.)+ts\.net(?::[0-9]{1,5})?\b`)
	reInternalHost  = regexp.MustCompile(`(?i)\b[a-z0-9](?:[a-z0-9-]*\.)+(?:local|internal|lan|home\.arpa)(?::[0-9]{1,5})?\b`)
	reLocalhost     = regexp.MustCompile(`(?i)\blocalhost(?::[0-9]{1,5})?\b`)
	reIPv6Loopback  = regexp.MustCompile(`\[::1\](?::[0-9]{1,5})?`)
	reIPv4Candidate = regexp.MustCompile(`[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}(?::[0-9]{1,5})?`)
)

type patternRule struct {
	re          *regexp.Regexp
	replacement string
	preserveGrp bool // true => use ReplaceAllString (preserves $1 prefix)
}

var credentialRules = []patternRule{
	{re: rePEMBlock, replacement: RedactedMarker},
	{re: rePEMHeader, replacement: RedactedMarker},
	{re: reAgeKey, replacement: RedactedMarker},
	{re: reAPIKeySK, replacement: RedactedMarker},
	{re: reGitHubToken, replacement: RedactedMarker},
	{re: reGitHubPAT, replacement: RedactedMarker},
	{re: reSlackToken, replacement: RedactedMarker},
	{re: reFeishuCliID, replacement: RedactedMarker},
	{re: reFeishuTok, replacement: RedactedMarker},
	{re: reGuildToken, replacement: RedactedMarker},
	{re: reAWSAccessKey, replacement: RedactedMarker},
	{re: reAuthHeader, replacement: "$1 " + RedactedMarker, preserveGrp: true},
	{re: reMatchPassword, replacement: "$1" + RedactedMarker, preserveGrp: true},
	{re: reStoreKeyPass, replacement: "$1" + RedactedMarker, preserveGrp: true},
	{re: reKeytoolPass, replacement: "$1" + RedactedMarker, preserveGrp: true},
	{re: reSigntoolPass, replacement: "$1" + RedactedMarker, preserveGrp: true},
}

var hostRules = []patternRule{
	{re: reTailscaleHost, replacement: RedactedMarker},
	{re: reInternalHost, replacement: RedactedMarker},
	{re: reLocalhost, replacement: RedactedMarker},
	{re: reIPv6Loopback, replacement: RedactedMarker},
}

// defaultFilter is the package-level stateless pattern filter behind FilterText and ContainsCredential.
var defaultFilter = NewOutputFilter(nil)

// FilterText masks API keys, Bearer/Basic tokens, PEM private keys, age secret keys, signing CLI
// passwords, internal hostnames (localhost, *.ts.net, *.local, *.internal), and internal/Tailscale
// IP addresses (127.0.0.0/8, RFC 1918, 100.64.0.0/10, 169.254.0.0/16, ::1).
//
// Exported so WP-186 crash reports and other packages reuse the exact same output filter patterns.
func FilterText(s string) string {
	return defaultFilter.FilterText(s)
}

// ContainsCredential reports whether s matches any token, API key, PEM private key, age identity,
// or signing credential pattern (used by WP-186 diagnostics crash report intake).
func ContainsCredential(s string) bool {
	for _, r := range credentialRules {
		if r.re.MatchString(s) {
			return true
		}
	}
	return false
}

// OutputFilter scrubs outbound Feishu payloads before every send (Master Plan C25, Dev Plan §21.8).
// It combines Layer-2 registered signing-secret fingerprints (Rabin-Karp + SHA-256, never storing
// plaintext secrets) with Layer-3 credential and internal-network pattern rules.
type OutputFilter struct {
	mu      sync.RWMutex
	byLen   map[int]*lengthBucket
	lengths []int // sorted descending so longer secrets match before shorter substrings
	metrics Metrics
}

type lengthBucket struct {
	length   int
	pow      uint64
	rkIndex  map[uint64]map[[32]byte]string // rk64 -> sha256 -> scope
	hashOnly map[[32]byte]string            // registered without rk64: sha256 -> scope
}

// NewOutputFilter creates an OutputFilter. Passing nil metrics disables metric counting.
func NewOutputFilter(met Metrics) *OutputFilter {
	if met == nil {
		met = nopMetrics{}
	}
	return &OutputFilter{
		byLen:   make(map[int]*lengthBucket),
		metrics: met,
	}
}

// AddSecretFingerprint registers a Layer-2 signer secret fingerprint (length, optional rk64, SHA-256).
// Plaintext secret bytes are never stored in OutputFilter.
func (f *OutputFilter) AddSecretFingerprint(fp SecretFingerprint) error {
	if f == nil {
		return nil
	}
	if fp.Length <= 0 {
		return errInvalidArg("secret fingerprint length must be positive")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.ensureBucketLocked(fp.Length)
	if fp.HasRK64 {
		if b.rkIndex == nil {
			b.rkIndex = make(map[uint64]map[[32]byte]string)
		}
		set := b.rkIndex[fp.RK64]
		if set == nil {
			set = make(map[[32]byte]string)
			b.rkIndex[fp.RK64] = set
		}
		set[fp.SHA256] = fp.Scope
	} else {
		if b.hashOnly == nil {
			b.hashOnly = make(map[[32]byte]string)
		}
		b.hashOnly[fp.SHA256] = fp.Scope
	}
	return nil
}

// AddSecretHash registers a signer secret by its byte length and raw SHA-256 digest without needing
// plaintext bytes or a precomputed rolling hash.
func (f *OutputFilter) AddSecretHash(length int, sha256Digest [32]byte) error {
	return f.AddSecretFingerprint(SecretFingerprint{
		Length:  length,
		SHA256:  sha256Digest,
		HasRK64: false,
	})
}

// AddSecretHashHex registers a signer secret by its byte length and hex-encoded SHA-256 digest.
func (f *OutputFilter) AddSecretHashHex(length int, sha256Hex string) error {
	raw, err := hex.DecodeString(strings.TrimSpace(sha256Hex))
	if err != nil || len(raw) != sha256.Size {
		return errInvalidArg("secret hash must be 64-char hex SHA-256")
	}
	var sum [32]byte
	copy(sum[:], raw)
	return f.AddSecretHash(length, sum)
}

// AddSecretValue derives fingerprints for val and its common encoded forms (raw, base64 std/rawURL,
// hex lower/upper, URL-escaped per Dev Plan §21.8) and immediately discards the plaintext string.
// Values shorter than 4 bytes are ignored to prevent false positives.
func (f *OutputFilter) AddSecretValue(scope, val string) {
	if f == nil || len(val) < 4 {
		return
	}
	raw := []byte(val)
	forms := [][]byte{
		raw,
		[]byte(base64.StdEncoding.EncodeToString(raw)),
		[]byte(base64.RawURLEncoding.EncodeToString(raw)),
		[]byte(hex.EncodeToString(raw)),
		[]byte(strings.ToUpper(hex.EncodeToString(raw))),
	}
	if esc := url.QueryEscape(val); esc != val {
		forms = append(forms, []byte(esc))
	}
	// Also fingerprint individual lines of multi-line values (e.g. PEM bodies, §21.8).
	if strings.Contains(val, "\n") {
		for _, line := range strings.Split(val, "\n") {
			line = strings.TrimSpace(line)
			if len(line) >= 8 {
				forms = append(forms, []byte(line))
			}
		}
	}
	for _, form := range forms {
		if len(form) >= 4 {
			_ = f.AddSecretFingerprint(ComputeSecretFingerprint(form, scope))
		}
	}
}

// RemoveScope drops all Layer-2 fingerprints registered under scope (called when a signing job ends).
func (f *OutputFilter) RemoveScope(scope string) {
	if f == nil || scope == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	changed := false
	for length, b := range f.byLen {
		for rk, set := range b.rkIndex {
			for sum, sc := range set {
				if sc == scope {
					delete(set, sum)
				}
			}
			if len(set) == 0 {
				delete(b.rkIndex, rk)
			}
		}
		for sum, sc := range b.hashOnly {
			if sc == scope {
				delete(b.hashOnly, sum)
			}
		}
		if len(b.rkIndex) == 0 && len(b.hashOnly) == 0 {
			delete(f.byLen, length)
			changed = true
		}
	}
	if changed {
		f.rebuildLengthsLocked()
	}
}

func (f *OutputFilter) ensureBucketLocked(length int) *lengthBucket {
	if b, ok := f.byLen[length]; ok {
		return b
	}
	b := &lengthBucket{
		length: length,
		pow:    rkPow(length),
	}
	f.byLen[length] = b
	f.rebuildLengthsLocked()
	return b
}

func (f *OutputFilter) rebuildLengthsLocked() {
	lens := make([]int, 0, len(f.byLen))
	for l := range f.byLen {
		lens = append(lens, l)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(lens)))
	f.lengths = lens
}

// FilterText scrubs s through Layer-2 registered secret hashes first, then Layer-3 credential,
// internal hostname, and internal/Tailscale IP rules. Never logs original secret material.
func (f *OutputFilter) FilterText(s string) string {
	out, _ := f.FilterTextReport(s)
	return out
}

// FilterTextReport behaves like FilterText and also reports whether any redaction occurred.
func (f *OutputFilter) FilterTextReport(s string) (string, bool) {
	if s == "" {
		return s, false
	}
	redacted := false

	// Layer 2: registered signer secret fingerprints (hash scrubber).
	if f != nil {
		var hit bool
		s, hit = f.scrubFingerprints(s)
		if hit {
			redacted = true
			f.metrics.IncRedaction("signing_hash")
		}
	}

	// Layer 3a: credential and token pattern rules.
	for _, r := range credentialRules {
		var next string
		if r.preserveGrp {
			next = r.re.ReplaceAllString(s, r.replacement)
		} else {
			next = r.re.ReplaceAllLiteralString(s, r.replacement)
		}
		if next != s {
			s = next
			redacted = true
			if f != nil {
				f.metrics.IncRedaction("credential_pattern")
			}
		}
	}

	// Layer 3b: internal hostnames (localhost, *.ts.net, *.local, *.internal).
	for _, r := range hostRules {
		next := r.re.ReplaceAllLiteralString(s, r.replacement)
		if next != s {
			s = next
			redacted = true
			if f != nil {
				f.metrics.IncRedaction("internal_host")
			}
		}
	}

	// Layer 3c: private, loopback, link-local, and Tailscale CGNAT IPv4 addresses.
	if next, hit := maskInternalIPv4(s); hit {
		s = next
		redacted = true
		if f != nil {
			f.metrics.IncRedaction("internal_ip")
		}
	}

	// Layer 3d: standalone ::1 IPv6 loopback (when not part of a longer hex/colon sequence).
	if next, hit := maskStandaloneIPv6Loopback(s); hit {
		s = next
		redacted = true
		if f != nil {
			f.metrics.IncRedaction("internal_ip")
		}
	}

	return s, redacted
}

func (f *OutputFilter) scrubFingerprints(s string) (string, bool) {
	f.mu.RLock()
	if len(f.lengths) == 0 {
		f.mu.RUnlock()
		return s, false
	}
	// Snapshot buckets so we never hold the lock while scanning.
	type bucketSnap struct {
		length   int
		pow      uint64
		rkIndex  map[uint64]map[[32]byte]struct{}
		hashOnly map[[32]byte]struct{}
	}
	snaps := make([]bucketSnap, 0, len(f.lengths))
	for _, l := range f.lengths {
		if l > len(s) {
			continue
		}
		b := f.byLen[l]
		snap := bucketSnap{length: b.length, pow: b.pow}
		if len(b.rkIndex) > 0 {
			snap.rkIndex = make(map[uint64]map[[32]byte]struct{}, len(b.rkIndex))
			for rk, set := range b.rkIndex {
				cp := make(map[[32]byte]struct{}, len(set))
				for sum := range set {
					cp[sum] = struct{}{}
				}
				snap.rkIndex[rk] = cp
			}
		}
		if len(b.hashOnly) > 0 {
			snap.hashOnly = make(map[[32]byte]struct{}, len(b.hashOnly))
			for sum := range b.hashOnly {
				snap.hashOnly[sum] = struct{}{}
			}
		}
		snaps = append(snaps, snap)
	}
	f.mu.RUnlock()

	if len(snaps) == 0 {
		return s, false
	}

	changed := false
	cur := s
	for _, snap := range snaps {
		L := snap.length
		if len(cur) < L {
			continue
		}
		data := []byte(cur)
		var out strings.Builder
		lastCopy := 0
		var h uint64
		hasRK := len(snap.rkIndex) > 0
		hasHashOnly := len(snap.hashOnly) > 0

		if hasRK {
			h = rabinKarp64(data[:L])
		}
		for i := 0; i <= len(data)-L; {
			matched := false
			if hasRK {
				if sums, ok := snap.rkIndex[h]; ok {
					digest := sha256.Sum256(data[i : i+L])
					if _, exact := sums[digest]; exact {
						matched = true
					}
				}
			}
			if !matched && hasHashOnly {
				digest := sha256.Sum256(data[i : i+L])
				if _, exact := snap.hashOnly[digest]; exact {
					matched = true
				}
			}
			if matched {
				out.Write(data[lastCopy:i])
				out.WriteString(SigningRedactedMarker)
				i += L
				lastCopy = i
				changed = true
				if hasRK && i <= len(data)-L {
					h = rabinKarp64(data[i : i+L])
				}
				continue
			}
			if hasRK && i < len(data)-L {
				h = (h-uint64(data[i])*snap.pow)*rkBase + uint64(data[i+L])
			}
			i++
		}
		if lastCopy > 0 {
			out.Write(data[lastCopy:])
			cur = out.String()
		}
	}
	return cur, changed
}

// FilterMap recursively scrubs every string value inside m, returning a sanitized deep copy.
func (f *OutputFilter) FilterMap(m map[string]any) (map[string]any, bool) {
	if m == nil {
		return nil, false
	}
	v, hit := f.filterAny(m)
	out, _ := v.(map[string]any)
	return out, hit
}

// FilterJSON parses raw JSON, recursively scrubs every string value, and re-encodes valid JSON.
// If raw is not valid JSON, it falls back to FilterText on the raw string.
func (f *OutputFilter) FilterJSON(raw []byte) ([]byte, bool, error) {
	if len(raw) == 0 {
		return raw, false, nil
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		filtered, hit := f.FilterTextReport(string(raw))
		return []byte(filtered), hit, nil
	}
	clean, hit := f.filterAny(parsed)
	encoded, err := json.Marshal(clean)
	if err != nil {
		return nil, hit, fmt.Errorf("feishu: marshal filtered json: %w", err)
	}
	return encoded, hit, nil
}

func (f *OutputFilter) filterAny(v any) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case string:
		return f.FilterTextReport(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		anyHit := false
		for k, val := range x {
			cv, hit := f.filterAny(val)
			if hit {
				anyHit = true
			}
			out[k] = cv
		}
		return out, anyHit
	case []any:
		out := make([]any, len(x))
		anyHit := false
		for i, elem := range x {
			ce, hit := f.filterAny(elem)
			if hit {
				anyHit = true
			}
			out[i] = ce
		}
		return out, anyHit
	case []string:
		out := make([]string, len(x))
		anyHit := false
		for i, elem := range x {
			ce, hit := f.FilterTextReport(elem)
			if hit {
				anyHit = true
			}
			out[i] = ce
		}
		return out, anyHit
	default:
		return v, false
	}
}

func maskInternalIPv4(s string) (string, bool) {
	locs := reIPv4Candidate.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s, false
	}
	var out strings.Builder
	last := 0
	hit := false
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		// Ensure the candidate is not part of a longer numeric/dotted token like 1.10.0.0.1 or v10.0.0.1.
		if start > 0 && isIPv4BoundaryBlocked(s[start-1]) {
			continue
		}
		if end < len(s) && isIPv4TrailingBlocked(s[end]) {
			continue
		}
		token := s[start:end]
		ipStr := token
		if colon := strings.IndexByte(token, ':'); colon >= 0 {
			ipStr = token[:colon]
		}
		ip := net.ParseIP(ipStr)
		if ip == nil {
			continue
		}
		ip4 := ip.To4()
		if ip4 == nil || !isInternalIPv4(ip4) {
			continue
		}
		out.WriteString(s[last:start])
		out.WriteString(RedactedMarker)
		last = end
		hit = true
	}
	if !hit {
		return s, false
	}
	out.WriteString(s[last:])
	return out.String(), true
}

func isIPv4BoundaryBlocked(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '.' || c == '_'
}

func isIPv4TrailingBlocked(c byte) bool {
	return (c >= '0' && c <= '9') || c == '.'
}

// isInternalIPv4 matches loopback (127/8), RFC 1918 (10/8, 172.16/12, 192.168/16),
// Tailscale CGNAT (100.64/10), link-local (169.254/16), and unspecified (0.0.0.0).
func isInternalIPv4(ip net.IP) bool {
	if len(ip) != 4 {
		return false
	}
	switch {
	case ip[0] == 127:
		return true
	case ip[0] == 10:
		return true
	case ip[0] == 172 && ip[1] >= 16 && ip[1] <= 31:
		return true
	case ip[0] == 192 && ip[1] == 168:
		return true
	case ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127:
		return true
	case ip[0] == 169 && ip[1] == 254:
		return true
	case ip[0] == 0 && ip[1] == 0 && ip[2] == 0 && ip[3] == 0:
		return true
	default:
		return false
	}
}

func maskStandaloneIPv6Loopback(s string) (string, bool) {
	if !strings.Contains(s, "::1") {
		return s, false
	}
	var out strings.Builder
	last := 0
	hit := false
	for i := 0; i <= len(s)-3; {
		if s[i:i+3] == "::1" {
			beforeOK := i == 0 || !isHexOrColon(s[i-1])
			afterOK := i+3 == len(s) || !isHexOrColon(s[i+3])
			if beforeOK && afterOK {
				out.WriteString(s[last:i])
				out.WriteString(RedactedMarker)
				i += 3
				last = i
				hit = true
				continue
			}
		}
		i++
	}
	if !hit {
		return s, false
	}
	out.WriteString(s[last:])
	return out.String(), true
}

func isHexOrColon(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == ':'
}
