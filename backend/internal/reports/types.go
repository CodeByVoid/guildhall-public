package reports

import (
	"encoding/json"
	"strings"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"google.golang.org/protobuf/proto"
)

// ReportKind identifies a control-plane reporter job type (Master Plan 16.1, C26, WP-129, WP-201).
type ReportKind string

const (
	KindCatchUpCard    ReportKind = "catchup_card"
	KindEveningHandoff ReportKind = "evening_handoff"
	KindMorningBrief   ReportKind = "morning_brief"
	KindDailySummary   ReportKind = "daily_summary"
	KindWeeklySummary  ReportKind = "weekly_summary"

	// KindDailyUpdate is the stored report kind for 08:05 personal daily updates (brief.proto
	// `daily_update`), backed by the `daily_summary` prompt template and schema (WP-201).
	KindDailyUpdate ReportKind = "daily_update"

	// KindCatchUpSummary is the stored report kind for P9 on-demand catch-up summaries (WP-202),
	// backed by the `catchup_card` prompt template and strict JSON schema.
	KindCatchUpSummary ReportKind = "catchup_summary"

	// KindStaleWork is the stored deterministic (zero-model) P4 stale-work report kind (WP-202).
	KindStaleWork ReportKind = "stale_work"
)

// AllReportKinds returns the canonical ordered list of prompt-template report kinds.
func AllReportKinds() []ReportKind {
	return []ReportKind{
		KindCatchUpCard,
		KindEveningHandoff,
		KindMorningBrief,
		KindDailySummary,
		KindWeeklySummary,
	}
}

// Valid reports whether k is one of the five canonical prompt-template ReportKinds.
func (k ReportKind) Valid() bool {
	switch k {
	case KindCatchUpCard, KindEveningHandoff, KindMorningBrief, KindDailySummary, KindWeeklySummary:
		return true
	default:
		return false
	}
}

// ValidStoredKind reports whether k is a valid stored/executed report kind (including daily_update,
// P9 catchup_summary, and P4 stale_work).
func (k ReportKind) ValidStoredKind() bool {
	return k.Valid() || k == KindDailyUpdate || k == KindCatchUpSummary || k == KindStaleWork
}

// TemplateKind returns the prompt template ReportKind backing k.
func (k ReportKind) TemplateKind() ReportKind {
	switch k {
	case KindDailyUpdate:
		return KindDailySummary
	case KindCatchUpSummary:
		return KindCatchUpCard
	default:
		return k
	}
}

// ReportState is the lifecycle state stored in SQLite `report.state` (mirrors brief.proto ReportState).
type ReportState string

const (
	StatePending    ReportState = "pending"
	StateGenerating ReportState = "generating"
	StateReady      ReportState = "ready"
	StateFailed     ReportState = "failed"
	StateMissed     ReportState = "missed"
)

// ToProto converts ReportState to guildhall.v1.ReportState.
func (s ReportState) ToProto() v1.ReportState {
	switch strings.ToLower(strings.TrimSpace(string(s))) {
	case string(StatePending):
		return v1.ReportState_REPORT_STATE_PENDING
	case string(StateGenerating):
		return v1.ReportState_REPORT_STATE_GENERATING
	case string(StateReady):
		return v1.ReportState_REPORT_STATE_READY
	case string(StateFailed):
		return v1.ReportState_REPORT_STATE_FAILED
	case string(StateMissed):
		return v1.ReportState_REPORT_STATE_MISSED
	default:
		return v1.ReportState_REPORT_STATE_UNSPECIFIED
	}
}

// CatchUpTrigger describes why a catch-up card update was initiated.
type CatchUpTrigger string

const (
	TriggerTurnDebounce CatchUpTrigger = "turn_debounce"
	TriggerQuietTimeout CatchUpTrigger = "quiet_timeout"
	TriggerManual       CatchUpTrigger = "manual"
)

// CatchUpStatus lists the canonical status labels accepted in a CatchUpDraft.
var validCatchUpStatuses = map[string]struct{}{
	"in_progress":      {},
	"blocked":          {},
	"needs_input":      {},
	"ready_for_review": {},
	"done":             {},
	"idle":             {},
}

// NoteKindThreadNote explicitly tags P1 evening handoff records as thread notes,
// distinct from WP-183 member deactivation handover checklists (Master Plan 2.1 P1 [V6]).
const NoteKindThreadNote = "thread_note"

// CatchUpDraft is the strict validated JSON payload produced by the `catchup_card` reporter run.
type CatchUpDraft struct {
	Summary   string   `json:"summary"`
	Status    string   `json:"status"`
	Goal      string   `json:"goal,omitempty"`
	Done      []string `json:"done,omitempty"`
	Open      []string `json:"open,omitempty"`
	Decisions []string `json:"decisions"`
	Blockers  []string `json:"blockers"`
	Files     []string `json:"files,omitempty"`
	NextSteps []string `json:"next_steps"`
}

// CatchUpCardRecord combines the wire protobuf CatchUpCard fields with structured fields
// from the validated reporter draft (when available).
type CatchUpCardRecord struct {
	ThreadID      string        `json:"thread_id"`
	Text          string        `json:"text"`
	CoversUpToSeq int64         `json:"covers_up_to_seq"`
	Version       int64         `json:"version"`
	UpdatedAt     int64         `json:"updated_at"`
	UpdatedBy     string        `json:"updated_by"`
	RunID         string        `json:"run_id,omitempty"`
	ReportID      string        `json:"report_id,omitempty"`
	Structured    *CatchUpDraft `json:"structured,omitempty"`
}

// ToProto converts CatchUpCardRecord to guildhall.v1.CatchUpCard.
func (c CatchUpCardRecord) ToProto() *v1.CatchUpCard {
	return &v1.CatchUpCard{
		ThreadId:      c.ThreadID,
		Text:          c.Text,
		UpdatedAt:     c.UpdatedAt,
		UpdatedBy:     c.UpdatedBy,
		Version:       c.Version,
		CoversUpToSeq: c.CoversUpToSeq,
	}
}

// EditCatchUpCardInput updates a thread's catch-up card with optimistic concurrency on ExpectedVersion.
type EditCatchUpCardInput struct {
	ThreadID        string
	ActorID         string
	Text            string
	ExpectedVersion int64
	IdempotencyKey  string
}

// EveningHandoffDraft is the strict validated JSON payload for a P1 18:00 evening handoff thread note.
type EveningHandoffDraft struct {
	Summary      string   `json:"summary,omitempty"`
	NoteKind     string   `json:"note_kind,omitempty"` // always normalized to "thread_note"
	DoneToday    []string `json:"done_today"`
	InProgress   []string `json:"in_progress"`
	Blockers     []string `json:"blockers"`
	OpenPRs      []string `json:"open_prs"`
	TomorrowNext []string `json:"tomorrow_next"`
}

// MorningBriefDraft is the strict validated JSON payload for a morning_brief report (WP-201 hook).
type MorningBriefDraft struct {
	Date          string         `json:"date"`
	Headline      string         `json:"headline"`
	Highlights    []string       `json:"highlights"`
	Blockers      []string       `json:"blockers"`
	ActiveThreads []string       `json:"active_threads"`
	Upcoming      []string       `json:"upcoming"`
	Metrics       map[string]any `json:"metrics,omitempty"`
}

// DailySummaryDraft is the strict validated JSON payload for a daily_summary report (WP-201 hook).
type DailySummaryDraft struct {
	Date       string   `json:"date"`
	Summary    string   `json:"summary"`
	Completed  []string `json:"completed"`
	InProgress []string `json:"in_progress"`
	Blockers   []string `json:"blockers"`
	NextUp     []string `json:"next_up"`
}

// WeeklySummaryDraft is the strict validated JSON payload for a weekly_summary report (WP-201 hook).
type WeeklySummaryDraft struct {
	Week       string         `json:"week"`
	Summary    string         `json:"summary"`
	Shipped    []string       `json:"shipped"`
	InProgress []string       `json:"in_progress"`
	Risks      []string       `json:"risks"`
	OpsSummary map[string]any `json:"ops_summary"`
	NextWeek   []string       `json:"next_week"`
}

// ReportRecord represents one persisted row in SQLite table `report`.
type ReportRecord struct {
	ID          string      `json:"id"`
	Kind        ReportKind  `json:"kind"`
	Scope       string      `json:"scope"`
	Day         string      `json:"day"`
	State       ReportState `json:"state"`
	Body        string      `json:"body"`
	Markdown    string      `json:"markdown,omitempty"`
	RunID       string      `json:"run_id,omitempty"`
	GeneratedAt int64       `json:"generated_at,omitempty"`
}

// ToProto converts ReportRecord to guildhall.v1.Report.
func (r ReportRecord) ToProto() *v1.Report {
	body := r.Markdown
	if body == "" {
		body = r.Body
	}
	out := &v1.Report{
		Id:           r.ID,
		Kind:         string(r.Kind),
		Scope:        r.Scope,
		Date:         r.Day,
		State:        r.State.ToProto(),
		BodyMarkdown: body,
		RunId:        r.RunID,
	}
	if r.GeneratedAt > 0 {
		out.GeneratedAt = proto.Int64(r.GeneratedAt)
	}
	return out
}

// RunRequest describes one Hermes `reporter`-profile invocation dispatched via ReporterRunner.
// By design (Dev Plan §0.2 item 5), RunRequest carries NO sender identity fields.
type RunRequest struct {
	RunID              string          `json:"run_id"`
	Attempt            int             `json:"attempt"` // 1 initial, 2 single schema-retry
	Kind               ReportKind      `json:"kind"`
	Scope              string          `json:"scope"`
	ProjectID          string          `json:"project_id,omitempty"`
	OrgID              string          `json:"org_id,omitempty"`
	ThreadID           string          `json:"thread_id,omitempty"`
	Day                string          `json:"day,omitempty"`
	Profile            string          `json:"profile"` // always "reporter"
	TemplateID         string          `json:"template_id"`
	TemplateVersion    int             `json:"template_version"`
	SystemPrompt       string          `json:"system_prompt"`
	InputJSON          json.RawMessage `json:"input_json"`
	ValidationFeedback string          `json:"validation_feedback,omitempty"`
	TokenCap           int             `json:"token_cap"`
	SchemaID           string          `json:"schema_id"`
}

// RunResult holds the output and metering produced by one ReporterRunner execution.
type RunResult struct {
	RawOutput         string
	ProviderAccountID string
	Model             string
	TokensIn          int64
	TokensOut         int64
	CostMicro         int64
	HermesRunID       string
}

// EveningHandoffItemResult captures the outcome of running P1 evening handoff for one shared thread.
type EveningHandoffItemResult struct {
	ThreadID        string               `json:"thread_id"`
	ProjectID       string               `json:"project_id"`
	ReportID        string               `json:"report_id,omitempty"`
	RunID           string               `json:"run_id,omitempty"`
	ThreadMessageID string               `json:"thread_message_id,omitempty"`
	OutboxID        string               `json:"outbox_id,omitempty"`
	Draft           *EveningHandoffDraft `json:"draft,omitempty"`
	Markdown        string               `json:"markdown,omitempty"`
	Attempts        int                  `json:"attempts"`
	Skipped         bool                 `json:"skipped,omitempty"`
	SkipReason      string               `json:"skip_reason,omitempty"`
	Err             error                `json:"-"`
}

// EveningHandoffBatchResult summarizes a 18:00 evening handoff run across active shared threads.
type EveningHandoffBatchResult struct {
	Day       string                     `json:"day"`
	Triggered int64                      `json:"triggered_at"`
	Items     []EveningHandoffItemResult `json:"items"`
}

// StoredReportEnvelope is the canonical JSON stored in `report.body` so both structured
// fields and rendered markdown survive SQLite persistence cleanly without extra migrations.
type StoredReportEnvelope struct {
	SchemaID        string          `json:"schema_id"`
	TemplateVersion int             `json:"template_version"`
	NoteKind        string          `json:"note_kind,omitempty"`
	Version         int64           `json:"version,omitempty"`
	CoversUpToSeq   int64           `json:"covers_up_to_seq,omitempty"`
	UpdatedAt       int64           `json:"updated_at,omitempty"`
	UpdatedBy       string          `json:"updated_by,omitempty"`
	Confirmed       bool            `json:"confirmed,omitempty"`
	ConfirmedAt     int64           `json:"confirmed_at,omitempty"`
	ConfirmedBy     string          `json:"confirmed_by,omitempty"`
	Edited          bool            `json:"edited,omitempty"`
	ProjectID       string          `json:"project_id,omitempty"`
	DepartmentID    string          `json:"department_id,omitempty"`
	Structured      json.RawMessage `json:"structured"`
	RenderedText    string          `json:"rendered_text"`
	Attempts        int             `json:"attempts,omitempty"`
}

// DailyUpdateRecord extends ReportRecord with confirmation state for 08:05 personal daily updates (P25).
type DailyUpdateRecord struct {
	Report      ReportRecord       `json:"report"`
	MemberID    string             `json:"member_id"`
	ProjectID   string             `json:"project_id,omitempty"`
	Confirmed   bool               `json:"confirmed"`
	ConfirmedAt int64              `json:"confirmed_at,omitempty"`
	ConfirmedBy string             `json:"confirmed_by,omitempty"`
	Edited      bool               `json:"edited,omitempty"`
	Draft       *DailySummaryDraft `json:"draft,omitempty"`
}

// DailyUpdateBatchItem captures one member's outcome during an 08:05 scheduled batch.
type DailyUpdateBatchItem struct {
	MemberID   string             `json:"member_id"`
	ReportID   string             `json:"report_id,omitempty"`
	RunID      string             `json:"run_id,omitempty"`
	Record     *DailyUpdateRecord `json:"record,omitempty"`
	Skipped    bool               `json:"skipped,omitempty"`
	SkipReason string             `json:"skip_reason,omitempty"`
	Err        error              `json:"-"`
}

// DailyUpdateBatchResult summarizes an 08:05 personal daily update scheduled run.
type DailyUpdateBatchResult struct {
	Day       string                 `json:"day"`
	Triggered int64                  `json:"triggered_at"`
	Items     []DailyUpdateBatchItem `json:"items"`
}

// ConfirmDailyUpdateInput captures a member's edit/confirmation of a draft personal daily update.
type ConfirmDailyUpdateInput struct {
	ActorID        string
	ReportID       string
	BodyMarkdown   string // empty keeps existing draft text
	IdempotencyKey string
}

// MorningBriefResult captures the outcome of running the 08:30 morning brief (P23 + Feishu card).
type MorningBriefResult struct {
	Report       ReportRecord       `json:"report"`
	Draft        *MorningBriefDraft `json:"draft,omitempty"`
	OutboxIDs    []string           `json:"outbox_ids,omitempty"`
	Skipped      bool               `json:"skipped,omitempty"`
	SkipReason   string             `json:"skip_reason,omitempty"`
	ActiveProjs  int                `json:"active_projects"`
	LiveThreads  int                `json:"live_threads"`
	MissedBefore bool               `json:"missed_before,omitempty"`
}

// DailyLeadReportItem captures one scope's 18:00 daily lead report output.
type DailyLeadReportItem struct {
	Scope        string             `json:"scope"`
	ProjectID    string             `json:"project_id,omitempty"`
	DepartmentID string             `json:"department_id,omitempty"`
	Report       ReportRecord       `json:"report"`
	Draft        *DailySummaryDraft `json:"draft,omitempty"`
	OutboxID     string             `json:"outbox_id,omitempty"`
	Skipped      bool               `json:"skipped,omitempty"`
	SkipReason   string             `json:"skip_reason,omitempty"`
	Err          error              `json:"-"`
}

// DailyLeadReportBatchResult summarizes an 18:00 daily lead report run.
type DailyLeadReportBatchResult struct {
	Day       string                `json:"day"`
	Triggered int64                 `json:"triggered_at"`
	Items     []DailyLeadReportItem `json:"items"`
}

// WeeklyRouteStat records per-route build counts and p95 queue wait for the Friday 17:00 weekly report.
// Cloud runner routes ALWAYS use the canonical V6 label `cloud: <runner name>`.
type WeeklyRouteStat struct {
	Route        string `json:"route"` // "hub" | "node: <name>" | "cloud: <runner name>" | "window"
	Kind         string `json:"kind"`  // "hub" | "node" | "cloud" | "window"
	Jobs         int    `json:"jobs"`
	FailedJobs   int    `json:"failed_jobs"`
	QueueP50Ms   int64  `json:"queue_p50_ms"`
	QueueP95Ms   int64  `json:"queue_p95_ms"`
	CloudMinutes int64  `json:"cloud_minutes,omitempty"`
	CloudCostMic int64  `json:"cloud_cost_micro,omitempty"`
	CostNote     string `json:"cost_note,omitempty"`
}

// WeeklySwapWearSummary reports hub swap-wear activity and warnings from `metrics_daily` / alerts.
type WeeklySwapWearSummary struct {
	WarningDays       int      `json:"warning_days"`
	WarningDates      []string `json:"warning_dates,omitempty"`
	AlertCount        int      `json:"alert_count"`
	PeakSwapOutBytes  int64    `json:"peak_swapout_bytes"`
	PeakSwapUsedBytes int64    `json:"peak_swap_used_bytes"`
	ThresholdBytes    int64    `json:"threshold_bytes"`
}

// WeeklyExpiryItem represents one signing credential expiring within the next 30 days (or already expired).
type WeeklyExpiryItem struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	Path       string `json:"path"`
	ExpiresDay string `json:"expires_day"`
	DaysLeft   int    `json:"days_left"`
	Expired    bool   `json:"expired,omitempty"`
}

// WeeklyAlertSummary captures V5+V6 alert counts, median ack latency, and escalation-to-all-admins count.
type WeeklyAlertSummary struct {
	Total             int   `json:"total"`
	Critical          int   `json:"critical"`
	Warning           int   `json:"warning"`
	Info              int   `json:"info"`
	AckedCount        int   `json:"acked_count"`
	MedianAckMs       int64 `json:"median_ack_ms,omitempty"`
	EscalatedAllAdmin int   `json:"escalated_all_admins"`
}

// WeeklyBackupStatus reports one backup target's weekly health & restore-test status.
type WeeklyBackupStatus struct {
	Name              string `json:"name"`
	Kind              string `json:"kind"`
	Enabled           bool   `json:"enabled"`
	LastBackupDay     string `json:"last_backup_day,omitempty"`
	LastRestoreDay    string `json:"last_restore_day,omitempty"`
	LastRestoreResult string `json:"last_restore_result,omitempty"`
}

// WeeklyArchiveStatus reports Git archive remote sync status and lag (V6).
type WeeklyArchiveStatus struct {
	Configured bool   `json:"configured"`
	Status     string `json:"status,omitempty"`
	LagSeconds int64  `json:"lag_seconds,omitempty"`
	LastPush   string `json:"last_push,omitempty"`
}

// WeeklyBudgetLine represents one EXPLICITLY configured budget cap (Q6/R50).
// Nil/empty slice means every budget is Unlimited and ZERO budget lines may appear in the report.
type WeeklyBudgetLine struct {
	ScopeKind   string  `json:"scope_kind"`
	ScopeID     string  `json:"scope_id"`
	Period      string  `json:"period,omitempty"`
	CapMicro    int64   `json:"cap_micro"`
	SpentMicro  int64   `json:"spent_micro"`
	PercentUsed float64 `json:"percent_used"`
}

// WeeklyOnDutySlot summarizes one on-duty rotation entry during the week.
type WeeklyOnDutySlot struct {
	MemberID   string `json:"-"` // kept off reporter InputJSON (sender-free invariant)
	MemberName string `json:"-"` // rendered in guildd ops summary, not sent to model
	Kind       string `json:"kind"`
	StartsDay  string `json:"starts_day"`
	EndsDay    string `json:"ends_day"`
}

// WeeklyOpsSummary holds every deterministic V5 + V6 operational metric computed by guildd for
// the Friday 17:00 weekly report (Master Plan C26, Dev Plan §22 WP-201).
type WeeklyOpsSummary struct {
	FromDay               string                `json:"from_day"`
	ToDay                 string                `json:"to_day"`
	WeekLabel             string                `json:"week_label"`
	HubProfile            string                `json:"hub_profile"`
	DiskClass             string                `json:"disk_class"`
	TotalBuilds           int                   `json:"total_builds"`
	FailedBuilds          int                   `json:"failed_builds"`
	QueueWaitP50Ms        int64                 `json:"queue_wait_p50_ms"`
	QueueWaitP95Ms        int64                 `json:"queue_wait_p95_ms"`
	Routes                []WeeklyRouteStat     `json:"routes"`
	NodesUsed             []string              `json:"nodes_used"`
	CloudRunnersUsed      []string              `json:"cloud_runners_used,omitempty"` // canonical `cloud: <runner name>`
	HeavyWindowRuns       int                   `json:"heavy_window_runs"`
	HeavyWindowConfigured bool                  `json:"heavy_window_configured"`
	HeavyWindowStart      string                `json:"heavy_window_start,omitempty"` // dynamic from settings, never hardcoded
	HeavyWindowEnd        string                `json:"heavy_window_end,omitempty"`   // dynamic from settings, never hardcoded
	SwapWear              WeeklySwapWearSummary `json:"swap_wear"`
	Expiries30d           []WeeklyExpiryItem    `json:"expiries_30d"`
	Alerts                WeeklyAlertSummary    `json:"alerts"`
	OnDutyCoverageSlots   int                   `json:"on_duty_coverage_slots"`
	OnDutyPeople          []WeeklyOnDutySlot    `json:"-"` // rendered by guildd, omitted from reporter InputJSON
	BackupTargets         []WeeklyBackupStatus  `json:"backup_targets,omitempty"`
	LastRestoreDrill      string                `json:"last_restore_drill,omitempty"`
	ArchiveRemote         WeeklyArchiveStatus   `json:"archive_remote"`
	CrashCountsByPlat     map[string]int        `json:"crash_counts_by_platform,omitempty"`
	TotalSpendMicro       int64                 `json:"total_spend_micro"`
	ConfiguredBudgets     []WeeklyBudgetLine    `json:"configured_budgets,omitempty"` // OMITTED completely when Unlimited (Q6/R50)
}

// WeeklyReportResult captures the outcome of running the Friday 17:00 weekly report.
type WeeklyReportResult struct {
	Report     ReportRecord        `json:"report"`
	Draft      *WeeklySummaryDraft `json:"draft,omitempty"`
	Ops        WeeklyOpsSummary    `json:"ops"`
	OutboxIDs  []string            `json:"outbox_ids,omitempty"`
	Skipped    bool                `json:"skipped,omitempty"`
	SkipReason string              `json:"skip_reason,omitempty"`
}

// RunOptions controls execution behavior of RunReport / RunCatchUpCard / RunEveningHandoff.
type RunOptions struct {
	// WaitForGate allows the run to wait for memory guard / exclusive window / member turns
	// up to MaxDelay (default 2 h, C26) before marking the scheduled report `missed`.
	// When false (default for interactive/direct calls), gate blocks fail fast with the
	// specific error (ErrMemoryGuard, ErrExclusiveWindow, ErrMemberTurnWaiting).
	WaitForGate bool

	// DueAt optionally records the scheduled due timestamp for C26 2-hour missed-run calculation.
	DueAt int64

	// Force re-runs an evening handoff or scheduled report even if a Ready row already exists for today.
	Force bool
}
