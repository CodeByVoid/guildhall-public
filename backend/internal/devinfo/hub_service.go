//go:build cgo

package devinfo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// VersionConflictError is returned by UseLatestDevinfo when ExpectedCommit does not match remote HEAD.
type VersionConflictError struct {
	ExpectedCommit string
	ActualCommit   string
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("devinfo: expected commit %s does not match latest remote commit %s",
		shortSHA(e.ExpectedCommit), shortSHA(e.ActualCommit))
}

func (e *VersionConflictError) Unwrap() error { return ErrVersionConflict }

// VerifyFailedError is returned when a devinfo_verify light job fails (e.g. during UseLatestDevinfo).
type VerifyFailedError struct {
	JobID   string
	Commit  string
	Summary string
	Report  *VerifyReport
	Err     error
}

func (e *VerifyFailedError) Error() string {
	if e.Summary != "" {
		return fmt.Sprintf("devinfo verify failed (job %s, commit %s): %s", e.JobID, shortSHA(e.Commit), e.Summary)
	}
	if e.Err != nil {
		return fmt.Sprintf("devinfo verify failed (job %s, commit %s): %v", e.JobID, shortSHA(e.Commit), e.Err)
	}
	return fmt.Sprintf("devinfo verify failed (job %s, commit %s)", e.JobID, shortSHA(e.Commit))
}

func (e *VerifyFailedError) Unwrap() error {
	if e.Err != nil {
		return errors.Join(ErrVerifyFailed, e.Err)
	}
	return ErrVerifyFailed
}

// PolicyDeniedError carries the canonical reason and message from policy.Engine.
type PolicyDeniedError struct {
	Reason  string
	Message string
}

func (e *PolicyDeniedError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("devinfo: permission denied (%s)", e.Reason)
}

func (e *PolicyDeniedError) Unwrap() error { return ErrPermissionDenied }

// UseLatestInput describes a call to HubService.UseLatestDevinfo.
type UseLatestInput struct {
	TeamID         string // optional; defaults to DefaultTeamID ("default")
	ActorID        string // required authenticated member ID
	ExpectedCommit string // optional optimistic-concurrency check (aborted/version_conflict on mismatch)
	IdempotencyKey string
}

// UseLatestResult is returned when UseLatestDevinfo passes verification and advances the pin.
type UseLatestResult struct {
	VerifyJobID    string
	Pin            PinRecord
	PreviousCommit string
	Report         *VerifyReport
}

// VerifyRunOutcome summarizes a scheduled nightly or weekly deep verification run.
type VerifyRunOutcome struct {
	TeamID        string
	VerifyJobID   string
	CommitSHA     string
	Deep          bool
	Report        *VerifyReport
	Summary       string
	StatusPosted  bool
	AlertRaised   bool
	AlertResolved bool
}

// HubServiceConfig configures HubService for WP-119 devinfo pin, verify status, PR poller,
// and outbox proposal plumbing.
type HubServiceConfig struct {
	Store           *store.Store
	BuildQueue      *buildq.Queue
	Mirror          *MirrorWorkspace
	HubRoot         string // used to construct default MirrorWorkspace if Mirror == nil
	BareMirrorPath  string // optional explicit bare mirror path
	Remote          DevinfoRemoteProvider
	WindowsProvider WindowsProviderReader
	Secrets         SecretReader
	Tokens          TokenBroker
	GitHub          DevinfoGitHubClient
	Policy          PolicyChecker
	Audit           TxAuditSink
	AuditLog        *audit.Log
	Alerts          AlertRaiser
	Members         MemberLookup
	VerifyRunner    VerifyJobRunner
	DeepVerifier    DeepVerifier
	Cleaner         ScratchCleaner
	PollInterval    time.Duration
	StrictVerify    *bool // nil defaults to true (Dev Plan §21.6 `--strict`)
	ExternalRunner  bool
	Now             func() time.Time
	Logger          *slog.Logger
}

// HubService owns the hub-side devinfo plumbing built by WP-119:
//   - SQLite `devinfo_pins` repository & `SigningService.UseLatestDevinfo`
//   - Scheduled nightly (04:15) and weekly deep (Monday 06:00) verify entry points
//   - 60 s open PR poller publishing required `devinfo-verify` status checks (`statuses: write` only)
//   - Outbox `devinfo.pr_open` executor & read-only checker
//   - Pinned registry reader for MCP & SigningService overview
type HubService struct {
	store        *store.Store
	pins         *PinRepository
	mirror       *MirrorWorkspace
	remote       DevinfoRemoteProvider
	winProv      WindowsProviderReader
	secrets      SecretReader
	tokens       TokenBroker
	github       DevinfoGitHubClient
	policy       PolicyChecker
	audit        TxAuditSink
	alerts       AlertRaiser
	members      MemberLookup
	verifyRunner VerifyJobRunner
	pollInterval time.Duration
	strictVerify bool
	now          func() time.Time
	logger       *slog.Logger

	pollerOnce sync.Once
	poller     *PRPoller
	prOpenOnce sync.Once
	prOpenExec *PROpenExecutor

	statusMu     sync.RWMutex
	verifyStatus map[string]VerifyStatus // teamID -> latest VerifyStatus
}

// NewHubService constructs a fully wired HubService.
func NewHubService(cfg HubServiceConfig) (*HubService, error) {
	if cfg.Store == nil {
		return nil, errors.New("devinfo: store is required for HubService")
	}
	pins, err := NewPinRepository(cfg.Store)
	if err != nil {
		return nil, err
	}

	mirror := cfg.Mirror
	if mirror == nil {
		barePath := strings.TrimSpace(cfg.BareMirrorPath)
		if barePath == "" && strings.TrimSpace(cfg.HubRoot) != "" {
			barePath = DefaultMirrorPath(cfg.HubRoot)
		}
		if barePath == "" {
			return nil, errors.New("devinfo: Mirror, BareMirrorPath, or HubRoot is required")
		}
		runDir := ""
		if strings.TrimSpace(cfg.HubRoot) != "" {
			runDir = cfg.HubRoot + "/run/devinfo"
		}
		mirror, err = NewMirrorWorkspace(MirrorWorkspaceConfig{
			BarePath: barePath,
			RunDir:   runDir,
			Cleaner:  cfg.Cleaner,
		})
		if err != nil {
			return nil, err
		}
	}

	auditSink := cfg.Audit
	if auditSink == nil && cfg.AuditLog != nil {
		auditSink = NewAuditLogAdapter(cfg.AuditLog)
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	members := cfg.Members
	if members == nil {
		members = pins
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPRPollInterval
	}
	strict := true
	if cfg.StrictVerify != nil {
		strict = *cfg.StrictVerify
	}

	vr := cfg.VerifyRunner
	if vr == nil {
		vr, err = NewVerifyRunner(VerifyRunnerConfig{
			Store:          cfg.Store,
			BuildQueue:     cfg.BuildQueue,
			Mirror:         mirror,
			Audit:          auditSink,
			DeepVerifier:   cfg.DeepVerifier,
			Now:            nowFn,
			Logger:         logger,
			ExternalRunner: cfg.ExternalRunner,
		})
		if err != nil {
			return nil, err
		}
	}

	return &HubService{
		store:        cfg.Store,
		pins:         pins,
		mirror:       mirror,
		remote:       cfg.Remote,
		winProv:      cfg.WindowsProvider,
		secrets:      cfg.Secrets,
		tokens:       cfg.Tokens,
		github:       cfg.GitHub,
		policy:       cfg.Policy,
		audit:        auditSink,
		alerts:       cfg.Alerts,
		members:      members,
		verifyRunner: vr,
		pollInterval: pollInterval,
		strictVerify: strict,
		now:          nowFn,
		logger:       logger,
		verifyStatus: make(map[string]VerifyStatus),
	}, nil
}

// Pins returns the underlying SQLite PinRepository.
func (s *HubService) Pins() *PinRepository { return s.pins }

// Mirror returns the managed bare MirrorWorkspace.
func (s *HubService) Mirror() *MirrorWorkspace { return s.mirror }

// PRPoller returns the hub's 60 s open PR poller sharing HubService's dependencies.
func (s *HubService) PRPoller() *PRPoller {
	s.pollerOnce.Do(func() {
		s.poller = NewPRPoller(PRPollerConfig{
			Hub:          s,
			PollInterval: s.pollInterval,
			Now:          s.now,
			Logger:       s.logger,
		})
	})
	return s.poller
}

// PROpenExecutor returns the outbox Executor & Checker for `devinfo.pr_open`.
func (s *HubService) PROpenExecutor() *PROpenExecutor {
	s.prOpenOnce.Do(func() {
		s.prOpenExec = NewPROpenExecutor(PROpenExecutorConfig{
			Hub:    s,
			Now:    s.now,
			Logger: s.logger,
		})
	})
	return s.prOpenExec
}

// RegisterOutboxHandlers binds the `devinfo.pr_open` Executor and read-only Checker onto reg.
func (s *HubService) RegisterOutboxHandlers(reg *outbox.Registry) error {
	if reg == nil {
		return errors.New("devinfo: outbox registry is required")
	}
	exec := s.PROpenExecutor()
	if err := reg.RegisterExecutor(outbox.KindDevinfoPROpen, exec); err != nil {
		return fmt.Errorf("devinfo: register %s executor: %w", outbox.KindDevinfoPROpen, err)
	}
	if err := reg.RegisterChecker(outbox.KindDevinfoPROpen, exec); err != nil {
		return fmt.Errorf("devinfo: register %s checker: %w", outbox.KindDevinfoPROpen, err)
	}
	return nil
}

// RegisterScheduledHandlers registers C20 scheduler handlers for:
//   - `devinfo_verify` (nightly 04:15 fixed clock, R11/R12)
//   - `devinfo_deep_verify` (weekly Monday 06:00 fixed clock, R11/R12)
//   - `devinfo_pr_poll` (60 s open PR poller, WP-119)
func (s *HubService) RegisterScheduledHandlers(reg SchedulerRegistrar) error {
	if reg == nil {
		return errors.New("devinfo: scheduler registrar is required")
	}
	if err := reg.RegisterHandler(scheduler.JobDevinfoVerify, func(ctx context.Context, _ scheduler.RunContext) error {
		out, err := s.RunNightlyVerify(ctx, DefaultTeamID)
		if err != nil {
			return err
		}
		if out.Report != nil && !out.Report.OK {
			return fmt.Errorf("%w: %s", ErrVerifyFailed, out.Summary)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("devinfo: register %s handler: %w", scheduler.JobDevinfoVerify, err)
	}
	if err := reg.RegisterHandler(scheduler.JobDevinfoDeepVerify, func(ctx context.Context, _ scheduler.RunContext) error {
		out, err := s.RunWeeklyDeepVerify(ctx, DefaultTeamID)
		if err != nil {
			return err
		}
		if out.Report != nil && !out.Report.OK {
			return fmt.Errorf("%w: %s", ErrVerifyFailed, out.Summary)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("devinfo: register %s handler: %w", scheduler.JobDevinfoDeepVerify, err)
	}
	if err := reg.RegisterHandler(scheduler.JobDevinfoPRPoll, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.PRPoller().PollOnce(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("devinfo: register %s handler: %w", scheduler.JobDevinfoPRPoll, err)
	}
	return nil
}

// AuthorizeAction evaluates action against policy.Engine (when configured).
func (s *HubService) AuthorizeAction(ctx context.Context, actorID, action string) error {
	actorID = strings.TrimSpace(actorID)
	if actorID == "" {
		return ErrUnauthenticated
	}
	if s.policy == nil {
		return nil
	}
	dec := s.policy.Evaluate(ctx, policy.Request{
		ActorIDs: []string{actorID},
		Action:   action,
		Target: policy.Target{
			Kind:  "devinfo",
			Scope: "all",
		},
	})
	if dec.Effect != policy.EffectAllow {
		reason := dec.Reason
		if reason == "" {
			reason = ReasonRoleDenied
		}
		return &PolicyDeniedError{Reason: reason, Message: dec.Message}
	}
	return nil
}

// GetRemote returns the configured V6 devinfo remote for teamID without secrets.
func (s *HubService) GetRemote(ctx context.Context, teamID string) (RemoteConfig, error) {
	if s.remote == nil {
		return RemoteConfig{}, ErrRemoteNotConfigured
	}
	cfg, err := s.remote.GetDevinfoRemote(ctx, normalizeTeamID(teamID))
	if err != nil {
		return RemoteConfig{}, err
	}
	if err := cfg.Validate(); err != nil {
		return RemoteConfig{}, err
	}
	return cfg, nil
}

// UseLatestDevinfo implements SigningService.UseLatestDevinfo (Master Plan Part 22.10, C17, WP-119):
//  1. Enforces policy (`devinfo.use_latest_pin`).
//  2. Fetches latest `main` and `match/*` refs from the configured devinfo remote.
//  3. Checks optimistic concurrency `ExpectedCommit` (`aborted/version_conflict` on mismatch).
//  4. Runs a `devinfo_verify` light job on the candidate commit and match branches.
//  5. On failure: does NOT advance `devinfo_pins`, raises `devinfo_verify_failed` critical alert, returns VerifyFailedError.
//  6. On pass: atomically advances `devinfo_pins`, writes hash-chained `devinfo.pin_changed` audit row,
//     appends `signing.event` on topic `signing`, updates verify status, and resolves any open alert.
func (s *HubService) UseLatestDevinfo(ctx context.Context, in UseLatestInput) (UseLatestResult, error) {
	if err := s.AuthorizeAction(ctx, in.ActorID, "devinfo.use_latest_pin"); err != nil {
		return UseLatestResult{}, err
	}
	teamID := normalizeTeamID(in.TeamID)

	remote, err := s.GetRemote(ctx, teamID)
	if err != nil {
		return UseLatestResult{}, err
	}

	readAuth, err := s.resolveReadAuth(ctx, remote, in.ActorID)
	if err != nil {
		return UseLatestResult{}, fmt.Errorf("devinfo: resolve read credentials: %w", err)
	}
	defer readAuth.Zero()

	candidateSHA, matchCommits, err := s.mirror.FetchMainAndMatch(ctx, remote, readAuth)
	if err != nil {
		return UseLatestResult{}, fmt.Errorf("devinfo: fetch latest main: %w", err)
	}
	s.setLatestRemoteCommit(teamID, candidateSHA)

	if exp := strings.TrimSpace(in.ExpectedCommit); exp != "" && !strings.EqualFold(exp, candidateSHA) {
		return UseLatestResult{}, &VersionConflictError{
			ExpectedCommit: exp,
			ActualCommit:   candidateSHA,
		}
	}

	s.markVerifyRunning(teamID, candidateSHA)

	winProv := s.resolveWindowsProvider(ctx)
	matchBranches := matchBranchNames(remote.EffectiveMatchPrefix(), matchCommits)

	jobRes, runErr := s.verifyRunner.RunVerifyJob(ctx, VerifyJobRequest{
		TeamID:          teamID,
		CommitSHA:       candidateSHA,
		MatchBranches:   matchBranches,
		InitiatorID:     in.ActorID,
		Strict:          s.strictVerify,
		WindowsProvider: winProv,
		Purpose:         "use_latest",
	})

	nowMs := s.now().UTC().UnixMilli()
	if runErr != nil || jobRes.Report == nil || !jobRes.Report.OK {
		summary := jobRes.Summary
		if summary == "" {
			summary = formatVerifySummary(jobRes.Report, runErr)
		}
		s.recordVerifyOutcome(teamID, VerifyStateFailed, nowMs, false, candidateSHA, jobRes.JobID, summary, jobRes.Report)
		s.raiseVerifyFailedAlert(ctx, verifyAlertInput{
			SubjectRef: "devinfo:team:" + teamID,
			DedupeKey:  "devinfo_verify_failed:team:" + teamID,
			TeamID:     teamID,
			CommitSHA:  candidateSHA,
			JobID:      jobRes.JobID,
			Purpose:    "use_latest",
			Report:     jobRes.Report,
			ExecErr:    runErr,
		})
		return UseLatestResult{
				VerifyJobID: jobRes.JobID,
				Report:      jobRes.Report,
			}, &VerifyFailedError{
				JobID:   jobRes.JobID,
				Commit:  candidateSHA,
				Summary: summary,
				Report:  jobRes.Report,
				Err:     runErr,
			}
	}

	memberInfo, _ := s.members.LookupMember(ctx, in.ActorID)
	actorName := memberInfo.Name
	if actorName == "" {
		actorName = in.ActorID
	}

	newPin := PinRecord{
		TeamID:       teamID,
		CommitSHA:    candidateSHA,
		PinnedBy:     in.ActorID,
		PinnedByName: actorName,
		PinnedAt:     nowMs,
		VerifyJobID:  jobRes.JobID,
		MatchCommits: maps.Clone(matchCommits),
	}

	var oldCommit string
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		prev, gerr := s.pins.GetPinTx(ctx, w, teamID)
		if gerr == nil {
			oldCommit = prev.CommitSHA
		} else if !errors.Is(gerr, ErrPinNotFound) {
			return gerr
		}

		if err := s.pins.UpsertPinTx(ctx, w, newPin); err != nil {
			return err
		}

		if s.audit != nil {
			if err := s.audit.AppendTx(ctx, w, AuditEvent{
				Actor:  in.ActorID,
				Action: AuditActionPinChanged,
				Target: teamID,
				Details: map[string]any{
					"team_id":       teamID,
					"old_commit":    oldCommit,
					"new_commit":    candidateSHA,
					"verify_job_id": jobRes.JobID,
					"admin":         in.ActorID,
					"match_commits": maps.Clone(matchCommits),
				},
			}); err != nil {
				return fmt.Errorf("devinfo: audit %s: %w", AuditActionPinChanged, err)
			}
		}

		// Emit canonical stream event on topic `signing` atomically in the same store.Tx (R16, ADR 0295).
		rawEv, merr := encodeSigningPinEvent(newPin, oldCommit, in.IdempotencyKey)
		if merr != nil {
			return merr
		}
		if _, aerr := w.AppendEvent(ctx, TopicSigning, EventSigningEvent, rawEv); aerr != nil {
			return fmt.Errorf("devinfo: append signing.event: %w", aerr)
		}
		return nil
	}); err != nil {
		return UseLatestResult{}, fmt.Errorf("devinfo: commit pin update: %w", err)
	}

	s.recordVerifyOutcome(teamID, VerifyStatePassed, nowMs, false, candidateSHA, jobRes.JobID, jobRes.Summary, jobRes.Report)
	s.resolveVerifyAlert(ctx, "devinfo_verify_failed:team:"+teamID, "devinfo verify passed at "+shortSHA(candidateSHA))

	return UseLatestResult{
		VerifyJobID:    jobRes.JobID,
		Pin:            newPin,
		PreviousCommit: oldCommit,
		Report:         jobRes.Report,
	}, nil
}

// RunNightlyVerify executes the fixed 04:15 nightly `devinfo_verify` job on the pinned commit (R11, R12).
// On failure, raises `devinfo_verify_failed` (critical) to the on-duty person; on pass, resolves it.
func (s *HubService) RunNightlyVerify(ctx context.Context, teamID string) (VerifyRunOutcome, error) {
	return s.runScheduledVerify(ctx, teamID, false, "nightly")
}

// RunWeeklyDeepVerify executes the fixed Monday 06:00 weekly `devinfo_verify --deep` job on the pinned commit (R11, R12).
// On failure, raises `devinfo_verify_failed` (critical) to the on-duty person; on pass, resolves it.
func (s *HubService) RunWeeklyDeepVerify(ctx context.Context, teamID string) (VerifyRunOutcome, error) {
	return s.runScheduledVerify(ctx, teamID, true, "deep_weekly")
}

func (s *HubService) runScheduledVerify(ctx context.Context, teamID string, deep bool, purpose string) (VerifyRunOutcome, error) {
	tid := normalizeTeamID(teamID)
	out := VerifyRunOutcome{
		TeamID: tid,
		Deep:   deep,
	}

	remote, remErr := s.GetRemote(ctx, tid)
	var (
		targetSHA    string
		matchCommits map[string]string
		matchPrefix  = DefaultMatchBranchPrefix
	)
	if remErr == nil {
		matchPrefix = remote.EffectiveMatchPrefix()
	}

	pin, pinErr := s.pins.GetPin(ctx, tid)
	switch {
	case pinErr == nil:
		targetSHA = pin.CommitSHA
		matchCommits = pin.MatchCommits
		// Refresh mirror if remote is configured so latest remote commit is also visible.
		if remErr == nil {
			if readAuth, aerr := s.resolveReadAuth(ctx, remote, "system"); aerr == nil {
				latestSHA, remoteMatches, ferr := s.mirror.FetchMainAndMatch(ctx, remote, readAuth)
				readAuth.Zero()
				if ferr == nil {
					s.setLatestRemoteCommit(tid, latestSHA)
					if len(matchCommits) == 0 && len(remoteMatches) > 0 {
						matchCommits = remoteMatches
					}
				} else if !s.mirror.CommitExists(ctx, targetSHA) {
					out.Summary = "devinfo-verify error: " + sanitizeErrorForLog(ferr)
					s.recordVerifyOutcome(tid, VerifyStateFailed, s.now().UTC().UnixMilli(), deep, targetSHA, "", out.Summary, nil)
					s.raiseVerifyFailedAlert(ctx, verifyAlertInput{
						SubjectRef: "devinfo:team:" + tid,
						DedupeKey:  "devinfo_verify_failed:team:" + tid,
						TeamID:     tid,
						CommitSHA:  targetSHA,
						Purpose:    purpose,
						ExecErr:    ferr,
					})
					out.AlertRaised = true
					return out, ferr
				}
			}
		}
	case errors.Is(pinErr, ErrPinNotFound):
		if remErr != nil {
			return out, remErr
		}
		readAuth, aerr := s.resolveReadAuth(ctx, remote, "system")
		if aerr != nil {
			return out, aerr
		}
		latestSHA, remoteMatches, ferr := s.mirror.FetchMainAndMatch(ctx, remote, readAuth)
		readAuth.Zero()
		if ferr != nil {
			out.Summary = "devinfo-verify error: " + sanitizeErrorForLog(ferr)
			s.recordVerifyOutcome(tid, VerifyStateFailed, s.now().UTC().UnixMilli(), deep, "", "", out.Summary, nil)
			s.raiseVerifyFailedAlert(ctx, verifyAlertInput{
				SubjectRef: "devinfo:team:" + tid,
				DedupeKey:  "devinfo_verify_failed:team:" + tid,
				TeamID:     tid,
				Purpose:    purpose,
				ExecErr:    ferr,
			})
			out.AlertRaised = true
			return out, ferr
		}
		targetSHA = latestSHA
		matchCommits = remoteMatches
		s.setLatestRemoteCommit(tid, latestSHA)
	default:
		return out, pinErr
	}

	out.CommitSHA = targetSHA
	s.markVerifyRunning(tid, targetSHA)

	jobRes, runErr := s.verifyRunner.RunVerifyJob(ctx, VerifyJobRequest{
		TeamID:          tid,
		CommitSHA:       targetSHA,
		MatchBranches:   matchBranchNames(matchPrefix, matchCommits),
		InitiatorID:     "system",
		Deep:            deep,
		Strict:          s.strictVerify,
		WindowsProvider: s.resolveWindowsProvider(ctx),
		Purpose:         purpose,
	})

	nowMs := s.now().UTC().UnixMilli()
	out.VerifyJobID = jobRes.JobID
	out.Report = jobRes.Report
	out.Summary = jobRes.Summary
	if out.Summary == "" {
		out.Summary = formatVerifySummary(jobRes.Report, runErr)
	}

	passed := runErr == nil && jobRes.Report != nil && jobRes.Report.OK
	if passed {
		s.recordVerifyOutcome(tid, VerifyStatePassed, nowMs, deep, targetSHA, jobRes.JobID, out.Summary, jobRes.Report)
		s.resolveVerifyAlert(ctx, "devinfo_verify_failed:team:"+tid, "scheduled "+purpose+" verify passed at "+shortSHA(targetSHA))
		out.AlertResolved = true
	} else {
		s.recordVerifyOutcome(tid, VerifyStateFailed, nowMs, deep, targetSHA, jobRes.JobID, out.Summary, jobRes.Report)
		s.raiseVerifyFailedAlert(ctx, verifyAlertInput{
			SubjectRef: "devinfo:team:" + tid,
			DedupeKey:  "devinfo_verify_failed:team:" + tid,
			TeamID:     tid,
			CommitSHA:  targetSHA,
			JobID:      jobRes.JobID,
			Purpose:    purpose,
			Report:     jobRes.Report,
			ExecErr:    runErr,
		})
		out.AlertRaised = true
	}

	// Publish nightly/deep verify commit status on GitHub using strictly `statuses: write` (R10).
	if remErr == nil && remote.EffectiveHostKind() == RemoteHostGitHub && s.github != nil {
		if perr := s.publishCommitStatus(ctx, remote, targetSHA, passed, out.Summary, "system"); perr == nil {
			out.StatusPosted = true
		} else {
			s.logger.Warn("devinfo: publish scheduled verify status failed", "commit", shortSHA(targetSHA), "err", perr)
		}
	}

	return out, runErr
}

// GetVerifyStatus returns the current VerifyStatus for teamID, hydrating from SQLite `build_job` if needed.
func (s *HubService) GetVerifyStatus(ctx context.Context, teamID string) VerifyStatus {
	tid := normalizeTeamID(teamID)
	s.statusMu.RLock()
	st, ok := s.verifyStatus[tid]
	s.statusMu.RUnlock()
	if ok {
		return st
	}
	hydrated, err := s.pins.LatestVerifyStatus(ctx)
	if err != nil {
		return VerifyStatus{}
	}
	return hydrated
}

// ListRecipientsAtPin reads `keys/recipients.yaml` from the bare mirror at the pinned commit.
func (s *HubService) ListRecipientsAtPin(ctx context.Context, teamID string) ([]RecipientEntry, error) {
	pin, err := s.pins.GetPin(ctx, teamID)
	if err != nil {
		return nil, err
	}
	raw, found, err := s.mirror.ReadFileAtCommit(ctx, pin.CommitSHA, "keys/recipients.yaml")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, nil
	}
	var reg RecipientsRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("devinfo: parse pinned recipients.yaml: %w", err)
	}
	return reg.Recipients, nil
}

// ReadRegistryFileAtPin reads a non-secret registry file (`registry/apps/*.yaml`,
// `registry/devices/apple-devices.yaml`, `registry/environments.yaml`) from the bare mirror at the
// pinned commit, refusing any secret/key path (Master Plan Part 22.15, MCP `DevinfoPort`).
func (s *HubService) ReadRegistryFileAtPin(ctx context.Context, teamID, relPath string) ([]byte, string, bool, error) {
	cleaned, err := ValidateRegistryReadPath(relPath)
	if err != nil {
		return nil, "", false, err
	}
	pin, err := s.pins.GetPin(ctx, teamID)
	if err != nil {
		if errors.Is(err, ErrPinNotFound) {
			return nil, "", false, nil
		}
		return nil, "", false, err
	}
	raw, found, err := s.mirror.ReadFileAtCommit(ctx, pin.CommitSHA, cleaned)
	if err != nil {
		return nil, pin.CommitSHA, false, err
	}
	return raw, pin.CommitSHA, found, nil
}

// ValidateRegistryReadPath permits only non-secret registry files for agent/overview reads.
func ValidateRegistryReadPath(rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" || strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") || strings.Contains(p, "..") {
		return "", fmt.Errorf("%w: invalid registry path %q", ErrProposalPathNotAllowed, rawPath)
	}
	cleaned := strings.TrimPrefix(path.Clean(p), "./")
	if !reAllowedProposalPath.MatchString(cleaned) && cleaned != "registry/team.yaml" {
		return "", fmt.Errorf("%w: path %q is outside non-secret registry", ErrProposalPathNotAllowed, cleaned)
	}
	return cleaned, nil
}

// ---------- Credential & Status Helpers (R10 Narrowest Permissions) ----------

func (s *HubService) resolveReadAuth(ctx context.Context, remote RemoteConfig, actor string) (GitAuthMaterial, error) {
	switch remote.EffectiveAuthKind() {
	case RemoteAuthGitHubApp:
		if s.tokens == nil {
			return GitAuthMaterial{Kind: RemoteAuthGitHubApp}, nil
		}
		owner, repo, ok := remote.GitHubCoords()
		if !ok {
			return GitAuthMaterial{}, fmt.Errorf("%w: cannot resolve GitHub owner/repo from remote", ErrInvalidRemoteURL)
		}
		handout, err := s.tokens.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
			App:     tokens.GitHubAppDevinfo,
			Purpose: tokens.PurposeDevinfoRead,
			Repo:    owner + "/" + repo,
			Actor:   actorOrHub(actor),
		})
		if err != nil {
			return GitAuthMaterial{}, err
		}
		defer handout.Zero()
		return GitAuthMaterial{
			Kind:   RemoteAuthGitHubApp,
			Secret: secrets.NewSecretBytes(handout.Token.Bytes()),
		}, nil

	case RemoteAuthHTTPSToken:
		if strings.TrimSpace(remote.ReadSecretRef) == "" {
			return GitAuthMaterial{Kind: RemoteAuthHTTPSToken}, nil
		}
		if s.secrets == nil {
			return GitAuthMaterial{}, errors.New("devinfo: secret store is required for https_token auth")
		}
		sec, err := s.secrets.Get(ctx, remote.ReadSecretRef)
		if err != nil {
			return GitAuthMaterial{}, err
		}
		return GitAuthMaterial{Kind: RemoteAuthHTTPSToken, Secret: sec}, nil

	case RemoteAuthSSHDeployKey:
		if strings.TrimSpace(remote.ReadSecretRef) == "" {
			return GitAuthMaterial{Kind: RemoteAuthSSHDeployKey, SSHHostKey: remote.SSHHostKey}, nil
		}
		if s.secrets == nil {
			return GitAuthMaterial{}, errors.New("devinfo: secret store is required for ssh_deploy_key auth")
		}
		sec, err := s.secrets.Get(ctx, remote.ReadSecretRef)
		if err != nil {
			return GitAuthMaterial{}, err
		}
		return GitAuthMaterial{Kind: RemoteAuthSSHDeployKey, Secret: sec, SSHHostKey: remote.SSHHostKey}, nil

	default:
		return GitAuthMaterial{}, nil
	}
}

func (s *HubService) resolveWriteAuth(ctx context.Context, remote RemoteConfig, actor string) (GitAuthMaterial, error) {
	switch remote.EffectiveAuthKind() {
	case RemoteAuthGitHubApp:
		if s.tokens == nil {
			return GitAuthMaterial{Kind: RemoteAuthGitHubApp}, nil
		}
		owner, repo, ok := remote.GitHubCoords()
		if !ok {
			return GitAuthMaterial{}, fmt.Errorf("%w: cannot resolve GitHub owner/repo from remote", ErrInvalidRemoteURL)
		}
		handout, err := s.tokens.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
			App:     tokens.GitHubAppDevinfo,
			Purpose: tokens.PurposeDevinfoPROpen,
			Repo:    owner + "/" + repo,
			Actor:   actorOrHub(actor),
		})
		if err != nil {
			return GitAuthMaterial{}, err
		}
		defer handout.Zero()
		return GitAuthMaterial{
			Kind:   RemoteAuthGitHubApp,
			Secret: secrets.NewSecretBytes(handout.Token.Bytes()),
		}, nil

	case RemoteAuthHTTPSToken:
		if strings.TrimSpace(remote.WriteSecretRef) == "" {
			if remote.AllowLocalPath {
				return GitAuthMaterial{Kind: RemoteAuthHTTPSToken}, nil
			}
			return GitAuthMaterial{}, ErrWriteCredMissing
		}
		if s.secrets == nil {
			return GitAuthMaterial{}, errors.New("devinfo: secret store is required for https_token write auth")
		}
		sec, err := s.secrets.Get(ctx, remote.WriteSecretRef)
		if err != nil {
			return GitAuthMaterial{}, err
		}
		return GitAuthMaterial{Kind: RemoteAuthHTTPSToken, Secret: sec}, nil

	case RemoteAuthSSHDeployKey:
		if strings.TrimSpace(remote.WriteSecretRef) == "" {
			if remote.AllowLocalPath {
				return GitAuthMaterial{Kind: RemoteAuthSSHDeployKey, SSHHostKey: remote.SSHHostKey}, nil
			}
			return GitAuthMaterial{}, ErrWriteCredMissing
		}
		if s.secrets == nil {
			return GitAuthMaterial{}, errors.New("devinfo: secret store is required for ssh_deploy_key write auth")
		}
		sec, err := s.secrets.Get(ctx, remote.WriteSecretRef)
		if err != nil {
			return GitAuthMaterial{}, err
		}
		return GitAuthMaterial{Kind: RemoteAuthSSHDeployKey, Secret: sec, SSHHostKey: remote.SSHHostKey}, nil

	default:
		return GitAuthMaterial{}, ErrWriteCredMissing
	}
}

// publishCommitStatus publishes the required `devinfo-verify` status check on sha using an
// installation token requested STRICTLY with `statuses: write` ONLY (tokens.PurposeDevinfoStatus, R10).
func (s *HubService) publishCommitStatus(ctx context.Context, remote RemoteConfig, sha string, passed bool, description, actor string) error {
	if s.github == nil {
		return errors.New("devinfo: GitHub client is not configured")
	}
	owner, repo, ok := remote.GitHubCoords()
	if !ok {
		return fmt.Errorf("%w: cannot resolve GitHub owner/repo for commit status", ErrInvalidRemoteURL)
	}

	var tok secrets.Secret
	if remote.EffectiveAuthKind() == RemoteAuthGitHubApp && s.tokens != nil {
		handout, err := s.tokens.MintGitHubAppToken(ctx, tokens.GitHubMintRequest{
			App:     tokens.GitHubAppDevinfo,
			Purpose: tokens.PurposeDevinfoStatus, // STRICTLY statuses: write ONLY (R10)
			Repo:    owner + "/" + repo,
			Actor:   actorOrHub(actor),
		})
		if err != nil {
			return fmt.Errorf("devinfo: mint statuses:write token: %w", err)
		}
		defer handout.Zero()
		tok = secrets.NewSecretBytes(handout.Token.Bytes())
		defer tok.Zero()
	} else if remote.EffectiveAuthKind() == RemoteAuthHTTPSToken && strings.TrimSpace(remote.WriteSecretRef) != "" && s.secrets != nil {
		sec, err := s.secrets.Get(ctx, remote.WriteSecretRef)
		if err != nil {
			return fmt.Errorf("devinfo: read status token secret: %w", err)
		}
		tok = sec
		defer tok.Zero()
	}

	state := "failure"
	if passed {
		state = "success"
	}
	return s.github.CreateCommitStatus(ctx, tok, owner, repo, sha, CommitStatusInput{
		State:       state,
		Context:     StatusContextDevinfoVerify,
		Description: truncateStatusDescription(description),
	})
}

func (s *HubService) resolveWindowsProvider(ctx context.Context) string {
	if s.winProv == nil {
		return WindowsProviderNone
	}
	p, err := s.winProv.WindowsSigningProvider(ctx)
	if err != nil || strings.TrimSpace(p) == "" {
		return WindowsProviderNone
	}
	return strings.TrimSpace(p)
}

type verifyAlertInput struct {
	SubjectRef string
	DedupeKey  string
	TeamID     string
	PRNumber   int
	Branch     string
	CommitSHA  string
	JobID      string
	Purpose    string
	Report     *VerifyReport
	ExecErr    error
}

func (s *HubService) raiseVerifyFailedAlert(ctx context.Context, in verifyAlertInput) {
	if s.alerts == nil {
		return
	}
	detail := map[string]any{
		"commit":        in.CommitSHA,
		"purpose":       in.Purpose,
		"finding_codes": uniqueFindingCodes(in.Report),
	}
	if in.TeamID != "" {
		detail["team_id"] = in.TeamID
	}
	if in.JobID != "" {
		detail["verify_job_id"] = in.JobID
	}
	if in.PRNumber > 0 {
		detail["pr_number"] = in.PRNumber
	}
	if in.Branch != "" {
		detail["branch"] = in.Branch
	}
	if in.Report != nil {
		detail["errors"] = in.Report.Summary.Errors
		detail["warnings"] = in.Report.Summary.Warnings
	}
	if in.ExecErr != nil {
		detail["error"] = sanitizeErrorForLog(in.ExecErr)
	}
	if err := s.alerts.Raise(ctx, AlertOccurrence{
		Kind:       AlertKindDevinfoVerifyFailed,
		Severity:   AlertSeverityCritical, // Dev Plan §3.14: devinfo_verify_failed is critical
		Source:     "devinfo",
		SubjectRef: in.SubjectRef,
		TitleKey:   AlertTitleKeyDevinfoVerifyFailed,
		DedupeKey:  in.DedupeKey,
		Detail:     detail,
	}); err != nil {
		s.logger.Warn("devinfo: raise devinfo_verify_failed alert failed", "dedupe_key", in.DedupeKey, "err", err)
	}
}

func (s *HubService) resolveVerifyAlert(ctx context.Context, dedupeKey, note string) {
	if s.alerts == nil {
		return
	}
	if res, ok := s.alerts.(AlertResolver); ok {
		if err := res.Resolve(ctx, dedupeKey, note); err != nil {
			s.logger.Warn("devinfo: resolve devinfo_verify_failed alert failed", "dedupe_key", dedupeKey, "err", err)
		}
	}
}

func (s *HubService) setLatestRemoteCommit(teamID, sha string) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	st := s.verifyStatus[teamID]
	st.LatestRemoteCommit = sha
	s.verifyStatus[teamID] = st
}

func (s *HubService) markVerifyRunning(teamID, sha string) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	st := s.verifyStatus[teamID]
	st.State = VerifyStateRunning
	if sha != "" {
		st.LatestRemoteCommit = sha
	}
	s.verifyStatus[teamID] = st
}

func (s *HubService) recordVerifyOutcome(teamID string, state VerifyState, atMs int64, deep bool, commitSHA, jobID, message string, report *VerifyReport) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	st := s.verifyStatus[teamID]
	st.State = state
	ts := atMs
	st.LastVerifyAt = &ts
	if deep {
		dts := atMs
		st.LastDeepVerifyAt = &dts
	}
	if commitSHA != "" && st.LatestRemoteCommit == "" {
		st.LatestRemoteCommit = commitSHA
	}
	st.LastJobID = jobID
	st.Message = message
	if report != nil {
		st.Findings = append([]Finding(nil), report.Findings...)
	} else {
		st.Findings = nil
	}
	s.verifyStatus[teamID] = st
}

func matchBranchNames(prefix string, commits map[string]string) []string {
	if len(commits) == 0 {
		return nil
	}
	keys := make([]string, 0, len(commits))
	for k := range commits {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, prefix+k)
	}
	return out
}

func encodeSigningPinEvent(pin PinRecord, oldCommit, idempotencyKey string) ([]byte, error) {
	result := "pinned"
	if oldCommit != "" && oldCommit != pin.CommitSHA {
		result = fmt.Sprintf("pinned:%s->%s", shortSHA(oldCommit), shortSHA(pin.CommitSHA))
	}
	ev := &v1.Event{
		IdempotencyKey: idempotencyKey,
		Payload: &v1.Event_SigningEvent{
			SigningEvent: &v1.SigningEventPayload{
				Event: &v1.SigningEvent{
					Id:    "sev_" + ulid.Make().String(),
					JobId: pin.VerifyJobID,
					Initiator: &v1.MemberRef{
						MemberId: pin.PinnedBy,
						Name:     pin.PinnedByName,
					},
					CommitSha: pin.CommitSHA,
					Purpose:   "devinfo_pin_changed",
					Result:    result,
					At:        pin.PinnedAt,
				},
			},
		},
	}
	raw, err := proto.Marshal(ev)
	if err != nil {
		return nil, fmt.Errorf("devinfo: marshal signing.event payload: %w", err)
	}
	return raw, nil
}

func actorOrHub(actor string) string {
	if a := strings.TrimSpace(actor); a != "" {
		return a
	}
	return "guildhall-hub"
}
