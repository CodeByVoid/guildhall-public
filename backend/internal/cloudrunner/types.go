package cloudrunner

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	v1 "github.com/CodeByVoid/guildhall/backend/gen/guildhall/v1"
	"github.com/CodeByVoid/guildhall/backend/internal/buildq"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
)

// Provider identifies a cloud runner provider stored in SQLite cloud_runner.provider.
type Provider string

const (
	ProviderGitHubActions Provider = "github_actions"
	ProviderOther         Provider = "other"
)

// Valid reports whether p is a recognized SQLite cloud_runner.provider value.
func (p Provider) Valid() bool {
	return p == ProviderGitHubActions || p == ProviderOther
}

// Canonical constants for IDs, refs, topics, stream events, audit actions, and alerts.
const (
	IDPrefix     = "clr_"
	TestIDPrefix = "tst_"

	CloudRefPrefix      = "refs/guildhall/cloud/"
	UsageModelPrefix    = "cloud_minutes:"
	SecretRefPrefix     = "cloudrunner/"
	TopicHub            = "hub"
	TestKindCloudRunner = "cloud_runner"

	EventCloudRunnerChanged = "cloudrunner.changed"
	EventTestProgress       = "test.progress"
	EventTestCompleted      = "test.completed"

	AuditActionCreated        = "cloud_runner.created"
	AuditActionUpdated        = "cloud_runner.updated"
	AuditActionEnabled        = "cloud_runner.enabled"
	AuditActionDisabled       = "cloud_runner.disabled"
	AuditActionTested         = "cloud_runner.tested"
	AuditActionDeleted        = "cloud_runner.deleted"
	AuditActionSettingChanged = "setting.changed"

	AlertKindCloudRunnerFailed = "cloud_runner_failed"

	DefaultWorkflowID     = "guildhall-cloud-runner.yml"
	DefaultPollInterval   = 15 * time.Second
	DefaultStartTimeout   = 15 * time.Minute
	DefaultRunTimeout     = 60 * time.Minute
	DefaultBackoffPeriod  = 5 * time.Minute
	DefaultMaxConcurrent  = 1
	DefaultLogTailMaxByte = 4096
	MaxRunnerNameRunes    = 40
	MaxCostNoteRunes      = 200
	MaxRepositoryRunes    = 256
)

var (
	// DefaultLabels are applied on create when the admin omits explicit labels (Master Plan 23.3).
	DefaultLabels = []string{"macos-latest", "windows-latest"}

	reGitHubRepo = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	reSafeRefSeg = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

	// rePlainCostRate matches a plain per-minute numeric rate such as "0.008", "$0.008/min",
	// "0.008 USD/min", "0.08 USD per minute", "¥0.06/min", "0.16/minute".
	// Prose notes containing unrelated numbers (e.g. "macOS 10x, Windows 2x") do not match.
	rePlainCostRate = regexp.MustCompile(
		`(?i)^\s*(?:[$€£¥]|USD|CNY|RMB|EUR|GBP)?\s*([0-9]+(?:\.[0-9]{1,6})?)\s*(?:(?:USD|CNY|RMB|EUR|GBP)\s*)?(?:(?:/|\s+per\s+)(?:min(?:ute)?s?))?\s*$`,
	)
)

// CloudRefName validates jobID and returns the canonical temporary remote ref
// `refs/guildhall/cloud/<job_id>` used for WP-503 cloud job dispatch.
func CloudRefName(jobID string) (string, error) {
	id := strings.TrimSpace(jobID)
	if !reSafeRefSeg.MatchString(id) || strings.Contains(id, "..") {
		return "", fieldError("job_id", "invalid_ref", fmt.Sprintf("invalid job_id %q for cloud ref", jobID))
	}
	return CloudRefPrefix + id, nil
}

// IsSigningJob reports whether a job must NEVER be routed to or executed by any cloud runner
// (R9, Dev Plan §0.2 item 19, WP-191, WP-503).
func IsSigningJob(kind buildq.Kind, needsSigning bool) bool {
	if needsSigning {
		return true
	}
	switch buildq.NormalizeKind(kind) {
	case buildq.KindRelease, buildq.KindUpload, buildq.KindSigningMaintenance,
		buildq.KindDevinfoVerify, buildq.KindMaintenance:
		return true
	default:
		return false
	}
}

// ParseCostPerMinuteMicro parses a plain numeric per-minute rate from cost_per_minute_note
// into integer micro-units per minute (1.0 = 1_000_000 micro-units).
// Returns (0, false) when note is empty or free-form display text without a plain rate.
func ParseCostPerMinuteMicro(note string) (int64, bool) {
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return 0, false
	}
	m := rePlainCostRate.FindStringSubmatch(trimmed)
	if len(m) != 2 {
		return 0, false
	}
	val, err := strconv.ParseFloat(m[1], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return 0, false
	}
	micro := int64(math.Round(val * 1_000_000))
	if micro <= 0 {
		return 0, false
	}
	return micro, true
}

// ValidateGitHubRepository validates a GitHub repository string in strict `owner/repo` format.
func ValidateGitHubRepository(repo string) (string, string, error) {
	trimmed := strings.TrimSpace(repo)
	if !reGitHubRepo.MatchString(trimmed) || strings.Contains(trimmed, "..") {
		return "", "", urlInvalidFieldError("repository", "GitHub Actions repository must be in owner/repo format")
	}
	parts := strings.SplitN(trimmed, "/", 2)
	return parts[0], parts[1], nil
}

// ActorContext identifies the authenticated admin performing an operation.
type ActorContext struct {
	MemberID       string
	ClientKind     identity.ClientKind
	DeviceID       string
	IdempotencyKey string
}

// TestCheck is one step check persisted inside cloud_runner.last_test_result JSON.
type TestCheck struct {
	Key        string            `json:"key"`
	State      string            `json:"state"` // "pending" | "running" | "pass" | "warn" | "fail" | "skipped"
	ErrorText  string            `json:"error_text,omitempty"`
	DurationMs int64             `json:"duration_ms,omitempty"`
	Facts      map[string]string `json:"facts,omitempty"`
}

// TestResult mirrors guildhall.v1.TestResult and is persisted as JSON in cloud_runner.last_test_result.
type TestResult struct {
	TestID              string      `json:"test_id"`
	State               string      `json:"state"` // "running" | "passed" | "failed"
	Checks              []TestCheck `json:"checks,omitempty"`
	StartedAt           int64       `json:"started_at"`
	EndedAt             *int64      `json:"ended_at,omitempty"`
	Summary             string      `json:"summary,omitempty"`
	StartedAfterSeconds int64       `json:"started_after_seconds,omitempty"`
	RunSeconds          int64       `json:"run_seconds,omitempty"`
	ExitCode            *int        `json:"exit_code,omitempty"`
	LogTail             string      `json:"log_tail,omitempty"`
	Capabilities        []string    `json:"capabilities,omitempty"`
}

// Passed reports whether the test finished in state "passed".
func (r *TestResult) Passed() bool {
	return r != nil && r.State == "passed"
}

// TestJobResult is the rich Go return value of Service.TestCloudRunner.
type TestJobResult struct {
	TestID              string
	RunnerID            string
	RunnerName          string
	Passed              bool
	StartedAfterSeconds int64
	RunSeconds          int64
	ExitCode            int
	LogTail             string
	Capabilities        []string
	Result              TestResult
}

// MonthlySpend summarizes one runner's current UTC calendar month usage from table `usage`.
type MonthlySpend struct {
	MonthKey            string // YYYY-MM (UTC)
	Minutes             int64
	CostRatePerMinMicro *int64 // nil when cost_per_minute_note has no numeric rate
	SpendMonthMicro     int64  // micro-currency when rate is set; raw minutes when minutes-only
}

// Runner mirrors SQLite table `cloud_runner` (migration 0003_v6.sql) enriched with live
// secret_set metadata and current-month spend. Token values NEVER appear on this struct.
type Runner struct {
	ID                  string
	Name                string
	Provider            Provider
	Repository          string
	Labels              []string
	Capabilities        []string
	SecretRef           string
	SecretSet           bool
	CostPerMinuteNote   string
	CostRatePerMinMicro *int64 // derived from CostPerMinuteNote when numeric
	SpendCapMicro       *int64 // nil = Unlimited / "No cap" (R50, Q6)
	SpendMonthMicro     int64  // current calendar month spend (micro-units when rate set, else minutes)
	MonthMinutes        int64  // exact billed runner minutes this month from usage ledger
	CapReached          bool   // true ONLY when SpendCapMicro != nil && SpendMonthMicro >= *SpendCapMicro
	Enabled             bool
	LastTestAt          *int64
	LastTestResult      *TestResult
	CreatedBy           string
	CreatedAt           int64
	Version             int64
	UpdatedAt           *int64
}

// RouteLabel returns the canonical display label `cloud: <runner name>` (R42, WP-191).
func (r Runner) RouteLabel() string {
	if strings.TrimSpace(r.Name) != "" {
		return "cloud: " + r.Name
	}
	return "cloud: " + r.ID
}

// SaveRunnerInput creates (when ID == "") or updates (when ID != "") a cloud_runner row.
// Token is write-only: on create it is required for github_actions; on update a nil/empty Token
// preserves the existing stored secret.
type SaveRunnerInput struct {
	Actor             ActorContext
	ID                string
	Name              string
	Provider          Provider
	Repository        string
	Labels            []string
	Token             *secrets.Secret // write-only; zeroed after save
	CostPerMinuteNote string
	SpendCapMicro     *int64 // nil = Unlimited / "No cap" (R50, Q6)
	ExpectedVersion   int64  // required on update when > 0
}

// SetEnabledInput toggles cloud_runner.enabled.
type SetEnabledInput struct {
	Actor   ActorContext
	ID      string
	Enabled bool
}

// TestRunnerInput triggers a smoke test job on a configured cloud runner.
type TestRunnerInput struct {
	Actor  ActorContext
	ID     string
	TestID string // optional pre-allocated test ID for async RPC execution
}

// DeleteRunnerInput deletes a cloud_runner row (refused while any job runs on it).
type DeleteRunnerInput struct {
	Actor       ActorContext
	ID          string
	ConfirmName string
}

// ProviderFromProto converts v1.CloudRunnerProvider to Provider.
func ProviderFromProto(p v1.CloudRunnerProvider) (Provider, error) {
	switch p {
	case v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_GITHUB_ACTIONS:
		return ProviderGitHubActions, nil
	case v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_OTHER:
		return ProviderOther, nil
	default:
		return "", fieldError("provider", "invalid_provider", fmt.Sprintf("unsupported cloud runner provider %v", p))
	}
}

// ProviderToProto converts Provider to v1.CloudRunnerProvider.
func ProviderToProto(p Provider) v1.CloudRunnerProvider {
	switch p {
	case ProviderGitHubActions:
		return v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_GITHUB_ACTIONS
	case ProviderOther:
		return v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_OTHER
	default:
		return v1.CloudRunnerProvider_CLOUD_RUNNER_PROVIDER_UNSPECIFIED
	}
}

// RunnerToProto converts Runner to *guildhall.v1.CloudRunner. Token values are NEVER included.
func RunnerToProto(r Runner) *v1.CloudRunner {
	out := &v1.CloudRunner{
		Id:                r.ID,
		Name:              r.Name,
		Provider:          ProviderToProto(r.Provider),
		Repository:        r.Repository,
		Labels:            append([]string(nil), r.Labels...),
		SecretSet:         r.SecretSet,
		CostPerMinuteNote: r.CostPerMinuteNote,
		SpendMonthMicro:   r.SpendMonthMicro,
		Enabled:           r.Enabled,
		Version:           r.Version,
	}
	if r.SpendCapMicro != nil {
		out.SpendCapMicro = proto.Int64(*r.SpendCapMicro)
	}
	if r.LastTestResult != nil {
		out.LastTest = TestResultToProto(*r.LastTestResult)
	}
	return out
}

// TestResultToProto converts TestResult to *guildhall.v1.TestResult.
func TestResultToProto(tr TestResult) *v1.TestResult {
	out := &v1.TestResult{
		TestId:    tr.TestID,
		State:     testStateToProto(tr.State),
		StartedAt: tr.StartedAt,
		Summary:   tr.Summary,
	}
	if tr.EndedAt != nil {
		out.EndedAt = proto.Int64(*tr.EndedAt)
	}
	if len(tr.Checks) > 0 {
		out.Checks = make([]*v1.TestCheck, 0, len(tr.Checks))
		for _, chk := range tr.Checks {
			pc := &v1.TestCheck{
				Key:        chk.Key,
				State:      checkStateToProto(chk.State),
				ErrorText:  chk.ErrorText,
				DurationMs: chk.DurationMs,
			}
			if len(chk.Facts) > 0 {
				pc.Facts = make(map[string]string, len(chk.Facts))
				for k, v := range chk.Facts {
					pc.Facts[k] = v
				}
			}
			out.Checks = append(out.Checks, pc)
		}
	}
	return out
}

func testStateToProto(s string) v1.TestState {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "running":
		return v1.TestState_TEST_STATE_RUNNING
	case "passed":
		return v1.TestState_TEST_STATE_PASSED
	case "failed":
		return v1.TestState_TEST_STATE_FAILED
	default:
		return v1.TestState_TEST_STATE_UNSPECIFIED
	}
}

func checkStateToProto(s string) v1.CheckState {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "pending":
		return v1.CheckState_CHECK_STATE_PENDING
	case "running":
		return v1.CheckState_CHECK_STATE_RUNNING
	case "pass":
		return v1.CheckState_CHECK_STATE_PASS
	case "warn":
		return v1.CheckState_CHECK_STATE_WARN
	case "fail":
		return v1.CheckState_CHECK_STATE_FAIL
	case "skipped":
		return v1.CheckState_CHECK_STATE_SKIPPED
	default:
		return v1.CheckState_CHECK_STATE_UNSPECIFIED
	}
}

func normalizeLabels(raw []string, defaultIfEmpty bool) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		lbl := strings.TrimSpace(s)
		if lbl == "" {
			continue
		}
		key := strings.ToLower(lbl)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, lbl)
	}
	if len(out) == 0 && defaultIfEmpty {
		return append([]string(nil), DefaultLabels...)
	}
	return out
}

// CapabilitiesFromLabels maps cloud runner labels (such as "macos-15", "windows-latest",
// "ubuntu-latest") onto the canonical buildq capability tokens.
func CapabilitiesFromLabels(labels []string) []string {
	seen := make(map[string]bool)
	var caps []string
	add := func(c string) {
		if c == "" || seen[c] {
			return
		}
		seen[c] = true
		caps = append(caps, c)
	}
	for _, lbl := range labels {
		low := strings.ToLower(strings.TrimSpace(lbl))
		if low == "" {
			continue
		}
		switch {
		case strings.HasPrefix(low, "macos"):
			add("os:macos")
			add("xcode")
			add("sim:iOS")
			add("sim:tvOS")
		case strings.HasPrefix(low, "windows"):
			add("os:windows")
			add("windows:msbuild")
		case strings.HasPrefix(low, "ubuntu") || strings.HasPrefix(low, "linux"):
			add("os:linux")
			add("jdk")
			add("android-emulator")
		}
	}
	return caps
}

func validateRunnerName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	n := utf8.RuneCountInString(trimmed)
	if n == 0 {
		return "", fieldError("name", "required", "runner name is required")
	}
	if n > MaxRunnerNameRunes {
		return "", fieldError("name", "too_long", fmt.Sprintf("runner name must be at most %d characters", MaxRunnerNameRunes))
	}
	return trimmed, nil
}

func monthWindowUTC(now time.Time) (startMs, endMs int64, monthKey string) {
	u := now.UTC()
	start := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	return start.UnixMilli(), end.UnixMilli(), start.Format("2006-01")
}
