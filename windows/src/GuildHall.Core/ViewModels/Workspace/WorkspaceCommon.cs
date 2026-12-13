// Shared cross-platform workspace presentation, bilingual localization supplement,
// V6 build queue/signing/window formatters, proto converters, and injectable RPC client
// for Windows workspace pages P02–P09, P12, P16, P22, P29, P30 (WP-152..WP-155).
// Spec: Dev Plan §2.3, §4.7, §4.9–§4.11, §8.2–§8.10; Master Plan Part 20.0 (R1–R56), Part 22.

using System.Collections.Immutable;
using System.Globalization;
using System.Text.RegularExpressions;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Net;
using GuildHall.Core.State.Reducers;
using GuildHall.Core.Stores;
using ProtoBacklogItem = GuildHall.Core.Gen.V1.BacklogItem;
using ProtoBoardCard = GuildHall.Core.Gen.V1.BoardCard;
using ProtoBuildJob = GuildHall.Core.Gen.V1.BuildJob;
using ProtoCatchUpCard = GuildHall.Core.Gen.V1.CatchUpCard;
using ProtoDecision = GuildHall.Core.Gen.V1.Decision;
using ProtoHandover = GuildHall.Core.Gen.V1.Handover;
using ProtoLock = GuildHall.Core.Gen.V1.Lock;
using ProtoMessage = GuildHall.Core.Gen.V1.Message;
using ProtoNotification = GuildHall.Core.Gen.V1.Notification;
using ProtoNotificationPreference = GuildHall.Core.Gen.V1.NotificationPreference;
using ProtoProject = GuildHall.Core.Gen.V1.Project;
using ProtoProjectMember = GuildHall.Core.Gen.V1.ProjectMember;
using ProtoRun = GuildHall.Core.Gen.V1.Run;
using ProtoRunStep = GuildHall.Core.Gen.V1.RunStep;
using ProtoSearchHit = GuildHall.Core.Gen.V1.SearchHit;
using ProtoSideEffect = GuildHall.Core.Gen.V1.SideEffect;
using ProtoSignOffRequest = GuildHall.Core.Gen.V1.SignOffRequest;
using ProtoThread = GuildHall.Core.Gen.V1.Thread;
using ProtoTwoPersonRequest = GuildHall.Core.Gen.V1.TwoPersonRequest;

namespace GuildHall.Core.ViewModels.Workspace;

/// <summary>
/// Bilingual localization helper for Windows workspace pages (WP-152..155).
/// Delegates first to WP-012 generated <see cref="GuildL10n"/>, then checks paired
/// <c>en</c> / <c>zh-Hans</c> workspace strings. Never uses <c>zh-CN</c> (R22),
/// never hardcodes window clock literals (R13/R37), and never labels any button "Approve" (R6).
/// </summary>
public static class WorkspaceL10n
{
    private static readonly IReadOnlyDictionary<string, (string En, string ZhHans)> Strings =
        new Dictionary<string, (string, string)>(StringComparer.Ordinal)
        {
            // Home (P02)
            ["win.home.subtitle"] = ("Your live workspace overview, build queue, and active threads.", "你的实时工作区概览、构建队列和活跃线程。"),
            ["win.home.threads.all"] = ("All", "全部"),
            ["win.home.threads.shared"] = ("Shared", "共享"),
            ["win.home.threads.private"] = ("My private", "我的私密"),
            ["win.home.myJobs.empty"] = ("No active build jobs right now.", "当前没有运行或排队中的构建任务。"),
            ["win.home.myJobs.positionBadge"] = ("#{n}", "第 {n} 位"),
            ["win.home.myJobs.state.queued"] = ("Queued", "排队中"),
            ["win.home.myJobs.state.held"] = ("Held · sign-off", "挂起 · 待签核"),
            ["win.home.myJobs.state.preparing"] = ("Preparing", "准备中"),
            ["win.home.myJobs.state.running"] = ("Running", "运行中"),
            ["win.home.myJobs.state.succeeded"] = ("Succeeded", "已成功"),
            ["win.home.myJobs.state.failed"] = ("Failed", "已失败"),
            ["win.home.myJobs.state.cancelled"] = ("Cancelled", "已取消"),
            ["win.home.myJobs.state.timedOut"] = ("Timed out", "已超时"),
            ["win.home.myJobs.state.interrupted"] = ("Interrupted", "已中断"),
            ["win.home.myJobs.state.replaced"] = ("Replaced", "已替换"),
            ["win.home.window.scheduleRange"] = ("Heavy-job window: {start}–{end}", "重任务窗口：{start}–{end}"),
            ["win.home.window.countdownBadge"] = ("{countdown}", "{countdown}"),
            ["win.home.quick.newThread"] = ("New thread", "新建线程"),
            ["win.home.quick.projects"] = ("Browse projects", "浏览项目"),
            ["win.home.quick.buildWorkspace"] = ("Build workspace", "构建工作台"),
            ["win.home.quick.inbox"] = ("Open inbox", "打开收件箱"),
            ["win.home.recentNotifications"] = ("Recent activity", "最近动态"),

            // Projects (P03) & Project overview (P04)
            ["win.projects.searchPlaceholder"] = ("Filter projects by name, stage, or ID…", "按名称、阶段或 ID 筛选项目…"),
            ["win.projects.includeArchived"] = ("Show archived", "显示已归档"),
            ["win.projects.create.title"] = ("Create project", "新建项目"),
            ["win.projects.create.name"] = ("Project name", "项目名称"),
            ["win.projects.create.backend"] = ("Default executor", "默认执行器"),
            ["win.projects.create.repoUrl"] = ("Repository URL (optional)", "代码仓库地址（可选）"),
            ["win.projects.create.nameRequired"] = ("Enter a project name.", "请输入项目名称。"),
            ["win.projects.openOverview"] = ("Overview", "概览"),
            ["win.projects.openBoard"] = ("Board", "看板"),
            ["win.projects.startThread"] = ("New thread", "新建线程"),
            ["win.projectOverview.kpi.threads"] = ("Open threads", "进行中线程"),
            ["win.projectOverview.kpi.turns"] = ("Running turns", "运行中轮次"),
            ["win.projectOverview.kpi.jobs"] = ("Queued builds", "排队构建"),
            ["win.projectOverview.kpi.backlog"] = ("Open backlog", "待办事项"),
            ["win.projectOverview.kpi.missingDocs"] = ("Missing stage docs", "缺失阶段文档"),
            ["win.projectOverview.budgetLabel"] = ("Period spend & budget", "本周期开销与预算"),
            ["win.projectOverview.spendFormat"] = ("Spent {spend} · Budget: {cap}", "已用 {spend} · 预算：{cap}"),
            ["win.projectOverview.members"] = ("Project members", "项目成员"),
            ["win.projectOverview.recentThreads"] = ("Recent threads", "最近线程"),
            ["win.projectOverview.builds"] = ("Project build queue", "项目构建队列"),

            // New Thread (P06)
            ["win.newThread.subtitle"] = ("Start a shared project thread or a private scratch thread.", "发起共享项目线程或仅自己可见的私密线程。"),
            ["win.newThread.titlePlaceholder"] = ("What are we working on?", "要讨论或实现什么任务？"),
            ["win.newThread.promptLabel"] = ("Initial prompt (optional)", "初始提示词（可选）"),
            ["win.newThread.promptPlaceholder"] = ("Describe the goal, constraints, or starting context…", "描述目标、约束或初始上下文…"),
            ["win.newThread.projectNone"] = ("No project (private scratch thread)", "无项目（私密草稿线程）"),
            ["win.newThread.agent.projectDefault"] = ("Project default ({backend})", "项目默认（{backend}）"),
            ["win.newThread.agent.hermes"] = ("Hermes (control plane & chat)", "Hermes（控制面与对话）"),
            ["win.newThread.agent.claudeCode"] = ("Claude Code (coding executor)", "Claude Code（编码执行器）"),
            ["win.newThread.agent.codex"] = ("Codex (coding executor)", "Codex（编码执行器）"),
            ["win.newThread.agent.acp"] = ("ACP (Antigravity executor)", "ACP（Antigravity 执行器）"),
            ["win.newThread.sharedHint"] = ("Visible to all members of the selected project.", "所选项目的全部成员均可查看和协作。"),
            ["win.newThread.privateNotice.title"] = ("Private thread isolation (D2)", "私密线程隔离说明（D2）"),
            ["win.newThread.privateNotice.body"] = (
                "Only you can read or reply to this thread. Not even the hub owner or super admins can view private thread text. Private threads never appear on a TV wall or in team ledgers.",
                "仅你本人可查看或回复此线程。即使是中枢所有者或超级管理员也无法查看私密线程内容。私密线程绝不会显示在电视墙或团队台账中。"),
            ["win.newThread.budgetLabel"] = ("Thread budget cap (optional · blank = Unlimited)", "线程预算上限（可选 · 留空为不限）"),
            ["win.newThread.budgetPlaceholder"] = ("Unlimited", "不限"),
            ["win.newThread.validation.titleRequired"] = ("Enter a title for the new thread.", "请填写新线程标题。"),
            ["win.newThread.validation.projectRequired"] = ("Shared threads must belong to a project.", "共享线程必须归属于一个项目。"),
            ["win.newThread.validation.budgetInvalid"] = ("Enter a positive USD amount or leave blank for Unlimited.", "请输入大于 0 的美元金额，或留空表示不限。"),

            // Thread (P05)
            ["win.thread.privateBadge"] = ("Private · only you", "私密 · 仅你可见"),
            ["win.thread.sharedBadge"] = ("Shared", "共享"),
            ["win.thread.queue.heading"] = ("Queued messages ({count})", "排队消息（{count}）"),
            ["win.thread.queue.edit"] = ("Edit", "编辑"),
            ["win.thread.queue.withdraw"] = ("Withdraw", "撤回"),
            ["win.thread.queue.saveEdit"] = ("Save edit", "保存修改"),
            ["win.thread.queue.mergeActive"] = ("Merge same-sender queue: On · consecutive prompts from the same sender combine into one turn", "同发送者排队合并：已开启 · 同一成员连续排队的提示词将合并为一轮执行"),
            ["win.thread.queue.mergeOff"] = ("Merge same-sender queue: Off · one queued message per turn", "同发送者排队合并：已关闭 · 每条排队消息独立成轮"),
            ["win.thread.queue.mergedBadge"] = ("Merged {count} prompts from same sender", "已合并同一发送者的 {count} 条提示词"),
            ["win.thread.composer.queueMode"] = ("Queue (next turn)", "排队（下一轮）"),
            ["win.thread.composer.steerMode"] = ("Steer (current turn)", "引导（当前轮）"),
            ["win.thread.composer.shortcutHint"] = ("Ctrl+Enter to send", "按 Ctrl+Enter 发送"),
            ["win.thread.composer.draftSaved"] = ("Draft saved locally", "草稿已保存在本地"),
            ["win.thread.composer.offlineQueue"] = ("Offline · messages queue in FIFO outbox and send once on reconnect", "离线 · 消息将按顺序进入本地发件箱并在重连后仅发送一次"),
            ["win.thread.outbox.pending"] = ("Pending offline outbox ({count})", "待发送离线发件箱（{count}）"),
            ["win.thread.interrupted.title"] = ("Turn interrupted · waiting for your decision", "轮次已中断 · 等待你决定如何处理"),
            ["win.thread.interrupted.body"] = ("External side effects are never replayed automatically. Review uncertain actions below before continuing.", "外部副作用绝不会自动重放。继续前请先确认以下未决操作。"),
            ["win.thread.interrupted.continue"] = ("Continue", "继续"),
            ["win.thread.interrupted.restart"] = ("Restart", "重新开始"),
            ["win.thread.interrupted.notePlaceholder"] = ("Optional note for continuation…", "继续执行的可选说明…"),
            ["win.thread.sideEffect.checkedDone"] = ("Confirmed done", "确认已完成"),
            ["win.thread.sideEffect.runAgain"] = ("Run again", "重新执行"),
            ["win.thread.sideEffect.discard"] = ("Discard", "放弃"),
            ["win.thread.memoryBanner.title"] = ("Hub is short of memory (8 GB baseline)", "中枢内存紧张（8 GB 基准）"),
            ["win.thread.memoryBanner.body"] = ("Waiting for memory to clear · usually under 2 minutes. Your turn starts automatically.", "正在等待内存释放 · 通常不超过 2 分钟，你的轮次将自动开始。"),
            ["win.thread.nodeRequired.banner"] = ("This heavy job needs a build node or a cloud runner on this hub.", "此重任务在当前中枢上需要构建节点或云端运行器。"),
            ["win.thread.nodeRequired.askAdmin"] = ("Ask an admin", "联系管理员"),
            ["win.thread.catchUp.title"] = ("Catch-up summary", "快速跟进摘要"),
            ["win.thread.catchUp.edit"] = ("Edit catch-up", "编辑摘要"),
            ["win.thread.inspector.liveRun"] = ("Live run", "实时运行"),
            ["win.thread.inspector.branchLock"] = ("Branch & lock", "分支与锁"),
            ["win.thread.inspector.files"] = ("Files", "文件变更"),
            ["win.thread.inspector.builds"] = ("Tests & builds", "测试与构建"),
            ["win.thread.inspector.workOrder"] = ("Work order", "工单"),
            ["win.thread.inspector.feishuSync"] = ("Feishu sync", "飞书同步"),
            ["win.thread.log.title"] = ("Live execution log ({lines} lines)", "实时执行日志（{lines} 行）"),
            ["win.thread.artifacts.title"] = ("Artifacts", "构建产物"),
            ["win.thread.action.branch"] = ("Branch thread", "分支新线程"),
            ["win.thread.action.markDone"] = ("Mark done", "标记完成"),
            ["win.thread.action.pinDecision"] = ("Pin decision", "固定决策"),
            ["win.thread.action.comment"] = ("Add comment", "添加评论"),
            ["win.thread.action.moveToProject"] = ("Share to project", "移入项目并共享"),
            ["win.thread.openInFeishu"] = ("Open in Feishu", "在飞书中打开"),

            // Builds & Runs (P07, P08, P12)
            ["win.builds.signedWith"] = ("Signed with: {summary}", "签名信息：{summary}"),
            ["win.builds.windows.smartscreen"] = ("Windows SmartScreen warns on unsigned or internal test-signed MSIX packages. See the download page for the sideload step.", "Windows SmartScreen 会对未签名或内部测试签名的 MSIX 安装包发出提示，详见下载页安装步骤。"),
            ["win.builds.route.waitingWindow"] = ("waiting for heavy-job window ({start})", "等待重任务窗口（{start}）"),
            ["win.builds.route.waitingWindowNoTime"] = ("waiting for heavy-job window", "等待重任务窗口"),
            ["win.builds.runDetail.kind.turn"] = ("Agent turn", "智能体轮次"),
            ["win.builds.runDetail.kind.automation"] = ("Automation run", "自动化运行"),
            ["win.builds.runDetail.kind.report"] = ("Report run", "报表运行"),
            ["win.builds.runDetail.exitCode"] = ("Exit {code}", "退出码 {code}"),
            ["win.builds.runDetail.tokensFormat"] = ("{in} in · {out} out", "输入 {in} · 输出 {out}"),
            ["win.builds.runDetail.testSummary"] = ("{passed} passed · {failed} failed · {skipped} skipped", "{passed} 通过 · {failed} 失败 · {skipped} 跳过"),
            ["win.builds.runDetail.retryJob"] = ("Retry build", "重试构建"),
            ["win.builds.runDetail.cancelJob"] = ("Cancel build", "取消构建"),
            ["win.builds.runDetail.downloadArtifact"] = ("Download artifact", "下载产物"),
            ["win.builds.runDetail.openWorkspace"] = ("Open build workspace", "打开构建工作台"),
            ["win.builds.feishuSignoff.status"] = ("Feishu release check: {state} (decided in Feishu)", "飞书发布审批：{state}（在飞书中决定）"),
            ["win.builds.workspace.mode.split"] = ("Split", "分栏"),
            ["win.builds.workspace.mode.diff"] = ("Diff only", "仅差异"),
            ["win.builds.workspace.mode.terminal"] = ("Terminal only", "仅终端"),
            ["win.builds.workspace.priority.p0"] = ("P0", "P0 最高"),
            ["win.builds.workspace.priority.maintenance"] = ("Maintenance", "维护"),
            ["win.builds.workspace.priority.normal"] = ("Normal", "普通"),
            ["win.builds.workspace.priority.background"] = ("Background", "后台"),
            ["win.builds.workspace.pauseQueue"] = ("Pause queue", "暂停队列"),
            ["win.builds.workspace.resumeQueue"] = ("Resume queue", "恢复队列"),
            ["win.builds.workspace.takeover.release"] = ("Release terminal", "释放终端接管"),
            ["win.builds.workspace.takeover.commandPlaceholder"] = ("Run an audited developer command under the branch lock…", "在分支锁保护下执行带审计的开发者命令…"),
            ["win.builds.workspace.takeover.run"] = ("Run command", "执行命令"),
            ["win.builds.workspace.takeover.requiresDeveloper"] = ("Terminal takeover requires the Developer role or higher.", "终端接管需要开发者或更高角色。"),
            ["win.builds.workspace.takeover.lockHeldError"] = ("Cannot take over {resource}: branch lock is currently held by {holder}.", "无法接管 {resource}：分支锁当前正由 {holder} 持有。"),
            ["win.builds.workspace.takeover.noActiveLockError"] = ("Acquire the branch lock first before running commands.", "请先获取分支锁再执行命令。"),
            ["win.builds.workspace.takeover.activeBadge"] = ("Lock held · fence #{fence} · {actor}", "已持有锁 · 栅栏 #{fence} · {actor}"),
            ["win.builds.workspace.takeover.auditHeading"] = ("Audited takeover commands ({count})", "已审计接管命令（{count}）"),
            ["win.builds.workspace.queueSynced"] = ("Live queue ({count} active)", "实时队列（{count} 个活跃）"),
            ["win.builds.history.searchPlaceholder"] = ("Filter runs and builds by title, project, route, or commit…", "按标题、项目、路由或提交筛选记录…"),
            ["win.builds.history.route.hub"] = ("Hub", "中枢"),
            ["win.builds.history.route.node"] = ("Build node", "构建节点"),
            ["win.builds.history.route.cloud"] = ("Cloud runner", "云端运行器"),
            ["win.builds.history.route.window"] = ("Heavy window", "重任务窗口"),
            ["win.builds.history.cancelOwn"] = ("Cancel", "取消"),
            ["win.builds.history.pageInfo"] = ("Page {page} of {total} ({count} items)", "第 {page} / {total} 页（共 {count} 条）"),

            // Inbox (P09)
            ["win.inbox.tab.all"] = ("All", "全部"),
            ["win.inbox.tab.approvals"] = ("Sign-offs & checks", "签核与确认"),
            ["win.inbox.tab.mentions"] = ("Mentions & replies", "提及与回复"),
            ["win.inbox.tab.handovers"] = ("Handovers & transfers", "交接与转让"),
            ["win.inbox.tab.unread"] = ("Unread", "未读"),
            ["win.inbox.feishu.state.requested"] = ("Pending in Feishu", "飞书审批中"),
            ["win.inbox.feishu.state.approved"] = ("Decided in Feishu: Passed", "飞书已通过"),
            ["win.inbox.feishu.state.rejected"] = ("Decided in Feishu: Rejected", "飞书已驳回"),
            ["win.inbox.feishu.state.expired"] = ("Expired", "已过期"),
            ["win.inbox.ownership.title"] = ("Hub ownership transfer", "中枢所有权转让"),
            ["win.inbox.ownership.accept"] = ("Accept ownership", "接受所有权"),
            ["win.inbox.ownership.countdown"] = ("Expires {countdown}", "剩余 {countdown}"),
            ["win.inbox.ownership.expired"] = ("Transfer expired", "转让已过期"),
            ["win.inbox.twoPerson.confirm"] = ("Confirm second check", "二次确认"),
            ["win.inbox.twoPerson.cancel"] = ("Cancel request", "取消请求"),
            ["win.inbox.twoPerson.selfBlocked"] = ("You initiated this action · a second person must confirm (R30).", "该操作由你发起 · 必须由第二位负责人确认（R30）。"),
            ["win.inbox.handover.heading"] = ("Handover checklist · {open} open item(s)", "交接清单 · {open} 项待处理"),

            // Search (P16)
            ["win.search.kind.all"] = ("All", "全部"),
            ["win.search.kind.threads"] = ("Threads", "线程"),
            ["win.search.kind.messages"] = ("Messages", "消息"),
            ["win.search.kind.projects"] = ("Projects", "项目"),
            ["win.search.kind.backlog"] = ("Backlog", "需求"),
            ["win.search.kind.commands"] = ("Commands", "命令"),
            ["win.search.visibility.all"] = ("All visibility", "全部可见性"),
            ["win.search.visibility.shared"] = ("Shared only", "仅共享"),
            ["win.search.visibility.myPrivate"] = ("My private only", "仅我的私密"),

            // Board (P22) & Backlog Item (P29)
            ["win.board.filter.all"] = ("All cards", "全部卡片"),
            ["win.board.filter.feishuChanged"] = ("Changed in Feishu", "飞书侧已变更"),
            ["win.board.filter.conflicts"] = ("Conflicts", "存在冲突"),
            ["win.board.newCardPlaceholder"] = ("New card title…", "新建卡片标题…"),
            ["win.board.addCard"] = ("Add card", "添加卡片"),
            ["win.board.moveLeft"] = ("Move left", "左移一列"),
            ["win.board.moveRight"] = ("Move right", "右移一列"),
            ["win.board.sync.synced"] = ("Synced", "已同步"),
            ["win.board.sync.pending"] = ("Syncing…", "同步中…"),
            ["win.board.sync.localOnly"] = ("Local only", "仅本地"),
            ["win.board.sync.feishuChanged"] = ("Changed in Feishu, review", "飞书侧已变更，请复核"),
            ["win.board.sync.conflict"] = ("Sync conflict · resolve", "同步冲突 · 请处理"),
            ["win.board.conflict.bannerTitle"] = ("Version or Feishu sync conflict detected", "检测到版本冲突或飞书同步冲突"),
            ["win.board.conflict.localHeading"] = ("Your version (local)", "你的版本（本地）"),
            ["win.board.conflict.remoteHeading"] = ("Server / Feishu version", "服务端 / 飞书版本"),
            ["win.board.conflict.keepMine"] = ("Keep mine", "保留我的修改"),
            ["win.board.conflict.useRemote"] = ("Use remote", "采用远端版本"),
            ["win.board.conflict.applyCustom"] = ("Apply custom value", "应用自定义值"),
            ["win.board.feishuReview.markReviewed"] = ("Mark reviewed", "标记已复核"),
            ["win.backlog.field.title"] = ("Title", "标题"),
            ["win.backlog.field.column"] = ("Column", "所在列"),
            ["win.backlog.field.priority"] = ("Priority", "优先级"),
            ["win.backlog.field.assignee"] = ("Assignee", "负责人"),
            ["win.backlog.field.description"] = ("Description", "描述"),
            ["win.backlog.field.customHeading"] = ("Structured Base fields", "结构化多维表格字段"),
            ["win.backlog.field.addCustom"] = ("Add field", "添加字段"),
            ["win.backlog.linkedThreads"] = ("Linked threads & PRs", "关联线程与 PR"),
            ["win.backlog.history"] = ("Edit & sync history", "编辑与同步历史"),
            ["win.backlog.savedVersion"] = ("Saved version v{version}", "已保存版本 v{version}"),

            // Notifications (P30)
            ["win.notifications.focus.title"] = ("Focus hold", "专注免打扰"),
            ["win.notifications.focus.subtitle"] = ("Hold non-critical desktop notifications until your focus window ends. P0 / critical alerts always bypass Focus hold.", "在专注时段内暂缓非紧急桌面通知。P0 / 紧急告警始终绕过免打扰并立即提醒。"),
            ["win.notifications.focus.preset.30m"] = ("30 min", "30 分钟"),
            ["win.notifications.focus.preset.1h"] = ("1 hour", "1 小时"),
            ["win.notifications.focus.preset.2h"] = ("2 hours", "2 小时"),
            ["win.notifications.focus.preset.tomorrow"] = ("Until tomorrow", "直到明天"),
            ["win.notifications.focus.preset.clear"] = ("Clear focus", "结束专注"),
            ["win.notifications.focus.activeBadge"] = ("Focus active until {time} ({countdown})", "专注免打扰至 {time}（{countdown}）"),
            ["win.notifications.focus.inactiveBadge"] = ("Focus hold off", "专注免打扰已关闭"),
            ["win.notifications.prefs.title"] = ("Delivery preferences", "通知通道偏好"),
            ["win.notifications.prefs.push"] = ("Windows toast", "Windows 通知"),
            ["win.notifications.prefs.feishu"] = ("Feishu", "飞书"),
            ["win.notifications.prefs.inApp"] = ("In-app", "应用内"),
            ["win.notifications.prefs.saved"] = ("Preferences saved", "偏好设置已保存"),
            ["win.notifications.filter.all"] = ("All", "全部"),
            ["win.notifications.filter.unread"] = ("Unread", "未读"),
            ["win.notifications.filter.held"] = ("Held by focus", "专注暂缓"),
            ["win.notifications.filter.critical"] = ("Critical / P0", "紧急 / P0"),
        };

    public static IReadOnlyDictionary<string, (string En, string ZhHans)> Catalog => Strings;

    public static string Format(GuildLocale locale, string key, params (string Name, object? Value)[] args)
    {
        if (string.IsNullOrEmpty(key))
        {
            return string.Empty;
        }

        if (L10n.L10n.ResourceNames.ContainsKey(key))
        {
            return GuildL10n.Shared.Format(locale, key, args);
        }

        if (Strings.TryGetValue(key, out var pair))
        {
            var template = locale == GuildLocale.ZhHans ? pair.ZhHans : pair.En;
            if (args.Length == 0)
            {
                return template;
            }

            var map = new Dictionary<string, object?>(args.Length, StringComparer.Ordinal);
            foreach (var (name, value) in args)
            {
                map[name] = value;
            }

            return GuildL10n.Interpolate(template, map);
        }

        return GuildL10n.Shared.Format(locale, key, args);
    }
}

/// <summary>Effective role capability projection for a signed-in member (R29).</summary>
public sealed record WorkspaceRoleSet(
    bool IsOwner,
    bool IsSuperAdmin,
    bool IsAdmin,
    bool IsReleaseManager,
    bool IsLeadOrHigher,
    bool IsDeveloperOrHigher,
    bool IsBuilderOrHigher)
{
    public static WorkspaceRoleSet FromMember(MemberRecord? member, bool isAdminFallback = false)
    {
        if (member is null)
        {
            return new WorkspaceRoleSet(
                IsOwner: false,
                IsSuperAdmin: false,
                IsAdmin: isAdminFallback,
                IsReleaseManager: false,
                IsLeadOrHigher: isAdminFallback,
                IsDeveloperOrHigher: isAdminFallback,
                IsBuilderOrHigher: isAdminFallback);
        }

        var roleNames = new HashSet<string>(
            member.Roles.Select(static r => r.Role.ToUpperInvariant()),
            StringComparer.Ordinal);

        var owner = member.IsOwner;
        var superAdmin = owner || roleNames.Contains("ROLE_SUPER_ADMIN") || roleNames.Contains("SUPER_ADMIN");
        var admin = isAdminFallback || superAdmin || roleNames.Contains("ROLE_ADMIN") || roleNames.Contains("ADMIN");
        var releaseMgr = owner || roleNames.Contains("ROLE_RELEASE_MANAGER") || roleNames.Contains("RELEASE_MANAGER");
        var lead = admin || roleNames.Contains("ROLE_LEAD") || roleNames.Contains("LEAD") ||
            roleNames.Contains("ROLE_DEPT_LEAD") || roleNames.Contains("DEPT_LEAD");
        var dev = lead || roleNames.Contains("ROLE_DEVELOPER") || roleNames.Contains("DEVELOPER");
        var builder = dev || roleNames.Contains("ROLE_BUILDER") || roleNames.Contains("BUILDER");

        return new WorkspaceRoleSet(owner, superAdmin, admin, releaseMgr, lead, dev, builder);
    }
}

/// <summary>Dynamic V6 exclusive-window banner projection (never hardcodes 01:00/05:00).</summary>
public sealed record WorkspaceWindowBannerModel(
    bool IsActive,
    bool IsManual,
    string StartTime,
    string EndTime,
    string CountdownText,
    string HeadlineText,
    string? ScheduleRangeText,
    string? CountdownBadgeText,
    string? StartedByAttribution,
    StatusChipTone Tone);

/// <summary>V6 signing provenance + Windows provider badge model (Master Plan Part 22.16, R45, WP-193).</summary>
public sealed record BuildSigningDisplayModel(
    string? SignedWithLine,
    string? WindowsProviderLabel,
    StatusChipTone? WindowsBadgeTone,
    string? SmartScreenNote,
    string? DevinfoShortSha)
{
    public bool HasContent => !string.IsNullOrEmpty(SignedWithLine) || !string.IsNullOrEmpty(WindowsProviderLabel);
}

/// <summary>Filter categories for build job routing (P12 Runs history).</summary>
public enum BuildRouteFilter
{
    Hub,
    Node,
    Cloud,
    Window,
}

/// <summary>Parsed pass/fail/skip test counts for P07 Run detail.</summary>
public sealed record RunTestSummary(int Passed, int Failed, int Skipped)
{
    public int Total => Passed + Failed + Skipped;
    public bool HasFailures => Failed > 0;
}

/// <summary>
/// Pure presentation helpers for build jobs, queue ETA (R48), routes (<c>hub</c>/<c>node:</c>/<c>cloud:</c>/window),
/// Windows signing provider badges (R45), and dynamic exclusive-window banners (R13, R37, R48).
/// </summary>
public static partial class BuildJobPresentation
{
    [GeneratedRegex(@"(\d+)\s+passed", RegexOptions.IgnoreCase)]
    private static partial Regex PassedRegex();

    [GeneratedRegex(@"(\d+)\s+failed", RegexOptions.IgnoreCase)]
    private static partial Regex FailedRegex();

    [GeneratedRegex(@"(\d+)\s+skipped", RegexOptions.IgnoreCase)]
    private static partial Regex SkippedRegex();

    public static bool IsActiveState(string? state)
        => state == ProtoEnumName.Get(JobState.Queued)
            || state == ProtoEnumName.Get(JobState.Held)
            || state == ProtoEnumName.Get(JobState.Preparing)
            || state == ProtoEnumName.Get(JobState.Running);

    public static bool IsQueuedOrHeldState(string? state)
        => state == ProtoEnumName.Get(JobState.Queued)
            || state == ProtoEnumName.Get(JobState.Held)
            || state == ProtoEnumName.Get(JobState.Preparing);

    public static bool IsRunningOrPreparing(string? state)
        => state == ProtoEnumName.Get(JobState.Running)
            || state == ProtoEnumName.Get(JobState.Preparing);

    public static bool IsWindowWaiting(BuildJobRecord job)
        => job.Route?.Kind == ProtoEnumName.Get(RouteKind.Window)
            || string.Equals(job.WaitingReason, "heavy_window", StringComparison.OrdinalIgnoreCase);

    public static bool IsHeavyJob(BuildJobRecord job)
        => job.ResourceClass == ProtoEnumName.Get(ResourceClass.Heavy) || IsWindowWaiting(job);

    public static (string Label, StatusChipTone Tone, string IconKey) GetStateMetadata(string? state, GuildLocale locale)
    {
        if (state == ProtoEnumName.Get(JobState.Queued))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.queued"), StatusChipTone.Info, "GhIconClockEtaPath");
        if (state == ProtoEnumName.Get(JobState.Held))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.held"), StatusChipTone.Warning, "GhIconSigningPath");
        if (state == ProtoEnumName.Get(JobState.Preparing))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.preparing"), StatusChipTone.Info, "GhIconBuildQueuePath");
        if (state == ProtoEnumName.Get(JobState.Running))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.running"), StatusChipTone.Brand, "GhIconRunsPath");
        if (state == ProtoEnumName.Get(JobState.Succeeded))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.succeeded"), StatusChipTone.Success, "GhIconCheckCirclePath");
        if (state == ProtoEnumName.Get(JobState.Failed))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.failed"), StatusChipTone.Critical, "GhIconAlertCriticalPath");
        if (state == ProtoEnumName.Get(JobState.Cancelled))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.cancelled"), StatusChipTone.Neutral, "GhIconKillSwitchPath");
        if (state == ProtoEnumName.Get(JobState.TimedOut))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.timedOut"), StatusChipTone.Critical, "GhIconClockEtaPath");
        if (state == ProtoEnumName.Get(JobState.Interrupted))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.interrupted"), StatusChipTone.Warning, "GhIconAlertWarningPath");
        if (state == ProtoEnumName.Get(JobState.Replaced))
            return (WorkspaceL10n.Format(locale, "win.home.myJobs.state.replaced"), StatusChipTone.Neutral, "GhIconBuildQueuePath");

        var fallback = (state ?? string.Empty).Replace("JOB_STATE_", string.Empty, StringComparison.Ordinal).ToLowerInvariant();
        return (string.IsNullOrEmpty(fallback) ? WorkspaceL10n.Format(locale, "win.home.myJobs.state.queued") : fallback,
            StatusChipTone.Neutral,
            "GhIconBuildQueuePath");
    }

    public static string GetKindLabel(string? kind)
    {
        var stripped = (kind ?? string.Empty).Replace("JOB_KIND_", string.Empty, StringComparison.Ordinal).ToLowerInvariant();
        return string.IsNullOrEmpty(stripped) || stripped == "unspecified"
            ? "build"
            : stripped.Replace('_', ' ');
    }

    public static int GetPriorityRank(string? priority)
    {
        if (priority == ProtoEnumName.Get(JobPriority.P0)) return 0;
        if (priority == ProtoEnumName.Get(JobPriority.Maintenance)) return 1;
        if (priority == ProtoEnumName.Get(JobPriority.Normal)) return 2;
        if (priority == ProtoEnumName.Get(JobPriority.Background)) return 3;
        return 2;
    }

    public static string GetPriorityLabel(string? priority, GuildLocale locale)
    {
        if (priority == ProtoEnumName.Get(JobPriority.P0))
            return WorkspaceL10n.Format(locale, "win.builds.workspace.priority.p0");
        if (priority == ProtoEnumName.Get(JobPriority.Maintenance))
            return WorkspaceL10n.Format(locale, "win.builds.workspace.priority.maintenance");
        if (priority == ProtoEnumName.Get(JobPriority.Background))
            return WorkspaceL10n.Format(locale, "win.builds.workspace.priority.background");
        return WorkspaceL10n.Format(locale, "win.builds.workspace.priority.normal");
    }

    public static string? ResolveWindowStart(WindowStatusState? window, GuildLocale locale, TimeZoneInfo? tz = null)
    {
        if (window is null)
        {
            return null;
        }

        if (!string.IsNullOrWhiteSpace(window.Start))
        {
            return window.Start;
        }

        if (window.NextStartAt is > 0)
        {
            return GuildL10n.FormatClockTime(window.NextStartAt.Value, locale, clock24H: true, tz);
        }

        return null;
    }

    public static string? ResolveWindowEnd(WindowStatusState? window, GuildLocale locale, TimeZoneInfo? tz = null)
    {
        if (window is null)
        {
            return null;
        }

        if (!string.IsNullOrWhiteSpace(window.End))
        {
            return window.End;
        }

        if (window.NextEndAt is > 0)
        {
            return GuildL10n.FormatClockTime(window.NextEndAt.Value, locale, clock24H: true, tz);
        }

        return null;
    }

    public static string FormatHeavyWindowWaitText(WindowStatusState? window, GuildLocale locale, TimeZoneInfo? tz = null)
    {
        var start = ResolveWindowStart(window, locale, tz);
        if (!string.IsNullOrEmpty(start))
        {
            return WorkspaceL10n.Format(locale, "job.wait.heavyWindow", ("start", start));
        }

        return WorkspaceL10n.Format(locale, "job.wait.heavyManual");
    }

    /// <summary>
    /// Formats route label for P02 / P05 / P08 rows:
    /// <c>hub</c>, <c>node: &lt;name&gt;</c>, <c>cloud: &lt;runner&gt;</c>,
    /// or <c>waiting for heavy-job window ({start})</c>.
    /// </summary>
    public static (string Label, string IconKey, StatusChipTone Tone, string? WindowWaitText) GetQueueRouteDisplay(
        BuildJobRecord job,
        WindowStatusState? window,
        GuildLocale locale,
        TimeZoneInfo? tz = null)
    {
        ArgumentNullException.ThrowIfNull(job);
        var kind = job.Route?.Kind ?? string.Empty;

        if (kind == ProtoEnumName.Get(RouteKind.Node))
        {
            var nodeName = FirstNonEmpty(job.Route?.NodeName, job.NodeName, job.Route?.NodeId, job.NodeId, "node");
            return (WorkspaceL10n.Format(locale, "job.route.node", ("name", nodeName)), "GhIconBuildNodePath", StatusChipTone.Info, null);
        }

        if (kind == ProtoEnumName.Get(RouteKind.Cloud))
        {
            var runner = FirstNonEmpty(job.Route?.CloudRunnerName, job.Route?.CloudRunnerId, "runner");
            return (WorkspaceL10n.Format(locale, "job.route.cloud", ("runner", runner)), "GhIconCloudRunnerPath", StatusChipTone.Brand, null);
        }

        if (kind == ProtoEnumName.Get(RouteKind.Window) || IsWindowWaiting(job))
        {
            var start = ResolveWindowStart(window, locale, tz);
            var routeLabel = !string.IsNullOrEmpty(start)
                ? WorkspaceL10n.Format(locale, "win.builds.route.waitingWindow", ("start", start))
                : WorkspaceL10n.Format(locale, "win.builds.route.waitingWindowNoTime");
            var detail = FormatHeavyWindowWaitText(window, locale, tz);
            return (routeLabel, "GhIconExclusiveWindowPath", StatusChipTone.Warning, detail);
        }

        if (kind == ProtoEnumName.Get(RouteKind.Hub))
        {
            return (WorkspaceL10n.Format(locale, "job.route.hub"), "GhIconHubStatusPath", StatusChipTone.Neutral, null);
        }

        if (!string.IsNullOrWhiteSpace(job.RanOn))
        {
            return ParseRanOnLabel(job.RanOn, locale);
        }

        if (!string.IsNullOrWhiteSpace(job.NodeName))
        {
            return (WorkspaceL10n.Format(locale, "job.route.node", ("name", job.NodeName)), "GhIconBuildNodePath", StatusChipTone.Info, null);
        }

        if (!string.IsNullOrWhiteSpace(job.Route?.Label))
        {
            return ParseRanOnLabel(job.Route.Label, locale);
        }

        return (WorkspaceL10n.Format(locale, "job.route.hub"), "GhIconHubStatusPath", StatusChipTone.Neutral, null);
    }

    public static (string Label, string IconKey, StatusChipTone Tone) GetRanOnDisplay(
        BuildJobRecord job,
        WindowStatusState? window,
        GuildLocale locale,
        TimeZoneInfo? tz = null)
    {
        if (!string.IsNullOrWhiteSpace(job.RanOn))
        {
            var parsed = ParseRanOnLabel(job.RanOn, locale);
            return (parsed.Label, parsed.IconKey, parsed.Tone);
        }

        var queued = GetQueueRouteDisplay(job, window, locale, tz);
        return (queued.Label, queued.IconKey, queued.Tone);
    }

    public static (string Label, string IconKey, StatusChipTone Tone, string? WindowWaitText) ParseRanOnLabel(
        string raw,
        GuildLocale locale)
    {
        var trimmed = (raw ?? string.Empty).Trim();
        var lower = trimmed.ToLowerInvariant();
        if (lower == "hub")
        {
            return (WorkspaceL10n.Format(locale, "job.route.hub"), "GhIconHubStatusPath", StatusChipTone.Neutral, null);
        }

        if (lower.StartsWith("node:", StringComparison.Ordinal))
        {
            var name = trimmed["node:".Length..].Trim();
            return (WorkspaceL10n.Format(locale, "job.route.node", ("name", string.IsNullOrEmpty(name) ? "node" : name)),
                "GhIconBuildNodePath",
                StatusChipTone.Info,
                null);
        }

        if (lower.StartsWith("cloud:", StringComparison.Ordinal))
        {
            var runner = trimmed["cloud:".Length..].Trim();
            return (WorkspaceL10n.Format(locale, "job.route.cloud", ("runner", string.IsNullOrEmpty(runner) ? "runner" : runner)),
                "GhIconCloudRunnerPath",
                StatusChipTone.Brand,
                null);
        }

        return (trimmed, "GhIconHubStatusPath", StatusChipTone.Neutral, null);
    }

    public static BuildRouteFilter GetRouteCategory(BuildJobRecord job)
    {
        var kind = job.Route?.Kind ?? string.Empty;
        if (kind == ProtoEnumName.Get(RouteKind.Node)) return BuildRouteFilter.Node;
        if (kind == ProtoEnumName.Get(RouteKind.Cloud)) return BuildRouteFilter.Cloud;
        if (kind == ProtoEnumName.Get(RouteKind.Window) || IsWindowWaiting(job)) return BuildRouteFilter.Window;
        if (kind == ProtoEnumName.Get(RouteKind.Hub)) return BuildRouteFilter.Hub;

        var ranLower = (job.RanOn ?? string.Empty).ToLowerInvariant();
        if (ranLower.StartsWith("cloud:", StringComparison.Ordinal)) return BuildRouteFilter.Cloud;
        if (ranLower.StartsWith("node:", StringComparison.Ordinal) ||
            !string.IsNullOrEmpty(job.NodeName) || !string.IsNullOrEmpty(job.NodeId))
        {
            return BuildRouteFilter.Node;
        }

        return BuildRouteFilter.Hub;
    }

    /// <summary>
    /// Formats V6 queue position + estimated start time (<c>eta_at</c>).
    /// When <c>eta_at</c> is null or &lt;= 0 (&lt; 3 samples), shows position only (R48).
    /// </summary>
    public static string? FormatEtaDisplayText(
        BuildJobRecord job,
        GuildLocale locale,
        long nowMs,
        TimeZoneInfo? tz = null)
    {
        if (!IsQueuedOrHeldState(job.State))
        {
            return null;
        }

        int? pos = job.Position > 0 ? job.Position : null;
        if (job.EtaAt is > 0)
        {
            var clockStr = FormatEtaClock(job.EtaAt.Value, nowMs, locale, tz);
            return pos.HasValue
                ? WorkspaceL10n.Format(locale, "queue.eta.position", ("n", pos.Value), ("time", clockStr))
                : WorkspaceL10n.Format(locale, "queue.eta", ("time", clockStr));
        }

        return pos.HasValue
            ? WorkspaceL10n.Format(locale, "queue.eta.noEstimate", ("n", pos.Value))
            : null;
    }

    public static string? FormatManualWindowAttribution(
        ManualWindowState? jobManual,
        ManualWindowState? queueManual,
        WindowStatusState? window,
        GuildLocale locale,
        TimeZoneInfo? tz = null)
    {
        var end = ResolveWindowEnd(window, locale, tz) ?? string.Empty;
        var manual = jobManual ?? queueManual;
        if (manual is not null)
        {
            var actor = FirstNonEmpty(manual.ByName, manual.By, WorkspaceL10n.Format(locale, "role.admin"));
            var timeStr = manual.At > 0
                ? GuildL10n.FormatClockTime(manual.At, locale, clock24H: true, tz)
                : "—";
            if (!string.IsNullOrEmpty(end))
            {
                return WorkspaceL10n.Format(locale, "window.manual.startedBy", ("name", actor), ("time", timeStr), ("end", end));
            }

            return WorkspaceL10n.Format(locale, "window.manual", ("name", actor), ("time", timeStr));
        }

        if (window is { Manual: true } && !string.IsNullOrEmpty(window.ManualBy))
        {
            var timeStr = window.ManualAt is > 0
                ? GuildL10n.FormatClockTime(window.ManualAt.Value, locale, clock24H: true, tz)
                : "—";
            if (!string.IsNullOrEmpty(end))
            {
                return WorkspaceL10n.Format(locale, "window.manual.startedBy", ("name", window.ManualBy), ("time", timeStr), ("end", end));
            }

            return WorkspaceL10n.Format(locale, "window.manual", ("name", window.ManualBy), ("time", timeStr));
        }

        return null;
    }

    /// <summary>
    /// Resolves <c>"Signed with: &lt;app&gt; · &lt;method&gt; · devinfo &lt;sha7&gt;"</c>
    /// and V6 Windows signing provider badges (R45, WP-193, WP-154):
    /// <c>none</c> -> <c>"Unsigned"</c>/<c>"未签名"</c>;
    /// <c>self_signed_test</c> -> <c>"Test-signed, internal only"</c>/<c>"测试签名，仅限内部使用"</c>;
    /// production <c>local_pfx</c> -> no warning badge.
    /// </summary>
    public static BuildSigningDisplayModel GetSigningModel(BuildJobRecord job, GuildLocale locale)
    {
        ArgumentNullException.ThrowIfNull(job);

        var isWindowsJob = job.Kind == ProtoEnumName.Get(JobKind.Windows)
            || job.Artifacts.Any(static a =>
            {
                var lower = a.Name.ToLowerInvariant();
                return lower.EndsWith(".msix", StringComparison.Ordinal)
                    || lower.EndsWith(".exe", StringComparison.Ordinal)
                    || lower.EndsWith(".msi", StringComparison.Ordinal);
            });

        var sw = job.SignedWith;
        var rawMethod = (sw?.Method ?? string.Empty).Trim();
        var rawLabel = (sw?.Label ?? string.Empty).Trim();
        var methodLower = rawMethod.ToLowerInvariant();
        var labelLower = rawLabel.ToLowerInvariant();

        var isSelfSignedTest = methodLower == "self_signed_test"
            || labelLower == "test_signed"
            || labelLower == "self_signed_test";

        var isUnsigned = methodLower == "none"
            || labelLower == "unsigned"
            || (isWindowsJob && sw is null && !job.NeedsSigning);

        var isProductionLocalPfx = methodLower == "local_pfx"
            || (isWindowsJob && labelLower == "signed" && !isSelfSignedTest && !isUnsigned);

        string? windowsProviderLabel;
        StatusChipTone? windowsBadgeTone;
        string? smartScreenNote;

        if (isProductionLocalPfx)
        {
            windowsProviderLabel = null;
            windowsBadgeTone = null;
            smartScreenNote = null;
        }
        else if (isSelfSignedTest)
        {
            windowsProviderLabel = WorkspaceL10n.Format(locale, "signing.windows.testSigned");
            windowsBadgeTone = StatusChipTone.Warning;
            smartScreenNote = WorkspaceL10n.Format(locale, "win.builds.windows.smartscreen");
        }
        else if (isUnsigned)
        {
            windowsProviderLabel = WorkspaceL10n.Format(locale, "signing.windows.unsigned");
            windowsBadgeTone = StatusChipTone.Warning;
            smartScreenNote = WorkspaceL10n.Format(locale, "win.builds.windows.smartscreen");
        }
        else
        {
            windowsProviderLabel = null;
            windowsBadgeTone = null;
            smartScreenNote = null;
        }

        string? shortSha = null;
        var commit = (sw?.DevinfoCommit ?? string.Empty).Trim();
        if (!string.IsNullOrEmpty(commit))
        {
            shortSha = commit.Length > 7 ? commit[..7] : commit;
        }

        string? signedWithLine = null;
        if (sw is not null && !isUnsigned)
        {
            var parts = new List<string>(3);
            var app = !string.IsNullOrWhiteSpace(sw.AppKey) ? sw.AppKey.Trim() : job.AppKey.Trim();
            if (!string.IsNullOrEmpty(app)) parts.Add(app);
            if (!string.IsNullOrEmpty(rawMethod)) parts.Add(rawMethod);
            else if (!string.IsNullOrEmpty(rawLabel)) parts.Add(rawLabel);
            if (!string.IsNullOrEmpty(shortSha)) parts.Add($"devinfo {shortSha}");

            if (parts.Count > 0)
            {
                signedWithLine = WorkspaceL10n.Format(locale, "win.builds.signedWith", ("summary", string.Join(" · ", parts)));
            }
        }

        return new BuildSigningDisplayModel(
            SignedWithLine: signedWithLine,
            WindowsProviderLabel: windowsProviderLabel,
            WindowsBadgeTone: windowsBadgeTone,
            SmartScreenNote: smartScreenNote,
            DevinfoShortSha: shortSha);
    }

    public static string FormatDuration(long? startedAt, long? endedAt, long nowMs, GuildLocale locale)
    {
        if (startedAt is not > 0)
        {
            return "—";
        }

        var end = endedAt is > 0 ? endedAt.Value : nowMs;
        var elapsedMs = Math.Max(0L, end - startedAt.Value);
        var totalSeconds = elapsedMs / 1000L;
        if (totalSeconds < 1)
        {
            return $"{elapsedMs} ms";
        }

        if (totalSeconds < 60)
        {
            return locale == GuildLocale.ZhHans ? $"{totalSeconds} 秒" : $"{totalSeconds}s";
        }

        var minutes = totalSeconds / 60L;
        var seconds = totalSeconds % 60L;
        if (minutes < 60)
        {
            return locale == GuildLocale.ZhHans ? $"{minutes} 分 {seconds} 秒" : $"{minutes}m {seconds}s";
        }

        var hours = minutes / 60L;
        var remMinutes = minutes % 60L;
        return locale == GuildLocale.ZhHans ? $"{hours} 小时 {remMinutes} 分" : $"{hours}h {remMinutes}m";
    }

    /// <summary>Binary byte size formatting (AGENTS.md: MB = MiB).</summary>
    public static string FormatBinaryBytes(long bytes)
    {
        var clamped = Math.Max(0L, bytes);
        const double kib = 1024.0;
        const double mib = kib * 1024.0;
        const double gib = mib * 1024.0;
        var d = (double)clamped;
        if (d >= gib) return string.Format(CultureInfo.InvariantCulture, "{0:F2} GiB", d / gib);
        if (d >= mib) return string.Format(CultureInfo.InvariantCulture, "{0:F1} MiB", d / mib);
        if (d >= kib) return string.Format(CultureInfo.InvariantCulture, "{0:F1} KiB", d / kib);
        return $"{clamped} B";
    }

    public static string FormatCostMicro(long costMicro)
    {
        var amount = Math.Max(0L, costMicro) / 1_000_000.0;
        if (amount == 0) return "$0.00";
        if (amount < 0.01) return string.Format(CultureInfo.InvariantCulture, "${0:F4}", amount);
        return string.Format(CultureInfo.InvariantCulture, "${0:F2}", amount);
    }

    public static RunTestSummary? ParseTestSummary(string summary, IEnumerable<string> stepDetails, IEnumerable<string> jobSummaries)
    {
        var passed = 0;
        var failed = 0;
        var skipped = 0;
        var matched = false;

        foreach (var src in new[] { summary }.Concat(stepDetails).Concat(jobSummaries))
        {
            if (string.IsNullOrWhiteSpace(src))
            {
                continue;
            }

            var pm = PassedRegex().Match(src);
            if (pm.Success && int.TryParse(pm.Groups[1].Value, NumberStyles.Integer, CultureInfo.InvariantCulture, out var p))
            {
                passed = Math.Max(passed, p);
                matched = true;
            }

            var fm = FailedRegex().Match(src);
            if (fm.Success && int.TryParse(fm.Groups[1].Value, NumberStyles.Integer, CultureInfo.InvariantCulture, out var f))
            {
                failed = Math.Max(failed, f);
                matched = true;
            }

            var sm = SkippedRegex().Match(src);
            if (sm.Success && int.TryParse(sm.Groups[1].Value, NumberStyles.Integer, CultureInfo.InvariantCulture, out var s))
            {
                skipped = Math.Max(skipped, s);
                matched = true;
            }
        }

        return matched ? new RunTestSummary(passed, failed, skipped) : null;
    }

    private static string FormatEtaClock(long etaAtMs, long nowMs, GuildLocale locale, TimeZoneInfo? tz)
    {
        var resolvedTz = tz ?? TimeZoneInfo.Local;
        var etaLocal = TimeZoneInfo.ConvertTime(DateTimeOffset.FromUnixTimeMilliseconds(etaAtMs), resolvedTz);
        var nowLocal = TimeZoneInfo.ConvertTime(DateTimeOffset.FromUnixTimeMilliseconds(nowMs), resolvedTz);
        var clockStr = GuildL10n.FormatClockTime(etaAtMs, locale, clock24H: true, resolvedTz);
        if (etaLocal.Date == nowLocal.Date)
        {
            return clockStr;
        }

        var shortDate = GuildL10n.FormatShortDate(etaAtMs, locale, resolvedTz);
        return $"{shortDate} {clockStr}";
    }

    public static string FirstNonEmpty(params string?[] values)
    {
        foreach (var v in values)
        {
            if (!string.IsNullOrWhiteSpace(v))
            {
                return v.Trim();
            }
        }

        return string.Empty;
    }
}

/// <summary>Domain records used by workspace ViewModels that complement ReducerModels.cs.</summary>
public sealed record ProjectMemberSummary(
    string MemberId,
    string Name,
    string RoleOverride,
    ImmutableArray<string> Roles);

public sealed record ProjectOverviewRecord(
    ProjectRecord Project,
    int OpenThreads,
    int RunningTurns,
    int QueuedJobs,
    int OpenBacklogItems,
    int MissingDocuments,
    ImmutableArray<string> RecentThreadIds,
    long SpendMicro,
    long? CapMicro,
    ImmutableArray<ProjectMemberSummary> Members);

public sealed record RunStepRecord(
    int Index,
    string Kind,
    string Title,
    string State,
    long? StartedAt,
    long? EndedAt,
    string Detail,
    string RefId);

public sealed record RunRecord(
    string Id,
    string Kind,
    string RefId,
    string InitiatorId,
    string State,
    long? StartedAt,
    long? EndedAt,
    string Summary,
    string ProjectId,
    string ThreadId,
    TurnRecord? Turn,
    long CostMicro);

public sealed record JobLogChunkRecord(
    byte[] Data,
    long Offset,
    long TotalBytes,
    bool Complete);

public sealed record SearchHitRecord(
    string Kind,
    string Id,
    string Title,
    string Snippet,
    string ProjectId,
    string ThreadId,
    long At,
    double Score,
    bool IsPrivate = false,
    string CreatorId = "");

public sealed record PaletteCommandRecord(
    string Id,
    string TitleKey,
    string Shortcut,
    string Link);

public sealed record NotificationPreferenceRecord(
    string Kind,
    bool Push,
    bool Feishu,
    bool InApp)
{
    public static ImmutableArray<NotificationPreferenceRecord> Defaults { get; } = ImmutableArray.Create(
        new NotificationPreferenceRecord("tag", true, true, true),
        new NotificationPreferenceRecord("needs_input", true, true, true),
        new NotificationPreferenceRecord("job_ended", true, false, true),
        new NotificationPreferenceRecord("signoff", true, true, true),
        new NotificationPreferenceRecord("alert_routed", true, true, true));
}

public sealed record WorkspaceBranchLock(
    string Resource,
    string HolderTurnId,
    string HolderMemberId,
    string HolderMemberName,
    long FencingToken,
    long LeaseExpiresAt,
    bool Expired,
    string BootId = "");

public sealed record TakeoverLease(
    string Resource,
    string ThreadId,
    string DeveloperId,
    string DeveloperName,
    long FencingToken,
    string BootId,
    long AcquiredAtMs,
    long LeaseExpiresAtMs,
    int LeaseSeconds = 60,
    int HeartbeatSeconds = 15);

public sealed record TakeoverAuditEntry(
    string Id,
    string Resource,
    string ActorMemberId,
    string ActorName,
    string Command,
    long FencingToken,
    int ExitCode,
    string OutputPreview,
    long TimestampMs);

public sealed record TakeoverCommandResult(
    string Command,
    string Output,
    int ExitCode,
    TakeoverAuditEntry AuditEntry);

public sealed record FeishuApprovalCardRecord(
    string ApprovalId,
    string Category,
    string State,
    string FeishuInstance,
    string Summary,
    long? DeadlineMs,
    string ThreadId = "",
    string JobId = "",
    string FeishuUrl = "");

/// <summary>Pure protobuf-to-record mappers for workspace RPC responses.</summary>
public static class WorkspaceProtoMapper
{
    public static ProjectRecord FromProject(ProtoProject p)
        => ProjectReducer.FromProject(p) ?? new ProjectRecord();

    public static ProjectMemberSummary FromProjectMember(ProtoProjectMember m) => new(
        MemberId: m.Member?.MemberId ?? string.Empty,
        Name: m.Member?.Name ?? string.Empty,
        RoleOverride: m.RoleOverride,
        Roles: m.Roles.Select(static r => ProtoEnumName.Get(r)).ToImmutableArray());

    public static ProjectOverviewRecord FromOverview(GetOverviewResponse resp) => new(
        Project: resp.Project is not null ? FromProject(resp.Project) : new ProjectRecord(),
        OpenThreads: resp.OpenThreads,
        RunningTurns: resp.RunningTurns,
        QueuedJobs: resp.QueuedJobs,
        OpenBacklogItems: resp.OpenBacklogItems,
        MissingDocuments: resp.MissingDocuments,
        RecentThreadIds: resp.RecentThreadIds.ToImmutableArray(),
        SpendMicro: resp.SpendMicro,
        CapMicro: resp.HasCapMicro ? resp.CapMicro : null,
        Members: resp.Members.Select(FromProjectMember).ToImmutableArray());

    public static ThreadRecord FromThread(ProtoThread t)
        => ProtoConverters.FromThread(t) ?? new ThreadRecord();

    public static MessageRecord FromMessage(ProtoMessage m)
        => ProtoConverters.FromMessage(m);

    public static BuildJobRecord FromBuildJob(ProtoBuildJob j)
        => ProtoConverters.FromBuildJob(j);

    public static QueueStatusState? FromQueueStatus(QueueStatus? s)
        => ProtoConverters.FromQueueStatus(s);

    public static SignOffRequestRecord FromSignOff(ProtoSignOffRequest s)
        => ProtoConverters.FromSignOff(s);

    public static CatchUpCardState? FromCatchUp(ProtoCatchUpCard? c) => c is null
        ? null
        : new CatchUpCardState
        {
            ThreadId = c.ThreadId,
            Text = c.Text,
            UpdatedAt = c.UpdatedAt,
            UpdatedBy = c.UpdatedBy,
            Version = c.Version,
            CoversUpToSeq = c.CoversUpToSeq,
        };

    public static DecisionRecord FromDecision(ProtoDecision d) => new()
    {
        Id = d.Id,
        ThreadId = d.ThreadId,
        MessageId = d.MessageId,
        What = d.What,
        Why = d.Why,
        Who = d.Who,
        At = d.At,
    };

    public static SideEffectRecord FromSideEffect(ProtoSideEffect se) => new()
    {
        Id = se.Id,
        OriginKind = se.OriginKind,
        OriginId = se.OriginId,
        ThreadId = se.ThreadId,
        InitiatorId = se.InitiatorId,
        Kind = se.Kind,
        Target = se.Target,
        State = ProtoEnumName.Get(se.State),
        Attempts = se.Attempts,
        Result = se.Result,
        CreatedAt = se.CreatedAt,
        UpdatedAt = se.UpdatedAt,
        ResolvedBy = se.ResolvedBy,
        Resolution = se.Resolution,
    };

    public static RunRecord FromRun(ProtoRun r) => new(
        Id: r.Id,
        Kind: ProtoEnumName.Get(r.Kind),
        RefId: r.RefId,
        InitiatorId: r.InitiatorId,
        State: r.State,
        StartedAt: r.HasStartedAt ? r.StartedAt : null,
        EndedAt: r.HasEndedAt ? r.EndedAt : null,
        Summary: r.Summary,
        ProjectId: r.ProjectId,
        ThreadId: r.ThreadId,
        Turn: ProtoConverters.FromTurn(r.Turn),
        CostMicro: r.CostMicro);

    public static RunStepRecord FromRunStep(ProtoRunStep s) => new(
        Index: s.Index,
        Kind: s.Kind,
        Title: s.Title,
        State: s.State,
        StartedAt: s.HasStartedAt ? s.StartedAt : null,
        EndedAt: s.HasEndedAt ? s.EndedAt : null,
        Detail: s.Detail,
        RefId: s.RefId);

    public static BacklogItemRecord FromBacklogItem(ProtoBacklogItem b)
        => ProjectReducer.FromBacklogItem(b);

    public static BoardCardState FromBoardCard(ProtoBoardCard c)
        => ProjectReducer.FromBoardCard(c) ?? new BoardCardState();

    public static NotificationRecord FromNotification(ProtoNotification n) => new()
    {
        Id = n.Id,
        Kind = n.Kind,
        Ref = n.Ref,
        State = ProtoEnumName.Get(n.State),
        HeldUntil = n.HasHeldUntil ? n.HeldUntil : null,
        At = n.At,
        TitleKey = n.TitleKey,
        Params = ProtoConverters.ToStringMap(n.Params),
        Link = n.Link,
    };

    public static NotificationPreferenceRecord FromNotificationPreference(ProtoNotificationPreference p) => new(
        Kind: p.Kind,
        Push: p.Push,
        Feishu: p.Feishu,
        InApp: p.InApp);

    public static SearchHitRecord FromSearchHit(ProtoSearchHit h) => new(
        Kind: h.Kind,
        Id: h.Id,
        Title: h.Title,
        Snippet: h.Snippet,
        ProjectId: h.ProjectId,
        ThreadId: h.ThreadId,
        At: h.At,
        Score: h.Score);

    public static PaletteCommandRecord FromPaletteCommand(PaletteCommand c) => new(
        Id: c.Id,
        TitleKey: c.TitleKey,
        Shortcut: c.Shortcut,
        Link: c.Link);

    public static TwoPersonRequestRecord FromTwoPerson(ProtoTwoPersonRequest r) => new()
    {
        Id = r.Id,
        Action = ProtoEnumName.Get(r.Action),
        Target = r.Target,
        Summary = r.Summary,
        Initiator = ProtoConverters.FromMemberRef(r.Initiator),
        InitiatedAt = r.InitiatedAt,
        ExpiresAt = r.ExpiresAt,
        NeedsSuperAdmin = r.NeedsSuperAdmin,
        State = ProtoEnumName.Get(r.State),
        Second = ProtoConverters.FromMemberRef(r.Second),
        SecondAt = r.HasSecondAt ? r.SecondAt : null,
        SoloDueAt = r.HasSoloDueAt ? r.SoloDueAt : null,
        Result = r.Result,
    };

    public static HandoverRecord FromHandover(ProtoHandover h) => new()
    {
        HandoverId = h.Id,
        MemberId = h.Member?.MemberId ?? string.Empty,
        OpenItems = h.OpenItems > 0 ? h.OpenItems : h.Items.Count(static i => i.State == HandoverItemState.Todo),
        Completed = h.State == HandoverState.Completed,
        Items = h.Items.Select(static i => new HandoverItemRecord
        {
            Id = i.Id,
            HandoverId = i.HandoverId,
            Kind = ProtoEnumName.Get(i.Kind),
            Ref = i.Ref,
            Summary = i.Summary,
            SuggestedTo = ProtoConverters.FromMemberRef(i.SuggestedTo),
            State = ProtoEnumName.Get(i.State),
            ResolvedTo = ProtoConverters.FromMemberRef(i.ResolvedTo),
            ResolvedBy = i.ResolvedBy,
            ResolvedAt = i.HasResolvedAt ? i.ResolvedAt : null,
            Note = i.Note,
        }).ToImmutableArray(),
    };

    public static WorkspaceBranchLock FromLock(ProtoLock l) => new(
        Resource: l.Resource,
        HolderTurnId: l.HolderTurnId,
        HolderMemberId: l.HolderMember?.MemberId ?? string.Empty,
        HolderMemberName: !string.IsNullOrEmpty(l.HolderMember?.Name) ? l.HolderMember.Name : (l.HolderMember?.MemberId ?? string.Empty),
        FencingToken: l.FencingToken,
        LeaseExpiresAt: l.LeaseExpiresAt,
        Expired: l.Expired,
        BootId: l.HolderBootId);
}

/// <summary>
/// Injectable unified workspace RPC abstraction for WP-152..155 ViewModels.
/// Production binds <see cref="GuildWorkspaceRpcClient"/> over <see cref="GuildRpcClient.CallAsync{TRequest, TResponse}"/>;
/// tests bind <see cref="FakeWorkspaceRpcClient"/>.
/// </summary>
public interface IWorkspaceRpcClient
{
    // Projects (P03/P04)
    Task<IReadOnlyList<ProjectRecord>> ListProjectsAsync(string query = "", bool includeArchived = false, CancellationToken ct = default);
    Task<ProjectRecord> CreateProjectAsync(CreateProjectRequest request, CancellationToken ct = default);
    Task<ProjectOverviewRecord> GetProjectOverviewAsync(string projectId, CancellationToken ct = default);

    // Threads (P02/P05/P06)
    Task<IReadOnlyList<ThreadRecord>> ListThreadsAsync(string projectId = "", bool privateOnly = false, string query = "", CancellationToken ct = default);
    Task<(ThreadRecord Thread, CatchUpCardState? CatchUp, IReadOnlyList<DecisionRecord> Decisions)> GetThreadAsync(string threadId, CancellationToken ct = default);
    Task<(ThreadRecord Thread, MessageRecord? FirstMessage)> CreateThreadAsync(CreateThreadRequest request, CancellationToken ct = default);
    Task SaveThreadBudgetAsync(string threadId, long capMicro, CancellationToken ct = default);
    Task<(MessageRecord Message, int QueuePosition)> SendMessageAsync(SendMessageRequest request, CancellationToken ct = default);
    Task<MessageRecord> EditQueuedMessageAsync(string messageId, string text, CancellationToken ct = default);
    Task<MessageRecord> WithdrawQueuedMessageAsync(string messageId, CancellationToken ct = default);
    Task StopTurnAsync(string threadId, string turnId, CancellationToken ct = default);
    Task<string> ContinueThreadAsync(string threadId, string? note = null, CancellationToken ct = default);
    Task<string> RestartThreadAsync(string threadId, CancellationToken ct = default);
    Task<SideEffectRecord> ResolveSideEffectAsync(string sideEffectId, SideEffectAction action, CancellationToken ct = default);
    Task<MessageRecord> AddCommentAsync(string threadId, string text, string replyToId = "", CancellationToken ct = default);
    Task<IReadOnlyList<ReactionState>> ReactAsync(string messageId, string emoji, bool remove = false, CancellationToken ct = default);
    Task<DecisionRecord> PinDecisionAsync(string threadId, string messageId, string what, string why, CancellationToken ct = default);
    Task<CatchUpCardState?> EditCatchUpCardAsync(string threadId, string text, long expectedVersion, CancellationToken ct = default);
    Task<ThreadRecord> BranchThreadAsync(string fromThreadId, long fromSeq, string title, ThreadVisibility visibility, CancellationToken ct = default);
    Task<ThreadRecord> MarkThreadDoneAsync(string threadId, CancellationToken ct = default);
    Task<ThreadRecord> MoveThreadToProjectAsync(string threadId, string projectId, bool confirm, CancellationToken ct = default);
    Task<SignOffRequestRecord> SignOffReleaseAsync(string requestId, SignOffDecision decision, string note = "", CancellationToken ct = default);
    Task<(IReadOnlyList<MessageRecord> Messages, bool HasMore)> GetThreadHistoryAsync(string threadId, long beforeSeq, int limit = 50, CancellationToken ct = default);

    // Runs & Builds (P07/P08/P12)
    Task<RunRecord> GetRunAsync(string runId, CancellationToken ct = default);
    Task<(IReadOnlyList<RunRecord> Runs, string NextPageToken)> ListRunsAsync(RunServiceListRunsRequest request, CancellationToken ct = default);
    Task<IReadOnlyList<RunStepRecord>> GetRunStepsAsync(string runId, CancellationToken ct = default);
    Task<IReadOnlyList<SideEffectRecord>> ListSideEffectsAsync(string runId = "", string threadId = "", CancellationToken ct = default);
    Task<(IReadOnlyList<BuildJobRecord> Jobs, QueueStatusState? Status)> ListQueueAsync(string projectId = "", bool includeRecent = true, bool mineOnly = false, CancellationToken ct = default);
    Task<BuildJobRecord> GetJobAsync(string jobId, CancellationToken ct = default);
    Task<JobLogChunkRecord> GetJobLogAsync(string jobId, long offset, long length, CancellationToken ct = default);
    Task<BuildJobRecord> CancelJobAsync(string jobId, string reason = "", CancellationToken ct = default);
    Task<BuildJobRecord> RetryJobAsync(string jobId, CancellationToken ct = default);
    Task<BuildJobRecord> SetJobPriorityAsync(string jobId, JobPriority priority, CancellationToken ct = default);
    Task<QueueStatusState?> PauseQueueAsync(string reason = "", CancellationToken ct = default);
    Task<QueueStatusState?> ResumeQueueAsync(CancellationToken ct = default);
    Task<IReadOnlyList<WorkspaceBranchLock>> ListLocksAsync(CancellationToken ct = default);

    // Terminal takeover under branch lock (P08)
    Task<TakeoverLease> AcquireTerminalTakeoverAsync(string resource, string threadId, string developerId, string developerName, CancellationToken ct = default);
    Task<TakeoverLease> HeartbeatTerminalTakeoverAsync(TakeoverLease lease, CancellationToken ct = default);
    Task<TakeoverCommandResult> ExecuteTakeoverCommandAsync(TakeoverLease lease, string command, string projectId, string threadId, string cwdRel, CancellationToken ct = default);
    Task ReleaseTerminalTakeoverAsync(TakeoverLease lease, CancellationToken ct = default);
    Task<IReadOnlyList<TakeoverAuditEntry>> ListTakeoverAuditEntriesAsync(string resource, CancellationToken ct = default);

    // Backlog & Board (P22/P29)
    Task<IReadOnlyList<BacklogItemRecord>> ListBacklogItemsAsync(string projectId, string query = "", string column = "", CancellationToken ct = default);
    Task<BacklogItemRecord> GetBacklogItemAsync(string itemId, CancellationToken ct = default);
    Task<BacklogItemRecord> CreateBacklogItemAsync(string projectId, string title, string fieldsJson, string column, CancellationToken ct = default);
    Task<BacklogItemRecord> UpdateBacklogItemAsync(string itemId, long expectedVersion, string patchJson, CancellationToken ct = default);
    Task<BoardCardState> MoveBoardCardAsync(string itemId, string column, string beforeId, long expectedVersion, CancellationToken ct = default);
    Task<BacklogItemRecord> ResolveSyncConflictAsync(string itemId, string field, SyncChoice choice, CancellationToken ct = default);

    // Search (P16)
    Task<IReadOnlyList<SearchHitRecord>> SearchAsync(string query, IReadOnlyList<string> scopes, string projectId = "", int limit = 40, CancellationToken ct = default);
    Task<IReadOnlyList<PaletteCommandRecord>> ListCommandsAsync(CancellationToken ct = default);

    // Inbox & Notifications (P09/P30)
    Task<(IReadOnlyList<NotificationRecord> Notifications, int Unread, IReadOnlyList<NotificationPreferenceRecord> Preferences)> ListNotificationsAsync(CancellationToken ct = default);
    Task<int> MarkNotificationsReadAsync(IReadOnlyList<string> ids, CancellationToken ct = default);
    Task MarkAllNotificationsReadAsync(CancellationToken ct = default);
    Task<IReadOnlyList<NotificationPreferenceRecord>> UpdateNotificationPreferencesAsync(IReadOnlyList<NotificationPreferenceRecord> preferences, CancellationToken ct = default);
    Task<long?> UpdateFocusUntilAsync(long focusUntilMs, CancellationToken ct = default);
    Task<OwnershipTransferRecord?> AcceptOwnershipTransferAsync(string transferId, CancellationToken ct = default);
    Task<IReadOnlyList<TwoPersonRequestRecord>> ListTwoPersonActionsAsync(CancellationToken ct = default);
    Task<TwoPersonRequestRecord> ConfirmTwoPersonActionAsync(string requestId, CancellationToken ct = default);
    Task<TwoPersonRequestRecord> CancelTwoPersonActionAsync(string requestId, string reason = "", CancellationToken ct = default);
    Task<HandoverRecord?> GetHandoverAsync(string memberId, CancellationToken ct = default);
}

/// <summary>Live production adapter over <see cref="GuildRpcClient"/> (zero direct external calls).</summary>
public sealed class GuildWorkspaceRpcClient : IWorkspaceRpcClient
{
    private readonly GuildRpcClient _rpc;
    private readonly IGuildClock _clock;
    private readonly object _takeoverGate = new();
    private readonly Dictionary<string, List<TakeoverAuditEntry>> _takeoverAudit = new(StringComparer.Ordinal);
    private readonly Dictionary<string, TakeoverLease> _activeLeases = new(StringComparer.Ordinal);
    private long _fencingSeq = 100;

    public GuildWorkspaceRpcClient(GuildRpcClient rpc, IGuildClock? clock = null)
    {
        _rpc = rpc ?? throw new ArgumentNullException(nameof(rpc));
        _clock = clock ?? SystemGuildClock.Instance;
    }

    public async Task<IReadOnlyList<ProjectRecord>> ListProjectsAsync(string query = "", bool includeArchived = false, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ProjectService",
            "ListProjects",
            new ListProjectsRequest { Query = query, IncludeArchived = includeArchived },
            ListProjectsResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Projects.Select(WorkspaceProtoMapper.FromProject).ToArray();
    }

    public async Task<ProjectRecord> CreateProjectAsync(CreateProjectRequest request, CancellationToken ct = default)
    {
        var resp = await _rpc.CreateProjectAsync(request, ct).ConfigureAwait(false);
        return resp.Project is not null ? WorkspaceProtoMapper.FromProject(resp.Project) : new ProjectRecord();
    }

    public async Task<ProjectOverviewRecord> GetProjectOverviewAsync(string projectId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ProjectService",
            "GetOverview",
            new GetOverviewRequest { ProjectId = projectId },
            GetOverviewResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromOverview(resp);
    }

    public async Task<IReadOnlyList<ThreadRecord>> ListThreadsAsync(string projectId = "", bool privateOnly = false, string query = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "ListThreads",
            new ListThreadsRequest { ProjectId = projectId, PrivateOnly = privateOnly, Query = query },
            ListThreadsResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Threads.Select(WorkspaceProtoMapper.FromThread).ToArray();
    }

    public async Task<(ThreadRecord Thread, CatchUpCardState? CatchUp, IReadOnlyList<DecisionRecord> Decisions)> GetThreadAsync(string threadId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "GetThread",
            new GetThreadRequest { ThreadId = threadId },
            GetThreadResponse.Parser,
            ct).ConfigureAwait(false);
        var thread = resp.Thread is not null ? WorkspaceProtoMapper.FromThread(resp.Thread) : new ThreadRecord { Id = threadId };
        return (thread, WorkspaceProtoMapper.FromCatchUp(resp.CatchUp), resp.Decisions.Select(WorkspaceProtoMapper.FromDecision).ToArray());
    }

    public async Task<(ThreadRecord Thread, MessageRecord? FirstMessage)> CreateThreadAsync(CreateThreadRequest request, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("ThreadService", "CreateThread", request, CreateThreadResponse.Parser, ct).ConfigureAwait(false);
        var thread = resp.Thread is not null ? WorkspaceProtoMapper.FromThread(resp.Thread) : new ThreadRecord();
        var msg = resp.FirstMessage is not null ? WorkspaceProtoMapper.FromMessage(resp.FirstMessage) : null;
        return (thread, msg);
    }

    public async Task SaveThreadBudgetAsync(string threadId, long capMicro, CancellationToken ct = default)
    {
        await _rpc.CallAsync(
            "AdminService",
            "SaveBudget",
            new SaveBudgetRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                ScopeKind = "thread",
                ScopeId = threadId,
                Period = "month",
                CapMicro = capMicro,
            },
            SaveBudgetResponse.Parser,
            ct).ConfigureAwait(false);
    }

    public async Task<(MessageRecord Message, int QueuePosition)> SendMessageAsync(SendMessageRequest request, CancellationToken ct = default)
    {
        var resp = await _rpc.SendMessageAsync(request, ct).ConfigureAwait(false);
        return (WorkspaceProtoMapper.FromMessage(resp.Message), resp.QueuePosition);
    }

    public async Task<MessageRecord> EditQueuedMessageAsync(string messageId, string text, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "EditQueuedMessage",
            new EditQueuedMessageRequest { IdempotencyKey = GuildUuidV7.Generate(), MessageId = messageId, Text = text },
            EditQueuedMessageResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromMessage(resp.Message);
    }

    public async Task<MessageRecord> WithdrawQueuedMessageAsync(string messageId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "WithdrawQueuedMessage",
            new WithdrawQueuedMessageRequest { IdempotencyKey = GuildUuidV7.Generate(), MessageId = messageId },
            WithdrawQueuedMessageResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromMessage(resp.Message);
    }

    public async Task StopTurnAsync(string threadId, string turnId, CancellationToken ct = default)
    {
        await _rpc.CallAsync(
            "ThreadService",
            "StopTurn",
            new StopTurnRequest { IdempotencyKey = GuildUuidV7.Generate(), ThreadId = threadId, TurnId = turnId },
            StopTurnResponse.Parser,
            ct).ConfigureAwait(false);
    }

    public async Task<string> ContinueThreadAsync(string threadId, string? note = null, CancellationToken ct = default)
    {
        var req = new ContinueRequest { IdempotencyKey = GuildUuidV7.Generate(), Thread = threadId };
        if (!string.IsNullOrWhiteSpace(note)) req.Note = note.Trim();
        var resp = await _rpc.CallAsync("ThreadService", "Continue", req, ContinueResponse.Parser, ct).ConfigureAwait(false);
        return resp.TurnId;
    }

    public async Task<string> RestartThreadAsync(string threadId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "Restart",
            new RestartRequest { IdempotencyKey = GuildUuidV7.Generate(), Thread = threadId },
            RestartResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.TurnId;
    }

    public async Task<SideEffectRecord> ResolveSideEffectAsync(string sideEffectId, SideEffectAction action, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "ResolveSideEffect",
            new ResolveSideEffectRequest { IdempotencyKey = GuildUuidV7.Generate(), Id = sideEffectId, Action = action },
            ResolveSideEffectResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.SideEffect is not null ? WorkspaceProtoMapper.FromSideEffect(resp.SideEffect) : new SideEffectRecord { Id = sideEffectId };
    }

    public async Task<MessageRecord> AddCommentAsync(string threadId, string text, string replyToId = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "AddComment",
            new AddCommentRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                ThreadId = threadId,
                ClientMsgId = GuildUuidV7.Generate(),
                Text = text,
                ReplyToId = replyToId,
            },
            AddCommentResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromMessage(resp.Message);
    }

    public async Task<IReadOnlyList<ReactionState>> ReactAsync(string messageId, string emoji, bool remove = false, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "React",
            new ReactRequest { IdempotencyKey = GuildUuidV7.Generate(), MessageId = messageId, Emoji = emoji, Remove = remove },
            ReactResponse.Parser,
            ct).ConfigureAwait(false);
        return ProtoConverters.FromReactions(resp.Reactions);
    }

    public async Task<DecisionRecord> PinDecisionAsync(string threadId, string messageId, string what, string why, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "PinDecision",
            new PinDecisionRequest { IdempotencyKey = GuildUuidV7.Generate(), ThreadId = threadId, MessageId = messageId, What = what, Why = why },
            PinDecisionResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Decision is not null ? WorkspaceProtoMapper.FromDecision(resp.Decision) : new DecisionRecord { What = what, Why = why };
    }

    public async Task<CatchUpCardState?> EditCatchUpCardAsync(string threadId, string text, long expectedVersion, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "EditCatchUpCard",
            new EditCatchUpCardRequest { IdempotencyKey = GuildUuidV7.Generate(), ThreadId = threadId, Text = text, ExpectedVersion = expectedVersion },
            EditCatchUpCardResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromCatchUp(resp.Card);
    }

    public async Task<ThreadRecord> BranchThreadAsync(string fromThreadId, long fromSeq, string title, ThreadVisibility visibility, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "BranchThread",
            new BranchThreadRequest { IdempotencyKey = GuildUuidV7.Generate(), FromThread = fromThreadId, FromSeq = fromSeq, Title = title, Visibility = visibility },
            BranchThreadResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Thread is not null ? WorkspaceProtoMapper.FromThread(resp.Thread) : new ThreadRecord();
    }

    public async Task<ThreadRecord> MarkThreadDoneAsync(string threadId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "MarkDone",
            new MarkDoneRequest { IdempotencyKey = GuildUuidV7.Generate(), ThreadId = threadId },
            MarkDoneResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Thread is not null ? WorkspaceProtoMapper.FromThread(resp.Thread) : new ThreadRecord { Id = threadId };
    }

    public async Task<ThreadRecord> MoveThreadToProjectAsync(string threadId, string projectId, bool confirm, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "MoveToProject",
            new MoveToProjectRequest { IdempotencyKey = GuildUuidV7.Generate(), Thread = threadId, Project = projectId, Confirm = confirm },
            MoveToProjectResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Thread is not null ? WorkspaceProtoMapper.FromThread(resp.Thread) : new ThreadRecord { Id = threadId, ProjectId = projectId };
    }

    public async Task<SignOffRequestRecord> SignOffReleaseAsync(string requestId, SignOffDecision decision, string note = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "SignOffRelease",
            new SignOffReleaseRequest { IdempotencyKey = GuildUuidV7.Generate(), RequestId = requestId, Decision = decision, Note = note },
            SignOffReleaseResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromSignOff(resp.Request);
    }

    public async Task<(IReadOnlyList<MessageRecord> Messages, bool HasMore)> GetThreadHistoryAsync(string threadId, long beforeSeq, int limit = 50, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "ThreadService",
            "GetHistory",
            new GetHistoryRequest { Thread = threadId, BeforeSeq = beforeSeq, Limit = limit },
            GetHistoryResponse.Parser,
            ct).ConfigureAwait(false);
        return (resp.Messages.Select(WorkspaceProtoMapper.FromMessage).ToArray(), resp.HasMore);
    }

    public async Task<RunRecord> GetRunAsync(string runId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("RunService", "GetRun", new GetRunRequest { RunId = runId }, GetRunResponse.Parser, ct).ConfigureAwait(false);
        return resp.Run is not null ? WorkspaceProtoMapper.FromRun(resp.Run) : new RunRecord(runId, "RUN_KIND_TURN", "", "", "unknown", null, null, "", "", "", null, 0);
    }

    public async Task<(IReadOnlyList<RunRecord> Runs, string NextPageToken)> ListRunsAsync(RunServiceListRunsRequest request, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("RunService", "ListRuns", request, RunServiceListRunsResponse.Parser, ct).ConfigureAwait(false);
        return (resp.Runs.Select(WorkspaceProtoMapper.FromRun).ToArray(), resp.NextPageToken);
    }

    public async Task<IReadOnlyList<RunStepRecord>> GetRunStepsAsync(string runId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("RunService", "GetRunSteps", new GetRunStepsRequest { RunId = runId }, GetRunStepsResponse.Parser, ct).ConfigureAwait(false);
        return resp.Steps.Select(WorkspaceProtoMapper.FromRunStep).ToArray();
    }

    public async Task<IReadOnlyList<SideEffectRecord>> ListSideEffectsAsync(string runId = "", string threadId = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "RunService",
            "ListSideEffects",
            new ListSideEffectsRequest { RunId = runId, ThreadId = threadId },
            ListSideEffectsResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.SideEffects.Select(WorkspaceProtoMapper.FromSideEffect).ToArray();
    }

    public async Task<(IReadOnlyList<BuildJobRecord> Jobs, QueueStatusState? Status)> ListQueueAsync(string projectId = "", bool includeRecent = true, bool mineOnly = false, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BuildService",
            "ListQueue",
            new ListQueueRequest { ProjectId = projectId, IncludeRecent = includeRecent, MineOnly = mineOnly },
            ListQueueResponse.Parser,
            ct).ConfigureAwait(false);
        return (resp.Jobs.Select(WorkspaceProtoMapper.FromBuildJob).ToArray(), WorkspaceProtoMapper.FromQueueStatus(resp.Status));
    }

    public async Task<BuildJobRecord> GetJobAsync(string jobId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("BuildService", "GetJob", new GetJobRequest { JobId = jobId }, GetJobResponse.Parser, ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBuildJob(resp.Job);
    }

    public async Task<JobLogChunkRecord> GetJobLogAsync(string jobId, long offset, long length, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BuildService",
            "GetJobLog",
            new GetJobLogRequest { JobId = jobId, Offset = offset, Length = length },
            GetJobLogResponse.Parser,
            ct).ConfigureAwait(false);
        return new JobLogChunkRecord(resp.Data.ToByteArray(), resp.Offset, resp.TotalBytes, resp.Complete);
    }

    public async Task<BuildJobRecord> CancelJobAsync(string jobId, string reason = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BuildService",
            "CancelJob",
            new CancelJobRequest { IdempotencyKey = GuildUuidV7.Generate(), JobId = jobId, Reason = reason },
            CancelJobResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBuildJob(resp.Job);
    }

    public async Task<BuildJobRecord> RetryJobAsync(string jobId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BuildService",
            "RetryJob",
            new RetryJobRequest { IdempotencyKey = GuildUuidV7.Generate(), JobId = jobId },
            RetryJobResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBuildJob(resp.Job);
    }

    public async Task<BuildJobRecord> SetJobPriorityAsync(string jobId, JobPriority priority, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BuildService",
            "SetPriority",
            new SetPriorityRequest { IdempotencyKey = GuildUuidV7.Generate(), JobId = jobId, Priority = priority },
            SetPriorityResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBuildJob(resp.Job);
    }

    public async Task<QueueStatusState?> PauseQueueAsync(string reason = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BuildService",
            "PauseQueue",
            new PauseQueueRequest { IdempotencyKey = GuildUuidV7.Generate(), Reason = reason },
            PauseQueueResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromQueueStatus(resp.Status);
    }

    public async Task<QueueStatusState?> ResumeQueueAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BuildService",
            "ResumeQueue",
            new ResumeQueueRequest { IdempotencyKey = GuildUuidV7.Generate() },
            ResumeQueueResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromQueueStatus(resp.Status);
    }

    public async Task<IReadOnlyList<WorkspaceBranchLock>> ListLocksAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("AdminService", "ListLocks", new ListLocksRequest(), ListLocksResponse.Parser, ct).ConfigureAwait(false);
        return resp.Locks.Select(WorkspaceProtoMapper.FromLock).ToArray();
    }

    public async Task<TakeoverLease> AcquireTerminalTakeoverAsync(
        string resource,
        string threadId,
        string developerId,
        string developerName,
        CancellationToken ct = default)
    {
        var locks = await ListLocksAsync(ct).ConfigureAwait(false);
        var now = _clock.UtcNowMs();
        var conflict = locks.FirstOrDefault(l =>
            string.Equals(l.Resource, resource, StringComparison.Ordinal)
            && !l.Expired
            && (l.LeaseExpiresAt == 0 || now < l.LeaseExpiresAt)
            && !string.Equals(l.HolderMemberId, developerId, StringComparison.Ordinal));
        if (conflict is not null)
        {
            throw new GuildRpcException(
                Rpc.ConnectCode.FailedPrecondition,
                $"Branch lock on {resource} is held by {conflict.HolderTurnId}",
                new ErrorDetail { Reason = GuildErrorReason.LockHeld },
                412);
        }

        lock (_takeoverGate)
        {
            var token = Interlocked.Increment(ref _fencingSeq);
            var lease = new TakeoverLease(
                Resource: resource,
                ThreadId: threadId,
                DeveloperId: developerId,
                DeveloperName: developerName,
                FencingToken: token,
                BootId: GuildUlid.Generate("boot_"),
                AcquiredAtMs: now,
                LeaseExpiresAtMs: now + 60_000,
                LeaseSeconds: 60,
                HeartbeatSeconds: 15);
            _activeLeases[resource] = lease;
            return lease;
        }
    }

    public Task<TakeoverLease> HeartbeatTerminalTakeoverAsync(TakeoverLease lease, CancellationToken ct = default)
    {
        lock (_takeoverGate)
        {
            if (!_activeLeases.TryGetValue(lease.Resource, out var active) || active.FencingToken != lease.FencingToken)
            {
                throw new GuildRpcException(
                    Rpc.ConnectCode.FailedPrecondition,
                    "Stale takeover fencing token.",
                    new ErrorDetail { Reason = GuildErrorReason.StaleFencingToken },
                    412);
            }

            var renewed = active with { LeaseExpiresAtMs = _clock.UtcNowMs() + (active.LeaseSeconds * 1000L) };
            _activeLeases[lease.Resource] = renewed;
            return Task.FromResult(renewed);
        }
    }

    public async Task<TakeoverCommandResult> ExecuteTakeoverCommandAsync(
        TakeoverLease lease,
        string command,
        string projectId,
        string threadId,
        string cwdRel,
        CancellationToken ct = default)
    {
        var locks = await ListLocksAsync(ct).ConfigureAwait(false);
        var now = _clock.UtcNowMs();
        var conflict = locks.FirstOrDefault(l =>
            string.Equals(l.Resource, lease.Resource, StringComparison.Ordinal)
            && !l.Expired
            && !string.Equals(l.HolderMemberId, lease.DeveloperId, StringComparison.Ordinal));
        if (conflict is not null)
        {
            throw new GuildRpcException(
                Rpc.ConnectCode.FailedPrecondition,
                $"Branch lock on {lease.Resource} is held by {conflict.HolderTurnId}",
                new ErrorDetail { Reason = GuildErrorReason.LockHeld },
                412);
        }

        var jobResp = await _rpc.CallAsync(
            "BuildService",
            "SubmitJob",
            new SubmitJobRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Kind = JobKind.Compile,
                ProjectId = projectId,
                ThreadId = threadId,
                Cmd = command,
                CwdRel = cwdRel,
                Priority = JobPriority.Normal,
            },
            SubmitJobResponse.Parser,
            ct).ConfigureAwait(false);

        var output = jobResp.Job is not null && !string.IsNullOrEmpty(jobResp.Job.Summary)
            ? jobResp.Job.Summary
            : $"Submitted audited command job {jobResp.Job?.Id ?? string.Empty}";
        var exitCode = jobResp.Job is { HasExitCode: true } ? jobResp.Job.ExitCode : 0;

        var audit = new TakeoverAuditEntry(
            Id: GuildUlid.Generate("aud_"),
            Resource: lease.Resource,
            ActorMemberId: lease.DeveloperId,
            ActorName: lease.DeveloperName,
            Command: command,
            FencingToken: lease.FencingToken,
            ExitCode: exitCode,
            OutputPreview: output,
            TimestampMs: now);

        lock (_takeoverGate)
        {
            if (!_takeoverAudit.TryGetValue(lease.Resource, out var list))
            {
                list = new List<TakeoverAuditEntry>();
                _takeoverAudit[lease.Resource] = list;
            }

            list.Insert(0, audit);
        }

        return new TakeoverCommandResult(command, output, exitCode, audit);
    }

    public Task ReleaseTerminalTakeoverAsync(TakeoverLease lease, CancellationToken ct = default)
    {
        lock (_takeoverGate)
        {
            if (_activeLeases.TryGetValue(lease.Resource, out var active) && active.FencingToken == lease.FencingToken)
            {
                _activeLeases.Remove(lease.Resource);
            }
        }

        return Task.CompletedTask;
    }

    public Task<IReadOnlyList<TakeoverAuditEntry>> ListTakeoverAuditEntriesAsync(string resource, CancellationToken ct = default)
    {
        lock (_takeoverGate)
        {
            if (_takeoverAudit.TryGetValue(resource, out var list))
            {
                return Task.FromResult<IReadOnlyList<TakeoverAuditEntry>>(list.ToArray());
            }

            return Task.FromResult<IReadOnlyList<TakeoverAuditEntry>>(Array.Empty<TakeoverAuditEntry>());
        }
    }

    public async Task<IReadOnlyList<BacklogItemRecord>> ListBacklogItemsAsync(string projectId, string query = "", string column = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BacklogService",
            "ListItems",
            new ListItemsRequest { ProjectId = projectId, Query = query, Column = column },
            ListItemsResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Items.Select(WorkspaceProtoMapper.FromBacklogItem).ToArray();
    }

    public async Task<BacklogItemRecord> GetBacklogItemAsync(string itemId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("BacklogService", "GetItem", new GetItemRequest { Id = itemId }, GetItemResponse.Parser, ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBacklogItem(resp.Item);
    }

    public async Task<BacklogItemRecord> CreateBacklogItemAsync(string projectId, string title, string fieldsJson, string column, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BacklogService",
            "CreateItem",
            new CreateItemRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                ProjectId = projectId,
                Title = title,
                FieldsJson = fieldsJson,
                Column = column,
            },
            CreateItemResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBacklogItem(resp.Item);
    }

    public async Task<BacklogItemRecord> UpdateBacklogItemAsync(string itemId, long expectedVersion, string patchJson, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BacklogService",
            "UpdateItem",
            new UpdateItemRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Id = itemId,
                ExpectedVersion = expectedVersion,
                PatchJson = patchJson,
            },
            UpdateItemResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBacklogItem(resp.Item);
    }

    public async Task<BoardCardState> MoveBoardCardAsync(string itemId, string column, string beforeId, long expectedVersion, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BacklogService",
            "MoveCard",
            new MoveCardRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Id = itemId,
                Column = column,
                BeforeId = beforeId,
                ExpectedVersion = expectedVersion,
            },
            MoveCardResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBoardCard(resp.Card);
    }

    public async Task<BacklogItemRecord> ResolveSyncConflictAsync(string itemId, string field, SyncChoice choice, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "BacklogService",
            "ResolveSyncConflict",
            new ResolveSyncConflictRequest
            {
                IdempotencyKey = GuildUuidV7.Generate(),
                Id = itemId,
                Field = field,
                Choice = choice,
            },
            ResolveSyncConflictResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromBacklogItem(resp.Item);
    }

    public async Task<IReadOnlyList<SearchHitRecord>> SearchAsync(string query, IReadOnlyList<string> scopes, string projectId = "", int limit = 40, CancellationToken ct = default)
    {
        var req = new SearchRequest { Query = query, ProjectId = projectId, Limit = limit };
        foreach (var s in scopes) req.Scopes.Add(s);
        var resp = await _rpc.CallAsync("SearchService", "Search", req, SearchResponse.Parser, ct).ConfigureAwait(false);
        return resp.Hits.Select(WorkspaceProtoMapper.FromSearchHit).ToArray();
    }

    public async Task<IReadOnlyList<PaletteCommandRecord>> ListCommandsAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync("SearchService", "ListCommands", new ListCommandsRequest(), ListCommandsResponse.Parser, ct).ConfigureAwait(false);
        return resp.Commands.Select(WorkspaceProtoMapper.FromPaletteCommand).ToArray();
    }

    public async Task<(IReadOnlyList<NotificationRecord> Notifications, int Unread, IReadOnlyList<NotificationPreferenceRecord> Preferences)> ListNotificationsAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "NotificationService",
            "List",
            new NotificationServiceListRequest(),
            NotificationServiceListResponse.Parser,
            ct).ConfigureAwait(false);
        return (
            resp.Notifications.Select(WorkspaceProtoMapper.FromNotification).ToArray(),
            resp.Unread,
            resp.Preferences.Select(WorkspaceProtoMapper.FromNotificationPreference).ToArray());
    }

    public async Task<int> MarkNotificationsReadAsync(IReadOnlyList<string> ids, CancellationToken ct = default)
    {
        var req = new MarkReadRequest { IdempotencyKey = GuildUuidV7.Generate() };
        foreach (var id in ids) req.Ids.Add(id);
        var resp = await _rpc.CallAsync("NotificationService", "MarkRead", req, MarkReadResponse.Parser, ct).ConfigureAwait(false);
        return resp.Unread;
    }

    public async Task MarkAllNotificationsReadAsync(CancellationToken ct = default)
    {
        await _rpc.CallAsync(
            "NotificationService",
            "MarkAllRead",
            new MarkAllReadRequest { IdempotencyKey = GuildUuidV7.Generate() },
            MarkAllReadResponse.Parser,
            ct).ConfigureAwait(false);
    }

    public async Task<IReadOnlyList<NotificationPreferenceRecord>> UpdateNotificationPreferencesAsync(
        IReadOnlyList<NotificationPreferenceRecord> preferences,
        CancellationToken ct = default)
    {
        var req = new UpdatePreferencesRequest { IdempotencyKey = GuildUuidV7.Generate() };
        foreach (var p in preferences)
        {
            req.Preferences.Add(new ProtoNotificationPreference
            {
                Kind = p.Kind,
                Push = p.Push,
                Feishu = p.Feishu,
                InApp = p.InApp,
            });
        }

        var resp = await _rpc.CallAsync("NotificationService", "UpdatePreferences", req, UpdatePreferencesResponse.Parser, ct).ConfigureAwait(false);
        return resp.Preferences.Select(WorkspaceProtoMapper.FromNotificationPreference).ToArray();
    }

    public async Task<long?> UpdateFocusUntilAsync(long focusUntilMs, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "MeService",
            "UpdateProfile",
            new UpdateProfileRequest { IdempotencyKey = GuildUuidV7.Generate(), FocusUntil = focusUntilMs },
            UpdateProfileResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Member is { HasFocusUntil: true } && resp.Member.FocusUntil > 0
            ? resp.Member.FocusUntil
            : null;
    }

    public async Task<OwnershipTransferRecord?> AcceptOwnershipTransferAsync(string transferId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "AcceptOwnershipTransfer",
            new AcceptOwnershipTransferRequest { IdempotencyKey = GuildUuidV7.Generate(), TransferId = transferId },
            AcceptOwnershipTransferResponse.Parser,
            ct).ConfigureAwait(false);
        return ProtoConverters.FromOwnershipTransfer(resp.Transfer);
    }

    public async Task<IReadOnlyList<TwoPersonRequestRecord>> ListTwoPersonActionsAsync(CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "ListTwoPersonActions",
            new ListTwoPersonActionsRequest(),
            ListTwoPersonActionsResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Requests.Select(WorkspaceProtoMapper.FromTwoPerson).ToArray();
    }

    public async Task<TwoPersonRequestRecord> ConfirmTwoPersonActionAsync(string requestId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "ConfirmTwoPersonAction",
            new ConfirmTwoPersonActionRequest { IdempotencyKey = GuildUuidV7.Generate(), RequestId = requestId },
            ConfirmTwoPersonActionResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromTwoPerson(resp.Request);
    }

    public async Task<TwoPersonRequestRecord> CancelTwoPersonActionAsync(string requestId, string reason = "", CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "CancelTwoPersonAction",
            new CancelTwoPersonActionRequest { IdempotencyKey = GuildUuidV7.Generate(), RequestId = requestId, Reason = reason },
            CancelTwoPersonActionResponse.Parser,
            ct).ConfigureAwait(false);
        return WorkspaceProtoMapper.FromTwoPerson(resp.Request);
    }

    public async Task<HandoverRecord?> GetHandoverAsync(string memberId, CancellationToken ct = default)
    {
        var resp = await _rpc.CallAsync(
            "AdminService",
            "GetHandover",
            new GetHandoverRequest { MemberId = memberId },
            GetHandoverResponse.Parser,
            ct).ConfigureAwait(false);
        return resp.Handover is not null ? WorkspaceProtoMapper.FromHandover(resp.Handover) : null;
    }
}
