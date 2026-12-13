package secrets

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	envelopeVersion = 1
	envelopeAlg     = "xchacha20poly1305-hkdf-sha256"
	hkdfSaltSize    = 32
	maxRefLen       = 200
	fileExt         = ".enc"
)

// Options configures a secrets Store.
type Options struct {
	// Dir is the root directory for encrypted secret files ($GH/secrets/). Created mode 0700.
	Dir string
	// Keychain loads the 32-byte master key. Defaults to MacOSKeychainProvider.
	Keychain KeychainProvider
	// Alerts receives a critical "secrets_locked" alert when the store opens in locked mode.
	Alerts AlertSink
	// Audit records lifecycle events such as secrets.unlocked (never secret values).
	Audit AuditSink
	// Logger receives operational logs (never secret values).
	Logger *slog.Logger
	// Now provides the clock for UpdatedAt timestamps (defaults to time.Now).
	Now func() time.Time
}

// Metadata describes a stored secret without exposing or requiring decryption of its contents.
// Meta works even when Store is in "secrets locked" degraded mode (Dev Plan §16.5, §16.11).
type Metadata struct {
	Ref       string
	SecretSet bool
	UpdatedAt int64 // ms UTC; 0 when SecretSet is false
}

type encryptedEnvelope struct {
	Version    int    `json:"v"`
	Algorithm  string `json:"alg"`
	Ref        string `json:"ref"`
	UpdatedAt  int64  `json:"updated_at"`
	Salt       string `json:"salt"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

// Store encrypts and stores secrets as atomic 0600 files under Dir using XChaCha20-Poly1305
// with a per-file HKDF-SHA256 subkey derived from the master key.
//
// When the keychain is locked at Open time, Store enters degraded "secrets locked" mode:
// Locked() returns true, non-secret metadata operations (Exists, Meta, List) continue working,
// and Put/Get fail with ErrLocked ("secrets_locked") until Unlock succeeds.
type Store struct {
	dir      string
	keychain KeychainProvider
	alerts   AlertSink
	audit    AuditSink
	logger   *slog.Logger
	now      func() time.Time

	mu         sync.RWMutex
	masterKey  []byte
	keyMlocked bool
	locked     bool
}

// Open initializes the secrets directory (mode 0700) and attempts to load the master key from
// opts.Keychain. If the keychain is locked or unavailable, Open succeeds in degraded locked mode,
// logs a warning, and raises a critical "secrets_locked" alert through opts.Alerts.
func Open(ctx context.Context, opts Options) (*Store, error) {
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		return nil, newError(ErrInvalidRef, "secrets directory is required", nil)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("secrets: resolve dir: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("secrets: create dir %s: %w", absDir, err)
	}
	if err := os.Chmod(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("secrets: chmod dir %s: %w", absDir, err)
	}

	kc := opts.Keychain
	if kc == nil {
		kc = MacOSKeychainProvider{}
	}
	alerts := opts.Alerts
	if alerts == nil {
		alerts = nopAlertSink{}
	}
	aud := opts.Audit
	if aud == nil {
		aud = nopAuditSink{}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}

	s := &Store{
		dir:      absDir,
		keychain: kc,
		alerts:   alerts,
		audit:    aud,
		logger:   logger,
		now:      now,
		locked:   true,
	}

	key, err := kc.LoadMasterKey(ctx)
	if err != nil {
		if errors.Is(err, ErrKeychainLocked) {
			s.logger.Warn("secrets store starting in degraded locked mode: keychain locked or unavailable")
			if aerr := s.alerts.Raise(ctx, Alert{
				Kind:      ReasonSecretsLocked,
				Severity:  "critical",
				Subject:   "secrets",
				DedupeKey: ReasonSecretsLocked,
				Detail: map[string]any{
					"state": "locked",
				},
			}); aerr != nil {
				s.logger.Warn("secrets: failed to raise secrets_locked alert", "err", aerr)
			}
			return s, nil
		}
		return nil, err
	}
	if err := s.installKey(key); err != nil {
		ZeroBytes(key)
		return nil, err
	}
	s.logger.Info("secrets store initialized and unlocked")
	return s, nil
}

// Dir returns the absolute directory storing encrypted secret files.
func (s *Store) Dir() string { return s.dir }

// Locked reports whether the store is currently in "secrets locked" degraded mode.
func (s *Store) Locked() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.locked
}

// Unlock retries loading the master key from KeychainProvider and exits degraded locked mode.
func (s *Store) Unlock(ctx context.Context) error {
	key, err := s.keychain.LoadMasterKey(ctx)
	if err != nil {
		if errors.Is(err, ErrKeychainLocked) {
			return newError(ErrLocked, "keychain is still locked or unavailable", err)
		}
		return err
	}
	s.mu.Lock()
	wasLocked := s.locked
	err = s.installKeyLocked(key)
	s.mu.Unlock()
	if err != nil {
		ZeroBytes(key)
		return err
	}
	if wasLocked {
		s.logger.Info("secrets store unlocked")
		if aerr := s.audit.Record(ctx, AuditEvent{
			Actor:  "guildhall-hub",
			Action: "secrets.unlocked",
			Target: "secrets",
			Details: map[string]any{
				"state": "unlocked",
			},
		}); aerr != nil {
			s.logger.Warn("secrets: audit unlock failed", "err", aerr)
		}
	}
	return nil
}

// Lock wipes the in-memory master key and transitions the store into locked mode.
func (s *Store) Lock() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearKeyLocked()
}

// Close wipes the in-memory master key and locks the store.
func (s *Store) Close() error {
	s.Lock()
	return nil
}

func (s *Store) installKey(key []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.installKeyLocked(key)
}

func (s *Store) installKeyLocked(key []byte) error {
	if len(key) != MasterKeySize {
		return newError(ErrInvalidMasterKey, fmt.Sprintf("master key must be %d bytes", MasterKeySize), nil)
	}
	s.clearKeyLocked()
	buf := make([]byte, MasterKeySize)
	copy(buf, key)
	ZeroBytes(key)
	s.masterKey = buf
	s.keyMlocked = tryMlock(s.masterKey)
	s.locked = false
	return nil
}

func (s *Store) clearKeyLocked() {
	if len(s.masterKey) > 0 {
		ZeroBytes(s.masterKey)
		if s.keyMlocked {
			tryMunlock(s.masterKey)
			s.keyMlocked = false
		}
		s.masterKey = nil
	}
	s.locked = true
}

func (s *Store) copyMasterKey() ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.locked || len(s.masterKey) != MasterKeySize {
		return nil, ErrLocked
	}
	out := make([]byte, MasterKeySize)
	copy(out, s.masterKey)
	return out, nil
}

// Put encrypts val under ref using XChaCha20-Poly1305 with a fresh per-file HKDF-SHA256 subkey
// and writes the envelope atomically (temp file mode 0600, fsync, rename, dir fsync).
// Fails with ErrLocked when the store is locked.
func (s *Store) Put(ctx context.Context, ref string, val Secret) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	normRef, path, err := s.resolveRefPath(ref)
	if err != nil {
		return err
	}
	if val.IsEmpty() {
		return ErrSecretRequired
	}
	masterKey, err := s.copyMasterKey()
	if err != nil {
		return err
	}
	defer ZeroBytes(masterKey)

	salt := make([]byte, hkdfSaltSize)
	if _, err := rand.Read(salt); err != nil {
		return fmt.Errorf("secrets: generate salt: %w", err)
	}
	subKey, err := deriveSubKey(masterKey, salt, normRef)
	if err != nil {
		return fmt.Errorf("secrets: derive subkey: %w", err)
	}
	defer ZeroBytes(subKey)

	aead, err := chacha20poly1305.NewX(subKey)
	if err != nil {
		return fmt.Errorf("secrets: init cipher: %w", err)
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("secrets: generate nonce: %w", err)
	}

	updatedAt := s.now().UTC().UnixMilli()
	aad := buildAAD(normRef, updatedAt)
	plain := val.Bytes()
	defer ZeroBytes(plain)
	ct := aead.Seal(nil, nonce, plain, aad)

	env := encryptedEnvelope{
		Version:    envelopeVersion,
		Algorithm:  envelopeAlg,
		Ref:        normRef,
		UpdatedAt:  updatedAt,
		Salt:       base64.RawStdEncoding.EncodeToString(salt),
		Nonce:      base64.RawStdEncoding.EncodeToString(nonce),
		Ciphertext: base64.RawStdEncoding.EncodeToString(ct),
	}
	rawJSON, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("secrets: encode envelope: %w", err)
	}
	rawJSON = append(rawJSON, '\n')

	parent := filepath.Dir(path)
	if err := mkdirAll0700(s.dir, parent); err != nil {
		return fmt.Errorf("secrets: prepare directory for %s: %w", normRef, err)
	}
	if err := atomicWriteFile0600(path, rawJSON); err != nil {
		return fmt.Errorf("secrets: write %s: %w", normRef, err)
	}
	return nil
}

// Get decrypts and returns the Secret stored at ref.
// Fails with ErrLocked when the store is locked, ErrNotFound if absent, or ErrDecryptFailed
// if authentication or ref binding fails.
func (s *Store) Get(ctx context.Context, ref string) (Secret, error) {
	if err := ctx.Err(); err != nil {
		return Secret{}, err
	}
	normRef, path, err := s.resolveRefPath(ref)
	if err != nil {
		return Secret{}, err
	}
	masterKey, err := s.copyMasterKey()
	if err != nil {
		return Secret{}, err
	}
	defer ZeroBytes(masterKey)

	env, err := readEnvelope(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Secret{}, newError(ErrNotFound, fmt.Sprintf("secret %q not found", normRef), nil)
		}
		return Secret{}, err
	}
	if env.Version != envelopeVersion || env.Algorithm != envelopeAlg {
		return Secret{}, newError(ErrDecryptFailed, fmt.Sprintf("unsupported envelope for %q", normRef), nil)
	}
	if env.Ref != normRef {
		return Secret{}, newError(ErrDecryptFailed, fmt.Sprintf("secret_ref mismatch for %q", normRef), nil)
	}

	salt, err := base64.RawStdEncoding.DecodeString(env.Salt)
	if err != nil || len(salt) != hkdfSaltSize {
		return Secret{}, newError(ErrDecryptFailed, fmt.Sprintf("corrupt salt for %q", normRef), nil)
	}
	nonce, err := base64.RawStdEncoding.DecodeString(env.Nonce)
	if err != nil || len(nonce) != chacha20poly1305.NonceSizeX {
		return Secret{}, newError(ErrDecryptFailed, fmt.Sprintf("corrupt nonce for %q", normRef), nil)
	}
	ct, err := base64.RawStdEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return Secret{}, newError(ErrDecryptFailed, fmt.Sprintf("corrupt ciphertext for %q", normRef), nil)
	}

	subKey, err := deriveSubKey(masterKey, salt, normRef)
	if err != nil {
		return Secret{}, fmt.Errorf("secrets: derive subkey: %w", err)
	}
	defer ZeroBytes(subKey)

	aead, err := chacha20poly1305.NewX(subKey)
	if err != nil {
		return Secret{}, fmt.Errorf("secrets: init cipher: %w", err)
	}
	aad := buildAAD(normRef, env.UpdatedAt)
	plain, err := aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return Secret{}, newError(ErrDecryptFailed, fmt.Sprintf("authenticate secret %q failed", normRef), nil)
	}
	defer ZeroBytes(plain)
	return NewSecretBytes(plain), nil
}

// Delete removes the encrypted secret file for ref (idempotent when already absent).
// Safe to call even while locked (for example, revoking a deactivated member's token file).
func (s *Store) Delete(ctx context.Context, ref string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, path, err := s.resolveRefPath(ref)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("secrets: delete %s: %w", ref, err)
	}
	return nil
}

// Exists reports whether an encrypted secret file exists for ref. Works even when locked.
func (s *Store) Exists(ref string) (bool, error) {
	_, path, err := s.resolveRefPath(ref)
	if err != nil {
		return false, err
	}
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("secrets: stat %s: %w", ref, err)
	}
	return !fi.IsDir(), nil
}

// Meta returns non-secret metadata (SecretSet and UpdatedAt) for ref without decrypting.
// Works even when the store is in degraded "secrets locked" mode and NEVER returns secret bytes.
func (s *Store) Meta(ref string) (Metadata, error) {
	normRef, path, err := s.resolveRefPath(ref)
	if err != nil {
		return Metadata{}, err
	}
	env, err := readEnvelope(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Metadata{Ref: normRef, SecretSet: false}, nil
		}
		return Metadata{}, err
	}
	return Metadata{
		Ref:       normRef,
		SecretSet: true,
		UpdatedAt: env.UpdatedAt,
	}, nil
}

// List returns sorted secret_ref names under prefix (or all refs if prefix is empty).
// Works even when the store is locked; returns only ref names, never secret material.
func (s *Store) List(prefix string) ([]string, error) {
	cleanPrefix := strings.Trim(prefix, "/")
	if cleanPrefix != "" {
		if _, err := ValidateRef(cleanPrefix); err != nil {
			return nil, err
		}
	}
	var refs []string
	err := filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), fileExt) {
			return nil
		}
		rel, err := filepath.Rel(s.dir, p)
		if err != nil {
			return err
		}
		ref := strings.TrimSuffix(filepath.ToSlash(rel), fileExt)
		if cleanPrefix == "" || ref == cleanPrefix || strings.HasPrefix(ref, cleanPrefix+"/") {
			refs = append(refs, ref)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("secrets: list %q: %w", prefix, err)
	}
	slices.Sort(refs)
	return refs, nil
}

// ValidateRef validates and normalizes a secret_ref path (POSIX slash-separated segments,
// no path traversal, no absolute path, safe characters only).
func ValidateRef(ref string) (string, error) {
	if ref == "" || len(ref) > maxRefLen {
		return "", newError(ErrInvalidRef, "secret_ref must be 1..200 characters", nil)
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.Contains(ref, `\`) {
		return "", newError(ErrInvalidRef, "secret_ref must be a relative slash-separated path", nil)
	}
	if strings.HasSuffix(ref, fileExt) {
		return "", newError(ErrInvalidRef, "secret_ref must not include .enc suffix", nil)
	}
	parts := strings.Split(ref, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", newError(ErrInvalidRef, "secret_ref contains empty or traversal segment", nil)
		}
		for i := 0; i < len(seg); i++ {
			c := seg[i]
			valid := (c >= 'a' && c <= 'z') ||
				(c >= 'A' && c <= 'Z') ||
				(c >= '0' && c <= '9') ||
				c == '-' || c == '_' || c == '.'
			if !valid {
				return "", newError(ErrInvalidRef, "secret_ref contains disallowed character", nil)
			}
		}
	}
	return strings.Join(parts, "/"), nil
}

func (s *Store) resolveRefPath(ref string) (string, string, error) {
	normRef, err := ValidateRef(ref)
	if err != nil {
		return "", "", err
	}
	full := filepath.Join(s.dir, filepath.FromSlash(normRef)+fileExt)
	rel, err := filepath.Rel(s.dir, full)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", "", newError(ErrInvalidRef, "secret_ref escapes secrets directory", nil)
	}
	return normRef, full, nil
}

func deriveSubKey(masterKey, salt []byte, ref string) ([]byte, error) {
	return hkdf.Key(sha256.New, masterKey, salt, "guildhall.secrets.v1|"+ref, chacha20poly1305.KeySize)
}

func buildAAD(ref string, updatedAt int64) []byte {
	return []byte("guildhall.secrets.v1|" + ref + "|" + strconv.FormatInt(updatedAt, 10))
}

func readEnvelope(path string) (encryptedEnvelope, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return encryptedEnvelope{}, err
	}
	var env encryptedEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return encryptedEnvelope{}, newError(ErrDecryptFailed, "corrupt secret envelope", err)
	}
	return env, nil
}

func mkdirAll0700(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return errors.New("directory escapes secrets root")
	}
	if rel == "." {
		return nil
	}
	cur := root
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		cur = filepath.Join(cur, seg)
		if err := os.Mkdir(cur, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := os.Chmod(cur, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// atomicWriteFile0600 writes data to a temporary file in the same directory with mode 0600,
// fsyncs the file, atomically renames it into place, and fsyncs the parent directory.
func atomicWriteFile0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".secret-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	keep = true
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}
