// GuildHallMacCore — macOS route catalog (Dev Plan §14.1), role-aware sidebar visibility,
// and deep-link route mapping.
// Spec: Dev Plan §7.1, §7.4, §7.14, §7.15, §14.1; Master Plan R29, C27, C28.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState

/// P18 Admin · Hub and operations tabs (Dev Plan §7.14, R33).
public enum AdminHubTab: String, CaseIterable, Sendable, Hashable, Codable, Identifiable {
    case health
    case queue
    case storage
    case walls
    case diagnostics

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .health: return "admin.p18.tab.health"
        case .queue: return "admin.p18.tab.queue"
        case .storage: return "admin.p18.tab.storage"
        case .walls: return "admin.p18.tab.walls"
        case .diagnostics: return "admin.p18.tab.diagnostics"
        }
    }

    public var icon: GuildIcon {
        switch self {
        case .health: return .hubStatus
        case .queue: return .buildQueue
        case .storage: return .backup
        case .walls: return .wall
        case .diagnostics: return .diagnostics
        }
    }

    public static func fromQuery(_ raw: String?) -> AdminHubTab {
        guard let raw = raw?.lowercased(), let tab = AdminHubTab(rawValue: raw) else {
            return .health
        }
        return tab
    }
}

/// P19 Admin · People, accounts and policies tabs (Dev Plan §7.15, R34).
public enum AdminPeopleTab: String, CaseIterable, Sendable, Hashable, Codable, Identifiable {
    case members
    case roles
    case onduty
    case handovers
    case policies
    case providers
    case signing
    case budgets

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .members: return "admin.p19.tab.members"
        case .roles: return "admin.p19.tab.roles"
        case .onduty: return "admin.p19.tab.onduty"
        case .handovers: return "admin.p19.tab.handovers"
        case .policies: return "admin.p19.tab.policies"
        case .providers: return "admin.p19.tab.providers"
        case .signing: return "admin.p19.tab.signing"
        case .budgets: return "admin.p19.tab.budgets"
        }
    }

    public static func fromQuery(_ raw: String?) -> AdminPeopleTab {
        guard let raw = raw?.lowercased(), let tab = AdminPeopleTab(rawValue: raw) else {
            return .members
        }
        return tab
    }
}

/// P17 Settings sub-sections (Dev Plan §7.16).
public enum SettingsSection: String, CaseIterable, Sendable, Hashable, Codable {
    case general
    case privacy
    case signing
}

/// Every desktop route on macOS per Dev Plan §14.1 (P02–P20, P22–P26, P28–P30; P27 lives in P18 › Walls).
public enum MacRoute: Sendable, Hashable, Codable {
    case home                                             // P02
    case projects                                         // P03
    case projectOverview(projectID: String)               // P04
    case thread(threadID: String, scrollToSeq: Int64?)    // P05
    case newThread(projectID: String?)                    // P06
    case runDetail(runID: String)                         // P07
    case buildWorkspace(jobID: String?)                   // P08
    case inbox                                            // P09
    case automations                                      // P10
    case automationBuilder(automationID: String?)         // P11
    case runsHistory                                      // P12
    case library                                          // P13
    case teamToday                                        // P14
    case teamDrilldown(subjectID: String?)                // P15
    case search                                           // P16
    case settings(section: SettingsSection)               // P17
    case adminHub(tab: AdminHubTab, alertID: String?)     // P18 (incl. P27 preview in .walls)
    case adminPeople(tab: AdminPeopleTab)                 // P19
    case adminAudit                                       // P20
    case projectBoard(projectID: String)                  // P22
    case morningBrief(date: String?)                      // P23
    case ledger                                           // P24
    case dailyLog                                         // P25
    case stageArchive                                     // P26
    case setup                                            // P28
    case backlogItem(itemID: String)                      // P29
    case notifications                                    // P30

    public var titleKey: String {
        switch self {
        case .home: return "page.p02.title"
        case .projects: return "page.p03.title"
        case .projectOverview: return "page.p04.title"
        case .thread: return "page.p05.title"
        case .newThread: return "page.p06.title"
        case .runDetail: return "page.p07.title"
        case .buildWorkspace: return "page.p08.title"
        case .inbox: return "page.p09.title"
        case .automations: return "page.p10.title"
        case .automationBuilder: return "page.p11.title"
        case .runsHistory: return "page.p12.title"
        case .library: return "page.p13.title"
        case .teamToday: return "page.p14.title"
        case .teamDrilldown: return "page.p15.title"
        case .search: return "page.p16.title"
        case .settings: return "page.p17.title"
        case .adminHub: return "page.p18.title"
        case .adminPeople: return "page.p19.title"
        case .adminAudit: return "page.p20.title"
        case .projectBoard: return "page.p22.title"
        case .morningBrief: return "page.p23.title"
        case .ledger: return "page.p24.title"
        case .dailyLog: return "page.p25.title"
        case .stageArchive: return "page.p26.title"
        case .setup: return "page.p28.title"
        case .backlogItem: return "page.p29.title"
        case .notifications: return "page.p30.title"
        }
    }

    public var icon: GuildIcon {
        switch self {
        case .home: return .home
        case .projects, .projectOverview: return .projects
        case .thread, .newThread: return .thread
        case .runDetail, .runsHistory: return .runs
        case .buildWorkspace: return .buildQueue
        case .inbox: return .inbox
        case .automations, .automationBuilder: return .automation
        case .library: return .library
        case .teamToday, .teamDrilldown: return .roles
        case .search: return .search
        case .settings: return .settings
        case .adminHub: return .hubStatus
        case .adminPeople: return .admin
        case .adminAudit: return .lock
        case .projectBoard, .backlogItem: return .board
        case .morningBrief: return .brief
        case .ledger: return .ledger
        case .dailyLog: return .comment
        case .stageArchive: return .archive
        case .setup: return .checkCircle
        case .notifications: return .bell
        }
    }

    /// Associated thread ID when this route displays a P05 thread.
    public var threadID: String? {
        if case .thread(let id, _) = self { return id }
        return nil
    }

    /// Associated stream topic to retain while a window displays this route.
    public var retainedTopic: String? {
        switch self {
        case .home: return StreamTopic.buildq
        case .thread(let id, _): return StreamTopic.thread(id)
        case .projectOverview(let id), .projectBoard(let id): return StreamTopic.project(id)
        case .buildWorkspace(let jobID): return jobID.map(StreamTopic.job) ?? StreamTopic.buildq
        case .runsHistory: return StreamTopic.buildq
        case .teamToday, .teamDrilldown: return StreamTopic.team
        case .adminHub, .adminPeople, .adminAudit: return StreamTopic.hub
        default: return nil
        }
    }

    /// Maps a parsed `guildhall://` deep link to a macOS route.
    public static func from(deepLink: GuildDeepLinkRoute) -> MacRoute {
        switch deepLink {
        case .home, .authCallback:
            return .home
        case .thread(let id, let seq):
            return .thread(threadID: id, scrollToSeq: seq)
        case .project(let id):
            return .projectOverview(projectID: id)
        case .projectBoard(let projectID):
            return .projectBoard(projectID: projectID)
        case .backlogItem(let id):
            return .backlogItem(itemID: id)
        case .run(let id):
            return .runDetail(runID: id)
        case .job(let id):
            return .buildWorkspace(jobID: id)
        case .inbox:
            return .inbox
        case .brief(let date):
            return .morningBrief(date: date)
        case .settingsSigning:
            return .settings(section: .signing)
        case .settingsPrivacy, .privacy:
            return .settings(section: .privacy)
        case .adminHub(let tab):
            return .adminHub(tab: AdminHubTab.fromQuery(tab), alertID: nil)
        case .alert(let id):
            return .adminHub(tab: .health, alertID: id)
        case .adminPeople(let tab):
            return .adminPeople(tab: AdminPeopleTab.fromQuery(tab))
        case .adminAudit:
            return .adminAudit
        case .setup:
            return .setup
        }
    }
}

/// Role capability evaluator derived from V6-1 role grants (Master Plan R29, Dev Plan §7.14–§7.15).
public struct MacMemberRoleSet: Sendable, Equatable {
    public let roleNames: Set<String>
    public let isOwner: Bool

    public init(roleNames: Set<String>, isOwner: Bool = false) {
        self.roleNames = roleNames
        self.isOwner = isOwner
    }

    public static func from(member: MemberRecord?, effectiveRoleNames: Set<String>, isOwner: Bool) -> MacMemberRoleSet {
        var names = effectiveRoleNames
        if let member {
            for grant in member.roles {
                names.insert(grant.role)
            }
        }
        let owner = isOwner || (member?.isOwner ?? false)
        if owner {
            names.insert(Guildhall_V1_Role.superAdmin.protoEnumName)
        }
        return MacMemberRoleSet(roleNames: names, isOwner: owner)
    }

    public func has(_ role: Guildhall_V1_Role) -> Bool {
        roleNames.contains(role.protoEnumName)
    }

    public var isSuperAdmin: Bool { isOwner || has(.superAdmin) }
    public var isAdmin: Bool { isSuperAdmin || has(.admin) }
    public var isReleaseManager: Bool { has(.releaseManager) }
    public var isExecutive: Bool { has(.executive) }
    public var isLeadOrHigher: Bool { isAdmin || has(.deptLead) || has(.lead) }
    public var isDeveloperOrHigher: Bool { isLeadOrHigher || has(.developer) }
    public var isBuilderOrHigher: Bool { isDeveloperOrHigher || has(.builder) }

    /// P14/P15 Team Dashboard visibility (lead, dept_lead, executive, admin, super_admin).
    public var canViewTeamDashboard: Bool {
        isLeadOrHigher || isExecutive
    }

    /// P18 Hub & operations visibility (admin/super_admin full; lead/executive read-only per C28).
    public var canViewAdminHub: Bool {
        isAdmin || isLeadOrHigher || isExecutive
    }

    /// P19 People, accounts & policies visibility (admin/super_admin full; release_manager signing; lead/exec read-only).
    public var canViewAdminPeople: Bool {
        isAdmin || isReleaseManager || isLeadOrHigher || isExecutive
    }

    /// P20 Audit log visibility (admin, super_admin).
    public var canViewAuditLog: Bool {
        isAdmin
    }

    /// P28 First-run setup visibility (admin, super_admin, owner).
    public var canViewSetupWizard: Bool {
        isAdmin
    }

    /// P28 First-run setup mutation (`SetupService.CompleteStep`) requires `super_admin` (Dev Plan §2.3.1).
    public var canCompleteSetupWizard: Bool {
        isSuperAdmin
    }

    /// P17 Signing link card visibility (release_manager, admin, super_admin per WP-145 / R34).
    public var canViewSigningCard: Bool {
        isReleaseManager || isAdmin
    }
}

/// Sidebar navigation group & item descriptors.
public enum SidebarSectionID: String, CaseIterable, Sendable, Identifiable {
    case workspace
    case engineering
    case insights
    case admin

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .workspace: return "mac.shell.section.workspace"
        case .engineering: return "mac.shell.section.engineering"
        case .insights: return "mac.shell.section.insights"
        case .admin: return "mac.shell.section.admin"
        }
    }
}

public struct SidebarNavItem: Sendable, Hashable, Identifiable {
    public let id: String
    public let route: MacRoute
    public let section: SidebarSectionID

    public init(id: String, route: MacRoute, section: SidebarSectionID) {
        self.id = id
        self.route = route
        self.section = section
    }
}

public enum MacNavigationCatalog {
    /// Returns role-filtered sidebar navigation sections matching Dev Plan §14.1.
    public static func visibleItems(for roles: MacMemberRoleSet) -> [(section: SidebarSectionID, items: [SidebarNavItem])] {
        let workspaceItems: [SidebarNavItem] = [
            SidebarNavItem(id: "p02", route: .home, section: .workspace),
            SidebarNavItem(id: "p03", route: .projects, section: .workspace),
            SidebarNavItem(id: "p06", route: .newThread(projectID: nil), section: .workspace),
            SidebarNavItem(id: "p09", route: .inbox, section: .workspace),
            SidebarNavItem(id: "p30", route: .notifications, section: .workspace),
            SidebarNavItem(id: "p16", route: .search, section: .workspace),
        ]

        var engineeringItems: [SidebarNavItem] = [
            SidebarNavItem(id: "p08", route: .buildWorkspace(jobID: nil), section: .engineering),
            SidebarNavItem(id: "p12", route: .runsHistory, section: .engineering),
            SidebarNavItem(id: "p13", route: .library, section: .engineering),
            SidebarNavItem(id: "p25", route: .dailyLog, section: .engineering),
            SidebarNavItem(id: "p26", route: .stageArchive, section: .engineering),
        ]
        if roles.isBuilderOrHigher || roles.roleNames.isEmpty {
            engineeringItems.insert(SidebarNavItem(id: "p10", route: .automations, section: .engineering), at: 2)
        }

        var insightsItems: [SidebarNavItem] = [
            SidebarNavItem(id: "p23", route: .morningBrief(date: nil), section: .insights),
            SidebarNavItem(id: "p24", route: .ledger, section: .insights),
            SidebarNavItem(id: "p17", route: .settings(section: .general), section: .insights),
        ]
        if roles.canViewTeamDashboard {
            insightsItems.insert(SidebarNavItem(id: "p15", route: .teamDrilldown(subjectID: nil), section: .insights), at: 0)
            insightsItems.insert(SidebarNavItem(id: "p14", route: .teamToday, section: .insights), at: 0)
        }

        var adminItems: [SidebarNavItem] = []
        if roles.canViewAdminHub {
            adminItems.append(SidebarNavItem(id: "p18", route: .adminHub(tab: .health, alertID: nil), section: .admin))
        }
        if roles.canViewAdminPeople {
            let defaultTab: AdminPeopleTab = (!roles.isAdmin && roles.isReleaseManager) ? .signing : .members
            adminItems.append(SidebarNavItem(id: "p19", route: .adminPeople(tab: defaultTab), section: .admin))
        }
        if roles.canViewAuditLog {
            adminItems.append(SidebarNavItem(id: "p20", route: .adminAudit, section: .admin))
        }
        if roles.canViewSetupWizard {
            adminItems.append(SidebarNavItem(id: "p28", route: .setup, section: .admin))
        }

        var groups: [(SidebarSectionID, [SidebarNavItem])] = [
            (.workspace, workspaceItems),
            (.engineering, engineeringItems),
            (.insights, insightsItems),
        ]
        if !adminItems.isEmpty {
            groups.append((.admin, adminItems))
        }
        return groups
    }
}
