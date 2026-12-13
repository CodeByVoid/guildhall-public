package providers

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// OrganizationKind classifies an organization billing owner.
type OrganizationKind string

const (
	OrgKindPersonal OrganizationKind = "personal"
	OrgKindCompany  OrganizationKind = "company"
)

// Organization is a billing and credential owner (table `organization`, Master Plan Part 10.1).
type Organization struct {
	ID             string
	Name           string
	Kind           OrganizationKind
	BillingContact string
	CreatedAt      int64 // ms UTC
	Version        int64
}

// CreateOrganizationInput creates a new organization.
type CreateOrganizationInput struct {
	Name           string
	Kind           OrganizationKind
	BillingContact string
}

// UpdateOrganizationInput updates an existing organization with optimistic concurrency.
type UpdateOrganizationInput struct {
	ID              string
	Name            string
	Kind            OrganizationKind
	BillingContact  string
	ExpectedVersion int64
}

// SaveOrganizationInput creates (when ID is empty) or updates an organization.
type SaveOrganizationInput struct {
	ID              string
	Name            string
	Kind            OrganizationKind
	BillingContact  string
	ExpectedVersion int64
}

// ProviderMode is the authentication mode of a provider account (Master Plan 10.2).
type ProviderMode string

const (
	ModeSubscription ProviderMode = "subscription"
	ModeAPIKey       ProviderMode = "api_key"
	ModeCloud        ProviderMode = "cloud"
)

// AccountStatus is the health state of a provider account (`admin.proto` ProviderAccount.status).
type AccountStatus string

const (
	StatusOK           AccountStatus = "ok"
	StatusLoginExpired AccountStatus = "login_expired"
	StatusFailing      AccountStatus = "failing"
	StatusUntested     AccountStatus = "untested"
)

// TermsCheckState classifies an account's Q22 vendor terms check for the pre-launch checklist (C8).
type TermsCheckState string

const (
	TermsNotNeeded TermsCheckState = "not_needed"
	TermsMissing   TermsCheckState = "missing"
	TermsRecorded  TermsCheckState = "recorded"
)

// TermsCheck is the recorded vendor terms check (Q22, Master Plan 10.5, `admin.proto`).
type TermsCheck struct {
	Vendor         string `json:"vendor"`
	Plan           string `json:"plan"`
	Use            string `json:"use"`
	CheckedOn      string `json:"checked_on"` // YYYY-MM-DD
	Link           string `json:"link"`
	CheckedByID    string `json:"checked_by_id,omitempty"`
	CheckedByName  string `json:"checked_by_name,omitempty"`
	Note           string `json:"note,omitempty"`
	NeedsRecheckBy *int64 `json:"needs_recheck_by,omitempty"` // ms UTC; set for 14-day grace if plan/use changed
}

// TermsCheckInput is passed to RecordTermsCheck.
type TermsCheckInput struct {
	Vendor    string
	Plan      string
	Use       string
	CheckedOn string
	Link      string
	Note      string
}

// CheckState matches guildhall.v1.CheckState.
type CheckState string

const (
	CheckStatePending CheckState = "pending"
	CheckStateRunning CheckState = "running"
	CheckStatePass    CheckState = "pass"
	CheckStateWarn    CheckState = "warn"
	CheckStateFail    CheckState = "fail"
	CheckStateSkipped CheckState = "skipped"
)

// TestState matches guildhall.v1.TestState.
type TestState string

const (
	TestStateRunning TestState = "running"
	TestStatePassed  TestState = "passed"
	TestStateFailed  TestState = "failed"
)

// TestCheck is one named check within TestResult.
type TestCheck struct {
	Key        string            `json:"key"`
	State      CheckState        `json:"state"`
	ErrorText  string            `json:"error_text,omitempty"`
	DurationMs int64             `json:"duration_ms"`
	Facts      map[string]string `json:"facts,omitempty"`
}

// TestResult is the result of TestProviderAccount (`common.proto` TestResult).
type TestResult struct {
	TestID    string      `json:"test_id"`
	State     TestState   `json:"state"`
	Checks    []TestCheck `json:"checks,omitempty"`
	StartedAt int64       `json:"started_at"`
	EndedAt   *int64      `json:"ended_at,omitempty"`
	Summary   string      `json:"summary,omitempty"`
}

// ProviderAccount is a model provider account (table `provider_account`).
// It NEVER holds raw credential values — only SecretRef (internal) and SecretSet/SecretUpdatedAt.
type ProviderAccount struct {
	ID              string
	OrgID           string
	Vendor          string
	Mode            ProviderMode
	Label           string
	SecretRef       string // opaque ref under $GH/secrets/, never the value
	SecretSet       bool
	SecretUpdatedAt int64 // ms UTC; 0 if unset
	ConfigDir       string
	TermsCheck      *TermsCheck
	TermsCheckState TermsCheckState
	Enabled         bool
	WindowResetAt   *int64 // ms UTC; nil when not rate-limited
	LimitsJSON      string
	Status          AccountStatus
	LastTest        *TestResult
	Version         int64
	LoginStartedBy  string // member who initiated subscription login (for handover checklist, R31)
}

// SaveProviderAccountInput creates or updates a provider account.
// APIKey is write-only: when nil on an update, the existing stored secret is preserved.
type SaveProviderAccountInput struct {
	ID              string
	OrgID           string
	Vendor          string
	Mode            ProviderMode
	Label           string
	APIKey          *string // write-only secret material (api_key or cloud mode)
	Enabled         bool
	LimitsJSON      string
	ExpectedVersion int64
	// Executor optionally overrides the per-org executor directory name (default derived from vendor).
	Executor string
}

// String redacts APIKey so inputs never leak into logs or formatted output.
func (in SaveProviderAccountInput) String() string {
	apiKeyState := "<unchanged>"
	if in.APIKey != nil {
		apiKeyState = secrets.Redacted
	}
	return fmt.Sprintf("SaveProviderAccountInput{ID:%q, OrgID:%q, Vendor:%q, Mode:%q, Label:%q, APIKey:%s, Enabled:%v}",
		in.ID, in.OrgID, in.Vendor, in.Mode, in.Label, apiKeyState, in.Enabled)
}

// LogValue redacts APIKey in slog output.
func (in SaveProviderAccountInput) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("id", in.ID),
		slog.String("org_id", in.OrgID),
		slog.String("vendor", in.Vendor),
		slog.String("mode", string(in.Mode)),
		slog.String("label", in.Label),
		slog.Bool("has_api_key", in.APIKey != nil),
		slog.Bool("enabled", in.Enabled),
	)
}

// LoginRequest is passed to LoginRunner.StartLogin.
type LoginRequest struct {
	AccountID string
	OrgID     string
	Vendor    string
	Executor  string
	ConfigDir string
	HomeDir   string
	Env       map[string]string
}

// LoginEvent is streamed to P19 (via Publisher) as a vendor subscription login progresses.
// It carries only public device-code flow data (URL, user code, expiry, status), never tokens.
type LoginEvent struct {
	AccountID string `json:"account_id"`
	LoginURL  string `json:"login_url,omitempty"`
	UserCode  string `json:"user_code,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	State     string `json:"state"` // "pending" | "completed" | "failed" | "expired"
	Message   string `json:"message,omitempty"`
	Err       string `json:"err,omitempty"`
}

// LoginSession is returned by LoginRunner.StartLogin.
type LoginSession struct {
	LoginURL  string
	UserCode  string
	ExpiresAt int64
	Events    <-chan LoginEvent
}

// LoginStartResult is returned by Service.StartProviderLogin (matches StartProviderLoginResponse).
type LoginStartResult struct {
	LoginURL  string
	UserCode  string
	ExpiresAt int64
}

// TermsChecklistItem represents one provider account's status in the Q22 pre-launch checklist (C8).
type TermsChecklistItem struct {
	AccountID string
	OrgID     string
	Vendor    string
	Mode      ProviderMode
	Label     string
	State     TermsCheckState
	Check     *TermsCheck
}

// ModelBinding maps a (scope, role) to an ordered list of provider accounts (table `model_binding`).
type ModelBinding struct {
	ID         string
	ScopeKind  string // "project" | "thread"
	ScopeID    string
	Role       string // "coordinator" | "coder" | "reporter" | executor backend
	Backend    string
	Model      string
	Effort     string
	AccountIDs []string
	Version    int64
	UpdatedBy  string
	UpdatedAt  int64
}

// SaveModelBindingInput creates or updates a model binding.
type SaveModelBindingInput struct {
	ID              string
	ScopeKind       string
	ScopeID         string
	Role            string
	Backend         string
	Model           string
	Effort          string
	AccountIDs      []string
	ExpectedVersion int64
}

// Budget is one nullable budget entry (R50 / Q6). CapMicro == nil means Unlimited (NEVER 0).
type Budget struct {
	ScopeKind  string // "member" | "project" | "organization" | "thread"
	ScopeID    string
	Period     string // "day" | "week" | "month"
	CapMicro   *int64 // nil = Unlimited (R50)
	SpentMicro int64
}

// SaveBudgetInput sets or clears (CapMicro == nil) a budget cap.
type SaveBudgetInput struct {
	ScopeKind string
	ScopeID   string
	Period    string
	CapMicro  *int64 // nil = Unlimited; non-nil must be > 0
}

// BudgetScope identifies one scope evaluated by CheckBudget.
type BudgetScope struct {
	ScopeKind string
	ScopeID   string
	Period    string // default "month" if empty
}

// BudgetWarning is emitted ONLY when an explicit non-null cap exists and reaches soft threshold (80%).
type BudgetWarning struct {
	ScopeKind  string
	ScopeID    string
	Period     string
	CapMicro   int64
	SpentMicro int64
	Level      int // e.g. 80
}

// BudgetCheckResult reports the result of checking one or more budget scopes.
// When all scopes are Unlimited (CapMicro == nil), Allowed is true, Unlimited is true, and
// Warnings is nil (R50).
type BudgetCheckResult struct {
	Allowed       bool
	Unlimited     bool
	Exceeded      bool
	ExceededScope *BudgetScope
	CapMicro      int64
	SpentMicro    int64
	Warnings      []BudgetWarning
}

// UsageRecord records token and cost usage for a turn or run (table `usage`).
type UsageRecord struct {
	TurnID            string
	RunID             string
	OrgID             string
	ProjectID         string
	ThreadID          string
	MemberID          string
	ProviderAccountID string
	Model             string
	TokensIn          int64
	TokensOut         int64
	CostMicro         int64
	At                int64 // ms UTC; 0 uses current clock
}

// ResolvedProvider is returned by Resolve for a turn's model binding + chosen account + launch spec.
type ResolvedProvider struct {
	Binding    ModelBinding
	Account    ProviderAccount
	LaunchSpec ExecutorLaunchSpec
}

// Config configures providers.Service.
type Config struct {
	// ProvidersDir is $GH/providers where per-org 0700 executor directories live.
	ProvidersDir string
	// WindowDefault is the fallback rate-limit exhaustion window when a vendor reports no reset time (default 15m, C8).
	WindowDefault time.Duration
	// ExpiryWarnBefore triggers a warning alert when a subscription token expires within this window (default 72h, §16.5).
	ExpiryWarnBefore time.Duration
}

// Deps holds injectable collaborators for providers.Service.
type Deps struct {
	Audit          AuditSink
	Alerts         AlertSink
	Publisher      Publisher
	LoginRunner    LoginRunner
	AccountTester  AccountTester
	BudgetApproval BudgetApprovalHook
	Metrics        MetricsRecorder
	Logger         *slog.Logger
	Now            func() time.Time
}
