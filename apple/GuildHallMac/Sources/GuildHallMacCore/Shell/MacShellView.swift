// GuildHallMacCore — Main macOS NavigationSplitView shell and secondary multi-window chrome.
// Spec: Dev Plan §7.1, §7.4, §7.13, §14.1, WP-140; Master Plan CR1, CR11, C28.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

/// Primary macOS workspace shell with role-aware sidebar, global header Hub Status Indicator,
/// >10 s unreachable banner, ⌘K Command Palette overlay, live `en`/`zh-Hans` toggle, and ⌘⇧O new window trigger.
public struct MacShellView: View {
    @Bindable public var coordinator: WorkspaceCoordinator
    @Bindable public var window: WindowSessionModel

    public init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ZStack {
            VStack(spacing: GuildTokens.Spacing.s0) {
                if coordinator.isUnreachableBannerVisible() {
                    HubUnreachableBannerView(locale: locale) {
                        window.isHubStatusPopoverPresented = true
                    }
                }

                NavigationSplitView {
                    sidebarContent
                        .navigationSplitViewColumnWidth(min: 230, ideal: 268, max: 340)
                } detail: {
                    ShellRouteContentView(coordinator: coordinator, window: window)
                }
            }

            if window.isCommandPalettePresented {
                CommandPaletteView(coordinator: coordinator, window: window)
            }
        }
        .toolbar {
            ToolbarItemGroup(placement: .automatic) {
                Button {
                    coordinator.toggleCommandPalette(in: window)
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.search.swiftUIImage
                            .font(.ghCaption)
                        Text("⌘K")
                            .font(.ghMicro)
                    }
                    .foregroundStyle(Color.ghTextSecondary)
                    .padding(.horizontal, GuildTokens.Spacing.s2)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .help(MacL10n.string("mac.shell.commandPalette", locale: locale))
                .accessibilityLabel(MacL10n.string("mac.shell.commandPalette", locale: locale))
                .accessibilityIdentifier("shell.toolbar.commandPalette")

                Button {
                    Task { _ = await coordinator.openInNewWindow(route: window.route) }
                } label: {
                    Text("⌘⇧O")
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s2)
                        .padding(.vertical, GuildTokens.Spacing.s1)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .help(MacL10n.string("mac.shell.openNewWindow", locale: locale))
                .accessibilityLabel(MacL10n.string("mac.shell.openNewWindow", locale: locale))
                .accessibilityIdentifier("shell.toolbar.newWindow")

                // V6 Global Header Hub Status Indicator (R48, DP §7.13): hidden when healthy.
                HubStatusToolbarView(
                    store: coordinator.appStore.hubStatusStore,
                    locale: locale,
                    isAdmin: coordinator.roleSet.canViewAdminHub,
                    isPopoverPresented: $window.isHubStatusPopoverPresented,
                    onOpenAdminHub: {
                        Task { await coordinator.navigate(window, to: .adminHub(tab: .health, alertID: nil)) }
                    }
                )

                connectionBadge

                Picker("", selection: $coordinator.locale) {
                    Text("EN").tag(GuildLocale.en)
                    Text("中文").tag(GuildLocale.zhHans)
                }
                .pickerStyle(.segmented)
                .frame(width: 96)

                Button {
                    Task { await coordinator.signOutAll() }
                } label: {
                    Text(MacL10n.string("mac.shell.signOut", locale: locale))
                        .font(.ghLabel)
                }
            }
        }
        .onAppear {
            coordinator.activeWindowID = window.id
        }
        .preferredColorScheme(coordinator.appearance.colorScheme)
    }

    private var connectionBadge: some View {
        let (key, tone): (String, GuildBadgeTone) = switch coordinator.appStore.hubStatusStore.connectionState {
        case .connected: ("mac.shell.connection.live", .success)
        case .connecting: ("mac.shell.connection.connecting", .info)
        case .reconnecting: ("mac.shell.connection.reconnecting", .warning)
        case .revoked: ("mac.shell.connection.revoked", .critical)
        case .disconnected: ("mac.shell.connection.offline", .neutral)
        }
        let tooltip: String
        if let profile = coordinator.appStore.hubStatusStore.hubState.status?.profile {
            tooltip = HubStatusPresentation.profileTooltip(profile: profile, locale: locale)
        } else {
            tooltip = MacL10n.string("hub.status.menuItem", locale: locale)
        }
        return Button {
            window.isHubStatusPopoverPresented.toggle()
        } label: {
            GuildStatusBadge(MacL10n.string(key, locale: locale), tone: tone, icon: .hubStatus)
        }
        .buttonStyle(.plain)
        .help(tooltip)
    }

    private var sidebarContent: some View {
        let sections = MacNavigationCatalog.visibleItems(for: coordinator.roleSet)
        return List {
            ForEach(sections, id: \.section) { group in
                Section {
                    ForEach(group.items) { nav in
                        let isSelected = isRouteSelected(nav.route)
                        Button {
                            Task {
                                if case .adminHub = nav.route {
                                    await coordinator.navigate(window, to: .adminHub(tab: coordinator.rememberedAdminHubTab(), alertID: nil))
                                } else {
                                    await coordinator.navigate(window, to: nav.route)
                                }
                            }
                        } label: {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                nav.route.icon.swiftUIImage
                                    .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                                Text(MacL10n.string(nav.route.titleKey, locale: locale))
                                    .font(.ghLabel)
                                    .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextPrimary)
                                    .lineLimit(1)
                                Spacer()
                            }
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel(MacL10n.string(nav.route.titleKey, locale: locale))
                        .accessibilityIdentifier("shell.sidebar.\(nav.id)")
                    }
                } header: {
                    Text(MacL10n.string(group.section.titleKey, locale: locale))
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }

            if !coordinator.appStore.projectStore.projects.isEmpty {
                Section {
                    ForEach(coordinator.appStore.projectStore.projects) { project in
                        Button {
                            Task {
                                await coordinator.appStore.openProject(project.id)
                                await coordinator.navigate(window, to: .projectOverview(projectID: project.id))
                            }
                        } label: {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                GuildIcon.projects.swiftUIImage
                                    .foregroundStyle(
                                        coordinator.appStore.projectStore.selectedProject?.id == project.id
                                            ? Color.ghBrandPrimary
                                            : Color.ghTextSecondary
                                    )
                                Text(project.name)
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .lineLimit(1)
                                Spacer()
                            }
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel(project.name)
                        .accessibilityIdentifier("shell.sidebar.project.\(project.id)")
                    }

                    ForEach(coordinator.appStore.projectStore.selectedProjectThreads) { thread in
                        Button {
                            Task { await coordinator.navigate(window, to: .thread(threadID: thread.id, scrollToSeq: nil)) }
                        } label: {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                let isPrivate = thread.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName
                                (isPrivate ? GuildIcon.lock : GuildIcon.thread).swiftUIImage
                                    .foregroundStyle(
                                        window.route.threadID == thread.id
                                            ? Color.ghBrandPrimary
                                            : Color.ghTextSecondary
                                    )
                                Text(thread.title.isEmpty ? thread.id : thread.title)
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .lineLimit(1)
                                Spacer()
                            }
                            .padding(.vertical, GuildTokens.Spacing.s1)
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel(thread.title.isEmpty ? thread.id : thread.title)
                        .accessibilityIdentifier("shell.sidebar.thread.\(thread.id)")
                    }
                } header: {
                    Text(MacL10n.string("mac.shell.section.projects", locale: locale))
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }
        }
        .listStyle(.sidebar)
    }

    private func isRouteSelected(_ candidate: MacRoute) -> Bool {
        switch (window.route, candidate) {
        case (.adminHub, .adminHub), (.adminPeople, .adminPeople), (.settings, .settings):
            return true
        default:
            return window.route == candidate
        }
    }
}

/// Secondary window scene content (`⌘⇧O`) sharing the exact same `WorkspaceCoordinator` and single `StreamClient`.
public struct SecondaryWindowView: View {
    @Bindable public var coordinator: WorkspaceCoordinator
    public let descriptor: SecondaryWindowDescriptor

    public init(coordinator: WorkspaceCoordinator, descriptor: SecondaryWindowDescriptor) {
        self.coordinator = coordinator
        self.descriptor = descriptor
    }

    public var body: some View {
        let windowModel = coordinator.registerSecondaryWindow(descriptor: descriptor)
        Group {
            if !coordinator.appStore.isSignedIn {
                SignInView(coordinator: coordinator)
            } else if coordinator.isWorkspaceBlockedByPrivacyGate {
                PrivacyNoticeGateView(coordinator: coordinator)
            } else {
                MacShellView(coordinator: coordinator, window: windowModel)
            }
        }
        .onDisappear {
            Task { await coordinator.closeSecondaryWindow(id: descriptor.id) }
        }
    }
}
