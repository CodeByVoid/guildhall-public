// GuildHallMacCore — P22 Project Board ViewModel (Kanban drag-and-drop / keyboard moves with
// optimistic `expected_version`, Feishu sync state badges including amber "Changed in Feishu, review",
// and unified side-by-side Conflict Resolution for both `SYNC_STATE_CONFLICT` and `aborted/version_conflict`).
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan Part 7.7, Part 7.9, C25.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation

public enum BoardFilterMode: String, CaseIterable, Sendable, Identifiable {
    case all
    case feishuChanged
    case conflicts

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .all: return "mac.board.filter.all"
        case .feishuChanged: return "mac.board.filter.feishuChanged"
        case .conflicts: return "mac.board.filter.conflicts"
        }
    }
}

@Observable
@MainActor
public final class ProjectBoardViewModel {
    public let projectID: String
    public let appStore: AppStore
    private let service: any BacklogServiceClient

    public var items: [BacklogItemRecord] = []
    public var searchQuery: String = ""
    public var filterMode: BoardFilterMode = .all
    public var selectedItemID: String?
    public var newCardTitle: String = ""
    public var newCardColumn: String = "todo"

    public var isLoading: Bool = false
    public var isCreating: Bool = false
    public var movingItemID: String?
    public var resolvingField: String?
    public var reviewingFeishuItem: BacklogItemRecord?
    public var activeConflictSession: ConflictSession?
    public var errorMessage: String?

    public init(
        projectID: String,
        appStore: AppStore,
        service: (any BacklogServiceClient)? = nil
    ) {
        self.projectID = projectID
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCBacklogServiceClient(rpc: rpc)
        } else {
            self.service = FakeBacklogServiceClient()
        }
        let cached = appStore.projectStore.backlogItems(for: projectID)
        if !cached.isEmpty {
            self.items = cached
        }
    }

    public var projectName: String {
        appStore.projectStore.projects.first(where: { $0.id == projectID })?.name ?? projectID
    }

    /// Merges locally fetched items with any live stream updates from `ProjectStore`.
    public var effectiveItems: [BacklogItemRecord] {
        var byID: [String: BacklogItemRecord] = [:]
        for item in appStore.projectStore.backlogItems(for: projectID) {
            byID[item.id] = item
        }
        for item in items {
            if let existing = byID[item.id] {
                if item.version >= existing.version
                    && (item.card?.version ?? 0) >= (existing.card?.version ?? 0)
                {
                    byID[item.id] = item
                }
            } else {
                byID[item.id] = item
            }
        }
        return byID.values.sorted { lhs, rhs in
            let lKey = lhs.card?.sortKey ?? lhs.id
            let rKey = rhs.card?.sortKey ?? rhs.id
            if lKey != rKey { return lKey < rKey }
            return lhs.id < rhs.id
        }
    }

    public var filteredItems: [BacklogItemRecord] {
        let q = searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return effectiveItems.filter { item in
            let badgeKind = BacklogSyncBadgePresentation.resolveKind(for: item)
            switch filterMode {
            case .all: break
            case .feishuChanged:
                guard badgeKind == .changedInFeishu else { return false }
            case .conflicts:
                guard badgeKind == .conflict else { return false }
            }
            guard !q.isEmpty else { return true }
            let parsed = BacklogFieldsCodec.parse(item)
            let haystack = [item.key, item.title, parsed.assignee, parsed.priority, parsed.description]
                .joined(separator: " ")
                .lowercased()
            return haystack.contains(q)
        }
    }

    public var columns: [String] {
        var ordered = BoardColumnCatalog.defaultColumns
        var seen = Set(ordered)
        for item in effectiveItems {
            let col = item.card?.column ?? "todo"
            if !col.isEmpty, seen.insert(col).inserted {
                ordered.append(col)
            }
        }
        return ordered
    }

    public func items(in column: String) -> [BacklogItemRecord] {
        filteredItems
            .filter { ($0.card?.column ?? "todo") == column }
            .sorted { ($0.card?.sortKey ?? $0.id) < ($1.card?.sortKey ?? $1.id) }
    }

    public func syncBadge(for item: BacklogItemRecord, locale: GuildLocale) -> BacklogSyncBadgePresentation {
        BacklogSyncBadgePresentation.from(item: item, locale: locale)
    }

    public var feishuChangedCount: Int {
        effectiveItems.filter { BacklogSyncBadgePresentation.resolveKind(for: $0) == .changedInFeishu }.count
    }

    public var conflictCount: Int {
        effectiveItems.filter { BacklogSyncBadgePresentation.resolveKind(for: $0) == .conflict }.count
    }

    // MARK: - Loading & Creating

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let loaded = try await service.listItems(projectID: projectID, query: "", column: "")
            items = loaded
            appStore.projectStore.replaceBacklog(loaded, for: projectID)
            if selectedItemID == nil {
                selectedItemID = loaded.first?.id
            }
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func createCard() async {
        let trimmed = newCardTitle.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, !isCreating else { return }
        isCreating = true
        errorMessage = nil
        defer { isCreating = false }
        do {
            let created = try await service.createItem(
                projectID: projectID,
                title: trimmed,
                fieldsJSON: "{}",
                column: newCardColumn
            )
            upsertLocalItem(created)
            newCardTitle = ""
            selectedItemID = created.id
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    // MARK: - Drag-and-Drop & Keyboard Card Move with Optimistic `expected_version`

    public func moveCard(itemID: String, toColumn targetColumn: String, beforeID: String = "") async {
        guard let item = effectiveItems.first(where: { $0.id == itemID }) else { return }
        let currentCol = item.card?.column ?? "todo"
        if currentCol == targetColumn && beforeID.isEmpty {
            return
        }

        movingItemID = itemID
        errorMessage = nil
        defer { movingItemID = nil }

        let expectedVersion = item.card?.version ?? max(1, item.version)
        do {
            let updatedCard = try await service.moveCard(
                id: item.id,
                column: targetColumn,
                beforeID: beforeID,
                expectedVersion: expectedVersion
            )
            var next = item
            next.card = updatedCard
            if next.syncState != Guildhall_V1_SyncState.conflict.protoEnumName {
                next.syncState = Guildhall_V1_SyncState.pending.protoEnumName
            }
            upsertLocalItem(next)
        } catch let guildErr as GuildError where guildErr.isVersionConflict {
            let session = ConflictSession.fromVersionConflict(
                localItem: item,
                attemptedColumn: targetColumn,
                error: guildErr
            )
            activeConflictSession = session
            errorMessage = guildErr.message
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    /// Moves the currently selected card one column left (keyboard workflow).
    public func moveSelectedCardLeft() async {
        guard let id = selectedItemID,
              let item = effectiveItems.first(where: { $0.id == id })
        else { return }
        let cols = columns
        let currentCol = item.card?.column ?? "todo"
        guard let idx = cols.firstIndex(of: currentCol), idx > 0 else { return }
        await moveCard(itemID: id, toColumn: cols[idx - 1])
    }

    /// Moves the currently selected card one column right (keyboard workflow).
    public func moveSelectedCardRight() async {
        guard let id = selectedItemID,
              let item = effectiveItems.first(where: { $0.id == id })
        else { return }
        let cols = columns
        let currentCol = item.card?.column ?? "todo"
        guard let idx = cols.firstIndex(of: currentCol), idx + 1 < cols.count else { return }
        await moveCard(itemID: id, toColumn: cols[idx + 1])
    }

    // MARK: - Feishu Change Review & Side-by-Side Conflict Resolution

    public func openFeishuReview(for item: BacklogItemRecord) {
        reviewingFeishuItem = item
    }

    public func markFeishuChangeReviewed(itemID: String) async {
        guard let item = effectiveItems.first(where: { $0.id == itemID }) else { return }
        errorMessage = nil
        do {
            let updated = try await service.markFeishuChangeReviewed(item: item)
            upsertLocalItem(updated)
            if reviewingFeishuItem?.id == itemID {
                reviewingFeishuItem = nil
            }
        } catch let guildErr as GuildError where guildErr.isVersionConflict {
            activeConflictSession = ConflictSession.fromVersionConflict(
                localItem: item,
                error: guildErr
            )
            reviewingFeishuItem = nil
            errorMessage = guildErr.message
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func openConflictModal(for item: BacklogItemRecord) {
        activeConflictSession = ConflictSession.fromFeishuConflicts(item: item)
    }

    public func resolveConflictField(field: String, choice: ConflictResolutionMode) async {
        guard var session = activeConflictSession,
              let idx = session.fields.firstIndex(where: { $0.field == field })
        else { return }

        resolvingField = field
        errorMessage = nil
        defer { resolvingField = nil }

        let entry = session.fields[idx]
        do {
            let updated = try await service.resolveSyncConflict(
                id: session.itemID,
                field: field,
                choice: choice,
                localValue: entry.localValue,
                expectedVersion: session.serverVersion,
                isFeishuConflict: !session.isVersionConflict
            )
            upsertLocalItem(updated)
            let chosenDisplay: String
            switch choice {
            case .keepLocal: chosenDisplay = entry.localValue
            case .keepRemote: chosenDisplay = entry.remoteValue
            case .custom(let customVal): chosenDisplay = customVal
            }
            session.fields[idx].isResolved = true
            session.fields[idx].resolvedValue = chosenDisplay
            if session.unresolvedFields.isEmpty {
                activeConflictSession = nil
            } else {
                activeConflictSession = session
            }
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func dismissConflictModal() {
        activeConflictSession = nil
    }

    private func upsertLocalItem(_ item: BacklogItemRecord) {
        if let idx = items.firstIndex(where: { $0.id == item.id }) {
            items[idx] = item
        } else {
            items.append(item)
        }
        appStore.projectStore.upsertBacklogItem(item)
    }
}
