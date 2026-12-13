package devaccounts

import (
	"fmt"
	"net/mail"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
)

// Platform identifies a developer account store platform (0003_v6.sql, devaccounts.proto).
type Platform string

const (
	PlatformApple      Platform = "apple"
	PlatformGooglePlay Platform = "google_play"
	PlatformWindows    Platform = "windows"
)

// AccountStatus identifies the verification and confirmation lifecycle of a developer account.
type AccountStatus string

const (
	StatusUnconfigured AccountStatus = "unconfigured"
	StatusConfigured   AccountStatus = "configured"
	StatusConfirmed    AccountStatus = "confirmed"
	StatusFailed       AccountStatus = "failed"
)

// AppleProgramType identifies the Apple Developer Program enrollment kind.
type AppleProgramType string

const (
	AppleProgramOrganization AppleProgramType = "organization"
	AppleProgramIndividual   AppleProgramType = "individual"
	AppleProgramEnterprise   AppleProgramType = "enterprise"
)

// GitAuthKind identifies how guildd authenticates to the devinfo Git remote.
type GitAuthKind string

const (
	AuthSSHDeployKey GitAuthKind = "ssh_deploy_key"
	AuthHTTPSToken   GitAuthKind = "https_token"
)

// Valid reports whether k is a supported devinfo remote authentication kind.
func (k GitAuthKind) Valid() bool {
	return k == AuthSSHDeployKey || k == AuthHTTPSToken
}

// CheckState identifies the outcome of one check in CheckDeveloperAccount or TestDevinfoRemote.
type CheckState string

const (
	CheckPending CheckState = "pending"
	CheckRunning CheckState = "running"
	CheckPass    CheckState = "pass"
	CheckWarn    CheckState = "warn"
	CheckFail    CheckState = "fail"
	CheckSkipped CheckState = "skipped"
)

// TestState identifies the aggregate state of a check/test run.
type TestState string

const (
	TestRunning TestState = "running"
	TestPassed  TestState = "passed"
	TestFailed  TestState = "failed"
)

// Canonical check keys for TestDevinfoRemote (same 6 ordered check keys as archive/remote, WP-189 & WP-192).
const (
	CheckDNS     = "dns"
	CheckTLS     = "tcp_tls"
	CheckHostKey = "ssh_host_key"
	CheckAuth    = "auth"
	CheckRead    = "read"
	CheckWrite   = "write"
)

// Canonical i18n keys (Master Plan 22.16, Dev Plan §21.19, WP-192).
const (
	I18nStatusUnconfigured = "devacct.status.unconfigured"
	I18nStatusConfigured   = "devacct.status.configured"
	I18nStatusConfirmed    = "devacct.status.confirmed"
	I18nStatusFailed       = "devacct.status.failed"

	I18nMirrorDrift = "devinfo.mirror.drift"

	I18nWindowsNoProductionCert = "devsign.expiry.noCert"
	I18nWindowsLabelUnsigned    = "signing.label.unsigned"
	I18nWindowsLabelTestSigned  = "signing.label.testSigned"
	I18nWindowsLabelSigned      = "signing.label.signed"

	LinkP19Signing = "guildhall://admin/p19/signing"
)

// Canonical audit actions and stream events (Dev Plan §21.19, §21.22).
const (
	AuditDeveloperAccountSaved     = "developer_account.saved"
	AuditDeveloperAccountChecked   = "developer_account.checked"
	AuditDeveloperAccountConfirmed = "developer_account.confirmed"
	AuditDevinfoRemoteSaved        = "devinfo.remote_saved"
	AuditDevinfoRemoteTested       = "devinfo.remote_tested"
	AuditDevinfoDriftReported      = "devinfo.drift_reported"
	AuditSettingChanged            = "setting.changed"

	EventDeveloperAccountSaved     = "developer_account.saved"
	EventDeveloperAccountChecked   = "developer_account.checked"
	EventDeveloperAccountConfirmed = "developer_account.confirmed"
	EventDevinfoRemoteSaved        = "devinfo.remote_saved"
	EventDevinfoRemoteTested       = "devinfo.remote_tested"
	EventDevinfoDriftReported      = "devinfo.drift_reported"

	AlertKindDevinfoAccessDrift  = "devinfo_access_drift"
	AlertKindDevinfoVerifyFailed = "devinfo_verify_failed"

	// DefaultConfirmWindow is the maximum age of a passed access check allowed for ConfirmDeveloperAccount.
	DefaultConfirmWindow = 24 * time.Hour

	// SchedulerJobAccessDrift is the nightly job name for GitHub team mirror drift detection (§21.17).
	SchedulerJobAccessDrift = "devinfo_access_drift"

	// Secret refs stored under internal/secrets (never returned by any RPC or logged).
	SecretRefDevinfoHTTPSToken = "devinfo/remote_token"
	SecretRefDevinfoSSHKey     = "devinfo/remote_ssh_key"
)

// Validation regexes per Dev Plan §21.18 and Master Plan 22.16.
var (
	reAppleTeamID = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	reDigitsID    = regexp.MustCompile(`^[0-9]{4,30}$`)
)

// AppleFields holds non-secret Apple developer account metadata persisted in developer_account.fields_json.
type AppleFields struct {
	ProgramType          AppleProgramType `json:"program_type"`
	TeamID               string           `json:"team_id"`
	TeamName             string           `json:"team_name,omitempty"`
	AccountHolderName    string           `json:"account_holder_name"`
	AccountHolderAppleID string           `json:"account_holder_apple_id"`
	AccountHolderMember  string           `json:"account_holder_member,omitempty"`
	ASCAPIKeyPath        string           `json:"asc_api_key_path"`
	MembershipExpires    string           `json:"membership_expires,omitempty"`
}

// GooglePlayFields holds non-secret Google Play developer account metadata persisted in fields_json.
// PlayInternalEnabled is always populated from the live `distribution.android.play_internal` hub setting.
type GooglePlayFields struct {
	DeveloperAccountID  string `json:"developer_account_id"`
	DeveloperName       string `json:"developer_name,omitempty"`
	AccountOwner        string `json:"account_owner"`
	AccountOwnerEmail   string `json:"account_owner_email,omitempty"`
	ServiceAccountPath  string `json:"service_account_path"`
	ServiceAccountEmail string `json:"service_account_email,omitempty"`
	RegistryAccount     string `json:"registry_account,omitempty"`
	CheckPackage        string `json:"check_package,omitempty"`
	PlayInternalEnabled bool   `json:"play_internal_enabled"`
}

// WindowsSummary reflects the live Windows signing provider from internal/settings / signer.WindowsSigningService.
type WindowsSummary struct {
	Provider         string        `json:"provider"`
	LabelKey         string        `json:"label_key"`
	PublisherSubject string        `json:"publisher_subject,omitempty"`
	CertExpiresAt    *int64        `json:"cert_expires_at,omitempty"`
	Informational    bool          `json:"informational"`
	Status           AccountStatus `json:"status"`
}

// TestCheck is one check entry inside a TestResult.
type TestCheck struct {
	Key        string            `json:"key"`
	State      CheckState        `json:"state"`
	ErrorText  string            `json:"error_text,omitempty"`
	DurationMs int64             `json:"duration_ms"`
	Facts      map[string]string `json:"facts,omitempty"`
}

// TestResult aggregates checks from CheckDeveloperAccount or TestDevinfoRemote.
type TestResult struct {
	TestID    string      `json:"test_id"`
	State     TestState   `json:"state"`
	Checks    []TestCheck `json:"checks"`
	StartedAt int64       `json:"started_at"`
	EndedAt   *int64      `json:"ended_at,omitempty"`
	Summary   string      `json:"summary,omitempty"`
}

// Passed reports whether the check/test run succeeded.
func (r TestResult) Passed() bool {
	return r.State == TestPassed
}

// Account represents one row in SQLite table `developer_account` (migration 0003_v6.sql).
type Account struct {
	ID              string            `json:"id"`
	Platform        Platform          `json:"platform"`
	AccountKey      string            `json:"account_key"`
	Apple           *AppleFields      `json:"apple,omitempty"`
	GooglePlay      *GooglePlayFields `json:"google_play,omitempty"`
	Status          AccountStatus     `json:"status"`
	LastCheckAt     *int64            `json:"last_check_at,omitempty"`
	LastCheck       *TestResult       `json:"last_check,omitempty"`
	ConfirmedBy     string            `json:"confirmed_by,omitempty"`
	ConfirmedByName string            `json:"confirmed_by_name,omitempty"`
	ConfirmedAt     *int64            `json:"confirmed_at,omitempty"`
	Version         int64             `json:"version"`
	UpdatedBy       string            `json:"updated_by,omitempty"`
	UpdatedAt       *int64            `json:"updated_at,omitempty"`
}

// StatusChipKey returns the canonical i18n status chip key for the account status.
func (s AccountStatus) StatusChipKey() string {
	switch s {
	case StatusConfigured:
		return I18nStatusConfigured
	case StatusConfirmed:
		return I18nStatusConfirmed
	case StatusFailed:
		return I18nStatusFailed
	default:
		return I18nStatusUnconfigured
	}
}

// TeamMirror holds the optional read-only GitHub team mirror settings (WP-192, Dev Plan §21.17).
type TeamMirror struct {
	Enabled bool   `json:"enabled"`
	Org     string `json:"org,omitempty"`
	Team    string `json:"team,omitempty"`
}

// DriftItem describes one detected discrepancy between Guild Hall release_manager holders and a GitHub team.
type DriftItem struct {
	Kind        string `json:"kind"` // "missing_in_team" | "extra_in_team" | "no_github_login"
	MemberID    string `json:"member_id,omitempty"`
	MemberName  string `json:"member_name,omitempty"`
	GitHubLogin string `json:"github_login,omitempty"`
	Severity    string `json:"severity"` // "info"
}

// DriftReport summarizes one CheckTeamMirrorDrift execution.
type DriftReport struct {
	Enabled      bool        `json:"enabled"`
	TeamLabel    string      `json:"team_label,omitempty"`
	Items        []DriftItem `json:"items,omitempty"`
	DiffSummary  string      `json:"diff_summary,omitempty"`
	MessageEN    string      `json:"message_en,omitempty"`
	MessageZH    string      `json:"message_zh,omitempty"`
	AlertRaised  bool        `json:"alert_raised"`
	AlertCleared bool        `json:"alert_cleared"`
	ReportedAt   int64       `json:"reported_at"`
}

// DevinfoRemote holds the non-secret devinfo repository remote configuration and last test/drift state.
type DevinfoRemote struct {
	URL                string      `json:"url"`
	HostKind           string      `json:"host_kind,omitempty"`
	AuthKind           GitAuthKind `json:"auth_kind"`
	SecretRef          string      `json:"secret_ref,omitempty"` // internal reference only; never returned over RPC
	SecretSet          bool        `json:"secret_set"`
	SSHPublicKey       string      `json:"ssh_public_key,omitempty"`
	HostKeyPin         string      `json:"host_key_pin,omitempty"`
	HostKeyFingerprint string      `json:"host_key_fingerprint,omitempty"`
	TeamMirror         TeamMirror  `json:"team_mirror"`
	DriftLines         []string    `json:"drift_lines,omitempty"`
	DriftReportedAt    *int64      `json:"drift_reported_at,omitempty"`
	LastTest           *TestResult `json:"last_test,omitempty"`
	Version            int64       `json:"version"`
	UpdatedBy          string      `json:"updated_by,omitempty"`
	UpdatedAt          *int64      `json:"updated_at,omitempty"`
}

// SaveAccountInput specifies Service.SaveAccount.
type SaveAccountInput struct {
	ActorID         string
	ClientKind      identity.ClientKind
	IdempotencyKey  string
	ID              string
	Platform        Platform
	Apple           *AppleFields
	GooglePlay      *GooglePlayFields
	ExpectedVersion int64
}

// CheckAccountInput specifies Service.CheckAccount.
type CheckAccountInput struct {
	ActorID        string
	ClientKind     identity.ClientKind
	IdempotencyKey string
	ID             string
}

// CheckAccountResult returns both the check TestResult and updated Account row.
type CheckAccountResult struct {
	Result  TestResult
	Account Account
}

// ConfirmAccountInput specifies Service.ConfirmAccount.
type ConfirmAccountInput struct {
	ActorID        string
	ClientKind     identity.ClientKind
	IdempotencyKey string
	ID             string
}

// SetPlayInternalInput specifies Service.SetPlayInternalEnabled.
type SetPlayInternalInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	Enabled    bool
}

// SaveDevinfoRemoteInput specifies Service.SaveDevinfoRemote.
type SaveDevinfoRemoteInput struct {
	ActorID         string
	ClientKind      identity.ClientKind
	IdempotencyKey  string
	URL             string
	HostKind        string
	AuthKind        GitAuthKind
	Token           secrets.Secret
	TokenProvided   bool
	GenerateSSHKey  bool
	TeamMirror      TeamMirror
	ConfirmHostKey  *string
	ExpectedVersion int64
}

// DraftRemoteInput specifies an unsaved remote draft for TestDevinfoRemote.
type DraftRemoteInput struct {
	URL      string
	AuthKind GitAuthKind
	Token    secrets.Secret
}

// TestDevinfoRemoteInput specifies Service.TestDevinfoRemote.
type TestDevinfoRemoteInput struct {
	ActorID    string
	ClientKind identity.ClientKind
	UseSaved   bool
	Draft      *DraftRemoteInput
}

// FormatMirrorDriftEN formats the canonical WP-192 English drift string (`devinfo.mirror.drift`).
func FormatMirrorDriftEN(team, diff string) string {
	return fmt.Sprintf("GitHub team %s differs from the release managers in Guild Hall: %s. Nothing was changed.", team, diff)
}

// FormatMirrorDriftZH formats the canonical WP-192 zh-Hans drift string (`devinfo.mirror.drift`).
func FormatMirrorDriftZH(team, diff string) string {
	return fmt.Sprintf("GitHub 团队 %s 与 Guild Hall 中的发布负责人不一致：%s。未做任何更改。", team, diff)
}

// --- Validation helpers ---

func validateDevinfoSecretPath(field, raw string) (string, *FieldError) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", &FieldError{
			Field:   field,
			Reason:  "required",
			Message: field + " is required (devinfo repository path)",
		}
	}
	if strings.Contains(p, "-----BEGIN") || strings.Contains(p, "PRIVATE KEY") ||
		strings.Contains(p, "AGE-SECRET-KEY-") || strings.Contains(p, "\"private_key\"") ||
		strings.ContainsAny(p, "\r\n") {
		return "", &FieldError{
			Field:   field,
			Reason:  "secret_material_forbidden",
			Message: field + " must be a devinfo file path, never raw key material",
		}
	}
	cleaned := filepath.ToSlash(filepath.Clean(p))
	if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, "..") || strings.Contains(cleaned, "/../") {
		return "", &FieldError{
			Field:   field,
			Reason:  "invalid_path",
			Message: field + " must be a clean relative path inside guild-devinfo",
		}
	}
	return cleaned, nil
}

func validateAppleFields(in *AppleFields) (AppleFields, []FieldError) {
	if in == nil {
		return AppleFields{}, []FieldError{{Field: "apple", Reason: "required", Message: "apple account fields are required"}}
	}
	out := AppleFields{
		ProgramType:          AppleProgramType(strings.ToLower(strings.TrimSpace(string(in.ProgramType)))),
		TeamID:               strings.ToUpper(strings.TrimSpace(in.TeamID)),
		TeamName:             strings.TrimSpace(in.TeamName),
		AccountHolderName:    strings.TrimSpace(in.AccountHolderName),
		AccountHolderAppleID: strings.TrimSpace(in.AccountHolderAppleID),
		AccountHolderMember:  strings.TrimSpace(in.AccountHolderMember),
		ASCAPIKeyPath:        strings.TrimSpace(in.ASCAPIKeyPath),
		MembershipExpires:    strings.TrimSpace(in.MembershipExpires),
	}

	var errs []FieldError
	switch out.ProgramType {
	case AppleProgramOrganization, AppleProgramIndividual, AppleProgramEnterprise:
	default:
		errs = append(errs, FieldError{
			Field:   "program_type",
			Reason:  "invalid_enum",
			Message: "program_type must be organization, individual, or enterprise",
		})
	}
	if !reAppleTeamID.MatchString(out.TeamID) {
		errs = append(errs, FieldError{
			Field:   "team_id",
			Reason:  "invalid_format",
			Message: "team_id must be 10 uppercase alphanumeric characters (^[A-Z0-9]{10}$)",
		})
	}
	if out.AccountHolderName == "" || len(out.AccountHolderName) > 80 {
		errs = append(errs, FieldError{
			Field:   "account_holder_name",
			Reason:  "required",
			Message: "account_holder_name must be 1 to 80 characters",
		})
	}
	if out.AccountHolderAppleID == "" {
		errs = append(errs, FieldError{
			Field:   "account_holder_apple_id",
			Reason:  "required",
			Message: "account_holder_apple_id is required",
		})
	} else if addr, err := mail.ParseAddress(out.AccountHolderAppleID); err != nil || addr.Address != out.AccountHolderAppleID || !strings.Contains(out.AccountHolderAppleID, "@") {
		errs = append(errs, FieldError{
			Field:   "account_holder_apple_id",
			Reason:  "invalid_email",
			Message: "account_holder_apple_id must be a valid email address",
		})
	}
	if cleanPath, fe := validateDevinfoSecretPath("asc_api_key_path", out.ASCAPIKeyPath); fe != nil {
		errs = append(errs, *fe)
	} else {
		out.ASCAPIKeyPath = cleanPath
	}
	return out, errs
}

func validateGooglePlayFields(in *GooglePlayFields) (GooglePlayFields, []FieldError) {
	if in == nil {
		return GooglePlayFields{}, []FieldError{{Field: "google_play", Reason: "required", Message: "google_play account fields are required"}}
	}
	out := GooglePlayFields{
		DeveloperAccountID:  strings.TrimSpace(in.DeveloperAccountID),
		DeveloperName:       strings.TrimSpace(in.DeveloperName),
		AccountOwner:        strings.TrimSpace(in.AccountOwner),
		AccountOwnerEmail:   strings.TrimSpace(in.AccountOwnerEmail),
		ServiceAccountPath:  strings.TrimSpace(in.ServiceAccountPath),
		ServiceAccountEmail: strings.TrimSpace(in.ServiceAccountEmail),
		RegistryAccount:     strings.TrimSpace(in.RegistryAccount),
		CheckPackage:        strings.TrimSpace(in.CheckPackage),
		PlayInternalEnabled: in.PlayInternalEnabled,
	}

	var errs []FieldError
	if !reDigitsID.MatchString(out.DeveloperAccountID) {
		errs = append(errs, FieldError{
			Field:   "developer_account_id",
			Reason:  "invalid_format",
			Message: "developer_account_id must be 4 to 30 digits",
		})
	}
	if out.AccountOwner == "" || len(out.AccountOwner) > 120 {
		errs = append(errs, FieldError{
			Field:   "account_owner",
			Reason:  "required",
			Message: "account_owner must be 1 to 120 characters",
		})
	}
	if cleanPath, fe := validateDevinfoSecretPath("service_account_path", out.ServiceAccountPath); fe != nil {
		errs = append(errs, *fe)
	} else {
		out.ServiceAccountPath = cleanPath
	}
	return out, errs
}

// --- Protobuf conversions (ZERO secrets ever returned) ---

func PlatformToProto(p Platform) v1.DeveloperPlatform {
	switch p {
	case PlatformApple:
		return v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE
	case PlatformGooglePlay:
		return v1.DeveloperPlatform_DEVELOPER_PLATFORM_GOOGLE_PLAY
	default:
		return v1.DeveloperPlatform_DEVELOPER_PLATFORM_UNSPECIFIED
	}
}

func PlatformFromProto(p v1.DeveloperPlatform) (Platform, error) {
	switch p {
	case v1.DeveloperPlatform_DEVELOPER_PLATFORM_APPLE:
		return PlatformApple, nil
	case v1.DeveloperPlatform_DEVELOPER_PLATFORM_GOOGLE_PLAY:
		return PlatformGooglePlay, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("unsupported developer platform %v", p), nil)
	}
}

func AccountStatusToProto(st AccountStatus) v1.DeveloperAccountStatus {
	switch st {
	case StatusUnconfigured:
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_UNCONFIGURED
	case StatusConfigured:
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIGURED
	case StatusConfirmed:
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_CONFIRMED
	case StatusFailed:
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_FAILED
	default:
		return v1.DeveloperAccountStatus_DEVELOPER_ACCOUNT_STATUS_UNSPECIFIED
	}
}

func AppleProgramTypeToProto(pt AppleProgramType) v1.AppleProgramType {
	switch pt {
	case AppleProgramOrganization:
		return v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION
	case AppleProgramIndividual:
		return v1.AppleProgramType_APPLE_PROGRAM_TYPE_INDIVIDUAL
	case AppleProgramEnterprise:
		return v1.AppleProgramType_APPLE_PROGRAM_TYPE_ENTERPRISE
	default:
		return v1.AppleProgramType_APPLE_PROGRAM_TYPE_UNSPECIFIED
	}
}

func AppleProgramTypeFromProto(pt v1.AppleProgramType) AppleProgramType {
	switch pt {
	case v1.AppleProgramType_APPLE_PROGRAM_TYPE_ORGANIZATION:
		return AppleProgramOrganization
	case v1.AppleProgramType_APPLE_PROGRAM_TYPE_INDIVIDUAL:
		return AppleProgramIndividual
	case v1.AppleProgramType_APPLE_PROGRAM_TYPE_ENTERPRISE:
		return AppleProgramEnterprise
	default:
		return ""
	}
}

func GitAuthKindToProto(k GitAuthKind) v1.GitAuthKind {
	switch k {
	case AuthSSHDeployKey:
		return v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY
	case AuthHTTPSToken:
		return v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN
	default:
		return v1.GitAuthKind_GIT_AUTH_KIND_UNSPECIFIED
	}
}

func GitAuthKindFromProto(k v1.GitAuthKind) (GitAuthKind, error) {
	switch k {
	case v1.GitAuthKind_GIT_AUTH_KIND_SSH_DEPLOY_KEY:
		return AuthSSHDeployKey, nil
	case v1.GitAuthKind_GIT_AUTH_KIND_HTTPS_TOKEN:
		return AuthHTTPSToken, nil
	default:
		return "", newError(ErrInvalidArgument, fmt.Sprintf("invalid git auth_kind %v", k), nil)
	}
}

func CheckStateToProto(s CheckState) v1.CheckState {
	switch s {
	case CheckPending:
		return v1.CheckState_CHECK_STATE_PENDING
	case CheckRunning:
		return v1.CheckState_CHECK_STATE_RUNNING
	case CheckPass:
		return v1.CheckState_CHECK_STATE_PASS
	case CheckWarn:
		return v1.CheckState_CHECK_STATE_WARN
	case CheckFail:
		return v1.CheckState_CHECK_STATE_FAIL
	case CheckSkipped:
		return v1.CheckState_CHECK_STATE_SKIPPED
	default:
		return v1.CheckState_CHECK_STATE_UNSPECIFIED
	}
}

func TestStateToProto(s TestState) v1.TestState {
	switch s {
	case TestRunning:
		return v1.TestState_TEST_STATE_RUNNING
	case TestPassed:
		return v1.TestState_TEST_STATE_PASSED
	case TestFailed:
		return v1.TestState_TEST_STATE_FAILED
	default:
		return v1.TestState_TEST_STATE_UNSPECIFIED
	}
}

// TestResultToProto converts TestResult to *guildhallv1.TestResult.
func TestResultToProto(tr *TestResult) *v1.TestResult {
	if tr == nil {
		return nil
	}
	checks := make([]*v1.TestCheck, 0, len(tr.Checks))
	for _, c := range tr.Checks {
		var facts map[string]string
		if len(c.Facts) > 0 {
			facts = make(map[string]string, len(c.Facts))
			for k, v := range c.Facts {
				facts[k] = v
			}
		}
		checks = append(checks, &v1.TestCheck{
			Key:        c.Key,
			State:      CheckStateToProto(c.State),
			ErrorText:  c.ErrorText,
			DurationMs: c.DurationMs,
			Facts:      facts,
		})
	}
	out := &v1.TestResult{
		TestId:    tr.TestID,
		State:     TestStateToProto(tr.State),
		Checks:    checks,
		StartedAt: tr.StartedAt,
		Summary:   tr.Summary,
	}
	if tr.EndedAt != nil {
		out.EndedAt = proto.Int64(*tr.EndedAt)
	}
	return out
}

// AccountToProto converts Account to *guildhallv1.DeveloperAccount (never includes secrets).
func AccountToProto(a *Account) *v1.DeveloperAccount {
	if a == nil {
		return nil
	}
	out := &v1.DeveloperAccount{
		Id:         a.ID,
		Platform:   PlatformToProto(a.Platform),
		AccountKey: a.AccountKey,
		Status:     AccountStatusToProto(a.Status),
		LastCheck:  TestResultToProto(a.LastCheck),
		Version:    a.Version,
	}
	if a.Apple != nil {
		out.Fields = &v1.DeveloperAccount_Apple{
			Apple: &v1.AppleAccountFields{
				ProgramType:          AppleProgramTypeToProto(a.Apple.ProgramType),
				TeamId:               a.Apple.TeamID,
				AccountHolderName:    a.Apple.AccountHolderName,
				AccountHolderAppleId: a.Apple.AccountHolderAppleID,
				AscApiKeyPath:        a.Apple.ASCAPIKeyPath,
			},
		}
	} else if a.GooglePlay != nil {
		out.Fields = &v1.DeveloperAccount_GooglePlay{
			GooglePlay: &v1.GooglePlayAccountFields{
				DeveloperAccountId:  a.GooglePlay.DeveloperAccountID,
				AccountOwner:        a.GooglePlay.AccountOwner,
				ServiceAccountPath:  a.GooglePlay.ServiceAccountPath,
				PlayInternalEnabled: a.GooglePlay.PlayInternalEnabled,
				CheckPackage:        a.GooglePlay.CheckPackage,
			},
		}
	}
	if a.ConfirmedBy != "" {
		out.ConfirmedBy = &v1.MemberRef{
			MemberId: a.ConfirmedBy,
			Name:     a.ConfirmedByName,
		}
	}
	if a.ConfirmedAt != nil {
		out.ConfirmedAt = proto.Int64(*a.ConfirmedAt)
	}
	return out
}

// DevinfoRemoteToProto converts DevinfoRemote to *guildhallv1.DevinfoRemote (never includes secrets).
func DevinfoRemoteToProto(r *DevinfoRemote) *v1.DevinfoRemote {
	if r == nil {
		return nil
	}
	out := &v1.DevinfoRemote{
		Url:                r.URL,
		AuthKind:           GitAuthKindToProto(r.AuthKind),
		SecretSet:          r.SecretSet,
		SshPublicKey:       r.SSHPublicKey,
		HostKeyFingerprint: r.HostKeyFingerprint,
		TeamMirror: &v1.TeamMirror{
			Enabled: r.TeamMirror.Enabled,
			Org:     r.TeamMirror.Org,
			Team:    r.TeamMirror.Team,
		},
		DriftLines: append([]string(nil), r.DriftLines...),
		LastTest:   TestResultToProto(r.LastTest),
		Version:    r.Version,
	}
	if r.DriftReportedAt != nil {
		out.DriftReportedAt = proto.Int64(*r.DriftReportedAt)
	}
	return out
}

func windowsLabelKey(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case settings.WindowsProviderSelfSignedTest:
		return I18nWindowsLabelTestSigned
	case settings.WindowsProviderLocalPFX:
		return I18nWindowsLabelSigned
	default:
		return I18nWindowsLabelUnsigned
	}
}

func isMobileOrH5Client(kind identity.ClientKind) bool {
	switch kind {
	case identity.ClientKindIOS, identity.ClientKindIPadOS, identity.ClientKindAndroid, identity.ClientKindH5:
		return true
	default:
		return false
	}
}
