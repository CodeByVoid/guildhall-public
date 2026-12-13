// GuildHallTVCore — Core domain types, bounded RingBuffer, D2 privacy filter,
// output sanitizer, route formatting, and dynamic exclusive-window formatting.
// Spec: Dev Plan §12.1–§12.13, WP-310; Master Plan C33, R1, R22, R51, D2; ADR 0455.

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitState

/// Effective wall display mode (R51 / Q24: `full` is the default for every newly paired wall).
public enum WallEffectiveMode: String, Codable, Sendable, Equatable, Hashable, CaseIterable {
    case full
    case summary
    case ambient

    /// Normalizes protobuf enum names (`WALL_MODE_*`), legacy `live`, or lowercase strings.
    /// Defaults strictly to `.full` when unspecified or empty (R51).
    public static func normalize(_ raw: String?) -> WallEffectiveMode {
        let s = (raw ?? "").trimmingCharacters(in: .whitespacesAndNewlines).uppercased()
        switch s {
        case "WALL_MODE_SUMMARY", "SUMMARY":
            return .summary
        case "WALL_MODE_AMBIENT", "AMBIENT":
            return .ambient
        default:
            return .full
        }
    }

    public static func from(_ proto: Guildhall_V1_WallMode) -> WallEffectiveMode {
        switch proto {
        case .summary: return .summary
        case .ambient: return .ambient
        case .full, .unspecified, .UNRECOGNIZED: return .full
        }
    }

    public var protoValue: Guildhall_V1_WallMode {
        switch self {
        case .full: return .full
        case .summary: return .summary
        case .ambient: return .ambient
        }
    }

    public var protoEnumName: String {
        protoValue.protoEnumName
    }
}

/// Visual theme used to resolve semantic `GuildTokens.ColorToken` values into SpriteKit/SwiftUI colors.
public enum WallColorScheme: String, Codable, Sendable, Equatable, Hashable {
    case dark
    case light
}

/// Lifecycle phase of the TV wall connection and pairing state machine.
public enum WallConnectionPhase: String, Codable, Sendable, Equatable, Hashable {
    case unpaired
    case hubBlocked = "hub_blocked"
    case connecting
    case connected
    case reconnecting
    case revoked
}

/// Why a shared thread on the wall is currently waiting (Master Plan C33).
public enum WallWaitingKind: String, Codable, Sendable, Equatable, Hashable {
    case none
    case person
    case redLine = "red_line"
    case build
    case slot
    case lock
    case heavyWindow = "heavy_window"
}

/// Transient celebration / alert pulse rendered around a thread node on `WallScene`.
public enum WallPulseKind: String, Codable, Sendable, Equatable, Hashable {
    case testsPassed = "tests_passed"
    case testsFailed = "tests_failed"
    case prMerged = "pr_merged"
    case threadStarted = "thread_started"
}

/// Bounded limits enforcing flat memory (`<= 150 MB`, growth `<= 5%` over 8 hours) and 60 fps (Dev Plan §12.8, C33).
public enum WallConstants {
    public static let maxProjects: Int = 8
    public static let maxThreads: Int = 40
    public static let maxRecentPerThread: Int = 3
    public static let maxRecentChars: Int = 280
    public static let maxCodeLines: Int = 12
    public static let maxCodeChars: Int = 600
    public static let maxLogTailLines: Int = 8
    public static let maxNextQueued: Int = 2
    public static let maxPulses: Int = 32
    public static let maxTickerItems: Int = 16
    public static let maxFrameSamples: Int = 60
    public static let maxPooledThreadNodes: Int = 64
    public static let maxPooledCometNodes: Int = 16
    public static let maxSceneNodes: Int = 600
    public static let defaultAmbientStart: String = "19:00"
    public static let nightlyReloadTime: String = "04:00"
    public static let pairingCodeLength: Int = 6
    public static let pairingCodeTTLSeconds: TimeInterval = 10 * 60
    public static let pairingAlphabet: [Character] = Array("23456789ABCDEFGHJKLMNPQRSTUVWXYZ")
    public static let referenceWidth: CGFloat = 1920
    public static let referenceHeight: CGFloat = 1080
    public static let targetFrameBudgetMs: Double = 16.6
    public static let livePanelRotateSeconds: TimeInterval = 12.0
    public static let modeSwitchLatencyBudgetMs: Double = 2_000.0
    public static let soakMaxMemoryGrowthRatio: Double = 0.05

    /// Six canonical lifecycle stages shown on project stage bars (Master Plan C33).
    public static let projectStages: [String] = [
        "requirements",
        "design",
        "development",
        "testing",
        "release",
        "retrospective",
    ]
}

/// Fixed-capacity O(1) ring buffer preventing unbounded growth during 8-hour+ wall runs (Dev Plan §12.8).
public struct RingBuffer<Element: Sendable>: Sendable {
    public let capacity: Int
    private var storage: [Element?]
    private var head: Int = 0
    public private(set) var count: Int = 0

    public init(capacity: Int) {
        precondition(capacity > 0, "RingBuffer capacity must be positive")
        self.capacity = capacity
        self.storage = Array(repeating: nil, count: capacity)
    }

    public mutating func push(_ element: Element) {
        if count < capacity {
            let idx = (head + count) % capacity
            storage[idx] = element
            count += 1
        } else {
            storage[head] = element
            head = (head + 1) % capacity
        }
    }

    public mutating func clear() {
        for i in 0..<capacity {
            storage[i] = nil
        }
        head = 0
        count = 0
    }

    public func toArray() -> [Element] {
        guard count > 0 else { return [] }
        var result: [Element] = []
        result.reserveCapacity(count)
        for i in 0..<count {
            if let item = storage[(head + i) % capacity] {
                result.append(item)
            }
        }
        return result
    }

    public func forEach(_ body: (Element) -> Void) {
        for i in 0..<count {
            if let item = storage[(head + i) % capacity] {
                body(item)
            }
        }
    }
}

/// Extended thread render item wrapping canonical `WallThreadState` with optional D2 metadata and step info.
public struct WallThreadRenderItem: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String { threadID }

    public var threadID: String
    public var projectID: String
    public var title: String
    public var status: String
    public var activeMemberNames: [String]
    public var recent: [WallLineState]
    public var updatedAt: Int64

    /// Defense-in-depth D2 privacy markers: any thread marked private is strictly dropped in all modes.
    public var visibility: String?
    public var isPrivate: Bool

    /// Optional rich metadata from v6 wall updates / previews.
    public var stepIndex: Int?
    public var stepTotal: Int?
    public var stepLabel: String?
    public var waitingKind: WallWaitingKind
    public var backendKind: String?
    public var redLineDeadlineAt: Int64?

    public init(
        threadID: String,
        projectID: String,
        title: String = "",
        status: String = "running",
        activeMemberNames: [String] = [],
        recent: [WallLineState] = [],
        updatedAt: Int64 = 0,
        visibility: String? = "shared",
        isPrivate: Bool = false,
        stepIndex: Int? = nil,
        stepTotal: Int? = nil,
        stepLabel: String? = nil,
        waitingKind: WallWaitingKind = .none,
        backendKind: String? = nil,
        redLineDeadlineAt: Int64? = nil
    ) {
        self.threadID = threadID
        self.projectID = projectID
        self.title = title
        self.status = status
        self.activeMemberNames = activeMemberNames
        self.recent = recent
        self.updatedAt = updatedAt
        self.visibility = visibility
        self.isPrivate = isPrivate
        self.stepIndex = stepIndex
        self.stepTotal = stepTotal
        self.stepLabel = stepLabel
        self.waitingKind = waitingKind
        self.backendKind = backendKind
        self.redLineDeadlineAt = redLineDeadlineAt
    }

    public init(state: WallThreadState, visibility: String? = "shared", isPrivate: Bool = false) {
        self.init(
            threadID: state.threadID,
            projectID: state.projectID,
            title: state.title,
            status: state.status,
            activeMemberNames: state.activeMemberNames,
            recent: state.recent,
            updatedAt: state.updatedAt,
            visibility: visibility,
            isPrivate: isPrivate
        )
    }

    public var isWaiting: Bool {
        let st = status.lowercased()
        switch waitingKind {
        case .person, .redLine, .build, .heavyWindow:
            return true
        case .none, .slot, .lock:
            return st == "waiting" || st == "needs_input" || st == "waiting_input" || st == "interrupted"
        }
    }

    public var isRedLine: Bool {
        let st = status.lowercased()
        return waitingKind == .redLine || st == "red_line" || st == "approval_waiting"
    }

    public var isRunning: Bool {
        let st = status.lowercased()
        return st == "running" || st == "active"
    }
}

/// Summary of an upcoming build job shown in the build-queue footer (running + next 2).
public struct WallQueuedJobSummary: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String { jobID }

    public var jobID: String
    public var kind: String
    public var projectID: String
    public var title: String
    public var routeLabel: String
    public var position: Int
    public var etaAt: Int64?
    public var visibility: String?

    public init(
        jobID: String,
        kind: String = "build",
        projectID: String = "",
        title: String = "",
        routeLabel: String = "hub",
        position: Int = 1,
        etaAt: Int64? = nil,
        visibility: String? = "shared"
    ) {
        self.jobID = jobID
        self.kind = kind
        self.projectID = projectID
        self.title = title
        self.routeLabel = routeLabel
        self.position = position
        self.etaAt = etaAt
        self.visibility = visibility
    }
}

/// Extended queue render model wrapping `WallQueueState` with next-queued jobs and window end timestamp.
public struct WallQueueRenderInput: Codable, Sendable, Equatable, Hashable {
    public var base: WallQueueState
    public var nextQueued: [WallQueuedJobSummary]
    public var waitingCount: Int?
    public var nextWindowEndAt: Int64?
    public var heavyWaiting: Bool

    public init(
        base: WallQueueState,
        nextQueued: [WallQueuedJobSummary] = [],
        waitingCount: Int? = nil,
        nextWindowEndAt: Int64? = nil,
        heavyWaiting: Bool = false
    ) {
        self.base = base
        self.nextQueued = nextQueued
        self.waitingCount = waitingCount
        self.nextWindowEndAt = nextWindowEndAt
        self.heavyWaiting = heavyWaiting
    }
}

/// Bounded event pulse rendered around a shared thread node.
public struct WallPulseEvent: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var threadID: String
    public var kind: WallPulseKind
    public var atMs: Int64

    public init(id: String, threadID: String, kind: WallPulseKind, atMs: Int64) {
        self.id = id
        self.threadID = threadID
        self.kind = kind
        self.atMs = atMs
    }
}

/// Live ticker / alert line shown on the TV wall (truncated and sanitized).
public struct WallTickerItem: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var text: String
    public var atMs: Int64
    public var kind: WallPulseKind?
    public var isAlert: Bool

    public init(
        id: String,
        text: String,
        atMs: Int64,
        kind: WallPulseKind? = nil,
        isAlert: Bool = false
    ) {
        self.id = id
        self.text = text
        self.atMs = atMs
        self.kind = kind
        self.isAlert = isAlert
    }
}

/// Calm day summary shown in `ambient` mode (shared projects and threads only).
public struct WallDaySummary: Codable, Sendable, Equatable, Hashable {
    public var date: String
    public var activeProjects: Int
    public var sharedThreadsLive: Int
    public var runningTurns: Int
    public var buildsQueued: Int
    public var buildsSucceeded: Int
    public var prsMerged: Int

    public init(
        date: String,
        activeProjects: Int,
        sharedThreadsLive: Int,
        runningTurns: Int,
        buildsQueued: Int,
        buildsSucceeded: Int = 0,
        prsMerged: Int = 0
    ) {
        self.date = date
        self.activeProjects = activeProjects
        self.sharedThreadsLive = sharedThreadsLive
        self.runningTurns = runningTurns
        self.buildsQueued = buildsQueued
        self.buildsSucceeded = buildsSucceeded
        self.prsMerged = prsMerged
    }
}

/// Upcoming item displayed in tomorrow's schedule during `ambient` mode.
public struct WallScheduleEntry: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String { "\(kind)_\(scheduledAt)_\(label)" }

    public var kind: String
    public var label: String
    public var scheduledAt: String

    public init(kind: String, label: String, scheduledAt: String) {
        self.kind = kind
        self.label = label
        self.scheduledAt = scheduledAt
    }
}

/// Complete ambient-mode payload (today at a glance + tomorrow's schedule).
public struct WallAmbientData: Codable, Sendable, Equatable, Hashable {
    public var daySummary: WallDaySummary
    public var tomorrowSchedule: [WallScheduleEntry]

    public init(daySummary: WallDaySummary, tomorrowSchedule: [WallScheduleEntry]) {
        self.daySummary = daySummary
        self.tomorrowSchedule = tomorrowSchedule
    }
}

/// Top-line wall KPI header counts (Master Plan C33).
public struct WallHeaderCounts: Codable, Sendable, Equatable, Hashable {
    public var projectsRunning: Int
    public var agentsWorking: Int
    public var threadsLive: Int
    public var peopleOnline: Int

    public init(projectsRunning: Int = 0, agentsWorking: Int = 0, threadsLive: Int = 0, peopleOnline: Int = 0) {
        self.projectsRunning = projectsRunning
        self.agentsWorking = agentsWorking
        self.threadsLive = threadsLive
        self.peopleOnline = peopleOnline
    }
}

// MARK: - D2 Defense-in-Depth Privacy Barrier & Output Sanitizer

/// Defense-in-depth D2 privacy filter and per-mode projection shared by `TVWallStore`,
/// `WallLayout`, `WallScene`, and SwiftUI `Panels`.
public enum WallPrivacyFilter {
    /// Returns `true` when `thread` must be excluded under D2 privacy rules.
    public static func isPrivateThread(
        _ thread: WallThreadRenderItem,
        privateThreadIDs: Set<String> = []
    ) -> Bool {
        if thread.isPrivate {
            return true
        }
        if let vis = thread.visibility?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased(),
           vis == "private"
        {
            return true
        }
        if privateThreadIDs.contains(thread.threadID) {
            return true
        }
        return false
    }

    /// Excludes ALL private threads across ALL modes (`full`, `summary`, `ambient`) and
    /// strips thread titles and recent message lines whenever `effectiveMode != .full`.
    public static func filterAndProject(
        threads: [WallThreadRenderItem],
        effectiveMode: WallEffectiveMode,
        privateThreadIDs: Set<String> = []
    ) -> [WallThreadRenderItem] {
        let isFull = effectiveMode == .full
        var out: [WallThreadRenderItem] = []
        out.reserveCapacity(min(threads.count, WallConstants.maxThreads))

        for t in threads {
            if out.count >= WallConstants.maxThreads { break }
            if isPrivateThread(t, privateThreadIDs: privateThreadIDs) {
                continue
            }
            var projected = t
            projected.visibility = "shared"
            projected.isPrivate = false
            if isFull {
                projected.title = WallOutputSanitizer.sanitize(t.title)
                let tail = Array(t.recent.suffix(WallConstants.maxRecentPerThread))
                projected.recent = tail.map { line in
                    WallLineState(
                        senderName: WallOutputSanitizer.sanitize(line.senderName),
                        text: WallOutputSanitizer.sanitize(line.text),
                        at: line.at,
                        isAgent: line.isAgent
                    )
                }
                if let label = t.stepLabel {
                    projected.stepLabel = WallOutputSanitizer.sanitize(label)
                }
            } else {
                projected.title = ""
                projected.recent = []
                projected.stepLabel = nil
            }
            out.append(projected)
        }
        return out
    }

    /// Filters a queue model for the active mode and removes private jobs or disallowed log tails.
    public static func filterQueue(
        _ queue: WallQueueRenderInput?,
        effectiveMode: WallEffectiveMode
    ) -> WallQueueRenderInput? {
        guard var q = queue else { return nil }
        let isFull = effectiveMode == .full
        q.nextQueued = q.nextQueued
            .filter { ($0.visibility ?? "shared").trimmingCharacters(in: .whitespacesAndNewlines).lowercased() != "private" }
            .prefix(WallConstants.maxNextQueued)
            .map { job in
                var copy = job
                copy.title = isFull ? WallOutputSanitizer.sanitize(job.title) : ""
                return copy
            }
        if isFull {
            q.base.runningTitle = WallOutputSanitizer.sanitize(q.base.runningTitle)
            q.base.logTail = Array(q.base.logTail.suffix(WallConstants.maxLogTailLines))
                .map { WallOutputSanitizer.sanitize($0) }
        } else {
            q.base.runningTitle = ""
            q.base.logTail = []
        }
        return q
    }
}

/// Client-side defense-in-depth output sanitizer mirroring C34 (masks API keys, bearer tokens,
/// age secret keys, and internal hostnames/IPs if any ever appear in raw text).
public enum WallOutputSanitizer {
    private static let patterns: [(regex: NSRegularExpression, replacement: String)] = {
        let specs: [(String, String)] = [
            (#"sk-(?:ant-|proj-)?[A-Za-z0-9_\-]{12,}"#, "[redacted:api_key]"),
            (#"gh[pousr]_[A-Za-z0-9]{16,}"#, "[redacted:token]"),
            (#"AGE-SECRET-KEY-1[0-9A-Z]{20,}"#, "[redacted:age_key]"),
            (#"(?i)Bearer\s+[A-Za-z0-9\-._~+/]+=*"#, "Bearer [redacted:token]"),
            (#"\b(?:10\.\d{1,3}|192\.168|172\.(?:1[6-9]|2\d|3[0-1])|100\.(?:6[4-9]|[7-9]\d|1[0-1]\d|12[0-7]))\.\d{1,3}\.\d{1,3}\b"#, "[redacted:internal_ip]"),
            (#"\b[a-zA-Z0-9\-]+\.(?:internal|ts\.net|local)\b"#, "[redacted:internal_host]"),
        ]
        return specs.compactMap { pattern, replacement in
            guard let rx = try? NSRegularExpression(pattern: pattern) else { return nil }
            return (rx, replacement)
        }
    }()

    public static func sanitize(_ raw: String) -> String {
        guard !raw.isEmpty else { return raw }
        var text = raw
        for item in patterns {
            let range = NSRange(text.startIndex..<text.endIndex, in: text)
            text = item.regex.stringByReplacingMatches(in: text, options: [], range: range, withTemplate: item.replacement)
        }
        return text
    }
}

// MARK: - Formatting & Domain Helpers

public enum WallFormatting {
    /// Truncates text cleanly with an ellipsis without exceeding `maxChars`.
    public static func truncate(_ raw: String, maxChars: Int) -> String {
        let clean = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard maxChars > 0, clean.count > maxChars else { return clean }
        if maxChars == 1 { return "…" }
        let prefix = clean.prefix(maxChars - 1)
        let trimmed = String(prefix).replacingOccurrences(of: #"\s+$"#, with: "", options: .regularExpression)
        return "\(trimmed)…"
    }

    /// Returns `true` when a recent line represents a fenced or multi-line code snippet.
    public static func isCodeLine(_ line: WallLineState) -> Bool {
        line.text.contains("```") || line.text.contains("\n")
    }

    /// Extracts clean display lines from a code snippet (bounded to `<= 12` lines per §12.12).
    public static func extractCodeLines(_ raw: String, maxLines: Int = WallConstants.maxCodeLines) -> [String] {
        let normalized = raw.replacingOccurrences(of: "\r\n", with: "\n")
            .trimmingCharacters(in: .whitespacesAndNewlines)
        var stripped = normalized
        if stripped.hasPrefix("```") {
            if let nl = stripped.firstIndex(of: "\n") {
                stripped = String(stripped[stripped.index(after: nl)...])
            } else {
                stripped = String(stripped.dropFirst(3))
            }
        }
        if stripped.hasSuffix("```") {
            stripped = String(stripped.dropLast(3))
            if stripped.hasSuffix("\n") {
                stripped.removeLast()
            }
        }
        let lines = stripped.components(separatedBy: "\n")
        if lines.count <= maxLines { return lines }
        return Array(lines.prefix(max(1, maxLines - 1))) + ["…"]
    }

    /// Normalizes a build-queue route label: preserves `hub`, `node: <name>`, and `cloud: <runner name>`.
    public static func formatRouteLabel(_ raw: String?, locale: GuildLocale = .en) -> String {
        let trimmed = (raw ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.isEmpty {
            return locale == .zhHans ? "中枢" : "hub"
        }
        let lower = trimmed.lowercased()
        if lower == "hub" {
            return "hub"
        }
        if lower.hasPrefix("cloud:") {
            let runner = String(trimmed.dropFirst("cloud:".count)).trimmingCharacters(in: .whitespacesAndNewlines)
            return runner.isEmpty ? "cloud" : "cloud: \(runner)"
        }
        if lower.hasPrefix("node:") {
            let name = String(trimmed.dropFirst("node:".count)).trimmingCharacters(in: .whitespacesAndNewlines)
            return name.isEmpty ? "node" : "node: \(name)"
        }
        return trimmed
    }

    /// Formats the dynamic exclusive heavy-job window footer string exclusively from configured
    /// `{start}`, `{end}`, `{countdown}`, `{name}`, `{time}` via `GuildL10n`. ZERO hardcoded clock times.
    public static func formatWindowLine(
        queue: WallQueueRenderInput?,
        locale: GuildLocale,
        nowMs: Int64,
        use24Hour: Bool = true,
        timeZone: TimeZone = .current
    ) -> String {
        guard let queue else { return "" }
        let l10n = GuildL10n.shared
        let runNowBy = queue.base.runNowByName.trimmingCharacters(in: .whitespacesAndNewlines)
        if !runNowBy.isEmpty {
            let ts = queue.base.runNowAt ?? nowMs
            let timeStr = GuildL10n.formatClockTime(unixMs: ts, locale: locale, use24Hour: use24Hour, timeZone: timeZone)
            return l10n.string("wall.footer.runNow", locale: locale, args: [runNowBy, timeStr])
        }

        let start = queue.base.heavyWindowStart.trimmingCharacters(in: .whitespacesAndNewlines)
        let end = queue.base.heavyWindowEnd.trimmingCharacters(in: .whitespacesAndNewlines)

        if queue.base.heavyWindowActive && !end.isEmpty {
            let remSec: Int64
            if let endAt = queue.nextWindowEndAt, endAt > nowMs {
                remSec = (endAt - nowMs) / 1_000
            } else {
                remSec = 60
            }
            let countdown = GuildL10n.formatCountdown(remainingSeconds: remSec, locale: locale)
            return l10n.string("wall.footer.windowActive", locale: locale, args: [end, countdown])
        }

        if queue.heavyWaiting && !start.isEmpty {
            return l10n.string("wall.footer.heavyWaiting", locale: locale, args: [start])
        }

        if !start.isEmpty && !end.isEmpty {
            return l10n.string("wall.footer.window", locale: locale, args: [start, end])
        }

        return ""
    }

    /// Maps a project stage name to its 0...5 index in the 6-part stage bar.
    public static func resolveProjectStageIndex(_ stageRaw: String) -> Int {
        let s = stageRaw.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        if s.isEmpty { return 0 }
        if s.contains("retro") || s.contains("done") || s.contains("phase-4") || s.contains("archive") { return 5 }
        if s.contains("release") || s.contains("ship") || s.contains("phase-3") { return 4 }
        if s.contains("test") || s.contains("qa") || s.contains("verify") || s.contains("phase-2") { return 3 }
        if s.contains("dev") || s.contains("build") || s.contains("impl") || s.contains("phase-1") { return 2 }
        if s.contains("design") || s.contains("arch") || s.contains("spec") { return 1 }
        return 0
    }

    /// Computes top-line header KPI counts from projects and D2-filtered shared threads.
    public static func computeHeaderCounts(
        projects: [WallProjectState],
        sharedThreads: [WallThreadRenderItem]
    ) -> WallHeaderCounts {
        let cappedProjects = Array(projects.prefix(WallConstants.maxProjects))
        var activeProjectIDs = Set<String>()
        var agentsWorking = 0

        for p in cappedProjects {
            if p.runningTurns > 0 || p.openThreads > 0 {
                activeProjectIDs.insert(p.projectID)
            }
            agentsWorking += max(0, Int(p.runningTurns))
        }

        var people = Set<String>()
        var runningThreads = 0
        for t in sharedThreads {
            let st = t.status.lowercased()
            if st == "running" || st == "active" || st == "waiting" || st == "needs_input" {
                if !t.projectID.isEmpty {
                    activeProjectIDs.insert(t.projectID)
                }
                if st == "running" || st == "active" {
                    runningThreads += 1
                }
            }
            for name in t.activeMemberNames {
                let clean = name.trimmingCharacters(in: .whitespacesAndNewlines)
                if !clean.isEmpty {
                    people.insert(clean)
                }
            }
        }

        return WallHeaderCounts(
            projectsRunning: activeProjectIDs.count,
            agentsWorking: max(agentsWorking, runningThreads),
            threadsLive: sharedThreads.count,
            peopleOnline: people.count
        )
    }

    /// Builds calm ambient summary & tomorrow schedule from current shared wall state.
    public static func deriveAmbientData(
        projects: [WallProjectState],
        sharedThreads: [WallThreadRenderItem],
        queue: WallQueueRenderInput?,
        nowDate: Date,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> WallAmbientData {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = timeZone
        let comps = cal.dateComponents([.year, .month, .day], from: nowDate)
        let dateStr = String(format: "%04d-%02d-%02d", comps.year ?? 2026, comps.month ?? 1, comps.day ?? 1)

        let cappedProjects = Array(projects.prefix(WallConstants.maxProjects))
        let activeProjects = cappedProjects.filter { $0.openThreads > 0 || $0.runningTurns > 0 }.count
        let runningTurns = cappedProjects.reduce(0) { $0 + max(0, Int($1.runningTurns)) }

        var schedule: [WallScheduleEntry] = []
        let winStart = (queue?.base.heavyWindowStart ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let winEnd = (queue?.base.heavyWindowEnd ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        if !winStart.isEmpty && !winEnd.isEmpty {
            let winLabel = GuildL10n.shared.string("wall.footer.window", locale: locale, args: [winStart, winEnd])
            schedule.append(WallScheduleEntry(kind: "exclusive_window", label: winLabel, scheduledAt: winStart))
        }
        schedule.append(WallScheduleEntry(
            kind: "wall_reload",
            label: WallL10n.copy(.nightlyReloadScheduleLabel, locale: locale),
            scheduledAt: WallConstants.nightlyReloadTime
        ))

        return WallAmbientData(
            daySummary: WallDaySummary(
                date: dateStr,
                activeProjects: activeProjects,
                sharedThreadsLive: sharedThreads.count,
                runningTurns: runningTurns,
                buildsQueued: max(0, Int(queue?.base.length ?? 0))
            ),
            tomorrowSchedule: schedule
        )
    }
}
