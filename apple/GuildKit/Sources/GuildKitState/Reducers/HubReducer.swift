// GuildKitState — Pure deterministic reducer for `hub` topic and connection-wide `HubStatus` frames.
// Mirrors `backend/internal/stream/reducers/hub.go` (ADR 0055).

import Foundation
import GuildKitCore

public struct HubState: TopicState, Sendable, Equatable {
    public var base: BaseState
    public var status: HubStatusState?
    public var headerIndicator: HeaderIndicatorState
    public var openAlerts: [AlertRecord]
    public var onDuty: OnDutyNowState?
    public var nodes: [BuildNodeRecord]
    public var nodesCount: Int32
    public var pendingTwoPerson: [TwoPersonRequestRecord]
    public var guards: [String: HubGuardState]
    public var missedSchedules: [MissedJobRefState]
    public var members: [MemberRecord]
    public var roles: [RoleGrantRecord]
    public var ownershipTransfer: OwnershipTransferRecord?
    public var handovers: [HandoverRecord]
    public var windowSetting: WindowChangedRecord?
    public var storage: StorageStatusRecord?
    public var tests: [TestRecord]
    public var cloudRunners: [CloudRunnerRecord]
    public var settings: [SettingChangedRecord]
    public var clientErrorsCount: Int32
    public var recentPrivacyAcks: [PrivacyAckRecord]
    public var windowsSigningProvider: WindowsSigningProviderRecord?
    public var developerAccounts: [DeveloperAccountRecord]
    public var devinfoRemote: DevinfoRemoteRecord?
    public var checklists: [ChecklistRunRecord]

    public init() {
        self.base = BaseState(topic: "hub")
        self.status = nil
        self.headerIndicator = HeaderIndicatorState()
        self.openAlerts = []
        self.onDuty = nil
        self.nodes = []
        self.nodesCount = 0
        self.pendingTwoPerson = []
        self.guards = [:]
        self.missedSchedules = []
        self.members = []
        self.roles = []
        self.ownershipTransfer = nil
        self.handovers = []
        self.windowSetting = nil
        self.storage = nil
        self.tests = []
        self.cloudRunners = []
        self.settings = []
        self.clientErrorsCount = 0
        self.recentPrivacyAcks = []
        self.windowsSigningProvider = nil
        self.developerAccounts = []
        self.devinfoRemote = nil
        self.checklists = []
    }

    enum CodingKeys: String, CodingKey {
        case status
        case headerIndicator = "header_indicator"
        case openAlerts = "open_alerts"
        case onDuty = "on_duty"
        case nodes
        case nodesCount = "nodes_count"
        case pendingTwoPerson = "pending_two_person"
        case guards
        case missedSchedules = "missed_schedules"
        case members, roles
        case ownershipTransfer = "ownership_transfer"
        case handovers
        case windowSetting = "window_setting"
        case storage, tests
        case cloudRunners = "cloud_runners"
        case settings
        case clientErrorsCount = "client_errors_count"
        case recentPrivacyAcks = "recent_privacy_acks"
        case windowsSigningProvider = "windows_signing_provider"
        case developerAccounts = "developer_accounts"
        case devinfoRemote = "devinfo_remote"
        case checklists
    }

    public func encode(to encoder: any Encoder) throws {
        try base.encode(to: encoder)
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(status, forKey: .status)
        try c.encode(headerIndicator, forKey: .headerIndicator)
        try c.encode(openAlerts, forKey: .openAlerts)
        try c.encode(onDuty, forKey: .onDuty)
        try c.encode(nodes, forKey: .nodes)
        try c.encode(nodesCount, forKey: .nodesCount)
        try c.encode(pendingTwoPerson, forKey: .pendingTwoPerson)
        try c.encode(guards, forKey: .guards)
        try c.encode(missedSchedules, forKey: .missedSchedules)
        try c.encode(members, forKey: .members)
        try c.encode(roles, forKey: .roles)
        try c.encode(ownershipTransfer, forKey: .ownershipTransfer)
        try c.encode(handovers, forKey: .handovers)
        try c.encode(windowSetting, forKey: .windowSetting)
        try c.encode(storage, forKey: .storage)
        try c.encode(tests, forKey: .tests)
        try c.encode(cloudRunners, forKey: .cloudRunners)
        try c.encode(settings, forKey: .settings)
        try c.encode(clientErrorsCount, forKey: .clientErrorsCount)
        try c.encode(recentPrivacyAcks, forKey: .recentPrivacyAcks)
        try c.encode(windowsSigningProvider, forKey: .windowsSigningProvider)
        try c.encode(developerAccounts, forKey: .developerAccounts)
        try c.encode(devinfoRemote, forKey: .devinfoRemote)
        try c.encode(checklists, forKey: .checklists)
    }
}

public enum HubReducer {
    /// Priority order per Dev Plan §2.7 and Master Plan C2 (lower rank wins).
    public static func degradedPriority(_ kind: String) -> Int {
        switch kind {
        case Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName: return 1
        case Guildhall_V1_DegradedKind.onBattery.protoEnumName: return 2
        case Guildhall_V1_DegradedKind.memoryPressure.protoEnumName: return 3
        case Guildhall_V1_DegradedKind.diskLow.protoEnumName: return 4
        case Guildhall_V1_DegradedKind.queuePaused.protoEnumName: return 5
        case Guildhall_V1_DegradedKind.windowActive.protoEnumName: return 6
        default: return 99
        }
    }

    public static func sortDegradedKinds(_ kinds: [String]) -> [String] {
        let unspecified = Guildhall_V1_DegradedKind.unspecified.protoEnumName
        var seen = Set<String>()
        var out: [String] = []
        for k in kinds where !k.isEmpty && k != unspecified && !seen.contains(k) {
            seen.insert(k)
            out.append(k)
        }
        out.sort { a, b in
            let pa = degradedPriority(a)
            let pb = degradedPriority(b)
            if pa != pb { return pa < pb }
            return ReducerProtocol.utf8Less(a, b)
        }
        return out
    }

    /// Canonical global header indicator projection (Dev Plan §2.7, §7.13, Master Plan C2).
    public static func deriveHeaderIndicator(_ status: HubStatusState?) -> HeaderIndicatorState {
        guard let status, !status.degraded.isEmpty else {
            let affects = status.map { sortDegradedKinds($0.affectsMe) } ?? []
            return HeaderIndicatorState(visible: false, primaryKind: "", extraCount: 0, affectsMe: affects)
        }
        let sorted = sortDegradedKinds(status.degraded.map(\.kind))
        guard let first = sorted.first else {
            return HeaderIndicatorState(visible: false, primaryKind: "", extraCount: 0, affectsMe: sortDegradedKinds(status.affectsMe))
        }
        return HeaderIndicatorState(
            visible: true,
            primaryKind: first,
            extraCount: Int32(sorted.count - 1),
            affectsMe: sortDegradedKinds(status.affectsMe)
        )
    }

    public static func reduce(_ prev: HubState, frame: Guildhall_V1_ServerFrame) -> HubState {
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
            ReducerProtocol.applyResyncFrame(base: &next.base, resync: resync, kind: .hub)
            return next
        case .hubStatus(let hs):
            var next = prev
            next.status = .from(hs)
            next.headerIndicator = deriveHeaderIndicator(next.status)
            if let od = next.status?.onDuty {
                next.onDuty = od
            }
            next.base.lastOutcome = .hubStatus
            return next
        default:
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
    }

    private static func reduceSnapshot(_ prev: HubState, snap: Guildhall_V1_Snapshot) -> HubState {
        guard ReducerProtocol.checkTopicMatch(currentTopic: prev.base.topic, incomingTopic: snap.topic, kind: .hub) else {
            var next = prev
            next.base.lastOutcome = .ignoredTopic
            return next
        }
        guard case .hub(let data)? = snap.state else {
            var next = prev
            next.base.lastOutcome = .ignored
            return next
        }
        var next = HubState()
        next.base = ReducerProtocol.resetForSnapshot(topic: snap.topic, seq: snap.seq)
        next.status = data.hasStatus ? .from(data.status) : nil
        next.headerIndicator = deriveHeaderIndicator(next.status)
        next.openAlerts = data.openAlerts.map(AlertRecord.from)
        next.onDuty = data.hasOnDuty ? .from(data.onDuty) : nil
        next.nodes = data.nodes.map(BuildNodeRecord.from)
        next.nodesCount = Int32(next.nodes.count)
        next.pendingTwoPerson = data.pendingTwoPerson.map(TwoPersonRequestRecord.from)
        return next
    }

    private static func recomputeAlertCounts(_ alerts: [AlertRecord]) -> AlertCountsState {
        let resolved = Guildhall_V1_AlertState.resolved.protoEnumName
        let openState = Guildhall_V1_AlertState.open.protoEnumName
        let critical = Guildhall_V1_AlertSeverity.critical.protoEnumName
        let warning = Guildhall_V1_AlertSeverity.warning.protoEnumName
        let info = Guildhall_V1_AlertSeverity.info.protoEnumName
        var c = AlertCountsState()
        for a in alerts where a.state != resolved {
            c.open += 1
            if a.severity == critical { c.critical += 1 }
            else if a.severity == warning { c.warning += 1 }
            else if a.severity == info { c.info += 1 }
            if a.state == openState { c.unacknowledged += 1 }
        }
        return c
    }

    private static func applyAlertCounts(_ s: inout HubState, counts: Guildhall_V1_AlertCounts?) {
        var st = s.status ?? HubStatusState()
        st.alerts = counts.map(AlertCountsState.from) ?? recomputeAlertCounts(s.openAlerts)
        s.status = st
    }

    private static func upsertAlert(_ list: inout [AlertRecord], _ rec: AlertRecord) {
        if let idx = list.firstIndex(where: { $0.id == rec.id }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func upsertTwoPerson(_ list: inout [TwoPersonRequestRecord], _ rec: TwoPersonRequestRecord) {
        if let idx = list.firstIndex(where: { $0.id == rec.id }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func isTwoPersonPending(_ state: String) -> Bool {
        state == Guildhall_V1_TwoPersonState.pending.protoEnumName
            || state == Guildhall_V1_TwoPersonState.soloDelayed.protoEnumName
    }

    private static func upsertMember(_ list: inout [MemberRecord], _ rec: MemberRecord) {
        if let idx = list.firstIndex(where: { $0.id == rec.id }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func upsertTest(_ list: inout [TestRecord], _ p: Guildhall_V1_TestPayload) {
        let rec = TestRecord(
            testID: p.testID,
            kind: p.kind,
            subjectID: p.subjectID,
            result: p.hasResult ? .from(p.result) : nil
        )
        if let idx = list.firstIndex(where: { $0.testID == rec.testID }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func applyHandover(_ s: inout HubState, _ p: Guildhall_V1_HandoverPayload, completed: Bool) {
        let hid = p.handoverID
        let idx: Int
        if let existing = s.handovers.firstIndex(where: { $0.handoverID == hid }) {
            idx = existing
            if !p.memberID.isEmpty { s.handovers[idx].memberID = p.memberID }
            s.handovers[idx].openItems = p.openItems
            if completed { s.handovers[idx].completed = true }
        } else {
            s.handovers.append(HandoverRecord(
                handoverID: hid,
                memberID: p.memberID,
                openItems: p.openItems,
                completed: completed
            ))
            idx = s.handovers.count - 1
        }
        if p.hasItem {
            let rec = HandoverItemRecord.from(p.item)
            if let itemIdx = s.handovers[idx].items.firstIndex(where: { $0.id == rec.id }) {
                s.handovers[idx].items[itemIdx] = rec
            } else {
                s.handovers[idx].items.append(rec)
            }
        }
    }

    private static func upsertDevAccount(_ list: inout [DeveloperAccountRecord], _ rec: DeveloperAccountRecord) {
        if let idx = list.firstIndex(where: { $0.id == rec.id }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func upsertChecklist(_ list: inout [ChecklistRunRecord], _ rec: ChecklistRunRecord) {
        if let idx = list.firstIndex(where: { $0.id == rec.id }) {
            list[idx] = rec
        } else {
            list.append(rec)
        }
    }

    private static func reduceEvent(_ prev: HubState, ev: Guildhall_V1_Event) -> HubState {
        var next = prev
        guard ReducerProtocol.eventGate(base: &next.base, event: ev, kind: .hub) else {
            return next
        }
        guard let payload = ev.payload else {
            next.base.lastOutcome = .unknownEvent
            return next
        }

        switch payload {
        case .hubProfile(let p):
            if p.hasProfile {
                var st = next.status ?? HubStatusState()
                st.profile = .from(p.profile)
                next.status = st
            }
            next.base.lastOutcome = .applied

        case .hubGuard(let p):
            next.guards[p.guard] = HubGuardState(guardName: p.guard, level: p.level, detail: p.detail)
            next.base.lastOutcome = .applied

        case .hubWindow(let p):
            var st = next.status ?? HubStatusState()
            if p.hasWindow {
                st.window = .from(p.window)
            }
            if st.window != nil {
                if !p.manualBy.isEmpty { st.window?.manualBy = p.manualBy }
                if p.hasManualAt { st.window?.manualAt = p.manualAt }
            }
            next.status = st
            next.headerIndicator = deriveHeaderIndicator(next.status)
            next.base.lastOutcome = .applied

        case .nodeState(let p):
            if p.hasNode {
                let rec = BuildNodeRecord.from(p.node)
                if let idx = next.nodes.firstIndex(where: { $0.id == rec.id }) {
                    next.nodes[idx] = rec
                } else {
                    next.nodes.append(rec)
                }
                next.nodesCount = Int32(next.nodes.count)
            }
            next.base.lastOutcome = .applied

        case .nodesChanged(let p):
            next.nodesCount = p.count
            next.base.lastOutcome = .applied

        case .scheduleMissed(let p):
            if p.hasJob {
                let rec = MissedJobRefState(job: p.job.job, dueAt: p.job.dueAt, reason: p.job.reason)
                if let idx = next.missedSchedules.firstIndex(where: { $0.job == rec.job && $0.dueAt == rec.dueAt }) {
                    next.missedSchedules[idx] = rec
                } else {
                    next.missedSchedules.append(rec)
                }
            }
            next.base.lastOutcome = .applied

        case .alertRaised(let p):
            if p.hasAlert { upsertAlert(&next.openAlerts, .from(p.alert)) }
            applyAlertCounts(&next, counts: p.hasOpenCounts ? p.openCounts : nil)
            next.base.lastOutcome = .applied

        case .alertAcked(let p):
            if p.hasAlert { upsertAlert(&next.openAlerts, .from(p.alert)) }
            applyAlertCounts(&next, counts: p.hasOpenCounts ? p.openCounts : nil)
            next.base.lastOutcome = .applied

        case .alertAssigned(let p):
            if p.hasAlert { upsertAlert(&next.openAlerts, .from(p.alert)) }
            applyAlertCounts(&next, counts: p.hasOpenCounts ? p.openCounts : nil)
            next.base.lastOutcome = .applied

        case .alertResolved(let p):
            if p.hasAlert { next.openAlerts.removeAll { $0.id == p.alert.id } }
            applyAlertCounts(&next, counts: p.hasOpenCounts ? p.openCounts : nil)
            next.base.lastOutcome = .applied

        case .alertCleared(let p):
            if p.hasAlert { next.openAlerts.removeAll { $0.id == p.alert.id } }
            applyAlertCounts(&next, counts: p.hasOpenCounts ? p.openCounts : nil)
            next.base.lastOutcome = .applied

        case .ondutyChanged(let p):
            let od: OnDutyNowState? = p.hasOnDuty ? .from(p.onDuty) : nil
            next.onDuty = od
            var st = next.status ?? HubStatusState()
            st.onDuty = od
            next.status = st
            next.base.lastOutcome = .applied

        case .memberProvisioned(let p):
            if p.hasMember { upsertMember(&next.members, .from(p.member)) }
            next.base.lastOutcome = .applied

        case .memberActivated(let p):
            if p.hasMember { upsertMember(&next.members, .from(p.member)) }
            next.base.lastOutcome = .applied

        case .memberDeactivated(let p):
            if p.hasMember { upsertMember(&next.members, .from(p.member)) }
            next.base.lastOutcome = .applied

        case .memberReactivated(let p):
            if p.hasMember { upsertMember(&next.members, .from(p.member)) }
            next.base.lastOutcome = .applied

        case .memberUpdated(let p):
            if p.hasMember { upsertMember(&next.members, .from(p.member)) }
            next.base.lastOutcome = .applied

        case .roleGranted(let p):
            if p.hasGrant {
                let grant = RoleGrantRecord.from(p.grant)
                let key = grant.matchKey
                if let idx = next.roles.firstIndex(where: { $0.matchKey == key }) {
                    next.roles[idx] = grant
                } else {
                    next.roles.append(grant)
                }
                for i in next.members.indices where next.members[i].id == grant.memberID {
                    if let j = next.members[i].roles.firstIndex(where: { $0.matchKey == key }) {
                        next.members[i].roles[j] = grant
                    } else {
                        next.members[i].roles.append(grant)
                    }
                }
            }
            next.base.lastOutcome = .applied

        case .roleRevoked(let p):
            if p.hasGrant {
                let grant = RoleGrantRecord.from(p.grant)
                let key = grant.matchKey
                next.roles.removeAll { $0.matchKey == key }
                for i in next.members.indices where next.members[i].id == grant.memberID {
                    next.members[i].roles.removeAll { $0.matchKey == key }
                }
            }
            next.base.lastOutcome = .applied

        case .ownershipTransferStarted(let p):
            next.ownershipTransfer = p.hasTransfer ? .from(p.transfer) : nil
            next.base.lastOutcome = .applied

        case .ownershipTransferred(let p):
            let tr: OwnershipTransferRecord? = p.hasTransfer ? .from(p.transfer) : nil
            next.ownershipTransfer = tr
            if let tr {
                for i in next.members.indices {
                    if tr.to?.memberID == next.members[i].id {
                        next.members[i].isOwner = true
                    } else if tr.from?.memberID == next.members[i].id {
                        next.members[i].isOwner = false
                    }
                }
            }
            next.base.lastOutcome = .applied

        case .handoverStarted(let p):
            applyHandover(&next, p, completed: false)
            next.base.lastOutcome = .applied

        case .handoverItemResolved(let p):
            applyHandover(&next, p, completed: false)
            next.base.lastOutcome = .applied

        case .handoverCompleted(let p):
            applyHandover(&next, p, completed: true)
            next.base.lastOutcome = .applied

        case .twopersonRequested(let p):
            if p.hasRequest { upsertTwoPerson(&next.pendingTwoPerson, .from(p.request)) }
            next.base.lastOutcome = .applied

        case .twopersonConfirmed(let p):
            if p.hasRequest {
                let rec = TwoPersonRequestRecord.from(p.request)
                if isTwoPersonPending(rec.state) {
                    upsertTwoPerson(&next.pendingTwoPerson, rec)
                } else {
                    next.pendingTwoPerson.removeAll { $0.id == rec.id }
                }
            }
            next.base.lastOutcome = .applied

        case .twopersonCancelled(let p):
            if p.hasRequest { next.pendingTwoPerson.removeAll { $0.id == p.request.id } }
            next.base.lastOutcome = .applied

        case .twopersonExpired(let p):
            if p.hasRequest { next.pendingTwoPerson.removeAll { $0.id == p.request.id } }
            next.base.lastOutcome = .applied

        case .windowChanged(let p):
            var wc = WindowChangedRecord(
                setting: nil,
                version: p.version,
                by: p.by,
                derivedTimes: p.derivedTimes
            )
            if p.hasSetting {
                let s = p.setting
                wc.setting = ExclusiveWindowSettingState(
                    enabled: s.enabled,
                    start: s.start,
                    end: s.end,
                    days: s.days,
                    tz: s.tz
                )
                if next.status?.window != nil {
                    next.status?.window?.enabled = s.enabled
                    next.status?.window?.start = s.start
                    next.status?.window?.end = s.end
                    next.status?.window?.days = s.days
                    next.status?.window?.configVersion = p.version
                }
            }
            next.windowSetting = wc
            next.base.lastOutcome = .applied

        case .storageStatus(let p):
            next.storage = StorageStatusRecord(
                archiveStatus: p.archiveStatus.protoEnumName,
                lastPushAt: p.hasLastPushAt ? p.lastPushAt : nil,
                lagSeconds: p.hasLagSeconds ? p.lagSeconds : nil,
                targets: p.targets.map(BackupTargetRecord.from)
            )
            next.base.lastOutcome = .applied

        case .testProgress(let p):
            upsertTest(&next.tests, p)
            next.base.lastOutcome = .applied

        case .testCompleted(let p):
            upsertTest(&next.tests, p)
            next.base.lastOutcome = .applied

        case .cloudrunnerChanged(let p):
            if p.hasRunner {
                let rec = CloudRunnerRecord.from(p.runner)
                if let idx = next.cloudRunners.firstIndex(where: { $0.id == rec.id }) {
                    next.cloudRunners[idx] = rec
                } else {
                    next.cloudRunners.append(rec)
                }
            }
            next.base.lastOutcome = .applied

        case .settingChanged(let p):
            let rec = SettingChangedRecord(
                key: p.key,
                scope: p.scope.protoEnumName,
                oldJSON: p.oldJson,
                newJSON: p.newJson,
                version: p.version,
                by: p.by
            )
            if let idx = next.settings.firstIndex(where: { $0.key == rec.key && $0.scope == rec.scope }) {
                next.settings[idx] = rec
            } else {
                next.settings.append(rec)
            }
            next.base.lastOutcome = .applied

        case .clientErrorsChanged(let p):
            next.clientErrorsCount = p.count
            next.base.lastOutcome = .applied

        case .privacyAcked(let p):
            let rec = PrivacyAckRecord(memberID: p.memberID, version: p.version, client: p.client, deviceID: p.deviceID)
            if let idx = next.recentPrivacyAcks.firstIndex(where: { $0.memberID == rec.memberID }) {
                next.recentPrivacyAcks[idx] = rec
            } else {
                next.recentPrivacyAcks.append(rec)
            }
            next.base.lastOutcome = .applied

        case .signingWindowsProviderChanged(let p):
            if p.hasProvider { next.windowsSigningProvider = .from(p.provider) }
            next.base.lastOutcome = .applied

        case .signingWindowsTest(let p):
            upsertTest(&next.tests, p)
            if next.windowsSigningProvider != nil, p.hasResult {
                next.windowsSigningProvider?.lastTest = .from(p.result)
            }
            next.base.lastOutcome = .applied

        case .developerAccountSaved(let p):
            if p.hasAccount { upsertDevAccount(&next.developerAccounts, .from(p.account)) }
            next.base.lastOutcome = .applied

        case .developerAccountChecked(let p):
            if p.hasAccount { upsertDevAccount(&next.developerAccounts, .from(p.account)) }
            next.base.lastOutcome = .applied

        case .developerAccountConfirmed(let p):
            if p.hasAccount { upsertDevAccount(&next.developerAccounts, .from(p.account)) }
            next.base.lastOutcome = .applied

        case .devinfoRemoteSaved(let p):
            if p.hasRemote { next.devinfoRemote = .from(p.remote) }
            next.base.lastOutcome = .applied

        case .devinfoRemoteTested(let p):
            upsertTest(&next.tests, p)
            if next.devinfoRemote != nil, p.hasResult {
                next.devinfoRemote?.lastTest = .from(p.result)
            }
            next.base.lastOutcome = .applied

        case .devinfoDriftReported(let p):
            if p.hasRemote { next.devinfoRemote = .from(p.remote) }
            next.base.lastOutcome = .applied

        case .checklistStarted(let p):
            if p.hasRun { upsertChecklist(&next.checklists, .from(p.run)) }
            next.base.lastOutcome = .applied

        case .checklistStepUpdated(let p):
            if p.hasRun { upsertChecklist(&next.checklists, .from(p.run)) }
            next.base.lastOutcome = .applied

        case .checklistCompleted(let p):
            if p.hasRun { upsertChecklist(&next.checklists, .from(p.run)) }
            next.base.lastOutcome = .applied

        case .checklistCancelled(let p):
            if p.hasRun { upsertChecklist(&next.checklists, .from(p.run)) }
            next.base.lastOutcome = .applied

        default:
            next.base.lastOutcome = .unknownEvent
        }

        return next
    }
}
