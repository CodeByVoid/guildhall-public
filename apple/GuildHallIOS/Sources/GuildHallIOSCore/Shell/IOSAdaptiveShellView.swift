// GuildHallIOSCore — Adaptive Shell (iPhone 5-tab TabView + iPadOS NavigationSplitView),
// P01 Sign-in / Privacy Gate root coordinator, and complete 28-page non-TV route renderer.
// Spec: Dev Plan §9.1, §9.4, §14.1, WP-203..WP-206, WP-307.

import Foundation
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

/// Renders ANY of the 28 non-TV iOS/iPadOS pages of Dev Plan §14.1.
public struct IOSRouteDestinationView: View {
    public let route: IOSRoute
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(
        route: IOSRoute,
        coordinator: IOSAppCoordinator,
        onNavigate: @escaping (IOSRoute) -> Void
    ) {
        self.route = route
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    public var body: some View {
        switch route {
        case .signIn:
            IOSSignInView(
                hubURLString: Binding(
                    get: { coordinator.appStore.hubURLString },
                    set: { coordinator.appStore.hubURLString = $0 }
                ),
                locale: coordinator.locale,
                isAuthenticating: coordinator.appStore.isAuthenticating,
                errorMessage: coordinator.appStore.authError,
                onSignInFeishu: {
                    Task { await coordinator.appStore.signInWithFeishu() }
                },
                onSignInDevToken: { token, deviceID in
                    Task {
                        if !token.isEmpty {
                            await coordinator.appStore.signInWithDevToken(accessToken: token, deviceID: deviceID)
                        }
                        coordinator.completeLocalSignIn()
                    }
                },
                onToggleLocale: {
                    coordinator.locale = coordinator.locale == .en ? .zhHans : .en
                }
            )
        case .home:
            IOSHomeView(coordinator: coordinator, onNavigate: onNavigate)
        case .projects:
            IOSProjectsView(coordinator: coordinator, onNavigate: onNavigate)
        case .projectOverview(let projectID):
            IOSProjectOverviewView(projectID: projectID, coordinator: coordinator, onNavigate: onNavigate)
        case .thread(let threadID, let seq):
            IOSThreadView(threadID: threadID, scrollToSeq: seq, coordinator: coordinator)
        case .newThread(let projectID):
            IOSNewThreadView(initialProjectID: projectID, coordinator: coordinator) { created in
                onNavigate(.thread(threadID: created.id, scrollToSeq: nil))
            }
        case .runDetail(let runID):
            IOSRunDetailView(runID: runID, coordinator: coordinator, onNavigate: onNavigate)
        case .buildWorkspace(let jobID):
            IOSBuildWorkspaceReadOnlyView(jobID: jobID, coordinator: coordinator)
        case .inbox:
            IOSInboxView(coordinator: coordinator, onNavigate: onNavigate)
        case .automations:
            IOSAutomationsView(coordinator: coordinator, onNavigate: onNavigate)
        case .automationBuilder(let automationID):
            IOSAutomationBuilderReadOnlyView(automationID: automationID, coordinator: coordinator)
        case .runsHistory:
            IOSRunsHistoryView(coordinator: coordinator, onNavigate: onNavigate)
        case .library:
            IOSLibraryView(coordinator: coordinator)
        case .teamToday:
            IOSTeamTodayView(coordinator: coordinator, onNavigate: onNavigate)
        case .teamDrilldown(let subjectID):
            IOSTeamDrilldownView(subjectID: subjectID, coordinator: coordinator)
        case .search:
            IOSSearchView(coordinator: coordinator, onNavigate: onNavigate)
        case .settings(let section):
            IOSSettingsView(initialSection: section, coordinator: coordinator, onNavigate: onNavigate)
        case .adminHub(let tab, _):
            IOSAdminHubLevelEView(initialTab: tab, coordinator: coordinator)
        case .adminPeople(let tab):
            IOSAdminPeopleReadOnlyView(initialTab: tab, coordinator: coordinator)
        case .adminAudit:
            IOSAdminAuditReadOnlyView(coordinator: coordinator)
        case .projectBoard(let projectID):
            IOSProjectBoardView(projectID: projectID, coordinator: coordinator, onNavigate: onNavigate)
        case .morningBrief(let date):
            IOSMorningBriefView(date: date, coordinator: coordinator)
        case .ledger:
            IOSLedgerView(coordinator: coordinator)
        case .dailyLog:
            IOSDailyLogView(coordinator: coordinator)
        case .stageArchive(let projectID):
            IOSStageArchiveView(projectID: projectID, coordinator: coordinator)
        case .setupReadOnly:
            IOSSetupReadOnlyView(steps: coordinator.setupSteps, locale: coordinator.locale)
        case .backlogItem(let itemID):
            IOSBacklogItemView(itemID: itemID, coordinator: coordinator)
        case .notifications:
            IOSNotificationsView(coordinator: coordinator, onNavigate: onNavigate)
        }
    }
}

/// Compact iPhone "More" hub reaching every additional workspace, insights, Phase 3, and admin screen.
public struct IOSMoreMenuView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        List {
            ForEach(IOSNavigationCatalog.sidebarSections(for: coordinator.roles), id: \.section) { group in
                Section(IOSL10n.string(group.section.titleKey, locale: locale)) {
                    ForEach(group.items) { item in
                        Button {
                            onNavigate(item.route)
                        } label: {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                item.route.icon.swiftUIImage
                                    .foregroundStyle(Color.ghBrandPrimary)
                                Text(IOSL10n.string(item.route.titleKey, locale: locale))
                                    .font(.ghBody)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                                if item.route.pageID.accessLevel == .readOnly {
                                    GuildStatusBadge(IOSL10n.string("ios.shell.readOnlyBadge", locale: locale), tone: .neutral)
                                } else if item.route.pageID.accessLevel == .emergency {
                                    GuildStatusBadge(IOSL10n.string("ios.shell.emergencyBadge", locale: locale), tone: .warning)
                                }
                            }
                        }
                        .buttonStyle(.plain)
                    }
                }
            }
        }
        .navigationTitle(IOSL10n.string("ios.tab.more", locale: locale))
    }
}

/// Layout mode selector (compact iPhone 5-tab `TabView` vs regular iPadOS `NavigationSplitView`).
public enum IOSLayoutMode: String, Sendable, Equatable {
    case compactPhone
    case regularPad
}

/// Root adaptive iOS/iPadOS shell gating P01 Sign-in -> P01 Privacy Notice Gate -> Compact/Regular Shell.
public struct IOSAdaptiveShellView: View {
    public let coordinator: IOSAppCoordinator
    public let layoutOverride: IOSLayoutMode?

    @State private var phoneNavPath: [IOSRoute] = []
    #if os(iOS)
    @Environment(\.horizontalSizeClass) private var horizontalSizeClass
    #endif

    public init(coordinator: IOSAppCoordinator, layoutOverride: IOSLayoutMode? = nil) {
        self.coordinator = coordinator
        self.layoutOverride = layoutOverride
    }

    private var effectiveLayout: IOSLayoutMode {
        if let layoutOverride { return layoutOverride }
        #if os(iOS)
        return horizontalSizeClass == .regular ? .regularPad : .compactPhone
        #else
        return .regularPad
        #endif
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        Group {
            if !coordinator.isSignedIn {
                IOSRouteDestinationView(route: .signIn, coordinator: coordinator) { next in
                    coordinator.navigate(to: next)
                }
            } else if coordinator.privacyGate.isBlockingHome {
                IOSPrivacyNoticeGateView(
                    controller: coordinator.privacyGate,
                    snapshot: coordinator.whatIsRecordedSnapshot,
                    locale: Binding(
                        get: { coordinator.locale },
                        set: { coordinator.locale = $0 }
                    )
                )
            } else {
                switch effectiveLayout {
                case .compactPhone:
                    compactTabShell
                case .regularPad:
                    regularSplitShell
                }
            }
        }
        .onOpenURL { url in
            if let route = coordinator.handleDeepLink(url) {
                phoneNavPath = [route]
            }
        }
    }

    private var compactTabShell: some View {
        TabView(
            selection: Binding(
                get: { coordinator.selectedTab },
                set: { coordinator.selectedTab = $0 }
            )
        ) {
            tabStack(root: .home, tab: .home)
            tabStack(root: .projects, tab: .projects)
            tabStack(root: .runsHistory, tab: .runs)
            tabStack(root: .inbox, tab: .inbox)
            moreTabStack
        }
    }

    private func tabStack(root: IOSRoute, tab: IOSTab) -> some View {
        NavigationStack(path: $phoneNavPath) {
            IOSRouteDestinationView(route: root, coordinator: coordinator) { next in
                coordinator.navigate(to: next)
                phoneNavPath.append(next)
            }
            .toolbar {
                ToolbarItem(placement: .automatic) {
                    hubStatusToolbarItem
                }
            }
            .navigationDestination(for: IOSRoute.self) { dest in
                IOSRouteDestinationView(route: dest, coordinator: coordinator) { next in
                    coordinator.navigate(to: next)
                    phoneNavPath.append(next)
                }
                .toolbar {
                    ToolbarItem(placement: .automatic) {
                        hubStatusToolbarItem
                    }
                }
            }
        }
        .tabItem {
            tab.icon.swiftUIImage
            Text(tab.title(locale: locale))
        }
        .tag(tab)
    }

    private var moreTabStack: some View {
        NavigationStack(path: $phoneNavPath) {
            IOSMoreMenuView(coordinator: coordinator) { next in
                coordinator.navigate(to: next)
                phoneNavPath.append(next)
            }
            .toolbar {
                ToolbarItem(placement: .automatic) {
                    hubStatusToolbarItem
                }
            }
            .navigationDestination(for: IOSRoute.self) { dest in
                IOSRouteDestinationView(route: dest, coordinator: coordinator) { next in
                    coordinator.navigate(to: next)
                    phoneNavPath.append(next)
                }
                .toolbar {
                    ToolbarItem(placement: .automatic) {
                        hubStatusToolbarItem
                    }
                }
            }
        }
        .tabItem {
            IOSTab.more.icon.swiftUIImage
            Text(IOSTab.more.title(locale: locale))
        }
        .tag(IOSTab.more)
    }

    private var regularSplitShell: some View {
        NavigationSplitView {
            List {
                ForEach(IOSNavigationCatalog.sidebarSections(for: coordinator.roles), id: \.section) { group in
                    Section(IOSL10n.string(group.section.titleKey, locale: locale)) {
                        ForEach(group.items) { item in
                            Button {
                                coordinator.navigate(to: item.route)
                            } label: {
                                HStack(spacing: GuildTokens.Spacing.s2) {
                                    item.route.icon.swiftUIImage
                                        .foregroundStyle(
                                            coordinator.selectedRoute == item.route
                                                ? Color.ghBrandPrimary
                                                : Color.ghTextSecondary
                                        )
                                    Text(IOSL10n.string(item.route.titleKey, locale: locale))
                                        .font(.ghBodyCompact)
                                        .foregroundStyle(Color.ghTextPrimary)
                                }
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }
            }
            .navigationTitle(IOSL10n.string("ios.signin.title", locale: locale))
        } detail: {
            NavigationStack {
                IOSRouteDestinationView(route: coordinator.selectedRoute, coordinator: coordinator) { next in
                    coordinator.navigate(to: next)
                }
                .toolbar {
                    ToolbarItem(placement: .automatic) {
                        hubStatusToolbarItem
                    }
                }
            }
        }
    }

    private var hubStatusToolbarItem: some View {
        IOSHubStatusIndicator(
            hubStatusStore: coordinator.appStore.hubStatusStore,
            isAdmin: coordinator.roles.isAdmin,
            locale: locale
        ) {
            let target = IOSRoute.adminHub(tab: .health, alertID: nil)
            coordinator.navigate(to: target)
            if effectiveLayout == .compactPhone {
                phoneNavPath.append(target)
            }
        }
    }
}
