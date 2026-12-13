// GuildKitState — Pure deterministic reducer for `project:<id>` topics.
// Mirrors `backend/internal/stream/reducers/project.go` (ADR 0055).

import Foundation
import GuildKitCore

public struct ProjectState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var project: ProjectRecord?
    public var threads: [ThreadRecord]
    public var backlog: [BacklogItemRecord]
    public var dailyLog: [DailyLogEntryRecord]
    public var metadataOnly: Bool

    public init(topic: String = "") {
        self.base = BaseState(topic: topic)
        self.project = nil
        self.threads = []
        self.backlog = []
        self.dailyLog = []
        self.metadataOnly = false
    }

    enum CodingKeys: String, CodingKey {
        case project, threads, backlog
        case dailyLog = "daily_log"
        case metadataOnly = "metadata_only"
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(project, forKey: .project)
        try c.encode(threads, forKey: .threads)
        try c.encode(backlog, forKey: .backlog)
        try c.encode(dailyLog, forKey: .dailyLog)
        try c.encode(metadataOnly, forKey: .metadataOnly)
    }
}

public enum ProjectReducer {
    public static func reduce(_ prev: ProjectState, frame: Guildhall_V1_ServerFrame) -> ProjectState {
        guard let f = frame.frame else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        switch f {
        case .snapshot(let snap):
            return reduceSnapshot(prev, snap: snap)
        case .event(let ev):
            return reduceEvent(prev, ev: ev)
        case .batch(let batch):
            return ReducerProtocol.reduceBatch(prev, batch: batch, applyOne: reduceEvent)
        case .resync(let resync):
            var next = prev
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .project)
            return next
        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    internal static func upsertThread(_ list: inout [ThreadRecord], _ rec: ThreadRecord) {
        if let idx = list.firstIndex(where: { $0.id == rec.id }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func reduceSnapshot(_ prev: ProjectState, snap: Guildhall_V1_Snapshot) -> ProjectState {
        guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .project) else {
            var next = prev
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        guard case .project(let data)? = snap.state else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        var next = ProjectState(topic: snap.topic)
        next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
        next.project = data.hasProject ? .from(data.project) : nil
        next.metadataOnly = data.metadataOnly
        next.threads = data.threads.map(ThreadRecord.from)
        next.backlog = data.backlog.map(BacklogItemRecord.from)
        next.dailyLog = data.dailyLog.map(DailyLogEntryRecord.from)
        return next
    }

    private static func reduceEvent(_ prev: ProjectState, ev: Guildhall_V1_Event) -> ProjectState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .project) else {
            return next
        }
        guard let payload = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }

        switch payload {
        case .threadUpdated(let p):
            if p.hasThread { upsertThread(&next.threads, .from(p.thread)) }
            next.base.lastOutcome = .applied

        case .threadRenamed(let p):
            if p.hasThread { upsertThread(&next.threads, .from(p.thread)) }
            next.base.lastOutcome = .applied

        case .threadStatus(let p):
            if p.hasThread { upsertThread(&next.threads, .from(p.thread)) }
            next.base.lastOutcome = .applied

        case .threadMovedToProject(let p):
            if p.hasThread {
                let t = ThreadRecord.from(p.thread)
                if let proj = next.project, t.projectID != proj.id {
                    next.threads.removeAll { $0.id == t.id }
                } else {
                    upsertThread(&next.threads, t)
                }
            }
            next.base.lastOutcome = .applied

        case .backlogUpdated(let p):
            if p.hasItem {
                let rec = BacklogItemRecord.from(p.item)
                if let idx = next.backlog.firstIndex(where: { $0.id == rec.id }) {
                    next.backlog[idx] = rec
                } else {
                    next.backlog.append(rec)
                }
            }
            next.base.lastOutcome = .applied

        case .boardCardMoved(let p):
            if p.hasCard {
                let card = BoardCardState.from(p.card)
                if let idx = next.backlog.firstIndex(where: { $0.id == card.backlogItemID }) {
                    next.backlog[idx].card = card
                }
            }
            next.base.lastOutcome = .applied

        case .dailylogAdded(let p):
            if p.hasEntry {
                let rec = DailyLogEntryRecord.from(p.entry)
                if let idx = next.dailyLog.firstIndex(where: { $0.id == rec.id }) {
                    next.dailyLog[idx] = rec
                } else {
                    next.dailyLog.append(rec)
                }
            }
            next.base.lastOutcome = .applied

        default:
            next.base.lastOutcome = .unknownEvent
        }

        return next
    }
}
