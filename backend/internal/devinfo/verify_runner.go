//go:build cgo

package devinfo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// VerifyRunnerConfig configures VerifyRunner.
type VerifyRunnerConfig struct {
	Store        *store.Store
	BuildQueue   *buildq.Queue // optional; when set, every verify runs as a real buildq KindDevinfoVerify light job
	Mirror       *MirrorWorkspace
	Audit        TxAuditSink
	DeepVerifier DeepVerifier // optional; invoked on Monday 06:00 deep verify (R11)
	Now          func() time.Time
	Logger       *slog.Logger
	// ExternalRunner disables inline claiming on BuildQueue when an out-of-process guild-buildd claims jobs.
	ExternalRunner bool
}

// VerifyRunner executes `devinfo_verify` light jobs against commits in MirrorWorkspace,
// records them in `build_job` (via *buildq.Queue when wired, else direct SQLite `build_job` rows
// so `devinfo_pins.verify_job_id` foreign keys are always satisfied), and audits `devinfo.verify`.
type VerifyRunner struct {
	store          *store.Store
	buildq         *buildq.Queue
	mirror         *MirrorWorkspace
	audit          TxAuditSink
	deepVerifier   DeepVerifier
	now            func() time.Time
	logger         *slog.Logger
	externalRunner bool
}

var _ VerifyJobRunner = (*VerifyRunner)(nil)

// NewVerifyRunner constructs a VerifyRunner.
func NewVerifyRunner(cfg VerifyRunnerConfig) (*VerifyRunner, error) {
	if cfg.Mirror == nil {
		return nil, errors.New("devinfo: MirrorWorkspace is required for VerifyRunner")
	}
	if cfg.Store == nil && cfg.BuildQueue == nil {
		return nil, errors.New("devinfo: Store or BuildQueue is required for VerifyRunner")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &VerifyRunner{
		store:          cfg.Store,
		buildq:         cfg.BuildQueue,
		mirror:         cfg.Mirror,
		audit:          cfg.Audit,
		deepVerifier:   cfg.DeepVerifier,
		now:            nowFn,
		logger:         logger,
		externalRunner: cfg.ExternalRunner,
	}, nil
}

// RunVerifyJob submits and executes a `devinfo_verify` light job on req.CommitSHA.
func (r *VerifyRunner) RunVerifyJob(ctx context.Context, req VerifyJobRequest) (VerifyJobResult, error) {
	commitSHA := strings.TrimSpace(req.CommitSHA)
	if commitSHA == "" {
		return VerifyJobResult{}, errors.New("devinfo: commit SHA is required for devinfo_verify")
	}
	initiator := strings.TrimSpace(req.InitiatorID)
	if initiator == "" {
		initiator = "system"
	}
	cmdStr := formatVerifyCommand(req)
	title := fmt.Sprintf("devinfo verify %s", shortSHA(commitSHA))
	if req.PRNumber > 0 {
		title = fmt.Sprintf("devinfo verify PR #%d (%s)", req.PRNumber, shortSHA(commitSHA))
	} else if req.Deep {
		title = fmt.Sprintf("devinfo verify --deep %s", shortSHA(commitSHA))
	}

	if r.buildq != nil {
		return r.runWithBuildQueue(ctx, req, commitSHA, initiator, cmdStr, title)
	}
	return r.runWithStoreOnly(ctx, req, commitSHA, initiator, cmdStr)
}

func (r *VerifyRunner) runWithBuildQueue(ctx context.Context, req VerifyJobRequest, commitSHA, initiator, cmdStr, title string) (VerifyJobResult, error) {
	job, err := r.buildq.Submit(ctx, buildq.SubmitSpec{
		Kind:        buildq.KindDevinfoVerify,
		InitiatorID: initiator,
		Priority:    buildq.PriorityMaintenance,
		Cmd:         cmdStr,
		SrcCommit:   commitSHA,
		Title:       title,
		Signing: &buildq.SigningInfo{
			DevinfoCommit: commitSHA,
		},
	})
	if err != nil {
		return VerifyJobResult{}, fmt.Errorf("devinfo: submit devinfo_verify job: %w", err)
	}

	if r.externalRunner {
		return r.waitForExternalJob(ctx, job.ID, req, commitSHA, initiator)
	}

	// Claim and execute inline while strictly obeying the 1-hub-slot invariant (R27).
	claimed, err := r.claimOurJob(ctx, job.ID)
	if err != nil {
		return VerifyJobResult{}, err
	}
	if claimed == nil {
		// Another runner already claimed or completed our job while we waited.
		return r.waitForExternalJob(ctx, job.ID, req, commitSHA, initiator)
	}

	_ = r.buildq.ReportState(ctx, job.ID, buildq.StateRunning, "devinfo verify")

	report, execErr := r.executeVerifyOnMirror(ctx, req, commitSHA)
	summary := formatVerifySummary(report, execErr)
	logBytes := marshalVerifyLog(commitSHA, job.ID, report, execErr)
	if len(logBytes) > 0 {
		_ = r.buildq.AppendLog(ctx, buildq.LogChunk{
			JobID:  job.ID,
			Offset: 0,
			Data:   logBytes,
		})
	}

	finishRep := buildq.FinishReport{
		State:   buildq.StateSucceeded,
		Summary: summary,
		SignedWith: &buildq.SigningInfo{
			DevinfoCommit: commitSHA,
		},
	}
	exitCode := int32(0)
	if execErr != nil || report == nil || !report.OK {
		exitCode = int32(ExitCodeOf(execErr))
		if exitCode == 0 {
			exitCode = ExitFindings
		}
		finishRep.State = buildq.StateFailed
		finishRep.EndReason = ReasonDevinfoVerifyFailed
	}
	finishRep.ExitCode = exitCode

	if _, ferr := r.buildq.Finish(ctx, job.ID, finishRep); ferr != nil {
		return VerifyJobResult{}, fmt.Errorf("devinfo: finish build_job %s: %w", job.ID, ferr)
	}

	r.auditVerify(ctx, initiator, req, job.ID, commitSHA, report, execErr)
	if execErr != nil {
		return VerifyJobResult{JobID: job.ID, Commit: commitSHA, Report: report, Summary: summary}, execErr
	}
	return VerifyJobResult{
		JobID:   job.ID,
		Commit:  commitSHA,
		Report:  report,
		Summary: summary,
	}, nil
}

func (r *VerifyRunner) claimOurJob(ctx context.Context, jobID string) (*buildq.ClaimedJob, error) {
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()

	for {
		cur, err := r.buildq.GetJob(ctx, jobID)
		if err != nil {
			return nil, fmt.Errorf("devinfo: get build_job %s: %w", jobID, err)
		}
		if cur.State != buildq.StateQueued {
			return nil, nil
		}

		// Only call TryClaimHub when no other hub job is active and our job is at the head of hub-eligible queued jobs.
		jobs, _, lerr := r.buildq.ListQueue(ctx, buildq.ListOptions{})
		if lerr == nil && isHeadHubJob(jobs, jobID) {
			claimed, cerr := r.buildq.TryClaimHub(ctx, "devinfo-verify")
			if cerr != nil {
				return nil, fmt.Errorf("devinfo: claim hub slot for %s: %w", jobID, cerr)
			}
			if claimed != nil {
				if claimed.JobID == jobID {
					return claimed, nil
				}
				// Unexpected race where a higher-priority job arrived between ListQueue and TryClaimHub;
				// never silently run a non-devinfo_verify job.
				return nil, fmt.Errorf("devinfo: claimed unexpected job %s while waiting for %s", claimed.JobID, jobID)
			}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

func isHeadHubJob(jobs []*buildq.Job, targetID string) bool {
	for _, j := range jobs {
		if j == nil {
			continue
		}
		if j.RanOn == buildq.RouteHub && (j.State == buildq.StatePreparing || j.State == buildq.StateRunning) {
			return false
		}
	}
	for _, j := range jobs {
		if j == nil || j.State != buildq.StateQueued {
			continue
		}
		if j.Route == buildq.RouteHub || j.Kind == buildq.KindDevinfoVerify {
			return j.ID == targetID
		}
	}
	return false
}

func (r *VerifyRunner) waitForExternalJob(ctx context.Context, jobID string, req VerifyJobRequest, commitSHA, initiator string) (VerifyJobResult, error) {
	updates, unsub, err := r.buildq.SubscribeJob(ctx, jobID, 0)
	if err != nil {
		return VerifyJobResult{}, fmt.Errorf("devinfo: subscribe job %s: %w", jobID, err)
	}
	defer unsub()

	for {
		cur, gerr := r.buildq.GetJob(ctx, jobID)
		if gerr != nil {
			return VerifyJobResult{}, fmt.Errorf("devinfo: poll job %s: %w", jobID, gerr)
		}
		if cur.State.IsTerminal() {
			ok := cur.State == buildq.StateSucceeded
			rep := &VerifyReport{OK: ok}
			if !ok {
				rep.Summary.Errors = 1
			}
			r.auditVerify(ctx, initiator, req, jobID, commitSHA, rep, nil)
			return VerifyJobResult{
				JobID:   jobID,
				Commit:  commitSHA,
				Report:  rep,
				Summary: cur.Summary,
			}, nil
		}
		select {
		case <-ctx.Done():
			return VerifyJobResult{}, ctx.Err()
		case _, ok := <-updates:
			if !ok {
				continue
			}
		}
	}
}

func (r *VerifyRunner) runWithStoreOnly(ctx context.Context, req VerifyJobRequest, commitSHA, initiator, cmdStr string) (VerifyJobResult, error) {
	jobID := "job_" + ulid.Make().String()
	startMs := r.now().UTC().UnixMilli()
	if err := r.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO build_job (
				id, kind, initiator_id, priority, state, enqueued_at, started_at, cmd,
				src_commit, timeout_s, resource_class, route, ran_on, devinfo_commit
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			jobID, string(buildq.KindDevinfoVerify), initiator, string(buildq.PriorityMaintenance),
			string(buildq.StateRunning), startMs, startMs, cmdStr,
			commitSHA, int64(20*time.Minute/time.Second), string(buildq.ClassLight),
			buildq.RouteHub, buildq.RouteHub, commitSHA,
		)
		return err
	}); err != nil {
		return VerifyJobResult{}, fmt.Errorf("devinfo: insert build_job %s: %w", jobID, err)
	}

	report, execErr := r.executeVerifyOnMirror(ctx, req, commitSHA)
	summary := formatVerifySummary(report, execErr)
	endMs := r.now().UTC().UnixMilli()

	finalState := string(buildq.StateSucceeded)
	exitCode := 0
	var endReason any
	if execErr != nil || report == nil || !report.OK {
		finalState = string(buildq.StateFailed)
		exitCode = ExitCodeOf(execErr)
		if exitCode == 0 {
			exitCode = ExitFindings
		}
		endReason = ReasonDevinfoVerifyFailed
	}

	if err := r.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE build_job
			SET state = ?, ended_at = ?, exit_code = ?, summary = ?, end_reason = ?
			WHERE id = ?`,
			finalState, endMs, exitCode, summary, endReason, jobID,
		)
		return err
	}); err != nil {
		return VerifyJobResult{}, fmt.Errorf("devinfo: update build_job %s: %w", jobID, err)
	}

	r.auditVerify(ctx, initiator, req, jobID, commitSHA, report, execErr)
	if execErr != nil {
		return VerifyJobResult{JobID: jobID, Commit: commitSHA, Report: report, Summary: summary}, execErr
	}
	return VerifyJobResult{
		JobID:   jobID,
		Commit:  commitSHA,
		Report:  report,
		Summary: summary,
	}, nil
}

func (r *VerifyRunner) executeVerifyOnMirror(ctx context.Context, req VerifyJobRequest, commitSHA string) (*VerifyReport, error) {
	var finalReport *VerifyReport
	err := r.mirror.WithTempWorktree(ctx, commitSHA, func(wtDir string) error {
		now := r.now().UTC()
		scanRange := ""
		if base := strings.TrimSpace(req.BaseSHA); base != "" && base != commitSHA && r.mirror.CommitExists(ctx, base) {
			scanRange = base + ".." + commitSHA
		}

		// Dedicated match/* PR branch verification (Dev Plan §21.6).
		if strings.TrimSpace(req.MatchBranch) != "" {
			rep, verr := Verify(ctx, VerifyOptions{
				RepoDir:     wtDir,
				MatchBranch: req.MatchBranch,
				ScanRange:   scanRange,
				Strict:      req.Strict,
				Now:         now,
			})
			if verr != nil {
				return verr
			}
			finalReport = rep
			return nil
		}

		// Main / PR tree verification (plus optional history scan range).
		rep, verr := Verify(ctx, VerifyOptions{
			RepoDir:         wtDir,
			WindowsProvider: req.WindowsProvider,
			ScanRange:       scanRange,
			Strict:          req.Strict,
			Now:             now,
		})
		if verr != nil {
			return verr
		}

		merged := append([]Finding(nil), rep.Findings...)
		matchCommitMap := make(map[string]string, len(req.MatchBranches))

		for _, mb := range req.MatchBranches {
			mb = strings.TrimSpace(mb)
			if mb == "" {
				continue
			}
			mRep, merr := Verify(ctx, VerifyOptions{
				RepoDir:     wtDir,
				MatchBranch: mb,
				Strict:      req.Strict,
				Now:         now,
			})
			if merr != nil {
				return merr
			}
			merged = append(merged, mRep.Findings...)
			if shaOut, rerr := r.mirror.runGit(ctx, r.mirror.BarePath(), nil, nil, "rev-parse", "--verify", "refs/heads/"+mb); rerr == nil {
				teamKey := strings.TrimPrefix(mb, DefaultMatchBranchPrefix)
				matchCommitMap[teamKey] = strings.TrimSpace(shaOut)
			}
		}

		// Optional deep verify extension (Monday 06:00, R11; guild-signer decrypts in RAM disk).
		if req.Deep && r.deepVerifier != nil {
			deepRep, derr := r.deepVerifier.DeepVerify(ctx, commitSHA, matchCommitMap)
			if derr != nil {
				return fmt.Errorf("devinfo deep verify: %w", derr)
			}
			if deepRep != nil {
				merged = append(merged, deepRep.Findings...)
			}
		}

		finalReport = finalizeReport(merged, req.Strict)
		return nil
	})
	return finalReport, err
}

func (r *VerifyRunner) auditVerify(ctx context.Context, actor string, req VerifyJobRequest, jobID, commitSHA string, report *VerifyReport, execErr error) {
	if r.audit == nil {
		return
	}
	ok := execErr == nil && report != nil && report.OK
	codes := uniqueFindingCodes(report)
	details := map[string]any{
		"commit":        commitSHA,
		"ok":            ok,
		"finding_codes": codes,
		"verify_job_id": jobID,
		"purpose":       req.Purpose,
		"deep":          req.Deep,
	}
	if report != nil {
		details["errors"] = report.Summary.Errors
		details["warnings"] = report.Summary.Warnings
	}
	if req.PRNumber > 0 {
		details["pr_number"] = req.PRNumber
	}
	if execErr != nil {
		details["error"] = sanitizeErrorForLog(execErr)
	}
	if err := r.audit.Append(ctx, AuditEvent{
		Actor:   actor,
		Action:  AuditActionVerify,
		Target:  commitSHA,
		Details: details,
	}); err != nil {
		r.logger.Warn("devinfo: audit devinfo.verify failed", "job_id", jobID, "err", err)
	}
}

func formatVerifyCommand(req VerifyJobRequest) string {
	parts := []string{"devinfo", "verify", "--json"}
	if req.Strict {
		parts = append(parts, "--strict")
	}
	if req.Deep {
		parts = append(parts, "--deep")
	}
	if strings.TrimSpace(req.MatchBranch) != "" {
		parts = append(parts, "--match-branch", req.MatchBranch)
	}
	if strings.TrimSpace(req.WindowsProvider) != "" {
		parts = append(parts, "--windows-provider", req.WindowsProvider)
	}
	return strings.Join(parts, " ")
}

// uniqueFindingCodes returns deduplicated sorted finding codes (never secret values).
func uniqueFindingCodes(report *VerifyReport) []string {
	if report == nil || len(report.Findings) == 0 {
		return []string{}
	}
	set := make(map[string]struct{}, len(report.Findings))
	for _, f := range report.Findings {
		if f.Level == LevelInfo {
			continue
		}
		if f.Code != "" {
			set[f.Code] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// formatVerifySummary returns a short, strictly non-secret summary suitable for build_job.summary,
// DevinfoVerifyStatus.message, and GitHub commit status descriptions (<= 140 bytes).
func formatVerifySummary(report *VerifyReport, execErr error) string {
	if execErr != nil {
		return truncateStatusDescription("devinfo-verify error: " + sanitizeErrorForLog(execErr))
	}
	if report == nil {
		return "devinfo-verify failed: empty report"
	}
	if report.OK {
		if report.Summary.Warnings > 0 {
			return fmt.Sprintf("devinfo-verify passed (0 errors, %d warning(s))", report.Summary.Warnings)
		}
		return "devinfo-verify passed (0 errors)"
	}
	codes := uniqueFindingCodes(report)
	if len(codes) == 0 {
		return fmt.Sprintf("devinfo-verify failed (%d error(s), %d warning(s))", report.Summary.Errors, report.Summary.Warnings)
	}
	msg := fmt.Sprintf("devinfo-verify failed: %d error(s), %d warning(s) [%s]",
		report.Summary.Errors, report.Summary.Warnings, strings.Join(codes, ", "))
	return truncateStatusDescription(msg)
}

func marshalVerifyLog(commitSHA, jobID string, report *VerifyReport, execErr error) []byte {
	payload := map[string]any{
		"job_id": jobID,
		"commit": commitSHA,
		"ok":     execErr == nil && report != nil && report.OK,
	}
	if report != nil {
		payload["summary"] = report.Summary
		payload["findings"] = report.Findings
	}
	if execErr != nil {
		payload["error"] = sanitizeErrorForLog(execErr)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return append(raw, '\n')
}

// sanitizeErrorForLog removes any accidental PEM/age secret blocks or multi-line noise from error strings.
func sanitizeErrorForLog(err error) string {
	if err == nil {
		return ""
	}
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if rePEMSecret.MatchString(s) || reAgeSecretKey.MatchString(s) {
		return "verification error (redacted)"
	}
	if len(s) > 180 {
		s = s[:177] + "..."
	}
	return s
}
