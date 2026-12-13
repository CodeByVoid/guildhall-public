package git

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Repository mirrors a row in SQLite table `repository` (migration 0001_init.sql).
type Repository struct {
	ID             string
	ProjectID      string
	RemoteURL      string
	DefaultBranch  string
	BarePath       string
	SoloMode       bool
	CountCosenders bool
}

// MirrorSpec describes a repository mirror to initialize or register under $GH/repos/.
type MirrorSpec struct {
	// RepositoryID uniquely identifies the repository row in SQLite (e.g. "rep_01...").
	// If empty, ProjectID is used as the repository ID.
	RepositoryID string
	// ProjectID is the owning project ID (e.g. "prj_01..." or project slug). Required.
	ProjectID string
	// ProjectSlug is an optional human slug for the mirror path ($GH/repos/<project>.git).
	// Defaults to a sanitized form of ProjectID.
	ProjectSlug string
	// RepoSlug is an optional repo name when a project owns multiple repositories
	// ($GH/repos/<project>/<repo>.git). When empty or equal to ProjectSlug, $GH/repos/<project>.git
	// is used unless already claimed by another repository.
	RepoSlug string
	// RemoteURL is the upstream Git remote URL or local bare repository path. Required.
	RemoteURL string
	// DefaultBranch is the default branch name (e.g. "main"). Auto-detected from remote HEAD when empty.
	DefaultBranch string
	// BarePath optionally pins the bare mirror path (must stay inside $GH/repos/).
	BarePath string
	// SoloMode and CountCosenders configure per-repository review rules (Master Plan 9.4).
	SoloMode       bool
	CountCosenders bool
}

// BareMirrorPath computes the canonical path for a bare mirror under $GH/repos/.
func (s *Service) BareMirrorPath(projectSlug, repoSlug string) (string, error) {
	p := SanitizeSlug(projectSlug)
	if p == "" {
		return "", fmt.Errorf("%w: project slug is required for bare mirror path", ErrInvalidArgument)
	}
	reposRoot := filepath.Join(s.hubRoot, "repos")
	var rel string
	r := SanitizeSlug(repoSlug)
	if r == "" || r == p {
		rel = p + ".git"
	} else {
		rel = filepath.Join(p, r+".git")
	}
	full := filepath.Join(reposRoot, rel)
	if !isUnderPath(full, reposRoot) {
		return "", fmt.Errorf("%w: mirror path escapes repos root", ErrInvalidArgument)
	}
	return full, nil
}

// EnsureMirror clones (if absent) and configures a bare mirror under $GH/repos/, installs
// core.hooksPath pointing to $GH/hooks/, fetches origin into refs/remotes/origin/*, and upserts
// the repository row in SQLite.
func (s *Service) EnsureMirror(ctx context.Context, spec MirrorSpec) (Repository, error) {
	if strings.TrimSpace(spec.ProjectID) == "" {
		return Repository{}, fmt.Errorf("%w: ProjectID is required", ErrInvalidArgument)
	}
	if strings.TrimSpace(spec.RemoteURL) == "" {
		return Repository{}, fmt.Errorf("%w: RemoteURL is required", ErrInvalidArgument)
	}
	repoID := strings.TrimSpace(spec.RepositoryID)
	if repoID == "" {
		repoID = strings.TrimSpace(spec.ProjectID)
	}
	projectSlug := strings.TrimSpace(spec.ProjectSlug)
	if projectSlug == "" {
		projectSlug = spec.ProjectID
	}

	barePath, err := s.resolveMirrorPath(ctx, repoID, projectSlug, spec.RepoSlug, spec.BarePath)
	if err != nil {
		return Repository{}, err
	}

	mu := s.repoMutex("mirror:" + barePath)
	mu.Lock()
	defer mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(barePath), 0o755); err != nil {
		return Repository{}, fmt.Errorf("git: create mirror parent dir: %w", err)
	}

	isBare, _ := s.isValidBareRepo(ctx, barePath)
	if !isBare {
		// Clone as bare (not --mirror, which would prune/overwrite local thread branches on fetch)
		// and configure explicit remote-tracking refs under refs/remotes/origin/*.
		if _, err := s.runGit(ctx, "", "clone", "--bare", spec.RemoteURL, barePath); err != nil {
			return Repository{}, fmt.Errorf("git: clone bare mirror %q: %w", spec.RemoteURL, err)
		}
	} else {
		// Keep origin URL up to date if the remote moved.
		if _, err := s.runGit(ctx, barePath, "remote", "set-url", "origin", spec.RemoteURL); err != nil {
			// If origin didn't exist yet on a pre-seeded bare repo, add it.
			if _, addErr := s.runGit(ctx, barePath, "remote", "add", "origin", spec.RemoteURL); addErr != nil {
				return Repository{}, fmt.Errorf("git: configure origin remote: %w", err)
			}
		}
	}

	if err := s.configureBareMirrorLocked(ctx, barePath); err != nil {
		return Repository{}, err
	}

	// Fetch remote branches into refs/remotes/origin/* immediately so worktree creation and
	// VerifyBeforePush have accurate remote refs.
	start := s.now()
	if _, err := s.runGit(ctx, barePath, "fetch", "--prune", "origin"); err != nil {
		return Repository{}, fmt.Errorf("git: initial fetch %s: %w", repoID, err)
	}
	s.metrics.ObserveFetch(s.now().Sub(start))

	defBranch := strings.TrimSpace(spec.DefaultBranch)
	if defBranch == "" {
		defBranch = s.detectDefaultBranch(ctx, barePath)
	}

	repo := Repository{
		ID:             repoID,
		ProjectID:      spec.ProjectID,
		RemoteURL:      spec.RemoteURL,
		DefaultBranch:  defBranch,
		BarePath:       barePath,
		SoloMode:       spec.SoloMode,
		CountCosenders: spec.CountCosenders,
	}

	if err := s.upsertRepository(ctx, repo); err != nil {
		return Repository{}, err
	}
	return repo, nil
}

func (s *Service) resolveMirrorPath(ctx context.Context, repoID, projectSlug, repoSlug, explicit string) (string, error) {
	reposRoot := filepath.Join(s.hubRoot, "repos")
	if strings.TrimSpace(explicit) != "" {
		canon, err := canonicalPath(explicit)
		if err != nil {
			return "", fmt.Errorf("git: canonicalize bare path %q: %w", explicit, err)
		}
		if !isUnderPath(canon, reposRoot) {
			return "", fmt.Errorf("%w: bare path %q must be inside %q", ErrInvalidArgument, canon, reposRoot)
		}
		return canon, nil
	}

	// Check if this repoID is already registered in SQLite with a bare_path.
	if existing, err := s.GetRepository(ctx, repoID); err == nil && existing.BarePath != "" {
		return existing.BarePath, nil
	}

	candidate, err := s.BareMirrorPath(projectSlug, repoSlug)
	if err != nil {
		return "", err
	}
	// If another repository already owns candidate (multi-repo project without explicit RepoSlug),
	// disambiguate under $GH/repos/<project>/<repoID>.git.
	if ownerID, err := s.repoIDForBarePath(ctx, candidate); err == nil && ownerID != "" && ownerID != repoID {
		return s.BareMirrorPath(projectSlug, repoID)
	}
	return candidate, nil
}

func (s *Service) configureBareMirrorLocked(ctx context.Context, barePath string) error {
	// Populate refs/remotes/origin/* without overwriting local refs/heads/gh/* thread branches.
	if _, err := s.runGit(ctx, barePath, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
		return fmt.Errorf("git: configure remote.origin.fetch: %w", err)
	}
	if _, err := s.runGit(ctx, barePath, "config", "core.hooksPath", s.HooksDir()); err != nil {
		return fmt.Errorf("git: configure core.hooksPath: %w", err)
	}
	return nil
}

func (s *Service) isValidBareRepo(ctx context.Context, barePath string) (bool, error) {
	if _, err := os.Stat(filepath.Join(barePath, "HEAD")); err != nil {
		return false, err
	}
	out, err := s.runGitUnbounded(ctx, barePath, "rev-parse", "--is-bare-repository")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "true", nil
}

func (s *Service) detectDefaultBranch(ctx context.Context, barePath string) string {
	if out, err := s.runGitUnbounded(ctx, barePath, "symbolic-ref", "--short", "HEAD"); err == nil {
		if b := strings.TrimSpace(out); b != "" {
			return b
		}
	}
	if out, err := s.runGitUnbounded(ctx, barePath, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		b := strings.TrimPrefix(strings.TrimSpace(out), "origin/")
		if b != "" {
			return b
		}
	}
	return "main"
}

func (s *Service) upsertRepository(ctx context.Context, repo Repository) error {
	solo := 0
	if repo.SoloMode {
		solo = 1
	}
	countCo := 0
	if repo.CountCosenders {
		countCo = 1
	}
	return s.store.Tx(ctx, func(w *store.Writer) error {
		_, err := w.ExecContext(ctx, `
			INSERT INTO repository (id, project_id, remote_url, default_branch, bare_path, solo_mode, count_cosenders)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				project_id      = excluded.project_id,
				remote_url      = excluded.remote_url,
				default_branch  = excluded.default_branch,
				bare_path       = excluded.bare_path,
				solo_mode       = excluded.solo_mode,
				count_cosenders = excluded.count_cosenders`,
			repo.ID, repo.ProjectID, repo.RemoteURL, repo.DefaultBranch, repo.BarePath, solo, countCo)
		if err != nil {
			return fmt.Errorf("git: upsert repository %s: %w", repo.ID, err)
		}
		return nil
	})
}

func (s *Service) repoIDForBarePath(ctx context.Context, barePath string) (string, error) {
	var id string
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `SELECT id FROM repository WHERE bare_path = ?`, barePath).Scan(&id)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// GetRepository returns a registered repository by repository ID.
func (s *Service) GetRepository(ctx context.Context, repoID string) (Repository, error) {
	var (
		repo    Repository
		solo    int
		countCo int
	)
	err := s.store.Read(ctx, func(r *store.Reader) error {
		return r.QueryRowContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(remote_url, ''),
			       COALESCE(default_branch, ''), COALESCE(bare_path, ''),
			       solo_mode, count_cosenders
			FROM repository WHERE id = ?`, repoID).Scan(
			&repo.ID, &repo.ProjectID, &repo.RemoteURL, &repo.DefaultBranch, &repo.BarePath, &solo, &countCo)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Repository{}, fmt.Errorf("%w: repository %s", ErrNotFound, repoID)
	}
	if err != nil {
		return Repository{}, fmt.Errorf("git: get repository %s: %w", repoID, err)
	}
	repo.SoloMode = solo != 0
	repo.CountCosenders = countCo != 0
	return repo, nil
}

// ListRepositories returns all registered repositories (or only those belonging to projectID if non-empty).
func (s *Service) ListRepositories(ctx context.Context, projectID string) ([]Repository, error) {
	var out []Repository
	err := s.store.Read(ctx, func(r *store.Reader) error {
		var (
			rows *sql.Rows
			err  error
		)
		if strings.TrimSpace(projectID) != "" {
			rows, err = r.QueryContext(ctx, `
				SELECT id, COALESCE(project_id, ''), COALESCE(remote_url, ''),
				       COALESCE(default_branch, ''), COALESCE(bare_path, ''),
				       solo_mode, count_cosenders
				FROM repository WHERE project_id = ? ORDER BY id`, projectID)
		} else {
			rows, err = r.QueryContext(ctx, `
				SELECT id, COALESCE(project_id, ''), COALESCE(remote_url, ''),
				       COALESCE(default_branch, ''), COALESCE(bare_path, ''),
				       solo_mode, count_cosenders
				FROM repository ORDER BY id`)
		}
		if err != nil {
			return fmt.Errorf("git: list repositories: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				repo    Repository
				solo    int
				countCo int
			)
			if err := rows.Scan(&repo.ID, &repo.ProjectID, &repo.RemoteURL,
				&repo.DefaultBranch, &repo.BarePath, &solo, &countCo); err != nil {
				return fmt.Errorf("git: scan repository: %w", err)
			}
			repo.SoloMode = solo != 0
			repo.CountCosenders = countCo != 0
			out = append(out, repo)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Fetch updates the bare mirror(s) for projectOrRepoID (matching either a repository.id or all
// repositories under repository.project_id). Concurrent callers for the same repository are
// deduplicated into one in-flight `git fetch --prune origin` followed by `git gc --auto`
// (Master Plan 3.7, C10).
func (s *Service) Fetch(ctx context.Context, projectOrRepoID string) error {
	key := strings.TrimSpace(projectOrRepoID)
	if key == "" {
		return fmt.Errorf("%w: projectOrRepoID is required", ErrInvalidArgument)
	}

	var repos []Repository
	if repo, err := s.GetRepository(ctx, key); err == nil {
		repos = []Repository{repo}
	} else if errors.Is(err, ErrNotFound) {
		listed, lerr := s.ListRepositories(ctx, key)
		if lerr != nil {
			return lerr
		}
		if len(listed) == 0 {
			return fmt.Errorf("%w: no repository registered for %s", ErrNotFound, key)
		}
		repos = listed
	} else {
		return err
	}

	var errs []error
	for _, repo := range repos {
		if err := s.fetchSingleRepo(ctx, repo); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) fetchSingleRepo(ctx context.Context, repo Repository) error {
	if repo.BarePath == "" {
		return fmt.Errorf("%w: repository %s has no bare_path", ErrInvalidArgument, repo.ID)
	}

	s.fetchMu.Lock()
	if call, ok := s.inFlightFetch[repo.ID]; ok {
		s.fetchMu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-call.done:
			return call.err
		}
	}
	call := &fetchCall{done: make(chan struct{})}
	s.inFlightFetch[repo.ID] = call
	s.fetchMu.Unlock()

	go func() {
		fetchCtx, cancel := context.WithTimeout(s.baseCtx, s.fetchTimeout)
		defer cancel()

		err := s.doFetchRepo(fetchCtx, repo)

		s.fetchMu.Lock()
		call.err = err
		delete(s.inFlightFetch, repo.ID)
		close(call.done)
		s.fetchMu.Unlock()
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-call.done:
		return call.err
	}
}

func (s *Service) doFetchRepo(ctx context.Context, repo Repository) error {
	start := s.now()
	if _, err := s.runGit(ctx, repo.BarePath, "fetch", "--prune", "origin"); err != nil {
		return fmt.Errorf("git: fetch %s: %w", repo.ID, err)
	}
	s.metrics.ObserveFetch(s.now().Sub(start))

	// Master Plan C10: run `git gc --auto` after fetch (best-effort maintenance).
	if _, err := s.runGit(ctx, repo.BarePath, "gc", "--auto"); err != nil && ctx.Err() == nil {
		s.log.Warn("git: gc --auto failed after fetch", "repo", repo.ID, "err", err)
	}
	return nil
}

// FetchAll fetches every registered repository mirror once (bounded by git.max_procs and deduplicated).
func (s *Service) FetchAll(ctx context.Context) error {
	repos, err := s.ListRepositories(ctx, "")
	if err != nil {
		return err
	}
	var errs []error
	for _, repo := range repos {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if ferr := s.fetchSingleRepo(ctx, repo); ferr != nil {
			errs = append(errs, ferr)
		}
	}
	return errors.Join(errs...)
}

// RunFetchLoop runs the periodic bare-mirror fetch loop (every 5 minutes by default, Master Plan 3.7, C10)
// until ctx is cancelled.
func (s *Service) RunFetchLoop(ctx context.Context) {
	ticker := time.NewTicker(s.fetchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.FetchAll(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("git: periodic mirror fetch completed with errors", "err", err)
			}
		}
	}
}

// Bundle creates a git bundle containing commitSHA from repoID at outPath and enforces R26's
// 2 GiB maximum bundle size (Master Plan C10, Dev Plan §0.4 R26).
func (s *Service) Bundle(ctx context.Context, repoID, commitSHA, outPath string) (int64, error) {
	if strings.TrimSpace(repoID) == "" || strings.TrimSpace(commitSHA) == "" || strings.TrimSpace(outPath) == "" {
		return 0, fmt.Errorf("%w: repoID, commitSHA, and outPath are required", ErrInvalidArgument)
	}
	repo, err := s.GetRepository(ctx, repoID)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return 0, fmt.Errorf("git: create bundle dir: %w", err)
	}
	// Resolve commitSHA to a full object name so bundle ref creation always succeeds.
	resolved, err := s.runGit(ctx, repo.BarePath, "rev-parse", "--verify", commitSHA+"^{commit}")
	if err != nil {
		return 0, fmt.Errorf("git: verify commit %s: %w", commitSHA, err)
	}
	sha := strings.TrimSpace(resolved)
	// Create a temporary ref-free bundle by passing HEAD/branch or creating via a bundle refspec?
	// git bundle create requires a ref (not raw SHA) unless a ref points to it; create via temporary ref.
	tmpRef := "refs/guildhall/tmp-bundle/" + sha[:12]
	if _, err := s.runGit(ctx, repo.BarePath, "update-ref", tmpRef, sha); err != nil {
		return 0, fmt.Errorf("git: create temp bundle ref: %w", err)
	}
	defer func() {
		_, _ = s.runGitUnbounded(context.Background(), repo.BarePath, "update-ref", "-d", tmpRef)
	}()

	if _, err := s.runGit(ctx, repo.BarePath, "bundle", "create", outPath, tmpRef); err != nil {
		return 0, fmt.Errorf("git: bundle create: %w", err)
	}
	info, err := os.Stat(outPath)
	if err != nil {
		return 0, fmt.Errorf("git: stat bundle: %w", err)
	}
	if info.Size() > MaxBundleBytes {
		_ = os.Remove(outPath)
		return 0, fmt.Errorf("%w: %d bytes exceeds %d", ErrBundleTooLarge, info.Size(), MaxBundleBytes)
	}
	return info.Size(), nil
}
