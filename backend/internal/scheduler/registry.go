package scheduler

import "time"

// Canonical scheduled entry names (Master Plan Part 20 C20, Dev Plan §3.4, R11, R12, R56,
// and conformance fixture 09_hub_profile_alerts_onduty.json).
const (
	// Window-derived entries (R12, R37, R56, C20).
	JobCleanupNightly        = "cleanup_nightly"
	JobCleanupSunday         = "cleanup_sunday"
	JobRestoreDrill          = "restore_drill"
	JobExclusiveWindowOpen   = "exclusive_window_open"
	JobExclusiveWindowClose  = "exclusive_window_close"
	JobExclusiveWindowNotice = "exclusive_window_notice"

	// Fixed-clock jobs (v4 + v5 + v6; independent of exclusive window, R12).
	JobStaleDetector         = "stale_detector"
	JobDailyUpdates          = "daily_updates"
	JobMorningBrief          = "morning_brief"
	JobReport1800            = "report_1800"
	JobWeeklyReport          = "weekly_report"
	JobDiskReport            = "disk_report"
	JobBackupHourly          = "backup_hourly"
	JobBackupNightly         = "backup_nightly"
	JobBackupWeekly          = "backup_weekly"
	JobArchiveRemotePush     = "archive_remote_push"
	JobRetention             = "retention"
	JobDiagnosticsRetention  = "diagnostics_retention"
	JobDevinfoVerify         = "devinfo_verify"
	JobAuditVerifyDaily      = "audit_verify_daily"
	JobPragmaOptimize        = "pragma_optimize"
	JobAuditVerifyWeekly     = "audit_verify_weekly"
	JobExpiryMonitor         = "expiry_monitor"
	JobDevinfoDeepVerify     = "devinfo_deep_verify"
	JobProviderAccountTest   = "provider_account_test"
	JobExpiryMonitorPost     = "expiry_monitor_post"
	JobQuarterlyAccessReview = "quarterly_access_review"
	JobOnDutyMaterialize     = "onduty_materialize"
	JobExpiredRolesSweep     = "expired_roles_sweep"

	// Fixed monitors (never marked missed on recovery; resume on next tick).
	JobSwapWearSample       = "swap_wear_sample"
	JobSwapWearReset        = "swap_wear_reset"
	JobOnDutyHandoff        = "onduty_handoff"
	JobAlertEscalationSweep = "alert_escalation_sweep"
	JobTwoPersonExpirySweep = "twoperson_expiry_sweep"
	JobArchiveLagCheck      = "archive_lag_check"
	JobBackupTargetHealth   = "backup_target_health"
	JobDiskSample           = "disk_sample"

	// Fixed polls (never marked missed on recovery; resume on next tick).
	JobNodeHeartbeatSweep = "node_heartbeat_sweep"
	JobDevinfoPRPoll      = "devinfo_pr_poll"
	JobGitHubReviewPoll   = "github_review_poll"
	JobRepoFetch          = "repo_fetch"
	JobFeishuOrgSync      = "feishu_org_sync"
	JobNodeCapabilityPoll = "node_capability_probe"
)

// DerivedRole identifies how a RuleDerived entry computes its schedule from WindowConfig.
type DerivedRole string

const (
	DerivedNone           DerivedRole = ""
	DerivedCleanupNightly DerivedRole = "cleanup_nightly"
	DerivedCleanupSunday  DerivedRole = "cleanup_sunday"
	DerivedRestoreDrill   DerivedRole = "restore_drill"
	DerivedWindowOpen     DerivedRole = "window_open"
	DerivedWindowClose    DerivedRole = "window_close"
	DerivedWindowNotice   DerivedRole = "window_notice"
)

// ActiveCondition names the predicate that determines whether an entry is currently scheduled.
type ActiveCondition string

const (
	ActiveAlways        ActiveCondition = "always"
	ActiveWindow        ActiveCondition = "window_active"
	ActiveDrill         ActiveCondition = "drill_enabled"
	ActiveDevinfo       ActiveCondition = "devinfo_configured"
	ActiveArchiveRemote ActiveCondition = "archive_remote_configured"
	ActiveBackupTarget  ActiveCondition = "backup_target_configured"
	ActiveProvider      ActiveCondition = "provider_account_exists"
	ActiveOnDutyRoster  ActiveCondition = "onduty_roster_exists"
	ActiveBuildNode     ActiveCondition = "build_node_registered"
)

// Entry describes one registered schedule entry in the hub's compiled-in table (Master Plan C20).
type Entry struct {
	Name        string
	Rule        Rule
	Kind        Kind
	Spec        ScheduleSpec
	Heavy       bool // true only if handler starts a heavy build job; fixed heavy jobs inside window are refused (R12)
	DerivedRole DerivedRole
	ActiveWhen  ActiveCondition
	Owner       string // component owning the handler (e.g. "C21", "C22", "C26")
}

// DefaultEntries returns the complete v4 + v5 + v6 compiled-in schedule table
// (Master Plan Part 20 C20, Dev Plan §3.4, rules R11, R12, R37, R56, WP-125).
func DefaultEntries() []Entry {
	return []Entry{
		// --- Window-derived entries (R12, R37, R56, C20) ---
		{
			Name:        JobExclusiveWindowOpen,
			Rule:        RuleDerived,
			Kind:        KindJob,
			Spec:        ScheduleSpec{Cadence: CadenceWeekdays, Hour: 1, Minute: 0, Weekdays: allWeekdays()},
			DerivedRole: DerivedWindowOpen,
			ActiveWhen:  ActiveWindow,
			Owner:       "C16",
		},
		{
			Name:        JobExclusiveWindowClose,
			Rule:        RuleDerived,
			Kind:        KindJob,
			Spec:        ScheduleSpec{Cadence: CadenceWeekdays, Hour: 5, Minute: 0, Weekdays: allWeekdays()},
			DerivedRole: DerivedWindowClose,
			ActiveWhen:  ActiveWindow,
			Owner:       "C16",
		},
		{
			Name:        JobExclusiveWindowNotice,
			Rule:        RuleDerived,
			Kind:        KindMonitor,
			Spec:        ScheduleSpec{Cadence: CadenceWeekdays, Hour: 0, Minute: 30, Weekdays: allWeekdays()},
			DerivedRole: DerivedWindowNotice,
			ActiveWhen:  ActiveWindow,
			Owner:       "C16",
		},
		{
			Name:        JobCleanupNightly,
			Rule:        RuleDerived,
			Kind:        KindJob,
			Spec:        ScheduleSpec{Cadence: CadenceDaily, Hour: 2, Minute: 30},
			DerivedRole: DerivedCleanupNightly,
			ActiveWhen:  ActiveAlways,
			Owner:       "C21",
		},
		{
			Name:        JobCleanupSunday,
			Rule:        RuleDerived,
			Kind:        KindJob,
			Spec:        ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Sunday, Hour: 3, Minute: 30},
			DerivedRole: DerivedCleanupSunday,
			ActiveWhen:  ActiveAlways,
			Owner:       "C21",
		},
		{
			Name:        JobRestoreDrill,
			Rule:        RuleDerived,
			Kind:        KindJob,
			Spec:        ScheduleSpec{Cadence: CadenceMonthlyNthWeekday, Weekday: time.Sunday, Nth: 1, Hour: 5, Minute: 30},
			DerivedRole: DerivedRestoreDrill,
			ActiveWhen:  ActiveDrill,
			Owner:       "C22",
		},

		// --- Fixed-clock jobs (independent of exclusive window, R12) ---
		{
			Name:       JobOnDutyMaterialize,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 0, Minute: 10},
			ActiveWhen: ActiveAlways,
			Owner:      "C24",
		},
		{
			Name:       JobExpiredRolesSweep,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 0, Minute: 20},
			ActiveWhen: ActiveAlways,
			Owner:      "C7",
		},
		{
			Name:       JobBackupHourly,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceHourly, Minute: 15},
			ActiveWhen: ActiveAlways,
			Owner:      "C22",
		},
		{
			Name:       JobBackupNightly,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 3, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C22",
		},
		{
			Name:       JobBackupWeekly,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Sunday, Hour: 3, Minute: 10},
			ActiveWhen: ActiveAlways,
			Owner:      "C22",
		},
		{
			Name:       JobArchiveRemotePush,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 3, Minute: 40},
			ActiveWhen: ActiveArchiveRemote,
			Owner:      "C22",
		},
		{
			Name:       JobRetention,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 4, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C9",
		},
		{
			Name:       JobDiagnosticsRetention,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 4, Minute: 5},
			ActiveWhen: ActiveAlways,
			Owner:      "diagnostics",
		},
		{
			Name:       JobDevinfoVerify,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 4, Minute: 15},
			ActiveWhen: ActiveDevinfo,
			Owner:      "C17",
		},
		{
			Name:       JobAuditVerifyDaily,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 4, Minute: 30},
			ActiveWhen: ActiveAlways,
			Owner:      "C11",
		},
		{
			Name:       JobPragmaOptimize,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 4, Minute: 45},
			ActiveWhen: ActiveAlways,
			Owner:      "C9",
		},
		{
			Name:       JobAuditVerifyWeekly,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Sunday, Hour: 5, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C11",
		},
		{
			Name:       JobExpiryMonitor,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 6, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C17",
		},
		{
			Name:       JobDevinfoDeepVerify,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Monday, Hour: 6, Minute: 0},
			ActiveWhen: ActiveDevinfo,
			Owner:      "C17",
		},
		{
			Name:       JobProviderAccountTest,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 6, Minute: 30},
			ActiveWhen: ActiveProvider,
			Owner:      "C8",
		},
		{
			Name:       JobStaleDetector,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 7, Minute: 45},
			ActiveWhen: ActiveAlways,
			Owner:      "C26",
		},
		{
			Name:       JobDailyUpdates,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceWorkdays, Hour: 8, Minute: 5},
			ActiveWhen: ActiveAlways,
			Owner:      "C26",
		},
		{
			Name:       JobMorningBrief,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceWorkdays, Hour: 8, Minute: 30},
			ActiveWhen: ActiveAlways,
			Owner:      "C26",
		},
		{
			Name:       JobDiskReport,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceMonthlyNthWeekday, Weekday: time.Sunday, Nth: 1, Hour: 9, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C21",
		},
		{
			Name:       JobExpiryMonitorPost,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 9, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C17",
		},
		{
			Name: JobQuarterlyAccessReview,
			Rule: RuleFixed,
			Kind: KindJob,
			Spec: ScheduleSpec{
				Cadence: CadenceQuarterlyNthWeekday,
				Weekday: time.Monday,
				Nth:     1,
				Months:  []time.Month{time.January, time.April, time.July, time.October},
				Hour:    10,
				Minute:  0,
			},
			ActiveWhen: ActiveAlways,
			Owner:      "C17",
		},
		{
			Name:       JobWeeklyReport,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceWeekly, Weekday: time.Friday, Hour: 17, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C26",
		},
		{
			Name:       JobReport1800,
			Rule:       RuleFixed,
			Kind:       KindJob,
			Spec:       ScheduleSpec{Cadence: CadenceWorkdays, Hour: 18, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C26",
		},

		// --- Fixed monitors (never marked missed; resume on next tick) ---
		{
			Name:       JobSwapWearReset,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 0, Minute: 0},
			ActiveWhen: ActiveAlways,
			Owner:      "C16",
		},
		{
			Name:       JobOnDutyHandoff,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 9, Minute: 0},
			ActiveWhen: ActiveOnDutyRoster,
			Owner:      "C24",
		},
		{
			Name:       JobSwapWearSample,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceDaily, Hour: 23, Minute: 55},
			ActiveWhen: ActiveAlways,
			Owner:      "C16",
		},
		{
			Name:       JobAlertEscalationSweep,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 30 * time.Second},
			ActiveWhen: ActiveAlways,
			Owner:      "C24",
		},
		{
			Name:       JobTwoPersonExpirySweep,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 60 * time.Second},
			ActiveWhen: ActiveAlways,
			Owner:      "twoperson",
		},
		{
			Name:       JobDiskSample,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 10 * time.Minute},
			ActiveWhen: ActiveAlways,
			Owner:      "C21",
		},
		{
			Name:       JobArchiveLagCheck,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 10 * time.Minute},
			ActiveWhen: ActiveArchiveRemote,
			Owner:      "C22",
		},
		{
			Name:       JobBackupTargetHealth,
			Rule:       RuleFixed,
			Kind:       KindMonitor,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 6 * time.Hour},
			ActiveWhen: ActiveBackupTarget,
			Owner:      "C22",
		},

		// --- Fixed polls (never marked missed; resume on next tick) ---
		{
			Name:       JobNodeHeartbeatSweep,
			Rule:       RuleFixed,
			Kind:       KindPoll,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 10 * time.Second},
			ActiveWhen: ActiveAlways,
			Owner:      "C15",
		},
		{
			Name:       JobDevinfoPRPoll,
			Rule:       RuleFixed,
			Kind:       KindPoll,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 60 * time.Second},
			ActiveWhen: ActiveDevinfo,
			Owner:      "C17",
		},
		{
			Name:       JobGitHubReviewPoll,
			Rule:       RuleFixed,
			Kind:       KindPoll,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 60 * time.Second},
			ActiveWhen: ActiveAlways,
			Owner:      "C10",
		},
		{
			Name:       JobRepoFetch,
			Rule:       RuleFixed,
			Kind:       KindPoll,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 5 * time.Minute},
			ActiveWhen: ActiveAlways,
			Owner:      "C10",
		},
		{
			Name:       JobFeishuOrgSync,
			Rule:       RuleFixed,
			Kind:       KindPoll,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: 30 * time.Minute},
			ActiveWhen: ActiveAlways,
			Owner:      "C7",
		},
		{
			Name:       JobNodeCapabilityPoll,
			Rule:       RuleFixed,
			Kind:       KindPoll,
			Spec:       ScheduleSpec{Cadence: CadenceInterval, Interval: time.Hour},
			ActiveWhen: ActiveBuildNode,
			Owner:      "C15",
		},
	}
}

func allWeekdays() []time.Weekday {
	return []time.Weekday{
		time.Monday,
		time.Tuesday,
		time.Wednesday,
		time.Thursday,
		time.Friday,
		time.Saturday,
		time.Sunday,
	}
}
