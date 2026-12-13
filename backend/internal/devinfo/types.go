package devinfo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
)

// Exit codes per Dev Plan §21.4.
const (
	ExitOK             = 0
	ExitFindings       = 1
	ExitUsage          = 2
	ExitToolMissing    = 3
	ExitGitError       = 4
	ExitSchemaError    = 5
	ExitCryptoError    = 6
	ExitPolicyRefused  = 7
	ExitExpiringWithin = 10
)

// CLIError wraps an error with a deterministic Dev Plan §21.4 exit code.
type CLIError struct {
	Code int
	Msg  string
	Err  error
}

func (e *CLIError) Error() string {
	if e.Msg != "" && e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Msg, e.Err)
	}
	if e.Msg != "" {
		return e.Msg
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("devinfo error (exit %d)", e.Code)
}

func (e *CLIError) Unwrap() error { return e.Err }

// ExitCodeOf returns the CLI exit code for err (0 for nil, ExitFindings as fallback).
func ExitCodeOf(err error) int {
	if err == nil {
		return ExitOK
	}
	var ce *CLIError
	if errors.As(err, &ce) && ce.Code > 0 {
		return ce.Code
	}
	return ExitFindings
}

func newCLIError(code int, msg string, err error) error {
	return &CLIError{Code: code, Msg: msg, Err: err}
}

// Finding levels.
const (
	LevelError   = "error"
	LevelWarning = "warning"
	LevelInfo    = "info"
)

// Finding codes per Dev Plan §21.4.1 & Master Plan Part 22.11.
const (
	CodeSchema             = "DV001"
	CodeNotEncrypted       = "DV010"
	CodePlaintextValue     = "DV011"
	CodePlaintextKey       = "DV012"
	CodeMatchPlaintext     = "DV013"
	CodeIndexMissing       = "DV020"
	CodeIndexOrphan        = "DV021"
	CodeRecipientsMismatch = "DV030"
	CodeExpired            = "DV040"
	CodeExpiring           = "DV041"
	CodeDuplicateID        = "DV050"
	CodeBadKey             = "DV051"
	CodeMissingRef         = "DV060"
	CodeWindowsCertMissing = "DV061"
	CodeDevice             = "DV070"
	CodeAppRepoMismatch    = "DV080"
)

// Rule slugs identify the exact verification check within a finding code.
const (
	RuleSchema              = "schema"
	RuleNotEncrypted        = "not_encrypted"
	RulePlaintextValue      = "plaintext_value"
	RulePlaintextPEM        = "plaintext_pem"
	RulePlaintextJKS        = "plaintext_jks"
	RulePlaintextPKCS12     = "plaintext_pkcs12"
	RulePlaintextAgeKey     = "plaintext_age_key"
	RulePlaintextKeyExt     = "plaintext_key_extension"
	RuleMatchPlaintext      = "match_plaintext"
	RuleIndexMissing        = "index_missing"
	RuleIndexOrphan         = "index_orphan"
	RuleRecipientsMismatch  = "recipients_mismatch"
	RuleExpired             = "expired"
	RuleExpiring            = "expiring"
	RuleDuplicateID         = "duplicate_id"
	RuleBadKey              = "bad_key"
	RuleMissingRef          = "missing_ref"
	RuleWindowsCertMissing  = "windows_cert_missing"
	RuleDevice              = "device"
	RuleAppRepoMismatch     = "app_repo_mismatch"
	RuleNoProductionWinCert = "no_production_cert"
)

// Windows signing provider kinds (Master Plan Part 20.0 R45, Dev Plan §21.7.8).
const (
	WindowsProviderNone           = "none"
	WindowsProviderSelfSignedTest = "self_signed_test"
	WindowsProviderLocalPFX       = "local_pfx"
	WindowsProviderExternal       = "external"
)

// Finding describes one verification issue or informational note.
// Finding messages NEVER include secret material.
type Finding struct {
	Code    string `json:"code"`
	Rule    string `json:"rule"`
	Level   string `json:"level"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

// VerifySummary counts findings by level.
type VerifySummary struct {
	Errors   int `json:"errors"`
	Warnings int `json:"warnings"`
	Info     int `json:"info,omitempty"`
}

// VerifyReport is the structured result returned by Verify.
type VerifyReport struct {
	OK       bool          `json:"ok"`
	Findings []Finding     `json:"findings"`
	Summary  VerifySummary `json:"summary"`
}

// VerifyOptions configures Verify (Dev Plan §21.4 & §21.4.1).
type VerifyOptions struct {
	RepoDir         string
	AppRepoDir      string
	AppKey          string
	MatchBranch     string
	WindowsProvider string // "", "none", "self_signed_test", "local_pfx", "external"
	Strict          bool   // warnings cause OK=false
	WarnDays        int    // default 30
	Now             time.Time
	ScanRange       string // optional git revision range "<base>..<head>" for DV012 history scan
	Runner          CommandRunner
}

// CommandRunner abstracts external command execution (`sops`, `git`) so all
// encryption, updatekeys, and git-range checks can be tested hermetically.
type CommandRunner interface {
	Run(ctx context.Context, dir string, stdin []byte, name string, args ...string) (stdout, stderr []byte, err error)
}

// ExecRunner is the default production CommandRunner backed by os/exec.
type ExecRunner struct{}

// Run executes name with args inside dir using optional stdin.
func (ExecRunner) Run(ctx context.Context, dir string, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	if _, err := exec.LookPath(name); err != nil {
		return nil, nil, newCLIError(ExitToolMissing, fmt.Sprintf("required tool %q not found in PATH", name), err)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.Bytes(), errBuf.Bytes(), err
}

func runnerOrDefault(r CommandRunner) CommandRunner {
	if r != nil {
		return r
	}
	return ExecRunner{}
}

// =========================================================================
// Canonical Registry Structures (Dev Plan §21.5, Master Plan Part 22.7)
// =========================================================================

// TeamRegistry models registry/team.yaml.
type TeamRegistry struct {
	OrgName      string         `yaml:"org_name" json:"org_name"`
	TeamDomain   string         `yaml:"team_domain" json:"team_domain"`
	Apple        TeamApple      `yaml:"apple" json:"apple"`
	Google       *TeamGoogle    `yaml:"google,omitempty" json:"google,omitempty"`
	Microsoft    *TeamMicrosoft `yaml:"microsoft,omitempty" json:"microsoft,omitempty"`
	Contacts     []TeamContact  `yaml:"contacts" json:"contacts"`
	TimestampURL string         `yaml:"timestamp_url" json:"timestamp_url"`
}

// TeamApple holds registered Apple Developer teams.
type TeamApple struct {
	Teams []AppleTeamEntry `yaml:"teams" json:"teams"`
}

// AppleTeamEntry describes one Apple Developer Program team.
type AppleTeamEntry struct {
	TeamID            string `yaml:"team_id" json:"team_id"`
	Name              string `yaml:"name" json:"name"`
	AccountHolder     string `yaml:"account_holder" json:"account_holder"`
	MembershipExpires string `yaml:"membership_expires" json:"membership_expires"`
	ASCKeyID          string `yaml:"asc_key_id,omitempty" json:"asc_key_id,omitempty"`
}

// TeamGoogle describes the team's Google Play Developer account.
type TeamGoogle struct {
	PlayDeveloperID string `yaml:"play_developer_id" json:"play_developer_id"`
	Owner           string `yaml:"owner,omitempty" json:"owner,omitempty"`
}

// TeamMicrosoft describes the team's Microsoft Partner Center account.
type TeamMicrosoft struct {
	SellerID string `yaml:"seller_id,omitempty" json:"seller_id,omitempty"`
	Owner    string `yaml:"owner,omitempty" json:"owner,omitempty"`
}

// TeamContact lists a team contact person and role.
type TeamContact struct {
	Member string `yaml:"member" json:"member"`
	Role   string `yaml:"role" json:"role"`
}

// AppRegistry models registry/apps/<key>.yaml.
type AppRegistry struct {
	Key             string         `yaml:"key" json:"key"`
	DisplayName     AppDisplayName `yaml:"display_name" json:"display_name"`
	Owners          []string       `yaml:"owners" json:"owners"`
	Apple           *AppApple      `yaml:"apple,omitempty" json:"apple,omitempty"`
	Android         *AppAndroid    `yaml:"android,omitempty" json:"android,omitempty"`
	Windows         *AppWindows    `yaml:"windows,omitempty" json:"windows,omitempty"`
	Versioning      AppVersioning  `yaml:"versioning" json:"versioning"`
	Environments    []string       `yaml:"environments" json:"environments"`
	HeavyCleanBuild bool           `yaml:"heavy_clean_build,omitempty" json:"heavy_clean_build,omitempty"`
	TestAccounts    string         `yaml:"test_accounts,omitempty" json:"test_accounts,omitempty"`
	PublicFields    []string       `yaml:"public_fields,omitempty" json:"public_fields,omitempty"`
}

// AppDisplayName holds bilingual app names (en + zh-Hans per R22).
type AppDisplayName struct {
	EN     string `yaml:"en" json:"en"`
	ZhHans string `yaml:"zh-Hans" json:"zh-Hans"`
}

// AppApple configures Apple signing & identifiers.
type AppApple struct {
	TeamID            string            `yaml:"team_id" json:"team_id"`
	BundleIDs         map[string]string `yaml:"bundle_ids" json:"bundle_ids"`
	Extensions        []AppExtension    `yaml:"extensions,omitempty" json:"extensions,omitempty"`
	Capabilities      []string          `yaml:"capabilities,omitempty" json:"capabilities,omitempty"`
	ASCAppID          string            `yaml:"asc_app_id,omitempty" json:"asc_app_id,omitempty"`
	MatchTypes        []string          `yaml:"match_types" json:"match_types"`
	ExportMethods     []string          `yaml:"export_methods,omitempty" json:"export_methods,omitempty"`
	APNsKey           string            `yaml:"apns_key,omitempty" json:"apns_key,omitempty"`
	MacOSDistribution []string          `yaml:"macos_distribution,omitempty" json:"macos_distribution,omitempty"`
}

// AppExtension declares an Apple app extension bundle ID.
type AppExtension struct {
	ID        string   `yaml:"id" json:"id"`
	Type      string   `yaml:"type" json:"type"`
	Platforms []string `yaml:"platforms,omitempty" json:"platforms,omitempty"`
}

// AppAndroid configures Android signing & identifiers.
type AppAndroid struct {
	ApplicationID       string            `yaml:"application_id" json:"application_id"`
	UploadKeystore      string            `yaml:"upload_keystore" json:"upload_keystore"`
	UploadKeystoreProps string            `yaml:"upload_keystore_props,omitempty" json:"upload_keystore_props,omitempty"`
	PlayAppSigning      string            `yaml:"play_app_signing,omitempty" json:"play_app_signing,omitempty"`
	PlayAccount         string            `yaml:"play_account,omitempty" json:"play_account,omitempty"`
	PlayTrackStaging    string            `yaml:"play_track_staging,omitempty" json:"play_track_staging,omitempty"`
	PlayTrackProd       string            `yaml:"play_track_prod,omitempty" json:"play_track_prod,omitempty"`
	Firebase            map[string]string `yaml:"firebase,omitempty" json:"firebase,omitempty"`
}

// AppWindows configures Windows MSIX identity & signing.
type AppWindows struct {
	IdentityName  string `yaml:"identity_name" json:"identity_name"`
	SigningCert   string `yaml:"signing_cert,omitempty" json:"signing_cert,omitempty"`
	SigningMode   string `yaml:"signing_mode,omitempty" json:"signing_mode,omitempty"`
	Distribution  string `yaml:"distribution" json:"distribution"`
	PartnerCenter string `yaml:"partner_center,omitempty" json:"partner_center,omitempty"`
}

// AppVersioning declares shared marketing version and guildd build counter key.
type AppVersioning struct {
	Marketing    string `yaml:"marketing" json:"marketing"`
	BuildCounter string `yaml:"build_counter" json:"build_counter"`
}

// CredentialsRegistry models registry/credentials.yaml.
type CredentialsRegistry struct {
	Secrets []CredentialEntry `yaml:"secrets" json:"secrets"`
}

// CredentialEntry indexes one encrypted secret (no secret values).
type CredentialEntry struct {
	ID          string   `yaml:"id" json:"id"`
	Kind        string   `yaml:"kind" json:"kind"`
	Path        string   `yaml:"path" json:"path"`
	Companion   string   `yaml:"companion,omitempty" json:"companion,omitempty"`
	Owner       string   `yaml:"owner" json:"owner"`
	Created     string   `yaml:"created" json:"created"`
	Expires     string   `yaml:"expires" json:"expires"`
	RotateEvery string   `yaml:"rotate_every" json:"rotate_every"`
	UsedBy      []string `yaml:"used_by" json:"used_by"`
	LastRotated string   `yaml:"last_rotated" json:"last_rotated"`
}

// DevicesRegistry models registry/devices/apple-devices.yaml.
type DevicesRegistry struct {
	MembershipYearStart string        `yaml:"membership_year_start" json:"membership_year_start"`
	Devices             []DeviceEntry `yaml:"devices" json:"devices"`
}

// DeviceEntry models a single Apple test device.
type DeviceEntry struct {
	UDID    string `yaml:"udid" json:"udid"`
	Model   string `yaml:"model" json:"model"`
	Type    string `yaml:"type" json:"type"`
	Name    string `yaml:"name" json:"name"`
	Owner   string `yaml:"owner" json:"owner"`
	Added   string `yaml:"added" json:"added"`
	Removed string `yaml:"removed,omitempty" json:"removed,omitempty"`
}

// EnvironmentsRegistry models registry/environments.yaml.
type EnvironmentsRegistry struct {
	Environments map[string]EnvironmentConfig `yaml:"environments" json:"environments"`
}

// EnvironmentConfig describes one environment (dev, staging, prod).
type EnvironmentConfig struct {
	APIBaseURL        string `yaml:"api_base_url" json:"api_base_url"`
	PushEnvironment   string `yaml:"push_environment" json:"push_environment"`
	FirebaseProjectID string `yaml:"firebase_project_id,omitempty" json:"firebase_project_id,omitempty"`
	StoreTrack        any    `yaml:"store_track" json:"store_track"`
}

// RecipientsRegistry models keys/recipients.yaml.
type RecipientsRegistry struct {
	Recipients []RecipientEntry `yaml:"recipients" json:"recipients"`
}

// RecipientEntry describes one public age recipient.
type RecipientEntry struct {
	Name   string `yaml:"name" json:"name"`
	Age    string `yaml:"age" json:"age"`
	Role   string `yaml:"role" json:"role"`
	Member string `yaml:"member,omitempty" json:"member,omitempty"`
	Holder string `yaml:"holder,omitempty" json:"holder,omitempty"`
	Added  string `yaml:"added" json:"added"`
}

// SOPSConfig models .sops.yaml at the repository root.
type SOPSConfig struct {
	CreationRules []SOPSCreationRule `yaml:"creation_rules" json:"creation_rules"`
}

// SOPSCreationRule maps a path regex to comma-separated age public keys.
type SOPSCreationRule struct {
	PathRegex        string `yaml:"path_regex" json:"path_regex"`
	Age              string `yaml:"age" json:"age"`
	EncryptedRegex   string `yaml:"encrypted_regex,omitempty" json:"encrypted_regex,omitempty"`
	UnencryptedRegex string `yaml:"unencrypted_regex,omitempty" json:"unencrypted_regex,omitempty"`
}

// GuildYAML models an app repository's root guild.yaml (Dev Plan §21.11.1).
type GuildYAML struct {
	Schema  int               `yaml:"schema" json:"schema"`
	Devinfo GuildYAMLDevinfo  `yaml:"devinfo" json:"devinfo"`
	Build   *GuildYAMLBuild   `yaml:"build,omitempty" json:"build,omitempty"`
	Signing *GuildYAMLSigning `yaml:"signing,omitempty" json:"signing,omitempty"`
	Release *GuildYAMLRelease `yaml:"release,omitempty" json:"release,omitempty"`
}

// GuildYAMLDevinfo links an app repository to its devinfo app key.
type GuildYAMLDevinfo struct {
	App string `yaml:"app" json:"app"`
}

// GuildYAMLBuild holds optional build class overrides and node pins.
type GuildYAMLBuild struct {
	Classes         map[string]string `yaml:"classes,omitempty" json:"classes,omitempty"`
	HeavyCleanBuild bool              `yaml:"heavy_clean_build,omitempty" json:"heavy_clean_build,omitempty"`
	Pin             map[string]string `yaml:"pin,omitempty" json:"pin,omitempty"`
}

// GuildYAMLSigning configures per-platform signing targets.
type GuildYAMLSigning struct {
	ProtectedBranches []string       `yaml:"protected_branches,omitempty" json:"protected_branches,omitempty"`
	ReleaseTags       []string       `yaml:"release_tags,omitempty" json:"release_tags,omitempty"`
	IOS               map[string]any `yaml:"ios,omitempty" json:"ios,omitempty"`
	MacOS             map[string]any `yaml:"macos,omitempty" json:"macos,omitempty"`
	TvOS              map[string]any `yaml:"tvos,omitempty" json:"tvos,omitempty"`
	Android           map[string]any `yaml:"android,omitempty" json:"android,omitempty"`
	Windows           map[string]any `yaml:"windows,omitempty" json:"windows,omitempty"`
}

// GuildYAMLRelease holds optional release checklist settings.
type GuildYAMLRelease struct {
	Checklist string `yaml:"checklist,omitempty" json:"checklist,omitempty"`
}
