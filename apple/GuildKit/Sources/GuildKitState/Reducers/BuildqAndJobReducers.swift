// GuildKitState — Pure deterministic reducers for `buildq` and `job:<id>` topics.
// Mirrors `backend/internal/stream/reducers/buildq.go` and `job.go` (ADR 0055).

import Foundation
import GuildKitCore

public struct BuildqState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var jobs: [BuildJobRecord]
    public var status: QueueStatusState?

    public init() {
        self.base = BaseState(topic: "buildq")
        self.jobs = []
        self.status = nil
    }

    enum CodingKeys: String, CodingKey {
        case jobs, status
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(jobs, forKey: .jobs)
        try c.encode(status, forKey: .status)
    }
}

public enum BuildqReducer {
    public static func reduce(_ prev: BuildqState, frame: Guildhall_V1_ServerFrame) -> BuildqState {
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
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .buildq)
            return next
        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func reduceSnapshot(_ prev: BuildqState, snap: Guildhall_V1_Snapshot) -> BuildqState {
        guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .buildq) else {
            var next = prev
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        guard case .buildq(let data)? = snap.state else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        var next = BuildqState()
        next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
        next.jobs = data.jobs.map(BuildJobRecord.from)
        next.status = data.hasStatus ? .from(data.status) : nil
        return next
    }

    private static func countActiveQueuedJobs(_ jobs: [BuildJobRecord]) -> Int32 {
        let queued = Guildhall_V1_JobState.queued.protoEnumName
        let held = Guildhall_V1_JobState.held.protoEnumName
        let preparing = Guildhall_V1_JobState.preparing.protoEnumName
        return Int32(jobs.filter { $0.state == queued || $0.state == held || $0.state == preparing }.count)
    }

    private static func reduceEvent(_ prev: BuildqState, ev: Guildhall_V1_Event) -> BuildqState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .buildq) else {
            return next
        }
        guard let payload = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }

        switch payload {
        case .buildqChanged(let p):
            next.jobs = p.jobs.map(BuildJobRecord.from)
            if p.hasStatus {
                next.status = .from(p.status)
            }
            next.base.lastOutcome = .applied

        case .buildJobRouted(let p):
            if let idx = next.jobs.firstIndex(where: { $0.id == p.jobID }) {
                next.jobs[idx].applyRouted(p)
            }
            next.base.lastOutcome = .applied

        case .buildJobManualWindow(let p):
            var st = next.status ?? QueueStatusState()
            st.manualWindow = p.hasManualWindow ? .from(p.manualWindow) : nil
            next.status = st
            next.base.lastOutcome = .applied

        case .buildJobQueued(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.queued")
            ThreadReducer.upsertJob(&next.jobs, rec)
            var st = next.status ?? QueueStatusState()
            st.length = countActiveQueuedJobs(next.jobs)
            next.status = st
            next.base.lastOutcome = .applied

        case .buildJobPosition(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.position")
            ThreadReducer.upsertJob(&next.jobs, rec)
            var st = next.status ?? QueueStatusState()
            st.length = countActiveQueuedJobs(next.jobs)
            next.status = st
            next.base.lastOutcome = .applied

        case .buildJobStarted(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.started")
            ThreadReducer.upsertJob(&next.jobs, rec)
            var st = next.status ?? QueueStatusState()
            st.runningJobID = rec.id
            st.length = countActiveQueuedJobs(next.jobs)
            next.status = st
            next.base.lastOutcome = .applied

        case .buildJobProgress(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.progress")
            ThreadReducer.upsertJob(&next.jobs, rec)
            next.base.lastOutcome = .applied

        case .buildJobEnded(let p):
            let existing = p.hasJob ? next.jobs.first(where: { $0.id == p.job.id }) : nil
            let rec = BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.ended")
            ThreadReducer.upsertJob(&next.jobs, rec)
            var st = next.status ?? QueueStatusState()
            if st.runningJobID == rec.id {
                st.runningJobID = ""
            }
            st.length = countActiveQueuedJobs(next.jobs)
            next.status = st
            next.base.lastOutcome = .applied

        default:
            next.base.lastOutcome = .unknownEvent
        }

        return next
    }
}

// MARK: - Job Reducer

public struct JobState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var job: BuildJobRecord?
    public var logTailBase64: String
    public var logOffset: Int64
    public var logNextOffset: Int64

    public init(topic: String = "") {
        self.base = BaseState(topic: topic)
        self.job = nil
        self.logTailBase64 = ""
        self.logOffset = 0
        self.logNextOffset = 0
    }

    enum CodingKeys: String, CodingKey {
        case job
        case logTailBase64 = "log_tail_base64"
        case logOffset = "log_offset"
        case logNextOffset = "log_next_offset"
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(job, forKey: .job)
        try c.encode(logTailBase64, forKey: .logTailBase64)
        try c.encode(logOffset, forKey: .logOffset)
        try c.encode(logNextOffset, forKey: .logNextOffset)
    }
}

public enum JobReducer {
    public static func reduce(_ prev: JobState, frame: Guildhall_V1_ServerFrame) -> JobState {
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
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .job)
            return next
        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func reduceSnapshot(_ prev: JobState, snap: Guildhall_V1_Snapshot) -> JobState {
        guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .job) else {
            var next = prev
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        guard case .job(let data)? = snap.state else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        var next = JobState(topic: snap.topic)
        next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
        next.job = data.hasJob ? .from(data.job) : nil
        next.logTailBase64 = data.logTail.base64EncodedString()
        next.logOffset = data.logOffset
        next.logNextOffset = data.logOffset + Int64(data.logTail.count)
        return next
    }

    private static func reduceEvent(_ prev: JobState, ev: Guildhall_V1_Event) -> JobState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .job) else {
            return next
        }
        guard let payload = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }

        switch payload {
        case .jobLog(let p):
            let chunk = p.data
            let offset = p.offset
            var existing = Data(base64Encoded: next.logTailBase64) ?? Data()
            if existing.isEmpty && next.logNextOffset == 0 {
                next.logOffset = offset
                existing.append(chunk)
                next.logNextOffset = offset + Int64(chunk.count)
            } else if offset == next.logNextOffset {
                existing.append(chunk)
                next.logNextOffset = offset + Int64(chunk.count)
            } else if offset < next.logNextOffset {
                let overlap = next.logNextOffset - offset
                if overlap < Int64(chunk.count) {
                    existing.append(chunk.dropFirst(Int(overlap)))
                    next.logNextOffset = offset + Int64(chunk.count)
                }
            } else {
                existing.append(chunk)
                next.logNextOffset = offset + Int64(chunk.count)
            }
            next.logTailBase64 = existing.base64EncodedString()
            next.base.lastOutcome = .applied

        case .buildJobQueued(let p):
            next.job = BuildJobRecord.applying(existing: next.job, payload: p, kind: "build.job.queued")
            next.base.lastOutcome = .applied

        case .buildJobPosition(let p):
            next.job = BuildJobRecord.applying(existing: next.job, payload: p, kind: "build.job.position")
            next.base.lastOutcome = .applied

        case .buildJobStarted(let p):
            next.job = BuildJobRecord.applying(existing: next.job, payload: p, kind: "build.job.started")
            next.base.lastOutcome = .applied

        case .buildJobProgress(let p):
            next.job = BuildJobRecord.applying(existing: next.job, payload: p, kind: "build.job.progress")
            next.base.lastOutcome = .applied

        case .buildJobEnded(let p):
            next.job = BuildJobRecord.applying(existing: next.job, payload: p, kind: "build.job.ended")
            next.base.lastOutcome = .applied

        case .buildJobRouted(let p):
            next.job?.applyRouted(p)
            next.base.lastOutcome = .applied

        default:
            next.base.lastOutcome = .unknownEvent
        }

        return next
    }
}
