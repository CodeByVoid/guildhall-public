package alerts

import "strings"

// Canonical Dev Plan §3.14 alert kinds (all 23 normative v6 kinds, R32, Master Plan C24).
const (
	KindHubMemoryPressure    = "hub_memory_pressure"
	KindDiskThreshold        = "disk_threshold"
	KindCleanupFailed        = "cleanup_failed"
	KindBackupFailed         = "backup_failed"
	KindArchivePushFailed    = "archive_push_failed"
	KindArchiveLag           = "archive_lag"
	KindRestoreDrillFailed   = "restore_drill_failed"
	KindNodeOffline          = "node_offline"
	KindNodeUnhealthy        = "node_unhealthy"
	KindCloudRunnerFailed    = "cloud_runner_failed"
	KindSigningExpiry        = "signing_expiry"
	KindDevinfoVerifyFailed  = "devinfo_verify_failed"
	KindFeishuSyncFailed     = "feishu_sync_failed"
	KindProviderLoginExpired = "provider_login_expired"
	KindUPSOnBattery         = "ups_on_battery"
	KindUPSShutdownPending   = "ups_shutdown_pending"
	KindWatchdogRestart      = "watchdog_restart"
	KindMissedSchedule       = "missed_schedule"
	KindClientErrorSpike     = "client_error_spike"
	KindOutboxUncertain      = "outbox_uncertain"
	KindFanoutLatency        = "fanout_latency"
	KindSigningCleanupFailed = "signing_cleanup_failed"
	KindWindowsVMUnavailable = "windows_vm_unavailable"
)

// Additional Master Plan C24 / hub operational alert kinds.
const (
	KindFeishuConnDown           = "feishu_conn_down"
	KindSwapWear                 = "swap_wear"
	KindHubRecovered             = "hub_recovered"
	KindHubDrift                 = "hub_drift"
	KindScheduleFailed           = "schedule_failed"
	KindAuditVerifyFailed        = "audit_verify_failed"
	KindBuildqInvariant          = "buildq_invariant"
	KindQueueWaitHigh            = "queue_wait_high"
	KindBudgetThreshold          = "budget_threshold"
	KindSecretsLocked            = "secrets_locked"
	KindHubProfileRefused        = "hub_profile_refused"
	KindSigningExposureSuspected = "signing_exposure_suspected"
	KindBackupLegacyConfig       = "backup_legacy_config_imported"
	KindMemberLeft               = "member_left"
	KindTestAlert                = "test_alert"
)

// KindSpec describes one alert kind in the compiled catalogue (Dev Plan §3.14, WP-182 step 1).
type KindSpec struct {
	Kind            string
	DefaultSeverity string // "info" | "warning" | "critical"
	DefaultSource   string
	TitleKey        string // i18n key (`alert.kind.<kind>`)
	TitleEN         string
	TitleZhHans     string
	WhatToDoEN      string
	WhatToDoZhHans  string
	Section314      bool // true for the 23 canonical Dev Plan §3.14 kinds
}

var catalogueOrder = []KindSpec{
	// ---------- Dev Plan §3.14 (23 canonical alert kinds) ----------
	{
		Kind:            KindHubMemoryPressure,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "mempressure",
		TitleKey:        "alert.kind.hub_memory_pressure",
		TitleEN:         "Hub memory pressure",
		TitleZhHans:     "中枢内存压力",
		WhatToDoEN:      "Open P18 › Health and alerts to inspect running executors, swap usage, and hub profile caps.",
		WhatToDoZhHans:  "打开 P18 › 健康与告警，查看运行中的执行器、交换分区使用情况和中枢配置上限。",
		Section314:      true,
	},
	{
		Kind:            KindDiskThreshold,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "disk",
		TitleKey:        "alert.kind.disk_threshold",
		TitleEN:         "Disk threshold reached",
		TitleZhHans:     "磁盘达到阈值",
		WhatToDoEN:      "Open P18 › Storage, archive and backups to run clean-up or inspect disk usage.",
		WhatToDoZhHans:  "打开 P18 › 存储、归档与备份，运行清理或查看磁盘占用。",
		Section314:      true,
	},
	{
		Kind:            KindCleanupFailed,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "cleanup",
		TitleKey:        "alert.kind.cleanup_failed",
		TitleEN:         "Clean-up failed",
		TitleZhHans:     "清理失败",
		WhatToDoEN:      "Review the clean-up run error in P18 › Storage, archive and backups and re-run clean-up.",
		WhatToDoZhHans:  "在 P18 › 存储、归档与备份查看清理失败原因并重新运行清理。",
		Section314:      true,
	},
	{
		Kind:            KindBackupFailed,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "backup",
		TitleKey:        "alert.kind.backup_failed",
		TitleEN:         "Backup failed",
		TitleZhHans:     "备份失败",
		WhatToDoEN:      "Check backup target connectivity and disk space in P18 › Storage, archive and backups, then run Test backup now.",
		WhatToDoZhHans:  "在 P18 › 存储、归档与备份检查备份目标连通性和磁盘空间，然后运行“立即测试备份”。",
		Section314:      true,
	},
	{
		Kind:            KindArchivePushFailed,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "archive/remote",
		TitleKey:        "alert.kind.archive_push_failed",
		TitleEN:         "Archive push failed",
		TitleZhHans:     "归档推送失败",
		WhatToDoEN:      "Run Test connection on the Git archive remote in P18 › Storage, archive and backups.",
		WhatToDoZhHans:  "在 P18 › 存储、归档与备份对归档远程仓库运行“测试连接”。",
		Section314:      true,
	},
	{
		Kind:            KindArchiveLag,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "archive/remote",
		TitleKey:        "alert.kind.archive_lag",
		TitleEN:         "Archive remote is behind",
		TitleZhHans:     "归档远程仓库同步滞后",
		WhatToDoEN:      "Verify the Git archive remote is reachable and check pending archive pushes in P18 › Storage, archive and backups.",
		WhatToDoZhHans:  "在 P18 › 存储、归档与备份确认归档远程仓库可达并检查待推送的归档提交。",
		Section314:      true,
	},
	{
		Kind:            KindRestoreDrillFailed,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "backup",
		TitleKey:        "alert.kind.restore_drill_failed",
		TitleEN:         "Restore drill failed",
		TitleZhHans:     "恢复演练失败",
		WhatToDoEN:      "Inspect the restore drill verification log and run Test restore of the latest set in P18 › Storage, archive and backups.",
		WhatToDoZhHans:  "在 P18 › 存储、归档与备份查看恢复演练日志并运行“测试恢复最新备份”。",
		Section314:      true,
	},
	{
		Kind:            KindNodeOffline,
		DefaultSeverity: SeverityInfo,
		DefaultSource:   "nodes",
		TitleKey:        "alert.kind.node_offline",
		TitleEN:         "Build node offline",
		TitleZhHans:     "构建节点离线",
		WhatToDoEN:      "Check the build node power, Tailscale connection, and guild-buildd service in P18 › Queue and nodes.",
		WhatToDoZhHans:  "在 P18 › 队列与节点检查构建节点的电源、Tailscale 连接和 guild-buildd 服务。",
		Section314:      true,
	},
	{
		Kind:            KindNodeUnhealthy,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "nodes",
		TitleKey:        "alert.kind.node_unhealthy",
		TitleEN:         "Build node unhealthy",
		TitleZhHans:     "构建节点状态异常",
		WhatToDoEN:      "Inspect disk free space, toolchain lockfile match, and recent failed jobs in P18 › Queue and nodes.",
		WhatToDoZhHans:  "在 P18 › 队列与节点检查节点剩余磁盘空间、工具链版本匹配和近期失败任务。",
		Section314:      true,
	},
	{
		Kind:            KindCloudRunnerFailed,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "cloudrunner",
		TitleKey:        "alert.kind.cloud_runner_failed",
		TitleEN:         "Cloud runner failed",
		TitleZhHans:     "云端构建器失败",
		WhatToDoEN:      "Check runner token, spend cap, and run a test job in P18 › Queue and nodes › Cloud runners.",
		WhatToDoZhHans:  "在 P18 › 队列与节点 › 云端构建器检查令牌、费用上限并运行测试任务。",
		Section314:      true,
	},
	{
		Kind:            KindSigningExpiry,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "signer",
		TitleKey:        "alert.kind.signing_expiry",
		TitleEN:         "Signing item expiring",
		TitleZhHans:     "签名材料即将过期",
		WhatToDoEN:      "Open P19 › Developer info and signing to renew the certificate or provisioning profile before expiry.",
		WhatToDoZhHans:  "打开 P19 › 开发者信息与签名，在过期前续期证书或描述文件。",
		Section314:      true,
	},
	{
		Kind:            KindDevinfoVerifyFailed,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "devinfo",
		TitleKey:        "alert.kind.devinfo_verify_failed",
		TitleEN:         "Developer info check failed",
		TitleZhHans:     "开发者信息校验失败",
		WhatToDoEN:      "Inspect devinfo verify errors in P19 › Developer info and signing; signing jobs stay blocked until resolved.",
		WhatToDoZhHans:  "在 P19 › 开发者信息与签名查看校验失败详情；问题解决前签名任务将暂停。",
		Section314:      true,
	},
	{
		Kind:            KindFeishuSyncFailed,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "feishu",
		TitleKey:        "alert.kind.feishu_sync_failed",
		TitleEN:         "Feishu sync failed",
		TitleZhHans:     "飞书同步失败",
		WhatToDoEN:      "Check Feishu connector health, app permissions, and retry failed sync items.",
		WhatToDoZhHans:  "检查飞书连接状态、应用权限，并重试失败的同步项。",
		Section314:      true,
	},
	{
		Kind:            KindProviderLoginExpired,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "providers",
		TitleKey:        "alert.kind.provider_login_expired",
		TitleEN:         "Provider login expired",
		TitleZhHans:     "服务商登录已过期",
		WhatToDoEN:      "Open P19 › Providers and models and re-authenticate the affected subscription account.",
		WhatToDoZhHans:  "打开 P19 › 服务商与模型，重新登录受影响的订阅账号。",
		Section314:      true,
	},
	{
		Kind:            KindUPSOnBattery,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "ups",
		TitleKey:        "alert.kind.ups_on_battery",
		TitleEN:         "Hub on UPS battery",
		TitleZhHans:     "中枢正在使用 UPS 电池",
		WhatToDoEN:      "Check mains power to the Mac mini hub; new build jobs pause while running on battery.",
		WhatToDoZhHans:  "检查 Mac mini 中枢的市电供电；使用电池供电期间新构建任务将暂停。",
		Section314:      true,
	},
	{
		Kind:            KindUPSShutdownPending,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "ups",
		TitleKey:        "alert.kind.ups_shutdown_pending",
		TitleEN:         "Hub shutting down on battery",
		TitleZhHans:     "中枢即将因电量不足关机",
		WhatToDoEN:      "Restore mains power immediately; guildd is draining turns and preparing a clean shutdown.",
		WhatToDoZhHans:  "请立即恢复市电；中枢正在排空任务并准备安全关机。",
		Section314:      true,
	},
	{
		Kind:            KindWatchdogRestart,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "watchdog",
		TitleKey:        "alert.kind.watchdog_restart",
		TitleEN:         "Service restarted by the watchdog",
		TitleZhHans:     "看门狗重启了服务",
		WhatToDoEN:      "Inspect hub logs and watchdog events in P18 › Health and alerts to check why the service restarted.",
		WhatToDoZhHans:  "在 P18 › 健康与告警查看中枢日志和看门狗事件，排查服务重启原因。",
		Section314:      true,
	},
	{
		Kind:            KindMissedSchedule,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "scheduler",
		TitleKey:        "alert.kind.missed_schedule",
		TitleEN:         "Scheduled job missed",
		TitleZhHans:     "定时任务已错过",
		WhatToDoEN:      "Open P18 › Health and alerts › Missed schedules to run the missed job now or dismiss it.",
		WhatToDoZhHans:  "打开 P18 › 健康与告警 › 错过的定时任务，选择立即运行或忽略。",
		Section314:      true,
	},
	{
		Kind:            KindClientErrorSpike,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "diagnostics",
		TitleKey:        "alert.kind.client_error_spike",
		TitleEN:         "Spike in client errors",
		TitleZhHans:     "客户端错误激增",
		WhatToDoEN:      "Open P18 › Diagnostics to inspect the grouped stack trace and affected client versions.",
		WhatToDoZhHans:  "打开 P18 › 诊断，查看按堆栈分组的崩溃报告和受影响的客户端版本。",
		Section314:      true,
	},
	{
		Kind:            KindOutboxUncertain,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "outbox",
		TitleKey:        "alert.kind.outbox_uncertain",
		TitleEN:         "Step waiting for a person to check",
		TitleZhHans:     "有步骤等待人工检查",
		WhatToDoEN:      "Verify whether the external side effect succeeded and mark it confirmed or failed in Guild Hall.",
		WhatToDoZhHans:  "核实外部操作是否已生效，并在百工坊中标记为已确认或失败。",
		Section314:      true,
	},
	{
		Kind:            KindFanoutLatency,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "metrics",
		TitleKey:        "alert.kind.fanout_latency",
		TitleEN:         "Message delivery is slow",
		TitleZhHans:     "消息分发缓慢",
		WhatToDoEN:      "Check hub CPU, memory pressure, and WebSocket connection health in P18 › Health and alerts.",
		WhatToDoZhHans:  "在 P18 › 健康与告警检查中枢 CPU、内存压力和 WebSocket 连接状态。",
		Section314:      true,
	},
	{
		Kind:            KindSigningCleanupFailed,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "signer",
		TitleKey:        "alert.kind.signing_cleanup_failed",
		TitleEN:         "Signing clean-up failed",
		TitleZhHans:     "签名清理失败",
		WhatToDoEN:      "Run guild-signer recover on the hub to wipe any leftover temporary signing RAM disk and keychain.",
		WhatToDoZhHans:  "在中枢运行 guild-signer recover，清理残留的临时签名内存盘和钥匙串。",
		Section314:      true,
	},
	{
		Kind:            KindWindowsVMUnavailable,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "buildrun",
		TitleKey:        "alert.kind.windows_vm_unavailable",
		TitleEN:         "Windows VM did not start",
		TitleZhHans:     "Windows 虚拟机未能启动",
		WhatToDoEN:      "Check the Windows build VM status and guild-winagent health on the hub, or route Windows jobs to a Windows build node.",
		WhatToDoZhHans:  "检查中枢上的 Windows 构建虚拟机和 guild-winagent 状态，或将任务路由到 Windows 构建节点。",
		Section314:      true,
	},

	// ---------- Additional Master Plan C24 / codebase alert kinds ----------
	{
		Kind:            KindFeishuConnDown,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "feishu",
		TitleKey:        "alert.kind.feishu_conn_down",
		TitleEN:         "Feishu long connection down",
		TitleZhHans:     "飞书长连接断开",
		WhatToDoEN:      "Check network connectivity to open.feishu.cn and Feishu app credentials in hub logs.",
		WhatToDoZhHans:  "检查中枢到 open.feishu.cn 的网络连接以及飞书应用凭据。",
	},
	{
		Kind:            KindSwapWear,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "mempressure",
		TitleKey:        "alert.kind.swap_wear",
		TitleEN:         "High swap writes today",
		TitleZhHans:     "今日交换写入量过高",
		WhatToDoEN:      "Review concurrent executors and memory caps in P18 › Health and alerts to reduce SSD wear.",
		WhatToDoZhHans:  "在 P18 › 健康与告警检查并发执行器和内存上限以降低 SSD 写入损耗。",
	},
	{
		Kind:            KindHubRecovered,
		DefaultSeverity: SeverityInfo,
		DefaultSource:   "recovery",
		TitleKey:        "alert.kind.hub_recovered",
		TitleEN:         "Hub back after a stop",
		TitleZhHans:     "中枢已恢复运行",
		WhatToDoEN:      "Review any interrupted threads or uncertain outbox items reported by start-up recovery.",
		WhatToDoZhHans:  "查看启动恢复报告中列出的中断会话或状态不确定的外部操作。",
	},
	{
		Kind:            KindHubDrift,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "ops",
		TitleKey:        "alert.kind.hub_drift",
		TitleEN:         "Hub setting changed",
		TitleZhHans:     "中枢主机设置已变更",
		WhatToDoEN:      "Run guildctl verify on the hub to review and restore changed macOS host settings.",
		WhatToDoZhHans:  "在中枢运行 guildctl verify，检查并恢复变更的 macOS 主机设置。",
	},
	{
		Kind:            KindScheduleFailed,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "scheduler",
		TitleKey:        "alert.kind.schedule_failed",
		TitleEN:         "Scheduled job failed",
		TitleZhHans:     "计划任务失败",
		WhatToDoEN:      "Inspect the scheduled job error in P18 › Health and alerts and re-run if needed.",
		WhatToDoZhHans:  "在 P18 › 健康与告警查看计划任务失败详情，必要时手动重试。",
	},
	{
		Kind:            KindAuditVerifyFailed,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "audit",
		TitleKey:        "alert.kind.audit_verify_failed",
		TitleEN:         "Audit log check failed",
		TitleZhHans:     "审计日志校验失败",
		WhatToDoEN:      "Investigate immediately using guildctl audit verify; do not alter database or segment files.",
		WhatToDoZhHans:  "请立即使用 guildctl audit verify 排查；切勿修改数据库或分段日志文件。",
	},
	{
		Kind:            KindBuildqInvariant,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "buildq",
		TitleKey:        "alert.kind.buildq_invariant",
		TitleEN:         "Build queue safety check",
		TitleZhHans:     "构建队列安全检查",
		WhatToDoEN:      "Inspect build queue slot state in P18 › Queue and nodes and check guildd logs.",
		WhatToDoZhHans:  "在 P18 › 队列与节点检查构建队列槽位状态并查看 guildd 日志。",
	},
	{
		Kind:            KindQueueWaitHigh,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "metrics",
		TitleKey:        "alert.kind.queue_wait_high",
		TitleEN:         "Build queue waits are long",
		TitleZhHans:     "构建队列等待时间过长",
		WhatToDoEN:      "Consider adding a build node or enabling a cloud runner in P18 › Queue and nodes.",
		WhatToDoZhHans:  "考虑在 P18 › 队列与节点添加构建节点或启用云端构建器。",
	},
	{
		Kind:            KindBudgetThreshold,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "providers",
		TitleKey:        "alert.kind.budget_threshold",
		TitleEN:         "Budget threshold reached",
		TitleZhHans:     "已达到预算阈值",
		WhatToDoEN:      "Review spend and configured caps in P19 › Budgets.",
		WhatToDoZhHans:  "在 P19 › 预算查看当前用量与已设置的上限。",
	},
	{
		Kind:            KindSecretsLocked,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "secrets",
		TitleKey:        "alert.kind.secrets_locked",
		TitleEN:         "Hub secrets keychain locked",
		TitleZhHans:     "中枢密钥钥匙串已锁定",
		WhatToDoEN:      "Unlock the guildhall login keychain on the Mac mini hub so provider and connector credentials resume.",
		WhatToDoZhHans:  "在 Mac mini 中枢解锁 guildhall 登录钥匙串以恢复服务商与连接器凭据访问。",
	},
	{
		Kind:            KindHubProfileRefused,
		DefaultSeverity: SeverityWarning,
		DefaultSource:   "profile",
		TitleKey:        "alert.kind.hub_profile_refused",
		TitleEN:         "Hub profile override refused",
		TitleZhHans:     "中枢配置覆盖被拒绝",
		WhatToDoEN:      "Review the configured hub profile in P18 › Health and alerts; forced profile exceeds host hardware.",
		WhatToDoZhHans:  "在 P18 › 健康与告警检查中枢配置；强制指定的配置超出主机硬件能力。",
	},
	{
		Kind:            KindSigningExposureSuspected,
		DefaultSeverity: SeverityCritical,
		DefaultSource:   "procwatch",
		TitleKey:        "alert.kind.signing_exposure_suspected",
		TitleEN:         "Signing exposure suspected",
		TitleZhHans:     "疑似签名凭据暴露",
		WhatToDoEN:      "Inspect the flagged process immediately and rotate affected signing credentials if compromised.",
		WhatToDoZhHans:  "立即排查告警进程；如确认泄露，请轮换受影响的签名凭据。",
	},
	{
		Kind:            KindBackupLegacyConfig,
		DefaultSeverity: SeverityInfo,
		DefaultSource:   "backup",
		TitleKey:        "alert.kind.backup_legacy_config_imported",
		TitleEN:         "Legacy backup target imported",
		TitleZhHans:     "已导入旧版备份目标配置",
		WhatToDoEN:      "Review the imported off-site backup target in P18 › Storage, archive and backups.",
		WhatToDoZhHans:  "在 P18 › 存储、归档与备份核对导入的异地备份目标配置。",
	},
	{
		Kind:            KindMemberLeft,
		DefaultSeverity: SeverityInfo,
		DefaultSource:   "identity",
		TitleKey:        "alert.kind.member_left",
		TitleEN:         "Member left Feishu organization",
		TitleZhHans:     "成员已离开飞书组织",
		WhatToDoEN:      "Open P19 › Members to deactivate the member and complete their handover checklist.",
		WhatToDoZhHans:  "打开 P19 › 成员停用该账号并完成其交接清单。",
	},
	{
		Kind:            KindTestAlert,
		DefaultSeverity: SeverityInfo,
		DefaultSource:   "alerts",
		TitleKey:        "alert.kind.test_alert",
		TitleEN:         "Test alert",
		TitleZhHans:     "测试告警",
		WhatToDoEN:      "Acknowledge this test alert to verify on-duty routing and Feishu card delivery.",
		WhatToDoZhHans:  "确认此测试告警以验证值班路由与飞书卡片投递。",
	},
}

var catalogueByKind = func() map[string]KindSpec {
	m := make(map[string]KindSpec, len(catalogueOrder))
	for _, spec := range catalogueOrder {
		m[spec.Kind] = spec
	}
	return m
}()

// LookupKind returns the compiled catalogue entry for kind.
func LookupKind(kind string) (KindSpec, bool) {
	spec, ok := catalogueByKind[strings.ToLower(strings.TrimSpace(kind))]
	return spec, ok
}

// Catalogue returns a copy of every entry in the alert catalogue.
func Catalogue() []KindSpec {
	return append([]KindSpec(nil), catalogueOrder...)
}

// Section314Kinds returns all 23 normative Dev Plan §3.14 alert kinds.
func Section314Kinds() []KindSpec {
	out := make([]KindSpec, 0, 23)
	for _, spec := range catalogueOrder {
		if spec.Section314 {
			out = append(out, spec)
		}
	}
	return out
}
