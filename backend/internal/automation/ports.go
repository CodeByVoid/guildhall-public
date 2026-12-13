package automation

import (
	"context"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/ledger"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// PolicyAuthorizer wraps *policy.Engine without reading SQLite table `role_grant` directly
// (AGENTS.md §4: only internal/policy reads role_grant).
type PolicyAuthorizer interface {
	LoadActor(ctx context.Context, memberID string) (policy.Actor, error)
	Allow(ctx context.Context, memberID, permission, scope string) (bool, error)
	Evaluate(ctx context.Context, req policy.Request) policy.Decision
	ClassifyRedLine(text string) policy.RedLineResult
}

// AuditEvent is one non-secret audit record emitted by automation.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records automation audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink appends hash-chained audit rows atomically inside a store.Writer transaction.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

// AlertInput is an alert payload routed strictly through internal/alerts (WP-182).
type AlertInput struct {
	Kind       string
	Severity   string // "info" | "warning" | "critical"
	Source     string
	SubjectRef string
	TitleKey   string
	DedupeKey  string
	Detail     map[string]any
}

// AlertRaiser raises and clears operational alerts via internal/alerts.
type AlertRaiser interface {
	Raise(ctx context.Context, in AlertInput) error
	Clear(ctx context.Context, dedupeKey string) error
}

// KillSwitchPort reports whether the P13 kill switch currently pauses automation intake or
// running dispatches for the given scope.
type KillSwitchPort interface {
	IsPaused(ctx context.Context, projectID, ownerID, automationID string) (paused bool, scope string, reason string)
	IsBuildIntakePaused(ctx context.Context, projectID string) bool
}

// HermesRunRequest is passed to HermesRunner for one automation reasoning or reporter step.
// Per Dev Plan §0.2 item 5, sender/owner identity is NEVER placed in Prompt or SystemContext.
type HermesRunRequest struct {
	RunID         string
	AutomationID  string
	StepID        string
	ProjectID     string
	Profile       string // "coordinator" | "reporter" | "coder"
	Prompt        string
	SystemContext string
	Skills        []string
	DataClass     policy.DataClass
	Test          bool
}

// HermesRunResult captures the output and token/cost metering of one Hermes run.
type HermesRunResult struct {
	Output            string
	HermesRunID       string
	Model             string
	ProviderAccountID string
	TokensIn          int64
	TokensOut         int64
	CostMicro         int64
}

// HermesRunner executes a Hermes run for an automation step (or P8 meeting-notes extraction).
// guildd never calls model vendors directly (Dev Plan §0.2 item 2).
type HermesRunner interface {
	RunStep(ctx context.Context, req HermesRunRequest) (HermesRunResult, error)
}

// BuildQueue submits automation build steps strictly through the global build queue (buildq).
type BuildQueue interface {
	Submit(ctx context.Context, spec buildq.SubmitSpec) (*buildq.Job, error)
	GetJob(ctx context.Context, jobID string) (*buildq.Job, error)
}

// SideEffectRequest describes one external side effect executed under L2 (or approved L1).
type SideEffectRequest struct {
	AutomationID   string
	RunID          string
	StepID         string
	ProjectID      string
	OwnerID        string
	IdempotencyKey string
	Kind           string
	Target         string
	Payload        map[string]any
}

// SideEffectResult captures the result of an executed side effect.
type SideEffectResult struct {
	ExternalRef string
	Summary     string
}

// SideEffectExecutor performs external side effects (e.g. via outbox) for L2/approved-L1 steps.
type SideEffectExecutor interface {
	ExecuteSideEffect(ctx context.Context, req SideEffectRequest) (SideEffectResult, error)
}

// BacklogProposalInput describes a backlog item created when a person approves a P8 proposal.
type BacklogProposalInput struct {
	ActorID        string
	ProjectID      string
	Title          string
	Description    string
	SuggestedOwner string
	Priority       string
	IdempotencyKey string
}

// BacklogCreator applies an approved P8 meeting-notes backlog/action proposal.
type BacklogCreator interface {
	CreateBacklogItem(ctx context.Context, in BacklogProposalInput) (itemID string, err error)
}

// ThreadProposalInput describes a shared thread created when a person approves a P8 proposal.
type ThreadProposalInput struct {
	ActorID     string
	ProjectID   string
	Title       string
	Description string
}

// ThreadCreator applies an approved P8 meeting-notes thread proposal.
type ThreadCreator interface {
	CreateSharedThread(ctx context.Context, in ThreadProposalInput) (threadID string, err error)
}

// SchedulerPort integrates automation schedule triggers with internal/scheduler.
type SchedulerPort interface {
	Location() *time.Location
	RegisterEntry(e scheduler.Entry) error
	RegisterHandler(job string, h scheduler.Handler) error
}

// UsageRecorder records token & cost metering rows in the ledger (`usage` table).
type UsageRecorder interface {
	RecordUsage(ctx context.Context, in ledger.UsageInput) (string, error)
}

// BudgetEvaluator evaluates org/project/member nullable budget scopes (R50, Q6).
type BudgetEvaluator interface {
	EvaluateBudgets(ctx context.Context, in ledger.EvaluateBudgetInput) (policy.BudgetDecision, error)
}

// Publisher broadcasts stream events onto Guild Hall topics (e.g. "project:<id>", "hub").
type Publisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// SessionVerifier authenticates Bearer tokens when Handler runs outside api auth middleware.
type SessionVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// Config configures automation.Service behavior. Zero values select WP-302 defaults.
type Config struct {
	// DefaultPageSize is the default ListAutomations / ListRuns page size.
	DefaultPageSize int
	// MaxPageSize caps list page sizes.
	MaxPageSize int
	// Location sets the timezone for cron / schedule triggers (defaults to Scheduler.Location() or UTC).
	Location *time.Location
	// ScheduleTickInterval is the interval registered on SchedulerPort when RegisterWithScheduler is called.
	ScheduleTickInterval time.Duration
	// BuildStepWaitTimeout bounds waiting for a buildq job when WaitForBuildSteps is true.
	BuildStepWaitTimeout time.Duration
	// WaitForBuildSteps controls whether build steps poll/wait for terminal buildq completion or
	// succeed immediately after durable buildq submission (default false: submit & record job ID).
	WaitForBuildSteps bool
}

func (c Config) withDefaults() Config {
	if c.DefaultPageSize <= 0 {
		c.DefaultPageSize = 50
	}
	if c.MaxPageSize <= 0 {
		c.MaxPageSize = 200
	}
	if c.ScheduleTickInterval <= 0 {
		c.ScheduleTickInterval = time.Minute
	}
	if c.BuildStepWaitTimeout <= 0 {
		c.BuildStepWaitTimeout = 30 * time.Second
	}
	return c
}

// Deps supplies collaborators for automation.Service.
type Deps struct {
	Policy      PolicyAuthorizer
	Audit       AuditSink
	Alerts      AlertRaiser
	KillSwitch  KillSwitchPort
	Hermes      HermesRunner
	BuildQueue  BuildQueue
	SideEffects SideEffectExecutor
	Backlog     BacklogCreator
	Threads     ThreadCreator
	Scheduler   SchedulerPort
	Usage       UsageRecorder
	Budgets     BudgetEvaluator
	Publisher   Publisher
	Sessions    SessionVerifier
	Logger      *slog.Logger
	Now         func() time.Time
}

type nopAuditSink struct{}

func (nopAuditSink) Record(context.Context, AuditEvent) error { return nil }

type nopAlertRaiser struct{}

func (nopAlertRaiser) Raise(context.Context, AlertInput) error { return nil }
func (nopAlertRaiser) Clear(context.Context, string) error     { return nil }
