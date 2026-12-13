// GuildKitState — Stream reducer protocol envelope and shared gating/batch helpers.
// Spec: Dev Plan §2.4, §2.5, §2.7, §18.1; ADR 0055.

import Foundation
import GuildKitCore

/// Deterministic protocol outcome of reducing a single `ServerFrame` (ADR 0055).
public enum Outcome: String, Codable, Sendable, Hashable {
    case none = ""
    case snapshot = "snapshot"
    case applied = "applied"
    case duplicate = "duplicate"
    case gap = "gap"
    case resync = "resync"
    case awaitingResync = "awaiting_resync"
    case unknownEvent = "unknown_event"
    case ephemeral = "ephemeral"
    case hubStatus = "hub_status"
    case ignored = "ignored"
    case ignoredTopic = "ignored_topic"
}

/// Common stream protocol envelope flattened into every topic state's canonical JSON (ADR 0055).
public struct BaseState: Codable, Sendable, Equatable, Hashable {
    public var topic: String
    public var lastSeq: Int64
    public var hasSnapshot: Bool
    public var needsResync: Bool
    public var resyncReason: String
    public var resyncFromSeq: Int64
    public var lastOutcome: Outcome

    public init(
        topic: String = "",
        lastSeq: Int64 = 0,
        hasSnapshot: Bool = false,
        needsResync: Bool = false,
        resyncReason: String = "",
        resyncFromSeq: Int64 = 0,
        lastOutcome: Outcome = .none
    ) {
        self.topic = topic
        self.lastSeq = lastSeq
        self.hasSnapshot = hasSnapshot
        self.needsResync = needsResync
        self.resyncReason = resyncReason
        self.resyncFromSeq = resyncFromSeq
        self.lastOutcome = lastOutcome
    }

    enum CodingKeys: String, CodingKey {
        case topic
        case lastSeq = "last_seq"
        case hasSnapshot = "has_snapshot"
        case needsResync = "needs_resync"
        case resyncReason = "resync_reason"
        case resyncFromSeq = "resync_from_seq"
        case lastOutcome = "last_outcome"
    }
}

/// Implemented by every topic's canonical reducer state.
public protocol TopicState: Sendable, Equatable, Encodable {
    var base: BaseState { get set }
}

internal enum ReducerProtocol {
    static func checkTopicMatch(currentTopic: String, incomingTopic: String, kind: TopicKind) -> Bool {
        guard !incomingTopic.isEmpty,
              let inKind = TopicKind.of(incomingTopic),
              inKind == kind
        else {
            return false
        }
        if currentTopic.isEmpty {
            return true
        }
        return currentTopic == incomingTopic
    }

    /// Evaluates Dev Plan §2.4 sequencing, duplicate, gap, and resync rules for an `Event`.
    static func eventGate(base: inout BaseState, event: Guildhall_V1_Event, kind: TopicKind) -> Bool {
        guard checkTopicMatch(currentTopic: base.topic, incomingTopic: event.topic, kind: kind) else {
            base.lastOutcome = .ignoredTopic
            return false
        }
        let seq = event.seq
        if seq <= 0 {
            base.lastOutcome = .ignored
            return false
        }
        if base.needsResync && base.resyncReason != "gap" {
            base.lastOutcome = .awaitingResync
            return false
        }
        if seq <= base.lastSeq {
            base.lastOutcome = .duplicate
            return false
        }
        if seq != base.lastSeq + 1 {
            base.needsResync = true
            base.resyncReason = "gap"
            base.resyncFromSeq = base.lastSeq
            base.lastOutcome = .gap
            return false
        }
        if base.topic.isEmpty {
            base.topic = event.topic
        }
        base.lastSeq = seq
        base.needsResync = false
        base.resyncReason = ""
        base.resyncFromSeq = 0
        return true
    }

    static func applyResyncFrame(base: inout BaseState, resync: Guildhall_V1_Resync, kind: TopicKind) {
        guard checkTopicMatch(currentTopic: base.topic, incomingTopic: resync.topic, kind: kind) else {
            base.lastOutcome = .ignoredTopic
            return
        }
        if base.topic.isEmpty {
            base.topic = resync.topic
        }
        let reason = resync.reason.isEmpty ? "resync" : resync.reason
        base.needsResync = true
        base.resyncReason = reason
        base.resyncFromSeq = 0
        base.lastOutcome = .resync
    }

    static func resetForSnapshot(topic: String, seq: Int64) -> BaseState {
        BaseState(
            topic: topic,
            lastSeq: seq,
            hasSnapshot: true,
            needsResync: false,
            resyncReason: "",
            resyncFromSeq: 0,
            lastOutcome: .snapshot
        )
    }

    static func reduceBatch<S: TopicState>(
        _ state: S,
        batch: Guildhall_V1_Batch,
        applyOne: (S, Guildhall_V1_Event) -> S
    ) -> S {
        if batch.events.isEmpty {
            var next = state
            next.base.lastOutcome = .ignored
            return next
        }
        var cur = state
        for ev in batch.events {
            cur = applyOne(cur, ev)
            let out = cur.base.lastOutcome
            if out == .gap || out == .awaitingResync {
                break
            }
        }
        return cur
    }

    /// Byte-order lexicographic comparison matching Go `strings.Compare`.
    static func utf8Less(_ a: String, _ b: String) -> Bool {
        a.utf8.lexicographicallyPrecedes(b.utf8)
    }
}

/// Type-erased canonical topic state wrapper for uniform conformance testing and `ReducerActor` dispatch.
public enum AnyTopicState: Sendable, Equatable, Encodable {
    case thread(ThreadState)
    case project(ProjectState)
    case me(MeState)
    case buildq(BuildqState)
    case job(JobState)
    case hub(HubState)
    case team(TeamState)
    case wall(WallState)
    case signing(SigningState)

    public var base: BaseState {
        switch self {
        case .thread(let s): return s.base
        case .project(let s): return s.base
        case .me(let s): return s.base
        case .buildq(let s): return s.base
        case .job(let s): return s.base
        case .hub(let s): return s.base
        case .team(let s): return s.base
        case .wall(let s): return s.base
        case .signing(let s): return s.base
        }
    }

    public static func initial(kind: TopicKind, topic: String) -> AnyTopicState {
        switch kind {
        case .thread: return .thread(ThreadState(topic: topic))
        case .project: return .project(ProjectState(topic: topic))
        case .me: return .me(MeState())
        case .buildq: return .buildq(BuildqState())
        case .job: return .job(JobState(topic: topic))
        case .hub: return .hub(HubState())
        case .team: return .team(TeamState())
        case .wall: return .wall(WallState())
        case .signing: return .signing(SigningState())
        }
    }

    public func reducing(_ frame: Guildhall_V1_ServerFrame) -> AnyTopicState {
        switch self {
        case .thread(let s): return .thread(ThreadReducer.reduce(s, frame: frame))
        case .project(let s): return .project(ProjectReducer.reduce(s, frame: frame))
        case .me(let s): return .me(MeReducer.reduce(s, frame: frame))
        case .buildq(let s): return .buildq(BuildqReducer.reduce(s, frame: frame))
        case .job(let s): return .job(JobReducer.reduce(s, frame: frame))
        case .hub(let s): return .hub(HubReducer.reduce(s, frame: frame))
        case .team(let s): return .team(TeamReducer.reduce(s, frame: frame))
        case .wall(let s): return .wall(WallReducer.reduce(s, frame: frame))
        case .signing(let s): return .signing(SigningReducer.reduce(s, frame: frame))
        }
    }

    public func encode(to encoder: any Encoder) throws {
        switch self {
        case .thread(let s): try s.encode(to: encoder)
        case .project(let s): try s.encode(to: encoder)
        case .me(let s): try s.encode(to: encoder)
        case .buildq(let s): try s.encode(to: encoder)
        case .job(let s): try s.encode(to: encoder)
        case .hub(let s): try s.encode(to: encoder)
        case .team(let s): try s.encode(to: encoder)
        case .wall(let s): try s.encode(to: encoder)
        case .signing(let s): try s.encode(to: encoder)
        }
    }
}
