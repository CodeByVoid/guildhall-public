package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// BackupRefPrefix is the dedicated remote ref namespace for nightly unpushed thread branch
// backups (Master Plan 11.7, C10, Dev Plan §3.4 git). Backup pushes NEVER touch refs/heads/*.
const BackupRefPrefix = "refs/guildhall/backup/"

// BackupRefName validates threadKey and returns the canonical remote backup ref
// `refs/guildhall/backup/<thread>`.
func BackupRefName(threadKey string) (string, error) {
	key := strings.TrimSpace(threadKey)
	if !turnIDPattern.MatchString(key) {
		return "", fmt.Errorf("%w: invalid thread key %q for backup ref", ErrInvalidArgument, threadKey)
	}
	return BackupRefPrefix + key, nil
}

// UnpushedBranch describes a local thread branch that has commits not yet pushed to any remote ref
// and not yet backed up at its current tip under `refs/guildhall/backup/<thread>`.
type UnpushedBranch struct {
	RepositoryID string
	ThreadID     string
	Branch       string
	HeadSHA      string
	BackupRef    string
}

// BackupPushPayload is the JSON payload stored in an outbox `git.backup_push` side_effect row.
type BackupPushPayload struct {
	RepositoryID string `json:"repository_id"`
	ThreadID     string `json:"thread_id"`
	Branch       string `json:"branch"`
	HeadSHA      string `json:"head_sha,omitempty"`
	RemoteName   string `json:"remote_name,omitempty"`
	GitHubRepo   string `json:"github_repo,omitempty"`
}

// PlanBackupPushRequest plans a `git.backup_push` outbox side effect inside a SQLite transaction.
type PlanBackupPushRequest struct {
	OriginKind     string
	OriginID       string
	RepositoryID   string
	ThreadID       string
	Branch         string
	HeadSHA        string
	RemoteName     string
	GitHubRepo     string
	IdemKey        string
	ManualDispatch bool
}

// BackupPushItem summarizes one unpushed branch processed during PushUnpushedBackupRefs.
type BackupPushItem struct {
	RepositoryID string
	ThreadID     string
	Branch       string
	HeadSHA      string
	BackupRef    string
	SideEffectID string
	Summary      string
}

// BackupPushReport summarizes one nightly or on-demand backup ref push pass.
type BackupPushReport struct {
	Found  int
	Pushed []BackupPushItem
}

// FindUnpushedThreadBranches scans all registered bare repository mirrors and identifies local
// thread branches with unpushed commits whose current tip is not yet backed up under
// `refs/guildhall/backup/<thread>`. Default/main branches are never included.
func (s *Service) FindUnpushedThreadBranches(ctx context.Context) ([]UnpushedBranch, error) {
	repos, err := s.ListRepositories(ctx, "")
	if err != nil {
		return nil, err
	}

	// Collect thread_id -> branch mappings from SQLite `thread` table.
	type threadBranch struct {
		threadID string
		repoID   string
		branch   string
	}
	var dbThreads []threadBranch
	if err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, qerr := r.QueryContext(ctx, `
			SELECT id, COALESCE(repository_id, ''), COALESCE(branch, '')
			FROM thread
			WHERE repository_id IS NOT NULL AND repository_id <> ''
			  AND branch IS NOT NULL AND branch <> ''
			ORDER BY id`)
		if qerr != nil {
			return fmt.Errorf("git: list thread branches for backup: %w", qerr)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var tb threadBranch
			if serr := rows.Scan(&tb.threadID, &tb.repoID, &tb.branch); serr != nil {
				return fmt.Errorf("git: scan thread branch: %w", serr)
			}
			dbThreads = append(dbThreads, tb)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}

	// Index (repoID, branch) -> threadID from SQLite and active in-memory worktrees.
	branchToThread := make(map[string]map[string]string) // repoID -> branch -> threadID
	addMapping := func(repoID, branch, threadID string) {
		if repoID == "" || branch == "" || threadID == "" {
			return
		}
		if branchToThread[repoID] == nil {
			branchToThread[repoID] = make(map[string]string)
		}
		if _, exists := branchToThread[repoID][branch]; !exists {
			branchToThread[repoID][branch] = threadID
		}
	}
	for _, tb := range dbThreads {
		addMapping(tb.repoID, tb.branch, tb.threadID)
	}
	for _, wt := range s.ActiveWorktrees() {
		addMapping(wt.RepositoryID, wt.Branch, wt.ThreadID)
	}

	var out []UnpushedBranch
	for _, repo := range repos {
		if repo.BarePath == "" {
			continue
		}
		// Candidate branches: all mapped thread branches for this repo plus any local `refs/heads/gh/*`.
		candidates := make(map[string]string) // branch -> threadKey
		for b, tid := range branchToThread[repo.ID] {
			candidates[b] = tid
		}

		if refsOut, rerr := s.runGitUnbounded(ctx, repo.BarePath,
			"for-each-ref", "--format=%(refname:short)", "refs/heads/gh/"); rerr == nil {
			for _, line := range strings.Split(strings.TrimSpace(refsOut), "\n") {
				b := strings.TrimSpace(line)
				if b == "" {
					continue
				}
				if _, mapped := candidates[b]; !mapped {
					if slug := SanitizeSlug(strings.ReplaceAll(b, "/", "-")); slug != "" {
						candidates[b] = slug
					}
				}
			}
		}

		branches := make([]string, 0, len(candidates))
		for b := range candidates {
			branches = append(branches, b)
		}
		sort.Strings(branches)

		for _, branch := range branches {
			// Safety guard: never back up default/main/master branches.
			if isProtectedDefaultBranch(repo, branch) {
				continue
			}
			localRef := "refs/heads/" + branch
			headOut, rerr := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", "--quiet", localRef)
			if rerr != nil {
				continue
			}
			headSHA := strings.TrimSpace(headOut)
			if headSHA == "" {
				continue
			}

			// Skip if HEAD is already reachable from any remote branch ref on origin.
			if s.isReachableFromRemote(ctx, repo.BarePath, "origin", headSHA) {
				continue
			}

			threadKey := candidates[branch]
			backupRef, berr := BackupRefName(threadKey)
			if berr != nil {
				continue
			}

			// Skip if our local backup ref already points to this exact commit SHA.
			if existingOut, bErr := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", "--quiet", backupRef); bErr == nil {
				if strings.TrimSpace(existingOut) == headSHA {
					continue
				}
			}

			out = append(out, UnpushedBranch{
				RepositoryID: repo.ID,
				ThreadID:     threadKey,
				Branch:       branch,
				HeadSHA:      headSHA,
				BackupRef:    backupRef,
			})
		}
	}
	return out, nil
}

// PlanBackupPush writes a `git.backup_push` outbox side_effect row atomically inside w.
func (s *Service) PlanBackupPush(ctx context.Context, w *store.Writer, req PlanBackupPushRequest) (outbox.SideEffect, error) {
	eng := s.outboxEngine()
	if eng == nil {
		return outbox.SideEffect{}, fmt.Errorf("%w: outbox engine is not configured", ErrInvalidArgument)
	}
	repoID := strings.TrimSpace(req.RepositoryID)
	threadID := strings.TrimSpace(req.ThreadID)
	branch := strings.TrimSpace(req.Branch)
	if repoID == "" || threadID == "" || branch == "" {
		return outbox.SideEffect{}, fmt.Errorf("%w: RepositoryID, ThreadID, and Branch are required", ErrInvalidArgument)
	}
	if _, err := BackupRefName(threadID); err != nil {
		return outbox.SideEffect{}, err
	}

	payload := BackupPushPayload{
		RepositoryID: repoID,
		ThreadID:     threadID,
		Branch:       branch,
		HeadSHA:      strings.TrimSpace(req.HeadSHA),
		RemoteName:   strings.TrimSpace(req.RemoteName),
		GitHubRepo:   strings.TrimSpace(req.GitHubRepo),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("git: marshal git.backup_push payload: %w", err)
	}

	idemKey := strings.TrimSpace(req.IdemKey)
	if idemKey == "" && payload.HeadSHA != "" {
		idemKey = fmt.Sprintf("git.backup_push:%s:%s:%s", repoID, threadID, payload.HeadSHA)
	}

	return eng.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:     defaultString(req.OriginKind, "system"),
		OriginID:       defaultString(req.OriginID, "backup_refs:"+threadID),
		ThreadID:       threadID,
		InitiatorID:    "guildhall-hub",
		Kind:           outbox.KindGitBackupPush,
		Target:         RepoTarget(repoID),
		IdemKey:        idemKey,
		Payload:        raw,
		ManualDispatch: req.ManualDispatch,
	})
}

// ExecuteBackupPush implements the outbox Executor for `git.backup_push` (Master Plan 11.7, C10):
// pushes the unpushed thread branch commit strictly to `refs/guildhall/backup/<thread>` on the
// remote without touching main or PR branches, updates the local mirror backup ref, and emits
// `git.backup_push` audit.
func (s *Service) ExecuteBackupPush(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var payload BackupPushPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("git.backup_push: decode payload: %w", err)}
	}
	payload.RepositoryID = strings.TrimSpace(payload.RepositoryID)
	payload.ThreadID = strings.TrimSpace(payload.ThreadID)
	payload.Branch = strings.TrimSpace(payload.Branch)
	if payload.RepositoryID == "" || payload.ThreadID == "" || payload.Branch == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("%w: repository_id, thread_id, and branch are required", ErrInvalidArgument),
		}
	}

	backupRef, err := BackupRefName(payload.ThreadID)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	remoteName := defaultString(payload.RemoteName, "origin")

	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	if isProtectedDefaultBranch(repo, payload.Branch) {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("%w: refusing to backup default branch %q", ErrInvalidArgument, payload.Branch),
		}
	}

	targetObj := strings.TrimSpace(payload.HeadSHA)
	if targetObj == "" {
		targetObj = "refs/heads/" + payload.Branch
	}
	resolvedOut, err := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", targetObj+"^{commit}")
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("git.backup_push: resolve commit %s: %w", targetObj, err),
		}
	}
	headSHA := strings.TrimSpace(resolvedOut)

	var handout tokens.GitHubHandout
	owner, repoName, hasGH := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if s.tokens != nil && (hasGH || isHTTPRemote(repo.RemoteURL)) {
		if !hasGH {
			return outbox.ExecResult{}, &outbox.PermanentError{
				Err: fmt.Errorf("%w: cannot resolve GitHub owner/repo for backup push on %s", ErrInvalidArgument, repo.ID),
			}
		}
		h, merr := s.mintGitHubToken(ctx, tokens.PurposePush, owner, repoName, "guildhall-hub")
		if merr != nil {
			return outbox.ExecResult{}, classifyTokenError(merr)
		}
		handout = h
		defer handout.Zero()
	}

	// Push strictly to refs/guildhall/backup/<thread> (never refs/heads/*).
	refspec := "+" + headSHA + ":" + backupRef
	if err := s.runAuthenticatedGitPush(ctx, repo.BarePath, remoteName, repo.RemoteURL, refspec, handout.Token); err != nil {
		return outbox.ExecResult{}, err
	}

	// Record local mirror ref so cleanup/worktree guards (IsCleanAndPushed) recognize the commit is backed up
	// and subsequent nightly passes skip pushing until new local commits arrive.
	if _, err := s.runGitUnbounded(ctx, repo.BarePath, "update-ref", backupRef, headSHA); err != nil {
		s.log.Warn("git.backup_push: failed to update local backup ref", "ref", backupRef, "err", err)
	}

	s.metrics.IncPush("backup_ok")
	s.recordAudit(ctx, AuditEvent{
		Actor:  "guildhall-hub",
		Action: "git.backup_push",
		Target: repo.ID,
		Detail: map[string]any{
			"repository_id": repo.ID,
			"thread_id":     payload.ThreadID,
			"branch":        payload.Branch,
			"head_sha":      headSHA,
			"backup_ref":    backupRef,
			"remote":        remoteName,
		},
	})

	return outbox.ExecResult{
		Summary: fmt.Sprintf("backed up %s to %s (%s)", payload.Branch, backupRef, shortHash(headSHA)),
	}, nil
}

// CheckBackupPush implements the strictly read-only outbox Checker for `git.backup_push`.
func (s *Service) CheckBackupPush(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	var payload BackupPushPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("git.backup_push check: decode payload: %w", err)
	}
	backupRef, err := BackupRefName(payload.ThreadID)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	remoteName := defaultString(payload.RemoteName, "origin")

	wantSHA := strings.TrimSpace(payload.HeadSHA)
	if wantSHA == "" {
		if out, rerr := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", "refs/heads/"+payload.Branch); rerr == nil {
			wantSHA = strings.TrimSpace(out)
		}
	}

	var handout tokens.GitHubHandout
	owner, repoName, hasGH := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if s.tokens != nil && hasGH && isHTTPRemote(repo.RemoteURL) {
		h, merr := s.mintGitHubToken(ctx, tokens.PurposePush, owner, repoName, "guildhall-hub")
		if merr != nil {
			return outbox.CheckResult{}, merr
		}
		handout = h
		defer handout.Zero()
	}

	remoteSHA, err := s.lsRemoteRef(ctx, repo.BarePath, remoteName, repo.RemoteURL, backupRef, handout.Token)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	found := remoteSHA != "" && (wantSHA == "" || remoteSHA == wantSHA)
	summary := fmt.Sprintf("remote backup ref %s not at %s (remote=%q)", backupRef, shortHash(wantSHA), shortHash(remoteSHA))
	if found {
		summary = fmt.Sprintf("remote backup ref %s confirmed at %s", backupRef, shortHash(remoteSHA))
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        found,
		Summary:      summary,
		CheckedAt:    s.now().UnixMilli(),
	}, nil
}

// PushUnpushedBackupRefs discovers every unpushed local thread branch across all registered
// repositories and pushes each to `refs/guildhall/backup/<thread>` on its remote through the
// outbox (Master Plan 11.7, C10). Safe to call on-demand or from the nightly scheduler hook.
func (s *Service) PushUnpushedBackupRefs(ctx context.Context) (BackupPushReport, error) {
	unpushed, err := s.FindUnpushedThreadBranches(ctx)
	if err != nil {
		return BackupPushReport{}, err
	}
	report := BackupPushReport{Found: len(unpushed)}
	eng := s.outboxEngine()

	var errs []error
	for _, item := range unpushed {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}

		if eng != nil {
			idemKey := fmt.Sprintf("git.backup_push:%s:%s:%s", item.RepositoryID, item.ThreadID, item.HeadSHA)
			var se outbox.SideEffect
			planErr := s.store.Tx(ctx, func(w *store.Writer) error {
				var perr error
				se, perr = s.PlanBackupPush(ctx, w, PlanBackupPushRequest{
					OriginKind:     "system",
					OriginID:       "nightly_backup_refs:" + item.ThreadID,
					RepositoryID:   item.RepositoryID,
					ThreadID:       item.ThreadID,
					Branch:         item.Branch,
					HeadSHA:        item.HeadSHA,
					IdemKey:        idemKey,
					ManualDispatch: true,
				})
				return perr
			})
			if errors.Is(planErr, outbox.ErrDuplicateIdemKey) {
				existing, gerr := eng.GetByIdemKey(ctx, idemKey)
				if gerr != nil {
					errs = append(errs, fmt.Errorf("git: lookup existing backup intent %s: %w", idemKey, gerr))
					continue
				}
				if existing.State == outbox.StateConfirmed {
					// Already backed up at this exact SHA; ensure local ref mirrors it.
					if repo, rerr := s.GetRepository(ctx, item.RepositoryID); rerr == nil {
						_, _ = s.runGitUnbounded(ctx, repo.BarePath, "update-ref", item.BackupRef, item.HeadSHA)
					}
					continue
				}
				if existing.State != outbox.StatePlanned {
					// Uncertain/Executing/Failed/Discarded intents are never auto-replayed (§0.2 item 10).
					continue
				}
				se = existing
			} else if planErr != nil {
				errs = append(errs, fmt.Errorf("git: plan backup push %s/%s: %w", item.RepositoryID, item.ThreadID, planErr))
				continue
			}

			doneSE, execErr := eng.Execute(ctx, se.ID)
			if execErr != nil {
				errs = append(errs, fmt.Errorf("git: execute backup push %s/%s: %w", item.RepositoryID, item.ThreadID, execErr))
				continue
			}
			report.Pushed = append(report.Pushed, BackupPushItem{
				RepositoryID: item.RepositoryID,
				ThreadID:     item.ThreadID,
				Branch:       item.Branch,
				HeadSHA:      item.HeadSHA,
				BackupRef:    item.BackupRef,
				SideEffectID: doneSE.ID,
				Summary:      doneSE.Result,
			})
		} else {
			raw, merr := json.Marshal(BackupPushPayload{
				RepositoryID: item.RepositoryID,
				ThreadID:     item.ThreadID,
				Branch:       item.Branch,
				HeadSHA:      item.HeadSHA,
			})
			if merr != nil {
				errs = append(errs, merr)
				continue
			}
			res, execErr := s.ExecuteBackupPush(ctx, outbox.ExecRequest{Payload: raw})
			if execErr != nil {
				errs = append(errs, execErr)
				continue
			}
			report.Pushed = append(report.Pushed, BackupPushItem{
				RepositoryID: item.RepositoryID,
				ThreadID:     item.ThreadID,
				Branch:       item.Branch,
				HeadSHA:      item.HeadSHA,
				BackupRef:    item.BackupRef,
				Summary:      res.Summary,
			})
		}
	}

	return report, errors.Join(errs...)
}

// NightlyBackupRefsHandler returns a scheduler.Handler that pushes all unpushed local thread
// branches to `refs/guildhall/backup/<thread>` through the outbox (Master Plan 11.7).
func (s *Service) NightlyBackupRefsHandler() scheduler.Handler {
	return func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.PushUnpushedBackupRefs(ctx)
		return err
	}
}

func isProtectedDefaultBranch(repo Repository, branch string) bool {
	b := strings.TrimSpace(branch)
	if b == "" || b == "main" || b == "master" {
		return true
	}
	if repo.DefaultBranch != "" && b == strings.TrimSpace(repo.DefaultBranch) {
		return true
	}
	return false
}
