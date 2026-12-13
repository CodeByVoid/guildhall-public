package devinfo

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// DefaultCreationRulePathRegex is the canonical .sops.yaml creation rule pattern (Dev Plan §21.3 step 9).
const DefaultCreationRulePathRegex = `^(apple|android|windows|test-accounts)/.*\.sops(\.ya?ml|\.json)?$`

// writeFileAtomic writes data to dstPath via a sibling temp file and atomic rename.
// Never uses os.RemoveAll (AGENTS.md §3).
func writeFileAtomic(dstPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create parent directory %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".devinfo-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, dstPath, err)
	}
	cleanup = false
	return nil
}

func marshalYAML(v any) ([]byte, error) {
	var buf strings.Builder
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		_ = enc.Close()
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return []byte(buf.String()), nil
}

// =========================================================================
// AppNew & AppSync
// =========================================================================

// AppNewOptions configures AppNew (scaffolding registry/apps/<key>.yaml).
type AppNewOptions struct {
	DisplayEN           string
	DisplayZhHans       string
	TeamID              string
	BundleBase          string
	Platforms           []string // e.g. ["ios", "macos", "tvos", "android", "windows"]
	Owners              []string // e.g. ["member:taylor"]
	Marketing           string   // default "0.1.0"
	Environments        []string // default ["dev", "staging", "prod"]
	Extensions          []AppExtension
	PlayAccount         string
	WindowsDistribution string // default "sideload"
	WindowsIdentity     string
}

// AppNew scaffolds and writes a valid registry/apps/<key>.yaml following STANDARD.md conventions.
func AppNew(repoDir, key string, opts AppNewOptions) (*AppRegistry, string, error) {
	if !ReAppKey.MatchString(key) {
		return nil, "", newCLIError(ExitSchemaError, fmt.Sprintf("invalid app key %q: must match ^[a-z][a-z0-9-]{2,30}$", key), nil)
	}
	rel := "registry/apps/" + key + ".yaml"
	dst := filepath.Join(repoDir, filepath.FromSlash(rel))
	if _, err := os.Stat(dst); err == nil {
		return nil, "", newCLIError(ExitPolicyRefused, fmt.Sprintf("app registry %s already exists", rel), nil)
	}

	// Read team.yaml if present to populate sensible defaults.
	var teamReg *TeamRegistry
	if rawTeam, err := os.ReadFile(filepath.Join(repoDir, "registry", "team.yaml")); err == nil {
		var tr TeamRegistry
		if yaml.Unmarshal(rawTeam, &tr) == nil {
			teamReg = &tr
		}
	}

	displayEN := strings.TrimSpace(opts.DisplayEN)
	if displayEN == "" {
		displayEN = titleFromKey(key)
	}
	displayZH := strings.TrimSpace(opts.DisplayZhHans)
	if displayZH == "" {
		displayZH = displayEN
	}

	owners := opts.Owners
	if len(owners) == 0 && teamReg != nil && len(teamReg.Contacts) > 0 {
		owners = []string{teamReg.Contacts[0].Member}
	}
	if len(owners) == 0 {
		return nil, "", newCLIError(ExitUsage, "at least one --owner (member:<id>) is required", nil)
	}

	marketing := strings.TrimSpace(opts.Marketing)
	if marketing == "" {
		marketing = "0.1.0"
	}
	envs := opts.Environments
	if len(envs) == 0 {
		envs = []string{"dev", "staging", "prod"}
	}

	platforms := opts.Platforms
	if len(platforms) == 0 {
		platforms = []string{"ios", "macos", "android", "windows"}
	}

	bundleBase := strings.TrimSpace(opts.BundleBase)
	if bundleBase == "" {
		domainRev := "com.example"
		if teamReg != nil && teamReg.TeamDomain != "" {
			domainRev = reverseDomain(teamReg.TeamDomain)
		}
		bundleBase = domainRev + "." + strings.ReplaceAll(key, "-", "")
	}

	teamID := strings.TrimSpace(opts.TeamID)
	if teamID == "" && teamReg != nil && len(teamReg.Apple.Teams) > 0 {
		teamID = teamReg.Apple.Teams[0].TeamID
	}

	appleBundles := make(map[string]string)
	var hasAndroid, hasWindows bool
	for _, p := range platforms {
		p = strings.ToLower(strings.TrimSpace(p))
		switch p {
		case "ios":
			appleBundles["ios"] = bundleBase
		case "macos":
			appleBundles["macos"] = bundleBase + ".mac"
		case "tvos":
			appleBundles["tvos"] = bundleBase + ".tv"
		case "watchos":
			appleBundles["watchos"] = bundleBase + ".watch"
		case "visionos":
			appleBundles["visionos"] = bundleBase + ".vision"
		case "android":
			hasAndroid = true
		case "windows":
			hasWindows = true
		default:
			return nil, "", newCLIError(ExitUsage, fmt.Sprintf("unknown platform %q", p), nil)
		}
	}

	app := &AppRegistry{
		Key: key,
		DisplayName: AppDisplayName{
			EN:     displayEN,
			ZhHans: displayZH,
		},
		Owners: owners,
		Versioning: AppVersioning{
			Marketing:    marketing,
			BuildCounter: key,
		},
		Environments: envs,
		PublicFields: []string{
			"key", "display_name", "apple.bundle_ids", "apple.extensions",
			"apple.capabilities", "android.application_id", "windows.identity_name", "environments",
		},
	}

	if len(appleBundles) > 0 {
		if teamID == "" {
			return nil, "", newCLIError(ExitUsage, "Apple platform selected: --team <10-char TEAM_ID> is required (or configure registry/team.yaml)", nil)
		}
		matchTypes := []string{"development", "appstore"}
		if _, hasMac := appleBundles["macos"]; hasMac {
			matchTypes = append(matchTypes, "developer_id")
		}
		app.Apple = &AppApple{
			TeamID:        teamID,
			BundleIDs:     appleBundles,
			Extensions:    opts.Extensions,
			MatchTypes:    matchTypes,
			ExportMethods: []string{"app-store-connect", "debugging"},
		}
	}

	if hasAndroid {
		app.Android = &AppAndroid{
			ApplicationID:       strings.ToLower(bundleBase),
			UploadKeystore:      fmt.Sprintf("android/keystores/%s-upload.jks.sops", key),
			UploadKeystoreProps: fmt.Sprintf("android/keystores/%s-upload.sops.yaml", key),
			PlayAppSigning:      "pending",
			PlayAccount:         opts.PlayAccount,
			PlayTrackStaging:    "internal",
		}
	}

	if hasWindows {
		winDist := strings.TrimSpace(opts.WindowsDistribution)
		if winDist == "" {
			winDist = "sideload"
		}
		winID := strings.TrimSpace(opts.WindowsIdentity)
		if winID == "" {
			orgPrefix := "Example"
			if teamReg != nil && teamReg.OrgName != "" {
				orgPrefix = pascalAlnum(teamReg.OrgName)
				if orgPrefix == "" {
					orgPrefix = "Example"
				}
			}
			winID = orgPrefix + "." + pascalAlnum(key)
		}
		app.Windows = &AppWindows{
			IdentityName: winID,
			Distribution: winDist,
		}
	}

	raw, err := marshalYAML(app)
	if err != nil {
		return nil, "", fmt.Errorf("marshal app registry: %w", err)
	}
	if errs := ValidateAppYAML(raw, key); len(errs) > 0 {
		return nil, "", newCLIError(ExitSchemaError, fmt.Sprintf("generated app registry failed schema validation: %s", strings.Join(errs, "; ")), nil)
	}

	if err := writeFileAtomic(dst, raw, 0o644); err != nil {
		return nil, "", err
	}
	return app, rel, nil
}

// AppSyncResult reports files written or checked by AppSync.
type AppSyncResult struct {
	AppKey  string   `json:"app_key"`
	Files   []string `json:"files"`
	Changed []string `json:"changed,omitempty"`
}

// AppSync generates (or checks with checkOnly=true) Config/GuildIdentity.xcconfig and
// android/app/guild-identity.gradle.kts in appRepoDir from the devinfo registry (Dev Plan §21.11.3).
func AppSync(repoDir, appRepoDir, appKey string, checkOnly bool) (*AppSyncResult, error) {
	if appRepoDir == "" {
		return nil, newCLIError(ExitUsage, "--app-repo is required", nil)
	}
	if appKey == "" {
		rawGuild, err := os.ReadFile(filepath.Join(appRepoDir, "guild.yaml"))
		if err != nil {
			return nil, newCLIError(ExitUsage, "failed reading app-repo guild.yaml (or pass --app <key>)", err)
		}
		var g GuildYAML
		if err := yaml.Unmarshal(rawGuild, &g); err != nil || g.Devinfo.App == "" {
			return nil, newCLIError(ExitSchemaError, "invalid guild.yaml: missing devinfo.app", err)
		}
		appKey = g.Devinfo.App
	}

	rawApp, err := os.ReadFile(filepath.Join(repoDir, "registry", "apps", appKey+".yaml"))
	if err != nil {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("app registry registry/apps/%s.yaml not found", appKey), err)
	}
	if errs := ValidateAppYAML(rawApp, appKey); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid app registry: %s", strings.Join(errs, "; ")), nil)
	}
	var app AppRegistry
	if err := yaml.Unmarshal(rawApp, &app); err != nil {
		return nil, err
	}

	res := &AppSyncResult{AppKey: appKey}
	writeOrCheck := func(rel string, content string) error {
		dst := filepath.Join(appRepoDir, filepath.FromSlash(rel))
		res.Files = append(res.Files, rel)
		existing, rErr := os.ReadFile(dst)
		if rErr == nil && string(existing) == content {
			return nil
		}
		res.Changed = append(res.Changed, rel)
		if checkOnly {
			return nil
		}
		return writeFileAtomic(dst, []byte(content), 0o644)
	}

	if app.Apple != nil {
		primaryBundle := app.Apple.BundleIDs["ios"]
		if primaryBundle == "" {
			// Pick first sorted platform bundle ID.
			plats := make([]string, 0, len(app.Apple.BundleIDs))
			for p := range app.Apple.BundleIDs {
				plats = append(plats, p)
			}
			sort.Strings(plats)
			primaryBundle = app.Apple.BundleIDs[plats[0]]
		}
		xcconfig := fmt.Sprintf("// Generated by `devinfo app sync` from registry/apps/%s.yaml — do not edit by hand.\nDEVELOPMENT_TEAM = %s\nPRODUCT_BUNDLE_IDENTIFIER = %s\n",
			app.Key, app.Apple.TeamID, primaryBundle)
		if err := writeOrCheck("Config/GuildIdentity.xcconfig", xcconfig); err != nil {
			return nil, err
		}
	}

	if app.Android != nil {
		gradle := fmt.Sprintf("// Generated by `devinfo app sync` from registry/apps/%s.yaml — do not edit by hand.\nandroid {\n    defaultConfig {\n        applicationId = %q\n    }\n}\n",
			app.Key, app.Android.ApplicationID)
		if err := writeOrCheck("android/app/guild-identity.gradle.kts", gradle); err != nil {
			return nil, err
		}
	}

	if checkOnly && len(res.Changed) > 0 {
		return res, newCLIError(ExitFindings, fmt.Sprintf("app identity files out of sync: %s", strings.Join(res.Changed, ", ")), nil)
	}
	return res, nil
}

// =========================================================================
// DeviceAdd & DeviceRemove
// =========================================================================

// DeviceAddOptions configures DeviceAdd.
type DeviceAddOptions struct {
	UDID  string
	Model string
	Type  string
	Name  string
	Owner string
	Now   time.Time
}

// DeviceAdd appends a device deterministically to registry/devices/apple-devices.yaml,
// enforcing UDID format, uniqueness, and Apple's 100-per-type-per-year cap (exit 7).
func DeviceAdd(repoDir string, opts DeviceAddOptions) (*DeviceEntry, error) {
	udid := strings.TrimSpace(opts.UDID)
	if !ValidUDID(udid) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid Apple UDID %q", udid), nil)
	}
	typ := strings.ToLower(strings.TrimSpace(opts.Type))
	if !slices.Contains(ValidDeviceTypes, typ) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid device type %q (allowed: %s)", opts.Type, strings.Join(ValidDeviceTypes, ", ")), nil)
	}
	if strings.TrimSpace(opts.Model) == "" || strings.TrimSpace(opts.Name) == "" {
		return nil, newCLIError(ExitUsage, "--model and --name are required", nil)
	}
	if !ReMemberRef.MatchString(opts.Owner) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid owner %q: must match ^member:[a-z0-9_-]+$", opts.Owner), nil)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	todayStr := now.UTC().Format("2006-01-02")

	devPath := filepath.Join(repoDir, "registry", "devices", "apple-devices.yaml")
	var reg DevicesRegistry
	if raw, err := os.ReadFile(devPath); err == nil {
		if errs := ValidateDevicesYAML(raw); len(errs) > 0 {
			return nil, newCLIError(ExitSchemaError, fmt.Sprintf("existing apple-devices.yaml is invalid: %s", strings.Join(errs, "; ")), nil)
		}
		if err := yaml.Unmarshal(raw, &reg); err != nil {
			return nil, err
		}
	} else if os.IsNotExist(err) {
		reg.MembershipYearStart = todayStr
	} else {
		return nil, err
	}

	yearStart, _ := ParseDate(reg.MembershipYearStart)
	typeCount := 0
	for _, d := range reg.Devices {
		if strings.EqualFold(d.UDID, udid) && d.Removed == "" {
			return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("device UDID %q is already registered", udid), nil)
		}
		if d.Type == typ {
			countsInYear := true
			if d.Removed != "" && !yearStart.IsZero() {
				if remDate, err := ParseDate(d.Removed); err == nil && remDate.Before(yearStart) {
					countsInYear = false
				}
			}
			if countsInYear {
				typeCount++
			}
		}
	}
	if typeCount >= MaxDevicesPerTypePerYear {
		return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("Apple device cap reached: type %q already has %d/%d devices in the current membership year", typ, typeCount, MaxDevicesPerTypePerYear), nil)
	}

	entry := DeviceEntry{
		UDID:  udid,
		Model: strings.TrimSpace(opts.Model),
		Type:  typ,
		Name:  strings.TrimSpace(opts.Name),
		Owner: opts.Owner,
		Added: todayStr,
	}
	reg.Devices = append(reg.Devices, entry)
	sortDevicesDeterministically(reg.Devices)

	raw, err := marshalYAML(&reg)
	if err != nil {
		return nil, err
	}
	if errs := ValidateDevicesYAML(raw); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("updated apple-devices.yaml failed schema validation: %s", strings.Join(errs, "; ")), nil)
	}
	if err := writeFileAtomic(devPath, raw, 0o644); err != nil {
		return nil, err
	}
	return &entry, nil
}

// DeviceRemoveOptions configures DeviceRemove.
type DeviceRemoveOptions struct {
	UDID  string
	Now   time.Time
	Purge bool // if true, deletes the entry instead of marking `removed: YYYY-MM-DD`
}

// DeviceRemove marks a registered device as removed (or purges it when Purge is true)
// in registry/devices/apple-devices.yaml deterministically.
func DeviceRemove(repoDir string, opts DeviceRemoveOptions) (*DeviceEntry, error) {
	udid := strings.TrimSpace(opts.UDID)
	if udid == "" {
		return nil, newCLIError(ExitUsage, "--udid is required", nil)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	todayStr := now.UTC().Format("2006-01-02")

	devPath := filepath.Join(repoDir, "registry", "devices", "apple-devices.yaml")
	raw, err := os.ReadFile(devPath)
	if err != nil {
		return nil, newCLIError(ExitSchemaError, "registry/devices/apple-devices.yaml not found", err)
	}
	if errs := ValidateDevicesYAML(raw); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("existing apple-devices.yaml is invalid: %s", strings.Join(errs, "; ")), nil)
	}
	var reg DevicesRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, err
	}

	idx := -1
	for i, d := range reg.Devices {
		if strings.EqualFold(d.UDID, udid) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, newCLIError(ExitUsage, fmt.Sprintf("device UDID %q not found in registry/devices/apple-devices.yaml", udid), nil)
	}
	if !opts.Purge && reg.Devices[idx].Removed != "" {
		return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("device UDID %q is already marked removed on %s", udid, reg.Devices[idx].Removed), nil)
	}

	removed := reg.Devices[idx]
	if opts.Purge {
		reg.Devices = append(reg.Devices[:idx], reg.Devices[idx+1:]...)
	} else {
		reg.Devices[idx].Removed = todayStr
		removed = reg.Devices[idx]
	}
	sortDevicesDeterministically(reg.Devices)

	out, err := marshalYAML(&reg)
	if err != nil {
		return nil, err
	}
	if errs := ValidateDevicesYAML(out); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("updated apple-devices.yaml failed schema validation: %s", strings.Join(errs, "; ")), nil)
	}
	if err := writeFileAtomic(devPath, out, 0o644); err != nil {
		return nil, err
	}
	return &removed, nil
}

func sortDevicesDeterministically(devs []DeviceEntry) {
	sort.Slice(devs, func(i, j int) bool {
		if devs[i].Type != devs[j].Type {
			return devs[i].Type < devs[j].Type
		}
		if devs[i].Added != devs[j].Added {
			return devs[i].Added < devs[j].Added
		}
		return devs[i].UDID < devs[j].UDID
	})
}

// =========================================================================
// SecretAdd, SecretRotate & Local Secret Policy Guard
// =========================================================================

// CheckLocalSecretPolicy refuses local decryption helpers (e.g. show-to-env)
// when running inside a hub turn/job or as the hub/signer OS user (Dev Plan §21.4, exit 7).
func CheckLocalSecretPolicy(getenv func(string) string, currentUser string) error {
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv("GUILDHALL_TURN_TOKEN") != "" || getenv("GUILDHALL_JOB_ID") != "" {
		return newCLIError(ExitPolicyRefused, "local secret display is refused inside a Guild Hall turn or build job", nil)
	}
	if currentUser == "" {
		if u, err := user.Current(); err == nil {
			currentUser = u.Username
		}
	}
	if currentUser == "guildhall" || currentUser == "guildsign" {
		return newCLIError(ExitPolicyRefused, fmt.Sprintf("local secret display is refused for hub OS user %q", currentUser), nil)
	}
	return nil
}

// SecretAddOptions configures SecretAdd.
type SecretAddOptions struct {
	RepoDir     string
	ID          string
	Kind        string
	Path        string // optional: derived from ID + Kind if empty
	InputFile   string // mutually exclusive with InputBytes
	InputBytes  []byte // e.g. from stdin
	YAMLKey     string // optional: wraps raw InputBytes into YAML `{YAMLKey: value}`
	Owner       string
	Expires     string   // "never" or YYYY-MM-DD
	RotateEvery string   // "never" or <N>d
	UsedBy      []string // app keys or ["*"]
	Now         time.Time
	Runner      CommandRunner
}

// SecretAdd encrypts a secret via sops (using .sops.yaml creation rules) and registers
// it in registry/credentials.yaml. Plaintext bytes are passed via stdin and never logged or placed in argv.
func SecretAdd(ctx context.Context, opts SecretAddOptions) (*CredentialEntry, error) {
	if opts.RepoDir == "" {
		return nil, newCLIError(ExitUsage, "repo directory is required", nil)
	}
	if !slices.Contains(ValidCredentialKinds, opts.Kind) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid credential kind %q", opts.Kind), nil)
	}
	if opts.Kind == "apple-cert" {
		return nil, newCLIError(ExitUsage, "apple-cert entries are managed by fastlane match, not secret add", nil)
	}
	if !ReMemberRef.MatchString(opts.Owner) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid owner %q: must match ^member:[a-z0-9_-]+$", opts.Owner), nil)
	}
	expires := strings.TrimSpace(opts.Expires)
	if expires == "" {
		expires = "never"
	}
	if expires != "never" {
		if _, err := ParseDate(expires); err != nil {
			return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid --expires %q: expected \"never\" or YYYY-MM-DD", expires), err)
		}
	}
	rotateEvery := strings.TrimSpace(opts.RotateEvery)
	if rotateEvery == "" {
		rotateEvery = "never"
	}
	if !ReRotateEvery.MatchString(rotateEvery) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid --rotate-every %q: expected \"never\" or <N>d", rotateEvery), nil)
	}
	if len(opts.UsedBy) == 0 {
		return nil, newCLIError(ExitUsage, "--used-by is required (app keys or \"*\")", nil)
	}
	for _, u := range opts.UsedBy {
		if u != "*" && !ReAppKey.MatchString(u) {
			return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid --used-by entry %q", u), nil)
		}
	}

	relPath := strings.TrimPrefix(path.Clean(strings.TrimSpace(opts.Path)), "./")
	id := strings.TrimSpace(opts.ID)
	if relPath == "." || relPath == "" {
		if id == "" {
			return nil, newCLIError(ExitUsage, "either path or --id is required", nil)
		}
		relPath = defaultSecretPathForKind(id, opts.Kind)
	}
	if id == "" {
		id = deriveSecretIDFromPath(relPath)
	}
	if !ReCredentialID.MatchString(id) {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid secret id %q", id), nil)
	}
	if !IsSecretPrefixPath(relPath) || !IsSOPSFilename(relPath) {
		return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("secret path %q must be under apple/, android/, windows/, or test-accounts/ and end with .sops, .sops.yaml, or .sops.json", relPath), nil)
	}

	sopsCfg, sopsFindings := loadAndValidateSOPSConfig(opts.RepoDir)
	if len(sopsFindings) > 0 || sopsCfg == nil {
		return nil, newCLIError(ExitSchemaError, "valid .sops.yaml is required before encrypting secrets", nil)
	}
	rule, err := MatchCreationRule(sopsCfg, relPath)
	if err != nil {
		return nil, newCLIError(ExitSchemaError, "failed evaluating .sops.yaml rules", err)
	}
	if rule == nil {
		return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("secret path %q does not match any creation_rule in .sops.yaml", relPath), nil)
	}

	credsPath := filepath.Join(opts.RepoDir, "registry", "credentials.yaml")
	var creds CredentialsRegistry
	if raw, err := os.ReadFile(credsPath); err == nil {
		if errs := ValidateCredentialsYAML(raw); len(errs) > 0 {
			return nil, newCLIError(ExitSchemaError, fmt.Sprintf("existing credentials.yaml is invalid: %s", strings.Join(errs, "; ")), nil)
		}
		if err := yaml.Unmarshal(raw, &creds); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	for _, existing := range creds.Secrets {
		if existing.ID == id {
			return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("credential id %q already exists; use secret rotate instead", id), nil)
		}
		if existing.Path == relPath {
			return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("credential path %q already exists; use secret rotate instead", relPath), nil)
		}
	}
	dstFile := filepath.Join(opts.RepoDir, filepath.FromSlash(relPath))
	if _, err := os.Stat(dstFile); err == nil {
		return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("encrypted file %q already exists on disk; use secret rotate instead", relPath), nil)
	}

	plaintext, err := loadSecretPayload(opts.InputFile, opts.InputBytes, opts.YAMLKey)
	if err != nil {
		return nil, err
	}

	encrypted, err := runSOPSEncrypt(ctx, opts.RepoDir, relPath, plaintext, runnerOrDefault(opts.Runner))
	if err != nil {
		return nil, err
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	todayStr := now.UTC().Format("2006-01-02")

	entry := CredentialEntry{
		ID:          id,
		Kind:        opts.Kind,
		Path:        relPath,
		Owner:       opts.Owner,
		Created:     todayStr,
		Expires:     expires,
		RotateEvery: rotateEvery,
		UsedBy:      append([]string(nil), opts.UsedBy...),
		LastRotated: todayStr,
	}
	creds.Secrets = append(creds.Secrets, entry)
	sort.Slice(creds.Secrets, func(i, j int) bool {
		return creds.Secrets[i].ID < creds.Secrets[j].ID
	})

	credsBytes, err := marshalYAML(&creds)
	if err != nil {
		return nil, err
	}
	if errs := ValidateCredentialsYAML(credsBytes); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("updated credentials.yaml failed schema validation: %s", strings.Join(errs, "; ")), nil)
	}

	if err := writeFileAtomic(dstFile, encrypted, 0o644); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(credsPath, credsBytes, 0o644); err != nil {
		return nil, err
	}
	return &entry, nil
}

// SecretRotateOptions configures SecretRotate.
type SecretRotateOptions struct {
	RepoDir    string
	Target     string // either credential id or repo-relative path
	InputFile  string
	InputBytes []byte
	YAMLKey    string
	Expires    string // optional: if non-empty, updates expires
	Now        time.Time
	Runner     CommandRunner
}

// SecretRotate re-encrypts an existing secret via sops and updates last_rotated (and expires)
// in registry/credentials.yaml.
func SecretRotate(ctx context.Context, opts SecretRotateOptions) (*CredentialEntry, error) {
	if opts.RepoDir == "" || strings.TrimSpace(opts.Target) == "" {
		return nil, newCLIError(ExitUsage, "repo directory and secret target (id or path) are required", nil)
	}
	credsPath := filepath.Join(opts.RepoDir, "registry", "credentials.yaml")
	rawCreds, err := os.ReadFile(credsPath)
	if err != nil {
		return nil, newCLIError(ExitSchemaError, "registry/credentials.yaml not found", err)
	}
	if errs := ValidateCredentialsYAML(rawCreds); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("existing credentials.yaml is invalid: %s", strings.Join(errs, "; ")), nil)
	}
	var creds CredentialsRegistry
	if err := yaml.Unmarshal(rawCreds, &creds); err != nil {
		return nil, err
	}

	target := strings.TrimPrefix(path.Clean(strings.TrimSpace(opts.Target)), "./")
	idx := -1
	for i, c := range creds.Secrets {
		if c.ID == target || c.Path == target {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, newCLIError(ExitUsage, fmt.Sprintf("secret %q not found in registry/credentials.yaml", opts.Target), nil)
	}
	entry := &creds.Secrets[idx]
	if entry.Kind == "apple-cert" {
		return nil, newCLIError(ExitPolicyRefused, "apple-cert entries are rotated via fastlane match, not secret rotate", nil)
	}

	if strings.TrimSpace(opts.Expires) != "" {
		exp := strings.TrimSpace(opts.Expires)
		if exp != "never" {
			if _, err := ParseDate(exp); err != nil {
				return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid --expires %q: expected \"never\" or YYYY-MM-DD", exp), err)
			}
		}
		entry.Expires = exp
	}

	sopsCfg, sopsFindings := loadAndValidateSOPSConfig(opts.RepoDir)
	if len(sopsFindings) > 0 || sopsCfg == nil {
		return nil, newCLIError(ExitSchemaError, "valid .sops.yaml is required before rotating secrets", nil)
	}
	rule, err := MatchCreationRule(sopsCfg, entry.Path)
	if err != nil || rule == nil {
		return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("secret path %q does not match any creation_rule in .sops.yaml", entry.Path), err)
	}

	plaintext, err := loadSecretPayload(opts.InputFile, opts.InputBytes, opts.YAMLKey)
	if err != nil {
		return nil, err
	}
	encrypted, err := runSOPSEncrypt(ctx, opts.RepoDir, entry.Path, plaintext, runnerOrDefault(opts.Runner))
	if err != nil {
		return nil, err
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	entry.LastRotated = now.UTC().Format("2006-01-02")

	credsBytes, err := marshalYAML(&creds)
	if err != nil {
		return nil, err
	}
	if errs := ValidateCredentialsYAML(credsBytes); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("updated credentials.yaml failed schema validation: %s", strings.Join(errs, "; ")), nil)
	}

	dstFile := filepath.Join(opts.RepoDir, filepath.FromSlash(entry.Path))
	if err := writeFileAtomic(dstFile, encrypted, 0o644); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(credsPath, credsBytes, 0o644); err != nil {
		return nil, err
	}
	res := *entry
	return &res, nil
}

func loadSecretPayload(inputFile string, inputBytes []byte, yamlKey string) ([]byte, error) {
	if inputFile != "" && len(inputBytes) > 0 {
		return nil, newCLIError(ExitUsage, "specify only one of --file or --from-stdin", nil)
	}
	var raw []byte
	if inputFile != "" {
		b, err := os.ReadFile(inputFile)
		if err != nil {
			return nil, newCLIError(ExitUsage, fmt.Sprintf("failed reading input file %q", inputFile), err)
		}
		raw = b
	} else if len(inputBytes) > 0 {
		raw = inputBytes
	} else {
		return nil, newCLIError(ExitUsage, "secret input is required via --file or --from-stdin", nil)
	}

	if yamlKey != "" {
		doc := map[string]string{yamlKey: strings.TrimRight(string(raw), "\r\n")}
		return marshalYAML(doc)
	}
	return raw, nil
}

func runSOPSEncrypt(ctx context.Context, repoDir, relPath string, plaintext []byte, runner CommandRunner) ([]byte, error) {
	inType, outType := sopsTypesForPath(relPath)
	sopsConfigPath := filepath.Join(repoDir, ".sops.yaml")
	args := []string{
		"--config", sopsConfigPath,
		"--encrypt",
		"--input-type", inType,
		"--output-type", outType,
		"--filename-override", relPath,
		"/dev/stdin",
	}
	stdout, stderr, err := runner.Run(ctx, repoDir, plaintext, "sops", args...)
	if err != nil {
		var ce *CLIError
		if ExitCodeOf(err) == ExitToolMissing {
			return nil, err
		}
		_ = ce
		return nil, newCLIError(ExitCryptoError, fmt.Sprintf("sops encrypt failed for %s: %s", relPath, strings.TrimSpace(string(stderr))), err)
	}
	// Safety check: confirm sops produced a validly encrypted SOPS envelope and no plaintext leak!
	if _, pFindings := ParseSOPSFile(relPath, stdout); len(pFindings) > 0 {
		return nil, newCLIError(ExitCryptoError, fmt.Sprintf("sops encrypt output for %s failed verification: %s", relPath, pFindings[0].Message), nil)
	}
	if pt := DetectPlaintextSecrets(relPath, stdout); len(pt) > 0 {
		return nil, newCLIError(ExitCryptoError, fmt.Sprintf("refusing to write unencrypted secret output for %s: %s", relPath, pt[0].Message), nil)
	}
	return stdout, nil
}

func sopsTypesForPath(relPath string) (inType, outType string) {
	low := strings.ToLower(relPath)
	switch {
	case strings.HasSuffix(low, ".sops.yaml"), strings.HasSuffix(low, ".sops.yml"):
		return "yaml", "yaml"
	case strings.HasSuffix(low, ".sops.json"):
		return "json", "json"
	default:
		return "binary", "json"
	}
}

func defaultSecretPathForKind(id, kind string) string {
	switch kind {
	case "match-password", "android-keystore-props", "windows-pfx-props", "partner-center", "test-accounts":
		return id + ".sops.yaml"
	case "play-service-account", "firebase-config":
		return id + ".sops.json"
	case "asc-api-key", "apns-key":
		return id + ".p8.sops"
	case "android-upload-keystore":
		return id + ".jks.sops"
	case "windows-pfx", "windows-test-pfx":
		return id + ".pfx.sops"
	default:
		return id + ".sops"
	}
}

func deriveSecretIDFromPath(relPath string) string {
	p := strings.ToLower(relPath)
	for _, suf := range []string{
		".sops.yaml", ".sops.yml", ".sops.json",
		".p8.sops", ".jks.sops", ".pfx.sops", ".p12.sops", ".sops",
	} {
		if strings.HasSuffix(p, suf) {
			return strings.TrimSuffix(p, suf)
		}
	}
	return p
}

// =========================================================================
// Recipients Operations: Render, List, Update, UpdateKeys
// =========================================================================

// RecipientsRender regenerates .sops.yaml deterministically from keys/recipients.yaml.
func RecipientsRender(repoDir string) (*SOPSConfig, error) {
	recsReg, findings := loadAndValidateRecipients(repoDir)
	if len(findings) > 0 || recsReg == nil {
		msg := "keys/recipients.yaml is missing or invalid"
		if len(findings) > 0 {
			msg = findings[0].Message
		}
		return nil, newCLIError(ExitSchemaError, msg, nil)
	}
	ageKeys := make([]string, 0, len(recsReg.Recipients))
	for _, r := range recsReg.Recipients {
		ageKeys = append(ageKeys, r.Age)
	}
	cfg := &SOPSConfig{
		CreationRules: []SOPSCreationRule{
			{
				PathRegex: DefaultCreationRulePathRegex,
				Age:       strings.Join(ageKeys, ",\n"),
			},
		},
	}
	raw, err := marshalYAML(cfg)
	if err != nil {
		return nil, err
	}
	if errs := ValidateSOPSConfigYAML(raw); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("generated .sops.yaml failed validation: %s", strings.Join(errs, "; ")), nil)
	}
	if err := writeFileAtomic(filepath.Join(repoDir, ".sops.yaml"), raw, 0o644); err != nil {
		return nil, err
	}
	return cfg, nil
}

// RecipientWithFiles combines a recipient entry with all SOPS files its key can decrypt.
type RecipientWithFiles struct {
	RecipientEntry
	Files []string `json:"files,omitempty"`
}

// RecipientsList lists recipients from keys/recipients.yaml, and when includeFiles is true,
// inspects SOPS metadata on disk (without decryption) to list every file each recipient can decrypt.
func RecipientsList(repoDir string, includeFiles bool) ([]RecipientWithFiles, error) {
	recsReg, findings := loadAndValidateRecipients(repoDir)
	if len(findings) > 0 || recsReg == nil {
		msg := "keys/recipients.yaml is missing or invalid"
		if len(findings) > 0 {
			msg = findings[0].Message
		}
		return nil, newCLIError(ExitSchemaError, msg, nil)
	}

	filesByKey := make(map[string][]string)
	if includeFiles {
		sopsFiles, err := listSOPSFiles(repoDir)
		if err != nil {
			return nil, err
		}
		for _, rel := range sopsFiles {
			data, rErr := os.ReadFile(filepath.Join(repoDir, filepath.FromSlash(rel)))
			if rErr != nil {
				continue
			}
			meta, _ := ParseSOPSFile(rel, data)
			if meta == nil {
				continue
			}
			for _, recKey := range meta.Recipients {
				filesByKey[recKey] = append(filesByKey[recKey], rel)
			}
		}
		for k := range filesByKey {
			sort.Strings(filesByKey[k])
		}
	}

	out := make([]RecipientWithFiles, 0, len(recsReg.Recipients))
	for _, r := range recsReg.Recipients {
		item := RecipientWithFiles{RecipientEntry: r}
		if includeFiles {
			item.Files = filesByKey[r.Age]
			if item.Files == nil {
				item.Files = []string{}
			}
		}
		out = append(out, item)
	}
	return out, nil
}

// UpdateKeysOptions configures RecipientsUpdateKeys.
type UpdateKeysOptions struct {
	RepoDir    string
	RenderSOPS bool // regenerate .sops.yaml from keys/recipients.yaml first
	DryRun     bool
	Runner     CommandRunner
}

// UpdateKeysResult reports the SOPS files updated by RecipientsUpdateKeys.
type UpdateKeysResult struct {
	Files  []string `json:"files"`
	DryRun bool     `json:"dry_run"`
}

// RecipientsUpdateKeys runs `sops updatekeys -y` across every SOPS-encrypted file in repoDir
// against .sops.yaml / keys/recipients.yaml.
func RecipientsUpdateKeys(ctx context.Context, opts UpdateKeysOptions) (*UpdateKeysResult, error) {
	if opts.RepoDir == "" {
		return nil, newCLIError(ExitUsage, "repo directory is required", nil)
	}
	if opts.RenderSOPS {
		if _, err := RecipientsRender(opts.RepoDir); err != nil {
			return nil, err
		}
	}
	if _, findings := loadAndValidateSOPSConfig(opts.RepoDir); len(findings) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf(".sops.yaml invalid: %s", findings[0].Message), nil)
	}
	sopsFiles, err := listSOPSFiles(opts.RepoDir)
	if err != nil {
		return nil, err
	}
	res := &UpdateKeysResult{
		Files:  append([]string(nil), sopsFiles...),
		DryRun: opts.DryRun,
	}
	if opts.DryRun {
		return res, nil
	}

	runner := runnerOrDefault(opts.Runner)
	sopsCfgPath := filepath.Join(opts.RepoDir, ".sops.yaml")
	for _, rel := range sopsFiles {
		_, stderr, runErr := runner.Run(ctx, opts.RepoDir, nil, "sops", "--config", sopsCfgPath, "updatekeys", "-y", rel)
		if runErr != nil {
			if ExitCodeOf(runErr) == ExitToolMissing {
				return nil, runErr
			}
			return nil, newCLIError(ExitCryptoError, fmt.Sprintf("sops updatekeys failed for %s: %s", rel, strings.TrimSpace(string(stderr))), runErr)
		}
	}
	return res, nil
}

// RecipientsUpdateOptions configures RecipientsUpdate (add/remove recipients, render .sops.yaml, updatekeys).
type RecipientsUpdateOptions struct {
	RepoDir string
	Add     []RecipientEntry
	Remove  []string // recipient names to remove
	DryRun  bool
	Now     time.Time
	Runner  CommandRunner
}

// RecipientsUpdateResult summarizes changes and the rotation list for any removed recipients.
type RecipientsUpdateResult struct {
	Added        []string            `json:"added,omitempty"`
	Removed      []string            `json:"removed,omitempty"`
	UpdatedFiles []string            `json:"updated_files"`
	RotationList map[string][]string `json:"rotation_list,omitempty"` // removed recipient name -> secret files they could decrypt
	DryRun       bool                `json:"dry_run"`
}

// RecipientsUpdate updates keys/recipients.yaml, regenerates .sops.yaml, computes the rotation
// list of secrets readable by removed recipients, and runs `sops updatekeys -y` on all SOPS files.
func RecipientsUpdate(ctx context.Context, opts RecipientsUpdateOptions) (*RecipientsUpdateResult, error) {
	if opts.RepoDir == "" {
		return nil, newCLIError(ExitUsage, "repo directory is required", nil)
	}
	recsReg, findings := loadAndValidateRecipients(opts.RepoDir)
	if len(findings) > 0 || recsReg == nil {
		return nil, newCLIError(ExitSchemaError, "keys/recipients.yaml is missing or invalid", nil)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	todayStr := now.UTC().Format("2006-01-02")

	// Collect files readable by recipients BEFORE removal for the rotation list.
	withFiles, err := RecipientsList(opts.RepoDir, true)
	if err != nil {
		return nil, err
	}
	filesByName := make(map[string][]string, len(withFiles))
	for _, rw := range withFiles {
		filesByName[rw.Name] = rw.Files
	}

	removeSet := make(map[string]bool, len(opts.Remove))
	for _, name := range opts.Remove {
		removeSet[strings.TrimSpace(name)] = true
	}

	res := &RecipientsUpdateResult{
		DryRun: opts.DryRun,
	}

	next := make([]RecipientEntry, 0, len(recsReg.Recipients)+len(opts.Add))
	existingNames := make(map[string]bool)
	for _, r := range recsReg.Recipients {
		if removeSet[r.Name] {
			res.Removed = append(res.Removed, r.Name)
			if res.RotationList == nil {
				res.RotationList = make(map[string][]string)
			}
			res.RotationList[r.Name] = filesByName[r.Name]
			delete(removeSet, r.Name)
			continue
		}
		existingNames[r.Name] = true
		next = append(next, r)
	}
	if len(removeSet) > 0 {
		missing := make([]string, 0, len(removeSet))
		for n := range removeSet {
			missing = append(missing, n)
		}
		sort.Strings(missing)
		return nil, newCLIError(ExitUsage, fmt.Sprintf("recipient(s) not found in keys/recipients.yaml: %s", strings.Join(missing, ", ")), nil)
	}

	for _, a := range opts.Add {
		if existingNames[a.Name] {
			return nil, newCLIError(ExitPolicyRefused, fmt.Sprintf("recipient %q already exists", a.Name), nil)
		}
		if a.Added == "" {
			a.Added = todayStr
		}
		if a.Role == "" {
			a.Role = inferRecipientRole(a.Name)
		}
		next = append(next, a)
		existingNames[a.Name] = true
		res.Added = append(res.Added, a.Name)
	}

	newReg := &RecipientsRegistry{Recipients: next}
	raw, err := marshalYAML(newReg)
	if err != nil {
		return nil, err
	}
	if errs := ValidateRecipientsYAML(raw); len(errs) > 0 {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("updated keys/recipients.yaml failed validation: %s", strings.Join(errs, "; ")), nil)
	}

	sopsFiles, err := listSOPSFiles(opts.RepoDir)
	if err != nil {
		return nil, err
	}
	res.UpdatedFiles = sopsFiles
	if opts.DryRun {
		return res, nil
	}

	if err := writeFileAtomic(filepath.Join(opts.RepoDir, "keys", "recipients.yaml"), raw, 0o644); err != nil {
		return nil, err
	}
	ukRes, err := RecipientsUpdateKeys(ctx, UpdateKeysOptions{
		RepoDir:    opts.RepoDir,
		RenderSOPS: true,
		DryRun:     false,
		Runner:     opts.Runner,
	})
	if err != nil {
		return nil, err
	}
	res.UpdatedFiles = ukRes.Files
	return res, nil
}

func inferRecipientRole(name string) string {
	switch {
	case name == "hub" || strings.HasPrefix(name, "hub-"):
		return "hub"
	case name == "break-glass" || strings.HasPrefix(name, "break-glass-"):
		return "break_glass"
	case strings.HasPrefix(name, "node-"):
		return "build_node"
	default:
		return "release_manager"
	}
}

func listSOPSFiles(repoDir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(repoDir, func(fullPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		relOS, err := filepath.Rel(repoDir, fullPath)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		if IsSecretPrefixPath(rel) && !IsAllowedPlainInSecretPrefix(rel) && IsSOPSFilename(rel) {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// =========================================================================
// Expiries Report
// =========================================================================

// Expiry status levels per WP-027 brief & Dev Plan §21.9.
const (
	ExpiryStatusExpired          = "expired"
	ExpiryStatus7d               = "7d"
	ExpiryStatus14d              = "14d"
	ExpiryStatus30d              = "30d"
	ExpiryStatus60d              = "60d"
	ExpiryStatusOK               = "ok"
	ExpiryStatusNever            = "never"
	ExpiryStatusNoProductionCert = "no_production_cert"
)

// ExpiriesOptions configures Expiries.
type ExpiriesOptions struct {
	Now             time.Time
	WithinDays      int    // 0 = include all items
	FailWithinDays  int    // > 0: return ExitExpiringWithin if any non-info item expires within this window
	WindowsProvider string // "", "none", "self_signed_test", "local_pfx", "external"
}

// ExpiryItem represents one tracked credential or membership expiry row.
type ExpiryItem struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Source        string `json:"source"`
	Path          string `json:"path,omitempty"`
	Expires       string `json:"expires"`
	DaysRemaining *int   `json:"days_remaining"`
	Status        string `json:"status"`
	Info          bool   `json:"info,omitempty"`
	Message       string `json:"message,omitempty"`
}

// ExpiriesReport is the structured result of Expiries.
type ExpiriesReport struct {
	AsOf  string       `json:"as_of"`
	Items []ExpiryItem `json:"items"`
}

// Expiries reads registry/credentials.yaml and registry/team.yaml and returns all
// credential and membership expiry statuses sorted by urgency.
func Expiries(repoDir string, opts ExpiriesOptions) (*ExpiriesReport, error) {
	if repoDir == "" {
		return nil, newCLIError(ExitUsage, "repo directory is required", nil)
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	today := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)

	credsReg, cFindings := loadAndValidateCredentials(repoDir)
	if len(cFindings) > 0 || credsReg == nil {
		return nil, newCLIError(ExitSchemaError, fmt.Sprintf("invalid credentials.yaml: %s", cFindings[0].Message), nil)
	}
	teamReg, _ := loadAndValidateTeam(repoDir)
	apps, _ := loadAndValidateApps(repoDir)

	hasWinApp := false
	for _, a := range apps {
		if a.Windows != nil {
			hasWinApp = true
			break
		}
	}
	hasProdWinCert := false
	var items []ExpiryItem

	for _, c := range credsReg.Secrets {
		if c.Kind == "windows-pfx" {
			hasProdWinCert = true
		}
		item := ExpiryItem{
			ID:      c.ID,
			Kind:    c.Kind,
			Source:  "registry/credentials.yaml",
			Path:    c.Path,
			Expires: c.Expires,
		}
		if c.Kind == "windows-test-pfx" {
			item.Info = true
			item.Message = "No production certificate configured (self-signed test certificate)"
		}
		if c.Expires == "never" {
			item.Status = ExpiryStatusNever
		} else if expDate, err := ParseDate(c.Expires); err == nil {
			days := int(expDate.Sub(today).Hours() / 24)
			item.DaysRemaining = &days
			item.Status = classifyExpiryDays(days)
		}
		items = append(items, item)
	}

	if teamReg != nil {
		for _, tm := range teamReg.Apple.Teams {
			item := ExpiryItem{
				ID:      "apple/membership/" + tm.TeamID,
				Kind:    "apple-membership",
				Source:  "registry/team.yaml",
				Expires: tm.MembershipExpires,
			}
			if expDate, err := ParseDate(tm.MembershipExpires); err == nil {
				days := int(expDate.Sub(today).Hours() / 24)
				item.DaysRemaining = &days
				item.Status = classifyExpiryDays(days)
			}
			items = append(items, item)
		}
	}

	// V6 informational Windows state (Master Plan Part 20.0 R45, Dev Plan §21.9).
	winProv := strings.TrimSpace(opts.WindowsProvider)
	if !hasProdWinCert && (winProv == WindowsProviderNone || winProv == WindowsProviderSelfSignedTest || (winProv == "" && hasWinApp)) {
		items = append(items, ExpiryItem{
			ID:      "windows/signing/production",
			Kind:    "windows-pfx",
			Source:  "windows_provider",
			Expires: "none",
			Status:  ExpiryStatusNoProductionCert,
			Info:    true,
			Message: "No production certificate configured",
		})
	}

	// Filter by WithinDays if specified (keep informational rows out of tight window filters unless they have days <= WithinDays).
	if opts.WithinDays > 0 {
		filtered := make([]ExpiryItem, 0, len(items))
		for _, it := range items {
			if it.DaysRemaining != nil && *it.DaysRemaining <= opts.WithinDays {
				filtered = append(filtered, it)
			}
		}
		items = filtered
	}

	sort.Slice(items, func(i, j int) bool {
		aHas := items[i].DaysRemaining != nil
		bHas := items[j].DaysRemaining != nil
		if aHas != bHas {
			return aHas
		}
		if aHas && bHas && *items[i].DaysRemaining != *items[j].DaysRemaining {
			return *items[i].DaysRemaining < *items[j].DaysRemaining
		}
		return items[i].ID < items[j].ID
	})

	if items == nil {
		items = []ExpiryItem{}
	}
	report := &ExpiriesReport{
		AsOf:  today.Format("2006-01-02"),
		Items: items,
	}

	if opts.FailWithinDays > 0 {
		for _, it := range items {
			if it.Info || it.DaysRemaining == nil {
				continue
			}
			if *it.DaysRemaining <= opts.FailWithinDays {
				return report, newCLIError(ExitExpiringWithin, fmt.Sprintf("credential %q expires in %d days (within fail threshold %dd)", it.ID, *it.DaysRemaining, opts.FailWithinDays), nil)
			}
		}
	}
	return report, nil
}

func classifyExpiryDays(days int) string {
	switch {
	case days < 0:
		return ExpiryStatusExpired
	case days <= 7:
		return ExpiryStatus7d
	case days <= 14:
		return ExpiryStatus14d
	case days <= 30:
		return ExpiryStatus30d
	case days <= 60:
		return ExpiryStatus60d
	default:
		return ExpiryStatusOK
	}
}

// ParseDaysFlag parses strings like "30d", "60d", or "30" into an integer day count.
func ParseDaysFlag(raw string) (int, error) {
	s := strings.TrimSpace(strings.ToLower(raw))
	s = strings.TrimSuffix(s, "d")
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid day duration %q (expected e.g. 30d or 30)", raw)
	}
	return n, nil
}

// =========================================================================
// Helpers
// =========================================================================

func reverseDomain(domain string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(domain)), ".")
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, ".")
}

func titleFromKey(key string) string {
	parts := strings.Split(key, "-")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

func pascalAlnum(s string) string {
	var b strings.Builder
	capNext := true
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			if capNext && r >= 'a' && r <= 'z' {
				b.WriteRune(r - ('a' - 'A'))
			} else {
				b.WriteRune(r)
			}
			capNext = false
		default:
			capNext = true
		}
	}
	return b.String()
}
