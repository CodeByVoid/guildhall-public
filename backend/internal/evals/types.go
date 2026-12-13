package evals

import "errors"

// ProjectType classifies golden task suites under ops/evals/<type>/.
type ProjectType string

const (
	ProjectBackend ProjectType = "backend"
	ProjectMobile  ProjectType = "mobile"
	ProjectWeb     ProjectType = "web"

	// TasksPerProjectType is the canonical number of golden tasks per project type (WP-508).
	TasksPerProjectType = 20

	// StagingProfileCoordinator is the Hermes staging profile targeted by the eval harness (Part 23.8).
	StagingProfileCoordinator = "coordinator-staging"

	// ModelRoleA and ModelRoleB identify the primary coordinator/coder model bindings.
	ModelRoleA = "model_a"
	ModelRoleB = "model_b"

	AuditActionEvalCompleted   = "eval.run_completed"
	AuditActionRebindConfirmed = "model_binding.rebound_with_eval"
)

// CanonicalProjectTypes lists all three golden task project types in deterministic order.
var CanonicalProjectTypes = []ProjectType{
	ProjectBackend,
	ProjectMobile,
	ProjectWeb,
}

// Sentinel errors for rebinding gate checks.
var (
	ErrPreviewRequired = errors.New("evals: evaluation preview must be generated and shown before saving a model rebinding")
	ErrPreviewMismatch = errors.New("evals: preview does not match candidate binding")
)

// PassCriteria defines deterministic pass/fail criteria for one golden task.
type PassCriteria struct {
	RequiredTests   []string `yaml:"required_tests" json:"required_tests"`
	MustChangeGlobs []string `yaml:"must_change_globs" json:"must_change_globs"`
	MustNotChange   []string `yaml:"must_not_change_globs" json:"must_not_change_globs"`
	MaxToolErrors   int      `yaml:"max_tool_errors" json:"max_tool_errors"`
	MaxDurationMs   int64    `yaml:"max_duration_ms" json:"max_duration_ms"`
}

// GoldenTask mirrors one `ops/evals/<project_type>/NNN.yaml` fixture.
type GoldenTask struct {
	ID           string       `yaml:"id" json:"id"`
	ProjectType  ProjectType  `yaml:"project_type" json:"project_type"`
	Title        string       `yaml:"title" json:"title"`
	Prompt       string       `yaml:"prompt" json:"prompt"`
	FixtureRepo  string       `yaml:"fixture_repo" json:"fixture_repo"`
	BaseCommit   string       `yaml:"base_commit" json:"base_commit"`
	PassCriteria PassCriteria `yaml:"pass_criteria" json:"pass_criteria"`
}

// ModelBindingRef identifies a draft or active Model A / Model B binding.
type ModelBindingRef struct {
	BindingVersion    string `json:"binding_version"`
	Role              string `json:"role"` // "model_a" | "model_b"
	ProviderAccountID string `json:"provider_account_id"`
	ModelName         string `json:"model_name"`
}

// TaskExecutionResult is returned by the coordinator-staging runner for one golden task.
type TaskExecutionResult struct {
	PassedTests  map[string]bool `json:"passed_tests"`
	ChangedFiles []string        `json:"changed_files"`
	ToolErrors   int             `json:"tool_errors"`
	CostMicro    int64           `json:"cost_micro"`
	DurationMs   int64           `json:"duration_ms"`
	OutputNotes  string          `json:"output_notes,omitempty"`
}

// TaskEvaluation records the evaluated result of one golden task under one binding.
type TaskEvaluation struct {
	RunRowID       string      `json:"run_row_id"`
	SuiteRunID     string      `json:"suite_run_id"`
	BindingVersion string      `json:"binding_version"`
	ProjectType    ProjectType `json:"project_type"`
	TaskID         string      `json:"task_id"`
	Passed         bool        `json:"passed"`
	CostMicro      int64       `json:"cost_micro"`
	DurationMs     int64       `json:"duration_ms"`
	FailureReason  string      `json:"failure_reason,omitempty"`
	AtMs           int64       `json:"at_ms"`
}

// BindingMetrics summarizes aggregate metrics for one binding across an eval suite.
type BindingMetrics struct {
	Binding        ModelBindingRef `json:"binding"`
	TotalTasks     int             `json:"total_tasks"`
	PassedTasks    int             `json:"passed_tasks"`
	FailedTasks    int             `json:"failed_tasks"`
	PassRate       float64         `json:"pass_rate"` // 0.0 .. 1.0
	TotalCostMicro int64           `json:"total_cost_micro"`
	AvgCostMicro   int64           `json:"avg_cost_micro"`
	AvgDurationMs  int64           `json:"avg_duration_ms"`
}

// TaskDiff compares baseline vs candidate outcome for a single golden task.
type TaskDiff struct {
	TaskID            string      `json:"task_id"`
	ProjectType       ProjectType `json:"project_type"`
	BaselinePassed    bool        `json:"baseline_passed"`
	CandidatePassed   bool        `json:"candidate_passed"`
	BaselineCost      int64       `json:"baseline_cost_micro"`
	CandidateCost     int64       `json:"candidate_cost_micro"`
	BaselineDuration  int64       `json:"baseline_duration_ms"`
	CandidateDuration int64       `json:"candidate_duration_ms"`
	CandidateFailure  string      `json:"candidate_failure,omitempty"`
	Status            string      `json:"status"` // "unchanged_pass" | "unchanged_fail" | "improvement" | "regression"
}

// ComparisonReport is the side-by-side baseline vs candidate report displayed in P19 › Providers
// and models before an admin clicks Save on a Model A/B rebinding.
type ComparisonReport struct {
	SuiteRunID     string         `json:"suite_run_id"`
	StagingProfile string         `json:"staging_profile"`
	ProjectTypes   []ProjectType  `json:"project_types"`
	Baseline       BindingMetrics `json:"baseline"`
	Candidate      BindingMetrics `json:"candidate"`
	PassRateDelta  float64        `json:"pass_rate_delta"`
	AvgCostDelta   int64          `json:"avg_cost_delta_micro"`
	AvgDurDeltaMs  int64          `json:"avg_duration_delta_ms"`
	Regressions    []TaskDiff     `json:"regressions,omitempty"`
	Improvements   []TaskDiff     `json:"improvements,omitempty"`
	TaskDiffs      []TaskDiff     `json:"task_diffs"`
	Recommendation string         `json:"recommendation"` // "approve" | "caution" | "regression_detected"
	GeneratedAtMs  int64          `json:"generated_at_ms"`
}

// PrepareRebindInput requests a pre-save evaluation comparing baseline vs candidate binding.
type PrepareRebindInput struct {
	ActorID      string
	Baseline     ModelBindingRef
	Candidate    ModelBindingRef
	ProjectTypes []ProjectType // defaults to all 3 (backend, mobile, web)
}

// RebindPreview holds the evaluation report that MUST be presented to the admin prior to Save.
type RebindPreview struct {
	PreviewID     string           `json:"preview_id"`
	PresentedAtMs int64            `json:"presented_at_ms"`
	Baseline      ModelBindingRef  `json:"baseline"`
	Candidate     ModelBindingRef  `json:"candidate"`
	Report        ComparisonReport `json:"report"`
	Saved         bool             `json:"saved"`
}

// ConfirmSaveInput commits a previously evaluated Model A/B rebinding after admin review.
type ConfirmSaveInput struct {
	ActorID   string
	PreviewID string
	Candidate ModelBindingRef
	// SkipEvalWarning acknowledges any detected regressions (per Part 23.8: harness informs, does not block).
	AcknowledgeRegressions bool
}

// RebindSaveResult summarizes a committed model rebinding alongside its pre-save eval preview.
type RebindSaveResult struct {
	PreviewID string           `json:"preview_id"`
	Saved     bool             `json:"saved"`
	Candidate ModelBindingRef  `json:"candidate"`
	Report    ComparisonReport `json:"report"`
}
