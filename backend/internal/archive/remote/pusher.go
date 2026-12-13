package remote

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// RegisterSchedules wires the nightly archive remote push (`archive_remote_push`) and
// hourly lag check (`archive_lag_check`) into the C20 scheduler (Master Plan C20, C22).
func (s *Service) RegisterSchedules(reg ScheduleRegistrar) error {
	if err := reg.RegisterHandler(scheduler.JobArchiveRemotePush, func(ctx context.Context, _ scheduler.RunContext) error {
		results, err := s.PushAll(ctx)
		if err != nil {
			return err
		}
		for _, r := range results {
			if r.Error != "" {
				return fmt.Errorf("archive/remote: push %s failed: %s", r.ProjectID, r.Error)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("archive/remote: register %s: %w", scheduler.JobArchiveRemotePush, err)
	}
	if err := reg.RegisterHandler(scheduler.JobArchiveLagCheck, func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.CheckLag(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("archive/remote: register %s: %w", scheduler.JobArchiveLagCheck, err)
	}
	return nil
}

// MarkArchiveCommit records that projectID has an unpushed local stage archive commit at commitAt
// (preserving any earlier oldest_unpushed_at timestamp already recorded).
func (s *Service) MarkArchiveCommit(ctx context.Context, projectID string, commitAt time.Time) error {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return newError(ErrInvalidArgument, "project_id is required", nil)
	}
	ts := commitAt.UTC().UnixMilli()
	if commitAt.IsZero() {
		ts = s.now().UTC().UnixMilli()
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO archive_push_state (project_id, oldest_unpushed_at, consecutive_failures)
			VALUES (?, ?, 0)
			ON CONFLICT(project_id) DO UPDATE SET
				oldest_unpushed_at = CASE
					WHEN archive_push_state.oldest_unpushed_at IS NULL THEN excluded.oldest_unpushed_at
					WHEN excluded.oldest_unpushed_at < archive_push_state.oldest_unpushed_at THEN excluded.oldest_unpushed_at
					ELSE archive_push_state.oldest_unpushed_at
				END`,
			projectID, ts,
		)
		return err
	})
}

// PushProject pushes one project's local stage archive repository (`$GH/archive/<project>.git`)
// to the configured Git archive remote in either `repo_per_project` or `single_repo` layout.
//
// Invariants (Master Plan 11.7, 12.7, C22):
//   - Fast-forward only: never uses `--force` and never prunes or deletes any remote archive ref.
//   - Serialized per project.
//   - Push failures raise `archive_push_failed` via AlertRaiser (critical if remote diverged, warning otherwise).
//   - Next successful push updates `last_push_at`, recalculates `lag_seconds`, resolves `archive_push_failed`,
//     and resolves `archive_lag` when overall lag drops within threshold.
func (s *Service) PushProject(ctx context.Context, in PushProjectInput) (PushResult, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	if projectID == "" {
		return PushResult{}, newError(ErrInvalidArgument, "project_id is required", nil)
	}
	actor := strings.TrimSpace(in.Actor)
	if actor == "" {
		actor = "system"
	}

	unlock := s.lockProject(projectID)
	defer unlock()

	rem, err := s.Get(ctx)
	if err != nil {
		return PushResult{}, err
	}
	if rem == nil {
		return PushResult{}, newError(ErrNotFound, "archive remote is not configured", nil)
	}

	slug := strings.TrimSpace(in.ProjectSlug)
	if slug == "" {
		slug = s.resolveProjectSlug(ctx, projectID)
	}

	localRepo, err := s.resolveLocalArchiveRepo(projectID, slug, in.LocalRepoPath)
	if err != nil {
		return PushResult{}, err
	}

	targetURL := rem.URL
	targetBranch := ""
	if rem.Layout == LayoutRepoPerProject {
		targetURL = ExpandRepoURL(rem.URL, slug)
	} else {
		targetBranch = ExpandBranch(rem.BranchTemplate, slug)
	}

	res := PushResult{
		ProjectID: projectID,
		RemoteURL: targetURL,
		Branch:    targetBranch,
	}

	var secret secrets.Secret
	if rem.SecretRef != "" {
		secret, err = s.loadSecret(ctx, rem.SecretRef)
		if err != nil {
			return s.recordPushFailure(ctx, actor, rem, res, false, err.Error()), err
		}
		defer secret.Zero()
	}

	// Read current HEAD commit of the local archive repository.
	headSHA, err := s.runGit(ctx, localRepo, nil, secret, "rev-parse", "HEAD")
	if err != nil {
		return s.recordPushFailure(ctx, actor, rem, res, false, "read local archive HEAD: "+err.Error()), err
	}
	res.CommitSHA = strings.TrimSpace(headSHA)

	// Prepare secure auth env with pinned host key (when SSH).
	knownHostsLine := ""
	if rem.AuthKind == AuthSSHDeployKey && strings.TrimSpace(rem.HostKeyPin) != "" {
		if parsed, perr := parseGitURL(targetURL); perr == nil && !parsed.IsLocal {
			if kh, ok := formatKnownHostsFromPin(parsed.Host, parsed.Port, rem.HostKeyPin); ok {
				knownHostsLine = kh
			}
		}
	}
	ae, err := s.prepareGitAuth(rem.AuthKind, secret, knownHostsLine)
	if err != nil {
		return s.recordPushFailure(ctx, actor, rem, res, false, "prepare git auth: "+err.Error()), err
	}
	defer ae.cleanup()

	// Fast-forward-only push (NEVER --force, NEVER --prune).
	var pushOut string
	var pushErr error
	if rem.Layout == LayoutRepoPerProject {
		args := []string{"push", targetURL, "refs/heads/*:refs/heads/*"}
		if tagsOut, terr := s.runGit(ctx, localRepo, nil, secret, "tag", "-l"); terr == nil && strings.TrimSpace(tagsOut) != "" {
			args = append(args, "refs/tags/*:refs/tags/*")
		}
		pushOut, pushErr = s.runGit(ctx, localRepo, ae, secret, args...)
	} else {
		pushOut, pushErr = s.runGit(ctx, localRepo, ae, secret, "push", targetURL, "HEAD:refs/heads/"+targetBranch)
	}

	if pushErr != nil {
		diverged := isDivergedPushError(pushOut + " " + pushErr.Error())
		errMsg := secrets.ScrubString(pushErr.Error(), secret)
		if diverged {
			errMsg = fmt.Sprintf("%s: %s", ErrArchiveRemoteDiverged.Error(), errMsg)
			pushErr = fmt.Errorf("%w: %s", ErrArchiveRemoteDiverged, errMsg)
		}
		return s.recordPushFailure(ctx, actor, rem, res, diverged, errMsg), pushErr
	}

	// Push succeeded: clear unpushed state for this project, recompute overall lag, clear alerts.
	nowMs := s.now().UTC().UnixMilli()
	var (
		overallLag int64
		nextStatus = StatusOK
		anyFailing bool
	)

	txErr := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO archive_push_state (
				project_id, last_pushed_commit, last_push_at, oldest_unpushed_at, consecutive_failures, last_error
			) VALUES (?, ?, ?, NULL, 0, NULL)
			ON CONFLICT(project_id) DO UPDATE SET
				last_pushed_commit = excluded.last_pushed_commit,
				last_push_at = excluded.last_push_at,
				oldest_unpushed_at = NULL,
				consecutive_failures = 0,
				last_error = NULL`,
			projectID, res.CommitSHA, nowMs,
		)
		if err != nil {
			return fmt.Errorf("archive/remote: update archive_push_state: %w", err)
		}

		overallLag, anyFailing, err = computeAggregatePushState(ctx, w, nowMs)
		if err != nil {
			return err
		}
		if anyFailing {
			nextStatus = StatusFailing
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE archive_remote
			   SET last_push_at = ?, lag_seconds = ?, status = ?, updated_at = ?
			 WHERE id = 1`,
			nowMs, overallLag, string(nextStatus), nowMs,
		); err != nil {
			return fmt.Errorf("archive/remote: update archive_remote push status: %w", err)
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditArchivePushed,
			Target: projectID,
			Details: map[string]any{
				"project_id":  projectID,
				"layout":      string(rem.Layout),
				"branch":      targetBranch,
				"commit_sha":  res.CommitSHA,
				"lag_seconds": overallLag,
			},
		}); err != nil {
			return err
		}
		return s.appendStorageStatusTx(ctx, w, nextStatus, &nowMs, &overallLag)
	})
	if txErr != nil {
		return res, txErr
	}

	if s.audit != nil {
		if _, isTx := s.audit.(TxAuditSink); !isTx {
			s.recordAuditBestEffort(ctx, AuditEvent{
				Actor:  actor,
				Action: AuditArchivePushed,
				Target: projectID,
				Details: map[string]any{
					"project_id":  projectID,
					"layout":      string(rem.Layout),
					"branch":      targetBranch,
					"commit_sha":  res.CommitSHA,
					"lag_seconds": overallLag,
				},
			})
		}
	}

	res.PushedAt = nowMs
	res.LagSeconds = overallLag

	if s.metrics != nil {
		s.metrics.IncPush("ok")
		s.metrics.SetLagSeconds(float64(overallLag))
	}

	// Resolve archive_push_failed for this project and clear archive_lag once lag is back in bounds.
	s.clearAlertBestEffort(ctx, AlertKindArchivePushFailed+":"+projectID)
	if time.Duration(overallLag)*time.Second <= s.lagAlertAfter {
		s.clearAlertBestEffort(ctx, AlertKindArchiveLag)
	}
	return res, nil
}

func (s *Service) recordPushFailure(ctx context.Context, actor string, rem *Remote, res PushResult, diverged bool, errMsg string) PushResult {
	nowMs := s.now().UTC().UnixMilli()
	var overallLag int64

	txErr := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO archive_push_state (
				project_id, oldest_unpushed_at, consecutive_failures, last_error
			) VALUES (?, ?, 1, ?)
			ON CONFLICT(project_id) DO UPDATE SET
				oldest_unpushed_at = COALESCE(archive_push_state.oldest_unpushed_at, excluded.oldest_unpushed_at),
				consecutive_failures = archive_push_state.consecutive_failures + 1,
				last_error = excluded.last_error`,
			res.ProjectID, nowMs, errMsg,
		)
		if err != nil {
			return fmt.Errorf("archive/remote: record push failure state: %w", err)
		}

		overallLag, _, err = computeAggregatePushState(ctx, w, nowMs)
		if err != nil {
			return err
		}

		if _, err := w.ExecContext(ctx, `
			UPDATE archive_remote
			   SET lag_seconds = ?, status = 'failing', updated_at = ?
			 WHERE id = 1`,
			overallLag, nowMs,
		); err != nil {
			return fmt.Errorf("archive/remote: set status failing: %w", err)
		}

		if err := s.recordAuditTx(ctx, w, AuditEvent{
			Actor:  actor,
			Action: AuditArchivePushFailed,
			Target: res.ProjectID,
			Details: map[string]any{
				"project_id":  res.ProjectID,
				"layout":      string(rem.Layout),
				"branch":      res.Branch,
				"diverged":    diverged,
				"lag_seconds": overallLag,
				"error":       errMsg,
			},
		}); err != nil {
			return err
		}
		return s.appendStorageStatusTx(ctx, w, StatusFailing, rem.LastPushAt, &overallLag)
	})
	if txErr != nil {
		s.logger.Warn("archive/remote: record push failure tx failed", "project_id", res.ProjectID, "err", txErr)
	} else if s.audit != nil {
		if _, isTx := s.audit.(TxAuditSink); !isTx {
			s.recordAuditBestEffort(ctx, AuditEvent{
				Actor:  actor,
				Action: AuditArchivePushFailed,
				Target: res.ProjectID,
				Details: map[string]any{
					"project_id":  res.ProjectID,
					"layout":      string(rem.Layout),
					"diverged":    diverged,
					"lag_seconds": overallLag,
					"error":       errMsg,
				},
			})
		}
	}

	severity := "warning"
	detail := map[string]any{
		"project_id": res.ProjectID,
		"remote_url": res.RemoteURL,
		"error":      errMsg,
	}
	if diverged {
		severity = "critical"
		detail["reason"] = ErrArchiveRemoteDiverged.Error()
	}

	s.raiseAlertBestEffort(ctx, Alert{
		Kind:       AlertKindArchivePushFailed,
		Severity:   severity,
		Source:     "archive/remote",
		SubjectRef: res.ProjectID,
		DedupeKey:  AlertKindArchivePushFailed + ":" + res.ProjectID,
		Detail:     detail,
	})
	if s.metrics != nil {
		s.metrics.IncPush("failed")
		s.metrics.SetLagSeconds(float64(overallLag))
	}

	res.Diverged = diverged
	res.Error = errMsg
	res.LagSeconds = overallLag
	return res
}

// PushAll pushes every project that has a local stage archive repository under ArchiveDir.
func (s *Service) PushAll(ctx context.Context) ([]PushResult, error) {
	rem, err := s.Get(ctx)
	if err != nil {
		return nil, err
	}
	if rem == nil {
		return nil, nil
	}

	type projEntry struct {
		id   string
		name string
	}
	var projects []projEntry
	err = s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `SELECT id, COALESCE(name, '') FROM project ORDER BY id ASC`)
		if qerr != nil {
			return qerr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var p projEntry
			if serr := rows.Scan(&p.id, &p.name); serr != nil {
				return serr
			}
			projects = append(projects, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	var results []PushResult
	for _, p := range projects {
		slug := ProjectSlug(p.name)
		if p.name == "" {
			slug = ProjectSlug(p.id)
		}
		repoPath, rerr := s.resolveLocalArchiveRepo(p.id, slug, "")
		if rerr != nil {
			// Project has no local stage archive repository yet; skip cleanly.
			continue
		}
		pr, _ := s.PushProject(ctx, PushProjectInput{
			ProjectID:     p.id,
			ProjectSlug:   slug,
			LocalRepoPath: repoPath,
			Actor:         "system",
		})
		results = append(results, pr)
	}
	return results, nil
}

// CheckLag inspects `archive_push_state` against the current clock, updates `archive_remote.lag_seconds`
// and `guild_archive_lag_seconds`, and raises `archive_lag` through AlertRaiser whenever unpushed
// stage archive commits are older than LagAlertAfter (default 24 h; critical over 72 h).
func (s *Service) CheckLag(ctx context.Context) (LagReport, error) {
	rem, err := s.Get(ctx)
	if err != nil {
		return LagReport{}, err
	}
	if rem == nil {
		return LagReport{Configured: false}, nil
	}

	nowMs := s.now().UTC().UnixMilli()
	var (
		oldestMs      sql.NullInt64
		unpushedCount int
	)
	err = s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT MIN(oldest_unpushed_at), COUNT(*)
			  FROM archive_push_state
			 WHERE oldest_unpushed_at IS NOT NULL`).Scan(&oldestMs, &unpushedCount)
	})
	if err != nil {
		return LagReport{}, fmt.Errorf("archive/remote: query archive lag: %w", err)
	}

	var lagSeconds int64
	var oldestPtr *int64
	if oldestMs.Valid {
		v := oldestMs.Int64
		oldestPtr = &v
		if nowMs > v {
			lagSeconds = (nowMs - v) / 1000
		}
	}

	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, uerr := w.ExecContext(ctx, `
			UPDATE archive_remote SET lag_seconds = ?, updated_at = ? WHERE id = 1`,
			lagSeconds, nowMs,
		)
		return uerr
	}); err != nil {
		return LagReport{}, fmt.Errorf("archive/remote: persist lag_seconds: %w", err)
	}

	if s.metrics != nil {
		s.metrics.SetLagSeconds(float64(lagSeconds))
	}

	report := LagReport{
		Configured:       true,
		LagSeconds:       lagSeconds,
		UnpushedProjects: unpushedCount,
		OldestUnpushedAt: oldestPtr,
	}

	lagDur := time.Duration(lagSeconds) * time.Second
	if lagDur > s.lagAlertAfter {
		sev := "warning"
		if lagDur > s.lagCriticalAfter {
			sev = "critical"
		}
		s.raiseAlertBestEffort(ctx, Alert{
			Kind:       AlertKindArchiveLag,
			Severity:   sev,
			Source:     "archive/remote",
			SubjectRef: "archive_remote",
			DedupeKey:  AlertKindArchiveLag,
			Detail: map[string]any{
				"lag_seconds":       lagSeconds,
				"lag_hours":         lagSeconds / 3600,
				"unpushed_projects": unpushedCount,
				"remote_url":        rem.URL,
			},
		})
		report.AlertRaised = true
		report.AlertSeverity = sev
	} else {
		s.clearAlertBestEffort(ctx, AlertKindArchiveLag)
		report.AlertCleared = true
	}
	return report, nil
}

func computeAggregatePushState(ctx context.Context, q queryRower, nowMs int64) (lagSeconds int64, anyFailing bool, err error) {
	var (
		oldestMs  sql.NullInt64
		failCount int
	)
	err = q.QueryRowContext(ctx, `
		SELECT MIN(oldest_unpushed_at),
		       SUM(CASE WHEN consecutive_failures > 0 THEN 1 ELSE 0 END)
		  FROM archive_push_state`).Scan(&oldestMs, &failCount)
	if err != nil {
		return 0, false, fmt.Errorf("archive/remote: compute aggregate push state: %w", err)
	}
	if oldestMs.Valid && nowMs > oldestMs.Int64 {
		lagSeconds = (nowMs - oldestMs.Int64) / 1000
	}
	return lagSeconds, failCount > 0, nil
}

func (s *Service) resolveProjectSlug(ctx context.Context, projectID string) string {
	var name string
	_ = s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT COALESCE(name, '') FROM project WHERE id = ?`, projectID).Scan(&name)
	})
	if strings.TrimSpace(name) != "" {
		return ProjectSlug(name)
	}
	return ProjectSlug(projectID)
}

func (s *Service) resolveLocalArchiveRepo(projectID, slug, explicitPath string) (string, error) {
	if p := strings.TrimSpace(explicitPath); p != "" {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("archive/remote: local archive repo %q not found", p)
	}
	if s.archiveDir == "" {
		return "", fmt.Errorf("archive/remote: archive directory not configured")
	}
	candidates := []string{
		filepath.Join(s.archiveDir, slug+".git"),
		filepath.Join(s.archiveDir, projectID+".git"),
		filepath.Join(s.archiveDir, slug),
		filepath.Join(s.archiveDir, projectID),
	}
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && fi.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("archive/remote: local archive repo for project %q not found under %s", projectID, s.archiveDir)
}

func (s *Service) lockProject(projectID string) func() {
	s.projMuMap.Lock()
	mu, ok := s.projLocks[projectID]
	if !ok {
		mu = &sync.Mutex{}
		s.projLocks[projectID] = mu
	}
	s.projMuMap.Unlock()
	mu.Lock()
	return mu.Unlock
}

func isDivergedPushError(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "non-fast-forward") ||
		strings.Contains(lower, "fetch first") ||
		(strings.Contains(lower, "[rejected]") && !strings.Contains(lower, "permission denied") && !strings.Contains(lower, "hook declined"))
}
