package secrets_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

func testMasterKey(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, secrets.MasterKeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatalf("rand master key: %v", err)
	}
	return k
}

type recordingAlerts struct {
	mu     sync.Mutex
	alerts []secrets.Alert
}

func (r *recordingAlerts) Raise(_ context.Context, a secrets.Alert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alerts = append(r.alerts, a)
	return nil
}

func (r *recordingAlerts) list() []secrets.Alert {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]secrets.Alert, len(r.alerts))
	copy(out, r.alerts)
	return out
}

type recordingAudit struct {
	mu     sync.Mutex
	events []secrets.AuditEvent
}

func (r *recordingAudit) Record(_ context.Context, ev secrets.AuditEvent) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *recordingAudit) list() []secrets.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]secrets.AuditEvent, len(r.events))
	copy(out, r.events)
	return out
}

func TestSecretAndSecretsAlwaysRedact(t *testing.T) {
	const canary = "CANARY_SUPER_SECRET_KEY_9f8e7d6c5b4a"
	sec := secrets.NewSecret(canary)
	bag := secrets.NewSecrets(map[string]string{
		"ANTHROPIC_API_KEY": canary,
		"OPENAI_API_KEY":    "CANARY_SECOND_SECRET_123456",
	})

	// Test every fmt verb, String, GoString, MarshalText, MarshalJSON, and slog JSON output.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logger.Info("testing secret logging",
		"secret_val", sec,
		"secret_ptr", &sec,
		"secrets_bag", bag,
		"secrets_val", *bag,
	)

	checks := []struct {
		name string
		out  string
	}{
		{"Secret.String", sec.String()},
		{"Secret.GoString", sec.GoString()},
		{"Secret %v", fmt.Sprintf("%v", sec)},
		{"Secret %+v", fmt.Sprintf("%+v", sec)},
		{"Secret %#v", fmt.Sprintf("%#v", sec)},
		{"Secret %s", fmt.Sprintf("%s", sec)},
		{"Secret %q", fmt.Sprintf("%q", sec)},
		{"Secret %x", fmt.Sprintf("%x", sec)},
		{"Secrets.String", bag.String()},
		{"Secrets.GoString", bag.GoString()},
		{"Secrets %v", fmt.Sprintf("%v", bag)},
		{"Secrets %+v", fmt.Sprintf("%+v", bag)},
		{"Secrets %#v", fmt.Sprintf("%#v", bag)},
		{"Secrets %s", fmt.Sprintf("%s", bag)},
		{"slog JSON", logBuf.String()},
	}

	txt, err := sec.MarshalText()
	if err != nil {
		t.Fatalf("Secret.MarshalText: %v", err)
	}
	checks = append(checks, struct{ name, out string }{"Secret.MarshalText", string(txt)})

	js, err := json.Marshal(struct {
		S   secrets.Secret   `json:"s"`
		Bag *secrets.Secrets `json:"bag"`
	}{S: sec, Bag: bag})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	checks = append(checks, struct{ name, out string }{"json.Marshal", string(js)})

	bTxt, err := bag.MarshalText()
	if err != nil {
		t.Fatalf("Secrets.MarshalText: %v", err)
	}
	checks = append(checks, struct{ name, out string }{"Secrets.MarshalText", string(bTxt)})

	for _, c := range checks {
		if strings.Contains(c.out, canary) || strings.Contains(c.out, "CANARY_SECOND_SECRET") {
			t.Errorf("%s leaked canary secret: %s", c.name, c.out)
		}
		if !strings.Contains(c.out, secrets.Redacted) {
			t.Errorf("%s did not contain %q: %s", c.name, secrets.Redacted, c.out)
		}
	}

	// Explicit Value() and EnvSlice() still deliver the actual values at injection boundaries.
	if got := sec.Value(); got != canary {
		t.Fatalf("Value() = %q, want %q", got, canary)
	}
	env := bag.ApplyEnv([]string{"HOME=/tmp/x", "ANTHROPIC_API_KEY=old"})
	found := false
	for _, kv := range env {
		if kv == "ANTHROPIC_API_KEY="+canary {
			found = true
		}
		if kv == "ANTHROPIC_API_KEY=old" {
			t.Fatalf("ApplyEnv did not override existing key")
		}
	}
	if !found {
		t.Fatalf("ApplyEnv missing ANTHROPIC_API_KEY")
	}

	// Scrub protects against external errors accidentally echoing credentials.
	scrubbed := bag.Scrub("upstream error with " + canary + " inside")
	if strings.Contains(scrubbed, canary) || !strings.Contains(scrubbed, secrets.Redacted) {
		t.Fatalf("Scrub failed: %q", scrubbed)
	}

	// Zero clears raw buffers.
	sec.Zero()
	if !sec.IsEmpty() || sec.Value() != "" {
		t.Fatalf("Secret.Zero did not clear secret")
	}
	bag.Zero()
	if bag.Len() != 0 {
		t.Fatalf("Secrets.Zero did not clear map")
	}
}

func TestStorePutGetMetaDeleteAndFilePermissions(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "secrets")
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	kc := secrets.NewMemoryKeychainProvider(testMasterKey(t))

	st, err := secrets.Open(ctx, secrets.Options{
		Dir:      dir,
		Keychain: kc,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	if st.Locked() {
		t.Fatalf("expected unlocked store")
	}

	const canary = "sk-ant-canary-0123456789abcdef"
	ref := "providers/pva_01TEST"
	if err := st.Put(ctx, ref, secrets.NewSecret(canary)); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// Verify directory is 0700 and file is 0600, and ciphertext does NOT contain plaintext.
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("secrets dir perm = %04o, want 0700", perm)
	}
	encPath := filepath.Join(dir, "providers", "pva_01TEST.enc")
	fileInfo, err := os.Stat(encPath)
	if err != nil {
		t.Fatalf("stat enc file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("secret file perm = %04o, want 0600", perm)
	}
	rawDisk, err := os.ReadFile(encPath)
	if err != nil {
		t.Fatalf("read enc file: %v", err)
	}
	if strings.Contains(string(rawDisk), canary) {
		t.Fatalf("encrypted file on disk contains plaintext canary!")
	}

	// Exists & Meta
	ok, err := st.Exists(ref)
	if err != nil || !ok {
		t.Fatalf("Exists = (%v, %v), want (true, nil)", ok, err)
	}
	meta, err := st.Meta(ref)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	if !meta.SecretSet || meta.UpdatedAt != now.UnixMilli() || meta.Ref != ref {
		t.Fatalf("unexpected Meta: %+v", meta)
	}

	// Get round-trip
	got, err := st.Get(ctx, ref)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Value() != canary {
		t.Fatalf("Get value mismatch")
	}

	// List
	if err := st.Put(ctx, "tokens/feishu/mem_1", secrets.NewSecret("u-tok-1")); err != nil {
		t.Fatalf("Put second secret: %v", err)
	}
	allRefs, err := st.List("")
	if err != nil {
		t.Fatalf("List all: %v", err)
	}
	if len(allRefs) != 2 || allRefs[0] != ref || allRefs[1] != "tokens/feishu/mem_1" {
		t.Fatalf("List all = %v", allRefs)
	}
	tokRefs, err := st.List("tokens/feishu")
	if err != nil {
		t.Fatalf("List prefix: %v", err)
	}
	if len(tokRefs) != 1 || tokRefs[0] != "tokens/feishu/mem_1" {
		t.Fatalf("List prefix = %v", tokRefs)
	}

	// Tamper detection: transplanting an .enc file to another ref must fail decryption (AAD + HKDF info).
	copyPath := filepath.Join(dir, "providers", "pva_02TRANSPLANT.enc")
	if err := os.WriteFile(copyPath, rawDisk, 0o600); err != nil {
		t.Fatalf("write transplant: %v", err)
	}
	if _, err := st.Get(ctx, "providers/pva_02TRANSPLANT"); !errors.Is(err, secrets.ErrDecryptFailed) {
		t.Fatalf("transplant Get err = %v, want ErrDecryptFailed", err)
	}

	// Tamper detection: flipping a byte in ciphertext must fail authentication.
	var envMap map[string]any
	if err := json.Unmarshal(rawDisk, &envMap); err != nil {
		t.Fatalf("unmarshal env: %v", err)
	}
	ctBytes, err := base64.RawStdEncoding.DecodeString(envMap["ciphertext"].(string))
	if err != nil {
		t.Fatalf("decode ct: %v", err)
	}
	ctBytes[0] ^= 0xff
	envMap["ciphertext"] = base64.RawStdEncoding.EncodeToString(ctBytes)
	tampered, _ := json.Marshal(envMap)
	if err := os.WriteFile(encPath, tampered, 0o600); err != nil {
		t.Fatalf("write tampered: %v", err)
	}
	if _, err := st.Get(ctx, ref); !errors.Is(err, secrets.ErrDecryptFailed) {
		t.Fatalf("tampered Get err = %v, want ErrDecryptFailed", err)
	}

	// Delete & idempotent re-delete
	if err := st.Delete(ctx, ref); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := st.Delete(ctx, ref); err != nil {
		t.Fatalf("second Delete should be idempotent: %v", err)
	}
	metaAfter, err := st.Meta(ref)
	if err != nil || metaAfter.SecretSet {
		t.Fatalf("Meta after Delete = (%+v, %v), want SecretSet=false", metaAfter, err)
	}
}

func TestLockedKeychainDegradedModeAndUnlock(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "secrets")
	key := testMasterKey(t)
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	const canary = "sk-canary-survives-restart-locked-mode"

	// First boot unlocked: write a secret so we can verify non-secret reads work on next locked boot.
	kc1 := secrets.NewMemoryKeychainProvider(key)
	st1, err := secrets.Open(ctx, secrets.Options{
		Dir:      dir,
		Keychain: kc1,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := st1.Put(ctx, "providers/pva_01", secrets.NewSecret(canary)); err != nil {
		t.Fatalf("seed Put: %v", err)
	}
	_ = st1.Close()

	// Second boot with locked keychain: must start in degraded locked mode and raise alert.
	kc2 := secrets.NewLockedMemoryKeychainProvider(key)
	alerts := &recordingAlerts{}
	aud := &recordingAudit{}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	st2, err := secrets.Open(ctx, secrets.Options{
		Dir:      dir,
		Keychain: kc2,
		Alerts:   alerts,
		Audit:    aud,
		Logger:   logger,
	})
	if err != nil {
		t.Fatalf("locked Open must not fail, got: %v", err)
	}
	defer func() { _ = st2.Close() }()

	if !st2.Locked() {
		t.Fatalf("expected Locked() == true")
	}
	raised := alerts.list()
	if len(raised) != 1 || raised[0].Kind != secrets.ReasonSecretsLocked || raised[0].Severity != "critical" {
		t.Fatalf("expected critical secrets_locked alert, got %+v", raised)
	}

	// Non-secret reads must keep working while locked.
	exists, err := st2.Exists("providers/pva_01")
	if err != nil || !exists {
		t.Fatalf("Exists while locked = (%v, %v), want (true, nil)", exists, err)
	}
	meta, err := st2.Meta("providers/pva_01")
	if err != nil || !meta.SecretSet || meta.UpdatedAt != now.UnixMilli() {
		t.Fatalf("Meta while locked = (%+v, %v)", meta, err)
	}
	refs, err := st2.List("providers")
	if err != nil || len(refs) != 1 || refs[0] != "providers/pva_01" {
		t.Fatalf("List while locked = (%v, %v)", refs, err)
	}

	// Encrypt and decrypt must fail cleanly with canonical reason "secrets_locked".
	if _, err := st2.Get(ctx, "providers/pva_01"); !errors.Is(err, secrets.ErrLocked) || secrets.ReasonOf(err) != "secrets_locked" {
		t.Fatalf("Get while locked err = %v (reason=%q), want secrets_locked", err, secrets.ReasonOf(err))
	}
	if err := st2.Put(ctx, "providers/pva_02", secrets.NewSecret("new-secret")); !errors.Is(err, secrets.ErrLocked) || secrets.ReasonOf(err) != "secrets_locked" {
		t.Fatalf("Put while locked err = %v (reason=%q), want secrets_locked", err, secrets.ReasonOf(err))
	}
	if err := st2.Unlock(ctx); !errors.Is(err, secrets.ErrLocked) {
		t.Fatalf("Unlock while still locked err = %v, want ErrLocked", err)
	}

	// Admin unlocks keychain -> Unlock recovers cleanly.
	kc2.SetLocked(false)
	if err := st2.Unlock(ctx); err != nil {
		t.Fatalf("Unlock after keychain unlocked: %v", err)
	}
	if st2.Locked() {
		t.Fatalf("expected Locked() == false after Unlock")
	}
	audEvents := aud.list()
	if len(audEvents) != 1 || audEvents[0].Action != "secrets.unlocked" {
		t.Fatalf("expected secrets.unlocked audit event, got %+v", audEvents)
	}

	// Previously stored secret decrypts cleanly and new writes work.
	got, err := st2.Get(ctx, "providers/pva_01")
	if err != nil {
		t.Fatalf("Get after Unlock: %v", err)
	}
	if got.Value() != canary {
		t.Fatalf("decrypted value mismatch after Unlock")
	}
	if err := st2.Put(ctx, "providers/pva_02", secrets.NewSecret("unlocked-write-ok")); err != nil {
		t.Fatalf("Put after Unlock: %v", err)
	}
	if strings.Contains(logBuf.String(), canary) {
		t.Fatalf("canary leaked into logs: %s", logBuf.String())
	}
}

func TestMacOSKeychainProvider(t *testing.T) {
	ctx := context.Background()
	key := testMasterKey(t)
	encoded := base64.RawURLEncoding.EncodeToString(key) // exact format written by guildctl init

	var gotName string
	var gotArgs []string
	p := secrets.MacOSKeychainProvider{
		Runner: func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotName = name
			gotArgs = append([]string(nil), args...)
			return []byte(encoded + "\n"), nil
		},
	}
	loaded, err := p.LoadMasterKey(ctx)
	if err != nil {
		t.Fatalf("LoadMasterKey: %v", err)
	}
	if gotName != "security" {
		t.Fatalf("cmd = %q, want security", gotName)
	}
	wantArgs := []string{"find-generic-password", "-s", "guildhall.master_key", "-a", "guildhall", "-w"}
	if strings.Join(gotArgs, " ") != strings.Join(wantArgs, " ") {
		t.Fatalf("args = %v, want %v", gotArgs, wantArgs)
	}
	if !bytes.Equal(loaded, key) {
		t.Fatalf("loaded master key mismatch")
	}

	// Simulate locked keychain error: must wrap ErrKeychainLocked and never expose key bytes.
	lockedP := secrets.MacOSKeychainProvider{
		Runner: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(encoded), errors.New("User interaction is not allowed")
		},
	}
	_, err = lockedP.LoadMasterKey(ctx)
	if !errors.Is(err, secrets.ErrKeychainLocked) {
		t.Fatalf("locked keychain err = %v, want ErrKeychainLocked", err)
	}
	if strings.Contains(err.Error(), encoded) {
		t.Fatalf("keychain error leaked encoded master key")
	}
}

func TestValidateRefRejectsUnsafePaths(t *testing.T) {
	bad := []string{
		"",
		"/etc/passwd",
		"../escape",
		"providers/../escape",
		"providers//double",
		"providers/trailing/",
		"providers\\windows",
		"providers/foo.enc",
		"providers/space name",
		"providers/null\x00byte",
		strings.Repeat("a", 201),
	}
	for _, ref := range bad {
		if _, err := secrets.ValidateRef(ref); !errors.Is(err, secrets.ErrInvalidRef) {
			t.Errorf("ValidateRef(%q) = %v, want ErrInvalidRef", ref, err)
		}
	}
	good := []string{
		"providers/pva_01ABC",
		"tokens/feishu/mem_01XYZ",
		"github/app/guildhall-hub",
		"archive/https_token.v1",
	}
	for _, ref := range good {
		if got, err := secrets.ValidateRef(ref); err != nil || got != ref {
			t.Errorf("ValidateRef(%q) = (%q, %v), want (%q, nil)", ref, got, err, ref)
		}
	}
}

func TestStoreConcurrentAccessRace(t *testing.T) {
	ctx := context.Background()
	kc := secrets.NewMemoryKeychainProvider(testMasterKey(t))
	st, err := secrets.Open(ctx, secrets.Options{
		Dir:      filepath.Join(t.TempDir(), "secrets"),
		Keychain: kc,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ref := fmt.Sprintf("providers/pva_%02d", idx)
			for j := range 10 {
				val := fmt.Sprintf("val-%d-%d", idx, j)
				if err := st.Put(ctx, ref, secrets.NewSecret(val)); err != nil {
					t.Errorf("Put %s: %v", ref, err)
					return
				}
				got, err := st.Get(ctx, ref)
				if err != nil {
					t.Errorf("Get %s: %v", ref, err)
					return
				}
				if got.Value() != val {
					t.Errorf("Get %s = %q, want %q", ref, got.Value(), val)
				}
				if _, err := st.Meta(ref); err != nil {
					t.Errorf("Meta %s: %v", ref, err)
				}
			}
		}(i)
	}
	wg.Wait()
}
