// GuildKitDataTests — GRDB WAL cache, 2,000-event & 20-thread LRU eviction, drafts,
// strict typing-order outbox, and §16.11 emergency admin action refusal.

import Foundation
import GuildKitCore
@testable import GuildKitData
import Testing

@Suite("GuildKitData")
struct GuildKitDataTests {
    @Test("Snapshot and draft persistence round-trip")
    func snapshotAndDraftRoundTrip() throws {
        let db = try GuildCacheDatabase(inMemory: true)
        let snap = CachedSnapshotRecord(topic: "thread:thr_1", seq: 42, payload: Data("snap".utf8), updatedAt: 1000)
        try db.saveSnapshot(snap)
        #expect(try db.loadSnapshot(topic: "thread:thr_1") == snap)

        let draft = ThreadDraftRecord(threadID: "thr_1", text: "WIP prompt", updatedAt: 2000)
        try db.saveDraft(draft)
        #expect(try db.loadDraft(threadID: "thr_1") == draft)
        try db.deleteDraft(threadID: "thr_1")
        #expect(try db.loadDraft(threadID: "thr_1") == nil)
    }

    @Test("KV table persists arbitrary Codable state across database reopen")
    func kvPersistenceRoundTrip() throws {
        struct SampleKV: Codable, Equatable {
            let step: Int
            let completed: [String]
        }
        let tempURL = FileManager.default.temporaryDirectory
            .appendingPathComponent("guildkit-kv-\(UUID().uuidString).sqlite")
        defer { try? FileManager.default.removeItem(at: tempURL) }

        do {
            let db1 = try GuildCacheDatabase(path: tempURL.path)
            try db1.saveCodable(SampleKV(step: 4, completed: ["organization", "hub_profile", "provider_accounts"]), forKey: "setup.test")
        }
        let db2 = try GuildCacheDatabase(path: tempURL.path)
        let loaded = try db2.loadCodable(SampleKV.self, forKey: "setup.test")
        #expect(loaded == SampleKV(step: 4, completed: ["organization", "hub_profile", "provider_accounts"]))
        try db2.deleteKV(key: "setup.test")
        #expect(try db2.loadKV(key: "setup.test") == nil)
    }

    @Test("Thread event cache enforces per-thread event cap and recent-thread LRU eviction")
    func threadCacheCaps() throws {
        let db = try GuildCacheDatabase(inMemory: true, maxEventsPerThread: 5, maxCachedThreads: 3)

        // Append 8 events to thr_1 -> only newest 5 (seq 4..8) remain.
        let events = (1...8).map { seq in
            CachedThreadEventRecord(threadID: "thr_1", seq: Int64(seq), payload: Data("e\(seq)".utf8), at: Int64(seq * 100))
        }
        try db.appendThreadEvents(threadID: "thr_1", events: events, openedAt: 100)
        let loaded = try db.loadThreadEvents(threadID: "thr_1")
        #expect(loaded.map(\.seq) == [4, 5, 6, 7, 8])

        // Open thr_2, thr_3, thr_4 -> thr_1 (oldest) is evicted.
        try db.appendThreadEvents(threadID: "thr_2", events: [CachedThreadEventRecord(threadID: "thr_2", seq: 1, payload: Data(), at: 1)], openedAt: 200)
        try db.appendThreadEvents(threadID: "thr_3", events: [CachedThreadEventRecord(threadID: "thr_3", seq: 1, payload: Data(), at: 1)], openedAt: 300)
        try db.appendThreadEvents(threadID: "thr_4", events: [CachedThreadEventRecord(threadID: "thr_4", seq: 1, payload: Data(), at: 1)], openedAt: 400)

        let cached = try db.cachedThreadIDs()
        #expect(cached == ["thr_4", "thr_3", "thr_2"])
        #expect(try db.loadThreadEvents(threadID: "thr_1").isEmpty)
    }

    @Test("Outbox sends in strict typing order, handles idempotent replay, and forbids emergency actions (§16.11)")
    func outboxOrderingAndEmergencyGuard() async throws {
        let db = try GuildCacheDatabase(inMemory: true)
        let outbox = OutboxStore(database: db)

        // §16.11: Emergency admin actions must NEVER enter the outbox.
        let emergency = PendingMessageRecord(threadID: "hub", text: "pause", createdAt: 1)
        #expect(throws: OutboxError.emergencyActionForbidden) {
            try outbox.enqueue(emergency, kind: .emergencyAdminAction)
        }

        // Enqueue 3 messages in typing order (with duplicate client_msg_id dedupe).
        let m1 = PendingMessageRecord(clientMsgID: "c1", threadID: "thr_1", text: "first", createdAt: 100)
        let m2 = PendingMessageRecord(clientMsgID: "c2", threadID: "thr_1", text: "second", createdAt: 200)
        let m3 = PendingMessageRecord(clientMsgID: "c3", threadID: "thr_1", text: "third", createdAt: 300)
        try outbox.enqueue(m1)
        try outbox.enqueue(m1) // idempotent duplicate
        try outbox.enqueue(m2)
        try outbox.enqueue(m3)

        let pending = try outbox.listPending()
        #expect(pending.map(\.clientMsgID) == ["c1", "c2", "c3"])

        // Flush: c1 succeeds, c2 hits already_exists/client_msg_id (treated as delivered!), c3 fails -> stops.
        let delivered = LockedBox<[String]>([])
        let sentCount = try await outbox.flush { item in
            delivered.withLock { $0.append(item.clientMsgID) }
            if item.clientMsgID == "c2" {
                throw GuildError(code: .alreadyExists, reason: .clientMsgID, message: "already sent")
            }
            if item.clientMsgID == "c3" {
                throw GuildError(code: .unavailable, reason: .backendDown, message: "offline")
            }
        }
        #expect(sentCount == 2)
        #expect(delivered.value == ["c1", "c2", "c3"])

        let remaining = try outbox.listPending()
        #expect(remaining.count == 1)
        #expect(remaining[0].clientMsgID == "c3")
        #expect(remaining[0].attempts == 1)
    }
}

private final class LockedBox<T>: @unchecked Sendable {
    private let lock = NSLock()
    private var _value: T
    init(_ value: T) { self._value = value }
    var value: T { lock.lock(); defer { lock.unlock() }; return _value }
    func withLock(_ body: (inout T) -> Void) { lock.lock(); body(&_value); lock.unlock() }
}
