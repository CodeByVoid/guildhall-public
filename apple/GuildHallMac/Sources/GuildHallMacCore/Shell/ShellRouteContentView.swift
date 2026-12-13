// GuildHallMacCore — Content router for all macOS desktop routes (Dev Plan §14.1, WP-140–WP-144).
// Renders live WP-140–WP-144 pages (P02 Home, P03 Projects, P04 Project overview, P05 live thread,
// P06 New thread, P07 Run detail, P08 Build workspace, P09 Inbox, P12 Runs history, P16 Search,
// P22 Project board, P28 First-run setup, P29 Backlog item, P30 Notifications)
// and clean live-data shell views for remaining §14.1 routes.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct ShellRouteContentView: View {
    @Bindable public var coordinator: WorkspaceCoordinator
    public let window: WindowSessionModel

    public init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        switch window.route {
        case .thread(let threadID, let scrollToSeq):
            LiveThreadView(
                appStore: coordinator.appStore,
                threadID: threadID,
                scrollToSeq: scrollToSeq,
                locale: locale,
                cacheDatabase: coordinator.cacheDatabase,
                onNavigate: { target in
                    Task { await coordinator.navigate(window, to: target) }
                },
                onOpenInNewWindow: { id in
                    Task { _ = await coordinator.openInNewWindow(route: .thread(threadID: id, scrollToSeq: scrollToSeq)) }
                }
            )

        case .setup:
            SetupWizardView(
                controller: coordinator.ensureSetupController(),
                locale: locale,
                onOpenWalls: {
                    Task { await coordinator.navigate(window, to: .adminHub(tab: .walls, alertID: nil)) }
                },
                onOpenAutomations: {
                    Task { await coordinator.navigate(window, to: .automations) }
                },
                onOpenStageArchive: {
                    Task { await coordinator.navigate(window, to: .stageArchive) }
                }
            )

        case .home:
            HomeRouteHostView(coordinator: coordinator, window: window)

        case .projects:
            ProjectsRouteHostView(coordinator: coordinator, window: window)

        case .projectOverview(let projectID):
            ProjectOverviewRouteHostView(coordinator: coordinator, window: window, projectID: projectID)
                .id(projectID)

        case .newThread(let projectID):
            NewThreadRouteHostView(coordinator: coordinator, window: window, preselectedProjectID: projectID)
                .id(projectID ?? "_scratch")

        case .runDetail(let runID):
            RunDetailRouteHostView(coordinator: coordinator, window: window, runID: runID)
                .id(runID)

        case .buildWorkspace(let jobID):
            BuildWorkspaceRouteHostView(coordinator: coordinator, window: window, initialJobID: jobID)
                .id(jobID ?? "_build_workspace")

        case .runsHistory:
            RunsHistoryRouteHostView(coordinator: coordinator, window: window)

        case .inbox:
            InboxRouteHostView(coordinator: coordinator, window: window)

        case .search:
            SearchRouteHostView(coordinator: coordinator, window: window)

        case .projectBoard(let projectID):
            ProjectBoardRouteHostView(coordinator: coordinator, window: window, projectID: projectID)
                .id(projectID)

        case .backlogItem(let itemID):
            BacklogItemRouteHostView(coordinator: coordinator, window: window, itemID: itemID)
                .id(itemID)

        case .notifications:
            NotificationsRouteHostView(coordinator: coordinator, window: window)

        case .settings(let section):
            SettingsRouteHostView(coordinator: coordinator, window: window, initialSection: section)

        case .adminHub(let tab, let alertID):
            AdminHubRouteHostView(coordinator: coordinator, window: window, selectedTab: tab, highlightedAlertID: alertID)

        case .adminPeople(let tab):
            AdminPeopleRouteHostView(coordinator: coordinator, window: window, selectedTab: tab)

        case .adminAudit:
            AuditRouteHostView(coordinator: coordinator, window: window)

        case .teamToday:
            AnalyticsRouteHostView(coordinator: coordinator, window: window)

        case .teamDrilldown(let subjectID):
            TeamDashboardRouteHostView(coordinator: coordinator, window: window, initialSubjectID: subjectID)
                .id(subjectID ?? "_team_dashboard")

        case .morningBrief(let date):
            MorningBriefRouteHostView(coordinator: coordinator, window: window, initialDate: date)
                .id(date ?? "_brief_today")

        case .ledger:
            LedgerRouteHostView(coordinator: coordinator, window: window)

        case .dailyLog:
            DailyLogRouteHostView(coordinator: coordinator, window: window)

        case .automations:
            AutomationsRouteHostView(coordinator: coordinator, window: window)

        case .automationBuilder(let automationID):
            AutomationBuilderRouteHostView(coordinator: coordinator, window: window, automationID: automationID)
                .id(automationID ?? "_new_automation")

        case .library:
            LibraryRouteHostView(coordinator: coordinator, window: window)

        case .stageArchive:
            StageArchiveRouteHostView(coordinator: coordinator, window: window)
        }
    }
}

// MARK: - Stateful Route Host Views (WP-141: P02, P03, P04, P06)

private struct HomeRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: HomeViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: HomeViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        HomeView(
            viewModel: viewModel,
            locale: coordinator.locale,
            setupController: coordinator.setupController,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct ProjectsRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: ProjectsViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: ProjectsViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        ProjectsView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onOpenProject: { projectID in
                Task {
                    await coordinator.appStore.openProject(projectID)
                    await coordinator.navigate(window, to: .projectOverview(projectID: projectID))
                }
            },
            onNewThread: { projectID in
                Task { await coordinator.navigate(window, to: .newThread(projectID: projectID)) }
            },
            onOpenBoard: { projectID in
                Task { await coordinator.navigate(window, to: .projectBoard(projectID: projectID)) }
            }
        )
    }
}

private struct ProjectOverviewRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let projectID: String
    @State private var viewModel: ProjectOverviewViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, projectID: String) {
        self.coordinator = coordinator
        self.window = window
        self.projectID = projectID
        self._viewModel = State(initialValue: ProjectOverviewViewModel(projectID: projectID, appStore: coordinator.appStore))
    }

    var body: some View {
        ProjectOverviewView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct NewThreadRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let preselectedProjectID: String?
    @State private var viewModel: NewThreadViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, preselectedProjectID: String?) {
        self.coordinator = coordinator
        self.window = window
        self.preselectedProjectID = preselectedProjectID
        self._viewModel = State(initialValue: NewThreadViewModel(
            appStore: coordinator.appStore,
            preselectedProjectID: preselectedProjectID,
            onCreated: { created in
                await coordinator.navigate(window, to: .thread(threadID: created.id, scrollToSeq: nil))
            }
        ))
    }

    var body: some View {
        NewThreadView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onCancel: {
                Task {
                    let target: MacRoute = preselectedProjectID.map { .projectOverview(projectID: $0) } ?? .home
                    await coordinator.navigate(window, to: target)
                }
            }
        )
    }
}

// MARK: - Stateful Route Host Views (WP-143: P07 Run detail, P08 Build workspace, P12 Runs history)

private struct RunDetailRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let runID: String
    @State private var viewModel: RunDetailViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, runID: String) {
        self.coordinator = coordinator
        self.window = window
        self.runID = runID
        self._viewModel = State(initialValue: RunDetailViewModel(runID: runID, appStore: coordinator.appStore))
    }

    var body: some View {
        RunDetailView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct BuildWorkspaceRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let initialJobID: String?
    @State private var viewModel: BuildWorkspaceViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, initialJobID: String?) {
        self.coordinator = coordinator
        self.window = window
        self.initialJobID = initialJobID
        self._viewModel = State(initialValue: BuildWorkspaceViewModel(initialJobID: initialJobID, appStore: coordinator.appStore))
    }

    var body: some View {
        BuildWorkspaceView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct RunsHistoryRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: RunsHistoryViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: RunsHistoryViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        RunsHistoryView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

// MARK: - Stateful Route Host Views (WP-144: P09 Inbox, P16 Search, P22 Project board, P29 Backlog item, P30 Notifications)

private struct InboxRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: InboxViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: InboxViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        InboxView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct SearchRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: SearchViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        let vm = SearchViewModel(appStore: coordinator.appStore)
        if !coordinator.commandPaletteQuery.isEmpty {
            vm.query = coordinator.commandPaletteQuery
        }
        self._viewModel = State(initialValue: vm)
    }

    var body: some View {
        SearchView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct ProjectBoardRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let projectID: String
    @State private var viewModel: ProjectBoardViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, projectID: String) {
        self.coordinator = coordinator
        self.window = window
        self.projectID = projectID
        self._viewModel = State(initialValue: ProjectBoardViewModel(projectID: projectID, appStore: coordinator.appStore))
    }

    var body: some View {
        ProjectBoardView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct BacklogItemRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let itemID: String
    @State private var viewModel: BacklogItemViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, itemID: String) {
        self.coordinator = coordinator
        self.window = window
        self.itemID = itemID
        self._viewModel = State(initialValue: BacklogItemViewModel(itemID: itemID, appStore: coordinator.appStore))
    }

    var body: some View {
        BacklogItemView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct NotificationsRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: NotificationsViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: NotificationsViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        NotificationsView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

// MARK: - Stateful Route Host Views (WP-145 + WP-187: P17 Settings, P18 Admin Hub, P19 Providers, P20 Audit, P25 Daily Log)

private struct SettingsRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let initialSection: SettingsSection
    @State private var viewModel: SettingsViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, initialSection: SettingsSection) {
        self.coordinator = coordinator
        self.window = window
        self.initialSection = initialSection
        self._viewModel = State(initialValue: SettingsViewModel(
            appStore: coordinator.appStore,
            crashCaptureService: coordinator.crashCaptureService
        ))
    }

    var body: some View {
        SettingsView(
            viewModel: viewModel,
            appearance: $coordinator.appearance,
            locale: $coordinator.locale,
            initialSection: initialSection,
            onOpenNotifications: {
                Task { await coordinator.navigate(window, to: .notifications) }
            },
            onOpenSigningTab: {
                Task { await coordinator.navigate(window, to: .adminPeople(tab: .signing)) }
            }
        )
    }
}

private struct AdminHubRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let selectedTab: AdminHubTab
    let highlightedAlertID: String?
    @State private var viewModel: AdminHubViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, selectedTab: AdminHubTab, highlightedAlertID: String?) {
        self.coordinator = coordinator
        self.window = window
        self.selectedTab = selectedTab
        self.highlightedAlertID = highlightedAlertID
        self._viewModel = State(initialValue: AdminHubViewModel(
            appStore: coordinator.appStore,
            initialTab: selectedTab,
            highlightedAlertID: highlightedAlertID
        ))
    }

    var body: some View {
        AdminHubView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onSelectTabRoute: { tab in
                coordinator.rememberAdminHubTab(tab)
                Task { await coordinator.navigate(window, to: .adminHub(tab: tab, alertID: nil)) }
            }
        )
        .onChange(of: selectedTab) { _, nextTab in
            if viewModel.selectedTab != nextTab {
                viewModel.selectTab(nextTab)
            }
        }
        .onChange(of: highlightedAlertID) { _, nextAlert in
            if let nextAlert {
                viewModel.highlightedItemID = nextAlert
            }
        }
    }
}

private struct AdminPeopleRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let selectedTab: AdminPeopleTab
    @State private var viewModel: AdminPeopleViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, selectedTab: AdminPeopleTab) {
        self.coordinator = coordinator
        self.window = window
        self.selectedTab = selectedTab
        self._viewModel = State(initialValue: AdminPeopleViewModel(
            appStore: coordinator.appStore,
            initialTab: selectedTab
        ))
    }

    var body: some View {
        AdminPeopleView(viewModel: viewModel, locale: coordinator.locale)
            .onAppear {
                viewModel.onSelectTabRoute = { tab in
                    Task { await coordinator.navigate(window, to: .adminPeople(tab: tab)) }
                }
            }
            .onChange(of: selectedTab) { _, nextTab in
                if viewModel.selectedTab != nextTab {
                    viewModel.selectTab(nextTab)
                }
            }
    }
}

private struct AuditRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: AuditViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: AuditViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        AuditView(viewModel: viewModel, locale: coordinator.locale)
    }
}

private struct DailyLogRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: DailyLogViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: DailyLogViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        DailyLogView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

// MARK: - Stateful Route Host Views (WP-220: P14 Analytics, P15 Team Dashboard, P23 Morning Brief, P24 Ledger)

private struct AnalyticsRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: AnalyticsViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: AnalyticsViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        AnalyticsView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onOpenTeamDashboard: {
                Task { await coordinator.navigate(window, to: .teamDrilldown(subjectID: nil)) }
            },
            onOpenProjectDrilldown: { projectID in
                Task { await coordinator.navigate(window, to: .teamDrilldown(subjectID: projectID)) }
            }
        )
    }
}

private struct TeamDashboardRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let initialSubjectID: String?
    @State private var viewModel: TeamDashboardViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, initialSubjectID: String?) {
        self.coordinator = coordinator
        self.window = window
        self.initialSubjectID = initialSubjectID
        self._viewModel = State(initialValue: TeamDashboardViewModel(
            appStore: coordinator.appStore,
            initialSubjectID: initialSubjectID
        ))
    }

    var body: some View {
        TeamDashboardView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onNavigate: { route in
                Task { await coordinator.navigate(window, to: route) }
            }
        )
    }
}

private struct MorningBriefRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let initialDate: String?
    @State private var viewModel: MorningBriefViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, initialDate: String?) {
        self.coordinator = coordinator
        self.window = window
        self.initialDate = initialDate
        self._viewModel = State(initialValue: MorningBriefViewModel(
            appStore: coordinator.appStore,
            date: initialDate
        ))
    }

    var body: some View {
        MorningBriefView(viewModel: viewModel, locale: coordinator.locale)
    }
}

private struct LedgerRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: LedgerViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: LedgerViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        LedgerView(viewModel: viewModel, locale: coordinator.locale)
    }
}

// MARK: - Stateful Route Host Views (WP-305: P10 Automations, P11 Automation Builder, P13 Library, P26 Stage Archive)

private struct AutomationsRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: AutomationsViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: AutomationsViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        AutomationsView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onOpenBuilder: { automationID in
                Task { await coordinator.navigate(window, to: .automationBuilder(automationID: automationID)) }
            }
        )
    }
}

private struct AutomationBuilderRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    let automationID: String?
    @State private var viewModel: AutomationBuilderViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel, automationID: String?) {
        self.coordinator = coordinator
        self.window = window
        self.automationID = automationID
        self._viewModel = State(initialValue: AutomationBuilderViewModel(
            automationID: automationID,
            appStore: coordinator.appStore
        ))
    }

    var body: some View {
        AutomationBuilderView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onBack: {
                Task { await coordinator.navigate(window, to: .automations) }
            }
        )
    }
}

private struct LibraryRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: LibraryViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: LibraryViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        LibraryView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onUseInThread: { tpl in
                Task {
                    _ = await viewModel.instantiate(template: tpl, targetKind: "thread", targetID: "thr_new")
                    await coordinator.navigate(window, to: .newThread(projectID: coordinator.appStore.projectStore.selectedProjectID))
                }
            },
            onUseInAutomation: { tpl in
                Task {
                    _ = await viewModel.instantiate(template: tpl, targetKind: "automation", targetID: "aut_new")
                    await coordinator.navigate(window, to: .automationBuilder(automationID: nil))
                }
            }
        )
    }
}

private struct StageArchiveRouteHostView: View {
    @Bindable var coordinator: WorkspaceCoordinator
    let window: WindowSessionModel
    @State private var viewModel: StageArchiveViewModel

    init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
        self._viewModel = State(initialValue: StageArchiveViewModel(appStore: coordinator.appStore))
    }

    var body: some View {
        StageArchiveView(
            viewModel: viewModel,
            locale: coordinator.locale,
            onOpenStorageSettings: {
                Task { await coordinator.navigate(window, to: .adminHub(tab: .storage, alertID: nil)) }
            }
        )
    }
}
