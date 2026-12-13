package ledger

import (
	"time"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
)

// DefaultBucketMinutes is the active-time bucket duration (Master Plan 16.3 & C26).
const DefaultBucketMinutes = 5

// LabelUnlimited is the canonical English label for a null budget cap (R50, Q6).
const LabelUnlimited = "Unlimited"

// Daily log entry kinds (dailylog.proto + WP-127).
const (
	DailyLogKindCommit   = "commit"
	DailyLogKindPR       = "pr"
	DailyLogKindBuild    = "build"
	DailyLogKindRun      = "run"
	DailyLogKindDecision = "decision"
	DailyLogKindStage    = "stage"
	DailyLogKindNote     = "note"
)

// ValidDailyLogKind reports whether kind is a supported daily_log_entry kind.
func ValidDailyLogKind(kind string) bool {
	switch kind {
	case DailyLogKindCommit, DailyLogKindPR, DailyLogKindBuild, DailyLogKindRun,
		DailyLogKindDecision, DailyLogKindStage, DailyLogKindNote:
		return true
	default:
		return false
	}
}

// DailyLogEntry is one row in table `daily_log_entry` (dailylog.proto DailyLogEntry).
type DailyLogEntry struct {
	ID        string
	ProjectID string
	Day       string // YYYY-MM-DD
	Kind      string
	Ref       string
	Body      string
	At        int64 // ms UTC (encoded in ULID)
}

// ToProto converts DailyLogEntry to *guildhallv1.DailyLogEntry.
func (e DailyLogEntry) ToProto() *v1.DailyLogEntry {
	return &v1.DailyLogEntry{
		Id:        e.ID,
		ProjectId: e.ProjectID,
		Day:       e.Day,
		Kind:      e.Kind,
		Ref:       e.Ref,
		Body:      e.Body,
		At:        e.At,
	}
}

// DailyLogInput creates one daily_log_entry row.
type DailyLogInput struct {
	ProjectID string
	Day       string // optional YYYY-MM-DD; defaults to UTC date of At
	Kind      string
	Ref       string
	Body      string
	At        time.Time // optional; defaults to Service.now()
}

// RunDailyLogInput records a run completion in the project daily log (WP-127 step 1).
type RunDailyLogInput struct {
	ProjectID   string
	RunID       string
	Kind        string
	State       string
	InitiatorID string
	Summary     string
	At          time.Time
}

// PRDailyLogInput records a PR event in the project daily log (WP-127 step 1).
type PRDailyLogInput struct {
	ProjectID    string
	RepositoryID string
	PRNumber     int
	Title        string
	State        string // e.g. "opened", "merged", "closed"
	MergeSHA     string
	AuthorID     string
	At           time.Time
}

// BuildDailyLogInput records a build job completion in the project daily log (WP-127 step 1).
type BuildDailyLogInput struct {
	ProjectID  string
	JobID      string
	Kind       string
	State      string
	Route      string
	DurationMs int64
	Summary    string
	At         time.Time
}

// DailyLogResult is returned by GetDailyLog.
type DailyLogResult struct {
	Entries []DailyLogEntry
	Summary string
}

// ListDailyLogInput filters daily_log_entry rows across dates.
type ListDailyLogInput struct {
	ProjectID string
	FromDate  string // inclusive YYYY-MM-DD (optional)
	ToDate    string // inclusive YYYY-MM-DD (optional)
	Kinds     []string
	PageToken string
	PageSize  int
}

// ListDailyLogResult is returned by ListDailyLogEntries.
type ListDailyLogResult struct {
	Entries       []DailyLogEntry
	NextPageToken string
}

// ActivityPingInput is one foreground activity heartbeat from a client (Master Plan 16.3, R38).
type ActivityPingInput struct {
	MemberID         string
	DeviceID         string
	Focused          bool
	HadInputLast5Min bool
	At               time.Time // optional; defaults to Service.now()
}

// ActivityPingResult describes whether an ActivityPing was persisted or discarded.
type ActivityPingResult struct {
	Stored      bool
	CountsOnly  bool
	BucketStart int64
	Reason      string // "", "not_active", "disabled_by_setting", "privacy_ack_required"
}

// UsageInput records one model token/cost metering row in table `usage`.
type UsageInput struct {
	TurnID            string
	RunID             string
	OrgID             string
	ProviderAccountID string
	Model             string
	TokensIn          int64
	TokensOut         int64
	CostMicro         int64
	At                time.Time
}

// CloudRunnerUsageInput records runner minutes in table `usage` (Master Plan C26).
type CloudRunnerUsageInput struct {
	JobID               string
	RunnerID            string
	OrgID               string
	Minutes             int64
	CostRatePerMinMicro *int64 // optional; nil records 0 cost while retaining minutes
	At                  time.Time
}

// UsageCountsFilter scopes GetUsageCounts.
type UsageCountsFilter struct {
	MemberID  string
	ProjectID string
	OrgID     string
	FromMs    *int64
	ToMs      *int64
}

// UsageCounts summarizes counts and active time across runs, turns, prompts, commits, PRs, builds, and usage.
type UsageCounts struct {
	ActiveTimeEnabled bool
	CountsOnly        bool
	ActiveMinutes     int64
	Prompts           int64
	Turns             int64
	Runs              int64
	Commits           int64
	PRs               int64
	Builds            int64
	TokensIn          int64
	TokensOut         int64
	CostMicro         int64
}

// LedgerDay is one calendar day of one member's usage ledger (ledger.proto LedgerDay).
type LedgerDay struct {
	Date          string
	ActiveMinutes int32
	Prompts       int32
	Turns         int32
	TokensIn      int64
	TokensOut     int64
	CostMicro     int64
}

// ToProto converts LedgerDay to *guildhallv1.LedgerDay.
func (d LedgerDay) ToProto() *v1.LedgerDay {
	return &v1.LedgerDay{
		Date:          d.Date,
		ActiveMinutes: d.ActiveMinutes,
		Prompts:       d.Prompts,
		Turns:         d.Turns,
		TokensIn:      d.TokensIn,
		TokensOut:     d.TokensOut,
		CostMicro:     d.CostMicro,
	}
}

// MemberLedgerReport is one member's ledger over a time range.
type MemberLedgerReport struct {
	MemberID           string
	MemberName         string
	ActiveTimeEnabled  bool
	CountsOnly         bool
	Days               []LedgerDay
	TotalActiveMinutes int32
	TotalPrompts       int32
	TotalTurns         int32
	TotalTokensIn      int64
	TotalTokensOut     int64
	TotalCostMicro     int64
}

// ToProto converts MemberLedgerReport to *guildhallv1.MemberLedger.
func (m MemberLedgerReport) ToProto() *v1.MemberLedger {
	days := make([]*v1.LedgerDay, 0, len(m.Days))
	for _, d := range m.Days {
		days = append(days, d.ToProto())
	}
	return &v1.MemberLedger{
		Member: &v1.MemberRef{
			MemberId: m.MemberID,
			Name:     m.MemberName,
		},
		Days:               days,
		TotalActiveMinutes: m.TotalActiveMinutes,
		TotalCostMicro:     m.TotalCostMicro,
	}
}

// TeamLedgerInput filters GetTeamLedger.
type TeamLedgerInput struct {
	ActorID      string
	Roles        []identity.RoleGrant
	ProjectID    string
	DepartmentID string
	FromMs       *int64
	ToMs         *int64
}

// TeamLedgerReport is returned by GetTeamLedger.
type TeamLedgerReport struct {
	ActiveTimeEnabled bool
	CountsOnly        bool
	Members           []MemberLedgerReport
}

// ExportLedgerInput specifies an admin CSV ledger export.
type ExportLedgerInput struct {
	ActorID string
	Roles   []identity.RoleGrant
	FromMs  *int64
	ToMs    *int64
}

// ExportLedgerResult carries the generated CSV bytes and optional content-addressed BlobRef.
type ExportLedgerResult struct {
	CSV        []byte
	BlobRef    *v1.BlobRef
	RowCount   int
	CountsOnly bool
}

// PromptRetentionResult reports the outcome of SweepPromptRetention (Master Plan 16.3, C26).
type PromptRetentionResult struct {
	RetentionDays int
	CutoffMs      int64
	RowsRedacted  int64
}

// PRTestSuiteResult describes one test suite or build job result inside a P3 PR test report.
type PRTestSuiteResult struct {
	Name         string   `json:"name"`
	BuildJobID   string   `json:"build_job_id,omitempty"`
	Kind         string   `json:"kind,omitempty"`
	Passed       int      `json:"passed"`
	Failed       int      `json:"failed"`
	Skipped      int      `json:"skipped"`
	DurationMs   int64    `json:"duration_ms"`
	ExitCode     int      `json:"exit_code"`
	LogBlob      string   `json:"log_blob,omitempty"`
	ArtifactRefs []string `json:"artifact_refs,omitempty"`
	Summary      string   `json:"summary,omitempty"`
}

// PRTestReportInput builds and persists a P3 test report for a merged PR.
type PRTestReportInput struct {
	ProjectID      string
	RepositoryID   string
	PRNumber       int
	PRTitle        string
	ThreadID       string
	MergeCommitSHA string
	MergedAt       time.Time
	BuildJobIDs    []string
	Suites         []PRTestSuiteResult
}

// PRTestReport is the persisted structured P3 test report per merged PR (Master Plan 2.1 P3).
type PRTestReport struct {
	ID             string              `json:"id"`
	ProjectID      string              `json:"project_id"`
	RepositoryID   string              `json:"repository_id"`
	PRNumber       int                 `json:"pr_number"`
	PRTitle        string              `json:"pr_title,omitempty"`
	ThreadID       string              `json:"thread_id,omitempty"`
	MergeCommitSHA string              `json:"merge_commit_sha,omitempty"`
	MergedAt       int64               `json:"merged_at"`
	Day            string              `json:"day"`
	Passed         int                 `json:"passed"`
	Failed         int                 `json:"failed"`
	Skipped        int                 `json:"skipped"`
	Total          int                 `json:"total"`
	DurationMs     int64               `json:"duration_ms"`
	AllPassed      bool                `json:"all_passed"`
	BuildJobIDs    []string            `json:"build_job_ids,omitempty"`
	LogBlobs       []string            `json:"log_blobs,omitempty"`
	ArtifactRefs   []string            `json:"artifact_refs,omitempty"`
	Suites         []PRTestSuiteResult `json:"suites,omitempty"`
	DailyLogID     string              `json:"daily_log_id,omitempty"`
}

// BudgetView represents one nullable budget scope (R50, Q6, P10, WP-199).
// CapMicro == nil means Unlimited: DisplayLabel is "Unlimited", Warnings is nil, AtCap is false.
type BudgetView struct {
	ScopeKind    string // "thread", "member", "project", "organization"
	ScopeID      string
	Period       string // "day", "week", "month" (empty for thread)
	CapMicro     *int64 // nil = Unlimited (NEVER 0)
	Unlimited    bool
	DisplayLabel string
	SpentMicro   int64
	Warnings     []policy.BudgetWarning
	AtCap        bool
}

// ToProto converts BudgetView to *guildhallv1.Budget.
func (b BudgetView) ToProto() *v1.Budget {
	out := &v1.Budget{
		ScopeKind:  b.ScopeKind,
		ScopeId:    b.ScopeID,
		Period:     b.Period,
		SpentMicro: b.SpentMicro,
	}
	if b.CapMicro != nil {
		out.CapMicro = proto.Int64(*b.CapMicro)
	}
	return out
}

// SetBudgetInput sets or clears (CapMicro == nil) a budget for member/project/organization/thread.
type SetBudgetInput struct {
	ActorID   string
	Roles     []identity.RoleGrant
	ScopeKind string // "thread", "member", "project", "organization"
	ScopeID   string
	Period    string // "day", "week", "month" (optional for thread)
	CapMicro  *int64 // nil = Unlimited; <= 0 refused
}

// SetThreadBudgetInput sets or clears (CapMicro == nil) the P10 per-thread budget.
type SetThreadBudgetInput struct {
	ActorID  string
	Roles    []identity.RoleGrant
	ThreadID string
	CapMicro *int64 // nil = Unlimited; <= 0 refused
}

// EvaluateBudgetInput checks nullable caps across thread, member, project, and organization scopes.
type EvaluateBudgetInput struct {
	ThreadID  string
	MemberID  string
	ProjectID string
	OrgID     string
	Period    string // defaults to "month" for member/project/organization scopes
}

// KillSwitchStatus is the active P13 kill switch state (Master Plan 2.1 P13, hubstatus.proto).
type KillSwitchStatus struct {
	On                 bool
	Scope              string // "", "all", "project:<id>", "member:<id>"
	IncludeBuildIntake bool
	Reason             string
	UpdatedBy          string
	UpdatedAt          int64
}

// ToProto converts KillSwitchStatus to *guildhallv1.KillSwitchStatus.
func (k KillSwitchStatus) ToProto() *v1.KillSwitchStatus {
	return &v1.KillSwitchStatus{
		On:                 k.On,
		Scope:              k.Scope,
		IncludeBuildIntake: k.IncludeBuildIntake,
	}
}

// SetKillSwitchInput toggles the P13 kill switch (desktop admin or mobile/H5 emergency action).
type SetKillSwitchInput struct {
	ActorID            string
	Roles              []identity.RoleGrant
	ClientKind         identity.ClientKind
	DeviceID           string
	ReauthMethod       string // required for mobile/H5 emergency actions ("device_key" or "feishu")
	On                 bool
	Scope              string // "all", "project:<id>", "member:<id>"
	IncludeBuildIntake bool
	Reason             string
}
