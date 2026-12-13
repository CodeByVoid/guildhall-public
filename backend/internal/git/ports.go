package git

import (
	"context"
	"fmt"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/tokens"
)

// GitHubTokenBroker mints narrowed single-repository GitHub App installation tokens using the
// `guildhall-hub` App (R10, Master Plan C8). Satisfied directly by *tokens.Broker.
type GitHubTokenBroker interface {
	MintGitHubAppToken(ctx context.Context, req tokens.GitHubMintRequest) (tokens.GitHubHandout, error)
}

// GitHubPullRequest represents a pull request returned by the GitHub REST API.
type GitHubPullRequest struct {
	Number  int
	Title   string
	Body    string
	State   string // "open", "closed"
	Merged  bool
	Draft   bool
	HeadRef string
	HeadSHA string
	BaseRef string
	HTMLURL string
	Labels  []string
}

// GitHubPRCommit represents a commit belonging to a pull request returned by GitHub REST API.
type GitHubPRCommit struct {
	SHA         string
	Message     string
	AuthorName  string
	AuthorEmail string
	AuthorLogin string
}

// GitHubPRReview represents a pull request review returned by the GitHub REST API.
type GitHubPRReview struct {
	ID          int64
	UserLogin   string
	State       string // "APPROVED", "CHANGES_REQUESTED", "COMMENTED", "DISMISSED", "PENDING"
	CommitID    string
	SubmittedAt time.Time
}

// GitHubPRComment represents an issue/PR comment returned by the GitHub REST API.
type GitHubPRComment struct {
	ID      int64
	Body    string
	HTMLURL string
}

// GitHubMergeResult represents the response from PUT /repos/{owner}/{repo}/pulls/{number}/merge.
type GitHubMergeResult struct {
	Merged  bool
	SHA     string
	Message string
}

// GitHubCreatePRInput configures POST /repos/{owner}/{repo}/pulls.
type GitHubCreatePRInput struct {
	Title string
	Body  string
	Head  string
	Base  string
	Draft bool
}

// GitHubUpdatePRInput configures PATCH /repos/{owner}/{repo}/pulls/{number}.
type GitHubUpdatePRInput struct {
	Title string
	Body  string
}

// GitHubMergePRInput configures PUT /repos/{owner}/{repo}/pulls/{number}/merge.
type GitHubMergePRInput struct {
	CommitTitle   string
	CommitMessage string
	SHA           string
	MergeMethod   string // "merge", "squash", "rebase"
}

// GitHubCommitStatusInput configures POST /repos/{owner}/{repo}/statuses/{sha}.
type GitHubCommitStatusInput struct {
	State       string // "pending", "success", "failure", "error"
	Context     string
	Description string
	TargetURL   string
}

// GitHubClient speaks the GitHub REST API endpoints required by WP-108.
// Implementations must never log tokens or include token material in returned errors.
type GitHubClient interface {
	ListOpenPRs(ctx context.Context, token secrets.Secret, owner, repo, headBranch string) ([]GitHubPullRequest, error)
	GetPR(ctx context.Context, token secrets.Secret, owner, repo string, number int) (GitHubPullRequest, error)
	CreatePR(ctx context.Context, token secrets.Secret, owner, repo string, in GitHubCreatePRInput) (GitHubPullRequest, error)
	UpdatePR(ctx context.Context, token secrets.Secret, owner, repo string, number int, in GitHubUpdatePRInput) (GitHubPullRequest, error)
	AddLabels(ctx context.Context, token secrets.Secret, owner, repo string, number int, labels []string) error
	CreatePRComment(ctx context.Context, token secrets.Secret, owner, repo string, number int, body string) (GitHubPRComment, error)
	ListPRComments(ctx context.Context, token secrets.Secret, owner, repo string, number int) ([]GitHubPRComment, error)
	MergePR(ctx context.Context, token secrets.Secret, owner, repo string, number int, in GitHubMergePRInput) (GitHubMergeResult, error)
	ListPRCommits(ctx context.Context, token secrets.Secret, owner, repo string, number int) ([]GitHubPRCommit, error)
	ListPRReviews(ctx context.Context, token secrets.Secret, owner, repo string, number int) ([]GitHubPRReview, error)
	CreateCommitStatus(ctx context.Context, token secrets.Secret, owner, repo, sha string, in GitHubCommitStatusInput) error
}

// LockChecker verifies a branch lock's fencing token immediately before write/push operations
// (Master Plan 11.2, C10; Dev Plan §16.3). Satisfied by *locks.Manager.
type LockChecker interface {
	Check(ctx context.Context, resource string, token int64) error
}

// AuditEvent is one audit record emitted by the git service (Master Plan C10, C11).
type AuditEvent struct {
	Actor      string
	OnBehalfOf string
	Action     string
	Target     string
	Detail     map[string]any
}

// AuditSink records git audit events (e.g. git.commit_recorded).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// WorktreeWaitInfo describes why an EnsureWorktree/BranchWorktree caller is waiting in the FIFO
// worktree cap queue (Master Plan C10, Dev Plan §22 WP-107).
type WorktreeWaitInfo struct {
	ThreadID string
	Reason   string // WaitReasonDisk ("disk")
	Message  string // WaitDetailWorktreeLimit ("Worktree limit reached")
	Active   int
	Cap      int
	Position int // 1-based FIFO position in the wait queue
}

// Metrics records Master Plan C10 observability counters, histograms, and gauges.
type Metrics interface {
	IncPush(result string)
	ObserveFetch(d time.Duration)
	SetWorktreesActive(n int)
	IncSecretFinding(rule string)
	IncReviewCheck(state string)
}

type nopMetrics struct{}

func (nopMetrics) IncPush(string)             {}
func (nopMetrics) ObserveFetch(time.Duration) {}
func (nopMetrics) SetWorktreesActive(int)     {}
func (nopMetrics) IncSecretFinding(string)    {}
func (nopMetrics) IncReviewCheck(string)      {}

// PromMetrics registers Master Plan C10 git metric families on *metrics.Registry.
type PromMetrics struct {
	pushTotal       *metrics.CounterVec
	fetchSeconds    *metrics.Histogram
	worktreesActive *metrics.Gauge
	secretFindings  *metrics.CounterVec
	reviewCheck     *metrics.CounterVec
}

var _ Metrics = (*PromMetrics)(nil)

// RegisterMetrics registers the Master Plan C10 git service metric families on reg.
func RegisterMetrics(reg *metrics.Registry) (*PromMetrics, error) {
	if reg == nil {
		return nil, fmt.Errorf("git: metrics registry is required")
	}
	pushTotal, err := reg.RegisterCounterVec(
		"guildhall_git_push_total",
		"Git push operations attempted by result.",
		"result",
	)
	if err != nil {
		return nil, fmt.Errorf("git: register guildhall_git_push_total: %w", err)
	}
	fetchSeconds, err := reg.RegisterHistogram(
		"guildhall_git_fetch_seconds",
		"Duration of bare mirror git fetch operations in seconds.",
		[]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
	)
	if err != nil {
		return nil, fmt.Errorf("git: register guildhall_git_fetch_seconds: %w", err)
	}
	worktreesActive, err := reg.RegisterGauge(
		"guildhall_git_worktrees_active",
		"Current number of active thread worktrees on the hub.",
	)
	if err != nil {
		return nil, fmt.Errorf("git: register guildhall_git_worktrees_active: %w", err)
	}
	secretFindings, err := reg.RegisterCounterVec(
		"guildhall_secret_findings_total",
		"Secret scan findings detected by gitleaks rule.",
		"rule",
	)
	if err != nil {
		return nil, fmt.Errorf("git: register guildhall_secret_findings_total: %w", err)
	}
	reviewCheck, err := reg.RegisterCounterVec(
		"guildhall_review_check_total",
		"Non-author review commit status publications by state.",
		"state",
	)
	if err != nil {
		return nil, fmt.Errorf("git: register guildhall_review_check_total: %w", err)
	}
	return &PromMetrics{
		pushTotal:       pushTotal,
		fetchSeconds:    fetchSeconds,
		worktreesActive: worktreesActive,
		secretFindings:  secretFindings,
		reviewCheck:     reviewCheck,
	}, nil
}

func (m *PromMetrics) IncPush(result string) {
	if m != nil && m.pushTotal != nil {
		m.pushTotal.With(result).Inc()
	}
}

func (m *PromMetrics) ObserveFetch(d time.Duration) {
	if m != nil && m.fetchSeconds != nil {
		m.fetchSeconds.Observe(d.Seconds())
	}
}

func (m *PromMetrics) SetWorktreesActive(n int) {
	if m != nil && m.worktreesActive != nil {
		m.worktreesActive.Set(float64(n))
	}
}

func (m *PromMetrics) IncSecretFinding(rule string) {
	if m != nil && m.secretFindings != nil {
		m.secretFindings.With(rule).Inc()
	}
}

func (m *PromMetrics) IncReviewCheck(state string) {
	if m != nil && m.reviewCheck != nil {
		m.reviewCheck.With(state).Inc()
	}
}
