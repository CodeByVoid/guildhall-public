// GuildHallMacCore — Centralized AppSession / WorkspaceCoordinator managing ONE shared
// StreamClient WebSocket across all macOS windows, ⌘K Command Palette, ⌘⇧O multi-window,
// `guildhall://` deep-link routing, live locale switching, and Privacy Gate enforcement.
// Spec: Dev Plan §7.1, §7.4, §7.13, §7.16, WP-140; Master Plan CR1, CR11, CR13, C28.

import Foundation
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

/// Value payload passed to SwiftUI's `WindowGroup(for: SecondaryWindowDescriptor.self)` (⌘⇧O).
public struct SecondaryWindowDescriptor: Codable, Hashable, Sendable, Identifiable {
    public let id: UUID
    public let route: MacRoute

    public init(id: UUID = UUID(), route: MacRoute) {
        self.id = id
        self.route = route
    }
}

/// Per-window navigation & transient UI state sharing the single central `WorkspaceCoordinator`.
@Observable
@MainActor
public final class WindowSessionModel: Identifiable {
    public let id: UUID
    public let isPrimary: Bool
    public var route: MacRoute
    public var isCommandPalettePresented: Bool = false
    public var isHubStatusPopoverPresented: Bool = false
    public var highlightedSeq: Int64?
    public private(set) var retainedTopic: String?

    public init(id: UUID = UUID(), isPrimary: Bool = false, route: MacRoute = .home) {
        self.id = id
        self.isPrimary = isPrimary
        self.route = route
        if case .thread(_, let seq) = route {
            self.highlightedSeq = seq
        }
    }

    internal func updateRetainedTopic(_ topic: String?) {
        self.retainedTopic = topic
    }
}

/// One searchable entry in the ⌘K Command Palette (P16).
public struct CommandPaletteItem: Sendable, Hashable, Identifiable {
    public enum Category: String, CaseIterable, Sendable, Hashable, Identifiable {
        case route
        case project
        case thread
        case message
        case backlogItem
        case action

        public var id: String { rawValue }
    }

    public enum Action: Sendable, Hashable {
        case navigate(MacRoute)
        case openInNewWindow(MacRoute)
        case toggleLocale
        case showHubStatus
        case signOut
    }

    public let id: String
    public let category: Category
    public let title: String
    public let subtitle: String
    public let icon: GuildIcon
    public let keywords: [String]
    public let isPrivate: Bool
    public let projectID: String
    public let action: Action

    public init(
        id: String,
        category: Category,
        title: String,
        subtitle: String = "",
        icon: GuildIcon,
        keywords: [String] = [],
        isPrivate: Bool = false,
        projectID: String = "",
        action: Action
    ) {
        self.id = id
        self.category = category
        self.title = title
        self.subtitle = subtitle
        self.icon = icon
        self.keywords = keywords
        self.isPrivate = isPrivate
        self.projectID = projectID
        self.action = action
    }
}

/// Centralized session & multi-window coordinator for GuildHallMac.
/// Owns exactly ONE `AppStore` (and therefore ONE `StreamClient` WebSocket connection) shared by all windows.
@Observable
@MainActor
public final class WorkspaceCoordinator {
    public static let localeDefaultsKey = "guildhall.mac.locale"
    public static let appearanceDefaultsKey = "guildhall.mac.appearance"

    public let appStore: AppStore
    public let cacheDatabase: GuildCacheDatabase?
    public let crashCaptureService: CrashCaptureService
    public let mainWindow: WindowSessionModel
    public private(set) var secondaryWindows: [WindowSessionModel] = []
    public var activeWindowID: UUID

    public var locale: GuildLocale {
        didSet {
            appStore.languageCode = locale.rawValue
            userDefaults?.set(locale.rawValue, forKey: Self.localeDefaultsKey)
        }
    }

    public var appearance: AppAppearancePreference {
        didSet {
            userDefaults?.set(appearance.rawValue, forKey: Self.appearanceDefaultsKey)
        }
    }

    public var commandPaletteQuery: String = ""
    public var lastHandledDeepLink: GuildDeepLinkRoute?
    public var pendingDeepLinkWhileGated: GuildDeepLinkRoute?
    public var onRequestOpenSecondaryWindow: ((SecondaryWindowDescriptor) -> Void)?

    private let userDefaults: UserDefaults?
    private let setupPersistence: any SetupPersistenceStore
    public private(set) var setupController: SetupWizardController?

    public init(
        appStore: AppStore,
        cacheDatabase: GuildCacheDatabase? = nil,
        setupPersistence: (any SetupPersistenceStore)? = nil,
        crashCaptureService: CrashCaptureService? = nil,
        locale: GuildLocale? = nil,
        appearance: AppAppearancePreference? = nil,
        userDefaults: UserDefaults? = .standard
    ) {
        self.appStore = appStore
        self.cacheDatabase = cacheDatabase
        self.crashCaptureService = crashCaptureService ?? CrashCaptureService(
            memberEnabled: appStore.crashReportsMemberEnabled,
            adminEnabled: appStore.crashReportsAdminEnabled
        )
        self.userDefaults = userDefaults

        let resolvedLocale: GuildLocale
        if let locale {
            resolvedLocale = locale
        } else if let saved = userDefaults?.string(forKey: Self.localeDefaultsKey) {
            resolvedLocale = GuildLocale.resolve(saved)
        } else {
            resolvedLocale = .en
        }
        self.locale = resolvedLocale
        self.appStore.languageCode = resolvedLocale.rawValue

        if let appearance {
            self.appearance = appearance
        } else if let savedAppearance = userDefaults?.string(forKey: Self.appearanceDefaultsKey),
                  let parsed = AppAppearancePreference(rawValue: savedAppearance)
        {
            self.appearance = parsed
        } else {
            self.appearance = .system
        }

        let primary = WindowSessionModel(isPrimary: true, route: .home)
        self.mainWindow = primary
        self.activeWindowID = primary.id

        if let setupPersistence {
            self.setupPersistence = setupPersistence
        } else if let cacheDatabase {
            self.setupPersistence = GRDBSetupPersistenceStore(database: cacheDatabase)
        } else {
            self.setupPersistence = InMemorySetupPersistenceStore()
        }
    }

    /// All currently open windows (main + secondary), all sharing `appStore.streamClient`.
    public var allWindows: [WindowSessionModel] {
        [mainWindow] + secondaryWindows
    }

    /// Active window model (falls back to `mainWindow`).
    public var activeWindow: WindowSessionModel {
        allWindows.first(where: { $0.id == activeWindowID }) ?? mainWindow
    }

    /// Role capability set for the signed-in member.
    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    /// Whether navigation into the workspace is blocked behind P01 or the V6 Privacy Notice Gate.
    public var isWorkspaceBlockedByPrivacyGate: Bool {
        appStore.isSignedIn && appStore.privacyStore.needsAcknowledgement
    }

    /// Whether the unreachable banner should display (> 10 s stream disconnect, §7.13).
    public func isUnreachableBannerVisible(nowMs: Int64? = nil) -> Bool {
        appStore.isSignedIn && appStore.hubStatusStore.isUnreachableExceeded(nowMs: nowMs)
    }

    /// Returns or creates the P28 First-run setup controller bound to the active hub & persistence store.
    public func ensureSetupController(service: (any SetupServiceClient)? = nil) -> SetupWizardController {
        if let existing = setupController {
            return existing
        }
        let resolvedService: any SetupServiceClient
        if let service {
            resolvedService = service
        } else if let rpc = appStore.rpcClient {
            resolvedService = RPCSetupServiceClient(rpc: rpc)
        } else {
            resolvedService = FakeSetupServiceClient()
        }
        let hubKey = appStore.hubURLString
        let controller = SetupWizardController(
            hubKey: hubKey,
            service: resolvedService,
            persistence: setupPersistence
        )
        self.setupController = controller
        return controller
    }

    /// Resets cached setup controller (e.g. on sign-out or hub switch).
    public func resetSetupController() {
        setupController = nil
    }

    /// Returns the last-visited P18 tab remembered for the signed-in member (WP-187 step 1).
    public func rememberedAdminHubTab() -> AdminHubTab {
        let memberID = appStore.currentMember?.id ?? "anonymous"
        return AdminHubViewModel.rememberedTab(for: memberID, userDefaults: userDefaults)
    }

    /// Saves the last-visited P18 tab for the signed-in member.
    public func rememberAdminHubTab(_ tab: AdminHubTab) {
        let memberID = appStore.currentMember?.id ?? "anonymous"
        userDefaults?.set(tab.rawValue, forKey: AdminHubViewModel.lastTabDefaultsPrefix + memberID)
    }

    // MARK: - Navigation & multi-window shared-WebSocket lifecycle (CR1)

    /// Navigates `window` to `route`, updating reference-counted topic subscriptions on the single `StreamClient`.
    /// Blocked while the V6 Privacy Notice Gate requires acknowledgement (R38, CR13).
    public func navigate(_ window: WindowSessionModel, to route: MacRoute) async {
        guard !isWorkspaceBlockedByPrivacyGate else {
            return
        }
        let previousTopic = window.retainedTopic
        let nextTopic = route.retainedTopic

        window.route = route
        if case .thread(let threadID, let seq) = route {
            window.highlightedSeq = seq
            appStore.threadStore.select(threadID: threadID)
        } else {
            window.highlightedSeq = nil
        }
        if case .projectOverview(let projectID) = route {
            appStore.projectStore.selectedProjectID = projectID
        } else if case .projectBoard(let projectID) = route {
            appStore.projectStore.selectedProjectID = projectID
        }

        if previousTopic != nextTopic {
            if let prev = previousTopic {
                await appStore.unsubscribeRetained(topic: prev)
            }
            window.updateRetainedTopic(nextTopic)
            if let next = nextTopic {
                await appStore.subscribeRetained(topic: next, fromSeq: 0)
            }
        }
    }

    /// Opens a route (commonly a P05 thread) in a secondary window (`⌘⇧O`), sharing the SAME single WebSocket.
    @discardableResult
    public func openInNewWindow(route: MacRoute) async -> WindowSessionModel? {
        guard !isWorkspaceBlockedByPrivacyGate else {
            return nil
        }
        let descriptor = SecondaryWindowDescriptor(route: route)
        let window = registerSecondaryWindow(descriptor: descriptor)
        await navigate(window, to: route)
        onRequestOpenSecondaryWindow?(descriptor)
        return window
    }

    /// Registers a secondary window created by SwiftUI's `WindowGroup(for: SecondaryWindowDescriptor.self)`.
    @discardableResult
    public func registerSecondaryWindow(descriptor: SecondaryWindowDescriptor) -> WindowSessionModel {
        if let existing = secondaryWindows.first(where: { $0.id == descriptor.id }) {
            return existing
        }
        let window = WindowSessionModel(id: descriptor.id, isPrimary: false, route: descriptor.route)
        secondaryWindows.append(window)
        activeWindowID = window.id
        return window
    }

    /// Unregisters a closed secondary window and decrements its topic subscription refcount.
    public func closeSecondaryWindow(id: UUID) async {
        guard let idx = secondaryWindows.firstIndex(where: { $0.id == id }) else { return }
        let removed = secondaryWindows.remove(at: idx)
        if let topic = removed.retainedTopic {
            await appStore.unsubscribeRetained(topic: topic)
            removed.updateRetainedTopic(nil)
        }
        if activeWindowID == id {
            activeWindowID = mainWindow.id
        }
    }

    // MARK: - `guildhall://` Deep-Link Handling (P21 Feishu touchpoints, R23, C27)

    /// Parses and routes a `guildhall://` custom URL.
    /// If the user is behind the Privacy Notice Gate, defers routing until acknowledged!
    @discardableResult
    public func handleDeepLink(_ url: URL) async -> GuildDeepLinkRoute? {
        guard let parsed = GuildDeepLink.parse(url) else {
            return nil
        }
        lastHandledDeepLink = parsed

        if case .authCallback = parsed {
            return parsed
        }

        if !appStore.isSignedIn || isWorkspaceBlockedByPrivacyGate {
            pendingDeepLinkWhileGated = parsed
            return parsed
        }

        await dispatchDeepLink(parsed)
        return parsed
    }

    /// Replays any deep link received while behind P01 or the V6 Privacy Notice Gate.
    public func flushPendingDeepLinkIfUnlocked() async {
        guard appStore.isSignedIn, !isWorkspaceBlockedByPrivacyGate, let pending = pendingDeepLinkWhileGated else {
            return
        }
        pendingDeepLinkWhileGated = nil
        await dispatchDeepLink(pending)
    }

    private func dispatchDeepLink(_ deepLink: GuildDeepLinkRoute) async {
        let targetRoute = MacRoute.from(deepLink: deepLink)
        // If a window already shows this thread, focus and scroll it directly to `seq` (Master Plan C28).
        if case .thread(let threadID, let seq) = targetRoute,
           let existingWindow = allWindows.first(where: { $0.route.threadID == threadID })
        {
            activeWindowID = existingWindow.id
            await navigate(existingWindow, to: .thread(threadID: threadID, scrollToSeq: seq))
            return
        }
        await navigate(activeWindow, to: targetRoute)
    }

    // MARK: - ⌘K Command Palette (P16 hook)

    public func toggleCommandPalette(in window: WindowSessionModel? = nil) {
        guard appStore.isSignedIn, !isWorkspaceBlockedByPrivacyGate else { return }
        let target = window ?? activeWindow
        target.isCommandPalettePresented.toggle()
        if target.isCommandPalettePresented {
            commandPaletteQuery = ""
        }
    }

    public func toggleLocale() {
        locale = (locale == .en) ? .zhHans : .en
    }

    /// Produces filtered `CommandPaletteItem` results across routes, projects, threads, messages,
    /// backlog items, and quick actions (with optional category & project filters).
    public func commandPaletteResults(
        query: String,
        category: CommandPaletteItem.Category? = nil,
        projectID: String? = nil,
        locale: GuildLocale? = nil
    ) -> [CommandPaletteItem] {
        let loc = locale ?? self.locale
        let all = buildCommandPaletteCatalog(locale: loc)
        let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let tokens = trimmed.split(whereSeparator: { $0.isWhitespace }).map(String.init)
        return all.filter { item in
            if let category, item.category != category {
                return false
            }
            if let projectID, !projectID.isEmpty, !item.projectID.isEmpty, item.projectID != projectID {
                return false
            }
            guard !tokens.isEmpty else {
                return true
            }
            let haystack = ([item.title, item.subtitle] + item.keywords)
                .joined(separator: " ")
                .lowercased()
            return tokens.allSatisfy { haystack.contains($0) }
        }
    }

    public func executeCommandPaletteItem(_ item: CommandPaletteItem, in window: WindowSessionModel) async {
        window.isCommandPalettePresented = false
        switch item.action {
        case .navigate(let route):
            await navigate(window, to: route)
        case .openInNewWindow(let route):
            _ = await openInNewWindow(route: route)
        case .toggleLocale:
            toggleLocale()
        case .showHubStatus:
            window.isHubStatusPopoverPresented = true
        case .signOut:
            await signOutAll()
        }
    }

    public func signOutAll() async {
        for w in secondaryWindows {
            if let topic = w.retainedTopic {
                await appStore.unsubscribeRetained(topic: topic)
                w.updateRetainedTopic(nil)
            }
        }
        secondaryWindows.removeAll()
        if let topic = mainWindow.retainedTopic {
            await appStore.unsubscribeRetained(topic: topic)
            mainWindow.updateRetainedTopic(nil)
        }
        mainWindow.route = .home
        mainWindow.isCommandPalettePresented = false
        activeWindowID = mainWindow.id
        pendingDeepLinkWhileGated = nil
        resetSetupController()
        await appStore.signOut()
    }

    private func buildCommandPaletteCatalog(locale: GuildLocale) -> [CommandPaletteItem] {
        var items: [CommandPaletteItem] = []
        let callerID = appStore.currentMember?.id ?? ""
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName

        // 1. Projects
        for project in appStore.projectStore.projects {
            items.append(CommandPaletteItem(
                id: "project:\(project.id)",
                category: .project,
                title: project.name,
                subtitle: project.stage.isEmpty ? project.id : "\(project.stage) · \(project.id)",
                icon: .projects,
                keywords: [project.id, project.stage, "project", "项目"],
                projectID: project.id,
                action: .navigate(.projectOverview(projectID: project.id))
            ))
        }

        // 2. Threads across all loaded projects (strict D2 privacy guard: only shared + caller's own private threads)
        var seenThreadIDs = Set<String>()
        var visibleThreadsByID: [String: ThreadRecord] = [:]
        for (_, threads) in appStore.projectStore.threadsByProject.sorted(by: { $0.key < $1.key }) {
            for thread in threads where seenThreadIDs.insert(thread.id).inserted {
                let isPrivate = thread.visibility == privateVis
                if isPrivate && !callerID.isEmpty && !thread.creatorID.isEmpty && thread.creatorID != callerID {
                    continue
                }
                visibleThreadsByID[thread.id] = thread
                let title = thread.title.isEmpty ? thread.id : thread.title
                items.append(CommandPaletteItem(
                    id: "thread:\(thread.id)",
                    category: .thread,
                    title: title,
                    subtitle: thread.branch.isEmpty ? thread.id : "\(thread.branch) · \(thread.id)",
                    icon: isPrivate ? .lock : .thread,
                    keywords: [thread.id, thread.branch, thread.projectID, isPrivate ? "private 私有" : "shared 共享", "thread", "线程"],
                    isPrivate: isPrivate,
                    projectID: thread.projectID,
                    action: .navigate(.thread(threadID: thread.id, scrollToSeq: nil))
                ))
            }
        }
        for thread in appStore.inboxStore.state.myThreads where seenThreadIDs.insert(thread.id).inserted {
            let isPrivate = thread.visibility == privateVis
            if isPrivate && !callerID.isEmpty && !thread.creatorID.isEmpty && thread.creatorID != callerID {
                continue
            }
            visibleThreadsByID[thread.id] = thread
            let title = thread.title.isEmpty ? thread.id : thread.title
            items.append(CommandPaletteItem(
                id: "thread:\(thread.id)",
                category: .thread,
                title: title,
                subtitle: thread.id,
                icon: isPrivate ? .lock : .thread,
                keywords: [thread.id, thread.branch, isPrivate ? "private 私有" : "shared 共享", "thread", "线程"],
                isPrivate: isPrivate,
                projectID: thread.projectID,
                action: .navigate(.thread(threadID: thread.id, scrollToSeq: nil))
            ))
        }

        // 3. Messages from loaded threads (strict D2 privacy guard)
        for (threadID, tState) in appStore.threadStore.statesByThreadID.sorted(by: { $0.key < $1.key }) {
            let meta = tState.thread ?? visibleThreadsByID[threadID]
            let isPrivate = meta?.visibility == privateVis
            if isPrivate, let creator = meta?.creatorID, !callerID.isEmpty, !creator.isEmpty, creator != callerID {
                continue
            }
            let threadTitle = meta?.title.isEmpty == false ? meta!.title : threadID
            let projID = meta?.projectID ?? ""
            for msg in tState.messages.suffix(20) where !msg.text.isEmpty {
                items.append(CommandPaletteItem(
                    id: "message:\(msg.id)",
                    category: .message,
                    title: msg.text,
                    subtitle: "\(threadTitle) · #\(msg.seq)",
                    icon: isPrivate ? .lock : .comment,
                    keywords: [msg.text, threadID, threadTitle, msg.senderID, "message", "消息"],
                    isPrivate: isPrivate,
                    projectID: projID,
                    action: .navigate(.thread(threadID: threadID, scrollToSeq: msg.seq))
                ))
            }
        }

        // 4. Backlog items across loaded projects
        for backlog in appStore.projectStore.allBacklogItems {
            let parsed = BacklogFieldsCodec.parse(backlog)
            let displayTitle = backlog.key.isEmpty ? backlog.title : "\(backlog.key) · \(backlog.title)"
            let colLabel = BoardColumnCatalog.label(for: backlog.card?.column ?? "todo", locale: locale)
            items.append(CommandPaletteItem(
                id: "backlog:\(backlog.id)",
                category: .backlogItem,
                title: displayTitle,
                subtitle: "\(colLabel) · \(backlog.projectID)",
                icon: .board,
                keywords: [backlog.id, backlog.key, backlog.title, parsed.assignee, parsed.priority, "backlog", "board", "需求", "看板"],
                projectID: backlog.projectID,
                action: .navigate(.backlogItem(itemID: backlog.id))
            ))
        }

        // 5. Role-visible routes (with bilingual keywords so searching in EN or ZH always matches)
        for group in MacNavigationCatalog.visibleItems(for: roleSet) {
            for nav in group.items {
                let titleEn = MacL10n.string(nav.route.titleKey, locale: .en)
                let titleZh = MacL10n.string(nav.route.titleKey, locale: .zhHans)
                let displayTitle = (locale == .zhHans) ? titleZh : titleEn
                items.append(CommandPaletteItem(
                    id: "route:\(nav.id)",
                    category: .route,
                    title: displayTitle,
                    subtitle: nav.id.uppercased(),
                    icon: nav.route.icon,
                    keywords: [titleEn, titleZh, nav.id],
                    action: .navigate(nav.route)
                ))
            }
        }

        // 6. Quick actions
        items.append(CommandPaletteItem(
            id: "action:full-search",
            category: .action,
            title: MacL10n.string("mac.shell.palette.openFullSearch", locale: locale),
            subtitle: "P16",
            icon: .search,
            keywords: ["search", "find", "p16", "全局搜索", "搜索"],
            action: .navigate(.search)
        ))
        items.append(CommandPaletteItem(
            id: "action:new-window",
            category: .action,
            title: MacL10n.string("mac.shell.openNewWindow", locale: locale),
            subtitle: "⌘⇧O",
            icon: .thread,
            keywords: ["window", "new window", "窗口", "新窗口"],
            action: .openInNewWindow(activeWindow.route)
        ))
        items.append(CommandPaletteItem(
            id: "action:switch-locale",
            category: .action,
            title: MacL10n.string("mac.shell.palette.switchLocale", locale: locale),
            subtitle: locale == .en ? "en → zh-Hans" : "zh-Hans → en",
            icon: .settings,
            keywords: ["language", "locale", "english", "chinese", "中文", "语言"],
            action: .toggleLocale
        ))
        items.append(CommandPaletteItem(
            id: "action:hub-status",
            category: .action,
            title: MacL10n.string("mac.shell.palette.openHubStatus", locale: locale),
            subtitle: MacL10n.string("hub.status.menuItem", locale: locale),
            icon: .hubStatus,
            keywords: ["hub", "status", "health", "中枢", "状态"],
            action: .showHubStatus
        ))
        if roleSet.canViewSetupWizard {
            items.append(CommandPaletteItem(
                id: "action:open-setup",
                category: .action,
                title: MacL10n.string("mac.shell.palette.openSetup", locale: locale),
                subtitle: "P28",
                icon: .checkCircle,
                keywords: ["setup", "wizard", "first-run", "p28", "首次运行设置", "向导"],
                action: .navigate(.setup)
            ))
        }
        items.append(CommandPaletteItem(
            id: "action:sign-out",
            category: .action,
            title: MacL10n.string("mac.shell.signOut", locale: locale),
            subtitle: "",
            icon: .lock,
            keywords: ["sign out", "logout", "退出"],
            action: .signOut
        ))

        return items
    }
}
