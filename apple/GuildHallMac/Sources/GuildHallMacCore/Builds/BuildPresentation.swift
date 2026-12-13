// GuildHallMacCore — Shared presentation, signing labels (V6 R45/WP-193), dynamic queue routing (R13/R42/R48),
// binary byte formatting, test summary extraction, and unified diff / file-tree models for WP-143 (P07, P08, P12).
// Spec: Dev Plan §4.7, §7.4, §14.1, §16.11, §22 WP-143; Master Plan Part 20.0 (R6, R13, R14, R22, R42, R45, R48), Part 22.16.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState

// MARK: - V6 Signing & Windows Provider Presentation (Master Plan Part 22.16, R45, WP-193)

/// Resolved display model for a build job's signing provenance and V6 Windows provider badge.
public struct BuildSigningDisplayModel: Sendable, Equatable {
    /// Formatted `"Signed with: <app> · <method> · devinfo <sha7>"` line (nil when unsigned with no metadata).
    public let signedWithLine: String?
    /// V6 Windows signing warning/info label:
    /// - provider `none` -> `"Unsigned"` / `"未签名"`
    /// - provider `self_signed_test` -> `"Test-signed, internal only"` / `"测试签名，仅限内部使用"`
    /// - production `local_pfx` (or non-Windows) -> `nil` (no warning label).
    public let windowsProviderLabel: String?
    /// Tone for the Windows provider badge (nil when `windowsProviderLabel` is nil).
    public let windowsBadgeTone: GuildBadgeTone?
    /// SmartScreen informational note shown for unsigned or test-signed Windows builds.
    public let smartScreenNote: String?
    /// Short 7-character devinfo commit SHA when available.
    public let devinfoShortSHA: String?

    public var hasContent: Bool {
        signedWithLine != nil || windowsProviderLabel != nil
    }
}

/// Filter buckets for build job routing (P12 Runs history).
public enum BuildRouteFilter: String, CaseIterable, Sendable, Hashable, Identifiable {
    case hub
    case node
    case cloud
    case window

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .hub: return "mac.builds.history.route.hub"
        case .node: return "mac.builds.history.route.node"
        case .cloud: return "mac.builds.history.route.cloud"
        case .window: return "mac.builds.history.route.window"
        }
    }
}

/// Parsed pass/fail/skip test summary for P07 Run detail.
public struct RunTestSummary: Sendable, Equatable {
    public let passed: Int
    public let failed: Int
    public let skipped: Int

    public init(passed: Int, failed: Int, skipped: Int) {
        self.passed = passed
        self.failed = failed
        self.skipped = skipped
    }

    public var total: Int { passed + failed + skipped }
    public var hasFailures: Bool { failed > 0 }
}

/// Pure presentation helpers for P07 Run detail, P08 Build workspace, and P12 Runs history.
public enum BuildSigningPresentation {
    /// Computes the canonical `"Signed with: <app> · <method> · devinfo <sha7>"` string
    /// and V6 Windows provider label (`none` -> Unsigned, `self_signed_test` -> Test-signed,
    /// `local_pfx` -> no warning label).
    public static func signingModel(for job: BuildJobRecord, locale: GuildLocale) -> BuildSigningDisplayModel {
        let isWindowsJob = job.kind == Guildhall_V1_JobKind.windows.protoEnumName
            || job.artifacts.contains(where: { name in
                let lower = name.name.lowercased()
                return lower.hasSuffix(".msix") || lower.hasSuffix(".exe") || lower.hasSuffix(".msi")
            })

        let signedWith = job.signedWith
        let rawMethod = signedWith?.method.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let rawLabel = signedWith?.label.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let methodLower = rawMethod.lowercased()
        let labelLower = rawLabel.lowercased()

        let isUnsignedWindows = (isWindowsJob && (methodLower == "none" || labelLower == "unsigned" || (signedWith == nil && !job.needsSigning)))
            || methodLower == "none"
            || labelLower == "unsigned"

        let isSelfSignedTestWindows = methodLower == "self_signed_test"
            || labelLower == "test_signed"
            || labelLower == "self_signed_test"

        let isProductionLocalPfx = methodLower == "local_pfx"
            || (isWindowsJob && labelLower == "signed" && !isSelfSignedTestWindows && !isUnsignedWindows)

        let windowsProviderLabel: String?
        let windowsBadgeTone: GuildBadgeTone?
        let smartScreenNote: String?

        if isProductionLocalPfx {
            // Production `local_pfx` displays NO warning label (WP-143, WP-193, R45).
            windowsProviderLabel = nil
            windowsBadgeTone = nil
            smartScreenNote = nil
        } else if isSelfSignedTestWindows {
            windowsProviderLabel = MacL10n.string("signing.windows.testSigned", locale: locale)
            windowsBadgeTone = .warning
            smartScreenNote = MacL10n.string("mac.builds.windows.smartscreen", locale: locale)
        } else if isUnsignedWindows {
            windowsProviderLabel = MacL10n.string("signing.windows.unsigned", locale: locale)
            windowsBadgeTone = .warning
            smartScreenNote = MacL10n.string("mac.builds.windows.smartscreen", locale: locale)
        } else {
            windowsProviderLabel = nil
            windowsBadgeTone = nil
            smartScreenNote = nil
        }

        let shortSHA: String? = {
            guard let commit = signedWith?.devinfoCommit.trimmingCharacters(in: .whitespacesAndNewlines), !commit.isEmpty else {
                return nil
            }
            return String(commit.prefix(7))
        }()

        // Build canonical `"Signed with: <app> · <method> · devinfo <sha7>"` summary when real signing metadata exists.
        let signedWithLine: String?
        if let signedWith, !isUnsignedWindows {
            var parts: [String] = []
            let app = signedWith.appKey.trimmingCharacters(in: .whitespacesAndNewlines)
            if !app.isEmpty {
                parts.append(app)
            } else if !job.appKey.isEmpty {
                parts.append(job.appKey)
            }
            if !rawMethod.isEmpty {
                parts.append(rawMethod)
            } else if !rawLabel.isEmpty {
                parts.append(rawLabel)
            }
            if let shortSHA {
                parts.append("devinfo \(shortSHA)")
            }
            if !parts.isEmpty {
                let joined = parts.joined(separator: " · ")
                signedWithLine = MacL10n.string("mac.builds.signedWith", locale: locale, args: [joined])
            } else {
                signedWithLine = nil
            }
        } else {
            signedWithLine = nil
        }

        return BuildSigningDisplayModel(
            signedWithLine: signedWithLine,
            windowsProviderLabel: windowsProviderLabel,
            windowsBadgeTone: windowsBadgeTone,
            smartScreenNote: smartScreenNote,
            devinfoShortSHA: shortSHA
        )
    }

    /// Formats the P08 live queue route label for every row:
    /// - `"hub"`
    /// - `"node: <name>"`
    /// - `"cloud: <runner>"`
    /// - `"waiting for heavy-job window ({start})"` (strictly dynamic from `window`, zero hardcoded `01:00`/`05:00`!)
    public static func queueRouteDisplay(
        for job: BuildJobRecord,
        window: WindowStatusState?,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> (label: String, icon: GuildIcon, tone: GuildBadgeTone, windowWaitText: String?) {
        let kind = job.route?.kind ?? ""
        switch kind {
        case Guildhall_V1_RouteKind.node.protoEnumName:
            let nodeName = firstNonEmpty(job.route?.nodeName, job.nodeName, job.route?.nodeID, job.nodeID, "node")
            return (
                MacL10n.string("job.route.node", locale: locale, args: [nodeName]),
                .buildNode,
                .info,
                nil
            )

        case Guildhall_V1_RouteKind.cloud.protoEnumName:
            let runner = firstNonEmpty(job.route?.cloudRunnerName, job.route?.cloudRunnerID, "runner")
            return (
                MacL10n.string("job.route.cloud", locale: locale, args: [runner]),
                .cloudRunner,
                .ai,
                nil
            )

        case Guildhall_V1_RouteKind.window.protoEnumName:
            let start = BuildJobPresentation.resolvedWindowStart(window: window, locale: locale, timeZone: timeZone)
            let routeLabel: String
            if let start, !start.isEmpty {
                routeLabel = MacL10n.string("mac.builds.workspace.route.waitingWindow", locale: locale, args: [start])
            } else {
                routeLabel = MacL10n.string("mac.builds.workspace.route.waitingWindowNoTime", locale: locale)
            }
            let detail = BuildJobPresentation.heavyWindowWaitText(window: window, locale: locale, timeZone: timeZone)
            return (routeLabel, .exclusiveWindow, .warning, detail)

        case Guildhall_V1_RouteKind.hub.protoEnumName:
            if job.waitingReason == "heavy_window" {
                let start = BuildJobPresentation.resolvedWindowStart(window: window, locale: locale, timeZone: timeZone)
                let routeLabel: String
                if let start, !start.isEmpty {
                    routeLabel = MacL10n.string("mac.builds.workspace.route.waitingWindow", locale: locale, args: [start])
                } else {
                    routeLabel = MacL10n.string("mac.builds.workspace.route.waitingWindowNoTime", locale: locale)
                }
                let detail = BuildJobPresentation.heavyWindowWaitText(window: window, locale: locale, timeZone: timeZone)
                return (routeLabel, .exclusiveWindow, .warning, detail)
            }
            return (MacL10n.string("job.route.hub", locale: locale), .hubStatus, .neutral, nil)

        default:
            if job.waitingReason == "heavy_window" {
                let start = BuildJobPresentation.resolvedWindowStart(window: window, locale: locale, timeZone: timeZone)
                let routeLabel: String
                if let start, !start.isEmpty {
                    routeLabel = MacL10n.string("mac.builds.workspace.route.waitingWindow", locale: locale, args: [start])
                } else {
                    routeLabel = MacL10n.string("mac.builds.workspace.route.waitingWindowNoTime", locale: locale)
                }
                let detail = BuildJobPresentation.heavyWindowWaitText(window: window, locale: locale, timeZone: timeZone)
                return (routeLabel, .exclusiveWindow, .warning, detail)
            }
            if !job.ranOn.isEmpty {
                return parseRanOnLabel(job.ranOn, locale: locale)
            }
            if !job.nodeName.isEmpty {
                return (
                    MacL10n.string("job.route.node", locale: locale, args: [job.nodeName]),
                    .buildNode,
                    .info,
                    nil
                )
            }
            if let label = job.route?.label, !label.isEmpty {
                return parseRanOnLabel(label, locale: locale)
            }
            return (MacL10n.string("job.route.hub", locale: locale), .hubStatus, .neutral, nil)
        }
    }

    /// Formats P07 "Ran on" location (prefers actual `ranOn` when set, falling back to `queueRouteDisplay`).
    public static func ranOnDisplay(
        for job: BuildJobRecord,
        window: WindowStatusState?,
        locale: GuildLocale,
        timeZone: TimeZone = .current
    ) -> (label: String, icon: GuildIcon, tone: GuildBadgeTone) {
        let trimmedRanOn = job.ranOn.trimmingCharacters(in: .whitespacesAndNewlines)
        if !trimmedRanOn.isEmpty {
            let parsed = parseRanOnLabel(trimmedRanOn, locale: locale)
            return (parsed.label, parsed.icon, parsed.tone)
        }
        let queued = queueRouteDisplay(for: job, window: window, locale: locale, timeZone: timeZone)
        return (queued.label, queued.icon, queued.tone)
    }

    public static func parseRanOnLabel(
        _ raw: String,
        locale: GuildLocale
    ) -> (label: String, icon: GuildIcon, tone: GuildBadgeTone, windowWaitText: String?) {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        let lower = trimmed.lowercased()
        if lower == "hub" {
            return (MacL10n.string("job.route.hub", locale: locale), .hubStatus, .neutral, nil)
        }
        if lower.hasPrefix("node:") {
            let name = String(trimmed.dropFirst("node:".count)).trimmingCharacters(in: .whitespaces)
            return (MacL10n.string("job.route.node", locale: locale, args: [name.isEmpty ? "node" : name]), .buildNode, .info, nil)
        }
        if lower.hasPrefix("cloud:") {
            let runner = String(trimmed.dropFirst("cloud:".count)).trimmingCharacters(in: .whitespaces)
            return (MacL10n.string("job.route.cloud", locale: locale, args: [runner.isEmpty ? "runner" : runner]), .cloudRunner, .ai, nil)
        }
        return (trimmed, .hubStatus, .neutral, nil)
    }

    public static func routeCategory(for job: BuildJobRecord) -> BuildRouteFilter {
        if let kind = job.route?.kind {
            switch kind {
            case Guildhall_V1_RouteKind.node.protoEnumName: return .node
            case Guildhall_V1_RouteKind.cloud.protoEnumName: return .cloud
            case Guildhall_V1_RouteKind.window.protoEnumName: return .window
            case Guildhall_V1_RouteKind.hub.protoEnumName:
                return job.waitingReason == "heavy_window" ? .window : .hub
            default: break
            }
        }
        if job.waitingReason == "heavy_window" { return .window }
        let ranLower = job.ranOn.lowercased()
        if ranLower.hasPrefix("cloud:") { return .cloud }
        if ranLower.hasPrefix("node:") || !job.nodeName.isEmpty || !job.nodeID.isEmpty { return .node }
        return .hub
    }

    public static func priorityLabel(_ priority: String, locale: GuildLocale) -> String {
        switch priority {
        case Guildhall_V1_JobPriority.p0.protoEnumName:
            return MacL10n.string("mac.builds.workspace.priority.p0", locale: locale)
        case Guildhall_V1_JobPriority.maintenance.protoEnumName:
            return MacL10n.string("mac.builds.workspace.priority.maintenance", locale: locale)
        case Guildhall_V1_JobPriority.background.protoEnumName:
            return MacL10n.string("mac.builds.workspace.priority.background", locale: locale)
        default:
            return MacL10n.string("mac.builds.workspace.priority.normal", locale: locale)
        }
    }

    public static func priorityRank(_ priority: String) -> Int {
        switch priority {
        case Guildhall_V1_JobPriority.p0.protoEnumName: return 0
        case Guildhall_V1_JobPriority.maintenance.protoEnumName: return 1
        case Guildhall_V1_JobPriority.normal.protoEnumName: return 2
        case Guildhall_V1_JobPriority.background.protoEnumName: return 3
        default: return 2
        }
    }

    public static func priorityProto(from name: String) -> Guildhall_V1_JobPriority {
        switch name {
        case Guildhall_V1_JobPriority.p0.protoEnumName: return .p0
        case Guildhall_V1_JobPriority.maintenance.protoEnumName: return .maintenance
        case Guildhall_V1_JobPriority.background.protoEnumName: return .background
        default: return .normal
        }
    }

    /// Formats duration cleanly in binary-friendly human units (`42s`, `3m 12s`, `1h 04m`).
    public static func formatDuration(startedAt: Int64?, endedAt: Int64?, nowMs: Int64, locale: GuildLocale) -> String {
        guard let startedAt, startedAt > 0 else { return "—" }
        let end = (endedAt ?? 0) > 0 ? endedAt! : nowMs
        let elapsedMs = max(0, end - startedAt)
        let totalSeconds = elapsedMs / 1000
        if totalSeconds < 1 {
            return "\(elapsedMs) ms"
        }
        if totalSeconds < 60 {
            return locale == .zhHans ? "\(totalSeconds) 秒" : "\(totalSeconds)s"
        }
        let minutes = totalSeconds / 60
        let seconds = totalSeconds % 60
        if minutes < 60 {
            return locale == .zhHans ? "\(minutes) 分 \(seconds) 秒" : "\(minutes)m \(seconds)s"
        }
        let hours = minutes / 60
        let remMinutes = minutes % 60
        return locale == .zhHans ? "\(hours) 小时 \(remMinutes) 分" : "\(hours)h \(remMinutes)m"
    }

    /// Formats binary byte sizes strictly using binary units (`B`, `KiB`, `MiB`, `GiB` per AGENTS.md).
    public static func formatBinaryBytes(_ bytes: Int64) -> String {
        let clamped = max(0, bytes)
        let kib: Double = 1024.0
        let mib: Double = kib * 1024.0
        let gib: Double = mib * 1024.0
        let d = Double(clamped)
        if d >= gib {
            return String(format: "%.2f GiB", d / gib)
        }
        if d >= mib {
            return String(format: "%.1f MiB", d / mib)
        }
        if d >= kib {
            return String(format: "%.1f KiB", d / kib)
        }
        return "\(clamped) B"
    }

    /// Formats integer micro-units into USD text (e.g. `125000` -> `$0.1250`, `2500000` -> `$2.50`).
    public static func formatCostMicro(_ costMicro: Int64) -> String {
        let amount = Double(max(0, costMicro)) / 1_000_000.0
        if amount == 0 { return "$0.00" }
        if amount < 0.01 { return String(format: "$%.4f", amount) }
        return String(format: "$%.2f", amount)
    }

    /// Extracts pass / fail / skip test counts from run summary, steps, and job summaries.
    public static func parseTestSummary(
        summaryText: String,
        stepDetails: [String],
        jobSummaries: [String]
    ) -> RunTestSummary? {
        let sources = ([summaryText] + stepDetails + jobSummaries).filter { !$0.isEmpty }
        var passed = 0
        var failed = 0
        var skipped = 0
        var matchedAny = false

        let passedRegex = try? NSRegularExpression(pattern: #"(\d+)\s+passed"#, options: [.caseInsensitive])
        let failedRegex = try? NSRegularExpression(pattern: #"(\d+)\s+failed"#, options: [.caseInsensitive])
        let skippedRegex = try? NSRegularExpression(pattern: #"(\d+)\s+skipped"#, options: [.caseInsensitive])

        for text in sources {
            let range = NSRange(text.startIndex..<text.endIndex, in: text)
            if let m = passedRegex?.firstMatch(in: text, range: range),
               let r = Range(m.range(at: 1), in: text),
               let val = Int(text[r])
            {
                passed = max(passed, val)
                matchedAny = true
            }
            if let m = failedRegex?.firstMatch(in: text, range: range),
               let r = Range(m.range(at: 1), in: text),
               let val = Int(text[r])
            {
                failed = max(failed, val)
                matchedAny = true
            }
            if let m = skippedRegex?.firstMatch(in: text, range: range),
               let r = Range(m.range(at: 1), in: text),
               let val = Int(text[r])
            {
                skipped = max(skipped, val)
                matchedAny = true
            }
        }
        return matchedAny ? RunTestSummary(passed: passed, failed: failed, skipped: skipped) : nil
    }

    private static func firstNonEmpty(_ values: String?...) -> String {
        for v in values {
            if let v, !v.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                return v
            }
        }
        return ""
    }
}

// MARK: - Workspace File Tree & Unified Diff Models (P08 Build workspace)

public enum WorkspaceFileChangeKind: String, Sendable, Equatable, Hashable {
    case added
    case modified
    case deleted
    case renamed

    public init(rawChange: String) {
        switch rawChange.lowercased() {
        case "added", "a": self = .added
        case "deleted", "removed", "d": self = .deleted
        case "renamed", "r": self = .renamed
        default: self = .modified
        }
    }

    public var badgeLetter: String {
        switch self {
        case .added: return "A"
        case .modified: return "M"
        case .deleted: return "D"
        case .renamed: return "R"
        }
    }

    public var badgeTone: GuildBadgeTone {
        switch self {
        case .added: return .success
        case .modified: return .info
        case .deleted: return .critical
        case .renamed: return .ai
        }
    }
}

/// One changed file in P08 Build workspace along with its unified diff text.
public struct WorkspaceFileEntry: Identifiable, Sendable, Equatable, Hashable {
    public var id: String { path }
    public let path: String
    public let change: WorkspaceFileChangeKind
    public let additions: Int
    public let deletions: Int
    public let unifiedDiff: String

    public init(
        path: String,
        change: WorkspaceFileChangeKind,
        additions: Int,
        deletions: Int,
        unifiedDiff: String = ""
    ) {
        self.path = path
        self.change = change
        self.additions = additions
        self.deletions = deletions
        self.unifiedDiff = unifiedDiff
    }
}

/// Interactive hierarchical file-tree node built from flat workspace file paths.
public struct WorkspaceFileTreeNode: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let name: String
    public let fullPath: String
    public let isDirectory: Bool
    public let fileEntry: WorkspaceFileEntry?
    public let children: [WorkspaceFileTreeNode]

    public init(
        id: String,
        name: String,
        fullPath: String,
        isDirectory: Bool,
        fileEntry: WorkspaceFileEntry? = nil,
        children: [WorkspaceFileTreeNode] = []
    ) {
        self.id = id
        self.name = name
        self.fullPath = fullPath
        self.isDirectory = isDirectory
        self.fileEntry = fileEntry
        self.children = children
    }

    /// Builds a deterministic hierarchical directory/file tree (directories first, then files alphabetically).
    public static func buildTree(from entries: [WorkspaceFileEntry]) -> [WorkspaceFileTreeNode] {
        final class Builder {
            let name: String
            let fullPath: String
            var isDirectory: Bool
            var entry: WorkspaceFileEntry?
            var children: [String: Builder] = [:]

            init(name: String, fullPath: String, isDirectory: Bool) {
                self.name = name
                self.fullPath = fullPath
                self.isDirectory = isDirectory
            }

            func freeze() -> WorkspaceFileTreeNode {
                let sortedKids = children.values
                    .sorted { lhs, rhs in
                        if lhs.isDirectory != rhs.isDirectory {
                            return lhs.isDirectory
                        }
                        return lhs.name.localizedCaseInsensitiveCompare(rhs.name) == .orderedAscending
                    }
                    .map { $0.freeze() }
                return WorkspaceFileTreeNode(
                    id: fullPath,
                    name: name,
                    fullPath: fullPath,
                    isDirectory: isDirectory,
                    fileEntry: entry,
                    children: sortedKids
                )
            }
        }

        let root = Builder(name: "", fullPath: "", isDirectory: true)
        for entry in entries {
            let normalized = entry.path.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
            guard !normalized.isEmpty else { continue }
            let components = normalized.split(separator: "/").map(String.init)
            var current = root
            var runningPath = ""
            for (index, comp) in components.enumerated() {
                runningPath = runningPath.isEmpty ? comp : "\(runningPath)/\(comp)"
                let isLast = index == components.count - 1
                if let existing = current.children[comp] {
                    if isLast {
                        existing.entry = entry
                    }
                    current = existing
                } else {
                    let node = Builder(name: comp, fullPath: runningPath, isDirectory: !isLast)
                    if isLast {
                        node.entry = entry
                    }
                    current.children[comp] = node
                    current = node
                }
            }
        }
        return root.freeze().children
    }
}

/// One parsed line of a unified diff in P08 Build workspace.
public struct UnifiedDiffLine: Identifiable, Sendable, Equatable, Hashable {
    public enum Kind: Sendable, Equatable, Hashable {
        case header
        case hunkHeader
        case addition
        case deletion
        case context
    }

    public let id: Int
    public let kind: Kind
    public let oldLineNumber: Int?
    public let newLineNumber: Int?
    public let text: String

    public init(id: Int, kind: Kind, oldLineNumber: Int?, newLineNumber: Int?, text: String) {
        self.id = id
        self.kind = kind
        self.oldLineNumber = oldLineNumber
        self.newLineNumber = newLineNumber
        self.text = text
    }
}

/// Parsed unified diff model ready for clean monospace rendering in P08.
public struct FileDiffModel: Sendable, Equatable {
    public let path: String
    public let change: WorkspaceFileChangeKind
    public let additions: Int
    public let deletions: Int
    public let lines: [UnifiedDiffLine]

    public init(
        path: String,
        change: WorkspaceFileChangeKind,
        additions: Int,
        deletions: Int,
        lines: [UnifiedDiffLine]
    ) {
        self.path = path
        self.change = change
        self.additions = additions
        self.deletions = deletions
        self.lines = lines
    }
}

public enum UnifiedDiffParser {
    private static let hunkRegex = try? NSRegularExpression(pattern: #"^@@\s+-(\d+)(?:,\d+)?\s+\+(\d+)(?:,\d+)?\s+@@"#)

    public static func parse(entry: WorkspaceFileEntry) -> FileDiffModel {
        guard !entry.unifiedDiff.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            return FileDiffModel(
                path: entry.path,
                change: entry.change,
                additions: entry.additions,
                deletions: entry.deletions,
                lines: []
            )
        }

        let rawLines = entry.unifiedDiff.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        var parsed: [UnifiedDiffLine] = []
        parsed.reserveCapacity(rawLines.count)

        var oldLine = 1
        var newLine = 1
        var countedAdds = 0
        var countedDels = 0

        for (idx, line) in rawLines.enumerated() {
            if line.hasPrefix("@@") {
                if let match = hunkRegex?.firstMatch(in: line, range: NSRange(line.startIndex..<line.endIndex, in: line)),
                   let rOld = Range(match.range(at: 1), in: line),
                   let rNew = Range(match.range(at: 2), in: line),
                   let parsedOld = Int(line[rOld]),
                   let parsedNew = Int(line[rNew])
                {
                    oldLine = parsedOld
                    newLine = parsedNew
                }
                parsed.append(UnifiedDiffLine(id: idx, kind: .hunkHeader, oldLineNumber: nil, newLineNumber: nil, text: line))
            } else if line.hasPrefix("diff --git") || line.hasPrefix("index ") || line.hasPrefix("--- ") || line.hasPrefix("+++ ") {
                parsed.append(UnifiedDiffLine(id: idx, kind: .header, oldLineNumber: nil, newLineNumber: nil, text: line))
            } else if line.hasPrefix("+") {
                countedAdds += 1
                parsed.append(UnifiedDiffLine(id: idx, kind: .addition, oldLineNumber: nil, newLineNumber: newLine, text: line))
                newLine += 1
            } else if line.hasPrefix("-") {
                countedDels += 1
                parsed.append(UnifiedDiffLine(id: idx, kind: .deletion, oldLineNumber: oldLine, newLineNumber: nil, text: line))
                oldLine += 1
            } else {
                parsed.append(UnifiedDiffLine(id: idx, kind: .context, oldLineNumber: oldLine, newLineNumber: newLine, text: line))
                oldLine += 1
                newLine += 1
            }
        }

        return FileDiffModel(
            path: entry.path,
            change: entry.change,
            additions: entry.additions > 0 ? entry.additions : countedAdds,
            deletions: entry.deletions > 0 ? entry.deletions : countedDels,
            lines: parsed
        )
    }
}
