// GuildKitState — Pure deterministic reducers for `team`, `wall`, and `signing` topics.
// Mirrors `backend/internal/stream/reducers/{team,wall,signing}.go` (ADR 0055).

import Foundation
import GuildKitCore

// MARK: - Team Reducer

public struct TeamState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var date: String
    public var memberIDs: [String]
    public var activeNow: Int32
    public var turnsToday: Int32
    public var jobsToday: Int32
    public var needsRefresh: Bool

    public init() {
        self.base = BaseState(topic: "team")
        self.date = ""
        self.memberIDs = []
        self.activeNow = 0
        self.turnsToday = 0
        self.jobsToday = 0
        self.needsRefresh = false
    }

    enum CodingKeys: String, CodingKey {
        case date
        case memberIDs = "member_ids"
        case activeNow = "active_now"
        case turnsToday = "turns_today"
        case jobsToday = "jobs_today"
        case needsRefresh = "needs_refresh"
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(date, forKey: .date)
        try c.encode(memberIDs, forKey: .memberIDs)
        try c.encode(activeNow, forKey: .activeNow)
        try c.encode(turnsToday, forKey: .turnsToday)
        try c.encode(jobsToday, forKey: .jobsToday)
        try c.encode(needsRefresh, forKey: .needsRefresh)
    }
}

public enum TeamReducer {
    public static func reduce(_ prev: TeamState, frame: Guildhall_V1_ServerFrame) -> TeamState {
        guard let f = frame.frame else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        switch f {
        case .snapshot(let snap):
            guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .team) else {
                var next = prev
                next.base.lastOutcome = .ignoredTopic
                return next
            }
            guard case .team(let data)? = snap.state else {
                var next = prev
                next.base.lastOutcome = .ignored
                return next
            }
            var next = TeamState()
            next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
            next.date = data.date
            next.memberIDs = data.memberIds
            next.activeNow = data.activeNow
            next.turnsToday = data.turnsToday
            next.jobsToday = data.jobsToday
            next.needsRefresh = false
            return next

        case .event(let ev):
            return reduceEvent(prev, ev: ev)

        case .batch(let batch):
            return ReducerProtocol.reduceBatch(prev, batch: batch, applyOne: reduceEvent)

        case .resync(let resync):
            var next = prev
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .team)
            return next

        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func reduceEvent(_ prev: TeamState, ev: Guildhall_V1_Event) -> TeamState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .team) else {
            return next
        }
        guard case .teamChanged(let p)? = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }
        if !p.date.isEmpty {
            next.date = p.date
        }
        next.needsRefresh = true
        next.base.lastOutcome = .applied
        return next
    }
}

// MARK: - Wall Reducer

public struct WallState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var mode: String
    public var scope: String
    public var threads: [WallThreadState]
    public var queue: WallQueueState?
    public var projects: [WallProjectState]
    public var generatedAt: Int64
    public var language: String

    public init() {
        self.base = BaseState(topic: "wall")
        self.mode = ""
        self.scope = ""
        self.threads = []
        self.queue = nil
        self.projects = []
        self.generatedAt = 0
        self.language = ""
    }

    enum CodingKeys: String, CodingKey {
        case mode, scope, threads, queue, projects
        case generatedAt = "generated_at"
        case language
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(mode, forKey: .mode)
        try c.encode(scope, forKey: .scope)
        try c.encode(threads, forKey: .threads)
        try c.encode(queue, forKey: .queue)
        try c.encode(projects, forKey: .projects)
        try c.encode(generatedAt, forKey: .generatedAt)
        try c.encode(language, forKey: .language)
    }
}

public enum WallReducer {
    public static func reduce(_ prev: WallState, frame: Guildhall_V1_ServerFrame) -> WallState {
        guard let f = frame.frame else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        switch f {
        case .snapshot(let snap):
            guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .wall) else {
                var next = prev
                next.base.lastOutcome = .ignoredTopic
                return next
            }
            guard case .wall(let data)? = snap.state else {
                var next = prev
                next.base.lastOutcome = .ignored
                return next
            }
            var next = WallState()
            next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
            applyPayload(&next, data: data)
            return next

        case .event(let ev):
            return reduceEvent(prev, ev: ev)

        case .batch(let batch):
            return ReducerProtocol.reduceBatch(prev, batch: batch, applyOne: reduceEvent)

        case .resync(let resync):
            var next = prev
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .wall)
            return next

        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func applyPayload(_ s: inout WallState, data: Guildhall_V1_WallSnapshot) {
        let mode = data.mode == .unspecified ? Guildhall_V1_WallMode.full : data.mode
        let isFull = mode == .full
        let isAmbient = mode == .ambient

        s.mode = mode.protoEnumName
        s.scope = data.scope
        s.generatedAt = data.generatedAt
        s.language = data.language

        s.threads = data.threads.map { t in
            let recent: [WallLineState] = isFull ? t.recent.map {
                WallLineState(senderName: $0.senderName, text: $0.text, at: $0.at, isAgent: $0.isAgent)
            } : []
            return WallThreadState(
                threadID: t.threadID,
                projectID: t.projectID,
                title: isAmbient ? "" : t.title,
                status: t.status,
                activeMemberNames: t.activeMemberNames,
                recent: recent,
                updatedAt: t.updatedAt
            )
        }

        if data.hasQueue {
            let q = data.queue
            s.queue = WallQueueState(
                length: q.length,
                runningJobID: q.runningJobID,
                runningTitle: q.runningTitle,
                runningRouteLabel: q.runningRouteLabel,
                logTail: isFull ? q.logTail : [],
                heavyWindowStart: q.heavyWindowStart,
                heavyWindowEnd: q.heavyWindowEnd,
                heavyWindowActive: q.heavyWindowActive,
                runNowByName: q.runNowByName,
                runNowAt: q.hasRunNowAt ? q.runNowAt : nil
            )
        } else {
            s.queue = nil
        }

        s.projects = data.projects.map {
            WallProjectState(
                projectID: $0.projectID,
                name: $0.name,
                stage: $0.stage,
                openThreads: $0.openThreads,
                runningTurns: $0.runningTurns
            )
        }
    }

    private static func reduceEvent(_ prev: WallState, ev: Guildhall_V1_Event) -> WallState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .wall) else {
            return next
        }
        guard case .wallUpdated(let data)? = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }
        applyPayload(&next, data: data)
        next.base.lastOutcome = .applied
        return next
    }
}

// MARK: - Signing Reducer

public struct SigningState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var pin: DevinfoPinRecord?
    public var expiries: [CredentialExpiryRecord]
    public var recentEvents: [SigningEventRecord]

    public init() {
        self.base = BaseState(topic: "signing")
        self.pin = nil
        self.expiries = []
        self.recentEvents = []
    }

    enum CodingKeys: String, CodingKey {
        case pin, expiries
        case recentEvents = "recent_events"
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(pin, forKey: .pin)
        try c.encode(expiries, forKey: .expiries)
        try c.encode(recentEvents, forKey: .recentEvents)
    }
}

public enum SigningReducer {
    public static func reduce(_ prev: SigningState, frame: Guildhall_V1_ServerFrame) -> SigningState {
        guard let f = frame.frame else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        switch f {
        case .snapshot(let snap):
            guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .signing) else {
                var next = prev
                next.base.lastOutcome = .ignoredTopic
                return next
            }
            guard case .signing(let data)? = snap.state else {
                var next = prev
                next.base.lastOutcome = .ignored
                return next
            }
            var next = SigningState()
            next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
            next.pin = data.hasPin ? .from(data.pin) : nil
            next.expiries = data.expiries.map(CredentialExpiryRecord.from)
            next.recentEvents = data.recentEvents.map(SigningEventRecord.from)
            return next

        case .event(let ev):
            return reduceEvent(prev, ev: ev)

        case .batch(let batch):
            return ReducerProtocol.reduceBatch(prev, batch: batch, applyOne: reduceEvent)

        case .resync(let resync):
            var next = prev
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .signing)
            return next

        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func reduceEvent(_ prev: SigningState, ev: Guildhall_V1_Event) -> SigningState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .signing) else {
            return next
        }
        guard let payload = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }

        switch payload {
        case .signingEvent(let p):
            if p.hasEvent {
                let rec = SigningEventRecord.from(p.event)
                if let idx = next.recentEvents.firstIndex(where: { $0.id == rec.id }) {
                    next.recentEvents[idx] = rec
                } else {
                    next.recentEvents.append(rec)
                }
            }
            next.base.lastOutcome = .applied

        case .signingExpiryAlert(let p):
            if p.hasCredential {
                let rec = CredentialExpiryRecord.from(p.credential)
                if let idx = next.expiries.firstIndex(where: { $0.id == rec.id }) {
                    next.expiries[idx] = rec
                } else {
                    next.expiries.append(rec)
                }
            }
            next.base.lastOutcome = .applied

        default:
            next.base.lastOutcome = .unknownEvent
        }

        return next
    }
}
