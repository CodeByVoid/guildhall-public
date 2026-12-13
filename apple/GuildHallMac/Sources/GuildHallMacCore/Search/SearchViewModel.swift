// GuildHallMacCore — P16 Search ViewModel powering full-page search across threads, messages,
// projects, backlog items, and commands/routes with project/kind/visibility filters,
// strict D2 private-thread isolation + Private badge, and keyboard ↑/↓/↵ navigation.
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan D2.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

public enum SearchKindFilter: String, CaseIterable, Sendable, Identifiable {
    case all
    case threads
    case messages
    case projects
    case backlogItems
    case commands

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .all: return "mac.search.kind.all"
        case .threads: return "mac.search.kind.threads"
        case .messages: return "mac.search.kind.messages"
        case .projects: return "mac.search.kind.projects"
        case .backlogItems: return "mac.search.kind.backlog"
        case .commands: return "mac.search.kind.commands"
        }
    }

    public var wireScopes: [String] {
        switch self {
        case .all: return []
        case .threads: return ["thread"]
        case .messages: return ["message"]
        case .projects: return ["project"]
        case .backlogItems: return ["backlog_item"]
        case .commands: return ["command"]
        }
    }
}

public enum SearchVisibilityFilter: String, CaseIterable, Sendable, Identifiable {
    case all
    case sharedOnly
    case myPrivateOnly

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .all: return "mac.search.visibility.all"
        case .sharedOnly: return "mac.search.visibility.shared"
        case .myPrivateOnly: return "mac.search.visibility.myPrivate"
        }
    }
}

public struct SearchResultItem: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let kind: SearchKindFilter
    public let title: String
    public let subtitle: String
    public let snippet: String
    public let projectID: String
    public let icon: GuildIcon
    public let isPrivate: Bool
    public let timestampMs: Int64
    public let route: MacRoute
    public let keywords: [String]

    public init(
        id: String,
        kind: SearchKindFilter,
        title: String,
        subtitle: String = "",
        snippet: String = "",
        projectID: String = "",
        icon: GuildIcon,
        isPrivate: Bool = false,
        timestampMs: Int64 = 0,
        route: MacRoute,
        keywords: [String] = []
    ) {
        self.id = id
        self.kind = kind
        self.title = title
        self.subtitle = subtitle
        self.snippet = snippet
        self.projectID = projectID
        self.icon = icon
        self.isPrivate = isPrivate
        self.timestampMs = timestampMs
        self.route = route
        self.keywords = keywords
    }
}

@Observable
@MainActor
public final class SearchViewModel {
    public let appStore: AppStore
    private let service: any SearchServiceClient

    public var query: String = "" {
        didSet { selectedIndex = 0 }
    }
    public var kindFilter: SearchKindFilter = .all {
        didSet { selectedIndex = 0 }
    }
    public var visibilityFilter: SearchVisibilityFilter = .all {
        didSet { selectedIndex = 0 }
    }
    public var selectedProjectID: String = "" {
        didSet { selectedIndex = 0 }
    }
    public var selectedIndex: Int = 0

    public private(set) var remoteHits: [SearchHitRecord] = []
    public private(set) var remoteCommands: [PaletteCommandRecord] = []
    public var isSearching: Bool = false
    public var errorMessage: String?

    public init(
        appStore: AppStore,
        service: (any SearchServiceClient)? = nil
    ) {
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCSearchServiceClient(rpc: rpc)
        } else {
            self.service = FakeSearchServiceClient()
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var availableProjects: [ProjectRecord] {
        appStore.projectStore.projects
    }

    public func projectName(for projectID: String) -> String {
        guard !projectID.isEmpty else { return "" }
        return appStore.projectStore.projects.first(where: { $0.id == projectID })?.name ?? projectID
    }

    // MARK: - Remote Search & Command Sync

    public func executeSearch() async {
        isSearching = true
        errorMessage = nil
        defer { isSearching = false }
        do {
            async let hitsTask = service.search(
                query: query,
                scopes: kindFilter.wireScopes,
                projectID: selectedProjectID,
                limit: 40
            )
            async let cmdsTask = service.listCommands()
            let (hits, cmds) = try await (hitsTask, cmdsTask)
            remoteHits = hits
            remoteCommands = cmds
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func clearFilters() {
        query = ""
        kindFilter = .all
        visibilityFilter = .all
        selectedProjectID = ""
        selectedIndex = 0
    }

    // MARK: - Unified Local + Remote Results with Strict D2 Privacy Guard

    public func results(locale: GuildLocale) -> [SearchResultItem] {
        let callerID = appStore.currentMember?.id ?? ""
        let privateVis = Guildhall_V1_ThreadVisibility.private.protoEnumName
        var byID: [String: SearchResultItem] = [:]

        // 1. Projects
        for project in appStore.projectStore.projects {
            let item = SearchResultItem(
                id: "project:\(project.id)",
                kind: .projects,
                title: project.name,
                subtitle: project.stage.isEmpty ? project.id : "\(project.stage) · \(project.id)",
                snippet: project.repositoryIDs.joined(separator: ", "),
                projectID: project.id,
                icon: .projects,
                isPrivate: false,
                timestampMs: project.createdAt,
                route: .projectOverview(projectID: project.id),
                keywords: [project.id, project.stage, project.departmentID, "project", "项目"]
            )
            byID[item.id] = item
        }

        // 2. Threads (strict D2 privacy guard: only shared + caller's own private threads!)
        var visibleThreadsByID: [String: ThreadRecord] = [:]
        for (_, threads) in appStore.projectStore.threadsByProject {
            for t in threads { visibleThreadsByID[t.id] = t }
        }
        for (_, pState) in appStore.projectStore.projectStates where pState.base.hasSnapshot {
            for t in pState.threads { visibleThreadsByID[t.id] = t }
        }
        for t in appStore.inboxStore.state.myThreads {
            visibleThreadsByID[t.id] = t
        }
        for thread in visibleThreadsByID.values {
            let isPrivate = thread.visibility == privateVis
            if isPrivate && !callerID.isEmpty && !thread.creatorID.isEmpty && thread.creatorID != callerID {
                continue
            }
            let title = thread.title.isEmpty ? thread.id : thread.title
            let item = SearchResultItem(
                id: "thread:\(thread.id)",
                kind: .threads,
                title: title,
                subtitle: thread.branch.isEmpty ? projectName(for: thread.projectID) : "\(thread.branch) · \(projectName(for: thread.projectID))",
                snippet: thread.status,
                projectID: thread.projectID,
                icon: isPrivate ? .lock : .thread,
                isPrivate: isPrivate,
                timestampMs: thread.updatedAt,
                route: .thread(threadID: thread.id, scrollToSeq: nil),
                keywords: [thread.id, thread.branch, thread.projectID, isPrivate ? "private 私有" : "shared 共享", "thread", "线程"]
            )
            byID[item.id] = item
        }

        // 3. Messages from loaded threads (strict D2 guard: never messages from another member's private thread)
        for (threadID, tState) in appStore.threadStore.statesByThreadID {
            let meta = tState.thread ?? visibleThreadsByID[threadID]
            let isPrivate = meta?.visibility == privateVis
            if isPrivate, let creator = meta?.creatorID, !callerID.isEmpty, !creator.isEmpty, creator != callerID {
                continue
            }
            let projectID = meta?.projectID ?? ""
            let threadTitle = meta?.title.isEmpty == false ? meta!.title : threadID
            for msg in tState.messages where !msg.text.isEmpty {
                let item = SearchResultItem(
                    id: "message:\(msg.id)",
                    kind: .messages,
                    title: threadTitle,
                    subtitle: "#\(msg.seq) · \(msg.senderID)",
                    snippet: msg.text,
                    projectID: projectID,
                    icon: isPrivate ? .lock : .comment,
                    isPrivate: isPrivate,
                    timestampMs: msg.createdAt,
                    route: .thread(threadID: threadID, scrollToSeq: msg.seq),
                    keywords: [msg.text, threadID, threadTitle, msg.senderID, "message", "消息"]
                )
                byID[item.id] = item
            }
        }

        // 4. Backlog items across loaded projects
        for backlog in appStore.projectStore.allBacklogItems {
            let parsed = BacklogFieldsCodec.parse(backlog)
            let title = backlog.key.isEmpty ? backlog.title : "\(backlog.key) · \(backlog.title)"
            let colLabel = BoardColumnCatalog.label(for: backlog.card?.column ?? "todo", locale: locale)
            let item = SearchResultItem(
                id: "backlog:\(backlog.id)",
                kind: .backlogItems,
                title: title,
                subtitle: "\(colLabel) · \(projectName(for: backlog.projectID))",
                snippet: parsed.description.isEmpty ? parsed.assignee : parsed.description,
                projectID: backlog.projectID,
                icon: .board,
                isPrivate: false,
                timestampMs: backlog.updatedAt,
                route: .backlogItem(itemID: backlog.id),
                keywords: [backlog.id, backlog.key, backlog.title, parsed.assignee, parsed.priority, "backlog", "board", "需求", "看板"]
            )
            byID[item.id] = item
        }

        // 5. Role-visible routes & commands (bilingual EN + zh-Hans keywords)
        for group in MacNavigationCatalog.visibleItems(for: roleSet) {
            for nav in group.items {
                let titleEn = MacL10n.string(nav.route.titleKey, locale: .en)
                let titleZh = MacL10n.string(nav.route.titleKey, locale: .zhHans)
                let displayTitle = locale == .zhHans ? titleZh : titleEn
                let item = SearchResultItem(
                    id: "command:route:\(nav.id)",
                    kind: .commands,
                    title: displayTitle,
                    subtitle: nav.id.uppercased(),
                    snippet: "",
                    projectID: "",
                    icon: nav.route.icon,
                    isPrivate: false,
                    timestampMs: 0,
                    route: nav.route,
                    keywords: [titleEn, titleZh, nav.id, "command", "page", "命令", "页面"]
                )
                byID[item.id] = item
            }
        }

        // 6. Remote SearchService commands
        for cmd in remoteCommands {
            let title = MacL10n.string(cmd.titleKey, locale: locale)
            let targetRoute = GuildDeepLink.parse(cmd.link).map(MacRoute.from(deepLink:)) ?? .home
            let item = SearchResultItem(
                id: "command:rpc:\(cmd.id)",
                kind: .commands,
                title: title,
                subtitle: cmd.shortcut,
                snippet: cmd.link,
                projectID: "",
                icon: targetRoute.icon,
                isPrivate: false,
                timestampMs: 0,
                route: targetRoute,
                keywords: [title, cmd.id, cmd.titleKey, cmd.shortcut]
            )
            byID[item.id] = item
        }

        // 7. Remote SearchService hits (strict D2 guard on private hits)
        for hit in remoteHits {
            if hit.isPrivate && !callerID.isEmpty && !hit.creatorID.isEmpty && hit.creatorID != callerID {
                continue
            }
            let mapped = mapRemoteHit(hit)
            if byID[mapped.id] == nil {
                byID[mapped.id] = mapped
            }
        }

        // Apply filters (kind, project, visibility, query tokens)
        let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        let tokens = trimmed.split(whereSeparator: { $0.isWhitespace }).map(String.init)

        return byID.values
            .filter { item in
                if kindFilter != .all && item.kind != kindFilter {
                    return false
                }
                if !selectedProjectID.isEmpty && item.kind != .commands && item.projectID != selectedProjectID {
                    return false
                }
                switch visibilityFilter {
                case .all:
                    break
                case .sharedOnly:
                    if item.isPrivate { return false }
                case .myPrivateOnly:
                    if !item.isPrivate { return false }
                }
                guard !tokens.isEmpty else { return true }
                let hay = ([item.title, item.subtitle, item.snippet] + item.keywords)
                    .joined(separator: " ")
                    .lowercased()
                return tokens.allSatisfy { hay.contains($0) }
            }
            .sorted { lhs, rhs in
                if lhs.timestampMs != rhs.timestampMs {
                    return lhs.timestampMs > rhs.timestampMs
                }
                return lhs.title.localizedCaseInsensitiveCompare(rhs.title) == .orderedAscending
            }
    }

    // MARK: - Keyboard Navigation (↑ / ↓ / ↵)

    public func moveSelectionUp(locale: GuildLocale) {
        let list = results(locale: locale)
        guard !list.isEmpty else { selectedIndex = 0; return }
        if selectedIndex > 0 {
            selectedIndex -= 1
        } else {
            selectedIndex = list.count - 1
        }
    }

    public func moveSelectionDown(locale: GuildLocale) {
        let list = results(locale: locale)
        guard !list.isEmpty else { selectedIndex = 0; return }
        selectedIndex = (selectedIndex + 1) % list.count
    }

    public func selectedItem(locale: GuildLocale) -> SearchResultItem? {
        let list = results(locale: locale)
        guard list.indices.contains(selectedIndex) else { return list.first }
        return list[selectedIndex]
    }

    private func mapRemoteHit(_ hit: SearchHitRecord) -> SearchResultItem {
        let kind: SearchKindFilter
        let icon: GuildIcon
        let route: MacRoute
        switch hit.kind {
        case "thread":
            kind = .threads
            icon = hit.isPrivate ? .lock : .thread
            route = .thread(threadID: hit.id, scrollToSeq: nil)
        case "message":
            kind = .messages
            icon = hit.isPrivate ? .lock : .comment
            route = .thread(threadID: hit.threadID.isEmpty ? hit.id : hit.threadID, scrollToSeq: hit.messageSeq)
        case "project":
            kind = .projects
            icon = .projects
            route = .projectOverview(projectID: hit.id)
        case "backlog_item":
            kind = .backlogItems
            icon = .board
            route = .backlogItem(itemID: hit.id)
        default:
            kind = .commands
            icon = .search
            route = GuildDeepLink.parse(hit.deepLink).map(MacRoute.from(deepLink:)) ?? .home
        }
        return SearchResultItem(
            id: "\(hit.kind):\(hit.id)",
            kind: kind,
            title: hit.title.isEmpty ? hit.id : hit.title,
            subtitle: projectName(for: hit.projectID),
            snippet: hit.snippet,
            projectID: hit.projectID,
            icon: icon,
            isPrivate: hit.isPrivate,
            timestampMs: hit.at,
            route: route,
            keywords: [hit.id, hit.kind, hit.projectID, hit.threadID]
        )
    }
}
