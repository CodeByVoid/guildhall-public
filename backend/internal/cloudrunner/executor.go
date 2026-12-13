package cloudrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

const (
	// EndReasonCloudDispatchFailed is recorded on build_job.end_reason when a cloud dispatch fails.
	EndReasonCloudDispatchFailed = "cloud_dispatch_failed"
	// EndReasonCloudJobFailed is recorded on build_job.end_reason when a cloud workflow ends failed.
	EndReasonCloudJobFailed = "cloud_job_failed"

	logChunkSize = 32 * 1024 // 32 KiB log streaming chunks into buildq.AppendLog
)

// ExecutionResult reports the complete outcome of one WP-503 CLOUD route job execution.
type ExecutionResult struct {
	JobID               string
	RunnerID            string
	RunnerName          string
	RouteLabel          string // canonical `cloud: <runner name>` (R42)
	RemoteRef           string // `refs/guildhall/cloud/<job_id>`
	CommitSHA           string
	RunID               string
	HTMLURL             string
	State               buildq.State
	ExitCode            int32
	EndReason           string
	QueueToStartSeconds int64
	RunSeconds          int64
	BilledMinutes       int64
	LogBlobSHA256       string
	Artifacts           []buildq.Artifact
	RefCleanedUp        bool
}

// Start starts the background WP-503 CLOUD claim-and-dispatch worker loop against deps.Queue.
// Call Close() to stop the loop cleanly and wait for in-flight jobs and async tests to drain.
func (s *Service) Start(ctx context.Context) error {
	if s.deps.Queue == nil {
		return newError(ErrInvalidArgument, "build queue is required to start cloudrunner worker", nil)
	}
	s.mu.Lock()
	if s.workerStarted {
		s.mu.Unlock()
		return nil
	}
	wCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.workerStarted = true
	s.workerCancel = cancel
	s.workerDone = done
	s.mu.Unlock()

	go s.workerLoop(wCtx, done)
	return nil
}

// Close stops the background worker loop (if started) and waits for any active async tests
// and dispatched cloud jobs to finish.
func (s *Service) Close() error {
	s.mu.Lock()
	cancel := s.workerCancel
	done := s.workerDone
	baseCancel := s.baseCancel
	s.workerStarted = false
	s.workerCancel = nil
	s.workerDone = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if baseCancel != nil {
		baseCancel()
	}
	if done != nil {
		<-done
	}
	s.testWG.Wait()
	return nil
}

func (s *Service) workerLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	var wg sync.WaitGroup
	ticker := time.NewTicker(s.cfg.WorkerTick)
	defer ticker.Stop()

	for {
		s.claimAndLaunchPass(ctx, &wg)
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) claimAndLaunchPass(ctx context.Context, wg *sync.WaitGroup) {
	runners, err := s.listAllRunners(ctx)
	if err != nil {
		s.logger.Warn("cloudrunner: worker list runners failed", "err", err)
		return
	}
	nowMs := s.now().UTC().UnixMilli()
	for _, r := range runners {
		if !r.Enabled {
			continue
		}
		if _, hasDrv := s.driverFor(r.Provider); !hasDrv {
			continue
		}
		if r.CapReached {
			s.maybeRaiseSpendCapAlert(ctx, r)
			continue
		}
		if until := s.getBackoffUntil(r.ID); until > 0 && nowMs < until {
			continue
		}
		for {
			claimed, cerr := s.deps.Queue.TryClaimForCloud(ctx, r.ID)
			if cerr != nil {
				s.logger.Warn("cloudrunner: claim cloud job failed", "runner_id", r.ID, "err", cerr)
				break
			}
			if claimed == nil {
				break
			}
			runnerID := r.ID
			job := claimed
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, eerr := s.ExecuteJob(ctx, runnerID, job); eerr != nil {
					s.logger.Warn("cloudrunner: cloud job execution returned error",
						"runner_id", runnerID, "job_id", job.JobID, "err", eerr)
				}
			}()
		}
	}
}

// DispatchNext claims at most one eligible queued job from deps.Queue across enabled, non-capped
// cloud runners and executes it synchronously through ExecuteJob.
// Returns (result, true, nil) when a job was claimed and executed, or (nil, false, nil) if idle.
func (s *Service) DispatchNext(ctx context.Context) (*ExecutionResult, bool, error) {
	if s.deps.Queue == nil {
		return nil, false, newError(ErrInvalidArgument, "build queue is required for DispatchNext", nil)
	}
	runners, err := s.listAllRunners(ctx)
	if err != nil {
		return nil, false, err
	}
	nowMs := s.now().UTC().UnixMilli()
	for _, r := range runners {
		if !r.Enabled {
			continue
		}
		if _, hasDrv := s.driverFor(r.Provider); !hasDrv {
			continue
		}
		if r.CapReached {
			s.maybeRaiseSpendCapAlert(ctx, r)
			continue
		}
		if until := s.getBackoffUntil(r.ID); until > 0 && nowMs < until {
			continue
		}
		claimed, cerr := s.deps.Queue.TryClaimForCloud(ctx, r.ID)
		if cerr != nil {
			return nil, false, cerr
		}
		if claimed == nil {
			continue
		}
		res, eerr := s.ExecuteJob(ctx, r.ID, claimed)
		return &res, true, eerr
	}
	return nil, false, nil
}

// ExecuteJob runs one build job on the named cloud runner following WP-503 & Master Plan C12:
//  1. Refuses ANY signing or hub-only job immediately (`signing_not_allowed_here`).
//  2. Enforces spend cap ONLY when runner.SpendCapMicro != nil; raises `cloud_runner_failed`
//     (warning) and refuses dispatch once monthly spend >= cap.
//  3. Pushes job commit/patch to `refs/guildhall/cloud/<job_id>` via outbox + GitRefPusher
//     and guarantees temporary ref cleanup in a defer.
//  4. Dispatches provider workflow (`workflow_dispatch` for GitHub Actions), polls until
//     terminal (respecting cancellation and timeouts), streams scrubbed logs to buildq,
//     downloads artifacts into internal/blob, records billed minutes in the usage ledger,
//     and raises `cloud_runner_failed` on failure.
func (s *Service) ExecuteJob(ctx context.Context, runnerID string, job *buildq.ClaimedJob) (res ExecutionResult, err error) {
	if job == nil || strings.TrimSpace(job.JobID) == "" {
		return ExecutionResult{}, newError(ErrInvalidArgument, "claimed build job is required", nil)
	}

	// 1. Absolute signing guard (R9, §0.2 item 19, WP-191, WP-503).
	if IsSigningJob(job.Kind, job.NeedsSigning) {
		if s.deps.Queue != nil {
			_, _ = s.deps.Queue.Finish(ctx, job.JobID, buildq.FinishReport{
				State:     buildq.StateFailed,
				ExitCode:  1,
				EndReason: buildq.EndReasonSigningNotAllowedHere,
				Summary:   "signing jobs may never run on a cloud runner",
			})
		}
		return ExecutionResult{
			JobID:     job.JobID,
			RunnerID:  runnerID,
			State:     buildq.StateFailed,
			ExitCode:  1,
			EndReason: buildq.EndReasonSigningNotAllowedHere,
		}, newError(ErrSigningNotAllowedHere, fmt.Sprintf("job %s (%s, needs_signing=%v) may never run on a cloud runner", job.JobID, job.Kind, job.NeedsSigning), nil)
	}

	// 2. Resolve runner, driver, and enabled state.
	runner, err := s.GetRunner(ctx, runnerID)
	if err != nil {
		return ExecutionResult{}, err
	}
	if !runner.Enabled {
		return ExecutionResult{}, newError(ErrRunnerDisabled, fmt.Sprintf("cloud runner %q is disabled", runner.Name), nil)
	}
	drv, ok := s.driverFor(runner.Provider)
	if !ok {
		return ExecutionResult{}, newError(ErrNoDriver, fmt.Sprintf("no driver registered for provider %q", runner.Provider), nil)
	}

	// 3. Enforce monthly spend cap ONLY when explicitly configured (R50 / Q6).
	if runner.SpendCapMicro != nil && runner.CapReached {
		s.maybeRaiseSpendCapAlert(ctx, runner)
		s.reconcileQueueAsync(ctx)
		if s.deps.Queue != nil {
			_, _ = s.deps.Queue.Finish(ctx, job.JobID, buildq.FinishReport{
				State:     buildq.StateFailed,
				ExitCode:  1,
				EndReason: EndReasonCloudDispatchFailed,
				Summary:   fmt.Sprintf("Cloud runner %s monthly spend cap reached", runner.Name),
			})
		}
		return ExecutionResult{
			JobID:      job.JobID,
			RunnerID:   runner.ID,
			RunnerName: runner.Name,
			RouteLabel: runner.RouteLabel(),
			State:      buildq.StateFailed,
			ExitCode:   1,
			EndReason:  EndReasonCloudDispatchFailed,
		}, newError(ErrSpendCapReached, fmt.Sprintf("cloud runner %q monthly spend cap reached", runner.Name), nil)
	}

	// 4. Track active job so DeleteCloudRunner is refused while running.
	s.registerActiveJob(runner.ID, job.JobID)
	defer s.unregisterActiveJob(runner.ID, job.JobID)

	res = ExecutionResult{
		JobID:      job.JobID,
		RunnerID:   runner.ID,
		RunnerName: runner.Name,
		RouteLabel: runner.RouteLabel(),
	}

	// 5. Load write-only token from secrets store (wiped on exit; never logged/audited).
	var rawToken string
	if runner.SecretRef != "" {
		if s.deps.Secrets == nil {
			return s.failExecution(ctx, runner, job, res, "secrets_unavailable", EndReasonCloudDispatchFailed, "secrets store is not configured", "")
		}
		sec, serr := s.deps.Secrets.Get(ctx, runner.SecretRef)
		if serr != nil {
			return s.failExecution(ctx, runner, job, res, "secret_load_failed", EndReasonCloudDispatchFailed, scrubSecret(serr.Error(), ""), "")
		}
		rawToken = sec.Value()
		defer sec.Zero()
	}

	// 6. Push job commit/patch to temporary `refs/guildhall/cloud/<job_id>` via outbox + GitRefPusher.
	remoteRef, err := CloudRefName(job.JobID)
	if err != nil {
		return s.failExecution(ctx, runner, job, res, "invalid_ref", EndReasonCloudDispatchFailed, err.Error(), rawToken)
	}
	res.RemoteRef = remoteRef
	res.CommitSHA = strings.TrimSpace(job.SrcCommit)

	projectID, orgID, sourceRepo := s.lookupJobContext(ctx, job.JobID)
	if sourceRepo == "" {
		sourceRepo = runner.Repository
	}

	pushedRef := false
	if s.deps.GitPusher != nil || s.deps.Outbox != nil {
		pushRes, perr := s.pushCloudRefViaOutbox(ctx, runner, job, projectID, sourceRepo, remoteRef)
		if perr != nil {
			return s.failExecution(ctx, runner, job, res, "git_push_failed", EndReasonCloudDispatchFailed, scrubSecret(perr.Error(), rawToken), rawToken)
		}
		pushedRef = true
		if pushRes.RemoteRef != "" {
			res.RemoteRef = pushRes.RemoteRef
		}
		if pushRes.CommitSHA != "" {
			res.CommitSHA = pushRes.CommitSHA
		}
	}
	defer func() {
		if pushedRef && s.deps.GitPusher != nil {
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cleanCancel()
			if derr := s.deps.GitPusher.DeleteJobRef(cleanCtx, sourceRepo, res.RemoteRef); derr != nil {
				s.logger.Warn("cloudrunner: temporary remote ref cleanup failed",
					"job_id", job.JobID, "ref", res.RemoteRef, "err", derr)
			} else {
				res.RefCleanedUp = true
			}
		}
	}()

	drvCfg := DriverConfig{
		RunnerID:   runner.ID,
		RunnerName: runner.Name,
		Provider:   runner.Provider,
		Repository: runner.Repository,
		Labels:     append([]string(nil), runner.Labels...),
		Token:      rawToken,
		WorkflowID: s.cfg.WorkflowID,
	}

	// 7. Dispatch workflow on cloud provider.
	runRef, err := drv.Dispatch(ctx, drvCfg, DispatchRequest{
		JobID:          job.JobID,
		IsTest:         false,
		SourceRepo:     sourceRepo,
		Ref:            res.RemoteRef,
		CommitSHA:      res.CommitSHA,
		Command:        job.Cmd,
		CwdRel:         job.CwdRel,
		Labels:         append([]string(nil), runner.Labels...),
		WorkflowRef:    s.cfg.WorkflowRef,
		TimeoutSeconds: job.TimeoutS,
	})
	if err != nil {
		s.setBackoff(runner.ID)
		return s.failExecution(ctx, runner, job, res, "dispatch_failed", EndReasonCloudDispatchFailed, scrubSecret(err.Error(), rawToken), rawToken)
	}
	res.RunID = runRef.RunID
	res.HTMLURL = runRef.HTMLURL

	// 8. Poll run status until terminal, observing buildq cancellation and timeouts.
	runTimeout := s.cfg.RunTimeout
	if job.TimeoutS > 0 {
		jt := time.Duration(job.TimeoutS) * time.Second
		if jt < runTimeout {
			runTimeout = jt
		}
	}
	pollCtx, pollCancel := context.WithTimeout(ctx, runTimeout)
	defer pollCancel()

	cancelCh := make(chan struct{}, 1)
	if s.deps.Queue != nil {
		go func() {
			if s.deps.Queue.WatchCancel(pollCtx, job.JobID) {
				select {
				case cancelCh <- struct{}{}:
				default:
				}
			}
		}()
	}

	pollStart := s.now()
	var (
		startedObserved bool
		observedStartAt time.Time
		finalStatus     RunStatus
	)
	for {
		select {
		case <-cancelCh:
			cancelCallCtx, cancelCallDone := context.WithTimeout(context.Background(), 15*time.Second)
			_ = drv.Cancel(cancelCallCtx, drvCfg, runRef)
			cancelCallDone()
			res.State = buildq.StateCancelled
			res.ExitCode = -1
			res.EndReason = buildq.EndReasonCancelled
			if s.deps.Queue != nil {
				_, _ = s.deps.Queue.Finish(context.Background(), job.JobID, buildq.FinishReport{
					State:     buildq.StateCancelled,
					ExitCode:  -1,
					EndReason: buildq.EndReasonCancelled,
					Summary:   fmt.Sprintf("Cancelled on %s", runner.RouteLabel()),
				})
			}
			s.deps.Metrics.IncJob(runner.Name, "cancelled")
			return res, nil
		default:
		}

		st, perr := drv.Poll(pollCtx, drvCfg, runRef)
		if perr != nil {
			if errors.Is(pollCtx.Err(), context.DeadlineExceeded) {
				cancelCallCtx, cancelCallDone := context.WithTimeout(context.Background(), 15*time.Second)
				_ = drv.Cancel(cancelCallCtx, drvCfg, runRef)
				cancelCallDone()
				return s.timeoutExecution(ctx, runner, job, res, runTimeout)
			}
			s.setBackoff(runner.ID)
			return s.failExecution(ctx, runner, job, res, "poll_failed", EndReasonCloudDispatchFailed, scrubSecret(perr.Error(), rawToken), rawToken)
		}
		if st.HTMLURL != "" {
			res.HTMLURL = st.HTMLURL
		}

		if !startedObserved && (st.Status == "in_progress" || st.Status == "completed") {
			startedObserved = true
			observedStartAt = s.now()
			if st.QueueSeconds > 0 {
				res.QueueToStartSeconds = st.QueueSeconds
			} else if d := int64(observedStartAt.Sub(pollStart).Seconds()); d >= 0 {
				res.QueueToStartSeconds = d
			}
			s.deps.Metrics.ObserveQueueToStart(float64(res.QueueToStartSeconds))
			if s.deps.Queue != nil {
				_ = s.deps.Queue.ReportState(ctx, job.JobID, buildq.StateRunning, runner.RouteLabel())
			}
		}

		if st.IsTerminal() {
			finalStatus = st
			if st.RunSeconds > 0 {
				res.RunSeconds = st.RunSeconds
			} else if startedObserved {
				if d := int64(s.now().Sub(observedStartAt).Seconds()); d >= 0 {
					res.RunSeconds = d
				}
			}
			break
		}

		if !startedObserved && s.now().Sub(pollStart) >= s.cfg.StartTimeout {
			cancelCallCtx, cancelCallDone := context.WithTimeout(context.Background(), 15*time.Second)
			_ = drv.Cancel(cancelCallCtx, drvCfg, runRef)
			cancelCallDone()
			return s.failExecution(ctx, runner, job, res, "start_timeout", EndReasonCloudDispatchFailed,
				fmt.Sprintf("cloud run %s did not start within %s", runRef.RunID, s.cfg.StartTimeout), rawToken)
		}

		select {
		case <-cancelCh:
			cancelCallCtx, cancelCallDone := context.WithTimeout(context.Background(), 15*time.Second)
			_ = drv.Cancel(cancelCallCtx, drvCfg, runRef)
			cancelCallDone()
			res.State = buildq.StateCancelled
			res.ExitCode = -1
			res.EndReason = buildq.EndReasonCancelled
			if s.deps.Queue != nil {
				_, _ = s.deps.Queue.Finish(context.Background(), job.JobID, buildq.FinishReport{
					State:     buildq.StateCancelled,
					ExitCode:  -1,
					EndReason: buildq.EndReasonCancelled,
					Summary:   fmt.Sprintf("Cancelled on %s", runner.RouteLabel()),
				})
			}
			s.deps.Metrics.IncJob(runner.Name, "cancelled")
			return res, nil
		case <-pollCtx.Done():
			if errors.Is(pollCtx.Err(), context.DeadlineExceeded) {
				cancelCallCtx, cancelCallDone := context.WithTimeout(context.Background(), 15*time.Second)
				_ = drv.Cancel(cancelCallCtx, drvCfg, runRef)
				cancelCallDone()
				return s.timeoutExecution(ctx, runner, job, res, runTimeout)
			}
			return res, pollCtx.Err()
		case <-time.After(s.cfg.PollInterval):
		}
	}

	// 9. Fetch, scrub, and stream logs into buildq / internal/blob.
	logBytes, lerr := drv.Logs(ctx, drvCfg, runRef)
	if lerr != nil {
		s.logger.Warn("cloudrunner: fetch job logs failed", "job_id", job.JobID, "run_id", runRef.RunID, "err", scrubSecret(lerr.Error(), rawToken))
	} else if len(logBytes) > 0 {
		scrubbed := scrubSecretBytes(logBytes, rawToken)
		if s.deps.Queue != nil {
			var seq int64 = 1
			for off := 0; off < len(scrubbed); off += logChunkSize {
				end := off + logChunkSize
				if end > len(scrubbed) {
					end = len(scrubbed)
				}
				if aerr := s.deps.Queue.AppendLog(ctx, buildq.LogChunk{
					JobID:  job.JobID,
					Seq:    seq,
					Offset: int64(off),
					Stream: "stdout",
					Data:   scrubbed[off:end],
				}); aerr != nil {
					s.logger.Warn("cloudrunner: append job log chunk failed", "job_id", job.JobID, "seq", seq, "err", aerr)
					break
				}
				seq++
			}
		} else if s.deps.Blobs != nil {
			if meta, berr := s.deps.Blobs.Put(ctx, bytes.NewReader(scrubbed), blob.PutOptions{Class: blob.ClassLog}); berr == nil {
				res.LogBlobSHA256 = meta.SHA256
				_ = s.store.Tx(ctx, func(w *store.Writer) error {
					return s.deps.Blobs.AddRef(ctx, w, meta.SHA256)
				})
			}
		}
	}

	// 10. Download and store artifacts into internal/blob.
	downloaded, aerr := drv.Artifacts(ctx, drvCfg, runRef)
	if aerr != nil {
		s.logger.Warn("cloudrunner: download job artifacts failed", "job_id", job.JobID, "run_id", runRef.RunID, "err", scrubSecret(aerr.Error(), rawToken))
	} else if len(downloaded) > 0 && s.deps.Blobs != nil {
		for _, item := range downloaded {
			meta, berr := s.deps.Blobs.Put(ctx, bytes.NewReader(item.Data), blob.PutOptions{Class: blob.ClassArtifact})
			if berr != nil {
				s.logger.Warn("cloudrunner: store artifact blob failed", "job_id", job.JobID, "artifact", item.Name, "err", berr)
				continue
			}
			_ = s.store.Tx(ctx, func(w *store.Writer) error {
				return s.deps.Blobs.AddRef(ctx, w, meta.SHA256)
			})
			res.Artifacts = append(res.Artifacts, buildq.Artifact{
				Name:           item.Name,
				SHA256:         meta.SHA256,
				SizeBytes:      meta.Size,
				RetentionClass: blob.ClassArtifact,
			})
		}
	}

	// 11. Record billed cloud runner minutes in usage ledger & check spend cap.
	var billedMinutes int64
	if res.RunSeconds > 0 {
		billedMinutes = (res.RunSeconds + 59) / 60
	} else if finalStatus.Conclusion != "cancelled" {
		billedMinutes = 1
	}
	res.BilledMinutes = billedMinutes
	if billedMinutes > 0 {
		if _, rerr := s.RecordRunnerMinutes(ctx, runner.ID, job.JobID, orgID, billedMinutes); rerr != nil {
			s.logger.Warn("cloudrunner: record cloud runner minutes failed", "job_id", job.JobID, "runner_id", runner.ID, "err", rerr)
		}
	}

	// 12. Map terminal workflow conclusion to buildq.FinishReport and raise alert on failure.
	var summary string
	var metricResult string
	switch finalStatus.Conclusion {
	case "success":
		res.State = buildq.StateSucceeded
		res.ExitCode = 0
		summary = fmt.Sprintf("Succeeded on %s (%d s)", runner.RouteLabel(), res.RunSeconds)
		metricResult = "succeeded"
	case "cancelled":
		res.State = buildq.StateCancelled
		res.ExitCode = -1
		res.EndReason = buildq.EndReasonCancelled
		summary = fmt.Sprintf("Cancelled on %s", runner.RouteLabel())
		metricResult = "cancelled"
	case "timed_out":
		res.State = buildq.StateTimedOut
		res.ExitCode = 124
		res.EndReason = buildq.EndReasonTimedOut
		summary = fmt.Sprintf("Timed out on %s", runner.RouteLabel())
		metricResult = "timed_out"
		s.raiseFailureAlert(ctx, runner, "job_timed_out", summary, job.JobID)
	default:
		res.State = buildq.StateFailed
		res.ExitCode = 1
		res.EndReason = EndReasonCloudJobFailed
		summary = fmt.Sprintf("Cloud runner %s failed (conclusion: %s)", runner.Name, finalStatus.Conclusion)
		metricResult = "failed"
		s.raiseFailureAlert(ctx, runner, "job_failed", summary, job.JobID)
	}

	if s.deps.Queue != nil {
		finished, ferr := s.deps.Queue.Finish(ctx, job.JobID, buildq.FinishReport{
			State:      res.State,
			ExitCode:   res.ExitCode,
			EndReason:  res.EndReason,
			Summary:    summary,
			DurationMs: res.RunSeconds * 1000,
			Artifacts:  res.Artifacts,
		})
		if ferr != nil {
			return res, fmt.Errorf("cloudrunner: finish build job %s: %w", job.JobID, ferr)
		}
		if finished != nil && finished.LogBlob != "" {
			res.LogBlobSHA256 = finished.LogBlob
		}
	}

	s.deps.Metrics.IncJob(runner.Name, metricResult)
	return res, nil
}

func (s *Service) failExecution(
	ctx context.Context,
	runner Runner,
	job *buildq.ClaimedJob,
	res ExecutionResult,
	alertReason, endReason, errMsg, rawToken string,
) (ExecutionResult, error) {
	safeErr := scrubSecret(errMsg, rawToken)
	res.State = buildq.StateFailed
	res.ExitCode = 1
	res.EndReason = endReason
	s.raiseFailureAlert(ctx, runner, alertReason, safeErr, job.JobID)
	s.deps.Metrics.IncJob(runner.Name, "failed")
	if s.deps.Queue != nil {
		_, _ = s.deps.Queue.Finish(ctx, job.JobID, buildq.FinishReport{
			State:     buildq.StateFailed,
			ExitCode:  1,
			EndReason: endReason,
			Summary:   fmt.Sprintf("Cloud runner %s could not run this job: %s", runner.Name, safeErr),
		})
	}
	return res, fmt.Errorf("cloudrunner: %s on %s: %s", alertReason, runner.Name, safeErr)
}

func (s *Service) timeoutExecution(
	ctx context.Context,
	runner Runner,
	job *buildq.ClaimedJob,
	res ExecutionResult,
	limit time.Duration,
) (ExecutionResult, error) {
	msg := fmt.Sprintf("cloud run exceeded timeout %s", limit)
	res.State = buildq.StateTimedOut
	res.ExitCode = 124
	res.EndReason = buildq.EndReasonTimedOut
	s.raiseFailureAlert(ctx, runner, "job_timed_out", msg, job.JobID)
	s.deps.Metrics.IncJob(runner.Name, "timed_out")
	if s.deps.Queue != nil {
		_, _ = s.deps.Queue.Finish(context.Background(), job.JobID, buildq.FinishReport{
			State:     buildq.StateTimedOut,
			ExitCode:  124,
			EndReason: buildq.EndReasonTimedOut,
			Summary:   fmt.Sprintf("Timed out on %s (%s)", runner.RouteLabel(), limit),
		})
	}
	return res, fmt.Errorf("cloudrunner: %s", msg)
}

func (s *Service) pushCloudRefViaOutbox(
	ctx context.Context,
	runner Runner,
	job *buildq.ClaimedJob,
	projectID, sourceRepo, remoteRef string,
) (PushRefResult, error) {
	pushReq := PushRefRequest{
		JobID:      job.JobID,
		ProjectID:  projectID,
		Repository: sourceRepo,
		RepoPath:   job.RepoPath,
		SrcCommit:  job.SrcCommit,
		Patch:      job.Patch,
		RemoteRef:  remoteRef,
	}

	if s.deps.Outbox == nil {
		if s.deps.GitPusher == nil {
			return PushRefResult{RemoteRef: remoteRef, CommitSHA: job.SrcCommit}, nil
		}
		return s.deps.GitPusher.PushJobRef(ctx, pushReq)
	}

	payloadJSON, err := json.Marshal(map[string]any{
		"job_id":     job.JobID,
		"runner_id":  runner.ID,
		"repository": sourceRepo,
		"remote_ref": remoteRef,
		"src_commit": job.SrcCommit,
		"has_patch":  len(job.Patch) > 0,
	})
	if err != nil {
		return PushRefResult{}, fmt.Errorf("encode outbox payload: %w", err)
	}

	var se outbox.SideEffect
	var alreadyConfirmed bool
	planErr := s.store.Tx(ctx, func(w *store.Writer) error {
		planned, perr := s.deps.Outbox.Plan(ctx, w, outbox.PlanRequest{
			OriginKind:     "build_job",
			OriginID:       job.JobID,
			InitiatorID:    "system",
			Kind:           outbox.KindGitPush,
			Target:         "cloud_ref:" + sourceRepo,
			IdemKey:        fmt.Sprintf("cloud_ref:%s:%s", job.JobID, runner.ID),
			Payload:        payloadJSON,
			ManualDispatch: true,
		})
		if errors.Is(perr, outbox.ErrDuplicateIdemKey) {
			se = planned
			if planned.State == outbox.StateConfirmed {
				alreadyConfirmed = true
				return nil
			}
			// Never auto-replay an Uncertain or Executing external side effect (R11, C19).
			return fmt.Errorf("outbox intent %s already exists in state %s (no automatic replay)", planned.ID, planned.State)
		}
		if perr != nil {
			return perr
		}
		se = planned
		return nil
	})
	if planErr != nil {
		return PushRefResult{}, planErr
	}
	if alreadyConfirmed {
		return PushRefResult{RemoteRef: remoteRef, CommitSHA: job.SrcCommit, Summary: se.Result}, nil
	}

	if _, err := s.deps.Outbox.BeginExecute(ctx, se.ID); err != nil {
		return PushRefResult{}, fmt.Errorf("begin outbox git push %s: %w", se.ID, err)
	}

	var pushRes PushRefResult
	if s.deps.GitPusher != nil {
		var perr error
		pushRes, perr = s.deps.GitPusher.PushJobRef(ctx, pushReq)
		if perr != nil {
			if errors.Is(perr, context.DeadlineExceeded) || errors.Is(perr, context.Canceled) {
				_, _ = s.deps.Outbox.MarkUncertain(context.Background(), se.ID, perr.Error())
			} else {
				_, _ = s.deps.Outbox.Fail(context.Background(), se.ID, perr.Error())
			}
			return PushRefResult{}, perr
		}
	} else {
		pushRes = PushRefResult{
			RemoteRef: remoteRef,
			CommitSHA: job.SrcCommit,
			Summary:   fmt.Sprintf("recorded cloud ref %s", remoteRef),
		}
	}

	summary := pushRes.Summary
	if summary == "" {
		summary = fmt.Sprintf("pushed %s (%s)", pushRes.RemoteRef, pushRes.CommitSHA)
	}
	if _, cerr := s.deps.Outbox.Confirm(ctx, se.ID, summary); cerr != nil {
		s.logger.Warn("cloudrunner: confirm outbox git push failed", "side_effect_id", se.ID, "err", cerr)
	}
	return pushRes, nil
}

func (s *Service) lookupJobContext(ctx context.Context, jobID string) (projectID, orgID, repo string) {
	_ = s.store.Read(ctx, func(rd *store.Reader) error {
		var pid, oid, rurl string
		err := rd.QueryRowContext(ctx, `
			SELECT COALESCE(j.project_id, ''), COALESCE(p.org_id, ''),
			       COALESCE((SELECT r.remote_url FROM repository r WHERE r.project_id = j.project_id ORDER BY r.id LIMIT 1), '')
			FROM build_job j
			LEFT JOIN project p ON p.id = j.project_id
			WHERE j.id = ?`, jobID,
		).Scan(&pid, &oid, &rurl)
		if err == nil {
			projectID = pid
			orgID = oid
			repo = rurl
		}
		return nil
	})
	return projectID, orgID, repo
}
