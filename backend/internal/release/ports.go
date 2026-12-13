package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/alerts"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/buildrun"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Outbox side-effect kind registered by release for two-person signing maintenance (Master Plan Part 22.8).
const (
	KindAppleSigningMaintenance outbox.Kind = "apple.signing_maintenance"
)

// Canonical stream topics, events, audit actions, and notification kinds.
const (
	TopicSigning           = "signing"
	EventSigningExpiry     = "signing.expiry_alert"
	EventSignOffRequested  = "release.signoff.requested"
	EventSignOffResolved   = "release.signoff.updated"
	NotificationExpiryKind = "signing.expiry_notice"
	NotificationExpiryInb  = "signing.expiry_alert"

	AuditActionReleaseSubmitted       = "release.submitted"
	AuditActionReleaseSignOff         = "release.signed_off"
	AuditActionReleaseSignOffDeclined = "release.signoff_declined"
	AuditActionReleaseSignOffRefused  = "release.signoff_refused"
	AuditActionAPKPublished           = "release.apk_published"
	AuditActionSigningMaintenance     = "signing.maintenance"
	AuditActionExpiryMonitorRun       = "signing.expiry_monitor_run"
	AuditActionQuarterlyReviewSent    = "signing.quarterly_review_sent"
	AuditActionQuarterlyReviewDone    = "signing.quarterly_review_completed"
)

// ---------- Alerts Port (NEVER writes SQLite `alert` directly; strictly calls alerts.Service) ----------

// AlertRaiser wraps internal/alerts.Service so internal/release never touches table `alert`.
type AlertRaiser interface {
	Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error)
	Clear(ctx context.Context, dedupeKey string) (alerts.Alert, bool, error)
}

type alertsServiceAdapter struct {
	svc *alerts.Service
}

// NewAlertsAdapter wraps *alerts.Service onto AlertRaiser.
func NewAlertsAdapter(svc *alerts.Service) AlertRaiser {
	if svc == nil {
		return nil
	}
	return alertsServiceAdapter{svc: svc}
}

func (a alertsServiceAdapter) Raise(ctx context.Context, in alerts.RaiseInput) (alerts.RaiseResult, error) {
	return a.svc.Raise(ctx, in)
}

func (a alertsServiceAdapter) Clear(ctx context.Context, dedupeKey string) (alerts.Alert, bool, error) {
	return a.svc.Clear(ctx, dedupeKey)
}

// ---------- Policy & Role Directory Port (NEVER queries `role_grant` directly in SQL) ----------

// RoleDirectory resolves role holders and evaluates permissions strictly via *policy.Engine.
type RoleDirectory interface {
	Evaluate(ctx context.Context, req policy.Request) policy.Decision
	LoadActor(ctx context.Context, memberID string) (policy.Actor, error)
	ListActiveReleaseManagerIDs(ctx context.Context) ([]string, error)
	ListActiveSuperAdminAndOwnerIDs(ctx context.Context) (ownerID string, superAdminIDs []string, err error)
}

type policyRoleDirectory struct {
	eng *policy.Engine
}

// NewPolicyRoleDirectory adapts *policy.Engine onto RoleDirectory without reading `role_grant`.
func NewPolicyRoleDirectory(eng *policy.Engine) RoleDirectory {
	if eng == nil {
		return nil
	}
	return policyRoleDirectory{eng: eng}
}

func (d policyRoleDirectory) Evaluate(ctx context.Context, req policy.Request) policy.Decision {
	return d.eng.Evaluate(ctx, req)
}

func (d policyRoleDirectory) LoadActor(ctx context.Context, memberID string) (policy.Actor, error) {
	return d.eng.LoadActor(ctx, memberID)
}

func (d policyRoleDirectory) ListActiveReleaseManagerIDs(ctx context.Context) ([]string, error) {
	// TwoPersonSigningMaintenance uses SecondRuleReleaseManagerOrOwner; filter strictly to
	// actual active release_manager grant holders via LoadActor (never touching SQL role_grant).
	candidates, err := d.eng.ListEligibleSecondPersonIDs(ctx, policy.TwoPersonSigningMaintenance, "")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(candidates))
	for _, id := range candidates {
		actor, lerr := d.eng.LoadActor(ctx, id)
		if lerr != nil || actor.EffectiveStatus() != policy.MemberStatusActive {
			continue
		}
		for _, g := range actor.Roles {
			if g.Role == identity.RoleReleaseManager && g.Scope == identity.ScopeAll {
				out = append(out, id)
				break
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

func (d policyRoleDirectory) ListActiveSuperAdminAndOwnerIDs(ctx context.Context) (string, []string, error) {
	// TwoPersonGrantSuperAdmin uses SecondRuleSuperAdminOrOwner, returning all active
	// super_admins and the hub owner without touching SQL role_grant.
	candidates, err := d.eng.ListEligibleSecondPersonIDs(ctx, policy.TwoPersonGrantSuperAdmin, "")
	if err != nil {
		return "", nil, err
	}
	var ownerID string
	var superAdmins []string
	for _, id := range candidates {
		actor, lerr := d.eng.LoadActor(ctx, id)
		if lerr != nil || actor.EffectiveStatus() != policy.MemberStatusActive {
			continue
		}
		if actor.IsOwner {
			ownerID = id
		}
		for _, g := range actor.Roles {
			if g.Role == identity.RoleSuperAdmin && g.Scope == identity.ScopeAll {
				superAdmins = append(superAdmins, id)
				break
			}
		}
	}
	sort.Strings(superAdmins)
	return ownerID, superAdmins, nil
}

// ---------- Member Directory Port (non-secret member contact info) ----------

// MemberContact holds non-secret contact metadata from SQLite table `member`.
type MemberContact struct {
	MemberID     string
	Name         string
	FeishuOpenID string
	Language     feishu.Locale
	GitHubLogin  string
	Status       string
}

// MemberDirectory resolves member display names and Feishu open_ids.
type MemberDirectory interface {
	GetMember(ctx context.Context, memberID string) (MemberContact, error)
}

type sqliteMemberDirectory struct {
	store *store.Store
}

func (d sqliteMemberDirectory) GetMember(ctx context.Context, memberID string) (MemberContact, error) {
	if d.store == nil || strings.TrimSpace(memberID) == "" {
		return MemberContact{MemberID: memberID, Language: feishu.LocaleEN}, nil
	}
	var c MemberContact
	err := d.store.Read(ctx, func(r *store.Reader) error {
		var lang, gh sql.NullString
		qerr := r.QueryRowContext(ctx, `
			SELECT id, name, feishu_open_id, COALESCE(language, 'zh-Hans'), COALESCE(github_login, ''), status
			FROM member WHERE id = ?`, memberID).
			Scan(&c.MemberID, &c.Name, &c.FeishuOpenID, &lang, &gh, &c.Status)
		if errors.Is(qerr, sql.ErrNoRows) {
			c = MemberContact{MemberID: memberID, Language: feishu.LocaleEN}
			return nil
		}
		if qerr != nil {
			return qerr
		}
		c.Language = feishu.NormalizeLocale(lang.String)
		c.GitHubLogin = gh.String
		return nil
	})
	return c, err
}

// ---------- Developer Account Reader Port ----------

// DeveloperAccountRecord is a non-secret summary of a row in SQLite `developer_account`.
type DeveloperAccountRecord struct {
	ID          string
	Platform    string // "apple" | "google_play"
	AccountKey  string
	Status      string // "unconfigured" | "configured" | "confirmed" | "failed"
	Fields      map[string]any
	ConfirmedBy string
	ConfirmedAt *int64
}

// DeveloperAccountReader reads developer account statuses and metadata (never secrets).
type DeveloperAccountReader interface {
	CheckDeveloperAccount(ctx context.Context, platform, accountKey string) (buildrun.DeveloperAccountStatus, error)
	ListDeveloperAccounts(ctx context.Context) ([]DeveloperAccountRecord, error)
}

type sqliteDeveloperAccountReader struct {
	store   *store.Store
	checker *buildrun.SQLiteDeveloperAccountChecker
}

func newSQLiteDeveloperAccountReader(st *store.Store) DeveloperAccountReader {
	return &sqliteDeveloperAccountReader{
		store:   st,
		checker: &buildrun.SQLiteDeveloperAccountChecker{Store: st},
	}
}

func (r *sqliteDeveloperAccountReader) CheckDeveloperAccount(ctx context.Context, platform, accountKey string) (buildrun.DeveloperAccountStatus, error) {
	return r.checker.CheckDeveloperAccount(ctx, platform, accountKey)
}

func (r *sqliteDeveloperAccountReader) ListDeveloperAccounts(ctx context.Context) ([]DeveloperAccountRecord, error) {
	if r.store == nil {
		return nil, nil
	}
	var out []DeveloperAccountRecord
	err := r.store.Read(ctx, func(rd *store.Reader) error {
		rows, err := rd.QueryContext(ctx, `
			SELECT id, platform, account_key, COALESCE(fields_json, '{}'), status,
			       COALESCE(confirmed_by, ''), confirmed_at
			FROM developer_account
			ORDER BY platform ASC, account_key ASC`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				rec        DeveloperAccountRecord
				fieldsJSON string
				confAt     sql.NullInt64
			)
			if err := rows.Scan(&rec.ID, &rec.Platform, &rec.AccountKey, &fieldsJSON, &rec.Status, &rec.ConfirmedBy, &confAt); err != nil {
				return err
			}
			if confAt.Valid {
				v := confAt.Int64
				rec.ConfirmedAt = &v
			}
			_ = json.Unmarshal([]byte(fieldsJSON), &rec.Fields)
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}

// ---------- Devinfo Metadata & App-Repo Verification Ports ----------

// ObservedMatchExpiry represents certificate or provisioning profile metadata observed from
// Apple `match` branches or `signerd` sessions (never secret material).
type ObservedMatchExpiry struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // e.g. "apple_distribution_cert", "provisioning_profile"
	Path      string    `json:"path"`
	AppKey    string    `json:"app_key,omitempty"`
	Platform  string    `json:"platform,omitempty"` // "apple"
	ExpiresAt time.Time `json:"expires_at"`
}

// DevinfoMetadataSource reads non-secret registry files and observed match expiry metadata at the
// pinned devinfo commit (Master Plan Part 22.12, Dev Plan §21.9).
type DevinfoMetadataSource interface {
	PinnedCommit(ctx context.Context) (string, error)
	ReadCredentialsRegistry(ctx context.Context) (*devinfo.CredentialsRegistry, error)
	ReadTeamRegistry(ctx context.Context) (*devinfo.TeamRegistry, error)
	ReadAppRegistries(ctx context.Context) (map[string]*devinfo.AppRegistry, error)
	ReadRecipientsRegistry(ctx context.Context) (*devinfo.RecipientsRegistry, error)
	ListMatchExpiries(ctx context.Context) ([]ObservedMatchExpiry, error)
}

// LocalDirDevinfoSource reads non-secret devinfo YAML files from a local checkout directory
// (useful in hermetic tests and local mirror workspaces).
type LocalDirDevinfoSource struct {
	Dir           string
	CommitSHA     string
	MatchExpiries []ObservedMatchExpiry
}

func (s *LocalDirDevinfoSource) PinnedCommit(_ context.Context) (string, error) {
	if strings.TrimSpace(s.CommitSHA) != "" {
		return strings.TrimSpace(s.CommitSHA), nil
	}
	return "0000000000000000000000000000000000000000", nil
}

func (s *LocalDirDevinfoSource) ReadCredentialsRegistry(_ context.Context) (*devinfo.CredentialsRegistry, error) {
	raw, err := os.ReadFile(filepath.Join(s.Dir, "registry", "credentials.yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return &devinfo.CredentialsRegistry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("release: read credentials.yaml: %w", err)
	}
	var reg devinfo.CredentialsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("release: parse credentials.yaml: %w", err)
	}
	return &reg, nil
}

func (s *LocalDirDevinfoSource) ReadTeamRegistry(_ context.Context) (*devinfo.TeamRegistry, error) {
	raw, err := os.ReadFile(filepath.Join(s.Dir, "registry", "team.yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("release: read team.yaml: %w", err)
	}
	var reg devinfo.TeamRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("release: parse team.yaml: %w", err)
	}
	return &reg, nil
}

func (s *LocalDirDevinfoSource) ReadAppRegistries(_ context.Context) (map[string]*devinfo.AppRegistry, error) {
	appsDir := filepath.Join(s.Dir, "registry", "apps")
	entries, err := os.ReadDir(appsDir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]*devinfo.AppRegistry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("release: list registry/apps: %w", err)
	}
	out := make(map[string]*devinfo.AppRegistry)
	for _, de := range entries {
		if de.IsDir() || (!strings.HasSuffix(de.Name(), ".yaml") && !strings.HasSuffix(de.Name(), ".yml")) {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(appsDir, de.Name()))
		if rerr != nil {
			return nil, fmt.Errorf("release: read registry/apps/%s: %w", de.Name(), rerr)
		}
		var app devinfo.AppRegistry
		if yerr := yaml.Unmarshal(raw, &app); yerr != nil {
			return nil, fmt.Errorf("release: parse registry/apps/%s: %w", de.Name(), yerr)
		}
		if app.Key == "" {
			app.Key = strings.TrimSuffix(strings.TrimSuffix(de.Name(), ".yaml"), ".yml")
		}
		out[app.Key] = &app
	}
	return out, nil
}

func (s *LocalDirDevinfoSource) ReadRecipientsRegistry(_ context.Context) (*devinfo.RecipientsRegistry, error) {
	raw, err := os.ReadFile(filepath.Join(s.Dir, "keys", "recipients.yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return &devinfo.RecipientsRegistry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("release: read keys/recipients.yaml: %w", err)
	}
	var reg devinfo.RecipientsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("release: parse keys/recipients.yaml: %w", err)
	}
	return &reg, nil
}

func (s *LocalDirDevinfoSource) ListMatchExpiries(_ context.Context) ([]ObservedMatchExpiry, error) {
	return append([]ObservedMatchExpiry(nil), s.MatchExpiries...), nil
}

// AppRepoVerifyRequest asks the verifier to run `devinfo verify --app-repo` as a light job before release.
type AppRepoVerifyRequest struct {
	AppKey          string
	AppRepoDir      string
	DevinfoDir      string
	DevinfoCommit   string
	WindowsProvider string
	InitiatorID     string
	ProjectID       string
	ThreadID        string
}

// AppRepoVerifyResult summarizes the outcome of a pre-release `devinfo verify --app-repo` light job.
type AppRepoVerifyResult struct {
	JobID   string
	OK      bool
	Report  *devinfo.VerifyReport
	Summary string
}

// AppRepoVerifier runs the mandatory pre-release `devinfo verify --app-repo` light job (WP-121 step 5).
type AppRepoVerifier interface {
	VerifyAppRepo(ctx context.Context, req AppRepoVerifyRequest) (AppRepoVerifyResult, error)
}

// ---------- Store Upload & Signing Maintenance Client Ports (Injectable External Services) ----------

// EphemeralCredential holds short-lived decrypted credential material resolved strictly inside
// an upload or maintenance executor. Callers MUST `defer Zero()` immediately.
type EphemeralCredential struct {
	ASCKeyID        string
	ASCIssuerID     string
	ASCPrivateKey   secrets.Secret
	PlayServiceJSON secrets.Secret
	MatchPassword   secrets.Secret
}

// Zero wipes all decrypted secret material from memory.
func (c *EphemeralCredential) Zero() {
	if c == nil {
		return
	}
	c.ASCPrivateKey.Zero()
	c.PlayServiceJSON.Zero()
	c.MatchPassword.Zero()
}

// CredentialProvider supplies short-lived decrypted signing/upload credentials to outbox executors
// without ever embedding secret values in outbox payloads, SQLite rows, logs, or audit records.
type CredentialProvider interface {
	LoadAppleASC(ctx context.Context, devinfoCommit, ascKeyPath string) (*EphemeralCredential, error)
	LoadPlayServiceAccount(ctx context.Context, devinfoCommit, serviceAccountPath string) (*EphemeralCredential, error)
}

// AppleUploadRequest is passed to ASCClient.UploadBuild.
type AppleUploadRequest struct {
	AppKey         string
	BundleID       string
	Platform       string // "ios" | "macos" | "tvos"
	Channel        string // "testflight" | "app-store"
	Version        string
	BuildNumber    int64
	ArtifactPath   string
	ArtifactSHA256 string
	IdempotencyKey string
	Credential     *EphemeralCredential
}

// AppleUploadResult summarizes a confirmed Apple TestFlight or App Store upload (non-secret).
type AppleUploadResult struct {
	DeliveryID string
	BuildID    string
	Summary    string
}

// AppleBuildLookupRequest queries App Store Connect read-only to check if a build already arrived.
type AppleBuildLookupRequest struct {
	AppKey      string
	BundleID    string
	Platform    string
	Version     string
	BuildNumber int64
	Credential  *EphemeralCredential
}

// AppleBuildLookupResult reports read-only presence of an uploaded build in App Store Connect.
type AppleBuildLookupResult struct {
	Found   bool
	BuildID string
	Summary string
}

// ASCClient uploads signed Apple builds and performs read-only CheckSideEffect queries via the ASC API key.
type ASCClient interface {
	UploadBuild(ctx context.Context, req AppleUploadRequest) (AppleUploadResult, error)
	LookupBuild(ctx context.Context, req AppleBuildLookupRequest) (AppleBuildLookupResult, error)
}

// NotaryRequest is passed to NotaryToolRunner.SubmitAndStaple (`xcrun notarytool`).
type NotaryRequest struct {
	AppKey         string
	BundleID       string
	Version        string
	BuildNumber    int64
	ArtifactPath   string
	ArtifactSHA256 string
	Staple         bool
	IdempotencyKey string
	Credential     *EphemeralCredential
}

// NotaryResult summarizes a macOS notarization submission (non-secret).
type NotaryResult struct {
	SubmissionID string
	Status       string // "Accepted" | "Invalid" | "In Progress"
	Stapled      bool
	Summary      string
}

// NotaryToolRunner executes `xcrun notarytool` submit/info and `xcrun stapler staple`.
type NotaryToolRunner interface {
	SubmitAndStaple(ctx context.Context, req NotaryRequest) (NotaryResult, error)
	CheckSubmission(ctx context.Context, req NotaryRequest) (outbox.CheckResult, error)
}

// PlayUploadRequest is passed to PlaySupplyClient.Upload (`fastlane supply`).
type PlayUploadRequest struct {
	AppKey         string
	PackageName    string
	Version        string
	VersionCode    int64
	Track          string // default "internal"
	AABPath        string
	AABSHA256      string
	ReleaseStatus  string // default "draft"
	IdempotencyKey string
	Credential     *EphemeralCredential
}

// PlayUploadResult summarizes a confirmed Google Play `supply` upload (non-secret).
type PlayUploadResult struct {
	EditID      string
	Track       string
	VersionCode int64
	Summary     string
}

// PlayLookupRequest queries Google Play read-only to check if versionCode already exists on track.
type PlayLookupRequest struct {
	PackageName string
	Track       string
	VersionCode int64
	Credential  *EphemeralCredential
}

// PlayLookupResult reports read-only presence of a versionCode on Google Play.
type PlayLookupResult struct {
	Found   bool
	Summary string
}

// PlaySupplyClient uploads Android AABs via fastlane `supply` / Play Developer API (only when
// `distribution.android.play_internal == true` and Google Play account is `confirmed`).
type PlaySupplyClient interface {
	Upload(ctx context.Context, req PlayUploadRequest) (PlayUploadResult, error)
	LookupVersion(ctx context.Context, req PlayLookupRequest) (PlayLookupResult, error)
}

// MaintenanceExecRequest is passed to MaintenanceRunner for non-readonly `fastlane match` maintenance.
type MaintenanceExecRequest struct {
	JobID           string
	TwoPersonReqID  string
	MaintenanceKind string
	AppKey          string
	Platform        string
	TeamID          string
	MatchType       string
	MatchBranch     string
	ASCKeyPath      string
	Recipient       string
	Reason          string
	Approvers       []string
	SoloMode        bool
}

// MaintenanceExecResult summarizes a completed `signing_maintenance` job (non-secret).
type MaintenanceExecResult struct {
	Summary      string
	ActionsTaken []string
	NewCommitSHA string
}

// MaintenanceRunner executes a confirmed `signing_maintenance` job (non-readonly `fastlane match`
// using the `ci-app-manager` key).
type MaintenanceRunner interface {
	RunMaintenance(ctx context.Context, req MaintenanceExecRequest) (MaintenanceExecResult, error)
}

// GitHostAccessSummary describes external devinfo Git host access for quarterly access review cards.
type GitHostAccessSummary struct {
	HostKind      string   `json:"host_kind"`
	Verifiable    bool     `json:"verifiable"`
	Collaborators []string `json:"collaborators,omitempty"`
	TeamMembers   []string `json:"team_members,omitempty"`
	DriftLines    []string `json:"drift_lines,omitempty"`
	Note          string   `json:"note,omitempty"`
}

// GitHostAccessReader optionally inspects devinfo Git host collaborators for quarterly reviews.
type GitHostAccessReader interface {
	InspectDevinfoAccess(ctx context.Context, releaseManagerLogins []string) (GitHostAccessSummary, error)
}

// WindowsExpiryInspector reads Windows signing provider expiry state without duplicating signer logic.
// *signer.WindowsSigningService satisfies CheckExpiryState directly.
type WindowsExpiryInspector interface {
	CheckExpiryState(ctx context.Context) (signer.WindowsExpiryStatus, error)
}

var _ WindowsExpiryInspector = (*signer.WindowsSigningService)(nil)

// SchedulerRegistrar registers fixed-clock handlers onto *scheduler.Scheduler.
type SchedulerRegistrar interface {
	RegisterHandler(job string, h scheduler.Handler) error
}

var _ SchedulerRegistrar = (*scheduler.Scheduler)(nil)

// RepoLookup resolves local checkout directories and guild.yaml metadata for a repository ID.
type RepoLookup interface {
	RepoDir(ctx context.Context, repoID string) (string, error)
}

// RepoLookupFunc adapts a function to RepoLookup.
type RepoLookupFunc func(ctx context.Context, repoID string) (string, error)

func (f RepoLookupFunc) RepoDir(ctx context.Context, repoID string) (string, error) {
	if f == nil {
		return "", nil
	}
	return f(ctx, repoID)
}

// Config configures a release.Service.
type Config struct {
	Store                *store.Store       // required
	BuildQueue           *buildq.Queue      // required for release & maintenance jobs
	Outbox               *outbox.Engine     // required for crash-safe uploads & Feishu cards
	Policy               *policy.Engine     // required for R6/R30 authorization
	TwoPerson            *twoperson.Manager // required for WP-122 StartSigningMaintenance
	Settings             *settings.Registry // required for settings.Get[T] (Play toggle, Windows provider)
	Alerts               *alerts.Service    // optional direct alerts.Service (wrapped via NewAlertsAdapter)
	AlertRaiser          AlertRaiser        // optional override; defaults to NewAlertsAdapter(Alerts)
	Audit                *audit.Log         // optional hash-chained audit log
	Blobs                *blob.Store        // optional blob store for published hub downloads
	WindowsService       *signer.WindowsSigningService
	WindowsExpiry        WindowsExpiryInspector // optional override; defaults to WindowsService
	DevinfoSource        DevinfoMetadataSource  // pinned devinfo metadata reader
	AppRepoVerifier      AppRepoVerifier        // defaults to BuildqAppRepoVerifier using BuildQueue + DevinfoDir
	DevinfoDir           string                 // optional local devinfo checkout dir for BuildqAppRepoVerifier
	DevAccounts          DeveloperAccountReader // defaults to SQLite reader over developer_account
	Members              MemberDirectory        // defaults to SQLite reader over member
	RepoLookup           RepoLookup             // optional repoID -> local dir lookup for MCP / guild.yaml
	DownloadsDir         string                 // root directory for hub download catalog & artifacts
	DownloadsBaseURL     string                 // base URL prefix for links, default "/downloads"
	FeishuReleaseGroupID string                 // Feishu chat_id of the Release managers' group
	FeishuDeepLinks      feishu.DeepLinkConfig  // deep links for Feishu cards
	DefaultLocale        feishu.Locale          // default locale for Feishu cards (defaults to en)
	EnableFeishuApproval bool                   // when true, also plans feishu.approval.request alongside card
	Credentials          CredentialProvider     // ephemeral decrypted creds for store uploads
	ASC                  ASCClient              // TestFlight & App Store Connect client
	Notary               NotaryToolRunner       // macOS xcrun notarytool runner
	Play                 PlaySupplyClient       // Google Play fastlane supply client
	MaintenanceRunner    MaintenanceRunner      // optional runner for signing_maintenance jobs
	GitHostAccess        GitHostAccessReader    // optional Git host collaborator inspector for quarterly review
	SignOffTTL           time.Duration          // default 24h (R6)
	Location             *time.Location         // hub local timezone for 06:00/09:00/10:00 (default time.UTC)
	Now                  func() time.Time       // injectable clock
	Logger               *slog.Logger
}
