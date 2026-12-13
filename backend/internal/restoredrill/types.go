package restoredrill

import "time"

// Canonical restore drill outcomes, check keys, and audit action (Master Plan Part 23.6).
const (
	ResultOK          = "ok"
	ResultFailed      = "failed"
	ResultSkippedDisk = "skipped_disk"

	CheckRestore        = "restore_extract"
	CheckIntegrityCheck = "sqlite_integrity_check"
	CheckAuditChain     = "audit_hash_chain"
	CheckRowCounts      = "table_row_counts"
	CheckHermesSnapshot = "hermes_snapshot"
	CheckDiskSpace      = "disk_space"

	AuditActionBackupDrill = "backup.drill"
	SkipDiskWarningEN      = "Restore drill skipped: not enough free space"
	SkipDiskWarningZH      = "已跳过恢复演练：磁盘剩余空间不足"
)

// CoreTables lists the Guild Hall SQLite tables counted during every restore drill.
var CoreTables = []string{
	"member",
	"project",
	"thread",
	"message",
	"audit",
	"event",
	"build_job",
}

// CheckResult records the outcome of one verification step in a restore drill.
type CheckResult struct {
	Key     string `json:"key"`
	Passed  bool   `json:"passed"`
	Skipped bool   `json:"skipped,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// RestoredSet describes the files materialized into the drill directory by BackupRestorer.
type RestoredSet struct {
	BackupSetID     string `json:"backup_set_id"`
	TargetID        string `json:"target_id,omitempty"`
	DBPath          string `json:"db_path"`
	AuditDir        string `json:"audit_dir,omitempty"`
	HermesDir       string `json:"hermes_dir,omitempty"`
	BackupSizeBytes int64  `json:"backup_size_bytes,omitempty"`
}

// DrillReport summarizes one monthly (or on-demand) restore drill execution.
type DrillReport struct {
	ID              string           `json:"id"`
	BackupSetID     string           `json:"backup_set_id"`
	TargetID        string           `json:"target_id,omitempty"`
	StartedAtMs     int64            `json:"started_at_ms"`
	EndedAtMs       int64            `json:"ended_at_ms"`
	DurationMs      int64            `json:"duration_ms"`
	Result          string           `json:"result"` // "ok" | "failed" | "skipped_disk"
	Warning         string           `json:"warning,omitempty"`
	Error           string           `json:"error,omitempty"`
	Checks          []CheckResult    `json:"checks"`
	TableCounts     map[string]int64 `json:"table_counts,omitempty"`
	AuditChecked    int64            `json:"audit_checked"`
	HermesFileCount int              `json:"hermes_file_count"`
	ScratchCleaned  bool             `json:"scratch_cleaned"`
	AlertID         string           `json:"alert_id,omitempty"`
}

// WeeklyReportSection holds the bilingual weekly-report snippet for the latest restore drill.
type WeeklyReportSection struct {
	Result      string    `json:"result"`
	BackupSetID string    `json:"backup_set_id"`
	NextDrillAt time.Time `json:"next_drill_at"`
	SummaryEN   string    `json:"summary_en"`
	SummaryZH   string    `json:"summary_zh"`
}
