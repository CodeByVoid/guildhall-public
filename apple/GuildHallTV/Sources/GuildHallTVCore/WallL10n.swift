// GuildHallTVCore — Bilingual (`en` & `zh-Hans` ONLY — R22) copy for tvOS wall app (WP-310).
// Wraps generated `GuildL10n.shared` keys and provides parity TV wall strings matching `web/src/lib/wall/copy.ts`.
// Rules enforced:
//   - Chinese locale is strictly `zh-Hans` (never `zh-CN`).
//   - ZERO hardcoded exclusive-window times.
//   - ZERO raw `wall_on_hub` error codes in any user-facing string.

import Foundation
import GuildKitL10n

public enum WallCopyKey: String, CaseIterable, Sendable {
    case wallTitle
    case readOnlyBadge
    case projectsRunning
    case agentsWorking
    case threadsLive
    case peopleOnline
    case projectsPanelTitle
    case liveThreadsTitle
    case summaryPanelTitle
    case summaryActiveThreads
    case summaryWaitingThreads
    case summaryRunningJobs
    case summaryNoTextNotice
    case noActiveThreads
    case noProjects
    case buildQueueTitle
    case buildQueueIdle
    case buildLogTailTitle
    case nextUpLabel
    case moreWaitingSuffix
    case reconnectingOverlay
    case reconnectingSubtext
    case ambientTitle
    case ambientDaySummaryTitle
    case ambientTomorrowTitle
    case ambientActiveProjects
    case ambientSharedThreads
    case ambientRunningTurns
    case ambientQueuedBuilds
    case ambientNoSchedule
    case nightlyReloadScheduleLabel
    case alertTickerTitle
    case alertTickerClear
    case pairingTitle
    case pairingCodeHeading
    case pairingEnterCodePlaceholder
    case pairingSubmitButton
    case pairingRefreshCode
    case pairingHubAddress
    case pairingExpiresLabel
    case pairingRevokedTitle
    case pairingRevokedBanner
    case pairingCodeInvalid
    case pairingStep1
    case pairingStep2
    case pairingStep3
    case stageRequirements
    case stageDesign
    case stageDevelopment
    case stageTesting
    case stageRelease
    case stageRetrospective
    case statusRunning
    case statusWaiting
    case statusNeedsInput
    case statusRedLine
    case statusIdle
    case statusDone
}

public enum WallL10n {
    private static let enTable: [WallCopyKey: String] = [
        .wallTitle: "Guild Hall TV Wall",
        .readOnlyBadge: "Read-only display",
        .projectsRunning: "Projects running",
        .agentsWorking: "Agents working",
        .threadsLive: "Threads live",
        .peopleOnline: "People online",
        .projectsPanelTitle: "Projects",
        .liveThreadsTitle: "Live shared threads",
        .summaryPanelTitle: "Room summary",
        .summaryActiveThreads: "Active shared threads",
        .summaryWaitingThreads: "Waiting on a person",
        .summaryRunningJobs: "Build queue depth",
        .summaryNoTextNotice: "Summary mode · counts and stages only",
        .noActiveThreads: "No active shared threads in scope.",
        .noProjects: "No projects in scope.",
        .buildQueueTitle: "Build queue",
        .buildQueueIdle: "Build queue idle",
        .buildLogTailTitle: "Running build log",
        .nextUpLabel: "Next",
        .moreWaitingSuffix: "waiting",
        .reconnectingOverlay: "Reconnecting…",
        .reconnectingSubtext: "Showing last received wall state",
        .ambientTitle: "Evening ambient summary",
        .ambientDaySummaryTitle: "Today at a glance",
        .ambientTomorrowTitle: "Tomorrow's schedule",
        .ambientActiveProjects: "Active projects",
        .ambientSharedThreads: "Shared threads",
        .ambientRunningTurns: "Agent runs",
        .ambientQueuedBuilds: "Queued builds",
        .ambientNoSchedule: "No scheduled jobs listed for tomorrow.",
        .nightlyReloadScheduleLabel: "Nightly wall clean reload",
        .alertTickerTitle: "Activity & alerts",
        .alertTickerClear: "All systems normal",
        .pairingTitle: "Pair this Apple TV wall",
        .pairingCodeHeading: "6-character pairing code",
        .pairingEnterCodePlaceholder: "Enter 6-character code",
        .pairingSubmitButton: "Pair wall",
        .pairingRefreshCode: "Generate new code",
        .pairingHubAddress: "Hub address",
        .pairingExpiresLabel: "Code refreshes automatically every 10 minutes",
        .pairingRevokedTitle: "Wall access revoked",
        .pairingRevokedBanner: "This wall was revoked in Admin › Walls. Pair again with the new code.",
        .pairingCodeInvalid: "This code is not valid. Codes last 10 minutes; check the wall for a new one.",
        .pairingStep1: "Open Guild Hall on Mac or Windows.",
        .pairingStep2: "Go to Admin › Hub and operations › Walls › Pair a wall.",
        .pairingStep3: "Enter the 6-character code above. New walls start in Full mode for shared threads (private threads never appear).",
        .stageRequirements: "Req",
        .stageDesign: "Design",
        .stageDevelopment: "Dev",
        .stageTesting: "Test",
        .stageRelease: "Release",
        .stageRetrospective: "Retro",
        .statusRunning: "Running",
        .statusWaiting: "Waiting",
        .statusNeedsInput: "Needs input",
        .statusRedLine: "Red line",
        .statusIdle: "Idle",
        .statusDone: "Done",
    ]

    private static let zhHansTable: [WallCopyKey: String] = [
        .wallTitle: "百工坊电视墙",
        .readOnlyBadge: "只读展示",
        .projectsRunning: "运行中项目",
        .agentsWorking: "工作中智能体",
        .threadsLive: "活跃线程",
        .peopleOnline: "在线成员",
        .projectsPanelTitle: "项目进度",
        .liveThreadsTitle: "实时共享线程",
        .summaryPanelTitle: "房间摘要",
        .summaryActiveThreads: "活跃共享线程",
        .summaryWaitingThreads: "等待成员处理",
        .summaryRunningJobs: "构建队列深度",
        .summaryNoTextNotice: "摘要模式 · 仅显示计数与阶段",
        .noActiveThreads: "当前范围内暂无活跃共享线程。",
        .noProjects: "当前范围内暂无项目。",
        .buildQueueTitle: "构建队列",
        .buildQueueIdle: "构建队列空闲",
        .buildLogTailTitle: "运行中构建日志",
        .nextUpLabel: "接下来",
        .moreWaitingSuffix: "个等待中",
        .reconnectingOverlay: "正在重新连接…",
        .reconnectingSubtext: "正在展示上次收到的电视墙状态",
        .ambientTitle: "夜间氛围摘要",
        .ambientDaySummaryTitle: "今日概览",
        .ambientTomorrowTitle: "明日日程",
        .ambientActiveProjects: "活跃项目",
        .ambientSharedThreads: "共享线程",
        .ambientRunningTurns: "智能体运行",
        .ambientQueuedBuilds: "排队构建",
        .ambientNoSchedule: "明日暂无已排期任务。",
        .nightlyReloadScheduleLabel: "电视墙夜间清洁重载",
        .alertTickerTitle: "动态与告警",
        .alertTickerClear: "系统运行正常",
        .pairingTitle: "配对此 Apple TV 电视墙",
        .pairingCodeHeading: "6 位配对码",
        .pairingEnterCodePlaceholder: "输入 6 位配对码",
        .pairingSubmitButton: "配对电视墙",
        .pairingRefreshCode: "生成新配对码",
        .pairingHubAddress: "中枢地址",
        .pairingExpiresLabel: "配对码每 10 分钟自动刷新",
        .pairingRevokedTitle: "电视墙访问已撤销",
        .pairingRevokedBanner: "此电视墙已在“管理 › 电视墙”中被撤销，请使用新配对码重新配对。",
        .pairingCodeInvalid: "此配对码无效。配对码有效期为 10 分钟，请在电视墙上查看新的配对码。",
        .pairingStep1: "在 Mac 或 Windows 上打开百工坊桌面端。",
        .pairingStep2: "前往 管理 › 中枢与运维 › 电视墙 › 配对电视墙。",
        .pairingStep3: "输入上方 6 位配对码。新配对电视墙默认以完整模式显示共享线程（私有线程永不显示）。",
        .stageRequirements: "需求",
        .stageDesign: "设计",
        .stageDevelopment: "开发",
        .stageTesting: "测试",
        .stageRelease: "发布",
        .stageRetrospective: "复盘",
        .statusRunning: "运行中",
        .statusWaiting: "等待中",
        .statusNeedsInput: "需人工回复",
        .statusRedLine: "红线审批",
        .statusIdle: "空闲",
        .statusDone: "已完成",
    ]

    public static func copy(_ key: WallCopyKey, locale: GuildLocale) -> String {
        switch locale {
        case .zhHans:
            return zhHansTable[key] ?? enTable[key] ?? key.rawValue
        case .en:
            return enTable[key] ?? key.rawValue
        }
    }

    public static func appName(locale: GuildLocale) -> String {
        GuildL10n.shared.string("common.appName", locale: locale)
    }

    public static func modeLabel(_ mode: WallEffectiveMode, locale: GuildLocale) -> String {
        switch mode {
        case .full:
            return GuildL10n.shared.string("wall.mode.full", locale: locale)
        case .summary:
            return GuildL10n.shared.string("wall.mode.summary", locale: locale)
        case .ambient:
            return GuildL10n.shared.string("wall.mode.ambient", locale: locale)
        }
    }

    public static func pairingHint(locale: GuildLocale) -> String {
        GuildL10n.shared.string("wall.pairing.hint", locale: locale)
    }

    /// Friendly 8 GB hub guidance (`wall.onHub.guidance`) — NEVER contains raw `wall_on_hub`.
    public static func onHubGuidance(wallURL: String, locale: GuildLocale) -> (title: String, body: String) {
        let safeURL = wallURL.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            ? "https://guildhall.local/wall/"
            : wallURL.trimmingCharacters(in: .whitespacesAndNewlines)
        let title = GuildL10n.shared.string("wall.onHub.title", locale: locale)
        let body = GuildL10n.shared.string("wall.onHub.guidance", locale: locale, args: [safeURL])
        return (title, body)
    }
}
