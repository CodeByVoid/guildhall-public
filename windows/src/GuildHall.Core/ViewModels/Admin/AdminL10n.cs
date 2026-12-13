// Bilingual supplementary localization dictionary (en & zh-Hans), WP-180 role & permission
// catalog, and shared 4-state / audited-change primitives for Windows Admin, Phase 2 & Phase 3
// ViewModels (WP-156, WP-157, WP-184–WP-199, WP-221, WP-306, WP-320).
// Rules enforced by construction:
// - Locale ID is strictly "en" or "zh-Hans" (never legacy zh-CN, R22).
// - Zero hardcoded exclusive-window clock literals; always {start}, {end}, {countdown} (R12, R37).
// - Zero "Approve" button labels; uses "Confirm" / "确认", "Sign off" / "签署发布", etc.
// - Zero Q17 "until answered" banners (R38).
// - Zero budget.warn* / budget.banner* / budget.wait* text when a budget cap is null (R50).

using System.Globalization;
using GuildHall.Core.Core;
using GuildHall.Core.Gen.V1;
using GuildHall.Core.L10n;
using GuildHall.Core.Stores;

namespace GuildHall.Core.ViewModels.Admin;

/// <summary>Per-tab 4-state loading machine supporting >150 ms skeleton promotion (WP-187 step 9).</summary>
public enum AdminTabLoadStatus
{
    Idle,
    LoadingImmediate,
    LoadingSkeleton,
    Loaded,
    Error,
}

/// <summary>Snapshot of one tab's 4-state lifecycle.</summary>
public sealed record AdminTabLoadState(
    AdminTabLoadStatus Status,
    string SectionName = "",
    string ErrorReason = "",
    string ErrorDetails = "")
{
    public static readonly AdminTabLoadState Idle = new(AdminTabLoadStatus.Idle);
    public static readonly AdminTabLoadState LoadingImmediate = new(AdminTabLoadStatus.LoadingImmediate);
    public static readonly AdminTabLoadState LoadingSkeleton = new(AdminTabLoadStatus.LoadingSkeleton);
    public static readonly AdminTabLoadState Loaded = new(AdminTabLoadStatus.Loaded);

    public static AdminTabLoadState Error(string sectionName, string reason, string details)
        => new(AdminTabLoadStatus.Error, sectionName, reason, details);

    public bool IsLoading => Status is AdminTabLoadStatus.LoadingImmediate or AdminTabLoadStatus.LoadingSkeleton;
    public bool ShowsSkeleton => Status == AdminTabLoadStatus.LoadingSkeleton;
    public bool IsError => Status == AdminTabLoadStatus.Error;
}

/// <summary>Role set evaluated for the signed-in member (WP-180, R34).</summary>
public sealed record MemberRoleSet(
    bool IsOwner,
    bool IsSuperAdmin,
    bool IsAdmin,
    bool IsExecutive,
    bool IsReleaseManager,
    bool IsDeptLead,
    bool IsLead,
    bool IsDeveloper,
    bool IsBuilder)
{
    public bool CanViewSigningTab => IsReleaseManager || IsAdmin || IsSuperAdmin || IsOwner;
    public bool CanViewTeamDashboard => IsLead || IsDeptLead || IsExecutive || IsAdmin || IsSuperAdmin || IsOwner;
    public bool IsLeadOrHigher => IsLead || IsDeptLead || IsAdmin || IsSuperAdmin || IsOwner;
    public bool IsBuilderOrHigher => IsBuilder || IsDeveloper || IsLeadOrHigher;

    public static MemberRoleSet OwnerPreset() => new(
        IsOwner: true,
        IsSuperAdmin: true,
        IsAdmin: true,
        IsExecutive: false,
        IsReleaseManager: true,
        IsDeptLead: true,
        IsLead: true,
        IsDeveloper: true,
        IsBuilder: true);

    public static MemberRoleSet SuperAdminPreset() => new(
        IsOwner: false,
        IsSuperAdmin: true,
        IsAdmin: true,
        IsExecutive: false,
        IsReleaseManager: false,
        IsDeptLead: true,
        IsLead: true,
        IsDeveloper: true,
        IsBuilder: true);

    public static MemberRoleSet AdminPreset() => new(
        IsOwner: false,
        IsSuperAdmin: false,
        IsAdmin: true,
        IsExecutive: false,
        IsReleaseManager: false,
        IsDeptLead: true,
        IsLead: true,
        IsDeveloper: true,
        IsBuilder: true);

    public static MemberRoleSet ReleaseManagerPreset() => new(
        IsOwner: false,
        IsSuperAdmin: false,
        IsAdmin: false,
        IsExecutive: false,
        IsReleaseManager: true,
        IsDeptLead: false,
        IsLead: false,
        IsDeveloper: true,
        IsBuilder: true);

    public static MemberRoleSet LeadPreset() => new(
        IsOwner: false,
        IsSuperAdmin: false,
        IsAdmin: false,
        IsExecutive: false,
        IsReleaseManager: false,
        IsDeptLead: false,
        IsLead: true,
        IsDeveloper: true,
        IsBuilder: true);

    public static MemberRoleSet DeveloperPreset() => new(
        IsOwner: false,
        IsSuperAdmin: false,
        IsAdmin: false,
        IsExecutive: false,
        IsReleaseManager: false,
        IsDeptLead: false,
        IsLead: false,
        IsDeveloper: true,
        IsBuilder: true);

    public static MemberRoleSet MemberOnlyPreset() => new(
        IsOwner: false,
        IsSuperAdmin: false,
        IsAdmin: false,
        IsExecutive: false,
        IsReleaseManager: false,
        IsDeptLead: false,
        IsLead: false,
        IsDeveloper: false,
        IsBuilder: false);

    public static MemberRoleSet FromRoles(IEnumerable<Role> roles, bool isOwner)
    {
        var set = new HashSet<Role>(roles);
        var super = isOwner || set.Contains(Role.SuperAdmin);
        var admin = super || set.Contains(Role.Admin);
        var exec = set.Contains(Role.Executive);
        var rm = isOwner || set.Contains(Role.ReleaseManager);
        var deptLead = admin || set.Contains(Role.DeptLead);
        var lead = deptLead || set.Contains(Role.Lead);
        var dev = lead || set.Contains(Role.Developer);
        var builder = dev || set.Contains(Role.Builder);
        return new MemberRoleSet(isOwner, super, admin, exec, rm, deptLead, lead, dev, builder);
    }

    public static MemberRoleSet FromProtoRoleNames(IEnumerable<string> roleNames, bool isOwner)
    {
        var parsed = roleNames.Select(WP180PermissionCatalog.RoleFromName);
        return FromRoles(parsed, isOwner);
    }
}

/// <summary>One permission row in the WP-180 "Who can do what" matrix.</summary>
public sealed record PermissionMetadata(
    string PermissionId,
    string NameEn,
    string NameZh,
    string? ShorthandAlias = null)
{
    public string PlainName(GuildLocale locale) => locale == GuildLocale.ZhHans ? NameZh : NameEn;
}

/// <summary>Complete WP-180 permission catalog (57 entries matching backend/internal/policy/permissions.go).</summary>
public static class WP180PermissionCatalog
{
    public static readonly IReadOnlyList<PermissionMetadata> All = new PermissionMetadata[]
    {
        new("thread.ask_shared", "Ask & participate in shared threads", "参与共享线程提问与协作", "thread.ask"),
        new("thread.private", "Create and read own private threads", "创建与阅读自己的私有线程"),
        new("self.settings", "Manage own settings and devices", "管理个人设置与设备"),
        new("automation.manage", "Create and edit project automations", "创建与编辑项目自动化", "automation.edit"),
        new("turn.build_mode", "Run coding turns in Build mode", "以构建模式运行编码轮次", "thread.build"),
        new("terminal.takeover", "Take over workspace terminal under branch lock", "在分支锁下接管工作区终端"),
        new("build.request", "Submit build and test jobs", "提交构建与测试任务"),
        new("project.members", "Manage project members", "管理项目成员", "project.members.edit"),
        new("project.approve", "Decide project-level requests", "处理项目级确认事项"),
        new("automation.approve_l0_l2", "Confirm L0–L2 department automations", "确认 L0–L2 部门自动化", "approval.l0_l2"),
        new("usage.project", "View project usage and spend", "查看项目用量与消耗"),
        new("budget.project", "View and set project budgets", "查看与设置项目预算"),
        new("dashboard.team", "View Team Today dashboard", "查看团队今日仪表盘"),
        new("redline.approve", "Decide red-line requests in Feishu", "在飞书中处理红线事项"),
        new("release.sign_off", "Sign off releases", "签署发布", "release.signoff"),
        new("release", "Run signed release builds", "运行签名发布构建", "build.release"),
        new("upload", "Upload builds to store channels", "上传构建至应用商店渠道", "build.upload"),
        new("signing.maintenance", "Start two-person signing maintenance", "发起双人复核签名维护"),
        new("devinfo.screen", "View Developer info and signing tab", "查看开发者信息与签名页面"),
        new("devinfo.accounts", "Edit and confirm developer accounts", "编辑与确认开发者账号", "devinfo.maintain"),
        new("devinfo.use_latest_pin", "Advance pinned devinfo commit", "更新固定的 devinfo 提交"),
        new("devinfo.recipients", "Manage devinfo age recipients", "管理 devinfo age 接收方"),
        new("build.counter.set", "Update build number counters", "更新构建号计数器"),
        new("hub.view", "View Hub and operations status", "查看中枢与运维状态"),
        new("hub.operate", "Operate hub, queue, nodes, and cleanup", "运维中枢、构建队列、节点与清理", "admin.hub"),
        new("heavy.run_now", "Open heavy-job window immediately", "立即开启重型任务窗口"),
        new("killswitch.toggle", "Toggle kill switch", "切换紧急熔断开关"),
        new("killswitch.release_all", "Release global kill switch (scope all)", "解除全局范围紧急熔断开关", "kill_switch.release_all"),
        new("alert.manage", "Acknowledge, assign, and resolve alerts", "确认、指派与解决告警"),
        new("onduty.manage", "Configure on-duty roster", "配置值班表"),
        new("people.manage", "Provision, edit, and deactivate members", "开通、编辑与停用成员", "admin.people"),
        new("people.manage_admins", "Deactivate admins or super_admins", "停用管理员或超级管理员"),
        new("handover.resolve", "Reassign or close handover items", "转交或关闭交接事项"),
        new("handover.waive", "Waive handover items (audited)", "豁免交接事项（写入审计）"),
        new("role.grant_project", "Grant project roles (builder, developer)", "授予项目角色（搭建者、开发者）", "role.grant.developer"),
        new("role.grant_lead", "Grant lead, department lead, and release manager", "授予项目负责人、部门负责人与发布负责人", "role.grant.lead"),
        new("role.grant_admin", "Grant admin and executive roles", "授予管理员与高管角色", "role.grant.admin"),
        new("role.grant_super_admin", "Initiate two-person super_admin grant", "发起双人复核超级管理员授权", "role.grant.super_admin"),
        new("two_person.confirm", "Confirm two-person actions as second person", "作为第二人确认双人复核操作"),
        new("policy.settings", "Edit hub policy settings", "编辑中枢策略设置"),
        new("policy.rules", "Edit policy YAML rules", "编辑策略 YAML 规则"),
        new("providers.manage", "Manage model providers and bindings", "管理模型服务商与模型绑定"),
        new("org.delete", "Delete an organization (two-person)", "删除组织（双人复核）"),
        new("node.manage", "Add, drain, and revoke build nodes", "添加、排空与撤销构建节点"),
        new("node.trusted_signing", "Mark a build node as trusted for signing", "将构建节点标记为可信签名节点"),
        new("storage.targets", "Configure archive remote and backup targets", "配置归档远程与备份目标"),
        new("storage.credentials", "Replace archive or backup credentials (two-person)", "替换归档或备份凭据（双人复核）"),
        new("hub.identity", "Rotate hub age identity (two-person)", "轮换中枢 age 密钥身份（双人复核）"),
        new("privacy.publish", "Publish new privacy notice version", "发布新版隐私说明"),
        new("diagnostics.all", "Inspect team crash diagnostics and hub logs", "查看全员崩溃诊断与中枢日志"),
        new("audit.read", "Query and export the immutable audit log", "查询与导出不可变审计日志"),
        new("ownership.transfer", "Transfer hub ownership (owner only)", "转移中枢所有权（仅限所有者）"),
        new("breakglass", "Use offline break-glass recovery", "使用离线应急恢复"),
        new("private.read_others", "Read another member's private thread (hard-denied)", "阅读他人私有线程（永久禁止）"),
        new("audit.disable", "Disable audit logging (hard-denied)", "关闭审计日志（永久禁止）"),
        new("audit.delete", "Delete audit rows (hard-denied)", "删除审计记录（永久禁止）"),
        new("two_person.self_confirm", "Confirm own two-person request (hard-denied)", "确认自己发起的双人复核（永久禁止）"),
    };

    private static readonly Dictionary<string, PermissionMetadata> ById =
        All.ToDictionary(static p => p.PermissionId, StringComparer.Ordinal);

    public static string CanonicalPermissionId(string raw)
    {
        var key = (raw ?? string.Empty).Trim();
        return key switch
        {
            "thread.ask" or "read.all_shared" => "thread.ask_shared",
            "thread.build" => "turn.build_mode",
            "automation.edit" => "automation.manage",
            "project.members.edit" => "project.members",
            "approval.l0_l2" => "automation.approve_l0_l2",
            "release.signoff" => "release.sign_off",
            "build.release" => "release",
            "build.upload" => "upload",
            "devinfo.maintain" => "devinfo.accounts",
            "admin.hub" => "hub.operate",
            "admin.people" => "people.manage",
            "kill_switch.release_all" => "killswitch.release_all",
            "role.grant.builder" or "role.grant.developer" => "role.grant_project",
            "role.grant.lead" or "role.grant.dept_lead" or "role.grant.release_manager" => "role.grant_lead",
            "role.grant.admin" or "role.grant.executive" => "role.grant_admin",
            "role.grant.super_admin" => "role.grant_super_admin",
            _ => key,
        };
    }

    public static PermissionMetadata GetMetadata(string permissionId)
    {
        var canon = CanonicalPermissionId(permissionId);
        return ById.TryGetValue(canon, out var meta) ? meta : new PermissionMetadata(canon, canon, canon);
    }

    /// <summary>Strict WP-180 role grant ceiling: admin is NEVER offered admin, executive, or super_admin.</summary>
    public static IReadOnlyList<Role> GrantableRoles(MemberRoleSet actorRoles)
    {
        ArgumentNullException.ThrowIfNull(actorRoles);
        if (actorRoles.IsSuperAdmin)
        {
            return new[]
            {
                Role.Builder, Role.Developer, Role.Lead, Role.DeptLead,
                Role.ReleaseManager, Role.Admin, Role.Executive, Role.SuperAdmin,
            };
        }

        if (actorRoles.IsAdmin)
        {
            return new[]
            {
                Role.Builder, Role.Developer, Role.Lead, Role.DeptLead, Role.ReleaseManager,
            };
        }

        if (actorRoles.IsLeadOrHigher)
        {
            return new[] { Role.Builder, Role.Developer };
        }

        return Array.Empty<Role>();
    }

    public static string ScopeKindFor(Role role) => role switch
    {
        Role.Builder or Role.Developer or Role.Lead => "project",
        Role.DeptLead => "department",
        _ => "all",
    };

    public static string RoleSlug(Role role) => role switch
    {
        Role.SuperAdmin => "super_admin",
        Role.Admin => "admin",
        Role.Executive => "executive",
        Role.ReleaseManager => "release_manager",
        Role.Lead => "lead",
        Role.DeptLead => "dept_lead",
        Role.Developer => "developer",
        Role.Builder => "builder",
        _ => "member",
    };

    public static string RoleTitleKey(Role role) => $"role.{RoleSlug(role)}";

    public static Role RoleFromName(string? name)
    {
        var normalized = (name ?? string.Empty).Trim().ToLowerInvariant();
        return normalized switch
        {
            "role_super_admin" or "super_admin" or "superadmin" => Role.SuperAdmin,
            "role_admin" or "admin" => Role.Admin,
            "role_executive" or "executive" => Role.Executive,
            "role_release_manager" or "release_manager" or "releasemanager" => Role.ReleaseManager,
            "role_dept_lead" or "dept_lead" or "deptlead" => Role.DeptLead,
            "role_lead" or "lead" => Role.Lead,
            "role_developer" or "developer" => Role.Developer,
            "role_builder" or "builder" => Role.Builder,
            "role_member" or "member" => Role.Member,
            _ => Role.Unspecified,
        };
    }

    public static bool IsHardDenied(string permissionId) => CanonicalPermissionId(permissionId) is
        "private.read_others" or "audit.disable" or "audit.delete" or "two_person.self_confirm";
}

/// <summary>Bilingual (en + zh-Hans) localization helper extending <see cref="GuildL10n.Shared"/>.</summary>
public static class AdminL10n
{
    private static readonly IReadOnlyDictionary<string, (string En, string ZhHans)> ExtraStrings =
        new Dictionary<string, (string, string)>(StringComparer.Ordinal)
        {
            // Shared Admin / States / Actions
            ["win.admin.readOnlyTooltip"] = ("Admins only", "仅限管理员"),
            ["win.admin.error"] = ("Could not load {section}: {reason}", "无法加载{section}：{reason}"),
            ["win.admin.stillLoading"] = ("still loading", "加载中"),
            ["win.admin.confirm"] = ("Confirm", "确认"),
            ["win.admin.cancel"] = ("Cancel", "取消"),
            ["win.admin.save"] = ("Save", "保存"),
            ["win.admin.delete"] = ("Delete", "删除"),
            ["win.admin.deleteAll"] = ("Delete all", "全部删除"),
            ["win.admin.copy"] = ("Copy", "复制"),
            ["win.admin.copyCsv"] = ("Copy as CSV", "复制为 CSV"),
            ["win.admin.exportCsv"] = ("Export CSV", "导出 CSV"),
            ["win.admin.exportJson"] = ("Export JSON", "导出 JSON"),
            ["win.admin.refresh"] = ("Refresh", "刷新"),
            ["win.admin.retry"] = ("Retry", "重试"),
            ["win.admin.runNow"] = ("Run now", "立即运行"),
            ["win.admin.searchPlaceholder"] = ("Search alerts, jobs, nodes, targets…", "搜索告警、任务、节点、目标…"),
            ["win.admin.noResults"] = ("No matches found.", "未找到匹配项。"),

            // P17 Settings
            ["win.settings.appearance"] = ("Appearance", "外观"),
            ["win.settings.theme.system"] = ("System", "跟随系统"),
            ["win.settings.theme.light"] = ("Light", "浅色"),
            ["win.settings.theme.dark"] = ("Dark", "深色"),
            ["win.settings.devices"] = ("Signed-in devices", "已登录设备"),
            ["win.settings.devices.revoke"] = ("Sign out device", "退出该设备"),
            ["win.settings.signing.cardTitle"] = ("Signing", "签名"),
            ["win.settings.signing.cardSubtitle"] = ("Developer accounts, Windows signing provider, and devinfo maintenance live in P19 › Developer info and signing.", "开发者账号、Windows 签名方式和 devinfo 维护位于 P19 › 开发者信息与签名。"),
            ["win.settings.signing.open"] = ("Open Developer info and signing", "打开开发者信息与签名"),
            ["win.settings.privacy.section"] = ("Privacy and diagnostics", "隐私与诊断"),
            ["win.settings.diag.switch"] = ("Send crash reports", "发送崩溃报告"),
            ["win.settings.diag.helpLine"] = ("On by default. Reports contain only the app version, build number, platform, OS version, device class, stack trace, error code and time.", "默认开启。报告仅包含应用版本、构建号、平台、系统版本、设备类别、堆栈、错误码和时间。"),
            ["win.settings.diag.adminOff"] = ("Turned off for everyone by an admin.", "管理员已为所有人关闭。"),
            ["win.settings.diag.mineTitle"] = ("My diagnostics", "我的诊断数据"),
            ["win.settings.diag.mineEmpty"] = ("No crash reports from your devices.", "你的设备没有崩溃报告。"),
            ["win.settings.diag.deleteAllConfirm"] = ("Delete all {n} crash reports from the hub? This cannot be undone.", "从中枢删除全部 {n} 份崩溃报告？此操作无法撤销。"),

            // P18 Admin · Hub and operations
            ["win.p18.title"] = ("Hub and operations", "中枢与运维"),
            ["win.p18.tab.health"] = ("Health and alerts", "健康与告警"),
            ["win.p18.tab.queue"] = ("Queue and nodes", "队列与节点"),
            ["win.p18.tab.storage"] = ("Storage, archive and backups", "存储、归档与备份"),
            ["win.p18.tab.walls"] = ("Walls", "电视墙"),
            ["win.p18.tab.diagnostics"] = ("Diagnostics", "诊断"),
            ["win.p18.strip.memory.normal"] = ("Memory: Normal", "内存：正常"),
            ["win.p18.strip.memory.warn"] = ("Memory: Warn", "内存：警戒"),
            ["win.p18.strip.memory.critical"] = ("Memory: Critical", "内存：严重"),
            ["win.p18.strip.disk"] = ("Disk {pct}% ({diskClass})", "磁盘 {pct}%（{diskClass}）"),
            ["win.p18.strip.ups.mains"] = ("UPS: On mains", "UPS：市电供电"),
            ["win.p18.strip.ups.battery"] = ("UPS: On battery {pct}%", "UPS：电池供电 {pct}%"),
            ["win.p18.strip.ups.draining"] = ("UPS: Draining", "UPS：正在排空"),
            ["win.p18.strip.ups.none"] = ("UPS: Not detected", "UPS：未检测到"),
            ["win.p18.strip.onDutyName"] = ("On duty: {name}", "值班：{name}"),
            ["win.p18.strip.noRoster"] = ("No on-duty roster", "未设置值班表"),
            ["win.p18.alerts.empty"] = ("No alerts in this view.", "此视图中暂无告警。"),
            ["win.p18.alerts.ack"] = ("Acknowledge", "确认"),
            ["win.p18.alerts.assign"] = ("Assign", "指派"),
            ["win.p18.alerts.note"] = ("Add note", "添加备注"),
            ["win.p18.alerts.resolve"] = ("Resolve", "解决"),
            ["win.p18.queue.pause"] = ("Pause queue", "暂停队列"),
            ["win.p18.queue.resume"] = ("Resume queue", "恢复队列"),
            ["win.p18.queue.runHeavyNow"] = ("Run heavy jobs now", "立即运行重任务"),
            ["win.p18.queue.startedBy"] = ("Started by {name} at {time}", "由 {name} 于 {time} 启动"),
            ["win.p18.queue.empty"] = ("No build jobs, nodes, or cloud runners yet.", "暂无构建任务、节点或云端构建器。"),

            // WP-188 Exclusive Window (ZERO hardcoded 01:00 / 05:00!)
            ["win.window.useSwitch"] = ("Use an exclusive window for heavy jobs", "为重任务使用独占窗口"),
            ["win.window.hubLocalTime"] = ("Hub local time ({tz})", "中枢本地时间（{tz}）"),
            ["win.window.nextPreview"] = ("Next window: {day} {start}–{end}", "下一个窗口：{day} {start}–{end}"),
            ["win.window.derivedJobs"] = ("Clean-up passes at {cleanup1} and {cleanup2}; restore drill at {drill} on the first Sunday", "清理将在 {cleanup1} 和 {cleanup2} 运行；每月第一个周日 {drill} 进行恢复演练"),
            ["win.window.notNeeded"] = ("Not needed now: heavy jobs run on {where}.", "当前不需要：重任务在{where}上运行。"),
            ["win.window.thisHub"] = ("this hub", "本中枢"),
            ["win.window.err.length"] = ("The window must be between 1 and 8 hours.", "窗口时长必须在 1 到 8 小时之间。"),
            ["win.window.err.same"] = ("Start and end must differ.", "开始和结束时间不能相同。"),
            ["win.window.err.days"] = ("Select at least one day.", "请至少选择一天。"),
            ["win.window.err.step"] = ("Use 15-minute steps (HH:MM).", "请使用 15 分钟步长（HH:MM）。"),
            ["win.window.warn.backup"] = ("This window overlaps the weekly backup at Sunday 03:10. The backup still runs.", "此窗口与每周日 03:10 的周备份重叠，备份仍会运行。"),
            ["win.window.saveConfirm"] = ("Change the window to {start}–{end} on {days}? Waiting heavy jobs and coding turns use the new times at once.", "将窗口改为 {days} 的 {start}–{end}？等待中的重任务和编码轮次将立即使用新时间。"),
            ["win.window.banner.before"] = ("Heavy builds start at {start}. Ask an admin to add a build node to run them sooner.", "重任务构建将在 {start} 开始。如需更早运行，请联系管理员添加构建节点。"),
            ["win.window.banner.during"] = ("Coding turns resume at {end} ({countdown}). You can keep chatting.", "编码轮次将于 {end} 恢复（{countdown}）。你可以继续聊天。"),
            ["win.window.footer"] = ("Heavy-job window {start}–{end}", "重任务窗口 {start}–{end}"),
            ["win.window.day.mon"] = ("Mon", "周一"),
            ["win.window.day.tue"] = ("Tue", "周二"),
            ["win.window.day.wed"] = ("Wed", "周三"),
            ["win.window.day.thu"] = ("Thu", "周四"),
            ["win.window.day.fri"] = ("Fri", "周五"),
            ["win.window.day.sat"] = ("Sat", "周六"),
            ["win.window.day.sun"] = ("Sun", "周日"),
            ["win.window.days.everyDay"] = ("Every day", "每天"),

            // WP-189 Storage, Archive & Backups
            ["win.storage.archive.empty"] = ("No archive remote yet. Archives are kept on this hub until you add one.", "尚未设置归档远程仓库。在添加之前，归档仅保存在本中枢。"),
            ["win.storage.backup.empty"] = ("No off-site backup target yet.", "尚未设置异地备份目标。"),
            ["win.storage.retention.archive"] = ("Stage archives: kept forever, here and on the archive remote.", "阶段归档：永久保留，本地和归档远程仓库各一份。"),
            ["win.storage.capacity.archive"] = ("Expected archive growth: about 2–6 GB per year for a team under 10.", "预计归档增长：10 人以下团队每年约 2–6 GB。"),
            ["win.storage.check.dns"] = ("DNS lookup", "DNS 解析"),
            ["win.storage.check.tls"] = ("Connection and TLS", "连接与 TLS"),
            ["win.storage.check.hostkey"] = ("SSH host key", "SSH 主机密钥"),
            ["win.storage.check.auth"] = ("Authentication", "身份验证"),
            ["win.storage.check.read"] = ("Read access", "读取权限"),
            ["win.storage.check.write"] = ("Write test (push and delete a test ref)", "写入测试（推送并删除测试引用）"),
            ["win.storage.secretSavedReplace"] = ("Saved · Replace", "已保存 · 替换"),
            ["win.storage.testBackupNow"] = ("Test backup now", "立即测试备份"),
            ["win.storage.testRestoreLatest"] = ("Test restore of the latest set", "测试恢复最新备份集"),

            // WP-190 Build Node Wizard
            ["win.node.wizard.step1"] = ("Choose", "选择"),
            ["win.node.wizard.step2"] = ("Install", "安装"),
            ["win.node.wizard.step3"] = ("Wait for the node", "等待节点上线"),
            ["win.node.wizard.step4"] = ("Smoke job", "冒烟任务"),
            ["win.node.wizard.waiting"] = ("Waiting for {name} to connect… Run the command on the node.", "正在等待 {name} 连接…请在节点上运行该命令。"),
            ["win.node.wizard.makeNewToken"] = ("Make a new token", "重新生成令牌"),
            ["win.node.wizard.tokenExpired"] = ("Token expired. Generate a new one-time token.", "令牌已过期。请重新生成一次性令牌。"),

            // WP-191 Cloud Runners
            ["win.cloud.empty"] = ("No cloud runner. Heavy and Windows jobs use build nodes or the exclusive window.", "没有云端构建器。重任务和 Windows 任务使用构建节点或独占窗口。"),
            ["win.cloud.noCap"] = ("No cap", "不设上限"),
            ["win.cloud.runTest"] = ("Run test job", "运行测试任务"),
            ["win.cloud.testResult"] = ("Started after {seconds} s · {result}", "{seconds} 秒后开始 · {result}"),

            // WP-320 Walls & P27 Preview
            ["win.wall.title"] = ("Wall devices", "电视墙设备"),
            ["win.wall.empty"] = ("No wall devices yet. Pair an Apple TV or a browser to show the team's work on a screen.", "还没有电视墙设备。配对一台 Apple TV 或一个浏览器，把团队的工作显示在屏幕上。"),
            ["win.wall.pair"] = ("Pair a wall", "配对电视墙"),
            ["win.wall.preview"] = ("Live preview", "实时预览"),
            ["win.wall.defaultName"] = ("Team room TV", "团队会议室电视"),
            ["win.wall.mode.full"] = ("Full", "完整模式"),
            ["win.wall.mode.summary"] = ("Summary", "摘要模式"),
            ["win.wall.mode.ambient"] = ("Ambient", "环境模式"),
            ["win.wall.pair.onHub"] = ("This 8 GB hub reserves memory for agents and cannot run a wall locally. Pair an Apple TV app or open {url} in a browser on another computer.", "此 8 GB 中枢为智能体保留内存，不能在本机运行电视墙。请配对 Apple TV 应用，或在另一台电脑的浏览器中打开 {url}。"),
            ["win.wall.preview.notOnHub"] = ("The wall runs on an Apple TV or a browser, not on this hub, to keep memory for agents.", "电视墙在 Apple TV 或浏览器上运行，不在本中枢上运行，以便为智能体保留内存。"),
            ["win.wall.mode.fullConfirm"] = ("Switch {name} to Full mode? It will display shared thread messages, replies, code snippets, and build log tails in scope. Private threads never appear.", "将 {name} 切换为完整模式？屏幕上将显示范围内的共享线程消息、回复、代码片段和构建日志。私有线程永不显示。"),
            ["win.wall.revokeConfirm"] = ("Revoke {name}? Its screen returns to the pairing code at once and this row stays in the audit history for 30 days.", "撤销 {name}？该屏幕将立即回到配对码界面，此记录将在审计历史中保留 30 天。"),
            ["win.wall.readOnly"] = ("Admins only can pair, edit, or revoke wall devices.", "仅管理员可配对、编辑或撤销电视墙设备。"),

            // P19 Admin · People, accounts and policies
            ["win.p19.title"] = ("People, accounts and policies", "人员、账号与策略"),
            ["win.p19.tab.members"] = ("Members", "成员"),
            ["win.p19.tab.roles"] = ("Roles", "角色"),
            ["win.p19.tab.onduty"] = ("On-duty", "值班"),
            ["win.p19.tab.handovers"] = ("Handovers", "交接"),
            ["win.p19.tab.policies"] = ("Policies", "策略"),
            ["win.p19.tab.providers"] = ("Providers and models", "服务商与模型"),
            ["win.p19.tab.signing"] = ("Developer info and signing", "开发者信息与签名"),
            ["win.p19.tab.budgets"] = ("Budgets", "预算"),
            ["win.p19.members.empty"] = ("No members yet. Add the first one from Feishu.", "还没有成员。请从飞书添加第一位成员。"),
            ["win.p19.members.deactivate.confirm"] = ("Deactivate {name}? Their devices are signed out now, their locks are released after the lease, their queued messages and jobs stop, and a handover checklist starts. Their shared history stays; their private threads stay private.", "停用 {name}？其设备将立即退出登录，锁将在租约到期后释放，排队中的消息和任务将停止，并开始交接清单。其共享记录保留；其私有会话仍保持私有。"),
            ["win.p19.members.deactivate.nameMismatch"] = ("Type {name} exactly to confirm deactivation.", "请准确输入 {name} 以确认停用。"),
            ["win.p19.roles.matrix.title"] = ("Who can do what", "谁能做什么"),
            ["win.p19.roles.allowed"] = ("Allowed", "允许"),
            ["win.p19.roles.notAllowed"] = ("Not allowed", "不允许"),
            ["win.p19.roles.waitingSecond"] = ("Waiting for a second super admin", "等待第二位超级管理员"),
            ["win.p19.roles.onlySuper"] = ("Only a super admin can grant that role.", "只有超级管理员可以授予该角色。"),
            ["win.p19.roles.selfConfirm"] = ("You cannot confirm your own two-person action.", "不能确认自己发起的双人复核操作。"),
            ["win.p19.onduty.empty"] = ("No on-duty roster yet. Alerts go to all admins until you add one.", "尚未设置值班表。在添加之前，告警将发送给所有管理员。"),
            ["win.p19.onduty.routing"] = ("Critical alerts go to the primary, then the backup after 10 minutes, then all admins after 10 more. Warnings wait 30 minutes before the backup.", "严重告警先发给主值班人，10 分钟后发给备班人，再过 10 分钟发给所有管理员。警告在 30 分钟后才发给备班人。"),
            ["win.p19.onduty.err.overlapPrimary"] = ("Primary slots overlap ({a} and {b}).", "主值班时段重叠（{a} 与 {b}）。"),
            ["win.p19.onduty.err.overlapBackup"] = ("Backup slots overlap ({a} and {b}).", "备班时段重叠（{a} 与 {b}）。"),
            ["win.p19.onduty.err.samePrimaryBackup"] = ("{name} cannot be both primary and backup at the same time.", "{name} 不能同时担任主值班人和备班人。"),
            ["win.p19.onduty.err.invalidRange"] = ("Slot end time must be after start time.", "时段结束时间必须晚于开始时间。"),
            ["win.p19.handovers.empty"] = ("No handovers. One starts automatically when you deactivate a member.", "暂无交接。停用成员时会自动开始交接。"),
            ["win.p19.handovers.progress"] = ("{done} of {total} done", "已完成 {done} / {total}"),
            ["win.p19.handovers.waiveSuperOnly"] = ("Only a super admin can waive a handover item.", "仅超级管理员可豁免交接事项。"),
            ["win.p19.handovers.waiveNoteRequired"] = ("A note is required to waive a handover item.", "豁免交接事项必须填写备注。"),
            ["win.p19.policies.mergeQueued"] = ("Merge queued messages from the same sender", "合并同一发送者的排队消息"),
            ["win.p19.policies.mergeQueuedHelp"] = ("Off: each queued message starts its own turn. On: consecutive queued messages from one person become one turn, in order.", "关闭：每条排队消息各自开始一轮。开启：同一人的连续排队消息合并为一轮，并保持顺序。"),
            ["win.p19.policies.activeTime"] = ("Active-time tracking", "活跃时间统计"),
            ["win.p19.policies.promptRetention"] = ("Prompt text retention", "提示词保留天数"),
            ["win.p19.policies.promptRetentionErr"] = ("Prompt retention must be between 30 and 3,650 days.", "提示词保留天数必须在 30 到 3,650 天之间。"),
            ["win.p19.policies.automationTitle"] = ("Automation policies (L0–L2)", "自动化策略（L0–L2）"),
            ["win.p19.policies.confirmBody"] = ("Change {field} from {old} to {new}? This writes an audited {action} entry.", "将 {field} 从 {old} 改为 {new}？此操作将写入 {action} 审计记录。"),
            ["win.p19.signing.status.unconfigured"] = ("Not set up", "未设置"),
            ["win.p19.signing.status.configured"] = ("Saved, not checked", "已保存，未检查"),
            ["win.p19.signing.status.confirmed"] = ("Confirmed by {name} on {date}", "已由 {name} 于 {date} 确认"),
            ["win.p19.signing.status.failed"] = ("Check failed: {reason}", "检查失败：{reason}"),
            ["win.p19.signing.checkAccess"] = ("Check access", "检查访问权限"),
            ["win.p19.signing.playInternalBlocked"] = ("Confirm the Google Play developer account before turning on Play internal testing.", "开启 Google Play 内部测试前，请先确认 Google Play 开发者账号。"),
            ["win.p19.signing.noProductionCert"] = ("No production certificate configured", "未配置正式证书"),
            ["win.p19.signing.win.none"] = ("Unsigned", "未签名"),
            ["win.p19.signing.win.selfSigned"] = ("Test-signed, internal only", "测试签名，仅限内部"),
            ["win.p19.signing.win.localPfx"] = ("Signed", "已签名"),
            ["win.p19.signing.win.external"] = ("External signing service (not available yet)", "外部签名服务（暂不可用）"),
            ["win.p19.signing.win.smartScreen"] = ("Windows may warn before installing an unsigned app. This is expected for internal builds.", "安装未签名应用前，Windows 可能会发出警告。内部构建出现此提示属正常。"),
            ["win.p19.signing.win.confirmProvider"] = ("Windows builds from now on will be {label}. Continue?", "此后的 Windows 构建将为{label}。是否继续？"),
            ["win.p19.signing.win.testNone"] = ("Nothing to sign: builds are Unsigned", "无需签名：构建为未签名状态"),
            ["win.p19.signing.devinfo.mirrorDrift"] = ("GitHub team {team} differs from the release managers in Guild Hall: {diff}. Nothing was changed.", "GitHub 团队 {team} 与 Guild Hall 中的发布负责人不一致：{diff}。未做任何更改。"),
            ["win.p19.checklist.addApp"] = ("Add a new app", "添加新应用"),
            ["win.p19.checklist.addRm"] = ("Add a release manager", "添加发布负责人"),
            ["win.p19.checklist.removeRm"] = ("Remove a release manager", "移除发布负责人"),
            ["win.p19.checklist.status.to_do"] = ("To do", "待办"),
            ["win.p19.checklist.status.running"] = ("Running", "进行中"),
            ["win.p19.checklist.status.done"] = ("Done", "已完成"),
            ["win.p19.checklist.status.failed"] = ("Failed", "失败"),
            ["win.p19.checklist.status.skipped"] = ("Skipped", "已跳过"),
            ["win.p19.budgets.unlimited"] = ("Unlimited", "不限"),
            ["win.p19.budgets.setLimit"] = ("Set a limit", "设置上限"),
            ["win.p19.budgets.removeLimit"] = ("Remove limit", "取消上限"),

            // P20 Audit
            ["win.p20.title"] = ("Audit log", "审计日志"),
            ["win.p20.immutableNote"] = ("Immutable hash-chained audit log. Rows cannot be edited, disabled, or deleted.", "不可变哈希链审计日志。审计记录无法修改、关闭或删除。"),
            ["win.p20.verifyOk"] = ("Hash chain verified", "哈希链校验通过"),
            ["win.p20.verifyFailed"] = ("Chain mismatch at seq {seq}", "序号 {seq} 处哈希链不匹配"),

            // P28 V6 steps 6–13
            ["win.p28.step6.soloNote"] = ("Solo mode detected: your single account is pre-filled for Owner, Super Admin, Admin, and On-duty Primary. Two-person actions wait the solo cool-off delay unless another super admin joins.", "检测到单人模式：你的账号已自动预填为所有者、超级管理员、管理员和主值班人。在加入第二位超级管理员前，双人复核操作将使用单人冷静期延迟。"),
            ["win.p28.step6.chairman"] = ("Chairman", "董事长"),
            ["win.p28.step6.cto"] = ("CTO", "首席技术官"),
            ["win.p28.step8.mustPass"] = ("Test connection must pass before marking Git archive remote done.", "标记归档远程仓库完成前，连接测试必须通过。"),
            ["win.p28.step9.mustPass"] = ("Test backup now must pass before marking Backup target done.", "标记备份目标完成前，“立即测试备份”必须通过。"),
            ["win.p28.step11.noUps"] = ("No UPS detected. Connect the UPS by USB, then press Check again.", "未检测到 UPS。请用 USB 连接 UPS，然后点击“再次检查”。"),
            ["win.p28.step11.skipWarning"] = ("UPS detection skipped — a reminder warning remains in P18 › Health and alerts.", "已跳过 UPS 检测 — P18 › 健康与告警将保留提醒。"),
            ["win.p28.summary.wallsLink"] = ("Pair TV walls in P18 › Walls", "前往 P18 › 电视墙配对设备"),

            // Phase 2 (WP-221: P14, P15, P23, P24, P25)
            ["win.p14.title"] = ("Analytics", "效能分析"),
            ["win.p14.privateExcluded"] = ("Shared threads only — private threads are never included.", "仅统计共享线程 — 私有线程永不计入。"),
            ["win.p15.title"] = ("Team dashboard", "团队仪表盘"),
            ["win.p15.activeTimeDisabled"] = ("Active time is not recorded on this hub", "本中枢未记录活跃时间"),
            ["win.p15.noAccess"] = ("Team dashboard is available to project leads, department leads, executives, and admins.", "团队仪表盘仅对项目负责人、部门负责人、高管和管理员可见。"),
            ["win.p23.title"] = ("Morning brief", "晨报"),
            ["win.p23.missedTitle"] = ("Morning brief was missed", "今日晨报未按时生成"),
            ["win.p23.empty"] = ("No morning brief for {date} yet.", "{date} 暂无晨报。"),
            ["win.p24.title"] = ("Usage & activity ledger", "用量与活跃台账"),
            ["win.p24.fairUse"] = ("Usage and active time support team capacity planning and fair-use transparency — never individual surveillance.", "用量与活跃时间仅用于团队容量规划与公平使用透明，不用于个人监控。"),
            ["win.p25.title"] = ("Daily log & daily updates", "每日记录与日报"),
            ["win.p25.confirmPost"] = ("Confirm and post", "确认并发布"),
            ["win.p25.confirmed"] = ("Posted to daily log", "已发布至每日记录"),

            // Phase 3 (WP-306: P10, P11, P13, P26)
            ["win.p10.title"] = ("Automations", "自动化"),
            ["win.p10.empty"] = ("No automations yet. Build one in Automation builder.", "暂无自动化。请在自动化构建器中创建。"),
            ["win.p10.pause"] = ("Pause", "暂停"),
            ["win.p10.resume"] = ("Resume", "恢复"),
            ["win.p11.title"] = ("Automation builder", "自动化构建器"),
            ["win.p11.saveDraft"] = ("Save draft", "保存草稿"),
            ["win.p11.testRun"] = ("Run test", "运行测试"),
            ["win.p11.publish"] = ("Publish", "发布"),
            ["win.p11.testRequired"] = ("Run a passing test on the current version before publishing.", "发布前请先对当前版本运行一次通过的测试。"),
            ["win.p11.p8ConfirmSelected"] = ("Confirm selected", "确认所选"),
            ["win.p13.title"] = ("Library", "模板与能力库"),
            ["win.p13.p12Notice"] = ("P12 prompt statistics strictly exclude private threads (D2).", "P12 提示词统计严格排除私有线程（D2）。"),
            ["win.p26.title"] = ("Stage archive", "阶段归档"),
            ["win.p26.closeStage"] = ("Close stage", "关闭阶段"),
            ["win.p26.reopenStage"] = ("Reopen stage", "重新打开阶段"),
            ["win.p26.exportFeishu"] = ("Export to Feishu Doc", "导出到飞书文档"),
            ["win.p26.shaVerified"] = ("SHA-256 verified", "SHA-256 已校验"),
            ["win.p26.shaMismatch"] = ("SHA-256 mismatch", "SHA-256 校验失败"),
            ["win.p26.publishReleaseNotes"] = ("Confirm and publish release notes", "确认并发布版本说明"),
            ["win.p26.noRemoteWarn"] = ("No archive remote configured — archives are stored locally on this hub.", "未配置归档远程仓库 — 归档仅保存在本中枢本地。"),
        };

    public static IEnumerable<KeyValuePair<string, (string En, string ZhHans)>> AllExtraStrings => ExtraStrings;

    public static string Get(GuildLocale locale, string key, params (string Name, object? Value)[] args)
    {
        if (string.IsNullOrEmpty(key))
        {
            return string.Empty;
        }

        if (ExtraStrings.TryGetValue(key, out var pair))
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

    public static string UnlimitedLabel(GuildLocale locale) => Get(locale, "win.p19.budgets.unlimited");

    public static string FormatMicroUsd(long microUsd)
    {
        var dollars = microUsd / 1_000_000.0;
        return string.Create(CultureInfo.InvariantCulture, $"${dollars:0.00}");
    }

    public static string CsvEscape(string? raw)
    {
        var value = raw ?? string.Empty;
        if (value.Contains(',') || value.Contains('"') || value.Contains('\n') || value.Contains('\r'))
        {
            return "\"" + value.Replace("\"", "\"\"", StringComparison.Ordinal) + "\"";
        }

        return value;
    }
}
