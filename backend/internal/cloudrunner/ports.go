package cloudrunner

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// RoleChecker verifies admin permissions without reading table `role_grant` directly (AGENTS.md §4).
type RoleChecker interface {
	IsAdmin(ctx context.Context, memberID string) (bool, error)
}

// SessionVerifier authenticates Connect RPC callers when middleware did not inject a session.
type SessionVerifier interface {
	VerifyAccessToken(ctx context.Context, accessToken string) (identity.Session, error)
}

// SecretStore encrypts and decrypts write-only runner tokens under `secrets/`.
type SecretStore interface {
	Put(ctx context.Context, ref string, val secrets.Secret) error
	Get(ctx context.Context, ref string) (secrets.Secret, error)
	Delete(ctx context.Context, ref string) error
	Exists(ref string) (bool, error)
}

// AuditEvent is one hash-chained audit entry emitted by cloudrunner.
// Details MUST NEVER contain raw runner tokens or credentials.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records cloudrunner audit events atomically inside a store.Writer transaction.
type AuditSink interface {
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// Alert is an operational alert delivered to internal/alerts (Dev Plan §1 boundary: ONLY
// internal/alerts writes to SQLite table `alert`).
type Alert struct {
	Kind       string
	Severity   string // "info" | "warning" | "critical"
	Source     string
	SubjectRef string
	DedupeKey  string
	Params     map[string]string
	Detail     map[string]any
}

// AlertRaiser raises operational alerts through internal/alerts (WP-182).
type AlertRaiser interface {
	Raise(ctx context.Context, alert Alert) error
}

// UsageRecord describes billed cloud runner minutes written into the usage ledger (C26).
type UsageRecord struct {
	JobID               string
	RunnerID            string
	OrgID               string
	Minutes             int64
	CostRatePerMinMicro *int64
	At                  time.Time
}

// UsageLedger records cloud runner minutes in table `usage` (implemented by internal/ledger).
type UsageLedger interface {
	RecordCloudRunnerUsage(ctx context.Context, rec UsageRecord) error
}

// EventPublisher broadcasts live stream events on topic `"hub"` (`cloudrunner.changed`,
// `test.progress`, `test.completed`).
type EventPublisher interface {
	Publish(ctx context.Context, topic, eventType string, payload any) error
}

// QueueReconciler triggers route re-evaluation in buildq when runners are enabled, disabled,
// deleted, or hit a configured spend cap.
type QueueReconciler interface {
	Reconcile(ctx context.Context) error
}

// QueuePort is the subset of *buildq.Queue used by the WP-503 CLOUD execution engine.
// *buildq.Queue satisfies QueuePort directly.
type QueuePort interface {
	TryClaimForCloud(ctx context.Context, runnerID string) (*buildq.ClaimedJob, error)
	ReportState(ctx context.Context, jobID string, state buildq.State, label string) error
	AppendLog(ctx context.Context, chunk buildq.LogChunk) error
	Finish(ctx context.Context, jobID string, report buildq.FinishReport) (*buildq.Job, error)
	WatchCancel(ctx context.Context, jobID string) bool
	Reconcile(ctx context.Context) error
}

// PushRefRequest describes an ephemeral cloud build ref push to `refs/guildhall/cloud/<job_id>`.
type PushRefRequest struct {
	JobID      string
	ProjectID  string
	Repository string
	RepoPath   string
	SrcCommit  string
	Patch      []byte
	RemoteRef  string
}

// PushRefResult reports the remote ref and commit SHA pushed for a cloud job.
type PushRefResult struct {
	RemoteRef string
	CommitSHA string
	Summary   string
}

// GitRefPusher pushes a job's commit/patch to `refs/guildhall/cloud/<job_id>` and cleans up
// the temporary remote ref after the cloud job finishes (WP-503).
type GitRefPusher interface {
	PushJobRef(ctx context.Context, req PushRefRequest) (PushRefResult, error)
	DeleteJobRef(ctx context.Context, repository, remoteRef string) error
}

// DriverConfig supplies resolved non-secret settings and the short-lived decrypted token to a
// ProviderDriver call. Drivers MUST NEVER log or echo Token.
type DriverConfig struct {
	RunnerID   string
	RunnerName string
	Provider   Provider
	Repository string
	Labels     []string
	Token      string // short-lived decrypted credential; never logged or returned
	WorkflowID string
}

// RepoCheckResult is returned by ProviderDriver.CheckAccess.
type RepoCheckResult struct {
	Repository    string
	DefaultBranch string
	Private       bool
	RunnerLabels  []string
}

// DispatchRequest is passed to ProviderDriver.Dispatch for both real jobs and smoke test jobs.
type DispatchRequest struct {
	JobID          string
	IsTest         bool
	SourceRepo     string // application repo (or runner repo for smoke test)
	Ref            string // e.g. refs/guildhall/cloud/<job_id>
	CommitSHA      string
	Command        string
	CwdRel         string
	Labels         []string
	WorkflowRef    string // branch/ref in the workflow repo (default "main")
	TimeoutSeconds int32
}

// RunRef identifies an active or completed remote workflow run on a cloud provider.
type RunRef struct {
	Provider   Provider
	Repository string
	RunID      string
	HTMLURL    string
	Dispatched time.Time
}

// RunStatus represents one poll snapshot from ProviderDriver.Poll.
type RunStatus struct {
	Status       string // "queued" | "in_progress" | "completed"
	Conclusion   string // "" | "success" | "failure" | "cancelled" | "timed_out"
	QueueSeconds int64
	RunSeconds   int64
	StartedAt    *time.Time
	CompletedAt  *time.Time
	HTMLURL      string
}

// IsTerminal reports whether the remote workflow run has reached a terminal state.
func (s RunStatus) IsTerminal() bool {
	return s.Status == "completed"
}

// DownloadedArtifact holds one artifact payload retrieved from a completed cloud run.
type DownloadedArtifact struct {
	Name        string
	ContentType string
	Data        []byte
}

// ProviderDriver abstracts cloud runner backends (`github_actions` built-in, plus pluggable
// `other` provider drivers registered via Config.Drivers or Service.RegisterDriver).
type ProviderDriver interface {
	Provider() Provider
	CheckAccess(ctx context.Context, cfg DriverConfig) (RepoCheckResult, error)
	Dispatch(ctx context.Context, cfg DriverConfig, req DispatchRequest) (RunRef, error)
	Poll(ctx context.Context, cfg DriverConfig, ref RunRef) (RunStatus, error)
	Logs(ctx context.Context, cfg DriverConfig, ref RunRef) ([]byte, error)
	Artifacts(ctx context.Context, cfg DriverConfig, ref RunRef) ([]DownloadedArtifact, error)
	Cancel(ctx context.Context, cfg DriverConfig, ref RunRef) error
}

// Metrics records Master Plan C12 cloud runner Prometheus series.
type Metrics interface {
	IncJob(runner, result string)
	ObserveQueueToStart(seconds float64)
	AddMinutes(runner string, minutes int64)
}

// Config configures Service and its WP-503 execution engine.
type Config struct {
	// GitHubAPIBase overrides the GitHub REST API base URL (default "https://api.github.com").
	GitHubAPIBase string
	// WorkflowID is the workflow file or ID dispatched on GitHub Actions (default "guildhall-cloud-runner.yml").
	WorkflowID string
	// WorkflowRef is the git ref of the workflow repository used for workflow_dispatch (default "main").
	WorkflowRef string
	// PollInterval controls how often active cloud runs are polled (default 15 s per C12).
	PollInterval time.Duration
	// WorkerTick controls how often the background claim loop checks for queued jobs (default 2 s).
	WorkerTick time.Duration
	// StartTimeout bounds queue-to-start wait before raising cloud_runner_failed (default 15 min per 23.3).
	StartTimeout time.Duration
	// RunTimeout bounds total cloud job wall-clock duration (default 60 min).
	RunTimeout time.Duration
	// BackoffPeriod temporarily skips a runner after dispatch/poll failure (default 5 min per C12).
	BackoffPeriod time.Duration
	// MaxConcurrent is the per-runner concurrent cloud job limit (default 1 per C12).
	MaxConcurrent int
	// MaxArtifactBytes caps individual downloaded artifacts (default 100 MiB).
	MaxArtifactBytes int64
	// HTTPClient is optionally used by the built-in GitHubActionsDriver.
	HTTPClient *http.Client
	// Drivers optionally registers additional or custom ProviderDriver implementations (e.g. ProviderOther).
	Drivers map[Provider]ProviderDriver
}

func (c Config) withDefaults() Config {
	if c.GitHubAPIBase == "" {
		c.GitHubAPIBase = DefaultGitHubAPIBase
	}
	if c.WorkflowID == "" {
		c.WorkflowID = DefaultWorkflowID
	}
	if c.WorkflowRef == "" {
		c.WorkflowRef = "main"
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.WorkerTick <= 0 {
		c.WorkerTick = 2 * time.Second
	}
	if c.StartTimeout <= 0 {
		c.StartTimeout = DefaultStartTimeout
	}
	if c.RunTimeout <= 0 {
		c.RunTimeout = DefaultRunTimeout
	}
	if c.BackoffPeriod <= 0 {
		c.BackoffPeriod = DefaultBackoffPeriod
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = DefaultMaxConcurrent
	}
	if c.MaxArtifactBytes <= 0 {
		c.MaxArtifactBytes = blob.DefaultMaxPutBytes
	}
	return c
}

// Deps holds injectable dependencies for cloudrunner.Service.
// Store and Secrets are required for full operation; all other ports are nil-safe.
type Deps struct {
	Store     *store.Store
	Secrets   SecretStore
	Blobs     *blob.Store
	Outbox    *outbox.Engine
	Queue     QueuePort
	Reconcile QueueReconciler
	GitPusher GitRefPusher
	Ledger    UsageLedger
	Alerts    AlertRaiser
	Audit     AuditSink
	Roles     RoleChecker
	Sessions  SessionVerifier
	Publisher EventPublisher
	Metrics   Metrics
	Logger    *slog.Logger
	Now       func() time.Time
}
