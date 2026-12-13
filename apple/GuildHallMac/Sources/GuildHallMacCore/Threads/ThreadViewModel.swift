// GuildHallMacCore — P05 Thread ViewModel: fast GRDB cache hydration (≤ 300 ms for 10k events),
// off-main ReducerActor frame-rate coalescing (≤ 1 UI publish per 16 ms frame), offline FIFO outbox
// with deterministic client_msg_id once-only delivery, composer drafts, queued edit/withdraw,
// interrupted side-effect resolution, catch-up card, collaboration actions, and 6-tab inspector state.
// Spec: Dev Plan §7.4, §7.6, §7.8, §16.7, §22 WP-142; Master Plan 7.1, 7.6, 7.9, R6, R13, R48, R50.

import Foundation
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

/// Resolved confirmed vs uncertain side-effect summary for the Interrupted banner (Master Plan 7.6).
public struct ThreadInterruptedSummary: Sendable, Equatable {
    public let confirmedItems: [SideEffectRecord]
    public let confirmedLabels: [String]
    public let uncertainItems: [SideEffectRecord]
    public let unresolvedCount: Int

    public var isEmpty: Bool {
        confirmedItems.isEmpty && confirmedLabels.isEmpty && uncertainItems.isEmpty
    }
}

/// Main-actor observable ViewModel powering one P05 Thread window/view (multi-window safe).
@Observable
@MainActor
public final class ThreadViewModel {
    public let threadID: String
    public let appStore: AppStore
    public let cacheDatabase: GuildCacheDatabase?
    public let outboxStore: GuildOutboxStore?
    public let timeZone: TimeZone
    public var locale: GuildLocale

    private let service: any ThreadServiceClient
    private let onOpenThread: ((String) -> Void)?

    // MARK: - Thread & Timeline State

    public private(set) var threadState: ThreadState
    public private(set) var timelineItems: [ThreadTimelineItem] = []
    public private(set) var lastTimelineDiff: ThreadTimelineDiffResult?
    public private(set) var timelineRevision: Int = 0
    public private(set) var isLoadingCache: Bool = false
    public private(set) var isLoadingHistory: Bool = false
    public private(set) var hasMoreHistory: Bool = true
    public private(set) var lastCacheOpenDurationMs: Double = 0
    public private(set) var cachedEventCountLoaded: Int = 0
    public private(set) var lastError: String?
    public var highlightedSeq: Int64?

    // MARK: - Streaming & Frame-Pacing Instrumentation

    public private(set) var uiPublishCount: Int = 0
    public private(set) var publishTimestampsNs: [UInt64] = []
    private let coalesceIntervalMs: UInt64
    private var ownedReducerActor: ReducerActor?

    // MARK: - Composer, Drafts & Offline Outbox

    public var composerText: String = "" {
        didSet {
            if !isRestoringDraft {
                persistDraftToCache()
            }
        }
    }
    public var composerMode: ThreadComposerMode = .queue
    public var replyToMessage: MessageRecord?
    public private(set) var isSending: Bool = false
    public private(set) var isDraftSaved: Bool = false
    public private(set) var pendingOutboxMessages: [PendingMessageRecord] = []
    public private(set) var isFlushingOutbox: Bool = false
    public var editingQueuedMessageID: String?
    public var editingQueuedMessageText: String = ""

    private var isRestoringDraft: Bool = false
    private var isOfflineOverride: Bool?
    private var lastOutboxCreatedAtMs: Int64 = 0

    // MARK: - Catch-up, Sheets & Collaboration

    public var isCatchUpExpanded: Bool = true
    public var activeSheet: ThreadSheetAction?
    public var isInspectorVisible: Bool = true
    public var selectedInspectorTab: ThreadInspectorTab = .liveRun
    public var continueNoteText: String = ""
    public private(set) var localNotices: [ThreadTimelineItem] = []
    public private(set) var lastTagNotifiedCount: Int32?

    // MARK: - Inspector Supplemental Data

    public private(set) var projectMembers: [ProjectMemberSummary] = []
    public private(set) var workOrders: [ThreadWorkOrderModel] = []
    public private(set) var adminLocks: [LockState] = []

    /// Lightweight member reference used in the Tag Members sheet and Live Run inspector.
    public struct ProjectMemberSummary: Identifiable, Sendable, Equatable, Hashable {
        public let id: String
        public let name: String

        public init(id: String, name: String) {
            self.id = id
            self.name = name
        }
    }

    // MARK: - Init

    public init(
        threadID: String,
        appStore: AppStore,
        cacheDatabase: GuildCacheDatabase? = nil,
        service: (any ThreadServiceClient)? = nil,
        locale: GuildLocale = .en,
        coalesceIntervalMs: UInt64 = 16,
        timeZone: TimeZone = .current,
        onOpenThread: ((String) -> Void)? = nil
    ) {
        self.threadID = threadID
        self.appStore = appStore
        self.cacheDatabase = cacheDatabase
        self.outboxStore = cacheDatabase.map { GuildOutboxStore(database: $0) }
        self.locale = locale
        self.coalesceIntervalMs = coalesceIntervalMs
        self.timeZone = timeZone
        self.onOpenThread = onOpenThread

        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCThreadServiceClient(rpc: rpc)
        } else {
            self.service = FakeThreadServiceClient(memberID: appStore.currentMember?.id ?? "mem_local")
        }

        let initial = appStore.threadStore.state(for: threadID)
        self.threadState = initial
        self.timelineItems = ThreadPresentation.buildTimelineItems(
            state: initial,
            pendingOutbox: [],
            localNotices: [],
            window: appStore.hubStatusStore.hubState.status?.window,
            locale: locale,
            nowMs: appStore.clock.nowMs(),
            timeZone: timeZone
        )
    }

    // MARK: - Connectivity & Role Helpers

    public var currentMemberID: String {
        appStore.currentMember?.id ?? ""
    }

    public var isOnline: Bool {
        if let override = isOfflineOverride {
            return !override
        }
        switch appStore.hubStatusStore.connectionState {
        case .connected:
            return true
        case .reconnecting, .revoked:
            return false
        case .connecting:
            return false
        case .disconnected:
            return appStore.streamClient == nil
        }
    }

    public var isPrivateThread: Bool {
        threadState.thread?.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName
    }

    public var isInterrupted: Bool {
        if threadState.interrupted != nil { return true }
        if threadState.thread?.status == Guildhall_V1_ThreadStatus.interrupted.protoEnumName { return true }
        let uncertain = Guildhall_V1_SideEffectState.uncertain.protoEnumName
        return threadState.sideEffects.contains { $0.state == uncertain }
    }

    public var interruptedSummary: ThreadInterruptedSummary {
        let confirmedState = Guildhall_V1_SideEffectState.confirmed.protoEnumName
        let uncertainState = Guildhall_V1_SideEffectState.uncertain.protoEnumName
        let plannedState = Guildhall_V1_SideEffectState.planned.protoEnumName

        let confirmedRecords = threadState.sideEffects.filter { $0.state == confirmedState }
        var uncertainRecords = threadState.sideEffects.filter {
            $0.state == uncertainState || $0.state == plannedState
        }

        let existingIDs = Set(threadState.sideEffects.map(\.id))
        if let inter = threadState.interrupted {
            for rawID in inter.uncertain where !rawID.isEmpty && !existingIDs.contains(rawID) {
                uncertainRecords.append(SideEffectRecord(
                    id: rawID,
                    threadID: threadID,
                    kind: "external.action",
                    target: rawID,
                    state: uncertainState
                ))
            }
        }
        let confirmedLabels = threadState.interrupted?.confirmed ?? []
        return ThreadInterruptedSummary(
            confirmedItems: confirmedRecords,
            confirmedLabels: confirmedLabels,
            uncertainItems: uncertainRecords,
            unresolvedCount: uncertainRecords.count
        )
    }

    public var catchUpSections: CatchUpSectionsModel? {
        guard let card = threadState.catchUp, !card.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            return nil
        }
        return CatchUpSectionsModel.parse(card.text)
    }

    public var activeProject: ProjectRecord? {
        guard let pid = threadState.thread?.projectID, !pid.isEmpty else { return nil }
        return appStore.projectStore.projects.first { $0.id == pid }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    /// Overrides network reachability (used by offline outbox tests and offline simulation).
    /// Transitioning from offline -> online automatically triggers `flushOutboxOnReconnect()`.
    public func setOfflineMode(_ offline: Bool) async {
        let wasOffline = !isOnline
        isOfflineOverride = offline
        if wasOffline && !offline {
            await flushOutboxOnReconnect()
        }
    }

    // MARK: - Fast GRDB Cache Hydration (≤ 300 ms for 10,000 events)

    /// Opens the thread from local GRDB `GuildCacheDatabase` (snapshot + cached events + draft + outbox).
    /// Runs SQLite read, protobuf decoding, O(N) `ThreadReducer.hydrate`, and timeline construction off-main
    /// and publishes once to the main actor.
    @discardableResult
    public func openFromCache() async -> Double {
        let startNs = DispatchTime.now().uptimeNanoseconds
        guard let db = cacheDatabase else {
            lastCacheOpenDurationMs = 0
            return 0
        }

        isLoadingCache = true
        defer { isLoadingCache = false }

        let targetThreadID = threadID
        let topic = StreamTopic.thread(targetThreadID)
        let currentLocale = locale
        let currentWindow = appStore.hubStatusStore.hubState.status?.window
        let currentNowMs = appStore.clock.nowMs()
        let tz = timeZone
        let outbox = outboxStore

        struct CacheHydrationResult: Sendable {
            let state: ThreadState
            let items: [ThreadTimelineItem]
            let eventCount: Int
            let draftText: String?
            let pendingOutbox: [PendingMessageRecord]
        }

        let result: CacheHydrationResult = await Task.detached(priority: .userInitiated) {
            var hydrated = ThreadState(topic: topic)
            var snapshotSeq: Int64 = 0

            if let snapRow = try? db.loadSnapshot(topic: topic) {
                if let protoSnap = try? Guildhall_V1_Snapshot(serializedBytes: snapRow.payload),
                   case .thread = protoSnap.state
                {
                    var frame = Guildhall_V1_ServerFrame()
                    frame.snapshot = protoSnap
                    hydrated = ThreadReducer.reduce(hydrated, frame: frame)
                    snapshotSeq = hydrated.base.lastSeq
                } else if let protoThreadSnap = try? Guildhall_V1_ThreadSnapshot(serializedBytes: snapRow.payload) {
                    var snap = Guildhall_V1_Snapshot()
                    snap.topic = topic
                    snap.seq = snapRow.seq
                    snap.thread = protoThreadSnap
                    var frame = Guildhall_V1_ServerFrame()
                    frame.snapshot = snap
                    hydrated = ThreadReducer.reduce(hydrated, frame: frame)
                    snapshotSeq = hydrated.base.lastSeq
                }
            }

            let rawPayloads = (try? db.loadThreadEventPayloads(threadID: targetThreadID, afterSeq: snapshotSeq)) ?? []
            if !rawPayloads.isEmpty {
                hydrated = ThreadReducer.hydrate(initial: hydrated, serializedEvents: rawPayloads)
            }

            let draftText = (try? db.loadDraft(threadID: targetThreadID))?.text
            let pending = (try? outbox?.listPending(threadID: targetThreadID)) ?? []

            let items = ThreadPresentation.buildTimelineItems(
                state: hydrated,
                pendingOutbox: pending,
                localNotices: [],
                window: currentWindow,
                locale: currentLocale,
                nowMs: currentNowMs,
                timeZone: tz
            )

            return CacheHydrationResult(
                state: hydrated,
                items: items,
                eventCount: rawPayloads.count,
                draftText: draftText,
                pendingOutbox: pending
            )
        }.value

        // Publish hydrated state in one single @MainActor update.
        self.threadState = result.state
        self.pendingOutboxMessages = result.pendingOutbox
        self.cachedEventCountLoaded = result.eventCount
        if let draft = result.draftText, !draft.isEmpty, composerText.isEmpty {
            isRestoringDraft = true
            self.composerText = draft
            self.isDraftSaved = true
            isRestoringDraft = false
        }

        let diff = ThreadTimelineDiffResult.compute(old: self.timelineItems, new: result.items)
        self.timelineItems = result.items
        self.lastTimelineDiff = diff
        self.timelineRevision += 1

        // Seed ReducerActor so subsequent live deltas continue seamlessly from cached lastSeq.
        let actor = ensureReducerActor()
        await actor.seed(topic: topic, state: .thread(result.state))

        let elapsedMs = Double(DispatchTime.now().uptimeNanoseconds - startNs) / 1_000_000.0
        self.lastCacheOpenDurationMs = elapsedMs
        return elapsedMs
    }

    // MARK: - Off-Main Stream Reduction & Display-Frame Coalescing (≤ 1 publish / 16 ms)

    private func ensureReducerActor() -> ReducerActor {
        if let existing = ownedReducerActor {
            return existing
        }
        let targetTopic = StreamTopic.thread(threadID)
        let actor = ReducerActor(coalesceIntervalMs: coalesceIntervalMs) { [weak self] batch in
            guard let self else { return }
            if case .thread(let nextState)? = batch.states[targetTopic] {
                await MainActor.run {
                    self.applyPublishedThreadState(nextState)
                }
            }
        }
        ownedReducerActor = actor
        return actor
    }

    /// Feeds a `ServerFrame` through the off-main `ReducerActor` with 16 ms display-frame coalescing.
    public func ingestStreamFrame(_ frame: Guildhall_V1_ServerFrame) async {
        let actor = ensureReducerActor()
        _ = await actor.reduce(frame: frame)
    }

    /// Immediately flushes any pending coalesced reduction on the background `ReducerActor`.
    public func flushPendingReductions() async {
        await ownedReducerActor?.flushNow()
    }

    /// Returns reduction counts `(total, offMain)` proving frames reduced off the main thread.
    public func reductionMetrics() async -> (total: Int, offMain: Int) {
        guard let actor = ownedReducerActor else { return (0, 0) }
        return await actor.reductionMetrics()
    }

    /// Syncs state pushed by `AppStore`'s central `ReducerActor` into `appStore.threadStore`.
    public func syncFromAppStore() {
        let storeState = appStore.threadStore.state(for: threadID)
        guard storeState != threadState, storeState.base.lastSeq >= threadState.base.lastSeq else {
            return
        }
        applyPublishedThreadState(storeState)
    }

    /// Applies one coalesced `ThreadState` snapshot on `@MainActor`, using an O(1) fast path when
    /// only streaming deltas changed so 3 concurrent streaming threads stay well under 4 ms/frame.
    public func applyPublishedThreadState(_ next: ThreadState) {
        let prev = self.threadState
        self.threadState = next

        let nowNs = DispatchTime.now().uptimeNanoseconds
        uiPublishCount += 1
        publishTimestampsNs.append(nowNs)

        // O(1) fast path: only streaming text/reasoning items changed at the tail of the timeline.
        if canApplyStreamingTailFastPath(prev: prev, next: next) {
            let activeBackend = next.runningTurn?.backend ?? next.lastTurn?.backend ?? next.thread?.backendOverride ?? ""
            let activeProfile = next.runningTurn?.profile ?? next.lastTurn?.profile ?? ""
            let backendLabel = ThreadPresentation.backendDisplayName(activeBackend, locale: locale)
            let isCoder = ThreadPresentation.isCoderDispatch(backend: activeBackend, profile: activeProfile)

            // Replace only `.streamingResponse` entries while preserving the prefix intact.
            var updatedItems = timelineItems
            let firstStreamIdx = updatedItems.firstIndex {
                if case .streamingResponse = $0.kind { return true }
                return false
            }

            if let startIdx = firstStreamIdx,
               updatedItems.count - startIdx == next.streamingItems.count,
               zip(updatedItems[startIdx...], next.streamingItems).allSatisfy({ $0.id == "stream:\($1.id)" })
            {
                var changedIndexes = IndexSet()
                for (offset, streamItem) in next.streamingItems.enumerated() {
                    let rowIdx = startIdx + offset
                    let replacement = ThreadTimelineItem(
                        id: "stream:\(streamItem.id)",
                        seq: nil,
                        kind: .streamingResponse(streamItem, backendLabel: backendLabel, isCoderDispatch: isCoder)
                    )
                    if updatedItems[rowIdx] != replacement {
                        updatedItems[rowIdx] = replacement
                        changedIndexes.insert(rowIdx)
                    }
                }
                self.timelineItems = updatedItems
                self.lastTimelineDiff = ThreadTimelineDiffResult(
                    requiresFullReload: false,
                    removedIndexes: [],
                    insertedIndexes: [],
                    updatedIndexes: changedIndexes
                )
                self.timelineRevision += 1
                return
            }
        }

        rebuildTimelineItems()
    }

    private func canApplyStreamingTailFastPath(prev: ThreadState, next: ThreadState) -> Bool {
        guard !next.streamingItems.isEmpty,
              !prev.streamingItems.isEmpty,
              prev.messages.count == next.messages.count,
              prev.messages.last?.id == next.messages.last?.id,
              prev.messages.last?.text == next.messages.last?.text,
              prev.tools.count == next.tools.count,
              prev.plan.count == next.plan.count,
              prev.decisions.count == next.decisions.count,
              prev.approvals.count == next.approvals.count,
              prev.signoffs.count == next.signoffs.count,
              prev.sideEffects.count == next.sideEffects.count,
              prev.waiting == next.waiting,
              prev.interrupted == next.interrupted,
              localNotices.isEmpty,
              pendingOutboxMessages.isEmpty
        else {
            return false
        }
        return true
    }

    public func rebuildTimelineItems() {
        let newItems = ThreadPresentation.buildTimelineItems(
            state: threadState,
            pendingOutbox: pendingOutboxMessages,
            localNotices: localNotices,
            window: appStore.hubStatusStore.hubState.status?.window,
            locale: locale,
            nowMs: appStore.clock.nowMs(),
            timeZone: timeZone
        )
        let diff = ThreadTimelineDiffResult.compute(old: timelineItems, new: newItems)
        self.timelineItems = newItems
        self.lastTimelineDiff = diff
        self.timelineRevision += 1
    }

    // MARK: - Refresh Remote Metadata (Thread Details, Work Orders, Members, Locks)

    public func refreshSupplementalData() async {
        guard isOnline else { return }
        if let resp = try? await service.getThread(threadID: threadID) {
            if resp.hasThread {
                let incoming = ThreadRecord.from(resp.thread)
                if var existing = threadState.thread {
                    if !incoming.projectID.isEmpty { existing.projectID = incoming.projectID }
                    if !incoming.title.isEmpty { existing.title = incoming.title }
                    if !incoming.branch.isEmpty { existing.branch = incoming.branch }
                    if !incoming.repositoryID.isEmpty { existing.repositoryID = incoming.repositoryID }
                    if !incoming.visibility.isEmpty && incoming.visibility != Guildhall_V1_ThreadVisibility.unspecified.protoEnumName {
                        existing.visibility = incoming.visibility
                    }
                    if !incoming.status.isEmpty && incoming.status != Guildhall_V1_ThreadStatus.unspecified.protoEnumName {
                        existing.status = incoming.status
                    }
                    if incoming.budgetCapMicro != nil { existing.budgetCapMicro = incoming.budgetCapMicro }
                    threadState.thread = existing
                } else {
                    threadState.thread = incoming
                }
            }
            if resp.hasCatchUp {
                threadState.catchUp = .from(resp.catchUp)
            }
            if !resp.decisions.isEmpty {
                threadState.decisions = resp.decisions.map { d in
                    DecisionRecord(id: d.id, threadID: d.threadID, messageID: d.messageID, what: d.what, why: d.why, who: d.who, at: d.at)
                }
            }
            rebuildTimelineItems()
        }
        if let seResp = try? await service.listSideEffects(threadID: threadID), !seResp.sideEffects.isEmpty {
            threadState.sideEffects = seResp.sideEffects.map(SideEffectRecord.from)
            rebuildTimelineItems()
        }
        if let projectID = threadState.thread?.projectID, !projectID.isEmpty {
            if let membersResp = try? await service.listProjectMembers(projectID: projectID) {
                self.projectMembers = membersResp.members.map {
                    ProjectMemberSummary(id: $0.member.memberID, name: $0.member.name.isEmpty ? $0.member.memberID : $0.member.name)
                }
            }
            if let backlogResp = try? await service.listBacklogItems(projectID: projectID) {
                self.workOrders = backlogResp.items.map { item in
                    let col = item.hasCard ? item.card.column : "backlog"
                    return ThreadWorkOrderModel(
                        id: item.id,
                        key: item.key.isEmpty ? item.id : item.key,
                        title: item.title,
                        column: col,
                        syncState: item.syncState.protoEnumName,
                        backendLabel: ThreadPresentation.backendDisplayName(threadState.runningTurn?.backend ?? "hermes", locale: locale),
                        isCoderDispatch: col.lowercased().contains("progress") || col.lowercased().contains("build"),
                        updatedAt: item.updatedAt
                    )
                }
            }
        }
        if let locksResp = try? await service.listLocks() {
            let branch = threadState.thread?.branch ?? ""
            self.adminLocks = locksResp.locks
                .filter { branch.isEmpty || $0.resource.contains(branch) || $0.holderThreadID == threadID }
                .map { l in
                    LockState(
                        resource: l.resource,
                        state: "held",
                        holderTurnID: l.holderTurnID,
                        fencingToken: l.fencingToken,
                        waitingTurnID: ""
                    )
                }
        }
    }

    // MARK: - Draft Persistence (GRDB)

    public func persistDraftToCache() {
        guard let db = cacheDatabase else { return }
        let trimmed = composerText
        if trimmed.isEmpty {
            try? db.deleteDraft(threadID: threadID)
            isDraftSaved = false
        } else {
            let rec = ThreadDraftRecord(threadID: threadID, text: trimmed, updatedAt: appStore.clock.nowMs())
            try? db.saveDraft(rec)
            isDraftSaved = true
        }
    }

    public func reloadDraftFromCache() {
        guard let db = cacheDatabase else { return }
        if let rec = try? db.loadDraft(threadID: threadID) {
            isRestoringDraft = true
            composerText = rec.text
            isDraftSaved = !rec.text.isEmpty
            isRestoringDraft = false
        }
    }

    // MARK: - Sending Messages, Steer/Queue, Comments & Offline Outbox FIFO Delivery

    /// Sends the current `composerText` using `composerMode` (`.queue`, `.steer`, or `.comment`).
    @discardableResult
    public func sendComposerMessage() async -> String? {
        let text = composerText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty else { return nil }

        if composerMode == .comment {
            let replyID = replyToMessage?.id ?? ""
            await addComment(text: text, replyToID: replyID)
            clearComposerDraft()
            replyToMessage = nil
            return nil
        }

        let mode = composerMode
        let replyID = replyToMessage?.id ?? ""
        let clientMsgID = await send(text: text, mode: mode, replyToID: replyID)
        clearComposerDraft()
        replyToMessage = nil
        return clientMsgID
    }

    /// Sends or offline-queues a prompt message with a deterministic `client_msg_id`.
    /// Offline messages are persisted in `GuildOutboxStore` and flushed in strict FIFO order exactly once on reconnect.
    @discardableResult
    public func send(
        text: String,
        mode: ThreadComposerMode = .queue,
        replyToID: String = "",
        clientMsgID: String? = nil
    ) async -> String {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        let msgID = clientMsgID ?? GuildUUIDv7.generate()
        guard !trimmed.isEmpty else { return msgID }

        let protoMode = mode.protoMessageMode
        lastError = nil

        // If offline OR earlier offline messages are waiting ahead of us, enqueue in strict FIFO order.
        let hasPendingAhead = !pendingOutboxMessages.isEmpty
        if !isOnline || hasPendingAhead {
            enqueueOffline(clientMsgID: msgID, mode: protoMode.protoEnumName, text: trimmed)
            if isOnline {
                await flushOutboxOnReconnect()
            }
            return msgID
        }

        isSending = true
        defer { isSending = false }

        var req = Guildhall_V1_SendMessageRequest()
        req.thread = threadID
        req.clientMsgID = msgID
        req.text = trimmed
        req.mode = protoMode
        req.replyToID = replyToID

        do {
            let resp = try await service.sendMessage(req)
            if resp.hasMessage {
                applyOptimisticSentMessage(.from(resp.message))
            }
        } catch let err as GuildError where err.reason == .clientMsgID {
            // Already accepted by hub (idempotent).
        } catch {
            // Transient transport/unavailable failure -> persist in outbox with SAME client_msg_id so it sends once on reconnect.
            if outboxStore != nil {
                enqueueOffline(clientMsgID: msgID, mode: protoMode.protoEnumName, text: trimmed)
            }
            lastError = error.localizedDescription
        }
        return msgID
    }

    /// Flushes all pending offline messages in strict FIFO typing order (`OutboxStore.flush`).
    /// Preserves original `client_msg_id` across retries and treats `already_exists/client_msg_id` as delivered.
    @discardableResult
    public func flushOutboxOnReconnect() async -> Int {
        guard let outboxStore, !isFlushingOutbox else { return 0 }
        isFlushingOutbox = true
        defer { isFlushingOutbox = false }

        let svc = self.service
        var deliveredMessages: [MessageRecord] = []
        let collected = LockedMessageBox()

        let sentCount: Int
        do {
            sentCount = try await outboxStore.flush { pending in
                var req = Guildhall_V1_SendMessageRequest()
                req.thread = pending.threadID
                req.clientMsgID = pending.clientMsgID
                req.text = pending.text
                req.mode = Self.parseMessageMode(pending.mode)
                let resp = try await svc.sendMessage(req)
                if resp.hasMessage {
                    collected.append(.from(resp.message))
                }
            }
        } catch {
            lastError = error.localizedDescription
            sentCount = 0
        }

        deliveredMessages = collected.drain()
        for msg in deliveredMessages {
            applyOptimisticSentMessage(msg)
        }
        refreshPendingOutbox()
        return sentCount
    }

    private func enqueueOffline(clientMsgID: String, mode: String, text: String) {
        let now = appStore.clock.nowMs()
        let monotonicTs = max(now, lastOutboxCreatedAtMs + 1)
        lastOutboxCreatedAtMs = monotonicTs
        let record = PendingMessageRecord(
            clientMsgID: clientMsgID,
            threadID: threadID,
            mode: mode,
            text: text,
            createdAt: monotonicTs
        )
        if let outboxStore {
            _ = try? outboxStore.enqueue(record, kind: .message)
            refreshPendingOutbox()
        } else {
            pendingOutboxMessages.append(record)
            rebuildTimelineItems()
        }
    }

    public func refreshPendingOutbox() {
        guard let outboxStore else { return }
        pendingOutboxMessages = (try? outboxStore.listPending(threadID: threadID)) ?? []
        rebuildTimelineItems()
    }

    private func clearComposerDraft() {
        isRestoringDraft = true
        composerText = ""
        isDraftSaved = false
        isRestoringDraft = false
        try? cacheDatabase?.deleteDraft(threadID: threadID)
    }

    private func applyOptimisticSentMessage(_ msg: MessageRecord) {
        if let idx = threadState.messages.firstIndex(where: { $0.id == msg.id }) {
            threadState.messages[idx] = msg
        } else {
            threadState.messages.append(msg)
        }
        if msg.state == Guildhall_V1_MessageState.queued.protoEnumName {
            if let qIdx = threadState.queued.firstIndex(where: { $0.id == msg.id }) {
                threadState.queued[qIdx] = msg
            } else {
                threadState.queued.append(msg)
            }
            let queuedCount = Int32(threadState.queued.count)
            threadState.thread?.queuedMessages = queuedCount
        }
        rebuildTimelineItems()
    }

    private nonisolated static func parseMessageMode(_ raw: String) -> Guildhall_V1_MessageMode {
        if raw == Guildhall_V1_MessageMode.steer.protoEnumName {
            return .steer
        }
        return .queue
    }

    // MARK: - Queued Message Actions & Stop Turn

    public func beginEditingQueuedMessage(_ msg: MessageRecord) {
        editingQueuedMessageID = msg.id
        editingQueuedMessageText = msg.text
    }

    public func cancelEditingQueuedMessage() {
        editingQueuedMessageID = nil
        editingQueuedMessageText = ""
    }

    @discardableResult
    public func saveEditedQueuedMessage(messageID: String, newText: String) async -> Bool {
        let trimmed = newText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return false }
        lastError = nil
        do {
            let resp = try await service.editQueuedMessage(messageID: messageID, text: trimmed)
            let updatedText = resp.hasMessage ? resp.message.text : trimmed
            for i in threadState.queued.indices where threadState.queued[i].id == messageID {
                threadState.queued[i].text = updatedText
            }
            for i in threadState.messages.indices where threadState.messages[i].id == messageID {
                threadState.messages[i].text = updatedText
            }
            if editingQueuedMessageID == messageID {
                editingQueuedMessageID = nil
                editingQueuedMessageText = ""
            }
            rebuildTimelineItems()
            return true
        } catch {
            lastError = error.localizedDescription
            return false
        }
    }

    @discardableResult
    public func withdrawQueuedMessage(messageID: String) async -> Bool {
        lastError = nil
        do {
            _ = try await service.withdrawQueuedMessage(messageID: messageID)
            threadState.queued.removeAll { $0.id == messageID }
            let queuedCount = Int32(threadState.queued.count)
            threadState.thread?.queuedMessages = queuedCount
            for i in threadState.messages.indices where threadState.messages[i].id == messageID {
                threadState.messages[i].state = Guildhall_V1_MessageState.withdrawn.protoEnumName
            }
            if editingQueuedMessageID == messageID {
                editingQueuedMessageID = nil
                editingQueuedMessageText = ""
            }
            rebuildTimelineItems()
            return true
        } catch {
            lastError = error.localizedDescription
            return false
        }
    }

    @discardableResult
    public func stopRunningTurn() async -> Bool {
        guard let turn = threadState.runningTurn else { return false }
        lastError = nil
        do {
            _ = try await service.stopTurn(threadID: threadID, turnID: turn.id)
            return true
        } catch {
            lastError = error.localizedDescription
            return false
        }
    }

    // MARK: - Interrupted Recovery & Uncertain Side-Effect Resolution (Never Auto-Replayed)

    @discardableResult
    public func resolveSideEffect(
        id: String,
        action: Guildhall_V1_SideEffectAction
    ) async -> SideEffectRecord? {
        lastError = nil
        do {
            let resp = try await service.resolveSideEffect(id: id, action: action)
            let resolved: SideEffectRecord
            if resp.hasSideEffect {
                resolved = .from(resp.sideEffect)
            } else {
                resolved = SideEffectRecord(
                    id: id,
                    threadID: threadID,
                    state: action == .discard
                        ? Guildhall_V1_SideEffectState.discarded.protoEnumName
                        : Guildhall_V1_SideEffectState.confirmed.protoEnumName,
                    resolution: action.protoEnumName
                )
            }
            if let idx = threadState.sideEffects.firstIndex(where: { $0.id == id }) {
                var merged = threadState.sideEffects[idx]
                merged.state = resolved.state
                merged.resolution = resolved.resolution
                merged.resolvedBy = resolved.resolvedBy
                merged.updatedAt = resolved.updatedAt
                threadState.sideEffects[idx] = merged
            } else {
                threadState.sideEffects.append(resolved)
            }
            if var inter = threadState.interrupted {
                inter.uncertain.removeAll { $0 == id }
                if action != .discard, !inter.confirmed.contains(id) {
                    inter.confirmed.append(id)
                }
                threadState.interrupted = inter
            }
            rebuildTimelineItems()
            return resolved
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func continueInterruptedThread(note: String? = nil) async -> String? {
        lastError = nil
        let trimmedNote = (note ?? continueNoteText).trimmingCharacters(in: .whitespacesAndNewlines)
        do {
            let resp = try await service.continueThread(threadID: threadID, note: trimmedNote.isEmpty ? nil : trimmedNote)
            threadState.interrupted = nil
            threadState.thread?.status = Guildhall_V1_ThreadStatus.running.protoEnumName
            continueNoteText = ""
            rebuildTimelineItems()
            return resp.turnID
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func restartInterruptedThread() async -> String? {
        lastError = nil
        do {
            let resp = try await service.restartThread(threadID: threadID)
            threadState.interrupted = nil
            threadState.thread?.status = Guildhall_V1_ThreadStatus.running.protoEnumName
            continueNoteText = ""
            rebuildTimelineItems()
            return resp.turnID
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    // MARK: - Collaboration: Catch-Up, Comments, Reactions, Pin Decision, Tag, Branch, Release Sign-Off

    @discardableResult
    public func saveCatchUpCard(text: String) async -> Bool {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return false }
        lastError = nil
        let expectedVersion = threadState.catchUp?.version ?? 0
        do {
            let resp = try await service.editCatchUpCard(threadID: threadID, text: trimmed, expectedVersion: expectedVersion)
            if resp.hasCard {
                threadState.catchUp = .from(resp.card)
            } else {
                threadState.catchUp = CatchUpCardState(
                    threadID: threadID,
                    text: trimmed,
                    updatedAt: appStore.clock.nowMs(),
                    updatedBy: currentMemberID,
                    version: expectedVersion + 1,
                    coversUpToSeq: threadState.base.lastSeq
                )
            }
            activeSheet = nil
            return true
        } catch {
            lastError = error.localizedDescription
            return false
        }
    }

    @discardableResult
    public func addComment(text: String, replyToID: String = "") async -> MessageRecord? {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        lastError = nil
        let cid = GuildUUIDv7.generate()
        do {
            let resp = try await service.addComment(threadID: threadID, clientMsgID: cid, text: trimmed, replyToID: replyToID)
            let msg: MessageRecord
            if resp.hasMessage {
                msg = .from(resp.message)
            } else {
                msg = MessageRecord(
                    id: "cmt_\(cid)",
                    threadID: threadID,
                    seq: threadState.base.lastSeq + 1,
                    senderID: currentMemberID,
                    clientMsgID: cid,
                    kind: Guildhall_V1_MessageKind.comment.protoEnumName,
                    state: Guildhall_V1_MessageState.posted.protoEnumName,
                    text: trimmed,
                    createdAt: appStore.clock.nowMs(),
                    replyToID: replyToID
                )
            }
            if let idx = threadState.messages.firstIndex(where: { $0.id == msg.id }) {
                threadState.messages[idx] = msg
            } else {
                threadState.messages.append(msg)
            }
            activeSheet = nil
            rebuildTimelineItems()
            return msg
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func toggleReaction(messageID: String, emoji: String) async -> [ReactionState]? {
        lastError = nil
        let existingMsg = threadState.messages.first { $0.id == messageID }
        let alreadyReacted = existingMsg?.reactions.first(where: { $0.emoji == emoji })?.memberIDs.contains(currentMemberID) ?? false
        do {
            let resp = try await service.react(messageID: messageID, emoji: emoji, remove: alreadyReacted)
            let updated = resp.reactions.map(ReactionState.from)
            if let idx = threadState.messages.firstIndex(where: { $0.id == messageID }) {
                threadState.messages[idx].reactions = updated
            }
            rebuildTimelineItems()
            return updated
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func pinDecision(messageID: String, what: String, why: String) async -> DecisionRecord? {
        let trimmedWhat = what.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedWhat.isEmpty else { return nil }
        lastError = nil
        do {
            let resp = try await service.pinDecision(threadID: threadID, messageID: messageID, what: trimmedWhat, why: why.trimmingCharacters(in: .whitespacesAndNewlines))
            let rec: DecisionRecord
            if resp.hasDecision {
                let d = resp.decision
                rec = DecisionRecord(id: d.id, threadID: d.threadID, messageID: d.messageID, what: d.what, why: d.why, who: d.who, at: d.at)
            } else {
                rec = DecisionRecord(
                    id: "dec_\(GuildUUIDv7.generate())",
                    threadID: threadID,
                    messageID: messageID,
                    what: trimmedWhat,
                    why: why,
                    who: currentMemberID,
                    at: appStore.clock.nowMs()
                )
            }
            if let idx = threadState.decisions.firstIndex(where: { $0.id == rec.id }) {
                threadState.decisions[idx] = rec
            } else {
                threadState.decisions.append(rec)
            }
            activeSheet = nil
            rebuildTimelineItems()
            return rec
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func tagMembers(memberIDs: [String], all: Bool, messageID: String = "") async -> Int32? {
        guard all || !memberIDs.isEmpty else { return nil }
        lastError = nil
        do {
            let resp = try await service.tagMembers(threadID: threadID, memberIDs: memberIDs, all: all, messageID: messageID)
            lastTagNotifiedCount = resp.notified
            let noticeTitle = MacL10n.string("mac.thread.sheet.tag.notified", locale: locale, args: [String(resp.notified)])
            let notice = ThreadTimelineItem(
                id: "tag-notice:\(GuildUUIDv7.generate())",
                seq: nil,
                kind: .systemNotice(
                    title: noticeTitle,
                    detail: all ? MacL10n.string("mac.thread.sheet.tag.everyone", locale: locale) : memberIDs.joined(separator: ", "),
                    tone: .info,
                    icon: .bell,
                    createdAt: appStore.clock.nowMs()
                )
            )
            localNotices.append(notice)
            activeSheet = nil
            rebuildTimelineItems()
            return resp.notified
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func branchThread(
        fromSeq: Int64,
        title: String,
        visibility: Guildhall_V1_ThreadVisibility = .shared
    ) async -> ThreadRecord? {
        let trimmed = title.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }
        lastError = nil
        do {
            let resp = try await service.branchThread(fromThread: threadID, fromSeq: fromSeq, title: trimmed, visibility: visibility)
            guard resp.hasThread else { return nil }
            let created = ThreadRecord.from(resp.thread)
            appStore.projectStore.upsertThread(created)
            appStore.inboxStore.upsertMyThread(created)
            activeSheet = nil
            onOpenThread?(created.id)
            return created
        } catch {
            lastError = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func signOffRelease(
        requestID: String,
        decision: Guildhall_V1_SignOffDecision,
        note: String = ""
    ) async -> Bool {
        lastError = nil
        do {
            let resp = try await service.signOffRelease(requestID: requestID, decision: decision, note: note)
            if resp.hasRequest {
                let updated = SignOffRequestRecord.from(resp.request)
                if let idx = threadState.signoffs.firstIndex(where: { $0.requestID == requestID }) {
                    threadState.signoffs[idx] = updated
                }
            }
            rebuildTimelineItems()
            return true
        } catch {
            lastError = error.localizedDescription
            return false
        }
    }

    // MARK: - Right Inspector Computed Models (6 Tabs)

    /// Tab 1: Live run formatted waiting text using dynamic `{start}`/`{end}`/`{countdown}` (zero hardcoded 01:00/05:00).
    public func liveRunWaitSummary(locale: GuildLocale, nowMs: Int64? = nil) -> (title: String, detail: String, tone: GuildBadgeTone, icon: GuildIcon)? {
        guard let waiting = threadState.waiting else { return nil }
        return ThreadPresentation.waitNoticeText(
            waiting: waiting,
            window: appStore.hubStatusStore.hubState.status?.window,
            locale: locale,
            nowMs: nowMs ?? appStore.clock.nowMs(),
            timeZone: timeZone
        )
    }

    /// Tab 1: Elapsed active turn duration in human-readable form.
    public func liveRunElapsedText(nowMs: Int64? = nil) -> String? {
        guard let turn = threadState.runningTurn, let started = turn.startedAt, started > 0 else {
            return nil
        }
        let now = nowMs ?? appStore.clock.nowMs()
        let seconds = max(0, (now - started) / 1000)
        if seconds < 60 { return "\(seconds)s" }
        let mins = seconds / 60
        let secs = seconds % 60
        return "\(mins)m \(secs)s"
    }

    /// Tab 2: Branch & lock — combined locks from stream state and admin lock list, plus PR cards.
    public var effectiveLocks: [LockState] {
        var byResource: [String: LockState] = [:]
        for l in adminLocks { byResource[l.resource] = l }
        for l in threadState.locks { byResource[l.resource] = l }
        return byResource.values.sorted { $0.resource < $1.resource }
    }

    public var prCommitCards: [ThreadPRCommitCardModel] {
        timelineItems.compactMap { item in
            if case .prCommitCard(let card) = item.kind { return card }
            return nil
        }
    }

    /// Tab 3: Changed files summary counts.
    public var filesSummaryCounts: (files: Int, additions: Int32, deletions: Int32) {
        let files = threadState.filesChanged
        let adds = files.reduce(Int32(0)) { $0 + $1.additions }
        let dels = files.reduce(Int32(0)) { $0 + $1.deletions }
        return (files.count, adds, dels)
    }

    /// Tab 4: Thread build jobs merged with `appStore.buildQueueStore` (fresher global queue updates win).
    public var threadBuildJobs: [BuildJobRecord] {
        var byID: [String: BuildJobRecord] = [:]
        for j in threadState.jobs { byID[j.id] = j }
        for j in appStore.buildQueueStore.state.jobs where j.threadID == threadID || byID[j.id] != nil {
            byID[j.id] = j
        }
        return byID.values.sorted { lhs, rhs in
            if lhs.enqueuedAt != rhs.enqueuedAt { return lhs.enqueuedAt > rhs.enqueuedAt }
            return lhs.id < rhs.id
        }
    }

    /// Tab 4: Formatted build job rows with dynamic `{start}`/`{end}`/`{countdown}`, route, position, and `eta_at`.
    public func buildJobRows(locale: GuildLocale, nowMs: Int64? = nil) -> [HomeJobRowModel] {
        let now = nowMs ?? appStore.clock.nowMs()
        let window = appStore.hubStatusStore.hubState.status?.window
        let queueManual = appStore.buildQueueStore.state.status?.manualWindow
        let projName = activeProject?.name ?? threadState.thread?.projectID ?? ""
        return threadBuildJobs.map { job in
            BuildJobPresentation.makeRow(
                job: job,
                projectName: projName,
                window: window,
                queueManualWindow: queueManual,
                locale: locale,
                nowMs: now,
                timeZone: timeZone
            )
        }
    }

    /// Dynamic exclusive-window banner for P05 (uses `{start}`, `{end}`, `{countdown}` — zero hardcoded 01:00/05:00).
    public func windowBanner(locale: GuildLocale, nowMs: Int64? = nil) -> HomeWindowBannerModel? {
        let status = appStore.hubStatusStore.hubState.status
        let window = status?.window
        let now = nowMs ?? appStore.clock.nowMs()
        let queueManual = appStore.buildQueueStore.state.status?.manualWindow
        let jobManual = threadBuildJobs.compactMap(\.manualWindow).first

        let isManual = (window?.manual ?? false) || queueManual != nil || jobManual != nil
        let isActive = (window?.active ?? false)
            || window?.state == Guildhall_V1_WindowState.active.protoEnumName
            || isManual
        let hasWindowJob = threadBuildJobs.contains { BuildJobPresentation.isActiveState($0.state) && BuildJobPresentation.isWindowWaiting($0) }
        let hasWindowWaitTurn = threadState.waiting?.reason == "exclusive_window"
            || threadState.waiting?.reason == "heavy_window"
            || threadState.thread?.waitingReason == "exclusive_window"
        let affectsMe = status?.affectsMe.contains(Guildhall_V1_DegradedKind.windowActive.protoEnumName) ?? false

        guard isManual || isActive || hasWindowJob || hasWindowWaitTurn || (affectsMe && appStore.hubStatusStore.shouldShowWindowBanner(nowMs: now)) else {
            return nil
        }

        let startStr = BuildJobPresentation.resolvedWindowStart(window: window, locale: locale, timeZone: timeZone) ?? ""
        let endStr = BuildJobPresentation.resolvedWindowEnd(window: window, locale: locale, timeZone: timeZone) ?? ""
        let targetMs = isActive ? window?.nextEndAt : window?.nextStartAt
        let countdownStr: String = targetMs.map {
            GuildL10n.formatCountdown(remainingSeconds: max(0, ($0 - now) / 1000), locale: locale)
        } ?? ""

        let headline: String
        if isActive {
            if !endStr.isEmpty && !countdownStr.isEmpty {
                headline = MacL10n.string("turn.wait.heavyWindow", locale: locale, args: [endStr, countdownStr])
            } else if !endStr.isEmpty {
                headline = MacL10n.string("window.banner.during", locale: locale, args: [endStr])
            } else {
                headline = MacL10n.string("hub.status.window.title", locale: locale)
            }
        } else if !startStr.isEmpty && !countdownStr.isEmpty {
            headline = MacL10n.string("window.banner.before", locale: locale, args: [startStr, countdownStr])
        } else if !startStr.isEmpty {
            headline = MacL10n.string("job.wait.heavyWindow", locale: locale, args: [startStr])
        } else {
            headline = MacL10n.string("job.wait.heavyManual", locale: locale)
        }

        let startedBy = BuildJobPresentation.manualWindowAttribution(
            jobManual: jobManual,
            queueManual: queueManual,
            window: window,
            locale: locale,
            timeZone: timeZone
        )
        let rangeText: String? = (!startStr.isEmpty && !endStr.isEmpty)
            ? MacL10n.string("mac.home.window.scheduleRange", locale: locale, args: [startStr, endStr])
            : nil
        let cdBadge: String? = !countdownStr.isEmpty
            ? MacL10n.string("mac.home.window.countdownBadge", locale: locale, args: [countdownStr])
            : nil

        return HomeWindowBannerModel(
            isActive: isActive,
            isManual: isManual,
            startTime: startStr,
            endTime: endStr,
            countdownText: countdownStr,
            headlineText: headline,
            scheduleRangeText: rangeText,
            countdownBadgeText: cdBadge,
            startedByAttribution: startedBy,
            tone: isActive ? .warning : .info
        )
    }

    /// Tab 5: Active/recent Hermes Kanban Work Orders (combines project backlog & thread Coder dispatches).
    public var effectiveWorkOrders: [ThreadWorkOrderModel] {
        var result = workOrders
        if result.isEmpty, let projectID = threadState.thread?.projectID,
           let projState = appStore.projectStore.projectStates[StreamTopic.project(projectID)]
        {
            result = projState.backlog.map { item in
                ThreadWorkOrderModel(
                    id: item.id,
                    key: item.key.isEmpty ? item.id : item.key,
                    title: item.title,
                    column: item.card?.column ?? "backlog",
                    syncState: item.syncState,
                    backendLabel: ThreadPresentation.backendDisplayName(threadState.runningTurn?.backend ?? "hermes", locale: locale),
                    isCoderDispatch: (item.card?.column.lowercased().contains("progress") ?? false),
                    updatedAt: item.updatedAt
                )
            }
        }
        // Surface an active Coder dispatch turn as a synthetic Work Order row if none linked yet.
        if let turn = threadState.runningTurn,
           ThreadPresentation.isCoderDispatch(backend: turn.backend, profile: turn.profile),
           !result.contains(where: { $0.id == turn.id })
        {
            result.insert(ThreadWorkOrderModel(
                id: turn.id,
                key: "WO-\(turn.id.suffix(6))",
                title: threadState.thread?.title ?? turn.id,
                column: turn.state.replacingOccurrences(of: "TURN_STATE_", with: "").lowercased(),
                syncState: "",
                backendLabel: ThreadPresentation.backendDisplayName(turn.backend, locale: locale),
                isCoderDispatch: true,
                updatedAt: turn.startedAt ?? appStore.clock.nowMs()
            ), at: 0)
        }
        return result
    }

    /// Tab 6: Linked Feishu thread/topic sync status.
    public var feishuSyncStatus: ThreadFeishuSyncModel {
        if isPrivateThread {
            return ThreadFeishuSyncModel(status: .privateExcluded)
        }
        let groupID = activeProject?.feishuGroupID ?? ""
        let feishuSideEffects = threadState.sideEffects.filter { $0.kind.hasPrefix("feishu.") }
        let failedSE = feishuSideEffects.last { $0.state == Guildhall_V1_SideEffectState.failed.protoEnumName }
        let confirmedSE = feishuSideEffects.last { $0.state == Guildhall_V1_SideEffectState.confirmed.protoEnumName }
        let plannedSE = feishuSideEffects.last { $0.state == Guildhall_V1_SideEffectState.planned.protoEnumName || $0.state == Guildhall_V1_SideEffectState.executing.protoEnumName }

        if let failedSE {
            return ThreadFeishuSyncModel(
                status: .error,
                feishuGroupID: groupID,
                feishuTopicID: failedSE.target,
                lastSyncedAt: failedSE.updatedAt > 0 ? failedSE.updatedAt : nil,
                errorDetail: failedSE.result
            )
        }
        if let plannedSE {
            return ThreadFeishuSyncModel(
                status: .pending,
                feishuGroupID: groupID,
                feishuTopicID: plannedSE.target,
                lastSyncedAt: confirmedSE?.updatedAt
            )
        }
        if !groupID.isEmpty || confirmedSE != nil {
            return ThreadFeishuSyncModel(
                status: .synced,
                feishuGroupID: groupID,
                feishuTopicID: confirmedSE?.target ?? threadID,
                lastSyncedAt: confirmedSE?.updatedAt ?? threadState.thread?.updatedAt
            )
        }
        return ThreadFeishuSyncModel(status: .unlinked)
    }
}

/// Thread-safe accumulator used while flushing outbox records off the main actor.
private final class LockedMessageBox: @unchecked Sendable {
    private let lock = NSLock()
    private var items: [MessageRecord] = []

    func append(_ msg: MessageRecord) {
        lock.lock()
        items.append(msg)
        lock.unlock()
    }

    func drain() -> [MessageRecord] {
        lock.lock()
        let copy = items
        items.removeAll()
        lock.unlock()
        return copy
    }
}
