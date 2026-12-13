package reports

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/api"
	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/feishu"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/mempressure"
	"github.com/CodeByVoid/guildhall/backend/internal/outbox"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/settings"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
)

// Default timings and limits from Master Plan Part 16.1, Part 20 C26, and WP-129.
// NOTE: Concurrency caps are NEVER hardcoded here; they come strictly from limits.Caps!
const (
	DefaultCatchUpDebounce     = 60 * time.Second
	DefaultCatchUpQuiet        = 15 * time.Minute
	DefaultMaxDelay            = 2 * time.Hour // C26 `reports.max_delay_h = 2`
	DefaultGatePollInterval    = 5 * time.Second
	DefaultEveningHandoffHour  = 18 // 18:00 hub local time (Master Plan 16.1, WP-129)
	DefaultEveningHandoffMin   = 0
	DefaultMaxTextBytes        = 256 * 1024 // 256 KiB manual CatchUpCard / DailyUpdate edit limit
	DefaultMaxSchemaAttempts   = 2          // 1 initial attempt + 1 retry on schema invalid (WP-129)
	DefaultReporterProfileName = "reporter"
	DefaultLedgerBucketMinutes = 5 // ledger.bucket_min (Master Plan C26)
	SystemActorID              = "system"
	ReporterActorID            = "reporter"
)

// Clock abstracts wall time and scheduled callbacks for deterministic debounce (60 s),
// quiet timeout (15 min), 18:00 handoff, and 2 h missed-run tests. `*testkit.FakeClock` satisfies it.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, fn func()) (cancel func())
}

type realClock struct {
	now func() time.Time
}

func (c realClock) Now() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c realClock) AfterFunc(d time.Duration, fn func()) func() {
	t := time.AfterFunc(d, fn)
	return func() { t.Stop() }
}

// ReporterRunner executes a single `reporter`-profile Hermes run.
// guildd NEVER calls a model directly (Dev Plan §0.2 item 2); every report job executes through this port.
type ReporterRunner interface {
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// ReporterRunnerFunc adapts a plain function to ReporterRunner.
type ReporterRunnerFunc func(ctx context.Context, req RunRequest) (RunResult, error)

// Run invokes f(ctx, req).
func (f ReporterRunnerFunc) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	return f(ctx, req)
}

// MemoryGuardPort reports the live hub memory guard level (`*mempressure.Guard` satisfies directly).
type MemoryGuardPort interface {
	Status() mempressure.Status
}

// ExclusiveWindowChecker reports whether the hub exclusive heavy-job window is currently active.
type ExclusiveWindowChecker interface {
	IsExclusiveWindowActive(ctx context.Context) bool
}

// MemberTurnChecker reports whether any member turn is currently queued/waiting.
// Per Master Plan C26 & 21.5, reporter runs always yield to waiting member turns.
type MemberTurnChecker interface {
	HasWaitingMemberTurns() bool
}

// KillSwitchChecker reports whether the P13 kill switch currently blocks unattended runs for projectID.
// Matches `turns.KillSwitchChecker` and `ledger.Service.KillSwitchChecker()`.
type KillSwitchChecker func(ctx context.Context, projectID string) bool

// OutboxPort plans durable side-effect intents inside the caller's SQLite writer transaction.
type OutboxPort interface {
	PlanTx(ctx context.Context, w *store.Writer, req outbox.PlanRequest) (outbox.SideEffect, error)
}

type outboxEngineAdapter struct {
	eng *outbox.Engine
}

// NewOutboxPort adapts *outbox.Engine to OutboxPort so evening handoff & report deliveries
// commit atomically alongside the report row inside store.Tx.
func NewOutboxPort(eng *outbox.Engine) OutboxPort {
	if eng == nil {
		return nil
	}
	return outboxEngineAdapter{eng: eng}
}

func (a outboxEngineAdapter) PlanTx(ctx context.Context, w *store.Writer, req outbox.PlanRequest) (outbox.SideEffect, error) {
	return a.eng.Plan(ctx, w, req)
}

// AuditEvent is one structured audit record emitted by reports (never contains secrets or private text).
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records standalone audit entries.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional AuditSink extension that appends audit rows inside store.Tx.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

type auditLogAdapter struct {
	log *audit.Log
}

// NewAuditSink adapts *audit.Log onto TxAuditSink.
func NewAuditSink(log *audit.Log) TxAuditSink {
	if log == nil {
		return nil
	}
	return auditLogAdapter{log: log}
}

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := strings.TrimSpace(ev.Actor)
	if actor == "" {
		actor = SystemActorID
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

func (a auditLogAdapter) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := strings.TrimSpace(ev.Actor)
	if actor == "" {
		actor = SystemActorID
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Alert is a non-secret operational alert forwarded to internal/alerts (`alerts.Raise`, AGENTS.md §4).
type Alert struct {
	Kind       string         // e.g. "schedule_failed" (C26)
	Severity   string         // "warning"
	Source     string         // "reports"
	SubjectRef string         // e.g. "evening_handoff:thr_..."
	DedupeKey  string         // e.g. "schedule_failed:evening_handoff"
	Detail     map[string]any // redacted non-secret detail
}

// AlertSink forwards operational alerts to internal/alerts (reports never writes table `alert` directly).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
}

// UsageEntry records reporter run token and cost metering billed to the project's organization
// with system initiator (Master Plan 16.1, C26).
type UsageEntry struct {
	RunID             string
	OrgID             string
	ProjectID         string
	ThreadID          string
	ProviderAccountID string
	Model             string
	TokensIn          int64
	TokensOut         int64
	CostMicro         int64
	At                int64
}

// UsageMeter records usage rows for reporter runs. When nil, Service inserts directly into table `usage`.
type UsageMeter interface {
	RecordUsage(ctx context.Context, entry UsageEntry) error
}

// ThreadAuthorizer optionally verifies shared-thread read/write permission for manual
// GetCatchUpCard / EditCatchUpCard calls. Private-thread creator-only isolation is ALWAYS enforced
// directly in code before calling ThreadAuthorizer (Dev Plan §0.2 item 22).
type ThreadAuthorizer interface {
	CanAccessSharedThread(ctx context.Context, actorID, projectID, threadID string, write bool) (bool, error)
}

// MissedJobScheduler optionally links reports.Service to *scheduler.Scheduler so BriefService.GenerateNow
// can execute and clear scheduler-recorded missed morning brief jobs atomically (WP-201).
type MissedJobScheduler interface {
	ListMissedJobs(ctx context.Context) ([]scheduler.MissedJob, error)
	RunMissedJob(ctx context.Context, actor, job string, dueAtMs int64) (scheduler.MissedJob, error)
}

// TokenVerifier verifies Bearer access tokens for standalone Connect handler calls when api auth
// middleware has not already placed identity.Session in ctx.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// StreamPublisher optionally publishes stream events when callers inspect published events directly
// in addition to durable SQLite `event` rows written inside store.Tx.
type StreamPublisher interface {
	Publish(ctx context.Context, topic, event string, payload any) error
}

// Config configures a reports.Service.
// Every concurrency cap comes strictly from Caps (`limits.Caps`, Dev Plan §0.2 item 17).
type Config struct {
	// Caps is the immutable hub profile limits struct. Zero value defaults to lean (8 GB baseline, R46).
	Caps limits.Caps

	// MaxConcurrentRuns optionally LOWERS concurrency below Caps.ReporterRuns().
	// Values above Caps.ReporterRuns() are refused/clamped to Caps.ReporterRuns() (Dev Plan §0.2 item 17).
	MaxConcurrentRuns int

	// CatchUpDebounce is the debounce delay after each completed turn (default 60 s, Master Plan 16.1).
	CatchUpDebounce time.Duration

	// CatchUpQuiet is the idle quiet duration before refreshing a dirty thread's catch-up card (default 15 min).
	CatchUpQuiet time.Duration

	// MaxDelay is the maximum pause window before a deferred scheduled report is marked `missed` (default 2 h, C26).
	MaxDelay time.Duration

	// GatePollInterval is the interval used when waiting for a temporary gate condition to clear (default 5 s).
	GatePollInterval time.Duration

	// EveningHandoffHour / EveningHandoffMinute configure the P1 evening handoff hub local time (default 18:00).
	EveningHandoffHour   int
	EveningHandoffMinute int

	// EveningHandoffAllDays runs the built-in 18:00 schedule every calendar day when true;
	// false (default) runs on workdays (Mon–Fri, matching scheduler.JobReport1800 CadenceWorkdays).
	EveningHandoffAllDays bool

	// Location is the hub's local timezone for 08:05/08:30/17:00/18:00 schedules and day boundaries (default time.Local).
	Location *time.Location

	// PromptsDir optionally points to `ops/prompts/reports/` on disk. When empty, built-in templates
	// kept in exact parity with `ops/prompts/reports/` are used.
	PromptsDir string

	// TokenCaps optionally overrides output token caps per ReportKind (`reports.token_cap.<job>`, C26).
	TokenCaps map[ReportKind]int

	// DefaultFeishuChatID is an optional fallback Feishu chat ID when a project has no `feishu_group_id`.
	DefaultFeishuChatID string

	// BriefFeishuChatID is the Feishu chat ID for 08:30 morning brief and Friday 17:00 weekly report cards.
	// Falls back to DefaultFeishuChatID when empty.
	BriefFeishuChatID string

	// LeadFeishuChatID is the Feishu chat ID for 18:00 team-level daily lead report cards.
	// Falls back to DefaultFeishuChatID when empty.
	LeadFeishuChatID string

	// CardLocale sets the Feishu card language (`zh-Hans` or `en`; defaults to `zh-Hans`, R22).
	CardLocale feishu.Locale

	// DeepLinks configures "Open in Guild Hall" links on Feishu brief and report cards.
	DeepLinks feishu.DeepLinkConfig

	// DefaultOrgID is used when a thread/project has no organization ID for usage metering.
	DefaultOrgID string

	// BucketMinutes sets ledger active-time bucket duration in minutes (default 5, C26).
	BucketMinutes int

	// MaxTextBytes caps manual EditCatchUpCard and ConfirmDailyUpdate text size (default 256 KiB).
	MaxTextBytes int

	// StaleThreshold is the idle threshold used by the P4 stale-work detector (default 24 h, WP-202).
	StaleThreshold time.Duration

	// DecisionWikiTarget is the default Feishu Wiki node/document target for P7 decision mirroring (WP-202).
	DecisionWikiTarget string
}

func (c Config) withDefaults(logger *slog.Logger) (Config, int) {
	if c.Caps.Name() == "" {
		c.Caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	if c.CatchUpDebounce <= 0 {
		c.CatchUpDebounce = DefaultCatchUpDebounce
	}
	if c.CatchUpQuiet <= 0 {
		c.CatchUpQuiet = DefaultCatchUpQuiet
	}
	if c.MaxDelay <= 0 {
		c.MaxDelay = DefaultMaxDelay
	}
	if c.GatePollInterval <= 0 {
		c.GatePollInterval = DefaultGatePollInterval
	}
	if c.EveningHandoffHour == 0 && c.EveningHandoffMinute == 0 {
		c.EveningHandoffHour = DefaultEveningHandoffHour
	}
	if c.Location == nil {
		c.Location = time.Local
	}
	if c.MaxTextBytes <= 0 {
		c.MaxTextBytes = DefaultMaxTextBytes
	}
	if c.StaleThreshold <= 0 {
		c.StaleThreshold = DefaultStaleThreshold
	}
	if c.BucketMinutes <= 0 {
		c.BucketMinutes = DefaultLedgerBucketMinutes
	}
	if c.CardLocale == "" {
		c.CardLocale = feishu.LocaleZhHans
	} else {
		c.CardLocale = feishu.NormalizeLocale(string(c.CardLocale))
	}

	profileCap := c.Caps.ReporterRuns()
	if profileCap <= 0 {
		profileCap = 1
	}
	effectiveCap := profileCap
	if c.MaxConcurrentRuns > 0 {
		if c.MaxConcurrentRuns < profileCap {
			effectiveCap = c.MaxConcurrentRuns
		} else if c.MaxConcurrentRuns > profileCap && logger != nil {
			logger.Warn("reports.max_concurrent_runs exceeds hub profile cap; clamping to profile cap",
				"code", "cap_exceeds_profile",
				"requested", c.MaxConcurrentRuns,
				"profile", string(c.Caps.Name()),
				"cap", profileCap,
			)
		}
	}
	return c, effectiveCap
}

// Deps bundles all injectable collaborators for reports.Service.
type Deps struct {
	Store           *store.Store // required
	Runner          ReporterRunner
	MemoryGuard     MemoryGuardPort
	ExclusiveWindow ExclusiveWindowChecker
	MemberTurns     MemberTurnChecker
	KillSwitch      KillSwitchChecker
	Outbox          OutboxPort
	OutputFilter    *feishu.OutputFilter // optional; defaults to feishu.NewOutputFilter(nil)
	Audit           AuditSink
	Alerts          AlertSink
	Usage           UsageMeter
	Authorizer      ThreadAuthorizer
	Policy          *policy.Engine     // optional; enforces role/scope checks for TeamService & BriefService (AGENTS.md §4)
	Settings        *settings.Registry // optional; reads dynamic exclusive window & active-time settings (AGENTS.md §4)
	Scheduler       MissedJobScheduler // optional; clears missed schedule_run rows on BriefService.GenerateNow
	Verifier        TokenVerifier      // optional; fallback Bearer verification for standalone RPC handlers
	Idempotency     *api.IdempotencyStore
	Publisher       StreamPublisher
	Metrics         Metrics
	Clock           Clock            // optional; takes precedence over Now
	Now             func() time.Time // optional; used when Clock is nil
	Logger          *slog.Logger
}
