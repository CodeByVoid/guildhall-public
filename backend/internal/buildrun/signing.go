package buildrun

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Canonical V6 developer-account gate messages and deep link (WP-120 step 7, Dev Plan §21.7.1 & §22).
const (
	MsgKeyAccountUnconfirmed      = "signing.fail.accountUnconfirmed"
	AccountUnconfirmedDeepLinkURL = "guildhall://admin/people/signing"
	ExitCodeSigningPrecondition   = 78 // Master Plan C17: shim exit 78 for signing preconditions
)

// FormatAccountUnconfirmedEN returns the canonical English message for signing.fail.accountUnconfirmed.
func FormatAccountUnconfirmedEN(platform string) string {
	return fmt.Sprintf("Confirm the %s developer account in Admin › Developer info and signing first.", platformDisplayName(platform))
}

// FormatAccountUnconfirmedZH returns the canonical zh-Hans message for signing.fail.accountUnconfirmed.
func FormatAccountUnconfirmedZH(platform string) string {
	return fmt.Sprintf("请先在管理 › 开发者信息与签名中确认 %s 开发者账号。", platformDisplayName(platform))
}

// AccountUnconfirmedLink returns the deep link to P19 › Developer info and signing for platform.
func AccountUnconfirmedLink(platform string) string {
	p := normalizeAccountPlatform(platform)
	if p == "" {
		return AccountUnconfirmedDeepLinkURL
	}
	return AccountUnconfirmedDeepLinkURL + "#" + p
}

func platformDisplayName(platform string) string {
	switch normalizeAccountPlatform(platform) {
	case "apple":
		return "Apple"
	case "google_play":
		return "Google Play"
	case "windows":
		return "Windows"
	default:
		if s := strings.TrimSpace(platform); s != "" {
			return s
		}
		return "target"
	}
}

func normalizeAccountPlatform(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "apple", "ios", "macos", "tvos", "watchos", "visionos":
		return "apple"
	case "android", "google_play", "play":
		return "google_play"
	case "windows", "win", "win32", "msix":
		return "windows"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func normalizeSigningPlatform(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "apple", "ios", "macos", "tvos", "watchos", "visionos":
		return "apple"
	case "android", "google_play", "play":
		return "android"
	case "windows", "win", "win32", "msix":
		return "windows"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// DeveloperAccountStatus describes the stored status of one `developer_account` row (0003_v6.sql).
type DeveloperAccountStatus struct {
	Platform   string `json:"platform"` // "apple" | "google_play"
	AccountKey string `json:"account_key,omitempty"`
	Status     string `json:"status"` // "unconfigured" | "configured" | "confirmed" | "failed"
}

// IsConfirmed reports whether the developer account row is in the canonical `confirmed` state.
func (s DeveloperAccountStatus) IsConfirmed() bool {
	return strings.EqualFold(strings.TrimSpace(s.Status), "confirmed")
}

// DeveloperAccountChecker verifies whether a target platform's developer account is `confirmed`
// BEFORE a signing job enters Preparing or creates any RAM disk / temp keychain (WP-120, R44).
type DeveloperAccountChecker interface {
	CheckDeveloperAccount(ctx context.Context, platform, accountKey string) (DeveloperAccountStatus, error)
}

// DeveloperAccountCheckerFunc adapts a function to DeveloperAccountChecker.
type DeveloperAccountCheckerFunc func(ctx context.Context, platform, accountKey string) (DeveloperAccountStatus, error)

// CheckDeveloperAccount calls f(ctx, platform, accountKey).
func (f DeveloperAccountCheckerFunc) CheckDeveloperAccount(ctx context.Context, platform, accountKey string) (DeveloperAccountStatus, error) {
	return f(ctx, platform, accountKey)
}

// SQLiteDeveloperAccountChecker reads table `developer_account` from SQLite (`0003_v6.sql`).
// It implements both buildrun.DeveloperAccountChecker and buildq.DeveloperAccountChecker.
type SQLiteDeveloperAccountChecker struct {
	Store *store.Store
}

var (
	_ DeveloperAccountChecker        = (*SQLiteDeveloperAccountChecker)(nil)
	_ buildq.DeveloperAccountChecker = (*SQLiteDeveloperAccountChecker)(nil)
)

// CheckDeveloperAccount inspects the `developer_account` table for platform (and optional accountKey).
// When no row exists, returns Status="unconfigured".
func (c *SQLiteDeveloperAccountChecker) CheckDeveloperAccount(ctx context.Context, platform, accountKey string) (DeveloperAccountStatus, error) {
	plat := normalizeAccountPlatform(platform)
	if plat == "" || plat == "windows" {
		return DeveloperAccountStatus{Platform: plat, Status: "confirmed"}, nil
	}
	if c == nil || c.Store == nil {
		return DeveloperAccountStatus{Platform: plat, AccountKey: accountKey, Status: "unconfigured"}, nil
	}
	key := strings.TrimSpace(accountKey)
	out := DeveloperAccountStatus{
		Platform:   plat,
		AccountKey: key,
		Status:     "unconfigured",
	}

	err := c.Store.Read(ctx, func(r *store.Reader) error {
		if key != "" {
			var status string
			qErr := r.QueryRowContext(ctx,
				`SELECT status FROM developer_account WHERE platform = ? AND account_key = ?`,
				plat, key,
			).Scan(&status)
			if qErr == nil {
				out.Status = status
				return nil
			}
			if !errors.Is(qErr, sql.ErrNoRows) {
				return qErr
			}
			return nil
		}

		// When accountKey is unspecified, inspect the platform rows: confirmed wins if unique or
		// any confirmed row exists; otherwise return the most recently updated status.
		rows, qErr := r.QueryContext(ctx,
			`SELECT account_key, status FROM developer_account
			  WHERE platform = ?
			  ORDER BY CASE status WHEN 'confirmed' THEN 0 WHEN 'configured' THEN 1 WHEN 'failed' THEN 2 ELSE 3 END,
			           COALESCE(updated_at, 0) DESC, id ASC
			  LIMIT 1`,
			plat,
		)
		if qErr != nil {
			return qErr
		}
		defer func() { _ = rows.Close() }()
		if rows.Next() {
			if err := rows.Scan(&out.AccountKey, &out.Status); err != nil {
				return err
			}
		}
		return rows.Err()
	})
	if err != nil {
		return DeveloperAccountStatus{}, fmt.Errorf("buildrun: query developer_account (%s): %w", plat, err)
	}
	return out, nil
}

// IsAccountConfirmed implements buildq.DeveloperAccountChecker directly.
func (c *SQLiteDeveloperAccountChecker) IsAccountConfirmed(ctx context.Context, platform, appKey string) (bool, error) {
	st, err := c.CheckDeveloperAccount(ctx, platform, "")
	if err != nil {
		return false, err
	}
	_ = appKey
	return st.IsConfirmed(), nil
}

// SignerPreparer abstracts `guild-signer prepare` and `cleanup` (*signer.Engine and *signer.SignerdClient
// both implement this interface directly).
type SignerPreparer interface {
	Prepare(ctx context.Context, req signer.PrepareRequest) (*signer.PrepareResult, error)
	Cleanup(ctx context.Context, req signer.CleanupRequest) (*signer.CleanupResult, error)
}

var (
	_ SignerPreparer = (*signer.Engine)(nil)
	_ SignerPreparer = (*signer.SignerdClient)(nil)
)

// SigningJobSpecProvider reads validated signing job metadata from guildd (*signer.HubService and
// *signer.HubHTTPClient both implement this directly).
type SigningJobSpecProvider interface {
	GetSigningJobSpec(ctx context.Context, jobID string) (signer.SigningJobSpec, error)
}

var (
	_ SigningJobSpecProvider = (*signer.HubService)(nil)
	_ SigningJobSpecProvider = (*signer.HubHTTPClient)(nil)
)

// BuildNumberAllocator atomically increments `build_counters` and stamps `build_job.build_number`
// (*signer.HubService implements this directly).
type BuildNumberAllocator interface {
	NextBuildNumber(ctx context.Context, counterKey, jobID string) (int64, error)
}

var _ BuildNumberAllocator = (*signer.HubService)(nil)

// SigningTicketIssuer issues single-use Ed25519 signing tickets for active jobs when callers do
// not supply a pre-issued ticket in ExecutionHooks (*signer.HubService implements this directly).
type SigningTicketIssuer interface {
	IssueTicket(ctx context.Context, in signer.IssueTicketInput) (signer.IssuedTicket, error)
}

var _ SigningTicketIssuer = (*signer.HubService)(nil)

// SigningConfig configures WP-120 signer integration on ExecutorConfig.
// When nil, Executor runs normal non-signing WP-113 jobs unchanged.
type SigningConfig struct {
	// Preparer executes prepare/cleanup (*signer.Engine or *signer.SignerdClient).
	Preparer SignerPreparer
	// JobSpecs reads job signing metadata (*signer.HubService or *signer.HubHTTPClient).
	JobSpecs SigningJobSpecProvider
	// BuildNumbers allocates monotonic build numbers (*signer.HubService).
	BuildNumbers BuildNumberAllocator
	// TicketIssuer optionally issues single-use tickets when ExecutionHooks.Signing.Ticket is empty.
	TicketIssuer SigningTicketIssuer
	// DevAccounts checks `developer_account` status BEFORE entering Preparing (V6 gate).
	DevAccounts DeveloperAccountChecker
	// Settings reads `signing.windows.provider` and `distribution.android.play_internal` strictly
	// via settings.Get[T] (NEVER querying hub_setting directly in SQL!).
	Settings *settings.Registry
	// WindowsService optionally provides configured Windows signing metadata / provider factory.
	WindowsService *signer.WindowsSigningService
	// WindowsSignTool optionally overrides signtool execution for Windows signing jobs.
	WindowsSignTool signer.WindowsSignToolRunner
	// WindowsRoots optionally supplies CA trust roots for local_pfx pure-Go verification.
	WindowsRoots *x509.CertPool
	// SecurityRunner executes macOS `security`, `fastlane match`, and `codesign` (injectable for tests).
	SecurityRunner SecurityRunner
	// AppleHomeDir overrides HOME for provisioning profile snapshots/cleanup (defaults to os.UserHomeDir()).
	AppleHomeDir string
	// Sessions optionally updates LocalSessionRecord with temp keychain & profile UUIDs for crash recovery.
	Sessions *signer.LocalSessionStore
	// RedactorSocketDir optionally overrides the directory where private mode-0600 redactor sockets bind.
	RedactorSocketDir string
	// Audit optionally records `build.failed_early` when a pre-Preparing signing gate rejects a job.
	Audit *audit.Log
	// Now optionally overrides clock for deterministic tests.
	Now func() time.Time
}

// JobSigningHints supplies optional per-job signing metadata on ExecutionHooks.
type JobSigningHints struct {
	Ticket             string // pre-issued single-use Ed25519 ticket
	AppKey             string
	Platform           string // "apple" | "ios" | "macos" | "android" | "google_play" | "windows"
	TeamID             string // Apple team ID (for developer_account lookup + match/<TEAM>)
	MatchType          string // "development" | "appstore" | "adhoc" | "developer_id"
	MatchGitURL        string // optional local bare mirror file:// URL for fastlane match
	ExportMethod       string // e.g. "developer-id", "app-store", "ad-hoc", "play-upload"
	Channel            string // e.g. "testflight", "app-store", "play-internal", "apk"
	MarketingVersion   string // e.g. "1.2.3" (for MSIX 4-part version & Android GUILD_VERSION_NAME)
	BuildCounterKey    string // counter_key in build_counters (default "<app>/<platform>")
	Distribution       string // Windows: "sideload" | "store"
	PublisherSubject   string // Windows MSIX publisher DN
	WindowsProvider    string // optional override for frozen job provider
	ArtifactPath       string // optional path (relative to execDir or absolute) of artifact to sign/verify
	TimestampURL       string // Windows local_pfx RFC 3161 timestamp URL
	AndroidPropsPath   string // optional explicit relative devinfo path for Android keystore props
	AndroidKeystoreRel string // optional explicit relative devinfo path for Android keystore
	ForceSigningStep   bool   // force Android signing.properties env even when tool is a custom script in tests
}

// JobSigningSummary is delivered to ExecutionHooks.OnSigningEvent for observability & tests.
// It NEVER contains decrypted secret values.
type JobSigningSummary struct {
	JobID                 string                    `json:"job_id"`
	AppKey                string                    `json:"app_key,omitempty"`
	Platform              string                    `json:"platform,omitempty"`
	BuildNumber           int64                     `json:"build_number,omitempty"`
	MSIXVersion           string                    `json:"msix_version,omitempty"`
	DevinfoCommit         string                    `json:"devinfo_commit,omitempty"`
	WindowsProvider       string                    `json:"windows_provider,omitempty"`
	SignedWith            *buildq.SigningInfo       `json:"signed_with,omitempty"`
	SigningSummary        string                    `json:"signing_summary,omitempty"`
	RAMDiskUsed           bool                      `json:"ram_disk_used"`
	TempKeychainUsed      bool                      `json:"temp_keychain_used"`
	TempKeychainCleaned   bool                      `json:"temp_keychain_cleaned"`
	RAMDiskCleaned        bool                      `json:"ram_disk_cleaned"`
	AndroidPropsOnRAMDisk bool                      `json:"android_props_on_ram_disk"`
	AccountGateFailed     bool                      `json:"account_gate_failed"`
	ErrorKey              string                    `json:"error_key,omitempty"`
	EndReason             string                    `json:"end_reason,omitempty"`
	RedactionHits         int64                     `json:"redaction_hits"`
	WindowsSignResult     *signer.WindowsSignResult `json:"windows_sign_result,omitempty"`
}

// resolvedSigningPlan holds non-secret resolved parameters for a signing / packaging job.
type resolvedSigningPlan struct {
	Active           bool // true when signing or packaging metadata applies to this job
	NeedsDecryption  bool // false for Windows provider "none" and non-signing jobs
	NeedsBuildNumber bool // true for package and release jobs
	JobID            string
	Kind             string
	AppKey           string
	Platform         string // normalized: "apple" | "android" | "windows" | ""
	RawPlatform      string // original e.g. "macos", "ios", "google_play"
	TeamID           string
	MatchType        string
	MatchGitURL      string
	ExportMethod     string
	Channel          string
	MarketingVersion string
	BuildCounterKey  string
	Distribution     string
	PublisherSubject string
	WindowsProvider  string
	TimestampURL     string
	DevinfoCommit    string
	Ticket           string
	ArtifactPath     string
	AndroidPropsRel  string
	AndroidKeyRel    string
	ForceSigningStep bool
	PlayInternalOn   bool
	SpecFiles        []string
	InitiatorID      string
}

// activeSigningSession tracks live per-job ephemeral signing resources so deferred teardown
// ALWAYS deletes temp keychains, restores search lists, removes profiles, detaches RAM disks,
// and closes the redactor socket — even on failure, cancel, or timeout.
type activeSigningSession struct {
	plan         resolvedSigningPlan
	cfg          *SigningConfig
	scrubber     *signer.LogScrubber
	redactorSrv  *signer.RedactorSocketServer
	prepareRes   *signer.PrepareResult
	buildNumber  int64
	msixVersion  string
	extraEnv     map[string]string
	appleState   *appleSigningState
	androidState *androidSigningState
	summary      JobSigningSummary
	cleanedUp    bool
}

func (e *Executor) resolveSigningPlan(ctx context.Context, job *buildq.ClaimedJob, hints *JobSigningHints) (resolvedSigningPlan, error) {
	if e.cfg.Signing == nil || job == nil {
		return resolvedSigningPlan{}, nil
	}
	sc := e.cfg.Signing
	normKind := strings.ToLower(strings.TrimSpace(string(job.Kind)))
	isSigningKind := signer.IsSigningJobKind(normKind)
	isWindowsKind := normKind == string(buildq.KindWindows)
	if !job.NeedsSigning && !isSigningKind && !isWindowsKind && hints == nil {
		return resolvedSigningPlan{}, nil
	}
	// If it is a plain non-signing compile/test/ui-test/maintenance job with no signing hints, skip.
	if !job.NeedsSigning && !isSigningKind && !isWindowsKind {
		return resolvedSigningPlan{}, nil
	}
	// Package without NeedsSigning and without hints is unsigned preview/compile unless hints opt in.
	if normKind == string(buildq.KindPackage) && !job.NeedsSigning && hints == nil {
		return resolvedSigningPlan{}, nil
	}

	plan := resolvedSigningPlan{
		Active:           true,
		JobID:            job.JobID,
		Kind:             normKind,
		NeedsBuildNumber: normKind == string(buildq.KindPackage) || normKind == string(buildq.KindRelease),
	}

	if hints != nil {
		plan.Ticket = strings.TrimSpace(hints.Ticket)
		plan.AppKey = strings.TrimSpace(hints.AppKey)
		plan.RawPlatform = strings.ToLower(strings.TrimSpace(hints.Platform))
		plan.Platform = normalizeSigningPlatform(hints.Platform)
		plan.TeamID = strings.TrimSpace(hints.TeamID)
		plan.MatchType = strings.TrimSpace(hints.MatchType)
		plan.MatchGitURL = strings.TrimSpace(hints.MatchGitURL)
		plan.ExportMethod = strings.TrimSpace(hints.ExportMethod)
		plan.Channel = strings.ToLower(strings.TrimSpace(hints.Channel))
		plan.MarketingVersion = strings.TrimSpace(hints.MarketingVersion)
		plan.BuildCounterKey = strings.TrimSpace(hints.BuildCounterKey)
		plan.Distribution = strings.ToLower(strings.TrimSpace(hints.Distribution))
		plan.PublisherSubject = strings.TrimSpace(hints.PublisherSubject)
		plan.WindowsProvider = signer.NormalizeWindowsProvider(hints.WindowsProvider)
		plan.TimestampURL = strings.TrimSpace(hints.TimestampURL)
		plan.ArtifactPath = strings.TrimSpace(hints.ArtifactPath)
		plan.AndroidPropsRel = strings.TrimSpace(hints.AndroidPropsPath)
		plan.AndroidKeyRel = strings.TrimSpace(hints.AndroidKeystoreRel)
		plan.ForceSigningStep = hints.ForceSigningStep
	}

	// Read hub settings strictly through settings.Get[T] (Dev Plan §1 boundary).
	if sc.Settings != nil {
		if plan.WindowsProvider == "" {
			if wp, err := settings.Get[string](ctx, sc.Settings, settings.KeyWindowsSigningProvider); err == nil && strings.TrimSpace(wp) != "" {
				plan.WindowsProvider = signer.NormalizeWindowsProvider(wp)
			}
		}
		if pi, err := settings.Get[bool](ctx, sc.Settings, settings.KeyAndroidPlayInternal); err == nil {
			plan.PlayInternalOn = pi
		}
	}
	if plan.WindowsProvider == "" && sc.WindowsService != nil {
		if wp, _, err := sc.WindowsService.CurrentProvider(ctx); err == nil && wp != "" {
			plan.WindowsProvider = wp
		}
	}

	// Query hub job spec if available (pure read — creates ZERO RAM disks and ZERO keychains).
	if sc.JobSpecs != nil && isSigningKind {
		if spec, err := sc.JobSpecs.GetSigningJobSpec(ctx, job.JobID); err == nil {
			if plan.AppKey == "" {
				plan.AppKey = spec.AppKey
			}
			if plan.Platform == "" && spec.Platform != "" {
				plan.RawPlatform = strings.ToLower(strings.TrimSpace(spec.Platform))
				plan.Platform = normalizeSigningPlatform(spec.Platform)
			}
			if plan.ExportMethod == "" {
				plan.ExportMethod = spec.ExportMethod
			}
			if plan.DevinfoCommit == "" {
				plan.DevinfoCommit = spec.DevinfoCommit
			}
			if plan.WindowsProvider == "" && spec.WindowsProvider != "" {
				plan.WindowsProvider = signer.NormalizeWindowsProvider(spec.WindowsProvider)
			}
			if plan.InitiatorID == "" {
				plan.InitiatorID = spec.InitiatorID
			}
			plan.SpecFiles = append([]string(nil), spec.Files...)
		}
	}

	if plan.Platform == "" && isWindowsKind {
		plan.Platform = "windows"
		plan.RawPlatform = "windows"
	}
	if plan.Platform == "" {
		plan.Platform = inferPlatformFromJob(job)
		if plan.RawPlatform == "" {
			plan.RawPlatform = plan.Platform
		}
	}

	if plan.Platform == "windows" {
		if plan.WindowsProvider == "" {
			plan.WindowsProvider = signer.WindowsProviderNone
		}
		// Windows provider "none" is NOT a signing job (WP-120 step 7, WP-193, R45).
		plan.NeedsDecryption = plan.WindowsProvider == signer.WindowsProviderSelfSignedTest || plan.WindowsProvider == signer.WindowsProviderLocalPFX
	} else {
		plan.NeedsDecryption = isSigningKind && (job.NeedsSigning || normKind != string(buildq.KindPackage))
	}

	if plan.BuildCounterKey == "" && plan.AppKey != "" {
		if plan.Platform != "" {
			plan.BuildCounterKey = plan.AppKey + "/" + plan.Platform
		} else {
			plan.BuildCounterKey = plan.AppKey
		}
	}
	if plan.ExportMethod == "" {
		switch plan.Platform {
		case "apple":
			if plan.RawPlatform == "macos" {
				plan.ExportMethod = "developer-id"
			} else if normKind == string(buildq.KindRelease) {
				plan.ExportMethod = "app-store"
			} else {
				plan.ExportMethod = "development"
			}
		case "android":
			plan.ExportMethod = "play-upload"
		case "windows":
			plan.ExportMethod = plan.WindowsProvider
		}
	}
	return plan, nil
}

func inferPlatformFromJob(job *buildq.ClaimedJob) string {
	tool := normalizeToolKey(job.Tool)
	if tool == "" {
		t, _ := resolveJobInvocation(job)
		tool = normalizeToolKey(t)
	}
	switch tool {
	case "xcodebuild", "xcrun", "fastlane", "codesign":
		return "apple"
	case "gradle", "gradlew":
		return "android"
	case "msbuild", "signtool":
		return "windows"
	}
	low := strings.ToLower(job.Cmd)
	switch {
	case strings.Contains(low, "xcodebuild") || strings.Contains(low, "macos") || strings.Contains(low, ".app"):
		return "apple"
	case strings.Contains(low, "gradlew") || strings.Contains(low, "gradle") || strings.Contains(low, "android"):
		return "android"
	case strings.Contains(low, "msix") || strings.Contains(low, "signtool") || strings.Contains(low, "windows"):
		return "windows"
	default:
		return ""
	}
}

// checkPrePreparingGates enforces V6 pre-Preparing gates BEFORE creating any worktree, RAM disk,
// or temp keychain (WP-120 step 7, Dev Plan §21.7.1, Master Plan Part 22.8).
func (e *Executor) checkPrePreparingGates(ctx context.Context, plan resolvedSigningPlan) (failReason, failKey, failMsg string, blocked bool) {
	if !plan.Active {
		return "", "", "", false
	}
	sc := e.cfg.Signing

	// Gate 1: Windows provider rules.
	if plan.Platform == "windows" {
		switch plan.WindowsProvider {
		case signer.WindowsProviderNone, "":
			// Explicitly NOT a signing job; NEVER blocked by developer_account_unconfirmed.
			return "", "", "", false
		case signer.WindowsProviderExternal:
			return signer.ReasonProviderNotImplemented, "signing.windows.notImplemented", signer.WindowsExternalNotImplMsg, true
		case signer.WindowsProviderSelfSignedTest, signer.WindowsProviderLocalPFX:
			// Windows does not require an Apple/Google Play developer_account row (0003_v6.sql).
			return "", "", "", false
		default:
			return buildq.EndReasonPrepareFailed, "", fmt.Sprintf("unknown Windows signing provider %q", plan.WindowsProvider), true
		}
	}

	// Gate 2: developer_account_unconfirmed gate for Apple (all signing jobs) and Google Play
	// (upload to Play / play-internal channel / explicit google_play platform).
	if !plan.NeedsDecryption || sc == nil || sc.DevAccounts == nil {
		return "", "", "", false
	}

	var checkPlatform string
	var accountKey string
	switch plan.Platform {
	case "apple":
		checkPlatform = "apple"
		accountKey = plan.TeamID
	case "android":
		needsPlayAccount := plan.RawPlatform == "google_play" ||
			plan.Channel == "play-internal" ||
			plan.Channel == "play" ||
			plan.Channel == "google_play" ||
			plan.Kind == string(buildq.KindUpload) ||
			(plan.Kind == string(buildq.KindRelease) && plan.PlayInternalOn)
		if needsPlayAccount {
			checkPlatform = "google_play"
		}
	}
	if checkPlatform == "" {
		return "", "", "", false
	}

	st, err := sc.DevAccounts.CheckDeveloperAccount(ctx, checkPlatform, accountKey)
	if err != nil {
		return buildq.EndReasonDeveloperAccountUnconfirmed, MsgKeyAccountUnconfirmed,
			fmt.Sprintf("%s: %s (%v)", MsgKeyAccountUnconfirmed, FormatAccountUnconfirmedEN(checkPlatform), err), true
	}
	if !st.IsConfirmed() {
		enMsg := FormatAccountUnconfirmedEN(checkPlatform)
		link := AccountUnconfirmedLink(checkPlatform)
		if sc.Audit != nil {
			nowMs := time.Now().UTC().UnixMilli()
			if sc.Now != nil {
				nowMs = sc.Now().UTC().UnixMilli()
			}
			_, _ = sc.Audit.Append(ctx, audit.Entry{
				Actor:  "guild-buildd",
				Action: "build.failed_early",
				Target: plan.JobID,
				Details: map[string]any{
					"job_id":   plan.JobID,
					"platform": checkPlatform,
					"status":   st.Status,
					"reason":   buildq.EndReasonDeveloperAccountUnconfirmed,
					"key":      MsgKeyAccountUnconfirmed,
					"link":     link,
				},
				At: nowMs,
			})
		}
		return buildq.EndReasonDeveloperAccountUnconfirmed, MsgKeyAccountUnconfirmed,
			fmt.Sprintf("%s: %s (%s)", MsgKeyAccountUnconfirmed, enMsg, link), true
	}
	return "", "", "", false
}

// beginSigningSession initializes the per-job LogScrubber, private mode-0600 redactor socket,
// allocates GUILDHALL_BUILD_NUMBER (for package/release), runs signer.Prepare when decryption is
// required, and sets up platform-specific signing environments (Apple keychain/match, Android
// signing.properties on RAM disk, Windows publisher/MSIX version).
func (e *Executor) beginSigningSession(
	ctx context.Context,
	job *buildq.ClaimedJob,
	plan resolvedSigningPlan,
	ws *preparedWorkspace,
	tool string,
	args []string,
	scrubber *signer.LogScrubber,
	logOut, logErr *signer.ScrubWriter,
) (*activeSigningSession, string, error) {
	sc := e.cfg.Signing
	if scrubber == nil {
		scrubber = signer.NewLogScrubber()
	}
	sess := &activeSigningSession{
		plan:     plan,
		cfg:      sc,
		scrubber: scrubber,
		extraEnv: make(map[string]string),
		summary: JobSigningSummary{
			JobID:           job.JobID,
			AppKey:          plan.AppKey,
			Platform:        plan.Platform,
			WindowsProvider: plan.WindowsProvider,
		},
	}

	// Enrich app metadata from repo guild.yaml if present and missing in plan.
	if ws != nil && ws.repoRoot != "" {
		enrichPlanFromGuildYAML(&sess.plan, ws.repoRoot)
		sess.summary.AppKey = sess.plan.AppKey
	}

	// Step A: Atomic build number allocation when package/release enters Preparing (Master Plan Part 22.9).
	if sess.plan.NeedsBuildNumber && sc.BuildNumbers != nil {
		counterKey := sess.plan.BuildCounterKey
		if counterKey == "" {
			if sess.plan.AppKey != "" {
				counterKey = sess.plan.AppKey
			} else {
				counterKey = "default/" + sess.plan.Platform
			}
		}
		bn, err := sc.BuildNumbers.NextBuildNumber(ctx, counterKey, job.JobID)
		if err != nil {
			return sess, buildq.EndReasonPrepareFailed, fmt.Errorf("allocate build number (%s): %w", counterKey, err)
		}
		sess.buildNumber = bn
		sess.summary.BuildNumber = bn
		sess.extraEnv["GUILDHALL_BUILD_NUMBER"] = fmt.Sprintf("%d", bn)
		sess.extraEnv["GUILD_BUILD_NUMBER"] = fmt.Sprintf("%d", bn)
	}
	if sess.plan.MarketingVersion != "" {
		sess.extraEnv["GUILDHALL_MARKETING_VERSION"] = sess.plan.MarketingVersion
		sess.extraEnv["GUILD_VERSION_NAME"] = sess.plan.MarketingVersion
	}

	// Windows non-secret env (MSIX 4-part version + Publisher OID for unsigned/signed).
	if sess.plan.Platform == "windows" {
		if sess.buildNumber > 0 || sess.plan.MarketingVersion != "" {
			msixVer, err := signer.FormatMSIXVersion(sess.plan.MarketingVersion, sess.buildNumber, sess.plan.Distribution == "store")
			if err != nil {
				return sess, buildq.EndReasonPrepareFailed, err
			}
			sess.msixVersion = msixVer
			sess.summary.MSIXVersion = msixVer
			sess.extraEnv["GUILDHALL_MSIX_VERSION"] = msixVer
		}
		sess.extraEnv["GUILDHALL_WINDOWS_PROVIDER"] = sess.plan.WindowsProvider
		sess.extraEnv["GUILDHALL_WINDOWS_PUBLISHER"] = signer.WindowsPublisherFor(sess.plan.WindowsProvider, sess.plan.PublisherSubject)
	}

	// If no decryption is needed (e.g. Windows provider "none"), we are ready with zero RAM disks!
	if !sess.plan.NeedsDecryption {
		return sess, "", nil
	}
	if sc.Preparer == nil {
		return sess, buildq.EndReasonPrepareFailed, errors.New("buildrun: signing job requires SigningConfig.Preparer")
	}

	// Step B: Start private mode-0600 Unix domain socket for one-way secret fingerprints.
	sockPath, err := allocateRedactorSocketPath(sc.RedactorSocketDir, e.cfg.WorkRoot, job.JobID)
	if err != nil {
		return sess, buildq.EndReasonPrepareFailed, fmt.Errorf("allocate redactor socket path: %w", err)
	}
	redactorSrv, err := signer.ListenRedactorSocket(sockPath, scrubber)
	if err != nil {
		return sess, buildq.EndReasonPrepareFailed, fmt.Errorf("listen redactor socket: %w", err)
	}
	sess.redactorSrv = redactorSrv

	// Step C: Obtain or issue single-use signing ticket if issuer is wired and no ticket was passed.
	ticket := sess.plan.Ticket
	if ticket == "" && sc.TicketIssuer != nil {
		devCommit := sess.plan.DevinfoCommit
		if devCommit == "" && sc.JobSpecs != nil {
			if spec, serr := sc.JobSpecs.GetSigningJobSpec(ctx, job.JobID); serr == nil {
				devCommit = spec.DevinfoCommit
				sess.plan.DevinfoCommit = devCommit
				if len(sess.plan.SpecFiles) == 0 {
					sess.plan.SpecFiles = append([]string(nil), spec.Files...)
				}
			}
		}
		if devCommit != "" {
			issued, terr := sc.TicketIssuer.IssueTicket(ctx, signer.IssueTicketInput{
				JobID:         job.JobID,
				AppKey:        sess.plan.AppKey,
				Kind:          sess.plan.Kind,
				Platform:      sess.plan.Platform,
				Purpose:       sess.plan.Kind,
				Files:         sess.plan.SpecFiles,
				DevinfoCommit: devCommit,
				InitiatorID:   sess.plan.InitiatorID,
			})
			if terr != nil {
				return sess, reasonOrFallback(terr, buildq.EndReasonPrepareFailed), terr
			}
			ticket = issued.Token
		}
	}

	// Step D: Invoke `guild-signer prepare` -> creates RAM disk, decrypts allowlisted files, sends fingerprints.
	prepRes, err := sc.Preparer.Prepare(ctx, signer.PrepareRequest{
		JobID:              job.JobID,
		AppKey:             sess.plan.AppKey,
		Kind:               sess.plan.Kind,
		Platform:           sess.plan.Platform,
		ExportMethod:       sess.plan.ExportMethod,
		Ticket:             ticket,
		RedactorSocketPath: redactorSrv.Path(),
	})
	if err != nil {
		return sess, reasonOrFallback(err, buildq.EndReasonPrepareFailed), err
	}
	sess.prepareRes = prepRes
	sess.plan.DevinfoCommit = prepRes.DevinfoCommit
	sess.summary.DevinfoCommit = prepRes.DevinfoCommit
	sess.summary.RAMDiskUsed = true

	// Step E: Platform-specific ephemeral setup strictly inside RAM disk.
	switch sess.plan.Platform {
	case "apple":
		appleSt, endReason, aErr := prepareAppleSigning(ctx, sess, logOut, logErr)
		sess.appleState = appleSt
		if appleSt != nil && appleSt.KeychainCreated {
			sess.summary.TempKeychainUsed = true
		}
		if aErr != nil {
			return sess, endReason, aErr
		}
		for k, v := range appleSt.BuildEnv {
			sess.extraEnv[k] = v
		}

	case "android":
		andSt, aErr := prepareAndroidSigning(sess, ws, tool, args)
		sess.androidState = andSt
		if aErr != nil {
			return sess, buildq.EndReasonPrepareFailed, aErr
		}
		sess.summary.AndroidPropsOnRAMDisk = true
		for k, v := range andSt.BuildEnv {
			sess.extraEnv[k] = v
		}
	}

	return sess, "", nil
}

// finalizeSigning runs post-build signing/verification steps (Windows signing via WindowsSigner,
// optional Apple `codesign -dv` verification) and populates `FinishReport.SignedWith` and
// `FinishReport.SigningSummary`.
func (sess *activeSigningSession) finalizeSigning(
	ctx context.Context,
	ws *preparedWorkspace,
	report *buildq.FinishReport,
	logOut, logErr *signer.ScrubWriter,
) {
	if sess == nil || !sess.plan.Active || report.State != buildq.StateSucceeded {
		return
	}

	switch sess.plan.Platform {
	case "windows":
		if err := finalizeWindowsSigning(ctx, sess, ws, report, logOut, logErr); err != nil {
			report.State = buildq.StateFailed
			report.ExitCode = 1
			if r := signer.ReasonOf(err); r != "" {
				report.EndReason = r
			} else {
				report.EndReason = signer.ReasonWindowsSigningTestFailed
			}
			safeSummary := string(sess.scrubber.Scrub(sess.plan.JobID, []byte(err.Error())))
			report.Summary = safeSummary
			sess.summary.EndReason = report.EndReason
			return
		}
	case "apple":
		if err := verifyAppleArtifactIfPresent(ctx, sess, ws, logOut, logErr); err != nil {
			report.State = buildq.StateFailed
			report.ExitCode = 1
			report.EndReason = buildq.EndReasonPrepareFailed
			report.Summary = string(sess.scrubber.Scrub(sess.plan.JobID, []byte(err.Error())))
			return
		}
		info := &buildq.SigningInfo{
			AppKey:        sess.plan.AppKey,
			Platform:      "apple",
			Channel:       sess.plan.Channel,
			Method:        sess.plan.ExportMethod,
			DevinfoCommit: sess.plan.DevinfoCommit,
			Label:         signer.WindowsLabelSigned,
		}
		report.SignedWith = info
		report.SigningSummary = info.FormatSummary()

	case "android":
		info := &buildq.SigningInfo{
			AppKey:        sess.plan.AppKey,
			Platform:      "android",
			Channel:       sess.plan.Channel,
			Method:        sess.plan.ExportMethod,
			DevinfoCommit: sess.plan.DevinfoCommit,
			Label:         signer.WindowsLabelSigned,
		}
		report.SignedWith = info
		report.SigningSummary = info.FormatSummary()
	}

	sess.summary.SignedWith = report.SignedWith
	sess.summary.SigningSummary = report.SigningSummary
	if sess.scrubber != nil {
		sess.summary.RedactionHits = sess.scrubber.RedactionCount()
	}
}

// teardown ALWAYS runs (via defer) on success, failure, cancel, or timeout to guarantee zero
// leaked temp keychains, zero leaked profiles, zero mounted RAM disks, and closed sockets.
func (sess *activeSigningSession) teardown() {
	if sess == nil || sess.cleanedUp {
		return
	}
	sess.cleanedUp = true

	tearCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Apple temp keychain delete, search-list restore, and profile removal.
	if sess.appleState != nil {
		if err := teardownAppleSigning(tearCtx, sess); err == nil {
			sess.summary.TempKeychainCleaned = true
		}
	}

	// 2. Signer cleanup (detaches & securely wipes RAM disk, updates signing_session, writes
	//    signing.cleanup event + audit, clears redactor fingerprints).
	if sess.prepareRes != nil && sess.cfg != nil && sess.cfg.Preparer != nil {
		var sockPath string
		if sess.redactorSrv != nil {
			sockPath = sess.redactorSrv.Path()
		}
		if res, err := sess.cfg.Preparer.Cleanup(tearCtx, signer.CleanupRequest{
			JobID:              sess.plan.JobID,
			RedactorSocketPath: sockPath,
		}); err == nil && res != nil && res.RAMDiskDetached {
			sess.summary.RAMDiskCleaned = true
		}
	}

	// 3. Close private redactor Unix socket and drop job fingerprints.
	if sess.scrubber != nil {
		sess.summary.RedactionHits = sess.scrubber.RedactionCount()
		sess.scrubber.ClearJob(sess.plan.JobID)
	}
	if sess.redactorSrv != nil {
		_ = sess.redactorSrv.Close()
	}
}

func allocateRedactorSocketPath(preferredDir, workRoot, jobID string) (string, error) {
	shortID := sanitizePathToken(jobID, "job")
	if len(shortID) > 20 {
		shortID = shortID[:20]
	}
	candidates := []string{}
	if strings.TrimSpace(preferredDir) != "" {
		candidates = append(candidates, filepath.Join(filepath.Clean(preferredDir), shortID+".rsock"))
	}
	if strings.TrimSpace(workRoot) != "" {
		candidates = append(candidates, filepath.Join(filepath.Clean(workRoot), "run", shortID+".rsock"))
	}
	// Keep path safely below macOS 104-byte Unix domain sun_path ceiling.
	for _, c := range candidates {
		if len(c) <= 92 {
			if err := os.MkdirAll(filepath.Dir(c), 0o700); err == nil {
				return c, nil
			}
		}
	}
	// Fallback to short system temp path (e.g. /tmp/ghr-<rand>.sock) when workspace path is deep.
	tmpBase := "/tmp"
	if _, err := os.Stat(tmpBase); err != nil {
		tmpBase = os.TempDir()
	}
	f, err := os.CreateTemp(tmpBase, "ghr-*.sock")
	if err != nil {
		return "", err
	}
	p := f.Name()
	_ = f.Close()
	_ = os.Remove(p)
	return p, nil
}

func enrichPlanFromGuildYAML(plan *resolvedSigningPlan, repoRoot string) {
	if plan == nil || strings.TrimSpace(repoRoot) == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "guild.yaml"))
	if err != nil {
		return
	}
	var gy devinfo.GuildYAML
	if err := yaml.Unmarshal(raw, &gy); err != nil {
		return
	}
	if plan.AppKey == "" && strings.TrimSpace(gy.Devinfo.App) != "" {
		plan.AppKey = strings.TrimSpace(gy.Devinfo.App)
	}
	if plan.BuildCounterKey == "" && plan.AppKey != "" {
		if plan.Platform != "" {
			plan.BuildCounterKey = plan.AppKey + "/" + plan.Platform
		} else {
			plan.BuildCounterKey = plan.AppKey
		}
	}
}

func reasonOrFallback(err error, fallback string) string {
	if r := signer.ReasonOf(err); r != "" {
		return r
	}
	return fallback
}
