package feishu

import (
	"fmt"
	"strings"
	"time"
)

// Locale identifies a supported Guild Hall UI/card language (R22: Chinese is always zh-Hans).
type Locale string

const (
	LocaleEN     Locale = "en"
	LocaleZhHans Locale = "zh-Hans"
)

// NormalizeLocale maps raw locale tags (including legacy zh-CN / zh_CN) into en or zh-Hans (R22).
func NormalizeLocale(raw string) Locale {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	switch {
	case strings.HasPrefix(s, "en"):
		return LocaleEN
	default:
		return LocaleZhHans
	}
}

// AllLocales returns the canonical supported card locales in deterministic order.
func AllLocales() []Locale {
	return []Locale{LocaleEN, LocaleZhHans}
}

// FormatDateTime renders t in the locale's canonical format (Dev Plan §14.3):
// English: "Dec 12, 14:30"; zh-Hans: "12月12日 14:30" (24-hour clock).
func FormatDateTime(locale Locale, t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	if NormalizeLocale(string(locale)) == LocaleEN {
		return t.Format("Jan 2, 15:04")
	}
	return fmt.Sprintf("%d月%d日 %02d:%02d", int(t.Month()), t.Day(), t.Hour(), t.Minute())
}

// FormatClockTime renders HH:MM in 24-hour format.
func FormatClockTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Format("15:04")
}

// Bilingual template catalog for Feishu cards and callback toasts.
// Rule (§0.2 item 25, §16.11, R13, R37): NEVER hardcode literal exclusive-window clock times
// ("01:00" or "05:00"); always use {start}, {end}, and {countdown}.
var cardStringsEN = map[string]string{
	// Common card buttons and footers
	"common.openInGuildHall": "Open in Guild Hall",
	"common.openInFeishu":    "Open in Feishu",
	"common.footerNetwork":   "Needs the team network",
	"common.none":            "None",

	// Thread status card
	"thread.card.title":            "Thread · {title}",
	"thread.status.running":        "Running",
	"thread.status.queued":         "Queued",
	"thread.status.waitingBuild":   "Waiting for build",
	"thread.status.waitingApprove": "Waiting for approval",
	"thread.status.waitingWindow":  "Waiting for heavy-job window",
	"thread.status.interrupted":    "Interrupted",
	"thread.status.done":           "Done",
	"thread.status.failed":         "Failed",
	"thread.field.status":          "Status",
	"thread.field.actor":           "Active turn",
	"thread.field.waitReason":      "Waiting",
	"thread.field.queuePos":        "Queue position",
	"thread.field.route":           "Route",
	"thread.field.lastStep":        "Last confirmed step",
	"thread.field.summary":         "Latest summary",
	"thread.wait.exclusiveWindow":  "Hub is running heavy jobs · coding turns resume at {end} ({countdown}). You can keep chatting.",
	"thread.wait.heavyWindow":      "Waiting for the heavy-job window ({start} to {end}, {countdown}) or a build node.",
	"thread.wait.queuePosition":    "Position {pos} · starts about {eta} (estimate)",
	"thread.wait.queuePosNoEta":    "Position {pos}",

	// Run card
	"run.card.title":     "Run · {kind}",
	"run.field.id":       "Run",
	"run.field.state":    "State",
	"run.field.backend":  "Executor",
	"run.field.model":    "Model",
	"run.field.actor":    "Initiator",
	"run.field.duration": "Duration",
	"run.field.step":     "Step",
	"run.field.summary":  "Summary",

	// Approvals waiting card (red-line: executive holders in Feishu; NEVER an Approve button in Guild Hall)
	"approval.card.title":          "Red-line approval waiting · {category}",
	"approval.card.resolvedTitle":  "Red-line approval {state} · {category}",
	"approval.field.category":      "Category",
	"approval.field.approvers":     "Approvers",
	"approval.field.requester":     "Requested by",
	"approval.field.deadline":      "Deadline",
	"approval.field.summary":       "Details",
	"approval.field.state":         "Status",
	"approval.role.executive":      "Executives (Chairman / CTO in Feishu)",
	"approval.role.releaseManager": "Release managers",
	"approval.note.feishuOnly":     "Red-line actions are decided in Feishu only.",
	"approval.state.pending":       "Pending",
	"approval.state.approved":      "Approved",
	"approval.state.rejected":      "Rejected",
	"approval.state.cancelled":     "Cancelled",
	"approval.state.expired":       "Expired",

	// Release sign-off card (R6: labelled "Sign off release", NEVER "Approve")
	"signoff.card.title":      "Sign off release · {app} {version}",
	"signoff.action":          "Sign off release",
	"signoff.field.app":       "App",
	"signoff.field.version":   "Version",
	"signoff.field.build":     "Build",
	"signoff.field.kind":      "Kind",
	"signoff.field.signers":   "Sign-offs",
	"signoff.field.state":     "Status",
	"signoff.field.deadline":  "Expires",
	"signoff.state.held":      "Held · waiting for a release manager to sign off release",
	"signoff.state.signedOff": "Signed off by {name} at {time}",
	"signoff.state.declined":  "Declined by {name} at {time}",
	"signoff.state.expired":   "Sign-off expired after 24 hours",

	// Build result card
	"build.card.title":         "Build {result} · {kind}",
	"build.result.passed":      "Passed",
	"build.result.failed":      "Failed",
	"build.result.cancelled":   "Cancelled",
	"build.result.interrupted": "Interrupted",
	"build.field.job":          "Job",
	"build.field.project":      "Project",
	"build.field.duration":     "Duration",
	"build.field.tests":        "Tests",
	"build.field.route":        "Ran on",
	"build.field.signing":      "Signing",
	"build.signedWith":         "Signed with: {summary}",
	"build.windows.unsigned":   "Unsigned",
	"build.windows.testSigned": "Test-signed, internal only",
	"build.tests.counts":       "{passed} passed · {failed} failed",
	"build.route.hub":          "hub",
	"build.route.window":       "heavy-job window ({start}–{end})",

	// Brief card (P23 morning brief)
	"brief.card.title":    "Morning brief · {date}",
	"brief.field.active":  "Active work",
	"brief.field.waiting": "Needs attention",
	"brief.field.summary": "Highlights",
	"brief.active.counts": "{projects} projects · {threads} live threads",

	// Report card (18:00 daily / Friday weekly / stage archive)
	"report.card.title":    "{kind} · {scope} ({period})",
	"report.kind.daily":    "Daily report",
	"report.kind.weekly":   "Weekly report",
	"report.kind.stage":    "Stage archive summary",
	"report.field.summary": "Summary",
	"report.field.metrics": "Operations",
	"report.openDoc":       "Open Feishu Doc",

	// Interrupted card (hub restart; NEVER has a Continue button)
	"interrupted.card.title":      "Thread interrupted · {title}",
	"interrupted.card.body":       "Interrupted · hub restarted at {time} · open Guild Hall to continue.",
	"interrupted.field.confirmed": "Confirmed side effects",
	"interrupted.field.uncertain": "Uncertain side effects (check in Guild Hall)",

	// Credential expiry notice card (PROP-A2, §21.9)
	"expiry.card.title":        "Signing credential expiring · {app}",
	"expiry.card.expiredTitle": "Signing credential expired · {app}",
	"expiry.field.item":        "Item",
	"expiry.field.app":         "App",
	"expiry.field.expiresAt":   "Expiry date",
	"expiry.field.remaining":   "Remaining",
	"expiry.remaining.days":    "{days} days left",
	"expiry.remaining.expired": "Expired",
	"expiry.note.action":       "Start signing maintenance in Developer info and signing.",

	// V6-3 Invite card
	"invite.card.title":       "{admin} invited you to Guild Hall",
	"invite.card.resentTitle": "Invite resent",
	"invite.card.body":        "Sign in with your Feishu account to start.",
	"invite.field.roles":      "Roles",
	"invite.field.projects":   "Projects",
	"invite.button.open":      "Open Guild Hall",
	"invite.button.apps":      "Get the apps",
	"invite.button.privacy":   "Read what Guild Hall records",

	// V6-3 Ownership transfer card
	"transfer.card.title":    "Ownership transfer waiting for you",
	"transfer.card.body":     "{from} started transferring hub ownership to you · accept within 24 hours in Guild Hall.",
	"transfer.field.expires": "Accept before",

	// V6-1 Two-person action card
	"twoperson.card.title":    "Two-person confirmation needed · {action}",
	"twoperson.card.body":     "{initiator} requested a protected action that requires a second person on desktop.",
	"twoperson.field.action":  "Action",
	"twoperson.field.target":  "Target",
	"twoperson.field.role":    "Required confirmer",
	"twoperson.field.expires": "Expires",

	// V6-1 Solo-mode 10-minute delay notice card
	"solo.card.title":         "Solo-mode confirmation · {action}",
	"solo.card.bodyPending":   "Solo mode: no second person · {initiator} confirmed {action} on {target}. Executes at {execAt} unless cancelled.",
	"solo.card.bodyExecuted":  "Solo mode: {action} on {target} executed at {execAt}.",
	"solo.card.bodyCancelled": "Solo mode: {action} on {target} was cancelled before execution.",

	// V6-2 On-duty notice card
	"onduty.card.title":       "On-duty update",
	"onduty.kind.primary":     "primary",
	"onduty.kind.backup":      "backup",
	"onduty.body.start":       "You are on duty ({kind}) from {start} until {end}. {count} open alerts.",
	"onduty.body.end":         "Your on-duty slot ended. {count} open alerts are now with {name}.",
	"onduty.body.changed":     "Your on-duty slots changed. Next: {slots}",
	"onduty.body.gap":         "No one is on duty from {start} to {end}. Alerts go to all admins.",
	"onduty.button.openInbox": "Open alert inbox",

	// V6-3 Handover notice card
	"handover.card.title":    "Handover items assigned to you",
	"handover.card.body":     "{from} handed you {count} items to review in Guild Hall.",
	"handover.field.summary": "Items",

	// V6-7 Privacy notice updated card (NEVER has an acknowledge button)
	"privacy.card.title":     "What Guild Hall records has changed (version {version})",
	"privacy.button.read":    "Read now",
	"privacy.note.inAppOnly": "Review and acknowledge the updated notice in Guild Hall.",

	// V6-2 Alert card (`alert.card`, WP-182)
	"alert.card.title":        "[{severity}] {kind}",
	"alert.severity.info":     "Info",
	"alert.severity.warning":  "Warning",
	"alert.severity.critical": "Critical",
	"alert.field.kind":        "Alert",
	"alert.field.severity":    "Severity",
	"alert.field.subject":     "Subject",
	"alert.field.source":      "Source",
	"alert.field.firstSeen":   "First seen",
	"alert.field.lastSeen":    "Last seen",
	"alert.field.count":       "Occurrences",
	"alert.field.routedTo":    "Routed to",
	"alert.count.detail":      "×{n} in 30 min (seen {n} times)",
	"alert.routed.allAdmins":  "All admins",
	"alert.button.ack":        "Acknowledge",
	"alert.button.open":       "Open in Guild Hall",
	"alert.status.acked":      "Acknowledged by {name} at {time}",
	"alert.status.resolved":   "Resolved by {name} at {time}",
	"alert.toast.acked":       "Alert acknowledged",
	"alert.toast.notAllowed":  "You can't acknowledge this alert",
	"alert.toast.gone":        "This alert was resolved",

	// Alert kinds (§3.14)
	"alert.kind.hub_memory_pressure":    "Hub memory pressure",
	"alert.kind.disk_threshold":         "Disk threshold reached",
	"alert.kind.cleanup_failed":         "Clean-up failed",
	"alert.kind.backup_failed":          "Backup failed",
	"alert.kind.archive_push_failed":    "Archive push failed",
	"alert.kind.archive_lag":            "Archive remote is behind",
	"alert.kind.restore_drill_failed":   "Restore drill failed",
	"alert.kind.node_offline":           "Build node offline",
	"alert.kind.node_unhealthy":         "Build node unhealthy",
	"alert.kind.cloud_runner_failed":    "Cloud runner failed",
	"alert.kind.signing_expiry":         "Signing item expiring",
	"alert.kind.devinfo_verify_failed":  "Developer info check failed",
	"alert.kind.feishu_sync_failed":     "Feishu sync failed",
	"alert.kind.feishu_conn_down":       "Feishu long connection down",
	"alert.kind.provider_login_expired": "Provider login expired",
	"alert.kind.ups_on_battery":         "Hub on UPS battery",
	"alert.kind.ups_shutdown_pending":   "Hub shutting down on battery",
	"alert.kind.watchdog_restart":       "Service restarted by the watchdog",
	"alert.kind.missed_schedule":        "Scheduled job missed",
	"alert.kind.client_error_spike":     "Spike in client errors",
	"alert.kind.secrets_locked":         "Hub secrets keychain locked",
}

var cardStringsZhHans = map[string]string{
	// Common card buttons and footers
	"common.openInGuildHall": "在 Guild Hall 中打开",
	"common.openInFeishu":    "在飞书中打开",
	"common.footerNetwork":   "需要连接团队网络",
	"common.none":            "无",

	// Thread status card
	"thread.card.title":            "线程 · {title}",
	"thread.status.running":        "运行中",
	"thread.status.queued":         "排队中",
	"thread.status.waitingBuild":   "等待构建",
	"thread.status.waitingApprove": "等待审批",
	"thread.status.waitingWindow":  "等待重型任务窗口",
	"thread.status.interrupted":    "已中断",
	"thread.status.done":           "已完成",
	"thread.status.failed":         "失败",
	"thread.field.status":          "状态",
	"thread.field.actor":           "当前轮次",
	"thread.field.waitReason":      "等待原因",
	"thread.field.queuePos":        "队列位置",
	"thread.field.route":           "路由",
	"thread.field.lastStep":        "最近已确认步骤",
	"thread.field.summary":         "最新摘要",
	"thread.wait.exclusiveWindow":  "中枢正在运行重型任务 · 编码轮次将于 {end} 恢复（{countdown}）。你可以继续聊天。",
	"thread.wait.heavyWindow":      "等待重型任务窗口（{start} 至 {end}，{countdown}）或构建节点。",
	"thread.wait.queuePosition":    "第 {pos} 位 · 预计约 {eta} 开始（估计）",
	"thread.wait.queuePosNoEta":    "第 {pos} 位",

	// Run card
	"run.card.title":     "运行 · {kind}",
	"run.field.id":       "运行编号",
	"run.field.state":    "状态",
	"run.field.backend":  "执行器",
	"run.field.model":    "模型",
	"run.field.actor":    "发起人",
	"run.field.duration": "耗时",
	"run.field.step":     "当前步骤",
	"run.field.summary":  "摘要",

	// Approvals waiting card (red-line: executive holders in Feishu)
	"approval.card.title":          "等待红线审批 · {category}",
	"approval.card.resolvedTitle":  "红线审批{state} · {category}",
	"approval.field.category":      "类别",
	"approval.field.approvers":     "审批人",
	"approval.field.requester":     "发起人",
	"approval.field.deadline":      "截止时间",
	"approval.field.summary":       "说明",
	"approval.field.state":         "状态",
	"approval.role.executive":      "高管（董事长 / CTO，在飞书中审批）",
	"approval.role.releaseManager": "发布负责人",
	"approval.note.feishuOnly":     "红线操作仅在飞书审批中决定。",
	"approval.state.pending":       "待处理",
	"approval.state.approved":      "已通过",
	"approval.state.rejected":      "已拒绝",
	"approval.state.cancelled":     "已取消",
	"approval.state.expired":       "已过期",

	// Release sign-off card (R6: labelled "签核发布", NEVER "Approve")
	"signoff.card.title":      "签核发布 · {app} {version}",
	"signoff.action":          "签核发布",
	"signoff.field.app":       "应用",
	"signoff.field.version":   "版本",
	"signoff.field.build":     "构建号",
	"signoff.field.kind":      "类型",
	"signoff.field.signers":   "签核人",
	"signoff.field.state":     "状态",
	"signoff.field.deadline":  "过期时间",
	"signoff.state.held":      "已暂留 · 等待发布负责人签核发布",
	"signoff.state.signedOff": "已由 {name} 于 {time} 签核发布",
	"signoff.state.declined":  "已由 {name} 于 {time} 拒绝",
	"signoff.state.expired":   "签核请求已在 24 小时后过期",

	// Build result card
	"build.card.title":         "构建{result} · {kind}",
	"build.result.passed":      "成功",
	"build.result.failed":      "失败",
	"build.result.cancelled":   "已取消",
	"build.result.interrupted": "已中断",
	"build.field.job":          "任务",
	"build.field.project":      "项目",
	"build.field.duration":     "耗时",
	"build.field.tests":        "测试",
	"build.field.route":        "运行位置",
	"build.field.signing":      "签名",
	"build.signedWith":         "签名方式：{summary}",
	"build.windows.unsigned":   "未签名",
	"build.windows.testSigned": "测试签名，仅限内部使用",
	"build.tests.counts":       "通过 {passed} · 失败 {failed}",
	"build.route.hub":          "中枢",
	"build.route.window":       "重型任务窗口（{start}–{end}）",

	// Brief card
	"brief.card.title":    "晨间简报 · {date}",
	"brief.field.active":  "进行中工作",
	"brief.field.waiting": "待关注事项",
	"brief.field.summary": "要点",
	"brief.active.counts": "{projects} 个项目 · {threads} 个活跃线程",

	// Report card
	"report.card.title":    "{kind} · {scope}（{period}）",
	"report.kind.daily":    "日报",
	"report.kind.weekly":   "周报",
	"report.kind.stage":    "阶段归档总结",
	"report.field.summary": "摘要",
	"report.field.metrics": "运行概览",
	"report.openDoc":       "打开飞书文档",

	// Interrupted card
	"interrupted.card.title":      "线程已中断 · {title}",
	"interrupted.card.body":       "已中断 · 中枢于 {time} 重启 · 请在 Guild Hall 中继续。",
	"interrupted.field.confirmed": "已确认的外部副作用",
	"interrupted.field.uncertain": "状态不确定的外部副作用（请在 Guild Hall 中检查）",

	// Credential expiry notice card
	"expiry.card.title":        "签名材料即将过期 · {app}",
	"expiry.card.expiredTitle": "签名材料已过期 · {app}",
	"expiry.field.item":        "项目",
	"expiry.field.app":         "应用",
	"expiry.field.expiresAt":   "到期日期",
	"expiry.field.remaining":   "剩余时间",
	"expiry.remaining.days":    "剩余 {days} 天",
	"expiry.remaining.expired": "已过期",
	"expiry.note.action":       "请在「开发者信息与签名」中启动签名维护。",

	// V6-3 Invite card
	"invite.card.title":       "{admin} 邀请你加入百工坊",
	"invite.card.resentTitle": "邀请已重新发送",
	"invite.card.body":        "使用飞书账号登录即可开始。",
	"invite.field.roles":      "角色",
	"invite.field.projects":   "项目",
	"invite.button.open":      "打开百工坊",
	"invite.button.apps":      "下载应用",
	"invite.button.privacy":   "查看百工坊记录哪些内容",

	// V6-3 Ownership transfer card
	"transfer.card.title":    "所有权转移等待你确认",
	"transfer.card.body":     "{from} 已发起将中枢所有权转移给你 · 请在 24 小时内在 Guild Hall 中接受。",
	"transfer.field.expires": "截止时间",

	// V6-1 Two-person action card
	"twoperson.card.title":    "需要第二人确认 · {action}",
	"twoperson.card.body":     "{initiator} 发起了受保护操作，需要第二位确认人在桌面端确认。",
	"twoperson.field.action":  "操作",
	"twoperson.field.target":  "目标",
	"twoperson.field.role":    "所需确认角色",
	"twoperson.field.expires": "过期时间",

	// V6-1 Solo-mode delay card
	"solo.card.title":         "单人模式确认 · {action}",
	"solo.card.bodyPending":   "单人模式：无第二确认人 · {initiator} 已确认对 {target} 执行 {action}。如未取消将于 {execAt} 执行。",
	"solo.card.bodyExecuted":  "单人模式：对 {target} 的 {action} 已于 {execAt} 执行。",
	"solo.card.bodyCancelled": "单人模式：对 {target} 的 {action} 已在执行前取消。",

	// V6-2 On-duty notice card
	"onduty.card.title":       "值班安排通知",
	"onduty.kind.primary":     "主值班",
	"onduty.kind.backup":      "备份值班",
	"onduty.body.start":       "你在 {start} 至 {end} 值班（{kind}）。当前有 {count} 条未处理告警。",
	"onduty.body.end":         "你的值班时段已结束。{count} 条未处理告警已转交 {name}。",
	"onduty.body.changed":     "你的值班安排已更新。接下来：{slots}",
	"onduty.body.gap":         "{start} 至 {end} 无人值班，告警将发送给所有管理员。",
	"onduty.button.openInbox": "打开告警收件箱",

	// V6-3 Handover notice card
	"handover.card.title":    "有交接事项指派给你",
	"handover.card.body":     "{from} 向你移交了 {count} 项交接事项，请在 Guild Hall 中处理。",
	"handover.field.summary": "事项列表",

	// V6-7 Privacy notice updated card
	"privacy.card.title":     "百工坊的记录内容已更新（第 {version} 版）",
	"privacy.button.read":    "立即阅读",
	"privacy.note.inAppOnly": "请在 Guild Hall 应用内阅读并确认新版本隐私说明。",

	// V6-2 Alert card (`alert.card`, WP-182)
	"alert.card.title":        "[{severity}] {kind}",
	"alert.severity.info":     "提示",
	"alert.severity.warning":  "警告",
	"alert.severity.critical": "严重",
	"alert.field.kind":        "告警类型",
	"alert.field.severity":    "级别",
	"alert.field.subject":     "对象",
	"alert.field.source":      "来源组件",
	"alert.field.firstSeen":   "首次出现",
	"alert.field.lastSeen":    "最近出现",
	"alert.field.count":       "出现次数",
	"alert.field.routedTo":    "通知对象",
	"alert.count.detail":      "30 分钟内 ×{n}（共 {n} 次）",
	"alert.routed.allAdmins":  "所有管理员",
	"alert.button.ack":        "确认",
	"alert.button.open":       "在 Guild Hall 中打开",
	"alert.status.acked":      "{name} 于 {time} 确认",
	"alert.status.resolved":   "已由 {name} 于 {time} 解决",
	"alert.toast.acked":       "告警已确认",
	"alert.toast.notAllowed":  "你无权确认此告警",
	"alert.toast.gone":        "此告警已解决",

	// Alert kinds (§3.14)
	"alert.kind.hub_memory_pressure":    "中枢内存压力",
	"alert.kind.disk_threshold":         "磁盘达到阈值",
	"alert.kind.cleanup_failed":         "清理失败",
	"alert.kind.backup_failed":          "备份失败",
	"alert.kind.archive_push_failed":    "归档推送失败",
	"alert.kind.archive_lag":            "归档远程仓库同步滞后",
	"alert.kind.restore_drill_failed":   "恢复演练失败",
	"alert.kind.node_offline":           "构建节点离线",
	"alert.kind.node_unhealthy":         "构建节点状态异常",
	"alert.kind.cloud_runner_failed":    "云端构建器失败",
	"alert.kind.signing_expiry":         "签名材料即将过期",
	"alert.kind.devinfo_verify_failed":  "开发者信息校验失败",
	"alert.kind.feishu_sync_failed":     "飞书同步失败",
	"alert.kind.feishu_conn_down":       "飞书长连接断开",
	"alert.kind.provider_login_expired": "服务商登录已过期",
	"alert.kind.ups_on_battery":         "中枢正在使用 UPS 电池",
	"alert.kind.ups_shutdown_pending":   "中枢即将因电量不足关机",
	"alert.kind.watchdog_restart":       "看门狗重启了服务",
	"alert.kind.missed_schedule":        "定时任务已错过",
	"alert.kind.client_error_spike":     "客户端错误激增",
	"alert.kind.secrets_locked":         "中枢密钥钥匙串已锁定",
}

func msg(locale Locale, key string, args ...string) string {
	loc := NormalizeLocale(string(locale))
	table := cardStringsZhHans
	if loc == LocaleEN {
		table = cardStringsEN
	}
	tmpl, ok := table[key]
	if !ok {
		tmpl = cardStringsEN[key]
		if tmpl == "" {
			return key
		}
	}
	if len(args) == 0 {
		return tmpl
	}
	repl := make([]string, 0, len(args))
	for i := 0; i+1 < len(args); i += 2 {
		repl = append(repl, "{"+args[i]+"}", args[i+1])
	}
	return strings.NewReplacer(repl...).Replace(tmpl)
}

func localizeAlertKind(locale Locale, kind string) string {
	key := "alert.kind." + strings.ToLower(strings.TrimSpace(kind))
	loc := NormalizeLocale(string(locale))
	if loc == LocaleEN {
		if v, ok := cardStringsEN[key]; ok {
			return v
		}
	} else {
		if v, ok := cardStringsZhHans[key]; ok {
			return v
		}
	}
	if kind == "" {
		return msg(locale, "common.none")
	}
	return kind
}

// AllTemplateCatalogValues returns every template string across en and zh-Hans catalogs
// (used by tests to verify key parity and zero hardcoded exclusive-window times).
func AllTemplateCatalogValues() (en map[string]string, zhHans map[string]string) {
	en = make(map[string]string, len(cardStringsEN))
	for k, v := range cardStringsEN {
		en[k] = v
	}
	zhHans = make(map[string]string, len(cardStringsZhHans))
	for k, v := range cardStringsZhHans {
		zhHans[k] = v
	}
	return en, zhHans
}
