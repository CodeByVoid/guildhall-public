package relay

import (
	"context"
	"log/slog"
	"time"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/blob"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/providers"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Default relay configuration values from Master Plan Part 20 C3 Configuration.
const (
	DefaultMaxTextBytes          = 64 << 10 // 64 KiB (`relay.max_text`)
	DefaultMaxAttachments        = 10       // `relay.max_attachments`
	DefaultQueueMaxLean          = 20       // `relay.queue_max_per_thread` on lean
	DefaultQueueMaxStandardPlus  = 50       // `relay.queue_max_per_thread` on standard / plus
	DefaultStopCooldown          = 3 * time.Second
	DefaultMergeMaxMessages      = 10 // `relay.merge_max_messages` (R49)
	DefaultApprovalDeadlineHours = 24
	DefaultHistoryLimit          = 50
	MaxHistoryLimit              = 200
	DefaultListThreadsPageSize   = 50
	MaxListThreadsPageSize       = 200
)

// QueueMaxForProfile returns C3's profile-bounded queue length cap (20 lean / 50 standard & plus).
func QueueMaxForProfile(name limits.Name) int {
	switch name {
	case limits.Standard, limits.Plus:
		return DefaultQueueMaxStandardPlus
	default:
		return DefaultQueueMaxLean
	}
}

// Config configures the relay Service. Zero values adopt Master Plan C3 defaults; config overrides
// may lower profile caps but never raise them above the active profile (Dev Plan §0.2 item 17).
type Config struct {
	Profile           limits.Name   // defaults to limits.Lean
	MaxTextBytes      int           // defaults to 64 KiB; cannot exceed 64 KiB
	MaxAttachments    int           // defaults to 10; cannot exceed 10
	QueueMaxPerThread int           // defaults to 20 (lean) / 50 (standard, plus); clamped to profile cap
	StopCooldown      time.Duration // defaults to 3 s
	MergeMaxMessages  int           // defaults to 10
	DisableConflict   bool          // false = conflict hint enabled (default per C3 `relay.conflict_hint: true`)
}

func (c Config) normalized() Config {
	if c.Profile == "" {
		c.Profile = limits.Lean
	}
	if c.MaxTextBytes <= 0 || c.MaxTextBytes > DefaultMaxTextBytes {
		c.MaxTextBytes = DefaultMaxTextBytes
	}
	if c.MaxAttachments <= 0 || c.MaxAttachments > DefaultMaxAttachments {
		c.MaxAttachments = DefaultMaxAttachments
	}
	profQueueCap := QueueMaxForProfile(c.Profile)
	if c.QueueMaxPerThread <= 0 || c.QueueMaxPerThread > profQueueCap {
		c.QueueMaxPerThread = profQueueCap
	}
	if c.StopCooldown <= 0 {
		c.StopCooldown = DefaultStopCooldown
	}
	if c.MergeMaxMessages <= 0 || c.MergeMaxMessages > DefaultMergeMaxMessages {
		c.MergeMaxMessages = DefaultMergeMaxMessages
	}
	return c
}

// ResumeMode selects how an interrupted thread resumes (Master Plan 11.4, C3, C4).
type ResumeMode string

const (
	ResumeContinue ResumeMode = "continue"
	ResumeRestart  ResumeMode = "restart"
)

// OfferRequest is passed to TurnScheduler.Offer strictly after a queued message commits to SQLite.
// ConflictHint NEVER contains member names, member IDs, or any sender PII (§0.2 item 5).
type OfferRequest struct {
	ThreadID         string
	TriggerMessageID string
	TriggerSeq       int64
	QueuedCount      int
	ConflictHint     string
}

// OfferResult summarizes TurnScheduler.Offer's admission outcome.
type OfferResult struct {
	Started       bool
	TurnID        string
	WaitingReason string
}

// SteerMessage is delivered to TurnScheduler.Steer for an active running turn.
// SenderID is used strictly for co-sender permission narrowing and audit, NEVER placed in prompt text (§0.2 item 5).
type SteerMessage struct {
	MessageID   string
	Seq         int64
	SenderID    string
	Text        string
	Attachments []*v1.Attachment
}

// ActiveTurnInfo describes the live turn in a thread for StopTurn and Steer validation.
type ActiveTurnInfo struct {
	TurnID      string
	ThreadID    string
	InitiatorID string
	CosenderIDs []string
	State       string
}

// TurnScheduler is the C4 (`internal/turns`, WP-102) port called by relay.
type TurnScheduler interface {
	// Offer notifies the scheduler that threadID has queued messages ready for admission.
	Offer(ctx context.Context, req OfferRequest) (OfferResult, error)
	// Steer attempts to deliver msg into the running turn of threadID.
	// Return ErrSteerUnsupported when no steerable turn is running or the backend does not support steer.
	Steer(ctx context.Context, threadID string, msg SteerMessage) error
	// Stop interrupts the running turn of threadID on behalf of byMemberID.
	Stop(ctx context.Context, threadID, turnID, byMemberID string) error
	// Resume releases an Interrupted thread (Continue or Restart) and optionally starts a replacement turn.
	Resume(ctx context.Context, threadID string, mode ResumeMode, byMemberID, note string) (turnID string, err error)
}

// ActiveTurnInspector may optionally be implemented by TurnScheduler to report an in-memory active turn.
type ActiveTurnInspector interface {
	ActiveTurn(ctx context.Context, threadID string) (ActiveTurnInfo, bool, error)
}

// TurnBatch is the claimed set of queued message(s) starting one agent turn (R49 merge + C3 conflict hint).
// CombinedText and ConflictHint NEVER contain sender identity (§0.2 item 5).
type TurnBatch struct {
	ThreadID          string
	InitiatorID       string // stored on turn & MCP token ONLY; never placed in prompt text
	Messages          []*v1.Message
	MergedMessageSeqs []int64
	CombinedText      string
	Attachments       []*v1.Attachment
	ConflictHint      string
	RemainingQueued   int
}

// BudgetScope identifies one scope in the C8 nullable budget chain (R50, Q6).
type BudgetScope struct {
	ScopeKind string // "thread" | "member" | "project" | "organization"
	ScopeID   string
	Period    string // default "month"
}

// BudgetCheckResult is returned by BudgetChecker.CheckBudget when at least one cap is configured.
type BudgetCheckResult struct {
	Allowed       bool
	Unlimited     bool
	ExceededScope *BudgetScope
	CapMicro      int64
	SpentMicro    int64
	Warnings      []policy.BudgetWarning
}

// BudgetChecker is the C8 (`internal/providers`) port for nullable budgets (R50, Q6).
// Invariant: relay calls CheckBudget ONLY when HasAnyCap returns true. With every budget null
// (Unlimited, the default), CheckBudget is NEVER called and no budget string or error can occur.
type BudgetChecker interface {
	HasAnyCap(ctx context.Context, scopes []BudgetScope) (bool, error)
	CheckBudget(ctx context.Context, scopes []BudgetScope) (BudgetCheckResult, error)
}

// BlobStore is the optional attachment blob store port (`*blob.Store` satisfies it directly).
type BlobStore interface {
	Stat(ctx context.Context, digest string) (blob.Meta, error)
	AddRef(ctx context.Context, w *store.Writer, digest string) error
	ReleaseRef(ctx context.Context, w *store.Writer, digest string) error
}

// OutboxPort is the optional C19 (`internal/outbox`) port (`*outbox.Engine` satisfies it directly).
type OutboxPort interface {
	Plan(ctx context.Context, w *store.Writer, req outbox.PlanRequest) (outbox.SideEffect, error)
	Get(ctx context.Context, id string) (outbox.SideEffect, error)
	ResolveSideEffect(ctx context.Context, id string, action outbox.Action, actor, note string) (outbox.Resolution, error)
}

// AuditSink records standalone audit entries when same-transaction TxAuditSink is unavailable.
type AuditSink interface {
	Record(ctx context.Context, actor, action, target string, details map[string]any) (audit.Record, error)
}

// TxAuditSink appends hash-chained audit entries inside the caller's store.Writer transaction
// (`*audit.Log` satisfies both AuditSink and TxAuditSink directly).
type TxAuditSink interface {
	AppendTx(ctx context.Context, w *store.Writer, e audit.Entry) (audit.Record, error)
}

// FeishuMirror is the optional R7 Feishu topic card update hook (throttled inside internal/feishu).
type FeishuMirror interface {
	NotifyThreadUpdated(ctx context.Context, threadID, projectID string, seq int64)
}

// SignOffProcessor is an optional port for ThreadService.SignOffRelease (R6).
// When nil, relay handles sign-off directly against SQLite (`approval_ref`, `build_job`, `job_approval`).
type SignOffProcessor interface {
	LookupSignOffThread(ctx context.Context, requestID string) (threadID, projectID, jobID string, found bool, err error)
	ProcessSignOff(ctx context.Context, actor policy.Actor, req *v1.SignOffReleaseRequest) (*v1.SignOffRequest, error)
}

// KillSwitchChecker reports whether a kill switch blocks new work for projectID (empty for scratch threads).
type KillSwitchChecker func(ctx context.Context, projectID string) bool

// Deps holds the dependencies injected into relay.Service.
type Deps struct {
	Store      *store.Store // required
	Policy     *policy.Engine
	Turns      TurnScheduler
	Budgets    BudgetChecker
	Blobs      BlobStore
	Outbox     OutboxPort
	Audit      AuditSink
	Feishu     FeishuMirror
	SignOff    SignOffProcessor
	KillSwitch KillSwitchChecker
	Metrics    Metrics
	Logger     *slog.Logger
	Now        func() time.Time
}

// ProvidersBudgetAdapter adapts *providers.Service + *store.Store onto BudgetChecker, enforcing
// the C3/R50 invariant that providers.CheckBudget is called ONLY when at least one cap is non-null.
type ProvidersBudgetAdapter struct {
	store *store.Store
	svc   *providers.Service
}

var _ BudgetChecker = (*ProvidersBudgetAdapter)(nil)

// NewProvidersBudgetAdapter constructs a BudgetChecker backed by providers.Service.
func NewProvidersBudgetAdapter(st *store.Store, svc *providers.Service) *ProvidersBudgetAdapter {
	return &ProvidersBudgetAdapter{store: st, svc: svc}
}

// HasAnyCap checks SQLite `thread.budget_cap_micro` and `budget.cap_micro` without running spend queries.
func (a *ProvidersBudgetAdapter) HasAnyCap(ctx context.Context, scopes []BudgetScope) (bool, error) {
	if a == nil || a.store == nil {
		return false, nil
	}
	return sqlHasAnyBudgetCap(ctx, a.store, scopes)
}

// CheckBudget delegates to providers.Service.CheckBudget when a cap exists.
func (a *ProvidersBudgetAdapter) CheckBudget(ctx context.Context, scopes []BudgetScope) (BudgetCheckResult, error) {
	if a == nil || a.svc == nil {
		return BudgetCheckResult{Allowed: true, Unlimited: true}, nil
	}
	pScopes := make([]providers.BudgetScope, 0, len(scopes))
	for _, sc := range scopes {
		period := sc.Period
		if period == "" {
			period = "month"
		}
		pScopes = append(pScopes, providers.BudgetScope{
			ScopeKind: sc.ScopeKind,
			ScopeID:   sc.ScopeID,
			Period:    period,
		})
	}
	res, err := a.svc.CheckBudget(ctx, pScopes)
	if err != nil {
		return BudgetCheckResult{}, err
	}
	out := BudgetCheckResult{
		Allowed:   res.Allowed,
		Unlimited: res.Unlimited,
	}
	if res.ExceededScope != nil {
		out.ExceededScope = &BudgetScope{
			ScopeKind: res.ExceededScope.ScopeKind,
			ScopeID:   res.ExceededScope.ScopeID,
			Period:    res.ExceededScope.Period,
		}
		for _, w := range res.Warnings {
			if w.ScopeKind == res.ExceededScope.ScopeKind && w.ScopeID == res.ExceededScope.ScopeID {
				out.CapMicro = w.CapMicro
				out.SpentMicro = w.SpentMicro
				break
			}
		}
	}
	for _, w := range res.Warnings {
		out.Warnings = append(out.Warnings, policy.BudgetWarning{
			ScopeKind:  w.ScopeKind,
			ScopeID:    w.ScopeID,
			CapMicro:   w.CapMicro,
			SpentMicro: w.SpentMicro,
			Percent:    w.Level,
		})
	}
	return out, nil
}
