package signer

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // SHA-1 thumbprints are required by Windows signtool /sha1 and RFC 7292 localKeyId.
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// RFC 7292 / RFC 8018 ASN.1 OIDs used for Modern PBES2 (PBKDF2-HMAC-SHA256 + AES-256-CBC) PKCS#12.
var (
	oidPKCS7Data           = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}
	oidPKCS12KeyBag        = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 2} // pkcs8ShroudedKeyBag
	oidPKCS12CertBag       = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 3} // certBag
	oidPKCS12X509CertType  = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 22, 1}     // x509Certificate
	oidPKCS9LocalKeyID     = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 21}        // localKeyId
	oidPBES2               = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13}        // id-PBES2
	oidPBKDF2              = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12}        // id-PBKDF2
	oidHMACWithSHA256      = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}            // hmacWithSHA256
	oidAES256CBC           = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}    // aes256-CBC
	oidSHA256              = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}     // id-sha256
	defaultPFXPBKDF2Iter   = 2048
	defaultPFXMacIter      = 2048
	defaultTestCertKeyBits = 3072
	defaultTestCertDays    = 365
)

type pfxEnvelope struct {
	Version  int
	AuthSafe pfxContentInfo
	MacData  pfxMacData `asn1:"optional"`
}

type pfxContentInfo struct {
	ContentType asn1.ObjectIdentifier
	Content     asn1.RawValue `asn1:"tag:0,explicit,optional"`
}

type pfxMacData struct {
	Mac        pfxDigestInfo
	MacSalt    []byte
	Iterations int `asn1:"optional,default:1"`
}

type pfxDigestInfo struct {
	DigestAlgorithm pkix.AlgorithmIdentifier
	Digest          []byte
}

type pfxSafeBag struct {
	BagID         asn1.ObjectIdentifier
	BagValue      asn1.RawValue `asn1:"tag:0,explicit"`
	BagAttributes []pfxAttr     `asn1:"set,optional"`
}

type pfxAttr struct {
	ID     asn1.ObjectIdentifier
	Values asn1.RawValue `asn1:"set"`
}

type pfxCertBag struct {
	CertID    asn1.ObjectIdentifier
	CertValue []byte `asn1:"tag:0,explicit"`
}

type pfxEncryptedPrivateKeyInfo struct {
	EncryptionAlgorithm pkix.AlgorithmIdentifier
	EncryptedData       []byte
}

type pfxPBES2Params struct {
	KeyDerivationFunc pkix.AlgorithmIdentifier
	EncryptionScheme  pkix.AlgorithmIdentifier
}

type pfxPBKDF2Params struct {
	Salt           []byte
	IterationCount int
	PRF            pkix.AlgorithmIdentifier `asn1:"optional"`
}

// DecodedPFX holds the parsed X.509 certificate, private key, and optional CA chain extracted from a PFX.
type DecodedPFX struct {
	PrivateKey crypto.Signer
	Leaf       *x509.Certificate
	CACerts    []*x509.Certificate
	Thumbprint string // uppercase SHA-1 hex (for Windows signtool /sha1)
	SHA256     string // uppercase SHA-256 hex
}

// CertThumbprintSHA1 returns the uppercase SHA-1 hex thumbprint used by Windows `signtool /sha1`.
func CertThumbprintSHA1(certDER []byte) string {
	sum := sha1.Sum(certDER) //nolint:gosec // Windows Authenticode thumbprints are SHA-1 by spec.
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// CertFingerprintSHA256 returns the uppercase SHA-256 hex fingerprint of certDER.
func CertFingerprintSHA256(certDER []byte) string {
	sum := sha256.Sum256(certDER)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// EncodePFX encodes a private key, leaf certificate, and optional CA certificates into a genuine
// DER-encoded RFC 7292 PKCS#12 (`.pfx`) envelope encrypted with PBES2 (PBKDF2-HMAC-SHA256 + AES-256-CBC)
// and integrity-protected with an RFC 7292 HMAC-SHA256 MAC.
// All sensitive intermediate buffers are wiped immediately before returning.
func EncodePFX(priv crypto.Signer, leaf *x509.Certificate, caCerts []*x509.Certificate, password []byte) ([]byte, error) {
	if priv == nil {
		return nil, wrapWireError(ErrInvalidArgument, "PFX private key is required", nil)
	}
	if leaf == nil || len(leaf.Raw) == 0 {
		return nil, wrapWireError(ErrInvalidArgument, "PFX leaf certificate is required", nil)
	}
	if len(password) == 0 {
		return nil, wrapWireError(ErrInvalidArgument, "PFX password must not be empty", nil)
	}

	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("signer: marshal PKCS#8 private key: %w", err)
	}
	defer secrets.ZeroBytes(pkcs8DER)

	// Encrypt PKCS#8 key with PBES2 (PBKDF2-HMAC-SHA256 + AES-256-CBC).
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("signer: generate PBES2 salt: %w", err)
	}
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return nil, fmt.Errorf("signer: generate PBES2 iv: %w", err)
	}

	encKey, err := pbkdf2.Key(sha256.New, string(password), salt, defaultPFXPBKDF2Iter, 32)
	if err != nil {
		return nil, fmt.Errorf("signer: derive PBES2 key: %w", err)
	}
	defer secrets.ZeroBytes(encKey)

	padded := pkcs7Pad(pkcs8DER, aes.BlockSize)
	defer secrets.ZeroBytes(padded)

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, fmt.Errorf("signer: init AES-256 cipher: %w", err)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	pbkdf2ParamsDER, err := asn1.Marshal(pfxPBKDF2Params{
		Salt:           salt,
		IterationCount: defaultPFXPBKDF2Iter,
		PRF: pkix.AlgorithmIdentifier{
			Algorithm:  oidHMACWithSHA256,
			Parameters: asn1.NullRawValue,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("signer: encode PBKDF2 params: %w", err)
	}
	ivDER, err := asn1.Marshal(iv)
	if err != nil {
		return nil, fmt.Errorf("signer: encode AES IV: %w", err)
	}
	pbes2ParamsDER, err := asn1.Marshal(pfxPBES2Params{
		KeyDerivationFunc: pkix.AlgorithmIdentifier{
			Algorithm:  oidPBKDF2,
			Parameters: asn1.RawValue{FullBytes: pbkdf2ParamsDER},
		},
		EncryptionScheme: pkix.AlgorithmIdentifier{
			Algorithm:  oidAES256CBC,
			Parameters: asn1.RawValue{FullBytes: ivDER},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("signer: encode PBES2 params: %w", err)
	}

	epkiDER, err := asn1.Marshal(pfxEncryptedPrivateKeyInfo{
		EncryptionAlgorithm: pkix.AlgorithmIdentifier{
			Algorithm:  oidPBES2,
			Parameters: asn1.RawValue{FullBytes: pbes2ParamsDER},
		},
		EncryptedData: ciphertext,
	})
	if err != nil {
		return nil, fmt.Errorf("signer: encode EncryptedPrivateKeyInfo: %w", err)
	}

	localKeyID := sha1.Sum(leaf.Raw) //nolint:gosec // RFC 7292 localKeyId convention.
	localKeyIDAttr, err := marshalLocalKeyIDAttr(localKeyID[:])
	if err != nil {
		return nil, err
	}

	keyBag := pfxSafeBag{
		BagID:         oidPKCS12KeyBag,
		BagValue:      asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: epkiDER},
		BagAttributes: []pfxAttr{localKeyIDAttr},
	}

	safeBags := make([]pfxSafeBag, 0, 2+len(caCerts))
	safeBags = append(safeBags, keyBag)

	leafBag, err := marshalCertBag(leaf.Raw, []pfxAttr{localKeyIDAttr})
	if err != nil {
		return nil, err
	}
	safeBags = append(safeBags, leafBag)

	for _, ca := range caCerts {
		if ca == nil || len(ca.Raw) == 0 {
			continue
		}
		caBag, err := marshalCertBag(ca.Raw, nil)
		if err != nil {
			return nil, err
		}
		safeBags = append(safeBags, caBag)
	}

	safeContentsDER, err := asn1.Marshal(safeBags)
	if err != nil {
		return nil, fmt.Errorf("signer: encode SafeContents: %w", err)
	}
	innerOctetDER, err := asn1.Marshal(safeContentsDER)
	if err != nil {
		return nil, fmt.Errorf("signer: encode SafeContents octet string: %w", err)
	}

	authSafeList := []pfxContentInfo{
		{
			ContentType: oidPKCS7Data,
			Content:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: innerOctetDER},
		},
	}
	authSafeBytes, err := asn1.Marshal(authSafeList)
	if err != nil {
		return nil, fmt.Errorf("signer: encode AuthenticatedSafe: %w", err)
	}
	authSafeOctetDER, err := asn1.Marshal(authSafeBytes)
	if err != nil {
		return nil, fmt.Errorf("signer: encode authSafe octet string: %w", err)
	}

	macSalt := make([]byte, 16)
	if _, err := rand.Read(macSalt); err != nil {
		return nil, fmt.Errorf("signer: generate PKCS#12 MAC salt: %w", err)
	}
	macKey := pkcs12KDFSHA256(password, macSalt, defaultPFXMacIter, 3, 32)
	defer secrets.ZeroBytes(macKey)

	h := hmac.New(sha256.New, macKey)
	_, _ = h.Write(authSafeBytes)
	macDigest := h.Sum(nil)

	env := pfxEnvelope{
		Version: 3,
		AuthSafe: pfxContentInfo{
			ContentType: oidPKCS7Data,
			Content:     asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: authSafeOctetDER},
		},
		MacData: pfxMacData{
			Mac: pfxDigestInfo{
				DigestAlgorithm: pkix.AlgorithmIdentifier{
					Algorithm:  oidSHA256,
					Parameters: asn1.NullRawValue,
				},
				Digest: macDigest,
			},
			MacSalt:    macSalt,
			Iterations: defaultPFXMacIter,
		},
	}

	pfxDER, err := asn1.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("signer: encode PKCS#12 PFX: %w", err)
	}
	return pfxDER, nil
}

// DecodePFX verifies the RFC 7292 HMAC-SHA256 integrity MAC, decrypts the PBES2 private key,
// and returns the leaf certificate, private key, CA chain, and SHA-1/SHA-256 thumbprints.
func DecodePFX(pfxDER []byte, password []byte) (*DecodedPFX, error) {
	if len(pfxDER) == 0 {
		return nil, wrapWireError(ErrInvalidArgument, "PFX payload is empty", nil)
	}
	if len(password) == 0 {
		return nil, wrapWireError(ErrInvalidArgument, "PFX password is required", nil)
	}

	var env pfxEnvelope
	rest, err := asn1.Unmarshal(pfxDER, &env)
	if err != nil {
		return nil, fmt.Errorf("signer: parse PKCS#12 envelope: %w", err)
	}
	if len(rest) > 0 {
		return nil, errors.New("signer: trailing bytes after PKCS#12 envelope")
	}
	if env.Version != 3 {
		return nil, fmt.Errorf("signer: unsupported PKCS#12 version %d", env.Version)
	}
	if !env.AuthSafe.ContentType.Equal(oidPKCS7Data) {
		return nil, fmt.Errorf("signer: unsupported PKCS#12 authSafe type %v", env.AuthSafe.ContentType)
	}

	var authSafeBytes []byte
	if _, err := asn1.Unmarshal(env.AuthSafe.Content.Bytes, &authSafeBytes); err != nil {
		return nil, fmt.Errorf("signer: decode PKCS#12 authSafe octet string: %w", err)
	}

	// Verify HMAC-SHA256 MAC when present.
	if len(env.MacData.Mac.Digest) > 0 {
		if !env.MacData.Mac.DigestAlgorithm.Algorithm.Equal(oidSHA256) {
			return nil, fmt.Errorf("signer: unsupported PKCS#12 MAC digest algorithm %v", env.MacData.Mac.DigestAlgorithm.Algorithm)
		}
		iters := env.MacData.Iterations
		if iters <= 0 {
			iters = 1
		}
		macKey := pkcs12KDFSHA256(password, env.MacData.MacSalt, iters, 3, 32)
		defer secrets.ZeroBytes(macKey)

		h := hmac.New(sha256.New, macKey)
		_, _ = h.Write(authSafeBytes)
		expectedMAC := h.Sum(nil)
		if !hmac.Equal(expectedMAC, env.MacData.Mac.Digest) {
			return nil, errors.New("signer: PKCS#12 MAC verification failed (wrong password or corrupted PFX)")
		}
	}

	var contentInfos []pfxContentInfo
	if _, err := asn1.Unmarshal(authSafeBytes, &contentInfos); err != nil {
		return nil, fmt.Errorf("signer: decode AuthenticatedSafe: %w", err)
	}

	var (
		privKey crypto.Signer
		certs   []*x509.Certificate
	)
	for _, ci := range contentInfos {
		if !ci.ContentType.Equal(oidPKCS7Data) {
			continue
		}
		var safeContentsBytes []byte
		if _, err := asn1.Unmarshal(ci.Content.Bytes, &safeContentsBytes); err != nil {
			return nil, fmt.Errorf("signer: decode SafeContents octet string: %w", err)
		}
		var bags []pfxSafeBag
		if _, err := asn1.Unmarshal(safeContentsBytes, &bags); err != nil {
			return nil, fmt.Errorf("signer: decode SafeBags: %w", err)
		}
		for _, bag := range bags {
			switch {
			case bag.BagID.Equal(oidPKCS12KeyBag):
				k, kerr := decryptShroudedKeyBag(bag.BagValue.Bytes, password)
				if kerr != nil {
					return nil, kerr
				}
				privKey = k
			case bag.BagID.Equal(oidPKCS12CertBag):
				var cb pfxCertBag
				if _, cerr := asn1.Unmarshal(bag.BagValue.Bytes, &cb); cerr != nil {
					return nil, fmt.Errorf("signer: decode CertBag: %w", cerr)
				}
				if !cb.CertID.Equal(oidPKCS12X509CertType) {
					continue
				}
				c, perr := x509.ParseCertificate(cb.CertValue)
				if perr != nil {
					return nil, fmt.Errorf("signer: parse X.509 certificate in PFX: %w", perr)
				}
				certs = append(certs, c)
			}
		}
	}

	if privKey == nil {
		return nil, errors.New("signer: PKCS#12 archive contains no private key")
	}
	if len(certs) == 0 {
		return nil, errors.New("signer: PKCS#12 archive contains no certificates")
	}

	// Match the leaf certificate whose public key matches privKey.
	var leaf *x509.Certificate
	var caCerts []*x509.Certificate
	pubEq, ok := privKey.Public().(interface{ Equal(crypto.PublicKey) bool })
	for _, c := range certs {
		if leaf == nil && ok && pubEq.Equal(c.PublicKey) {
			leaf = c
			continue
		}
		caCerts = append(caCerts, c)
	}
	if leaf == nil {
		leaf = certs[0]
		caCerts = certs[1:]
	}

	return &DecodedPFX{
		PrivateKey: privKey,
		Leaf:       leaf,
		CACerts:    caCerts,
		Thumbprint: CertThumbprintSHA1(leaf.Raw),
		SHA256:     CertFingerprintSHA256(leaf.Raw),
	}, nil
}

func decryptShroudedKeyBag(epkiDER []byte, password []byte) (crypto.Signer, error) {
	var epki pfxEncryptedPrivateKeyInfo
	if _, err := asn1.Unmarshal(epkiDER, &epki); err != nil {
		return nil, fmt.Errorf("signer: decode EncryptedPrivateKeyInfo: %w", err)
	}
	if !epki.EncryptionAlgorithm.Algorithm.Equal(oidPBES2) {
		return nil, fmt.Errorf("signer: unsupported PFX key encryption algorithm %v", epki.EncryptionAlgorithm.Algorithm)
	}
	var pbes2 pfxPBES2Params
	if _, err := asn1.Unmarshal(epki.EncryptionAlgorithm.Parameters.FullBytes, &pbes2); err != nil {
		return nil, fmt.Errorf("signer: decode PBES2 params: %w", err)
	}
	if !pbes2.KeyDerivationFunc.Algorithm.Equal(oidPBKDF2) {
		return nil, fmt.Errorf("signer: unsupported PBES2 KDF %v", pbes2.KeyDerivationFunc.Algorithm)
	}
	if !pbes2.EncryptionScheme.Algorithm.Equal(oidAES256CBC) {
		return nil, fmt.Errorf("signer: unsupported PBES2 cipher %v", pbes2.EncryptionScheme.Algorithm)
	}

	var kdf pfxPBKDF2Params
	if _, err := asn1.Unmarshal(pbes2.KeyDerivationFunc.Parameters.FullBytes, &kdf); err != nil {
		return nil, fmt.Errorf("signer: decode PBKDF2 params: %w", err)
	}
	if kdf.IterationCount <= 0 {
		return nil, errors.New("signer: invalid PBKDF2 iteration count")
	}
	var iv []byte
	if _, err := asn1.Unmarshal(pbes2.EncryptionScheme.Parameters.FullBytes, &iv); err != nil || len(iv) != aes.BlockSize {
		return nil, errors.New("signer: invalid AES-256-CBC IV in PFX")
	}
	if len(epki.EncryptedData) == 0 || len(epki.EncryptedData)%aes.BlockSize != 0 {
		return nil, errors.New("signer: invalid encrypted key block length in PFX")
	}

	encKey, err := pbkdf2.Key(sha256.New, string(password), kdf.Salt, kdf.IterationCount, 32)
	if err != nil {
		return nil, fmt.Errorf("signer: derive PFX decryption key: %w", err)
	}
	defer secrets.ZeroBytes(encKey)

	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	decrypted := make([]byte, len(epki.EncryptedData))
	defer secrets.ZeroBytes(decrypted)
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(decrypted, epki.EncryptedData)

	unpadded, err := pkcs7Unpad(decrypted, aes.BlockSize)
	if err != nil {
		return nil, errors.New("signer: decrypt PFX private key failed (bad password or padding)")
	}
	keyAny, err := x509.ParsePKCS8PrivateKey(unpadded)
	if err != nil {
		return nil, fmt.Errorf("signer: parse decrypted PKCS#8 private key: %w", err)
	}
	signerKey, ok := keyAny.(crypto.Signer)
	if !ok {
		return nil, errors.New("signer: PFX private key does not implement crypto.Signer")
	}
	return signerKey, nil
}

func marshalLocalKeyIDAttr(keyID []byte) (pfxAttr, error) {
	octet, err := asn1.Marshal(keyID)
	if err != nil {
		return pfxAttr{}, err
	}
	return pfxAttr{
		ID:     oidPKCS9LocalKeyID,
		Values: asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: octet},
	}, nil
}

func marshalCertBag(certDER []byte, attrs []pfxAttr) (pfxSafeBag, error) {
	cbDER, err := asn1.Marshal(pfxCertBag{
		CertID:    oidPKCS12X509CertType,
		CertValue: certDER,
	})
	if err != nil {
		return pfxSafeBag{}, fmt.Errorf("signer: encode CertBag: %w", err)
	}
	return pfxSafeBag{
		BagID:         oidPKCS12CertBag,
		BagValue:      asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: cbDER},
		BagAttributes: attrs,
	}, nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	out := make([]byte, len(data)+padLen)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(padLen)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padded length")
	}
	padLen := int(data[len(data)-1])
	if padLen <= 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("invalid padding byte")
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if int(data[i]) != padLen {
			return nil, errors.New("padding mismatch")
		}
	}
	return data[:len(data)-padLen], nil
}

// pkcs12KDFSHA256 implements RFC 7292 Appendix B.2 key derivation for SHA-256 (u=32, v=64).
func pkcs12KDFSHA256(password, salt []byte, iterations int, id byte, outLen int) []byte {
	const (
		u = 32 // SHA-256 digest size in bytes
		v = 64 // SHA-256 block size in bytes
	)
	bmp := encodeBMPString(password)
	defer secrets.ZeroBytes(bmp)

	d := bytes.Repeat([]byte{id}, v)
	s := padRepeat(salt, v)
	p := padRepeat(bmp, v)
	iBuf := make([]byte, 0, len(s)+len(p))
	iBuf = append(iBuf, s...)
	iBuf = append(iBuf, p...)
	defer secrets.ZeroBytes(iBuf)

	c := (outLen + u - 1) / u
	out := make([]byte, 0, c*u)
	for round := 0; round < c; round++ {
		h := sha256.New()
		_, _ = h.Write(d)
		_, _ = h.Write(iBuf)
		a := h.Sum(nil)
		for iter := 1; iter < iterations; iter++ {
			sum := sha256.Sum256(a)
			a = sum[:]
		}
		out = append(out, a...)
		if round+1 < c {
			b := make([]byte, v)
			for j := range b {
				b[j] = a[j%len(a)]
			}
			addOneAndMod(iBuf, b, v)
		}
	}
	return out[:outLen]
}

func encodeBMPString(pw []byte) []byte {
	if len(pw) == 0 {
		return []byte{0, 0}
	}
	runes := []rune(string(pw))
	u16 := utf16.Encode(runes)
	out := make([]byte, (len(u16)+1)*2)
	for i, code := range u16 {
		out[i*2] = byte(code >> 8)
		out[i*2+1] = byte(code)
	}
	return out
}

func padRepeat(in []byte, blockLen int) []byte {
	if len(in) == 0 {
		return nil
	}
	total := blockLen * ((len(in) + blockLen - 1) / blockLen)
	out := make([]byte, total)
	for i := range out {
		out[i] = in[i%len(in)]
	}
	return out
}

func addOneAndMod(iBuf, b []byte, v int) {
	bInt := new(big.Int).SetBytes(b)
	one := big.NewInt(1)
	mod := new(big.Int).Lsh(one, uint(v*8))
	for off := 0; off < len(iBuf); off += v {
		chunk := new(big.Int).SetBytes(iBuf[off : off+v])
		chunk.Add(chunk, bInt)
		chunk.Add(chunk, one)
		chunk.Mod(chunk, mod)
		chunkBytes := chunk.Bytes()
		clear(iBuf[off : off+v])
		copy(iBuf[off+v-len(chunkBytes):off+v], chunkBytes)
	}
}

// ParseDistinguishedName parses an X.500 DN string (e.g. "CN=Guild Hall, O=Example Ltd, C=CN")
// into a pkix.Name suitable for X.509 certificate generation and MSIX Publisher matching.
func ParseDistinguishedName(dn string) (pkix.Name, error) {
	raw := strings.TrimSpace(dn)
	if raw == "" {
		return pkix.Name{}, wrapWireError(ErrInvalidArgument, "publisher subject distinguished name is empty", nil)
	}
	var name pkix.Name
	parts := splitDNComponents(raw)
	for _, p := range parts {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			return pkix.Name{}, wrapWireError(ErrInvalidArgument, fmt.Sprintf("invalid distinguished name component %q", p), nil)
		}
		k = strings.ToUpper(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if v == "" {
			return pkix.Name{}, wrapWireError(ErrInvalidArgument, fmt.Sprintf("empty value for DN attribute %q", k), nil)
		}
		switch k {
		case "CN":
			name.CommonName = v
		case "O":
			name.Organization = append(name.Organization, v)
		case "OU":
			name.OrganizationalUnit = append(name.OrganizationalUnit, v)
		case "C":
			name.Country = append(name.Country, v)
		case "L":
			name.Locality = append(name.Locality, v)
		case "ST", "S":
			name.Province = append(name.Province, v)
		}
	}
	if name.CommonName == "" {
		return pkix.Name{}, wrapWireError(ErrInvalidArgument, "publisher subject must contain CN=", nil)
	}
	return name, nil
}

func splitDNComponents(s string) []string {
	var parts []string
	var cur strings.Builder
	inQuotes := false
	escaped := false
	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == '"' {
			inQuotes = !inQuotes
			continue
		}
		if r == ',' && !inQuotes {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return parts
}

// SelfSignedCertOptions configures GenerateSelfSignedCodeSigningCert (Dev Plan §21.7.8).
type SelfSignedCertOptions struct {
	Subject  string        // X.500 DN starting with CN= (default "CN=Guild Hall Test, O=Guild Hall")
	Validity time.Duration // default 365 days
	KeyBits  int           // default 3072 (Dev Plan §21.7.8)
	Now      time.Time     // default time.Now().UTC()
}

// GeneratedCodeSigningCert holds a newly generated X.509 code-signing certificate and private key.
type GeneratedCodeSigningCert struct {
	PrivateKey *rsa.PrivateKey
	Cert       *x509.Certificate
	CertDER    []byte
	Thumbprint string
	SHA256     string
	Subject    string
	NotBefore  time.Time
	NotAfter   time.Time
}

// GenerateSelfSignedCodeSigningCert generates an in-memory RSA X.509 code-signing certificate
// matching Dev Plan §21.7.8 (RSA 3072 default, KeyUsageDigitalSignature, ExtKeyUsageCodeSigning,
// BasicConstraints CA=false, validity 365 days).
func GenerateSelfSignedCodeSigningCert(opts SelfSignedCertOptions) (*GeneratedCodeSigningCert, error) {
	subjectStr := strings.TrimSpace(opts.Subject)
	if subjectStr == "" {
		subjectStr = "CN=Guild Hall Test, O=Guild Hall"
	}
	subj, err := ParseDistinguishedName(subjectStr)
	if err != nil {
		return nil, err
	}
	keyBits := opts.KeyBits
	if keyBits <= 0 {
		keyBits = defaultTestCertKeyBits
	}
	if keyBits < 2048 {
		return nil, wrapWireError(ErrInvalidArgument, fmt.Sprintf("code-signing key size %d must be >= 2048", keyBits), nil)
	}
	validity := opts.Validity
	if validity <= 0 {
		validity = time.Duration(defaultTestCertDays) * 24 * time.Hour
	}
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}

	priv, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return nil, fmt.Errorf("signer: generate RSA-%d key for test cert: %w", keyBits, err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, fmt.Errorf("signer: generate cert serial: %w", err)
	}

	notBefore := now.Add(-5 * time.Minute).Truncate(time.Second)
	notAfter := now.Add(validity).Truncate(time.Second)

	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               subj,
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, fmt.Errorf("signer: create self-signed code-signing cert: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("signer: parse generated code-signing cert: %w", err)
	}

	return &GeneratedCodeSigningCert{
		PrivateKey: priv,
		Cert:       cert,
		CertDER:    der,
		Thumbprint: CertThumbprintSHA1(der),
		SHA256:     CertFingerprintSHA256(der),
		Subject:    subjectStr,
		NotBefore:  notBefore,
		NotAfter:   notAfter,
	}, nil
}
