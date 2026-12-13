package testvault

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
)

// DefaultRotateDays is the Master Plan Part 23.17 rotation interval for test-account vaults (180 days).
const DefaultRotateDays = 180

var (
	reAppKey    = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)
	reVaultPath = regexp.MustCompile(`^test-accounts/([a-z][a-z0-9-]{2,30})\.sops\.yaml$`)
	reRotateDay = regexp.MustCompile(`^([0-9]+)d$`)
)

// VaultFileStatus summarizes verification results for one test-accounts/<app>.sops.yaml file.
type VaultFileStatus struct {
	AppKey             string   `json:"app_key"`
	Path               string   `json:"path"`
	CredentialID       string   `json:"credential_id,omitempty"`
	Encrypted          bool     `json:"encrypted"`
	Indexed            bool     `json:"indexed"`
	RecipientsMatch    bool     `json:"recipients_match"`
	ExpectedRecipients []string `json:"expected_recipients,omitempty"`
	ActualRecipients   []string `json:"actual_recipients,omitempty"`
}

// VerifyOptions configures test-account vault validation inside a devinfo repository.
type VerifyOptions struct {
	RepoDir string
	Now     time.Time
	Strict  bool
}

// VerifyReport is the structured result of validating test-accounts/ in guild-devinfo.
type VerifyReport struct {
	OK       bool              `json:"ok"`
	Vaults   []VaultFileStatus `json:"vaults"`
	Findings []devinfo.Finding `json:"findings"`
}

// CanonicalVaultPath returns "test-accounts/<appKey>.sops.yaml" after validating appKey.
func CanonicalVaultPath(appKey string) (string, error) {
	k := strings.TrimSpace(appKey)
	if !reAppKey.MatchString(k) {
		return "", fmt.Errorf("testvault: invalid app key %q (must match %s)", appKey, reAppKey.String())
	}
	return "test-accounts/" + k + ".sops.yaml", nil
}

// IsTestAccountsKind reports whether kind names a test-accounts credential entry
// (accepting both the JSON schema value "test-accounts" and Master Plan 22.7 "test_accounts").
func IsTestAccountsKind(kind string) bool {
	k := strings.ToLower(strings.TrimSpace(kind))
	return k == "test-accounts" || k == "test_accounts"
}

// VerifyRepo validates all test-accounts/<app>.sops.yaml files in a guild-devinfo repository
// without any decryption key:
//  1. Every file under test-accounts/ (except .gitkeep) must be test-accounts/<app>.sops.yaml and SOPS-encrypted.
//  2. Every vault file must have a matching registry/credentials.yaml entry (kind test-accounts / test_accounts)
//     and every test-accounts credentials.yaml entry must point to an existing vault file.
//  3. Every vault file's SOPS age recipients must exactly match the .sops.yaml creation rule and keys/recipients.yaml.
//  4. Rotation/expiry metadata (180d default per Master Plan 23.17) and optional registry/apps/<app>.yaml link are checked.
func VerifyRepo(ctx context.Context, opts VerifyOptions) (*VerifyReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.RepoDir) == "" {
		return nil, fmt.Errorf("testvault: repo directory is required")
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var findings []devinfo.Finding
	add := func(f devinfo.Finding) {
		findings = append(findings, f)
	}

	creds, credErr := loadCredentials(opts.RepoDir)
	if credErr != nil {
		add(devinfo.Finding{
			Code:    devinfo.CodeSchema,
			Rule:    devinfo.RuleSchema,
			Level:   devinfo.LevelError,
			Path:    "registry/credentials.yaml",
			Message: credErr.Error(),
		})
	}

	sopsCfg, sopsErr := loadSOPSConfig(opts.RepoDir)
	if sopsErr != nil {
		add(devinfo.Finding{
			Code:    devinfo.CodeSchema,
			Rule:    devinfo.RuleSchema,
			Level:   devinfo.LevelError,
			Path:    ".sops.yaml",
			Message: sopsErr.Error(),
		})
	}

	recips, recErr := loadRecipients(opts.RepoDir)
	if recErr != nil {
		add(devinfo.Finding{
			Code:    devinfo.CodeSchema,
			Rule:    devinfo.RuleSchema,
			Level:   devinfo.LevelError,
			Path:    "keys/recipients.yaml",
			Message: recErr.Error(),
		})
	}

	// Build registry recipients set for cross-checking .sops.yaml.
	regRecipients := make([]string, 0)
	if recips != nil {
		seen := make(map[string]bool)
		for _, r := range recips.Recipients {
			a := strings.TrimSpace(r.Age)
			if a != "" && !seen[a] {
				seen[a] = true
				regRecipients = append(regRecipients, a)
			}
		}
		sort.Strings(regRecipients)
	}

	// Index test-accounts entries in registry/credentials.yaml by path.
	credsByPath := make(map[string]devinfo.CredentialEntry)
	if creds != nil {
		for _, entry := range creds.Secrets {
			p := path.Clean(strings.TrimPrefix(entry.Path, "./"))
			if strings.HasPrefix(p, "test-accounts/") || IsTestAccountsKind(entry.Kind) {
				credsByPath[p] = entry
			}
		}
	}

	// Walk test-accounts/ directory if present.
	diskVaults := make(map[string]bool)
	var statuses []VaultFileStatus
	taDir := filepath.Join(opts.RepoDir, "test-accounts")
	if info, err := os.Stat(taDir); err == nil && info.IsDir() {
		walkErr := filepath.WalkDir(taDir, func(full string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() || !d.Type().IsRegular() {
				return nil
			}
			relOS, err := filepath.Rel(opts.RepoDir, full)
			if err != nil {
				return err
			}
			rel := filepath.ToSlash(relOS)
			if path.Base(rel) == ".gitkeep" {
				return nil
			}
			diskVaults[rel] = true

			status := VaultFileStatus{Path: rel}

			// 1. Validate canonical filename test-accounts/<app>.sops.yaml.
			m := reVaultPath.FindStringSubmatch(rel)
			if m == nil {
				if !devinfo.IsSOPSFilename(rel) {
					add(devinfo.Finding{
						Code:    devinfo.CodeNotEncrypted,
						Rule:    devinfo.RuleNotEncrypted,
						Level:   devinfo.LevelError,
						Path:    rel,
						Message: "test-account file is not SOPS-encrypted (expected test-accounts/<app-key>.sops.yaml)",
					})
				} else {
					add(devinfo.Finding{
						Code:    devinfo.CodeBadKey,
						Rule:    devinfo.RuleBadKey,
						Level:   devinfo.LevelError,
						Path:    rel,
						Message: "test-account filename must match test-accounts/<app-key>.sops.yaml",
					})
				}
				statuses = append(statuses, status)
				return nil
			}
			status.AppKey = m[1]

			// 2. Parse and verify SOPS envelope (all payload leaves encrypted, valid mac & age entries).
			raw, err := os.ReadFile(full)
			if err != nil {
				return err
			}
			meta, parseFindings := devinfo.ParseSOPSFile(rel, raw)
			findings = append(findings, parseFindings...)
			if meta != nil && len(parseFindings) == 0 {
				status.Encrypted = true
				status.ActualRecipients = append([]string(nil), meta.Recipients...)
			} else if meta != nil {
				status.ActualRecipients = append([]string(nil), meta.Recipients...)
			}

			// 3. Check credentials.yaml entry.
			if creds != nil {
				entry, ok := credsByPath[rel]
				if !ok {
					add(devinfo.Finding{
						Code:    devinfo.CodeIndexMissing,
						Rule:    devinfo.RuleIndexMissing,
						Level:   devinfo.LevelError,
						Path:    rel,
						Message: fmt.Sprintf("test-account vault %q has no entry in registry/credentials.yaml", rel),
					})
				} else {
					status.Indexed = true
					status.CredentialID = entry.ID
					if !IsTestAccountsKind(entry.Kind) {
						add(devinfo.Finding{
							Code:    devinfo.CodeSchema,
							Rule:    devinfo.RuleSchema,
							Level:   devinfo.LevelError,
							Path:    "registry/credentials.yaml",
							Message: fmt.Sprintf("credential %q for %q has kind %q (want test-accounts)", entry.ID, rel, entry.Kind),
						})
					}
					if !slices.Contains(entry.UsedBy, status.AppKey) {
						add(devinfo.Finding{
							Code:    devinfo.CodeMissingRef,
							Rule:    devinfo.RuleMissingRef,
							Level:   devinfo.LevelError,
							Path:    "registry/credentials.yaml",
							Message: fmt.Sprintf("credential %q for %q does not list app %q in used_by", entry.ID, rel, status.AppKey),
						})
					}
					verifyRotationAndExpiry(entry, rel, now, add)
				}
			}

			// 4. Verify SOPS recipients match .sops.yaml creation rule AND keys/recipients.yaml.
			expected, expErr := expectedRecipientsForPath(rel, sopsCfg, regRecipients)
			if expErr != nil {
				add(devinfo.Finding{
					Code:    devinfo.CodeRecipientsMismatch,
					Rule:    devinfo.RuleRecipientsMismatch,
					Level:   devinfo.LevelError,
					Path:    rel,
					Message: expErr.Error(),
				})
			} else {
				status.ExpectedRecipients = expected
				if meta != nil {
					if slices.Equal(meta.Recipients, expected) {
						status.RecipientsMatch = true
					} else {
						add(devinfo.Finding{
							Code:    devinfo.CodeRecipientsMismatch,
							Rule:    devinfo.RuleRecipientsMismatch,
							Level:   devinfo.LevelError,
							Path:    rel,
							Message: fmt.Sprintf("SOPS recipients on %q (%d key(s)) do not match .sops.yaml / keys/recipients.yaml (%d key(s))", rel, len(meta.Recipients), len(expected)),
						})
					}
				}
			}

			// 5. Optional cross-check against registry/apps/<app>.yaml if present.
			verifyAppLink(opts.RepoDir, status.AppKey, rel, add)

			statuses = append(statuses, status)
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("testvault: walk test-accounts: %w", walkErr)
		}
	}

	// Reverse orphan check: every test-accounts entry in credentials.yaml must exist on disk.
	var indexedKeys []string
	for p := range credsByPath {
		indexedKeys = append(indexedKeys, p)
	}
	sort.Strings(indexedKeys)
	for _, p := range indexedKeys {
		entry := credsByPath[p]
		if !diskVaults[p] {
			add(devinfo.Finding{
				Code:    devinfo.CodeIndexOrphan,
				Rule:    devinfo.RuleIndexOrphan,
				Level:   devinfo.LevelError,
				Path:    "registry/credentials.yaml",
				Message: fmt.Sprintf("test-account credential %q references missing file %q", entry.ID, p),
			})
		}
	}

	sort.Slice(statuses, func(i, j int) bool { return statuses[i].Path < statuses[j].Path })
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Path != findings[j].Path {
			return findings[i].Path < findings[j].Path
		}
		if findings[i].Code != findings[j].Code {
			return findings[i].Code < findings[j].Code
		}
		return findings[i].Message < findings[j].Message
	})

	ok := true
	for _, f := range findings {
		if f.Level == devinfo.LevelError || (opts.Strict && f.Level == devinfo.LevelWarning) {
			ok = false
			break
		}
	}

	return &VerifyReport{
		OK:       ok,
		Vaults:   statuses,
		Findings: findings,
	}, nil
}

func expectedRecipientsForPath(rel string, sopsCfg *devinfo.SOPSConfig, regRecipients []string) ([]string, error) {
	if sopsCfg == nil || len(sopsCfg.CreationRules) == 0 {
		if len(regRecipients) == 0 {
			return nil, fmt.Errorf("no .sops.yaml creation rules or keys/recipients.yaml entries available")
		}
		return regRecipients, nil
	}
	for _, rule := range sopsCfg.CreationRules {
		re, err := regexp.Compile(rule.PathRegex)
		if err != nil {
			return nil, fmt.Errorf("invalid .sops.yaml path_regex %q: %w", rule.PathRegex, err)
		}
		if !re.MatchString(rel) {
			continue
		}
		var ruleRecs []string
		seen := make(map[string]bool)
		for _, tok := range strings.Split(rule.Age, ",") {
			k := strings.TrimSpace(tok)
			if k != "" && !seen[k] {
				seen[k] = true
				ruleRecs = append(ruleRecs, k)
			}
		}
		sort.Strings(ruleRecs)
		if len(ruleRecs) == 0 {
			return nil, fmt.Errorf("matching .sops.yaml rule for %q defines no age recipients", rel)
		}
		if len(regRecipients) > 0 && !slices.Equal(ruleRecs, regRecipients) {
			return nil, fmt.Errorf(".sops.yaml recipients for %q diverge from keys/recipients.yaml", rel)
		}
		return ruleRecs, nil
	}
	return nil, fmt.Errorf("no .sops.yaml creation rule matches %q", rel)
}

func verifyRotationAndExpiry(entry devinfo.CredentialEntry, rel string, now time.Time, add func(devinfo.Finding)) {
	if exp := strings.TrimSpace(entry.Expires); exp != "" && !strings.EqualFold(exp, "never") {
		if t, err := time.Parse("2006-01-02", exp); err == nil && t.Before(now.Truncate(24*time.Hour)) {
			add(devinfo.Finding{
				Code:    devinfo.CodeExpired,
				Rule:    devinfo.RuleExpired,
				Level:   devinfo.LevelError,
				Path:    rel,
				Message: fmt.Sprintf("test-account credential %q expired on %s", entry.ID, exp),
			})
		}
	}

	rotDays := DefaultRotateDays
	if m := reRotateDay.FindStringSubmatch(strings.TrimSpace(entry.RotateEvery)); m != nil {
		if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
			rotDays = n
		}
	}
	if last := strings.TrimSpace(entry.LastRotated); last != "" {
		if t, err := time.Parse("2006-01-02", last); err == nil {
			due := t.AddDate(0, 0, rotDays)
			if due.Before(now.Truncate(24 * time.Hour)) {
				add(devinfo.Finding{
					Code:    devinfo.CodeExpiring,
					Rule:    devinfo.RuleExpiring,
					Level:   devinfo.LevelWarning,
					Path:    rel,
					Message: fmt.Sprintf("test-account credential %q rotation overdue (last rotated %s, rotate_every %dd)", entry.ID, last, rotDays),
				})
			}
		}
	}
}

func verifyAppLink(repoDir, appKey, rel string, add func(devinfo.Finding)) {
	appPath := filepath.Join(repoDir, "registry", "apps", appKey+".yaml")
	raw, err := os.ReadFile(appPath)
	if err != nil {
		return
	}
	var app devinfo.AppRegistry
	if err := yaml.Unmarshal(raw, &app); err != nil {
		return
	}
	if app.TestAccounts != "" && path.Clean(app.TestAccounts) != rel {
		add(devinfo.Finding{
			Code:    devinfo.CodeMissingRef,
			Rule:    devinfo.RuleMissingRef,
			Level:   devinfo.LevelError,
			Path:    "registry/apps/" + appKey + ".yaml",
			Message: fmt.Sprintf("app %q test_accounts points to %q instead of %q", appKey, app.TestAccounts, rel),
		})
	}
}

func loadCredentials(repoDir string) (*devinfo.CredentialsRegistry, error) {
	raw, err := os.ReadFile(filepath.Join(repoDir, "registry", "credentials.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read registry/credentials.yaml: %w", err)
	}
	var reg devinfo.CredentialsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("parse registry/credentials.yaml: %w", err)
	}
	return &reg, nil
}

func loadSOPSConfig(repoDir string) (*devinfo.SOPSConfig, error) {
	raw, err := os.ReadFile(filepath.Join(repoDir, ".sops.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read .sops.yaml: %w", err)
	}
	var cfg devinfo.SOPSConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse .sops.yaml: %w", err)
	}
	return &cfg, nil
}

func loadRecipients(repoDir string) (*devinfo.RecipientsRegistry, error) {
	raw, err := os.ReadFile(filepath.Join(repoDir, "keys", "recipients.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read keys/recipients.yaml: %w", err)
	}
	var reg devinfo.RecipientsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("parse keys/recipients.yaml: %w", err)
	}
	return &reg, nil
}
