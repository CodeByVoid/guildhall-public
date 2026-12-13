// GuildHallIOSCore — Bilingual localization layer (`en` & `zh-Hans`, never `zh-CN`).
// Spec: Dev Plan §9.1–§9.14, §14.3, §16.11; Master Plan R6, R13, R22, R36–R50; WP-203..WP-207, WP-307.
// Rules:
// - Resolves `GuildL10n.shared` (i18n/messages/{en,zh-Hans}.yaml) first.
// - Zero hardcoded exclusive-window clock literals anywhere (always `{start}`, `{end}`, `{countdown}` / positional args).
// - Zero generic "Approve" button labels (uses specific action labels per §0.2 item 13 & R6).
// - Zero removed v5 Q17 pending banners.

import Foundation
import GuildKitL10n

public enum IOSL10n {
    /// Resolves a key from `GuildL10n.shared` first, falling back to the bilingual iOS supplement.
    public static func string(
        _ key: String,
        locale: GuildLocale,
        args: [String] = []
    ) -> String {
        if GuildL10n.shared.contains(key: key) {
            return GuildL10n.shared.string(key, locale: locale, args: args)
        }
        if let pair = supplement[key] {
            let template = (locale == .zhHans) ? pair.zhHans : pair.en
            return formatPositional(template, args: args)
        }
        return GuildL10n.shared.string(key, locale: locale, args: args)
    }

    public static func plural(
        _ key: String,
        count: Int64,
        locale: GuildLocale,
        extraArgs: [String] = []
    ) -> String {
        GuildL10n.shared.plural(key, count: count, locale: locale, extraArgs: extraArgs)
    }

    public static func icu(
        _ key: String,
        locale: GuildLocale,
        params: [String: String]
    ) -> String {
        GuildL10n.shared.icu(key, locale: locale, params: params)
    }

    /// All supplement keys sorted deterministically for automated bilingual & lint verification.
    public static var supplementKeys: [String] {
        Array(supplement.keys).sorted()
    }

    /// Raw `(en, zhHans)` pair for a supplement key.
    public static func supplementEntry(for key: String) -> (en: String, zhHans: String)? {
        supplement[key]
    }

    private static func formatPositional(_ template: String, args: [String]) -> String {
        var result = template
        for (idx, value) in args.enumerated() {
            let token = "%\(idx + 1)$@"
            result = result.replacingOccurrences(of: token, with: value)
        }
        return result
    }

    // Complete bilingual (`en`, `zh-Hans`) iOS & iPadOS supplement.
    private static let supplement: [String: (en: String, zhHans: String)] = [
        // Adaptive shell tabs & sidebar sections (WP-203)
        "ios.tab.home": ("Home", "首页"),
        "ios.tab.projects": ("Projects", "项目"),
        "ios.tab.runs": ("Runs", "运行"),
        "ios.tab.inbox": ("Inbox", "收件箱"),
        "ios.tab.more": ("More", "更多"),
        "ios.sidebar.workspace": ("Workspace", "工作区"),
        "ios.sidebar.engineering": ("Engineering", "研发协作"),
        "ios.sidebar.insights": ("Team & Reports", "团队与汇报"),
        "ios.sidebar.admin": ("Administration", "管理"),
        "ios.shell.signOut": ("Sign out", "退出登录"),
        "ios.shell.live": ("Live", "已连接"),
        "ios.shell.connecting": ("Connecting", "连接中"),
        "ios.shell.reconnecting": ("Reconnecting", "重连中"),
        "ios.shell.offline": ("Offline", "离线"),
        "ios.shell.backgroundClosed": ("Paused in background", "后台已断开连接"),
        "ios.shell.notSentBadge": ("Not sent", "未发送"),
        "ios.shell.continueOnDesktop": ("Continue on desktop", "请在桌面端继续"),
        "ios.shell.readOnlyBadge": ("Read-only", "只读"),
        "ios.shell.emergencyBadge": ("Emergency actions", "紧急操作"),
        "ios.shell.openHubStatus": ("Open hub status", "查看中枢状态"),
        "ios.shell.retry": ("Retry", "重试"),
        "ios.shell.close": ("Close", "关闭"),
        "ios.shell.cancel": ("Cancel", "取消"),
        "ios.shell.save": ("Save", "保存"),
        "ios.shell.done": ("Done", "完成"),
        "ios.shell.language": ("Language", "语言"),
        "ios.shell.clock24h": ("24-hour clock", "24 小时制"),

        // P01 Sign in & Privacy Gate (WP-203, WP-185)
        "ios.signin.title": ("Guild Hall", "百工坊"),
        "ios.signin.subtitle": ("Team AI workspace over your Tailscale hub.", "通过 Tailscale 连接团队中枢的 AI 工作台。"),
        "ios.signin.hubURL": ("Hub URL", "中枢地址"),
        "ios.signin.feishuButton": ("Sign in with Feishu", "使用飞书登录"),
        "ios.signin.devTokenToggle": ("Local FakeHub / Dev Token", "本地 FakeHub / 开发令牌"),
        "ios.signin.devTokenButton": ("Connect with dev token", "使用开发令牌连接"),
        "ios.signin.privacy.switchToZh": ("显示中文", "显示中文"),
        "ios.signin.privacy.switchToEn": ("Show in English", "Show in English"),
        "ios.signin.privacy.contactLink": ("Questions? Contact %1$@", "有疑问？请联系 %1$@"),

        // P28 First-run setup (read-only mobile message, WP-203 / WP-197)
        "ios.setup.desktopOnlyTitle": ("Setup runs on a Mac or Windows computer.", "初始设置需在 Mac 或 Windows 电脑上进行。"),
        "ios.setup.desktopOnlyDetail": ("You can review setup progress below on this device. Complete or change steps from the macOS or Windows app.", "你可以在本设备上查看初始设置进度；完成或修改步骤请使用 macOS 或 Windows 客户端。"),
        "ios.setup.progressSummary": ("%1$@ of %2$@ steps complete", "已完成 %1$@ / %2$@ 步"),

        // P02 Home, P03 Projects, P04 Overview, P05 Thread, P06 New Thread (WP-204)
        "ios.home.activeThreads": ("Active threads", "活跃线程"),
        "ios.home.buildQueue": ("Build queue", "构建队列"),
        "ios.home.signOffs": ("Pending release sign-offs", "待签署发布"),
        "ios.home.quickActions": ("Quick actions", "快捷入口"),
        "ios.home.newThread": ("New thread", "新建线程"),
        "ios.home.memoryBanner.title": ("Hub is short of memory", "中枢内存紧张"),
        "ios.home.memoryBanner.body": ("Usually under 2 minutes · your turn starts automatically.", "通常不超过 2 分钟 · 你的轮次会自动开始。"),
        "ios.home.window.manualBy": ("Heavy jobs started now by %1$@ at %2$@", "%1$@ 于 %2$@ 手动启动了重任务"),
        "ios.home.window.bannerBefore": ("Heavy builds start at %1$@ (%2$@ left). Ask an admin to add a build node to run them sooner.", "重型构建将于 %1$@ 开始（剩余 %2$@）。请联系管理员添加构建节点以提前运行。"),
        "ios.home.window.bannerDuring": ("Coding turns resume at %1$@ (%2$@ left). You can keep chatting.", "编码轮次将于 %1$@ 恢复（剩余 %2$@）。你可以继续聊天。"),
        "ios.home.queue.etaPosition": ("Position %1$@ · starts about %2$@ (estimate)", "队列第 %1$@ 位 · 预计约 %2$@ 开始"),
        "ios.home.queue.positionOnly": ("Position %1$@", "队列第 %1$@ 位"),
        "ios.projects.search": ("Search projects or repositories…", "搜索项目或仓库…"),
        "ios.projects.empty": ("No projects available yet.", "暂无可用项目。"),
        "ios.project.openBoard": ("Open board", "打开看板"),
        "ios.project.openArchive": ("Stage archive", "阶段归档"),
        "ios.project.branchLocks": ("Active branch locks", "活跃分支锁"),
        "ios.project.budget": ("Project budget", "项目预算"),
        "ios.thread.privateBadge": ("Private · only you", "私有 · 仅自己可见"),
        "ios.thread.d2Explanation": ("Private threads are visible only to you as the creator. Nobody else — including the hub owner and super_admin — can read private-thread text, and private threads never appear on TV walls or shared dashboards.", "私有线程仅对你本人（创建者）可见。其他任何人——包括中枢所有者与超级管理员——均无法查看私有线程正文，且私有线程绝不会出现在电视墙或共享仪表盘中。"),
        "ios.thread.sharedExplanation": ("Shared threads are visible to project members and recorded in the shared timeline.", "共享线程对项目成员可见，并记录在项目协作时间线中。"),
        "ios.thread.composer.placeholder": ("Message the agent…", "给智能体发消息…"),
        "ios.thread.composer.commentPlaceholder": ("Add a team comment (not sent to agent)…", "添加团队评论（不发送给智能体）…"),
        "ios.thread.mode.queue": ("Queue", "排队"),
        "ios.thread.mode.steer": ("Steer", "纠偏"),
        "ios.thread.mode.comment": ("Comment", "评论"),
        "ios.thread.send": ("Send", "发送"),
        "ios.thread.stopTurn": ("Stop turn", "停止轮次"),
        "ios.thread.continue": ("Continue", "继续"),
        "ios.thread.restart": ("Restart", "重新开始"),
        "ios.thread.interruptedTitle": ("Turn interrupted", "轮次已中断"),
        "ios.thread.interruptedDetail": ("External side effects are never replayed automatically. Review uncertain items before choosing Continue or Restart.", "外部副作用绝不会自动重放。请在选择“继续”或“重新开始”前核查待确认项。"),
        "ios.thread.sideEffect.checkDone": ("Check and mark done", "检查并标记已完成"),
        "ios.thread.sideEffect.runAgain": ("Run again", "重新执行"),
        "ios.thread.sideEffect.discard": ("Discard", "放弃"),
        "ios.thread.queued.header": ("Queued messages (%1$@)", "排队消息（%1$@）"),
        "ios.thread.queued.mergedBadge": ("Merged into next turn (%1$@)", "将合并为下一轮（%1$@ 条）"),
        "ios.thread.queued.edit": ("Edit", "编辑"),
        "ios.thread.queued.withdraw": ("Withdraw", "撤回"),
        "ios.thread.signOffRelease": ("Sign off release", "签署发布"),
        "ios.thread.declineRelease": ("Hold release", "暂缓发布"),
        "ios.thread.inspector": ("Inspector", "详情面板"),
        "ios.newThread.titlePlaceholder": ("Thread title", "线程标题"),
        "ios.newThread.promptPlaceholder": ("Initial prompt (optional)", "首条提示词（可选）"),
        "ios.newThread.create": ("Create thread", "创建线程"),
        "ios.newThread.budgetLabel": ("Thread budget cap (optional)", "线程预算上限（可选）"),
        "ios.newThread.budgetHint": ("Leave blank for Unlimited. No budget warnings apply unless a cap is set.", "留空表示不限。未设置上限时不会触发任何预算提醒或中断。"),

        // P07 Run detail, P08 Workspace (R), P09 Inbox, P12 Runs, P16 Search, P22 Board, P29 Item, P30 Notifications (WP-205)
        "ios.builds.cancelOwnJob": ("Cancel job", "取消任务"),
        "ios.builds.retryRun": ("Retry run", "重试运行"),
        "ios.builds.windows.unsigned": ("Unsigned", "未签名"),
        "ios.builds.windows.testSigned": ("Test-signed, internal only", "测试签名，仅限内部使用"),
        "ios.builds.windows.smartscreen": ("Windows SmartScreen may show an unknown publisher warning for internal builds.", "内部测试构建可能触发 Windows SmartScreen 未知发布者提示。"),
        "ios.builds.workspace.readOnlyDetail": ("Diff inspection and terminal log streaming are read-only on mobile. Terminal takeover runs on desktop.", "移动端仅支持只读查看差异与构建日志。终端接管请在桌面端进行。"),
        "ios.inbox.empty": ("You're all caught up.", "暂无待处理事项。"),
        "ios.inbox.filter.all": ("All", "全部"),
        "ios.inbox.filter.questions": ("Questions", "待回复"),
        "ios.inbox.filter.signoffs": ("Sign-offs", "发布签署"),
        "ios.inbox.filter.interrupted": ("Interrupted", "已中断"),
        "ios.search.placeholder": ("Search threads, projects, runs, backlog…", "搜索线程、项目、运行、需求…"),
        "ios.search.empty": ("Enter a query to search across Guild Hall.", "输入关键词以全局搜索百工坊内容。"),
        "ios.board.moveCard": ("Move to column", "移动到列"),
        "ios.board.conflictTitle": ("Version conflict", "版本冲突"),
        "ios.board.conflictBody": ("This item changed on the hub (version %1$@ vs your %2$@). Choose how to resolve without losing work.", "该条目在中枢端已更新（中枢版本 %1$@，本地版本 %2$@）。请选择处理方式以避免覆盖他人修改。"),
        "ios.board.conflictKeepMine": ("Keep my changes", "保留我的修改"),
        "ios.board.conflictAcceptServer": ("Use hub version", "采用中枢版本"),
        "ios.board.addCard": ("New backlog item", "新建需求卡片"),
        "ios.notifications.markAllRead": ("Mark all read", "全部已读"),
        "ios.notifications.focusHold": ("Focus mode (hold non-urgent)", "专注模式（暂缓非紧急通知）"),

        // P14, P15, P17, P18 (E), P19 (R), P20 (R), P23, P24, P25 (WP-206)
        "ios.settings.signingCardTitle": ("Signing", "签名与发布配置"),
        "ios.settings.signingCardAction": ("Open Developer info & signing (read-only)", "查看开发者信息与签名（只读）"),
        "ios.settings.privacySection": ("Privacy and diagnostics", "隐私与诊断"),
        "ios.settings.crashToggle": ("Send crash reports", "发送崩溃报告"),
        "ios.settings.crashAllowlist": ("Collects only app version, build number, platform, OS version, device class, stack trace, error code, and time. Never message text, prompts, files, tokens, or credentials.", "仅收集应用版本、构建号、平台、系统版本、设备类别、堆栈信息、错误码与时间。绝不包含消息正文、提示词、文件内容、令牌或凭据。"),
        "ios.settings.myDiagnostics": ("My diagnostics", "我的诊断记录"),
        "ios.settings.deleteOne": ("Delete", "删除"),
        "ios.settings.deleteAll": ("Delete all", "全部删除"),
        "ios.settings.deleteAllConfirm": ("Delete all %1$@ reports? This can't be undone.", "删除全部 %1$@ 条诊断报告？此操作无法撤销。"),
        "ios.ledger.fairUseTitle": ("Fair-use & transparency notice", "合理使用与透明说明"),
        "ios.ledger.fairUseBody": ("Usage and active-time metrics help plan capacity and shared model costs. Private-thread text is never shown in ledgers or team dashboards.", "用量与活跃时间仅用于团队容量规划与共享模型成本核算。私有线程正文绝不会出现在台账或团队仪表盘中。"),
        "ios.brief.runNow": ("Run brief now", "立即生成晨报"),
        "ios.daily.confirmUpdate": ("Confirm daily update", "确认每日汇报"),

        // P18 Level-E Emergency Admin Actions (WP-195, WP-206, §9.13)
        "ios.p18.searchPlaceholder": ("Search alerts, queue, nodes, walls, diagnostics…", "搜索告警、队列、节点、电视墙、诊断…"),
        "ios.p18.readOnlyBanner": ("You can see the hub status; changes need an admin.", "你可以查看中枢状态；更改设置需要管理员权限。"),
        "ios.p18.desktopOnlyHint": ("Configuration changes run on macOS or Windows.", "配置修改请在 macOS 或 Windows 桌面端继续。"),
        "ios.p18.action.ackAlert": ("Acknowledge alert", "确认告警"),
        "ios.p18.action.assignAlert": ("Assign alert", "指派告警"),
        "ios.p18.action.pauseQueue": ("Pause queue", "暂停队列"),
        "ios.p18.action.resumeQueue": ("Resume queue", "恢复队列"),
        "ios.p18.action.runHeavy": ("Run heavy jobs now", "立即运行重任务"),
        "ios.p18.action.drainNode": ("Drain node", "排空节点"),
        "ios.p18.action.enableNode": ("Enable node", "启用节点"),
        "ios.p18.action.killOn": ("Turn kill switch on", "开启紧急开关"),
        "ios.p18.action.killOff": ("Turn kill switch off", "关闭紧急开关"),
        "ios.p18.confirm.ackAlert": ("Acknowledge '%1$@'? Escalation to the next person stops.", "确认告警“%1$@”？将停止向下一顺位升级。"),
        "ios.p18.confirm.assignAlert": ("Assign '%1$@' to %2$@? They get a Feishu message.", "将告警“%1$@”指派给 %2$@？对方将收到飞书消息。"),
        "ios.p18.confirm.pauseQueue": ("Pause the build queue? Running jobs finish; no new job starts until someone resumes it.", "暂停构建队列？正在运行的任务会完成；在有人恢复之前不会启动新任务。"),
        "ios.p18.confirm.resumeQueue": ("Resume the build queue? Waiting builds start in queue order.", "恢复构建队列？排队中的构建将按顺序开始。"),
        "ios.p18.confirm.runHeavy": ("Run heavy jobs now? Coding turns pause until the heavy jobs finish, at most 60 minutes. Chat keeps working.", "立即运行重任务？编码轮次将暂停直到重任务完成（最多 60 分钟）。聊天不受影响。"),
        "ios.p18.confirm.drainNode": ("Drain %1$@? Its running job finishes; it gets no new jobs.", "排空 %1$@？其正在运行的任务会完成；不再分配新任务。"),
        "ios.p18.confirm.enableNode": ("Enable %1$@? It takes jobs from the queue again.", "启用 %1$@？它将重新从队列接收构建任务。"),
        "ios.p18.confirm.killOn": ("Turn the kill switch on for %1$@? New agent turns and automations stop at once.", "开启 %1$@ 的紧急开关？新的智能体轮次与自动化将立即停止。"),
        "ios.p18.confirm.killOff": ("Turn the kill switch off for %1$@? Agent turns and automations may start again.", "关闭 %1$@ 的紧急开关？智能体轮次与自动化将恢复运行。"),
        "ios.p18.kill.typeWordPrompt": ("Type %1$@ to confirm", "请输入 %1$@ 以确认"),
        "ios.p18.kill.confirmWord": ("STOP", "停止"),
        "ios.p18.error.superAdminRequired": ("Releasing kill switch scope 'all' requires a super_admin.", "解除全局范围（all）的紧急开关需要超级管理员权限。"),
        "ios.p18.error.offline": ("Needs a connection to the hub. Nothing was sent.", "需要连接到中枢。未发送任何操作。"),
        "ios.p18.error.cancelled": ("Not done: you cancelled the confirmation.", "未执行：你取消了身份确认。"),
        "ios.p18.reauth.reason": ("Authenticate with Face ID, Touch ID, or device passcode to confirm this emergency hub action.", "使用面容 ID、触控 ID 或设备密码验证以确认此中枢紧急操作。"),
        "ios.p19.whoCanDoWhat": ("Who can do what", "权限总览（谁可以做什么）"),
        "ios.p19.automationPolicies": ("Automation policies (read-only)", "自动化策略（只读）"),

        // Phase 3: P10, P11 (R), P13, P26 (WP-307)
        "ios.p10.pause": ("Pause", "暂停"),
        "ios.p10.resume": ("Resume", "恢复"),
        "ios.p10.testRun": ("Test run", "试运行"),
        "ios.p11.readOnlyDetail": ("Automation editing and publishing run on desktop. You can inspect trigger, steps, and guardrails below.", "自动化的编辑与发布需在桌面端完成。你可以在下方只读查看触发器、步骤与护栏。"),
        "ios.p13.tab.agents": ("Agents", "智能体"),
        "ios.p13.tab.skills": ("Skills", "技能"),
        "ios.p13.tab.prompts": ("Prompts", "提示词"),
        "ios.p26.foreverRetention": ("Stage archives are kept forever locally and on the Git archive remote.", "阶段归档在本地与远端 Git 归档仓库中永久保留。"),
        "ios.p26.exportFeishu": ("Export to Feishu Doc", "导出到飞书文档"),

        // WP-207 Release precheck
        "ios.release.unconfirmed": ("Apple developer account is not confirmed (%1$@). Confirm it in P19 › Developer info and signing before signing.", "Apple 开发者账号尚未确认（%1$@）。请先在 P19 › 开发者信息与签名中完成确认。"),
    ]
}
