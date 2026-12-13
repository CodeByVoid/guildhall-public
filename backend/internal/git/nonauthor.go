package git

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// Non-author review commit status constants (Master Plan 9.4, C10, Dev Plan §22 WP-108).
const (
	StatusContextNonAuthorReview = "guildhall/non-author-review"

	ReviewStatePending = "pending"
	ReviewStateSuccess = "success"

	// SoloModeDescription is the exact commit status description and pr_record note for solo mode
	// (Master Plan 9.4, Dev Plan §22 WP-108 Acceptance).
	SoloModeDescription = "Solo mode: no second reviewer"
)

// ReviewDecision is the evaluated `guildhall/non-author-review` outcome for a pull request.
type ReviewDecision struct {
	State             string   // "pending" or "success"
	Description       string   // GitHub commit status description
	ReviewCheckValue  string   // persisted in pr_record.review_check
	SoloMode          bool     // true when repository solo_mode is enabled
	ApprovedBy        string   // GitHub login of satisfying non-author approver (when non-solo success)
	ExcludedLogins    []string // sorted lowercase GitHub logins excluded as initiators (and co-senders if configured)
	InitiatorApproved bool     // true when an excluded account approved (never satisfies check)
}

// ReviewCheckResult reports one evaluated PR during EvaluatePRNonAuthorReview or PollOpenPRReviews.
type ReviewCheckResult struct {
	RepositoryID string
	PRNumber     int
	HeadSHA      string
	PRState      string // "open", "merged", "closed"
	Published    bool   // true when a commit status was posted to GitHub on this pass
	Decision     ReviewDecision
}

// SetSoloMode toggles per-repository solo mode (Master Plan 9.4), updating SQLite `repository.solo_mode`
// and auditing both `git.solo_mode_set` (C10) and `setting.changed` with old/new values (AGENTS.md §3, 9.4 [V6]).
func (s *Service) SetSoloMode(ctx context.Context, repoID, actor string, enabled bool) (Repository, error) {
	repo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return Repository{}, err
	}
	return s.SetRepositoryReviewRules(ctx, repoID, actor, enabled, repo.CountCosenders)
}

// SetCountCosenders toggles whether co-senders count as authors for the non-author check on repoID
// (Master Plan 9.4, Q25 default false), auditing `setting.changed` with old and new values.
func (s *Service) SetCountCosenders(ctx context.Context, repoID, actor string, enabled bool) (Repository, error) {
	repo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return Repository{}, err
	}
	return s.SetRepositoryReviewRules(ctx, repoID, actor, repo.SoloMode, enabled)
}

// SetRepositoryReviewRules updates per-repository `solo_mode` and `count_cosenders` flags in SQLite
// and emits the required audit entries (`setting.changed` and, on solo-mode changes, `git.solo_mode_set`).
func (s *Service) SetRepositoryReviewRules(ctx context.Context, repoID, actor string, soloMode, countCosenders bool) (Repository, error) {
	repoID = strings.TrimSpace(repoID)
	if repoID == "" {
		return Repository{}, fmt.Errorf("%w: repoID is required", ErrInvalidArgument)
	}
	oldRepo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return Repository{}, err
	}
	actor = defaultString(actor, "guildhall-hub")

	soloInt := 0
	if soloMode {
		soloInt = 1
	}
	countCoInt := 0
	if countCosenders {
		countCoInt = 1
	}

	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE repository
			SET solo_mode = ?, count_cosenders = ?
			WHERE id = ?`, soloInt, countCoInt, repoID)
		return err
	}); err != nil {
		return Repository{}, fmt.Errorf("git: update repository review rules %s: %w", repoID, err)
	}

	updated := oldRepo
	updated.SoloMode = soloMode
	updated.CountCosenders = countCosenders

	if oldRepo.SoloMode != soloMode {
		detail := map[string]any{
			"repository_id": repoID,
			"old":           oldRepo.SoloMode,
			"new":           soloMode,
		}
		if soloMode {
			detail["note"] = SoloModeDescription
		}
		s.recordAudit(ctx, AuditEvent{
			Actor:  actor,
			Action: "git.solo_mode_set",
			Target: repoID,
			Detail: detail,
		})
		s.recordAudit(ctx, AuditEvent{
			Actor:  actor,
			Action: "setting.changed",
			Target: "repository." + repoID + ".solo_mode",
			Detail: map[string]any{
				"key":           "repository." + repoID + ".solo_mode",
				"repository_id": repoID,
				"old":           oldRepo.SoloMode,
				"new":           soloMode,
			},
		})
	}
	if oldRepo.CountCosenders != countCosenders {
		s.recordAudit(ctx, AuditEvent{
			Actor:  actor,
			Action: "setting.changed",
			Target: "repository." + repoID + ".count_cosenders",
			Detail: map[string]any{
				"key":           "repository." + repoID + ".count_cosenders",
				"repository_id": repoID,
				"old":           oldRepo.CountCosenders,
				"new":           countCosenders,
			},
		})
	}

	return updated, nil
}

// ComputeNonAuthorReviewDecision evaluates the `guildhall/non-author-review` commit status check
// from soloMode, the set of excluded GitHub logins (initiators, optional co-senders, and authors
// of non-Guild-Hall commits), and the chronological list of GitHub PR reviews (Master Plan 9.4).
func ComputeNonAuthorReviewDecision(soloMode bool, excludedLogins map[string]struct{}, reviews []GitHubPRReview) ReviewDecision {
	excluded := make([]string, 0, len(excludedLogins))
	normExcluded := make(map[string]struct{}, len(excludedLogins))
	for login := range excludedLogins {
		norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(login), "@"))
		if norm == "" {
			continue
		}
		if _, dup := normExcluded[norm]; dup {
			continue
		}
		normExcluded[norm] = struct{}{}
		excluded = append(excluded, norm)
	}
	sort.Strings(excluded)

	if soloMode {
		return ReviewDecision{
			State:            ReviewStateSuccess,
			Description:      SoloModeDescription,
			ReviewCheckValue: SoloModeDescription,
			SoloMode:         true,
			ExcludedLogins:   excluded,
		}
	}

	// Track each reviewer's latest decisive review state chronologically (COMMENTED/PENDING do not
	// overwrite an existing APPROVED or CHANGES_REQUESTED state, matching GitHub review semantics).
	effectiveState := make(map[string]string)
	originalLogin := make(map[string]string)
	var reviewerOrder []string

	for _, rev := range reviews {
		orig := strings.TrimSpace(rev.UserLogin)
		norm := strings.ToLower(orig)
		if norm == "" {
			continue
		}
		if _, seen := originalLogin[norm]; !seen {
			reviewerOrder = append(reviewerOrder, norm)
		}
		originalLogin[norm] = orig

		switch strings.ToUpper(strings.TrimSpace(rev.State)) {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			effectiveState[norm] = strings.ToUpper(strings.TrimSpace(rev.State))
		}
	}

	var (
		approvedBy        string
		initiatorApproved bool
	)
	for _, norm := range reviewerOrder {
		if effectiveState[norm] != "APPROVED" {
			continue
		}
		if _, isExcluded := normExcluded[norm]; isExcluded {
			initiatorApproved = true
			continue
		}
		if approvedBy == "" {
			approvedBy = originalLogin[norm]
		}
	}

	if approvedBy != "" {
		return ReviewDecision{
			State:             ReviewStateSuccess,
			Description:       fmt.Sprintf("Approved by non-author reviewer @%s", approvedBy),
			ReviewCheckValue:  ReviewStateSuccess,
			ApprovedBy:        approvedBy,
			ExcludedLogins:    excluded,
			InitiatorApproved: initiatorApproved,
		}
	}

	desc := "Waiting for a non-author approving review"
	if initiatorApproved {
		desc = "Initiator approval does not satisfy non-author review; waiting for another reviewer"
	}
	return ReviewDecision{
		State:             ReviewStatePending,
		Description:       desc,
		ReviewCheckValue:  ReviewStatePending,
		ExcludedLogins:    excluded,
		InitiatorApproved: initiatorApproved,
	}
}

// EvaluatePRNonAuthorReview evaluates one PR's reviews against all initiating accounts and posts
// the `guildhall/non-author-review` commit status to GitHub when needed.
func (s *Service) EvaluatePRNonAuthorReview(ctx context.Context, repoID string, prNumber int, headSHA string) (ReviewCheckResult, error) {
	repo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return ReviewCheckResult{}, err
	}
	owner, repoName, ok := s.resolveGitHubCoords(repo, "")
	if !ok {
		return ReviewCheckResult{}, fmt.Errorf("%w: cannot resolve GitHub owner/repo for repository %s", ErrInvalidArgument, repo.ID)
	}
	rec, err := s.GetPRRecord(ctx, repo.ID, prNumber)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			rec = PRRecord{
				RepositoryID: repo.ID,
				Number:       prNumber,
				State:        PRStateOpen,
				ReviewCheck:  ReviewStatePending,
			}
		} else {
			return ReviewCheckResult{}, err
		}
	}
	return s.evaluateAndPublishPR(ctx, repo, rec, owner, repoName, headSHA, "guildhall-hub")
}

// PollOpenPRReviews polls GitHub for all open Guild Hall PRs across all repositories, updates closed/merged
// PR states, evaluates `guildhall/non-author-review`, and publishes updated commit statuses (Master Plan 9.4).
func (s *Service) PollOpenPRReviews(ctx context.Context) ([]ReviewCheckResult, error) {
	openPRs, err := s.ListOpenPRRecords(ctx)
	if err != nil {
		return nil, err
	}
	var (
		results []ReviewCheckResult
		errs    []error
	)
	for _, rec := range openPRs {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		repo, rerr := s.GetRepository(ctx, rec.RepositoryID)
		if rerr != nil {
			errs = append(errs, fmt.Errorf("git: poll pr %s#%d repo lookup: %w", rec.RepositoryID, rec.Number, rerr))
			continue
		}
		owner, repoName, ok := s.resolveGitHubCoords(repo, "")
		if !ok {
			errs = append(errs, fmt.Errorf("git: poll pr %s#%d: cannot resolve GitHub owner/repo", repo.ID, rec.Number))
			continue
		}
		res, eerr := s.evaluateAndPublishPR(ctx, repo, rec, owner, repoName, "", "guildhall-hub")
		if eerr != nil {
			errs = append(errs, fmt.Errorf("git: poll pr %s#%d: %w", repo.ID, rec.Number, eerr))
			continue
		}
		results = append(results, res)
	}
	return results, errors.Join(errs...)
}

// RunReviewPollLoop runs the 60-second GitHub PR review polling loop (Master Plan 9.4, C10)
// until ctx is cancelled. The interval is configurable via Options.ReviewPollInterval for tests.
func (s *Service) RunReviewPollLoop(ctx context.Context) {
	ticker := time.NewTicker(s.reviewPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := s.PollOpenPRReviews(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("git: periodic review poll completed with errors", "err", err)
			}
		}
	}
}

// ReviewPollHandler returns a scheduler.Handler suitable for registering on
// `scheduler.JobGitHubReviewPoll` (every 60 s, Master Plan C10 & C20).
func (s *Service) ReviewPollHandler() scheduler.Handler {
	return func(ctx context.Context, _ scheduler.RunContext) error {
		_, err := s.PollOpenPRReviews(ctx)
		return err
	}
}

func (s *Service) evaluateAndPublishPR(ctx context.Context, repo Repository, rec PRRecord, owner, repoName, headSHA, actor string) (ReviewCheckResult, error) {
	prHandout, err := s.mintGitHubToken(ctx, tokens.PurposePR, owner, repoName, actor)
	if err != nil {
		return ReviewCheckResult{}, err
	}
	defer prHandout.Zero()

	// Refresh PR metadata from GitHub to obtain latest head SHA and open/merged/closed state.
	pr, err := s.github.GetPR(ctx, prHandout.Token, owner, repoName, rec.Number)
	if err != nil {
		return ReviewCheckResult{}, err
	}

	if pr.Merged || (pr.State != "" && !strings.EqualFold(pr.State, PRStateOpen)) {
		newState := PRStateClosed
		if pr.Merged {
			newState = PRStateMerged
		}
		_ = s.updatePRRecordState(ctx, repo.ID, rec.Number, newState)
		s.clearLastStatus(repo.ID, rec.Number)
		return ReviewCheckResult{
			RepositoryID: repo.ID,
			PRNumber:     rec.Number,
			HeadSHA:      firstNonEmpty(pr.HeadSHA, headSHA),
			PRState:      newState,
			Published:    false,
		}, nil
	}

	sha := firstNonEmpty(pr.HeadSHA, headSHA)
	if sha == "" && pr.HeadRef != "" && repo.BarePath != "" {
		if out, rerr := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", "refs/heads/"+pr.HeadRef); rerr == nil {
			sha = strings.TrimSpace(out)
		}
	}

	var (
		commits        []GitHubPRCommit
		reviews        []GitHubPRReview
		excludedLogins = make(map[string]struct{})
		updatedInitIDs = append([]string(nil), rec.InitiatorIDs...)
	)

	if !repo.SoloMode {
		var cerr error
		commits, cerr = s.github.ListPRCommits(ctx, prHandout.Token, owner, repoName, rec.Number)
		if cerr != nil && !isHTTPStatus(cerr, http.StatusNotFound) {
			return ReviewCheckResult{}, cerr
		}
		reviews, err = s.github.ListPRReviews(ctx, prHandout.Token, owner, repoName, rec.Number)
		if err != nil {
			return ReviewCheckResult{}, err
		}
		excludedLogins, updatedInitIDs = s.collectExcludedReviewLogins(ctx, repo, rec, commits)
	}

	decision := ComputeNonAuthorReviewDecision(repo.SoloMode, excludedLogins, reviews)

	// Decide whether to post a new commit status to GitHub (avoid spamming identical statuses every 60s).
	statusKey := prStatusKey(repo.ID, rec.Number)
	wantStatus := publishedReviewStatus{
		headSHA:     sha,
		state:       decision.State,
		description: decision.Description,
	}

	published := false
	if sha != "" && s.shouldPublishReviewStatus(statusKey, wantStatus) {
		statusHandout, serr := s.mintGitHubToken(ctx, tokens.PurposeStatus, owner, repoName, actor)
		if serr != nil {
			return ReviewCheckResult{}, serr
		}
		defer statusHandout.Zero()

		if serr := s.github.CreateCommitStatus(ctx, statusHandout.Token, owner, repoName, sha, GitHubCommitStatusInput{
			State:       decision.State,
			Context:     StatusContextNonAuthorReview,
			Description: decision.Description,
		}); serr != nil {
			return ReviewCheckResult{}, serr
		}
		s.rememberPublishedReviewStatus(statusKey, wantStatus)
		published = true

		metricState := decision.State
		if decision.SoloMode {
			metricState = "solo"
		}
		s.metrics.IncReviewCheck(metricState)

		if decision.SoloMode {
			s.recordAudit(ctx, AuditEvent{
				Actor:      "guildhall-hub",
				OnBehalfOf: actor,
				Action:     "git.review_check_solo",
				Target:     fmt.Sprintf("%s#%d", repo.ID, rec.Number),
				Detail: map[string]any{
					"repository_id": repo.ID,
					"github_repo":   owner + "/" + repoName,
					"pr_number":     rec.Number,
					"head_sha":      sha,
					"context":       StatusContextNonAuthorReview,
					"state":         decision.State,
					"description":   SoloModeDescription,
				},
			})
		} else if decision.State == ReviewStateSuccess {
			s.recordAudit(ctx, AuditEvent{
				Actor:      "guildhall-hub",
				OnBehalfOf: actor,
				Action:     "git.review_check_passed",
				Target:     fmt.Sprintf("%s#%d", repo.ID, rec.Number),
				Detail: map[string]any{
					"repository_id": repo.ID,
					"github_repo":   owner + "/" + repoName,
					"pr_number":     rec.Number,
					"head_sha":      sha,
					"context":       StatusContextNonAuthorReview,
					"approved_by":   decision.ApprovedBy,
				},
			})
		}
	}

	rec.InitiatorIDs = updatedInitIDs
	rec.State = PRStateOpen
	rec.ReviewCheck = decision.ReviewCheckValue
	if err := s.upsertPRRecord(ctx, rec); err != nil {
		return ReviewCheckResult{}, err
	}

	return ReviewCheckResult{
		RepositoryID: repo.ID,
		PRNumber:     rec.Number,
		HeadSHA:      sha,
		PRState:      PRStateOpen,
		Published:    published,
		Decision:     decision,
	}, nil
}

// collectExcludedReviewLogins aggregates ALL initiating GitHub logins from:
//  1. Every PR commit's SQLite `commit_record` (InitiatorID, plus CosenderIDs when repo.CountCosenders).
//  2. Every PR commit's Master Plan 9.2 trailers (`Guild-Hall-Initiated-By`, plus `Co-authored-by`
//     when repo.CountCosenders).
//  3. For commits made outside Guild Hall (no `commit_record` and no `Guild-Hall-Initiated-By`
//     trailer), the commit's GitHub author login and author email (Master Plan 9.4 [D3]).
//  4. Existing `pr_record.initiator_ids` (and thread `commit_record` rows if PR commit list is empty).
func (s *Service) collectExcludedReviewLogins(ctx context.Context, repo Repository, rec PRRecord, commits []GitHubPRCommit) (map[string]struct{}, []string) {
	excluded := make(map[string]struct{})
	initIDs := make([]string, 0, len(rec.InitiatorIDs))
	seenInitID := make(map[string]struct{})

	addLogin := func(login string) {
		norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(login), "@"))
		if norm != "" {
			excluded[norm] = struct{}{}
		}
	}
	addInitID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		key := strings.ToLower(id)
		if _, dup := seenInitID[key]; dup {
			return
		}
		seenInitID[key] = struct{}{}
		initIDs = append(initIDs, id)
	}
	addMemberIdent := func(ident string, recordAsInit bool) {
		ident = strings.TrimSpace(ident)
		if ident == "" {
			return
		}
		if m, ok := s.lookupMemberByAny(ctx, ident, ident, ident, ident); ok {
			if m.GitHubLogin != "" {
				addLogin(m.GitHubLogin)
			}
			if recordAsInit {
				addInitID(m.ID)
			}
			return
		}
		if recordAsInit {
			addInitID(ident)
		}
		// If ident is not a member ID or email, treat it as a GitHub login directly.
		if !strings.HasPrefix(ident, "mem_") && !strings.Contains(ident, "@") {
			addLogin(ident)
		} else if strings.HasPrefix(ident, "@") {
			addLogin(ident)
		}
	}

	// Source 1-3: PR commits from GitHub (cross-referenced with commit_record and trailers).
	for _, c := range commits {
		hasGuildAttribution := false

		if c.SHA != "" {
			if cr, err := s.GetCommitRecord(ctx, c.SHA); err == nil {
				hasGuildAttribution = true
				if cr.InitiatorID != "" {
					addMemberIdent(cr.InitiatorID, true)
				}
				if repo.CountCosenders {
					for _, cid := range cr.CosenderIDs {
						addMemberIdent(cid, false)
					}
				}
			}
		}

		// Parse Master Plan 9.2 trailers from commit message.
		for _, tr := range ParseTrailers(c.Message) {
			switch tr.Key {
			case TrailerInitiatedBy:
				hasGuildAttribution = true
				email, openID, raw := parseInitiatedByTrailer(tr.Value)
				if m, ok := s.lookupMemberByAny(ctx, raw, email, openID, raw); ok {
					if m.GitHubLogin != "" {
						addLogin(m.GitHubLogin)
					}
					addInitID(m.ID)
				} else {
					if raw != "" && !strings.HasPrefix(raw, "mem_") {
						addLogin(raw)
						addInitID(raw)
					} else if email != "" {
						addInitID(email)
					}
					// If DB has no member row for the trailer email, fall back to commit's GitHub author
					// when the author email matches the trailer email.
					if c.AuthorLogin != "" && (email == "" || strings.EqualFold(c.AuthorEmail, email)) {
						addLogin(c.AuthorLogin)
					}
				}
			case TrailerCoAuthoredBy:
				if repo.CountCosenders {
					name, email := parseCoAuthorTrailer(tr.Value)
					if m, ok := s.lookupMemberByAny(ctx, "", email, "", name); ok && m.GitHubLogin != "" {
						addLogin(m.GitHubLogin)
					}
				}
			}
		}

		// Commit made outside Guild Hall (Master Plan 9.4 [D3]): exclude commit author.
		if !hasGuildAttribution {
			if c.AuthorLogin != "" {
				addLogin(c.AuthorLogin)
				addInitID(c.AuthorLogin)
			}
			if c.AuthorEmail != "" {
				if m, ok := s.lookupMemberByAny(ctx, "", c.AuthorEmail, "", ""); ok {
					if m.GitHubLogin != "" {
						addLogin(m.GitHubLogin)
					}
					addInitID(m.ID)
				}
			}
		}
	}

	// Source 4a: Existing pr_record.initiator_ids (defense in depth if commits were squashed).
	for _, id := range rec.InitiatorIDs {
		addMemberIdent(id, true)
	}

	// Source 4b: Local thread commit_record fallback when GitHub returned no commits.
	if len(commits) == 0 && rec.ThreadID != "" {
		if recs, err := s.ListCommitRecords(ctx, repo.ID, rec.ThreadID); err == nil {
			for _, cr := range recs {
				if cr.InitiatorID != "" {
					addMemberIdent(cr.InitiatorID, true)
				}
				if repo.CountCosenders {
					for _, cid := range cr.CosenderIDs {
						addMemberIdent(cid, false)
					}
				}
			}
		}
	}

	return excluded, initIDs
}

func prStatusKey(repoID string, prNumber int) string {
	return fmt.Sprintf("%s#%d", repoID, prNumber)
}

func (s *Service) shouldPublishReviewStatus(key string, want publishedReviewStatus) bool {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	prev, ok := s.lastStatuses[key]
	return !ok || prev != want
}

func (s *Service) rememberPublishedReviewStatus(key string, st publishedReviewStatus) {
	s.statusMu.Lock()
	s.lastStatuses[key] = st
	s.statusMu.Unlock()
}

func (s *Service) clearLastStatus(repoID string, prNumber int) {
	s.statusMu.Lock()
	delete(s.lastStatuses, prStatusKey(repoID, prNumber))
	s.statusMu.Unlock()
}
