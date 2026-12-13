package backup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

const (
	ageVersionLine   = "age-encryption.org/v1"
	ageX25519Info    = "age-encryption.org/v1/X25519"
	ageHeaderInfo    = "header"
	agePayloadInfo   = "payload"
	ageRecipientHRP  = "age"
	ageIdentityHRP   = "age-secret-key-"
	ageFileKeySize   = 16
	ageStreamNonceSz = 16
	ageChunkSize     = 64 * 1024
)

// Encrypter is the pluggable encryption interface for off-site backup sets (R41, Master Plan C22).
// Default implementation is AgeEncrypter (pure-Go age-encryption.org/v1 X25519 + STREAM ChaCha20-Poly1305).
type Encrypter interface {
	ValidateRecipient(recipient string) error
	Encrypt(ctx context.Context, dst io.Writer, src io.Reader, recipients []string) error
	Decrypt(ctx context.Context, dst io.Writer, src io.Reader, identities []secrets.Secret) error
}

// AgeKeyPair holds a generated age X25519 key pair: a public `age1...` recipient and a secret
// `AGE-SECRET-KEY-1...` identity wrapped in secrets.Secret.
type AgeKeyPair struct {
	Recipient string
	Identity  secrets.Secret
}

// GenerateAgeIdentity generates a fresh X25519 age key pair compatible with the age v1 specification.
func GenerateAgeIdentity() (AgeKeyPair, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return AgeKeyPair{}, fmt.Errorf("backup: generate age identity: %w", err)
	}
	privBytes := priv.Bytes()
	defer secrets.ZeroBytes(privBytes)
	pubBytes := priv.PublicKey().Bytes()

	idStr, err := bech32Encode(ageIdentityHRP, privBytes, true)
	if err != nil {
		return AgeKeyPair{}, fmt.Errorf("backup: encode age identity: %w", err)
	}
	recStr, err := bech32Encode(ageRecipientHRP, pubBytes, false)
	if err != nil {
		return AgeKeyPair{}, fmt.Errorf("backup: encode age recipient: %w", err)
	}
	return AgeKeyPair{
		Recipient: recStr,
		Identity:  secrets.NewSecret(idStr),
	}, nil
}

// AgeEncrypter implements the genuine age-encryption.org/v1 X25519 + STREAM ChaCha20-Poly1305
// wire format in pure Go (interoperable with the standard `age` CLI for break-glass recovery,
// zero external binaries required, streaming 64 KiB chunks to stay within the lean memory budget).
type AgeEncrypter struct{}

// NewAgeEncrypter returns the default pure-Go age v1 Encrypter.
func NewAgeEncrypter() *AgeEncrypter { return &AgeEncrypter{} }

// ValidateRecipient validates that recipient is a syntactically and checksum-valid `age1...` X25519 public key.
func (*AgeEncrypter) ValidateRecipient(recipient string) error {
	_, err := parseAgeRecipient(recipient)
	return err
}

func parseAgeRecipient(recipient string) (*ecdh.PublicKey, error) {
	rec := strings.TrimSpace(recipient)
	if !strings.HasPrefix(rec, "age1") {
		return nil, fmt.Errorf("%w: age recipient must start with age1", ErrInvalidConfig)
	}
	hrp, raw, err := bech32Decode(rec)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid age recipient: %v", ErrInvalidConfig, err)
	}
	if hrp != ageRecipientHRP || len(raw) != 32 {
		return nil, fmt.Errorf("%w: age recipient must decode to 32-byte X25519 key", ErrInvalidConfig)
	}
	pub, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid X25519 recipient key: %v", ErrInvalidConfig, err)
	}
	return pub, nil
}

func parseAgeIdentity(id secrets.Secret) (*ecdh.PrivateKey, error) {
	if id.IsEmpty() {
		return nil, errors.New("backup: empty age identity")
	}
	rawStr := strings.TrimSpace(id.Value())
	hrp, raw, err := bech32Decode(rawStr)
	if err != nil {
		return nil, fmt.Errorf("backup: invalid age identity: %w", err)
	}
	defer secrets.ZeroBytes(raw)
	if hrp != ageIdentityHRP || len(raw) != 32 {
		return nil, errors.New("backup: age identity must decode to 32-byte X25519 scalar")
	}
	priv, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return nil, fmt.Errorf("backup: invalid X25519 identity: %w", err)
	}
	return priv, nil
}

// Encrypt streams plaintext from src into dst encrypted to every recipient in recipients
// using the age-encryption.org/v1 X25519 format.
func (*AgeEncrypter) Encrypt(ctx context.Context, dst io.Writer, src io.Reader, recipients []string) error {
	if len(recipients) == 0 {
		return fmt.Errorf("%w: at least one age recipient is required", ErrInvalidConfig)
	}
	seen := make(map[string]struct{}, len(recipients))
	pubKeys := make([]*ecdh.PublicKey, 0, len(recipients))
	for _, r := range recipients {
		r = strings.TrimSpace(r)
		if _, dup := seen[r]; dup {
			continue
		}
		pk, err := parseAgeRecipient(r)
		if err != nil {
			return err
		}
		seen[r] = struct{}{}
		pubKeys = append(pubKeys, pk)
	}

	fileKey := make([]byte, ageFileKeySize)
	if _, err := rand.Read(fileKey); err != nil {
		return fmt.Errorf("backup: generate file key: %w", err)
	}
	defer secrets.ZeroBytes(fileKey)

	var header bytes.Buffer
	header.WriteString(ageVersionLine + "\n")

	zeroNonce := make([]byte, chacha20poly1305.NonceSize)
	for _, recipientPub := range pubKeys {
		ephemPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			return fmt.Errorf("backup: generate ephemeral X25519 key: %w", err)
		}
		shared, err := ephemPriv.ECDH(recipientPub)
		if err != nil {
			return fmt.Errorf("backup: X25519 agreement: %w", err)
		}
		ephemPub := ephemPriv.PublicKey().Bytes()
		salt := make([]byte, 0, 64)
		salt = append(salt, ephemPub...)
		salt = append(salt, recipientPub.Bytes()...)

		wrapKey, err := hkdf.Key(sha256.New, shared, salt, ageX25519Info, chacha20poly1305.KeySize)
		secrets.ZeroBytes(shared)
		if err != nil {
			return fmt.Errorf("backup: derive age wrap key: %w", err)
		}
		aead, err := chacha20poly1305.New(wrapKey)
		secrets.ZeroBytes(wrapKey)
		if err != nil {
			return fmt.Errorf("backup: init wrap cipher: %w", err)
		}
		wrapped := aead.Seal(nil, zeroNonce, fileKey, nil)
		header.WriteString("-> X25519 ")
		header.WriteString(base64.RawStdEncoding.EncodeToString(ephemPub))
		header.WriteByte('\n')
		header.WriteString(base64.RawStdEncoding.EncodeToString(wrapped))
		header.WriteByte('\n')
	}

	header.WriteString("---")
	hmacKey, err := hkdf.Key(sha256.New, fileKey, nil, ageHeaderInfo, 32)
	if err != nil {
		return fmt.Errorf("backup: derive age header mac key: %w", err)
	}
	defer secrets.ZeroBytes(hmacKey)

	mac := hmac.New(sha256.New, hmacKey)
	_, _ = mac.Write(header.Bytes())
	headerMAC := mac.Sum(nil)

	header.WriteByte(' ')
	header.WriteString(base64.RawStdEncoding.EncodeToString(headerMAC))
	header.WriteByte('\n')

	if _, err := dst.Write(header.Bytes()); err != nil {
		return fmt.Errorf("backup: write age header: %w", err)
	}

	streamNonce := make([]byte, ageStreamNonceSz)
	if _, err := rand.Read(streamNonce); err != nil {
		return fmt.Errorf("backup: generate stream nonce: %w", err)
	}
	if _, err := dst.Write(streamNonce); err != nil {
		return fmt.Errorf("backup: write stream nonce: %w", err)
	}

	payloadKey, err := hkdf.Key(sha256.New, fileKey, streamNonce, agePayloadInfo, chacha20poly1305.KeySize)
	if err != nil {
		return fmt.Errorf("backup: derive age payload key: %w", err)
	}
	defer secrets.ZeroBytes(payloadKey)

	aead, err := chacha20poly1305.New(payloadKey)
	if err != nil {
		return fmt.Errorf("backup: init payload cipher: %w", err)
	}

	// Read chunkSize + 1 bytes at a time so we know with certainty whether the current chunk is final
	// (avoiding an empty trailing final chunk on exact multiples of 64 KiB, per age STREAM spec).
	buf := make([]byte, ageChunkSize+1)
	var outBuf []byte
	var nonce [chacha20poly1305.NonceSize]byte
	var counter uint64

	pending := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := io.ReadFull(src, buf[pending:])
		total := pending + n
		eof := errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF)
		if rerr != nil && !eof {
			return fmt.Errorf("backup: read plaintext: %w", rerr)
		}

		if total <= ageChunkSize && eof {
			// Final chunk (also handles empty file when counter == 0 && total == 0).
			setStreamNonce(&nonce, counter, true)
			outBuf = aead.Seal(outBuf[:0], nonce[:], buf[:total], nil)
			if _, werr := dst.Write(outBuf); werr != nil {
				return fmt.Errorf("backup: write final age chunk: %w", werr)
			}
			return nil
		}

		// Non-final full 64 KiB chunk.
		setStreamNonce(&nonce, counter, false)
		outBuf = aead.Seal(outBuf[:0], nonce[:], buf[:ageChunkSize], nil)
		if _, werr := dst.Write(outBuf); werr != nil {
			return fmt.Errorf("backup: write age chunk: %w", werr)
		}
		counter++
		// Carry over the lookahead byte(s) into the start of buf.
		leftover := total - ageChunkSize
		copy(buf[0:leftover], buf[ageChunkSize:total])
		pending = leftover
	}
}

// Decrypt verifies the age header MAC and streams decrypted plaintext from src into dst using
// the first matching identity in identities.
func (*AgeEncrypter) Decrypt(ctx context.Context, dst io.Writer, src io.Reader, identities []secrets.Secret) error {
	if len(identities) == 0 {
		return errors.New("backup: at least one age identity is required for decryption")
	}
	privKeys := make([]*ecdh.PrivateKey, 0, len(identities))
	for _, id := range identities {
		pk, err := parseAgeIdentity(id)
		if err != nil {
			return err
		}
		privKeys = append(privKeys, pk)
	}

	br := bufio.NewReaderSize(src, ageChunkSize+64)
	versionLine, err := readLFLine(br)
	if err != nil {
		return fmt.Errorf("backup: read age version: %w", err)
	}
	if versionLine != ageVersionLine {
		return fmt.Errorf("backup: unsupported age header %q", versionLine)
	}

	var headerForMAC bytes.Buffer
	headerForMAC.WriteString(versionLine + "\n")

	type stanza struct {
		typ  string
		args []string
		body []byte
	}
	var stanzas []stanza
	var footerMAC []byte

	for {
		line, lerr := readLFLine(br)
		if lerr != nil {
			return fmt.Errorf("backup: read age header: %w", lerr)
		}
		if strings.HasPrefix(line, "---") {
			headerForMAC.WriteString("---")
			macPart, ok := strings.CutPrefix(line, "--- ")
			if !ok || macPart == "" {
				return errors.New("backup: malformed age header MAC line")
			}
			decMAC, derr := base64.RawStdEncoding.DecodeString(macPart)
			if derr != nil || len(decMAC) != sha256.Size {
				return errors.New("backup: invalid age header MAC encoding")
			}
			footerMAC = decMAC
			break
		}
		if !strings.HasPrefix(line, "-> ") {
			return fmt.Errorf("backup: unexpected age header line")
		}
		headerForMAC.WriteString(line + "\n")
		parts := strings.Split(strings.TrimPrefix(line, "-> "), " ")
		if len(parts) < 1 {
			return errors.New("backup: empty age stanza")
		}
		var bodyB64 strings.Builder
		for {
			bline, berr := readLFLine(br)
			if berr != nil {
				return fmt.Errorf("backup: read age stanza body: %w", berr)
			}
			headerForMAC.WriteString(bline + "\n")
			bodyB64.WriteString(bline)
			if len(bline) < 64 {
				break
			}
		}
		bodyBytes, derr := base64.RawStdEncoding.DecodeString(bodyB64.String())
		if derr != nil {
			return fmt.Errorf("backup: decode age stanza body: %w", derr)
		}
		stanzas = append(stanzas, stanza{typ: parts[0], args: parts[1:], body: bodyBytes})
	}

	// Unwrap file key with any matching identity.
	var fileKey []byte
	zeroNonce := make([]byte, chacha20poly1305.NonceSize)
	for _, st := range stanzas {
		if st.typ != "X25519" || len(st.args) != 1 {
			continue
		}
		ephemBytes, derr := base64.RawStdEncoding.DecodeString(st.args[0])
		if derr != nil || len(ephemBytes) != 32 {
			continue
		}
		ephemPub, perr := ecdh.X25519().NewPublicKey(ephemBytes)
		if perr != nil {
			continue
		}
		for _, priv := range privKeys {
			shared, serr := priv.ECDH(ephemPub)
			if serr != nil {
				continue
			}
			salt := make([]byte, 0, 64)
			salt = append(salt, ephemBytes...)
			salt = append(salt, priv.PublicKey().Bytes()...)
			wrapKey, kerr := hkdf.Key(sha256.New, shared, salt, ageX25519Info, chacha20poly1305.KeySize)
			secrets.ZeroBytes(shared)
			if kerr != nil {
				continue
			}
			aead, aerr := chacha20poly1305.New(wrapKey)
			secrets.ZeroBytes(wrapKey)
			if aerr != nil {
				continue
			}
			fk, oerr := aead.Open(nil, zeroNonce, st.body, nil)
			if oerr == nil && len(fk) == ageFileKeySize {
				fileKey = fk
				break
			}
		}
		if fileKey != nil {
			break
		}
	}
	if fileKey == nil {
		return errors.New("backup: no identity matched encrypted age header")
	}
	defer secrets.ZeroBytes(fileKey)

	hmacKey, err := hkdf.Key(sha256.New, fileKey, nil, ageHeaderInfo, 32)
	if err != nil {
		return fmt.Errorf("backup: derive age header mac key: %w", err)
	}
	defer secrets.ZeroBytes(hmacKey)
	mac := hmac.New(sha256.New, hmacKey)
	_, _ = mac.Write(headerForMAC.Bytes())
	if !hmac.Equal(mac.Sum(nil), footerMAC) {
		return errors.New("backup: age header MAC verification failed")
	}

	streamNonce := make([]byte, ageStreamNonceSz)
	if _, err := io.ReadFull(br, streamNonce); err != nil {
		return fmt.Errorf("backup: read stream nonce: %w", err)
	}
	payloadKey, err := hkdf.Key(sha256.New, fileKey, streamNonce, agePayloadInfo, chacha20poly1305.KeySize)
	if err != nil {
		return fmt.Errorf("backup: derive age payload key: %w", err)
	}
	defer secrets.ZeroBytes(payloadKey)

	aead, err := chacha20poly1305.New(payloadKey)
	if err != nil {
		return fmt.Errorf("backup: init payload cipher: %w", err)
	}

	encChunkSize := ageChunkSize + chacha20poly1305.Overhead
	buf := make([]byte, encChunkSize+1)
	var plainBuf []byte
	var nonce [chacha20poly1305.NonceSize]byte
	var counter uint64

	pending := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := io.ReadFull(br, buf[pending:])
		total := pending + n
		eof := errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF)
		if rerr != nil && !eof {
			return fmt.Errorf("backup: read ciphertext: %w", rerr)
		}
		if total == 0 {
			return errors.New("backup: truncated age payload (missing final chunk)")
		}

		if total <= encChunkSize && eof {
			// Final chunk.
			setStreamNonce(&nonce, counter, true)
			var oerr error
			plainBuf, oerr = aead.Open(plainBuf[:0], nonce[:], buf[:total], nil)
			if oerr != nil {
				return fmt.Errorf("backup: age payload authentication failed at chunk %d: %w", counter, oerr)
			}
			if counter > 0 && len(plainBuf) == 0 {
				return errors.New("backup: invalid empty final chunk in non-empty age stream")
			}
			if len(plainBuf) > 0 {
				if _, werr := dst.Write(plainBuf); werr != nil {
					return fmt.Errorf("backup: write decrypted chunk: %w", werr)
				}
			}
			return nil
		}

		// Non-final chunk: must be exactly encChunkSize bytes.
		setStreamNonce(&nonce, counter, false)
		var oerr error
		plainBuf, oerr = aead.Open(plainBuf[:0], nonce[:], buf[:encChunkSize], nil)
		if oerr != nil {
			return fmt.Errorf("backup: age payload authentication failed at chunk %d: %w", counter, oerr)
		}
		if _, werr := dst.Write(plainBuf); werr != nil {
			return fmt.Errorf("backup: write decrypted chunk: %w", werr)
		}
		counter++
		leftover := total - encChunkSize
		copy(buf[0:leftover], buf[encChunkSize:total])
		pending = leftover
	}
}

func setStreamNonce(nonce *[chacha20poly1305.NonceSize]byte, counter uint64, final bool) {
	nonce[0] = 0
	nonce[1] = 0
	nonce[2] = 0
	binary.BigEndian.PutUint64(nonce[3:11], counter)
	if final {
		nonce[11] = 0x01
	} else {
		nonce[11] = 0x00
	}
}

func readLFLine(br *bufio.Reader) (string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(line, "\n"), nil
}

// CLIAgeEncrypter delegates encryption/decryption to an external `age` binary when configured.
type CLIAgeEncrypter struct {
	Binary string
}

// ValidateRecipient validates recipient format using the pure-Go Bech32/X25519 check.
func (*CLIAgeEncrypter) ValidateRecipient(recipient string) error {
	_, err := parseAgeRecipient(recipient)
	return err
}

// Encrypt invokes `age -e -r <r1> ...` streaming src to dst.
func (c *CLIAgeEncrypter) Encrypt(ctx context.Context, dst io.Writer, src io.Reader, recipients []string) error {
	if len(recipients) == 0 {
		return fmt.Errorf("%w: at least one age recipient is required", ErrInvalidConfig)
	}
	bin := strings.TrimSpace(c.Binary)
	if bin == "" {
		bin = "age"
	}
	args := []string{"-e"}
	for _, r := range recipients {
		if err := c.ValidateRecipient(r); err != nil {
			return err
		}
		args = append(args, "-r", strings.TrimSpace(r))
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = src
	cmd.Stdout = dst
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("backup: age cli encrypt failed: %s (%w)", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

// Decrypt writes identities to a mode-0600 temp file (removed via os.Remove on return) and runs `age -d`.
func (c *CLIAgeEncrypter) Decrypt(ctx context.Context, dst io.Writer, src io.Reader, identities []secrets.Secret) error {
	if len(identities) == 0 {
		return errors.New("backup: at least one age identity is required")
	}
	bin := strings.TrimSpace(c.Binary)
	if bin == "" {
		bin = "age"
	}
	idFile, err := os.CreateTemp("", ".gh-age-id-*")
	if err != nil {
		return fmt.Errorf("backup: create age identity temp file: %w", err)
	}
	idPath := idFile.Name()
	defer func() { _ = os.Remove(idPath) }()
	if err := idFile.Chmod(0o600); err != nil {
		_ = idFile.Close()
		return err
	}
	for _, id := range identities {
		if _, err := idFile.WriteString(strings.TrimSpace(id.Value()) + "\n"); err != nil {
			_ = idFile.Close()
			return err
		}
	}
	if err := idFile.Close(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin, "-d", "-i", idPath)
	cmd.Stdin = src
	cmd.Stdout = dst
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := secrets.ScrubString(strings.TrimSpace(stderr.String()), identities...)
		return fmt.Errorf("backup: age cli decrypt failed: %s (%w)", msg, err)
	}
	return nil
}

// --- BIP-0173 Bech32 codec for age1... / AGE-SECRET-KEY-1... ---

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if (top>>uint(i))&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

func bech32HRPExpand(hrp string) []byte {
	out := make([]byte, 0, len(hrp)*2+1)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}

func bech32ConvertBits(data []byte, fromBits, toBits uint, pad bool) ([]byte, error) {
	var acc uint32
	var bits uint
	maxv := uint32((1 << toBits) - 1)
	out := make([]byte, 0, len(data)*int(fromBits)/int(toBits)+1)
	for _, b := range data {
		if uint32(b)>>fromBits != 0 {
			return nil, errors.New("invalid bech32 bit group")
		}
		acc = (acc << fromBits) | uint32(b)
		bits += fromBits
		for bits >= toBits {
			bits -= toBits
			out = append(out, byte((acc>>bits)&maxv))
		}
	}
	if pad {
		if bits > 0 {
			out = append(out, byte((acc<<(toBits-bits))&maxv))
		}
	} else if bits >= fromBits || ((acc<<(toBits-bits))&maxv) != 0 {
		return nil, errors.New("invalid bech32 padding")
	}
	return out, nil
}

func bech32Encode(hrp string, data []byte, upper bool) (string, error) {
	fiveBit, err := bech32ConvertBits(data, 8, 5, true)
	if err != nil {
		return "", err
	}
	hrpLower := strings.ToLower(hrp)
	values := append(bech32HRPExpand(hrpLower), fiveBit...)
	values = append(values, 0, 0, 0, 0, 0, 0)
	mod := bech32Polymod(values) ^ 1
	var b strings.Builder
	b.Grow(len(hrpLower) + 1 + len(fiveBit) + 6)
	b.WriteString(hrpLower)
	b.WriteByte('1')
	for _, v := range fiveBit {
		b.WriteByte(bech32Charset[v])
	}
	for i := 0; i < 6; i++ {
		b.WriteByte(bech32Charset[(mod>>uint(5*(5-i)))&31])
	}
	res := b.String()
	if upper {
		return strings.ToUpper(res), nil
	}
	return res, nil
}

func bech32Decode(s string) (string, []byte, error) {
	if len(s) < 8 {
		return "", nil, errors.New("bech32 string too short")
	}
	hasLower, hasUpper := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 33 || c > 126 {
			return "", nil, errors.New("bech32 character out of range")
		}
		if c >= 'a' && c <= 'z' {
			hasLower = true
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	if hasLower && hasUpper {
		return "", nil, errors.New("bech32 mixed case")
	}
	lower := strings.ToLower(s)
	pos := strings.LastIndexByte(lower, '1')
	if pos < 1 || pos+7 > len(lower) {
		return "", nil, errors.New("invalid bech32 separator position")
	}
	hrp := lower[:pos]
	dataPart := lower[pos+1:]
	fiveBit := make([]byte, len(dataPart))
	for i := 0; i < len(dataPart); i++ {
		idx := strings.IndexByte(bech32Charset, dataPart[i])
		if idx < 0 {
			return "", nil, errors.New("invalid bech32 data character")
		}
		fiveBit[i] = byte(idx)
	}
	values := append(bech32HRPExpand(hrp), fiveBit...)
	if bech32Polymod(values) != 1 {
		return "", nil, errors.New("invalid bech32 checksum")
	}
	raw, err := bech32ConvertBits(fiveBit[:len(fiveBit)-6], 5, 8, false)
	if err != nil {
		return "", nil, err
	}
	return hrp, raw, nil
}
