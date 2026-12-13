package devinfo

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Verify runs all guild-devinfo verification checks of Dev Plan §21.4.1 & Master Plan Part 22.11.
// It is strictly read-only and requires NO decryption key.
func Verify(ctx context.Context, opts VerifyOptions) (*VerifyReport, error) {
	if opts.RepoDir == "" {
		return nil, newCLIError(ExitUsage, "repo directory is required", nil)
	}
	info, err := os.Stat(opts.RepoDir)
	if err != nil || !info.IsDir() {
		return nil, newCLIError(ExitUsage, fmt.Sprintf("repo directory %q is not accessible", opts.RepoDir), err)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	warnDays := opts.WarnDays
	if warnDays <= 0 {
		warnDays = 30
	}
	winProvider := strings.TrimSpace(opts.WindowsProvider)
	if winProvider != "" &&
		winProvider != WindowsProviderNone &&
		winProvider != WindowsProviderSelfSignedTest &&
		winProvider != WindowsProviderLocalPFX &&
		winProvider != WindowsProviderExternal {
		return nil, newCLIError(ExitUsage, fmt.Sprintf("unknown windows provider %q", winProvider), nil)
	}

	var findings []Finding
	add := func(f Finding) {
		findings = append(findings, f)
	}

	// If --scan-range is requested, run DV012 over every blob added in the git range.
	if strings.TrimSpace(opts.ScanRange) != "" {
		rangeFindings, rErr := scanGitRange(ctx, opts.RepoDir, opts.ScanRange, runnerOrDefault(opts.Runner))
		if rErr != nil {
			return nil, rErr
		}
		findings = append(findings, rangeFindings...)
	}

	// If --match-branch is requested, verify the match branch and return report.
	if strings.TrimSpace(opts.MatchBranch) != "" {
		matchFindings, mErr := verifyMatchBranch(ctx, opts.RepoDir, opts.MatchBranch, runnerOrDefault(opts.Runner))
		if mErr != nil {
			return nil, mErr
		}
		findings = append(findings, matchFindings...)
		return finalizeReport(findings, opts.Strict), nil
	}

	// 1. Validate core required registry & key files (DV001).
	teamReg, teamFindings := loadAndValidateTeam(opts.RepoDir)
	findings = append(findings, teamFindings...)

	credsReg, credsFindings := loadAndValidateCredentials(opts.RepoDir)
	findings = append(findings, credsFindings...)

	devicesReg, devFindings := loadAndValidateDevices(opts.RepoDir)
	findings = append(findings, devFindings...)

	envsReg, envFindings := loadAndValidateEnvironments(opts.RepoDir)
	findings = append(findings, envFindings...)

	recsReg, recFindings := loadAndValidateRecipients(opts.RepoDir)
	findings = append(findings, recFindings...)

	sopsCfg, sopsFindings := loadAndValidateSOPSConfig(opts.RepoDir)
	findings = append(findings, sopsFindings...)

	// 2. Load & validate all registry/apps/*.yaml files (DV001 + DV051).
	apps, appFindings := loadAndValidateApps(opts.RepoDir)
	findings = append(findings, appFindings...)

	// 3. Walk the entire repository for:
	//    - DV012 plaintext secrets (everywhere outside .git)
	//    - DV010/DV011 SOPS encryption checks under secret prefixes
	//    - DV001 *.meta.yaml validation
	//    - DV013 match branch files if certs/ or profiles/ exist in working tree
	encryptedFilesOnDisk := make(map[string]*SOPSMetadata)
	allFilesOnDisk := make(map[string]bool)

	walkErr := filepath.WalkDir(opts.RepoDir, func(fullPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" {
			// Linked git worktrees store a `.git` file pointing at the bare mirror's worktrees dir.
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		relOS, err := filepath.Rel(opts.RepoDir, fullPath)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		allFilesOnDisk[rel] = true

		data, readErr := os.ReadFile(fullPath)
		if readErr != nil {
			return fmt.Errorf("read %s: %w", rel, readErr)
		}

		// Match directory check (if certs/ or profiles/ are present directly).
		if strings.HasPrefix(rel, "certs/") || strings.HasPrefix(rel, "profiles/") {
			base := path.Base(rel)
			if base != ".gitkeep" && base != "README.md" && base != "match_version.txt" {
				if !IsMatchEncrypted(data) {
					add(Finding{
						Code:    CodeMatchPlaintext,
						Rule:    RuleMatchPlaintext,
						Level:   LevelError,
						Path:    rel,
						Message: "file under match directory is not match-encrypted (missing OpenSSL Salted__ header)",
					})
				}
			}
			return nil
		}

		// DV012 plaintext secret scan across EVERY file in the repository.
		ptFindings := DetectPlaintextSecrets(rel, data)
		findings = append(findings, ptFindings...)

		// Validate ASC key metadata files.
		if strings.HasPrefix(rel, "apple/asc-api-keys/") && strings.HasSuffix(rel, ".meta.yaml") {
			for _, se := range ValidateASCKeyMetaYAML(data) {
				add(Finding{
					Code:    CodeSchema,
					Rule:    RuleSchema,
					Level:   LevelError,
					Path:    rel,
					Message: se,
				})
			}
			return nil
		}

		// Secret prefix encryption check (DV010 / DV011).
		if IsSecretPrefixPath(rel) {
			if IsAllowedPlainInSecretPrefix(rel) {
				return nil
			}
			if !IsSOPSFilename(rel) {
				add(Finding{
					Code:    CodeNotEncrypted,
					Rule:    RuleNotEncrypted,
					Level:   LevelError,
					Path:    rel,
					Message: "file under secret directory is not SOPS-encrypted (must end in .sops, .sops.yaml, or .sops.json)",
				})
				return nil
			}
			meta, parseFindings := ParseSOPSFile(rel, data)
			findings = append(findings, parseFindings...)
			encryptedFilesOnDisk[rel] = meta
		}
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("walk devinfo repo %s: %w", opts.RepoDir, walkErr)
	}

	// 4. Bidirectional credentials.yaml <-> encrypted files consistency (DV020, DV021).
	if credsReg != nil {
		indexedPaths := make(map[string]CredentialEntry, len(credsReg.Secrets))
		for _, entry := range credsReg.Secrets {
			indexedPaths[entry.Path] = entry
			if entry.Companion != "" {
				indexedPaths[entry.Companion] = entry
			}
			// Reverse check (DV021): every non-match entry must exist on disk.
			if entry.Kind != "apple-cert" && !strings.HasPrefix(entry.Path, "match/") {
				if !allFilesOnDisk[entry.Path] {
					add(Finding{
						Code:    CodeIndexOrphan,
						Rule:    RuleIndexOrphan,
						Level:   LevelError,
						Path:    "registry/credentials.yaml",
						Message: fmt.Sprintf("credential %q references missing file %q", entry.ID, entry.Path),
					})
				}
			}
			if entry.Companion != "" && !allFilesOnDisk[entry.Companion] {
				add(Finding{
					Code:    CodeIndexOrphan,
					Rule:    RuleIndexOrphan,
					Level:   LevelError,
					Path:    "registry/credentials.yaml",
					Message: fmt.Sprintf("credential %q references missing companion file %q", entry.ID, entry.Companion),
				})
			}
		}

		// Forward check (DV020): every encrypted secret file on disk must be listed in credentials.yaml.
		diskPaths := make([]string, 0, len(encryptedFilesOnDisk))
		for p := range encryptedFilesOnDisk {
			diskPaths = append(diskPaths, p)
		}
		sort.Strings(diskPaths)
		for _, p := range diskPaths {
			if _, listed := indexedPaths[p]; !listed {
				add(Finding{
					Code:    CodeIndexMissing,
					Rule:    RuleIndexMissing,
					Level:   LevelError,
					Path:    p,
					Message: fmt.Sprintf("encrypted secret file %q has no entry in registry/credentials.yaml", p),
				})
			}
		}
	}

	// 5. Recipients consistency: keys/recipients.yaml <-> .sops.yaml <-> every SOPS file (DV030).
	verifyRecipientsConsistency(recsReg, sopsCfg, encryptedFilesOnDisk, add)

	// 6. Expiry checks (DV040 expired, DV041 expiring; V6 Windows none/self_signed_test informational).
	verifyExpiries(teamReg, credsReg, now, warnDays, winProvider, add)

	// 7. Bundle ID / applicationId / MSIX identity uniqueness across apps (DV050).
	verifyAppIDUniqueness(apps, add)

	// 8. App cross-references (DV060 missing_ref & DV061 windows_cert_missing).
	verifyAppRefs(apps, teamReg, envsReg, credsReg, allFilesOnDisk, winProvider, add)

	// 9. Devices checks: UDID format, duplicate UDIDs, <= 100 per type per membership year (DV070).
	verifyDevices(devicesReg, add)

	// 10. Optional --app-repo cross-check (DV080).
	if strings.TrimSpace(opts.AppRepoDir) != "" {
		appRepoFindings := VerifyAppRepo(ctx, opts.AppRepoDir, apps, opts.AppKey)
		findings = append(findings, appRepoFindings...)
	}

	return finalizeReport(findings, opts.Strict), nil
}

func finalizeReport(findings []Finding, strict bool) *VerifyReport {
	if findings == nil {
		findings = []Finding{}
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Path != findings[j].Path {
			return findings[i].Path < findings[j].Path
		}
		if findings[i].Code != findings[j].Code {
			return findings[i].Code < findings[j].Code
		}
		if findings[i].Rule != findings[j].Rule {
			return findings[i].Rule < findings[j].Rule
		}
		return findings[i].Message < findings[j].Message
	})
	var summary VerifySummary
	for _, f := range findings {
		switch f.Level {
		case LevelError:
			summary.Errors++
		case LevelWarning:
			summary.Warnings++
		case LevelInfo:
			summary.Info++
		}
	}
	ok := summary.Errors == 0 && (!strict || summary.Warnings == 0)
	return &VerifyReport{
		OK:       ok,
		Findings: findings,
		Summary:  summary,
	}
}

func loadAndValidateTeam(repoDir string) (*TeamRegistry, []Finding) {
	const rel = "registry/team.yaml"
	raw, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, []Finding{{
			Code:    CodeSchema,
			Rule:    RuleSchema,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("missing or unreadable %s: %v", rel, err),
		}}
	}
	if errs := ValidateTeamYAML(raw); len(errs) > 0 {
		out := make([]Finding, 0, len(errs))
		for _, e := range errs {
			out = append(out, Finding{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: e})
		}
		return nil, out
	}
	var reg TeamRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, []Finding{{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: err.Error()}}
	}
	return &reg, nil
}

func loadAndValidateCredentials(repoDir string) (*CredentialsRegistry, []Finding) {
	const rel = "registry/credentials.yaml"
	raw, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, []Finding{{
			Code:    CodeSchema,
			Rule:    RuleSchema,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("missing or unreadable %s: %v", rel, err),
		}}
	}
	if errs := ValidateCredentialsYAML(raw); len(errs) > 0 {
		out := make([]Finding, 0, len(errs))
		for _, e := range errs {
			out = append(out, Finding{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: e})
		}
		return nil, out
	}
	var reg CredentialsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, []Finding{{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: err.Error()}}
	}
	return &reg, nil
}

func loadAndValidateDevices(repoDir string) (*DevicesRegistry, []Finding) {
	const rel = "registry/devices/apple-devices.yaml"
	raw, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, []Finding{{
			Code:    CodeSchema,
			Rule:    RuleSchema,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("missing or unreadable %s: %v", rel, err),
		}}
	}
	if errs := ValidateDevicesYAML(raw); len(errs) > 0 {
		out := make([]Finding, 0, len(errs))
		for _, e := range errs {
			out = append(out, Finding{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: e})
		}
		return nil, out
	}
	var reg DevicesRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, []Finding{{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: err.Error()}}
	}
	return &reg, nil
}

func loadAndValidateEnvironments(repoDir string) (*EnvironmentsRegistry, []Finding) {
	const rel = "registry/environments.yaml"
	raw, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, []Finding{{
			Code:    CodeSchema,
			Rule:    RuleSchema,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("missing or unreadable %s: %v", rel, err),
		}}
	}
	if errs := ValidateEnvironmentsYAML(raw); len(errs) > 0 {
		out := make([]Finding, 0, len(errs))
		for _, e := range errs {
			out = append(out, Finding{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: e})
		}
		return nil, out
	}
	var reg EnvironmentsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, []Finding{{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: err.Error()}}
	}
	return &reg, nil
}

func loadAndValidateRecipients(repoDir string) (*RecipientsRegistry, []Finding) {
	const rel = "keys/recipients.yaml"
	raw, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, []Finding{{
			Code:    CodeSchema,
			Rule:    RuleSchema,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("missing or unreadable %s: %v", rel, err),
		}}
	}
	if errs := ValidateRecipientsYAML(raw); len(errs) > 0 {
		out := make([]Finding, 0, len(errs))
		for _, e := range errs {
			out = append(out, Finding{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: e})
		}
		return nil, out
	}
	var reg RecipientsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, []Finding{{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: err.Error()}}
	}
	return &reg, nil
}

func loadAndValidateSOPSConfig(repoDir string) (*SOPSConfig, []Finding) {
	const rel = ".sops.yaml"
	raw, err := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, []Finding{{
			Code:    CodeSchema,
			Rule:    RuleSchema,
			Level:   LevelError,
			Path:    rel,
			Message: fmt.Sprintf("missing or unreadable %s: %v", rel, err),
		}}
	}
	if errs := ValidateSOPSConfigYAML(raw); len(errs) > 0 {
		out := make([]Finding, 0, len(errs))
		for _, e := range errs {
			out = append(out, Finding{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: e})
		}
		return nil, out
	}
	var cfg SOPSConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, []Finding{{Code: CodeSchema, Rule: RuleSchema, Level: LevelError, Path: rel, Message: err.Error()}}
	}
	return &cfg, nil
}

func loadAndValidateApps(repoDir string) (map[string]*AppRegistry, []Finding) {
	appsDir := filepath.Join(repoDir, "registry", "apps")
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]*AppRegistry{}, nil
		}
		return nil, []Finding{{
			Code:    CodeSchema,
			Rule:    RuleSchema,
			Level:   LevelError,
			Path:    "registry/apps",
			Message: fmt.Sprintf("cannot read registry/apps directory: %v", err),
		}}
	}

	apps := make(map[string]*AppRegistry)
	var findings []Finding
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == ".gitkeep" {
			continue
		}
		rel := "registry/apps/" + entry.Name()
		if !strings.HasSuffix(entry.Name(), ".yaml") {
			findings = append(findings, Finding{
				Code:    CodeBadKey,
				Rule:    RuleBadKey,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("app registry file %q must end with .yaml", entry.Name()),
			})
			continue
		}
		fileStem := strings.TrimSuffix(entry.Name(), ".yaml")
		if !ReAppKey.MatchString(fileStem) {
			findings = append(findings, Finding{
				Code:    CodeBadKey,
				Rule:    RuleBadKey,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("app filename %q does not match required app key pattern ^[a-z][a-z0-9-]{2,30}$", fileStem),
			})
		}

		raw, readErr := os.ReadFile(filepath.Join(appsDir, entry.Name()))
		if readErr != nil {
			findings = append(findings, Finding{
				Code:    CodeSchema,
				Rule:    RuleSchema,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("unreadable app file: %v", readErr),
			})
			continue
		}

		// Parse key first to emit DV051 explicitly for bad key / filename mismatch.
		doc, parseErr := parseYAMLMap(raw)
		if parseErr != nil {
			findings = append(findings, Finding{
				Code:    CodeSchema,
				Rule:    RuleSchema,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("invalid YAML: %v", parseErr),
			})
			continue
		}
		keyStr, hasKey := doc["key"].(string)
		keyBad := false
		if !hasKey || !ReAppKey.MatchString(keyStr) {
			findings = append(findings, Finding{
				Code:    CodeBadKey,
				Rule:    RuleBadKey,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("app key %q does not match required pattern ^[a-z][a-z0-9-]{2,30}$", keyStr),
			})
			keyBad = true
		} else if ReAppKey.MatchString(fileStem) && keyStr != fileStem {
			findings = append(findings, Finding{
				Code:    CodeBadKey,
				Rule:    RuleBadKey,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("app key %q does not match filename %q (expected %q)", keyStr, entry.Name(), fileStem),
			})
			keyBad = true
		}

		// Validate remaining schema fields (pass "" for expectedKey so we don't duplicate DV051 as DV001).
		schemaErrs := validateAppDoc(doc, "")
		for _, se := range schemaErrs {
			if keyBad && strings.HasPrefix(se, "key must match") {
				continue
			}
			findings = append(findings, Finding{
				Code:    CodeSchema,
				Rule:    RuleSchema,
				Level:   LevelError,
				Path:    rel,
				Message: se,
			})
		}

		if len(schemaErrs) == 0 && !keyBad {
			var app AppRegistry
			if err := yaml.Unmarshal(raw, &app); err == nil {
				apps[app.Key] = &app
			}
		}
	}
	return apps, findings
}

func verifyRecipientsConsistency(recsReg *RecipientsRegistry, sopsCfg *SOPSConfig, encFiles map[string]*SOPSMetadata, add func(Finding)) {
	var activeKeys []string
	if recsReg != nil {
		activeKeys = make([]string, 0, len(recsReg.Recipients))
		for _, r := range recsReg.Recipients {
			activeKeys = append(activeKeys, r.Age)
		}
		sort.Strings(activeKeys)
	}

	// Check .sops.yaml creation_rules match keys/recipients.yaml.
	if sopsCfg != nil && len(activeKeys) > 0 {
		for i, rule := range sopsCfg.CreationRules {
			ruleKeys := ParseAgeRecipientCSV(rule.Age)
			sort.Strings(ruleKeys)
			if !slices.Equal(ruleKeys, activeKeys) {
				missing, extra := diffStringSets(activeKeys, ruleKeys)
				add(Finding{
					Code:    CodeRecipientsMismatch,
					Rule:    RuleRecipientsMismatch,
					Level:   LevelError,
					Path:    ".sops.yaml",
					Message: fmt.Sprintf("creation_rules[%d] age recipients differ from keys/recipients.yaml (missing: %d, extra: %d)", i, len(missing), len(extra)),
				})
			}
		}
	}

	// Check every SOPS-encrypted file's embedded age recipients against its matching creation rule.
	if sopsCfg == nil {
		return
	}
	paths := make([]string, 0, len(encFiles))
	for p := range encFiles {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, rel := range paths {
		meta := encFiles[rel]
		if meta == nil {
			continue
		}
		rule, err := MatchCreationRule(sopsCfg, rel)
		if err != nil {
			add(Finding{
				Code:    CodeRecipientsMismatch,
				Rule:    RuleRecipientsMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("failed matching .sops.yaml creation rule: %v", err),
			})
			continue
		}
		if rule == nil {
			add(Finding{
				Code:    CodeRecipientsMismatch,
				Rule:    RuleRecipientsMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: "file does not match any creation_rule in .sops.yaml",
			})
			continue
		}
		want := ParseAgeRecipientCSV(rule.Age)
		sort.Strings(want)
		got := append([]string(nil), meta.Recipients...)
		sort.Strings(got)
		if !slices.Equal(got, want) {
			missing, extra := diffStringSets(want, got)
			add(Finding{
				Code:    CodeRecipientsMismatch,
				Rule:    RuleRecipientsMismatch,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("SOPS file recipients do not match .sops.yaml creation rule (missing: %v, extra: %v)", missing, extra),
			})
		}
	}
}

func diffStringSets(want, got []string) (missing, extra []string) {
	wantSet := make(map[string]bool, len(want))
	gotSet := make(map[string]bool, len(got))
	for _, s := range want {
		wantSet[s] = true
	}
	for _, s := range got {
		gotSet[s] = true
	}
	for _, s := range want {
		if !gotSet[s] {
			missing = append(missing, s)
		}
	}
	for _, s := range got {
		if !wantSet[s] {
			extra = append(extra, s)
		}
	}
	return missing, extra
}

func verifyExpiries(teamReg *TeamRegistry, credsReg *CredentialsRegistry, now time.Time, warnDays int, winProvider string, add func(Finding)) {
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)

	if credsReg != nil {
		for _, entry := range credsReg.Secrets {
			if entry.Expires == "" || entry.Expires == "never" {
				continue
			}
			expDate, err := ParseDate(entry.Expires)
			if err != nil {
				continue // already reported by schema check
			}
			daysLeft := int(expDate.Sub(today).Hours() / 24)

			// V6 rule (Dev Plan §21.9, Master Plan Part 20.0 R45, Part 22.12):
			// windows-test-pfx is informational only and never fails devinfo verify.
			if entry.Kind == "windows-test-pfx" {
				if daysLeft < 0 || daysLeft <= warnDays {
					add(Finding{
						Code:    CodeExpiring,
						Rule:    RuleNoProductionWinCert,
						Level:   LevelInfo,
						Path:    "registry/credentials.yaml",
						Message: fmt.Sprintf("Windows self-signed test certificate %q expires %s (%d days); informational only (no production certificate configured)", entry.ID, entry.Expires, daysLeft),
					})
				}
				continue
			}
			// If Windows provider is none or self_signed_test, production windows-pfx entries do not fail verification.
			if (winProvider == WindowsProviderNone || winProvider == WindowsProviderSelfSignedTest) &&
				(entry.Kind == "windows-pfx" || entry.Kind == "windows-pfx-props") {
				continue
			}

			if daysLeft < 0 {
				add(Finding{
					Code:    CodeExpired,
					Rule:    RuleExpired,
					Level:   LevelError,
					Path:    "registry/credentials.yaml",
					Message: fmt.Sprintf("credential %q (%s) expired on %s (%d days ago)", entry.ID, entry.Kind, entry.Expires, -daysLeft),
				})
			} else if daysLeft <= warnDays {
				add(Finding{
					Code:    CodeExpiring,
					Rule:    RuleExpiring,
					Level:   LevelWarning,
					Path:    "registry/credentials.yaml",
					Message: fmt.Sprintf("credential %q (%s) expires on %s (in %d days)", entry.ID, entry.Kind, entry.Expires, daysLeft),
				})
			}
		}
	}

	if teamReg != nil {
		for _, tm := range teamReg.Apple.Teams {
			expDate, err := ParseDate(tm.MembershipExpires)
			if err != nil {
				continue
			}
			daysLeft := int(expDate.Sub(today).Hours() / 24)
			if daysLeft < 0 {
				add(Finding{
					Code:    CodeExpired,
					Rule:    RuleExpired,
					Level:   LevelError,
					Path:    "registry/team.yaml",
					Message: fmt.Sprintf("Apple Developer Program membership for team %q expired on %s (%d days ago)", tm.TeamID, tm.MembershipExpires, -daysLeft),
				})
			} else if daysLeft <= warnDays {
				add(Finding{
					Code:    CodeExpiring,
					Rule:    RuleExpiring,
					Level:   LevelWarning,
					Path:    "registry/team.yaml",
					Message: fmt.Sprintf("Apple Developer Program membership for team %q expires on %s (in %d days)", tm.TeamID, tm.MembershipExpires, daysLeft),
				})
			}
		}
	}
}

func verifyAppIDUniqueness(apps map[string]*AppRegistry, add func(Finding)) {
	keys := make([]string, 0, len(apps))
	for k := range apps {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	bundleOwner := make(map[string]string)  // bundleID -> first app key
	androidOwner := make(map[string]string) // application_id -> first app key
	winIDOwner := make(map[string]string)   // identity_name -> first app key

	for _, k := range keys {
		app := apps[k]
		rel := "registry/apps/" + k + ".yaml"

		if app.Apple != nil {
			// Within one app, macOS may share iOS bundle ID (universal purchase per Master Plan 22.6);
			// deduplicate per app, then enforce global uniqueness across apps.
			appBundles := make(map[string]bool)
			plats := make([]string, 0, len(app.Apple.BundleIDs))
			for p := range app.Apple.BundleIDs {
				plats = append(plats, p)
			}
			sort.Strings(plats)
			for _, p := range plats {
				bid := app.Apple.BundleIDs[p]
				appBundles[bid] = true
			}
			for _, ext := range app.Apple.Extensions {
				if appBundles[ext.ID] {
					add(Finding{
						Code:    CodeDuplicateID,
						Rule:    RuleDuplicateID,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("Apple extension bundle ID %q duplicates another bundle ID in app %q", ext.ID, k),
					})
				}
				appBundles[ext.ID] = true
			}

			sortedAppBundles := make([]string, 0, len(appBundles))
			for bid := range appBundles {
				sortedAppBundles = append(sortedAppBundles, bid)
			}
			sort.Strings(sortedAppBundles)
			for _, bid := range sortedAppBundles {
				if prev, exists := bundleOwner[bid]; exists {
					add(Finding{
						Code:    CodeDuplicateID,
						Rule:    RuleDuplicateID,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("duplicate Apple bundle ID %q (already registered by app %q)", bid, prev),
					})
				} else {
					bundleOwner[bid] = k
				}
			}
		}

		if app.Android != nil {
			aid := app.Android.ApplicationID
			if prev, exists := androidOwner[aid]; exists {
				add(Finding{
					Code:    CodeDuplicateID,
					Rule:    RuleDuplicateID,
					Level:   LevelError,
					Path:    rel,
					Message: fmt.Sprintf("duplicate Android application_id %q (already registered by app %q)", aid, prev),
				})
			} else {
				androidOwner[aid] = k
			}
		}

		if app.Windows != nil {
			wid := app.Windows.IdentityName
			if prev, exists := winIDOwner[wid]; exists {
				add(Finding{
					Code:    CodeDuplicateID,
					Rule:    RuleDuplicateID,
					Level:   LevelError,
					Path:    rel,
					Message: fmt.Sprintf("duplicate Windows identity_name %q (already registered by app %q)", wid, prev),
				})
			} else {
				winIDOwner[wid] = k
			}
		}
	}
}

func verifyAppRefs(
	apps map[string]*AppRegistry,
	teamReg *TeamRegistry,
	envsReg *EnvironmentsRegistry,
	credsReg *CredentialsRegistry,
	allFiles map[string]bool,
	winProvider string,
	add func(Finding),
) {
	knownTeams := make(map[string]bool)
	if teamReg != nil {
		for _, tm := range teamReg.Apple.Teams {
			knownTeams[tm.TeamID] = true
		}
	}

	keys := make([]string, 0, len(apps))
	for k := range apps {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	hasWinApp := false
	for _, k := range keys {
		app := apps[k]
		rel := "registry/apps/" + k + ".yaml"

		if envsReg != nil {
			for _, envName := range app.Environments {
				if _, ok := envsReg.Environments[envName]; !ok {
					add(Finding{
						Code:    CodeMissingRef,
						Rule:    RuleMissingRef,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("environment %q is not defined in registry/environments.yaml", envName),
					})
				}
			}
		}

		if app.Apple != nil {
			if teamReg != nil && !knownTeams[app.Apple.TeamID] {
				add(Finding{
					Code:    CodeMissingRef,
					Rule:    RuleMissingRef,
					Level:   LevelError,
					Path:    rel,
					Message: fmt.Sprintf("apple.team_id %q is not listed in registry/team.yaml", app.Apple.TeamID),
				})
			}
			if app.Apple.APNsKey != "" && !allFiles[app.Apple.APNsKey] {
				add(Finding{
					Code:    CodeMissingRef,
					Rule:    RuleMissingRef,
					Level:   LevelError,
					Path:    rel,
					Message: fmt.Sprintf("apple.apns_key %q does not exist", app.Apple.APNsKey),
				})
			}
		}

		if app.Android != nil {
			if !allFiles[app.Android.UploadKeystore] {
				add(Finding{
					Code:    CodeMissingRef,
					Rule:    RuleMissingRef,
					Level:   LevelError,
					Path:    rel,
					Message: fmt.Sprintf("android.upload_keystore %q does not exist", app.Android.UploadKeystore),
				})
			}
			if app.Android.UploadKeystoreProps != "" && !allFiles[app.Android.UploadKeystoreProps] {
				add(Finding{
					Code:    CodeMissingRef,
					Rule:    RuleMissingRef,
					Level:   LevelError,
					Path:    rel,
					Message: fmt.Sprintf("android.upload_keystore_props %q does not exist", app.Android.UploadKeystoreProps),
				})
			}
			fbKeys := make([]string, 0, len(app.Android.Firebase))
			for fk := range app.Android.Firebase {
				fbKeys = append(fbKeys, fk)
			}
			sort.Strings(fbKeys)
			for _, fk := range fbKeys {
				fp := app.Android.Firebase[fk]
				if !allFiles[fp] {
					add(Finding{
						Code:    CodeMissingRef,
						Rule:    RuleMissingRef,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("android.firebase.%s %q does not exist", fk, fp),
					})
				}
			}
		}

		if app.Windows != nil {
			hasWinApp = true
			if app.Windows.PartnerCenter != "" && !allFiles[app.Windows.PartnerCenter] {
				add(Finding{
					Code:    CodeMissingRef,
					Rule:    RuleMissingRef,
					Level:   LevelError,
					Path:    rel,
					Message: fmt.Sprintf("windows.partner_center %q does not exist", app.Windows.PartnerCenter),
				})
			}
			if app.Windows.SigningCert != "" && !strings.HasPrefix(app.Windows.SigningMode, "token-on-node:") {
				pfxPath := app.Windows.SigningCert + ".pfx.sops"
				altPfxPath := app.Windows.SigningCert + ".sops"
				propsPath := app.Windows.SigningCert + ".sops.yaml"
				altPropsPath := app.Windows.SigningCert + "-props.sops.yaml"
				if !allFiles[pfxPath] && !allFiles[altPfxPath] {
					add(Finding{
						Code:    CodeMissingRef,
						Rule:    RuleMissingRef,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("windows.signing_cert %q missing encrypted PFX (%s)", app.Windows.SigningCert, pfxPath),
					})
				}
				if !allFiles[propsPath] && !allFiles[altPropsPath] {
					add(Finding{
						Code:    CodeMissingRef,
						Rule:    RuleMissingRef,
						Level:   LevelError,
						Path:    rel,
						Message: fmt.Sprintf("windows.signing_cert %q missing encrypted props (%s)", app.Windows.SigningCert, propsPath),
					})
				}
			} else if winProvider == WindowsProviderLocalPFX && !strings.HasPrefix(app.Windows.SigningMode, "token-on-node:") {
				add(Finding{
					Code:    CodeWindowsCertMissing,
					Rule:    RuleWindowsCertMissing,
					Level:   LevelError,
					Path:    rel,
					Message: "windows provider is local_pfx but app does not configure windows.signing_cert",
				})
			}
		}

		if app.TestAccounts != "" && !allFiles[app.TestAccounts] {
			add(Finding{
				Code:    CodeMissingRef,
				Rule:    RuleMissingRef,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("test_accounts %q does not exist", app.TestAccounts),
			})
		}
	}

	// Master Plan Part 22.11 check 10: --windows-provider self_signed_test requires a windows-test-pfx secret.
	if hasWinApp && winProvider == WindowsProviderSelfSignedTest && credsReg != nil {
		foundTestCert := false
		for _, entry := range credsReg.Secrets {
			if entry.Kind == "windows-test-pfx" && allFiles[entry.Path] {
				foundTestCert = true
				break
			}
		}
		if !foundTestCert {
			add(Finding{
				Code:    CodeWindowsCertMissing,
				Rule:    RuleWindowsCertMissing,
				Level:   LevelError,
				Path:    "registry/credentials.yaml",
				Message: "windows provider is self_signed_test but no windows-test-pfx certificate exists in devinfo",
			})
		}
	}
}

// MaxDevicesPerTypePerYear is Apple's per-device-type annual registration cap (Master Plan 22.6, Dev Plan §21.4).
const MaxDevicesPerTypePerYear = 100

func verifyDevices(devicesReg *DevicesRegistry, add func(Finding)) {
	if devicesReg == nil {
		return
	}
	const rel = "registry/devices/apple-devices.yaml"
	yearStart, _ := ParseDate(devicesReg.MembershipYearStart)

	seenUDID := make(map[string]bool, len(devicesReg.Devices))
	countByType := make(map[string]int)

	for i, dev := range devicesReg.Devices {
		if !ValidUDID(dev.UDID) {
			add(Finding{
				Code:    CodeDevice,
				Rule:    RuleDevice,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("devices[%d].udid %q is not a valid Apple UDID format", i, dev.UDID),
			})
		}
		if seenUDID[dev.UDID] {
			add(Finding{
				Code:    CodeDevice,
				Rule:    RuleDevice,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("devices[%d].udid %q is duplicated", i, dev.UDID),
			})
		}
		seenUDID[dev.UDID] = true

		// Devices count toward the current Apple membership year unless removed strictly before membership_year_start.
		countsInYear := true
		if dev.Removed != "" && !yearStart.IsZero() {
			if remDate, err := ParseDate(dev.Removed); err == nil && remDate.Before(yearStart) {
				countsInYear = false
			}
		}
		if countsInYear {
			countByType[dev.Type]++
		}
	}

	types := make([]string, 0, len(countByType))
	for t := range countByType {
		types = append(types, t)
	}
	sort.Strings(types)
	for _, t := range types {
		if countByType[t] > MaxDevicesPerTypePerYear {
			add(Finding{
				Code:    CodeDevice,
				Rule:    RuleDevice,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("device type %q has %d devices in the current membership year (limit %d)", t, countByType[t], MaxDevicesPerTypePerYear),
			})
		}
	}
}

func verifyMatchBranch(ctx context.Context, repoDir, branch string, runner CommandRunner) ([]Finding, error) {
	var findings []Finding

	// Support either a filesystem subdirectory (for fixtures) or a git branch ref.
	localDir := filepath.Join(repoDir, filepath.FromSlash(branch))
	if st, err := os.Stat(localDir); err == nil && st.IsDir() {
		walkErr := filepath.WalkDir(localDir, func(fullPath string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() {
				return err
			}
			relOS, _ := filepath.Rel(localDir, fullPath)
			rel := filepath.ToSlash(relOS)
			if !strings.HasPrefix(rel, "certs/") && !strings.HasPrefix(rel, "profiles/") {
				return nil
			}
			base := path.Base(rel)
			if base == ".gitkeep" || base == "README.md" || base == "match_version.txt" {
				return nil
			}
			data, rErr := os.ReadFile(fullPath)
			if rErr != nil {
				return rErr
			}
			if !IsMatchEncrypted(data) {
				findings = append(findings, Finding{
					Code:    CodeMatchPlaintext,
					Rule:    RuleMatchPlaintext,
					Level:   LevelError,
					Path:    rel,
					Message: "match branch file is not match-encrypted (missing OpenSSL Salted__ header)",
				})
			}
			return nil
		})
		return findings, walkErr
	}

	// Git branch inspection via runner.
	out, stderr, err := runner.Run(ctx, repoDir, nil, "git", "ls-tree", "-r", "--name-only", branch)
	if err != nil {
		return nil, newCLIError(ExitGitError, fmt.Sprintf("git ls-tree %s failed: %s", branch, strings.TrimSpace(string(stderr))), err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		rel := strings.TrimSpace(line)
		if rel == "" {
			continue
		}
		if !strings.HasPrefix(rel, "certs/") && !strings.HasPrefix(rel, "profiles/") {
			continue
		}
		base := path.Base(rel)
		if base == ".gitkeep" || base == "README.md" || base == "match_version.txt" {
			continue
		}
		blob, bErrOut, bErr := runner.Run(ctx, repoDir, nil, "git", "show", branch+":"+rel)
		if bErr != nil {
			return nil, newCLIError(ExitGitError, fmt.Sprintf("git show %s:%s failed: %s", branch, rel, strings.TrimSpace(string(bErrOut))), bErr)
		}
		if !IsMatchEncrypted(blob) {
			findings = append(findings, Finding{
				Code:    CodeMatchPlaintext,
				Rule:    RuleMatchPlaintext,
				Level:   LevelError,
				Path:    rel,
				Message: fmt.Sprintf("file on branch %q is not match-encrypted (missing OpenSSL Salted__ header)", branch),
			})
		}
	}
	return findings, nil
}

func scanGitRange(ctx context.Context, repoDir, scanRange string, runner CommandRunner) ([]Finding, error) {
	out, stderr, err := runner.Run(ctx, repoDir, nil, "git", "rev-list", "--objects", scanRange)
	if err != nil {
		return nil, newCLIError(ExitGitError, fmt.Sprintf("git rev-list %s failed: %s", scanRange, strings.TrimSpace(string(stderr))), err)
	}
	var findings []Finding
	seen := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " ", 2)
		if len(parts) < 2 {
			continue // commit or root tree object
		}
		oid := parts[0]
		objPath := strings.TrimSpace(parts[1])
		if objPath == "" || seen[oid] {
			continue
		}
		seen[oid] = true

		typOut, _, tErr := runner.Run(ctx, repoDir, nil, "git", "cat-file", "-t", oid)
		if tErr != nil || strings.TrimSpace(string(typOut)) != "blob" {
			continue
		}
		blob, _, bErr := runner.Run(ctx, repoDir, nil, "git", "cat-file", "-p", oid)
		if bErr != nil {
			continue
		}
		for _, f := range DetectPlaintextSecrets(objPath, blob) {
			f.Message = fmt.Sprintf("[history %s] %s", oid[:min(12, len(oid))], f.Message)
			findings = append(findings, f)
		}
	}
	return findings, nil
}
