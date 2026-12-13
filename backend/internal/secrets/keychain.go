package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
)

// Keychain coordinates matching `guildctl init` (backend/cmd/guildctl/init.go, Dev Plan §6.4).
const (
	MasterKeyService = "guildhall.master_key"
	MasterKeyAccount = "guildhall"
	MasterKeySize    = 32
)

// CommandRunner executes a subprocess and returns stdout bytes. Injected by tests so
// MacOSKeychainProvider can be tested deterministically on every OS.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// MacOSKeychainProvider loads the hub master key from the macOS login keychain via
// `security find-generic-password -s <service> -a <account> -w`.
type MacOSKeychainProvider struct {
	Service string
	Account string
	// Runner overrides exec.CommandContext for testing. If nil, invokes /usr/bin/security on darwin.
	Runner CommandRunner
}

// LoadMasterKey fetches and decodes the 32-byte master key from the macOS login keychain.
// Key bytes never appear in error strings.
func (p MacOSKeychainProvider) LoadMasterKey(ctx context.Context) ([]byte, error) {
	service := p.Service
	if service == "" {
		service = MasterKeyService
	}
	account := p.Account
	if account == "" {
		account = MasterKeyAccount
	}
	runner := p.Runner
	if runner == nil {
		if runtime.GOOS != "darwin" {
			return nil, fmt.Errorf("%w: macOS login keychain unavailable on %s", ErrKeychainLocked, runtime.GOOS)
		}
		runner = defaultSecurityRunner
	}
	out, err := runner(ctx, "security", "find-generic-password", "-s", service, "-a", account, "-w")
	if err != nil {
		ZeroBytes(out)
		// Never include stdout in errors; classify keychain lock/unavailable cleanly.
		return nil, fmt.Errorf("%w: security find-generic-password failed: %v", ErrKeychainLocked, sanitizeExecErr(err))
	}
	defer ZeroBytes(out)
	key, err := DecodeMasterKey(out)
	if err != nil {
		return nil, err
	}
	return key, nil
}

func defaultSecurityRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		ZeroBytes(stdout.Bytes())
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("%w (%s)", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

func sanitizeExecErr(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Sprintf("exit status %d", exitErr.ExitCode())
	}
	return err.Error()
}

// DecodeMasterKey decodes a 32-byte master key from base64 RawURL (written by `guildctl init`),
// standard base64, hex (64 hex chars), or raw 32 bytes.
func DecodeMasterKey(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, newError(ErrInvalidMasterKey, "master key is empty", nil)
	}
	s := string(trimmed)
	if dec, err := base64.RawURLEncoding.DecodeString(s); err == nil && len(dec) == MasterKeySize {
		return dec, nil
	}
	if dec, err := base64.StdEncoding.DecodeString(s); err == nil && len(dec) == MasterKeySize {
		return dec, nil
	}
	if dec, err := base64.RawStdEncoding.DecodeString(s); err == nil && len(dec) == MasterKeySize {
		return dec, nil
	}
	if len(s) == MasterKeySize*2 {
		if dec, err := hex.DecodeString(s); err == nil && len(dec) == MasterKeySize {
			return dec, nil
		}
	}
	if len(raw) == MasterKeySize {
		out := make([]byte, MasterKeySize)
		copy(out, raw)
		return out, nil
	}
	return nil, newError(ErrInvalidMasterKey, fmt.Sprintf("master key decoded length must be %d bytes", MasterKeySize), nil)
}

// MemoryKeychainProvider is a thread-safe in-memory KeychainProvider for tests and non-macOS CI.
// It supports toggling locked state to exercise startup-locked degraded mode and recovery via Unlock.
type MemoryKeychainProvider struct {
	mu     sync.RWMutex
	key    []byte
	locked bool
}

// NewMemoryKeychainProvider creates an unlocked MemoryKeychainProvider holding a copy of key.
func NewMemoryKeychainProvider(key []byte) *MemoryKeychainProvider {
	cp := make([]byte, len(key))
	copy(cp, key)
	return &MemoryKeychainProvider{key: cp}
}

// NewLockedMemoryKeychainProvider creates a MemoryKeychainProvider that starts locked and unlocks
// once SetLocked(false) is called (returning key).
func NewLockedMemoryKeychainProvider(key []byte) *MemoryKeychainProvider {
	cp := make([]byte, len(key))
	copy(cp, key)
	return &MemoryKeychainProvider{key: cp, locked: true}
}

// SetLocked toggles whether LoadMasterKey reports ErrKeychainLocked.
func (m *MemoryKeychainProvider) SetLocked(locked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.locked = locked
}

// SetKey replaces the key stored in m (making an independent copy).
func (m *MemoryKeychainProvider) SetKey(key []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ZeroBytes(m.key)
	m.key = make([]byte, len(key))
	copy(m.key, key)
}

// LoadMasterKey returns a copy of the stored key or ErrKeychainLocked when locked.
func (m *MemoryKeychainProvider) LoadMasterKey(_ context.Context) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.locked {
		return nil, ErrKeychainLocked
	}
	if len(m.key) != MasterKeySize {
		return nil, newError(ErrInvalidMasterKey, fmt.Sprintf("master key must be %d bytes", MasterKeySize), nil)
	}
	out := make([]byte, len(m.key))
	copy(out, m.key)
	return out, nil
}
