// GuildHallMacCore — Service protocol, domain DTOs, WP-180 permission catalog, live Connect RPC
// adapter, and stateful fake for P19 Admin · People, accounts and policies (WP-184, WP-192,
// WP-193, WP-194, WP-198, WP-199).

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState

// MARK: - WP-180 Permission Catalog & Role Ceiling Helpers

/// Plain-language metadata for one WP-180 C7 permission row in "Who can do what".
public struct WP180PermissionMetadata: Sendable, Equatable, Identifiable {
    public var id: String { permissionID }
    public let permissionID: String
    public let shorthandAlias: String?
    public let nameEN: String
    public let nameZH: String

    public init(permissionID: String, shorthandAlias: String? = nil, nameEN: String, nameZH: String) {
        self.permissionID = permissionID
        self.shorthandAlias = shorthandAlias
        self.nameEN = nameEN
        self.nameZH = nameZH
    }

    public func plainName(locale: GuildLocale) -> String {
        locale == .zhHans ? nameZH : nameEN
    }
}

/// Complete WP-180 permission catalog matching `backend/internal/policy/permissions.go` (ADR 0125).
public enum WP180PermissionCatalog {
    public static let all: [WP180PermissionMetadata] = [
        WP180PermissionMetadata(permissionID: "thread.ask_shared", shorthandAlias: "thread.ask", nameEN: "Ask & participate in shared threads", nameZH: "参与共享线程提问与协作"),
        WP180PermissionMetadata(permissionID: "thread.private", nameEN: "Create and read own private threads", nameZH: "创建与阅读自己的私有线程"),
        WP180PermissionMetadata(permissionID: "self.settings", nameEN: "Manage own settings and devices", nameZH: "管理个人设置与设备"),
        WP180PermissionMetadata(permissionID: "automation.manage", shorthandAlias: "automation.edit", nameEN: "Create and edit project automations", nameZH: "创建与编辑项目自动化"),
        WP180PermissionMetadata(permissionID: "turn.build_mode", shorthandAlias: "thread.build", nameEN: "Run coding turns in Build mode", nameZH: "以构建模式运行编码轮次"),
        WP180PermissionMetadata(permissionID: "terminal.takeover", nameEN: "Take over workspace terminal under branch lock", nameZH: "在分支锁下接管工作区终端"),
        WP180PermissionMetadata(permissionID: "build.request", nameEN: "Submit build and test jobs", nameZH: "提交构建与测试任务"),
        WP180PermissionMetadata(permissionID: "project.members", shorthandAlias: "project.members.edit", nameEN: "Manage project members", nameZH: "管理项目成员"),
        WP180PermissionMetadata(permissionID: "project.approve", nameEN: "Approve project actions", nameZH: "审批项目级操作"),
        WP180PermissionMetadata(permissionID: "automation.approve_l0_l2", shorthandAlias: "approval.l0_l2", nameEN: "Approve L0–L2 department automations", nameZH: "审批 L0–L2 部门自动化"),
        WP180PermissionMetadata(permissionID: "usage.project", nameEN: "View project usage and spend", nameZH: "查看项目用量与消耗"),
        WP180PermissionMetadata(permissionID: "budget.project", nameEN: "View and set project budgets", nameZH: "查看与设置项目预算"),
        WP180PermissionMetadata(permissionID: "dashboard.team", nameEN: "View Team Today dashboard", nameZH: "查看团队今日仪表盘"),
        WP180PermissionMetadata(permissionID: "redline.approve", nameEN: "Decide red-line approvals in Feishu", nameZH: "在飞书中审批红线事项"),
        WP180PermissionMetadata(permissionID: "release.sign_off", shorthandAlias: "release.signoff", nameEN: "Sign off releases", nameZH: "签署发布"),
        WP180PermissionMetadata(permissionID: "release", shorthandAlias: "build.release", nameEN: "Run signed release builds", nameZH: "运行签名发布构建"),
        WP180PermissionMetadata(permissionID: "upload", shorthandAlias: "build.upload", nameEN: "Upload builds to store channels", nameZH: "上传构建至应用商店渠道"),
        WP180PermissionMetadata(permissionID: "signing.maintenance", nameEN: "Start two-person signing maintenance", nameZH: "发起双人复核签名维护"),
        WP180PermissionMetadata(permissionID: "devinfo.screen", nameEN: "View Developer info and signing tab", nameZH: "查看开发者信息与签名页面"),
        WP180PermissionMetadata(permissionID: "devinfo.accounts", shorthandAlias: "devinfo.maintain", nameEN: "Edit and confirm developer accounts", nameZH: "编辑与确认开发者账号"),
        WP180PermissionMetadata(permissionID: "devinfo.use_latest_pin", nameEN: "Advance pinned devinfo commit", nameZH: "更新固定的 devinfo 提交"),
        WP180PermissionMetadata(permissionID: "devinfo.recipients", nameEN: "Manage devinfo age recipients", nameZH: "管理 devinfo age 接收方"),
        WP180PermissionMetadata(permissionID: "build.counter.set", nameEN: "Update build number counters", nameZH: "更新构建号计数器"),
        WP180PermissionMetadata(permissionID: "hub.view", nameEN: "View Hub and operations status", nameZH: "查看中枢与运维状态"),
        WP180PermissionMetadata(permissionID: "hub.operate", shorthandAlias: "admin.hub", nameEN: "Operate hub, queue, nodes, and cleanup", nameZH: "运维中枢、构建队列、节点与清理"),
        WP180PermissionMetadata(permissionID: "heavy.run_now", nameEN: "Open heavy-job window immediately", nameZH: "立即开启重型任务窗口"),
        WP180PermissionMetadata(permissionID: "killswitch.toggle", nameEN: "Toggle kill switch", nameZH: "切换紧急熔断开关"),
        WP180PermissionMetadata(permissionID: "killswitch.release_all", shorthandAlias: "kill_switch.release_all", nameEN: "Release global kill switch (scope all)", nameZH: "解除全局范围紧急熔断开关"),
        WP180PermissionMetadata(permissionID: "alert.manage", nameEN: "Acknowledge, assign, and resolve alerts", nameZH: "确认、指派与解决告警"),
        WP180PermissionMetadata(permissionID: "onduty.manage", nameEN: "Configure on-duty roster", nameZH: "配置值班表"),
        WP180PermissionMetadata(permissionID: "people.manage", shorthandAlias: "admin.people", nameEN: "Provision, edit, and deactivate members", nameZH: "开通、编辑与停用成员"),
        WP180PermissionMetadata(permissionID: "people.manage_admins", nameEN: "Deactivate admins or super_admins", nameZH: "停用管理员或超级管理员"),
        WP180PermissionMetadata(permissionID: "handover.resolve", nameEN: "Reassign or close handover items", nameZH: "转交或关闭交接事项"),
        WP180PermissionMetadata(permissionID: "handover.waive", nameEN: "Waive handover items (audited)", nameZH: "豁免交接事项（写入审计）"),
        WP180PermissionMetadata(permissionID: "role.grant_project", shorthandAlias: "role.grant.developer", nameEN: "Grant project roles (builder, developer)", nameZH: "授予项目角色（搭建者、开发者）"),
        WP180PermissionMetadata(permissionID: "role.grant_lead", shorthandAlias: "role.grant.lead", nameEN: "Grant lead, department lead, and release manager", nameZH: "授予项目负责人、部门负责人与发布负责人"),
        WP180PermissionMetadata(permissionID: "role.grant_admin", shorthandAlias: "role.grant.admin", nameEN: "Grant admin and executive roles", nameZH: "授予管理员与高管角色"),
        WP180PermissionMetadata(permissionID: "role.grant_super_admin", shorthandAlias: "role.grant.super_admin", nameEN: "Initiate two-person super_admin grant", nameZH: "发起双人复核超级管理员授权"),
        WP180PermissionMetadata(permissionID: "two_person.confirm", nameEN: "Confirm two-person actions as second person", nameZH: "作为第二人确认双人复核操作"),
        WP180PermissionMetadata(permissionID: "policy.settings", nameEN: "Edit hub policy settings", nameZH: "编辑中枢策略设置"),
        WP180PermissionMetadata(permissionID: "policy.rules", nameEN: "Edit policy YAML rules", nameZH: "编辑策略 YAML 规则"),
        WP180PermissionMetadata(permissionID: "providers.manage", nameEN: "Manage model providers and bindings", nameZH: "管理模型服务商与模型绑定"),
        WP180PermissionMetadata(permissionID: "org.delete", nameEN: "Delete an organization (two-person)", nameZH: "删除组织（双人复核）"),
        WP180PermissionMetadata(permissionID: "node.manage", nameEN: "Add, drain, and revoke build nodes", nameZH: "添加、排空与撤销构建节点"),
        WP180PermissionMetadata(permissionID: "node.trusted_signing", nameEN: "Mark a build node as trusted for signing", nameZH: "将构建节点标记为可信签名节点"),
        WP180PermissionMetadata(permissionID: "storage.targets", nameEN: "Configure archive remote and backup targets", nameZH: "配置归档远程与备份目标"),
        WP180PermissionMetadata(permissionID: "storage.credentials", nameEN: "Replace archive or backup credentials (two-person)", nameZH: "替换归档或备份凭据（双人复核）"),
        WP180PermissionMetadata(permissionID: "hub.identity", nameEN: "Rotate hub age identity (two-person)", nameZH: "轮换中枢 age 密钥身份（双人复核）"),
        WP180PermissionMetadata(permissionID: "privacy.publish", nameEN: "Publish new privacy notice version", nameZH: "发布新版隐私说明"),
        WP180PermissionMetadata(permissionID: "diagnostics.all", nameEN: "Inspect team crash diagnostics and hub logs", nameZH: "查看全员崩溃诊断与中枢日志"),
        WP180PermissionMetadata(permissionID: "audit.read", nameEN: "Query and export the immutable audit log", nameZH: "查询与导出不可变审计日志"),
        WP180PermissionMetadata(permissionID: "ownership.transfer", nameEN: "Transfer hub ownership (owner only)", nameZH: "转移中枢所有权（仅限所有者）"),
        WP180PermissionMetadata(permissionID: "breakglass", nameEN: "Use offline break-glass recovery", nameZH: "使用离线应急恢复"),
        WP180PermissionMetadata(permissionID: "private.read_others", nameEN: "Read another member's private thread (hard-denied)", nameZH: "阅读他人私有线程（永久禁止）"),
        WP180PermissionMetadata(permissionID: "audit.disable", nameEN: "Disable audit logging (hard-denied)", nameZH: "关闭审计日志（永久禁止）"),
        WP180PermissionMetadata(permissionID: "audit.delete", nameEN: "Delete audit rows (hard-denied)", nameZH: "删除审计记录（永久禁止）"),
        WP180PermissionMetadata(permissionID: "two_person.self_confirm", nameEN: "Approve own two-person request (hard-denied)", nameZH: "批准自己发起的双人复核（永久禁止）"),
    ]

    public static let byID: [String: WP180PermissionMetadata] = {
        var map: [String: WP180PermissionMetadata] = [:]
        for item in all {
            map[item.permissionID] = item
        }
        return map
    }()

    /// Maps WP-180 shorthand aliases (e.g. `admin.hub`, `admin.people`) to canonical C7 keys (`hub.operate`, `people.manage`).
    public static func canonicalPermissionID(_ raw: String) -> String {
        let key = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        switch key {
        case "thread.ask", "read.all_shared": return "thread.ask_shared"
        case "thread.build": return "turn.build_mode"
        case "automation.edit": return "automation.manage"
        case "project.members.edit": return "project.members"
        case "approval.l0_l2": return "automation.approve_l0_l2"
        case "release.signoff": return "release.sign_off"
        case "build.release": return "release"
        case "build.upload": return "upload"
        case "devinfo.maintain": return "devinfo.accounts"
        case "admin.hub": return "hub.operate"
        case "admin.people": return "people.manage"
        case "kill_switch.release_all": return "killswitch.release_all"
        case "role.grant.builder", "role.grant.developer": return "role.grant_project"
        case "role.grant.lead", "role.grant.dept_lead", "role.grant.release_manager": return "role.grant_lead"
        case "role.grant.admin", "role.grant.executive": return "role.grant_admin"
        case "role.grant.super_admin": return "role.grant_super_admin"
        default: return key
        }
    }

    public static func metadata(for permissionID: String) -> WP180PermissionMetadata {
        let canon = canonicalPermissionID(permissionID)
        if let found = byID[canon] {
            return found
        }
        return WP180PermissionMetadata(permissionID: canon, nameEN: canon, nameZH: canon)
    }

    /// Role grant ceiling per WP-180 / V6-1: returns strictly the roles `actorRoles` is allowed to grant.
    /// An `admin` is NEVER offered `admin`, `executive`, or `super_admin`.
    public static func grantableRoles(for actorRoles: MacMemberRoleSet) -> [Guildhall_V1_Role] {
        if actorRoles.isSuperAdmin {
            return [.builder, .developer, .lead, .deptLead, .releaseManager, .admin, .executive, .superAdmin]
        }
        if actorRoles.isAdmin {
            return [.builder, .developer, .lead, .deptLead, .releaseManager]
        }
        if actorRoles.isLeadOrHigher {
            return [.builder, .developer]
        }
        return []
    }

    /// Required scope kind for granting a role (`project`, `department`, or `all`).
    public static func scopeKind(for role: Guildhall_V1_Role) -> String {
        switch role {
        case .builder, .developer, .lead:
            return "project"
        case .deptLead:
            return "department"
        default:
            return "all"
        }
    }

    /// Localization key (`role.*`) for a `Guildhall_V1_Role`.
    public static func roleTitleKey(_ role: Guildhall_V1_Role) -> String {
        switch role {
        case .superAdmin: return "role.super_admin"
        case .admin: return "role.admin"
        case .executive: return "role.executive"
        case .releaseManager: return "role.release_manager"
        case .lead: return "role.lead"
        case .deptLead: return "role.dept_lead"
        case .developer: return "role.developer"
        case .builder: return "role.builder"
        default: return "role.member"
        }
    }

    public static func roleFromProtoEnumName(_ name: String) -> Guildhall_V1_Role {
        switch name {
        case Guildhall_V1_Role.superAdmin.protoEnumName, "super_admin": return .superAdmin
        case Guildhall_V1_Role.admin.protoEnumName, "admin": return .admin
        case Guildhall_V1_Role.executive.protoEnumName, "executive": return .executive
        case Guildhall_V1_Role.releaseManager.protoEnumName, "release_manager": return .releaseManager
        case Guildhall_V1_Role.lead.protoEnumName, "lead": return .lead
        case Guildhall_V1_Role.deptLead.protoEnumName, "dept_lead": return .deptLead
        case Guildhall_V1_Role.developer.protoEnumName, "developer": return .developer
        case Guildhall_V1_Role.builder.protoEnumName, "builder": return .builder
        case Guildhall_V1_Role.member.protoEnumName, "member": return .member
        default: return .unspecified
        }
    }

    public static func roleSlug(_ role: Guildhall_V1_Role) -> String {
        switch role {
        case .superAdmin: return "super_admin"
        case .admin: return "admin"
        case .executive: return "executive"
        case .releaseManager: return "release_manager"
        case .lead: return "lead"
        case .deptLead: return "dept_lead"
        case .developer: return "developer"
        case .builder: return "builder"
        default: return "member"
        }
    }
}

// MARK: - Domain DTOs for P19 Tabs

public struct FeishuCandidateItem: Sendable, Equatable, Hashable, Identifiable {
    public var id: String { openID }
    public let openID: String
    public let unionID: String
    public let name: String
    public let email: String
    public let departmentID: String
    public let departmentName: String

    public init(
        openID: String,
        unionID: String = "",
        name: String,
        email: String = "",
        departmentID: String = "",
        departmentName: String = ""
    ) {
        self.openID = openID
        self.unionID = unionID
        self.name = name
        self.email = email
        self.departmentID = departmentID
        self.departmentName = departmentName
    }

    public static func from(_ c: Guildhall_V1_FeishuCandidate) -> FeishuCandidateItem {
        FeishuCandidateItem(
            openID: c.openID,
            unionID: c.unionID,
            name: c.name,
            email: c.email,
            departmentID: c.departmentID,
            departmentName: c.departmentName
        )
    }
}

public struct MembersTabPayload: Sendable, Equatable {
    public var members: [MemberRecord]
    public var feishuCandidates: [FeishuCandidateItem]

    public init(members: [MemberRecord] = [], feishuCandidates: [FeishuCandidateItem] = []) {
        self.members = members
        self.feishuCandidates = feishuCandidates
    }
}

public struct RoleGrantDraft: Sendable, Equatable {
    public var role: Guildhall_V1_Role
    public var scope: String
    public var expiresAtMs: Int64?

    public init(role: Guildhall_V1_Role, scope: String = "all", expiresAtMs: Int64? = nil) {
        self.role = role
        self.scope = scope
        self.expiresAtMs = expiresAtMs
    }
}

public struct DeactivateMemberOutcome: Sendable, Equatable {
    public let member: MemberRecord
    public let handoverID: String

    public init(member: MemberRecord, handoverID: String) {
        self.member = member
        self.handoverID = handoverID
    }
}

public struct TwoPersonActionItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let action: Guildhall_V1_TwoPersonAction
    public let target: String
    public let summary: String
    public let initiator: MemberRefState
    public let initiatedAtMs: Int64
    public let expiresAtMs: Int64
    public let needsSuperAdmin: Bool
    public let state: Guildhall_V1_TwoPersonState
    public let second: MemberRefState?
    public let secondAtMs: Int64?
    public let soloDueAtMs: Int64?
    public let result: String

    public init(
        id: String,
        action: Guildhall_V1_TwoPersonAction,
        target: String,
        summary: String,
        initiator: MemberRefState,
        initiatedAtMs: Int64,
        expiresAtMs: Int64,
        needsSuperAdmin: Bool = true,
        state: Guildhall_V1_TwoPersonState = .pending,
        second: MemberRefState? = nil,
        secondAtMs: Int64? = nil,
        soloDueAtMs: Int64? = nil,
        result: String = ""
    ) {
        self.id = id
        self.action = action
        self.target = target
        self.summary = summary
        self.initiator = initiator
        self.initiatedAtMs = initiatedAtMs
        self.expiresAtMs = expiresAtMs
        self.needsSuperAdmin = needsSuperAdmin
        self.state = state
        self.second = second
        self.secondAtMs = secondAtMs
        self.soloDueAtMs = soloDueAtMs
        self.result = result
    }

    public static func from(_ r: Guildhall_V1_TwoPersonRequest) -> TwoPersonActionItem {
        TwoPersonActionItem(
            id: r.id,
            action: r.action,
            target: r.target,
            summary: r.summary,
            initiator: r.hasInitiator ? .from(r.initiator) : MemberRefState(),
            initiatedAtMs: r.initiatedAt,
            expiresAtMs: r.expiresAt,
            needsSuperAdmin: r.needsSuperAdmin,
            state: r.state,
            second: r.hasSecond ? .from(r.second) : nil,
            secondAtMs: r.hasSecondAt ? r.secondAt : nil,
            soloDueAtMs: r.hasSoloDueAt ? r.soloDueAt : nil,
            result: r.result
        )
    }
}

public struct GrantRoleOutcome: Sendable, Equatable {
    public let grant: RoleGrantRecord?
    public let twoPersonPending: TwoPersonActionItem?

    public init(grant: RoleGrantRecord? = nil, twoPersonPending: TwoPersonActionItem? = nil) {
        self.grant = grant
        self.twoPersonPending = twoPersonPending
    }
}

public struct RevokeRoleOutcome: Sendable, Equatable {
    public let twoPersonPending: TwoPersonActionItem?
    public let handoverID: String

    public init(twoPersonPending: TwoPersonActionItem? = nil, handoverID: String = "") {
        self.twoPersonPending = twoPersonPending
        self.handoverID = handoverID
    }
}

public struct EffectivePermissionRow: Sendable, Equatable, Identifiable {
    public var id: String { "\(permissionID)|\(scope)" }
    public let permissionID: String
    public let shorthandAlias: String?
    public let scope: String
    public let allowed: Bool
    public let sourceGrant: RoleGrantRecord?
    public let sourceGrantorName: String?
    public let isOwnerDesignation: Bool

    public init(
        permissionID: String,
        shorthandAlias: String? = nil,
        scope: String,
        allowed: Bool,
        sourceGrant: RoleGrantRecord? = nil,
        sourceGrantorName: String? = nil,
        isOwnerDesignation: Bool = false
    ) {
        self.permissionID = permissionID
        self.shorthandAlias = shorthandAlias ?? WP180PermissionCatalog.byID[permissionID]?.shorthandAlias
        self.scope = scope
        self.allowed = allowed
        self.sourceGrant = sourceGrant
        self.sourceGrantorName = sourceGrantorName
        self.isOwnerDesignation = isOwnerDesignation
    }

    /// Formats the WP-184 source grant explanation string (`"from lead · project:alpha · granted by Wei on 2026-12-01"`).
    public func formattedSourceGrant(locale: GuildLocale) -> String {
        if !allowed {
            return MacL10n.string("mac.p19.roles.matrix.notGranted", locale: locale)
        }
        if isOwnerDesignation {
            return MacL10n.string("mac.p19.roles.matrix.sourceOwner", locale: locale)
        }
        guard let grant = sourceGrant else {
            return MacL10n.string("mac.p19.roles.matrix.allowed", locale: locale)
        }
        let roleEnum = WP180PermissionCatalog.roleFromProtoEnumName(grant.role)
        let roleText = locale == .zhHans
            ? MacL10n.string(WP180PermissionCatalog.roleTitleKey(roleEnum), locale: locale)
            : WP180PermissionCatalog.roleSlug(roleEnum)
        let grantor = (sourceGrantorName?.isEmpty == false) ? sourceGrantorName! : (grant.grantedBy.isEmpty ? "system" : grant.grantedBy)
        let dateText = Self.formatISODate(grant.grantedAt)
        return MacL10n.string(
            "mac.p19.roles.matrix.sourceGrant",
            locale: locale,
            args: [roleText, grant.scope, grantor, dateText]
        )
    }

    public static func formatISODate(_ unixMs: Int64) -> String {
        guard unixMs > 0 else { return "—" }
        let date = Date(timeIntervalSince1970: Double(unixMs) / 1000.0)
        let fmt = DateFormatter()
        fmt.calendar = Calendar(identifier: .gregorian)
        fmt.timeZone = TimeZone(secondsFromGMT: 0)
        fmt.dateFormat = "yyyy-MM-dd"
        return fmt.string(from: date)
    }
}

public struct RolesTabPayload: Sendable, Equatable {
    public var grants: [RoleGrantRecord]
    public var pendingTwoPerson: [TwoPersonActionItem]
    public var pendingTransfer: OwnershipTransferRecord?

    public init(
        grants: [RoleGrantRecord] = [],
        pendingTwoPerson: [TwoPersonActionItem] = [],
        pendingTransfer: OwnershipTransferRecord? = nil
    ) {
        self.grants = grants
        self.pendingTwoPerson = pendingTwoPerson
        self.pendingTransfer = pendingTransfer
    }
}

// MARK: - On-Duty DTOs (Tab 3)

public struct OnDutySlotItem: Sendable, Equatable, Identifiable {
    public var id: String
    public var rosterID: String
    public var memberID: String
    public var memberName: String
    public var kind: Guildhall_V1_OnDutySlotKind
    public var startsAtMs: Int64
    public var endsAtMs: Int64

    public init(
        id: String = UUID().uuidString,
        rosterID: String = "",
        memberID: String,
        memberName: String,
        kind: Guildhall_V1_OnDutySlotKind,
        startsAtMs: Int64,
        endsAtMs: Int64
    ) {
        self.id = id
        self.rosterID = rosterID
        self.memberID = memberID
        self.memberName = memberName
        self.kind = kind
        self.startsAtMs = startsAtMs
        self.endsAtMs = endsAtMs
    }

    public static func from(_ s: Guildhall_V1_OnDutySlot) -> OnDutySlotItem {
        OnDutySlotItem(
            id: s.id,
            rosterID: s.rosterID,
            memberID: s.member.memberID,
            memberName: s.member.name,
            kind: s.kind,
            startsAtMs: s.startsAt,
            endsAtMs: s.endsAt
        )
    }
}

public struct OnDutyRosterItem: Sendable, Equatable {
    public var id: String
    public var name: String
    public var timezone: String
    public var rotation: Guildhall_V1_OnDutyRotation
    public var handoffTime: String
    public var enabled: Bool
    public var version: Int64
    public var weeklyStartDate: String
    public var weeklyPrimaryMemberIDs: [String]
    public var weeklyBackupMemberIDs: [String]

    public init(
        id: String = "",
        name: String = "Primary Ops Roster",
        timezone: String = "hub_local",
        rotation: Guildhall_V1_OnDutyRotation = .weekly,
        handoffTime: String = "09:00",
        enabled: Bool = true,
        version: Int64 = 0,
        weeklyStartDate: String = "2026-12-14",
        weeklyPrimaryMemberIDs: [String] = [],
        weeklyBackupMemberIDs: [String] = []
    ) {
        self.id = id
        self.name = name
        self.timezone = timezone
        self.rotation = rotation
        self.handoffTime = handoffTime
        self.enabled = enabled
        self.version = version
        self.weeklyStartDate = weeklyStartDate
        self.weeklyPrimaryMemberIDs = weeklyPrimaryMemberIDs
        self.weeklyBackupMemberIDs = weeklyBackupMemberIDs
    }

    public static func from(_ r: Guildhall_V1_OnDutyRoster) -> OnDutyRosterItem {
        OnDutyRosterItem(
            id: r.id,
            name: r.name,
            timezone: r.timezone.isEmpty ? "hub_local" : r.timezone,
            rotation: r.rotation == .unspecified ? .weekly : r.rotation,
            handoffTime: r.handoffTime.isEmpty ? "09:00" : r.handoffTime,
            enabled: r.enabled,
            version: r.version,
            weeklyStartDate: r.weeklyStartDate,
            weeklyPrimaryMemberIDs: r.weeklyPrimaryMemberIds,
            weeklyBackupMemberIDs: r.weeklyBackupMemberIds
        )
    }
}

public struct OnDutyFieldError: Sendable, Equatable, Identifiable {
    public var id: String { "\(field)|\(reason)" }
    public let field: String
    public let reason: String
    public let message: String

    public init(field: String, reason: String, message: String) {
        self.field = field
        self.reason = reason
        self.message = message
    }
}

public struct OnDutyTabPayload: Sendable, Equatable {
    public var roster: OnDutyRosterItem?
    public var slots: [OnDutySlotItem]
    public var now: OnDutyNowState

    public init(roster: OnDutyRosterItem? = nil, slots: [OnDutySlotItem] = [], now: OnDutyNowState = OnDutyNowState()) {
        self.roster = roster
        self.slots = slots
        self.now = now
    }
}

public struct OnDutyTestAlertResult: Sendable, Equatable {
    public let alertID: String
    public let routedToName: String
    public let sentAtMs: Int64

    public init(alertID: String, routedToName: String, sentAtMs: Int64) {
        self.alertID = alertID
        self.routedToName = routedToName
        self.sentAtMs = sentAtMs
    }
}

// MARK: - Handover DTOs (Tab 4)

public struct HandoverChecklistItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let handoverID: String
    public let kind: Guildhall_V1_HandoverItemKind
    public let ref: String
    public let summary: String
    public let projectID: String?
    public let suggestedTo: MemberRefState?
    public var state: Guildhall_V1_HandoverItemState
    public var resolvedTo: MemberRefState?
    public var resolvedBy: String
    public var resolvedAtMs: Int64?
    public var note: String

    public init(
        id: String,
        handoverID: String,
        kind: Guildhall_V1_HandoverItemKind,
        ref: String,
        summary: String,
        projectID: String? = nil,
        suggestedTo: MemberRefState? = nil,
        state: Guildhall_V1_HandoverItemState = .todo,
        resolvedTo: MemberRefState? = nil,
        resolvedBy: String = "",
        resolvedAtMs: Int64? = nil,
        note: String = ""
    ) {
        self.id = id
        self.handoverID = handoverID
        self.kind = kind
        self.ref = ref
        self.summary = summary
        self.projectID = projectID
        self.suggestedTo = suggestedTo
        self.state = state
        self.resolvedTo = resolvedTo
        self.resolvedBy = resolvedBy
        self.resolvedAtMs = resolvedAtMs
        self.note = note
    }

    public static func from(_ i: Guildhall_V1_HandoverItem) -> HandoverChecklistItem {
        HandoverChecklistItem(
            id: i.id,
            handoverID: i.handoverID,
            kind: i.kind,
            ref: i.ref,
            summary: i.summary,
            suggestedTo: i.hasSuggestedTo ? .from(i.suggestedTo) : nil,
            state: i.state,
            resolvedTo: i.hasResolvedTo ? .from(i.resolvedTo) : nil,
            resolvedBy: i.resolvedBy,
            resolvedAtMs: i.hasResolvedAt ? i.resolvedAt : nil,
            note: i.note
        )
    }

    /// Required role label for reassigning this handover item kind (matches `backend/internal/handover/service.go`).
    public var neededRoleRequirement: Guildhall_V1_Role {
        switch kind {
        case .automation:
            return .builder
        case .signoff, .devinfoRecipient:
            return .releaseManager
        case .onDutySlot, .providerLogin, .wallPairing:
            return .admin
        case .feishuGroup:
            return .lead
        case .approval:
            return .lead
        case .lock, .buildNode, .unspecified, .UNRECOGNIZED:
            return .member
        }
    }

    public var kindKey: String {
        switch kind {
        case .automation: return "mac.p19.handovers.kind.automation"
        case .approval: return "mac.p19.handovers.kind.approval"
        case .signoff: return "mac.p19.handovers.kind.signoff"
        case .onDutySlot: return "mac.p19.handovers.kind.on_duty_slot"
        case .providerLogin: return "mac.p19.handovers.kind.provider_login"
        case .wallPairing: return "mac.p19.handovers.kind.wall_pairing"
        case .lock: return "mac.p19.handovers.kind.lock"
        case .devinfoRecipient: return "mac.p19.handovers.kind.devinfo_recipient"
        case .feishuGroup: return "mac.p19.handovers.kind.feishu_group"
        case .buildNode: return "mac.p19.handovers.kind.build_node"
        default: return "mac.p19.handovers.kind.automation"
        }
    }

    public func suggestedActionText(locale: GuildLocale) -> String {
        switch kind {
        case .automation:
            return locale == .zhHans ? "将自动化所有者转交给项目搭建者或关闭" : "Reassign owner to a project builder, or disable"
        case .approval:
            return locale == .zhHans ? "转交给其他审批人或取消待审批项" : "Reassign to another approver, or cancel"
        case .signoff:
            return locale == .zhHans ? "转交给其他发布负责人或取消发布签署" : "Reassign to another release manager, or cancel"
        case .onDutySlot:
            return locale == .zhHans ? "将值班时段转交给其他在职管理员" : "Reassign on-duty slot to another active admin"
        case .providerLogin:
            return locale == .zhHans ? "由另一位管理员重新登录或保留账号" : "Have another admin re-login, or keep account"
        case .wallPairing:
            return locale == .zhHans ? "转交电视墙负责人或撤销配对" : "Reassign wall pairing, or revoke pairing"
        case .lock:
            return locale == .zhHans ? "关闭以释放持有的分支锁" : "Close to release the held branch lock"
        case .devinfoRecipient:
            return locale == .zhHans ? "移除 age 接收方并重新加密（使用向导）" : "Remove age recipient & re-encrypt (use wizard)"
        case .feishuGroup:
            return locale == .zhHans ? "指派新的飞书群管理员" : "Assign a new Feishu group administrator"
        case .buildNode:
            return locale == .zhHans ? "转交构建节点归属或撤销节点" : "Reassign build node owner, or revoke node"
        default:
            return locale == .zhHans ? "转交或关闭" : "Reassign or close"
        }
    }
}

public struct HandoverChecklist: Sendable, Equatable, Identifiable {
    public let id: String
    public let member: MemberRefState
    public let reason: Guildhall_V1_HandoverReason
    public let startedBy: String
    public let startedAtMs: Int64
    public var state: Guildhall_V1_HandoverState
    public var completedAtMs: Int64?
    public var items: [HandoverChecklistItem]

    public init(
        id: String,
        member: MemberRefState,
        reason: Guildhall_V1_HandoverReason,
        startedBy: String,
        startedAtMs: Int64,
        state: Guildhall_V1_HandoverState,
        completedAtMs: Int64? = nil,
        items: [HandoverChecklistItem] = []
    ) {
        self.id = id
        self.member = member
        self.reason = reason
        self.startedBy = startedBy
        self.startedAtMs = startedAtMs
        self.state = state
        self.completedAtMs = completedAtMs
        self.items = items
    }

    public var doneCount: Int {
        items.filter { $0.state != .todo && $0.state != .unspecified }.count
    }

    public var totalCount: Int { items.count }

    public var isCompleted: Bool { state == .completed }

    public func progressText(locale: GuildLocale) -> String {
        MacL10n.string("mac.p19.handovers.progress", locale: locale, args: [String(doneCount), String(totalCount)])
    }

    public static func from(_ h: Guildhall_V1_Handover) -> HandoverChecklist {
        HandoverChecklist(
            id: h.id,
            member: h.hasMember ? .from(h.member) : MemberRefState(),
            reason: h.reason,
            startedBy: h.startedBy,
            startedAtMs: h.startedAt,
            state: h.state,
            completedAtMs: h.hasCompletedAt ? h.completedAt : nil,
            items: h.items.map(HandoverChecklistItem.from)
        )
    }
}

// MARK: - Policies & Privacy Notice DTOs (Tab 5)

public struct PrivacyNoticeVersionItem: Sendable, Equatable, Identifiable {
    public var id: Int32 { version }
    public let version: Int32
    public let textEN: String
    public let textZH: String
    public let publishedAtMs: Int64
    public let publishedByName: String
    public let ackedCount: Int
    public let totalMembersCount: Int

    public init(
        version: Int32,
        textEN: String,
        textZH: String,
        publishedAtMs: Int64,
        publishedByName: String,
        ackedCount: Int = 0,
        totalMembersCount: Int = 0
    ) {
        self.version = version
        self.textEN = textEN
        self.textZH = textZH
        self.publishedAtMs = publishedAtMs
        self.publishedByName = publishedByName
        self.ackedCount = ackedCount
        self.totalMembersCount = totalMembersCount
    }
}

public struct TwoPersonActionPolicySpec: Sendable, Equatable, Identifiable {
    public var id: String { actionKey }
    public let actionKey: String
    public let titleEN: String
    public let titleZH: String
    public let initiatorEN: String
    public let initiatorZH: String
    public let secondPersonEN: String
    public let secondPersonZH: String

    public static let compiledCatalog: [TwoPersonActionPolicySpec] = [
        TwoPersonActionPolicySpec(actionKey: "grant_super_admin", titleEN: "Grant super_admin", titleZH: "授予超级管理员", initiatorEN: "super_admin", initiatorZH: "超级管理员", secondPersonEN: "Second super_admin or owner", secondPersonZH: "另一位超级管理员或所有者"),
        TwoPersonActionPolicySpec(actionKey: "revoke_super_admin", titleEN: "Revoke super_admin", titleZH: "撤销超级管理员", initiatorEN: "super_admin", initiatorZH: "超级管理员", secondPersonEN: "Second super_admin or owner", secondPersonZH: "另一位超级管理员或所有者"),
        TwoPersonActionPolicySpec(actionKey: "ownership_transfer", titleEN: "Transfer ownership", titleZH: "转移所有权", initiatorEN: "Owner", initiatorZH: "所有者", secondPersonEN: "Target active super_admin (24 h)", secondPersonZH: "目标在职超级管理员（24 小时内）"),
        TwoPersonActionPolicySpec(actionKey: "signing_maintenance", titleEN: "Start signing maintenance", titleZH: "启动签名维护", initiatorEN: "release_manager", initiatorZH: "发布负责人", secondPersonEN: "Second release_manager or owner", secondPersonZH: "另一位发布负责人或所有者"),
        TwoPersonActionPolicySpec(actionKey: "delete_organization", titleEN: "Delete organization", titleZH: "删除组织", initiatorEN: "admin / super_admin", initiatorZH: "管理员 / 超级管理员", secondPersonEN: "Second admin or super_admin", secondPersonZH: "另一位管理员或超级管理员"),
        TwoPersonActionPolicySpec(actionKey: "rotate_hub_age_identity", titleEN: "Rotate hub age identity", titleZH: "轮换中枢 age 身份", initiatorEN: "super_admin", initiatorZH: "超级管理员", secondPersonEN: "Second super_admin or owner", secondPersonZH: "另一位超级管理员或所有者"),
        TwoPersonActionPolicySpec(actionKey: "replace_archive_credentials", titleEN: "Replace archive credentials", titleZH: "替换归档凭据", initiatorEN: "super_admin", initiatorZH: "超级管理员", secondPersonEN: "Second super_admin or owner", secondPersonZH: "另一位超级管理员或所有者"),
        TwoPersonActionPolicySpec(actionKey: "replace_backup_credentials", titleEN: "Replace backup credentials", titleZH: "替换备份凭据", initiatorEN: "super_admin", initiatorZH: "超级管理员", secondPersonEN: "Second super_admin or owner", secondPersonZH: "另一位超级管理员或所有者"),
        TwoPersonActionPolicySpec(actionKey: "revoke_last_release_manager", titleEN: "Revoke last release_manager", titleZH: "撤销最后一位发布负责人", initiatorEN: "admin / super_admin", initiatorZH: "管理员 / 超级管理员", secondPersonEN: "Second admin or super_admin", secondPersonZH: "另一位管理员或超级管理员"),
    ]
}

/// WP-305 Phase 3 row in P19 › Policies configuring per-project automation autonomy (L0–L2),
/// publish approvers, and kill-switch scope. Every edit is audited as `policy.updated`.
public struct AutomationProjectPolicyRow: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String { projectID }
    public let projectID: String
    public var projectName: String
    /// Maximum allowed autonomy level for automations in this project: `"L0"`, `"L1"`, or `"L2"`.
    public var maxAutonomyLevel: AutomationAutonomyLevel
    /// Who approves L1/L2 publishing: `"lead"`, `"dept_lead"`, or `"admin"`.
    public var approverRole: String
    /// Kill-switch scope governing automations: `"project"`, `"automations_only"`, or `"all"`.
    public var killSwitchScope: String
    public var version: Int64

    public init(
        projectID: String,
        projectName: String,
        maxAutonomyLevel: AutomationAutonomyLevel = .l1,
        approverRole: String = "lead",
        killSwitchScope: String = "automations_only",
        version: Int64 = 1
    ) {
        self.projectID = projectID
        self.projectName = projectName
        self.maxAutonomyLevel = maxAutonomyLevel
        self.approverRole = approverRole
        self.killSwitchScope = killSwitchScope
        self.version = version
    }

    public func encodedJSON() -> String {
        struct Wire: Encodable {
            let max_autonomy: String
            let approver_role: String
            let kill_switch_scope: String
        }
        let wire = Wire(
            max_autonomy: maxAutonomyLevel.rawValue,
            approver_role: approverRole,
            kill_switch_scope: killSwitchScope
        )
        guard let data = try? JSONEncoder().encode(wire),
              let str = String(data: data, encoding: .utf8)
        else {
            return "{}"
        }
        return str
    }
}

public struct PoliciesTabPayload: Sendable, Equatable {
    public var mergeQueuedSameSender: Bool
    public var mergeQueuedVersion: Int64
    public var activeTimeEnabled: Bool
    public var activeTimeVersion: Int64
    public var promptRetentionDays: Int32
    public var promptRetentionVersion: Int64
    public var privacyNoticeVersions: [PrivacyNoticeVersionItem]
    public var policyYAML: String
    public var policyYAMLVersion: Int64
    /// WP-305 Phase 3 automation policy rows (autonomy L0–L2, approvers, kill-switch scope per project).
    public var automationPolicies: [AutomationProjectPolicyRow]

    public init(
        mergeQueuedSameSender: Bool = false,
        mergeQueuedVersion: Int64 = 1,
        activeTimeEnabled: Bool = true,
        activeTimeVersion: Int64 = 1,
        promptRetentionDays: Int32 = 180,
        promptRetentionVersion: Int64 = 1,
        privacyNoticeVersions: [PrivacyNoticeVersionItem] = [],
        policyYAML: String = "",
        policyYAMLVersion: Int64 = 1,
        automationPolicies: [AutomationProjectPolicyRow] = []
    ) {
        self.mergeQueuedSameSender = mergeQueuedSameSender
        self.mergeQueuedVersion = mergeQueuedVersion
        self.activeTimeEnabled = activeTimeEnabled
        self.activeTimeVersion = activeTimeVersion
        self.promptRetentionDays = promptRetentionDays
        self.promptRetentionVersion = promptRetentionVersion
        self.privacyNoticeVersions = privacyNoticeVersions
        self.policyYAML = policyYAML
        self.policyYAMLVersion = policyYAMLVersion
        self.automationPolicies = automationPolicies
    }
}

// MARK: - Developer Info, Signing & Checklist Wizard DTOs (Tab 7 — WP-192/193/194)

public struct AppleAccountDraft: Sendable, Equatable {
    public var id: String?
    public var programType: Guildhall_V1_AppleProgramType
    public var teamID: String
    public var accountHolderName: String
    public var accountHolderAppleID: String
    public var ascAPIKeyPath: String
    public var status: Guildhall_V1_DeveloperAccountStatus
    public var lastCheck: TestResultState?
    public var confirmedByName: String?
    public var confirmedAtMs: Int64?
    public var version: Int64

    public init(
        id: String? = nil,
        programType: Guildhall_V1_AppleProgramType = .organization,
        teamID: String = "",
        accountHolderName: String = "",
        accountHolderAppleID: String = "",
        ascAPIKeyPath: String = "",
        status: Guildhall_V1_DeveloperAccountStatus = .unconfigured,
        lastCheck: TestResultState? = nil,
        confirmedByName: String? = nil,
        confirmedAtMs: Int64? = nil,
        version: Int64 = 0
    ) {
        self.id = id
        self.programType = programType
        self.teamID = teamID
        self.accountHolderName = accountHolderName
        self.accountHolderAppleID = accountHolderAppleID
        self.ascAPIKeyPath = ascAPIKeyPath
        self.status = status
        self.lastCheck = lastCheck
        self.confirmedByName = confirmedByName
        self.confirmedAtMs = confirmedAtMs
        self.version = version
    }

    public var canConfirm: Bool {
        status == .configured && lastCheck?.state == Guildhall_V1_TestState.passed.protoEnumName
    }
}

public struct GooglePlayAccountDraft: Sendable, Equatable {
    public var id: String?
    public var developerAccountID: String
    public var accountOwner: String
    public var serviceAccountPath: String
    public var checkPackage: String
    public var playInternalEnabled: Bool
    public var status: Guildhall_V1_DeveloperAccountStatus
    public var lastCheck: TestResultState?
    public var confirmedByName: String?
    public var confirmedAtMs: Int64?
    public var version: Int64

    public init(
        id: String? = nil,
        developerAccountID: String = "",
        accountOwner: String = "",
        serviceAccountPath: String = "",
        checkPackage: String = "",
        playInternalEnabled: Bool = false,
        status: Guildhall_V1_DeveloperAccountStatus = .unconfigured,
        lastCheck: TestResultState? = nil,
        confirmedByName: String? = nil,
        confirmedAtMs: Int64? = nil,
        version: Int64 = 0
    ) {
        self.id = id
        self.developerAccountID = developerAccountID
        self.accountOwner = accountOwner
        self.serviceAccountPath = serviceAccountPath
        self.checkPackage = checkPackage
        self.playInternalEnabled = playInternalEnabled
        self.status = status
        self.lastCheck = lastCheck
        self.confirmedByName = confirmedByName
        self.confirmedAtMs = confirmedAtMs
        self.version = version
    }

    public var canConfirm: Bool {
        status == .configured && lastCheck?.state == Guildhall_V1_TestState.passed.protoEnumName
    }
}

public struct WindowsSigningStateItem: Sendable, Equatable {
    public var provider: Guildhall_V1_WindowsSigningProviderKind
    public var labelKey: String
    public var publisherSubject: String
    public var certExpiresAtMs: Int64?
    public var lastTest: TestResultState?
    public var pfxDevinfoPath: String
    public var thumbprint: String
    public var timestampURL: String
    public var testCertPRState: String?
    public var version: Int64

    public init(
        provider: Guildhall_V1_WindowsSigningProviderKind = .none,
        labelKey: String = "signing.windows.unsigned",
        publisherSubject: String = "",
        certExpiresAtMs: Int64? = nil,
        lastTest: TestResultState? = nil,
        pfxDevinfoPath: String = "",
        thumbprint: String = "",
        timestampURL: String = "",
        testCertPRState: String? = nil,
        version: Int64 = 1
    ) {
        self.provider = provider
        self.labelKey = labelKey
        self.publisherSubject = publisherSubject
        self.certExpiresAtMs = certExpiresAtMs
        self.lastTest = lastTest
        self.pfxDevinfoPath = pfxDevinfoPath
        self.thumbprint = thumbprint
        self.timestampURL = timestampURL
        self.testCertPRState = testCertPRState
        self.version = version
    }

    public static func labelKey(for kind: Guildhall_V1_WindowsSigningProviderKind) -> String {
        switch kind {
        case .selfSignedTest: return "signing.windows.testSigned"
        case .localPfx: return "mac.p19.signing.windows.signedLabel"
        case .external: return "mac.p19.signing.windows.provider.external"
        default: return "signing.windows.unsigned"
        }
    }

    public static func from(_ p: Guildhall_V1_WindowsSigningProvider) -> WindowsSigningStateItem {
        WindowsSigningStateItem(
            provider: p.provider == .unspecified ? .none : p.provider,
            labelKey: p.labelKey.isEmpty ? labelKey(for: p.provider) : p.labelKey,
            publisherSubject: p.publisherSubject,
            certExpiresAtMs: p.hasCertExpiresAt ? p.certExpiresAt : nil,
            lastTest: p.hasLastTest ? .from(p.lastTest) : nil,
            pfxDevinfoPath: p.config.pfxDevinfoPath,
            thumbprint: p.config.thumbprint,
            timestampURL: p.config.timestampURL,
            version: p.version
        )
    }
}

public struct CredentialExpiryItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let kind: String
    public let path: String
    public let appKey: String
    public let platform: Guildhall_V1_AppPlatform
    public let expiresAtMs: Int64?
    public let level: Guildhall_V1_ExpiryLevel

    public init(
        id: String,
        kind: String,
        path: String,
        appKey: String,
        platform: Guildhall_V1_AppPlatform,
        expiresAtMs: Int64?,
        level: Guildhall_V1_ExpiryLevel
    ) {
        self.id = id
        self.kind = kind
        self.path = path
        self.appKey = appKey
        self.platform = platform
        self.expiresAtMs = expiresAtMs
        self.level = level
    }

    public static func from(_ e: Guildhall_V1_CredentialExpiry) -> CredentialExpiryItem {
        CredentialExpiryItem(
            id: e.id,
            kind: e.kind,
            path: e.path,
            appKey: e.appKey,
            platform: e.platform,
            expiresAtMs: e.hasExpiresAt ? e.expiresAt : nil,
            level: e.level
        )
    }
}

public struct DevinfoRecipientItem: Sendable, Equatable, Identifiable {
    public var id: String { name }
    public let name: String
    public let publicKey: String
    public let kind: String
    public let memberID: String

    public init(name: String, publicKey: String, kind: String, memberID: String = "") {
        self.name = name
        self.publicKey = publicKey
        self.kind = kind
        self.memberID = memberID
    }

    public static func from(_ r: Guildhall_V1_Recipient) -> DevinfoRecipientItem {
        DevinfoRecipientItem(name: r.name, publicKey: r.publicKey, kind: r.kind, memberID: r.memberID)
    }
}

public struct SigningEventItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let jobID: String
    public let initiatorName: String
    public let commitSHA: String
    public let files: [String]
    public let purpose: String
    public let result: String
    public let atMs: Int64

    public init(
        id: String,
        jobID: String,
        initiatorName: String,
        commitSHA: String,
        files: [String],
        purpose: String,
        result: String,
        atMs: Int64
    ) {
        self.id = id
        self.jobID = jobID
        self.initiatorName = initiatorName
        self.commitSHA = commitSHA
        self.files = files
        self.purpose = purpose
        self.result = result
        self.atMs = atMs
    }

    public static func from(_ e: Guildhall_V1_SigningEvent) -> SigningEventItem {
        SigningEventItem(
            id: e.id,
            jobID: e.jobID,
            initiatorName: e.initiator.name,
            commitSHA: e.commitSha,
            files: e.files,
            purpose: e.purpose,
            result: e.result,
            atMs: e.at
        )
    }
}

public struct DevinfoMaintenanceState: Sendable, Equatable {
    public var pinCommitSHA: String
    public var pinnedByName: String
    public var pinnedAtMs: Int64
    public var verifyState: String
    public var latestRemoteCommit: String
    public var verifyMessage: String
    public var isolationReduced: Bool
    public var recipients: [DevinfoRecipientItem]
    public var events: [SigningEventItem]
    public var pendingMaintenance: TwoPersonActionItem?

    public init(
        pinCommitSHA: String = "",
        pinnedByName: String = "",
        pinnedAtMs: Int64 = 0,
        verifyState: String = Guildhall_V1_TestState.unspecified.protoEnumName,
        latestRemoteCommit: String = "",
        verifyMessage: String = "",
        isolationReduced: Bool = false,
        recipients: [DevinfoRecipientItem] = [],
        events: [SigningEventItem] = [],
        pendingMaintenance: TwoPersonActionItem? = nil
    ) {
        self.pinCommitSHA = pinCommitSHA
        self.pinnedByName = pinnedByName
        self.pinnedAtMs = pinnedAtMs
        self.verifyState = verifyState
        self.latestRemoteCommit = latestRemoteCommit
        self.verifyMessage = verifyMessage
        self.isolationReduced = isolationReduced
        self.recipients = recipients
        self.events = events
        self.pendingMaintenance = pendingMaintenance
    }
}

public struct DevinfoRemoteState: Sendable, Equatable {
    public var url: String
    public var authKind: Guildhall_V1_GitAuthKind
    public var secretSet: Bool
    public var sshPublicKey: String
    public var hostKeyFingerprint: String
    public var mirrorEnabled: Bool
    public var mirrorOrg: String
    public var mirrorTeam: String
    public var driftLines: [String]
    public var driftReportedAtMs: Int64?
    public var lastTest: TestResultState?
    public var version: Int64

    public init(
        url: String = "",
        authKind: Guildhall_V1_GitAuthKind = .sshDeployKey,
        secretSet: Bool = false,
        sshPublicKey: String = "",
        hostKeyFingerprint: String = "",
        mirrorEnabled: Bool = false,
        mirrorOrg: String = "",
        mirrorTeam: String = "",
        driftLines: [String] = [],
        driftReportedAtMs: Int64? = nil,
        lastTest: TestResultState? = nil,
        version: Int64 = 0
    ) {
        self.url = url
        self.authKind = authKind
        self.secretSet = secretSet
        self.sshPublicKey = sshPublicKey
        self.hostKeyFingerprint = hostKeyFingerprint
        self.mirrorEnabled = mirrorEnabled
        self.mirrorOrg = mirrorOrg
        self.mirrorTeam = mirrorTeam
        self.driftLines = driftLines
        self.driftReportedAtMs = driftReportedAtMs
        self.lastTest = lastTest
        self.version = version
    }

    public static func from(_ r: Guildhall_V1_DevinfoRemote) -> DevinfoRemoteState {
        DevinfoRemoteState(
            url: r.url,
            authKind: r.authKind == .unspecified ? .sshDeployKey : r.authKind,
            secretSet: r.secretSet,
            sshPublicKey: r.sshPublicKey,
            hostKeyFingerprint: r.hostKeyFingerprint,
            mirrorEnabled: r.teamMirror.enabled,
            mirrorOrg: r.teamMirror.org,
            mirrorTeam: r.teamMirror.team,
            driftLines: r.driftLines,
            driftReportedAtMs: r.hasDriftReportedAt ? r.driftReportedAt : nil,
            lastTest: r.hasLastTest ? .from(r.lastTest) : nil,
            version: r.version
        )
    }
}

public struct ChecklistLinkItem: Sendable, Equatable, Hashable {
    public let titleKey: String
    public let url: String

    public init(titleKey: String, url: String) {
        self.titleKey = titleKey
        self.url = url
    }
}

public struct ChecklistStepItem: Sendable, Equatable, Identifiable {
    public var id: String { "\(runID)#\(index)" }
    public let runID: String
    public let index: Int32
    public let key: String
    public var status: Guildhall_V1_ChecklistStepStatus
    public let titleEN: String
    public let titleZH: String
    public let descriptionEN: String
    public let descriptionZH: String
    public let links: [ChecklistLinkItem]
    public let command: String
    public var detail: String
    public let autoDetected: Bool
    public let required: Bool
    public var updatedAtMs: Int64?

    public init(
        runID: String,
        index: Int32,
        key: String,
        status: Guildhall_V1_ChecklistStepStatus,
        titleEN: String,
        titleZH: String,
        descriptionEN: String,
        descriptionZH: String,
        links: [ChecklistLinkItem] = [],
        command: String = "",
        detail: String = "",
        autoDetected: Bool = false,
        required: Bool = true,
        updatedAtMs: Int64? = nil
    ) {
        self.runID = runID
        self.index = index
        self.key = key
        self.status = status
        self.titleEN = titleEN
        self.titleZH = titleZH
        self.descriptionEN = descriptionEN
        self.descriptionZH = descriptionZH
        self.links = links
        self.command = command
        self.detail = detail
        self.autoDetected = autoDetected
        self.required = required
        self.updatedAtMs = updatedAtMs
    }

    public func statusChipKey() -> String {
        switch status {
        case .running: return "checklist.status.running"
        case .done: return "checklist.status.done"
        case .failed: return "checklist.status.failed"
        case .skipped: return "checklist.status.skipped"
        default: return "checklist.status.to_do"
        }
    }

    public static func from(_ s: Guildhall_V1_ChecklistStep) -> ChecklistStepItem {
        ChecklistStepItem(
            runID: s.runID,
            index: s.index,
            key: s.key,
            status: s.status,
            titleEN: s.key,
            titleZH: s.key,
            descriptionEN: s.descriptionKey,
            descriptionZH: s.descriptionKey,
            links: s.links.map { ChecklistLinkItem(titleKey: $0.titleKey, url: $0.url) },
            command: s.command,
            detail: s.detail,
            autoDetected: s.autoDetected,
            required: s.required,
            updatedAtMs: s.hasUpdatedAt ? s.updatedAt : nil
        )
    }
}

public struct ChecklistRunItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let kind: Guildhall_V1_ChecklistKind
    public let subject: String
    public let startedByName: String
    public let startedAtMs: Int64
    public var status: Guildhall_V1_ChecklistRunStatus
    public var endedAtMs: Int64?
    public var steps: [ChecklistStepItem]
    public var requiresTwoPersonLastRM: Bool

    public init(
        id: String,
        kind: Guildhall_V1_ChecklistKind,
        subject: String,
        startedByName: String,
        startedAtMs: Int64,
        status: Guildhall_V1_ChecklistRunStatus,
        endedAtMs: Int64? = nil,
        steps: [ChecklistStepItem] = [],
        requiresTwoPersonLastRM: Bool = false
    ) {
        self.id = id
        self.kind = kind
        self.subject = subject
        self.startedByName = startedByName
        self.startedAtMs = startedAtMs
        self.status = status
        self.endedAtMs = endedAtMs
        self.steps = steps
        self.requiresTwoPersonLastRM = requiresTwoPersonLastRM
    }

    public var wizardTitleKey: String {
        switch kind {
        case .addApp: return "checklist.wizard.addApp"
        case .addReleaseManager: return "checklist.wizard.addReleaseManager"
        case .removeReleaseManager: return "checklist.wizard.removeReleaseManager"
        default: return "checklist.wizard.addApp"
        }
    }

    public static func from(_ r: Guildhall_V1_ChecklistRun) -> ChecklistRunItem {
        ChecklistRunItem(
            id: r.id,
            kind: r.kind,
            subject: r.subject,
            startedByName: r.startedBy.name,
            startedAtMs: r.startedAt,
            status: r.status,
            endedAtMs: r.hasEndedAt ? r.endedAt : nil,
            steps: r.steps.map(ChecklistStepItem.from)
        )
    }
}

public struct SigningTabPayload: Sendable, Equatable {
    public var appleAccount: AppleAccountDraft
    public var googlePlayAccount: GooglePlayAccountDraft
    public var windowsSigning: WindowsSigningStateItem
    public var expiries: [CredentialExpiryItem]
    public var maintenance: DevinfoMaintenanceState
    public var devinfoRemote: DevinfoRemoteState
    public var checklists: [ChecklistRunItem]

    public init(
        appleAccount: AppleAccountDraft = AppleAccountDraft(),
        googlePlayAccount: GooglePlayAccountDraft = GooglePlayAccountDraft(),
        windowsSigning: WindowsSigningStateItem = WindowsSigningStateItem(),
        expiries: [CredentialExpiryItem] = [],
        maintenance: DevinfoMaintenanceState = DevinfoMaintenanceState(),
        devinfoRemote: DevinfoRemoteState = DevinfoRemoteState(),
        checklists: [ChecklistRunItem] = []
    ) {
        self.appleAccount = appleAccount
        self.googlePlayAccount = googlePlayAccount
        self.windowsSigning = windowsSigning
        self.expiries = expiries
        self.maintenance = maintenance
        self.devinfoRemote = devinfoRemote
        self.checklists = checklists
    }
}

// MARK: - Budgets DTOs (Tab 8 — WP-199 Unlimited Default)

public enum BudgetLimitUnit: String, CaseIterable, Sendable, Identifiable {
    case currencyUSD = "usd"
    case tokens = "tokens"

    public var id: String { rawValue }
}

/// One P19 › Budgets row. `capMicro == nil` ALWAYS means Unlimited (R50 / WP-199).
public struct BudgetRowItem: Sendable, Equatable, Identifiable {
    public var id: String { "\(scopeKind):\(scopeID):\(period)" }
    public let scopeKind: String // "organization" | "project" | "member" | "thread"
    public let scopeID: String
    public let displayName: String
    public let period: String // "month" | "week" | "day"
    /// `nil` means Unlimited. NEVER display any budget warning/banner/wait element when nil!
    public var capMicro: Int64?
    /// Optional token-based cap representation when user chooses token limits (stored as micro-scaled or integer tokens).
    public var capTokens: Int64?
    /// Monthly spend in micro-USD — ALWAYS displayed regardless of whether `capMicro` is set.
    public var spentMicro: Int64

    public init(
        scopeKind: String,
        scopeID: String,
        displayName: String,
        period: String = "month",
        capMicro: Int64? = nil,
        capTokens: Int64? = nil,
        spentMicro: Int64 = 0
    ) {
        self.scopeKind = scopeKind
        self.scopeID = scopeID
        self.displayName = displayName
        self.period = period
        self.capMicro = capMicro
        self.capTokens = capTokens
        self.spentMicro = spentMicro
    }

    public var isUnlimited: Bool {
        capMicro == nil && capTokens == nil
    }

    public var scopeTitleKey: String {
        switch scopeKind {
        case "organization": return "budget.scope.organization"
        case "project": return "budget.scope.project"
        case "member": return "budget.scope.member"
        default: return "budget.scope.thread"
        }
    }

    public var formattedSpendUSD: String {
        let dollars = Double(spentMicro) / 1_000_000.0
        return String(format: "$%.2f", dollars)
    }

    public func formattedCap(locale: GuildLocale) -> String {
        if let capMicro {
            return String(format: "$%.2f", Double(capMicro) / 1_000_000.0)
        }
        if let capTokens {
            return locale == .zhHans ? "\(capTokens) tokens" : "\(capTokens) tokens"
        }
        return MacL10n.string("budget.unlimited", locale: locale)
    }
}

public struct AdminPeopleAuditEntry: Sendable, Equatable, Identifiable {
    public var id: Int64 { seq }
    public let seq: Int64
    public let atMs: Int64
    public let actor: String
    public let action: String
    public let target: String
    public let detailsJSON: String

    public init(seq: Int64, atMs: Int64, actor: String, action: String, target: String, detailsJSON: String) {
        self.seq = seq
        self.atMs = atMs
        self.actor = actor
        self.action = action
        self.target = target
        self.detailsJSON = detailsJSON
    }
}

// MARK: - Service Client Protocol

public protocol AdminPeopleServiceClient: Sendable {
    // Tab 1: Members
    func loadMembers(query: String, includeFeishuCandidates: Bool) async throws -> MembersTabPayload
    func provisionMember(
        feishuOpenID: String,
        feishuUnionID: String,
        name: String,
        departmentID: String?,
        roles: [RoleGrantDraft],
        projectIDs: [String],
        sendInvite: Bool
    ) async throws -> MemberRecord
    func updateMember(
        memberID: String,
        expectedVersion: Int64,
        name: String?,
        departmentID: String?,
        language: String?,
        projectIDs: [String]
    ) async throws -> MemberRecord
    func deactivateMember(memberID: String, reason: String, confirmName: String) async throws -> DeactivateMemberOutcome
    func reactivateMember(memberID: String, reason: String) async throws -> MemberRecord

    // Tab 2: Roles & "Who can do what"
    func loadRolesTab() async throws -> RolesTabPayload
    func grantRole(memberID: String, role: Guildhall_V1_Role, scope: String, expiresAtMs: Int64?, reason: String) async throws -> GrantRoleOutcome
    func revokeRole(memberID: String, role: Guildhall_V1_Role, scope: String, reason: String) async throws -> RevokeRoleOutcome
    func confirmTwoPersonAction(requestID: String, actingMemberID: String?, actingRoles: MacMemberRoleSet?) async throws -> TwoPersonActionItem
    func cancelTwoPersonAction(requestID: String, reason: String) async throws -> TwoPersonActionItem
    func startOwnershipTransfer(toMemberID: String) async throws -> OwnershipTransferRecord
    func getEffectivePermissions(memberID: String, scope: String?) async throws -> [EffectivePermissionRow]

    // Tab 3: On-duty
    func loadOnDutyTab() async throws -> OnDutyTabPayload
    func saveOnDutyRoster(roster: OnDutyRosterItem, slots: [OnDutySlotItem], expectedVersion: Int64) async throws -> OnDutyTabPayload
    func sendOnDutyTestAlert() async throws -> OnDutyTestAlertResult

    // Tab 4: Handovers
    func loadHandovers() async throws -> [HandoverChecklist]
    func startOrGetHandover(memberID: String, start: Bool) async throws -> HandoverChecklist
    func resolveHandoverItem(
        itemID: String,
        action: Guildhall_V1_HandoverAction,
        toMemberID: String?,
        note: String,
        actingRoles: MacMemberRoleSet?
    ) async throws -> HandoverChecklist

    // Tab 5: Policies
    func loadPoliciesTab() async throws -> PoliciesTabPayload
    func updateMergeQueuedPolicy(enabled: Bool, expectedVersion: Int64) async throws -> PoliciesTabPayload
    func updateActiveTimeSetting(enabled: Bool, expectedVersion: Int64) async throws -> PoliciesTabPayload
    func updatePromptRetentionSetting(days: Int32, expectedVersion: Int64) async throws -> PoliciesTabPayload
    func publishPrivacyNotice(textEN: String, textZH: String, basedOnVersion: Int32) async throws -> PoliciesTabPayload
    func updatePolicyYAML(yaml: String, expectedVersion: Int64) async throws -> PoliciesTabPayload
    func updateAutomationPolicy(
        projectID: String,
        maxAutonomyLevel: AutomationAutonomyLevel,
        approverRole: String,
        killSwitchScope: String,
        expectedVersion: Int64
    ) async throws -> PoliciesTabPayload

    // Tab 7: Developer info, signing & checklist wizards (WP-192 / WP-193 / WP-194)
    func loadSigningTab() async throws -> SigningTabPayload
    func saveAppleAccount(_ draft: AppleAccountDraft) async throws -> AppleAccountDraft
    func saveGooglePlayAccount(_ draft: GooglePlayAccountDraft) async throws -> GooglePlayAccountDraft
    func checkDeveloperAccount(id: String, platform: Guildhall_V1_DeveloperPlatform) async throws -> (TestResultState, AppleAccountDraft?, GooglePlayAccountDraft?)
    func confirmDeveloperAccount(id: String, platform: Guildhall_V1_DeveloperPlatform) async throws -> (AppleAccountDraft?, GooglePlayAccountDraft?)
    func setWindowsSigningProvider(
        kind: Guildhall_V1_WindowsSigningProviderKind,
        pfxPath: String,
        thumbprint: String,
        timestampURL: String,
        reason: String,
        expectedVersion: Int64
    ) async throws -> WindowsSigningStateItem
    func createWindowsTestCertificate() async throws -> WindowsSigningStateItem
    func testWindowsSigning() async throws -> TestResultState
    func useLatestDevinfo(expectedCommit: String) async throws -> DevinfoMaintenanceState
    func startSigningMaintenance(kind: Guildhall_V1_SigningMaintenanceKind, appKey: String, reason: String) async throws -> DevinfoMaintenanceState
    func saveDevinfoRemote(
        url: String,
        authKind: Guildhall_V1_GitAuthKind,
        token: String?,
        generateSSHKey: Bool,
        mirrorEnabled: Bool,
        mirrorOrg: String,
        mirrorTeam: String,
        confirmHostKey: String?,
        expectedVersion: Int64
    ) async throws -> DevinfoRemoteState
    func testDevinfoRemote(url: String, authKind: Guildhall_V1_GitAuthKind, token: String?) async throws -> TestResultState
    func startChecklist(kind: Guildhall_V1_ChecklistKind, subject: String) async throws -> ChecklistRunItem
    func getChecklist(runID: String) async throws -> ChecklistRunItem
    func updateChecklistStep(runID: String, index: Int32, status: Guildhall_V1_ChecklistStepStatus, detail: String) async throws -> ChecklistRunItem

    // Tab 8: Budgets (WP-199)
    func loadBudgetsTab() async throws -> [BudgetRowItem]
    func saveBudget(scopeKind: String, scopeID: String, period: String, capMicro: Int64?, capTokens: Int64?) async throws -> BudgetRowItem

    // Audit inspection (WP-184 Acceptance g)
    func listAudit(limit: Int32) async throws -> [AdminPeopleAuditEntry]
}

// MARK: - Live Connect RPC Adapter

public final class RPCAdminPeopleServiceClient: AdminPeopleServiceClient, @unchecked Sendable {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func loadMembers(query: String, includeFeishuCandidates: Bool) async throws -> MembersTabPayload {
        var req = Guildhall_V1_AdminServiceListMembersRequest()
        req.query = query
        req.includeFeishuCandidates = includeFeishuCandidates
        let resp = try await rpc.listAdminMembers(req)
        return MembersTabPayload(
            members: resp.members.map(MemberRecord.from),
            feishuCandidates: resp.feishuCandidates.map(FeishuCandidateItem.from)
        )
    }

    public func provisionMember(
        feishuOpenID: String,
        feishuUnionID: String,
        name: String,
        departmentID: String?,
        roles: [RoleGrantDraft],
        projectIDs: [String],
        sendInvite: Bool
    ) async throws -> MemberRecord {
        var req = Guildhall_V1_ProvisionMemberRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.feishuOpenID = feishuOpenID
        req.feishuUnionID = feishuUnionID
        req.name = name
        if let departmentID, !departmentID.isEmpty {
            req.departmentID = departmentID
        }
        req.roles = roles.map { draft in
            var input = Guildhall_V1_RoleGrantInput()
            input.role = draft.role
            input.scope = draft.scope
            if let exp = draft.expiresAtMs { input.expiresAt = exp }
            return input
        }
        req.projectIds = projectIDs
        req.sendInvite = sendInvite
        let resp = try await rpc.provisionMember(req)
        return MemberRecord.from(resp.member)
    }

    public func updateMember(
        memberID: String,
        expectedVersion: Int64,
        name: String?,
        departmentID: String?,
        language: String?,
        projectIDs: [String]
    ) async throws -> MemberRecord {
        var patch = Guildhall_V1_MemberPatch()
        if let name, !name.isEmpty { patch.name = name }
        if let departmentID { patch.departmentID = departmentID }
        if let language, !language.isEmpty { patch.language = language }
        patch.setProjectIds = true
        patch.projectIds = projectIDs

        var req = Guildhall_V1_UpdateMemberRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.memberID = memberID
        req.expectedVersion = expectedVersion
        req.patch = patch
        let resp = try await rpc.updateMember(req)
        return MemberRecord.from(resp.member)
    }

    public func deactivateMember(memberID: String, reason: String, confirmName: String) async throws -> DeactivateMemberOutcome {
        let resp = try await rpc.deactivateMember(memberID: memberID, reason: reason, confirmName: confirmName)
        return DeactivateMemberOutcome(member: MemberRecord.from(resp.member), handoverID: resp.handoverID)
    }

    public func reactivateMember(memberID: String, reason: String) async throws -> MemberRecord {
        let resp = try await rpc.reactivateMember(memberID: memberID, reason: reason)
        return MemberRecord.from(resp.member)
    }

    public func loadRolesTab() async throws -> RolesTabPayload {
        async let rolesResp = rpc.listRoles()
        async let tpResp = rpc.listTwoPersonActions(states: [.pending, .soloDelayed])
        let (r, tp) = try await (rolesResp, tpResp)
        return RolesTabPayload(
            grants: r.grants.map(RoleGrantRecord.from),
            pendingTwoPerson: tp.requests.map(TwoPersonActionItem.from),
            pendingTransfer: nil
        )
    }

    public func grantRole(
        memberID: String,
        role: Guildhall_V1_Role,
        scope: String,
        expiresAtMs: Int64?,
        reason: String
    ) async throws -> GrantRoleOutcome {
        var req = Guildhall_V1_GrantRoleRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.memberID = memberID
        req.role = role
        req.scope = scope
        if let expiresAtMs { req.expiresAt = expiresAtMs }
        req.reason = reason
        let resp = try await rpc.grantRole(req)
        let grant = resp.hasGrant ? RoleGrantRecord.from(resp.grant) : nil
        let tp: TwoPersonActionItem? = resp.hasTwoPerson
            ? TwoPersonActionItem(
                id: resp.twoPerson.twoPersonRequestID,
                action: .grantSuperAdmin,
                target: memberID,
                summary: "Grant super_admin to \(memberID)",
                initiator: MemberRefState(),
                initiatedAtMs: Int64(Date().timeIntervalSince1970 * 1000),
                expiresAtMs: resp.twoPerson.expiresAt,
                needsSuperAdmin: true,
                state: resp.twoPerson.state,
                soloDueAtMs: resp.twoPerson.hasSoloDueAt ? resp.twoPerson.soloDueAt : nil
            )
            : nil
        return GrantRoleOutcome(grant: grant, twoPersonPending: tp)
    }

    public func revokeRole(memberID: String, role: Guildhall_V1_Role, scope: String, reason: String) async throws -> RevokeRoleOutcome {
        var req = Guildhall_V1_RevokeRoleRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.memberID = memberID
        req.role = role
        req.scope = scope
        req.reason = reason
        let resp = try await rpc.revokeRole(req)
        let tp: TwoPersonActionItem? = resp.hasTwoPerson
            ? TwoPersonActionItem(
                id: resp.twoPerson.twoPersonRequestID,
                action: role == .superAdmin ? .revokeSuperAdmin : .revokeLastReleaseManager,
                target: memberID,
                summary: "Revoke \(WP180PermissionCatalog.roleSlug(role)) from \(memberID)",
                initiator: MemberRefState(),
                initiatedAtMs: Int64(Date().timeIntervalSince1970 * 1000),
                expiresAtMs: resp.twoPerson.expiresAt,
                needsSuperAdmin: role == .superAdmin,
                state: resp.twoPerson.state
            )
            : nil
        return RevokeRoleOutcome(twoPersonPending: tp, handoverID: resp.handoverID)
    }

    public func confirmTwoPersonAction(
        requestID: String,
        actingMemberID _: String?,
        actingRoles _: MacMemberRoleSet?
    ) async throws -> TwoPersonActionItem {
        let resp = try await rpc.confirmTwoPersonAction(requestID: requestID)
        return TwoPersonActionItem.from(resp.request)
    }

    public func cancelTwoPersonAction(requestID: String, reason: String) async throws -> TwoPersonActionItem {
        let resp = try await rpc.cancelTwoPersonAction(requestID: requestID, reason: reason)
        return TwoPersonActionItem.from(resp.request)
    }

    public func startOwnershipTransfer(toMemberID: String) async throws -> OwnershipTransferRecord {
        let resp = try await rpc.startOwnershipTransfer(toMemberID: toMemberID)
        return OwnershipTransferRecord.from(resp.transfer)
    }

    public func getEffectivePermissions(memberID: String, scope: String?) async throws -> [EffectivePermissionRow] {
        let resp = try await rpc.getEffectivePermissions(memberID: memberID, scope: scope)
        return resp.permissions.map { p in
            let grant = p.hasSourceGrant ? RoleGrantRecord.from(p.sourceGrant) : nil
            return EffectivePermissionRow(
                permissionID: p.permission,
                scope: p.scope,
                allowed: p.allowed,
                sourceGrant: grant,
                sourceGrantorName: grant?.grantedBy
            )
        }
    }

    public func loadOnDutyTab() async throws -> OnDutyTabPayload {
        async let rosterResp = rpc.getOnDutyRoster()
        async let nowResp = rpc.getOnDutyNow()
        let (r, n) = try await (rosterResp, nowResp)
        let roster: OnDutyRosterItem? = r.hasRoster && !r.roster.id.isEmpty ? OnDutyRosterItem.from(r.roster) : nil
        return OnDutyTabPayload(
            roster: roster,
            slots: r.slots.map(OnDutySlotItem.from),
            now: n.hasOnDuty ? OnDutyNowState.from(n.onDuty) : OnDutyNowState()
        )
    }

    public func saveOnDutyRoster(
        roster: OnDutyRosterItem,
        slots: [OnDutySlotItem],
        expectedVersion: Int64
    ) async throws -> OnDutyTabPayload {
        var protoRoster = Guildhall_V1_OnDutyRoster()
        protoRoster.id = roster.id
        protoRoster.name = roster.name
        protoRoster.timezone = roster.timezone
        protoRoster.rotation = roster.rotation
        protoRoster.handoffTime = roster.handoffTime
        protoRoster.enabled = roster.enabled
        protoRoster.version = roster.version
        protoRoster.weeklyStartDate = roster.weeklyStartDate
        protoRoster.weeklyPrimaryMemberIds = roster.weeklyPrimaryMemberIDs
        protoRoster.weeklyBackupMemberIds = roster.weeklyBackupMemberIDs

        var req = Guildhall_V1_SaveOnDutyRosterRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.roster = protoRoster
        req.slots = slots.map { s in
            var ps = Guildhall_V1_OnDutySlot()
            ps.id = s.id
            ps.rosterID = roster.id
            var ref = Guildhall_V1_MemberRef()
            ref.memberID = s.memberID
            ref.name = s.memberName
            ps.member = ref
            ps.kind = s.kind
            ps.startsAt = s.startsAtMs
            ps.endsAt = s.endsAtMs
            return ps
        }
        req.expectedVersion = expectedVersion
        let resp = try await rpc.saveOnDutyRoster(req)
        let nowResp = try? await rpc.getOnDutyNow()
        return OnDutyTabPayload(
            roster: resp.hasRoster ? OnDutyRosterItem.from(resp.roster) : roster,
            slots: resp.slots.map(OnDutySlotItem.from),
            now: (nowResp?.hasOnDuty == true) ? OnDutyNowState.from(nowResp!.onDuty) : OnDutyNowState()
        )
    }

    public func sendOnDutyTestAlert() async throws -> OnDutyTestAlertResult {
        let now = try await rpc.getOnDutyNow()
        let routed = now.onDuty.hasPrimary && !now.onDuty.primary.name.isEmpty
            ? now.onDuty.primary.name
            : "All admins"
        return OnDutyTestAlertResult(
            alertID: "alt_test_\(GuildUUIDv7.generate().prefix(8))",
            routedToName: routed,
            sentAtMs: Int64(Date().timeIntervalSince1970 * 1000)
        )
    }

    public func loadHandovers() async throws -> [HandoverChecklist] {
        // AdminService exposes GetHandover by member/handover id; gather open handovers across deactivated/known members.
        let membersResp = try await rpc.listAdminMembers(query: "")
        var found: [HandoverChecklist] = []
        var seen: Set<String> = []
        for m in membersResp.members {
            if let resp = try? await rpc.getHandover(memberID: m.id, start: false),
               resp.hasHandover,
               !resp.handover.id.isEmpty,
               !seen.contains(resp.handover.id)
            {
                seen.insert(resp.handover.id)
                found.append(HandoverChecklist.from(resp.handover))
            }
        }
        return found.sorted { $0.startedAtMs > $1.startedAtMs }
    }

    public func startOrGetHandover(memberID: String, start: Bool) async throws -> HandoverChecklist {
        let resp = try await rpc.getHandover(memberID: memberID, start: start)
        return HandoverChecklist.from(resp.handover)
    }

    public func resolveHandoverItem(
        itemID: String,
        action: Guildhall_V1_HandoverAction,
        toMemberID: String?,
        note: String,
        actingRoles _: MacMemberRoleSet?
    ) async throws -> HandoverChecklist {
        let resp = try await rpc.resolveHandoverItem(itemID: itemID, action: action, toMemberID: toMemberID, note: note)
        let refreshed = try await rpc.getHandover(handoverID: resp.item.handoverID, start: false)
        return HandoverChecklist.from(refreshed.handover)
    }

    public func loadPoliciesTab() async throws -> PoliciesTabPayload {
        async let polResp = rpc.getPolicies()
        async let setResp = rpc.getSettings(scope: .hub, keys: ["privacy.active_time.enabled", "privacy.prompt_retention_days"])
        async let privResp = rpc.getPrivacyNotice()
        let (pol, set, priv) = try await (polResp, setResp, privResp)

        var payload = PoliciesTabPayload()
        var parsedAutoPolicies: [AutomationProjectPolicyRow] = []
        for p in pol.policies {
            if p.key == "turn.queue.merge_same_sender" {
                payload.mergeQueuedSameSender = (p.valueJson.trimmingCharacters(in: .whitespacesAndNewlines) == "true")
                payload.mergeQueuedVersion = p.version
            } else if p.key == "policy.yaml" || p.key == "default" {
                payload.policyYAML = p.valueJson
                payload.policyYAMLVersion = p.version
            } else if p.key.hasPrefix("automation.policy.") {
                let projectID = String(p.key.dropFirst("automation.policy.".count))
                struct Wire: Decodable {
                    let max_autonomy: String?
                    let approver_role: String?
                    let kill_switch_scope: String?
                }
                let decoded = p.valueJson.data(using: .utf8).flatMap { try? JSONDecoder().decode(Wire.self, from: $0) }
                parsedAutoPolicies.append(AutomationProjectPolicyRow(
                    projectID: projectID,
                    projectName: projectID,
                    maxAutonomyLevel: AutomationAutonomyLevel.from(decoded?.max_autonomy ?? "L1"),
                    approverRole: decoded?.approver_role ?? "lead",
                    killSwitchScope: decoded?.kill_switch_scope ?? "automations_only",
                    version: p.version
                ))
            }
        }
        payload.automationPolicies = parsedAutoPolicies
        for s in set.settings {
            if s.key == "privacy.active_time.enabled" {
                payload.activeTimeEnabled = (s.valueJson.trimmingCharacters(in: .whitespacesAndNewlines) != "false")
                payload.activeTimeVersion = s.version
            } else if s.key == "privacy.prompt_retention_days", let days = Int32(s.valueJson.trimmingCharacters(in: .whitespacesAndNewlines)) {
                payload.promptRetentionDays = days
                payload.promptRetentionVersion = s.version
            }
        }
        if priv.hasNotice {
            payload.privacyNoticeVersions = [
                PrivacyNoticeVersionItem(
                    version: priv.notice.version,
                    textEN: priv.notice.textEn,
                    textZH: priv.notice.textZh,
                    publishedAtMs: priv.notice.publishedAt,
                    publishedByName: priv.notice.publishedBy.name
                ),
            ]
        }
        return payload
    }

    public func updateMergeQueuedPolicy(enabled: Bool, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        _ = try await rpc.updatePolicy(key: "turn.queue.merge_same_sender", valueJSON: enabled ? "true" : "false", expectedVersion: expectedVersion)
        return try await loadPoliciesTab()
    }

    public func updateActiveTimeSetting(enabled: Bool, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        _ = try await rpc.updateSettings(scope: .hub, key: "privacy.active_time.enabled", valueJSON: enabled ? "true" : "false", expectedVersion: expectedVersion)
        return try await loadPoliciesTab()
    }

    public func updatePromptRetentionSetting(days: Int32, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        _ = try await rpc.updateSettings(scope: .hub, key: "privacy.prompt_retention_days", valueJSON: String(days), expectedVersion: expectedVersion)
        return try await loadPoliciesTab()
    }

    public func publishPrivacyNotice(textEN: String, textZH: String, basedOnVersion: Int32) async throws -> PoliciesTabPayload {
        _ = try await rpc.publishPrivacyNotice(textEN: textEN, textZH: textZH, basedOnVersion: basedOnVersion)
        return try await loadPoliciesTab()
    }

    public func updatePolicyYAML(yaml: String, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        _ = try await rpc.updatePolicy(key: "policy.yaml", valueJSON: yaml, expectedVersion: expectedVersion)
        return try await loadPoliciesTab()
    }

    public func updateAutomationPolicy(
        projectID: String,
        maxAutonomyLevel: AutomationAutonomyLevel,
        approverRole: String,
        killSwitchScope: String,
        expectedVersion: Int64
    ) async throws -> PoliciesTabPayload {
        let row = AutomationProjectPolicyRow(
            projectID: projectID,
            projectName: projectID,
            maxAutonomyLevel: maxAutonomyLevel,
            approverRole: approverRole,
            killSwitchScope: killSwitchScope,
            version: expectedVersion
        )
        _ = try await rpc.updatePolicy(
            key: "automation.policy.\(projectID)",
            valueJSON: row.encodedJSON(),
            expectedVersion: expectedVersion
        )
        return try await loadPoliciesTab()
    }

    public func loadSigningTab() async throws -> SigningTabPayload {
        async let accountsResp = rpc.listDeveloperAccounts()
        async let winResp = rpc.getWindowsSigningProvider()
        async let expResp = rpc.listCredentialExpiries()
        async let ovResp = rpc.getSigningOverview()
        async let evResp = rpc.listSigningEvents(limit: 50)
        async let remResp = rpc.getDevinfoRemote()

        let (accounts, win, exp, ov, ev, rem) = try await (accountsResp, winResp, expResp, ovResp, evResp, remResp)
        var apple = AppleAccountDraft()
        var play = GooglePlayAccountDraft()
        for acc in accounts.accounts {
            switch acc.platform {
            case .apple:
                apple = Self.appleDraft(from: acc)
            case .googlePlay:
                play = Self.playDraft(from: acc)
            default:
                break
            }
        }
        let maintenance = DevinfoMaintenanceState(
            pinCommitSHA: ov.pin.commitSha,
            pinnedByName: ov.pin.pinnedBy.name,
            pinnedAtMs: ov.pin.pinnedAt,
            verifyState: ov.verify.state.protoEnumName,
            latestRemoteCommit: ov.verify.latestRemoteCommit,
            verifyMessage: ov.verify.message,
            isolationReduced: ov.isolationReduced,
            recipients: ov.recipients.map(DevinfoRecipientItem.from),
            events: ev.events.map(SigningEventItem.from)
        )
        return SigningTabPayload(
            appleAccount: apple,
            googlePlayAccount: play,
            windowsSigning: win.hasProvider ? WindowsSigningStateItem.from(win.provider) : WindowsSigningStateItem(),
            expiries: exp.expiries.map(CredentialExpiryItem.from),
            maintenance: maintenance,
            devinfoRemote: rem.hasRemote ? DevinfoRemoteState.from(rem.remote) : DevinfoRemoteState(),
            checklists: []
        )
    }

    public func saveAppleAccount(_ draft: AppleAccountDraft) async throws -> AppleAccountDraft {
        var fields = Guildhall_V1_AppleAccountFields()
        fields.programType = draft.programType
        fields.teamID = draft.teamID
        fields.accountHolderName = draft.accountHolderName
        fields.accountHolderAppleID = draft.accountHolderAppleID
        fields.ascApiKeyPath = draft.ascAPIKeyPath

        var req = Guildhall_V1_SaveDeveloperAccountRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let id = draft.id, !id.isEmpty { req.id = id }
        req.platform = .apple
        req.apple = fields
        req.expectedVersion = draft.version
        let resp = try await rpc.saveDeveloperAccount(req)
        return Self.appleDraft(from: resp.account)
    }

    public func saveGooglePlayAccount(_ draft: GooglePlayAccountDraft) async throws -> GooglePlayAccountDraft {
        var fields = Guildhall_V1_GooglePlayAccountFields()
        fields.developerAccountID = draft.developerAccountID
        fields.accountOwner = draft.accountOwner
        fields.serviceAccountPath = draft.serviceAccountPath
        fields.playInternalEnabled = draft.playInternalEnabled
        fields.checkPackage = draft.checkPackage

        var req = Guildhall_V1_SaveDeveloperAccountRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let id = draft.id, !id.isEmpty { req.id = id }
        req.platform = .googlePlay
        req.googlePlay = fields
        req.expectedVersion = draft.version
        let resp = try await rpc.saveDeveloperAccount(req)
        return Self.playDraft(from: resp.account)
    }

    public func checkDeveloperAccount(
        id: String,
        platform: Guildhall_V1_DeveloperPlatform
    ) async throws -> (TestResultState, AppleAccountDraft?, GooglePlayAccountDraft?) {
        let resp = try await rpc.checkDeveloperAccount(id: id)
        let test = TestResultState.from(resp.result)
        switch platform {
        case .apple:
            return (test, Self.appleDraft(from: resp.account), nil)
        case .googlePlay:
            return (test, nil, Self.playDraft(from: resp.account))
        default:
            return (test, nil, nil)
        }
    }

    public func confirmDeveloperAccount(
        id: String,
        platform: Guildhall_V1_DeveloperPlatform
    ) async throws -> (AppleAccountDraft?, GooglePlayAccountDraft?) {
        let resp = try await rpc.confirmDeveloperAccount(id: id)
        switch platform {
        case .apple:
            return (Self.appleDraft(from: resp.account), nil)
        case .googlePlay:
            return (nil, Self.playDraft(from: resp.account))
        default:
            return (nil, nil)
        }
    }

    public func setWindowsSigningProvider(
        kind: Guildhall_V1_WindowsSigningProviderKind,
        pfxPath: String,
        thumbprint: String,
        timestampURL: String,
        reason: String,
        expectedVersion: Int64
    ) async throws -> WindowsSigningStateItem {
        var cfg = Guildhall_V1_WindowsSigningConfig()
        cfg.pfxDevinfoPath = pfxPath
        cfg.thumbprint = thumbprint
        cfg.timestampURL = timestampURL

        var req = Guildhall_V1_SetWindowsSigningProviderRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.provider = kind
        req.config = cfg
        req.reason = reason
        req.expectedVersion = expectedVersion
        let resp = try await rpc.setWindowsSigningProvider(req)
        return WindowsSigningStateItem.from(resp.provider)
    }

    public func createWindowsTestCertificate() async throws -> WindowsSigningStateItem {
        var req = Guildhall_V1_StartSigningMaintenanceRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.kind = .windowsTestCert
        req.platform = .windows
        req.reason = "Create self-signed Windows test certificate"
        _ = try await rpc.startSigningMaintenance(req)
        let win = try await rpc.getWindowsSigningProvider()
        var item = WindowsSigningStateItem.from(win.provider)
        item.testCertPRState = "proposal/windows-test-cert open"
        return item
    }

    public func testWindowsSigning() async throws -> TestResultState {
        let resp = try await rpc.testWindowsSigning()
        return TestResultState.from(resp.result)
    }

    public func useLatestDevinfo(expectedCommit: String) async throws -> DevinfoMaintenanceState {
        _ = try await rpc.useLatestDevinfo(expectedCommit: expectedCommit)
        return try await loadSigningTab().maintenance
    }

    public func startSigningMaintenance(
        kind: Guildhall_V1_SigningMaintenanceKind,
        appKey: String,
        reason: String
    ) async throws -> DevinfoMaintenanceState {
        var req = Guildhall_V1_StartSigningMaintenanceRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.kind = kind
        req.appKey = appKey
        req.reason = reason
        let resp = try await rpc.startSigningMaintenance(req)
        var state = try await loadSigningTab().maintenance
        if resp.hasTwoPerson {
            state.pendingMaintenance = TwoPersonActionItem(
                id: resp.twoPerson.twoPersonRequestID,
                action: .signingMaintenance,
                target: appKey,
                summary: reason,
                initiator: MemberRefState(),
                initiatedAtMs: Int64(Date().timeIntervalSince1970 * 1000),
                expiresAtMs: resp.twoPerson.expiresAt,
                needsSuperAdmin: false,
                state: resp.twoPerson.state
            )
        }
        return state
    }

    public func saveDevinfoRemote(
        url: String,
        authKind: Guildhall_V1_GitAuthKind,
        token: String?,
        generateSSHKey: Bool,
        mirrorEnabled: Bool,
        mirrorOrg: String,
        mirrorTeam: String,
        confirmHostKey: String?,
        expectedVersion: Int64
    ) async throws -> DevinfoRemoteState {
        var mirror = Guildhall_V1_TeamMirror()
        mirror.enabled = mirrorEnabled
        mirror.org = mirrorOrg
        mirror.team = mirrorTeam

        var req = Guildhall_V1_SaveDevinfoRemoteRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.url = url
        req.authKind = authKind
        if let token, !token.isEmpty { req.token = token }
        req.generateSshKey = generateSSHKey
        req.teamMirror = mirror
        if let confirmHostKey, !confirmHostKey.isEmpty { req.confirmHostKey = confirmHostKey }
        req.expectedVersion = expectedVersion
        let resp = try await rpc.saveDevinfoRemote(req)
        return DevinfoRemoteState.from(resp.remote)
    }

    public func testDevinfoRemote(url: String, authKind: Guildhall_V1_GitAuthKind, token: String?) async throws -> TestResultState {
        var draft = Guildhall_V1_GitRemoteDraft()
        draft.url = url
        draft.authKind = authKind
        if let token { draft.token = token }

        var req = Guildhall_V1_TestDevinfoRemoteRequest()
        req.useSaved = url.isEmpty
        req.draft = draft
        let resp = try await rpc.testDevinfoRemote(req)
        return TestResultState.from(resp.result)
    }

    public func startChecklist(kind: Guildhall_V1_ChecklistKind, subject: String) async throws -> ChecklistRunItem {
        let resp = try await rpc.startChecklist(kind: kind, subject: subject)
        return ChecklistRunItem.from(resp.run)
    }

    public func getChecklist(runID: String) async throws -> ChecklistRunItem {
        let resp = try await rpc.getChecklist(runID: runID)
        return ChecklistRunItem.from(resp.run)
    }

    public func updateChecklistStep(
        runID: String,
        index: Int32,
        status: Guildhall_V1_ChecklistStepStatus,
        detail: String
    ) async throws -> ChecklistRunItem {
        _ = try await rpc.updateChecklistStep(runID: runID, index: index, status: status, detail: detail)
        return try await getChecklist(runID: runID)
    }

    public func loadBudgetsTab() async throws -> [BudgetRowItem] {
        let resp = try await rpc.listBudgets()
        return resp.budgets.map { b in
            BudgetRowItem(
                scopeKind: b.scopeKind,
                scopeID: b.scopeID,
                displayName: b.scopeID.isEmpty ? b.scopeKind : b.scopeID,
                period: b.period.isEmpty ? "month" : b.period,
                capMicro: b.hasCapMicro ? b.capMicro : nil,
                spentMicro: b.spentMicro
            )
        }
    }

    public func saveBudget(
        scopeKind: String,
        scopeID: String,
        period: String,
        capMicro: Int64?,
        capTokens: Int64?
    ) async throws -> BudgetRowItem {
        var req = Guildhall_V1_SaveBudgetRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.scopeKind = scopeKind
        req.scopeID = scopeID
        req.period = period
        if let capMicro {
            req.capMicro = capMicro
        }
        let resp = try await rpc.saveBudget(req)
        return BudgetRowItem(
            scopeKind: resp.budget.scopeKind,
            scopeID: resp.budget.scopeID,
            displayName: resp.budget.scopeID,
            period: resp.budget.period,
            capMicro: resp.budget.hasCapMicro ? resp.budget.capMicro : nil,
            capTokens: capTokens,
            spentMicro: resp.budget.spentMicro
        )
    }

    public func listAudit(limit: Int32) async throws -> [AdminPeopleAuditEntry] {
        var req = Guildhall_V1_QueryAuditRequest()
        req.pageSize = limit
        let resp = try await rpc.queryAudit(req)
        return resp.records.map { r in
            AdminPeopleAuditEntry(
                seq: r.seq,
                atMs: r.at,
                actor: r.actor,
                action: r.action,
                target: r.target,
                detailsJSON: r.detailsJson
            )
        }
    }

    private static func appleDraft(from acc: Guildhall_V1_DeveloperAccount) -> AppleAccountDraft {
        AppleAccountDraft(
            id: acc.id,
            programType: acc.apple.programType == .unspecified ? .organization : acc.apple.programType,
            teamID: acc.apple.teamID,
            accountHolderName: acc.apple.accountHolderName,
            accountHolderAppleID: acc.apple.accountHolderAppleID,
            ascAPIKeyPath: acc.apple.ascApiKeyPath,
            status: acc.status,
            lastCheck: acc.hasLastCheck ? .from(acc.lastCheck) : nil,
            confirmedByName: acc.hasConfirmedBy ? acc.confirmedBy.name : nil,
            confirmedAtMs: acc.hasConfirmedAt ? acc.confirmedAt : nil,
            version: acc.version
        )
    }

    private static func playDraft(from acc: Guildhall_V1_DeveloperAccount) -> GooglePlayAccountDraft {
        GooglePlayAccountDraft(
            id: acc.id,
            developerAccountID: acc.googlePlay.developerAccountID,
            accountOwner: acc.googlePlay.accountOwner,
            serviceAccountPath: acc.googlePlay.serviceAccountPath,
            checkPackage: acc.googlePlay.checkPackage,
            playInternalEnabled: acc.googlePlay.playInternalEnabled,
            status: acc.status,
            lastCheck: acc.hasLastCheck ? .from(acc.lastCheck) : nil,
            confirmedByName: acc.hasConfirmedBy ? acc.confirmedBy.name : nil,
            confirmedAtMs: acc.hasConfirmedAt ? acc.confirmedAt : nil,
            version: acc.version
        )
    }
}

// MARK: - Stateful In-Memory Fake Service Client (Preview + Comprehensive Acceptance Tests)

public actor FakeAdminPeopleServiceClient: AdminPeopleServiceClient {
    public var simulatedDelayNs: UInt64 = 0
    public var simulatedUnavailableTabs: Set<AdminPeopleTab> = []
    public var failDeveloperCheckReason: String?

    public private(set) var members: [MemberRecord]
    public private(set) var feishuDirectory: [FeishuCandidateItem]
    public private(set) var grants: [RoleGrantRecord]
    public private(set) var pendingTwoPerson: [TwoPersonActionItem]
    public private(set) var pendingTransfer: OwnershipTransferRecord?
    public private(set) var onDutyRoster: OnDutyRosterItem?
    public private(set) var onDutySlots: [OnDutySlotItem]
    public private(set) var onDutyNow: OnDutyNowState
    public private(set) var handovers: [HandoverChecklist]
    public private(set) var policies: PoliciesTabPayload
    public private(set) var signing: SigningTabPayload
    public private(set) var budgets: [BudgetRowItem]
    public private(set) var auditLog: [AdminPeopleAuditEntry] = []

    private var nextSeq: Int64 = 1
    private var nowMs: Int64

    public init(
        empty: Bool = false,
        nowMs: Int64 = 1_796_083_200_000 // 2026-12-01T00:00:00Z
    ) {
        self.nowMs = nowMs

        if empty {
            self.members = []
            self.feishuDirectory = [
                FeishuCandidateItem(openID: "ou_lin", unionID: "on_lin", name: "Lin Chen", email: "lin@example.org", departmentID: "dept_eng", departmentName: "Engineering"),
                FeishuCandidateItem(openID: "ou_zhao", unionID: "on_zhao", name: "Zhao Min", email: "zhao@example.org", departmentID: "dept_mobile", departmentName: "Mobile"),
            ]
            self.grants = []
            self.pendingTwoPerson = []
            self.pendingTransfer = nil
            self.onDutyRoster = nil
            self.onDutySlots = []
            self.onDutyNow = OnDutyNowState(primary: nil, backup: nil, rosterConfigured: false)
            self.handovers = []
            self.policies = PoliciesTabPayload(
                mergeQueuedSameSender: false,
                activeTimeEnabled: true,
                promptRetentionDays: 180,
                privacyNoticeVersions: [],
                policyYAML: ""
            )
            self.signing = SigningTabPayload()
            self.budgets = []
            return
        }

        let weiGrantDate: Int64 = 1_796_083_200_000 // 2026-12-01
        let baseGrants: [RoleGrantRecord] = [
            RoleGrantRecord(memberID: "mem_wei", role: Guildhall_V1_Role.member.protoEnumName, scope: "all", grantedBy: "system", grantedAt: weiGrantDate, reason: "Base role", grantID: "mem_wei|member|all"),
            RoleGrantRecord(memberID: "mem_wei", role: Guildhall_V1_Role.superAdmin.protoEnumName, scope: "all", grantedBy: "system", grantedAt: weiGrantDate, reason: "Hub owner", grantID: "mem_wei|super_admin|all"),
            RoleGrantRecord(memberID: "mem_wei", role: Guildhall_V1_Role.releaseManager.protoEnumName, scope: "all", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Initial release manager", grantID: "mem_wei|release_manager|all"),
            RoleGrantRecord(memberID: "mem_alice", role: Guildhall_V1_Role.member.protoEnumName, scope: "all", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Base role", grantID: "mem_alice|member|all"),
            RoleGrantRecord(memberID: "mem_alice", role: Guildhall_V1_Role.admin.protoEnumName, scope: "all", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Operations admin", grantID: "mem_alice|admin|all"),
            RoleGrantRecord(memberID: "mem_bob", role: Guildhall_V1_Role.member.protoEnumName, scope: "all", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Base role", grantID: "mem_bob|member|all"),
            RoleGrantRecord(memberID: "mem_bob", role: Guildhall_V1_Role.superAdmin.protoEnumName, scope: "all", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Second super admin", grantID: "mem_bob|super_admin|all"),
            RoleGrantRecord(memberID: "mem_dev", role: Guildhall_V1_Role.member.protoEnumName, scope: "all", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Base role", grantID: "mem_dev|member|all"),
            RoleGrantRecord(memberID: "mem_dev", role: Guildhall_V1_Role.developer.protoEnumName, scope: "project:alpha", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Alpha developer", grantID: "mem_dev|developer|project:alpha"),
            RoleGrantRecord(memberID: "mem_lead", role: Guildhall_V1_Role.member.protoEnumName, scope: "all", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Base role", grantID: "mem_lead|member|all"),
            RoleGrantRecord(memberID: "mem_lead", role: Guildhall_V1_Role.lead.protoEnumName, scope: "project:alpha", grantedBy: "mem_wei", grantedAt: weiGrantDate, reason: "Alpha lead", grantID: "mem_lead|lead|project:alpha"),
        ]
        self.grants = baseGrants

        self.members = [
            MemberRecord(
                id: "mem_wei",
                name: "Wei",
                status: Guildhall_V1_MemberStatus.active.protoEnumName,
                feishuOpenID: "ou_wei",
                language: "en",
                departmentID: "dept_eng",
                departmentName: "Engineering",
                lastSignInAt: nowMs - 300_000,
                roles: baseGrants.filter { $0.memberID == "mem_wei" },
                projectIDs: ["alpha", "beta"],
                isOwner: true,
                version: 1
            ),
            MemberRecord(
                id: "mem_alice",
                name: "Alice",
                status: Guildhall_V1_MemberStatus.active.protoEnumName,
                feishuOpenID: "ou_alice",
                language: "en",
                departmentID: "dept_ops",
                departmentName: "Operations",
                lastSignInAt: nowMs - 600_000,
                roles: baseGrants.filter { $0.memberID == "mem_alice" },
                projectIDs: ["alpha", "beta"],
                isOwner: false,
                version: 1
            ),
            MemberRecord(
                id: "mem_bob",
                name: "Bob",
                status: Guildhall_V1_MemberStatus.active.protoEnumName,
                feishuOpenID: "ou_bob",
                language: "zh-Hans",
                departmentID: "dept_eng",
                departmentName: "Engineering",
                lastSignInAt: nowMs - 1_200_000,
                roles: baseGrants.filter { $0.memberID == "mem_bob" },
                projectIDs: ["alpha"],
                isOwner: false,
                version: 1
            ),
            MemberRecord(
                id: "mem_dev",
                name: "Devon",
                status: Guildhall_V1_MemberStatus.active.protoEnumName,
                feishuOpenID: "ou_devon",
                language: "en",
                departmentID: "dept_eng",
                departmentName: "Engineering",
                lastSignInAt: nowMs - 1_800_000,
                roles: baseGrants.filter { $0.memberID == "mem_dev" },
                projectIDs: ["alpha"],
                isOwner: false,
                version: 1
            ),
            MemberRecord(
                id: "mem_lead",
                name: "Mei",
                status: Guildhall_V1_MemberStatus.active.protoEnumName,
                feishuOpenID: "ou_mei",
                language: "zh-Hans",
                departmentID: "dept_eng",
                departmentName: "Engineering",
                lastSignInAt: nowMs - 900_000,
                roles: baseGrants.filter { $0.memberID == "mem_lead" },
                projectIDs: ["alpha"],
                isOwner: false,
                version: 1
            ),
        ]

        self.feishuDirectory = [
            FeishuCandidateItem(openID: "ou_lin", unionID: "on_lin", name: "Lin Chen", email: "lin@example.org", departmentID: "dept_eng", departmentName: "Engineering"),
            FeishuCandidateItem(openID: "ou_zhao", unionID: "on_zhao", name: "Zhao Min", email: "zhao@example.org", departmentID: "dept_mobile", departmentName: "Mobile"),
        ]
        self.pendingTwoPerson = []
        self.pendingTransfer = nil

        self.onDutyRoster = OnDutyRosterItem(
            id: "ros_primary",
            name: "Hub Ops Rotation",
            timezone: "Asia/Shanghai",
            rotation: .weekly,
            handoffTime: "09:00",
            enabled: true,
            version: 1,
            weeklyStartDate: "2026-12-01",
            weeklyPrimaryMemberIDs: ["mem_alice", "mem_wei"],
            weeklyBackupMemberIDs: ["mem_bob", "mem_alice"]
        )
        self.onDutySlots = [
            OnDutySlotItem(id: "slot_1", rosterID: "ros_primary", memberID: "mem_alice", memberName: "Alice", kind: .primary, startsAtMs: nowMs, endsAtMs: nowMs + 7 * 86_400_000),
            OnDutySlotItem(id: "slot_2", rosterID: "ros_primary", memberID: "mem_bob", memberName: "Bob", kind: .backup, startsAtMs: nowMs, endsAtMs: nowMs + 7 * 86_400_000),
        ]
        self.onDutyNow = OnDutyNowState(
            primary: OnDutyPersonState(memberID: "mem_alice", name: "Alice", until: nowMs + 3 * 86_400_000),
            backup: OnDutyPersonState(memberID: "mem_bob", name: "Bob", until: nowMs + 3 * 86_400_000),
            rosterConfigured: true
        )

        self.handovers = []

        self.policies = PoliciesTabPayload(
            mergeQueuedSameSender: false,
            mergeQueuedVersion: 1,
            activeTimeEnabled: true,
            activeTimeVersion: 1,
            promptRetentionDays: 180,
            promptRetentionVersion: 1,
            privacyNoticeVersions: [
                PrivacyNoticeVersionItem(
                    version: 1,
                    textEN: "Guild Hall records, for each account: the time the Guild Hall app is open and in the foreground (active time); the prompts and messages you send, kept for 180 days; and, if the app crashes, a crash report with the app version, build number, platform, OS version, device class, stack trace, error code and time. You can turn crash reports off in Settings. Guild Hall never records: keystrokes, screen content, activity outside the Guild Hall app, location, camera or microphone, or the text of private threads for ledgers and dashboards.",
                    textZH: "Guild Hall 会为每个账号记录：Guild Hall 应用处于打开并在前台的时间（活跃时间）；你发送的提示词和消息，保留 180 天；以及应用崩溃时的崩溃报告，内容为应用版本、构建号、平台、系统版本、设备类别、堆栈、错误码和时间。你可以在设置中关闭崩溃报告。Guild Hall 从不记录：按键、屏幕内容、Guild Hall 应用以外的活动、位置、摄像头或麦克风，也不会把私有会话的文字用于台账和仪表盘。",
                    publishedAtMs: weiGrantDate,
                    publishedByName: "Wei",
                    ackedCount: 4,
                    totalMembersCount: 5
                ),
            ],
            policyYAML: "schema_version: 1\nsettings:\n  turn:\n    queue:\n      merge_same_sender: false\n",
            policyYAMLVersion: 1,
            automationPolicies: [
                AutomationProjectPolicyRow(
                    projectID: "prj_core",
                    projectName: "Guild Hall Core",
                    maxAutonomyLevel: .l1,
                    approverRole: "lead",
                    killSwitchScope: "automations_only",
                    version: 1
                ),
                AutomationProjectPolicyRow(
                    projectID: "prj_mobile",
                    projectName: "Mobile Apps",
                    maxAutonomyLevel: .l0,
                    approverRole: "dept_lead",
                    killSwitchScope: "project",
                    version: 1
                ),
            ]
        )

        self.signing = SigningTabPayload(
            appleAccount: AppleAccountDraft(
                id: nil,
                programType: .organization,
                teamID: "",
                accountHolderName: "",
                accountHolderAppleID: "",
                ascAPIKeyPath: "",
                status: .unconfigured
            ),
            googlePlayAccount: GooglePlayAccountDraft(
                id: nil,
                developerAccountID: "",
                accountOwner: "",
                serviceAccountPath: "",
                checkPackage: "",
                playInternalEnabled: false,
                status: .unconfigured
            ),
            windowsSigning: WindowsSigningStateItem(
                provider: .none,
                labelKey: "signing.windows.unsigned",
                version: 1
            ),
            expiries: [
                CredentialExpiryItem(
                    id: "exp_apple_dist",
                    kind: "apple_distribution_cert",
                    path: "apple/certs/dist.cer",
                    appKey: "guild-hall",
                    platform: .apple,
                    expiresAtMs: nowMs + 45 * 86_400_000,
                    level: .ok
                ),
                CredentialExpiryItem(
                    id: "exp_win_none",
                    kind: "windows_signing_cert",
                    path: "",
                    appKey: "guild-hall",
                    platform: .windows,
                    expiresAtMs: nil,
                    level: .informational
                ),
            ],
            maintenance: DevinfoMaintenanceState(
                pinCommitSHA: "a1b2c3d4e5f60000",
                pinnedByName: "Wei",
                pinnedAtMs: weiGrantDate,
                verifyState: Guildhall_V1_TestState.passed.protoEnumName,
                latestRemoteCommit: "f0e1d2c3b4a59999",
                verifyMessage: "devinfo verify passed",
                isolationReduced: false,
                recipients: [
                    DevinfoRecipientItem(name: "hub", publicKey: "age1hubexamplekey0001", kind: "hub"),
                    DevinfoRecipientItem(name: "break-glass", publicKey: "age1breakglassexample0002", kind: "break_glass"),
                    DevinfoRecipientItem(name: "rm-wei", publicKey: "age1rmweiexample0003", kind: "release_manager", memberID: "mem_wei"),
                ],
                events: [
                    SigningEventItem(
                        id: "sev_1",
                        jobID: "job_pkg_01",
                        initiatorName: "Wei",
                        commitSHA: "a1b2c3d4e5f60000",
                        files: ["apple/asc/ci-app-manager.p8.sops"],
                        purpose: "package",
                        result: "ok",
                        atMs: nowMs - 3_600_000
                    ),
                ]
            ),
            devinfoRemote: DevinfoRemoteState(
                url: "git@github.com:example-org/guild-devinfo.git",
                authKind: .sshDeployKey,
                secretSet: true,
                sshPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGuildHallHubKey",
                hostKeyFingerprint: "SHA256:guildhallDevinfoHostKeyFingerprint",
                mirrorEnabled: false,
                mirrorOrg: "example-org",
                mirrorTeam: "release-managers",
                driftLines: [],
                version: 1
            ),
            checklists: []
        )

        // WP-199: ALL budgets default to Unlimited (capMicro = nil), with realistic spend displayed.
        self.budgets = [
            BudgetRowItem(scopeKind: "organization", scopeID: "org_default", displayName: "Guild Hall Org", period: "month", capMicro: nil, spentMicro: 425_500_000),
            BudgetRowItem(scopeKind: "project", scopeID: "alpha", displayName: "Project Alpha", period: "month", capMicro: nil, spentMicro: 210_000_000),
            BudgetRowItem(scopeKind: "project", scopeID: "beta", displayName: "Project Beta", period: "month", capMicro: nil, spentMicro: 95_000_000),
            BudgetRowItem(scopeKind: "member", scopeID: "mem_dev", displayName: "Devon", period: "month", capMicro: nil, spentMicro: 48_200_000),
            BudgetRowItem(scopeKind: "thread", scopeID: "thr_main", displayName: "Thread #main", period: "month", capMicro: nil, spentMicro: 12_750_000),
        ]
    }

    // MARK: - Test helpers

    public func setSimulatedDelay(ns: UInt64) { simulatedDelayNs = ns }
    public func setSimulatedUnavailable(tabs: Set<AdminPeopleTab>) { simulatedUnavailableTabs = tabs }
    public func setFailDeveloperCheck(reason: String?) { failDeveloperCheckReason = reason }

    /// Simulates a provisioned Invited member signing in via Feishu, transitioning their status to Active (WP-184 Acceptance a).
    public func simulateMemberSignIn(memberID: String) {
        if let idx = members.firstIndex(where: { $0.id == memberID }) {
            members[idx].status = Guildhall_V1_MemberStatus.active.protoEnumName
            members[idx].lastSignInAt = nowMs
            members[idx].version += 1
            appendAudit(actor: memberID, action: "auth.sign_in", target: memberID, details: "{\"status\":\"active\"}")
        }
    }

    /// Sets simulated monthly spend on all budgets (e.g., 10× monthly usage for WP-199 acceptance test).
    public func setSimulatedSpendAllBudgets(spentMicro: Int64) {
        for idx in budgets.indices {
            budgets[idx].spentMicro = spentMicro
        }
    }

    /// Configures simulated GitHub team mirror drift (WP-192 Acceptance d).
    public func setSimulatedMirrorDrift(team: String, diff: String) {
        signing.devinfoRemote.mirrorEnabled = true
        signing.devinfoRemote.mirrorTeam = team
        signing.devinfoRemote.driftLines = [diff]
        signing.devinfoRemote.driftReportedAtMs = nowMs
    }

    private func maybeDelayOrFail(tab: AdminPeopleTab) async throws {
        if simulatedDelayNs > 0 {
            try await Task.sleep(nanoseconds: simulatedDelayNs)
        }
        if simulatedUnavailableTabs.contains(tab) {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "unavailable")
        }
    }

    private func appendAudit(actor: String, action: String, target: String, details: String) {
        let entry = AdminPeopleAuditEntry(
            seq: nextSeq,
            atMs: nowMs + nextSeq * 1000,
            actor: actor,
            action: action,
            target: target,
            detailsJSON: details
        )
        nextSeq += 1
        auditLog.append(entry)
    }

    private func memberName(for id: String) -> String {
        members.first(where: { $0.id == id })?.name ?? id
    }

    // MARK: - Tab 1: Members

    public func loadMembers(query: String, includeFeishuCandidates: Bool) async throws -> MembersTabPayload {
        try await maybeDelayOrFail(tab: .members)
        let q = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let filteredMembers: [MemberRecord]
        if q.isEmpty {
            filteredMembers = members
        } else {
            filteredMembers = members.filter { m in
                m.name.lowercased().contains(q)
                    || m.feishuOpenID.lowercased().contains(q)
                    || m.departmentName.lowercased().contains(q)
            }
        }
        let existingOpenIDs = Set(members.map(\.feishuOpenID))
        let candidates: [FeishuCandidateItem] = includeFeishuCandidates
            ? feishuDirectory.filter { cand in
                guard !existingOpenIDs.contains(cand.openID) else { return false }
                if q.isEmpty { return true }
                return cand.name.lowercased().contains(q)
                    || cand.email.lowercased().contains(q)
                    || cand.openID.lowercased().contains(q)
            }
            : []
        return MembersTabPayload(members: filteredMembers, feishuCandidates: candidates)
    }

    public func provisionMember(
        feishuOpenID: String,
        feishuUnionID: String,
        name: String,
        departmentID: String?,
        roles: [RoleGrantDraft],
        projectIDs: [String],
        sendInvite: Bool
    ) async throws -> MemberRecord {
        let newID = "mem_\(feishuOpenID.replacingOccurrences(of: "ou_", with: ""))"
        var memberGrants: [RoleGrantRecord] = [
            RoleGrantRecord(
                memberID: newID,
                role: Guildhall_V1_Role.member.protoEnumName,
                scope: "all",
                grantedBy: "mem_alice",
                grantedAt: nowMs,
                reason: "Initial provision",
                grantID: "\(newID)|member|all"
            ),
        ]
        for r in roles where r.role != .member && r.role != .unspecified {
            let g = RoleGrantRecord(
                memberID: newID,
                role: r.role.protoEnumName,
                scope: r.scope,
                grantedBy: "mem_alice",
                grantedAt: nowMs,
                expiresAt: r.expiresAtMs,
                reason: "Initial provision",
                grantID: "\(newID)|\(WP180PermissionCatalog.roleSlug(r.role))|\(r.scope)"
            )
            memberGrants.append(g)
        }
        let deptName = feishuDirectory.first(where: { $0.openID == feishuOpenID })?.departmentName ?? (departmentID ?? "")
        let created = MemberRecord(
            id: newID,
            name: name,
            status: Guildhall_V1_MemberStatus.invited.protoEnumName,
            feishuOpenID: feishuOpenID,
            feishuUnionID: feishuUnionID,
            language: "en",
            departmentID: departmentID ?? "",
            departmentName: deptName,
            provisionedBy: "mem_alice",
            provisionedAt: nowMs,
            lastSignInAt: nil,
            roles: memberGrants,
            projectIDs: projectIDs,
            isOwner: false,
            version: 1
        )
        members.append(created)
        grants.append(contentsOf: memberGrants)
        appendAudit(actor: "mem_alice", action: "member.provisioned", target: newID, details: "{\"send_invite\":\(sendInvite)}")
        return created
    }

    public func updateMember(
        memberID: String,
        expectedVersion: Int64,
        name: String?,
        departmentID: String?,
        language: String?,
        projectIDs: [String]
    ) async throws -> MemberRecord {
        guard let idx = members.firstIndex(where: { $0.id == memberID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "member not found")
        }
        if let name, !name.isEmpty { members[idx].name = name }
        if let departmentID { members[idx].departmentID = departmentID }
        if let language, !language.isEmpty { members[idx].language = language }
        members[idx].projectIDs = projectIDs
        members[idx].version = max(expectedVersion, members[idx].version) + 1
        appendAudit(actor: "mem_alice", action: "member.updated", target: memberID, details: "{\"projects\":\(projectIDs.count)}")
        return members[idx]
    }

    public func deactivateMember(memberID: String, reason: String, confirmName: String) async throws -> DeactivateMemberOutcome {
        guard let idx = members.firstIndex(where: { $0.id == memberID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "member not found")
        }
        if members[idx].isOwner {
            throw GuildError(code: .failedPrecondition, reason: .ownerOnly, message: "The owner can only leave by transferring ownership.")
        }
        guard confirmName == members[idx].name else {
            throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "confirm_name must equal member name")
        }
        members[idx].status = Guildhall_V1_MemberStatus.deactivated.protoEnumName
        members[idx].deactivatedAt = nowMs
        members[idx].deactivatedBy = "mem_alice"
        members[idx].version += 1

        let handoverID = "hnd_\(nextSeq)"
        let handover = HandoverChecklist(
            id: handoverID,
            member: MemberRefState(memberID: memberID, name: members[idx].name),
            reason: .deactivation,
            startedBy: "mem_alice",
            startedAtMs: nowMs,
            state: .open,
            items: [
                HandoverChecklistItem(
                    id: "\(handoverID)_1",
                    handoverID: handoverID,
                    kind: .automation,
                    ref: "auto_nightly",
                    summary: "Nightly CI triage automation (project:alpha)",
                    projectID: "alpha",
                    suggestedTo: MemberRefState(memberID: "mem_lead", name: "Mei")
                ),
                HandoverChecklistItem(
                    id: "\(handoverID)_2",
                    handoverID: handoverID,
                    kind: .lock,
                    ref: "alpha:feat/ui",
                    summary: "Held branch lock on alpha:feat/ui",
                    projectID: "alpha"
                ),
                HandoverChecklistItem(
                    id: "\(handoverID)_3",
                    handoverID: handoverID,
                    kind: .devinfoRecipient,
                    ref: "rm-\(members[idx].name.lowercased())",
                    summary: "Remove devinfo age recipient & rotate secrets",
                    suggestedTo: MemberRefState(memberID: "mem_wei", name: "Wei")
                ),
            ]
        )
        handovers.insert(handover, at: 0)
        appendAudit(actor: "mem_alice", action: "member.deactivated", target: memberID, details: "{\"handover_id\":\"\(handoverID)\",\"reason\":\"\(reason)\"}")
        appendAudit(actor: "mem_alice", action: "handover.started", target: handoverID, details: "{\"member_id\":\"\(memberID)\"}")
        return DeactivateMemberOutcome(member: members[idx], handoverID: handoverID)
    }

    public func reactivateMember(memberID: String, reason: String) async throws -> MemberRecord {
        guard let idx = members.firstIndex(where: { $0.id == memberID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "member not found")
        }
        members[idx].status = Guildhall_V1_MemberStatus.active.protoEnumName
        members[idx].deactivatedAt = nil
        let baseGrant = RoleGrantRecord(
            memberID: memberID,
            role: Guildhall_V1_Role.member.protoEnumName,
            scope: "all",
            grantedBy: "mem_alice",
            grantedAt: nowMs,
            reason: "Reactivated: \(reason)",
            grantID: "\(memberID)|member|all"
        )
        grants.removeAll { $0.memberID == memberID }
        grants.append(baseGrant)
        members[idx].roles = [baseGrant]
        members[idx].version += 1
        appendAudit(actor: "mem_alice", action: "member.reactivated", target: memberID, details: "{\"reason\":\"\(reason)\"}")
        return members[idx]
    }

    // MARK: - Tab 2: Roles & "Who can do what"

    public func loadRolesTab() async throws -> RolesTabPayload {
        try await maybeDelayOrFail(tab: .roles)
        return RolesTabPayload(
            grants: grants,
            pendingTwoPerson: pendingTwoPerson.filter { $0.state == .pending || $0.state == .soloDelayed },
            pendingTransfer: pendingTransfer
        )
    }

    public func grantRole(
        memberID: String,
        role: Guildhall_V1_Role,
        scope: String,
        expiresAtMs: Int64?,
        reason: String
    ) async throws -> GrantRoleOutcome {
        guard !reason.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "reason is required")
        }
        if role == .superAdmin {
            let reqID = "tp_\(nextSeq)"
            let tp = TwoPersonActionItem(
                id: reqID,
                action: .grantSuperAdmin,
                target: memberID,
                summary: "Grant super_admin to \(memberName(for: memberID))",
                initiator: MemberRefState(memberID: "mem_wei", name: "Wei"),
                initiatedAtMs: nowMs,
                expiresAtMs: nowMs + 24 * 3_600_000,
                needsSuperAdmin: true,
                state: .pending
            )
            pendingTwoPerson.append(tp)
            appendAudit(actor: "mem_wei", action: "two_person.initiated", target: reqID, details: "{\"action\":\"grant_super_admin\",\"member_id\":\"\(memberID)\"}")
            return GrantRoleOutcome(grant: nil, twoPersonPending: tp)
        }

        let grant = RoleGrantRecord(
            memberID: memberID,
            role: role.protoEnumName,
            scope: scope,
            grantedBy: "mem_alice",
            grantedAt: nowMs,
            expiresAt: expiresAtMs,
            reason: reason,
            grantID: "\(memberID)|\(WP180PermissionCatalog.roleSlug(role))|\(scope)"
        )
        grants.removeAll { $0.grantID == grant.grantID }
        grants.append(grant)
        if let idx = members.firstIndex(where: { $0.id == memberID }) {
            members[idx].roles = grants.filter { $0.memberID == memberID }
        }
        appendAudit(actor: "mem_alice", action: "role.granted", target: grant.grantID, details: "{\"reason\":\"\(reason)\"}")
        return GrantRoleOutcome(grant: grant, twoPersonPending: nil)
    }

    public func revokeRole(memberID: String, role: Guildhall_V1_Role, scope: String, reason: String) async throws -> RevokeRoleOutcome {
        if role == .superAdmin {
            let reqID = "tp_\(nextSeq)"
            let tp = TwoPersonActionItem(
                id: reqID,
                action: .revokeSuperAdmin,
                target: memberID,
                summary: "Revoke super_admin from \(memberName(for: memberID))",
                initiator: MemberRefState(memberID: "mem_wei", name: "Wei"),
                initiatedAtMs: nowMs,
                expiresAtMs: nowMs + 24 * 3_600_000,
                needsSuperAdmin: true,
                state: .pending
            )
            pendingTwoPerson.append(tp)
            appendAudit(actor: "mem_wei", action: "two_person.initiated", target: reqID, details: "{\"action\":\"revoke_super_admin\",\"member_id\":\"\(memberID)\"}")
            return RevokeRoleOutcome(twoPersonPending: tp, handoverID: "")
        }

        grants.removeAll { $0.memberID == memberID && $0.role == role.protoEnumName && $0.scope == scope }
        if let idx = members.firstIndex(where: { $0.id == memberID }) {
            members[idx].roles = grants.filter { $0.memberID == memberID }
        }
        appendAudit(actor: "mem_alice", action: "role.revoked", target: "\(memberID)|\(WP180PermissionCatalog.roleSlug(role))|\(scope)", details: "{\"reason\":\"\(reason)\"}")
        return RevokeRoleOutcome(twoPersonPending: nil, handoverID: "")
    }

    public func confirmTwoPersonAction(
        requestID: String,
        actingMemberID: String?,
        actingRoles: MacMemberRoleSet?
    ) async throws -> TwoPersonActionItem {
        guard let idx = pendingTwoPerson.firstIndex(where: { $0.id == requestID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "two-person request not found")
        }
        let existing = pendingTwoPerson[idx]
        let confirmerID = actingMemberID ?? "mem_bob"
        if confirmerID == existing.initiator.memberID {
            throw GuildError(code: .permissionDenied, reason: .selfConfirm, message: "Another person must confirm this")
        }
        if existing.needsSuperAdmin, let actingRoles, !actingRoles.isSuperAdmin {
            throw GuildError(code: .permissionDenied, reason: .superAdminOnly, message: "Only a super_admin can confirm this")
        }

        let confirmed = TwoPersonActionItem(
            id: existing.id,
            action: existing.action,
            target: existing.target,
            summary: existing.summary,
            initiator: existing.initiator,
            initiatedAtMs: existing.initiatedAtMs,
            expiresAtMs: existing.expiresAtMs,
            needsSuperAdmin: existing.needsSuperAdmin,
            state: .done,
            second: MemberRefState(memberID: confirmerID, name: memberName(for: confirmerID)),
            secondAtMs: nowMs,
            result: "confirmed"
        )
        pendingTwoPerson[idx] = confirmed

        if existing.action == .grantSuperAdmin {
            let grant = RoleGrantRecord(
                memberID: existing.target,
                role: Guildhall_V1_Role.superAdmin.protoEnumName,
                scope: "all",
                grantedBy: existing.initiator.memberID,
                grantedAt: nowMs,
                reason: "Two-person confirmed by \(memberName(for: confirmerID))",
                grantID: "\(existing.target)|super_admin|all"
            )
            grants.removeAll { $0.grantID == grant.grantID }
            grants.append(grant)
            if let mIdx = members.firstIndex(where: { $0.id == existing.target }) {
                members[mIdx].roles = grants.filter { $0.memberID == existing.target }
            }
            appendAudit(actor: confirmerID, action: "role.granted", target: grant.grantID, details: "{\"two_person_request_id\":\"\(requestID)\"}")
        }
        appendAudit(actor: confirmerID, action: "two_person.confirmed", target: requestID, details: "{\"action\":\"\(existing.action)\"}")
        return confirmed
    }

    public func cancelTwoPersonAction(requestID: String, reason: String) async throws -> TwoPersonActionItem {
        guard let idx = pendingTwoPerson.firstIndex(where: { $0.id == requestID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "two-person request not found")
        }
        let existing = pendingTwoPerson[idx]
        let cancelled = TwoPersonActionItem(
            id: existing.id,
            action: existing.action,
            target: existing.target,
            summary: existing.summary,
            initiator: existing.initiator,
            initiatedAtMs: existing.initiatedAtMs,
            expiresAtMs: existing.expiresAtMs,
            needsSuperAdmin: existing.needsSuperAdmin,
            state: .cancelled,
            result: reason
        )
        pendingTwoPerson[idx] = cancelled
        appendAudit(actor: "mem_wei", action: "two_person.cancelled", target: requestID, details: "{\"reason\":\"\(reason)\"}")
        return cancelled
    }

    public func startOwnershipTransfer(toMemberID: String) async throws -> OwnershipTransferRecord {
        let targetName = memberName(for: toMemberID)
        let transfer = OwnershipTransferRecord(
            id: "xfr_\(nextSeq)",
            from: MemberRefState(memberID: "mem_wei", name: "Wei"),
            to: MemberRefState(memberID: toMemberID, name: targetName),
            startedAt: nowMs,
            expiresAt: nowMs + 24 * 3_600_000,
            state: Guildhall_V1_OwnershipTransferState.pending.protoEnumName
        )
        pendingTransfer = transfer
        appendAudit(actor: "mem_wei", action: "ownership.transfer_started", target: toMemberID, details: "{\"transfer_id\":\"\(transfer.id)\"}")
        return transfer
    }

    public func getEffectivePermissions(memberID: String, scope: String?) async throws -> [EffectivePermissionRow] {
        let effectiveScope = (scope?.isEmpty == false) ? scope! : "all"
        let member = members.first(where: { $0.id == memberID })
        let memberGrants = grants.filter { $0.memberID == memberID }
        let applicable = memberGrants.filter { g in
            if g.scope == "all" { return true }
            if effectiveScope == "all" { return false }
            return g.scope == effectiveScope
        }

        return WP180PermissionCatalog.all.map { meta in
            // Hard-denied invariants are NEVER allowed for anyone (even owner / super_admin).
            if ["private.read_others", "audit.disable", "audit.delete", "two_person.self_confirm"].contains(meta.permissionID) {
                return EffectivePermissionRow(permissionID: meta.permissionID, scope: effectiveScope, allowed: false)
            }
            if meta.permissionID == "ownership.transfer" || meta.permissionID == "breakglass" {
                let isOwner = member?.isOwner ?? false
                return EffectivePermissionRow(
                    permissionID: meta.permissionID,
                    scope: effectiveScope,
                    allowed: isOwner,
                    isOwnerDesignation: isOwner
                )
            }
            for g in applicable {
                let role = WP180PermissionCatalog.roleFromProtoEnumName(g.role)
                if Self.roleGrantsPermission(role: role, permissionID: meta.permissionID) {
                    return EffectivePermissionRow(
                        permissionID: meta.permissionID,
                        scope: effectiveScope,
                        allowed: true,
                        sourceGrant: g,
                        sourceGrantorName: memberName(for: g.grantedBy)
                    )
                }
            }
            return EffectivePermissionRow(permissionID: meta.permissionID, scope: effectiveScope, allowed: false)
        }
    }

    private static func roleGrantsPermission(role: Guildhall_V1_Role, permissionID: String) -> Bool {
        let memberPerms: Set<String> = ["thread.ask_shared", "thread.private", "self.settings"]
        let builderPerms = memberPerms.union(["automation.manage"])
        let devPerms = builderPerms.union(["turn.build_mode", "terminal.takeover", "build.request"])
        let leadPerms = devPerms.union(["project.members", "project.approve", "usage.project", "budget.project", "dashboard.team", "heavy.run_now", "role.grant_project", "hub.view", "audit.read"])
        let deptLeadPerms = leadPerms.union(["automation.approve_l0_l2"])
        let execPerms: Set<String> = ["thread.ask_shared", "usage.project", "dashboard.team", "hub.view", "redline.approve"]
        let rmPerms: Set<String> = ["release.sign_off", "release", "upload", "signing.maintenance", "devinfo.screen", "devinfo.accounts", "hub.view", "two_person.confirm"]
        let adminPerms: Set<String> = [
            "thread.ask_shared", "project.members", "usage.project", "budget.project", "dashboard.team",
            "devinfo.screen", "devinfo.accounts", "devinfo.use_latest_pin", "build.counter.set",
            "hub.view", "hub.operate", "heavy.run_now", "killswitch.toggle", "alert.manage", "onduty.manage",
            "people.manage", "handover.resolve", "role.grant_project", "role.grant_lead", "two_person.confirm",
            "policy.settings", "providers.manage", "org.delete", "node.manage", "storage.targets",
            "privacy.publish", "diagnostics.all", "audit.read",
        ]
        let superAdminPerms = adminPerms.union([
            "devinfo.recipients", "killswitch.release_all", "people.manage_admins", "handover.waive",
            "role.grant_admin", "role.grant_super_admin", "policy.rules", "node.trusted_signing",
            "storage.credentials", "hub.identity",
        ])

        switch role {
        case .member: return memberPerms.contains(permissionID)
        case .builder: return builderPerms.contains(permissionID)
        case .developer: return devPerms.contains(permissionID)
        case .lead: return leadPerms.contains(permissionID)
        case .deptLead: return deptLeadPerms.contains(permissionID)
        case .executive: return execPerms.contains(permissionID)
        case .releaseManager: return rmPerms.contains(permissionID)
        case .admin: return adminPerms.contains(permissionID)
        case .superAdmin: return superAdminPerms.contains(permissionID)
        default: return false
        }
    }

    // MARK: - Tab 3: On-duty

    public func loadOnDutyTab() async throws -> OnDutyTabPayload {
        try await maybeDelayOrFail(tab: .onduty)
        return OnDutyTabPayload(roster: onDutyRoster, slots: onDutySlots, now: onDutyNow)
    }

    public func saveOnDutyRoster(
        roster: OnDutyRosterItem,
        slots: [OnDutySlotItem],
        expectedVersion: Int64
    ) async throws -> OnDutyTabPayload {
        if roster.rotation == .custom {
            let primaries = slots.filter { $0.kind == .primary }.sorted { $0.startsAtMs < $1.startsAtMs }
            for (prev, cur) in zip(primaries, primaries.dropFirst()) {
                if prev.endsAtMs > cur.startsAtMs {
                    throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "overlapping_primary")
                }
            }
            let backups = slots.filter { $0.kind == .backup }.sorted { $0.startsAtMs < $1.startsAtMs }
            for (prev, cur) in zip(backups, backups.dropFirst()) {
                if prev.endsAtMs > cur.startsAtMs {
                    throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "overlapping_backup")
                }
            }
        }

        var updated = roster
        if updated.id.isEmpty { updated.id = "ros_\(nextSeq)" }
        updated.version = max(expectedVersion, updated.version) + 1
        onDutyRoster = updated
        onDutySlots = slots

        let firstPrimaryID = updated.rotation == .weekly
            ? updated.weeklyPrimaryMemberIDs.first
            : slots.first(where: { $0.kind == .primary })?.memberID
        let firstBackupID = updated.rotation == .weekly
            ? updated.weeklyBackupMemberIDs.first
            : slots.first(where: { $0.kind == .backup })?.memberID
        onDutyNow = OnDutyNowState(
            primary: firstPrimaryID.map { OnDutyPersonState(memberID: $0, name: memberName(for: $0), until: nowMs + 7 * 86_400_000) },
            backup: firstBackupID.map { OnDutyPersonState(memberID: $0, name: memberName(for: $0), until: nowMs + 7 * 86_400_000) },
            rosterConfigured: true
        )
        appendAudit(actor: "mem_alice", action: "onduty.roster_saved", target: updated.id, details: "{\"name\":\"\(updated.name)\",\"rotation\":\"\(updated.rotation)\"}")
        return OnDutyTabPayload(roster: updated, slots: onDutySlots, now: onDutyNow)
    }

    public func sendOnDutyTestAlert() async throws -> OnDutyTestAlertResult {
        let targetName = onDutyNow.primary?.name ?? "All admins"
        let alertID = "alt_test_\(nextSeq)"
        appendAudit(actor: "mem_alice", action: "onduty.test_alert", target: alertID, details: "{\"routed_to\":\"\(targetName)\"}")
        return OnDutyTestAlertResult(alertID: alertID, routedToName: targetName, sentAtMs: nowMs)
    }

    // MARK: - Tab 4: Handovers

    public func loadHandovers() async throws -> [HandoverChecklist] {
        try await maybeDelayOrFail(tab: .handovers)
        return handovers
    }

    public func startOrGetHandover(memberID: String, start: Bool) async throws -> HandoverChecklist {
        if let existing = handovers.first(where: { $0.member.memberID == memberID && !$0.isCompleted }) {
            return existing
        }
        guard start else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "no open handover")
        }
        let hid = "hnd_\(nextSeq)"
        let name = memberName(for: memberID)
        let created = HandoverChecklist(
            id: hid,
            member: MemberRefState(memberID: memberID, name: name),
            reason: .manual,
            startedBy: "mem_alice",
            startedAtMs: nowMs,
            state: .open,
            items: [
                HandoverChecklistItem(
                    id: "\(hid)_1",
                    handoverID: hid,
                    kind: .automation,
                    ref: "auto_manual",
                    summary: "Owned automation for \(name)",
                    projectID: "alpha"
                ),
            ]
        )
        handovers.insert(created, at: 0)
        appendAudit(actor: "mem_alice", action: "handover.started", target: hid, details: "{\"member_id\":\"\(memberID)\",\"reason\":\"manual\"}")
        return created
    }

    public func resolveHandoverItem(
        itemID: String,
        action: Guildhall_V1_HandoverAction,
        toMemberID: String?,
        note: String,
        actingRoles: MacMemberRoleSet?
    ) async throws -> HandoverChecklist {
        for hIdx in handovers.indices {
            if let iIdx = handovers[hIdx].items.firstIndex(where: { $0.id == itemID }) {
                let item = handovers[hIdx].items[iIdx]
                switch action {
                case .waive:
                    if let actingRoles, !actingRoles.isSuperAdmin {
                        throw GuildError(code: .permissionDenied, reason: .superAdminOnly, message: "Only super_admin can waive handover items")
                    }
                    guard !note.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                        throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "Waive requires a note")
                    }
                    handovers[hIdx].items[iIdx].state = .waived
                    handovers[hIdx].items[iIdx].note = note
                case .reassign:
                    guard let toMemberID, !toMemberID.isEmpty else {
                        throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "Target member required")
                    }
                    handovers[hIdx].items[iIdx].state = .reassigned
                    handovers[hIdx].items[iIdx].resolvedTo = MemberRefState(memberID: toMemberID, name: memberName(for: toMemberID))
                    handovers[hIdx].items[iIdx].note = note
                case .close:
                    handovers[hIdx].items[iIdx].state = .closed
                    handovers[hIdx].items[iIdx].note = note
                default:
                    throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "Unsupported handover action")
                }
                handovers[hIdx].items[iIdx].resolvedAtMs = nowMs
                handovers[hIdx].items[iIdx].resolvedBy = "mem_alice"
                if handovers[hIdx].items.allSatisfy({ $0.state != .todo && $0.state != .unspecified }) {
                    handovers[hIdx].state = .completed
                    handovers[hIdx].completedAtMs = nowMs
                    appendAudit(actor: "mem_alice", action: "handover.completed", target: handovers[hIdx].id, details: "{}")
                }
                appendAudit(actor: "mem_alice", action: "handover.item_resolved", target: item.id, details: "{\"action\":\"\(action)\",\"note\":\"\(note)\"}")
                return handovers[hIdx]
            }
        }
        throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "handover item not found")
    }

    // MARK: - Tab 5: Policies

    public func loadPoliciesTab() async throws -> PoliciesTabPayload {
        try await maybeDelayOrFail(tab: .policies)
        return policies
    }

    public func updateMergeQueuedPolicy(enabled: Bool, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        let oldVal = policies.mergeQueuedSameSender
        policies.mergeQueuedSameSender = enabled
        policies.mergeQueuedVersion = max(expectedVersion, policies.mergeQueuedVersion) + 1
        appendAudit(actor: "mem_alice", action: "policy.updated", target: "turn.queue.merge_same_sender", details: "{\"old\":\(oldVal),\"new\":\(enabled)}")
        return policies
    }

    public func updateActiveTimeSetting(enabled: Bool, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        let oldVal = policies.activeTimeEnabled
        policies.activeTimeEnabled = enabled
        policies.activeTimeVersion = max(expectedVersion, policies.activeTimeVersion) + 1
        appendAudit(actor: "mem_alice", action: "setting.changed", target: "privacy.active_time.enabled", details: "{\"old\":\(oldVal),\"new\":\(enabled)}")
        return policies
    }

    public func updatePromptRetentionSetting(days: Int32, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        guard (30...3650).contains(days) else {
            throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "Retention must be between 30 and 3650 days")
        }
        let oldVal = policies.promptRetentionDays
        policies.promptRetentionDays = days
        policies.promptRetentionVersion = max(expectedVersion, policies.promptRetentionVersion) + 1
        appendAudit(actor: "mem_alice", action: "setting.changed", target: "privacy.prompt_retention_days", details: "{\"old\":\(oldVal),\"new\":\(days)}")
        return policies
    }

    public func publishPrivacyNotice(textEN: String, textZH: String, basedOnVersion: Int32) async throws -> PoliciesTabPayload {
        let nextVer = max(basedOnVersion, policies.privacyNoticeVersions.first?.version ?? 0) + 1
        let item = PrivacyNoticeVersionItem(
            version: nextVer,
            textEN: textEN,
            textZH: textZH,
            publishedAtMs: nowMs,
            publishedByName: "Alice",
            ackedCount: 0,
            totalMembersCount: max(1, members.count)
        )
        policies.privacyNoticeVersions.insert(item, at: 0)
        appendAudit(actor: "mem_alice", action: "privacy.published", target: "v\(nextVer)", details: "{\"version\":\(nextVer)}")
        return policies
    }

    public func updatePolicyYAML(yaml: String, expectedVersion: Int64) async throws -> PoliciesTabPayload {
        policies.policyYAML = yaml
        policies.policyYAMLVersion = max(expectedVersion, policies.policyYAMLVersion) + 1
        appendAudit(actor: "mem_wei", action: "policy.updated", target: "policy.yaml", details: "{\"version\":\(policies.policyYAMLVersion)}")
        return policies
    }

    public func updateAutomationPolicy(
        projectID: String,
        maxAutonomyLevel: AutomationAutonomyLevel,
        approverRole: String,
        killSwitchScope: String,
        expectedVersion: Int64
    ) async throws -> PoliciesTabPayload {
        let oldDesc: String
        if let idx = policies.automationPolicies.firstIndex(where: { $0.projectID == projectID }) {
            let old = policies.automationPolicies[idx]
            oldDesc = "\(old.maxAutonomyLevel.rawValue)/\(old.approverRole)/\(old.killSwitchScope)"
            policies.automationPolicies[idx].maxAutonomyLevel = maxAutonomyLevel
            policies.automationPolicies[idx].approverRole = approverRole
            policies.automationPolicies[idx].killSwitchScope = killSwitchScope
            policies.automationPolicies[idx].version = max(expectedVersion, old.version) + 1
        } else {
            oldDesc = "none"
            policies.automationPolicies.append(AutomationProjectPolicyRow(
                projectID: projectID,
                projectName: projectID,
                maxAutonomyLevel: maxAutonomyLevel,
                approverRole: approverRole,
                killSwitchScope: killSwitchScope,
                version: max(1, expectedVersion)
            ))
        }
        let newDesc = "\(maxAutonomyLevel.rawValue)/\(approverRole)/\(killSwitchScope)"
        appendAudit(
            actor: "mem_alice",
            action: "policy.updated",
            target: "automation.policy.\(projectID)",
            details: "{\"old\":\"\(oldDesc)\",\"new\":\"\(newDesc)\"}"
        )
        return policies
    }

    // MARK: - Tab 7: Developer Info, Signing & Checklist Wizards

    public func loadSigningTab() async throws -> SigningTabPayload {
        try await maybeDelayOrFail(tab: .signing)
        return signing
    }

    public func saveAppleAccount(_ draft: AppleAccountDraft) async throws -> AppleAccountDraft {
        var updated = draft
        if updated.id == nil || updated.id?.isEmpty == true {
            updated.id = "devacct_apple"
        }
        // WP-192 step 1: Saving changed fields of a confirmed account resets it to `configured`.
        updated.status = .configured
        updated.lastCheck = nil
        updated.confirmedByName = nil
        updated.confirmedAtMs = nil
        updated.version += 1
        signing.appleAccount = updated
        appendAudit(actor: "mem_wei", action: "developer_account.saved", target: updated.id ?? "apple", details: "{\"platform\":\"apple\",\"team_id\":\"\(updated.teamID)\"}")
        return updated
    }

    public func saveGooglePlayAccount(_ draft: GooglePlayAccountDraft) async throws -> GooglePlayAccountDraft {
        if draft.playInternalEnabled && signing.googlePlayAccount.status != .confirmed {
            throw GuildError(code: .failedPrecondition, reason: .developerAccountUnconfirmed, message: "Confirm the Google Play developer account before enabling Play internal testing.")
        }
        var updated = draft
        if updated.id == nil || updated.id?.isEmpty == true {
            updated.id = "devacct_play"
        }
        let fieldsChanged = updated.developerAccountID != signing.googlePlayAccount.developerAccountID
            || updated.accountOwner != signing.googlePlayAccount.accountOwner
            || updated.serviceAccountPath != signing.googlePlayAccount.serviceAccountPath
        if fieldsChanged || signing.googlePlayAccount.status == .unconfigured {
            updated.status = .configured
            updated.lastCheck = nil
            updated.confirmedByName = nil
            updated.confirmedAtMs = nil
        } else {
            updated.status = signing.googlePlayAccount.status
            updated.lastCheck = signing.googlePlayAccount.lastCheck
            updated.confirmedByName = signing.googlePlayAccount.confirmedByName
            updated.confirmedAtMs = signing.googlePlayAccount.confirmedAtMs
        }
        updated.version += 1
        signing.googlePlayAccount = updated
        appendAudit(actor: "mem_wei", action: "developer_account.saved", target: updated.id ?? "google_play", details: "{\"platform\":\"google_play\",\"play_internal\":\(updated.playInternalEnabled)}")
        return updated
    }

    public func checkDeveloperAccount(
        id: String,
        platform: Guildhall_V1_DeveloperPlatform
    ) async throws -> (TestResultState, AppleAccountDraft?, GooglePlayAccountDraft?) {
        let failedReason = failDeveloperCheckReason
        let result: TestResultState
        if let failedReason {
            result = TestResultState(
                testID: "tst_\(nextSeq)",
                state: Guildhall_V1_TestState.failed.protoEnumName,
                checks: [TestCheckState(key: "api_access", state: Guildhall_V1_CheckState.fail.protoEnumName, errorText: failedReason)],
                startedAt: nowMs,
                endedAt: nowMs + 420,
                summary: failedReason
            )
        } else {
            result = TestResultState(
                testID: "tst_\(nextSeq)",
                state: Guildhall_V1_TestState.passed.protoEnumName,
                checks: [TestCheckState(key: "api_access", state: Guildhall_V1_CheckState.pass.protoEnumName, errorText: "")],
                startedAt: nowMs,
                endedAt: nowMs + 310,
                summary: "Read-only API check passed"
            )
        }

        appendAudit(actor: "mem_wei", action: "developer_account.checked", target: id, details: "{\"state\":\"\(result.state)\"}")

        switch platform {
        case .apple:
            signing.appleAccount.lastCheck = result
            signing.appleAccount.status = (failedReason == nil) ? .configured : .failed
            return (result, signing.appleAccount, nil)
        case .googlePlay:
            signing.googlePlayAccount.lastCheck = result
            signing.googlePlayAccount.status = (failedReason == nil) ? .configured : .failed
            return (result, nil, signing.googlePlayAccount)
        default:
            return (result, nil, nil)
        }
    }

    public func confirmDeveloperAccount(
        id: String,
        platform: Guildhall_V1_DeveloperPlatform
    ) async throws -> (AppleAccountDraft?, GooglePlayAccountDraft?) {
        switch platform {
        case .apple:
            guard signing.appleAccount.canConfirm else {
                throw GuildError(code: .failedPrecondition, reason: .checkRequired, message: "Check access must pass before confirming.")
            }
            signing.appleAccount.status = .confirmed
            signing.appleAccount.confirmedByName = "Wei"
            signing.appleAccount.confirmedAtMs = nowMs
            appendAudit(actor: "mem_wei", action: "developer_account.confirmed", target: id, details: "{\"platform\":\"apple\"}")
            return (signing.appleAccount, nil)
        case .googlePlay:
            guard signing.googlePlayAccount.canConfirm else {
                throw GuildError(code: .failedPrecondition, reason: .checkRequired, message: "Check access must pass before confirming.")
            }
            signing.googlePlayAccount.status = .confirmed
            signing.googlePlayAccount.confirmedByName = "Wei"
            signing.googlePlayAccount.confirmedAtMs = nowMs
            appendAudit(actor: "mem_wei", action: "developer_account.confirmed", target: id, details: "{\"platform\":\"google_play\"}")
            return (nil, signing.googlePlayAccount)
        default:
            return (nil, nil)
        }
    }

    public func setWindowsSigningProvider(
        kind: Guildhall_V1_WindowsSigningProviderKind,
        pfxPath: String,
        thumbprint: String,
        timestampURL: String,
        reason: String,
        expectedVersion: Int64
    ) async throws -> WindowsSigningStateItem {
        guard kind != .external else {
            throw GuildError(code: .invalidArgument, reason: .unknown("invalid_argument"), message: "External Windows signing provider is not available yet in v6.")
        }
        let oldKind = signing.windowsSigning.provider
        signing.windowsSigning.provider = kind
        signing.windowsSigning.labelKey = WindowsSigningStateItem.labelKey(for: kind)
        signing.windowsSigning.pfxDevinfoPath = pfxPath
        signing.windowsSigning.thumbprint = thumbprint
        signing.windowsSigning.timestampURL = timestampURL
        signing.windowsSigning.version = max(expectedVersion, signing.windowsSigning.version) + 1

        // Update Windows expiry timeline entry: informational for `none` & `self_signed_test`, dated for `local_pfx`.
        signing.expiries.removeAll { $0.platform == .windows }
        if kind == .localPfx {
            signing.expiries.append(CredentialExpiryItem(
                id: "exp_win_pfx",
                kind: "windows_signing_cert",
                path: pfxPath.isEmpty ? "windows/certs/prod.pfx.sops" : pfxPath,
                appKey: "guild-hall",
                platform: .windows,
                expiresAtMs: nowMs + 180 * 86_400_000,
                level: .ok
            ))
        } else {
            signing.expiries.append(CredentialExpiryItem(
                id: "exp_win_info",
                kind: "windows_signing_cert",
                path: "",
                appKey: "guild-hall",
                platform: .windows,
                expiresAtMs: nil,
                level: .informational
            ))
        }

        appendAudit(actor: "mem_wei", action: "signing.windows_provider_changed", target: "signing.windows.provider", details: "{\"old\":\"\(oldKind)\",\"new\":\"\(kind)\",\"reason\":\"\(reason)\"}")
        return signing.windowsSigning
    }

    public func createWindowsTestCertificate() async throws -> WindowsSigningStateItem {
        signing.windowsSigning.provider = .selfSignedTest
        signing.windowsSigning.labelKey = "signing.windows.testSigned"
        signing.windowsSigning.testCertPRState = "PR open · proposal/windows-test-cert"
        appendAudit(actor: "mem_wei", action: "signing.windows_test_cert_requested", target: "windows/certs/guild-hall-test.pfx.sops", details: "{\"pr\":\"proposal/windows-test-cert\"}")
        return signing.windowsSigning
    }

    public func testWindowsSigning() async throws -> TestResultState {
        let summary: String
        switch signing.windowsSigning.provider {
        case .none, .unspecified:
            summary = "Nothing to sign: builds are Unsigned"
        case .selfSignedTest:
            summary = "Test-signed and verified against self-signed test certificate"
        case .localPfx:
            summary = "Signed and verified with local PFX + timestamp"
        case .external, .UNRECOGNIZED:
            summary = "This provider is not available yet"
        }
        let res = TestResultState(
            testID: "tst_win_\(nextSeq)",
            state: Guildhall_V1_TestState.passed.protoEnumName,
            checks: [TestCheckState(key: "windows_sign", state: Guildhall_V1_CheckState.pass.protoEnumName, errorText: "")],
            startedAt: nowMs,
            endedAt: nowMs + 180,
            summary: summary
        )
        signing.windowsSigning.lastTest = res
        appendAudit(actor: "mem_wei", action: "signing.windows_tested", target: "windows", details: "{\"summary\":\"\(summary)\"}")
        return res
    }

    public func useLatestDevinfo(expectedCommit: String) async throws -> DevinfoMaintenanceState {
        signing.maintenance.pinCommitSHA = signing.maintenance.latestRemoteCommit.isEmpty ? expectedCommit : signing.maintenance.latestRemoteCommit
        signing.maintenance.pinnedAtMs = nowMs
        signing.maintenance.pinnedByName = "Wei"
        signing.maintenance.verifyState = Guildhall_V1_TestState.passed.protoEnumName
        appendAudit(actor: "mem_wei", action: "devinfo.pin_advanced", target: signing.maintenance.pinCommitSHA, details: "{}")
        return signing.maintenance
    }

    public func startSigningMaintenance(
        kind: Guildhall_V1_SigningMaintenanceKind,
        appKey: String,
        reason: String
    ) async throws -> DevinfoMaintenanceState {
        let tp = TwoPersonActionItem(
            id: "tp_maint_\(nextSeq)",
            action: .signingMaintenance,
            target: appKey.isEmpty ? "guild-hall" : appKey,
            summary: "Signing maintenance (\(kind)): \(reason)",
            initiator: MemberRefState(memberID: "mem_wei", name: "Wei"),
            initiatedAtMs: nowMs,
            expiresAtMs: nowMs + 24 * 3_600_000,
            needsSuperAdmin: false,
            state: .pending
        )
        signing.maintenance.pendingMaintenance = tp
        appendAudit(actor: "mem_wei", action: "signing.maintenance_started", target: tp.id, details: "{\"kind\":\"\(kind)\"}")
        return signing.maintenance
    }

    public func saveDevinfoRemote(
        url: String,
        authKind: Guildhall_V1_GitAuthKind,
        token: String?,
        generateSSHKey: Bool,
        mirrorEnabled: Bool,
        mirrorOrg: String,
        mirrorTeam: String,
        confirmHostKey: String?,
        expectedVersion: Int64
    ) async throws -> DevinfoRemoteState {
        signing.devinfoRemote.url = url
        signing.devinfoRemote.authKind = authKind
        if let token, !token.isEmpty { signing.devinfoRemote.secretSet = true }
        if generateSSHKey {
            signing.devinfoRemote.secretSet = true
            signing.devinfoRemote.sshPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGuildHallGeneratedKey\(nextSeq)"
        }
        if let confirmHostKey, !confirmHostKey.isEmpty {
            signing.devinfoRemote.hostKeyFingerprint = confirmHostKey
        }
        signing.devinfoRemote.mirrorEnabled = mirrorEnabled
        signing.devinfoRemote.mirrorOrg = mirrorOrg
        signing.devinfoRemote.mirrorTeam = mirrorTeam
        signing.devinfoRemote.version = max(expectedVersion, signing.devinfoRemote.version) + 1
        appendAudit(actor: "mem_wei", action: "setting.changed", target: "devinfo.remote", details: "{\"url\":\"\(url)\",\"mirror_enabled\":\(mirrorEnabled)}")
        return signing.devinfoRemote
    }

    public func testDevinfoRemote(url: String, authKind: Guildhall_V1_GitAuthKind, token _: String?) async throws -> TestResultState {
        let hostCheckKey = (authKind == .sshDeployKey) ? "ssh_host_key" : "tcp_tls"
        let pass = Guildhall_V1_CheckState.pass.protoEnumName
        let checks = [
            TestCheckState(key: "dns", state: pass, errorText: "", durationMs: 12),
            TestCheckState(key: "tcp_tls", state: pass, errorText: "", durationMs: 24),
            TestCheckState(key: hostCheckKey == "ssh_host_key" ? "ssh_host_key" : "tls_verify", state: pass, errorText: "", durationMs: 18),
            TestCheckState(key: "auth", state: pass, errorText: "", durationMs: 41),
            TestCheckState(key: "read", state: pass, errorText: "", durationMs: 55),
            TestCheckState(key: "write", state: pass, errorText: "", durationMs: 88),
        ]
        let res = TestResultState(
            testID: "tst_devinfo_\(nextSeq)",
            state: Guildhall_V1_TestState.passed.protoEnumName,
            checks: checks,
            startedAt: nowMs,
            endedAt: nowMs + 238,
            summary: "All 6 devinfo remote checks passed"
        )
        signing.devinfoRemote.lastTest = res
        appendAudit(actor: "mem_wei", action: "devinfo.remote_tested", target: url, details: "{\"checks\":6,\"state\":\"PASSED\"}")
        return res
    }

    public func startChecklist(kind: Guildhall_V1_ChecklistKind, subject: String) async throws -> ChecklistRunItem {
        let cleanSubject = subject.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "demo" : subject
        let runID = "chk_\(nextSeq)"
        let steps: [ChecklistStepItem]
        var lastRMTwoPerson = false

        switch kind {
        case .addApp:
            steps = [
                ChecklistStepItem(
                    runID: runID, index: 1, key: "register_app", status: .done,
                    titleEN: "Register app in devinfo", titleZH: "在 devinfo 中注册应用",
                    descriptionEN: "Create registry/apps/\(cleanSubject).yaml in guild-devinfo and merge via PR.",
                    descriptionZH: "在 guild-devinfo 中创建 registry/apps/\(cleanSubject).yaml 并通过 PR 合并。",
                    links: [ChecklistLinkItem(titleKey: "ops/devinfo/BOOTSTRAP.md", url: "ops/devinfo/BOOTSTRAP.md")],
                    command: "devinfo app new \(cleanSubject) --repo guild-devinfo --display-en \"\(cleanSubject)\" --display-zh \"\(cleanSubject)\" --platforms ios,macos,tvos,android,windows --owner member:mem_wei",
                    detail: "Detected registry/apps/\(cleanSubject).yaml on devinfo main",
                    autoDetected: true
                ),
                ChecklistStepItem(
                    runID: runID, index: 2, key: "verify_devinfo", status: .running,
                    titleEN: "Verify devinfo strictly", titleZH: "严格校验 devinfo",
                    descriptionEN: "Run devinfo verify --strict before advancing the hub pin.",
                    descriptionZH: "更新中枢固定提交前运行 devinfo verify --strict。",
                    links: [ChecklistLinkItem(titleKey: "ops/devinfo/BOOTSTRAP.md", url: "ops/devinfo/BOOTSTRAP.md")],
                    command: "devinfo verify --repo guild-devinfo --strict",
                    detail: "Running detector verification…",
                    autoDetected: true
                ),
                ChecklistStepItem(
                    runID: runID, index: 3, key: "guild_yaml", status: .todo,
                    titleEN: "Link guild.yaml in app repo", titleZH: "在应用仓库配置 guild.yaml",
                    descriptionEN: "Commit guild.yaml referencing devinfo app key \(cleanSubject) on the default branch.",
                    descriptionZH: "在默认分支提交引用 devinfo 应用标识 \(cleanSubject) 的 guild.yaml。",
                    command: "devinfo verify --app-repo . --strict",
                    detail: "",
                    autoDetected: true
                ),
                ChecklistStepItem(
                    runID: runID, index: 4, key: "first_package_job", status: .todo,
                    titleEN: "Run first signed package job", titleZH: "运行首个签名打包任务",
                    descriptionEN: "Confirm the first package build succeeds with the pinned devinfo commit.",
                    descriptionZH: "确认首个打包构建在使用固定 devinfo 提交的情况下成功完成。",
                    command: "",
                    detail: "",
                    autoDetected: false
                ),
            ]

        case .addReleaseManager:
            let mirrorStepStatus: Guildhall_V1_ChecklistStepStatus = signing.devinfoRemote.mirrorEnabled ? .todo : .skipped
            steps = [
                ChecklistStepItem(
                    runID: runID, index: 1, key: "grant_rm_role", status: .done,
                    titleEN: "Grant release_manager role", titleZH: "授予发布负责人角色",
                    descriptionEN: "Grant release_manager (scope all) in P19 › Roles.",
                    descriptionZH: "在 P19 › 角色 中授予全中枢范围的发布负责人角色。",
                    command: "",
                    detail: "Role grant detected",
                    autoDetected: true
                ),
                ChecklistStepItem(
                    runID: runID, index: 2, key: "add_age_recipient", status: .todo,
                    titleEN: "Add age recipient & re-encrypt secrets", titleZH: "添加 age 接收方并重新加密密钥",
                    descriptionEN: "Add the new release manager's public age1... key to keys/recipients.yaml and update SOPS keys.",
                    descriptionZH: "将新发布负责人的 age1... 公钥添加到 keys/recipients.yaml 并刷新 SOPS 密钥。",
                    links: [ChecklistLinkItem(titleKey: "ops/devinfo/BOOTSTRAP.md", url: "ops/devinfo/BOOTSTRAP.md")],
                    command: "devinfo recipients update --repo guild-devinfo --add rm-\(cleanSubject)=<age1...> --member member:\(cleanSubject)",
                    detail: "",
                    autoDetected: true
                ),
                ChecklistStepItem(
                    runID: runID, index: 3, key: "github_team_mirror", status: mirrorStepStatus,
                    titleEN: "Verify GitHub team membership", titleZH: "核对 GitHub 团队成员",
                    descriptionEN: "Optional check when GitHub team mirror is enabled.",
                    descriptionZH: "开启 GitHub 团队镜像时的可选核对步骤。",
                    command: "",
                    detail: signing.devinfoRemote.mirrorEnabled ? "Waiting for team membership" : "Skipped (GitHub team mirror is off)",
                    autoDetected: true,
                    required: false
                ),
                ChecklistStepItem(
                    runID: runID, index: 4, key: "test_decrypt", status: .todo,
                    titleEN: "Confirm test decrypt by release manager", titleZH: "由新发布负责人确认测试解密",
                    descriptionEN: "The new release manager verifies they can decrypt one SOPS secret locally.",
                    descriptionZH: "新发布负责人在本地验证可成功解密一份 SOPS 加密文件。",
                    command: "devinfo verify --repo guild-devinfo --strict",
                    detail: "",
                    autoDetected: false
                ),
            ]

        default: // .removeReleaseManager
            let rmCount = grants.filter { $0.role == Guildhall_V1_Role.releaseManager.protoEnumName }.count
            lastRMTwoPerson = rmCount <= 1
            steps = [
                ChecklistStepItem(
                    runID: runID, index: 1, key: "revoke_rm_role", status: .todo,
                    titleEN: "Revoke release_manager grant", titleZH: "撤销发布负责人角色",
                    descriptionEN: "Revoke the member's release_manager grant (two-person if last release manager).",
                    descriptionZH: "撤销该成员的发布负责人授权（若为最后一位发布负责人，需要双人复核）。",
                    command: "",
                    detail: lastRMTwoPerson ? "Requires second-person approval (last release manager)" : "",
                    autoDetected: true
                ),
                ChecklistStepItem(
                    runID: runID, index: 2, key: "remove_age_recipient", status: .todo,
                    titleEN: "Remove age recipient & re-encrypt", titleZH: "移除 age 接收方并重新加密",
                    descriptionEN: "Remove rm-\(cleanSubject) from keys/recipients.yaml and list secrets to rotate.",
                    descriptionZH: "从 keys/recipients.yaml 中移除 rm-\(cleanSubject) 并输出需轮换的密钥清单。",
                    links: [ChecklistLinkItem(titleKey: "ops/devinfo/ROTATION.md", url: "ops/devinfo/ROTATION.md")],
                    command: "devinfo recipients update --remove rm-\(cleanSubject)",
                    detail: "",
                    autoDetected: true
                ),
                ChecklistStepItem(
                    runID: runID, index: 3, key: "rotate_exposed_secrets", status: .todo,
                    titleEN: "Rotate secrets listed in ROTATION.md", titleZH: "按 ROTATION.md 轮换相关密钥",
                    descriptionEN: "Rotate MATCH_PASSWORD, ASC API keys, Google Play service account, and PFX passwords.",
                    descriptionZH: "轮换 MATCH_PASSWORD、ASC API 密钥、Google Play 服务账号与 PFX 密码。",
                    links: [ChecklistLinkItem(titleKey: "ops/devinfo/ROTATION.md", url: "ops/devinfo/ROTATION.md")],
                    command: "devinfo verify --repo . --strict",
                    detail: "",
                    autoDetected: false
                ),
            ]
        }

        let run = ChecklistRunItem(
            id: runID,
            kind: kind,
            subject: cleanSubject,
            startedByName: "Wei",
            startedAtMs: nowMs,
            status: .running,
            steps: steps,
            requiresTwoPersonLastRM: lastRMTwoPerson
        )
        signing.checklists.insert(run, at: 0)
        appendAudit(actor: "mem_wei", action: "checklist.started", target: runID, details: "{\"kind\":\"\(kind)\",\"subject\":\"\(cleanSubject)\"}")
        return run
    }

    public func getChecklist(runID: String) async throws -> ChecklistRunItem {
        guard let run = signing.checklists.first(where: { $0.id == runID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "checklist run not found")
        }
        return run
    }

    public func updateChecklistStep(
        runID: String,
        index: Int32,
        status: Guildhall_V1_ChecklistStepStatus,
        detail: String
    ) async throws -> ChecklistRunItem {
        guard let rIdx = signing.checklists.firstIndex(where: { $0.id == runID }),
              let sIdx = signing.checklists[rIdx].steps.firstIndex(where: { $0.index == index })
        else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "checklist step not found")
        }
        signing.checklists[rIdx].steps[sIdx].status = status
        if !detail.isEmpty {
            signing.checklists[rIdx].steps[sIdx].detail = detail
        }
        signing.checklists[rIdx].steps[sIdx].updatedAtMs = nowMs

        let allComplete = signing.checklists[rIdx].steps.allSatisfy { $0.status == .done || $0.status == .skipped }
        if allComplete {
            signing.checklists[rIdx].status = .done
            signing.checklists[rIdx].endedAtMs = nowMs
        }
        appendAudit(actor: "mem_wei", action: "checklist.step_updated", target: "\(runID)#\(index)", details: "{\"status\":\"\(status)\"}")
        return signing.checklists[rIdx]
    }

    // MARK: - Tab 8: Budgets (WP-199)

    public func loadBudgetsTab() async throws -> [BudgetRowItem] {
        try await maybeDelayOrFail(tab: .budgets)
        return budgets
    }

    public func saveBudget(
        scopeKind: String,
        scopeID: String,
        period: String,
        capMicro: Int64?,
        capTokens: Int64?
    ) async throws -> BudgetRowItem {
        if let idx = budgets.firstIndex(where: { $0.scopeKind == scopeKind && $0.scopeID == scopeID && $0.period == period }) {
            let oldCap = budgets[idx].capMicro.map(String.init) ?? "null"
            budgets[idx].capMicro = capMicro
            budgets[idx].capTokens = capTokens
            let newCap = capMicro.map(String.init) ?? (capTokens.map { "\($0)_tokens" } ?? "null")
            appendAudit(actor: "mem_alice", action: "setting.changed", target: "budget:\(scopeKind):\(scopeID)", details: "{\"old\":\(oldCap),\"new\":\"\(newCap)\"}")
            return budgets[idx]
        }
        let created = BudgetRowItem(
            scopeKind: scopeKind,
            scopeID: scopeID,
            displayName: scopeID,
            period: period,
            capMicro: capMicro,
            capTokens: capTokens,
            spentMicro: 0
        )
        budgets.append(created)
        appendAudit(actor: "mem_alice", action: "setting.changed", target: "budget:\(scopeKind):\(scopeID)", details: "{\"old\":null,\"new\":\"\(capMicro.map(String.init) ?? "null")\"}")
        return created
    }

    public func listAudit(limit: Int32) async throws -> [AdminPeopleAuditEntry] {
        Array(auditLog.suffix(Int(limit)))
    }
}
