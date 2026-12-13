// GuildHallMacCore — P29 Backlog Item Detail ViewModel:
// Full item editor (title, column/status, assignee, priority, description, structured Base fields)
// with `expected_version` optimistic locking, side-by-side conflict resolution on `version_conflict`
// or `SYNC_STATE_CONFLICT`, Feishu sync banner, linked threads/PRs, and edit/sync history timeline.
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan Part 7.7, Part 7.9, C25.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation

@Observable
@MainActor
public final class BacklogItemViewModel {
    public let itemID: String
    public let appStore: AppStore
    private let service: any BacklogServiceClient

    public private(set) var item: BacklogItemRecord?
    public var titleDraft: String = ""
    public var columnDraft: String = "todo"
    public var priorityDraft: String = "P2"
    public var assigneeDraft: String = ""
    public var descriptionDraft: String = ""
    public var customFields: [StructuredBaseField] = []
    public var newFieldKey: String = ""
    public var newFieldValue: String = ""

    public private(set) var linkedReferences: [BacklogLinkedReference] = []
    public private(set) var historyEntries: [BacklogHistoryEntry] = []
    public private(set) var feishuChangedFields: [String] = []
    public private(set) var lastSyncError: String = ""

    public var isLoading: Bool = false
    public var isSaving: Bool = false
    public var resolvingField: String?
    public var savedVersionBanner: Int64?
    public var activeConflictSession: ConflictSession?
    public var errorMessage: String?

    public init(
        itemID: String,
        appStore: AppStore,
        service: (any BacklogServiceClient)? = nil
    ) {
        self.itemID = itemID
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCBacklogServiceClient(rpc: rpc)
        } else {
            self.service = FakeBacklogServiceClient()
        }

        if let cached = appStore.projectStore.allBacklogItems.first(where: { $0.id == itemID }) {
            hydrate(from: cached)
        }
    }

    public func syncBadge(locale: GuildLocale) -> BacklogSyncBadgePresentation? {
        guard let item else { return nil }
        return BacklogSyncBadgePresentation.from(item: item, locale: locale)
    }

    public var hasFeishuRemoteChange: Bool {
        guard let item else { return false }
        return BacklogSyncBadgePresentation.resolveKind(for: item) == .changedInFeishu
    }

    public var hasSyncConflict: Bool {
        guard let item else { return false }
        return BacklogSyncBadgePresentation.resolveKind(for: item) == .conflict
    }

    public var feishuRecordURL: URL? {
        guard let item, !item.feishuRecordID.isEmpty else { return nil }
        let appToken = appStore.projectStore.projects
            .first(where: { $0.id == item.projectID })?.feishuBaseApp ?? ""
        if !appToken.isEmpty {
            return URL(string: "https://applink.feishu.cn/client/bitable/open?app_token=\(appToken)&record_id=\(item.feishuRecordID)")
        }
        return URL(string: "https://applink.feishu.cn/client/bitable/open?record_id=\(item.feishuRecordID)")
    }

    // MARK: - Load & Hydrate

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let loaded = try await service.getItem(id: itemID)
            hydrate(from: loaded)
            appStore.projectStore.upsertBacklogItem(loaded)
        } catch {
            if item == nil {
                errorMessage = error.localizedDescription
            }
        }
    }

    public func hydrate(from loaded: BacklogItemRecord) {
        self.item = loaded
        let parsed = BacklogFieldsCodec.parse(loaded)
        self.titleDraft = parsed.title
        self.columnDraft = loaded.card?.column ?? "todo"
        self.priorityDraft = parsed.priority
        self.assigneeDraft = parsed.assignee
        self.descriptionDraft = parsed.description
        self.customFields = parsed.customFields
        self.feishuChangedFields = parsed.feishuChangedFields
        self.lastSyncError = parsed.lastSyncError
        self.historyEntries = parsed.history

        var links = parsed.linkedReferences
        // Also discover threads in this project whose title references the item key.
        let key = loaded.key
        if !key.isEmpty {
            let projectThreads = appStore.projectStore.threadsByProject[loaded.projectID] ?? []
            for thr in projectThreads where thr.title.localizedCaseInsensitiveContains(key) {
                if !links.contains(where: { $0.kind == .thread && $0.targetID == thr.id }) {
                    links.append(BacklogLinkedReference(
                        id: "thr:\(thr.id)",
                        kind: .thread,
                        title: thr.title,
                        targetID: thr.id
                    ))
                }
            }
        }
        self.linkedReferences = links
    }

    // MARK: - Structured Base Fields

    public func addCustomField() {
        let key = newFieldKey.trimmingCharacters(in: .whitespacesAndNewlines)
        let value = newFieldValue.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !key.isEmpty else { return }
        if let idx = customFields.firstIndex(where: { $0.key == key }) {
            customFields[idx].value = value
        } else {
            customFields.append(StructuredBaseField(key: key, value: value))
        }
        newFieldKey = ""
        newFieldValue = ""
    }

    public func removeCustomField(key: String) {
        customFields.removeAll { $0.key == key }
    }

    // MARK: - Save with Optimistic `expected_version`

    public func saveChanges() async {
        guard let current = item, !isSaving else { return }
        isSaving = true
        savedVersionBanner = nil
        errorMessage = nil
        defer { isSaving = false }

        let trimmedTitle = titleDraft.trimmingCharacters(in: .whitespacesAndNewlines)
        var patchMap: [String: Any] = [
            "title": trimmedTitle.isEmpty ? current.title : trimmedTitle,
            "priority": priorityDraft.trimmingCharacters(in: .whitespacesAndNewlines),
            "assignee": assigneeDraft.trimmingCharacters(in: .whitespacesAndNewlines),
            "description": descriptionDraft.trimmingCharacters(in: .whitespacesAndNewlines),
        ]
        var attemptedStringPatch: [String: String] = [
            "title": trimmedTitle.isEmpty ? current.title : trimmedTitle,
            "priority": priorityDraft.trimmingCharacters(in: .whitespacesAndNewlines),
            "assignee": assigneeDraft.trimmingCharacters(in: .whitespacesAndNewlines),
            "description": descriptionDraft.trimmingCharacters(in: .whitespacesAndNewlines),
        ]
        for field in customFields {
            patchMap[field.key] = field.value
            attemptedStringPatch[field.key] = field.value
        }

        let patchJSON = BacklogFieldsCodec.encodeObject(patchMap)
        let attemptedColumn = columnDraft

        do {
            var updated = try await service.updateItem(
                id: current.id,
                expectedVersion: current.version,
                patchJSON: patchJSON
            )

            let previousCol = updated.card?.column ?? current.card?.column ?? "todo"
            if attemptedColumn != previousCol {
                let cardExpectedVersion = updated.card?.version ?? current.card?.version ?? max(1, updated.version)
                let movedCard = try await service.moveCard(
                    id: updated.id,
                    column: attemptedColumn,
                    beforeID: "",
                    expectedVersion: cardExpectedVersion
                )
                updated.card = movedCard
            }

            hydrate(from: updated)
            appStore.projectStore.upsertBacklogItem(updated)
            savedVersionBanner = updated.version
        } catch let guildErr as GuildError where guildErr.isVersionConflict {
            let session = ConflictSession.fromVersionConflict(
                localItem: current,
                attemptedColumn: attemptedColumn != (current.card?.column ?? "todo") ? attemptedColumn : nil,
                attemptedTitle: trimmedTitle.isEmpty ? current.title : trimmedTitle,
                attemptedPatch: attemptedStringPatch,
                error: guildErr
            )
            activeConflictSession = session
            errorMessage = guildErr.message
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    // MARK: - Feishu Review & Side-by-Side Conflict Resolution

    public func markFeishuChangeReviewed() async {
        guard let current = item else { return }
        errorMessage = nil
        do {
            let updated = try await service.markFeishuChangeReviewed(item: current)
            hydrate(from: updated)
            appStore.projectStore.upsertBacklogItem(updated)
        } catch let guildErr as GuildError where guildErr.isVersionConflict {
            activeConflictSession = ConflictSession.fromVersionConflict(localItem: current, error: guildErr)
            errorMessage = guildErr.message
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func openFeishuConflictModal() {
        guard let current = item else { return }
        activeConflictSession = ConflictSession.fromFeishuConflicts(item: current)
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
            hydrate(from: updated)
            appStore.projectStore.upsertBacklogItem(updated)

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
}
