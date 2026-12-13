// GuildKitData — Local SQLite cache (GRDB WAL) and offline message outbox.
// Spec: Dev Plan §2.7, §7.2, §7.3, §7.6, §16.11 (2,000 events/thread, ≤ 20 recent threads LRU,
// strict typing-order outbox, emergency admin actions NEVER queued).

import Foundation
import GRDB
import GuildKitCore

/// Cached topic snapshot row (`topic_snapshot`).
public struct CachedSnapshotRecord: Codable, FetchableRecord, PersistableRecord, Sendable, Equatable {
    public static let databaseTableName = "topic_snapshot"

    public var topic: String
    public var seq: Int64
    public var payload: Data
    public var updatedAt: Int64

    public init(topic: String, seq: Int64, payload: Data, updatedAt: Int64) {
        self.topic = topic
        self.seq = seq
        self.payload = payload
        self.updatedAt = updatedAt
    }

    enum CodingKeys: String, CodingKey {
        case topic, seq, payload
        case updatedAt = "updated_at"
    }
}

/// Cached thread event row (`thread_event`).
public struct CachedThreadEventRecord: Codable, FetchableRecord, PersistableRecord, Sendable, Equatable {
    public static let databaseTableName = "thread_event"

    public var threadID: String
    public var seq: Int64
    public var payload: Data
    public var at: Int64

    public init(threadID: String, seq: Int64, payload: Data, at: Int64) {
        self.threadID = threadID
        self.seq = seq
        self.payload = payload
        self.at = at
    }

    enum CodingKeys: String, CodingKey {
        case threadID = "thread_id"
        case seq, payload, at
    }
}

/// Cached composer draft (`draft`).
public struct ThreadDraftRecord: Codable, FetchableRecord, PersistableRecord, Sendable, Equatable {
    public static let databaseTableName = "draft"

    public var threadID: String
    public var text: String
    public var updatedAt: Int64

    public init(threadID: String, text: String, updatedAt: Int64) {
        self.threadID = threadID
        self.text = text
        self.updatedAt = updatedAt
    }

    enum CodingKeys: String, CodingKey {
        case threadID = "thread_id"
        case text
        case updatedAt = "updated_at"
    }
}

/// Action kind checked by the offline outbox (Dev Plan §2.7, §16.11).
public enum OutboxActionKind: String, Codable, Sendable, Equatable {
    case message
    case emergencyAdminAction
}

public enum OutboxError: Error, Sendable, Equatable, LocalizedError {
    case emergencyActionForbidden

    public var errorDescription: String? {
        switch self {
        case .emergencyActionForbidden:
            return "Emergency admin actions are live-only and must never be queued in the offline outbox (§16.11)."
        }
    }
}

/// Offline outbox entry (`pending_message`) sent in strict typing order on reconnect.
public struct PendingMessageRecord: Codable, FetchableRecord, PersistableRecord, Sendable, Equatable, Identifiable {
    public static let databaseTableName = "pending_message"

    public var id: Int64?
    public var clientMsgID: String
    public var threadID: String
    public var mode: String
    public var text: String
    public var attachmentsJSON: String
    public var createdAt: Int64
    public var attempts: Int32
    public var lastError: String

    public init(
        id: Int64? = nil,
        clientMsgID: String = GuildUUIDv7.generate(),
        threadID: String,
        mode: String = "MESSAGE_MODE_QUEUE",
        text: String,
        attachmentsJSON: String = "[]",
        createdAt: Int64,
        attempts: Int32 = 0,
        lastError: String = ""
    ) {
        self.id = id
        self.clientMsgID = clientMsgID
        self.threadID = threadID
        self.mode = mode
        self.text = text
        self.attachmentsJSON = attachmentsJSON
        self.createdAt = createdAt
        self.attempts = attempts
        self.lastError = lastError
    }

    enum CodingKeys: String, CodingKey {
        case id
        case clientMsgID = "client_msg_id"
        case threadID = "thread_id"
        case mode, text
        case attachmentsJSON = "attachments_json"
        case createdAt = "created_at"
        case attempts
        case lastError = "last_error"
    }
}

/// GRDB SQLite cache + outbox backing `~/Library/Application Support/GuildHall/cache.sqlite`.
public final class GuildCacheDatabase: Sendable {
    public static let defaultMaxEventsPerThread = 2_000
    public static let defaultMaxCachedThreads = 20

    public let dbWriter: any DatabaseWriter
    public let maxEventsPerThread: Int
    public let maxCachedThreads: Int

    public init(
        path: String,
        maxEventsPerThread: Int = GuildCacheDatabase.defaultMaxEventsPerThread,
        maxCachedThreads: Int = GuildCacheDatabase.defaultMaxCachedThreads
    ) throws {
        var config = Configuration()
        config.prepareDatabase { db in
            try db.execute(sql: "PRAGMA foreign_keys = ON")
        }
        let url = URL(fileURLWithPath: path)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        let pool = try DatabasePool(path: path, configuration: config)
        self.dbWriter = pool
        self.maxEventsPerThread = maxEventsPerThread
        self.maxCachedThreads = maxCachedThreads
        try Self.migrator.migrate(pool)
    }

    /// Creates an in-memory GRDB database for unit tests.
    public init(
        inMemory: Bool = true,
        maxEventsPerThread: Int = GuildCacheDatabase.defaultMaxEventsPerThread,
        maxCachedThreads: Int = GuildCacheDatabase.defaultMaxCachedThreads
    ) throws {
        _ = inMemory
        let queue = try DatabaseQueue()
        self.dbWriter = queue
        self.maxEventsPerThread = maxEventsPerThread
        self.maxCachedThreads = maxCachedThreads
        try Self.migrator.migrate(queue)
    }

    public static func defaultCachePath() -> String {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
            ?? URL(fileURLWithPath: NSTemporaryDirectory())
        return base
            .appendingPathComponent("GuildHall", isDirectory: true)
            .appendingPathComponent("cache.sqlite")
            .path
    }

    private static var migrator: DatabaseMigrator {
        var m = DatabaseMigrator()
        m.registerMigration("v1_guildkit_cache") { db in
            try db.execute(sql: """
                CREATE TABLE topic_snapshot (
                    topic TEXT PRIMARY KEY NOT NULL,
                    seq INTEGER NOT NULL,
                    payload BLOB NOT NULL,
                    updated_at INTEGER NOT NULL
                );
                CREATE TABLE thread_meta (
                    thread_id TEXT PRIMARY KEY NOT NULL,
                    last_opened_at INTEGER NOT NULL
                );
                CREATE TABLE thread_event (
                    thread_id TEXT NOT NULL,
                    seq INTEGER NOT NULL,
                    payload BLOB NOT NULL,
                    at INTEGER NOT NULL,
                    PRIMARY KEY (thread_id, seq)
                );
                CREATE INDEX idx_thread_event_thread_seq ON thread_event(thread_id, seq);
                CREATE TABLE draft (
                    thread_id TEXT PRIMARY KEY NOT NULL,
                    text TEXT NOT NULL,
                    updated_at INTEGER NOT NULL
                );
                CREATE TABLE pending_message (
                    id INTEGER PRIMARY KEY AUTOINCREMENT,
                    client_msg_id TEXT NOT NULL UNIQUE,
                    thread_id TEXT NOT NULL,
                    mode TEXT NOT NULL,
                    text TEXT NOT NULL,
                    attachments_json TEXT NOT NULL,
                    created_at INTEGER NOT NULL,
                    attempts INTEGER NOT NULL DEFAULT 0,
                    last_error TEXT NOT NULL DEFAULT ''
                );
                CREATE INDEX idx_pending_message_order ON pending_message(created_at ASC, id ASC);
                """)
        }
        m.registerMigration("v2_guildkit_kv") { db in
            try db.execute(sql: """
                CREATE TABLE kv (
                    key TEXT PRIMARY KEY NOT NULL,
                    value BLOB NOT NULL,
                    updated_at INTEGER NOT NULL
                );
                """)
        }
        return m
    }

    // MARK: - Snapshots

    public func saveSnapshot(_ record: CachedSnapshotRecord) throws {
        try dbWriter.write { db in
            try record.save(db)
        }
    }

    public func loadSnapshot(topic: String) throws -> CachedSnapshotRecord? {
        try dbWriter.read { db in
            try CachedSnapshotRecord.fetchOne(db, key: topic)
        }
    }

    // MARK: - Thread event ring + LRU eviction (≤ 2,000 events/thread, ≤ 20 threads)

    public func appendThreadEvents(
        threadID: String,
        events: [CachedThreadEventRecord],
        openedAt: Int64
    ) throws {
        let maxEvents = maxEventsPerThread
        let maxThreads = maxCachedThreads
        try dbWriter.write { db in
            try db.execute(
                sql: "INSERT INTO thread_meta(thread_id, last_opened_at) VALUES (?, ?) ON CONFLICT(thread_id) DO UPDATE SET last_opened_at = excluded.last_opened_at",
                arguments: [threadID, openedAt]
            )
            for ev in events {
                try ev.save(db)
            }
            // Enforce per-thread event cap (keep newest `maxEvents` by seq).
            try db.execute(
                sql: """
                    DELETE FROM thread_event
                    WHERE thread_id = ?
                      AND seq NOT IN (
                          SELECT seq FROM thread_event
                          WHERE thread_id = ?
                          ORDER BY seq DESC
                          LIMIT ?
                      )
                    """,
                arguments: [threadID, threadID, maxEvents]
            )
            // Enforce recent-threads LRU cap (keep newest `maxThreads`).
            let evicted = try String.fetchAll(
                db,
                sql: """
                    SELECT thread_id FROM thread_meta
                    ORDER BY last_opened_at DESC, thread_id DESC
                    LIMIT -1 OFFSET ?
                    """,
                arguments: [maxThreads]
            )
            for oldID in evicted {
                try db.execute(sql: "DELETE FROM thread_event WHERE thread_id = ?", arguments: [oldID])
                try db.execute(sql: "DELETE FROM topic_snapshot WHERE topic = ?", arguments: ["thread:\(oldID)"])
                try db.execute(sql: "DELETE FROM thread_meta WHERE thread_id = ?", arguments: [oldID])
            }
        }
    }

    public func loadThreadEvents(threadID: String, afterSeq: Int64 = 0) throws -> [CachedThreadEventRecord] {
        try dbWriter.read { db in
            try CachedThreadEventRecord.fetchAll(
                db,
                sql: "SELECT * FROM thread_event WHERE thread_id = ? AND seq > ? ORDER BY seq ASC",
                arguments: [threadID, afterSeq]
            )
        }
    }

    /// Loads raw serialized event payloads in ascending `seq` order for fast batch hydration (WP-142).
    public func loadThreadEventPayloads(threadID: String, afterSeq: Int64 = 0) throws -> [Data] {
        try dbWriter.read { db in
            try Data.fetchAll(
                db,
                sql: "SELECT payload FROM thread_event WHERE thread_id = ? AND seq > ? ORDER BY seq ASC",
                arguments: [threadID, afterSeq]
            )
        }
    }

    /// Loads the newest `limit` cached events (optionally strictly before `beforeSeq`) in ascending `seq` order.
    public func loadThreadEventsWindow(
        threadID: String,
        limit: Int,
        beforeSeq: Int64? = nil
    ) throws -> [CachedThreadEventRecord] {
        try dbWriter.read { db in
            if let beforeSeq {
                return try CachedThreadEventRecord.fetchAll(
                    db,
                    sql: """
                        SELECT * FROM (
                            SELECT * FROM thread_event
                            WHERE thread_id = ? AND seq < ?
                            ORDER BY seq DESC
                            LIMIT ?
                        ) ORDER BY seq ASC
                        """,
                    arguments: [threadID, beforeSeq, limit]
                )
            }
            return try CachedThreadEventRecord.fetchAll(
                db,
                sql: """
                    SELECT * FROM (
                        SELECT * FROM thread_event
                        WHERE thread_id = ?
                        ORDER BY seq DESC
                        LIMIT ?
                    ) ORDER BY seq ASC
                    """,
                arguments: [threadID, limit]
            )
        }
    }

    /// Counts the cached events stored for `threadID`.
    public func countThreadEvents(threadID: String) throws -> Int {
        try dbWriter.read { db in
            try Int.fetchOne(
                db,
                sql: "SELECT COUNT(*) FROM thread_event WHERE thread_id = ?",
                arguments: [threadID]
            ) ?? 0
        }
    }

    public func cachedThreadIDs() throws -> [String] {
        try dbWriter.read { db in
            try String.fetchAll(db, sql: "SELECT thread_id FROM thread_meta ORDER BY last_opened_at DESC")
        }
    }

    // MARK: - Drafts

    public func saveDraft(_ draft: ThreadDraftRecord) throws {
        try dbWriter.write { db in
            try draft.save(db)
        }
    }

    public func loadDraft(threadID: String) throws -> ThreadDraftRecord? {
        try dbWriter.read { db in
            try ThreadDraftRecord.fetchOne(db, key: threadID)
        }
    }

    public func deleteDraft(threadID: String) throws {
        try dbWriter.write { db in
            _ = try ThreadDraftRecord.deleteOne(db, key: threadID)
        }
    }

    // MARK: - Key-value store (`kv` table, Master Plan C27)

    public func saveKV(key: String, value: Data, updatedAt: Int64 = Int64(Date().timeIntervalSince1970 * 1000)) throws {
        try dbWriter.write { db in
            try db.execute(
                sql: """
                    INSERT INTO kv(key, value, updated_at) VALUES (?, ?, ?)
                    ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
                    """,
                arguments: [key, value, updatedAt]
            )
        }
    }

    public func loadKV(key: String) throws -> Data? {
        try dbWriter.read { db in
            try Data.fetchOne(db, sql: "SELECT value FROM kv WHERE key = ?", arguments: [key])
        }
    }

    public func deleteKV(key: String) throws {
        try dbWriter.write { db in
            try db.execute(sql: "DELETE FROM kv WHERE key = ?", arguments: [key])
        }
    }

    public func saveCodable<T: Encodable>(
        _ value: T,
        forKey key: String,
        updatedAt: Int64 = Int64(Date().timeIntervalSince1970 * 1000)
    ) throws {
        let data = try JSONEncoder().encode(value)
        try saveKV(key: key, value: data, updatedAt: updatedAt)
    }

    public func loadCodable<T: Decodable>(_ type: T.Type, forKey key: String) throws -> T? {
        guard let data = try loadKV(key: key) else { return nil }
        return try JSONDecoder().decode(type, from: data)
    }
}

/// Offline client outbox preserving strict typing order and enforcing §16.11 emergency-action prohibition.
public typealias GuildOutboxStore = OutboxStore

public final class OutboxStore: Sendable {
    private let database: GuildCacheDatabase

    public init(database: GuildCacheDatabase) {
        self.database = database
    }

    /// Enqueues a pending message. Rejects emergency admin actions with `OutboxError.emergencyActionForbidden`.
    @discardableResult
    public func enqueue(
        _ message: PendingMessageRecord,
        kind: OutboxActionKind = .message
    ) throws -> PendingMessageRecord {
        guard kind == .message else {
            throw OutboxError.emergencyActionForbidden
        }
        return try database.dbWriter.write { db in
            if let existing = try PendingMessageRecord.fetchOne(
                db,
                sql: "SELECT * FROM pending_message WHERE client_msg_id = ?",
                arguments: [message.clientMsgID]
            ) {
                return existing
            }
            var inserted = message
            try inserted.insert(db)
            inserted.id = db.lastInsertedRowID
            return inserted
        }
    }

    public func listPending(threadID: String? = nil) throws -> [PendingMessageRecord] {
        try database.dbWriter.read { db in
            if let threadID {
                return try PendingMessageRecord.fetchAll(
                    db,
                    sql: "SELECT * FROM pending_message WHERE thread_id = ? ORDER BY created_at ASC, id ASC",
                    arguments: [threadID]
                )
            }
            return try PendingMessageRecord.fetchAll(
                db,
                sql: "SELECT * FROM pending_message ORDER BY created_at ASC, id ASC"
            )
        }
    }

    public func markSent(clientMsgID: String) throws {
        try database.dbWriter.write { db in
            try db.execute(
                sql: "DELETE FROM pending_message WHERE client_msg_id = ?",
                arguments: [clientMsgID]
            )
        }
    }

    public func recordFailure(clientMsgID: String, error: String) throws {
        try database.dbWriter.write { db in
            try db.execute(
                sql: "UPDATE pending_message SET attempts = attempts + 1, last_error = ? WHERE client_msg_id = ?",
                arguments: [error, clientMsgID]
            )
        }
    }

    /// Flushes queued messages in exact FIFO typing order. Stops on first delivery error
    /// so later messages never overtake earlier ones. Treats `already_exists/client_msg_id` as delivered.
    @discardableResult
    public func flush(
        send: @Sendable (PendingMessageRecord) async throws -> Void
    ) async throws -> Int {
        let queue = try listPending()
        var sentCount = 0
        for item in queue {
            do {
                try await send(item)
                try markSent(clientMsgID: item.clientMsgID)
                sentCount += 1
            } catch let err as GuildError where err.reason == .clientMsgID {
                // Idempotent replay: server already accepted this client_msg_id.
                try markSent(clientMsgID: item.clientMsgID)
                sentCount += 1
            } catch {
                try recordFailure(clientMsgID: item.clientMsgID, error: error.localizedDescription)
                break
            }
        }
        return sentCount
    }
}
