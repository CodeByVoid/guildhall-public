package git

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/cleanup"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Default service settings (Master Plan Part 20 C10, Dev Plan §0.4 R26).
const (
	DefaultFetchInterval      = 5 * time.Minute
	DefaultFetchTimeout       = 2 * time.Minute
	DefaultGitTimeout         = 60 * time.Second
	DefaultReviewPollInterval = 60 * time.Second // Master Plan 9.4, C10: poll GitHub every 60 s
	MaxBundleBytes            = 2 << 30          // 2 GiB (R26)
)

// Options configures a git Service.
type Options struct {
	// HubRoot is the Guild Hall data root ($GH, e.g. /Users/guildhall/GuildHall). Required.
	HubRoot string
	// Store is the SQLite hub store (required for repository, thread, and commit_record persistence).
	Store *store.Store
	// Caps supplies immutable hub profile and disk-class limits (required).
	Caps limits.Caps
	// Locks verifies branch fencing tokens before recording commits and before pushing. Optional.
	Locks LockChecker
	// Deleter is the guarded internal/cleanup.Deleter used for cleaning up scratch/leftover dirs.
	// Optional; if nil, git worktree remove --force + single-file os.Remove are used (never os.RemoveAll).
	Deleter *cleanup.Deleter
	// Audit receives git.* audit events (e.g. git.commit_recorded). Optional.
	Audit AuditSink
	// Metrics receives C10 Prometheus observations. Optional.
	Metrics Metrics
	// Logger overrides slog.Default().
	Logger *slog.Logger
	// GitBinary overrides the "git" binary path (e.g. from ops/toolchains.lock.yaml).
	GitBinary string
	// InternalURL is guildd's loopback HTTP base URL (e.g. "http://127.0.0.1:8481") used by the
	// post-commit hook to call /internal/git/v1/RecordCommit. Optional; can also be updated via
	// SetInternalURL after a listener starts.
	InternalURL string
	// FetchInterval overrides the default 5-minute periodic mirror fetch interval.
	FetchInterval time.Duration
	// FetchTimeout overrides the per-fetch timeout (default 2 min).
	FetchTimeout time.Duration
	// MaxProcs optionally lowers git.max_procs below the profile cap (1 lean / 2 standard / 4 plus).
	// Values above the profile cap are clamped to the profile cap (Dev Plan §0.2 item 17).
	MaxProcs int
	// WorktreeCapOverride optionally lowers Caps.WorktreesActiveCap() (or sets a positive cap when
	// disk-normal has 0 = unlimited). Values above a non-zero profile cap are clamped (ADR 0030).
	WorktreeCapOverride int
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
	// OnWorktreeWaiting is an optional hub-wide observer called whenever a caller waits for a
	// worktree cap slot (in addition to any per-call EnsureWorktreeRequest.OnWaiting callback).
	OnWorktreeWaiting func(WorktreeWaitInfo)
	// Tokens mints narrowed single-repository `guildhall-hub` GitHub App installation tokens (R10).
	// Satisfied directly by *tokens.Broker. Optional.
	Tokens GitHubTokenBroker
	// Outbox executes git.push, git.open_pr, git.comment_pr, git.merge_pr, and git.backup_push intents.
	// Optional; can also be attached later via SetOutbox.
	Outbox *outbox.Engine
	// GitHub overrides the default HTTPGitHubClient used for PR and commit-status API calls. Optional.
	GitHub GitHubClient
	// GitHubAPIBase overrides https://api.github.com when GitHub is nil. Optional.
	GitHubAPIBase string
	// GitHubHTTPClient overrides the *http.Client used by HTTPGitHubClient when GitHub is nil. Optional.
	GitHubHTTPClient *http.Client
	// ReviewPollInterval overrides the default 60-second non-author review poll interval (Master Plan 9.4).
	ReviewPollInterval time.Duration
	// ResolveGitHubRepo optionally maps a Repository row to a GitHub ("owner", "repo") pair when
	// RemoteURL is not a GitHub URL (e.g. local bare remotes in tests). Falls back to ParseGitHubRepo.
	ResolveGitHubRepo func(Repository) (owner, repo string, ok bool)
}

type fetchCall struct {
	done chan struct{}
	err  error
}

type worktreeWaiter struct {
	threadID string
	granted  chan struct{}
	released bool
}

type publishedReviewStatus struct {
	headSHA     string
	state       string
	description string
}

// Service owns bare repository mirrors, per-thread worktrees, git hook installation, active turn
// commit contexts, SQLite commit_record/pr_record persistence, pre-push verification, outbox-backed
// pushes & pull requests, non-author review checks, and nightly backup ref pushes (Master Plan C10).
type Service struct {
	hubRoot            string
	store              *store.Store
	caps               limits.Caps
	locks              LockChecker
	deleter            *cleanup.Deleter
	audit              AuditSink
	metrics            Metrics
	log                *slog.Logger
	gitBin             string
	fetchInterval      time.Duration
	fetchTimeout       time.Duration
	reviewPollInterval time.Duration
	maxProcs           int
	worktreeCap        int
	now                func() time.Time
	onWaitGlobal       func(WorktreeWaitInfo)
	tokens             GitHubTokenBroker
	github             GitHubClient
	resolveGHRepo      func(Repository) (owner, repo string, ok bool)

	hookKey string

	outboxMu sync.RWMutex
	outbox   *outbox.Engine

	ghSlugMu  sync.RWMutex
	ghRepoMap map[string]string // repoID -> "owner/repo"

	statusMu     sync.Mutex
	lastStatuses map[string]publishedReviewStatus // "repoID#number" -> last published commit status

	urlMu     sync.RWMutex
	intURL    string
	baseCtx   context.Context
	baseStop  context.CancelFunc
	procSem   chan struct{}
	repoMusMu sync.Mutex
	repoMus   map[string]*sync.Mutex

	fetchMu       sync.Mutex
	inFlightFetch map[string]*fetchCall

	turnMu        sync.RWMutex
	activeTurns   map[string]TurnCommitContext // turnID -> ctx
	worktreeTurns map[string]string            // canonical worktree path -> turnID

	wtMu      sync.Mutex
	activeWT  map[string]Worktree // threadID -> Worktree (includes reserved slots)
	wtWaiters []*worktreeWaiter
}

// New initializes the git Service, creates required hub subdirectories, generates or loads the
// mode-0600 hook HMAC key, installs the four hook scripts in $GH/hooks/, and loads existing active
// worktrees from SQLite (if any).
func New(opts Options) (*Service, error) {
	if strings.TrimSpace(opts.HubRoot) == "" {
		return nil, fmt.Errorf("%w: HubRoot is required", ErrInvalidArgument)
	}
	if opts.Store == nil {
		return nil, fmt.Errorf("%w: Store is required", ErrInvalidArgument)
	}
	if opts.Caps.Name() == "" {
		return nil, fmt.Errorf("%w: valid limits.Caps is required", ErrInvalidArgument)
	}

	if err := os.MkdirAll(opts.HubRoot, 0o755); err != nil {
		return nil, fmt.Errorf("git: create hub root %q: %w", opts.HubRoot, err)
	}
	canonRoot, err := canonicalPath(opts.HubRoot)
	if err != nil {
		return nil, fmt.Errorf("git: canonicalize hub root %q: %w", opts.HubRoot, err)
	}

	for _, sub := range []string{"repos", "worktrees", "hooks", "scratch", "run", "run/turns"} {
		perm := os.FileMode(0o755)
		if strings.HasPrefix(sub, "run") {
			perm = 0o700
		}
		if err := os.MkdirAll(filepath.Join(canonRoot, filepath.FromSlash(sub)), perm); err != nil {
			return nil, fmt.Errorf("git: create hub subdir %s: %w", sub, err)
		}
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	m := opts.Metrics
	if m == nil {
		m = nopMetrics{}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	gitBin := strings.TrimSpace(opts.GitBinary)
	if gitBin == "" {
		gitBin = "git"
	}
	fetchInterval := opts.FetchInterval
	if fetchInterval <= 0 {
		fetchInterval = DefaultFetchInterval
	}
	fetchTimeout := opts.FetchTimeout
	if fetchTimeout <= 0 {
		fetchTimeout = DefaultFetchTimeout
	}
	reviewPollInterval := opts.ReviewPollInterval
	if reviewPollInterval <= 0 {
		reviewPollInterval = DefaultReviewPollInterval
	}

	ghClient := opts.GitHub
	if ghClient == nil {
		var ghErr error
		ghClient, ghErr = NewHTTPGitHubClient(GitHubClientConfig{
			APIBase:    opts.GitHubAPIBase,
			HTTPClient: opts.GitHubHTTPClient,
		})
		if ghErr != nil {
			return nil, ghErr
		}
	}

	profileMaxProcs := profileGitMaxProcs(opts.Caps.Name())
	maxProcs := profileMaxProcs
	if opts.MaxProcs > 0 && opts.MaxProcs < maxProcs {
		maxProcs = opts.MaxProcs
	}

	wtCap := opts.Caps.WorktreesActiveCap()
	if opts.WorktreeCapOverride > 0 {
		if wtCap == 0 || opts.WorktreeCapOverride < wtCap {
			wtCap = opts.WorktreeCapOverride
		}
	}

	baseCtx, baseStop := context.WithCancel(context.Background())

	s := &Service{
		hubRoot:            canonRoot,
		store:              opts.Store,
		caps:               opts.Caps,
		locks:              opts.Locks,
		deleter:            opts.Deleter,
		audit:              opts.Audit,
		metrics:            m,
		log:                logger,
		gitBin:             gitBin,
		fetchInterval:      fetchInterval,
		fetchTimeout:       fetchTimeout,
		reviewPollInterval: reviewPollInterval,
		maxProcs:           maxProcs,
		worktreeCap:        wtCap,
		now:                nowFn,
		onWaitGlobal:       opts.OnWorktreeWaiting,
		tokens:             opts.Tokens,
		github:             ghClient,
		resolveGHRepo:      opts.ResolveGitHubRepo,
		outbox:             opts.Outbox,
		ghRepoMap:          make(map[string]string),
		lastStatuses:       make(map[string]publishedReviewStatus),
		intURL:             strings.TrimRight(strings.TrimSpace(opts.InternalURL), "/"),
		baseCtx:            baseCtx,
		baseStop:           baseStop,
		procSem:            make(chan struct{}, maxProcs),
		repoMus:            make(map[string]*sync.Mutex),
		inFlightFetch:      make(map[string]*fetchCall),
		activeTurns:        make(map[string]TurnCommitContext),
		worktreeTurns:      make(map[string]string),
		activeWT:           make(map[string]Worktree),
	}

	hookKey, err := s.ensureHookKey()
	if err != nil {
		baseStop()
		return nil, err
	}
	s.hookKey = hookKey

	if err := s.InstallHooks(); err != nil {
		baseStop()
		return nil, err
	}

	if err := s.loadExistingWorktrees(context.Background()); err != nil {
		baseStop()
		return nil, err
	}

	return s, nil
}

// Close cancels any background git fetches started by this Service.
func (s *Service) Close() {
	s.baseStop()
}

// HubRoot returns the canonical hub data root path ($GH).
func (s *Service) HubRoot() string { return s.hubRoot }

// MaxProcs returns the effective hub-wide git child process cap (1 lean / 2 standard / 4 plus).
func (s *Service) MaxProcs() int { return s.maxProcs }

// WorktreeCap returns the effective active worktree cap (12 on disk-small, 0 = unlimited on disk-normal).
func (s *Service) WorktreeCap() int { return s.worktreeCap }

// SetInternalURL sets or updates guildd's loopback HTTP base URL used by post-commit hooks.
func (s *Service) SetInternalURL(rawURL string) {
	s.urlMu.Lock()
	s.intURL = strings.TrimRight(strings.TrimSpace(rawURL), "/")
	s.urlMu.Unlock()
}

func (s *Service) internalURL() string {
	s.urlMu.RLock()
	defer s.urlMu.RUnlock()
	return s.intURL
}

// SetOutbox attaches or replaces the outbox engine used by Plan* helpers and nightly backup pushes.
func (s *Service) SetOutbox(eng *outbox.Engine) {
	s.outboxMu.Lock()
	s.outbox = eng
	s.outboxMu.Unlock()
}

func (s *Service) outboxEngine() *outbox.Engine {
	s.outboxMu.RLock()
	defer s.outboxMu.RUnlock()
	return s.outbox
}

// SetGitHubRepo explicitly binds a repository ID to a GitHub "owner/repo" slug (used when RemoteURL
// points to a local bare remote or custom hostname while PRs/statuses target GitHub).
func (s *Service) SetGitHubRepo(repoID, ownerRepo string) error {
	repoID = strings.TrimSpace(repoID)
	if repoID == "" {
		return fmt.Errorf("%w: repoID is required", ErrInvalidArgument)
	}
	owner, name, ok := ParseGitHubRepo(ownerRepo)
	if !ok {
		return fmt.Errorf("%w: invalid GitHub repository %q (want owner/repo)", ErrInvalidArgument, ownerRepo)
	}
	s.ghSlugMu.Lock()
	s.ghRepoMap[repoID] = owner + "/" + name
	s.ghSlugMu.Unlock()
	return nil
}

// resolveGitHubCoords determines (owner, repo) for a repository from explicit override, registered
// mapping, Options.ResolveGitHubRepo, or repo.RemoteURL.
func (s *Service) resolveGitHubCoords(repo Repository, override string) (owner, name string, ok bool) {
	if strings.TrimSpace(override) != "" {
		return ParseGitHubRepo(override)
	}
	s.ghSlugMu.RLock()
	mapped := s.ghRepoMap[repo.ID]
	s.ghSlugMu.RUnlock()
	if mapped != "" {
		if o, n, good := ParseGitHubRepo(mapped); good {
			return o, n, true
		}
	}
	if s.resolveGHRepo != nil {
		if o, n, good := s.resolveGHRepo(repo); good {
			return o, n, true
		}
	}
	return ParseGitHubRepo(repo.RemoteURL)
}

// profileGitMaxProcs returns Master Plan C10's git.max_procs cap (1 / 2 / 4).
func profileGitMaxProcs(profileName limits.Name) int {
	switch profileName {
	case limits.Lean:
		return 1
	case limits.Standard:
		return 2
	case limits.Plus:
		return 4
	default:
		return 1
	}
}

func (s *Service) repoMutex(repoKey string) *sync.Mutex {
	s.repoMusMu.Lock()
	defer s.repoMusMu.Unlock()
	mu, ok := s.repoMus[repoKey]
	if !ok {
		mu = &sync.Mutex{}
		s.repoMus[repoKey] = mu
	}
	return mu
}

// acquireProcSlot enforces Master Plan C10's hub-wide git.max_procs concurrency cap (1/2/4).
func (s *Service) acquireProcSlot(ctx context.Context) error {
	select {
	case s.procSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) releaseProcSlot() {
	<-s.procSem
}

// runGit executes a hub-initiated git subprocess bounded by the git.max_procs semaphore.
func (s *Service) runGit(ctx context.Context, dir string, args ...string) (string, error) {
	if err := s.acquireProcSlot(ctx); err != nil {
		return "", fmt.Errorf("git %s: waiting for proc slot: %w", strings.Join(args, " "), err)
	}
	defer s.releaseProcSlot()

	return s.runGitUnbounded(ctx, dir, args...)
}

func (s *Service) runGitUnbounded(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, s.gitBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// Prevent git from hanging on interactive credential prompts.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		return stdout.String(), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, errMsg)
	}
	return stdout.String(), nil
}

func (s *Service) loadExistingWorktrees(ctx context.Context) error {
	var loaded []Worktree
	err := s.store.Read(ctx, func(r *store.Reader) error {
		rows, err := r.QueryContext(ctx, `
			SELECT id, COALESCE(project_id, ''), COALESCE(repository_id, ''),
			       COALESCE(branch, ''), COALESCE(worktree_path, '')
			FROM thread
			WHERE worktree_path IS NOT NULL AND worktree_path <> ''`)
		if err != nil {
			return fmt.Errorf("git: load existing worktrees: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var wt Worktree
			if err := rows.Scan(&wt.ThreadID, &wt.ProjectID, &wt.RepositoryID, &wt.Branch, &wt.Path); err != nil {
				return fmt.Errorf("git: scan existing worktree: %w", err)
			}
			if _, statErr := os.Stat(wt.Path); statErr == nil {
				if canon, cerr := canonicalPath(wt.Path); cerr == nil {
					wt.Path = canon
				}
				loaded = append(loaded, wt)
			}
		}
		return rows.Err()
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	s.wtMu.Lock()
	for _, wt := range loaded {
		s.activeWT[wt.ThreadID] = wt
	}
	count := len(s.activeWT)
	s.wtMu.Unlock()
	s.metrics.SetWorktreesActive(count)
	return nil
}

func (s *Service) recordAudit(ctx context.Context, ev AuditEvent) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Record(ctx, ev); err != nil {
		s.log.Error("git: audit write failed", "action", ev.Action, "target", ev.Target, "err", err)
	}
}
