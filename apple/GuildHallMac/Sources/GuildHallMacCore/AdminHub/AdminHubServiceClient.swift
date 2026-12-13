// GuildHallMacCore — Service protocol, DTOs, live Connect RPC adapter, and stateful fake for
// P18 Admin · Hub and operations (WP-145 + WP-187 + WP-186 Diagnostics).

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

// MARK: - Domain DTOs for P18 Admin · Hub and operations

public struct AdminHubStatusDetail: Sendable, Equatable {
    public var status: HubStatusState
    public var hermesLive: Int32
    public var hermesCap: Int32
    public var executorsLive: Int32
    public var executorsCap: Int32
    public var turnsRunning: Int32
    public var turnsCap: Int32
    public var drainingTurns: Int32
    public var bootID: String
    public var guilddVersion: String
    public var uptimeSeconds: Int64
    public var profileCaps: [String: String]

    public init(
        status: HubStatusState = HubStatusState(),
        hermesLive: Int32 = 1,
        hermesCap: Int32 = 2,
        executorsLive: Int32 = 1,
        executorsCap: Int32 = 2,
        turnsRunning: Int32 = 1,
        turnsCap: Int32 = 2,
        drainingTurns: Int32 = 0,
        bootID: String = "boot_1",
        guilddVersion: String = "0.1.0",
        uptimeSeconds: Int64 = 3600,
        profileCaps: [String: String] = [:]
    ) {
        self.status = status
        self.hermesLive = hermesLive
        self.hermesCap = hermesCap
        self.executorsLive = executorsLive
        self.executorsCap = executorsCap
        self.turnsRunning = turnsRunning
        self.turnsCap = turnsCap
        self.drainingTurns = drainingTurns
        self.bootID = bootID
        self.guilddVersion = guilddVersion
        self.uptimeSeconds = uptimeSeconds
        self.profileCaps = profileCaps
    }
}

public struct AdminHermesProcessItem: Sendable, Equatable, Identifiable {
    public var id: String { "\(profile)-\(pid)" }
    public let profile: String
    public let pid: Int32
    public let rssBytes: Int64
    public let startedAtMs: Int64
    public let state: String

    public init(profile: String, pid: Int32, rssBytes: Int64, startedAtMs: Int64, state: String) {
        self.profile = profile
        self.pid = pid
        self.rssBytes = rssBytes
        self.startedAtMs = startedAtMs
        self.state = state
    }

    public static func from(_ p: Guildhall_V1_HermesProcess) -> AdminHermesProcessItem {
        AdminHermesProcessItem(profile: p.profile, pid: p.pid, rssBytes: p.rssBytes, startedAtMs: p.startedAt, state: p.state)
    }
}

public struct AdminExecutorItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let backend: String
    public let profile: String
    public let pid: Int32
    public let turnID: String
    public let threadID: String
    public let rssBytes: Int64
    public let startedAtMs: Int64
    public let idleSinceMs: Int64?
    public let slot: Int32

    public init(
        id: String,
        backend: String,
        profile: String,
        pid: Int32,
        turnID: String = "",
        threadID: String = "",
        rssBytes: Int64 = 0,
        startedAtMs: Int64 = 0,
        idleSinceMs: Int64? = nil,
        slot: Int32 = 0
    ) {
        self.id = id
        self.backend = backend
        self.profile = profile
        self.pid = pid
        self.turnID = turnID
        self.threadID = threadID
        self.rssBytes = rssBytes
        self.startedAtMs = startedAtMs
        self.idleSinceMs = idleSinceMs
        self.slot = slot
    }

    public static func from(_ e: Guildhall_V1_Executor) -> AdminExecutorItem {
        AdminExecutorItem(
            id: e.id,
            backend: e.backend,
            profile: e.profile,
            pid: e.pid,
            turnID: e.turnID,
            threadID: e.threadID,
            rssBytes: e.rssBytes,
            startedAtMs: e.startedAt,
            idleSinceMs: e.hasIdleSince ? e.idleSince : nil,
            slot: e.slot
        )
    }
}

public struct AdminLockItem: Sendable, Equatable, Identifiable {
    public var id: String { "\(resource)#\(fencingToken)" }
    public let resource: String
    public let holderTurnID: String
    public let holderThreadID: String
    public let holderMemberName: String
    public let holderBootID: String
    public let fencingToken: Int64
    public let leaseExpiresAtMs: Int64
    public let heartbeatAtMs: Int64
    public let expired: Bool

    public init(
        resource: String,
        holderTurnID: String,
        holderThreadID: String,
        holderMemberName: String,
        holderBootID: String,
        fencingToken: Int64,
        leaseExpiresAtMs: Int64,
        heartbeatAtMs: Int64,
        expired: Bool
    ) {
        self.resource = resource
        self.holderTurnID = holderTurnID
        self.holderThreadID = holderThreadID
        self.holderMemberName = holderMemberName
        self.holderBootID = holderBootID
        self.fencingToken = fencingToken
        self.leaseExpiresAtMs = leaseExpiresAtMs
        self.heartbeatAtMs = heartbeatAtMs
        self.expired = expired
    }

    public static func from(_ l: Guildhall_V1_Lock) -> AdminLockItem {
        AdminLockItem(
            resource: l.resource,
            holderTurnID: l.holderTurnID,
            holderThreadID: l.holderThreadID,
            holderMemberName: l.hasHolderMember ? l.holderMember.name : "",
            holderBootID: l.holderBootID,
            fencingToken: l.fencingToken,
            leaseExpiresAtMs: l.leaseExpiresAt,
            heartbeatAtMs: l.heartbeatAt,
            expired: l.expired
        )
    }
}

public struct AdminMissedJobItem: Sendable, Equatable, Identifiable {
    public var id: String { "\(job)@\(dueAtMs)" }
    public let job: String
    public let dueAtMs: Int64
    public let state: String
    public let reason: String

    public init(job: String, dueAtMs: Int64, state: String, reason: String) {
        self.job = job
        self.dueAtMs = dueAtMs
        self.state = state
        self.reason = reason
    }

    public static func from(_ m: Guildhall_V1_MissedJob) -> AdminMissedJobItem {
        AdminMissedJobItem(job: m.job, dueAtMs: m.dueAt, state: m.state, reason: m.reason)
    }
}

public struct AdminWatchdogEventItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let atMs: Int64
    public let source: String
    public let summary: String
    public let severity: String

    public init(id: String, atMs: Int64, source: String, summary: String, severity: String = "warning") {
        self.id = id
        self.atMs = atMs
        self.source = source
        self.summary = summary
        self.severity = severity
    }
}

public struct AdminNodeEnrolmentResult: Sendable, Equatable {
    public let node: BuildNodeRecord
    public let oneTimeToken: String
    public let installCommand: String
    public let tokenExpiresAtMs: Int64
    public let runbookLink: String

    public init(
        node: BuildNodeRecord,
        oneTimeToken: String,
        installCommand: String,
        tokenExpiresAtMs: Int64,
        runbookLink: String = ""
    ) {
        self.node = node
        self.oneTimeToken = oneTimeToken
        self.installCommand = installCommand
        self.tokenExpiresAtMs = tokenExpiresAtMs
        self.runbookLink = runbookLink
    }
}

public struct AdminCleanupRunItem: Sendable, Equatable, Identifiable {
    public let id: String
    public let level: Int32
    public let trigger: String
    public let startedAtMs: Int64
    public let endedAtMs: Int64?
    public let freedBytes: Int64
    public let items: Int32
    public let errors: [String]

    public init(
        id: String,
        level: Int32,
        trigger: String,
        startedAtMs: Int64,
        endedAtMs: Int64? = nil,
        freedBytes: Int64 = 0,
        items: Int32 = 0,
        errors: [String] = []
    ) {
        self.id = id
        self.level = level
        self.trigger = trigger
        self.startedAtMs = startedAtMs
        self.endedAtMs = endedAtMs
        self.freedBytes = freedBytes
        self.items = items
        self.errors = errors
    }

    public static func from(_ r: Guildhall_V1_CleanupRun) -> AdminCleanupRunItem {
        AdminCleanupRunItem(
            id: r.id,
            level: r.level,
            trigger: r.trigger,
            startedAtMs: r.startedAt,
            endedAtMs: r.hasEndedAt ? r.endedAt : nil,
            freedBytes: r.freedBytes,
            items: r.items,
            errors: r.errors
        )
    }
}

public struct AdminStorageFolderUsage: Sendable, Equatable, Identifiable {
    public var id: String { path }
    public let path: String
    public let sizeBytes: Int64
    public let protectedByDenyList: Bool

    public init(path: String, sizeBytes: Int64, protectedByDenyList: Bool = false) {
        self.path = path
        self.sizeBytes = sizeBytes
        self.protectedByDenyList = protectedByDenyList
    }
}

public struct AdminUnsavedWorktreeItem: Sendable, Equatable, Identifiable {
    public var id: String { path }
    public let path: String
    public let projectName: String
    public let branch: String
    public let modifiedFiles: Int

    public init(path: String, projectName: String, branch: String, modifiedFiles: Int) {
        self.path = path
        self.projectName = projectName
        self.branch = branch
        self.modifiedFiles = modifiedFiles
    }
}

public struct AdminArchiveRemoteSummary: Sendable, Equatable {
    public let url: String
    public let status: String
    public let lastPushAtMs: Int64?
    public let lagSeconds: Int64?

    public init(url: String, status: String, lastPushAtMs: Int64? = nil, lagSeconds: Int64? = nil) {
        self.url = url
        self.status = status
        self.lastPushAtMs = lastPushAtMs
        self.lagSeconds = lagSeconds
    }

    public static func from(_ r: Guildhall_V1_ArchiveRemote) -> AdminArchiveRemoteSummary {
        AdminArchiveRemoteSummary(
            url: r.url,
            status: r.status.protoEnumName,
            lastPushAtMs: r.hasLastPushAt ? r.lastPushAt : nil,
            lagSeconds: r.hasLagSeconds ? r.lagSeconds : nil
        )
    }
}

public struct AdminBackupTargetSummary: Sendable, Equatable, Identifiable {
    public let id: String
    public let name: String
    public let kind: String
    public let enabled: Bool
    public let lastBackupAtMs: Int64?
    public let lastTestState: String

    public init(
        id: String,
        name: String,
        kind: String,
        enabled: Bool,
        lastBackupAtMs: Int64? = nil,
        lastTestState: String = ""
    ) {
        self.id = id
        self.name = name
        self.kind = kind
        self.enabled = enabled
        self.lastBackupAtMs = lastBackupAtMs
        self.lastTestState = lastTestState
    }

    public static func from(_ t: Guildhall_V1_BackupTarget) -> AdminBackupTargetSummary {
        AdminBackupTargetSummary(
            id: t.id,
            name: t.name,
            kind: t.kind.protoEnumName,
            enabled: t.enabled,
            lastBackupAtMs: t.hasLastBackupAt ? t.lastBackupAt : nil,
            lastTestState: t.hasLastTest ? t.lastTest.state.protoEnumName : ""
        )
    }
}

/// Wall device client kind (WP-320).
public enum WallDeviceKind: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case appleTV = "apple_tv"
    case webWall = "web_wall"

    public var id: String { rawValue }

    public var localizationKey: String {
        switch self {
        case .appleTV: return "mac.wall.kind.appleTV"
        case .webWall: return "mac.wall.kind.webWall"
        }
    }

    public static func infer(appVersion: String, name: String) -> WallDeviceKind {
        let lower = "\(appVersion) \(name)".lowercased()
        if lower.contains("web") || lower.contains("chrome") || lower.contains("browser") {
            return .webWall
        }
        return .appleTV
    }
}

/// Wall device connection/lifecycle status (WP-320).
public enum WallDeviceStatus: String, CaseIterable, Codable, Sendable, Hashable, Identifiable {
    case online
    case offline
    case revoked

    public var id: String { rawValue }

    public var localizationKey: String {
        switch self {
        case .online: return "mac.wall.status.online"
        case .offline: return "mac.wall.status.offline"
        case .revoked: return "mac.wall.status.revoked"
        }
    }
}

public struct AdminWallDeviceItem: Sendable, Equatable, Identifiable {
    public static let revokedRetentionMs: Int64 = 30 * 86_400_000

    public let id: String
    public var name: String
    public var kind: WallDeviceKind
    public var scope: String
    public var mode: String
    public var ambientStart: String?
    public var appVersion: String
    public let pairedBy: String
    public var lastSeenMs: Int64?
    public var revokedAtMs: Int64?
    public var status: WallDeviceStatus
    public var version: Int64

    public init(
        id: String,
        name: String,
        scope: String,
        mode: String,
        ambientStart: String? = "19:00",
        appVersion: String = "0.1.0",
        pairedBy: String = "",
        lastSeenMs: Int64? = nil,
        revokedAtMs: Int64? = nil,
        kind: WallDeviceKind? = nil,
        status: WallDeviceStatus? = nil,
        version: Int64 = 1
    ) {
        self.id = id
        self.name = name
        self.kind = kind ?? WallDeviceKind.infer(appVersion: appVersion, name: name)
        self.scope = scope
        self.mode = mode
        self.ambientStart = ambientStart
        self.appVersion = appVersion
        self.pairedBy = pairedBy
        self.lastSeenMs = lastSeenMs
        self.revokedAtMs = revokedAtMs
        if let status {
            self.status = status
        } else if revokedAtMs != nil {
            self.status = .revoked
        } else if lastSeenMs != nil {
            self.status = .online
        } else {
            self.status = .offline
        }
        self.version = version
    }

    public var isRevoked: Bool {
        revokedAtMs != nil || status == .revoked
    }

    public var wallMode: Guildhall_V1_WallMode {
        switch mode.lowercased() {
        case "summary", "wall_mode_summary": return .summary
        case "ambient", "wall_mode_ambient": return .ambient
        default: return .full
        }
    }

    public var scopeProjectIDs: [String] {
        let trimmed = scope.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty || trimmed == "all" { return [] }
        return trimmed
            .split(separator: ",")
            .map { part in
                let s = part.trimmingCharacters(in: .whitespacesAndNewlines)
                if s.hasPrefix("project:") { return String(s.dropFirst("project:".count)) }
                return s
            }
            .filter { !$0.isEmpty }
    }

    /// Revoked wall rows remain visible for 30 days for the audit trail (WP-320 step 6).
    public func isVisible(at nowMs: Int64) -> Bool {
        guard let revoked = revokedAtMs else { return true }
        return (nowMs - revoked) <= Self.revokedRetentionMs
    }

    public static func from(_ w: Guildhall_V1_WallDevice) -> AdminWallDeviceItem {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let lastSeen: Int64? = w.hasLastSeen ? w.lastSeen : nil
        let revokedAt: Int64? = w.hasRevokedAt ? w.revokedAt : nil
        let resolvedStatus: WallDeviceStatus
        if revokedAt != nil {
            resolvedStatus = .revoked
        } else if let seen = lastSeen, (nowMs - seen) <= 120_000 {
            resolvedStatus = .online
        } else {
            resolvedStatus = .offline
        }
        return AdminWallDeviceItem(
            id: w.id,
            name: w.name,
            scope: w.scope.isEmpty ? "all" : w.scope,
            mode: w.mode == .unspecified ? Guildhall_V1_WallMode.full.protoEnumName : w.mode.protoEnumName,
            ambientStart: w.hasAmbientStart ? w.ambientStart : nil,
            appVersion: w.appVersion.isEmpty ? "0.1.0" : w.appVersion,
            pairedBy: w.pairedBy,
            lastSeenMs: lastSeen,
            revokedAtMs: revokedAt,
            kind: WallDeviceKind.infer(appVersion: w.appVersion, name: w.name),
            status: resolvedStatus,
            version: max(1, w.version)
        )
    }
}

/// Pair dialog input (WP-320 step 4: defaults to name "Team room TV", scope "all", mode Full, ambient 19:00).
public struct WallPairInput: Sendable, Equatable {
    public var code: String
    public var name: String
    public var scope: String
    public var mode: Guildhall_V1_WallMode
    public var ambientStart: String?
    public var kind: WallDeviceKind
    public var isHubLocalSession: Bool

    public init(
        code: String = "",
        name: String = "Team room TV",
        scope: String = "all",
        mode: Guildhall_V1_WallMode = .full,
        ambientStart: String? = "19:00",
        kind: WallDeviceKind = .appleTV,
        isHubLocalSession: Bool = false
    ) {
        self.code = code
        self.name = name
        self.scope = scope
        self.mode = mode
        self.ambientStart = ambientStart
        self.kind = kind
        self.isHubLocalSession = isHubLocalSession
    }
}

/// One message line in a `Full`-mode P27 preview frame.
public struct WallPreviewThreadLine: Sendable, Equatable, Identifiable {
    public var id: String { "\(atMs)-\(senderName)-\(text.prefix(12))" }
    public let senderName: String
    public let text: String
    public let atMs: Int64
    public let isAgent: Bool

    public init(senderName: String, text: String, atMs: Int64, isAgent: Bool) {
        self.senderName = senderName
        self.text = text
        self.atMs = atMs
        self.isAgent = isAgent
    }
}

/// One shared thread tile in a P27 preview frame (private threads are NEVER present — D2).
public struct WallPreviewThread: Sendable, Equatable, Identifiable {
    public var id: String { threadID }
    public let threadID: String
    public let projectID: String
    public let title: String
    public let status: String
    public let stageLabel: String
    public let activeMemberNames: [String]
    /// Strictly populated ONLY in `.full` mode; empty in `.summary` and `.ambient`.
    public let recentLines: [WallPreviewThreadLine]

    public init(
        threadID: String,
        projectID: String,
        title: String,
        status: String,
        stageLabel: String = "Development",
        activeMemberNames: [String] = [],
        recentLines: [WallPreviewThreadLine] = []
    ) {
        self.threadID = threadID
        self.projectID = projectID
        self.title = title
        self.status = status
        self.stageLabel = stageLabel
        self.activeMemberNames = activeMemberNames
        self.recentLines = recentLines
    }
}

/// Candidate thread input to `WallPreviewProjector` (including private threads to verify D2 filtering).
public struct WallPreviewCandidateThread: Sendable, Equatable {
    public let threadID: String
    public let projectID: String
    public let title: String
    public let status: String
    public let stageLabel: String
    public let isPrivate: Bool
    public let activeMemberNames: [String]
    public let recentLines: [WallPreviewThreadLine]

    public init(
        threadID: String,
        projectID: String,
        title: String,
        status: String,
        stageLabel: String = "Development",
        isPrivate: Bool = false,
        activeMemberNames: [String] = [],
        recentLines: [WallPreviewThreadLine] = []
    ) {
        self.threadID = threadID
        self.projectID = projectID
        self.title = title
        self.status = status
        self.stageLabel = stageLabel
        self.isPrivate = isPrivate
        self.activeMemberNames = activeMemberNames
        self.recentLines = recentLines
    }
}

/// 1 fps P27 live preview frame rendered beside the Wall devices table in P18 › Walls (WP-320).
public struct WallPreviewSnapshot: Sendable, Equatable {
    public let wallID: String
    public let wallName: String
    public let mode: Guildhall_V1_WallMode
    public let scope: String
    public let frameNumber: Int
    public let generatedAtMs: Int64
    public let threads: [WallPreviewThread]
    public let sharedThreadCount: Int
    public let runningJobTitle: String?
    public let runningJobRoute: String?
    public let queueLength: Int32
    /// Strictly populated ONLY in `.full` mode; empty in `.summary` and `.ambient`.
    public let buildLogTail: [String]
    public let heavyWindowStart: String
    public let heavyWindowEnd: String
    public let daySummaryLines: [String]
    public let tomorrowScheduleLines: [String]
    public let is8GBHub: Bool

    public init(
        wallID: String,
        wallName: String,
        mode: Guildhall_V1_WallMode,
        scope: String,
        frameNumber: Int,
        generatedAtMs: Int64,
        threads: [WallPreviewThread],
        sharedThreadCount: Int,
        runningJobTitle: String?,
        runningJobRoute: String?,
        queueLength: Int32,
        buildLogTail: [String],
        heavyWindowStart: String,
        heavyWindowEnd: String,
        daySummaryLines: [String],
        tomorrowScheduleLines: [String],
        is8GBHub: Bool
    ) {
        self.wallID = wallID
        self.wallName = wallName
        self.mode = mode
        self.scope = scope
        self.frameNumber = frameNumber
        self.generatedAtMs = generatedAtMs
        self.threads = threads
        self.sharedThreadCount = sharedThreadCount
        self.runningJobTitle = runningJobTitle
        self.runningJobRoute = runningJobRoute
        self.queueLength = queueLength
        self.buildLogTail = buildLogTail
        self.heavyWindowStart = heavyWindowStart
        self.heavyWindowEnd = heavyWindowEnd
        self.daySummaryLines = daySummaryLines
        self.tomorrowScheduleLines = tomorrowScheduleLines
        self.is8GBHub = is8GBHub
    }

    /// Concatenates every text payload carried by this preview frame for D2 & Summary-mode verification.
    public func allPayloadText() -> String {
        var parts: [String] = [wallName, scope, runningJobTitle ?? "", runningJobRoute ?? ""]
        for t in threads {
            parts.append(t.threadID)
            parts.append(t.projectID)
            parts.append(t.title)
            parts.append(t.status)
            parts.append(t.stageLabel)
            parts.append(contentsOf: t.activeMemberNames)
            for l in t.recentLines {
                parts.append(l.senderName)
                parts.append(l.text)
            }
        }
        parts.append(contentsOf: buildLogTail)
        parts.append(contentsOf: daySummaryLines)
        parts.append(contentsOf: tomorrowScheduleLines)
        return parts.joined(separator: "\n")
    }
}

/// Deterministic D2-enforcing P27 preview projector shared by live and fake Wall preview paths.
public enum WallPreviewProjector {
    public static func project(
        device: AdminWallDeviceItem,
        candidates: [WallPreviewCandidateThread],
        runningJobTitle: String?,
        runningJobRoute: String?,
        queueLength: Int32,
        rawBuildLogTail: [String],
        heavyWindowStart: String,
        heavyWindowEnd: String,
        is8GBHub: Bool,
        frameNumber: Int,
        nowMs: Int64
    ) -> WallPreviewSnapshot {
        // 1. D2 HARD BARRIER: exclude private threads BEFORE scope or mode filtering!
        let sharedOnly = candidates.filter { !$0.isPrivate }

        // 2. Scope filtering (`all` or chosen project IDs)
        let allowedProjects = Set(device.scopeProjectIDs)
        let scoped = allowedProjects.isEmpty
            ? sharedOnly
            : sharedOnly.filter { allowedProjects.contains($0.projectID) }

        let mode = device.wallMode
        let projectedThreads: [WallPreviewThread]
        let projectedLogs: [String]
        let daySummary: [String]
        let tomorrowSchedule: [String]

        switch mode {
        case .full, .unspecified:
            projectedThreads = scoped.map { t in
                WallPreviewThread(
                    threadID: t.threadID,
                    projectID: t.projectID,
                    title: t.title,
                    status: t.status,
                    stageLabel: t.stageLabel,
                    activeMemberNames: t.activeMemberNames,
                    recentLines: t.recentLines
                )
            }
            projectedLogs = rawBuildLogTail
            daySummary = []
            tomorrowSchedule = []

        case .summary:
            // Summary mode: counts, stage & step labels ONLY — strictly ZERO message text or log tails!
            projectedThreads = scoped.map { t in
                WallPreviewThread(
                    threadID: t.threadID,
                    projectID: t.projectID,
                    title: t.title,
                    status: t.status,
                    stageLabel: t.stageLabel,
                    activeMemberNames: t.activeMemberNames,
                    recentLines: []
                )
            }
            projectedLogs = []
            daySummary = []
            tomorrowSchedule = []

        case .ambient:
            projectedThreads = []
            projectedLogs = []
            daySummary = [
                "Shared threads active today: \(scoped.count)",
                "Build queue waiting: \(queueLength)",
            ]
            tomorrowSchedule = [
                "08:30 Morning brief (shared progress)",
                "Heavy-job window \(heavyWindowStart)–\(heavyWindowEnd)",
            ]

        case .UNRECOGNIZED:
            projectedThreads = []
            projectedLogs = []
            daySummary = []
            tomorrowSchedule = []
        }

        return WallPreviewSnapshot(
            wallID: device.id,
            wallName: device.name,
            mode: mode == .unspecified ? .full : mode,
            scope: device.scope,
            frameNumber: frameNumber,
            generatedAtMs: nowMs,
            threads: projectedThreads,
            sharedThreadCount: scoped.count,
            runningJobTitle: runningJobTitle,
            runningJobRoute: runningJobRoute,
            queueLength: queueLength,
            buildLogTail: projectedLogs,
            heavyWindowStart: heavyWindowStart,
            heavyWindowEnd: heavyWindowEnd,
            daySummaryLines: daySummary,
            tomorrowScheduleLines: tomorrowSchedule,
            is8GBHub: is8GBHub
        )
    }
}

public struct AdminDiagnosticsPolicyState: Sendable, Equatable {
    public var crashReportsEnabled: Bool
    public var retentionDays: Int32
    public var version: Int64

    public init(crashReportsEnabled: Bool = true, retentionDays: Int32 = 90, version: Int64 = 1) {
        self.crashReportsEnabled = crashReportsEnabled
        self.retentionDays = retentionDays
        self.version = version
    }

    public static func from(_ p: Guildhall_V1_DiagnosticsPolicy) -> AdminDiagnosticsPolicyState {
        AdminDiagnosticsPolicyState(
            crashReportsEnabled: p.crashReportsEnabled,
            retentionDays: p.retentionDays,
            version: p.version
        )
    }
}

public struct AdminClientErrorGroupItem: Sendable, Equatable, Identifiable {
    public var id: String { stackHash }
    public let stackHash: String
    public let count: Int32
    public let firstSeenMs: Int64
    public let lastSeenMs: Int64
    public let platforms: [String]
    public let appVersions: [String]
    public let memberCount: Int32
    public let sample: MyDiagnosticReportItem

    public init(
        stackHash: String,
        count: Int32,
        firstSeenMs: Int64,
        lastSeenMs: Int64,
        platforms: [String],
        appVersions: [String],
        memberCount: Int32,
        sample: MyDiagnosticReportItem
    ) {
        self.stackHash = stackHash
        self.count = count
        self.firstSeenMs = firstSeenMs
        self.lastSeenMs = lastSeenMs
        self.platforms = platforms
        self.appVersions = appVersions
        self.memberCount = memberCount
        self.sample = sample
    }

    public static func from(_ g: Guildhall_V1_ClientErrorGroup) -> AdminClientErrorGroupItem {
        AdminClientErrorGroupItem(
            stackHash: g.stackHash,
            count: g.count,
            firstSeenMs: g.firstSeen,
            lastSeenMs: g.lastSeen,
            platforms: g.platforms.map(\.protoEnumName),
            appVersions: g.appVersions,
            memberCount: g.memberCount,
            sample: .from(g.sample)
        )
    }
}

public struct AdminHubLogsExportResult: Sendable, Equatable {
    public let filename: String
    public let byteCount: Int
    public let data: Data
    public let exportedAtMs: Int64

    public init(filename: String, data: Data, exportedAtMs: Int64) {
        self.filename = filename
        self.byteCount = data.count
        self.data = data
        self.exportedAtMs = exportedAtMs
    }
}

public struct AdminHealthPayload: Sendable, Equatable {
    public let detail: AdminHubStatusDetail
    public let alerts: [AlertRecord]
    public let hermes: [AdminHermesProcessItem]
    public let hermesCap: Int32
    public let executors: [AdminExecutorItem]
    public let executorSlotsTotal: Int32
    public let locks: [AdminLockItem]
    public let missedJobs: [AdminMissedJobItem]
    public let watchdogEvents: [AdminWatchdogEventItem]
    public let assignableAdmins: [MemberRefState]

    public init(
        detail: AdminHubStatusDetail,
        alerts: [AlertRecord],
        hermes: [AdminHermesProcessItem],
        hermesCap: Int32,
        executors: [AdminExecutorItem],
        executorSlotsTotal: Int32,
        locks: [AdminLockItem],
        missedJobs: [AdminMissedJobItem],
        watchdogEvents: [AdminWatchdogEventItem],
        assignableAdmins: [MemberRefState]
    ) {
        self.detail = detail
        self.alerts = alerts
        self.hermes = hermes
        self.hermesCap = hermesCap
        self.executors = executors
        self.executorSlotsTotal = executorSlotsTotal
        self.locks = locks
        self.missedJobs = missedJobs
        self.watchdogEvents = watchdogEvents
        self.assignableAdmins = assignableAdmins
    }
}

public struct AdminQueuePayload: Sendable, Equatable {
    public let jobs: [BuildJobRecord]
    public let queuePaused: Bool
    public let pausedBy: String
    public let nodes: [BuildNodeRecord]
    public let nodeJobsRunByID: [String: Int]
    public let cloudRunners: [CloudRunnerRecord]

    public init(
        jobs: [BuildJobRecord],
        queuePaused: Bool,
        pausedBy: String = "",
        nodes: [BuildNodeRecord],
        nodeJobsRunByID: [String: Int] = [:],
        cloudRunners: [CloudRunnerRecord] = []
    ) {
        self.jobs = jobs
        self.queuePaused = queuePaused
        self.pausedBy = pausedBy
        self.nodes = nodes
        self.nodeJobsRunByID = nodeJobsRunByID
        self.cloudRunners = cloudRunners
    }
}

public struct AdminStoragePayload: Sendable, Equatable {
    public let cleanupRuns: [AdminCleanupRunItem]
    public let cleanupPolicyYAML: String
    public let largestFolders: [AdminStorageFolderUsage]
    public let unsavedWorktrees: [AdminUnsavedWorktreeItem]
    public let archiveRemote: AdminArchiveRemoteSummary?
    public let backupTargets: [AdminBackupTargetSummary]

    public init(
        cleanupRuns: [AdminCleanupRunItem],
        cleanupPolicyYAML: String,
        largestFolders: [AdminStorageFolderUsage],
        unsavedWorktrees: [AdminUnsavedWorktreeItem],
        archiveRemote: AdminArchiveRemoteSummary?,
        backupTargets: [AdminBackupTargetSummary]
    ) {
        self.cleanupRuns = cleanupRuns
        self.cleanupPolicyYAML = cleanupPolicyYAML
        self.largestFolders = largestFolders
        self.unsavedWorktrees = unsavedWorktrees
        self.archiveRemote = archiveRemote
        self.backupTargets = backupTargets
    }
}

public struct AdminDiagnosticsPayload: Sendable, Equatable {
    public let policy: AdminDiagnosticsPolicyState
    public let groups: [AdminClientErrorGroupItem]

    public init(policy: AdminDiagnosticsPolicyState, groups: [AdminClientErrorGroupItem]) {
        self.policy = policy
        self.groups = groups
    }
}

/// Service boundary for all P18 Admin · Hub and operations RPCs.
public protocol AdminHubServiceClient: Sendable {
    func loadHealthTab() async throws -> AdminHealthPayload
    func loadQueueTab() async throws -> AdminQueuePayload
    func loadStorageTab() async throws -> AdminStoragePayload
    func loadWallsTab() async throws -> [AdminWallDeviceItem]
    func loadDiagnosticsTab() async throws -> AdminDiagnosticsPayload

    // Health & alerts mutations
    func ackAlert(alertID: String, note: String?) async throws -> AlertRecord
    func assignAlert(alertID: String, toMemberID: String, note: String?) async throws -> AlertRecord
    func addAlertNote(alertID: String, note: String) async throws -> AlertRecord
    func resolveAlert(alertID: String, note: String) async throws -> AlertRecord
    func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async throws -> HubProfileState
    func requestGuilddRestart(reason: String) async throws
    func stopExecutor(executorID: String, reason: String) async throws
    func releaseExpiredLock(resource: String, fencingToken: Int64) async throws
    func runMissedJob(job: String, dueAtMs: Int64) async throws -> AdminMissedJobItem
    func setKillSwitch(on: Bool, scope: String, includeBuildIntake: Bool, reason: String) async throws -> KillSwitchStatusState

    // Queue & nodes mutations
    func pauseQueue(reason: String) async throws
    func resumeQueue() async throws
    func setJobPriority(jobID: String, priority: Guildhall_V1_JobPriority) async throws -> BuildJobRecord
    func cancelJob(jobID: String, reason: String) async throws
    func runHeavyJobsNow(reason: String) async throws -> WindowStatusState
    func createBuildNodeToken(name: String, os: Guildhall_V1_NodeOs, labels: [String]) async throws -> AdminNodeEnrolmentResult
    func createBuildNodeToken(name: String, os: Guildhall_V1_NodeOs, labels: [String], overflow: Bool, trustedSigning: Bool) async throws -> AdminNodeEnrolmentResult
    func getBuildNodeStatus(nodeID: String) async throws -> (node: BuildNodeRecord, checks: [AdminNodeWizardCheck])
    func runNodeSmokeJob(nodeID: String) async throws -> AdminNodeSmokeJobResult
    func setNodeOverflow(nodeID: String, expectedVersion: Int64, overflow: Bool) async throws -> BuildNodeRecord
    func setNodeTrustedSigning(nodeID: String, trustedSigning: Bool) async throws -> BuildNodeRecord
    func drainBuildNode(nodeID: String, enable: Bool) async throws -> BuildNodeRecord
    func revokeBuildNode(nodeID: String, reason: String) async throws -> BuildNodeRecord

    // WP-188 Exclusive window editor
    func getExclusiveWindow() async throws -> ExclusiveWindowConfig
    func saveExclusiveWindow(_ config: ExclusiveWindowConfig) async throws -> SaveExclusiveWindowResult

    // WP-189 Storage, Archive & Backups
    func getArchiveRemoteDetail() async throws -> AdminArchiveRemoteDetail?
    func saveArchiveRemote(_ input: AdminArchiveRemoteSaveInput) async throws -> AdminArchiveRemoteDetail
    func testArchiveRemote(useSaved: Bool, draft: AdminArchiveRemoteTestInput?) async throws -> AdminTestResultItem
    func listBackupTargetDetails() async throws -> [AdminBackupTargetDetail]
    func saveBackupTarget(_ input: AdminBackupTargetSaveInput) async throws -> AdminBackupTargetDetail
    func deleteBackupTarget(id: String, confirmName: String) async throws
    func testBackupTarget(id: String?, draft: AdminBackupTargetSaveInput?) async throws -> AdminTestResultItem
    func runBackupTest(targetID: String) async throws -> AdminTestResultItem
    func runRestoreTest(targetID: String, setID: String?) async throws -> AdminRestoreDrillItem
    func listRestoreDrills() async throws -> [AdminRestoreDrillItem]

    // WP-191 Cloud runners
    func saveCloudRunner(_ input: AdminCloudRunnerSaveInput) async throws -> CloudRunnerRecord
    func setCloudRunnerEnabled(id: String, enabled: Bool) async throws -> CloudRunnerRecord
    func testCloudRunner(id: String) async throws -> AdminCloudRunnerTestResult
    func deleteCloudRunner(id: String, confirmName: String) async throws

    // Storage mutations
    func runCleanupNow(level: Int32) async throws -> AdminCleanupRunItem

    // WP-320 Wall devices & P27 live preview
    func pairWallDevice(_ input: WallPairInput) async throws -> AdminWallDeviceItem
    func updateWallDevice(
        id: String,
        name: String?,
        scope: String?,
        mode: Guildhall_V1_WallMode?,
        ambientStart: String?,
        clearAmbientStart: Bool,
        expectedVersion: Int64
    ) async throws -> AdminWallDeviceItem
    func revokeWallDevice(id: String) async throws -> AdminWallDeviceItem
    func getWallPreview(wallID: String, frameNumber: Int) async throws -> WallPreviewSnapshot

    // Diagnostics mutations
    func setDiagnosticsPolicy(crashReportsEnabled: Bool, retentionDays: Int32, expectedVersion: Int64) async throws -> AdminDiagnosticsPolicyState
    func exportHubLogs() async throws -> AdminHubLogsExportResult
}

/// Live Connect RPC adapter backed by `GuildKitNet.RPCClient`.
public final class RPCAdminHubServiceClient: AdminHubServiceClient, Sendable {
    internal let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func loadHealthTab() async throws -> AdminHealthPayload {
        let statusResp = try await rpc.getHubStatus()
        let profileResp = try? await rpc.getHubProfile()
        var listAlertsReq = Guildhall_V1_ListAlertsRequest()
        listAlertsReq.state = .all
        listAlertsReq.pageSize = 200
        let alertsResp = try? await rpc.listAlerts(listAlertsReq)
        let hermesResp = try? await rpc.getHermesStatus()
        let execResp = try? await rpc.listExecutors()
        let locksResp = try? await rpc.listLocks()
        let missedResp = try? await rpc.listMissedJobs()
        let membersResp = try? await rpc.listAdminMembers()

        var auditReq = Guildhall_V1_QueryAuditRequest()
        auditReq.action = ["hub.watchdog_restarted", "hub.safe_mode"]
        auditReq.pageSize = 20
        let watchdogAudit = try? await rpc.queryAudit(auditReq)

        let detail = AdminHubStatusDetail(
            status: statusResp.hasStatus ? .from(statusResp.status) : HubStatusState(),
            hermesLive: statusResp.hermesLive,
            hermesCap: statusResp.hermesCap,
            executorsLive: statusResp.executorsLive,
            executorsCap: statusResp.executorsCap,
            turnsRunning: statusResp.turnsRunning,
            turnsCap: statusResp.turnsCap,
            drainingTurns: statusResp.drainingTurns,
            bootID: statusResp.bootID,
            guilddVersion: statusResp.guilddVersion,
            uptimeSeconds: statusResp.uptimeS,
            profileCaps: profileResp?.caps ?? [:]
        )

        let watchdogs: [AdminWatchdogEventItem] = (watchdogAudit?.records ?? []).map { rec in
            AdminWatchdogEventItem(
                id: "wd_\(rec.seq)",
                atMs: rec.at,
                source: rec.actor.isEmpty ? "watchdog" : rec.actor,
                summary: "\(rec.action) · \(rec.detailsJson)",
                severity: rec.action.contains("safe_mode") ? "critical" : "warning"
            )
        }

        let admins: [MemberRefState] = (membersResp?.members ?? []).filter { m in
            m.isOwner || m.roles.contains(where: { $0.role == .admin || $0.role == .superAdmin })
        }.map { MemberRefState(memberID: $0.id, name: $0.name) }

        return AdminHealthPayload(
            detail: detail,
            alerts: (alertsResp?.alerts ?? []).map(AlertRecord.from),
            hermes: (hermesResp?.processes ?? []).map(AdminHermesProcessItem.from),
            hermesCap: hermesResp?.cap ?? statusResp.hermesCap,
            executors: (execResp?.executors ?? []).map(AdminExecutorItem.from),
            executorSlotsTotal: execResp?.slotsTotal ?? statusResp.executorsCap,
            locks: (locksResp?.locks ?? []).map(AdminLockItem.from),
            missedJobs: (missedResp?.jobs ?? []).map(AdminMissedJobItem.from),
            watchdogEvents: watchdogs,
            assignableAdmins: admins
        )
    }

    public func loadQueueTab() async throws -> AdminQueuePayload {
        let queueResp = try await rpc.listQueue(includeRecent: true)
        let nodesResp = try await rpc.listBuildNodes()
        let runnersResp = try? await rpc.listCloudRunners()

        let jobs = queueResp.jobs.map(BuildJobRecord.from)

        var jobsRunByNode: [String: Int] = [:]
        for job in jobs where !job.nodeID.isEmpty {
            jobsRunByNode[job.nodeID, default: 0] += 1
        }

        return AdminQueuePayload(
            jobs: jobs,
            queuePaused: queueResp.status.paused,
            pausedBy: queueResp.status.pausedBy,
            nodes: nodesResp.nodes.map(BuildNodeRecord.from),
            nodeJobsRunByID: jobsRunByNode,
            cloudRunners: (runnersResp?.runners ?? []).map(CloudRunnerRecord.from)
        )
    }

    public func loadStorageTab() async throws -> AdminStoragePayload {
        let runsResp = try await rpc.listCleanupRuns()
        let policyResp = try? await rpc.getCleanupPolicy()
        let archiveResp = try? await rpc.getArchiveRemote()
        let targetsResp = try? await rpc.listBackupTargets()

        return AdminStoragePayload(
            cleanupRuns: runsResp.runs.map(AdminCleanupRunItem.from),
            cleanupPolicyYAML: policyResp?.policy.yaml ?? "",
            largestFolders: [],
            unsavedWorktrees: [],
            archiveRemote: archiveResp?.hasRemote == true ? .from(archiveResp!.remote) : nil,
            backupTargets: (targetsResp?.targets ?? []).map(AdminBackupTargetSummary.from)
        )
    }

    public func loadWallsTab() async throws -> [AdminWallDeviceItem] {
        let resp = try await rpc.listWalls()
        return resp.walls.map(AdminWallDeviceItem.from)
    }

    public func loadDiagnosticsTab() async throws -> AdminDiagnosticsPayload {
        let policyResp = try await rpc.getDiagnosticsPolicy()
        let errorsResp = try await rpc.listClientErrors()
        return AdminDiagnosticsPayload(
            policy: policyResp.hasPolicy ? .from(policyResp.policy) : AdminDiagnosticsPolicyState(),
            groups: errorsResp.groups.map(AdminClientErrorGroupItem.from)
        )
    }

    public func ackAlert(alertID: String, note: String?) async throws -> AlertRecord {
        let resp = try await rpc.ackAlert(alertID: alertID, note: note)
        return .from(resp.alert)
    }

    public func assignAlert(alertID: String, toMemberID: String, note: String?) async throws -> AlertRecord {
        let resp = try await rpc.assignAlert(alertID: alertID, toMemberID: toMemberID, note: note)
        return .from(resp.alert)
    }

    public func addAlertNote(alertID: String, note: String) async throws -> AlertRecord {
        let resp = try await rpc.ackAlert(alertID: alertID, note: note)
        return .from(resp.alert)
    }

    public func resolveAlert(alertID: String, note: String) async throws -> AlertRecord {
        let resolvedNote = note.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty ? "Resolved" : note
        let resp = try await rpc.resolveAlert(alertID: alertID, note: resolvedNote)
        return .from(resp.alert)
    }

    public func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async throws -> HubProfileState {
        let resp = try await rpc.setHubProfile(name: name, reason: reason)
        return .from(resp.profile)
    }

    public func requestGuilddRestart(reason: String) async throws {
        // Trigger profile confirmation or restart-needed audit through SettingsService.
        _ = try? await rpc.updateSettings(
            scope: .hub,
            key: "hub.restart_requested",
            valueJSON: "{\"reason\":\"\(reason.replacingOccurrences(of: "\"", with: "'"))\"}",
            expectedVersion: 0
        )
    }

    public func stopExecutor(executorID: String, reason: String) async throws {
        _ = try await rpc.stopExecutor(executorID: executorID, reason: reason)
    }

    public func releaseExpiredLock(resource: String, fencingToken: Int64) async throws {
        _ = try await rpc.releaseExpiredLock(resource: resource, fencingToken: fencingToken)
    }

    public func runMissedJob(job: String, dueAtMs: Int64) async throws -> AdminMissedJobItem {
        let resp = try await rpc.runMissedJob(job: job, dueAt: dueAtMs)
        return .from(resp.job)
    }

    public func setKillSwitch(on: Bool, scope: String, includeBuildIntake: Bool, reason: String) async throws -> KillSwitchStatusState {
        let resp = try await rpc.killSwitch(on: on, scope: scope, includeBuildIntake: includeBuildIntake, reason: reason)
        return KillSwitchStatusState(on: resp.status.on, scope: resp.status.scope, includeBuildIntake: resp.status.includeBuildIntake)
    }

    public func pauseQueue(reason: String) async throws {
        _ = try await rpc.pauseQueue(reason: reason)
    }

    public func resumeQueue() async throws {
        _ = try await rpc.resumeQueue()
    }

    public func setJobPriority(jobID: String, priority: Guildhall_V1_JobPriority) async throws -> BuildJobRecord {
        let resp = try await rpc.setJobPriority(jobID: jobID, priority: priority)
        return .from(resp.job)
    }

    public func cancelJob(jobID: String, reason: String) async throws {
        _ = try await rpc.cancelJob(jobID: jobID, reason: reason)
    }

    public func runHeavyJobsNow(reason: String) async throws -> WindowStatusState {
        let resp = try await rpc.runHeavyJobsNow(reason: reason)
        return .from(resp.window)
    }

    public func createBuildNodeToken(name: String, os: Guildhall_V1_NodeOs, labels: [String]) async throws -> AdminNodeEnrolmentResult {
        let resp = try await rpc.createBuildNodeToken(name: name, os: os, labels: labels)
        return AdminNodeEnrolmentResult(
            node: .from(resp.node),
            oneTimeToken: resp.oneTimeToken,
            installCommand: resp.installCommand,
            tokenExpiresAtMs: resp.tokenExpiresAt,
            runbookLink: resp.runbookLink
        )
    }

    public func setNodeOverflow(nodeID: String, expectedVersion: Int64, overflow: Bool) async throws -> BuildNodeRecord {
        var req = Guildhall_V1_UpdateBuildNodeRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = nodeID
        req.expectedVersion = expectedVersion
        req.overflow = overflow
        let resp = try await rpc.updateBuildNode(req)
        return .from(resp.node)
    }

    public func setNodeTrustedSigning(nodeID: String, trustedSigning: Bool) async throws -> BuildNodeRecord {
        let resp = try await rpc.setNodeTrustedSigning(id: nodeID, trustedSigning: trustedSigning)
        return .from(resp.node)
    }

    public func drainBuildNode(nodeID: String, enable: Bool) async throws -> BuildNodeRecord {
        let resp = try await rpc.drainBuildNode(nodeID: nodeID, enable: enable)
        return .from(resp.node)
    }

    public func revokeBuildNode(nodeID: String, reason: String) async throws -> BuildNodeRecord {
        let resp = try await rpc.revokeBuildNode(id: nodeID, reason: reason)
        return .from(resp.node)
    }

    public func runCleanupNow(level: Int32) async throws -> AdminCleanupRunItem {
        let resp = try await rpc.runCleanupNow(level: level)
        return .from(resp.run)
    }

    public func setDiagnosticsPolicy(crashReportsEnabled: Bool, retentionDays: Int32, expectedVersion: Int64) async throws -> AdminDiagnosticsPolicyState {
        let resp = try await rpc.setDiagnosticsPolicy(
            crashReportsEnabled: crashReportsEnabled,
            retentionDays: retentionDays,
            expectedVersion: expectedVersion
        )
        return .from(resp.policy)
    }

    public func exportHubLogs() async throws -> AdminHubLogsExportResult {
        let data = try await rpc.exportHubLogs()
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        return AdminHubLogsExportResult(filename: "guildhall-hub-logs-24h.zip", data: data, exportedAtMs: nowMs)
    }
}

// MARK: - Stateful Fake for P18 Admin · Hub and operations Acceptance Tests

public actor FakeAdminHubServiceClient: AdminHubServiceClient {
    public struct AuditEntry: Sendable, Equatable {
        public let action: String
        public let target: String
        public let actor: String
        public let detail: String
    }

    public var actorName: String
    public var detail: AdminHubStatusDetail
    public var alerts: [AlertRecord]
    public var hermes: [AdminHermesProcessItem]
    public var executors: [AdminExecutorItem]
    public var locks: [AdminLockItem]
    public var missedJobs: [AdminMissedJobItem]
    public var watchdogEvents: [AdminWatchdogEventItem]
    public var assignableAdmins: [MemberRefState]

    public var jobs: [BuildJobRecord]
    public var queuePaused: Bool
    public var pausedBy: String
    public var nodes: [BuildNodeRecord]
    public var nodeJobsRunByID: [String: Int]
    public var cloudRunners: [CloudRunnerRecord]

    public var cleanupRuns: [AdminCleanupRunItem]
    public var cleanupPolicyYAML: String
    public var largestFolders: [AdminStorageFolderUsage]
    public var unsavedWorktrees: [AdminUnsavedWorktreeItem]
    public var archiveRemote: AdminArchiveRemoteSummary?
    public var backupTargets: [AdminBackupTargetSummary]

    // WP-188 / WP-189 / WP-190 / WP-191 V6 fake state
    public var exclusiveWindowConfig: ExclusiveWindowConfig
    public var archiveRemoteDetail: AdminArchiveRemoteDetail?
    public var backupTargetDetails: [AdminBackupTargetDetail] = []
    public var restoreDrills: [AdminRestoreDrillItem] = []
    public var nodeChecksByID: [String: [AdminNodeWizardCheck]] = [:]
    public var runningJobCloudRunnerIDs: Set<String> = []
    public var simulatedArchiveFailAtCheck: String? = nil
    public var simulatedArchiveHostKeyFingerprint: String = "SHA256:fakeArchiveHostKeyFingerprint256"
    public var simulatedBackupTestFail: Bool = false
    public var simulatedRestoreTestFail: Bool = false
    public var simulatedNodeClockSkewMs: Int64 = 120
    public var simulatedNodeDiskFreePercent: Int32 = 62
    public var simulatedNodeToolchainDiff: [String] = []
    public var simulatedNodeSmokeFail: Bool = false
    public var simulatedCloudTestDelaySeconds: Int = 12
    public var simulatedCloudTestFail: Bool = false
    public var simulatedClockNowMs: Int64? = nil
    public var storedSecretsRedactedCheck: Set<String> = []

    public var walls: [AdminWallDeviceItem]
    public var wallPreviewCandidates: [WallPreviewCandidateThread] = [
        WallPreviewCandidateThread(
            threadID: "thr_shared_wall_1",
            projectID: "prj_core",
            title: "Ship Phase 3 macOS Automations & Archive",
            status: "running",
            stageLabel: "Development",
            isPrivate: false,
            activeMemberNames: ["Lin", "Mei"],
            recentLines: [
                WallPreviewThreadLine(senderName: "Lin", text: "Verified SHA-256 snapshot integrity for Release stage.", atMs: 1_797_119_500_000, isAgent: false),
                WallPreviewThreadLine(senderName: "Hermes", text: "All 3 build targets green on Mac-Studio-Builder.", atMs: 1_797_119_800_000, isAgent: true),
            ]
        ),
        WallPreviewCandidateThread(
            threadID: "thr_shared_wall_2",
            projectID: "prj_mobile",
            title: "Android P10–P26 verification pass",
            status: "idle",
            stageLabel: "Testing",
            isPrivate: false,
            activeMemberNames: ["Zhao"],
            recentLines: [
                WallPreviewThreadLine(senderName: "Zhao", text: "Snapshot matrix passed for zh-Hans and en.", atMs: 1_797_118_900_000, isAgent: false),
            ]
        ),
        // D2 verification probe: MUST NEVER appear in any wall snapshot or preview in ANY mode!
        WallPreviewCandidateThread(
            threadID: "thr_private_secret_d2",
            projectID: "prj_core",
            title: "Private HR salary notes",
            status: "idle",
            stageLabel: "Private",
            isPrivate: true,
            activeMemberNames: ["Lin"],
            recentLines: [
                WallPreviewThreadLine(senderName: "Lin", text: "TOP_SECRET_PRIVATE_THREAD_TEXT_NEVER_ON_WALL", atMs: 1_797_119_900_000, isAgent: false),
            ]
        ),
    ]
    public var wallPreviewLogTail: [String] = [
        "[build] swift test --package-path apple/GuildHallMac",
        "[build] 76/76 tests passed (0 skipped)",
    ]

    public var diagnosticsPolicy: AdminDiagnosticsPolicyState
    public var clientErrorGroups: [AdminClientErrorGroupItem]

    // Fault & delay injection for testing loading skeletons (>150 ms) and error states on every tab!
    public var delayNsByTab: [AdminHubTab: UInt64] = [:]
    public var errorReasonByTab: [AdminHubTab: String] = [:]

    // Observability for acceptance tests
    public internal(set) var auditEntries: [AuditEntry] = []
    public internal(set) var windowChangedEventCount: Int = 0
    public internal(set) var lastWindowChangedAudit: (oldValue: String, newValue: String)? = nil
    public private(set) var stoppedEscalationAlertIDs: Set<String> = []
    public private(set) var notifiedAssignees: [(alertID: String, memberID: String)] = []
    public private(set) var restartRequestedCount: Int = 0
    public private(set) var exportedLogCount: Int = 0

    public init(
        actorName: String = "Lin (Admin)",
        isLean8GB: Bool = true,
        rosterConfigured: Bool = false
    ) {
        self.actorName = actorName
        let profile = HubProfileState(
            name: isLean8GB ? Guildhall_V1_ProfileName.lean.protoEnumName : Guildhall_V1_ProfileName.standard.protoEnumName,
            memoryBytes: isLean8GB ? 8_589_934_592 : 17_179_869_184,
            diskClass: isLean8GB ? "small" : "medium",
            forced: false,
            restartNeeded: false,
            displayName: isLean8GB ? "8 GB baseline" : "16 GB",
            displayKey: isLean8GB ? "hub.profile.chip.lean" : "hub.profile.chip.standard",
            detected: isLean8GB ? Guildhall_V1_ProfileName.lean.protoEnumName : Guildhall_V1_ProfileName.standard.protoEnumName
        )
        let onDuty = rosterConfigured
            ? OnDutyNowState(
                primary: OnDutyPersonState(memberID: "mem_wei", name: "Wei", until: 1_797_206_400_000),
                backup: OnDutyPersonState(memberID: "mem_lin", name: "Lin", until: 1_797_206_400_000),
                rosterConfigured: true
            )
            : OnDutyNowState(primary: nil, backup: nil, rosterConfigured: false)

        let status = HubStatusState(
            sentAt: 1_797_120_000_000,
            memory: MemoryStatusState(
                pressure: Guildhall_V1_MemoryPressure.normal.protoEnumName,
                usedBytes: 4_831_838_208,
                totalBytes: profile.memoryBytes,
                swapBytes: 536_870_912,
                compressedBytes: 402_653_184,
                swapWritesTodayBytes: isLean8GB ? 23_622_320_128 : 2_147_483_648
            ),
            disk: DiskStatusState(usedPercent: 64, level: 1, freeBytes: 85_899_345_920),
            queue: HubQueueStatusState(paused: false, pausedBy: "", length: 1, runningJobID: "job_run_1", runningRoute: "hub"),
            profile: profile,
            window: WindowStatusState(
                enabled: true,
                effective: isLean8GB,
                active: false,
                manual: false,
                start: "23:00",
                end: "03:00",
                days: ["mon", "tue", "wed", "thu", "fri", "sat", "sun"],
                nextStartAt: 1_797_141_600_000,
                nextEndAt: 1_797_156_000_000,
                state: isLean8GB ? Guildhall_V1_WindowState.scheduled.protoEnumName : Guildhall_V1_WindowState.notNeeded.protoEnumName,
                heavyJobsWaiting: 1,
                configVersion: 1
            ),
            ups: UpsStatusState(
                present: true,
                onBattery: false,
                percent: 100,
                minutesLeft: 45,
                state: Guildhall_V1_UpsState.normal.protoEnumName
            ),
            killSwitch: KillSwitchStatusState(on: false, scope: "all", includeBuildIntake: false),
            alerts: AlertCountsState(open: 0, critical: 0, warning: 0, info: 0, unacknowledged: 0),
            onDuty: onDuty
        )
        self.detail = AdminHubStatusDetail(
            status: status,
            hermesLive: 1,
            hermesCap: isLean8GB ? 1 : 2,
            executorsLive: 1,
            executorsCap: isLean8GB ? 2 : 4,
            turnsRunning: 1,
            turnsCap: isLean8GB ? 2 : 4,
            bootID: "boot_fake_1",
            guilddVersion: "0.6.0",
            uptimeSeconds: 14_400,
            profileCaps: [
                "hermes_slots": isLean8GB ? "1" : "2",
                "executor_slots": isLean8GB ? "2" : "4",
                "hub_build_slots": "1",
                "window_heavy_job_mem": "4.5 GB",
            ]
        )
        self.alerts = []
        self.hermes = [
            AdminHermesProcessItem(profile: "coordinator", pid: 4102, rssBytes: 268_435_456, startedAtMs: 1_797_105_600_000, state: "running"),
        ]
        self.executors = [
            AdminExecutorItem(id: "exec_1", backend: "claude_code", profile: "lean", pid: 4210, turnID: "trn_1", threadID: "thr_1", rssBytes: 644_245_094, startedAtMs: 1_797_119_000_000, slot: 1),
        ]
        self.locks = [
            AdminLockItem(resource: "guildhall:main", holderTurnID: "trn_old", holderThreadID: "thr_old", holderMemberName: "Alice", holderBootID: "boot_prev", fencingToken: 12, leaseExpiresAtMs: 1_797_110_000_000, heartbeatAtMs: 1_797_109_940_000, expired: true),
        ]
        self.missedJobs = [
            AdminMissedJobItem(job: "nightly_cleanup", dueAtMs: 1_797_112_000_000, state: "missed", reason: "hub_powered_off"),
        ]
        self.watchdogEvents = [
            AdminWatchdogEventItem(id: "wd_1", atMs: 1_797_100_000_000, source: "internal_watchdog", summary: "Recovered from 30s loop stall", severity: "warning"),
        ]
        self.assignableAdmins = [
            MemberRefState(memberID: "mem_lin", name: "Lin (Admin)"),
            MemberRefState(memberID: "mem_wei", name: "Wei (Super Admin)"),
        ]

        self.jobs = [
            BuildJobRecord(
                id: "job_heavy_1",
                kind: Guildhall_V1_JobKind.package.protoEnumName,
                projectID: "prj_core",
                priority: Guildhall_V1_JobPriority.normal.protoEnumName,
                state: Guildhall_V1_JobState.queued.protoEnumName,
                resourceClass: Guildhall_V1_ResourceClass.heavy.protoEnumName,
                route: RouteState(kind: Guildhall_V1_RouteKind.window.protoEnumName, label: "Heavy-job window"),
                position: 1
            ),
        ]
        self.queuePaused = false
        self.pausedBy = ""
        self.nodes = [
            BuildNodeRecord(
                id: "nod_mac_studio",
                name: "Mac-Studio-Builder",
                os: Guildhall_V1_NodeOs.macos.protoEnumName,
                arch: "arm64",
                state: Guildhall_V1_NodeState.online.protoEnumName,
                capabilities: ["xcode:16.2", "swift:6.0", "heavy:true"],
                labels: ["macos", "heavy"],
                trustedSigning: false,
                overflow: true,
                enabled: true,
                version: "0.6.0",
                versionRow: 1
            ),
        ]
        self.nodeJobsRunByID = ["nod_mac_studio": 14]
        self.cloudRunners = []

        self.cleanupRuns = [
            AdminCleanupRunItem(id: "cln_1", level: 1, trigger: "schedule", startedAtMs: 1_797_115_000_000, endedAtMs: 1_797_115_015_000, freedBytes: 1_610_612_736, items: 42),
        ]
        self.cleanupPolicyYAML = "retention_days: 14\ndisk_threshold_warn: 75\ndisk_threshold_hold: 85\n"
        self.largestFolders = [
            AdminStorageFolderUsage(path: "worktrees/", sizeBytes: 18_253_611_008, protectedByDenyList: false),
            AdminStorageFolderUsage(path: "archive/", sizeBytes: 4_294_967_296, protectedByDenyList: true),
            AdminStorageFolderUsage(path: "blobs/", sizeBytes: 9_663_676_416, protectedByDenyList: false),
        ]
        self.unsavedWorktrees = [
            AdminUnsavedWorktreeItem(path: "worktrees/prj_core/wt_active_42", projectName: "Guild Hall Core", branch: "feat/p18-admin", modifiedFiles: 4),
        ]
        self.archiveRemote = nil
        self.backupTargets = []
        self.exclusiveWindowConfig = ExclusiveWindowConfig(
            enabled: true,
            start: "23:00",
            end: "03:00",
            days: ExclusiveWindowLogic.canonicalDays,
            tz: "hub_local",
            hubTimezoneName: "Asia/Shanghai",
            version: 1
        )
        self.archiveRemoteDetail = nil
        self.backupTargetDetails = []
        self.restoreDrills = []
        self.walls = []
        self.diagnosticsPolicy = AdminDiagnosticsPolicyState(crashReportsEnabled: true, retentionDays: 90, version: 1)
        self.clientErrorGroups = []
    }

    // MARK: - Test mutation helpers

    public func setDelay(for tab: AdminHubTab, nanoseconds: UInt64) {
        delayNsByTab[tab] = nanoseconds
    }

    public func setError(for tab: AdminHubTab, reason: String?) {
        if let reason {
            errorReasonByTab[tab] = reason
        } else {
            errorReasonByTab.removeValue(forKey: tab)
        }
    }

    public func seedAlert(_ alert: AlertRecord) {
        if let idx = alerts.firstIndex(where: { $0.id == alert.id }) {
            alerts[idx] = alert
        } else {
            alerts.insert(alert, at: 0)
        }
        recomputeAlertCounts()
    }

    public func bringNodeOnline(nodeID: String, capabilities: [String] = ["xcode:16.2", "heavy:true"]) {
        if let idx = nodes.firstIndex(where: { $0.id == nodeID }) {
            nodes[idx].state = Guildhall_V1_NodeState.online.protoEnumName
            nodes[idx].capabilities = capabilities
            nodes[idx].enabled = true
        }
    }

    public func setEmptyAllTabs() {
        alerts = []
        hermes = []
        executors = []
        locks = []
        missedJobs = []
        watchdogEvents = []
        jobs = []
        nodes = []
        cloudRunners = []
        cleanupRuns = []
        largestFolders = []
        unsavedWorktrees = []
        archiveRemote = nil
        backupTargets = []
        walls = []
        clientErrorGroups = []
        recomputeAlertCounts()
    }

    public func seedClientErrorGroup(_ group: AdminClientErrorGroupItem) {
        clientErrorGroups.append(group)
    }

    private func recomputeAlertCounts() {
        let resolved = Guildhall_V1_AlertState.resolved.protoEnumName
        let openState = Guildhall_V1_AlertState.open.protoEnumName
        let crit = Guildhall_V1_AlertSeverity.critical.protoEnumName
        let warn = Guildhall_V1_AlertSeverity.warning.protoEnumName
        let info = Guildhall_V1_AlertSeverity.info.protoEnumName
        var counts = AlertCountsState()
        for a in alerts where a.state != resolved {
            counts.open += 1
            if a.severity == crit { counts.critical += 1 }
            else if a.severity == warn { counts.warning += 1 }
            else if a.severity == info { counts.info += 1 }
            if a.state == openState { counts.unacknowledged += 1 }
        }
        detail.status.alerts = counts
    }

    private func checkFaults(for tab: AdminHubTab) async throws {
        if let delay = delayNsByTab[tab], delay > 0 {
            try await Task.sleep(nanoseconds: delay)
        }
        if let err = errorReasonByTab[tab] {
            throw GuildError(code: .unavailable, reason: .backendDown, message: err)
        }
    }

    // MARK: - Loads

    public func loadHealthTab() async throws -> AdminHealthPayload {
        try await checkFaults(for: .health)
        return AdminHealthPayload(
            detail: detail,
            alerts: alerts,
            hermes: hermes,
            hermesCap: detail.hermesCap,
            executors: executors,
            executorSlotsTotal: detail.executorsCap,
            locks: locks,
            missedJobs: missedJobs,
            watchdogEvents: watchdogEvents,
            assignableAdmins: assignableAdmins
        )
    }

    public func loadQueueTab() async throws -> AdminQueuePayload {
        try await checkFaults(for: .queue)
        return AdminQueuePayload(
            jobs: jobs,
            queuePaused: queuePaused,
            pausedBy: pausedBy,
            nodes: nodes,
            nodeJobsRunByID: nodeJobsRunByID,
            cloudRunners: cloudRunners
        )
    }

    public func loadStorageTab() async throws -> AdminStoragePayload {
        try await checkFaults(for: .storage)
        return AdminStoragePayload(
            cleanupRuns: cleanupRuns,
            cleanupPolicyYAML: cleanupPolicyYAML,
            largestFolders: largestFolders,
            unsavedWorktrees: unsavedWorktrees,
            archiveRemote: archiveRemote,
            backupTargets: backupTargets
        )
    }

    public func loadWallsTab() async throws -> [AdminWallDeviceItem] {
        try await checkFaults(for: .walls)
        return walls
    }

    public func loadDiagnosticsTab() async throws -> AdminDiagnosticsPayload {
        try await checkFaults(for: .diagnostics)
        return AdminDiagnosticsPayload(policy: diagnosticsPolicy, groups: clientErrorGroups)
    }

    // MARK: - Mutations (all audited!)

    public func ackAlert(alertID: String, note: String?) async throws -> AlertRecord {
        guard let idx = alerts.firstIndex(where: { $0.id == alertID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Alert not found")
        }
        alerts[idx].state = Guildhall_V1_AlertState.acked.protoEnumName
        alerts[idx].ackedBy = MemberRefState(memberID: "mem_actor", name: actorName)
        alerts[idx].ackedAt = Int64(Date().timeIntervalSince1970 * 1000)
        if let note, !note.isEmpty {
            alerts[idx].note = note
        }
        stoppedEscalationAlertIDs.insert(alertID)
        auditEntries.append(AuditEntry(action: "alert.acked", target: alertID, actor: actorName, detail: note ?? ""))
        recomputeAlertCounts()
        return alerts[idx]
    }

    public func assignAlert(alertID: String, toMemberID: String, note: String?) async throws -> AlertRecord {
        guard let idx = alerts.firstIndex(where: { $0.id == alertID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Alert not found")
        }
        let targetName = assignableAdmins.first(where: { $0.memberID == toMemberID })?.name ?? toMemberID
        alerts[idx].assignedTo = MemberRefState(memberID: toMemberID, name: targetName)
        if let note, !note.isEmpty {
            alerts[idx].note = note
        }
        notifiedAssignees.append((alertID: alertID, memberID: toMemberID))
        auditEntries.append(AuditEntry(action: "alert.assigned", target: alertID, actor: actorName, detail: toMemberID))
        return alerts[idx]
    }

    public func addAlertNote(alertID: String, note: String) async throws -> AlertRecord {
        guard let idx = alerts.firstIndex(where: { $0.id == alertID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Alert not found")
        }
        alerts[idx].note = note
        auditEntries.append(AuditEntry(action: "alert.note_added", target: alertID, actor: actorName, detail: note))
        return alerts[idx]
    }

    public func resolveAlert(alertID: String, note: String) async throws -> AlertRecord {
        guard let idx = alerts.firstIndex(where: { $0.id == alertID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Alert not found")
        }
        alerts[idx].state = Guildhall_V1_AlertState.resolved.protoEnumName
        alerts[idx].resolvedBy = MemberRefState(memberID: "mem_actor", name: actorName)
        alerts[idx].resolvedAt = Int64(Date().timeIntervalSince1970 * 1000)
        if !note.isEmpty {
            alerts[idx].note = note
        }
        stoppedEscalationAlertIDs.insert(alertID)
        auditEntries.append(AuditEntry(action: "alert.resolved", target: alertID, actor: actorName, detail: note))
        recomputeAlertCounts()
        return alerts[idx]
    }

    public func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async throws -> HubProfileState {
        var profile = detail.status.profile ?? HubProfileState()
        let nextName = name == .unspecified ? profile.detected : name.protoEnumName
        profile.name = nextName
        profile.forced = (name != .unspecified)
        profile.restartNeeded = true
        switch name {
        case .lean:
            profile.displayName = "8 GB baseline"
            profile.displayKey = "hub.profile.chip.lean"
        case .standard:
            profile.displayName = "16 GB"
            profile.displayKey = "hub.profile.chip.standard"
        case .plus:
            profile.displayName = "24 GB+"
            profile.displayKey = "hub.profile.chip.plus"
        default:
            break
        }
        detail.status.profile = profile
        auditEntries.append(AuditEntry(action: "setting.changed", target: "hub.profile", actor: actorName, detail: "\(nextName): \(reason)"))
        return profile
    }

    public func requestGuilddRestart(reason: String) async throws {
        restartRequestedCount += 1
        detail.status.profile?.restartNeeded = false
        auditEntries.append(AuditEntry(action: "hub.restart_requested", target: "guildd", actor: actorName, detail: reason))
    }

    public func stopExecutor(executorID: String, reason: String) async throws {
        executors.removeAll { $0.id == executorID }
        auditEntries.append(AuditEntry(action: "executor.stopped", target: executorID, actor: actorName, detail: reason))
    }

    public func releaseExpiredLock(resource: String, fencingToken: Int64) async throws {
        locks.removeAll { $0.resource == resource && $0.fencingToken == fencingToken }
        auditEntries.append(AuditEntry(action: "lock.released_expired", target: resource, actor: actorName, detail: "#\(fencingToken)"))
    }

    public func runMissedJob(job: String, dueAtMs: Int64) async throws -> AdminMissedJobItem {
        missedJobs.removeAll { $0.job == job && $0.dueAtMs == dueAtMs }
        let ran = AdminMissedJobItem(job: job, dueAtMs: dueAtMs, state: "running", reason: "manual")
        auditEntries.append(AuditEntry(action: "schedule.run_now", target: job, actor: actorName, detail: "\(dueAtMs)"))
        return ran
    }

    public func setKillSwitch(on: Bool, scope: String, includeBuildIntake: Bool, reason: String) async throws -> KillSwitchStatusState {
        let next = KillSwitchStatusState(on: on, scope: scope, includeBuildIntake: includeBuildIntake)
        detail.status.killSwitch = next
        auditEntries.append(AuditEntry(action: on ? "kill_switch.on" : "kill_switch.off", target: scope, actor: actorName, detail: reason))
        return next
    }

    public func pauseQueue(reason: String) async throws {
        queuePaused = true
        pausedBy = actorName
        detail.status.queue?.paused = true
        detail.status.queue?.pausedBy = actorName
        auditEntries.append(AuditEntry(action: "buildq.paused", target: "buildq", actor: actorName, detail: reason))
    }

    public func resumeQueue() async throws {
        queuePaused = false
        pausedBy = ""
        detail.status.queue?.paused = false
        detail.status.queue?.pausedBy = ""
        auditEntries.append(AuditEntry(action: "buildq.resumed", target: "buildq", actor: actorName, detail: ""))
    }

    public func setJobPriority(jobID: String, priority: Guildhall_V1_JobPriority) async throws -> BuildJobRecord {
        guard let idx = jobs.firstIndex(where: { $0.id == jobID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Job not found")
        }
        jobs[idx].priority = priority.protoEnumName
        auditEntries.append(AuditEntry(action: "buildq.reordered", target: jobID, actor: actorName, detail: priority.protoEnumName))
        return jobs[idx]
    }

    public func cancelJob(jobID: String, reason: String) async throws {
        if let idx = jobs.firstIndex(where: { $0.id == jobID }) {
            jobs[idx].state = Guildhall_V1_JobState.cancelled.protoEnumName
        }
        auditEntries.append(AuditEntry(action: "buildq.cancelled", target: jobID, actor: actorName, detail: reason))
    }

    public func runHeavyJobsNow(reason: String) async throws -> WindowStatusState {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        var win = detail.status.window ?? WindowStatusState(enabled: true, effective: true, start: "23:00", end: "03:00")
        win.active = true
        win.manual = true
        win.manualBy = actorName
        win.manualAt = nowMs
        win.nextEndAt = nowMs + 3_600_000
        win.state = Guildhall_V1_WindowState.active.protoEnumName
        detail.status.window = win
        auditEntries.append(AuditEntry(action: "window.run_heavy_now", target: "buildq", actor: actorName, detail: reason))
        return win
    }

    public func createBuildNodeToken(name: String, os: Guildhall_V1_NodeOs, labels: [String]) async throws -> AdminNodeEnrolmentResult {
        let nodeID = "nod_\(UUID().uuidString.prefix(8).lowercased())"
        let token = "ghnt_onetime_\(UUID().uuidString.prefix(12).lowercased())"
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let node = BuildNodeRecord(
            id: nodeID,
            name: name,
            os: os.protoEnumName,
            arch: os == .macos ? "arm64" : "x86_64",
            state: Guildhall_V1_NodeState.pending.protoEnumName,
            capabilities: [],
            labels: labels,
            trustedSigning: false,
            overflow: false,
            enabled: true,
            createdAt: nowMs,
            versionRow: 1
        )
        nodes.append(node)
        let cmd = "guild-buildd enroll --hub https://guildhall.ts.net:8483 --token \(token) --pin sha256:fakehubpin"
        auditEntries.append(AuditEntry(action: "node.token_created", target: nodeID, actor: actorName, detail: name))
        return AdminNodeEnrolmentResult(
            node: node,
            oneTimeToken: token,
            installCommand: cmd,
            tokenExpiresAtMs: nowMs + 1_800_000,
            runbookLink: "docs/runbooks/build-node.md"
        )
    }

    public func setNodeOverflow(nodeID: String, expectedVersion: Int64, overflow: Bool) async throws -> BuildNodeRecord {
        _ = expectedVersion
        guard let idx = nodes.firstIndex(where: { $0.id == nodeID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Node not found")
        }
        nodes[idx].overflow = overflow
        nodes[idx].versionRow += 1
        auditEntries.append(AuditEntry(action: "node.updated", target: nodeID, actor: actorName, detail: "overflow=\(overflow)"))
        return nodes[idx]
    }

    public func setNodeTrustedSigning(nodeID: String, trustedSigning: Bool) async throws -> BuildNodeRecord {
        guard let idx = nodes.firstIndex(where: { $0.id == nodeID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Node not found")
        }
        nodes[idx].trustedSigning = trustedSigning
        nodes[idx].versionRow += 1
        auditEntries.append(AuditEntry(action: "node.trusted_signing", target: nodeID, actor: actorName, detail: "\(trustedSigning)"))
        return nodes[idx]
    }

    public func drainBuildNode(nodeID: String, enable: Bool) async throws -> BuildNodeRecord {
        guard let idx = nodes.firstIndex(where: { $0.id == nodeID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Node not found")
        }
        nodes[idx].state = enable ? Guildhall_V1_NodeState.online.protoEnumName : Guildhall_V1_NodeState.draining.protoEnumName
        nodes[idx].enabled = enable
        auditEntries.append(AuditEntry(action: enable ? "node.enabled" : "node.drained", target: nodeID, actor: actorName, detail: ""))
        return nodes[idx]
    }

    public func revokeBuildNode(nodeID: String, reason: String) async throws -> BuildNodeRecord {
        guard let idx = nodes.firstIndex(where: { $0.id == nodeID }) else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "Node not found")
        }
        nodes[idx].state = Guildhall_V1_NodeState.revoked.protoEnumName
        nodes[idx].enabled = false
        auditEntries.append(AuditEntry(action: "node.revoked", target: nodeID, actor: actorName, detail: reason))
        return nodes[idx]
    }

    public func runCleanupNow(level: Int32) async throws -> AdminCleanupRunItem {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let run = AdminCleanupRunItem(id: "cln_\(cleanupRuns.count + 1)", level: level, trigger: "manual", startedAtMs: nowMs, endedAtMs: nowMs + 800, freedBytes: 536_870_912, items: 12)
        cleanupRuns.insert(run, at: 0)
        auditEntries.append(AuditEntry(action: "cleanup.run_now", target: "level:\(level)", actor: actorName, detail: ""))
        return run
    }

    public func setDiagnosticsPolicy(crashReportsEnabled: Bool, retentionDays: Int32, expectedVersion: Int64) async throws -> AdminDiagnosticsPolicyState {
        guard (7...365).contains(retentionDays) else {
            throw GuildError(code: .invalidArgument, reason: .settingInvalid("diagnostics.retention_days"), message: "Retention must be between 7 and 365 days")
        }
        _ = expectedVersion
        let old = diagnosticsPolicy
        diagnosticsPolicy = AdminDiagnosticsPolicyState(
            crashReportsEnabled: crashReportsEnabled,
            retentionDays: retentionDays,
            version: old.version + 1
        )
        auditEntries.append(AuditEntry(
            action: "setting.changed",
            target: "diagnostics.policy",
            actor: actorName,
            detail: "enabled:\(old.crashReportsEnabled)->\(crashReportsEnabled), retention:\(old.retentionDays)->\(retentionDays)"
        ))
        return diagnosticsPolicy
    }

    public func exportHubLogs() async throws -> AdminHubLogsExportResult {
        exportedLogCount += 1
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let zipStub = Data("PK\u{03}\u{04}redacted-24h-hub-logs".utf8)
        auditEntries.append(AuditEntry(action: "hub.logs_exported", target: "logs/24h", actor: actorName, detail: "\(zipStub.count) bytes"))
        return AdminHubLogsExportResult(filename: "guildhall-hub-logs-24h.zip", data: zipStub, exportedAtMs: nowMs)
    }
}
