// GuildHallIOSCore — Complete 28-page non-TV iOS/iPadOS route catalog, adaptive tab/sidebar navigation,
// V6-1 role evaluator, and custom-scheme + universal-link deep-link router.
// Spec: Dev Plan §9.1, §9.4, §9.7, §14.1, WP-203..WP-206, WP-307; Master Plan R23, R29, R36.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState

/// Access level per Dev Plan §14.1 (`ios` column).
public enum IOSPageAccessLevel: String, Sendable, Hashable, Codable {
    case full               // F
    case readOnly           // R ("Continue on desktop")
    case emergency          // E (read-only + 5 confirmed biometric emergency actions)
    case desktopOnlyMessage // message (P28 read-only progress + desktop-only banner)
}

/// Complete inventory of all 28 non-TV iOS/iPadOS pages in Dev Plan §14.1.
/// (P21 is Feishu touchpoints / deep-link targets; P27 TV wall is `—` on iOS/iPadOS.)
public enum IOSPageID: String, CaseIterable, Sendable, Hashable, Codable, Identifiable {
    case p01 = "P01"
    case p02 = "P02"
    case p03 = "P03"
    case p04 = "P04"
    case p05 = "P05"
    case p06 = "P06"
    case p07 = "P07"
    case p08 = "P08"
    case p09 = "P09"
    case p10 = "P10"
    case p11 = "P11"
    case p12 = "P12"
    case p13 = "P13"
    case p14 = "P14"
    case p15 = "P15"
    case p16 = "P16"
    case p17 = "P17"
    case p18 = "P18"
    case p19 = "P19"
    case p20 = "P20"
    case p22 = "P22"
    case p23 = "P23"
    case p24 = "P24"
    case p25 = "P25"
    case p26 = "P26"
    case p28 = "P28"
    case p29 = "P29"
    case p30 = "P30"

    public var id: String { rawValue }

    public var titleKey: String {
        "page.\(rawValue.lowercased()).title"
    }

    public func localizedTitle(locale: GuildLocale) -> String {
        IOSL10n.string(titleKey, locale: locale)
    }

    public var accessLevel: IOSPageAccessLevel {
        switch self {
        case .p08, .p11, .p19, .p20:
            return .readOnly
        case .p18:
            return .emergency
        case .p28:
            return .desktopOnlyMessage
        default:
            return .full
        }
    }

    public var phase: Int {
        switch self {
        case .p10, .p11, .p13, .p26:
            return 3
        case .p14, .p15, .p23, .p24:
            return 2
        default:
            return 1
        }
    }

    /// Canonical sample route reaching this page in the iOS router.
    public var canonicalRoute: IOSRoute {
        switch self {
        case .p01: return .signIn
        case .p02: return .home
        case .p03: return .projects
        case .p04: return .projectOverview(projectID: "prj_demo")
        case .p05: return .thread(threadID: "thr_demo", scrollToSeq: nil)
        case .p06: return .newThread(projectID: "prj_demo")
        case .p07: return .runDetail(runID: "run_demo")
        case .p08: return .buildWorkspace(jobID: "job_demo")
        case .p09: return .inbox
        case .p10: return .automations
        case .p11: return .automationBuilder(automationID: "aut_demo")
        case .p12: return .runsHistory
        case .p13: return .library
        case .p14: return .teamToday
        case .p15: return .teamDrilldown(subjectID: "mem_demo")
        case .p16: return .search
        case .p17: return .settings(section: .general)
        case .p18: return .adminHub(tab: .health, alertID: nil)
        case .p19: return .adminPeople(tab: .members)
        case .p20: return .adminAudit
        case .p22: return .projectBoard(projectID: "prj_demo")
        case .p23: return .morningBrief(date: nil)
        case .p24: return .ledger
        case .p25: return .dailyLog
        case .p26: return .stageArchive(projectID: "prj_demo")
        case .p28: return .setupReadOnly
        case .p29: return .backlogItem(itemID: "itm_demo")
        case .p30: return .notifications
        }
    }
}

/// Compact iPhone bottom tabs (`TabView` 5 tabs: Home, Projects, Runs, Inbox, More).
public enum IOSTab: String, CaseIterable, Sendable, Hashable, Codable, Identifiable {
    case home
    case projects
    case runs
    case inbox
    case more

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .home: return "ios.tab.home"
        case .projects: return "ios.tab.projects"
        case .runs: return "ios.tab.runs"
        case .inbox: return "ios.tab.inbox"
        case .more: return "ios.tab.more"
        }
    }

    public var icon: GuildIcon {
        switch self {
        case .home: return .home
        case .projects: return .projects
        case .runs: return .runs
        case .inbox: return .inbox
        case .more: return .settings
        }
    }

    public func title(locale: GuildLocale) -> String {
        IOSL10n.string(titleKey, locale: locale)
    }
}

/// P18 Admin · Hub and operations tabs (Dev Plan §7.14, §9.13, R33).
public enum IOSAdminHubTab: String, CaseIterable, Sendable, Hashable, Codable, Identifiable {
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

    public static func fromQuery(_ raw: String?) -> IOSAdminHubTab {
        guard let raw = raw?.lowercased(), let tab = IOSAdminHubTab(rawValue: raw) else {
            return .health
        }
        return tab
    }
}

/// P19 Admin · People, accounts and policies tabs (all 8 tabs read-only on iOS + WP-307 automation policies).
public enum IOSAdminPeopleTab: String, CaseIterable, Sendable, Hashable, Codable, Identifiable {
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

    public static func fromQuery(_ raw: String?) -> IOSAdminPeopleTab {
        guard let raw = raw?.lowercased(), let tab = IOSAdminPeopleTab(rawValue: raw) else {
            return .members
        }
        return tab
    }
}

/// P17 Settings sub-sections.
public enum IOSSettingsSection: String, CaseIterable, Sendable, Hashable, Codable {
    case general
    case privacy
    case signing
}

/// All 28 non-TV iOS/iPadOS routes.
public enum IOSRoute: Sendable, Hashable, Codable {
    case signIn                                              // P01
    case home                                                // P02
    case projects                                            // P03
    case projectOverview(projectID: String)                  // P04
    case thread(threadID: String, scrollToSeq: Int64?)       // P05
    case newThread(projectID: String?)                       // P06
    case runDetail(runID: String)                            // P07
    case buildWorkspace(jobID: String?)                      // P08 (R)
    case inbox                                               // P09
    case automations                                         // P10 (WP-307)
    case automationBuilder(automationID: String?)            // P11 (R, WP-307)
    case runsHistory                                         // P12
    case library                                             // P13 (WP-307)
    case teamToday                                           // P14
    case teamDrilldown(subjectID: String?)                   // P15
    case search                                              // P16
    case settings(section: IOSSettingsSection)               // P17
    case adminHub(tab: IOSAdminHubTab, alertID: String?)     // P18 (E)
    case adminPeople(tab: IOSAdminPeopleTab)                 // P19 (R + WP-307 automation policies)
    case adminAudit                                          // P20 (R)
    case projectBoard(projectID: String)                     // P22
    case morningBrief(date: String?)                         // P23
    case ledger                                              // P24
    case dailyLog                                            // P25
    case stageArchive(projectID: String?)                    // P26 (WP-307)
    case setupReadOnly                                       // P28 (desktop-only message)
    case backlogItem(itemID: String)                         // P29
    case notifications                                       // P30

    public var pageID: IOSPageID {
        switch self {
        case .signIn: return .p01
        case .home: return .p02
        case .projects: return .p03
        case .projectOverview: return .p04
        case .thread: return .p05
        case .newThread: return .p06
        case .runDetail: return .p07
        case .buildWorkspace: return .p08
        case .inbox: return .p09
        case .automations: return .p10
        case .automationBuilder: return .p11
        case .runsHistory: return .p12
        case .library: return .p13
        case .teamToday: return .p14
        case .teamDrilldown: return .p15
        case .search: return .p16
        case .settings: return .p17
        case .adminHub: return .p18
        case .adminPeople: return .p19
        case .adminAudit: return .p20
        case .projectBoard: return .p22
        case .morningBrief: return .p23
        case .ledger: return .p24
        case .dailyLog: return .p25
        case .stageArchive: return .p26
        case .setupReadOnly: return .p28
        case .backlogItem: return .p29
        case .notifications: return .p30
        }
    }

    public var titleKey: String { pageID.titleKey }

    public var icon: GuildIcon {
        switch self {
        case .signIn: return .guildMark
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
        case .setupReadOnly: return .checkCircle
        case .notifications: return .bell
        }
    }

    /// Which compact iPhone tab hosts this route.
    public var compactTab: IOSTab {
        switch self {
        case .home, .signIn:
            return .home
        case .projects, .projectOverview, .thread, .newThread, .projectBoard, .backlogItem, .stageArchive:
            return .projects
        case .runsHistory, .runDetail, .buildWorkspace:
            return .runs
        case .inbox, .notifications:
            return .inbox
        default:
            return .more
        }
    }

    /// Stream topic to retain while viewing this route (Dev Plan §9.5).
    public var retainedTopic: String? {
        switch self {
        case .home, .runsHistory:
            return StreamTopic.buildq
        case .thread(let id, _):
            return StreamTopic.thread(id)
        case .projectOverview(let id), .projectBoard(let id):
            return StreamTopic.project(id)
        case .buildWorkspace(let jobID):
            return jobID.map(StreamTopic.job) ?? StreamTopic.buildq
        case .teamToday, .teamDrilldown:
            return StreamTopic.team
        case .adminHub, .adminPeople, .adminAudit:
            return StreamTopic.hub
        default:
            return nil
        }
    }

    /// Maps a `guildhall://` deep link or universal link `https://<hub>/...` to an `IOSRoute`.
    public static func from(url: URL) -> IOSRoute? {
        if let parsed = GuildDeepLink.parse(url) {
            return from(deepLink: parsed)
        }
        // Universal link support on the hub's tailnet host (Dev Plan §9.7, WP-203 step 3).
        guard let scheme = url.scheme?.lowercased(), scheme == "https" || scheme == "http" else {
            return nil
        }
        let segments = url.path
            .split(separator: "/")
            .map(String.init)
            .filter { !$0.isEmpty }
        guard !segments.isEmpty else { return .home }
        var synthetic = URLComponents()
        synthetic.scheme = GuildDeepLink.scheme
        synthetic.host = segments[0]
        if segments.count > 1 {
            synthetic.path = "/" + segments.dropFirst().joined(separator: "/")
        }
        synthetic.query = url.query
        if let synURL = synthetic.url, let parsed = GuildDeepLink.parse(synURL) {
            return from(deepLink: parsed)
        }
        return nil
    }

    public static func from(deepLink: GuildDeepLinkRoute) -> IOSRoute {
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
            return .adminPeople(tab: .signing)
        case .settingsPrivacy, .privacy:
            return .settings(section: .privacy)
        case .adminHub(let tab):
            return .adminHub(tab: IOSAdminHubTab.fromQuery(tab), alertID: nil)
        case .alert(let id):
            return .adminHub(tab: .health, alertID: id)
        case .adminPeople(let tab):
            return .adminPeople(tab: IOSAdminPeopleTab.fromQuery(tab))
        case .adminAudit:
            return .adminAudit
        case .setup:
            return .setupReadOnly
        }
    }
}

/// V6-1 role evaluator for iOS/iPadOS UI visibility & Level-E emergency gating (Master Plan R29, R36).
public struct IOSMemberRoleSet: Sendable, Equatable {
    public let roleNames: Set<String>
    public let isOwner: Bool
    public let isOnDutyNow: Bool

    public init(roleNames: Set<String>, isOwner: Bool = false, isOnDutyNow: Bool = false) {
        self.roleNames = roleNames
        self.isOwner = isOwner
        self.isOnDutyNow = isOnDutyNow
    }

    public static func from(
        member: MemberRecord?,
        effectiveRoleNames: Set<String>,
        isOwner: Bool,
        isOnDutyNow: Bool = false
    ) -> IOSMemberRoleSet {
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
        return IOSMemberRoleSet(roleNames: names, isOwner: owner, isOnDutyNow: isOnDutyNow)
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

    public var canViewTeamDashboard: Bool { isLeadOrHigher || isExecutive }
    public var canViewAdminHub: Bool { isAdmin || isLeadOrHigher || isExecutive || isOnDutyNow }
    public var canViewAdminPeople: Bool { isAdmin || isReleaseManager || isLeadOrHigher || isExecutive }
    public var canViewAuditLog: Bool { isAdmin }
    public var canViewSigningCard: Bool { isReleaseManager || isAdmin }
    public var canAckOrAssignAlerts: Bool { isAdmin || isOnDutyNow }
    public var canRunHeavyJobsNow: Bool { isLeadOrHigher }
    public var canPauseOrResumeQueue: Bool { isAdmin }
    public var canDrainOrEnableNode: Bool { isAdmin }
    public var canToggleKillSwitchScoped: Bool { isAdmin }
    public var canReleaseKillSwitchAll: Bool { isSuperAdmin }
}

/// Sidebar sections for iPadOS regular-width `NavigationSplitView`.
public enum IOSSidebarSection: String, CaseIterable, Sendable, Identifiable {
    case workspace
    case engineering
    case insights
    case admin

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .workspace: return "ios.sidebar.workspace"
        case .engineering: return "ios.sidebar.engineering"
        case .insights: return "ios.sidebar.insights"
        case .admin: return "ios.sidebar.admin"
        }
    }
}

public struct IOSNavItem: Sendable, Hashable, Identifiable {
    public let id: String
    public let route: IOSRoute
    public let section: IOSSidebarSection

    public init(id: String, route: IOSRoute, section: IOSSidebarSection) {
        self.id = id
        self.route = route
        self.section = section
    }
}

public enum IOSNavigationCatalog {
    /// Sidebar sections for iPadOS regular-width layout (Dev Plan §9.1).
    public static func sidebarSections(for roles: IOSMemberRoleSet) -> [(section: IOSSidebarSection, items: [IOSNavItem])] {
        let workspace: [IOSNavItem] = [
            IOSNavItem(id: "p02", route: .home, section: .workspace),
            IOSNavItem(id: "p03", route: .projects, section: .workspace),
            IOSNavItem(id: "p06", route: .newThread(projectID: nil), section: .workspace),
            IOSNavItem(id: "p09", route: .inbox, section: .workspace),
            IOSNavItem(id: "p30", route: .notifications, section: .workspace),
            IOSNavItem(id: "p16", route: .search, section: .workspace),
        ]

        var engineering: [IOSNavItem] = [
            IOSNavItem(id: "p12", route: .runsHistory, section: .engineering),
            IOSNavItem(id: "p08", route: .buildWorkspace(jobID: nil), section: .engineering),
            IOSNavItem(id: "p13", route: .library, section: .engineering),
            IOSNavItem(id: "p25", route: .dailyLog, section: .engineering),
            IOSNavItem(id: "p26", route: .stageArchive(projectID: nil), section: .engineering),
        ]
        if roles.isBuilderOrHigher || roles.roleNames.isEmpty {
            engineering.insert(IOSNavItem(id: "p10", route: .automations, section: .engineering), at: 2)
        }

        var insights: [IOSNavItem] = [
            IOSNavItem(id: "p23", route: .morningBrief(date: nil), section: .insights),
            IOSNavItem(id: "p24", route: .ledger, section: .insights),
            IOSNavItem(id: "p17", route: .settings(section: .general), section: .insights),
        ]
        if roles.canViewTeamDashboard {
            insights.insert(IOSNavItem(id: "p15", route: .teamDrilldown(subjectID: nil), section: .insights), at: 0)
            insights.insert(IOSNavItem(id: "p14", route: .teamToday, section: .insights), at: 0)
        }

        var admin: [IOSNavItem] = []
        if roles.canViewAdminHub {
            admin.append(IOSNavItem(id: "p18", route: .adminHub(tab: .health, alertID: nil), section: .admin))
        }
        if roles.canViewAdminPeople {
            let defaultTab: IOSAdminPeopleTab = (!roles.isAdmin && roles.isReleaseManager) ? .signing : .members
            admin.append(IOSNavItem(id: "p19", route: .adminPeople(tab: defaultTab), section: .admin))
        }
        if roles.canViewAuditLog {
            admin.append(IOSNavItem(id: "p20", route: .adminAudit, section: .admin))
        }
        admin.append(IOSNavItem(id: "p28", route: .setupReadOnly, section: .admin))

        var groups: [(IOSSidebarSection, [IOSNavItem])] = [
            (.workspace, workspace),
            (.engineering, engineering),
            (.insights, insights),
        ]
        if !admin.isEmpty {
            groups.append((.admin, admin))
        }
        return groups
    }
}
