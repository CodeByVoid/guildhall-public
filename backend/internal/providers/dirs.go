package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// ExecutorDirs describes the isolated mode-0700 directory tree for one (organization, executor) pair
// (Master Plan 10.4, C8; Dev Plan §16.6).
type ExecutorDirs struct {
	Root      string // $GH/providers
	OrgDir    string // $GH/providers/<org>
	ConfigDir string // $GH/providers/<org>/<executor>
	HomeDir   string // $GH/providers/<org>/<executor>/home
}

// ExecutorLaunchSpec carries everything an adapter needs to spawn an executor process with
// per-org credential isolation and a dedicated HOME (never the host user's HOME or ~/.ssh, §16.6).
//
// Secret credential values live strictly inside Secrets whose formatting/logging always returns
// "[redacted]". No GitHub token is ever included here (Dev Plan §16.6).
type ExecutorLaunchSpec struct {
	OrgID     string
	AccountID string
	Vendor    string
	Mode      ProviderMode
	Executor  string
	ConfigDir string
	HomeDir   string
	Env       map[string]string // non-secret environment variables only
	Secrets   *secrets.Secrets  // write-only/redacted credential env vars
}

// String formats ExecutorLaunchSpec with Secrets redacted.
func (s ExecutorLaunchSpec) String() string {
	return fmt.Sprintf("ExecutorLaunchSpec{OrgID:%q, AccountID:%q, Vendor:%q, Mode:%q, Executor:%q, ConfigDir:%q, HomeDir:%q, Secrets:%s}",
		s.OrgID, s.AccountID, s.Vendor, s.Mode, s.Executor, s.ConfigDir, s.HomeDir, secrets.Redacted)
}

// GoString formats ExecutorLaunchSpec with Secrets redacted.
func (s ExecutorLaunchSpec) GoString() string { return s.String() }

// LogValue emits safe non-secret metadata to slog, always redacting Secrets.
func (s ExecutorLaunchSpec) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("org_id", s.OrgID),
		slog.String("account_id", s.AccountID),
		slog.String("vendor", s.Vendor),
		slog.String("mode", string(s.Mode)),
		slog.String("executor", s.Executor),
		slog.String("config_dir", s.ConfigDir),
		slog.String("home_dir", s.HomeDir),
		slog.String("secrets", secrets.Redacted),
	)
}

// EnsureExecutorDir creates $GH/providers/<org>/<executor>/ and its dedicated home/ subdirectory,
// enforcing mode 0700 on every level so credentials remain strictly isolated per organization.
// For Codex, it ensures file-based credential storage (cli_auth_credentials_store = "file") so
// launchd-managed headless processes never hang on macOS keychain prompts (MP 10.4, Dev Plan §16.5).
func EnsureExecutorDir(providersRoot, orgID, executor string) (ExecutorDirs, error) {
	if strings.TrimSpace(providersRoot) == "" {
		return ExecutorDirs{}, newError(ErrInvalidArgument, "providers root directory is required", nil)
	}
	if err := validateDirSegment("org_id", orgID); err != nil {
		return ExecutorDirs{}, err
	}
	normExec := NormalizeExecutor(executor)
	if err := validateDirSegment("executor", normExec); err != nil {
		return ExecutorDirs{}, err
	}

	absRoot, err := filepath.Abs(providersRoot)
	if err != nil {
		return ExecutorDirs{}, fmt.Errorf("providers: abs providers dir: %w", err)
	}
	orgDir := filepath.Join(absRoot, orgID)
	cfgDir := filepath.Join(orgDir, normExec)
	homeDir := filepath.Join(cfgDir, "home")

	for _, d := range []string{absRoot, orgDir, cfgDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return ExecutorDirs{}, fmt.Errorf("providers: mkdir %s: %w", d, err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			return ExecutorDirs{}, fmt.Errorf("providers: chmod 0700 %s: %w", d, err)
		}
	}

	if normExec == "codex" {
		if err := ensureCodexFileCredStore(cfgDir); err != nil {
			return ExecutorDirs{}, err
		}
	}

	return ExecutorDirs{
		Root:      absRoot,
		OrgDir:    orgDir,
		ConfigDir: cfgDir,
		HomeDir:   homeDir,
	}, nil
}

// ensureCodexFileCredStore writes config.toml with cli_auth_credentials_store = "file" (0600)
// when no config.toml exists yet (Master Plan 10.4, Dev Plan §16.5).
func ensureCodexFileCredStore(cfgDir string) error {
	cfgPath := filepath.Join(cfgDir, "config.toml")
	if _, err := os.Stat(cfgPath); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("providers: stat codex config: %w", err)
	}
	content := []byte("# Managed by Guild Hall (Master Plan 10.4): avoid macOS keychain prompts in headless executors.\ncli_auth_credentials_store = \"file\"\n")
	if err := os.WriteFile(cfgPath, content, 0o600); err != nil {
		return fmt.Errorf("providers: write codex config.toml: %w", err)
	}
	return nil
}

// ExecutorForVendor maps a vendor or executor identifier to its canonical per-org directory name.
func ExecutorForVendor(vendor string) string {
	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "anthropic", "claude", "claude_code", "claudecode":
		return "claude"
	case "openai", "codex", "chatgpt":
		return "codex"
	case "acp":
		return "acp"
	case "hermes":
		return "hermes"
	default:
		clean := sanitizeSegment(strings.ToLower(strings.TrimSpace(vendor)))
		if clean == "" {
			return "hermes"
		}
		return clean
	}
}

// NormalizeExecutor normalizes executor backend identifiers to canonical directory names.
func NormalizeExecutor(executor string) string {
	switch strings.ToLower(strings.TrimSpace(executor)) {
	case "claude", "claude_code", "claudecode":
		return "claude"
	case "codex":
		return "codex"
	case "hermes":
		return "hermes"
	case "acp":
		return "acp"
	default:
		return strings.ToLower(strings.TrimSpace(executor))
	}
}

// BaseExecutorEnv constructs the non-secret environment variables for an executor running in dirs.
// It always sets HOME to the dedicated per-org executor home so host ~/.ssh and user keychains
// are isolated (Dev Plan §16.6).
func BaseExecutorEnv(dirs ExecutorDirs, executor string) map[string]string {
	env := map[string]string{
		"HOME":            dirs.HomeDir,
		"XDG_CONFIG_HOME": filepath.Join(dirs.HomeDir, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(dirs.HomeDir, ".cache"),
	}
	switch NormalizeExecutor(executor) {
	case "claude":
		env["CLAUDE_CONFIG_DIR"] = dirs.ConfigDir
	case "codex":
		env["CODEX_HOME"] = dirs.ConfigDir
	case "hermes":
		env["HERMES_HOME"] = dirs.ConfigDir
	default:
		env["GUILDHALL_PROVIDER_CONFIG_DIR"] = dirs.ConfigDir
	}
	return env
}

// populateSecretEnv maps an account's decrypted Secret into vendor-appropriate environment variables
// inside *secrets.Secrets (never plain env maps).
func populateSecretEnv(vendor string, mode ProviderMode, sec secrets.Secret) *secrets.Secrets {
	bag := secrets.NewSecrets(nil)
	if sec.IsEmpty() {
		return bag
	}
	// Cloud mode (Bedrock / Vertex / Azure Foundry) may store a JSON object of KEY->VALUE env vars.
	if mode == ModeCloud {
		raw := strings.TrimSpace(sec.Value())
		if strings.HasPrefix(raw, "{") {
			var kv map[string]string
			if err := json.Unmarshal([]byte(raw), &kv); err == nil && len(kv) > 0 {
				for k, v := range kv {
					if k != "" && v != "" {
						bag.Set(k, v)
					}
				}
				return bag
			}
		}
	}

	switch strings.ToLower(strings.TrimSpace(vendor)) {
	case "anthropic", "claude", "claude_code":
		if mode == ModeSubscription {
			bag.SetSecret("CLAUDE_CODE_OAUTH_TOKEN", sec)
		} else {
			bag.SetSecret("ANTHROPIC_API_KEY", sec)
		}
	case "openai", "codex":
		bag.SetSecret("OPENAI_API_KEY", sec)
	case "google", "gemini":
		bag.SetSecret("GEMINI_API_KEY", sec)
	case "openrouter":
		bag.SetSecret("OPENROUTER_API_KEY", sec)
	case "deepseek":
		bag.SetSecret("DEEPSEEK_API_KEY", sec)
	case "kimi", "moonshot":
		bag.SetSecret("MOONSHOT_API_KEY", sec)
	case "dashscope", "qwen":
		bag.SetSecret("DASHSCOPE_API_KEY", sec)
	case "xai":
		bag.SetSecret("XAI_API_KEY", sec)
	default:
		envName := strings.ToUpper(sanitizeSegment(vendor)) + "_API_KEY"
		if envName == "_API_KEY" {
			envName = "PROVIDER_API_KEY"
		}
		bag.SetSecret(envName, sec)
	}
	return bag
}

func validateDirSegment(field, val string) error {
	if val == "" || len(val) > 128 || val == "." || val == ".." {
		return newError(ErrInvalidArgument, fmt.Sprintf("%s is invalid", field), nil)
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_'
		if !ok {
			return newError(ErrInvalidArgument, fmt.Sprintf("%s contains disallowed character", field), nil)
		}
	}
	return nil
}

func sanitizeSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func mapToEnvSlice(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}
