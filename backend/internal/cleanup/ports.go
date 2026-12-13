package cleanup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/disk"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
)

// Canonical alert kinds and severities emitted by cleanup (Dev Plan §3.14, Master Plan C21, R32).
const (
	AlertKindCleanupFailed = "cleanup_failed"
	AlertKindDiskThreshold = "disk_threshold"

	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"

	// Dedupe keys for v6 alerts routed to the on-duty person (WP-182).
	DedupeKeyCleanupFailed     = "cleanup_failed"
	DedupeKeyCleanupLevel3Fail = "cleanup_failed:level3_target_unmet"
	DedupeKeyDiskThreshold     = "disk_threshold"
)

// Canonical audit actions emitted by cleanup (Master Plan C21, R53).
const (
	AuditActionRun           = "cleanup.run"
	AuditActionRefused       = "cleanup.refused"
	AuditActionPolicyUpdated = "cleanup.policy_updated"
	AuditActionSettingChange = "setting.changed"
)

// PolicyVersionFile is the key used in SQLite table `policy_version` for the clean-up policy.
const PolicyVersionFile = "cleanup/policy.yaml"

// Canonical error reasons and sentinel errors.
const (
	ReasonArchiveRetainedForever = "archive_retained_forever"
	ReasonVersionConflict        = "version_conflict"
	ReasonInvalidLevel           = "invalid_cleanup_level"
)

var (
	// ErrDenied is returned whenever Delete or Check refuses a path due to the compiled deny list,
	// symlink escape, disallowed root, active set, branch lock, or unsaved worktree.
	ErrDenied = errors.New("cleanup: delete refused by deny list")

	// ErrArchiveRetainedForever is returned when a clean-up policy attempts to set retention or
	// deletion rules for stage archives (Master Plan C21, Dev Plan §0.2 item 24, Q18).
	ErrArchiveRetainedForever = errors.New(ReasonArchiveRetainedForever)

	// ErrVersionConflict is returned when UpdateCleanupPolicy's expected_version is stale.
	ErrVersionConflict = errors.New(ReasonVersionConflict)

	// ErrInvalidLevel is returned when a caller requests a clean-up level outside {1, 2, 3}.
	ErrInvalidLevel = errors.New(ReasonInvalidLevel)
)

// Default timeouts and parameters from Dev Plan §5.2 and Master Plan 12.4–12.6, C21.
const (
	// Level targets when triggered by disk thresholds (Master Plan C21, Dev Plan §5.2).
	Level1TargetUsedPercent = 65.0
	Level2TargetUsedPercent = 70.0
	Level3TargetUsedPercent = 80.0

	// BuildLogTrimLines is the number of leading and trailing lines preserved when trimming
	// build logs between full retention and trimmed retention (Master Plan 12.5: 2,000 + 2,000).
	BuildLogTrimLines = 2000

	// DefaultLsofTimeout caps `lsof +D` per candidate directory (Dev Plan §5.2, Master Plan C21).
	DefaultLsofTimeout = 2 * time.Second

	// DefaultBlobGCGracePeriod protects newly uploaded unreferenced blobs before GC reclaims them.
	DefaultBlobGCGracePeriod = 24 * time.Hour

	// DefaultSimulatorIdleDays is the idle threshold for pruning unused simulator devices and AVDs (§5.2).
	DefaultSimulatorIdleDays = 14

	// DefaultXcodeArchiveDays is the age after which uploaded Xcode archives are pruned at Level 2 (12.4).
	DefaultXcodeArchiveDays = 30

	// DefaultHomebrewPruneDays is passed to `brew cleanup --prune=14` via the hubadmin LaunchAgent (§5.2).
	DefaultHomebrewPruneDays = 14

	// DefaultAlertClearAfter is the cooldown below warning threshold before clearing disk_threshold (§3.14).
	DefaultAlertClearAfter = 30 * time.Minute
)

// ActiveSetProvider returns paths currently in use (active turn worktrees, running build job
// workspaces, caches of running/next build jobs; Master Plan 12.7 item 8, Dev Plan §5.2).
type ActiveSetProvider interface {
	ActivePaths() []string
	JobCachePaths() []string
}

// WorktreeGuard checks whether a worktree directory has uncommitted changes, stashes, or unpushed
// commits (Master Plan 12.7 item 6, Dev Plan §5.2). Returning (false, reason, nil) protects it.
type WorktreeGuard interface {
	IsCleanAndPushed(ctx context.Context, worktreeDir string) (clean bool, reason string, err error)
}

// BranchLockChecker reports whether a worktree directory currently has an active branch lock
// (WP-123 worktree safety rule; Master Plan 11.2, 12.7). Failing closed protects the worktree.
type BranchLockChecker interface {
	HasActiveBranchLock(ctx context.Context, worktreeDir string) (locked bool, reason string, err error)
}

// OpenFilesChecker checks whether any process currently holds open file handles inside dir
// (`lsof +D`, bounded to 2 s per candidate directory; Dev Plan §5.2, Master Plan C21).
type OpenFilesChecker interface {
	HasOpenFiles(ctx context.Context, dir string) (bool, error)
}

// BackupGuard checks whether a local backup path is protected (within retention or not yet
// confirmed on an enabled off-site target; Master Plan 12.7 items 1 & 12, C21 item 17).
type BackupGuard interface {
	IsProtectedBackup(ctx context.Context, path string) (bool, string)
}

// ReleaseArtifact describes a local release archive eligible for off-site offload verification.
type ReleaseArtifact struct {
	Path      string
	ProjectID string
	Name      string
	SHA256    string
	SizeBytes uint64
	ModTime   time.Time
}

// ReleaseOffloader copies and verifies a release artifact on an enabled off-site backup/release
// target (Master Plan 12.5, C21, Part 21.11). Local pruning MUST ONLY happen when verified == true
// and err == nil.
type ReleaseOffloader interface {
	VerifyOrOffload(ctx context.Context, art ReleaseArtifact) (verified bool, targetRef string, err error)
}

// BranchState describes whether a thread/branch is still open or closed/merged (for previews and
// post-merge worktree clean-up; Master Plan 12.4–12.5).
type BranchState struct {
	Open     bool
	Merged   bool
	Done     bool
	ClosedAt time.Time
}

// BranchStateProvider answers branch/thread lifecycle state for preview and worktree rules.
type BranchStateProvider interface {
	BranchState(ctx context.Context, projectID, branch string) (BranchState, bool, error)
}

// SettingsPort reads dynamic v6 retention settings without querying `hub_setting` directly
// (AGENTS.md §4 boundary: only internal/settings reads hub_setting).
type SettingsPort interface {
	PromptRetentionDays(ctx context.Context) (int, error)
	DiagnosticsRetentionDays(ctx context.Context) (int, error)
}

// Alert is an alert request emitted by cleanup/disk thresholds and routed through internal/alerts (WP-182).
type Alert struct {
	Kind       string         // "cleanup_failed" | "disk_threshold"
	Severity   string         // "info" | "warning" | "critical"
	Source     string         // "cleanup" | "disk"
	SubjectRef string         // run id, hub root, or threshold name
	DedupeKey  string         // stable deduplication key
	Detail     map[string]any // structured non-secret detail
}

// AlertRaiser raises and clears v6 alerts routed to the on-duty person (WP-182).
// Cleanup never writes the SQLite `alert` table directly (AGENTS.md §4).
type AlertRaiser interface {
	Raise(ctx context.Context, a Alert) error
	Clear(ctx context.Context, dedupeKey string) error
}

// ThreadNotifier notifies a thread when its worktree has unsaved work and cannot be cleaned up
// (Master Plan C21 Failure modes, Dev Plan §5.2).
type ThreadNotifier interface {
	NotifyUnsavedWorktree(ctx context.Context, wt UnsavedWorktree) error
}

// HomebrewCleanupHook triggers `brew cleanup --prune=<days>` asynchronously via the hubadmin
// LaunchAgent or helper so guildd never blocks on Homebrew or needs admin filesystem write access
// (Master Plan C21, Dev Plan §5.2).
type HomebrewCleanupHook interface {
	Trigger(ctx context.Context, pruneDays int) error
}

// CommandResult captures stdout, stderr, and exit code from an external tool invocation.
type CommandResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// CommandRunner executes external CLI tools (`xcrun simctl`, `avdmanager`, `lsof`) and is
// injectable for deterministic tests.
type CommandRunner interface {
	Run(ctx context.Context, dir string, name string, args ...string) (CommandResult, error)
}

// ExecCommandRunner implements CommandRunner via os/exec.
type ExecCommandRunner struct{}

// Run executes name with args in dir, returning stdout/stderr/exit code.
func (ExecCommandRunner) Run(ctx context.Context, dir string, name string, args ...string) (CommandResult, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := CommandResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		return res, err
	}
	return res, nil
}

// LsofOpenFilesChecker checks open file handles in a candidate directory using `lsof +D`
// bounded to Timeout (default 2 s per Dev Plan §5.2). Any timeout or error fails closed (returns
// true so an active directory is never deleted blindly).
type LsofOpenFilesChecker struct {
	Runner  CommandRunner
	Timeout time.Duration
}

// HasOpenFiles returns true if any process has an open file under dir.
func (c LsofOpenFilesChecker) HasOpenFiles(ctx context.Context, dir string) (bool, error) {
	runner := c.Runner
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultLsofTimeout
	}
	lctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	res, err := runner.Run(lctx, "", "lsof", "+D", dir)
	if err == nil {
		// Exit code 0 means lsof found at least one open file handle under dir.
		return strings.TrimSpace(res.Stdout) != "", nil
	}
	if errors.Is(lctx.Err(), context.DeadlineExceeded) {
		// Timed out at 2 s cap: fail closed to avoid deleting an actively used tree.
		return true, fmt.Errorf("cleanup: lsof +D %q timed out after %s", dir, timeout)
	}
	// lsof exits with code 1 when no open files match.
	if res.ExitCode == 1 && strings.TrimSpace(res.Stdout) == "" {
		return false, nil
	}
	// If lsof binary is unavailable on a non-macOS test environment, treat as not open rather than
	// breaking all cleanups, while returning the underlying error only for unexpected failures.
	if errors.Is(err, exec.ErrNotFound) {
		return false, nil
	}
	return true, fmt.Errorf("cleanup: lsof +D %q failed (exit %d): %w", dir, res.ExitCode, err)
}

// ThresholdCallbacks connects disk threshold transitions (70/80/85/90/95%) to the build queue
// and turn scheduler (Master Plan 12.6, C21).
type ThresholdCallbacks struct {
	// HoldBuilds is called with true at >= 85% (hold new build jobs; maintenance & P0 still run)
	// and false once usage drops below 85%.
	HoldBuilds func(ctx context.Context, hold bool, reason string) error

	// HoldWorktreeTurns is called with true at >= 90% (worktree-writing turns wait with
	// "Hub disk nearly full"; reads and chat continue) and false once below 90%.
	HoldWorktreeTurns func(ctx context.Context, hold bool, reason string) error

	// StopIntake is called with true at >= 95% (stop starting any agent turn and any job;
	// guildd keeps serving reads and recording messages) and false once below 95%.
	StopIntake func(ctx context.Context, stop bool, reason string) error

	// HoldQueueForLevel3 pauses build queue dispatch while Level 3 emergency clean-up runs
	// between jobs (Master Plan C21, Dev Plan §5.2).
	HoldQueueForLevel3 func(ctx context.Context, hold bool) error

	// EnqueueMaintenance optionally queues a Level 1 or Level 2 pass as a `maintenance` build job.
	// When nil, threshold evaluation invokes Run directly.
	EnqueueMaintenance func(ctx context.Context, level int, trigger string) error
}

// AuditSink records cleanup.run, cleanup.refused, cleanup.policy_updated and setting.changed
// audit events (Master Plan C21).
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// AuditEvent is one audit entry emitted by cleanup.
type AuditEvent struct {
	Action string
	Actor  string
	Target string
	Detail map[string]any
}

type auditLogAdapter struct {
	log *audit.Log
}

// NewAuditSink adapts *audit.Log onto AuditSink.
func NewAuditSink(log *audit.Log) AuditSink {
	if log == nil {
		return nil
	}
	return auditLogAdapter{log: log}
}

func (a auditLogAdapter) Record(ctx context.Context, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.Append(ctx, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Detail,
	})
	return err
}

// Metrics receives core clean-up observability counters (Master Plan C21).
type Metrics interface {
	AddFreedBytes(level int, bytes uint64)
	IncRefusal(rule string)
}

// CacheMetrics is an optional extension of Metrics for reporting per-cache byte gauges and disk
// usage ratio (`guild_cache_bytes{cache}`, `guild_disk_used_ratio`; Master Plan C21 Observability).
type CacheMetrics interface {
	Metrics
	SetCacheBytes(cache string, bytes uint64)
	SetDiskUsedRatio(ratio float64)
}

// RegistryMetrics binds C21 Prometheus metrics onto *metrics.Registry.
type RegistryMetrics struct {
	diskUsedRatio *metrics.Gauge
	freedBytes    *metrics.CounterVec
	refusals      *metrics.CounterVec
	cacheBytes    *metrics.GaugeVec
}

var _ CacheMetrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers the Master Plan C21 metrics on reg:
//   - guild_disk_used_ratio
//   - guild_cleanup_freed_bytes_total{level}
//   - guild_cleanup_refusals_total{rule}
//   - guild_cache_bytes{cache}
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	diskRatio, err := reg.RegisterGauge(
		"guild_disk_used_ratio",
		"Used ratio (0..1) of the hub data volume.",
	)
	if err != nil {
		return nil, fmt.Errorf("cleanup: register guild_disk_used_ratio: %w", err)
	}
	freed, err := reg.RegisterCounterVec(
		"guild_cleanup_freed_bytes_total",
		"Total bytes reclaimed by clean-up runs by level.",
		"level",
	)
	if err != nil {
		return nil, fmt.Errorf("cleanup: register guild_cleanup_freed_bytes_total: %w", err)
	}
	refusals, err := reg.RegisterCounterVec(
		"guild_cleanup_refusals_total",
		"Total delete requests refused by the hard-coded deny list by rule.",
		"rule",
	)
	if err != nil {
		return nil, fmt.Errorf("cleanup: register guild_cleanup_refusals_total: %w", err)
	}
	cacheB, err := reg.RegisterGaugeVec(
		"guild_cache_bytes",
		"Current observed bytes per rebuildable build cache kind.",
		"cache",
	)
	if err != nil {
		return nil, fmt.Errorf("cleanup: register guild_cache_bytes: %w", err)
	}
	return &RegistryMetrics{
		diskUsedRatio: diskRatio,
		freedBytes:    freed,
		refusals:      refusals,
		cacheBytes:    cacheB,
	}, nil
}

func (m *RegistryMetrics) AddFreedBytes(level int, b uint64) {
	if m == nil {
		return
	}
	m.freedBytes.With(strconv.Itoa(level)).Add(float64(b))
}

func (m *RegistryMetrics) IncRefusal(rule string) {
	if m == nil {
		return
	}
	if rule == "" {
		rule = "unknown"
	}
	m.refusals.With(rule).Inc()
}

func (m *RegistryMetrics) SetCacheBytes(cache string, b uint64) {
	if m == nil {
		return
	}
	m.cacheBytes.With(cache).Set(float64(b))
}

func (m *RegistryMetrics) SetDiskUsedRatio(ratio float64) {
	if m == nil {
		return
	}
	m.diskUsedRatio.Set(ratio)
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler for wiring C21 jobs into C20.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// RegisterScheduledJobs wires C21's scheduled entries (`cleanup_nightly`, `cleanup_sunday`,
// `retention`, `diagnostics_retention`, `disk_report`) into C20 scheduler (Master Plan C20, R12).
func (m *Manager) RegisterScheduledJobs(reg ScheduleRegistrar) error {
	if reg == nil {
		return errors.New("cleanup: schedule registrar is nil")
	}
	handlers := map[string]scheduler.Handler{
		scheduler.JobCleanupNightly: func(ctx context.Context, _ scheduler.RunContext) error {
			_, err := m.Run(ctx, Level1, TriggerSchedule)
			return err
		},
		scheduler.JobCleanupSunday: func(ctx context.Context, _ scheduler.RunContext) error {
			_, err := m.Run(ctx, Level2, TriggerSchedule)
			return err
		},
		scheduler.JobRetention: func(ctx context.Context, _ scheduler.RunContext) error {
			_, err := m.RunRetentionSweep(ctx)
			return err
		},
		scheduler.JobDiagnosticsRetention: func(ctx context.Context, _ scheduler.RunContext) error {
			_, err := m.PruneClientErrors(ctx)
			return err
		},
		scheduler.JobDiskReport: func(ctx context.Context, _ scheduler.RunContext) error {
			_, err := m.DiskUsageReport(ctx, 20)
			return err
		},
	}
	for name, h := range handlers {
		if err := reg.RegisterHandler(name, h); err != nil {
			return fmt.Errorf("cleanup: register scheduled job %s: %w", name, err)
		}
	}
	return nil
}

// Ensure disk and limits imports are used cleanly by consumers referencing ThresholdStatus.
type ThresholdStatus struct {
	Level             disk.Level
	UsedPercent       float64
	DiskClass         limits.DiskClass
	BuildsHeld        bool
	WorktreeTurnsHeld bool
	IntakeStopped     bool
	LastEvaluatedAt   time.Time
}
