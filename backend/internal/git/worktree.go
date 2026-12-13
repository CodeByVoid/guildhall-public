package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

var nonSlugCharsRe = regexp.MustCompile(`[^a-z0-9._-]+`)
var multiDashRe = regexp.MustCompile(`-+`)

// Worktree describes an active per-thread git worktree managed by Guild Hall.
type Worktree struct {
	ThreadID     string
	ProjectID    string
	RepositoryID string
	Branch       string
	Path         string
}

// EnsureWorktreeRequest asks Service.EnsureWorktree to create (or reuse) a thread's branch and
// worktree under $GH/worktrees/<project>/<thread-id>/ (Master Plan 3.7, C10).
type EnsureWorktreeRequest struct {
	ThreadID     string
	ProjectID    string
	ProjectSlug  string // optional; defaults to sanitized ProjectID
	ThreadSlug   string // optional; defaults to sanitized ThreadID
	RepositoryID string // optional; defaults to ProjectID (or single repo of ProjectID)
	BaseRef      string // optional start point (defaults to origin/<default_branch> or HEAD)
	// OnWaiting is invoked when the active worktree cap (12 on disk-small) is full and this
	// caller enters the FIFO wait queue with Message="Worktree limit reached".
	OnWaiting func(WorktreeWaitInfo)
}

// BranchWorktreeRequest asks Service.BranchWorktree to create a new thread branch and worktree
// starting from a parent thread's commit (Master Plan 3.7, C10 Branch).
type BranchWorktreeRequest struct {
	ThreadID       string
	ParentThreadID string
	FromCommit     string // commit SHA or ref in the repository
	ProjectID      string
	ProjectSlug    string
	ThreadSlug     string
	RepositoryID   string
	OnWaiting      func(WorktreeWaitInfo)
}

// RemoveWorktreeRequest configures clean teardown of a thread worktree.
type RemoveWorktreeRequest struct {
	ThreadID     string
	RepositoryID string // optional if worktree is tracked in memory/SQLite
	Force        bool   // when false, refuses dirty or unpushed worktrees (Master Plan 12.7)
	DeleteBranch bool   // optional: also delete the local gh/<project>/<slug> branch after removal
}

// SanitizeSlug normalizes an arbitrary project or thread label into a safe git ref & path segment.
func SanitizeSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "\\", "-")
	s = nonSlugCharsRe.ReplaceAllString(s, "-")
	s = multiDashRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "-")
	}
	s = strings.ReplaceAll(s, "@{", "-")
	s = strings.TrimSuffix(s, ".lock")
	s = strings.Trim(s, "-.")
	if len(s) > 64 {
		s = strings.Trim(s[:64], "-.")
	}
	return s
}

// BranchName returns the canonical Guild Hall branch name `gh/<project>/<thread-slug>` (Master Plan 3.7).
func BranchName(projectSlug, threadSlug string) string {
	p := SanitizeSlug(projectSlug)
	if p == "" {
		p = "project"
	}
	t := SanitizeSlug(threadSlug)
	if t == "" {
		t = "thread"
	}
	return "gh/" + p + "/" + t
}

// WorktreeDir returns the canonical path `$GH/worktrees/<project>/<thread-id>`.
func (s *Service) WorktreeDir(projectSlug, threadID string) (string, error) {
	p := SanitizeSlug(projectSlug)
	if p == "" {
		return "", fmt.Errorf("%w: project slug is required", ErrInvalidArgument)
	}
	tid := strings.TrimSpace(threadID)
	if !turnIDPattern.MatchString(tid) {
		return "", fmt.Errorf("%w: invalid thread_id %q", ErrInvalidArgument, threadID)
	}
	root := filepath.Join(s.hubRoot, "worktrees")
	dir := filepath.Join(root, p, tid)
	if !isUnderPath(dir, root) {
		return "", fmt.Errorf("%w: worktree path escapes worktrees root", ErrInvalidArgument)
	}
	return dir, nil
}

// EnsureWorktree creates (or returns an existing) branch `gh/<project>/<thread-slug>` and worktree
// under `$GH/worktrees/<project>/<thread-id>/`. When the hub's active worktree cap (12 on disk-small,
// 0 = unlimited on disk-normal) is full, excess callers wait in strict FIFO order with wait detail
// "Worktree limit reached" until an active worktree is removed or ctx is cancelled.
func (s *Service) EnsureWorktree(ctx context.Context, req EnsureWorktreeRequest) (Worktree, error) {
	if !turnIDPattern.MatchString(req.ThreadID) {
		return Worktree{}, fmt.Errorf("%w: invalid ThreadID %q", ErrInvalidArgument, req.ThreadID)
	}
	if strings.TrimSpace(req.ProjectID) == "" {
		return Worktree{}, fmt.Errorf("%w: ProjectID is required", ErrInvalidArgument)
	}

	repo, err := s.resolveRepositoryForProject(ctx, req.RepositoryID, req.ProjectID)
	if err != nil {
		return Worktree{}, err
	}

	projectSlug := strings.TrimSpace(req.ProjectSlug)
	if projectSlug == "" {
		projectSlug = req.ProjectID
	}
	threadSlug := strings.TrimSpace(req.ThreadSlug)
	if threadSlug == "" {
		threadSlug = req.ThreadID
	}

	wtDir, err := s.WorktreeDir(projectSlug, req.ThreadID)
	if err != nil {
		return Worktree{}, err
	}

	// Fast-path reuse if this thread already owns an active worktree on disk (never consumes a
	// second slot and never blocks on the cap).
	if existing, ok := s.getActiveWorktree(req.ThreadID); ok {
		if _, statErr := os.Stat(existing.Path); statErr == nil {
			return existing, nil
		}
		// Stale in-memory entry whose directory vanished: remove it before recreating.
		s.releaseWorktreeSlot(req.ThreadID)
	}

	// Acquire a worktree cap slot (strict FIFO wait queue when cap > 0 and active >= cap).
	reused, existing, err := s.acquireWorktreeSlot(ctx, req.ThreadID, req.OnWaiting)
	if err != nil {
		return Worktree{}, err
	}
	if reused {
		return existing, nil
	}

	// From here onward, we hold a reserved slot for req.ThreadID; release it on any failure so
	// waiting callers are woken promptly.
	createdOK := false
	defer func() {
		if !createdOK {
			s.releaseWorktreeSlot(req.ThreadID)
		}
	}()

	// Serialize worktree creation per bare repository (Master Plan C10).
	mu := s.repoMutex("worktree:" + repo.ID)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(wtDir), 0o755); err != nil {
		return Worktree{}, fmt.Errorf("git: create worktree parent dir: %w", err)
	}

	// Ensure hooks path is always wired in the bare repo before attaching a worktree.
	if _, err := s.runGit(ctx, repo.BarePath, "config", "core.hooksPath", s.HooksDir()); err != nil {
		return Worktree{}, fmt.Errorf("git: ensure core.hooksPath: %w", err)
	}

	branch, exists, err := s.pickBranchNameLocked(ctx, repo.BarePath, projectSlug, threadSlug, req.ThreadID, wtDir)
	if err != nil {
		return Worktree{}, err
	}

	if exists {
		if _, err := s.runGit(ctx, repo.BarePath, "worktree", "add", wtDir, branch); err != nil {
			return Worktree{}, fmt.Errorf("git: attach existing branch %s: %w", branch, err)
		}
	} else {
		startPoint := strings.TrimSpace(req.BaseRef)
		if startPoint == "" {
			startPoint = s.resolveDefaultStartPoint(ctx, repo)
		}
		if _, err := s.runGit(ctx, repo.BarePath, "worktree", "add", "-b", branch, wtDir, startPoint); err != nil {
			return Worktree{}, fmt.Errorf("git: worktree add -b %s from %s: %w", branch, startPoint, err)
		}
	}

	canonDir, err := canonicalPath(wtDir)
	if err != nil {
		canonDir = wtDir
	}

	wt := Worktree{
		ThreadID:     req.ThreadID,
		ProjectID:    req.ProjectID,
		RepositoryID: repo.ID,
		Branch:       branch,
		Path:         canonDir,
	}

	// Persist onto SQLite thread row when present (no-op if the caller has not inserted a thread row).
	nowMs := s.now().UnixMilli()
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE thread
			SET repository_id = ?, branch = ?, worktree_path = ?, updated_at = ?
			WHERE id = ?`,
			wt.RepositoryID, wt.Branch, wt.Path, nowMs, wt.ThreadID)
		return err
	}); err != nil {
		// Roll back the git worktree on DB write failure so disk and DB never diverge.
		_, _ = s.runGitUnbounded(context.Background(), repo.BarePath, "worktree", "remove", "--force", canonDir)
		_, _ = s.runGitUnbounded(context.Background(), repo.BarePath, "worktree", "prune")
		return Worktree{}, fmt.Errorf("git: persist thread worktree: %w", err)
	}

	s.wtMu.Lock()
	s.activeWT[wt.ThreadID] = wt
	activeCount := len(s.activeWT)
	s.wtMu.Unlock()
	s.metrics.SetWorktreesActive(activeCount)
	createdOK = true

	return wt, nil
}

// BranchWorktree creates a new thread's branch and worktree rooted at req.FromCommit
// (Master Plan 3.7, C10 Branch).
func (s *Service) BranchWorktree(ctx context.Context, req BranchWorktreeRequest) (Worktree, error) {
	if strings.TrimSpace(req.FromCommit) == "" {
		return Worktree{}, fmt.Errorf("%w: FromCommit is required", ErrInvalidArgument)
	}
	return s.EnsureWorktree(ctx, EnsureWorktreeRequest{
		ThreadID:     req.ThreadID,
		ProjectID:    req.ProjectID,
		ProjectSlug:  req.ProjectSlug,
		ThreadSlug:   req.ThreadSlug,
		RepositoryID: req.RepositoryID,
		BaseRef:      req.FromCommit,
		OnWaiting:    req.OnWaiting,
	})
}

// RemoveWorktree cleanly tears down a thread's worktree via `git worktree remove --force` +
// `git worktree prune` + internal/cleanup.Deleter (for any leftover files), never calling
// os.RemoveAll. Releasing the worktree wakes the next FIFO waiter if any caller is blocked at the cap.
func (s *Service) RemoveWorktree(ctx context.Context, req RemoveWorktreeRequest) error {
	if !turnIDPattern.MatchString(req.ThreadID) {
		return fmt.Errorf("%w: invalid ThreadID %q", ErrInvalidArgument, req.ThreadID)
	}

	wt, ok := s.getActiveWorktree(req.ThreadID)
	if !ok {
		// Attempt lookup from SQLite thread row in case it was created outside this process instance.
		loaded, found, err := s.loadThreadWorktree(ctx, req.ThreadID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: worktree for thread %s", ErrNotFound, req.ThreadID)
		}
		wt = loaded
	}

	repoID := wt.RepositoryID
	if repoID == "" {
		repoID = req.RepositoryID
	}
	repo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return err
	}

	if !req.Force {
		if _, statErr := os.Stat(wt.Path); statErr == nil {
			clean, why, cerr := s.IsCleanAndPushed(ctx, wt.Path)
			if cerr != nil {
				return fmt.Errorf("git: check worktree clean state: %w", cerr)
			}
			if !clean {
				return fmt.Errorf("%w: %s", ErrWorktreeDirty, why)
			}
		}
	}

	// Clear any active turn commit context bound to this worktree before removing files.
	s.clearWorktreeTurnContext(ctx, wt.Path)

	mu := s.repoMutex("worktree:" + repo.ID)
	mu.Lock()
	defer mu.Unlock()

	if _, statErr := os.Stat(wt.Path); statErr == nil {
		if _, err := s.runGit(ctx, repo.BarePath, "worktree", "remove", "--force", wt.Path); err != nil {
			s.log.Warn("git: worktree remove --force failed; falling back to prune+cleanup",
				"thread", wt.ThreadID, "path", wt.Path, "err", err)
		}
		_, _ = s.runGit(ctx, repo.BarePath, "worktree", "prune")

		// If git worktree remove left anything behind, remove empty dir or route through cleanup.Deleter
		// (NEVER os.RemoveAll).
		if _, stillErr := os.Stat(wt.Path); stillErr == nil {
			if remErr := os.Remove(wt.Path); remErr != nil {
				if s.deleter != nil {
					if derr := s.deleter.Delete(ctx, wt.Path); derr != nil && !errors.Is(derr, os.ErrNotExist) {
						return fmt.Errorf("git: cleanup remaining worktree dir %q: %w", wt.Path, derr)
					}
				} else {
					return fmt.Errorf("git: remove leftover worktree dir %q: %w", wt.Path, remErr)
				}
			}
		}
	} else {
		_, _ = s.runGit(ctx, repo.BarePath, "worktree", "prune")
	}

	if req.DeleteBranch && wt.Branch != "" {
		_, _ = s.runGit(ctx, repo.BarePath, "branch", "-D", wt.Branch)
	}

	nowMs := s.now().UnixMilli()
	if err := s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			UPDATE thread
			SET worktree_path = NULL, updated_at = ?
			WHERE id = ?`, nowMs, wt.ThreadID)
		return err
	}); err != nil {
		return fmt.Errorf("git: clear thread worktree_path: %w", err)
	}

	s.releaseWorktreeSlot(wt.ThreadID)
	return nil
}

// ActiveWorktrees returns a sorted snapshot of all currently active worktrees.
func (s *Service) ActiveWorktrees() []Worktree {
	s.wtMu.Lock()
	out := make([]Worktree, 0, len(s.activeWT))
	for _, wt := range s.activeWT {
		if wt.Path != "" {
			out = append(out, wt)
		}
	}
	s.wtMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ThreadID < out[j].ThreadID })
	return out
}

// ActivePaths implements cleanup.ActiveSetProvider so internal/cleanup never deletes active worktrees.
func (s *Service) ActivePaths() []string {
	wts := s.ActiveWorktrees()
	paths := make([]string, 0, len(wts))
	for _, wt := range wts {
		paths = append(paths, wt.Path)
	}
	return paths
}

// JobCachePaths implements cleanup.ActiveSetProvider (git owns no build job caches).
func (s *Service) JobCachePaths() []string { return nil }

// WaitingCount returns the number of callers currently queued waiting on the worktree cap.
func (s *Service) WaitingCount() int {
	s.wtMu.Lock()
	defer s.wtMu.Unlock()
	return len(s.wtWaiters)
}

// IsCleanAndPushed checks whether worktreeDir has no uncommitted changes, no stashes, and its HEAD
// is reachable from a remote ref or refs/guildhall/backup/* (Master Plan 12.7, Dev Plan §5.2).
// Fails closed on any git error or non-worktree directory.
func (s *Service) IsCleanAndPushed(ctx context.Context, worktreeDir string) (bool, string, error) {
	if _, err := os.Stat(filepath.Join(worktreeDir, ".git")); err != nil {
		return false, "not a git worktree (failing closed)", nil
	}
	out, err := s.runGitUnbounded(ctx, worktreeDir, "status", "--porcelain")
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(out) != "" {
		return false, "worktree has uncommitted changes", nil
	}
	out, err = s.runGitUnbounded(ctx, worktreeDir, "stash", "list")
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(out) != "" {
		return false, "worktree has stashed changes", nil
	}
	remoteOut, err := s.runGitUnbounded(ctx, worktreeDir, "branch", "-r", "--contains", "HEAD")
	if err != nil {
		return false, "", err
	}
	if strings.TrimSpace(remoteOut) != "" {
		return true, "", nil
	}
	backupOut, err := s.runGitUnbounded(ctx, worktreeDir, "for-each-ref", "--contains", "HEAD", "refs/guildhall/backup/")
	if err == nil && strings.TrimSpace(backupOut) != "" {
		return true, "", nil
	}
	return false, "worktree has local commits not pushed to any remote ref", nil
}

func (s *Service) getActiveWorktree(threadID string) (Worktree, bool) {
	s.wtMu.Lock()
	defer s.wtMu.Unlock()
	wt, ok := s.activeWT[threadID]
	if !ok || wt.Path == "" {
		return Worktree{}, false
	}
	return wt, true
}

// acquireWorktreeSlot enforces the strict barge-free FIFO cap queue.
// When cap == 0 (disk-normal unlimited), it reserves immediately.
// When cap > 0 and active >= cap (or waiters already queued), the caller appends to wtWaiters,
// emits WorktreeWaitInfo{"Worktree limit reached"}, and blocks until handed a reserved slot or ctx ends.
func (s *Service) acquireWorktreeSlot(ctx context.Context, threadID string, onWaiting func(WorktreeWaitInfo)) (bool, Worktree, error) {
	s.wtMu.Lock()
	if existing, ok := s.activeWT[threadID]; ok && existing.Path != "" {
		s.wtMu.Unlock()
		return true, existing, nil
	}
	if s.worktreeCap <= 0 || (len(s.activeWT) < s.worktreeCap && len(s.wtWaiters) == 0) {
		s.activeWT[threadID] = Worktree{ThreadID: threadID}
		s.wtMu.Unlock()
		return false, Worktree{}, nil
	}

	w := &worktreeWaiter{
		threadID: threadID,
		granted:  make(chan struct{}),
	}
	s.wtWaiters = append(s.wtWaiters, w)
	info := WorktreeWaitInfo{
		ThreadID: threadID,
		Reason:   WaitReasonDisk,
		Message:  WaitDetailWorktreeLimit,
		Active:   len(s.activeWT),
		Cap:      s.worktreeCap,
		Position: len(s.wtWaiters),
	}
	s.wtMu.Unlock()

	if onWaiting != nil {
		onWaiting(info)
	}
	if s.onWaitGlobal != nil {
		s.onWaitGlobal(info)
	}

	select {
	case <-w.granted:
		// If ctx cancelled right as the slot was handed to us, immediately hand it onward.
		if ctx.Err() != nil {
			s.releaseWorktreeSlot(threadID)
			return false, Worktree{}, fmt.Errorf("git: %s: %w", WaitDetailWorktreeLimit, ctx.Err())
		}
		return false, Worktree{}, nil
	case <-ctx.Done():
		s.wtMu.Lock()
		// Remove w from wtWaiters if it hasn't been granted yet.
		removed := false
		for i, item := range s.wtWaiters {
			if item == w {
				s.wtWaiters = append(s.wtWaiters[:i], s.wtWaiters[i+1:]...)
				removed = true
				break
			}
		}
		wasGranted := !removed && !w.released
		s.wtMu.Unlock()
		if wasGranted {
			// Slot was handed to us concurrently with ctx cancellation; pass it to the next waiter.
			s.releaseWorktreeSlot(threadID)
		}
		return false, Worktree{}, fmt.Errorf("git: %s: %w", WaitDetailWorktreeLimit, ctx.Err())
	}
}

func (s *Service) releaseWorktreeSlot(threadID string) {
	s.wtMu.Lock()
	delete(s.activeWT, threadID)
	// Hand the freed slot directly to the head FIFO waiter (preventing barging).
	for len(s.wtWaiters) > 0 && (s.worktreeCap <= 0 || len(s.activeWT) < s.worktreeCap) {
		head := s.wtWaiters[0]
		s.wtWaiters = s.wtWaiters[1:]
		s.activeWT[head.threadID] = Worktree{ThreadID: head.threadID}
		close(head.granted)
	}
	activeCount := 0
	for _, wt := range s.activeWT {
		if wt.Path != "" {
			activeCount++
		}
	}
	s.wtMu.Unlock()
	s.metrics.SetWorktreesActive(activeCount)
}

func (s *Service) resolveRepositoryForProject(ctx context.Context, repoID, projectID string) (Repository, error) {
	if strings.TrimSpace(repoID) != "" {
		return s.GetRepository(ctx, repoID)
	}
	if repo, err := s.GetRepository(ctx, projectID); err == nil {
		return repo, nil
	}
	repos, err := s.ListRepositories(ctx, projectID)
	if err != nil {
		return Repository{}, err
	}
	if len(repos) == 0 {
		return Repository{}, fmt.Errorf("%w: no repository registered for project %s", ErrNotFound, projectID)
	}
	return repos[0], nil
}

func (s *Service) resolveDefaultStartPoint(ctx context.Context, repo Repository) string {
	defBranch := repo.DefaultBranch
	if defBranch == "" {
		defBranch = "main"
	}
	remoteRef := "refs/remotes/origin/" + defBranch
	if _, err := s.runGitUnbounded(ctx, repo.BarePath, "show-ref", "--verify", "--quiet", remoteRef); err == nil {
		return "origin/" + defBranch
	}
	if _, err := s.runGitUnbounded(ctx, repo.BarePath, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		return "HEAD"
	}
	return defBranch
}

// pickBranchNameLocked selects `gh/<project>/<thread-slug>`, disambiguating with a short thread ID
// suffix only if another active worktree already checked out that exact branch name.
func (s *Service) pickBranchNameLocked(ctx context.Context, barePath, projectSlug, threadSlug, threadID, targetDir string) (string, bool, error) {
	base := BranchName(projectSlug, threadSlug)
	exists, checkedOutElsewhere, err := s.branchStateLocked(ctx, barePath, base, targetDir)
	if err != nil {
		return "", false, err
	}
	if !checkedOutElsewhere {
		return base, exists, nil
	}
	suffix := SanitizeSlug(threadID)
	if len(suffix) > 10 {
		suffix = suffix[len(suffix)-10:]
	}
	alt := base + "-" + suffix
	altExists, _, err := s.branchStateLocked(ctx, barePath, alt, targetDir)
	if err != nil {
		return "", false, err
	}
	return alt, altExists, nil
}

func (s *Service) branchStateLocked(ctx context.Context, barePath, branch, targetDir string) (exists bool, checkedOutElsewhere bool, err error) {
	ref := "refs/heads/" + branch
	if _, rerr := s.runGitUnbounded(ctx, barePath, "show-ref", "--verify", "--quiet", ref); rerr != nil {
		return false, false, nil
	}
	out, lerr := s.runGitUnbounded(ctx, barePath, "worktree", "list", "--porcelain")
	if lerr != nil {
		return true, false, fmt.Errorf("git: worktree list: %w", lerr)
	}
	canonTarget, _ := canonicalPath(targetDir)
	var curPath string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if p, ok := strings.CutPrefix(line, "worktree "); ok {
			curPath, _ = canonicalPath(p)
		} else if b, ok := strings.CutPrefix(line, "branch "); ok {
			if b == ref && curPath != "" && curPath != canonTarget {
				return true, true, nil
			}
		} else if line == "" {
			curPath = ""
		}
	}
	return true, false, nil
}

func (s *Service) loadThreadWorktree(ctx context.Context, threadID string) (Worktree, bool, error) {
	var wt Worktree
	var found bool
	err := s.store.Read(ctx, func(r *store.Reader) error {
		row := r.QueryRowContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(repository_id, ''),
			       COALESCE(branch, ''), COALESCE(worktree_path, '')
			FROM thread WHERE id = ?`, threadID)
		if err := row.Scan(&wt.ThreadID, &wt.ProjectID, &wt.RepositoryID, &wt.Branch, &wt.Path); err != nil {
			return err
		}
		found = wt.Path != ""
		return nil
	})
	if err != nil || !found {
		return Worktree{}, false, nil
	}
	if canon, cerr := canonicalPath(wt.Path); cerr == nil {
		wt.Path = canon
	}
	return wt, true, nil
}

func isUnderPath(path, root string) bool {
	cleanPath := filepath.Clean(path)
	cleanRoot := filepath.Clean(root)
	if cleanRoot == string(filepath.Separator) {
		return cleanPath != cleanRoot && strings.HasPrefix(cleanPath, cleanRoot)
	}
	return strings.HasPrefix(cleanPath, cleanRoot+string(filepath.Separator))
}
