package git

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/locks"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// PR constants defined by Master Plan 9.3, C10, and Dev Plan §3.4.
const (
	PRLabelGuildHall = "guild-hall"

	PRStateOpen   = "open"
	PRStateMerged = "merged"
	PRStateClosed = "closed"
)

// PRRecord mirrors a row in SQLite table `pr_record` (migration 0001_init.sql).
type PRRecord struct {
	RepositoryID string
	Number       int
	ThreadID     string
	InitiatorIDs []string
	State        string // "open", "merged", "closed"
	ReviewCheck  string // "pending", "success", or SoloModeDescription
}

// ReviewState returns the normalized commit status state ("pending" or "success") for this PR record.
func (r PRRecord) ReviewState() string {
	if r.ReviewCheck == ReviewStateSuccess || r.ReviewCheck == SoloModeDescription {
		return ReviewStateSuccess
	}
	return ReviewStatePending
}

// PRAttributionAccount represents a member or external author displayed in a Guild Hall PR body.
type PRAttributionAccount struct {
	MemberID    string
	GitHubLogin string
	Name        string
	Email       string
}

// PRBodyInput holds the structured inputs rendered into a Master Plan 9.3 pull request body.
type PRBodyInput struct {
	Summary    string
	ThreadID   string
	ThreadSlug string
	ThreadLink string
	Private    bool
	Initiators []PRAttributionAccount
	Cosenders  []PRAttributionAccount
	TurnIDs    []string
}

// RenderPRBody renders the structured Guild Hall PR body (Master Plan 9.3):
//   - Optional summary text (never auto-populated from private thread text).
//   - Attribution footer listing initiating accounts, co-senders (if any), thread label/link,
//     and turn IDs.
//   - For private threads, never emits a thread title, slug, or link: always renders
//     `private (<thread_id>)` (matching Master Plan 9.2).
func RenderPRBody(in PRBodyInput) string {
	var sections []string

	summary := strings.TrimSpace(in.Summary)
	if summary != "" {
		sections = append(sections, summary)
	}

	var footer []string

	// Initiated by line(s) (Master Plan 9.3: "Initiated by: @mia-github (Mia Zhang) via Guild Hall").
	initLabels := make([]string, 0, len(in.Initiators))
	seenInit := make(map[string]struct{}, len(in.Initiators))
	for _, acc := range in.Initiators {
		label := formatInitiatorDisplay(acc)
		if label == "" {
			continue
		}
		key := strings.ToLower(label)
		if _, dup := seenInit[key]; dup {
			continue
		}
		seenInit[key] = struct{}{}
		initLabels = append(initLabels, label)
	}
	if len(initLabels) == 0 {
		initLabels = append(initLabels, "guildhall-hub")
	}
	footer = append(footer, fmt.Sprintf("Initiated by: %s via Guild Hall", strings.Join(initLabels, ", ")))

	// Optional Co-senders line (Master Plan 9.3: "Co-senders: @leo-github").
	coLabels := make([]string, 0, len(in.Cosenders))
	seenCo := make(map[string]struct{}, len(in.Cosenders))
	for _, acc := range in.Cosenders {
		label := formatCosenderDisplay(acc)
		if label == "" {
			continue
		}
		key := strings.ToLower(label)
		if _, dup := seenCo[key]; dup {
			continue
		}
		seenCo[key] = struct{}{}
		coLabels = append(coLabels, label)
	}
	if len(coLabels) > 0 {
		footer = append(footer, fmt.Sprintf("Co-senders: %s", strings.Join(coLabels, ", ")))
	}

	// Thread & Turns line (Master Plan 9.3: "Thread: site-fixes · Turns: trn_01JA…, trn_01JB…").
	var threadPart string
	tid := strings.TrimSpace(in.ThreadID)
	if in.Private {
		if tid != "" {
			threadPart = fmt.Sprintf("Thread: private (%s)", tid)
		} else {
			threadPart = "Thread: private"
		}
	} else {
		slug := strings.TrimSpace(in.ThreadSlug)
		if slug == "" {
			slug = tid
		}
		link := strings.TrimSpace(in.ThreadLink)
		if link == "" && tid != "" {
			// R23: Guild Hall deep links use the custom guildhall:// scheme.
			link = "guildhall://thread/" + tid
		}
		switch {
		case slug != "" && link != "":
			threadPart = fmt.Sprintf("Thread: [%s](%s)", slug, link)
		case slug != "":
			threadPart = "Thread: " + slug
		case link != "":
			threadPart = "Thread: " + link
		default:
			threadPart = "Thread: unknown"
		}
	}

	cleanTurns := make([]string, 0, len(in.TurnIDs))
	seenTurns := make(map[string]struct{}, len(in.TurnIDs))
	for _, t := range in.TurnIDs {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, dup := seenTurns[t]; dup {
			continue
		}
		seenTurns[t] = struct{}{}
		cleanTurns = append(cleanTurns, t)
	}
	if len(cleanTurns) > 0 {
		footer = append(footer, fmt.Sprintf("%s · Turns: %s", threadPart, strings.Join(cleanTurns, ", ")))
	} else {
		footer = append(footer, threadPart)
	}

	if len(sections) > 0 {
		sections = append(sections, "---\n"+strings.Join(footer, "\n"))
	} else {
		sections = append(sections, strings.Join(footer, "\n"))
	}
	return strings.Join(sections, "\n\n")
}

func formatInitiatorDisplay(acc PRAttributionAccount) string {
	login := strings.TrimPrefix(strings.TrimSpace(acc.GitHubLogin), "@")
	name := strings.TrimSpace(acc.Name)
	email := strings.TrimSpace(acc.Email)
	id := strings.TrimSpace(acc.MemberID)
	switch {
	case login != "" && name != "":
		return fmt.Sprintf("@%s (%s)", login, name)
	case login != "":
		return "@" + login
	case name != "" && email != "":
		return fmt.Sprintf("%s (%s)", name, email)
	case name != "":
		return name
	case email != "":
		return email
	default:
		return id
	}
}

func formatCosenderDisplay(acc PRAttributionAccount) string {
	login := strings.TrimPrefix(strings.TrimSpace(acc.GitHubLogin), "@")
	if login != "" {
		return "@" + login
	}
	return formatInitiatorDisplay(acc)
}

// OpenPRPayload is the JSON payload stored in an outbox `git.open_pr` side_effect row.
type OpenPRPayload struct {
	RepositoryID string `json:"repository_id"`
	ThreadID     string `json:"thread_id,omitempty"`
	TurnID       string `json:"turn_id,omitempty"`
	Branch       string `json:"branch"`
	BaseBranch   string `json:"base_branch,omitempty"`
	Title        string `json:"title"`
	Summary      string `json:"summary,omitempty"`
	Draft        bool   `json:"draft,omitempty"`
	GitHubRepo   string `json:"github_repo,omitempty"`
	InitiatorID  string `json:"initiator_id,omitempty"`
	ThreadLink   string `json:"thread_link,omitempty"`
}

// PlanOpenPRRequest plans a `git.open_pr` outbox side effect inside a caller's SQLite transaction.
type PlanOpenPRRequest struct {
	OriginKind     string
	OriginID       string
	ThreadID       string
	InitiatorID    string
	RepositoryID   string
	TurnID         string
	Branch         string
	BaseBranch     string
	Title          string
	Summary        string
	Draft          bool
	GitHubRepo     string
	ThreadLink     string
	IdemKey        string
	ManualDispatch bool
}

// CommentPRPayload is the JSON payload stored in an outbox `git.comment_pr` side_effect row.
type CommentPRPayload struct {
	RepositoryID string `json:"repository_id"`
	ThreadID     string `json:"thread_id,omitempty"`
	PRNumber     int    `json:"pr_number"`
	Body         string `json:"body"`
	GitHubRepo   string `json:"github_repo,omitempty"`
	InitiatorID  string `json:"initiator_id,omitempty"`
}

// PlanCommentPRRequest plans a `git.comment_pr` outbox side effect.
type PlanCommentPRRequest struct {
	OriginKind     string
	OriginID       string
	ThreadID       string
	InitiatorID    string
	RepositoryID   string
	PRNumber       int
	Body           string
	GitHubRepo     string
	IdemKey        string
	ManualDispatch bool
}

// MergePRPayload is the JSON payload stored in an outbox `git.merge_pr` side_effect row.
type MergePRPayload struct {
	RepositoryID  string `json:"repository_id"`
	ThreadID      string `json:"thread_id,omitempty"`
	Branch        string `json:"branch,omitempty"`
	PRNumber      int    `json:"pr_number"`
	CommitTitle   string `json:"commit_title,omitempty"`
	CommitMessage string `json:"commit_message,omitempty"`
	HeadSHA       string `json:"head_sha,omitempty"`
	MergeMethod   string `json:"merge_method,omitempty"` // "merge", "squash", "rebase"
	FencingToken  int64  `json:"fencing_token,omitempty"`
	GitHubRepo    string `json:"github_repo,omitempty"`
	InitiatorID   string `json:"initiator_id,omitempty"`
}

// PlanMergePRRequest plans a `git.merge_pr` outbox side effect.
type PlanMergePRRequest struct {
	OriginKind     string
	OriginID       string
	ThreadID       string
	InitiatorID    string
	RepositoryID   string
	Branch         string
	PRNumber       int
	CommitTitle    string
	CommitMessage  string
	HeadSHA        string
	MergeMethod    string
	FencingToken   int64
	GitHubRepo     string
	IdemKey        string
	ManualDispatch bool
}

// RegisterOutboxHandlers binds the WP-108 executors and read-only checkers for `git.push`,
// `git.open_pr`, `git.comment_pr`, `git.merge_pr`, and `git.backup_push` onto reg.
func (s *Service) RegisterOutboxHandlers(reg *outbox.Registry) error {
	if reg == nil {
		return fmt.Errorf("%w: outbox registry is required", ErrInvalidArgument)
	}
	bindings := []struct {
		kind    outbox.Kind
		exec    outbox.ExecutorFunc
		checker outbox.CheckerFunc
	}{
		{outbox.KindGitPush, s.ExecutePush, s.CheckPush},
		{outbox.KindGitOpenPR, s.ExecuteOpenPR, s.CheckOpenPR},
		{outbox.KindGitCommentPR, s.ExecuteCommentPR, s.CheckCommentPR},
		{outbox.KindGitMergePR, s.ExecuteMergePR, s.CheckMergePR},
		{outbox.KindGitBackupPush, s.ExecuteBackupPush, s.CheckBackupPush},
	}
	for _, b := range bindings {
		if err := reg.RegisterExecutor(b.kind, b.exec); err != nil {
			return fmt.Errorf("git: register executor %s: %w", b.kind, err)
		}
		if err := reg.RegisterChecker(b.kind, b.checker); err != nil {
			return fmt.Errorf("git: register checker %s: %w", b.kind, err)
		}
	}
	return nil
}

// PlanOpenPR writes a `git.open_pr` side_effect row atomically inside w.
func (s *Service) PlanOpenPR(ctx context.Context, w *store.Writer, req PlanOpenPRRequest) (outbox.SideEffect, error) {
	eng := s.outboxEngine()
	if eng == nil {
		return outbox.SideEffect{}, fmt.Errorf("%w: outbox engine is not configured", ErrInvalidArgument)
	}
	repoID := strings.TrimSpace(req.RepositoryID)
	branch := strings.TrimSpace(req.Branch)
	title := strings.TrimSpace(req.Title)
	if repoID == "" || branch == "" || title == "" {
		return outbox.SideEffect{}, fmt.Errorf("%w: RepositoryID, Branch, and Title are required", ErrInvalidArgument)
	}
	payload := OpenPRPayload{
		RepositoryID: repoID,
		ThreadID:     strings.TrimSpace(req.ThreadID),
		TurnID:       strings.TrimSpace(req.TurnID),
		Branch:       branch,
		BaseBranch:   strings.TrimSpace(req.BaseBranch),
		Title:        title,
		Summary:      req.Summary,
		Draft:        req.Draft,
		GitHubRepo:   strings.TrimSpace(req.GitHubRepo),
		InitiatorID:  strings.TrimSpace(req.InitiatorID),
		ThreadLink:   strings.TrimSpace(req.ThreadLink),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("git: marshal git.open_pr payload: %w", err)
	}
	originKind := defaultString(req.OriginKind, "turn")
	originID := firstNonEmpty(req.OriginID, payload.TurnID, payload.Branch)
	initiator := defaultString(payload.InitiatorID, "guildhall-hub")

	return eng.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:     originKind,
		OriginID:       originID,
		ThreadID:       payload.ThreadID,
		InitiatorID:    initiator,
		Kind:           outbox.KindGitOpenPR,
		Target:         RepoTarget(repoID),
		IdemKey:        req.IdemKey,
		Payload:        raw,
		ManualDispatch: req.ManualDispatch,
	})
}

// PlanCommentPR writes a `git.comment_pr` side_effect row atomically inside w.
func (s *Service) PlanCommentPR(ctx context.Context, w *store.Writer, req PlanCommentPRRequest) (outbox.SideEffect, error) {
	eng := s.outboxEngine()
	if eng == nil {
		return outbox.SideEffect{}, fmt.Errorf("%w: outbox engine is not configured", ErrInvalidArgument)
	}
	repoID := strings.TrimSpace(req.RepositoryID)
	body := strings.TrimSpace(req.Body)
	if repoID == "" || req.PRNumber <= 0 || body == "" {
		return outbox.SideEffect{}, fmt.Errorf("%w: RepositoryID, PRNumber > 0, and Body are required", ErrInvalidArgument)
	}
	payload := CommentPRPayload{
		RepositoryID: repoID,
		ThreadID:     strings.TrimSpace(req.ThreadID),
		PRNumber:     req.PRNumber,
		Body:         body,
		GitHubRepo:   strings.TrimSpace(req.GitHubRepo),
		InitiatorID:  strings.TrimSpace(req.InitiatorID),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("git: marshal git.comment_pr payload: %w", err)
	}
	originKind := defaultString(req.OriginKind, "turn")
	originID := defaultString(req.OriginID, fmt.Sprintf("pr:%d", req.PRNumber))
	initiator := defaultString(payload.InitiatorID, "guildhall-hub")

	return eng.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:     originKind,
		OriginID:       originID,
		ThreadID:       payload.ThreadID,
		InitiatorID:    initiator,
		Kind:           outbox.KindGitCommentPR,
		Target:         RepoTarget(repoID),
		IdemKey:        req.IdemKey,
		Payload:        raw,
		ManualDispatch: req.ManualDispatch,
	})
}

// PlanMergePR writes a `git.merge_pr` side_effect row atomically inside w.
func (s *Service) PlanMergePR(ctx context.Context, w *store.Writer, req PlanMergePRRequest) (outbox.SideEffect, error) {
	eng := s.outboxEngine()
	if eng == nil {
		return outbox.SideEffect{}, fmt.Errorf("%w: outbox engine is not configured", ErrInvalidArgument)
	}
	repoID := strings.TrimSpace(req.RepositoryID)
	if repoID == "" || req.PRNumber <= 0 {
		return outbox.SideEffect{}, fmt.Errorf("%w: RepositoryID and PRNumber > 0 are required", ErrInvalidArgument)
	}
	method := strings.ToLower(strings.TrimSpace(req.MergeMethod))
	if method != "" && method != "merge" && method != "squash" && method != "rebase" {
		return outbox.SideEffect{}, fmt.Errorf("%w: invalid merge_method %q", ErrInvalidArgument, req.MergeMethod)
	}
	payload := MergePRPayload{
		RepositoryID:  repoID,
		ThreadID:      strings.TrimSpace(req.ThreadID),
		Branch:        strings.TrimSpace(req.Branch),
		PRNumber:      req.PRNumber,
		CommitTitle:   strings.TrimSpace(req.CommitTitle),
		CommitMessage: strings.TrimSpace(req.CommitMessage),
		HeadSHA:       strings.TrimSpace(req.HeadSHA),
		MergeMethod:   method,
		FencingToken:  req.FencingToken,
		GitHubRepo:    strings.TrimSpace(req.GitHubRepo),
		InitiatorID:   strings.TrimSpace(req.InitiatorID),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return outbox.SideEffect{}, fmt.Errorf("git: marshal git.merge_pr payload: %w", err)
	}
	originKind := defaultString(req.OriginKind, "turn")
	originID := defaultString(req.OriginID, fmt.Sprintf("pr:%d", req.PRNumber))
	initiator := defaultString(payload.InitiatorID, "guildhall-hub")

	var lockRes string
	if payload.Branch != "" && payload.FencingToken > 0 {
		lockRes = locks.BranchResource(repoID, payload.Branch)
	}

	return eng.Plan(ctx, w, outbox.PlanRequest{
		OriginKind:     originKind,
		OriginID:       originID,
		ThreadID:       payload.ThreadID,
		InitiatorID:    initiator,
		Kind:           outbox.KindGitMergePR,
		Target:         RepoTarget(repoID),
		IdemKey:        req.IdemKey,
		Payload:        raw,
		LockResource:   lockRes,
		FencingToken:   payload.FencingToken,
		ManualDispatch: req.ManualDispatch,
	})
}

// ExecuteOpenPR implements the outbox Executor for `git.open_pr` (Master Plan 9.3, C10):
//   - Renders the structured PR body (initiators, co-senders, thread link, turns; never private-thread secrets).
//   - Deduplicates against any existing open PR on the same head branch (updating its body/title
//     and returning the existing PR rather than opening a duplicate).
//   - Adds label `guild-hall`, upserts SQLite `pr_record`, publishes initial
//     `guildhall/non-author-review` commit status, and emits `git.pr_opened` audit.
func (s *Service) ExecuteOpenPR(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var payload OpenPRPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("git.open_pr: decode payload: %w", err)}
	}
	payload.RepositoryID = strings.TrimSpace(payload.RepositoryID)
	payload.Branch = strings.TrimSpace(payload.Branch)
	payload.Title = strings.TrimSpace(payload.Title)
	if payload.RepositoryID == "" || payload.Branch == "" || payload.Title == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("%w: repository_id, branch, and title are required", ErrInvalidArgument)}
	}

	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	owner, repoName, ok := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if !ok {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("%w: cannot resolve GitHub owner/repo for repository %s", ErrInvalidArgument, repo.ID),
		}
	}
	baseBranch := strings.TrimSpace(payload.BaseBranch)
	if baseBranch == "" {
		baseBranch = defaultString(repo.DefaultBranch, "main")
	}

	actor := firstNonEmpty(payload.InitiatorID, req.SideEffect.InitiatorID, "guildhall-hub")

	meta := s.collectBranchPRMetadata(ctx, repo, payload.ThreadID, payload.Branch, baseBranch, actor, payload.TurnID)
	body := RenderPRBody(PRBodyInput{
		Summary:    payload.Summary,
		ThreadID:   payload.ThreadID,
		ThreadSlug: meta.threadSlug,
		ThreadLink: payload.ThreadLink,
		Private:    meta.private,
		Initiators: meta.initiators,
		Cosenders:  meta.cosenders,
		TurnIDs:    meta.turnIDs,
	})

	handout, err := s.mintGitHubToken(ctx, tokens.PurposePR, owner, repoName, actor)
	if err != nil {
		return outbox.ExecResult{}, classifyTokenError(err)
	}
	defer handout.Zero()

	// Step 1: Deduplicate by existing open PR on the same head branch (Master Plan C10, DP §3.4).
	openPRs, err := s.github.ListOpenPRs(ctx, handout.Token, owner, repoName, payload.Branch)
	if err != nil {
		return outbox.ExecResult{}, err
	}

	var (
		pr           GitHubPullRequest
		deduplicated bool
	)
	if existing, found := selectMatchingOpenPR(openPRs, baseBranch); found {
		deduplicated = true
		pr = existing
		if existing.Title != payload.Title || existing.Body != body {
			updated, uerr := s.github.UpdatePR(ctx, handout.Token, owner, repoName, existing.Number, GitHubUpdatePRInput{
				Title: payload.Title,
				Body:  body,
			})
			if uerr == nil {
				pr = updated
			} else if !isHTTPStatus(uerr, http.StatusNotFound, http.StatusMethodNotAllowed) {
				return outbox.ExecResult{}, uerr
			}
		}
		if !slices.Contains(pr.Labels, PRLabelGuildHall) {
			if lerr := s.github.AddLabels(ctx, handout.Token, owner, repoName, pr.Number, []string{PRLabelGuildHall}); lerr != nil {
				return outbox.ExecResult{}, lerr
			}
		}
	} else {
		created, cerr := s.github.CreatePR(ctx, handout.Token, owner, repoName, GitHubCreatePRInput{
			Title: payload.Title,
			Body:  body,
			Head:  payload.Branch,
			Base:  baseBranch,
			Draft: payload.Draft,
		})
		if cerr != nil {
			return outbox.ExecResult{}, cerr
		}
		pr = created
		if lerr := s.github.AddLabels(ctx, handout.Token, owner, repoName, pr.Number, []string{PRLabelGuildHall}); lerr != nil {
			return outbox.ExecResult{}, lerr
		}
	}

	headSHA := firstNonEmpty(pr.HeadSHA, meta.headSHA)
	initIDs := meta.initiatorIDs
	if len(initIDs) == 0 && actor != "" && actor != "guildhall-hub" {
		initIDs = []string{actor}
	}

	rec := PRRecord{
		RepositoryID: repo.ID,
		Number:       pr.Number,
		ThreadID:     payload.ThreadID,
		InitiatorIDs: initIDs,
		State:        PRStateOpen,
		ReviewCheck:  ReviewStatePending,
	}
	if repo.SoloMode {
		rec.ReviewCheck = SoloModeDescription
	}
	if err := s.upsertPRRecord(ctx, rec); err != nil {
		return outbox.ExecResult{}, fmt.Errorf("git.open_pr: upsert pr_record: %w", err)
	}

	// Publish initial `guildhall/non-author-review` commit status on PR head (Master Plan 9.4, C10).
	if headSHA != "" {
		if _, evalErr := s.evaluateAndPublishPR(ctx, repo, rec, owner, repoName, headSHA, actor); evalErr != nil {
			// Status posting failure is logged and will be retried on the next 60s poll without
			// risking a duplicate PR open.
			s.log.Warn("git.open_pr: initial non-author-review status publish failed; review poller will retry",
				"repo", repo.ID, "pr", pr.Number, "err", evalErr)
		}
	}

	s.recordAudit(ctx, AuditEvent{
		Actor:      "guildhall-hub",
		OnBehalfOf: actor,
		Action:     "git.pr_opened",
		Target:     fmt.Sprintf("%s#%d", repo.ID, pr.Number),
		Detail: map[string]any{
			"repository_id": repo.ID,
			"github_repo":   owner + "/" + repoName,
			"pr_number":     pr.Number,
			"thread_id":     payload.ThreadID,
			"branch":        payload.Branch,
			"base_branch":   baseBranch,
			"head_sha":      headSHA,
			"initiator_ids": initIDs,
			"label":         PRLabelGuildHall,
			"solo_mode":     repo.SoloMode,
			"deduplicated":  deduplicated,
		},
	})

	if deduplicated {
		return outbox.ExecResult{
			Summary: fmt.Sprintf("pr #%d (existing) %s", pr.Number, pr.HTMLURL),
		}, nil
	}
	return outbox.ExecResult{
		Summary: fmt.Sprintf("pr #%d %s", pr.Number, pr.HTMLURL),
	}, nil
}

// CheckOpenPR implements the strictly read-only outbox Checker for `git.open_pr`.
func (s *Service) CheckOpenPR(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	var payload OpenPRPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("git.open_pr check: decode payload: %w", err)
	}
	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	owner, repoName, ok := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if !ok {
		return outbox.CheckResult{}, fmt.Errorf("%w: cannot resolve GitHub owner/repo for %s", ErrInvalidArgument, repo.ID)
	}
	handout, err := s.mintGitHubToken(ctx, tokens.PurposePR, owner, repoName, "guildhall-hub")
	if err != nil {
		return outbox.CheckResult{}, err
	}
	defer handout.Zero()

	prs, err := s.github.ListOpenPRs(ctx, handout.Token, owner, repoName, payload.Branch)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	baseBranch := defaultString(payload.BaseBranch, defaultString(repo.DefaultBranch, "main"))
	if existing, found := selectMatchingOpenPR(prs, baseBranch); found {
		return outbox.CheckResult{
			SideEffectID: req.SideEffect.ID,
			Found:        true,
			Summary:      fmt.Sprintf("open pr #%d found for head %s (%s)", existing.Number, payload.Branch, existing.HTMLURL),
			CheckedAt:    s.now().UnixMilli(),
		}, nil
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        false,
		Summary:      fmt.Sprintf("no open pr found for head %s", payload.Branch),
		CheckedAt:    s.now().UnixMilli(),
	}, nil
}

// ExecuteCommentPR implements the outbox Executor for `git.comment_pr`.
func (s *Service) ExecuteCommentPR(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var payload CommentPRPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("git.comment_pr: decode payload: %w", err)}
	}
	payload.RepositoryID = strings.TrimSpace(payload.RepositoryID)
	payload.Body = strings.TrimSpace(payload.Body)
	if payload.RepositoryID == "" || payload.PRNumber <= 0 || payload.Body == "" {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("%w: repository_id, pr_number > 0, and body are required", ErrInvalidArgument)}
	}

	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	owner, repoName, ok := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if !ok {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("%w: cannot resolve GitHub owner/repo for repository %s", ErrInvalidArgument, repo.ID),
		}
	}

	actor := firstNonEmpty(payload.InitiatorID, req.SideEffect.InitiatorID, "guildhall-hub")
	handout, err := s.mintGitHubToken(ctx, tokens.PurposePR, owner, repoName, actor)
	if err != nil {
		return outbox.ExecResult{}, classifyTokenError(err)
	}
	defer handout.Zero()

	comment, err := s.github.CreatePRComment(ctx, handout.Token, owner, repoName, payload.PRNumber, payload.Body)
	if err != nil {
		return outbox.ExecResult{}, err
	}

	s.recordAudit(ctx, AuditEvent{
		Actor:      "guildhall-hub",
		OnBehalfOf: actor,
		Action:     "git.pr_commented",
		Target:     fmt.Sprintf("%s#%d", repo.ID, payload.PRNumber),
		Detail: map[string]any{
			"repository_id": repo.ID,
			"github_repo":   owner + "/" + repoName,
			"pr_number":     payload.PRNumber,
			"thread_id":     payload.ThreadID,
			"comment_id":    comment.ID,
		},
	})

	return outbox.ExecResult{
		Summary: fmt.Sprintf("commented on pr #%d (comment %d)", payload.PRNumber, comment.ID),
	}, nil
}

// CheckCommentPR implements the strictly read-only outbox Checker for `git.comment_pr`.
func (s *Service) CheckCommentPR(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	var payload CommentPRPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("git.comment_pr check: decode payload: %w", err)
	}
	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	owner, repoName, ok := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if !ok {
		return outbox.CheckResult{}, fmt.Errorf("%w: cannot resolve GitHub owner/repo for %s", ErrInvalidArgument, repo.ID)
	}
	handout, err := s.mintGitHubToken(ctx, tokens.PurposePR, owner, repoName, "guildhall-hub")
	if err != nil {
		return outbox.CheckResult{}, err
	}
	defer handout.Zero()

	comments, err := s.github.ListPRComments(ctx, handout.Token, owner, repoName, payload.PRNumber)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	wantBody := strings.TrimSpace(payload.Body)
	for _, c := range comments {
		if strings.TrimSpace(c.Body) == wantBody {
			return outbox.CheckResult{
				SideEffectID: req.SideEffect.ID,
				Found:        true,
				Summary:      fmt.Sprintf("comment %d found on pr #%d", c.ID, payload.PRNumber),
				CheckedAt:    s.now().UnixMilli(),
			}, nil
		}
	}
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        false,
		Summary:      fmt.Sprintf("matching comment not found on pr #%d", payload.PRNumber),
		CheckedAt:    s.now().UnixMilli(),
	}, nil
}

// ExecuteMergePR implements the outbox Executor for `git.merge_pr`.
func (s *Service) ExecuteMergePR(ctx context.Context, req outbox.ExecRequest) (outbox.ExecResult, error) {
	var payload MergePRPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("git.merge_pr: decode payload: %w", err)}
	}
	payload.RepositoryID = strings.TrimSpace(payload.RepositoryID)
	if payload.RepositoryID == "" || payload.PRNumber <= 0 {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("%w: repository_id and pr_number > 0 are required", ErrInvalidArgument)}
	}

	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.ExecResult{}, &outbox.PermanentError{Err: err}
	}
	if s.locks != nil && payload.Branch != "" && payload.FencingToken > 0 {
		if lerr := s.locks.Check(ctx, locks.BranchResource(repo.ID, payload.Branch), payload.FencingToken); lerr != nil {
			return outbox.ExecResult{}, &outbox.PermanentError{Err: lerr}
		}
	}

	owner, repoName, ok := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if !ok {
		return outbox.ExecResult{}, &outbox.PermanentError{
			Err: fmt.Errorf("%w: cannot resolve GitHub owner/repo for repository %s", ErrInvalidArgument, repo.ID),
		}
	}

	actor := firstNonEmpty(payload.InitiatorID, req.SideEffect.InitiatorID, "guildhall-hub")
	handout, err := s.mintGitHubToken(ctx, tokens.PurposePR, owner, repoName, actor)
	if err != nil {
		return outbox.ExecResult{}, classifyTokenError(err)
	}
	defer handout.Zero()

	mergeRes, err := s.github.MergePR(ctx, handout.Token, owner, repoName, payload.PRNumber, GitHubMergePRInput{
		CommitTitle:   payload.CommitTitle,
		CommitMessage: payload.CommitMessage,
		SHA:           payload.HeadSHA,
		MergeMethod:   payload.MergeMethod,
	})
	if err != nil {
		return outbox.ExecResult{}, err
	}
	if !mergeRes.Merged {
		msg := defaultString(mergeRes.Message, "pull request was not merged")
		return outbox.ExecResult{}, &outbox.PermanentError{Err: fmt.Errorf("git.merge_pr: pr #%d not merged: %s", payload.PRNumber, msg)}
	}

	if err := s.updatePRRecordState(ctx, repo.ID, payload.PRNumber, PRStateMerged); err != nil {
		return outbox.ExecResult{}, fmt.Errorf("git.merge_pr: update pr_record state: %w", err)
	}

	s.recordAudit(ctx, AuditEvent{
		Actor:      "guildhall-hub",
		OnBehalfOf: actor,
		Action:     "git.pr_merged",
		Target:     fmt.Sprintf("%s#%d", repo.ID, payload.PRNumber),
		Detail: map[string]any{
			"repository_id": repo.ID,
			"github_repo":   owner + "/" + repoName,
			"pr_number":     payload.PRNumber,
			"thread_id":     payload.ThreadID,
			"merge_sha":     mergeRes.SHA,
			"merge_method":  payload.MergeMethod,
		},
	})

	return outbox.ExecResult{
		Summary: fmt.Sprintf("merged pr #%d (%s)", payload.PRNumber, shortHash(mergeRes.SHA)),
	}, nil
}

// CheckMergePR implements the strictly read-only outbox Checker for `git.merge_pr`.
func (s *Service) CheckMergePR(ctx context.Context, req outbox.ExecRequest) (outbox.CheckResult, error) {
	var payload MergePRPayload
	if err := json.Unmarshal(req.Payload, &payload); err != nil {
		return outbox.CheckResult{}, fmt.Errorf("git.merge_pr check: decode payload: %w", err)
	}
	repo, err := s.GetRepository(ctx, payload.RepositoryID)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	owner, repoName, ok := s.resolveGitHubCoords(repo, payload.GitHubRepo)
	if !ok {
		return outbox.CheckResult{}, fmt.Errorf("%w: cannot resolve GitHub owner/repo for %s", ErrInvalidArgument, repo.ID)
	}
	handout, err := s.mintGitHubToken(ctx, tokens.PurposePR, owner, repoName, "guildhall-hub")
	if err != nil {
		return outbox.CheckResult{}, err
	}
	defer handout.Zero()

	pr, err := s.github.GetPR(ctx, handout.Token, owner, repoName, payload.PRNumber)
	if err != nil {
		return outbox.CheckResult{}, err
	}
	summary := fmt.Sprintf("pr #%d state=%s merged=%v", pr.Number, pr.State, pr.Merged)
	return outbox.CheckResult{
		SideEffectID: req.SideEffect.ID,
		Found:        pr.Merged,
		Summary:      summary,
		CheckedAt:    s.now().UnixMilli(),
	}, nil
}

// ---------- pr_record SQLite persistence ----------

// GetPRRecord fetches a single row from SQLite table `pr_record`.
func (s *Service) GetPRRecord(ctx context.Context, repoID string, number int) (PRRecord, error) {
	var (
		rec         PRRecord
		initIDsJSON sql.NullString
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT repository_id, number, COALESCE(thread_id, ''),
			       initiator_ids, COALESCE(state, ''), COALESCE(review_check, '')
			FROM pr_record
			WHERE repository_id = ? AND number = ?`, repoID, number).Scan(
			&rec.RepositoryID, &rec.Number, &rec.ThreadID,
			&initIDsJSON, &rec.State, &rec.ReviewCheck)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return PRRecord{}, fmt.Errorf("%w: pr_record %s#%d", ErrNotFound, repoID, number)
	}
	if err != nil {
		return PRRecord{}, fmt.Errorf("git: get pr_record %s#%d: %w", repoID, number, err)
	}
	if initIDsJSON.Valid && strings.TrimSpace(initIDsJSON.String) != "" {
		_ = json.Unmarshal([]byte(initIDsJSON.String), &rec.InitiatorIDs)
	}
	return rec, nil
}

// ListPRRecords lists rows from SQLite `pr_record` filtered optionally by repoID and state.
func (s *Service) ListPRRecords(ctx context.Context, repoID, state string) ([]PRRecord, error) {
	var out []PRRecord
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			query string
			args  []any
		)
		repoID = strings.TrimSpace(repoID)
		state = strings.TrimSpace(state)
		switch {
		case repoID != "" && state != "":
			query = `SELECT repository_id, number, COALESCE(thread_id, ''), initiator_ids, COALESCE(state, ''), COALESCE(review_check, '')
				FROM pr_record WHERE repository_id = ? AND state = ? ORDER BY repository_id, number`
			args = []any{repoID, state}
		case repoID != "":
			query = `SELECT repository_id, number, COALESCE(thread_id, ''), initiator_ids, COALESCE(state, ''), COALESCE(review_check, '')
				FROM pr_record WHERE repository_id = ? ORDER BY repository_id, number`
			args = []any{repoID}
		case state != "":
			query = `SELECT repository_id, number, COALESCE(thread_id, ''), initiator_ids, COALESCE(state, ''), COALESCE(review_check, '')
				FROM pr_record WHERE state = ? ORDER BY repository_id, number`
			args = []any{state}
		default:
			query = `SELECT repository_id, number, COALESCE(thread_id, ''), initiator_ids, COALESCE(state, ''), COALESCE(review_check, '')
				FROM pr_record ORDER BY repository_id, number`
		}
		rows, err := r.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("git: list pr_record: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				rec         PRRecord
				initIDsJSON sql.NullString
			)
			if err := rows.Scan(&rec.RepositoryID, &rec.Number, &rec.ThreadID,
				&initIDsJSON, &rec.State, &rec.ReviewCheck); err != nil {
				return fmt.Errorf("git: scan pr_record: %w", err)
			}
			if initIDsJSON.Valid && strings.TrimSpace(initIDsJSON.String) != "" {
				_ = json.Unmarshal([]byte(initIDsJSON.String), &rec.InitiatorIDs)
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListOpenPRRecords returns all open `pr_record` rows across every repository.
func (s *Service) ListOpenPRRecords(ctx context.Context) ([]PRRecord, error) {
	return s.ListPRRecords(ctx, "", PRStateOpen)
}

func (s *Service) upsertPRRecord(ctx context.Context, rec PRRecord) error {
	initJSON, err := json.Marshal(nonNilSlice(rec.InitiatorIDs))
	if err != nil {
		return fmt.Errorf("git: marshal pr_record initiator_ids: %w", err)
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO pr_record (repository_id, number, thread_id, initiator_ids, state, review_check)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(repository_id, number) DO UPDATE SET
				thread_id     = CASE WHEN excluded.thread_id <> '' THEN excluded.thread_id ELSE pr_record.thread_id END,
				initiator_ids = excluded.initiator_ids,
				state         = excluded.state,
				review_check  = excluded.review_check`,
			rec.RepositoryID, rec.Number, rec.ThreadID, string(initJSON), rec.State, rec.ReviewCheck)
		if err != nil {
			return fmt.Errorf("git: upsert pr_record %s#%d: %w", rec.RepositoryID, rec.Number, err)
		}
		return nil
	})
}

func (s *Service) updatePRRecordState(ctx context.Context, repoID string, number int, state string) error {
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE pr_record SET state = ?
			WHERE repository_id = ? AND number = ?`, state, repoID, number)
		return err
	})
}

// ---------- Branch attribution metadata collector ----------

type branchPRMetadata struct {
	private      bool
	threadSlug   string
	headSHA      string
	initiators   []PRAttributionAccount
	cosenders    []PRAttributionAccount
	initiatorIDs []string
	turnIDs      []string
}

type memberRow struct {
	ID           string
	FeishuOpenID string
	Name         string
	GitName      string
	GitEmail     string
	GitHubLogin  string
}

func (m memberRow) displayName() string {
	if s := strings.TrimSpace(m.Name); s != "" {
		return s
	}
	return strings.TrimSpace(m.GitName)
}

func (m memberRow) toAccount() PRAttributionAccount {
	return PRAttributionAccount{
		MemberID:    m.ID,
		GitHubLogin: m.GitHubLogin,
		Name:        m.displayName(),
		Email:       m.GitEmail,
	}
}

func (s *Service) collectBranchPRMetadata(ctx context.Context, repo Repository, threadID, branch, baseBranch, fallbackInitiatorID, fallbackTurnID string) branchPRMetadata {
	meta := branchPRMetadata{}

	// 1. Check thread visibility (NEVER read private-thread title or text!).
	if threadID != "" {
		if isPriv, ok := s.lookupThreadPrivate(ctx, threadID); ok && isPriv {
			meta.private = true
		} else if !meta.private {
			// For shared threads, derive human slug from branch (`gh/<project>/<slug>`) or thread title.
			meta.threadSlug = s.lookupSharedThreadSlug(ctx, threadID, branch)
		}
	} else {
		meta.threadSlug = branchThreadSlug(branch)
	}

	// 2. Resolve branch head SHA and commits in base..branch.
	if out, err := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", "refs/heads/"+branch); err == nil {
		meta.headSHA = strings.TrimSpace(out)
	}

	shas := s.branchCommitSHAs(ctx, repo.BarePath, baseBranch, branch)

	seenInitKey := make(map[string]struct{})
	seenInitID := make(map[string]struct{})
	seenCoKey := make(map[string]struct{})
	seenTurn := make(map[string]struct{})

	addInitiator := func(acc PRAttributionAccount) {
		key := accountDedupeKey(acc)
		if key == "" {
			return
		}
		if _, dup := seenInitKey[key]; !dup {
			seenInitKey[key] = struct{}{}
			meta.initiators = append(meta.initiators, acc)
		}
		idVal := firstNonEmpty(acc.MemberID, acc.GitHubLogin, acc.Email)
		if idVal != "" {
			if _, dup := seenInitID[strings.ToLower(idVal)]; !dup {
				seenInitID[strings.ToLower(idVal)] = struct{}{}
				meta.initiatorIDs = append(meta.initiatorIDs, idVal)
			}
		}
	}
	addCosender := func(acc PRAttributionAccount) {
		key := accountDedupeKey(acc)
		if key == "" {
			return
		}
		if _, isInit := seenInitKey[key]; isInit {
			return
		}
		if _, dup := seenCoKey[key]; !dup {
			seenCoKey[key] = struct{}{}
			meta.cosenders = append(meta.cosenders, acc)
		}
	}
	addTurn := func(turnID string) {
		turnID = strings.TrimSpace(turnID)
		if turnID == "" {
			return
		}
		if _, dup := seenTurn[turnID]; !dup {
			seenTurn[turnID] = struct{}{}
			meta.turnIDs = append(meta.turnIDs, turnID)
		}
	}

	for _, sha := range shas {
		if rec, err := s.GetCommitRecord(ctx, sha); err == nil {
			if rec.InitiatorID != "" {
				addInitiator(s.resolveMemberAccount(ctx, rec.InitiatorID))
			}
			for _, cid := range rec.CosenderIDs {
				addCosender(s.resolveMemberAccount(ctx, cid))
			}
			addTurn(rec.TurnID)
		}

		// Also parse Master Plan 9.2 trailers directly from commit message.
		if msg, err := s.runGitUnbounded(ctx, repo.BarePath, "log", "-1", "--format=%B", sha); err == nil {
			for _, tr := range ParseTrailers(msg) {
				switch tr.Key {
				case TrailerInitiatedBy:
					addInitiator(s.resolveInitiatedByTrailerAccount(ctx, tr.Value))
				case TrailerCoAuthoredBy:
					addCosender(s.resolveCoAuthorTrailerAccount(ctx, tr.Value))
				case TrailerTurn:
					addTurn(tr.Value)
				case TrailerThread:
					if strings.HasPrefix(strings.ToLower(strings.TrimSpace(tr.Value)), "private (") {
						meta.private = true
						meta.threadSlug = ""
					}
				}
			}
		}
	}

	// Fallback to commit_record rows for threadID if git range was empty.
	if len(meta.initiators) == 0 && threadID != "" {
		if recs, err := s.ListCommitRecords(ctx, repo.ID, threadID); err == nil {
			for _, rec := range recs {
				if rec.InitiatorID != "" {
					addInitiator(s.resolveMemberAccount(ctx, rec.InitiatorID))
				}
				for _, cid := range rec.CosenderIDs {
					addCosender(s.resolveMemberAccount(ctx, cid))
				}
				addTurn(rec.TurnID)
			}
		}
	}

	if len(meta.initiators) == 0 && fallbackInitiatorID != "" && fallbackInitiatorID != "guildhall-hub" {
		addInitiator(s.resolveMemberAccount(ctx, fallbackInitiatorID))
	}
	if len(meta.turnIDs) == 0 && fallbackTurnID != "" {
		addTurn(fallbackTurnID)
	}
	if meta.private {
		meta.threadSlug = ""
	}
	return meta
}

func (s *Service) branchCommitSHAs(ctx context.Context, barePath, baseBranch, branch string) []string {
	if barePath == "" {
		return nil
	}
	localRef := "refs/heads/" + branch
	if _, err := s.runGitUnbounded(ctx, barePath, "show-ref", "--verify", "--quiet", localRef); err != nil {
		return nil
	}
	var out string
	var err error
	baseRemote := "refs/remotes/origin/" + baseBranch
	baseLocal := "refs/heads/" + baseBranch
	switch {
	case s.refExists(ctx, barePath, baseRemote):
		out, err = s.runGitUnbounded(ctx, barePath, "rev-list", "--reverse", baseRemote+".."+localRef)
	case s.refExists(ctx, barePath, baseLocal):
		out, err = s.runGitUnbounded(ctx, barePath, "rev-list", "--reverse", baseLocal+".."+localRef)
	default:
		out, err = s.runGitUnbounded(ctx, barePath, "rev-list", "--reverse", "-n", "100", localRef)
	}
	if err != nil {
		return nil
	}
	var shas []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if sha := strings.TrimSpace(line); sha != "" {
			shas = append(shas, sha)
		}
	}
	return shas
}

func (s *Service) refExists(ctx context.Context, barePath, ref string) bool {
	_, err := s.runGitUnbounded(ctx, barePath, "show-ref", "--verify", "--quiet", ref)
	return err == nil
}

func (s *Service) lookupSharedThreadSlug(ctx context.Context, threadID, branch string) string {
	if slug := branchThreadSlug(branch); slug != "" {
		return slug
	}
	var (
		vis   string
		title sql.NullString
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT visibility, title FROM thread WHERE id = ?`, threadID).Scan(&vis, &title)
	})
	if err == nil && vis != "private" && strings.TrimSpace(title.String) != "" {
		return SanitizeSlug(title.String)
	}
	return threadID
}

func branchThreadSlug(branch string) string {
	// gh/<project>/<thread-slug>
	parts := strings.Split(strings.TrimSpace(branch), "/")
	if len(parts) >= 3 && parts[0] == "gh" {
		return strings.Join(parts[2:], "/")
	}
	return ""
}

func (s *Service) lookupMemberByAny(ctx context.Context, id, email, feishuOpenID, githubLogin string) (memberRow, bool) {
	var row memberRow
	var gitName, gitEmail, ghLogin sql.NullString
	err := s.store.Read(ctx, func(r *store.Reader) error {
		switch {
		case strings.TrimSpace(id) != "":
			if qerr := r.QueryRowContext(ctx, `
				SELECT id, COALESCE(feishu_open_id, ''), COALESCE(name, ''), git_name, git_email, github_login
				FROM member WHERE id = ?`, strings.TrimSpace(id)).Scan(
				&row.ID, &row.FeishuOpenID, &row.Name, &gitName, &gitEmail, &ghLogin); qerr == nil {
				return nil
			}
		}
		if strings.TrimSpace(feishuOpenID) != "" {
			if qerr := r.QueryRowContext(ctx, `
				SELECT id, COALESCE(feishu_open_id, ''), COALESCE(name, ''), git_name, git_email, github_login
				FROM member WHERE feishu_open_id = ?`, strings.TrimSpace(feishuOpenID)).Scan(
				&row.ID, &row.FeishuOpenID, &row.Name, &gitName, &gitEmail, &ghLogin); qerr == nil {
				return nil
			}
		}
		if strings.TrimSpace(email) != "" {
			if qerr := r.QueryRowContext(ctx, `
				SELECT id, COALESCE(feishu_open_id, ''), COALESCE(name, ''), git_name, git_email, github_login
				FROM member WHERE LOWER(git_email) = LOWER(?)`, strings.TrimSpace(email)).Scan(
				&row.ID, &row.FeishuOpenID, &row.Name, &gitName, &gitEmail, &ghLogin); qerr == nil {
				return nil
			}
		}
		if strings.TrimSpace(githubLogin) != "" {
			cleanLogin := strings.TrimPrefix(strings.TrimSpace(githubLogin), "@")
			if qerr := r.QueryRowContext(ctx, `
				SELECT id, COALESCE(feishu_open_id, ''), COALESCE(name, ''), git_name, git_email, github_login
				FROM member WHERE LOWER(github_login) = LOWER(?)`, cleanLogin).Scan(
				&row.ID, &row.FeishuOpenID, &row.Name, &gitName, &gitEmail, &ghLogin); qerr == nil {
				return nil
			}
		}
		return sql.ErrNoRows
	})
	if err != nil {
		return memberRow{}, false
	}
	row.GitName = strings.TrimSpace(gitName.String)
	row.GitEmail = strings.TrimSpace(gitEmail.String)
	row.GitHubLogin = strings.TrimSpace(ghLogin.String)
	return row, true
}

func (s *Service) resolveMemberAccount(ctx context.Context, ident string) PRAttributionAccount {
	ident = strings.TrimSpace(ident)
	if ident == "" {
		return PRAttributionAccount{}
	}
	if m, ok := s.lookupMemberByAny(ctx, ident, ident, ident, ident); ok {
		return m.toAccount()
	}
	if strings.Contains(ident, "@") && !strings.HasPrefix(ident, "@") {
		return PRAttributionAccount{Email: ident}
	}
	if strings.HasPrefix(ident, "@") {
		return PRAttributionAccount{GitHubLogin: strings.TrimPrefix(ident, "@")}
	}
	return PRAttributionAccount{MemberID: ident}
}

func (s *Service) resolveInitiatedByTrailerAccount(ctx context.Context, val string) PRAttributionAccount {
	email, openID, raw := parseInitiatedByTrailer(val)
	if m, ok := s.lookupMemberByAny(ctx, raw, email, openID, raw); ok {
		return m.toAccount()
	}
	return PRAttributionAccount{
		MemberID: raw,
		Email:    email,
	}
}

func (s *Service) resolveCoAuthorTrailerAccount(ctx context.Context, val string) PRAttributionAccount {
	name, email := parseCoAuthorTrailer(val)
	if m, ok := s.lookupMemberByAny(ctx, "", email, "", ""); ok {
		return m.toAccount()
	}
	return PRAttributionAccount{Name: name, Email: email}
}

// parseInitiatedByTrailer parses `<email> (feishu:<open_id>)`, `<email>`, or `<id> (feishu:<open_id>)`.
func parseInitiatedByTrailer(val string) (email, feishuOpenID, rawIdent string) {
	s := strings.TrimSpace(val)
	if s == "" {
		return "", "", ""
	}
	before := s
	if idx := strings.Index(s, "("); idx >= 0 {
		before = strings.TrimSpace(s[:idx])
		rest := s[idx+1:]
		if end := strings.Index(rest, ")"); end >= 0 {
			inside := strings.TrimSpace(rest[:end])
			if oid, ok := strings.CutPrefix(inside, "feishu:"); ok {
				feishuOpenID = strings.TrimSpace(oid)
			}
		}
	}
	if strings.Contains(before, "@") && !strings.HasPrefix(before, "@") {
		email = before
	} else {
		rawIdent = strings.TrimPrefix(before, "@")
	}
	return email, feishuOpenID, rawIdent
}

// parseCoAuthorTrailer parses `Name <email>`.
func parseCoAuthorTrailer(val string) (name, email string) {
	s := strings.TrimSpace(val)
	lt := strings.LastIndexByte(s, '<')
	gt := strings.LastIndexByte(s, '>')
	if lt >= 0 && gt > lt {
		name = strings.TrimSpace(s[:lt])
		email = strings.TrimSpace(s[lt+1 : gt])
		return name, email
	}
	if strings.Contains(s, "@") {
		return "", s
	}
	return s, ""
}

func accountDedupeKey(acc PRAttributionAccount) string {
	if id := strings.TrimSpace(acc.MemberID); id != "" {
		return "id:" + strings.ToLower(id)
	}
	if login := strings.TrimPrefix(strings.TrimSpace(acc.GitHubLogin), "@"); login != "" {
		return "gh:" + strings.ToLower(login)
	}
	if email := strings.TrimSpace(acc.Email); email != "" {
		return "em:" + strings.ToLower(email)
	}
	if name := strings.TrimSpace(acc.Name); name != "" {
		return "nm:" + strings.ToLower(name)
	}
	return ""
}

func selectMatchingOpenPR(prs []GitHubPullRequest, baseBranch string) (GitHubPullRequest, bool) {
	if len(prs) == 0 {
		return GitHubPullRequest{}, false
	}
	for _, pr := range prs {
		if baseBranch != "" && pr.BaseRef == baseBranch {
			return pr, true
		}
	}
	return prs[0], true
}

func isHTTPStatus(err error, codes ...int) bool {
	var he *outbox.HTTPStatusError
	if !errors.As(err, &he) {
		return false
	}
	return slices.Contains(codes, he.StatusCode)
}

func defaultString(v, fallback string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return fallback
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
