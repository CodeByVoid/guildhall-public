package release

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/devinfo"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/relay"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/signer"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

const (
	// DefaultSignOffTTL is the 24-hour release sign-off expiry window (R6).
	DefaultSignOffTTL = 24 * time.Hour

	// Surface identifiers for SignOffRelease (R6: never an approve button in desktop thread).
	SurfaceFeishu        = "feishu"
	SurfaceMobile        = "mobile"
	SurfaceH5            = "h5"
	SurfaceDesktopThread = "desktop_thread"
)

// Service coordinates WP-121 (release pipeline, pre-release devinfo verify, R6 release-manager
// sign-off, crash-safe outbox store uploads, V6 Android hub download page) and WP-122 (two-person
// signing maintenance with solo-mode fallback, 06:00 expiry monitor + 09:00 Feishu notices,
// V6 Windows informational expiry state, quarterly access review cards, and weekly expiry summaries).
type Service struct {
	store             *store.Store
	buildq            *buildq.Queue
	outbox            *outbox.Engine
	policy            *policy.Engine
	roles             RoleDirectory
	twoPerson         *twoperson.Manager
	settings          *settings.Registry
	alerts            AlertRaiser
	audit             *audit.Log
	downloads         *DownloadCatalog
	windowsSvc        *signer.WindowsSigningService
	windowsExpiry     WindowsExpiryInspector
	devinfoSource     DevinfoMetadataSource
	appRepoVerifier   AppRepoVerifier
	devinfoDir        string
	devAccounts       DeveloperAccountReader
	members           MemberDirectory
	repoLookup        RepoLookup
	feishuGroupID     string
	feishuLinks       feishu.DeepLinkConfig
	defaultLocale     feishu.Locale
	enableFeishuApr   bool
	creds             CredentialProvider
	asc               ASCClient
	notary            NotaryToolRunner
	play              PlaySupplyClient
	maintenanceRunner MaintenanceRunner
	gitHostAccess     GitHostAccessReader
	signOffTTL        time.Duration
	loc               *time.Location
	now               func() time.Time
	logger            *slog.Logger

	maintMu       sync.RWMutex
	maintJobsByTP map[string]string // two_person_request.id -> build_job.id
}

// Compile-time interface verifications for clean hub integration.
var (
	_ relay.SignOffProcessor = (*Service)(nil)
	_ feishu.ApprovalHandler = (*Service)(nil)
)

// NewService constructs a fully wired release.Service and registers its two-person executor
// on cfg.TwoPerson when provided.
func NewService(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, wrapWireError(ErrInvalidArgument, "store is required", nil)
	}
	if cfg.Policy == nil {
		return nil, wrapWireError(ErrInvalidArgument, "policy engine is required", nil)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	loc := cfg.Location
	if loc == nil {
		loc = nowFn().Location()
		if loc == nil {
			loc = time.UTC
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	signOffTTL := cfg.SignOffTTL
	if signOffTTL <= 0 {
		signOffTTL = DefaultSignOffTTL
	}
	alertRaiser := cfg.AlertRaiser
	if alertRaiser == nil && cfg.Alerts != nil {
		alertRaiser = NewAlertsAdapter(cfg.Alerts)
	}
	winExpiry := cfg.WindowsExpiry
	if winExpiry == nil && cfg.WindowsService != nil {
		winExpiry = cfg.WindowsService
	}
	devAccounts := cfg.DevAccounts
	if devAccounts == nil {
		devAccounts = newSQLiteDeveloperAccountReader(cfg.Store)
	}
	members := cfg.Members
	if members == nil {
		members = sqliteMemberDirectory{store: cfg.Store}
	}
	downloads, err := NewDownloadCatalog(cfg.DownloadsDir, cfg.DownloadsBaseURL, cfg.Blobs, nowFn)
	if err != nil {
		return nil, err
	}
	defaultLocale := feishu.NormalizeLocale(string(cfg.DefaultLocale))
	if cfg.DefaultLocale == "" {
		defaultLocale = feishu.LocaleEN
	}

	svc := &Service{
		store:             cfg.Store,
		buildq:            cfg.BuildQueue,
		outbox:            cfg.Outbox,
		policy:            cfg.Policy,
		roles:             NewPolicyRoleDirectory(cfg.Policy),
		twoPerson:         cfg.TwoPerson,
		settings:          cfg.Settings,
		alerts:            alertRaiser,
		audit:             cfg.Audit,
		downloads:         downloads,
		windowsSvc:        cfg.WindowsService,
		windowsExpiry:     winExpiry,
		devinfoSource:     cfg.DevinfoSource,
		appRepoVerifier:   cfg.AppRepoVerifier,
		devinfoDir:        strings.TrimSpace(cfg.DevinfoDir),
		devAccounts:       devAccounts,
		members:           members,
		repoLookup:        cfg.RepoLookup,
		feishuGroupID:     strings.TrimSpace(cfg.FeishuReleaseGroupID),
		feishuLinks:       cfg.FeishuDeepLinks,
		defaultLocale:     defaultLocale,
		enableFeishuApr:   cfg.EnableFeishuApproval,
		creds:             cfg.Credentials,
		asc:               cfg.ASC,
		notary:            cfg.Notary,
		play:              cfg.Play,
		maintenanceRunner: cfg.MaintenanceRunner,
		gitHostAccess:     cfg.GitHostAccess,
		signOffTTL:        signOffTTL,
		loc:               loc,
		now:               nowFn,
		logger:            logger,
		maintJobsByTP:     make(map[string]string),
	}

	if svc.appRepoVerifier == nil && svc.buildq != nil {
		svc.appRepoVerifier = &BuildqAppRepoVerifier{
			Queue:         svc.buildq,
			DevinfoSource: svc.devinfoSource,
			Audit:         svc.audit,
			Now:           svc.now,
		}
	}

	if svc.twoPerson != nil {
		svc.twoPerson.RegisterExecutor(twoperson.ActionSigningMaintenance, svc.signingMaintenanceExecutor())
	}

	return svc, nil
}

// Downloads returns the hub download catalog for publishing and serving `/downloads/...`.
func (s *Service) Downloads() *DownloadCatalog { return s.downloads }

// DownloadsHandler returns the HTTP handler for `/downloads/...`.
func (s *Service) DownloadsHandler() http.Handler { return s.downloads.Handler() }

// RegisterScheduledHandlers registers WP-122's fixed-clock control-plane jobs on sched
// (independent of the exclusive window, R12, V6-6; zero model calls):
//   - `expiry_monitor` (daily 06:00 hub local time)
//   - `expiry_monitor_post` (daily 09:00 hub local time)
//   - `quarterly_access_review` (first Monday of Jan/Apr/Jul/Oct at 10:00 hub local time)
func (s *Service) RegisterScheduledHandlers(sched SchedulerRegistrar) error {
	if sched == nil {
		return wrapWireError(ErrInvalidArgument, "scheduler registrar is required", nil)
	}
	if err := sched.RegisterHandler(scheduler.JobExpiryMonitor, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.RunExpiryMonitor(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("release: register %s: %w", scheduler.JobExpiryMonitor, err)
	}
	if err := sched.RegisterHandler(scheduler.JobExpiryMonitorPost, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.FlushExpiryFeishuNotices(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("release: register %s: %w", scheduler.JobExpiryMonitorPost, err)
	}
	if err := sched.RegisterHandler(scheduler.JobQuarterlyAccessReview, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.RunQuarterlyAccessReview(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("release: register %s: %w", scheduler.JobQuarterlyAccessReview, err)
	}
	return nil
}

// ---------- Pre-Release `devinfo verify --app-repo` Light Job Runner ----------

// BuildqAppRepoVerifier executes `devinfo verify --app-repo` as a real `buildq.KindDevinfoVerify`
// light job before every release job (WP-121 step 5).
type BuildqAppRepoVerifier struct {
	Queue         *buildq.Queue
	DevinfoSource DevinfoMetadataSource
	Audit         *audit.Log
	Now           func() time.Time
}

// VerifyAppRepo submits, claims, executes, and finishes a `devinfo_verify` light job on Queue.
func (v *BuildqAppRepoVerifier) VerifyAppRepo(ctx context.Context, req AppRepoVerifyRequest) (AppRepoVerifyResult, error) {
	if v.Queue == nil {
		return AppRepoVerifyResult{}, wrapWireError(ErrInvalidArgument, "build queue is required for devinfo verify", nil)
	}
	if strings.TrimSpace(req.AppRepoDir) == "" {
		return AppRepoVerifyResult{}, wrapWireError(ErrInvalidArgument, "app_repo_dir is required for pre-release devinfo verify --app-repo", nil)
	}
	nowFn := v.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	initiator := strings.TrimSpace(req.InitiatorID)
	if initiator == "" {
		initiator = "system"
	}
	cmdStr := fmt.Sprintf("devinfo verify --app-repo %s --app %s", req.AppRepoDir, req.AppKey)
	if req.WindowsProvider != "" {
		cmdStr += " --windows-provider " + req.WindowsProvider
	}

	job, err := v.Queue.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindDevinfoVerify,
		ProjectID:   req.ProjectID,
		ThreadID:    req.ThreadID,
		InitiatorID: initiator,
		Priority:    buildq.PriorityMaintenance,
		Cmd:         cmdStr,
		SrcCommit:   req.DevinfoCommit,
		AppKey:      req.AppKey,
		Title:       fmt.Sprintf("devinfo verify --app-repo (%s)", req.AppKey),
		Signing: &buildq.SigningInfo{
			AppKey:        req.AppKey,
			DevinfoCommit: req.DevinfoCommit,
		},
	})
	if err != nil {
		return AppRepoVerifyResult{}, fmt.Errorf("release: submit devinfo_verify light job: %w", err)
	}

	claimed, err := v.claimJob(ctx, job.ID)
	if err != nil {
		return AppRepoVerifyResult{JobID: job.ID}, err
	}
	if claimed != nil {
		_ = v.Queue.ReportState(ctx, job.ID, buildq.StateRunning, "devinfo verify --app-repo")
	}

	report, execErr := v.runVerify(ctx, req, nowFn())
	ok := execErr == nil && report != nil && report.OK
	summary := formatAppRepoVerifySummary(report, execErr)

	logPayload, _ := json.Marshal(map[string]any{
		"job_id":   job.ID,
		"app_key":  req.AppKey,
		"ok":       ok,
		"summary":  summary,
		"findings": reportFindings(report),
	})
	if len(logPayload) > 0 {
		_ = v.Queue.AppendLog(ctx, buildq.LogChunk{
			JobID:  job.ID,
			Offset: 0,
			Data:   append(logPayload, '\n'),
		})
	}

	finishRep := buildq.FinishReport{
		State:   buildq.StateSucceeded,
		Summary: summary,
	}
	if !ok {
		finishRep.State = buildq.StateFailed
		finishRep.ExitCode = 1
		finishRep.EndReason = devinfo.ReasonDevinfoVerifyFailed
	}
	if _, ferr := v.Queue.Finish(ctx, job.ID, finishRep); ferr != nil {
		return AppRepoVerifyResult{JobID: job.ID, OK: ok, Report: report, Summary: summary}, ferr
	}

	if v.Audit != nil {
		codes := make([]string, 0, len(reportFindings(report)))
		for _, f := range reportFindings(report) {
			codes = append(codes, f.Code)
		}
		_, _ = v.Audit.Append(ctx, audit.Entry{
			Actor:  initiator,
			Action: devinfo.AuditActionVerify,
			Target: job.ID,
			Details: map[string]any{
				"job_id":        job.ID,
				"purpose":       "pre_release_app_repo",
				"app_key":       req.AppKey,
				"commit":        req.DevinfoCommit,
				"ok":            ok,
				"finding_codes": codes,
			},
			At: nowFn().UTC().UnixMilli(),
		})
	}

	return AppRepoVerifyResult{
		JobID:   job.ID,
		OK:      ok,
		Report:  report,
		Summary: summary,
	}, nil
}

func (v *BuildqAppRepoVerifier) claimJob(ctx context.Context, jobID string) (*buildq.ClaimedJob, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		cur, err := v.Queue.GetJob(ctx, jobID)
		if err != nil {
			return nil, err
		}
		if cur.State != buildq.StateQueued {
			return nil, nil
		}
		claimed, cerr := v.Queue.TryClaimHub(ctx, "release-devinfo-verify")
		if cerr != nil {
			return nil, cerr
		}
		if claimed != nil {
			if claimed.JobID == jobID {
				return claimed, nil
			}
			return nil, fmt.Errorf("release: claimed unexpected job %s while running pre-release verify %s", claimed.JobID, jobID)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (v *BuildqAppRepoVerifier) runVerify(ctx context.Context, req AppRepoVerifyRequest, now time.Time) (*devinfo.VerifyReport, error) {
	if strings.TrimSpace(req.DevinfoDir) != "" {
		return devinfo.Verify(ctx, devinfo.VerifyOptions{
			RepoDir:         req.DevinfoDir,
			AppRepoDir:      req.AppRepoDir,
			AppKey:          req.AppKey,
			WindowsProvider: req.WindowsProvider,
			Strict:          false,
			Now:             now,
		})
	}
	apps := map[string]*devinfo.AppRegistry{}
	if v.DevinfoSource != nil {
		loaded, err := v.DevinfoSource.ReadAppRegistries(ctx)
		if err != nil {
			return nil, err
		}
		apps = loaded
	}
	findings := devinfo.VerifyAppRepo(ctx, req.AppRepoDir, apps, req.AppKey)
	rep := &devinfo.VerifyReport{
		OK:       true,
		Findings: findings,
	}
	for _, f := range findings {
		switch f.Level {
		case devinfo.LevelError:
			rep.Summary.Errors++
			rep.OK = false
		case devinfo.LevelWarning:
			rep.Summary.Warnings++
		default:
			rep.Summary.Info++
		}
	}
	return rep, nil
}

func formatAppRepoVerifySummary(rep *devinfo.VerifyReport, err error) string {
	if err != nil {
		return fmt.Sprintf("devinfo verify --app-repo error: %v", err)
	}
	if rep == nil {
		return "devinfo verify --app-repo returned empty report"
	}
	if rep.OK {
		return fmt.Sprintf("devinfo verify --app-repo passed (%d warnings)", rep.Summary.Warnings)
	}
	return fmt.Sprintf("devinfo verify --app-repo failed (%d errors, %d warnings)", rep.Summary.Errors, rep.Summary.Warnings)
}

func reportFindings(rep *devinfo.VerifyReport) []devinfo.Finding {
	if rep == nil {
		return nil
	}
	return rep.Findings
}

// ---------- WP-121: SubmitReleaseJob & SignOffRelease ----------

// SubmitReleaseInput describes a release or upload job submission (WP-121 steps 1–5).
type SubmitReleaseInput struct {
	IdempotencyKey  string
	Kind            buildq.Kind // buildq.KindRelease or buildq.KindUpload
	ProjectID       string
	ThreadID        string
	TurnID          string
	InitiatorID     string
	RepositoryID    string
	AppRepoDir      string // local checkout path for `guild.yaml` & pre-release `devinfo verify --app-repo`
	Ref             string // protected branch or release tag (required; arbitrary feature branches refused!)
	SrcCommit       string
	AppKey          string
	Platform        string // "apple" | "ios" | "macos" | "tvos" | "android" | "google_play" | "windows"
	Channel         string // "testflight" | "app-store" | "developer-id" | "play-internal" | "apk" | "sideload"
	Version         string // marketing version, e.g. "1.2.0"
	BuildNumber     *int64
	Cmd             string
	CwdRel          string
	Title           string
	DevinfoCommit   string
	WindowsProvider string // optional override; otherwise read via settings.Get[string]
	TimeoutS        int32
}

// ThreadStatusCard represents the non-actionable status card emitted to the thread for a Held
// release/upload job (R6: desktop thread shows status ONLY, NEVER an approve button).
type ThreadStatusCard struct {
	RequestID        string `json:"request_id"`
	JobID            string `json:"job_id"`
	ThreadID         string `json:"thread_id"`
	State            string `json:"state"`              // "held" | "signed_off" | "declined" | "expired"
	StatusKey        string `json:"status_key"`         // "thread.signoff.status.held"
	HasApproveButton bool   `json:"has_approve_button"` // ALWAYS false on desktop thread (R6)
}

// SubmitReleaseResult returns the Held release/upload job, pre-release verify job ID, sign-off
// request metadata, thread status card, and planned Feishu outbox side-effect IDs.
type SubmitReleaseResult struct {
	Job                *buildq.Job
	VerifyJobID        string
	VerifyReport       *devinfo.VerifyReport
	SignOffRequest     *v1.SignOffRequest
	ThreadStatusCard   ThreadStatusCard
	FeishuOutboxIDs    []string
	ApprovalOutboxID   string
	ResolvedDevinfoSHA string
}

// SubmitReleaseJob enforces WP-121's release preconditions, runs a pre-release
// `devinfo verify --app-repo` light job, submits the `release`/`upload` job into state `Held`,
// records an `approval_ref`, emits the thread status card event (never an approve button), and
// plans actionable `"Sign off release"` Feishu cards via outbox for release managers.
func (s *Service) SubmitReleaseJob(ctx context.Context, in SubmitReleaseInput) (*SubmitReleaseResult, error) {
	if s.buildq == nil {
		return nil, wrapWireError(ErrInvalidArgument, "build queue is required", nil)
	}
	kind := buildq.NormalizeKind(in.Kind)
	if kind == "" {
		kind = buildq.KindRelease
	}
	if kind != buildq.KindRelease && kind != buildq.KindUpload {
		return nil, wrapWireError(ErrInvalidArgument, fmt.Sprintf("SubmitReleaseJob only accepts kind release or upload, got %q", in.Kind), nil)
	}
	appKey := strings.TrimSpace(in.AppKey)
	if appKey == "" && strings.TrimSpace(in.AppRepoDir) != "" {
		if cfg, err := LoadGuildYAML(in.AppRepoDir); err == nil {
			appKey = strings.TrimSpace(cfg.Devinfo.App)
		}
	}
	if appKey == "" {
		return nil, wrapWireError(ErrInvalidArgument, "app_key is required", nil)
	}

	// 1. Enforce protected branches or release tags ONLY (Master Plan 22.8 check 2, WP-121 step 1).
	refPol := DefaultRefPolicy()
	repoDir := strings.TrimSpace(in.AppRepoDir)
	if repoDir == "" && s.repoLookup != nil && strings.TrimSpace(in.RepositoryID) != "" {
		if dir, err := s.repoLookup.RepoDir(ctx, in.RepositoryID); err == nil {
			repoDir = strings.TrimSpace(dir)
		}
	}
	if repoDir != "" {
		if cfg, err := LoadGuildYAML(repoDir); err == nil {
			refPol = RefPolicyFromGuildYAML(cfg)
		}
	}
	if !refPol.IsAllowedRef(in.Ref) {
		return nil, wrapWireError(
			ErrSigningNotAllowed,
			fmt.Sprintf("ref %q is not a protected branch or release tag; release/upload jobs require a protected branch or release tag", in.Ref),
			nil,
		)
	}

	// 2. Verify at least one active release_manager exists on the hub (`no_release_manager`, R6).
	rmIDs, err := s.roles.ListActiveReleaseManagerIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("release: list release managers: %w", err)
	}
	if len(rmIDs) == 0 {
		return nil, wrapWireError(ErrNoReleaseManager, "cannot submit release job while no active release_manager grant exists", nil)
	}

	// 3. Enforce platform-specific V6 gates (Play toggle Q39/R23, developer_account R44, Windows R45).
	normPlat := normalizeReleasePlatform(in.Platform, in.Channel)
	channel := strings.ToLower(strings.TrimSpace(in.Channel))
	winProv := signer.NormalizeWindowsProvider(in.WindowsProvider)
	if winProv == "" {
		var werr error
		winProv, werr = s.currentWindowsProvider(ctx)
		if werr != nil {
			return nil, fmt.Errorf("release: read windows provider setting: %w", werr)
		}
	}

	needsSigning := true
	signingMethod := channel
	signingLabel := "signed"

	switch normPlat {
	case "apple":
		st, cerr := s.devAccounts.CheckDeveloperAccount(ctx, "apple", "")
		if cerr != nil {
			return nil, fmt.Errorf("release: check apple developer account: %w", cerr)
		}
		if !st.IsConfirmed() {
			return nil, wrapWireError(ErrDeveloperAccountUnconfirmed,
				fmt.Sprintf("Apple developer account is %q; confirm it in Admin › Developer info and signing first", st.Status), nil)
		}
		if signingMethod == "" {
			signingMethod = "app-store"
		}

	case "android":
		playOn, perr := s.isPlayInternalEnabled(ctx)
		if perr != nil {
			return nil, fmt.Errorf("release: read %s setting: %w", settings.KeyAndroidPlayInternal, perr)
		}
		isPlayChannel := isPlayUploadChannel(channel)
		if isPlayChannel {
			if !playOn {
				return nil, wrapWireError(ErrChannelDisabled,
					"Google Play internal testing is disabled (distribution.android.play_internal=false); publish signed APK to hub downloads instead", nil)
			}
			st, cerr := s.devAccounts.CheckDeveloperAccount(ctx, "google_play", "")
			if cerr != nil {
				return nil, fmt.Errorf("release: check google_play developer account: %w", cerr)
			}
			if !st.IsConfirmed() {
				return nil, wrapWireError(ErrDeveloperAccountUnconfirmed,
					fmt.Sprintf("Google Play developer account is %q; confirm it in Admin › Developer info and signing first", st.Status), nil)
			}
			signingMethod = "play-upload"
		} else {
			// Default V6 Q39/R23 path: signed APK published to hub download page; no Google Play account required.
			if channel == "" {
				channel = "apk"
			}
			signingMethod = "apk-upload-keystore"
		}

	case "windows":
		if winProv == signer.WindowsProviderExternal {
			return nil, wrapWireError(ErrProviderNotImplemented, signer.WindowsExternalNotImplMsg, nil)
		}
		signingMethod = winProv
		signingLabel = signer.WindowsProviderLabel(winProv)
		if winProv == signer.WindowsProviderNone {
			needsSigning = false
		}
	}

	// 4. Refuse if any required credential in credential_expiries for this platform is already expired.
	if err := s.checkNotExpiredCredentials(ctx, normPlat); err != nil {
		return nil, err
	}

	// 5. Resolve pinned devinfo commit.
	devinfoCommit := strings.TrimSpace(in.DevinfoCommit)
	if devinfoCommit == "" && s.devinfoSource != nil {
		if sha, serr := s.devinfoSource.PinnedCommit(ctx); serr == nil {
			devinfoCommit = strings.TrimSpace(sha)
		}
	}

	// 6. Mandatory pre-release `devinfo verify --app-repo` light job BEFORE every release job (WP-121 step 5).
	var (
		verifyJobID  string
		verifyReport *devinfo.VerifyReport
	)
	if kind == buildq.KindRelease || repoDir != "" {
		if repoDir == "" {
			return nil, wrapWireError(ErrDevinfoVerifyFailed, "app_repo_dir is required to run pre-release devinfo verify --app-repo", nil)
		}
		if s.appRepoVerifier == nil {
			return nil, wrapWireError(ErrDevinfoVerifyFailed, "pre-release devinfo app-repo verifier is not configured", nil)
		}
		vres, verr := s.appRepoVerifier.VerifyAppRepo(ctx, AppRepoVerifyRequest{
			AppKey:          appKey,
			AppRepoDir:      repoDir,
			DevinfoDir:      s.devinfoDir,
			DevinfoCommit:   devinfoCommit,
			WindowsProvider: winProv,
			InitiatorID:     in.InitiatorID,
			ProjectID:       in.ProjectID,
			ThreadID:        in.ThreadID,
		})
		if verr != nil {
			return nil, wrapWireError(ErrDevinfoVerifyFailed, fmt.Sprintf("pre-release devinfo verify --app-repo failed: %v", verr), verr)
		}
		verifyJobID = vres.JobID
		verifyReport = vres.Report
		if !vres.OK {
			return nil, wrapWireError(ErrDevinfoVerifyFailed, fmt.Sprintf("pre-release devinfo verify --app-repo failed (job %s): %s", vres.JobID, vres.Summary), nil)
		}
	}

	// 7. Submit the release / upload job into buildq with PreApproved=false -> enters state Held!
	cmdStr := strings.TrimSpace(in.Cmd)
	if cmdStr == "" {
		cmdStr = fmt.Sprintf("guild-release %s --app %s --platform %s --ref %s --channel %s", kind, appKey, normPlat, in.Ref, channel)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = fmt.Sprintf("%s %s (%s %s)", kind, appKey, normPlat, in.Ref)
	}
	submitPlatform := normPlat
	if normPlat == "android" && !isPlayUploadChannel(channel) {
		// Prevent buildq's generic google_play developer_account check from blocking APK-outside-Play builds (R23).
		submitPlatform = "apk"
	}

	job, err := s.buildq.Submit(ctx, buildq.SubmitSpec{
		IdempotencyKey: in.IdempotencyKey,
		Kind:           kind,
		ProjectID:      in.ProjectID,
		ThreadID:       in.ThreadID,
		TurnID:         in.TurnID,
		InitiatorID:    in.InitiatorID,
		RepositoryID:   in.RepositoryID,
		RepoPath:       repoDir,
		Branch:         in.Ref,
		SrcCommit:      in.SrcCommit,
		Cmd:            cmdStr,
		CwdRel:         in.CwdRel,
		Priority:       buildq.PriorityNormal,
		TimeoutS:       in.TimeoutS,
		Title:          title,
		NeedsSigning:   needsSigning,
		AppKey:         appKey,
		Platform:       submitPlatform,
		Channel:        channel,
		BuildNumber:    in.BuildNumber,
		PreApproved:    false, // R6: release/upload ALWAYS enters Held awaiting release_manager sign-off!
		Signing: &buildq.SigningInfo{
			AppKey:        appKey,
			Platform:      normPlat,
			Channel:       channel,
			Method:        signingMethod,
			DevinfoCommit: devinfoCommit,
			Label:         signingLabel,
		},
	})
	if err != nil {
		return nil, err
	}

	// 8. Persist approval_ref, thread status card event, and actionable Feishu sign-off outbox intents.
	now := s.now().UTC()
	nowMs := now.UnixMilli()
	deadline := now.Add(s.signOffTTL)
	deadlineMs := deadline.UnixMilli()
	reqID := "apr_" + ulid.Make().String()

	var buildNum int64
	if job.BuildNumber != nil {
		buildNum = *job.BuildNumber
	}
	version := strings.TrimSpace(in.Version)
	if version == "" {
		version = in.Ref
	}

	signOffPB := &v1.SignOffRequest{
		RequestId:       reqID,
		JobId:           job.ID,
		ThreadId:        in.ThreadID,
		AppKey:          appKey,
		Version:         version,
		BuildNumber:     buildNum,
		Kind:            string(kind),
		RequiredSigners: 1,
		State:           v1.SignOffState_SIGN_OFF_STATE_PENDING,
		ExpiresAt:       deadlineMs,
	}

	// Resolve release manager Feishu contacts outside the SQLite writer tx.
	rmContacts := make([]MemberContact, 0, len(rmIDs))
	rmOpenIDs := make([]string, 0, len(rmIDs))
	for _, rmID := range rmIDs {
		mc, merr := s.members.GetMember(ctx, rmID)
		if merr == nil {
			rmContacts = append(rmContacts, mc)
			if strings.TrimSpace(mc.FeishuOpenID) != "" {
				rmOpenIDs = append(rmOpenIDs, strings.TrimSpace(mc.FeishuOpenID))
			}
		}
	}
	initContact, _ := s.members.GetMember(ctx, in.InitiatorID)

	var (
		feishuOutboxIDs  []string
		approvalOutboxID string
	)

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `
			INSERT INTO approval_ref (id, feishu_instance, category, origin_id, state, deadline)
			VALUES (?, NULL, 'release_signoff', ?, 'pending', ?)`,
			reqID, job.ID, deadlineMs); err != nil {
			return fmt.Errorf("release: insert approval_ref: %w", err)
		}
		if _, err := w.ExecContext(ctx, `
			UPDATE build_job SET approval_ref_id = ? WHERE id = ?`,
			reqID, job.ID); err != nil {
			return fmt.Errorf("release: link build_job.approval_ref_id: %w", err)
		}

		// Emit non-actionable thread status event on thread:<id> (R6: desktop thread shows status card only).
		if strings.TrimSpace(in.ThreadID) != "" {
			if err := appendSignOffEventTx(ctx, w, "thread:"+in.ThreadID, EventSignOffRequested, signOffPB, in.IdempotencyKey); err != nil {
				return err
			}
		}

		// Plan actionable Feishu sign-off card(s) through outbox.Engine (NEVER direct Feishu send!).
		if s.outbox != nil {
			cardData := feishu.ReleaseSignOffCardData{
				RequestID:       reqID,
				ThreadID:        in.ThreadID,
				AppKey:          appKey,
				Version:         version,
				BuildNumber:     buildNum,
				Kind:            string(kind),
				State:           "held",
				RequiredSigners: 1,
				Deadline:        deadline,
			}
			if s.feishuGroupID != "" {
				card := feishu.RenderReleaseSignOffCard(s.defaultLocale, s.feishuLinks, cardData)
				se, perr := s.planFeishuCardTx(ctx, w, "build_job", job.ID, in.ThreadID, in.InitiatorID,
					"chat_id", s.feishuGroupID, true, card, "release_signoff:"+reqID+":group")
				if perr != nil {
					return perr
				}
				feishuOutboxIDs = append(feishuOutboxIDs, se.ID)
			} else {
				for _, mc := range rmContacts {
					if strings.TrimSpace(mc.FeishuOpenID) == "" {
						continue
					}
					loc := mc.Language
					if loc == "" {
						loc = s.defaultLocale
					}
					card := feishu.RenderReleaseSignOffCard(loc, s.feishuLinks, cardData)
					se, perr := s.planFeishuCardTx(ctx, w, "build_job", job.ID, in.ThreadID, in.InitiatorID,
						"open_id", mc.FeishuOpenID, true, card, "release_signoff:"+reqID+":rm:"+mc.MemberID)
					if perr != nil {
						return perr
					}
					feishuOutboxIDs = append(feishuOutboxIDs, se.ID)
				}
			}

			if s.enableFeishuApr && len(rmOpenIDs) > 0 {
				aprPayload, merr := json.Marshal(feishu.OutboxApprovalPayload{
					ApprovalID:      reqID,
					Kind:            feishu.ApprovalKindRelease,
					Category:        string(kind),
					ThreadID:        in.ThreadID,
					JobID:           job.ID,
					Deadline:        deadlineMs,
					RequesterOpenID: initContact.FeishuOpenID,
					RequesterName:   initContact.Name,
					ApproverOpenIDs: rmOpenIDs,
					Title:           fmt.Sprintf("Sign off release: %s %s (%s)", appKey, version, normPlat),
					Summary:         fmt.Sprintf("kind=%s app=%s platform=%s ref=%s channel=%s", kind, appKey, normPlat, in.Ref, channel),
					CardLocale:      s.defaultLocale,
				})
				if merr != nil {
					return fmt.Errorf("release: marshal feishu approval payload: %w", merr)
				}
				se, perr := s.outbox.Plan(ctx, w, outbox.PlanRequest{
					OriginKind:  "build_job",
					OriginID:    job.ID,
					ThreadID:    in.ThreadID,
					InitiatorID: in.InitiatorID,
					Kind:        outbox.KindFeishuApprovalRequest,
					Target:      "release_approval:" + reqID,
					IdemKey:     "release_approval:" + reqID,
					Payload:     aprPayload,
				})
				if perr != nil {
					return fmt.Errorf("release: plan feishu release approval: %w", perr)
				}
				approvalOutboxID = se.ID
			}
		}

		if s.audit != nil {
			if _, err := s.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  nonEmpty(in.InitiatorID, "system"),
				Action: AuditActionReleaseSubmitted,
				Target: job.ID,
				Details: map[string]any{
					"job_id":         job.ID,
					"request_id":     reqID,
					"kind":           string(kind),
					"app_key":        appKey,
					"platform":       normPlat,
					"channel":        channel,
					"ref":            in.Ref,
					"version":        version,
					"verify_job_id":  verifyJobID,
					"devinfo_commit": devinfoCommit,
					"initial_state":  string(job.State),
					"windows_label":  signingLabel,
				},
				At: nowMs,
			}); err != nil {
				return fmt.Errorf("release: audit release.submitted: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &SubmitReleaseResult{
		Job:            job,
		VerifyJobID:    verifyJobID,
		VerifyReport:   verifyReport,
		SignOffRequest: signOffPB,
		ThreadStatusCard: ThreadStatusCard{
			RequestID:        reqID,
			JobID:            job.ID,
			ThreadID:         in.ThreadID,
			State:            "held",
			StatusKey:        "thread.signoff.status.held",
			HasApproveButton: false, // R6: NEVER an approve button in desktop thread!
		},
		FeishuOutboxIDs:    feishuOutboxIDs,
		ApprovalOutboxID:   approvalOutboxID,
		ResolvedDevinfoSHA: devinfoCommit,
	}, nil
}

// SignOffReleaseInput describes an explicit release manager sign-off or decline action (R6).
type SignOffReleaseInput struct {
	RequestID       string // approval_ref.id (`apr_...`) or build_job.id (`job_...`)
	ActorID         string
	Decision        v1.SignOffDecision // SIGN_OFF_DECISION_SIGN_OFF or SIGN_OFF_DECISION_DECLINE
	Surface         string             // "feishu" | "mobile" | "h5" (desktop_thread refused per R6)
	Note            string
	IdempotencyKey  string
	RedLineApproved bool
}

// SignOffReleaseResult returns the updated SignOffRequest and build job state after sign-off.
type SignOffReleaseResult struct {
	Request *v1.SignOffRequest
	Job     *buildq.Job
}

// SignOffRelease validates R6 release-manager authorization through `policy.Engine`, enforces
// surface rules (no inline desktop-thread approve button), and releases (or cancels) the `Held`
// build job cleanly.
func (s *Service) SignOffRelease(ctx context.Context, in SignOffReleaseInput) (*SignOffReleaseResult, error) {
	reqKey := strings.TrimSpace(in.RequestID)
	actorID := strings.TrimSpace(in.ActorID)
	if reqKey == "" || actorID == "" {
		return nil, wrapWireError(ErrInvalidArgument, "request_id and actor_id are required", nil)
	}
	if strings.EqualFold(strings.TrimSpace(in.Surface), SurfaceDesktopThread) {
		return nil, wrapWireError(ErrSignOffRequired,
			"desktop thread shows release status only; sign off release from the Feishu card or actionable mobile/H5 card", nil)
	}
	dec := in.Decision
	if dec == v1.SignOffDecision_SIGN_OFF_DECISION_UNSPECIFIED {
		dec = v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF
	}
	if dec != v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF && dec != v1.SignOffDecision_SIGN_OFF_DECISION_DECLINE {
		return nil, wrapWireError(ErrInvalidArgument, fmt.Sprintf("unsupported sign-off decision %v", dec), nil)
	}

	row, found, err := s.lookupSignOffRecord(ctx, reqKey)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, wrapWireError(ErrNotFound, fmt.Sprintf("release sign-off request %q not found", reqKey), nil)
	}

	// R6 Authorization strictly through policy.Engine: a lead (or admin) WITHOUT `release_manager`
	// MUST be refused with `permission_denied/release_manager_required`!
	polDec := s.roles.Evaluate(ctx, policy.Request{
		ActorIDs: []string{actorID},
		Action:   "release.sign_off",
		Target: policy.Target{
			Kind:            "release",
			ID:              row.requestID,
			ProjectID:       row.projectID,
			RedLineApproved: in.RedLineApproved,
		},
	})
	if !polDec.Allowed {
		s.auditSignOffRefused(ctx, actorID, row.requestID, row.jobID, polDec.Reason, polDec.Message)
		return nil, mapPolicyDecisionError(polDec)
	}

	now := s.now().UTC()
	nowMs := now.UnixMilli()
	if strings.ToLower(row.state) != "pending" {
		return nil, wrapWireError(ErrInvalidArgument, fmt.Sprintf("sign-off request %s is already %s", row.requestID, row.state), nil)
	}
	if row.deadline > 0 && nowMs > row.deadline {
		_ = s.store.Tx(ctx, func(w *store.Writer) error {
			_, uerr := w.ExecContext(ctx, `UPDATE approval_ref SET state = 'expired' WHERE id = ?`, row.requestID)
			return uerr
		})
		return nil, wrapWireError(ErrInvalidArgument, "release sign-off request has expired (24 h TTL)", nil)
	}

	var updatedJob *buildq.Job
	if dec == v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF {
		updatedJob, err = s.buildq.SignOffRelease(ctx, row.jobID, actorID, string(identity.RoleReleaseManager), in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
	} else {
		reason := strings.TrimSpace(in.Note)
		if reason == "" {
			reason = "release sign-off declined"
		}
		updatedJob, err = s.buildq.Cancel(ctx, row.jobID, actorID, reason, in.IdempotencyKey)
		if err != nil {
			return nil, err
		}
	}

	actorContact, _ := s.members.GetMember(ctx, actorID)
	finalDBState := "signed_off"
	finalPBState := v1.SignOffState_SIGN_OFF_STATE_SIGNED_OFF
	auditAction := AuditActionReleaseSignOff
	if dec == v1.SignOffDecision_SIGN_OFF_DECISION_DECLINE {
		finalDBState = "declined"
		finalPBState = v1.SignOffState_SIGN_OFF_STATE_DECLINED
		auditAction = AuditActionReleaseSignOffDeclined
	}

	signOffPB := &v1.SignOffRequest{
		RequestId:       row.requestID,
		JobId:           row.jobID,
		ThreadId:        row.threadID,
		AppKey:          row.appKey,
		Version:         row.version,
		BuildNumber:     row.buildNumber,
		Kind:            row.kind,
		RequiredSigners: 1,
		State:           finalPBState,
		ExpiresAt:       row.deadline,
	}
	if dec == v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF {
		signOffPB.Signers = []*v1.MemberRef{{
			MemberId: actorID,
			Name:     actorContact.Name,
		}}
	}

	err = s.store.Tx(ctx, func(w *store.Writer) error {
		if _, err := w.ExecContext(ctx, `UPDATE approval_ref SET state = ? WHERE id = ?`, finalDBState, row.requestID); err != nil {
			return fmt.Errorf("release: update approval_ref %s: %w", row.requestID, err)
		}
		if row.threadID != "" {
			if err := appendSignOffEventTx(ctx, w, "thread:"+row.threadID, EventSignOffResolved, signOffPB, in.IdempotencyKey); err != nil {
				return err
			}
		}
		if s.outbox != nil && s.feishuGroupID != "" {
			card := feishu.RenderReleaseSignOffCard(s.defaultLocale, s.feishuLinks, feishu.ReleaseSignOffCardData{
				RequestID:       row.requestID,
				ThreadID:        row.threadID,
				AppKey:          row.appKey,
				Version:         row.version,
				BuildNumber:     row.buildNumber,
				Kind:            row.kind,
				State:           finalDBState,
				RequiredSigners: 1,
				Signers:         []string{nonEmpty(actorContact.Name, actorID)},
				DecidedBy:       nonEmpty(actorContact.Name, actorID),
				DecidedAt:       now,
				Deadline:        time.UnixMilli(row.deadline).UTC(),
			})
			_, _ = s.planFeishuCardTx(ctx, w, "build_job", row.jobID, row.threadID, actorID,
				"chat_id", s.feishuGroupID, true, card, "release_signoff_resolved:"+row.requestID+":"+finalDBState)
		}
		if s.audit != nil {
			if _, err := s.audit.AppendTx(ctx, w, audit.Entry{
				Actor:  actorID,
				Action: auditAction,
				Target: row.jobID,
				Details: map[string]any{
					"request_id": row.requestID,
					"job_id":     row.jobID,
					"decision":   finalDBState,
					"surface":    nonEmpty(in.Surface, "rpc"),
					"note":       strings.TrimSpace(in.Note),
					"job_state":  string(updatedJob.State),
				},
				At: nowMs,
			}); err != nil {
				return fmt.Errorf("release: audit %s: %w", auditAction, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &SignOffReleaseResult{
		Request: signOffPB,
		Job:     updatedJob,
	}, nil
}

// ---------- relay.SignOffProcessor & feishu.ApprovalHandler Implementations ----------

// LookupSignOffThread implements relay.SignOffProcessor.
func (s *Service) LookupSignOffThread(ctx context.Context, requestID string) (threadID, projectID, jobID string, found bool, err error) {
	row, ok, err := s.lookupSignOffRecord(ctx, requestID)
	if err != nil || !ok {
		return "", "", "", ok, err
	}
	return row.threadID, row.projectID, row.jobID, true, nil
}

// ProcessSignOff implements relay.SignOffProcessor.
func (s *Service) ProcessSignOff(ctx context.Context, actor policy.Actor, req *v1.SignOffReleaseRequest) (*v1.SignOffRequest, error) {
	res, err := s.SignOffRelease(ctx, SignOffReleaseInput{
		RequestID:      req.GetRequestId(),
		ActorID:        actor.MemberID,
		Decision:       req.GetDecision(),
		Note:           req.GetNote(),
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, err
	}
	return res.Request, nil
}

// OnApprovalResolved implements feishu.ApprovalHandler so Feishu release approvals automatically
// enforce R6 `release_manager` policy and release or cancel the `Held` build job.
func (s *Service) OnApprovalResolved(ctx context.Context, res feishu.ApprovalResolution) error {
	if res.Kind != feishu.ApprovalKindRelease {
		return nil
	}
	reqID := strings.TrimSpace(res.ApprovalID)
	if reqID == "" {
		reqID = strings.TrimSpace(res.JobID)
	}
	dec := v1.SignOffDecision_SIGN_OFF_DECISION_DECLINE
	if res.Decision == feishu.ApprovalDecisionApproved {
		dec = v1.SignOffDecision_SIGN_OFF_DECISION_SIGN_OFF
	}
	_, err := s.SignOffRelease(ctx, SignOffReleaseInput{
		RequestID:      reqID,
		ActorID:        res.ApproverMemberID,
		Decision:       dec,
		Surface:        SurfaceFeishu,
		Note:           res.Note,
		IdempotencyKey: "feishu_apr:" + res.InstanceCode,
	})
	return err
}

// ---------- Internal Helpers ----------

type signOffRecord struct {
	requestID   string
	jobID       string
	threadID    string
	projectID   string
	kind        string
	appKey      string
	version     string
	buildNumber int64
	state       string
	deadline    int64
}

func (s *Service) lookupSignOffRecord(ctx context.Context, idOrJobID string) (signOffRecord, bool, error) {
	var (
		rec   signOffRecord
		found bool
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			jobID, threadID, projectID, kind, signingJSON, stS sql.NullString
			buildNum, deadline                                 sql.NullInt64
		)
		qerr := r.QueryRowContext(ctx, `
			SELECT a.id, COALESCE(j.id, a.origin_id), COALESCE(j.thread_id, ''),
			       COALESCE(j.project_id, ''), COALESCE(j.kind, a.category, 'release'),
			       COALESCE(j.build_number, 0), COALESCE(j.signing, '{}'),
			       COALESCE(a.state, 'pending'), COALESCE(a.deadline, 0)
			FROM approval_ref a
			LEFT JOIN build_job j ON j.approval_ref_id = a.id OR j.id = a.origin_id
			WHERE a.id = ? OR a.origin_id = ? OR j.id = ?
			ORDER BY a.deadline DESC
			LIMIT 1`, idOrJobID, idOrJobID, idOrJobID).Scan(
			&rec.requestID, &jobID, &threadID, &projectID, &kind, &buildNum, &signingJSON, &stS, &deadline,
		)
		if errors.Is(qerr, sql.ErrNoRows) {
			return nil
		}
		if qerr != nil {
			return fmt.Errorf("release: lookup sign-off %s: %w", idOrJobID, qerr)
		}
		found = true
		rec.jobID = jobID.String
		rec.threadID = threadID.String
		rec.projectID = projectID.String
		rec.kind = kind.String
		rec.buildNumber = buildNum.Int64
		rec.state = stS.String
		rec.deadline = deadline.Int64
		var sigMeta struct {
			AppKey  string `json:"app_key"`
			Version string `json:"version"`
		}
		_ = json.Unmarshal([]byte(signingJSON.String), &sigMeta)
		rec.appKey = sigMeta.AppKey
		rec.version = sigMeta.Version
		return nil
	})
	return rec, found, err
}

func (s *Service) checkNotExpiredCredentials(ctx context.Context, platform string) error {
	if s.store == nil {
		return nil
	}
	nowMs := s.now().UTC().UnixMilli()
	var expiredID string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, kind, path, expires_at
			FROM credential_expiries
			WHERE expires_at IS NOT NULL AND expires_at <= ?`, nowMs)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				id, kind, path string
				expAt          int64
			)
			if err := rows.Scan(&id, &kind, &path, &expAt); err != nil {
				return err
			}
			if platformMatchesCredential(platform, kind, path) {
				expiredID = id
				return nil
			}
		}
		return rows.Err()
	})
	if err != nil {
		return fmt.Errorf("release: check credential_expiries: %w", err)
	}
	if expiredID != "" {
		return wrapWireError(ErrCredentialExpired, fmt.Sprintf("required credential %q has expired; renew via signing maintenance first", expiredID), nil)
	}
	return nil
}

func (s *Service) auditSignOffRefused(ctx context.Context, actorID, reqID, jobID, reason, msg string) {
	if s.audit == nil {
		return
	}
	_, _ = s.audit.Append(ctx, audit.Entry{
		Actor:  actorID,
		Action: AuditActionReleaseSignOffRefused,
		Target: nonEmpty(jobID, reqID),
		Details: map[string]any{
			"request_id": reqID,
			"job_id":     jobID,
			"reason":     reason,
			"message":    msg,
		},
		At: s.now().UTC().UnixMilli(),
	})
}

// planFeishuCardTx plans a Feishu interactive card message durably through outbox.Engine.
// It strictly uses outbox.KindFeishuMessagePost with feishu.OutboxMessagePayload (never calling
// any direct Feishu send helper bypassing outbox or alerts.Raise).
func (s *Service) planFeishuCardTx(
	ctx context.Context,
	w *store.Writer,
	originKind, originID, threadID, initiatorID, receiveIDType, receiveID string,
	notice bool,
	card feishu.Card,
	idemKey string,
) (outbox.SideEffect, error) {
	if s.outbox == nil {
		return outbox.SideEffect{}, nil
	}
	targetPrefix := "chat:"
	if receiveIDType == "open_id" || receiveIDType == "union_id" || receiveIDType == "user_id" {
		targetPrefix = "user:"
	}
	payload, err := json.Marshal(feishu.OutboxMessagePayload{
		ReceiveIDType: receiveIDType,
		ReceiveID:     receiveID,
		MsgType:       "interactive",
		Card:          &card,
	})
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("release: marshal feishu outbox card payload: %w", err)
	}
	se, err := s.outbox.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:  originKind,
		OriginID:    originID,
		ThreadID:    threadID,
		InitiatorID: nonEmpty(initiatorID, "system"),
		Kind:        outbox.KindFeishuMessagePost,
		Target:      targetPrefix + receiveID,
		IdemKey:     idemKey,
		Payload:     payload,
		Notice:      notice,
	})
	if errors.Is(err, outbox.ErrDuplicateIdemKey) {
		return se, nil
	}
	return se, err
}

func appendSignOffEventTx(ctx context.Context, w *store.Writer, topic, eventType string, req *v1.SignOffRequest, idemKey string) error {
	ev := &v1.Event{
		Type:           eventType,
		IdempotencyKey: idemKey,
	}
	switch eventType {
	case EventSignOffRequested:
		ev.Payload = &v1.Event_ReleaseSignoffRequested{
			ReleaseSignoffRequested: &v1.SignOffPayload{Request: req},
		}
	case EventSignOffResolved:
		ev.Payload = &v1.Event_ReleaseSignoffUpdated{
			ReleaseSignoffUpdated: &v1.SignOffPayload{Request: req},
		}
	default:
		return nil
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return fmt.Errorf("release: marshal %s event: %w", eventType, err)
	}
	_, err = w.AppendEvent(ctx, topic, eventType, raw)
	return err
}

func mapPolicyDecisionError(dec policy.Decision) error {
	switch dec.Reason {
	case policy.ReasonReleaseManagerRequired:
		return wrapWireError(ErrReleaseManagerRequired, dec.Message, nil)
	case policy.ReasonRedLine:
		return wrapWireError(ErrRedLine, dec.Message, nil)
	case policy.ReasonSelfConfirm:
		return wrapWireError(ErrSelfConfirm, dec.Message, nil)
	case policy.ReasonDesktopRequired:
		return wrapWireError(ErrDesktopRequired, dec.Message, nil)
	default:
		return wrapWireError(ErrPermissionDenied, dec.Message, nil)
	}
}

func normalizeReleasePlatform(platform, channel string) string {
	p := strings.ToLower(strings.TrimSpace(platform))
	switch p {
	case "apple", "ios", "macos", "tvos", "watchos", "visionos":
		return "apple"
	case "android", "google_play", "play", "apk":
		return "android"
	case "windows", "win", "msix":
		return "windows"
	}
	ch := strings.ToLower(strings.TrimSpace(channel))
	switch ch {
	case "testflight", "app-store", "appstore", "developer-id":
		return "apple"
	case "play-internal", "play-production", "play", "apk":
		return "android"
	case "sideload", "msix", "ms-store":
		return "windows"
	default:
		return p
	}
}

func isPlayUploadChannel(channel string) bool {
	switch strings.ToLower(strings.TrimSpace(channel)) {
	case "play-internal", "play-production", "play", "google-play", "google_play":
		return true
	default:
		return false
	}
}

func platformMatchesCredential(platform, kind, path string) bool {
	k := strings.ToLower(kind)
	p := strings.ToLower(path)
	switch platform {
	case "apple":
		return strings.Contains(k, "apple") || strings.Contains(k, "provisioning") || strings.Contains(k, "asc") || strings.HasPrefix(p, "apple/")
	case "android":
		return strings.Contains(k, "android") || strings.Contains(k, "play") || strings.HasPrefix(p, "android/")
	case "windows":
		return strings.Contains(k, "windows") || strings.HasPrefix(p, "windows/")
	default:
		return false
	}
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
