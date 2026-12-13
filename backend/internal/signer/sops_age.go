package signer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	sopsDataKeySize   = 32
	sopsIVSize        = 32 // SOPS v3 AES-256-GCM uses 32-byte IVs; decrypt accepts any valid GCM IV >= 12 bytes
	sopsVersionString = "3.9.4"
	agePEMBlockType   = "AGE ENCRYPTED FILE"
)

// Decryptor decrypts a single SOPS/age secret file strictly in memory.
type Decryptor interface {
	Decrypt(ctx context.Context, relPath string, ciphertext []byte, identity secrets.Secret) (*DecryptedSecret, error)
}

// SOPSAGECodec implements genuine in-memory SOPS v3 + age-encryption.org/v1 encryption
// and decryption in pure Go (zero external binaries, zero regular-disk temp files).
//
// Wire format compatibility:
//   - sops.age[].enc: ASCII-armored ("AGE ENCRYPTED FILE") age v1 X25519 ciphertext
//     wrapping the 32-byte SOPS AES-256 data key (using internal/backup's pure-Go age v1).
//   - Leaf values: ENC[AES256_GCM,data:<b64>,iv:<b64>,tag:<b64>,type:<str|int|float|bool|bytes>]
//     authenticated with AES-256-GCM and AAD equal to the SOPS key path prefix ("k1:k2:").
//   - sops.mac: SHA-512 over concatenated decrypted leaf values (sorted), encrypted with
//     AES-256-GCM and AAD equal to sops.lastmodified.
//   - Encrypted files produced by Encrypt* pass devinfo.ParseSOPSFile with zero findings.
type SOPSAGECodec struct {
	age *backup.AgeEncrypter
	now func() time.Time
}

// NewSOPSAGECodec constructs a pure-Go SOPS/age codec.
func NewSOPSAGECodec() *SOPSAGECodec {
	return &SOPSAGECodec{
		age: backup.NewAgeEncrypter(),
		now: time.Now,
	}
}

// GenerateAgeKeyPair generates a fresh ephemeral X25519 age keypair compatible with age v1 and SOPS.
func GenerateAgeKeyPair() (backup.AgeKeyPair, error) {
	return backup.GenerateAgeIdentity()
}

// EncryptBinary encrypts arbitrary binary bytes (e.g. .p8, .jks, .pfx) into a SOPS JSON
// envelope (`{"data":"ENC[AES256_GCM,...]","sops":{...}}`) addressed to recipients.
func (c *SOPSAGECodec) EncryptBinary(ctx context.Context, plaintext []byte, recipients []string) ([]byte, error) {
	dataKey, ageEntries, err := c.wrapFreshDataKey(ctx, recipients)
	if err != nil {
		return nil, err
	}
	defer secrets.ZeroBytes(dataKey)

	encData, err := encryptSOPSScalar(dataKey, plaintext, "data:", "bytes")
	if err != nil {
		return nil, err
	}

	lastMod := c.now().UTC().Format(time.RFC3339)
	h := sha512.New()
	_, _ = h.Write(plaintext)
	macHex := strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
	encMAC, err := encryptSOPSScalar(dataKey, []byte(macHex), lastMod, "str")
	if err != nil {
		return nil, err
	}

	doc := map[string]any{
		"data": encData,
		"sops": map[string]any{
			"age":          ageEntries,
			"lastmodified": lastMod,
			"mac":          encMAC,
			"version":      sopsVersionString,
		},
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("signer: encode sops binary envelope: %w", err)
	}
	return append(out, '\n'), nil
}

// EncryptStructuredYAML encrypts a structured YAML/map secret into a SOPS `.sops.yaml` document.
func (c *SOPSAGECodec) EncryptStructuredYAML(ctx context.Context, fields map[string]any, recipients []string) ([]byte, error) {
	doc, err := c.encryptStructuredMap(ctx, fields, recipients)
	if err != nil {
		return nil, err
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("signer: encode sops yaml: %w", err)
	}
	return out, nil
}

// EncryptStructuredJSON encrypts a structured JSON/map secret into a SOPS `.sops.json` document.
func (c *SOPSAGECodec) EncryptStructuredJSON(ctx context.Context, fields map[string]any, recipients []string) ([]byte, error) {
	doc, err := c.encryptStructuredMap(ctx, fields, recipients)
	if err != nil {
		return nil, err
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("signer: encode sops json: %w", err)
	}
	return append(out, '\n'), nil
}

func (c *SOPSAGECodec) encryptStructuredMap(ctx context.Context, fields map[string]any, recipients []string) (map[string]any, error) {
	if len(fields) == 0 {
		return nil, wrapWireError(ErrInvalidArgument, "cannot encrypt empty secret document", nil)
	}
	dataKey, ageEntries, err := c.wrapFreshDataKey(ctx, recipients)
	if err != nil {
		return nil, err
	}
	defer secrets.ZeroBytes(dataKey)

	macHash := sha512.New()
	encMap, err := encryptMapTree(dataKey, fields, "", macHash)
	if err != nil {
		return nil, err
	}

	lastMod := c.now().UTC().Format(time.RFC3339)
	macHex := strings.ToUpper(hex.EncodeToString(macHash.Sum(nil)))
	encMAC, err := encryptSOPSScalar(dataKey, []byte(macHex), lastMod, "str")
	if err != nil {
		return nil, err
	}

	encMap["sops"] = map[string]any{
		"age":          ageEntries,
		"lastmodified": lastMod,
		"mac":          encMAC,
		"version":      sopsVersionString,
	}
	return encMap, nil
}

// Decrypt decrypts a SOPS/age encrypted file (`.sops`, `.sops.yaml`, `.sops.yml`, `.sops.json`)
// completely in memory and returns both the decrypted file bytes and all individual secret leaf
// values for exact log redaction.
func (c *SOPSAGECodec) Decrypt(ctx context.Context, relPath string, ciphertext []byte, identity secrets.Secret) (*DecryptedSecret, error) {
	if identity.IsEmpty() {
		return nil, wrapWireError(ErrSignerKeyUnavailable, "age identity is empty", nil)
	}
	low := strings.ToLower(relPath)

	var doc map[string]any
	var format string
	switch {
	case strings.HasSuffix(low, ".sops.json"):
		if err := json.Unmarshal(ciphertext, &doc); err != nil {
			return nil, fmt.Errorf("signer: parse sops json %s: %w", relPath, err)
		}
		format = "json"
	case strings.HasSuffix(low, ".sops.yaml"), strings.HasSuffix(low, ".sops.yml"):
		if err := yaml.Unmarshal(ciphertext, &doc); err != nil {
			return nil, fmt.Errorf("signer: parse sops yaml %s: %w", relPath, err)
		}
		format = "yaml"
	case strings.HasSuffix(low, ".sops"):
		if err := json.Unmarshal(ciphertext, &doc); err != nil {
			if yErr := yaml.Unmarshal(ciphertext, &doc); yErr != nil {
				return nil, fmt.Errorf("signer: parse binary sops envelope %s: %w", relPath, err)
			}
		}
		format = "binary"
	default:
		return nil, wrapWireError(ErrDevinfoPathNotAllowed, fmt.Sprintf("unsupported encrypted file suffix for %s", relPath), nil)
	}

	rawSOPS, ok := doc["sops"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("signer: %s is missing sops metadata block", relPath)
	}

	dataKey, err := c.unwrapSOPSDataKey(ctx, rawSOPS, identity)
	if err != nil {
		return nil, fmt.Errorf("signer: unwrap sops data key for %s: %w", relPath, err)
	}
	defer secrets.ZeroBytes(dataKey)

	lastMod, _ := rawSOPS["lastmodified"].(string)
	macField, _ := rawSOPS["mac"].(string)

	if format == "binary" {
		encData, ok := doc["data"].(string)
		if !ok {
			return nil, fmt.Errorf("signer: binary sops file %s missing string data field", relPath)
		}
		plainBytes, _, err := decryptSOPSScalar(dataKey, encData, "data:")
		if err != nil {
			return nil, fmt.Errorf("signer: decrypt binary payload %s: %w", relPath, err)
		}
		if macField != "" {
			h := sha512.New()
			_, _ = h.Write(plainBytes)
			expectedHex := strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
			if err := verifySOPSMAC(dataKey, macField, lastMod, expectedHex); err != nil {
				secrets.ZeroBytes(plainBytes)
				return nil, fmt.Errorf("signer: verify sops mac for %s: %w", relPath, err)
			}
		}
		valCopy := make([]byte, len(plainBytes))
		copy(valCopy, plainBytes)
		return &DecryptedSecret{
			Path:      relPath,
			Plaintext: plainBytes,
			Values:    [][]byte{valCopy},
		}, nil
	}

	// Structured YAML / JSON file.
	payloadOnly := make(map[string]any, len(doc))
	for k, v := range doc {
		if k == "sops" {
			continue
		}
		payloadOnly[k] = v
	}

	macHash := sha512.New()
	var leafValues [][]byte
	decryptedMap, err := decryptMapTree(dataKey, payloadOnly, "", macHash, &leafValues)
	if err != nil {
		zeroSlices(leafValues)
		return nil, fmt.Errorf("signer: decrypt structured %s: %w", relPath, err)
	}

	if macField != "" {
		expectedHex := strings.ToUpper(hex.EncodeToString(macHash.Sum(nil)))
		if err := verifySOPSMAC(dataKey, macField, lastMod, expectedHex); err != nil {
			zeroSlices(leafValues)
			return nil, fmt.Errorf("signer: verify sops mac for %s: %w", relPath, err)
		}
	}

	var serialized []byte
	if format == "json" {
		serialized, err = json.MarshalIndent(decryptedMap, "", "  ")
		if err == nil {
			serialized = append(serialized, '\n')
		}
	} else {
		serialized, err = yaml.Marshal(decryptedMap)
	}
	if err != nil {
		zeroSlices(leafValues)
		return nil, fmt.Errorf("signer: encode decrypted %s: %w", relPath, err)
	}

	return &DecryptedSecret{
		Path:      relPath,
		Plaintext: serialized,
		Values:    leafValues,
	}, nil
}

func (c *SOPSAGECodec) wrapFreshDataKey(ctx context.Context, recipients []string) ([]byte, []map[string]string, error) {
	if len(recipients) == 0 {
		return nil, nil, wrapWireError(ErrInvalidArgument, "at least one age recipient is required", nil)
	}
	dataKey := make([]byte, sopsDataKeySize)
	if _, err := rand.Read(dataKey); err != nil {
		return nil, nil, fmt.Errorf("signer: generate sops data key: %w", err)
	}

	entries := make([]map[string]string, 0, len(recipients))
	for _, rec := range recipients {
		rec = strings.TrimSpace(rec)
		if rec == "" {
			continue
		}
		var rawAge bytes.Buffer
		if err := c.age.Encrypt(ctx, &rawAge, bytes.NewReader(dataKey), []string{rec}); err != nil {
			secrets.ZeroBytes(dataKey)
			return nil, nil, fmt.Errorf("signer: age encrypt data key for recipient: %w", err)
		}
		armored := pem.EncodeToMemory(&pem.Block{
			Type:  agePEMBlockType,
			Bytes: rawAge.Bytes(),
		})
		entries = append(entries, map[string]string{
			"recipient": rec,
			"enc":       string(armored),
		})
	}
	if len(entries) == 0 {
		secrets.ZeroBytes(dataKey)
		return nil, nil, wrapWireError(ErrInvalidArgument, "no valid age recipients supplied", nil)
	}
	return dataKey, entries, nil
}

func (c *SOPSAGECodec) unwrapSOPSDataKey(ctx context.Context, rawSOPS map[string]any, identity secrets.Secret) ([]byte, error) {
	rawAgeList, ok := rawSOPS["age"].([]any)
	if !ok || len(rawAgeList) == 0 {
		return nil, errors.New("sops metadata has no age recipients")
	}

	var lastErr error
	for _, entry := range rawAgeList {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		encStr, _ := m["enc"].(string)
		encStr = strings.TrimSpace(encStr)
		if encStr == "" {
			continue
		}
		ageBytes := decodeAgeArmorOrRaw(encStr)
		var out bytes.Buffer
		if err := c.age.Decrypt(ctx, &out, bytes.NewReader(ageBytes), []secrets.Secret{identity}); err != nil {
			lastErr = err
			continue
		}
		dk := out.Bytes()
		if len(dk) != sopsDataKeySize {
			secrets.ZeroBytes(dk)
			lastErr = fmt.Errorf("unexpected unwrapped data key size %d", len(dk))
			continue
		}
		res := make([]byte, sopsDataKeySize)
		copy(res, dk)
		secrets.ZeroBytes(dk)
		return res, nil
	}
	if lastErr != nil {
		return nil, fmt.Errorf("no matching age recipient for hub identity (%w)", lastErr)
	}
	return nil, errors.New("no age stanza could be decrypted")
}

func decodeAgeArmorOrRaw(s string) []byte {
	block, _ := pem.Decode([]byte(s))
	if block != nil && len(block.Bytes) > 0 {
		return block.Bytes
	}
	return []byte(s)
}

func encryptMapTree(dataKey []byte, m map[string]any, aadPrefix string, macHash interface{ Write([]byte) (int, error) }) (map[string]any, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(map[string]any, len(m))
	for _, k := range keys {
		childAAD := aadPrefix + k + ":"
		v, err := encryptNode(dataKey, m[k], childAAD, macHash)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func encryptNode(dataKey []byte, val any, aad string, macHash interface{ Write([]byte) (int, error) }) (any, error) {
	switch x := val.(type) {
	case nil:
		return nil, nil
	case map[string]any:
		return encryptMapTree(dataKey, x, aad, macHash)
	case []any:
		res := make([]any, len(x))
		for i, elem := range x {
			encElem, err := encryptNode(dataKey, elem, aad, macHash)
			if err != nil {
				return nil, err
			}
			res[i] = encElem
		}
		return res, nil
	case string:
		_, _ = macHash.Write([]byte(x))
		return encryptSOPSScalar(dataKey, []byte(x), aad, "str")
	case int:
		s := strconv.Itoa(x)
		_, _ = macHash.Write([]byte(s))
		return encryptSOPSScalar(dataKey, []byte(s), aad, "int")
	case int64:
		s := strconv.FormatInt(x, 10)
		_, _ = macHash.Write([]byte(s))
		return encryptSOPSScalar(dataKey, []byte(s), aad, "int")
	case float64:
		s := strconv.FormatFloat(x, 'g', -1, 64)
		_, _ = macHash.Write([]byte(s))
		return encryptSOPSScalar(dataKey, []byte(s), aad, "float")
	case bool:
		s := strconv.FormatBool(x)
		_, _ = macHash.Write([]byte(s))
		return encryptSOPSScalar(dataKey, []byte(s), aad, "bool")
	default:
		s := fmt.Sprint(x)
		_, _ = macHash.Write([]byte(s))
		return encryptSOPSScalar(dataKey, []byte(s), aad, "str")
	}
}

func decryptMapTree(dataKey []byte, m map[string]any, aadPrefix string, macHash interface{ Write([]byte) (int, error) }, leafValues *[][]byte) (map[string]any, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(map[string]any, len(m))
	for _, k := range keys {
		childAAD := aadPrefix + k + ":"
		v, err := decryptNode(dataKey, m[k], childAAD, macHash, leafValues)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func decryptNode(dataKey []byte, val any, aad string, macHash interface{ Write([]byte) (int, error) }, leafValues *[][]byte) (any, error) {
	switch x := val.(type) {
	case nil:
		return nil, nil
	case map[string]any:
		return decryptMapTree(dataKey, x, aad, macHash, leafValues)
	case []any:
		res := make([]any, len(x))
		for i, elem := range x {
			decElem, err := decryptNode(dataKey, elem, aad, macHash, leafValues)
			if err != nil {
				return nil, err
			}
			res[i] = decElem
		}
		return res, nil
	case string:
		if !strings.HasPrefix(x, "ENC[AES256_GCM,") {
			_, _ = macHash.Write([]byte(x))
			return x, nil
		}
		plain, typ, err := decryptSOPSScalar(dataKey, x, aad)
		if err != nil {
			return nil, err
		}
		_, _ = macHash.Write(plain)
		valCopy := make([]byte, len(plain))
		copy(valCopy, plain)
		*leafValues = append(*leafValues, valCopy)
		defer secrets.ZeroBytes(plain)

		switch typ {
		case "int":
			if iv, perr := strconv.ParseInt(string(plain), 10, 64); perr == nil {
				return iv, nil
			}
		case "float":
			if fv, perr := strconv.ParseFloat(string(plain), 64); perr == nil {
				return fv, nil
			}
		case "bool":
			if bv, perr := strconv.ParseBool(string(plain)); perr == nil {
				return bv, nil
			}
		}
		return string(plain), nil
	default:
		s := fmt.Sprint(x)
		_, _ = macHash.Write([]byte(s))
		return x, nil
	}
}

func encryptSOPSScalar(dataKey, plaintext []byte, aad, typ string) (string, error) {
	block, err := aes.NewCipher(dataKey)
	if err != nil {
		return "", err
	}
	iv := make([]byte, sopsIVSize)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	aead, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, iv, plaintext, []byte(aad))
	tagStart := len(sealed) - aead.Overhead()
	ct := sealed[:tagStart]
	tag := sealed[tagStart:]

	return fmt.Sprintf("ENC[AES256_GCM,data:%s,iv:%s,tag:%s,type:%s]",
		base64.StdEncoding.EncodeToString(ct),
		base64.StdEncoding.EncodeToString(iv),
		base64.StdEncoding.EncodeToString(tag),
		typ,
	), nil
}

func decryptSOPSScalar(dataKey []byte, token, aad string) ([]byte, string, error) {
	if !strings.HasPrefix(token, "ENC[AES256_GCM,") || !strings.HasSuffix(token, "]") {
		return nil, "", errors.New("invalid SOPS ENC[] token")
	}
	body := strings.TrimSuffix(strings.TrimPrefix(token, "ENC[AES256_GCM,"), "]")
	parts := strings.Split(body, ",")
	kv := make(map[string]string, len(parts))
	for _, p := range parts {
		k, v, ok := strings.Cut(p, ":")
		if !ok {
			return nil, "", errors.New("malformed SOPS ENC[] attribute")
		}
		kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	ct, err := base64.StdEncoding.DecodeString(kv["data"])
	if err != nil {
		return nil, "", fmt.Errorf("decode sops data: %w", err)
	}
	iv, err := base64.StdEncoding.DecodeString(kv["iv"])
	if err != nil || len(iv) < 12 {
		return nil, "", errors.New("invalid sops iv")
	}
	tag, err := base64.StdEncoding.DecodeString(kv["tag"])
	if err != nil || len(tag) != 16 {
		return nil, "", errors.New("invalid sops tag")
	}

	block, err := aes.NewCipher(dataKey)
	if err != nil {
		return nil, "", err
	}
	aead, err := cipher.NewGCMWithNonceSize(block, len(iv))
	if err != nil {
		return nil, "", err
	}
	combined := make([]byte, 0, len(ct)+len(tag))
	combined = append(combined, ct...)
	combined = append(combined, tag...)

	plain, err := aead.Open(nil, iv, combined, []byte(aad))
	if err != nil {
		return nil, "", errors.New("SOPS AES-256-GCM authentication failed")
	}
	typ := kv["type"]
	if typ == "" {
		typ = "str"
	}
	return plain, typ, nil
}

func verifySOPSMAC(dataKey []byte, macField, lastMod, expectedHex string) error {
	plainMAC, _, err := decryptSOPSScalar(dataKey, macField, lastMod)
	if err != nil {
		return err
	}
	defer secrets.ZeroBytes(plainMAC)
	got := strings.ToUpper(strings.TrimSpace(string(plainMAC)))
	if got != expectedHex {
		return errors.New("SOPS MAC mismatch: encrypted file integrity check failed")
	}
	return nil
}

func zeroSlices(ss [][]byte) {
	for i := range ss {
		secrets.ZeroBytes(ss[i])
		ss[i] = nil
	}
}
