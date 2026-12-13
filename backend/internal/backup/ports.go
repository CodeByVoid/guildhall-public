package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/CodeByVoid/guildhall/backend/internal/audit"
	"github.com/CodeByVoid/guildhall/backend/internal/backup/targets"
	"github.com/CodeByVoid/guildhall/backend/internal/identity"
	"github.com/CodeByVoid/guildhall/backend/internal/limits"
	"github.com/CodeByVoid/guildhall/backend/internal/metrics"
	"github.com/CodeByVoid/guildhall/backend/internal/policy"
	"github.com/CodeByVoid/guildhall/backend/internal/scheduler"
	"github.com/CodeByVoid/guildhall/backend/internal/secrets"
	"github.com/CodeByVoid/guildhall/backend/internal/store"
	"github.com/CodeByVoid/guildhall/backend/internal/twoperson"
)

// Tier identifies a backup schedule tier (Master Plan 11.7, C22).
type Tier string

const (
	TierHourly Tier = "hourly"
	TierDaily  Tier = "daily"
	TierWeekly Tier = "weekly"
	TierManual Tier = "manual"
)

// Canonical alert kinds and severities emitted by backup (Master Plan 11.8, C22, R32).
const (
	AlertKindBackupFailed       = "backup_failed"
	AlertKindRestoreDrillFailed = "restore_drill_failed"
	AlertKindLegacyConfig       = "backup_legacy_config_imported"

	SeverityInfo     = "info"
	SeverityWarning  = "warning"
	SeverityCritical = "critical"
)

// Canonical audit actions emitted by backup (Master Plan C22, R41).
const (
	AuditBackupCompleted    = "backup.completed"
	AuditBackupRestored     = "backup.restored"
	AuditDrillCompleted     = "drill.completed"
	AuditTargetSaved        = "backup.target_saved"
	AuditTargetEnabled      = "backup.target_enabled"
	AuditTargetDisabled     = "backup.target_disabled"
	AuditTargetDeleted      = "backup.target_deleted"
	AuditTargetTested       = "backup.target_tested"
	AuditBackupTest         = "backup.test"
	AuditRestoreTest        = "restore.test"
	AuditBackupTestRun      = "backup.test_run"
	AuditRestoreTested      = "backup.restore_tested"
	AuditCredentialReplaced = "backup.credential_replaced"
	AuditSettingChanged     = "setting.changed"
	AuditRecipientsChanged  = "backup.recipients_changed"
)

// Default configuration constants from Master Plan C22.
const (
	DefaultHourlyKeepNormal = 24
	DefaultHourlyKeepSmall  = 12
	DefaultDailyKeepNormal  = 7
	DefaultDailyKeepSmall   = 3
	DefaultWeeklyKeepNormal = 4
	DefaultWeeklyKeepSmall  = 2
	DefaultHermesKeep       = 7
	DefaultTargetDailyKeep  = 7
	DefaultTargetWeeklyKeep = 4
	DefaultCopyTimeout      = 60 * time.Minute
	DefaultTestBackupBytes  = 1 << 20 // 1 MiB (Master Plan C22)
	DefaultHourlyFreshLimit = 3 * time.Hour
)

// Sentinel errors returned by backup operations.
var (
	ErrInvalidConfig     = errors.New("backup: invalid configuration")
	ErrNotFound          = errors.New("backup: not found")
	ErrVersionConflict   = errors.New("version_conflict")
	ErrLastOffsiteTarget = errors.New("last_offsite_target")
	ErrIntegrityFailed   = errors.New("backup: sqlite integrity_check failed")
	ErrChecksumMismatch  = errors.New("backup: checksum mismatch")
	ErrRowCountMismatch  = errors.New("backup: key table row count mismatch")
	ErrAuditVerifyFailed = errors.New("backup: restored audit chain verification failed")
	ErrDrillFailed       = errors.New("backup: restore drill failed")
	ErrSkippedDisk       = errors.New("skipped_disk")
	ErrBackupInProgress  = errors.New("backup: another backup is already running")
)

// Retention holds effective local and target retention counts derived from limits.Caps
// (Master Plan 11.7, C22, Part 21.11; Dev Plan §0.2 item 17).
type Retention struct {
	HourlyLocal     int
	DailyLocal      int
	WeeklyLocal     int
	HermesLocal     int
	DailyTarget     int
	WeeklyTarget    int
	StepPages       int
	OffsiteRequired bool
}

// RetentionForCaps returns the binding retention counts and SQLite step size for caps:
//   - disk-normal: hourly 24, daily 7, weekly 4 (off-site optional)
//   - disk-small:  hourly 12, daily 3, weekly 2 (off-site required via caps.OffsiteBackupRequired())
//   - Hermes homes nightly: 7
//   - Off-site targets: 7 daily, 4 weekly (C22: disk class describes the hub, not the target)
//   - Step pages: 256 on lean, 1024 on standard/plus (C22)
func RetentionForCaps(caps limits.Caps) Retention {
	if caps.Name() == "" {
		caps = limits.For(limits.Lean, limits.DiskNormal)
	}
	r := Retention{
		HourlyLocal:     DefaultHourlyKeepNormal,
		DailyLocal:      DefaultDailyKeepNormal,
		WeeklyLocal:     DefaultWeeklyKeepNormal,
		HermesLocal:     DefaultHermesKeep,
		DailyTarget:     DefaultTargetDailyKeep,
		WeeklyTarget:    DefaultTargetWeeklyKeep,
		StepPages:       StepPagesForCaps(caps),
		OffsiteRequired: caps.OffsiteBackupRequired(),
	}
	if caps.DiskClass() == limits.DiskSmall {
		r.HourlyLocal = DefaultHourlyKeepSmall
		r.DailyLocal = DefaultDailyKeepSmall
		r.WeeklyLocal = DefaultWeeklyKeepSmall
	}
	return r
}

// StepPagesForCaps returns the C22 online backup page step cap (256 lean, 1024 standard/plus).
func StepPagesForCaps(caps limits.Caps) int {
	switch caps.Name() {
	case limits.Standard, limits.Plus:
		return 1024
	default:
		return 256
	}
}

// RetentionOverrides optionally lowers local retention counts below the hub profile/disk cap
// (Dev Plan §0.2 item 17: config may lower a cap, never raise it).
type RetentionOverrides struct {
	HourlyLocal  int
	DailyLocal   int
	WeeklyLocal  int
	HermesLocal  int
	DailyTarget  int
	WeeklyTarget int
}

func applyRetentionOverrides(base Retention, ov RetentionOverrides, logger *slog.Logger) Retention {
	clamp := func(key string, requested, capVal int) int {
		if requested <= 0 {
			return capVal
		}
		if requested > capVal {
			logger.Warn("backup retention override exceeds disk class cap; clamping",
				"code", "cap_exceeds_profile", "key", key, "requested", requested, "cap", capVal)
			return capVal
		}
		return requested
	}
	base.HourlyLocal = clamp("backup.hourly_keep", ov.HourlyLocal, base.HourlyLocal)
	base.DailyLocal = clamp("backup.daily_keep", ov.DailyLocal, base.DailyLocal)
	base.WeeklyLocal = clamp("backup.weekly_keep", ov.WeeklyLocal, base.WeeklyLocal)
	base.HermesLocal = clamp("backup.hermes_keep", ov.HermesLocal, base.HermesLocal)
	if ov.DailyTarget > 0 {
		base.DailyTarget = ov.DailyTarget
	}
	if ov.WeeklyTarget > 0 {
		base.WeeklyTarget = ov.WeeklyTarget
	}
	return base
}

// AlertSink raises and clears alerts through internal/alerts (never writing table `alert` directly;
// AGENTS.md §4, Master Plan C24, R32).
type AlertSink interface {
	Raise(ctx context.Context, a Alert) error
	Clear(ctx context.Context, dedupeKey string) error
}

// Alert is an alert request emitted by backup.
type Alert struct {
	Kind       string         // "backup_failed" | "restore_drill_failed" | ...
	Severity   string         // "info" | "warning" | "critical"
	Source     string         // "backup"
	SubjectRef string         // target id, set id, or drill id
	DedupeKey  string         // stable deduplication key
	Detail     map[string]any // structured non-secret detail
}

// AuditEvent is one non-secret audit entry emitted by backup.
type AuditEvent struct {
	Actor   string
	Action  string
	Target  string
	Details map[string]any
}

// AuditSink records backup audit events.
type AuditSink interface {
	Record(ctx context.Context, ev AuditEvent) error
}

// TxAuditSink is an optional extension of AuditSink that writes audit rows inside a store.Writer
// transaction so domain state and audit commit atomically.
type TxAuditSink interface {
	AuditSink
	RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error
}

type auditLogAdapter struct {
	log *audit.Log
}

// NewAuditSink adapts *audit.Log to TxAuditSink.
func NewAuditSink(log *audit.Log) TxAuditSink {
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
		Details: ev.Details,
	})
	return err
}

func (a auditLogAdapter) RecordTx(ctx context.Context, w *store.Writer, ev AuditEvent) error {
	actor := ev.Actor
	if actor == "" {
		actor = "system"
	}
	_, err := a.log.AppendTx(ctx, w, audit.Entry{
		Actor:   actor,
		Action:  ev.Action,
		Target:  ev.Target,
		Details: ev.Details,
	})
	return err
}

// Deleter removes scratch directory trees through internal/cleanup.Deleter so backup never calls
// os.RemoveAll directly (AGENTS.md §3, Dev Plan §5.3).
type Deleter interface {
	Delete(ctx context.Context, path string) error
}

// ScheduleRegistrar matches *scheduler.Scheduler.RegisterHandler for wiring C22 jobs into C20.
type ScheduleRegistrar interface {
	RegisterHandler(name string, h scheduler.Handler) error
}

// TokenVerifier verifies Bearer access tokens when AdminHandler is called without api auth middleware.
type TokenVerifier interface {
	VerifyAccessToken(ctx context.Context, token string) (identity.Session, error)
}

// Metrics receives C22 Prometheus observations (Master Plan C22 Observability).
type Metrics interface {
	SetLastSuccess(tier Tier, unixSeconds float64)
	SetBackupBytes(tier Tier, bytes int64)
	SetOffsiteLagSeconds(seconds float64)
	SetRestoreDrillResult(code float64) // 1=ok, 0=failed, 2=skipped_disk
	IncTargetCopy(targetID, result string)
	ObserveTargetCopy(d time.Duration)
	SetTargetStatus(targetID string, status float64) // 1=ok, 0=failing
}

// RegistryMetrics registers the C22 Prometheus metrics on a *metrics.Registry.
type RegistryMetrics struct {
	lastSuccess *metrics.GaugeVec
	bytes       *metrics.GaugeVec
	offsiteLag  *metrics.Gauge
	drillResult *metrics.Gauge
	copyTotal   *metrics.CounterVec
	copySec     *metrics.Histogram
	targetStat  *metrics.GaugeVec
}

var _ Metrics = (*RegistryMetrics)(nil)

// NewRegistryMetrics registers the C22 backup metrics on reg.
func NewRegistryMetrics(reg *metrics.Registry) (*RegistryMetrics, error) {
	if reg == nil {
		return nil, nil
	}
	lastSuccess, err := reg.RegisterGaugeVec(
		"guild_backup_last_success_timestamp",
		"Unix timestamp of the last successful backup by set tier.",
		"set",
	)
	if err != nil {
		return nil, fmt.Errorf("backup: register guild_backup_last_success_timestamp: %w", err)
	}
	bytesG, err := reg.RegisterGaugeVec(
		"guild_backup_bytes",
		"Size in bytes of the most recent backup set by tier.",
		"set",
	)
	if err != nil {
		return nil, fmt.Errorf("backup: register guild_backup_bytes: %w", err)
	}
	offsiteLag, err := reg.RegisterGauge(
		"guild_backup_offsite_lag_seconds",
		"Seconds since the last verified off-site backup copy.",
	)
	if err != nil {
		return nil, fmt.Errorf("backup: register guild_backup_offsite_lag_seconds: %w", err)
	}
	drillResult, err := reg.RegisterGauge(
		"guild_restore_drill_result",
		"Result of the latest restore drill (1=ok, 0=failed, 2=skipped_disk).",
	)
	if err != nil {
		return nil, fmt.Errorf("backup: register guild_restore_drill_result: %w", err)
	}
	copyTotal, err := reg.RegisterCounterVec(
		"guild_backup_copy_total",
		"Total off-site backup copies by target and result.",
		"target", "result",
	)
	if err != nil {
		return nil, fmt.Errorf("backup: register guild_backup_copy_total: %w", err)
	}
	copySec, err := reg.RegisterHistogram(
		"guild_backup_copy_seconds",
		"Duration of off-site backup copy operations in seconds.",
		[]float64{0.1, 0.5, 1, 5, 15, 30, 60, 180, 600, 1800, 3600},
	)
	if err != nil {
		return nil, fmt.Errorf("backup: register guild_backup_copy_seconds: %w", err)
	}
	targetStat, err := reg.RegisterGaugeVec(
		"guild_backup_target_status",
		"Health status of each off-site backup target (1=ok, 0=failing).",
		"target",
	)
	if err != nil {
		return nil, fmt.Errorf("backup: register guild_backup_target_status: %w", err)
	}
	return &RegistryMetrics{
		lastSuccess: lastSuccess,
		bytes:       bytesG,
		offsiteLag:  offsiteLag,
		drillResult: drillResult,
		copyTotal:   copyTotal,
		copySec:     copySec,
		targetStat:  targetStat,
	}, nil
}

func (m *RegistryMetrics) SetLastSuccess(tier Tier, unixSeconds float64) {
	m.lastSuccess.With(string(tier)).Set(unixSeconds)
}

func (m *RegistryMetrics) SetBackupBytes(tier Tier, bytes int64) {
	m.bytes.With(string(tier)).Set(float64(bytes))
}

func (m *RegistryMetrics) SetOffsiteLagSeconds(seconds float64) {
	if seconds < 0 {
		seconds = 0
	}
	m.offsiteLag.Set(seconds)
}

func (m *RegistryMetrics) SetRestoreDrillResult(code float64) {
	m.drillResult.Set(code)
}

func (m *RegistryMetrics) IncTargetCopy(targetID, result string) {
	m.copyTotal.With(targetID, result).Inc()
}

func (m *RegistryMetrics) ObserveTargetCopy(d time.Duration) {
	m.copySec.Observe(d.Seconds())
}

func (m *RegistryMetrics) SetTargetStatus(targetID string, status float64) {
	m.targetStat.With(targetID).Set(status)
}

// SnapshotFunc creates a point-in-time SQLite database snapshot at dstPath from srcDBPath.
// Default implementation runs SQLite `VACUUM INTO`.
type SnapshotFunc func(ctx context.Context, srcDBPath, dstPath string) error

// Config configures a backup Manager.
type Config struct {
	// HubID uniquely namespaces off-site sets under guildhall/<hub_id>/. Defaults to "hub".
	HubID string
	// HubRoot is the hub data directory ($GH). Required.
	HubRoot string
	// BackupsDir overrides $GH/backups when non-empty.
	BackupsDir string
	// HermesDir overrides $GH/hermes when non-empty (memories & skills nightly snapshot).
	HermesDir string
	// AuditDir overrides $GH/audit when non-empty (append-only daily JSONL segments).
	AuditDir string

	// Caps supplies hub profile and disk class limits (hourly 24/12, daily 7/3, weekly 4/2,
	// OffsiteBackupRequired on disk-small). Defaults to limits.For(limits.Lean, limits.DiskNormal).
	Caps limits.Caps
	// RetentionOverrides optionally lowers local retention counts (never raised above Caps).
	RetentionOverrides RetentionOverrides

	// Store is the hub SQLite store (used for VACUUM INTO source path, table counts, and backup_target CRUD).
	Store *store.Store
	// Secrets stores and loads write-only target credentials (backup/<target_id>). Optional if no secret-bearing targets are used.
	Secrets *secrets.Store
	// Policy optionally enforces RBAC on AdminService backup RPCs when wired.
	Policy *policy.Engine
	// TwoPerson optionally enforces two-person approval (and 10m solo-mode delay) when replacing target credentials.
	TwoPerson *twoperson.Manager
	// Verifier optionally verifies Bearer access tokens if AdminHandler runs without api auth middleware.
	Verifier TokenVerifier

	// Encrypter encrypts and decrypts off-site backup sets (defaults to AgeEncrypter).
	Encrypter Encrypter
	// HubRecipient is the hub's age1... public key (always included in recipients).
	HubRecipient string
	// HubIdentity is the hub's AGE-SECRET-KEY-1... private key (used for backup/restore tests and drills).
	HubIdentity secrets.Secret
	// BreakGlassRecipient is the owner's offline age1... public key (always included in recipients).
	BreakGlassRecipient string

	// Drivers supplies the target kind drivers (defaults to targets.DefaultRegistry).
	Drivers *targets.Registry
	// Deleter removes restore drill/test scratch directories (wired to *cleanup.Deleter in production).
	Deleter Deleter
	// Alerts raises backup_failed and restore_drill_failed alerts (never writes alert table directly).
	Alerts AlertSink
	// Audit records backup.* and drill.completed audit events.
	Audit AuditSink
	// Metrics records C22 Prometheus metrics.
	Metrics Metrics

	// CopyTimeout bounds each individual target copy (default 60m per C22 backup.copy_timeout_min).
	CopyTimeout time.Duration
	// TestBackupBytes overrides the default 1 MiB payload size of RunBackupTest when > 0.
	TestBackupBytes int
	// ProbeBytes overrides the default 1 MiB probe size of TestConnection when > 0.
	ProbeBytes int

	// SnapshotFunc overrides SQLite VACUUM INTO (defaults to vacuumIntoSnapshot).
	SnapshotFunc SnapshotFunc
	// ReadFreeSpace overrides statfs free-space inspection (defaults to targets.FreeSpaceBytes).
	ReadFreeSpace targets.FreeSpaceReader
	// Now provides timestamps (defaults to time.Now).
	Now func() time.Time
	// Logger defaults to slog.New(slog.DiscardHandler).
	Logger *slog.Logger
}

// ManifestFile records the relative path, byte size, and SHA-256 hex digest of one file in a set.
type ManifestFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest is stored inside every local backup set and inside every encrypted off-site bundle.
type Manifest struct {
	Version         int              `json:"version"`
	SetID           string           `json:"set_id"`
	HubID           string           `json:"hub_id"`
	Tier            Tier             `json:"tier"`
	CreatedAt       int64            `json:"created_at"` // ms UTC
	Files           []ManifestFile   `json:"files"`
	TableCounts     map[string]int64 `json:"table_counts"`
	AuditHeadSeq    int64            `json:"audit_head_seq"`
	AuditHeadHash   string           `json:"audit_head_hash,omitempty"`
	HermesFileCount int              `json:"hermes_file_count"`
	AuditSegCount   int              `json:"audit_segment_count"`
	BundleSHA256    string           `json:"bundle_sha256,omitempty"`
	BundleSizeBytes int64            `json:"bundle_size_bytes,omitempty"`
}

// RemoteManifest is the cleartext non-secret metadata envelope stored alongside bundle.tar.gz.age
// on off-site targets so listings and read-back verification do not require decrypting every set.
type RemoteManifest struct {
	Version         int    `json:"version"`
	SetID           string `json:"set_id"`
	HubID           string `json:"hub_id"`
	Tier            Tier   `json:"tier"`
	CreatedAt       int64  `json:"created_at"`
	BundleSHA256    string `json:"bundle_sha256"`
	BundleSizeBytes int64  `json:"bundle_size_bytes"`
}

// SetInfo summarizes one backup set for ListBackups.
type SetInfo struct {
	ID        string `json:"id"`
	Tier      Tier   `json:"tier"`
	TargetID  string `json:"target_id,omitempty"` // empty = local
	CreatedAt int64  `json:"created_at"`
	SizeBytes int64  `json:"size_bytes"`
	Verified  bool   `json:"verified"`
	Path      string `json:"path,omitempty"`
}

// CopyRecord tracks one off-site copy of a set to one target (Master Plan C22 backup_copy).
type CopyRecord struct {
	SetID      string `json:"set_id"`
	Tier       Tier   `json:"tier"`
	TargetID   string `json:"target_id"`
	TargetName string `json:"target_name"`
	State      string `json:"state"` // "verified" | "failed"
	Bytes      int64  `json:"bytes"`
	SHA256     string `json:"sha256,omitempty"`
	StartedAt  int64  `json:"started_at"`
	EndedAt    int64  `json:"ended_at"`
	Error      string `json:"error,omitempty"`
}

// BackupRunResult reports the outcome of RunHourly, RunNightly, RunWeekly, or RunBackupNow.
type BackupRunResult struct {
	SetID              string       `json:"set_id"`
	Tier               Tier         `json:"tier"`
	LocalDir           string       `json:"local_dir"`
	Manifest           Manifest     `json:"manifest"`
	HermesSnapshotDir  string       `json:"hermes_snapshot_dir,omitempty"`
	Copies             []CopyRecord `json:"copies,omitempty"`
	AuditSegmentsSaved int          `json:"audit_segments_saved,omitempty"`
	PrunedLocal        int          `json:"pruned_local"`
}

// DrillReport records the outcome of one automated restore drill or manual restore test (PROP-A6, C22).
type DrillReport struct {
	ID              string                `json:"id"`
	BackupSetID     string                `json:"backup_set"`
	TargetID        string                `json:"target_id,omitempty"` // empty when local-only
	TargetName      string                `json:"target_name,omitempty"`
	StartedAt       int64                 `json:"started_at"`
	EndedAt         int64                 `json:"ended_at"`
	DurationMs      int64                 `json:"duration_ms"`
	Result          string                `json:"result"` // "ok" | "failed" | "skipped_disk"
	LocalOnly       bool                  `json:"local_only,omitempty"`
	Warning         string                `json:"warning,omitempty"`
	Checks          []targets.CheckResult `json:"checks"`
	Error           string                `json:"error,omitempty"`
	ScratchCleaned  bool                  `json:"scratch_cleaned"`
	TableCounts     map[string]int64      `json:"table_counts,omitempty"`
	AuditChecked    int64                 `json:"audit_checked"`
	HermesFileCount int                   `json:"hermes_file_count"`
}
