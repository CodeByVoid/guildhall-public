package devinfo

import (
	"bytes"
	"encoding/asn1"
	"encoding/base64"
	"fmt"
	"path"
	"regexp"
	"strings"
)

var (
	// Matches PEM private keys, RSA/EC/DSA/OPENSSH keys, PGP private keys, and PEM certificates.
	// Deliberately does NOT match "-----BEGIN AGE ENCRYPTED FILE-----" (used inside SOPS age stanzas)
	// or "-----BEGIN PUBLIC KEY-----".
	rePEMSecret = regexp.MustCompile(`-----BEGIN\s+(?:[A-Z0-9 ]*PRIVATE KEY|RSA\s+PRIVATE\s+KEY|EC\s+PRIVATE\s+KEY|DSA\s+PRIVATE\s+KEY|OPENSSH\s+PRIVATE\s+KEY|PGP\s+PRIVATE\s+KEY\s+BLOCK|CERTIFICATE)-----`)

	// Matches plaintext age secret keys (real keys are AGE-SECRET-KEY-1 + 58 Bech32 chars;
	// 16+ alnum suffix catches both real keys and truncated/synthetic fixtures).
	reAgeSecretKey = regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Za-z]{16,}`)

	jksMagic   = []byte{0xFE, 0xED, 0xFE, 0xED}
	jceksMagic = []byte{0xCE, 0xCE, 0xCE, 0xCE}

	// DER-encoded OID 1.2.840.113549.1.7.1 (pkcs7-data) used in PKCS#12 PFX authSafe.
	oidPKCS7DataDER = []byte{0x06, 0x09, 0x2A, 0x86, 0x48, 0x86, 0xF7, 0x0D, 0x01, 0x07, 0x01}
	// DER-encoded OID prefix 1.2.840.113549.1.12.10.1 (pkcs12 bagTypes).
	oidPKCS12BagPrefixDER = []byte{0x06, 0x0B, 0x2A, 0x86, 0x48, 0x86, 0xF7, 0x0D, 0x01, 0x0C, 0x0A, 0x01}

	oidPKCS7Data          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidPKCS7EncryptedData = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 6}

	rawSecretExtensions = []string{
		".p8", ".p12", ".pfx", ".jks", ".keystore", ".age",
	}
)

type pkcs12ContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue `asn1:"tag:0,explicit,optional"`
}

type pkcs12PFX struct {
	Version  int
	AuthSafe pkcs12ContentInfo
	MacData  asn1.RawValue `asn1:"optional"`
}

// DetectPlaintextSecrets scans raw file bytes for plaintext private keys, JKS keystores,
// unencrypted PKCS#12 containers, plaintext age secret keys, and raw secret file extensions.
// Finding messages NEVER include secret values.
func DetectPlaintextSecrets(relPath string, data []byte) []Finding {
	var findings []Finding
	foundSpecific := false

	// 1. Plaintext age secret key (AGE-SECRET-KEY-1...).
	if reAgeSecretKey.Match(data) {
		findings = append(findings, Finding{
			Code:    CodePlaintextKey,
			Rule:    RulePlaintextAgeKey,
			Level:   LevelError,
			Path:    relPath,
			Message: "plaintext age secret key (AGE-SECRET-KEY-1...) detected; private age identities must never be committed",
		})
		foundSpecific = true
	}

	// 2. PEM private key or certificate header.
	if rePEMSecret.Match(data) {
		findings = append(findings, Finding{
			Code:    CodePlaintextKey,
			Rule:    RulePlaintextPEM,
			Level:   LevelError,
			Path:    relPath,
			Message: "plaintext PEM key/certificate header detected; secrets must be SOPS-encrypted",
		})
		foundSpecific = true
	}

	// 3. Java KeyStore magic (JKS 0xFEEDFEED or JCEKS 0xCECECECE).
	if len(data) >= 4 && (bytes.Equal(data[:4], jksMagic) || bytes.Equal(data[:4], jceksMagic)) {
		findings = append(findings, Finding{
			Code:    CodePlaintextKey,
			Rule:    RulePlaintextJKS,
			Level:   LevelError,
			Path:    relPath,
			Message: "unencrypted Java KeyStore (JKS magic 0xFEEDFEED/0xCECECECE) detected; keystores must be SOPS-encrypted",
		})
		foundSpecific = true
	}

	// 4. Unencrypted PKCS#12 / PFX (ASN.1 DER/BER).
	if isPKCS12Bytes(data) {
		findings = append(findings, Finding{
			Code:    CodePlaintextKey,
			Rule:    RulePlaintextPKCS12,
			Level:   LevelError,
			Path:    relPath,
			Message: "unencrypted PKCS#12 (.p12/.pfx) container detected; PKCS#12 files must be SOPS- or match-encrypted",
		})
		foundSpecific = true
	}

	// 5. Raw secret file extensions anywhere in the repository (when not already flagged above).
	if !foundSpecific && !IsSOPSFilename(relPath) {
		ext := strings.ToLower(path.Ext(relPath))
		for _, forbidden := range rawSecretExtensions {
			if ext == forbidden {
				findings = append(findings, Finding{
					Code:    CodePlaintextKey,
					Rule:    RulePlaintextKeyExt,
					Level:   LevelError,
					Path:    relPath,
					Message: fmt.Sprintf("unencrypted secret file extension %q is forbidden; encrypt with SOPS (.sops)", ext),
				})
				break
			}
		}
	}

	return findings
}

// isPKCS12Bytes detects DER or BER encoded PKCS#12 (PFX) containers.
func isPKCS12Bytes(data []byte) bool {
	if len(data) < 16 || data[0] != 0x30 {
		return false
	}

	// First try strict DER ASN.1 unmarshaling of PFX ::= SEQUENCE { version INTEGER(3), authSafe ContentInfo, ... }.
	var pfx pkcs12PFX
	if _, err := asn1.Unmarshal(data, &pfx); err == nil {
		if pfx.Version == 3 && (pfx.AuthSafe.ContentType.Equal(oidPKCS7Data) || pfx.AuthSafe.ContentType.Equal(oidPKCS7EncryptedData)) {
			return true
		}
	}

	// Fallback for BER indefinite-length (0x30 0x80) or partial/truncated DER containers
	// starting with ASN.1 SEQUENCE (0x30 0x80..0x84 or short length) and carrying PKCS#7/PKCS#12 OIDs.
	second := data[1]
	if second == 0x80 || second == 0x81 || second == 0x82 || second == 0x83 || second == 0x84 || second < 0x80 {
		if bytes.Contains(data, oidPKCS7DataDER) || bytes.Contains(data, oidPKCS12BagPrefixDER) {
			return true
		}
	}
	return false
}

// IsMatchEncrypted reports whether data is encrypted by fastlane match
// (OpenSSL "Salted__" raw binary or base64-encoded OpenSSL "Salted__", or match v2 header).
func IsMatchEncrypted(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	// Reject obvious plaintext PEM/XML/binary plist/PKCS#12/DER immediately.
	if rePEMSecret.Match(data) || isPKCS12Bytes(data) {
		return false
	}
	trimmed := bytes.TrimSpace(data)
	if bytes.HasPrefix(trimmed, []byte("<?xml")) || bytes.HasPrefix(trimmed, []byte("bplist")) {
		return false
	}

	// 1. Raw OpenSSL Salted__ header (8-byte magic + 8-byte salt + ciphertext).
	if len(data) >= 16 && bytes.HasPrefix(data, []byte("Salted__")) {
		return true
	}

	// 2. Match v2 prefix (if enabled).
	if bytes.HasPrefix(trimmed, []byte("match_encrypted_v2:")) {
		return true
	}

	// 3. Base64-encoded OpenSSL Salted__ (standard fastlane match git storage format).
	compact := stripWhitespace(trimmed)
	if len(compact) >= 16 {
		decoded, err := base64.StdEncoding.DecodeString(string(compact))
		if err == nil && len(decoded) >= 16 && bytes.HasPrefix(decoded, []byte("Salted__")) {
			return true
		}
		// Some encoders omit padding.
		decodedRaw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(string(compact), "="))
		if err == nil && len(decodedRaw) >= 16 && bytes.HasPrefix(decodedRaw, []byte("Salted__")) {
			return true
		}
	}

	return false
}

func stripWhitespace(in []byte) []byte {
	out := make([]byte, 0, len(in))
	for _, b := range in {
		if b != '\n' && b != '\r' && b != ' ' && b != '\t' {
			out = append(out, b)
		}
	}
	return out
}
