// GuildKitState — Background reducer actor with display-frame coalescing (Dev Plan §2.7, §7.2).

import Foundation
import GuildKitCore

/// Snapshot of dirty topic states flushed at most once per display-frame window (~16 ms).
public struct ReducerBatchUpdate: Sendable {
    public let states: [String: AnyTopicState]
    public let resyncRequests: [(topic: String, fromSeq: Int64)]
    public let welcome: Guildhall_V1_Welcome?

    public init(
        states: [String: AnyTopicState],
        resyncRequests: [(topic: String, fromSeq: Int64)] = [],
        welcome: Guildhall_V1_Welcome? = nil
    ) {
        self.states = states
        self.resyncRequests = resyncRequests
        self.welcome = welcome
    }
}

/// Applies all incoming `ServerFrame`s off the main actor using pure deterministic reducers
/// and coalesces UI updates to at most once per frame interval (Dev Plan §2.7 back-pressure).
public actor ReducerActor {
    public typealias PublishHandler = @Sendable (ReducerBatchUpdate) async -> Void

    private var states: [String: AnyTopicState] = [:]
    private var dirtyTopics: Set<String> = []
    private var pendingResyncs: [String: Int64] = [:]
    private var pendingWelcome: Guildhall_V1_Welcome?
    private let coalesceIntervalNs: UInt64
    private let onPublish: PublishHandler?
    private var flushTask: Task<Void, Never>?
    private var totalReductionCount: Int = 0
    private var offMainReductionCount: Int = 0

    public init(
        coalesceIntervalMs: UInt64 = 16,
        onPublish: PublishHandler? = nil
    ) {
        self.coalesceIntervalNs = coalesceIntervalMs * 1_000_000
        self.onPublish = onPublish
        self.states[StreamTopic.hub] = .hub(HubState())
    }

    public func state(for topic: String) -> AnyTopicState? {
        states[topic]
    }

    /// Seeds a pre-hydrated cached topic state (e.g. from `GuildCacheDatabase`) without triggering a flush.
    public func seed(topic: String, state: AnyTopicState) {
        states[topic] = state
    }

    /// Diagnostics counters verifying off-main reduction (Dev Plan §7.8, §16.7, WP-142).
    public func reductionMetrics() -> (total: Int, offMain: Int) {
        (totalReductionCount, offMainReductionCount)
    }

    public func hubState() -> HubState {
        if case .hub(let h) = states[StreamTopic.hub] {
            return h
        }
        return HubState()
    }

    public func reset() {
        flushTask?.cancel()
        flushTask = nil
        states = [StreamTopic.hub: .hub(HubState())]
        dirtyTopics.removeAll()
        pendingResyncs.removeAll()
        pendingWelcome = nil
        totalReductionCount = 0
        offMainReductionCount = 0
    }

    /// Reduces a single `ServerFrame`, updating topic state and scheduling a coalesced UI flush.
    @discardableResult
    public func reduce(frame: Guildhall_V1_ServerFrame) -> [String] {
        guard let kind = frame.frame else { return [] }
        var touched: [String] = []

        switch kind {
        case .welcome(let w):
            pendingWelcome = w
            if w.hasHubStatus {
                var hsFrame = Guildhall_V1_ServerFrame()
                hsFrame.hubStatus = w.hubStatus
                let updated = applyToTopic(StreamTopic.hub, kind: .hub, frame: hsFrame)
                touched.append(contentsOf: updated)
            }
            if w.hasMember || w.hasPrivacy {
                var meState: MeState
                if case .me(let existing) = states[StreamTopic.me] {
                    meState = existing
                } else {
                    meState = MeState()
                }
                if w.hasMember {
                    meState.member = .from(w.member)
                }
                if w.hasPrivacy {
                    meState.privacy = .from(w.privacy)
                }
                states[StreamTopic.me] = .me(meState)
                dirtyTopics.insert(StreamTopic.me)
                touched.append(StreamTopic.me)
            }

        case .hubStatus:
            touched.append(contentsOf: applyToTopic(StreamTopic.hub, kind: .hub, frame: frame))

        case .snapshot(let snap):
            if let tk = TopicKind.of(snap.topic) {
                touched.append(contentsOf: applyToTopic(snap.topic, kind: tk, frame: frame))
            }

        case .event(let ev):
            if let tk = TopicKind.of(ev.topic) {
                touched.append(contentsOf: applyToTopic(ev.topic, kind: tk, frame: frame))
            }

        case .batch(let batch):
            // Group contiguous events per topic so multi-topic batches reduce cleanly.
            var byTopic: [String: [Guildhall_V1_Event]] = [:]
            var topicOrder: [String] = []
            for ev in batch.events {
                if byTopic[ev.topic] == nil {
                    topicOrder.append(ev.topic)
                }
                byTopic[ev.topic, default: []].append(ev)
            }
            for topic in topicOrder {
                guard let tk = TopicKind.of(topic), let events = byTopic[topic] else { continue }
                var subBatch = Guildhall_V1_Batch()
                subBatch.events = events
                var subFrame = Guildhall_V1_ServerFrame()
                subFrame.batch = subBatch
                touched.append(contentsOf: applyToTopic(topic, kind: tk, frame: subFrame))
            }

        case .resync(let r):
            if let tk = TopicKind.of(r.topic) {
                touched.append(contentsOf: applyToTopic(r.topic, kind: tk, frame: frame))
            }

        case .presenceUpdate(let p):
            if !p.threadID.isEmpty {
                let topic = StreamTopic.thread(p.threadID)
                touched.append(contentsOf: applyToTopic(topic, kind: .thread, frame: frame))
            }

        case .typingUpdate(let t):
            if !t.threadID.isEmpty {
                let topic = StreamTopic.thread(t.threadID)
                touched.append(contentsOf: applyToTopic(topic, kind: .thread, frame: frame))
            }

        case .error, .pong:
            break
        }

        if !dirtyTopics.isEmpty || pendingWelcome != nil || !pendingResyncs.isEmpty {
            scheduleFlush()
        }
        return touched
    }

    /// Immediately flushes all dirty states to the publish handler (useful in tests and shutdown).
    public func flushNow() async {
        flushTask?.cancel()
        flushTask = nil
        await performFlush()
    }

    private func applyToTopic(_ topic: String, kind: TopicKind, frame: Guildhall_V1_ServerFrame) -> [String] {
        totalReductionCount += 1
        if !Self.checkIsMainThread() {
            offMainReductionCount += 1
        }
        let prev = states[topic] ?? AnyTopicState.initial(kind: kind, topic: topic)
        let next = prev.reducing(frame)
        states[topic] = next
        dirtyTopics.insert(topic)
        let outcome = next.base.lastOutcome
        if outcome == .gap || outcome == .resync {
            pendingResyncs[topic] = next.base.resyncFromSeq
        }
        return [topic]
    }

    private nonisolated static func checkIsMainThread() -> Bool {
        Thread.isMainThread
    }

    private func scheduleFlush() {
        guard onPublish != nil else { return }
        if coalesceIntervalNs == 0 {
            let task = Task<Void, Never> { [weak self] in
                await self?.performFlush()
            }
            flushTask = task
            return
        }
        guard flushTask == nil else { return }
        let delay = coalesceIntervalNs
        flushTask = Task<Void, Never> { [weak self] in
            try? await Task.sleep(nanoseconds: delay)
            await self?.performFlush()
        }
    }

    private func performFlush() async {
        flushTask = nil
        guard let onPublish else {
            dirtyTopics.removeAll()
            pendingResyncs.removeAll()
            pendingWelcome = nil
            return
        }
        guard !dirtyTopics.isEmpty || pendingWelcome != nil || !pendingResyncs.isEmpty else {
            return
        }
        var batch: [String: AnyTopicState] = [:]
        for topic in dirtyTopics {
            if let st = states[topic] {
                batch[topic] = st
            }
        }
        let resyncs = pendingResyncs.sorted(by: { $0.key < $1.key }).map { (topic: $0.key, fromSeq: $0.value) }
        let welcome = pendingWelcome
        dirtyTopics.removeAll()
        pendingResyncs.removeAll()
        pendingWelcome = nil

        await onPublish(ReducerBatchUpdate(states: batch, resyncRequests: resyncs, welcome: welcome))
    }
}
