// GuildKitState — Pure deterministic reducer for `me` topic.
// Mirrors `backend/internal/stream/reducers/me.go` (ADR 0055).

import Foundation
import GuildKitCore

public struct MeState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var member: MemberRecord?
    public var notifications: [NotificationRecord]
    public var unread: Int32
    public var myJobs: [BuildJobRecord]
    public var myThreads: [ThreadRecord]
    public var settings: [SettingRecord]
    public var privacy: PrivacyRecord?
    public var signoffCards: [SignOffRequestRecord]
    public var pendingTransfer: OwnershipTransferRecord?
    public var featureFlags: [String: Bool]
    public var routedAlerts: [AlertRoutedRecord]
    public var diagnosticsCount: Int32
    public var needsMemberRefresh: Bool

    public init() {
        self.base = BaseState(topic: "me")
        self.member = nil
        self.notifications = []
        self.unread = 0
        self.myJobs = []
        self.myThreads = []
        self.settings = []
        self.privacy = nil
        self.signoffCards = []
        self.pendingTransfer = nil
        self.featureFlags = [:]
        self.routedAlerts = []
        self.diagnosticsCount = 0
        self.needsMemberRefresh = false
    }

    enum CodingKeys: String, CodingKey {
        case member, notifications, unread
        case myJobs = "my_jobs"
        case myThreads = "my_threads"
        case settings, privacy
        case signoffCards = "signoff_cards"
        case pendingTransfer = "pending_transfer"
        case featureFlags = "feature_flags"
        case routedAlerts = "routed_alerts"
        case diagnosticsCount = "diagnostics_count"
        case needsMemberRefresh = "needs_member_refresh"
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(member, forKey: .member)
        try c.encode(notifications, forKey: .notifications)
        try c.encode(unread, forKey: .unread)
        try c.encode(myJobs, forKey: .myJobs)
        try c.encode(myThreads, forKey: .myThreads)
        try c.encode(settings, forKey: .settings)
        try c.encode(privacy, forKey: .privacy)
        try c.encode(signoffCards, forKey: .signoffCards)
        try c.encode(pendingTransfer, forKey: .pendingTransfer)
        try c.encode(featureFlags, forKey: .featureFlags)
        try c.encode(routedAlerts, forKey: .routedAlerts)
        try c.encode(diagnosticsCount, forKey: .diagnosticsCount)
        try c.encode(needsMemberRefresh, forKey: .needsMemberRefresh)
    }
}

public enum MeReducer {
    public static func reduce(_ prev: MeState, frame: Guildhall_V1_ServerFrame) -> MeState {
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
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .me)
            return next
        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func reduceSnapshot(_ prev: MeState, snap: Guildhall_V1_Snapshot) -> MeState {
        guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .me) else {
            var next = prev
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        guard case .me(let data)? = snap.state else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        var next = MeState()
        next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
        next.member = data.hasMember ? .from(data.member) : nil
        next.notifications = data.notifications.map(NotificationRecord.from)
        next.unread = data.unread
        next.myJobs = data.myJobs.map(BuildJobRecord.from)
        next.settings = data.settings.map(SettingRecord.from)
        next.privacy = data.hasPrivacy ? .from(data.privacy) : nil
        next.signoffCards = data.signoffCards.map(SignOffRequestRecord.from)
        next.pendingTransfer = data.hasPendingTransfer ? .from(data.pendingTransfer) : nil
        return next
    }

    private static func upsertNotification(_ s: inout MeState, _ rec: NotificationRecord) {
        let unreadState = Guildhall_V1_NotificationState.unread.protoEnumName
        if let idx = s.notifications.firstIndex(where: { $0.id == rec.id }) {
            let wasUnread = s.notifications[idx].state == unreadState
            let isUnread = rec.state == unreadState
            s.notifications[idx] = rec
            if wasUnread && !isUnread && s.unread > 0 {
                s.unread -= 1
            } else if !wasUnread && isUnread {
                s.unread += 1
            }
            return
        }
        s.notifications.append(rec)
        if rec.state == unreadState {
            s.unread += 1
        }
    }

    private static func reduceEvent(_ prev: MeState, ev: Guildhall_V1_Event) -> MeState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .me) else {
            return next
        }
        guard let payload = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }

        switch payload {
        case .privacyNoticePublished(let p):
            var priv = next.privacy ?? PrivacyRecord()
            priv.currentVersion = p.version
            priv.needsAck = priv.ackedVersion < priv.currentVersion
            next.privacy = priv
            next.base.lastOutcome = .applied

        case .privacyAcked(let p):
            if next.member == nil || p.memberID.isEmpty || p.memberID == next.member?.id {
                var priv = next.privacy ?? PrivacyRecord()
                if p.version > priv.ackedVersion {
                    priv.ackedVersion = p.version
                }
                priv.needsAck = priv.ackedVersion < priv.currentVersion
                next.privacy = priv
            }
            next.base.lastOutcome = .applied

        case .alertRouted(let p):
            let rec = AlertRoutedRecord(alertID: p.alertID, escalationLevel: p.escalationLevel)
            if let idx = next.routedAlerts.firstIndex(where: { $0.alertID == rec.alertID }) {
                next.routedAlerts[idx] = rec
            } else {
                next.routedAlerts.append(rec)
            }
            next.base.lastOutcome = .applied

        case .diagnosticsChanged(let p):
            next.diagnosticsCount = p.count
            next.base.lastOutcome = .applied

        case .signingCard(let p):
            if p.hasRequest { ThreadReducer.upsertSignOff(&next.signoffCards, .from(p.request)) }
            next.base.lastOutcome = .applied

        case .releaseSignoffRequested(let p):
            if p.hasRequest { ThreadReducer.upsertSignOff(&next.signoffCards, .from(p.request)) }
            next.base.lastOutcome = .applied

        case .releaseSignoffUpdated(let p):
            if p.hasRequest { ThreadReducer.upsertSignOff(&next.signoffCards, .from(p.request)) }
            next.base.lastOutcome = .applied

        case .notificationAdded(let p):
            if p.hasNotification { upsertNotification(&next, .from(p.notification)) }
            next.base.lastOutcome = .applied

        case .notificationUpdated(let p):
            if p.hasNotification { upsertNotification(&next, .from(p.notification)) }
            next.base.lastOutcome = .applied

        case .flagsChanged(let p):
            next.featureFlags = p.flags
            next.base.lastOutcome = .applied

        case .roleGranted(let p):
            if p.hasGrant {
                let grant = RoleGrantRecord.from(p.grant)
                if var member = next.member {
                    let key = grant.matchKey
                    if let idx = member.roles.firstIndex(where: { $0.matchKey == key }) {
                        member.roles[idx] = grant
                    } else {
                        member.roles.append(grant)
                    }
                    next.member = member
                }
                next.needsMemberRefresh = true
            }
            next.base.lastOutcome = .applied

        case .roleRevoked(let p):
            if p.hasGrant {
                let key = RoleGrantRecord.from(p.grant).matchKey
                next.member?.roles.removeAll { $0.matchKey == key }
                next.needsMemberRefresh = true
            }
            next.base.lastOutcome = .applied

        case .ownershipTransferStarted(let p):
            next.pendingTransfer = p.hasTransfer ? .from(p.transfer) : nil
            next.base.lastOutcome = .applied

        case .ownershipTransferred(let p):
            let tr: OwnershipTransferRecord? = p.hasTransfer ? .from(p.transfer) : nil
            next.pendingTransfer = tr
            if let member = next.member, let tr {
                if tr.to?.memberID == member.id {
                    next.member?.isOwner = true
                } else if tr.from?.memberID == member.id {
                    next.member?.isOwner = false
                }
            }
            next.base.lastOutcome = .applied

        case .settingChanged(let sc):
            let scope = sc.scope.protoEnumName
            let at = ev.at
            if let idx = next.settings.firstIndex(where: { $0.key == sc.key && $0.scope == scope }) {
                next.settings[idx].valueJSON = sc.newJson
                next.settings[idx].isSet = true
                next.settings[idx].version = sc.version
                next.settings[idx].updatedBy = sc.by
                next.settings[idx].updatedAt = at
            } else {
                next.settings.append(SettingRecord(
                    key: sc.key,
                    scope: scope,
                    valueJSON: sc.newJson,
                    isSet: true,
                    version: sc.version,
                    updatedBy: sc.by,
                    updatedAt: at
                ))
            }
            next.base.lastOutcome = .applied

        case .buildJobQueued(let p):
            let existing = p.hasJob ? next.myJobs.first(where: { $0.id == p.job.id }) : nil
            ThreadReducer.upsertJob(&next.myJobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.queued"))
            next.base.lastOutcome = .applied

        case .buildJobPosition(let p):
            let existing = p.hasJob ? next.myJobs.first(where: { $0.id == p.job.id }) : nil
            ThreadReducer.upsertJob(&next.myJobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.position"))
            next.base.lastOutcome = .applied

        case .buildJobStarted(let p):
            let existing = p.hasJob ? next.myJobs.first(where: { $0.id == p.job.id }) : nil
            ThreadReducer.upsertJob(&next.myJobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.started"))
            next.base.lastOutcome = .applied

        case .buildJobProgress(let p):
            let existing = p.hasJob ? next.myJobs.first(where: { $0.id == p.job.id }) : nil
            ThreadReducer.upsertJob(&next.myJobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.progress"))
            next.base.lastOutcome = .applied

        case .buildJobEnded(let p):
            let existing = p.hasJob ? next.myJobs.first(where: { $0.id == p.job.id }) : nil
            ThreadReducer.upsertJob(&next.myJobs, BuildJobRecord.applying(existing: existing, payload: p, kind: "build.job.ended"))
            next.base.lastOutcome = .applied

        case .buildJobRouted(let p):
            if let idx = next.myJobs.firstIndex(where: { $0.id == p.jobID }) {
                next.myJobs[idx].applyRouted(p)
            }
            next.base.lastOutcome = .applied

        case .threadUpdated(let p):
            if p.hasThread { ProjectReducer.upsertThread(&next.myThreads, .from(p.thread)) }
            next.base.lastOutcome = .applied

        default:
            next.base.lastOutcome = .unknownEvent
        }

        return next
    }
}
