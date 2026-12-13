// GuildKitState — Hub, Signing, and Wall canonical record types.
// Mirrors `backend/internal/stream/reducers/types.go` & `hub.go` (ADR 0055).

import Foundation
import GuildKitCore

public struct HubProfileState: Codable, Sendable, Equatable, Hashable {
    public var name: String
    public var memoryBytes: Int64
    public var diskClass: String
    public var forced: Bool
    public var restartNeeded: Bool
    public var displayName: String
    public var displayKey: String
    public var detected: String

    public init(
        name: String = "",
        memoryBytes: Int64 = 0,
        diskClass: String = "",
        forced: Bool = false,
        restartNeeded: Bool = false,
        displayName: String = "",
        displayKey: String = "",
        detected: String = ""
    ) {
        self.name = name
        self.memoryBytes = memoryBytes
        self.diskClass = diskClass
        self.forced = forced
        self.restartNeeded = restartNeeded
        self.displayName = displayName
        self.displayKey = displayKey
        self.detected = detected
    }

    enum CodingKeys: String, CodingKey {
        case name
        case memoryBytes = "memory_bytes"
        case diskClass = "disk_class"
        case forced
        case restartNeeded = "restart_needed"
        case displayName = "display_name"
        case displayKey = "display_key"
        case detected
    }

    public static func from(_ p: Guildhall_V1_HubProfile) -> HubProfileState {
        HubProfileState(
            name: p.name.protoEnumName,
            memoryBytes: p.memoryBytes,
            diskClass: p.diskClass,
            forced: p.forced,
            restartNeeded: p.restartNeeded,
            displayName: p.displayName,
            displayKey: p.displayKey,
            detected: p.detected.protoEnumName
        )
    }
}

public struct DegradedReasonState: Codable, Sendable, Equatable, Hashable {
    public var kind: String
    public var since: Int64
    public var expectedUntil: Int64?
    public var expectedDurationS: Int64?
    public var params: [String: String]

    public init(
        kind: String = "",
        since: Int64 = 0,
        expectedUntil: Int64? = nil,
        expectedDurationS: Int64? = nil,
        params: [String: String] = [:]
    ) {
        self.kind = kind
        self.since = since
        self.expectedUntil = expectedUntil
        self.expectedDurationS = expectedDurationS
        self.params = params
    }

    enum CodingKeys: String, CodingKey {
        case kind, since
        case expectedUntil = "expected_until"
        case expectedDurationS = "expected_duration_s"
        case params
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(kind, forKey: .kind)
        try c.encode(since, forKey: .since)
        try c.encode(expectedUntil, forKey: .expectedUntil)
        try c.encode(expectedDurationS, forKey: .expectedDurationS)
        try c.encode(params, forKey: .params)
    }
}

public struct MemoryStatusState: Codable, Sendable, Equatable, Hashable {
    public var pressure: String
    public var usedBytes: Int64
    public var totalBytes: Int64
    public var swapBytes: Int64
    public var compressedBytes: Int64
    public var swapWritesTodayBytes: Int64

    public init(pressure: String = "", usedBytes: Int64 = 0, totalBytes: Int64 = 0, swapBytes: Int64 = 0, compressedBytes: Int64 = 0, swapWritesTodayBytes: Int64 = 0) {
        self.pressure = pressure
        self.usedBytes = usedBytes
        self.totalBytes = totalBytes
        self.swapBytes = swapBytes
        self.compressedBytes = compressedBytes
        self.swapWritesTodayBytes = swapWritesTodayBytes
    }

    enum CodingKeys: String, CodingKey {
        case pressure
        case usedBytes = "used_bytes"
        case totalBytes = "total_bytes"
        case swapBytes = "swap_bytes"
        case compressedBytes = "compressed_bytes"
        case swapWritesTodayBytes = "swap_writes_today_bytes"
    }
}

public struct DiskStatusState: Codable, Sendable, Equatable, Hashable {
    public var usedPercent: Int32
    public var level: Int32
    public var freeBytes: Int64

    public init(usedPercent: Int32 = 0, level: Int32 = 0, freeBytes: Int64 = 0) {
        self.usedPercent = usedPercent
        self.level = level
        self.freeBytes = freeBytes
    }

    enum CodingKeys: String, CodingKey {
        case usedPercent = "used_percent"
        case level
        case freeBytes = "free_bytes"
    }
}

public struct HubQueueStatusState: Codable, Sendable, Equatable, Hashable {
    public var paused: Bool
    public var pausedBy: String
    public var pausedAt: Int64?
    public var length: Int32
    public var runningJobID: String
    public var runningRoute: String

    public init(paused: Bool = false, pausedBy: String = "", pausedAt: Int64? = nil, length: Int32 = 0, runningJobID: String = "", runningRoute: String = "") {
        self.paused = paused
        self.pausedBy = pausedBy
        self.pausedAt = pausedAt
        self.length = length
        self.runningJobID = runningJobID
        self.runningRoute = runningRoute
    }

    enum CodingKeys: String, CodingKey {
        case paused
        case pausedBy = "paused_by"
        case pausedAt = "paused_at"
        case length
        case runningJobID = "running_job_id"
        case runningRoute = "running_route"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(paused, forKey: .paused)
        try c.encode(pausedBy, forKey: .pausedBy)
        try c.encode(pausedAt, forKey: .pausedAt)
        try c.encode(length, forKey: .length)
        try c.encode(runningJobID, forKey: .runningJobID)
        try c.encode(runningRoute, forKey: .runningRoute)
    }
}

public struct WindowStatusState: Codable, Sendable, Equatable, Hashable {
    public var enabled: Bool
    public var effective: Bool
    public var active: Bool
    public var manual: Bool
    public var manualBy: String
    public var manualAt: Int64?
    public var start: String
    public var end: String
    public var days: [String]
    public var nextStartAt: Int64?
    public var nextEndAt: Int64?
    public var state: String
    public var heavyJobsWaiting: Int32
    public var configVersion: Int64

    public init(
        enabled: Bool = false,
        effective: Bool = false,
        active: Bool = false,
        manual: Bool = false,
        manualBy: String = "",
        manualAt: Int64? = nil,
        start: String = "",
        end: String = "",
        days: [String] = [],
        nextStartAt: Int64? = nil,
        nextEndAt: Int64? = nil,
        state: String = "",
        heavyJobsWaiting: Int32 = 0,
        configVersion: Int64 = 0
    ) {
        self.enabled = enabled
        self.effective = effective
        self.active = active
        self.manual = manual
        self.manualBy = manualBy
        self.manualAt = manualAt
        self.start = start
        self.end = end
        self.days = days
        self.nextStartAt = nextStartAt
        self.nextEndAt = nextEndAt
        self.state = state
        self.heavyJobsWaiting = heavyJobsWaiting
        self.configVersion = configVersion
    }

    enum CodingKeys: String, CodingKey {
        case enabled, effective, active, manual
        case manualBy = "manual_by"
        case manualAt = "manual_at"
        case start, end, days
        case nextStartAt = "next_start_at"
        case nextEndAt = "next_end_at"
        case state
        case heavyJobsWaiting = "heavy_jobs_waiting"
        case configVersion = "config_version"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(enabled, forKey: .enabled)
        try c.encode(effective, forKey: .effective)
        try c.encode(active, forKey: .active)
        try c.encode(manual, forKey: .manual)
        try c.encode(manualBy, forKey: .manualBy)
        try c.encode(manualAt, forKey: .manualAt)
        try c.encode(start, forKey: .start)
        try c.encode(end, forKey: .end)
        try c.encode(days, forKey: .days)
        try c.encode(nextStartAt, forKey: .nextStartAt)
        try c.encode(nextEndAt, forKey: .nextEndAt)
        try c.encode(state, forKey: .state)
        try c.encode(heavyJobsWaiting, forKey: .heavyJobsWaiting)
        try c.encode(configVersion, forKey: .configVersion)
    }

    public static func from(_ w: Guildhall_V1_WindowStatus) -> WindowStatusState {
        WindowStatusState(
            enabled: w.enabled,
            effective: w.effective,
            active: w.active,
            manual: w.manual,
            manualBy: w.manualBy,
            manualAt: w.hasManualAt ? w.manualAt : nil,
            start: w.start,
            end: w.end,
            days: w.days,
            nextStartAt: w.hasNextStartAt ? w.nextStartAt : nil,
            nextEndAt: w.hasNextEndAt ? w.nextEndAt : nil,
            state: w.state.protoEnumName,
            heavyJobsWaiting: w.heavyJobsWaiting,
            configVersion: w.configVersion
        )
    }
}

public struct UpsStatusState: Codable, Sendable, Equatable, Hashable {
    public var present: Bool
    public var onBattery: Bool
    public var percent: Int32
    public var minutesLeft: Int32
    public var state: String

    public init(present: Bool = false, onBattery: Bool = false, percent: Int32 = 0, minutesLeft: Int32 = 0, state: String = "") {
        self.present = present
        self.onBattery = onBattery
        self.percent = percent
        self.minutesLeft = minutesLeft
        self.state = state
    }

    enum CodingKeys: String, CodingKey {
        case present
        case onBattery = "on_battery"
        case percent
        case minutesLeft = "minutes_left"
        case state
    }
}

public struct KillSwitchStatusState: Codable, Sendable, Equatable, Hashable {
    public var on: Bool
    public var scope: String
    public var includeBuildIntake: Bool

    public init(on: Bool = false, scope: String = "", includeBuildIntake: Bool = false) {
        self.on = on
        self.scope = scope
        self.includeBuildIntake = includeBuildIntake
    }

    enum CodingKeys: String, CodingKey {
        case on, scope
        case includeBuildIntake = "include_build_intake"
    }
}

public struct AlertCountsState: Codable, Sendable, Equatable, Hashable {
    public var open: Int32
    public var critical: Int32
    public var warning: Int32
    public var info: Int32
    public var unacknowledged: Int32

    public init(open: Int32 = 0, critical: Int32 = 0, warning: Int32 = 0, info: Int32 = 0, unacknowledged: Int32 = 0) {
        self.open = open
        self.critical = critical
        self.warning = warning
        self.info = info
        self.unacknowledged = unacknowledged
    }

    public static func from(_ c: Guildhall_V1_AlertCounts) -> AlertCountsState {
        AlertCountsState(open: c.open, critical: c.critical, warning: c.warning, info: c.info, unacknowledged: c.unacknowledged)
    }
}

public struct OnDutyPersonState: Codable, Sendable, Equatable, Hashable {
    public var memberID: String
    public var name: String
    public var until: Int64

    public init(memberID: String = "", name: String = "", until: Int64 = 0) {
        self.memberID = memberID
        self.name = name
        self.until = until
    }

    enum CodingKeys: String, CodingKey {
        case memberID = "member_id"
        case name, until
    }
}

public struct OnDutyNowState: Codable, Sendable, Equatable, Hashable {
    public var primary: OnDutyPersonState?
    public var backup: OnDutyPersonState?
    public var rosterConfigured: Bool

    public init(primary: OnDutyPersonState? = nil, backup: OnDutyPersonState? = nil, rosterConfigured: Bool = false) {
        self.primary = primary
        self.backup = backup
        self.rosterConfigured = rosterConfigured
    }

    enum CodingKeys: String, CodingKey {
        case primary, backup
        case rosterConfigured = "roster_configured"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(primary, forKey: .primary)
        try c.encode(backup, forKey: .backup)
        try c.encode(rosterConfigured, forKey: .rosterConfigured)
    }

    public static func from(_ o: Guildhall_V1_OnDutyNow) -> OnDutyNowState {
        OnDutyNowState(
            primary: o.hasPrimary ? OnDutyPersonState(memberID: o.primary.memberID, name: o.primary.name, until: o.primary.until) : nil,
            backup: o.hasBackup ? OnDutyPersonState(memberID: o.backup.memberID, name: o.backup.name, until: o.backup.until) : nil,
            rosterConfigured: o.rosterConfigured
        )
    }
}

public struct HubStatusState: Codable, Sendable, Equatable, Hashable {
    public var sentAt: Int64
    public var degraded: [DegradedReasonState]
    public var affectsMe: [String]
    public var memory: MemoryStatusState?
    public var disk: DiskStatusState?
    public var queue: HubQueueStatusState?
    public var profile: HubProfileState?
    public var window: WindowStatusState?
    public var ups: UpsStatusState?
    public var killSwitch: KillSwitchStatusState?
    public var recovering: Bool
    public var alerts: AlertCountsState?
    public var onDuty: OnDutyNowState?

    public init(
        sentAt: Int64 = 0,
        degraded: [DegradedReasonState] = [],
        affectsMe: [String] = [],
        memory: MemoryStatusState? = nil,
        disk: DiskStatusState? = nil,
        queue: HubQueueStatusState? = nil,
        profile: HubProfileState? = nil,
        window: WindowStatusState? = nil,
        ups: UpsStatusState? = nil,
        killSwitch: KillSwitchStatusState? = nil,
        recovering: Bool = false,
        alerts: AlertCountsState? = nil,
        onDuty: OnDutyNowState? = nil
    ) {
        self.sentAt = sentAt
        self.degraded = degraded
        self.affectsMe = affectsMe
        self.memory = memory
        self.disk = disk
        self.queue = queue
        self.profile = profile
        self.window = window
        self.ups = ups
        self.killSwitch = killSwitch
        self.recovering = recovering
        self.alerts = alerts
        self.onDuty = onDuty
    }

    enum CodingKeys: String, CodingKey {
        case sentAt = "sent_at"
        case degraded
        case affectsMe = "affects_me"
        case memory, disk, queue, profile, window, ups
        case killSwitch = "kill_switch"
        case recovering, alerts
        case onDuty = "on_duty"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(sentAt, forKey: .sentAt)
        try c.encode(degraded, forKey: .degraded)
        try c.encode(affectsMe, forKey: .affectsMe)
        try c.encode(memory, forKey: .memory)
        try c.encode(disk, forKey: .disk)
        try c.encode(queue, forKey: .queue)
        try c.encode(profile, forKey: .profile)
        try c.encode(window, forKey: .window)
        try c.encode(ups, forKey: .ups)
        try c.encode(killSwitch, forKey: .killSwitch)
        try c.encode(recovering, forKey: .recovering)
        try c.encode(alerts, forKey: .alerts)
        try c.encode(onDuty, forKey: .onDuty)
    }

    public static func from(_ hs: Guildhall_V1_HubStatus) -> HubStatusState {
        let degraded = hs.degraded.map {
            DegradedReasonState(
                kind: $0.kind.protoEnumName,
                since: $0.since,
                expectedUntil: $0.hasExpectedUntil ? $0.expectedUntil : nil,
                expectedDurationS: $0.hasExpectedDurationS ? $0.expectedDurationS : nil,
                params: $0.params
            )
        }
        let affects = hs.affectsMe.map(\.protoEnumName)
        return HubStatusState(
            sentAt: hs.sentAt,
            degraded: degraded,
            affectsMe: affects,
            memory: hs.hasMemory ? MemoryStatusState(
                pressure: hs.memory.pressure.protoEnumName,
                usedBytes: hs.memory.usedBytes,
                totalBytes: hs.memory.totalBytes,
                swapBytes: hs.memory.swapBytes,
                compressedBytes: hs.memory.compressedBytes,
                swapWritesTodayBytes: hs.memory.swapWritesTodayBytes
            ) : nil,
            disk: hs.hasDisk ? DiskStatusState(
                usedPercent: hs.disk.usedPercent,
                level: hs.disk.level,
                freeBytes: hs.disk.freeBytes
            ) : nil,
            queue: hs.hasQueue ? HubQueueStatusState(
                paused: hs.queue.paused,
                pausedBy: hs.queue.pausedBy,
                pausedAt: hs.queue.hasPausedAt ? hs.queue.pausedAt : nil,
                length: hs.queue.length,
                runningJobID: hs.queue.runningJobID,
                runningRoute: hs.queue.runningRoute
            ) : nil,
            profile: hs.hasProfile ? .from(hs.profile) : nil,
            window: hs.hasWindow ? .from(hs.window) : nil,
            ups: hs.hasUps ? UpsStatusState(
                present: hs.ups.present,
                onBattery: hs.ups.onBattery,
                percent: hs.ups.percent,
                minutesLeft: hs.ups.minutesLeft,
                state: hs.ups.state.protoEnumName
            ) : nil,
            killSwitch: hs.hasKillSwitch ? KillSwitchStatusState(
                on: hs.killSwitch.on,
                scope: hs.killSwitch.scope,
                includeBuildIntake: hs.killSwitch.includeBuildIntake
            ) : nil,
            recovering: hs.recovering,
            alerts: hs.hasAlerts ? .from(hs.alerts) : nil,
            onDuty: hs.hasOnDuty ? .from(hs.onDuty) : nil
        )
    }
}

public struct HeaderIndicatorState: Codable, Sendable, Equatable, Hashable {
    public var visible: Bool
    public var primaryKind: String
    public var extraCount: Int32
    public var affectsMe: [String]

    public init(visible: Bool = false, primaryKind: String = "", extraCount: Int32 = 0, affectsMe: [String] = []) {
        self.visible = visible
        self.primaryKind = primaryKind
        self.extraCount = extraCount
        self.affectsMe = affectsMe
    }

    enum CodingKeys: String, CodingKey {
        case visible
        case primaryKind = "primary_kind"
        case extraCount = "extra_count"
        case affectsMe = "affects_me"
    }
}

public struct AlertRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var kind: String
    public var severity: String
    public var state: String
    public var source: String
    public var subjectRef: String
    public var titleKey: String
    public var params: [String: String]
    public var createdAt: Int64
    public var lastSeenAt: Int64
    public var count: Int32
    public var routedTo: MemberRefState?
    public var escalationLevel: Int32
    public var assignedTo: MemberRefState?
    public var ackedBy: MemberRefState?
    public var ackedAt: Int64?
    public var resolvedBy: MemberRefState?
    public var resolvedAt: Int64?
    public var note: String
    public var dedupeKey: String

    public init(
        id: String = "",
        kind: String = "",
        severity: String = "",
        state: String = "",
        source: String = "",
        subjectRef: String = "",
        titleKey: String = "",
        params: [String: String] = [:],
        createdAt: Int64 = 0,
        lastSeenAt: Int64 = 0,
        count: Int32 = 0,
        routedTo: MemberRefState? = nil,
        escalationLevel: Int32 = 0,
        assignedTo: MemberRefState? = nil,
        ackedBy: MemberRefState? = nil,
        ackedAt: Int64? = nil,
        resolvedBy: MemberRefState? = nil,
        resolvedAt: Int64? = nil,
        note: String = "",
        dedupeKey: String = ""
    ) {
        self.id = id
        self.kind = kind
        self.severity = severity
        self.state = state
        self.source = source
        self.subjectRef = subjectRef
        self.titleKey = titleKey
        self.params = params
        self.createdAt = createdAt
        self.lastSeenAt = lastSeenAt
        self.count = count
        self.routedTo = routedTo
        self.escalationLevel = escalationLevel
        self.assignedTo = assignedTo
        self.ackedBy = ackedBy
        self.ackedAt = ackedAt
        self.resolvedBy = resolvedBy
        self.resolvedAt = resolvedAt
        self.note = note
        self.dedupeKey = dedupeKey
    }

    enum CodingKeys: String, CodingKey {
        case id, kind, severity, state, source
        case subjectRef = "subject_ref"
        case titleKey = "title_key"
        case params
        case createdAt = "created_at"
        case lastSeenAt = "last_seen_at"
        case count
        case routedTo = "routed_to"
        case escalationLevel = "escalation_level"
        case assignedTo = "assigned_to"
        case ackedBy = "acked_by"
        case ackedAt = "acked_at"
        case resolvedBy = "resolved_by"
        case resolvedAt = "resolved_at"
        case note
        case dedupeKey = "dedupe_key"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(kind, forKey: .kind)
        try c.encode(severity, forKey: .severity)
        try c.encode(state, forKey: .state)
        try c.encode(source, forKey: .source)
        try c.encode(subjectRef, forKey: .subjectRef)
        try c.encode(titleKey, forKey: .titleKey)
        try c.encode(params, forKey: .params)
        try c.encode(createdAt, forKey: .createdAt)
        try c.encode(lastSeenAt, forKey: .lastSeenAt)
        try c.encode(count, forKey: .count)
        try c.encode(routedTo, forKey: .routedTo)
        try c.encode(escalationLevel, forKey: .escalationLevel)
        try c.encode(assignedTo, forKey: .assignedTo)
        try c.encode(ackedBy, forKey: .ackedBy)
        try c.encode(ackedAt, forKey: .ackedAt)
        try c.encode(resolvedBy, forKey: .resolvedBy)
        try c.encode(resolvedAt, forKey: .resolvedAt)
        try c.encode(note, forKey: .note)
        try c.encode(dedupeKey, forKey: .dedupeKey)
    }

    public static func from(_ a: Guildhall_V1_Alert) -> AlertRecord {
        AlertRecord(
            id: a.id,
            kind: a.kind,
            severity: a.severity.protoEnumName,
            state: a.state.protoEnumName,
            source: a.source,
            subjectRef: a.subjectRef,
            titleKey: a.titleKey,
            params: a.params,
            createdAt: a.createdAt,
            lastSeenAt: a.lastSeenAt,
            count: a.count,
            routedTo: a.hasRoutedTo ? .from(a.routedTo) : nil,
            escalationLevel: a.escalationLevel,
            assignedTo: a.hasAssignedTo ? .from(a.assignedTo) : nil,
            ackedBy: a.hasAckedBy ? .from(a.ackedBy) : nil,
            ackedAt: a.hasAckedAt ? a.ackedAt : nil,
            resolvedBy: a.hasResolvedBy ? .from(a.resolvedBy) : nil,
            resolvedAt: a.hasResolvedAt ? a.resolvedAt : nil,
            note: a.note,
            dedupeKey: a.dedupeKey
        )
    }
}

public struct NodeResourcesState: Codable, Sendable, Equatable, Hashable {
    public var cpuCores: Int32
    public var memBytes: Int64
    public var diskFreeBytes: Int64
    public var diskTotalBytes: Int64
    public var load1: Double
    public var nodeTimeMs: Int64

    public init(cpuCores: Int32 = 0, memBytes: Int64 = 0, diskFreeBytes: Int64 = 0, diskTotalBytes: Int64 = 0, load1: Double = 0, nodeTimeMs: Int64 = 0) {
        self.cpuCores = cpuCores
        self.memBytes = memBytes
        self.diskFreeBytes = diskFreeBytes
        self.diskTotalBytes = diskTotalBytes
        self.load1 = load1
        self.nodeTimeMs = nodeTimeMs
    }

    enum CodingKeys: String, CodingKey {
        case cpuCores = "cpu_cores"
        case memBytes = "mem_bytes"
        case diskFreeBytes = "disk_free_bytes"
        case diskTotalBytes = "disk_total_bytes"
        case load1
        case nodeTimeMs = "node_time_ms"
    }
}

public struct NodeCheckState: Codable, Sendable, Equatable, Hashable {
    public var key: String
    public var state: String
    public var detailKey: String
    public var args: [String: String]
    public var at: Int64

    public init(key: String = "", state: String = "", detailKey: String = "", args: [String: String] = [:], at: Int64 = 0) {
        self.key = key
        self.state = state
        self.detailKey = detailKey
        self.args = args
        self.at = at
    }

    enum CodingKeys: String, CodingKey {
        case key, state
        case detailKey = "detail_key"
        case args, at
    }
}

public struct BuildNodeRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var name: String
    public var os: String
    public var arch: String
    public var owner: MemberRefState?
    public var state: String
    public var capabilities: [String]
    public var labels: [String]
    public var pinnedKinds: [String]
    public var trustedSigning: Bool
    public var overflow: Bool
    public var enabled: Bool
    public var resources: NodeResourcesState?
    public var lastSeenAt: Int64?
    public var version: String
    public var certNotAfter: Int64?
    public var runningJobID: String
    public var checks: [NodeCheckState]
    public var setupStep: Int32?
    public var clockSkewMs: Int64?
    public var health: [String]
    public var registeredBy: String
    public var createdAt: Int64
    public var versionRow: Int64

    public init(
        id: String = "",
        name: String = "",
        os: String = "",
        arch: String = "",
        owner: MemberRefState? = nil,
        state: String = "",
        capabilities: [String] = [],
        labels: [String] = [],
        pinnedKinds: [String] = [],
        trustedSigning: Bool = false,
        overflow: Bool = false,
        enabled: Bool = false,
        resources: NodeResourcesState? = nil,
        lastSeenAt: Int64? = nil,
        version: String = "",
        certNotAfter: Int64? = nil,
        runningJobID: String = "",
        checks: [NodeCheckState] = [],
        setupStep: Int32? = nil,
        clockSkewMs: Int64? = nil,
        health: [String] = [],
        registeredBy: String = "",
        createdAt: Int64 = 0,
        versionRow: Int64 = 0
    ) {
        self.id = id
        self.name = name
        self.os = os
        self.arch = arch
        self.owner = owner
        self.state = state
        self.capabilities = capabilities
        self.labels = labels
        self.pinnedKinds = pinnedKinds
        self.trustedSigning = trustedSigning
        self.overflow = overflow
        self.enabled = enabled
        self.resources = resources
        self.lastSeenAt = lastSeenAt
        self.version = version
        self.certNotAfter = certNotAfter
        self.runningJobID = runningJobID
        self.checks = checks
        self.setupStep = setupStep
        self.clockSkewMs = clockSkewMs
        self.health = health
        self.registeredBy = registeredBy
        self.createdAt = createdAt
        self.versionRow = versionRow
    }

    enum CodingKeys: String, CodingKey {
        case id, name, os, arch, owner, state, capabilities, labels
        case pinnedKinds = "pinned_kinds"
        case trustedSigning = "trusted_signing"
        case overflow, enabled, resources
        case lastSeenAt = "last_seen_at"
        case version
        case certNotAfter = "cert_not_after"
        case runningJobID = "running_job_id"
        case checks
        case setupStep = "setup_step"
        case clockSkewMs = "clock_skew_ms"
        case health
        case registeredBy = "registered_by"
        case createdAt = "created_at"
        case versionRow = "version_row"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(name, forKey: .name)
        try c.encode(os, forKey: .os)
        try c.encode(arch, forKey: .arch)
        try c.encode(owner, forKey: .owner)
        try c.encode(state, forKey: .state)
        try c.encode(capabilities, forKey: .capabilities)
        try c.encode(labels, forKey: .labels)
        try c.encode(pinnedKinds, forKey: .pinnedKinds)
        try c.encode(trustedSigning, forKey: .trustedSigning)
        try c.encode(overflow, forKey: .overflow)
        try c.encode(enabled, forKey: .enabled)
        try c.encode(resources, forKey: .resources)
        try c.encode(lastSeenAt, forKey: .lastSeenAt)
        try c.encode(version, forKey: .version)
        try c.encode(certNotAfter, forKey: .certNotAfter)
        try c.encode(runningJobID, forKey: .runningJobID)
        try c.encode(checks, forKey: .checks)
        try c.encode(setupStep, forKey: .setupStep)
        try c.encode(clockSkewMs, forKey: .clockSkewMs)
        try c.encode(health, forKey: .health)
        try c.encode(registeredBy, forKey: .registeredBy)
        try c.encode(createdAt, forKey: .createdAt)
        try c.encode(versionRow, forKey: .versionRow)
    }

    public static func from(_ n: Guildhall_V1_BuildNode) -> BuildNodeRecord {
        BuildNodeRecord(
            id: n.id,
            name: n.name,
            os: n.os.protoEnumName,
            arch: n.arch,
            owner: n.hasOwner ? .from(n.owner) : nil,
            state: n.state.protoEnumName,
            capabilities: n.capabilities,
            labels: n.labels,
            pinnedKinds: n.pinnedKinds.map(\.protoEnumName),
            trustedSigning: n.trustedSigning,
            overflow: n.overflow,
            enabled: n.enabled,
            resources: n.hasResources ? NodeResourcesState(
                cpuCores: n.resources.cpuCores,
                memBytes: n.resources.memBytes,
                diskFreeBytes: n.resources.diskFreeBytes,
                diskTotalBytes: n.resources.diskTotalBytes,
                load1: n.resources.load1,
                nodeTimeMs: n.resources.nodeTimeMs
            ) : nil,
            lastSeenAt: n.hasLastSeenAt ? n.lastSeenAt : nil,
            version: n.version,
            certNotAfter: n.hasCertNotAfter ? n.certNotAfter : nil,
            runningJobID: n.runningJobID,
            checks: n.checks.map {
                NodeCheckState(key: $0.key, state: $0.state.protoEnumName, detailKey: $0.detailKey, args: $0.args, at: $0.at)
            },
            setupStep: n.hasSetupStep ? n.setupStep : nil,
            clockSkewMs: n.hasClockSkewMs ? n.clockSkewMs : nil,
            health: n.health,
            registeredBy: n.registeredBy,
            createdAt: n.createdAt,
            versionRow: n.versionRow
        )
    }
}

public struct TwoPersonRequestRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var action: String
    public var target: String
    public var summary: String
    public var initiator: MemberRefState?
    public var initiatedAt: Int64
    public var expiresAt: Int64
    public var needsSuperAdmin: Bool
    public var state: String
    public var second: MemberRefState?
    public var secondAt: Int64?
    public var soloDueAt: Int64?
    public var result: String

    public init(
        id: String = "",
        action: String = "",
        target: String = "",
        summary: String = "",
        initiator: MemberRefState? = nil,
        initiatedAt: Int64 = 0,
        expiresAt: Int64 = 0,
        needsSuperAdmin: Bool = false,
        state: String = "",
        second: MemberRefState? = nil,
        secondAt: Int64? = nil,
        soloDueAt: Int64? = nil,
        result: String = ""
    ) {
        self.id = id
        self.action = action
        self.target = target
        self.summary = summary
        self.initiator = initiator
        self.initiatedAt = initiatedAt
        self.expiresAt = expiresAt
        self.needsSuperAdmin = needsSuperAdmin
        self.state = state
        self.second = second
        self.secondAt = secondAt
        self.soloDueAt = soloDueAt
        self.result = result
    }

    enum CodingKeys: String, CodingKey {
        case id, action, target, summary, initiator
        case initiatedAt = "initiated_at"
        case expiresAt = "expires_at"
        case needsSuperAdmin = "needs_super_admin"
        case state, second
        case secondAt = "second_at"
        case soloDueAt = "solo_due_at"
        case result
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(action, forKey: .action)
        try c.encode(target, forKey: .target)
        try c.encode(summary, forKey: .summary)
        try c.encode(initiator, forKey: .initiator)
        try c.encode(initiatedAt, forKey: .initiatedAt)
        try c.encode(expiresAt, forKey: .expiresAt)
        try c.encode(needsSuperAdmin, forKey: .needsSuperAdmin)
        try c.encode(state, forKey: .state)
        try c.encode(second, forKey: .second)
        try c.encode(secondAt, forKey: .secondAt)
        try c.encode(soloDueAt, forKey: .soloDueAt)
        try c.encode(result, forKey: .result)
    }

    public static func from(_ tp: Guildhall_V1_TwoPersonRequest) -> TwoPersonRequestRecord {
        TwoPersonRequestRecord(
            id: tp.id,
            action: tp.action.protoEnumName,
            target: tp.target,
            summary: tp.summary,
            initiator: tp.hasInitiator ? .from(tp.initiator) : nil,
            initiatedAt: tp.initiatedAt,
            expiresAt: tp.expiresAt,
            needsSuperAdmin: tp.needsSuperAdmin,
            state: tp.state.protoEnumName,
            second: tp.hasSecond ? .from(tp.second) : nil,
            secondAt: tp.hasSecondAt ? tp.secondAt : nil,
            soloDueAt: tp.hasSoloDueAt ? tp.soloDueAt : nil,
            result: tp.result
        )
    }
}

public struct HubGuardState: Codable, Sendable, Equatable, Hashable {
    public var guardName: String
    public var level: String
    public var detail: String

    public init(guardName: String = "", level: String = "", detail: String = "") {
        self.guardName = guardName
        self.level = level
        self.detail = detail
    }

    enum CodingKeys: String, CodingKey {
        case guardName = "guard"
        case level, detail
    }
}

public struct MissedJobRefState: Codable, Sendable, Equatable, Hashable {
    public var job: String
    public var dueAt: Int64
    public var reason: String

    public init(job: String = "", dueAt: Int64 = 0, reason: String = "") {
        self.job = job
        self.dueAt = dueAt
        self.reason = reason
    }

    enum CodingKeys: String, CodingKey {
        case job
        case dueAt = "due_at"
        case reason
    }
}

public struct HandoverItemRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var handoverID: String
    public var kind: String
    public var ref: String
    public var summary: String
    public var suggestedTo: MemberRefState?
    public var state: String
    public var resolvedTo: MemberRefState?
    public var resolvedBy: String
    public var resolvedAt: Int64?
    public var note: String

    public init(
        id: String = "",
        handoverID: String = "",
        kind: String = "",
        ref: String = "",
        summary: String = "",
        suggestedTo: MemberRefState? = nil,
        state: String = "",
        resolvedTo: MemberRefState? = nil,
        resolvedBy: String = "",
        resolvedAt: Int64? = nil,
        note: String = ""
    ) {
        self.id = id
        self.handoverID = handoverID
        self.kind = kind
        self.ref = ref
        self.summary = summary
        self.suggestedTo = suggestedTo
        self.state = state
        self.resolvedTo = resolvedTo
        self.resolvedBy = resolvedBy
        self.resolvedAt = resolvedAt
        self.note = note
    }

    enum CodingKeys: String, CodingKey {
        case id
        case handoverID = "handover_id"
        case kind, ref, summary
        case suggestedTo = "suggested_to"
        case state
        case resolvedTo = "resolved_to"
        case resolvedBy = "resolved_by"
        case resolvedAt = "resolved_at"
        case note
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(handoverID, forKey: .handoverID)
        try c.encode(kind, forKey: .kind)
        try c.encode(ref, forKey: .ref)
        try c.encode(summary, forKey: .summary)
        try c.encode(suggestedTo, forKey: .suggestedTo)
        try c.encode(state, forKey: .state)
        try c.encode(resolvedTo, forKey: .resolvedTo)
        try c.encode(resolvedBy, forKey: .resolvedBy)
        try c.encode(resolvedAt, forKey: .resolvedAt)
        try c.encode(note, forKey: .note)
    }

    public static func from(_ it: Guildhall_V1_HandoverItem) -> HandoverItemRecord {
        HandoverItemRecord(
            id: it.id,
            handoverID: it.handoverID,
            kind: it.kind.protoEnumName,
            ref: it.ref,
            summary: it.summary,
            suggestedTo: it.hasSuggestedTo ? .from(it.suggestedTo) : nil,
            state: it.state.protoEnumName,
            resolvedTo: it.hasResolvedTo ? .from(it.resolvedTo) : nil,
            resolvedBy: it.resolvedBy,
            resolvedAt: it.hasResolvedAt ? it.resolvedAt : nil,
            note: it.note
        )
    }
}

public struct HandoverRecord: Codable, Sendable, Equatable, Hashable {
    public var handoverID: String
    public var memberID: String
    public var openItems: Int32
    public var completed: Bool
    public var items: [HandoverItemRecord]

    public init(handoverID: String = "", memberID: String = "", openItems: Int32 = 0, completed: Bool = false, items: [HandoverItemRecord] = []) {
        self.handoverID = handoverID
        self.memberID = memberID
        self.openItems = openItems
        self.completed = completed
        self.items = items
    }

    enum CodingKeys: String, CodingKey {
        case handoverID = "handover_id"
        case memberID = "member_id"
        case openItems = "open_items"
        case completed, items
    }
}

public struct ExclusiveWindowSettingState: Codable, Sendable, Equatable, Hashable {
    public var enabled: Bool
    public var start: String
    public var end: String
    public var days: [String]
    public var tz: String

    public init(enabled: Bool = false, start: String = "", end: String = "", days: [String] = [], tz: String = "") {
        self.enabled = enabled
        self.start = start
        self.end = end
        self.days = days
        self.tz = tz
    }
}

public struct WindowChangedRecord: Codable, Sendable, Equatable, Hashable {
    public var setting: ExclusiveWindowSettingState?
    public var version: Int64
    public var by: String
    public var derivedTimes: [String: String]

    public init(setting: ExclusiveWindowSettingState? = nil, version: Int64 = 0, by: String = "", derivedTimes: [String: String] = [:]) {
        self.setting = setting
        self.version = version
        self.by = by
        self.derivedTimes = derivedTimes
    }

    enum CodingKeys: String, CodingKey {
        case setting, version, by
        case derivedTimes = "derived_times"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(setting, forKey: .setting)
        try c.encode(version, forKey: .version)
        try c.encode(by, forKey: .by)
        try c.encode(derivedTimes, forKey: .derivedTimes)
    }
}

public struct TestRecord: Codable, Sendable, Equatable, Hashable {
    public var testID: String
    public var kind: String
    public var subjectID: String
    public var result: TestResultState?

    public init(testID: String = "", kind: String = "", subjectID: String = "", result: TestResultState? = nil) {
        self.testID = testID
        self.kind = kind
        self.subjectID = subjectID
        self.result = result
    }

    enum CodingKeys: String, CodingKey {
        case testID = "test_id"
        case kind
        case subjectID = "subject_id"
        case result
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(testID, forKey: .testID)
        try c.encode(kind, forKey: .kind)
        try c.encode(subjectID, forKey: .subjectID)
        try c.encode(result, forKey: .result)
    }
}

public struct BackupTargetRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var name: String
    public var kind: String
    public var secretSet: Bool
    public var extraRecipients: [String]
    public var enabled: Bool
    public var lastTest: TestResultState?
    public var lastBackupAt: Int64?
    public var lastRestoreTest: TestResultState?
    public var version: Int64

    public init(
        id: String = "",
        name: String = "",
        kind: String = "",
        secretSet: Bool = false,
        extraRecipients: [String] = [],
        enabled: Bool = false,
        lastTest: TestResultState? = nil,
        lastBackupAt: Int64? = nil,
        lastRestoreTest: TestResultState? = nil,
        version: Int64 = 0
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.secretSet = secretSet
        self.extraRecipients = extraRecipients
        self.enabled = enabled
        self.lastTest = lastTest
        self.lastBackupAt = lastBackupAt
        self.lastRestoreTest = lastRestoreTest
        self.version = version
    }

    enum CodingKeys: String, CodingKey {
        case id, name, kind
        case secretSet = "secret_set"
        case extraRecipients = "extra_recipients"
        case enabled
        case lastTest = "last_test"
        case lastBackupAt = "last_backup_at"
        case lastRestoreTest = "last_restore_test"
        case version
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(name, forKey: .name)
        try c.encode(kind, forKey: .kind)
        try c.encode(secretSet, forKey: .secretSet)
        try c.encode(extraRecipients, forKey: .extraRecipients)
        try c.encode(enabled, forKey: .enabled)
        try c.encode(lastTest, forKey: .lastTest)
        try c.encode(lastBackupAt, forKey: .lastBackupAt)
        try c.encode(lastRestoreTest, forKey: .lastRestoreTest)
        try c.encode(version, forKey: .version)
    }

    public static func from(_ t: Guildhall_V1_BackupTarget) -> BackupTargetRecord {
        BackupTargetRecord(
            id: t.id,
            name: t.name,
            kind: t.kind.protoEnumName,
            secretSet: t.secretSet,
            extraRecipients: t.extraRecipients,
            enabled: t.enabled,
            lastTest: t.hasLastTest ? .from(t.lastTest) : nil,
            lastBackupAt: t.hasLastBackupAt ? t.lastBackupAt : nil,
            lastRestoreTest: t.hasLastRestoreTest ? .from(t.lastRestoreTest) : nil,
            version: t.version
        )
    }
}

public struct StorageStatusRecord: Codable, Sendable, Equatable, Hashable {
    public var archiveStatus: String
    public var lastPushAt: Int64?
    public var lagSeconds: Int64?
    public var targets: [BackupTargetRecord]

    public init(archiveStatus: String = "", lastPushAt: Int64? = nil, lagSeconds: Int64? = nil, targets: [BackupTargetRecord] = []) {
        self.archiveStatus = archiveStatus
        self.lastPushAt = lastPushAt
        self.lagSeconds = lagSeconds
        self.targets = targets
    }

    enum CodingKeys: String, CodingKey {
        case archiveStatus = "archive_status"
        case lastPushAt = "last_push_at"
        case lagSeconds = "lag_seconds"
        case targets
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(archiveStatus, forKey: .archiveStatus)
        try c.encode(lastPushAt, forKey: .lastPushAt)
        try c.encode(lagSeconds, forKey: .lagSeconds)
        try c.encode(targets, forKey: .targets)
    }
}

public struct CloudRunnerRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var name: String
    public var provider: String
    public var repository: String
    public var labels: [String]
    public var secretSet: Bool
    public var costPerMinuteNote: String
    public var spendCapMicro: Int64?
    public var spendMonthMicro: Int64
    public var enabled: Bool
    public var lastTest: TestResultState?
    public var version: Int64

    public init(
        id: String = "",
        name: String = "",
        provider: String = "",
        repository: String = "",
        labels: [String] = [],
        secretSet: Bool = false,
        costPerMinuteNote: String = "",
        spendCapMicro: Int64? = nil,
        spendMonthMicro: Int64 = 0,
        enabled: Bool = false,
        lastTest: TestResultState? = nil,
        version: Int64 = 0
    ) {
        self.id = id
        self.name = name
        self.provider = provider
        self.repository = repository
        self.labels = labels
        self.secretSet = secretSet
        self.costPerMinuteNote = costPerMinuteNote
        self.spendCapMicro = spendCapMicro
        self.spendMonthMicro = spendMonthMicro
        self.enabled = enabled
        self.lastTest = lastTest
        self.version = version
    }

    enum CodingKeys: String, CodingKey {
        case id, name, provider, repository, labels
        case secretSet = "secret_set"
        case costPerMinuteNote = "cost_per_minute_note"
        case spendCapMicro = "spend_cap_micro"
        case spendMonthMicro = "spend_month_micro"
        case enabled
        case lastTest = "last_test"
        case version
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(name, forKey: .name)
        try c.encode(provider, forKey: .provider)
        try c.encode(repository, forKey: .repository)
        try c.encode(labels, forKey: .labels)
        try c.encode(secretSet, forKey: .secretSet)
        try c.encode(costPerMinuteNote, forKey: .costPerMinuteNote)
        try c.encode(spendCapMicro, forKey: .spendCapMicro)
        try c.encode(spendMonthMicro, forKey: .spendMonthMicro)
        try c.encode(enabled, forKey: .enabled)
        try c.encode(lastTest, forKey: .lastTest)
        try c.encode(version, forKey: .version)
    }

    public static func from(_ r: Guildhall_V1_CloudRunner) -> CloudRunnerRecord {
        CloudRunnerRecord(
            id: r.id,
            name: r.name,
            provider: r.provider.protoEnumName,
            repository: r.repository,
            labels: r.labels,
            secretSet: r.secretSet,
            costPerMinuteNote: r.costPerMinuteNote,
            spendCapMicro: r.hasSpendCapMicro ? r.spendCapMicro : nil,
            spendMonthMicro: r.spendMonthMicro,
            enabled: r.enabled,
            lastTest: r.hasLastTest ? .from(r.lastTest) : nil,
            version: r.version
        )
    }
}

public struct SettingChangedRecord: Codable, Sendable, Equatable, Hashable {
    public var key: String
    public var scope: String
    public var oldJSON: String
    public var newJSON: String
    public var version: Int64
    public var by: String

    public init(key: String = "", scope: String = "", oldJSON: String = "", newJSON: String = "", version: Int64 = 0, by: String = "") {
        self.key = key
        self.scope = scope
        self.oldJSON = oldJSON
        self.newJSON = newJSON
        self.version = version
        self.by = by
    }

    enum CodingKeys: String, CodingKey {
        case key, scope
        case oldJSON = "old_json"
        case newJSON = "new_json"
        case version, by
    }
}

public struct PrivacyAckRecord: Codable, Sendable, Equatable, Hashable {
    public var memberID: String
    public var version: Int32
    public var client: String
    public var deviceID: String

    public init(memberID: String = "", version: Int32 = 0, client: String = "", deviceID: String = "") {
        self.memberID = memberID
        self.version = version
        self.client = client
        self.deviceID = deviceID
    }

    enum CodingKeys: String, CodingKey {
        case memberID = "member_id"
        case version, client
        case deviceID = "device_id"
    }
}

public struct WindowsSigningConfigState: Codable, Sendable, Equatable, Hashable {
    public var pfxDevinfoPath: String
    public var thumbprint: String
    public var timestampURL: String
    public var externalEndpoint: String
    public var externalSecretRef: String

    public init(pfxDevinfoPath: String = "", thumbprint: String = "", timestampURL: String = "", externalEndpoint: String = "", externalSecretRef: String = "") {
        self.pfxDevinfoPath = pfxDevinfoPath
        self.thumbprint = thumbprint
        self.timestampURL = timestampURL
        self.externalEndpoint = externalEndpoint
        self.externalSecretRef = externalSecretRef
    }

    enum CodingKeys: String, CodingKey {
        case pfxDevinfoPath = "pfx_devinfo_path"
        case thumbprint
        case timestampURL = "timestamp_url"
        case externalEndpoint = "external_endpoint"
        case externalSecretRef = "external_secret_ref"
    }
}

public struct WindowsSigningProviderRecord: Codable, Sendable, Equatable, Hashable {
    public var provider: String
    public var labelKey: String
    public var publisherSubject: String
    public var certExpiresAt: Int64?
    public var lastTest: TestResultState?
    public var config: WindowsSigningConfigState?
    public var version: Int64

    public init(
        provider: String = "",
        labelKey: String = "",
        publisherSubject: String = "",
        certExpiresAt: Int64? = nil,
        lastTest: TestResultState? = nil,
        config: WindowsSigningConfigState? = nil,
        version: Int64 = 0
    ) {
        self.provider = provider
        self.labelKey = labelKey
        self.publisherSubject = publisherSubject
        self.certExpiresAt = certExpiresAt
        self.lastTest = lastTest
        self.config = config
        self.version = version
    }

    enum CodingKeys: String, CodingKey {
        case provider
        case labelKey = "label_key"
        case publisherSubject = "publisher_subject"
        case certExpiresAt = "cert_expires_at"
        case lastTest = "last_test"
        case config, version
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(provider, forKey: .provider)
        try c.encode(labelKey, forKey: .labelKey)
        try c.encode(publisherSubject, forKey: .publisherSubject)
        try c.encode(certExpiresAt, forKey: .certExpiresAt)
        try c.encode(lastTest, forKey: .lastTest)
        try c.encode(config, forKey: .config)
        try c.encode(version, forKey: .version)
    }

    public static func from(_ p: Guildhall_V1_WindowsSigningProvider) -> WindowsSigningProviderRecord {
        WindowsSigningProviderRecord(
            provider: p.provider.protoEnumName,
            labelKey: p.labelKey,
            publisherSubject: p.publisherSubject,
            certExpiresAt: p.hasCertExpiresAt ? p.certExpiresAt : nil,
            lastTest: p.hasLastTest ? .from(p.lastTest) : nil,
            config: p.hasConfig ? WindowsSigningConfigState(
                pfxDevinfoPath: p.config.pfxDevinfoPath,
                thumbprint: p.config.thumbprint,
                timestampURL: p.config.timestampURL,
                externalEndpoint: p.config.externalEndpoint,
                externalSecretRef: p.config.externalSecretRef
            ) : nil,
            version: p.version
        )
    }
}

public struct DeveloperAccountRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var platform: String
    public var accountKey: String
    public var status: String
    public var lastCheck: TestResultState?
    public var confirmedBy: MemberRefState?
    public var confirmedAt: Int64?
    public var version: Int64

    public init(
        id: String = "",
        platform: String = "",
        accountKey: String = "",
        status: String = "",
        lastCheck: TestResultState? = nil,
        confirmedBy: MemberRefState? = nil,
        confirmedAt: Int64? = nil,
        version: Int64 = 0
    ) {
        self.id = id
        self.platform = platform
        self.accountKey = accountKey
        self.status = status
        self.lastCheck = lastCheck
        self.confirmedBy = confirmedBy
        self.confirmedAt = confirmedAt
        self.version = version
    }

    enum CodingKeys: String, CodingKey {
        case id, platform
        case accountKey = "account_key"
        case status
        case lastCheck = "last_check"
        case confirmedBy = "confirmed_by"
        case confirmedAt = "confirmed_at"
        case version
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(platform, forKey: .platform)
        try c.encode(accountKey, forKey: .accountKey)
        try c.encode(status, forKey: .status)
        try c.encode(lastCheck, forKey: .lastCheck)
        try c.encode(confirmedBy, forKey: .confirmedBy)
        try c.encode(confirmedAt, forKey: .confirmedAt)
        try c.encode(version, forKey: .version)
    }

    public static func from(_ a: Guildhall_V1_DeveloperAccount) -> DeveloperAccountRecord {
        DeveloperAccountRecord(
            id: a.id,
            platform: a.platform.protoEnumName,
            accountKey: a.accountKey,
            status: a.status.protoEnumName,
            lastCheck: a.hasLastCheck ? .from(a.lastCheck) : nil,
            confirmedBy: a.hasConfirmedBy ? .from(a.confirmedBy) : nil,
            confirmedAt: a.hasConfirmedAt ? a.confirmedAt : nil,
            version: a.version
        )
    }
}

public struct TeamMirrorState: Codable, Sendable, Equatable, Hashable {
    public var enabled: Bool
    public var org: String
    public var team: String

    public init(enabled: Bool = false, org: String = "", team: String = "") {
        self.enabled = enabled
        self.org = org
        self.team = team
    }
}

public struct DevinfoRemoteRecord: Codable, Sendable, Equatable, Hashable {
    public var url: String
    public var authKind: String
    public var secretSet: Bool
    public var sshPublicKey: String
    public var hostKeyFingerprint: String
    public var teamMirror: TeamMirrorState?
    public var driftLines: [String]
    public var driftReportedAt: Int64?
    public var lastTest: TestResultState?
    public var version: Int64

    public init(
        url: String = "",
        authKind: String = "",
        secretSet: Bool = false,
        sshPublicKey: String = "",
        hostKeyFingerprint: String = "",
        teamMirror: TeamMirrorState? = nil,
        driftLines: [String] = [],
        driftReportedAt: Int64? = nil,
        lastTest: TestResultState? = nil,
        version: Int64 = 0
    ) {
        self.url = url
        self.authKind = authKind
        self.secretSet = secretSet
        self.sshPublicKey = sshPublicKey
        self.hostKeyFingerprint = hostKeyFingerprint
        self.teamMirror = teamMirror
        self.driftLines = driftLines
        self.driftReportedAt = driftReportedAt
        self.lastTest = lastTest
        self.version = version
    }

    enum CodingKeys: String, CodingKey {
        case url
        case authKind = "auth_kind"
        case secretSet = "secret_set"
        case sshPublicKey = "ssh_public_key"
        case hostKeyFingerprint = "host_key_fingerprint"
        case teamMirror = "team_mirror"
        case driftLines = "drift_lines"
        case driftReportedAt = "drift_reported_at"
        case lastTest = "last_test"
        case version
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(url, forKey: .url)
        try c.encode(authKind, forKey: .authKind)
        try c.encode(secretSet, forKey: .secretSet)
        try c.encode(sshPublicKey, forKey: .sshPublicKey)
        try c.encode(hostKeyFingerprint, forKey: .hostKeyFingerprint)
        try c.encode(teamMirror, forKey: .teamMirror)
        try c.encode(driftLines, forKey: .driftLines)
        try c.encode(driftReportedAt, forKey: .driftReportedAt)
        try c.encode(lastTest, forKey: .lastTest)
        try c.encode(version, forKey: .version)
    }

    public static func from(_ r: Guildhall_V1_DevinfoRemote) -> DevinfoRemoteRecord {
        DevinfoRemoteRecord(
            url: r.url,
            authKind: r.authKind.protoEnumName,
            secretSet: r.secretSet,
            sshPublicKey: r.sshPublicKey,
            hostKeyFingerprint: r.hostKeyFingerprint,
            teamMirror: r.hasTeamMirror ? TeamMirrorState(enabled: r.teamMirror.enabled, org: r.teamMirror.org, team: r.teamMirror.team) : nil,
            driftLines: r.driftLines,
            driftReportedAt: r.hasDriftReportedAt ? r.driftReportedAt : nil,
            lastTest: r.hasLastTest ? .from(r.lastTest) : nil,
            version: r.version
        )
    }
}

public struct ChecklistLinkState: Codable, Sendable, Equatable, Hashable {
    public var titleKey: String
    public var url: String

    public init(titleKey: String = "", url: String = "") {
        self.titleKey = titleKey
        self.url = url
    }

    enum CodingKeys: String, CodingKey {
        case titleKey = "title_key"
        case url
    }
}

public struct ChecklistStepRecord: Codable, Sendable, Equatable, Hashable {
    public var runID: String
    public var index: Int32
    public var key: String
    public var status: String
    public var descriptionKey: String
    public var links: [ChecklistLinkState]
    public var command: String
    public var detail: String
    public var autoDetected: Bool
    public var required: Bool
    public var updatedAt: Int64?

    public init(
        runID: String = "",
        index: Int32 = 0,
        key: String = "",
        status: String = "",
        descriptionKey: String = "",
        links: [ChecklistLinkState] = [],
        command: String = "",
        detail: String = "",
        autoDetected: Bool = false,
        required: Bool = false,
        updatedAt: Int64? = nil
    ) {
        self.runID = runID
        self.index = index
        self.key = key
        self.status = status
        self.descriptionKey = descriptionKey
        self.links = links
        self.command = command
        self.detail = detail
        self.autoDetected = autoDetected
        self.required = required
        self.updatedAt = updatedAt
    }

    enum CodingKeys: String, CodingKey {
        case runID = "run_id"
        case index, key, status
        case descriptionKey = "description_key"
        case links, command, detail
        case autoDetected = "auto_detected"
        case required
        case updatedAt = "updated_at"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(runID, forKey: .runID)
        try c.encode(index, forKey: .index)
        try c.encode(key, forKey: .key)
        try c.encode(status, forKey: .status)
        try c.encode(descriptionKey, forKey: .descriptionKey)
        try c.encode(links, forKey: .links)
        try c.encode(command, forKey: .command)
        try c.encode(detail, forKey: .detail)
        try c.encode(autoDetected, forKey: .autoDetected)
        try c.encode(required, forKey: .required)
        try c.encode(updatedAt, forKey: .updatedAt)
    }
}

public struct ChecklistRunRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var kind: String
    public var subject: String
    public var startedBy: MemberRefState?
    public var startedAt: Int64
    public var status: String
    public var endedAt: Int64?
    public var steps: [ChecklistStepRecord]

    public init(
        id: String = "",
        kind: String = "",
        subject: String = "",
        startedBy: MemberRefState? = nil,
        startedAt: Int64 = 0,
        status: String = "",
        endedAt: Int64? = nil,
        steps: [ChecklistStepRecord] = []
    ) {
        self.id = id
        self.kind = kind
        self.subject = subject
        self.startedBy = startedBy
        self.startedAt = startedAt
        self.status = status
        self.endedAt = endedAt
        self.steps = steps
    }

    enum CodingKeys: String, CodingKey {
        case id, kind, subject
        case startedBy = "started_by"
        case startedAt = "started_at"
        case status
        case endedAt = "ended_at"
        case steps
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(kind, forKey: .kind)
        try c.encode(subject, forKey: .subject)
        try c.encode(startedBy, forKey: .startedBy)
        try c.encode(startedAt, forKey: .startedAt)
        try c.encode(status, forKey: .status)
        try c.encode(endedAt, forKey: .endedAt)
        try c.encode(steps, forKey: .steps)
    }

    public static func from(_ r: Guildhall_V1_ChecklistRun) -> ChecklistRunRecord {
        ChecklistRunRecord(
            id: r.id,
            kind: r.kind.protoEnumName,
            subject: r.subject,
            startedBy: r.hasStartedBy ? .from(r.startedBy) : nil,
            startedAt: r.startedAt,
            status: r.status.protoEnumName,
            endedAt: r.hasEndedAt ? r.endedAt : nil,
            steps: r.steps.map { st in
                ChecklistStepRecord(
                    runID: st.runID,
                    index: st.index,
                    key: st.key,
                    status: st.status.protoEnumName,
                    descriptionKey: st.descriptionKey,
                    links: st.links.map { ChecklistLinkState(titleKey: $0.titleKey, url: $0.url) },
                    command: st.command,
                    detail: st.detail,
                    autoDetected: st.autoDetected,
                    required: st.required,
                    updatedAt: st.hasUpdatedAt ? st.updatedAt : nil
                )
            }
        )
    }
}

public struct DevinfoPinRecord: Codable, Sendable, Equatable, Hashable {
    public var commitSHA: String
    public var pinnedBy: MemberRefState?
    public var pinnedAt: Int64
    public var verifyJobID: String

    public init(commitSHA: String = "", pinnedBy: MemberRefState? = nil, pinnedAt: Int64 = 0, verifyJobID: String = "") {
        self.commitSHA = commitSHA
        self.pinnedBy = pinnedBy
        self.pinnedAt = pinnedAt
        self.verifyJobID = verifyJobID
    }

    enum CodingKeys: String, CodingKey {
        case commitSHA = "commit_sha"
        case pinnedBy = "pinned_by"
        case pinnedAt = "pinned_at"
        case verifyJobID = "verify_job_id"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(commitSHA, forKey: .commitSHA)
        try c.encode(pinnedBy, forKey: .pinnedBy)
        try c.encode(pinnedAt, forKey: .pinnedAt)
        try c.encode(verifyJobID, forKey: .verifyJobID)
    }

    public static func from(_ p: Guildhall_V1_DevinfoPin) -> DevinfoPinRecord {
        DevinfoPinRecord(
            commitSHA: p.commitSha,
            pinnedBy: p.hasPinnedBy ? .from(p.pinnedBy) : nil,
            pinnedAt: p.pinnedAt,
            verifyJobID: p.verifyJobID
        )
    }
}

public struct CredentialExpiryRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var kind: String
    public var path: String
    public var appKey: String
    public var platform: String
    public var expiresAt: Int64?
    public var level: String

    public init(id: String = "", kind: String = "", path: String = "", appKey: String = "", platform: String = "", expiresAt: Int64? = nil, level: String = "") {
        self.id = id
        self.kind = kind
        self.path = path
        self.appKey = appKey
        self.platform = platform
        self.expiresAt = expiresAt
        self.level = level
    }

    enum CodingKeys: String, CodingKey {
        case id, kind, path
        case appKey = "app_key"
        case platform
        case expiresAt = "expires_at"
        case level
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(kind, forKey: .kind)
        try c.encode(path, forKey: .path)
        try c.encode(appKey, forKey: .appKey)
        try c.encode(platform, forKey: .platform)
        try c.encode(expiresAt, forKey: .expiresAt)
        try c.encode(level, forKey: .level)
    }

    public static func from(_ c: Guildhall_V1_CredentialExpiry) -> CredentialExpiryRecord {
        CredentialExpiryRecord(
            id: c.id,
            kind: c.kind,
            path: c.path,
            appKey: c.appKey,
            platform: c.platform.protoEnumName,
            expiresAt: c.hasExpiresAt ? c.expiresAt : nil,
            level: c.level.protoEnumName
        )
    }
}

public struct SigningEventRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var jobID: String
    public var initiator: MemberRefState?
    public var commitSHA: String
    public var files: [String]
    public var purpose: String
    public var result: String
    public var at: Int64

    public init(id: String = "", jobID: String = "", initiator: MemberRefState? = nil, commitSHA: String = "", files: [String] = [], purpose: String = "", result: String = "", at: Int64 = 0) {
        self.id = id
        self.jobID = jobID
        self.initiator = initiator
        self.commitSHA = commitSHA
        self.files = files
        self.purpose = purpose
        self.result = result
        self.at = at
    }

    enum CodingKeys: String, CodingKey {
        case id
        case jobID = "job_id"
        case initiator
        case commitSHA = "commit_sha"
        case files, purpose, result, at
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(jobID, forKey: .jobID)
        try c.encode(initiator, forKey: .initiator)
        try c.encode(commitSHA, forKey: .commitSHA)
        try c.encode(files, forKey: .files)
        try c.encode(purpose, forKey: .purpose)
        try c.encode(result, forKey: .result)
        try c.encode(at, forKey: .at)
    }

    public static func from(_ e: Guildhall_V1_SigningEvent) -> SigningEventRecord {
        SigningEventRecord(
            id: e.id,
            jobID: e.jobID,
            initiator: e.hasInitiator ? .from(e.initiator) : nil,
            commitSHA: e.commitSha,
            files: e.files,
            purpose: e.purpose,
            result: e.result,
            at: e.at
        )
    }
}

public struct WallLineState: Codable, Sendable, Equatable, Hashable {
    public var senderName: String
    public var text: String
    public var at: Int64
    public var isAgent: Bool

    public init(senderName: String = "", text: String = "", at: Int64 = 0, isAgent: Bool = false) {
        self.senderName = senderName
        self.text = text
        self.at = at
        self.isAgent = isAgent
    }

    enum CodingKeys: String, CodingKey {
        case senderName = "sender_name"
        case text, at
        case isAgent = "is_agent"
    }
}

public struct WallThreadState: Codable, Sendable, Equatable, Hashable {
    public var threadID: String
    public var projectID: String
    public var title: String
    public var status: String
    public var activeMemberNames: [String]
    public var recent: [WallLineState]
    public var updatedAt: Int64

    public init(threadID: String = "", projectID: String = "", title: String = "", status: String = "", activeMemberNames: [String] = [], recent: [WallLineState] = [], updatedAt: Int64 = 0) {
        self.threadID = threadID
        self.projectID = projectID
        self.title = title
        self.status = status
        self.activeMemberNames = activeMemberNames
        self.recent = recent
        self.updatedAt = updatedAt
    }

    enum CodingKeys: String, CodingKey {
        case threadID = "thread_id"
        case projectID = "project_id"
        case title, status
        case activeMemberNames = "active_member_names"
        case recent
        case updatedAt = "updated_at"
    }
}

public struct WallQueueState: Codable, Sendable, Equatable, Hashable {
    public var length: Int32
    public var runningJobID: String
    public var runningTitle: String
    public var runningRouteLabel: String
    public var logTail: [String]
    public var heavyWindowStart: String
    public var heavyWindowEnd: String
    public var heavyWindowActive: Bool
    public var runNowByName: String
    public var runNowAt: Int64?

    public init(
        length: Int32 = 0,
        runningJobID: String = "",
        runningTitle: String = "",
        runningRouteLabel: String = "",
        logTail: [String] = [],
        heavyWindowStart: String = "",
        heavyWindowEnd: String = "",
        heavyWindowActive: Bool = false,
        runNowByName: String = "",
        runNowAt: Int64? = nil
    ) {
        self.length = length
        self.runningJobID = runningJobID
        self.runningTitle = runningTitle
        self.runningRouteLabel = runningRouteLabel
        self.logTail = logTail
        self.heavyWindowStart = heavyWindowStart
        self.heavyWindowEnd = heavyWindowEnd
        self.heavyWindowActive = heavyWindowActive
        self.runNowByName = runNowByName
        self.runNowAt = runNowAt
    }

    enum CodingKeys: String, CodingKey {
        case length
        case runningJobID = "running_job_id"
        case runningTitle = "running_title"
        case runningRouteLabel = "running_route_label"
        case logTail = "log_tail"
        case heavyWindowStart = "heavy_window_start"
        case heavyWindowEnd = "heavy_window_end"
        case heavyWindowActive = "heavy_window_active"
        case runNowByName = "run_now_by_name"
        case runNowAt = "run_now_at"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(length, forKey: .length)
        try c.encode(runningJobID, forKey: .runningJobID)
        try c.encode(runningTitle, forKey: .runningTitle)
        try c.encode(runningRouteLabel, forKey: .runningRouteLabel)
        try c.encode(logTail, forKey: .logTail)
        try c.encode(heavyWindowStart, forKey: .heavyWindowStart)
        try c.encode(heavyWindowEnd, forKey: .heavyWindowEnd)
        try c.encode(heavyWindowActive, forKey: .heavyWindowActive)
        try c.encode(runNowByName, forKey: .runNowByName)
        try c.encode(runNowAt, forKey: .runNowAt)
    }
}

public struct WallProjectState: Codable, Sendable, Equatable, Hashable {
    public var projectID: String
    public var name: String
    public var stage: String
    public var openThreads: Int32
    public var runningTurns: Int32

    public init(projectID: String = "", name: String = "", stage: String = "", openThreads: Int32 = 0, runningTurns: Int32 = 0) {
        self.projectID = projectID
        self.name = name
        self.stage = stage
        self.openThreads = openThreads
        self.runningTurns = runningTurns
    }

    enum CodingKeys: String, CodingKey {
        case projectID = "project_id"
        case name, stage
        case openThreads = "open_threads"
        case runningTurns = "running_turns"
    }
}
