// GuildHallMacCore — Injectable Backlog & Board RPC service protocol, live Connect RPC adapter,
// Feishu Base JSON field codec, conflict session models, and deterministic FakeBacklogServiceClient
// for WP-144 (P22 Project board, P29 Backlog item).
// Spec: Dev Plan §2.3, §7.4, §14.1, §22 WP-144; Master Plan Part 7.7, Part 7.9, C25.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import SwiftProtobuf

// MARK: - Canonical Board Columns & Sync Badges

public enum BoardColumnCatalog {
    public static let defaultColumns: [String] = ["todo", "in_progress", "review", "done"]

    public static func label(for column: String, locale: GuildLocale) -> String {
        switch column {
        case "todo": return MacL10n.string("board.column.todo", locale: locale)
        case "in_progress": return MacL10n.string("board.column.inProgress", locale: locale)
        case "review": return MacL10n.string("board.column.review", locale: locale)
        case "done": return MacL10n.string("board.column.done", locale: locale)
        default: return column.replacingOccurrences(of: "_", with: " ").capitalized
        }
    }
}

/// Visual Feishu sync status badge for a P22 board card or P29 backlog item.
public enum BacklogSyncBadgeKind: String, Sendable, Equatable, Hashable {
    case synced
    case pending
    case changedInFeishu
    case conflict
    case localOnly
}

public struct BacklogSyncBadgePresentation: Sendable, Equatable, Hashable {
    public let kind: BacklogSyncBadgeKind
    public let label: String
    public let tone: GuildBadgeTone
    public let icon: GuildIcon

    public init(kind: BacklogSyncBadgeKind, label: String, tone: GuildBadgeTone, icon: GuildIcon) {
        self.kind = kind
        self.label = label
        self.tone = tone
        self.icon = icon
    }

    public static func from(item: BacklogItemRecord, locale: GuildLocale) -> BacklogSyncBadgePresentation {
        let kind = resolveKind(for: item)
        switch kind {
        case .conflict:
            return BacklogSyncBadgePresentation(
                kind: .conflict,
                label: MacL10n.string("mac.board.sync.conflict", locale: locale),
                tone: .critical,
                icon: .alertCritical
            )
        case .changedInFeishu:
            return BacklogSyncBadgePresentation(
                kind: .changedInFeishu,
                label: MacL10n.string("mac.board.sync.changedInFeishu", locale: locale),
                tone: .warning,
                icon: .alertWarning
            )
        case .pending:
            return BacklogSyncBadgePresentation(
                kind: .pending,
                label: MacL10n.string("mac.board.sync.pending", locale: locale),
                tone: .info,
                icon: .clockEta
            )
        case .localOnly:
            return BacklogSyncBadgePresentation(
                kind: .localOnly,
                label: MacL10n.string("mac.board.sync.localOnly", locale: locale),
                tone: .neutral,
                icon: .board
            )
        case .synced:
            return BacklogSyncBadgePresentation(
                kind: .synced,
                label: MacL10n.string("mac.board.sync.synced", locale: locale),
                tone: .success,
                icon: .checkCircle
            )
        }
    }

    public static func resolveKind(for item: BacklogItemRecord) -> BacklogSyncBadgeKind {
        let conflictState = Guildhall_V1_SyncState.conflict.protoEnumName
        let pendingState = Guildhall_V1_SyncState.pending.protoEnumName
        let localOnlyState = Guildhall_V1_SyncState.localOnly.protoEnumName

        if item.syncState == conflictState || !item.conflicts.isEmpty {
            return .conflict
        }
        if BacklogFieldsCodec.hasFeishuRemoteChange(item) {
            return .changedInFeishu
        }
        if item.syncState == pendingState {
            return .pending
        }
        if item.syncState == localOnlyState {
            return .localOnly
        }
        return .synced
    }
}

// MARK: - Structured Fields, Linked Refs, & History

public struct StructuredBaseField: Identifiable, Sendable, Equatable, Hashable {
    public var id: String { key }
    public var key: String
    public var value: String

    public init(key: String, value: String) {
        self.key = key
        self.value = value
    }
}

public struct BacklogLinkedReference: Identifiable, Sendable, Equatable, Hashable {
    public enum Kind: String, Sendable, Equatable, Hashable {
        case thread
        case pullRequest
    }

    public let id: String
    public let kind: Kind
    public let title: String
    public let targetID: String
    public let externalURL: URL?

    public init(id: String, kind: Kind, title: String, targetID: String, externalURL: URL? = nil) {
        self.id = id
        self.kind = kind
        self.title = title
        self.targetID = targetID
        self.externalURL = externalURL
    }
}

public struct BacklogHistoryEntry: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let actor: String
    public let summary: String
    public let source: String
    public let timestampMs: Int64

    public init(id: String, actor: String, summary: String, source: String, timestampMs: Int64) {
        self.id = id
        self.actor = actor
        self.summary = summary
        self.source = source
        self.timestampMs = timestampMs
    }
}

public struct ParsedBacklogFields: Sendable, Equatable {
    public var title: String
    public var priority: String
    public var assignee: String
    public var description: String
    public var changedInFeishu: Bool
    public var feishuChangedFields: [String]
    public var lastSyncError: String
    public var linkedReferences: [BacklogLinkedReference]
    public var history: [BacklogHistoryEntry]
    public var customFields: [StructuredBaseField]

    public init(
        title: String = "",
        priority: String = "P2",
        assignee: String = "",
        description: String = "",
        changedInFeishu: Bool = false,
        feishuChangedFields: [String] = [],
        lastSyncError: String = "",
        linkedReferences: [BacklogLinkedReference] = [],
        history: [BacklogHistoryEntry] = [],
        customFields: [StructuredBaseField] = []
    ) {
        self.title = title
        self.priority = priority
        self.assignee = assignee
        self.description = description
        self.changedInFeishu = changedInFeishu
        self.feishuChangedFields = feishuChangedFields
        self.lastSyncError = lastSyncError
        self.linkedReferences = linkedReferences
        self.history = history
        self.customFields = customFields
    }
}

/// Encodes and decodes `BacklogItem.fields_json` cleanly while preserving unknown Feishu Base fields.
public enum BacklogFieldsCodec {
    private static let reservedKeys: Set<String> = [
        "title", "priority", "assignee", "description", "column", "sort_key",
        "changed_in_feishu", "feishu_changed", "feishu_review", "feishu_changed_fields",
        "last_sync_error", "linked_threads", "linked_prs", "gh_pr_url", "history", "sync_history",
    ]

    public static func decodeObject(_ rawJSON: String) -> [String: Any] {
        let trimmed = rawJSON.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty,
              let data = trimmed.data(using: .utf8),
              let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any]
        else {
            return [:]
        }
        return obj
    }

    public static func encodeObject(_ dict: [String: Any]) -> String {
        guard JSONSerialization.isValidJSONObject(dict),
              let data = try? JSONSerialization.data(withJSONObject: dict, options: [.sortedKeys]),
              let str = String(data: data, encoding: .utf8)
        else {
            return "{}"
        }
        return str
    }

    public static func hasFeishuRemoteChange(_ item: BacklogItemRecord) -> Bool {
        let obj = decodeObject(item.fieldsJSON)
        return isTruthy(obj["changed_in_feishu"])
            || isTruthy(obj["feishu_changed"])
            || isTruthy(obj["feishu_review"])
    }

    public static func parse(_ item: BacklogItemRecord) -> ParsedBacklogFields {
        let obj = decodeObject(item.fieldsJSON)
        let title = !item.title.isEmpty ? item.title : (stringValue(obj["title"]) ?? "")
        let priority = stringValue(obj["priority"]) ?? "P2"
        let assignee = stringValue(obj["assignee"]) ?? ""
        let description = stringValue(obj["description"]) ?? ""
        let changedInFeishu = isTruthy(obj["changed_in_feishu"])
            || isTruthy(obj["feishu_changed"])
            || isTruthy(obj["feishu_review"])

        var changedFields: [String] = []
        if let arr = obj["feishu_changed_fields"] as? [String] {
            changedFields = arr
        } else if let str = obj["feishu_changed_fields"] as? String, !str.isEmpty {
            changedFields = str.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }
        }
        let lastSyncError = stringValue(obj["last_sync_error"]) ?? ""

        var links: [BacklogLinkedReference] = []
        if let threads = obj["linked_threads"] as? [[String: Any]] {
            for (idx, entry) in threads.enumerated() {
                let tid = stringValue(entry["id"]) ?? stringValue(entry["thread_id"]) ?? ""
                guard !tid.isEmpty else { continue }
                let label = stringValue(entry["title"]) ?? tid
                links.append(BacklogLinkedReference(id: "thr:\(tid):\(idx)", kind: .thread, title: label, targetID: tid))
            }
        } else if let threadIDs = obj["linked_threads"] as? [String] {
            for tid in threadIDs where !tid.isEmpty {
                links.append(BacklogLinkedReference(id: "thr:\(tid)", kind: .thread, title: tid, targetID: tid))
            }
        }

        if let prs = obj["linked_prs"] as? [[String: Any]] {
            for (idx, entry) in prs.enumerated() {
                let urlStr = stringValue(entry["url"]) ?? ""
                let title = stringValue(entry["title"]) ?? (urlStr.isEmpty ? "PR #\(idx + 1)" : urlStr)
                links.append(BacklogLinkedReference(
                    id: "pr:\(idx):\(title)",
                    kind: .pullRequest,
                    title: title,
                    targetID: urlStr,
                    externalURL: URL(string: urlStr)
                ))
            }
        }
        if let prURL = stringValue(obj["gh_pr_url"]), !prURL.isEmpty,
           !links.contains(where: { $0.targetID == prURL })
        {
            links.append(BacklogLinkedReference(
                id: "pr:gh:\(prURL)",
                kind: .pullRequest,
                title: prURL,
                targetID: prURL,
                externalURL: URL(string: prURL)
            ))
        }

        var history: [BacklogHistoryEntry] = []
        let rawHistory = (obj["history"] as? [[String: Any]]) ?? (obj["sync_history"] as? [[String: Any]]) ?? []
        for (idx, entry) in rawHistory.enumerated() {
            let actor = stringValue(entry["actor"]) ?? stringValue(entry["by"]) ?? "system"
            let summary = stringValue(entry["summary"]) ?? stringValue(entry["action"]) ?? ""
            let source = stringValue(entry["source"]) ?? "guildhall"
            let at = int64Value(entry["at"]) ?? item.updatedAt
            if !summary.isEmpty {
                history.append(BacklogHistoryEntry(
                    id: "hist:\(idx):\(at)",
                    actor: actor,
                    summary: summary,
                    source: source,
                    timestampMs: at
                ))
            }
        }
        if history.isEmpty && item.updatedAt > 0 {
            let actor = item.updatedBy.isEmpty ? "system" : item.updatedBy
            history.append(BacklogHistoryEntry(
                id: "hist:updated:\(item.version)",
                actor: actor,
                summary: "v\(item.version) · \(item.syncState.isEmpty ? "synced" : item.syncState)",
                source: changedInFeishu ? "feishu" : "guildhall",
                timestampMs: item.updatedAt
            ))
        }
        history.sort { $0.timestampMs > $1.timestampMs }

        var custom: [StructuredBaseField] = []
        for key in obj.keys.sorted() {
            guard !reservedKeys.contains(key), !key.hasPrefix("gh_") else { continue }
            if let str = displayString(obj[key]) {
                custom.append(StructuredBaseField(key: key, value: str))
            }
        }

        return ParsedBacklogFields(
            title: title,
            priority: priority,
            assignee: assignee,
            description: description,
            changedInFeishu: changedInFeishu,
            feishuChangedFields: changedFields,
            lastSyncError: lastSyncError,
            linkedReferences: links,
            history: history,
            customFields: custom
        )
    }

    public static func prettyJSONValue(_ rawJSON: String) -> String {
        let trimmed = rawJSON.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return "" }
        if let data = trimmed.data(using: .utf8),
           let parsed = try? JSONSerialization.jsonObject(with: data, options: [.fragmentsAllowed])
        {
            return displayString(parsed) ?? trimmed
        }
        if trimmed.hasPrefix("\""), trimmed.hasSuffix("\""), trimmed.count >= 2 {
            return String(trimmed.dropFirst().dropLast())
        }
        return trimmed
    }

    public static func encodeJSONString(_ value: String) -> String {
        if let data = try? JSONSerialization.data(withJSONObject: value, options: [.fragmentsAllowed]),
           let str = String(data: data, encoding: .utf8)
        {
            return str
        }
        return "\"\(value)\""
    }

    public static func applyMergePatch(baseJSON: String, patchJSON: String) -> String {
        var base = decodeObject(baseJSON)
        let patch = decodeObject(patchJSON)
        for (k, v) in patch {
            if v is NSNull {
                base.removeValue(forKey: k)
            } else {
                base[k] = v
            }
        }
        return encodeObject(base)
    }

    private static func isTruthy(_ value: Any?) -> Bool {
        if let b = value as? Bool { return b }
        if let n = value as? NSNumber { return n.boolValue }
        if let s = value as? String { return s.lowercased() == "true" || s == "1" }
        return false
    }

    private static func stringValue(_ value: Any?) -> String? {
        if let s = value as? String { return s }
        if let n = value as? NSNumber { return n.stringValue }
        return nil
    }

    private static func int64Value(_ value: Any?) -> Int64? {
        if let n = value as? NSNumber { return n.int64Value }
        if let s = value as? String { return Int64(s) }
        return nil
    }

    public static func displayString(_ value: Any?) -> String? {
        guard let value, !(value is NSNull) else { return nil }
        if let s = value as? String { return s }
        if let b = value as? Bool { return b ? "true" : "false" }
        if let n = value as? NSNumber { return n.stringValue }
        if let arr = value as? [Any] {
            return arr.compactMap { displayString($0) }.joined(separator: ", ")
        }
        if JSONSerialization.isValidJSONObject(value),
           let data = try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys]),
           let str = String(data: data, encoding: .utf8)
        {
            return str
        }
        return String(describing: value)
    }
}

// MARK: - Side-by-Side Conflict Resolution Models

public enum ConflictResolutionMode: Sendable, Equatable, Hashable {
    case keepLocal
    case keepRemote
    case custom(String)
}

public struct FieldConflictEntry: Identifiable, Sendable, Equatable, Hashable {
    public var id: String { field }
    public let field: String
    public let localValue: String
    public let remoteValue: String
    public let baseValue: String
    public var isResolved: Bool
    public var resolvedValue: String?

    public init(
        field: String,
        localValue: String,
        remoteValue: String,
        baseValue: String = "",
        isResolved: Bool = false,
        resolvedValue: String? = nil
    ) {
        self.field = field
        self.localValue = localValue
        self.remoteValue = remoteValue
        self.baseValue = baseValue
        self.isResolved = isResolved
        self.resolvedValue = resolvedValue
    }
}

/// Active side-by-side conflict resolution session for BOTH optimistic `aborted/version_conflict`
/// (`CurrentEntity`) and Feishu Base `SYNC_STATE_CONFLICT` cards.
public struct ConflictSession: Identifiable, Sendable, Equatable {
    public enum Source: Sendable, Equatable {
        case versionConflict(localVersion: Int64, serverVersion: Int64)
        case feishuSyncConflict
    }

    public var id: String { "\(itemID):\(sourceKey)" }
    public let itemID: String
    public let itemKey: String
    public let itemTitle: String
    public let source: Source
    public let localSnapshot: BacklogItemRecord
    public let serverSnapshot: BacklogItemRecord
    public var fields: [FieldConflictEntry]

    public var sourceKey: String {
        switch source {
        case .versionConflict(let l, let s): return "ver:\(l):\(s)"
        case .feishuSyncConflict: return "feishu"
        }
    }

    public var isVersionConflict: Bool {
        if case .versionConflict = source { return true }
        return false
    }

    public var serverVersion: Int64 {
        switch source {
        case .versionConflict(_, let s): return s
        case .feishuSyncConflict: return serverSnapshot.version
        }
    }

    public var unresolvedFields: [FieldConflictEntry] {
        fields.filter { !$0.isResolved }
    }

    public init(
        itemID: String,
        itemKey: String,
        itemTitle: String,
        source: Source,
        localSnapshot: BacklogItemRecord,
        serverSnapshot: BacklogItemRecord,
        fields: [FieldConflictEntry]
    ) {
        self.itemID = itemID
        self.itemKey = itemKey
        self.itemTitle = itemTitle
        self.source = source
        self.localSnapshot = localSnapshot
        self.serverSnapshot = serverSnapshot
        self.fields = fields
    }

    /// Builds a side-by-side conflict session from a Feishu `SYNC_STATE_CONFLICT` item.
    public static func fromFeishuConflicts(item: BacklogItemRecord) -> ConflictSession {
        let entries = item.conflicts.map { c in
            FieldConflictEntry(
                field: c.field,
                localValue: BacklogFieldsCodec.prettyJSONValue(c.localJSON),
                remoteValue: BacklogFieldsCodec.prettyJSONValue(c.remoteJSON),
                baseValue: BacklogFieldsCodec.prettyJSONValue(c.baseJSON)
            )
        }
        return ConflictSession(
            itemID: item.id,
            itemKey: item.key.isEmpty ? item.id : item.key,
            itemTitle: item.title,
            source: .feishuSyncConflict,
            localSnapshot: item,
            serverSnapshot: item,
            fields: entries
        )
    }

    /// Builds a side-by-side conflict session from an optimistic-locking `aborted/version_conflict`
    /// carrying `CurrentEntity` (`guildhall.v1.BacklogItem` or `guildhall.v1.BoardCard`).
    public static func fromVersionConflict(
        localItem: BacklogItemRecord,
        attemptedColumn: String? = nil,
        attemptedTitle: String? = nil,
        attemptedPatch: [String: String] = [:],
        error: GuildError
    ) -> ConflictSession {
        var serverItem = localItem
        var localVersion = localItem.version
        var serverVersion = localItem.version + 1
        var entries: [FieldConflictEntry] = []

        if error.currentEntityType.contains("BoardCard"),
           let serverCardProto = error.decodedCurrentEntity(Guildhall_V1_BoardCard.self)
        {
            let serverCard = BoardCardState.from(serverCardProto)
            let localCol = attemptedColumn ?? localItem.card?.column ?? "todo"
            let baseCol = localItem.card?.column ?? "todo"
            localVersion = localItem.card?.version ?? localItem.version
            serverVersion = serverCard.version
            serverItem.card = serverCard
            entries.append(FieldConflictEntry(
                field: "column",
                localValue: localCol,
                remoteValue: serverCard.column,
                baseValue: baseCol
            ))
        } else if let serverProto = error.decodedCurrentEntity(Guildhall_V1_BacklogItem.self) {
            serverItem = BacklogItemRecord.from(serverProto)
            serverVersion = serverItem.version

            let baseFields = BacklogFieldsCodec.decodeObject(localItem.fieldsJSON)
            let serverFields = BacklogFieldsCodec.decodeObject(serverItem.fieldsJSON)

            if let attemptedTitle, attemptedTitle != serverItem.title {
                entries.append(FieldConflictEntry(
                    field: "title",
                    localValue: attemptedTitle,
                    remoteValue: serverItem.title,
                    baseValue: localItem.title
                ))
            } else if localItem.title != serverItem.title {
                entries.append(FieldConflictEntry(
                    field: "title",
                    localValue: localItem.title,
                    remoteValue: serverItem.title,
                    baseValue: localItem.title
                ))
            }

            if let attemptedColumn {
                let serverCol = serverItem.card?.column ?? "todo"
                if attemptedColumn != serverCol {
                    entries.append(FieldConflictEntry(
                        field: "column",
                        localValue: attemptedColumn,
                        remoteValue: serverCol,
                        baseValue: localItem.card?.column ?? "todo"
                    ))
                }
            }

            for key in attemptedPatch.keys.sorted() where key != "title" && key != "column" {
                let localVal = attemptedPatch[key] ?? ""
                let remoteVal = BacklogFieldsCodec.displayString(serverFields[key]) ?? ""
                let baseVal = BacklogFieldsCodec.displayString(baseFields[key]) ?? ""
                if localVal != remoteVal {
                    entries.append(FieldConflictEntry(
                        field: key,
                        localValue: localVal,
                        remoteValue: remoteVal,
                        baseValue: baseVal
                    ))
                }
            }

            // Include any additional fields mutated on server that differ from local baseline.
            let existingFields = Set(entries.map(\.field))
            for key in serverFields.keys.sorted() where !existingFields.contains(key) && key != "title" && key != "column" {
                let localVal = BacklogFieldsCodec.displayString(baseFields[key]) ?? ""
                let remoteVal = BacklogFieldsCodec.displayString(serverFields[key]) ?? ""
                if localVal != remoteVal {
                    entries.append(FieldConflictEntry(
                        field: key,
                        localValue: localVal,
                        remoteValue: remoteVal,
                        baseValue: localVal
                    ))
                }
            }
        } else if let serverCardProto = error.decodedCurrentEntity(Guildhall_V1_BoardCard.self) {
            let serverCard = BoardCardState.from(serverCardProto)
            let localCol = attemptedColumn ?? localItem.card?.column ?? "todo"
            localVersion = localItem.card?.version ?? localItem.version
            serverVersion = serverCard.version
            serverItem.card = serverCard
            entries.append(FieldConflictEntry(
                field: "column",
                localValue: localCol,
                remoteValue: serverCard.column,
                baseValue: localItem.card?.column ?? "todo"
            ))
        }

        if entries.isEmpty {
            let localCol = attemptedColumn ?? localItem.card?.column ?? "todo"
            let serverCol = serverItem.card?.column ?? localCol
            entries.append(FieldConflictEntry(
                field: attemptedColumn != nil ? "column" : "title",
                localValue: attemptedColumn != nil ? localCol : (attemptedTitle ?? localItem.title),
                remoteValue: attemptedColumn != nil ? serverCol : serverItem.title,
                baseValue: attemptedColumn != nil ? (localItem.card?.column ?? "todo") : localItem.title
            ))
        }

        var localSnapshot = localItem
        if let attemptedTitle { localSnapshot.title = attemptedTitle }
        if let attemptedColumn {
            var card = localSnapshot.card ?? BoardCardState(backlogItemID: localItem.id, column: attemptedColumn, sortKey: "", version: localVersion)
            card.column = attemptedColumn
            localSnapshot.card = card
        }

        return ConflictSession(
            itemID: localItem.id,
            itemKey: localItem.key.isEmpty ? localItem.id : localItem.key,
            itemTitle: serverItem.title.isEmpty ? localItem.title : serverItem.title,
            source: .versionConflict(localVersion: localVersion, serverVersion: serverVersion),
            localSnapshot: localSnapshot,
            serverSnapshot: serverItem,
            fields: entries
        )
    }
}

// MARK: - Injectable Service Protocol

public protocol BacklogServiceClient: Sendable {
    func listItems(projectID: String, query: String, column: String) async throws -> [BacklogItemRecord]
    func getItem(id: String) async throws -> BacklogItemRecord
    func createItem(projectID: String, title: String, fieldsJSON: String, column: String) async throws -> BacklogItemRecord
    func updateItem(id: String, expectedVersion: Int64, patchJSON: String) async throws -> BacklogItemRecord
    func moveCard(id: String, column: String, beforeID: String, expectedVersion: Int64) async throws -> BoardCardState
    func resolveSyncConflict(
        id: String,
        field: String,
        choice: ConflictResolutionMode,
        localValue: String?,
        expectedVersion: Int64?,
        isFeishuConflict: Bool
    ) async throws -> BacklogItemRecord
    func markFeishuChangeReviewed(item: BacklogItemRecord) async throws -> BacklogItemRecord
}

// MARK: - Live Connect RPC Adapter

public actor RPCBacklogServiceClient: BacklogServiceClient {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func listItems(projectID: String, query: String = "", column: String = "") async throws -> [BacklogItemRecord] {
        let resp = try await rpc.listBacklogItems(projectID: projectID, query: query, column: column)
        return resp.items.map(BacklogItemRecord.from)
    }

    public func getItem(id: String) async throws -> BacklogItemRecord {
        let resp = try await rpc.getBacklogItem(id: id)
        guard resp.hasItem else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "backlog item \(id) not found")
        }
        return .from(resp.item)
    }

    public func createItem(projectID: String, title: String, fieldsJSON: String, column: String) async throws -> BacklogItemRecord {
        let resp = try await rpc.createBacklogItem(projectID: projectID, title: title, fieldsJSON: fieldsJSON, column: column)
        return .from(resp.item)
    }

    public func updateItem(id: String, expectedVersion: Int64, patchJSON: String) async throws -> BacklogItemRecord {
        let resp = try await rpc.updateBacklogItem(id: id, expectedVersion: expectedVersion, patchJSON: patchJSON)
        return .from(resp.item)
    }

    public func moveCard(id: String, column: String, beforeID: String, expectedVersion: Int64) async throws -> BoardCardState {
        let resp = try await rpc.moveBoardCard(id: id, column: column, beforeID: beforeID, expectedVersion: expectedVersion)
        return .from(resp.card)
    }

    public func resolveSyncConflict(
        id: String,
        field: String,
        choice: ConflictResolutionMode,
        localValue: String?,
        expectedVersion: Int64?,
        isFeishuConflict: Bool
    ) async throws -> BacklogItemRecord {
        if isFeishuConflict {
            switch choice {
            case .keepLocal:
                let resp = try await rpc.resolveSyncConflict(id: id, field: field, choice: .local)
                return .from(resp.item)
            case .keepRemote:
                let resp = try await rpc.resolveSyncConflict(id: id, field: field, choice: .remote)
                return .from(resp.item)
            case .custom(let customValue):
                let first = try await rpc.resolveSyncConflict(id: id, field: field, choice: .local)
                let resolvedItem = BacklogItemRecord.from(first.item)
                if field == "column" {
                    let cardVer = resolvedItem.card?.version ?? resolvedItem.version
                    let moved = try await rpc.moveBoardCard(id: id, column: customValue, expectedVersion: cardVer)
                    var out = resolvedItem
                    out.card = .from(moved.card)
                    return out
                }
                let patch = BacklogFieldsCodec.encodeObject([field: customValue])
                let updated = try await rpc.updateBacklogItem(id: id, expectedVersion: resolvedItem.version, patchJSON: patch)
                return .from(updated.item)
            }
        }

        // Optimistic version-conflict resolution against latest server version.
        let latest = try await getItem(id: id)
        switch choice {
        case .keepRemote:
            return latest
        case .keepLocal:
            let winning = localValue ?? ""
            if field == "column" {
                let cardVer = expectedVersion ?? latest.card?.version ?? latest.version
                let moved = try await rpc.moveBoardCard(id: id, column: winning, expectedVersion: cardVer)
                var out = latest
                out.card = .from(moved.card)
                return out
            }
            let patch = BacklogFieldsCodec.encodeObject([field: winning])
            let updated = try await rpc.updateBacklogItem(id: id, expectedVersion: latest.version, patchJSON: patch)
            return .from(updated.item)
        case .custom(let customValue):
            if field == "column" {
                let cardVer = expectedVersion ?? latest.card?.version ?? latest.version
                let moved = try await rpc.moveBoardCard(id: id, column: customValue, expectedVersion: cardVer)
                var out = latest
                out.card = .from(moved.card)
                return out
            }
            let patch = BacklogFieldsCodec.encodeObject([field: customValue])
            let updated = try await rpc.updateBacklogItem(id: id, expectedVersion: latest.version, patchJSON: patch)
            return .from(updated.item)
        }
    }

    public func markFeishuChangeReviewed(item: BacklogItemRecord) async throws -> BacklogItemRecord {
        let patch = BacklogFieldsCodec.encodeObject([
            "changed_in_feishu": false,
            "feishu_changed": false,
            "feishu_review": false,
        ])
        return try await updateItem(id: item.id, expectedVersion: item.version, patchJSON: patch)
    }
}

// MARK: - Deterministic Fake Backlog Service (WP-144 Acceptance Tests)

public actor FakeBacklogServiceClient: BacklogServiceClient {
    public struct ResolvedConflictCall: Sendable, Equatable {
        public let itemID: String
        public let field: String
        public let choice: ConflictResolutionMode

        public init(itemID: String, field: String, choice: ConflictResolutionMode) {
            self.itemID = itemID
            self.field = field
            self.choice = choice
        }
    }

    public private(set) var itemsByID: [String: BacklogItemRecord] = [:]
    public private(set) var moveCalls: [(id: String, column: String, expectedVersion: Int64)] = []
    public private(set) var updateCalls: [(id: String, expectedVersion: Int64, patchJSON: String)] = []
    public private(set) var resolvedConflicts: [ResolvedConflictCall] = []
    public private(set) var reviewedItemIDs: [String] = []

    private var nextSeq: Int = 100
    private var nowMs: Int64

    public init(nowMs: Int64 = 1_797_120_000_000) {
        self.nowMs = nowMs
    }

    public func seedItem(_ item: BacklogItemRecord) {
        itemsByID[item.id] = item
    }

    /// Simulates a concurrent server-side edit (bumping item and/or card version) so a client holding
    /// an older version will receive `aborted/version_conflict` carrying serialized `CurrentEntity`.
    public func simulateServerMutation(
        itemID: String,
        newTitle: String? = nil,
        newColumn: String? = nil,
        fieldsPatch: [String: Any]? = nil,
        updatedBy: String = "mem_teammate"
    ) {
        guard var item = itemsByID[itemID] else { return }
        nowMs += 1_000
        if let newTitle {
            item.title = newTitle
        }
        if let fieldsPatch {
            let patchJSON = BacklogFieldsCodec.encodeObject(fieldsPatch)
            item.fieldsJSON = BacklogFieldsCodec.applyMergePatch(baseJSON: item.fieldsJSON, patchJSON: patchJSON)
        }
        if newTitle != nil || fieldsPatch != nil {
            item.version += 1
        }
        if let newColumn {
            var card = item.card ?? BoardCardState(backlogItemID: item.id, column: "todo", sortKey: "m", version: 1)
            card.column = newColumn
            card.version += 1
            item.card = card
        }
        item.updatedBy = updatedBy
        item.updatedAt = nowMs
        itemsByID[itemID] = item
    }

    public func listItems(projectID: String, query: String = "", column: String = "") async throws -> [BacklogItemRecord] {
        var result = Array(itemsByID.values)
        if !projectID.isEmpty {
            result = result.filter { $0.projectID == projectID }
        }
        if !column.isEmpty {
            result = result.filter { ($0.card?.column ?? "todo") == column }
        }
        let q = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if !q.isEmpty {
            result = result.filter {
                $0.title.lowercased().contains(q)
                    || $0.key.lowercased().contains(q)
                    || $0.fieldsJSON.lowercased().contains(q)
            }
        }
        result.sort { ($0.card?.sortKey ?? $0.id) < ($1.card?.sortKey ?? $1.id) }
        return result
    }

    public func getItem(id: String) async throws -> BacklogItemRecord {
        guard let item = itemsByID[id] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "item \(id) not found")
        }
        return item
    }

    public func createItem(projectID: String, title: String, fieldsJSON: String, column: String) async throws -> BacklogItemRecord {
        nextSeq += 1
        nowMs += 500
        let id = "bkl_\(nextSeq)"
        let key = "GH-\(nextSeq)"
        let item = BacklogItemRecord(
            id: id,
            projectID: projectID,
            key: key,
            title: title,
            fieldsJSON: fieldsJSON.isEmpty ? "{}" : fieldsJSON,
            version: 1,
            feishuRecordID: "",
            syncState: Guildhall_V1_SyncState.pending.protoEnumName,
            conflicts: [],
            updatedBy: "mem_me",
            updatedAt: nowMs,
            card: BoardCardState(backlogItemID: id, column: column, sortKey: String(format: "%06d", nextSeq), version: 1)
        )
        itemsByID[id] = item
        return item
    }

    public func updateItem(id: String, expectedVersion: Int64, patchJSON: String) async throws -> BacklogItemRecord {
        updateCalls.append((id, expectedVersion, patchJSON))
        guard var current = itemsByID[id] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "item \(id) not found")
        }
        if current.version != expectedVersion {
            let proto = Self.toProtoItem(current)
            let bytes = (try? proto.serializedData()) ?? Data()
            throw GuildError(
                code: .aborted,
                reason: .versionConflict,
                message: "version conflict on backlog item \(id): expected v\(expectedVersion), current v\(current.version)",
                currentEntity: bytes,
                currentEntityType: "guildhall.v1.BacklogItem"
            )
        }
        nowMs += 500
        let merged = BacklogFieldsCodec.applyMergePatch(baseJSON: current.fieldsJSON, patchJSON: patchJSON)
        let mergedObj = BacklogFieldsCodec.decodeObject(merged)
        if let nextTitle = mergedObj["title"] as? String, !nextTitle.isEmpty {
            current.title = nextTitle
        }
        current.fieldsJSON = merged
        current.version += 1
        current.updatedAt = nowMs
        if current.syncState != Guildhall_V1_SyncState.conflict.protoEnumName {
            current.syncState = Guildhall_V1_SyncState.pending.protoEnumName
        }
        itemsByID[id] = current
        return current
    }

    public func moveCard(id: String, column: String, beforeID: String, expectedVersion: Int64) async throws -> BoardCardState {
        _ = beforeID
        moveCalls.append((id, column, expectedVersion))
        guard var current = itemsByID[id] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "item \(id) not found")
        }
        var card = current.card ?? BoardCardState(backlogItemID: id, column: "todo", sortKey: "m", version: current.version)
        if card.version != expectedVersion {
            let proto = Self.toProtoCard(card)
            let bytes = (try? proto.serializedData()) ?? Data()
            throw GuildError(
                code: .aborted,
                reason: .versionConflict,
                message: "version conflict on board card \(id): expected v\(expectedVersion), current v\(card.version)",
                currentEntity: bytes,
                currentEntityType: "guildhall.v1.BoardCard"
            )
        }
        nowMs += 500
        card.column = column
        card.version += 1
        current.card = card
        current.updatedAt = nowMs
        if current.syncState != Guildhall_V1_SyncState.conflict.protoEnumName {
            current.syncState = Guildhall_V1_SyncState.pending.protoEnumName
        }
        itemsByID[id] = current
        return card
    }

    public func resolveSyncConflict(
        id: String,
        field: String,
        choice: ConflictResolutionMode,
        localValue: String?,
        expectedVersion: Int64?,
        isFeishuConflict: Bool
    ) async throws -> BacklogItemRecord {
        _ = expectedVersion
        _ = isFeishuConflict
        resolvedConflicts.append(ResolvedConflictCall(itemID: id, field: field, choice: choice))
        guard var current = itemsByID[id] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "item \(id) not found")
        }
        nowMs += 500

        let matchingConflict = current.conflicts.first(where: { $0.field == field })
        let winningValue: String?
        switch choice {
        case .keepLocal:
            if let matchingConflict {
                winningValue = BacklogFieldsCodec.prettyJSONValue(matchingConflict.localJSON)
            } else {
                winningValue = localValue
            }
        case .keepRemote:
            if let matchingConflict {
                winningValue = BacklogFieldsCodec.prettyJSONValue(matchingConflict.remoteJSON)
            } else {
                winningValue = nil // Keep server value untouched
            }
        case .custom(let customVal):
            winningValue = customVal
        }

        if let winningValue {
            if field == "column" {
                var card = current.card ?? BoardCardState(backlogItemID: id, column: winningValue, sortKey: "m", version: 1)
                card.column = winningValue
                card.version += 1
                current.card = card
            } else {
                if field == "title" {
                    current.title = winningValue
                }
                let patch = BacklogFieldsCodec.encodeObject([field: winningValue])
                current.fieldsJSON = BacklogFieldsCodec.applyMergePatch(baseJSON: current.fieldsJSON, patchJSON: patch)
                current.version += 1
            }
        }

        current.conflicts.removeAll { $0.field == field }
        if current.conflicts.isEmpty {
            current.syncState = Guildhall_V1_SyncState.synced.protoEnumName
            let clearFlag = BacklogFieldsCodec.encodeObject([
                "changed_in_feishu": false,
                "feishu_changed": false,
                "feishu_review": false,
            ])
            current.fieldsJSON = BacklogFieldsCodec.applyMergePatch(baseJSON: current.fieldsJSON, patchJSON: clearFlag)
        }
        current.updatedAt = nowMs
        itemsByID[id] = current
        return current
    }

    public func markFeishuChangeReviewed(item: BacklogItemRecord) async throws -> BacklogItemRecord {
        reviewedItemIDs.append(item.id)
        let patch = BacklogFieldsCodec.encodeObject([
            "changed_in_feishu": false,
            "feishu_changed": false,
            "feishu_review": false,
        ])
        var updated = try await updateItem(id: item.id, expectedVersion: item.version, patchJSON: patch)
        updated.syncState = Guildhall_V1_SyncState.synced.protoEnumName
        itemsByID[item.id] = updated
        return updated
    }

    public static func toProtoItem(_ item: BacklogItemRecord) -> Guildhall_V1_BacklogItem {
        var proto = Guildhall_V1_BacklogItem()
        proto.id = item.id
        proto.projectID = item.projectID
        proto.key = item.key
        proto.title = item.title
        proto.fieldsJson = item.fieldsJSON
        proto.version = item.version
        proto.feishuRecordID = item.feishuRecordID
        proto.updatedBy = item.updatedBy
        proto.updatedAt = item.updatedAt
        switch item.syncState {
        case Guildhall_V1_SyncState.synced.protoEnumName: proto.syncState = .synced
        case Guildhall_V1_SyncState.pending.protoEnumName: proto.syncState = .pending
        case Guildhall_V1_SyncState.conflict.protoEnumName: proto.syncState = .conflict
        case Guildhall_V1_SyncState.localOnly.protoEnumName: proto.syncState = .localOnly
        default: proto.syncState = .synced
        }
        proto.conflicts = item.conflicts.map { c in
            var pc = Guildhall_V1_SyncConflict()
            pc.field = c.field
            pc.localJson = c.localJSON
            pc.remoteJson = c.remoteJSON
            pc.baseJson = c.baseJSON
            return pc
        }
        if let card = item.card {
            proto.card = toProtoCard(card)
        }
        return proto
    }

    public static func toProtoCard(_ card: BoardCardState) -> Guildhall_V1_BoardCard {
        var proto = Guildhall_V1_BoardCard()
        proto.backlogItemID = card.backlogItemID
        proto.column = card.column
        proto.sortKey = card.sortKey
        proto.version = card.version
        return proto
    }
}
