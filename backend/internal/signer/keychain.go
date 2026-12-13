package signer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// IdentityProvider loads the hub's X25519 age identity (`AGE-SECRET-KEY-1...`).
// Callers MUST call Zero() on the returned secrets.Secret immediately after decryption.
type IdentityProvider interface {
	LoadAgeIdentity(ctx context.Context) (secrets.Secret, error)
}

// MacOSAgeIdentityProvider reads the hub age identity from the macOS login keychain item
// (`com.guildhall.signer.age` / `hub`, with R5 fallback `guildhall.devinfo.age`).
// Key material NEVER appears in error messages.
type MacOSAgeIdentityProvider struct {
	Service string
	Account string
	Exec    ExecFunc
}

// NewMacOSAgeIdentityProvider constructs the default macOS login keychain identity reader.
func NewMacOSAgeIdentityProvider() *MacOSAgeIdentityProvider {
	return &MacOSAgeIdentityProvider{
		Service: KeychainService,
		Account: KeychainAccount,
		Exec:    DefaultExec,
	}
}

// LoadAgeIdentity invokes `security find-generic-password -s <service> -a <account> -w`.
func (p *MacOSAgeIdentityProvider) LoadAgeIdentity(ctx context.Context) (secrets.Secret, error) {
	if p.Exec == nil && runtime.GOOS != "darwin" {
		return secrets.Secret{}, wrapWireError(ErrSignerKeyUnavailable, fmt.Sprintf("macOS keychain unavailable on %s", runtime.GOOS), nil)
	}
	execFn := p.Exec
	if execFn == nil {
		execFn = DefaultExec
	}
	service := strings.TrimSpace(p.Service)
	if service == "" {
		service = KeychainService
	}
	account := strings.TrimSpace(p.Account)
	if account == "" {
		account = KeychainAccount
	}

	tryRead := func(svc string) (secrets.Secret, error) {
		out, _, err := execFn(ctx, nil, "security", "find-generic-password", "-s", svc, "-a", account, "-w")
		defer secrets.ZeroBytes(out)
		if err != nil {
			return secrets.Secret{}, err
		}
		trimmed := bytes.TrimSpace(out)
		if len(trimmed) == 0 {
			return secrets.Secret{}, errors.New("empty keychain secret")
		}
		return secrets.NewSecretBytes(trimmed), nil
	}

	sec, err := tryRead(service)
	if err == nil {
		return sec, nil
	}
	if service == KeychainService {
		if sec2, err2 := tryRead(LegacyKeychainService); err2 == nil {
			return sec2, nil
		}
	}
	return secrets.Secret{}, wrapWireError(ErrSignerKeyUnavailable, "hub age identity is unavailable in login keychain", nil)
}

// FileAgeIdentityProvider reads an age identity from a mode-0600 file (for CLI/testing).
type FileAgeIdentityProvider struct {
	Path string
}

// LoadAgeIdentity validates file permissions (must not be group/other readable) and parses
// the first non-comment `AGE-SECRET-KEY-1...` line.
func (p FileAgeIdentityProvider) LoadAgeIdentity(_ context.Context) (secrets.Secret, error) {
	clean := filepath.Clean(strings.TrimSpace(p.Path))
	if clean == "" || clean == "." {
		return secrets.Secret{}, wrapWireError(ErrSignerKeyUnavailable, "age identity file path is empty", nil)
	}
	info, err := os.Stat(clean)
	if err != nil {
		return secrets.Secret{}, wrapWireError(ErrSignerKeyUnavailable, "cannot stat age identity file", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return secrets.Secret{}, wrapWireError(ErrSignerKeyUnavailable, fmt.Sprintf("age identity file %s has overly permissive mode %04o (want 0600)", clean, info.Mode().Perm()), nil)
	}
	raw, err := os.ReadFile(clean)
	if err != nil {
		return secrets.Secret{}, wrapWireError(ErrSignerKeyUnavailable, "cannot read age identity file", err)
	}
	defer secrets.ZeroBytes(raw)

	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 || trimmed[0] == '#' {
			continue
		}
		if bytes.HasPrefix(bytes.ToUpper(trimmed), []byte("AGE-SECRET-KEY-1")) {
			return secrets.NewSecretBytes(trimmed), nil
		}
	}
	return secrets.Secret{}, wrapWireError(ErrSignerKeyUnavailable, "no AGE-SECRET-KEY-1 identity found in file", nil)
}

// MemoryAgeIdentityProvider holds an in-memory age identity for hermetic tests.
type MemoryAgeIdentityProvider struct {
	mu     sync.RWMutex
	id     secrets.Secret
	locked bool
}

// NewMemoryAgeIdentityProvider creates an unlocked in-memory identity provider.
func NewMemoryAgeIdentityProvider(id secrets.Secret) *MemoryAgeIdentityProvider {
	return &MemoryAgeIdentityProvider{id: secrets.NewSecretBytes(id.Bytes())}
}

// SetLocked toggles whether LoadAgeIdentity returns ErrSignerKeyUnavailable.
func (m *MemoryAgeIdentityProvider) SetLocked(locked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.locked = locked
}

// LoadAgeIdentity returns a fresh copy of the stored identity or ErrSignerKeyUnavailable.
func (m *MemoryAgeIdentityProvider) LoadAgeIdentity(_ context.Context) (secrets.Secret, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.locked || m.id.IsEmpty() {
		return secrets.Secret{}, ErrSignerKeyUnavailable
	}
	b := m.id.Bytes()
	defer secrets.ZeroBytes(b)
	return secrets.NewSecretBytes(b), nil
}

// Zero wipes the stored identity bytes.
func (m *MemoryAgeIdentityProvider) Zero() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.id.Zero()
}

// KeychainCleaner removes per-job temporary keychains (`guild-job-<id>.keychain-db`),
// restores user keychain search lists, and deletes job-installed provisioning profiles.
type KeychainCleaner interface {
	DeleteTempKeychain(ctx context.Context, jobID, keychainPath string, restoreSearchList []string) error
	RemoveProvisioningProfiles(ctx context.Context, profileUUIDs []string) ([]string, error)
	ListStaleKeychains(ctx context.Context) ([]string, error)
}

// MacOSKeychainCleaner implements KeychainCleaner using macOS `security` and profile directories.
type MacOSKeychainCleaner struct {
	HomeDir string
	Exec    ExecFunc
}

// NewMacOSKeychainCleaner creates a macOS KeychainCleaner rooted at homeDir.
func NewMacOSKeychainCleaner(homeDir string) *MacOSKeychainCleaner {
	if strings.TrimSpace(homeDir) == "" {
		homeDir, _ = os.UserHomeDir()
	}
	return &MacOSKeychainCleaner{
		HomeDir: homeDir,
	}
}

func (c *MacOSKeychainCleaner) execFn() ExecFunc {
	if c.Exec != nil {
		return c.Exec
	}
	return DefaultExec
}

// TempKeychainPath returns the canonical temp keychain path for jobID.
func TempKeychainPath(homeDir, jobID string) string {
	return filepath.Join(homeDir, "Library", "Keychains", fmt.Sprintf("guild-job-%s.keychain-db", jobID))
}

// DeleteTempKeychain removes a per-job keychain and restores the keychain search list if recorded.
func (c *MacOSKeychainCleaner) DeleteTempKeychain(ctx context.Context, jobID, keychainPath string, restoreSearchList []string) error {
	if c.Exec == nil && runtime.GOOS != "darwin" {
		return nil
	}
	kc := strings.TrimSpace(keychainPath)
	if kc == "" && jobID != "" && c.HomeDir != "" {
		kc = TempKeychainPath(c.HomeDir, jobID)
	}
	if kc == "" {
		return nil
	}

	var errs []error
	_, stderr, err := c.execFn()(ctx, nil, "security", "delete-keychain", kc)
	if err != nil {
		low := strings.ToLower(string(stderr))
		if !strings.Contains(low, "could not be found") && !strings.Contains(low, "no such file") && !strings.Contains(low, "errsecnosuchkeychain") {
			errs = append(errs, fmt.Errorf("security delete-keychain %s: %s (%w)", kc, strings.TrimSpace(string(stderr)), err))
		}
	}
	// Remove leftover file if still present on disk.
	if rerr := os.Remove(kc); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		errs = append(errs, rerr)
	}

	if len(restoreSearchList) > 0 {
		args := append([]string{"list-keychains", "-d", "user", "-s"}, restoreSearchList...)
		if _, sStderr, sErr := c.execFn()(ctx, nil, "security", args...); sErr != nil {
			errs = append(errs, fmt.Errorf("security list-keychains restore: %s (%w)", strings.TrimSpace(string(sStderr)), sErr))
		}
	}
	return errors.Join(errs...)
}

// RemoveProvisioningProfiles deletes recorded provisioning profile UUIDs from both Xcode profile directories.
func (c *MacOSKeychainCleaner) RemoveProvisioningProfiles(_ context.Context, profileUUIDs []string) ([]string, error) {
	if len(profileUUIDs) == 0 || strings.TrimSpace(c.HomeDir) == "" {
		return nil, nil
	}
	dirs := []string{
		filepath.Join(c.HomeDir, "Library", "MobileDevice", "Provisioning Profiles"),
		filepath.Join(c.HomeDir, "Library", "Developer", "Xcode", "UserData", "Provisioning Profiles"),
	}
	var removed []string
	var errs []error
	for _, uuid := range profileUUIDs {
		uuid = strings.TrimSpace(uuid)
		if uuid == "" || strings.ContainsAny(uuid, `/\`) || strings.Contains(uuid, "..") {
			continue
		}
		for _, dir := range dirs {
			p := filepath.Join(dir, uuid+".mobileprovision")
			if err := os.Remove(p); err == nil {
				removed = append(removed, p)
			} else if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return removed, errors.Join(errs...)
}

// ListStaleKeychains scans ~/Library/Keychains for leftover `guild-job-*.keychain-db` files.
func (c *MacOSKeychainCleaner) ListStaleKeychains(_ context.Context) ([]string, error) {
	if strings.TrimSpace(c.HomeDir) == "" {
		return nil, nil
	}
	pattern := filepath.Join(c.HomeDir, "Library", "Keychains", "guild-job-*.keychain-db")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	return matches, nil
}

// FakeKeychainCleaner records keychain and profile cleanup actions for hermetic tests.
type FakeKeychainCleaner struct {
	mu              sync.Mutex
	DeletedChains   []string
	RemovedProfiles []string
	StaleKeychains  []string
	DeleteErr       error
}

// DeleteTempKeychain records the deleted keychain path.
func (f *FakeKeychainCleaner) DeleteTempKeychain(_ context.Context, jobID, keychainPath string, _ []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.DeleteErr != nil {
		return f.DeleteErr
	}
	name := keychainPath
	if name == "" {
		name = fmt.Sprintf("guild-job-%s.keychain-db", jobID)
	}
	f.DeletedChains = append(f.DeletedChains, name)
	// Remove from StaleKeychains if present.
	filtered := f.StaleKeychains[:0]
	for _, k := range f.StaleKeychains {
		if k != name {
			filtered = append(filtered, k)
		}
	}
	f.StaleKeychains = filtered
	return nil
}

// RemoveProvisioningProfiles records removed profile UUIDs.
func (f *FakeKeychainCleaner) RemoveProvisioningProfiles(_ context.Context, profileUUIDs []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.RemovedProfiles = append(f.RemovedProfiles, profileUUIDs...)
	return append([]string(nil), profileUUIDs...), nil
}

// ListStaleKeychains returns planted stale keychain names.
func (f *FakeKeychainCleaner) ListStaleKeychains(_ context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.StaleKeychains...), nil
}
