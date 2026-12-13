package backup_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/CodeByVoid/guildhall/backend/internal/backup"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

func TestAgeEncrypterMultiRecipientAndEdgeSizes(t *testing.T) {
	ctx := context.Background()
	enc := backup.NewAgeEncrypter()

	hubKey, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatalf("GenerateAgeIdentity hub: %v", err)
	}
	breakGlassKey, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatalf("GenerateAgeIdentity breakglass: %v", err)
	}
	extraKey, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatalf("GenerateAgeIdentity extra: %v", err)
	}
	strangerKey, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatalf("GenerateAgeIdentity stranger: %v", err)
	}

	// Recipient format validation
	for _, valid := range []string{hubKey.Recipient, breakGlassKey.Recipient, extraKey.Recipient} {
		if err := enc.ValidateRecipient(valid); err != nil {
			t.Fatalf("ValidateRecipient(%s) failed: %v", valid, err)
		}
	}
	for _, bad := range []string{"", "not-an-age-key", hubKey.Identity.Value(), "age1invalidchecksum", strings.ToUpper(hubKey.Recipient)} {
		if err := enc.ValidateRecipient(bad); err == nil {
			t.Errorf("ValidateRecipient(%q) unexpectedly succeeded", bad)
		}
	}

	// Test empty, small, exact 64 KiB chunk boundary, 2x chunk boundary, and multi-chunk non-multiple.
	sizes := []int{0, 17, 65536, 131072, 150000}
	recipients := []string{hubKey.Recipient, breakGlassKey.Recipient, extraKey.Recipient}

	for _, sz := range sizes {
		plain := make([]byte, sz)
		if sz > 0 {
			if _, err := rand.Read(plain); err != nil {
				t.Fatal(err)
			}
		}
		var cipherBuf bytes.Buffer
		if err := enc.Encrypt(ctx, &cipherBuf, bytes.NewReader(plain), recipients); err != nil {
			t.Fatalf("Encrypt size=%d: %v", sz, err)
		}
		if !bytes.HasPrefix(cipherBuf.Bytes(), []byte("age-encryption.org/v1\n")) {
			t.Fatalf("missing age v1 header prefix for size=%d", sz)
		}

		// Every authorized identity (hub, break-glass, extra) must decrypt identically.
		for name, id := range map[string]secrets.Secret{
			"hub":        hubKey.Identity,
			"breakglass": breakGlassKey.Identity,
			"extra":      extraKey.Identity,
		} {
			var out bytes.Buffer
			if err := enc.Decrypt(ctx, &out, bytes.NewReader(cipherBuf.Bytes()), []secrets.Secret{id}); err != nil {
				t.Fatalf("Decrypt(size=%d, id=%s): %v", sz, name, err)
			}
			if !bytes.Equal(out.Bytes(), plain) {
				t.Fatalf("Decrypt(size=%d, id=%s) content mismatch (got %d bytes)", sz, name, out.Len())
			}
		}

		// Unrelated identity must fail.
		var strangerOut bytes.Buffer
		if err := enc.Decrypt(ctx, &strangerOut, bytes.NewReader(cipherBuf.Bytes()), []secrets.Secret{strangerKey.Identity}); err == nil {
			t.Fatalf("Decrypt(size=%d) succeeded with unrelated identity", sz)
		}
	}
}

func TestAgeEncrypterDetectsTamperingAndTruncation(t *testing.T) {
	ctx := context.Background()
	enc := backup.NewAgeEncrypter()

	hubKey, err := backup.GenerateAgeIdentity()
	if err != nil {
		t.Fatal(err)
	}
	plain := bytes.Repeat([]byte("guildhall-integrity-test-"), 4000) // ~100 KiB (>1 STREAM chunk)
	var cipherBuf bytes.Buffer
	if err := enc.Encrypt(ctx, &cipherBuf, bytes.NewReader(plain), []string{hubKey.Recipient}); err != nil {
		t.Fatal(err)
	}
	orig := cipherBuf.Bytes()

	// 1. Flip a byte in the payload.
	tamperedPayload := append([]byte(nil), orig...)
	tamperedPayload[len(tamperedPayload)-5] ^= 0xFF
	var out bytes.Buffer
	if err := enc.Decrypt(ctx, &out, bytes.NewReader(tamperedPayload), []secrets.Secret{hubKey.Identity}); err == nil {
		t.Fatal("expected tampered payload decryption to fail")
	}

	// 2. Flip a byte in the header MAC.
	tamperedHeader := append([]byte(nil), orig...)
	idx := bytes.Index(tamperedHeader, []byte("--- "))
	if idx < 0 {
		t.Fatal("header footer missing")
	}
	tamperedHeader[idx+5] = 'A'
	if tamperedHeader[idx+5] == orig[idx+5] {
		tamperedHeader[idx+5] = 'B'
	}
	out.Reset()
	if err := enc.Decrypt(ctx, &out, bytes.NewReader(tamperedHeader), []secrets.Secret{hubKey.Identity}); err == nil {
		t.Fatal("expected tampered header MAC decryption to fail")
	}

	// 3. Truncate ciphertext mid-stream.
	truncated := orig[:len(orig)-32]
	out.Reset()
	if err := enc.Decrypt(ctx, &out, bytes.NewReader(truncated), []secrets.Secret{hubKey.Identity}); err == nil {
		t.Fatal("expected truncated ciphertext decryption to fail")
	}
}
