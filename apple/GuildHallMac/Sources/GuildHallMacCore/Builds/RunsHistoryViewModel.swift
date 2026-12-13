// GuildHallMacCore — P12 Runs history ViewModel: unified, multi-axis filterable & paginated history
// of agent runs and build jobs by project, kind, state, route (hub/node/cloud/window), initiator,
// and search query, with click-through navigation to P07 Run detail and P08 Build workspace.
// Spec: Dev Plan §4.7, §7.4, §14.1, §22 WP-143; Master Plan R17, R22, R42, R45, R48.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation

/// Unified history row representing either an agent/automation/report Run (P07) or a BuildJob (P08).
public struct RunsHistoryRowModel: Identifiable, Sendable, Equatable {
    public enum EntrySource: String, Sendable, Equatable {
        case run
        case buildJob
    }

    public let id: String
    public let source: EntrySource
    public let runID: String?
    public let jobID: String?
    public let threadID: String?
    public let projectID: String
    public let projectName: String
    public let title: String
    public let summary: String
    public let normalizedKind: String
    public let kindLabel: String
    public let normalizedState: String
    public let stateLabel: String
    public let stateTone: GuildBadgeTone
    public let stateIcon: GuildIcon
    public let routeCategory: BuildRouteFilter?
    public let routeLabel: String
    public let routeIcon: GuildIcon
    public let routeTone: GuildBadgeTone
    public let initiatorID: String
    public let startedAt: Int64
    public let durationText: String
    public let costText: String?
    public let signing: BuildSigningDisplayModel?
    public let searchHaystack: String

    /// Default click-through route: P07 Run detail for runs, P08 Build workspace for build jobs.
    public var primaryRoute: MacRoute {
        switch source {
        case .run:
            return .runDetail(runID: runID ?? id)
        case .buildJob:
            return .buildWorkspace(jobID: jobID ?? id)
        }
    }
}

/// Main-actor observable ViewModel for P12 Runs history.
@Observable
@MainActor
public final class RunsHistoryViewModel {
    public let appStore: AppStore
    public let timeZone: TimeZone
    private let service: any BuildWorkspaceServiceClient

    // Multi-axis filters
    public var searchQuery: String = "" { didSet { currentPage = 1 } }
    public var selectedProjectID: String? = nil { didSet { currentPage = 1 } }
    public var selectedKind: String? = nil { didSet { currentPage = 1 } }
    public var selectedState: String? = nil { didSet { currentPage = 1 } }
    public var selectedRoute: BuildRouteFilter? = nil { didSet { currentPage = 1 } }
    public var selectedInitiatorID: String? = nil { didSet { currentPage = 1 } }

    // Pagination
    public var pageSize: Int = 25 { didSet { currentPage = 1 } }
    public var currentPage: Int = 1

    // Loaded hub records
    public private(set) var loadedRuns: [RunRecord] = []
    public private(set) var loadedJobs: [BuildJobRecord] = []
    public private(set) var nextPageToken: String = ""
    public private(set) var isLoading: Bool = false
    public private(set) var isLoadingMore: Bool = false
    public var errorMessage: String?

    public init(
        appStore: AppStore,
        service: (any BuildWorkspaceServiceClient)? = nil,
        timeZone: TimeZone = .current
    ) {
        self.appStore = appStore
        self.timeZone = timeZone
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCBuildWorkspaceServiceClient(rpc: rpc)
        } else {
            self.service = FakeBuildWorkspaceServiceClient()
        }
    }

    public var hasActiveFilters: Bool {
        !searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            || selectedProjectID != nil
            || selectedKind != nil
            || selectedState != nil
            || selectedRoute != nil
            || selectedInitiatorID != nil
    }

    public func clearFilters() {
        searchQuery = ""
        selectedProjectID = nil
        selectedKind = nil
        selectedState = nil
        selectedRoute = nil
        selectedInitiatorID = nil
        currentPage = 1
    }

    /// Combined deduplicated build jobs (live `BuildQueueStore` overlays RPC `loadedJobs`).
    private var combinedJobs: [BuildJobRecord] {
        var byID: [String: BuildJobRecord] = [:]
        for job in loadedJobs {
            byID[job.id] = job
        }
        for job in appStore.buildQueueStore.state.jobs {
            byID[job.id] = job
        }
        return Array(byID.values)
    }

    /// Available project options for the project filter picker.
    public var availableProjects: [(id: String, name: String)] {
        var seen: [String: String] = [:]
        for p in appStore.projectStore.projects {
            seen[p.id] = p.name.isEmpty ? p.id : p.name
        }
        for r in loadedRuns where !r.projectID.isEmpty && seen[r.projectID] == nil {
            seen[r.projectID] = r.projectID
        }
        for j in combinedJobs where !j.projectID.isEmpty && seen[j.projectID] == nil {
            seen[j.projectID] = j.projectID
        }
        return seen.map { ($0.key, $0.value) }.sorted { $0.name.localizedCaseInsensitiveCompare($1.name) == .orderedAscending }
    }

    /// Available normalized kind values present across runs and build jobs (plus canonical build kinds).
    public var availableKinds: [String] {
        var set = Set<String>([
            "turn", "automation", "report",
            "compile", "test", "ui_test", "package", "package_preview",
            "windows", "release", "upload", "maintenance", "signing_maintenance",
        ])
        for r in loadedRuns { set.insert(Self.normalizeRunKind(r.kind)) }
        for j in combinedJobs { set.insert(Self.normalizeJobKind(j.kind)) }
        return set.sorted()
    }

    /// Available normalized state filter values.
    public var availableStates: [String] {
        ["running", "queued", "held", "succeeded", "failed", "cancelled", "timed_out", "interrupted"]
    }

    /// Available distinct initiator IDs across loaded runs and jobs.
    public var availableInitiators: [String] {
        var set = Set<String>()
        for r in loadedRuns where !r.initiatorID.isEmpty { set.insert(r.initiatorID) }
        for j in combinedJobs where !j.initiatorID.isEmpty { set.insert(j.initiatorID) }
        return set.sorted()
    }

    /// All unified rows (newest first) before filtering.
    public func allRows(locale: GuildLocale, nowMs: Int64? = nil) -> [RunsHistoryRowModel] {
        let now = nowMs ?? appStore.clock.nowMs()
        let window = appStore.hubStatusStore.hubState.status?.window
        var rows: [RunsHistoryRowModel] = []
        rows.reserveCapacity(loadedRuns.count + combinedJobs.count)

        for run in loadedRuns {
            let projName = projectName(for: run.projectID)
            let normKind = Self.normalizeRunKind(run.kind)
            let kindText = runKindDisplay(normKind, locale: locale)
            let normState = Self.normalizeState(run.state.isEmpty ? (run.turn?.state ?? "") : run.state)
            let stMeta = stateMetadata(forNormalizedState: normState, locale: locale)
            let startMs = run.startedAt ?? run.turn?.startedAt ?? 0
            let endMs = run.endedAt ?? run.turn?.endedAt
            let duration = BuildSigningPresentation.formatDuration(startedAt: startMs > 0 ? startMs : nil, endedAt: endMs, nowMs: now, locale: locale)
            let cost = run.costMicro > 0 ? BuildSigningPresentation.formatCostMicro(run.costMicro) : nil
            let title = !run.summary.isEmpty ? run.summary : "\(kindText) · \(run.id)"
            let backend = run.turn?.backend ?? ""
            let model = run.turn?.model ?? ""
            let routeLabel = MacL10n.string("job.route.hub", locale: locale)

            let haystack = [
                run.id, run.refID, title, run.summary, run.projectID, projName,
                run.initiatorID, normKind, kindText, normState, backend, model, routeLabel,
            ].joined(separator: " ").lowercased()

            rows.append(RunsHistoryRowModel(
                id: "run:\(run.id)",
                source: .run,
                runID: run.id,
                jobID: nil,
                threadID: run.threadID.isEmpty ? nil : run.threadID,
                projectID: run.projectID,
                projectName: projName,
                title: title,
                summary: backend.isEmpty ? run.id : "\(backend) · \(model)",
                normalizedKind: normKind,
                kindLabel: kindText,
                normalizedState: normState,
                stateLabel: stMeta.label,
                stateTone: stMeta.tone,
                stateIcon: stMeta.icon,
                routeCategory: .hub,
                routeLabel: routeLabel,
                routeIcon: .hubStatus,
                routeTone: .neutral,
                initiatorID: run.initiatorID,
                startedAt: startMs,
                durationText: duration,
                costText: cost,
                signing: nil,
                searchHaystack: haystack
            ))
        }

        for job in combinedJobs {
            let projName = projectName(for: job.projectID)
            let normKind = Self.normalizeJobKind(job.kind)
            let kindText = BuildJobPresentation.kindLabel(for: job.kind)
            let normState = Self.normalizeState(job.state)
            let stMeta = BuildJobPresentation.stateMetadata(for: job.state, locale: locale)
            let routeCat = BuildSigningPresentation.routeCategory(for: job)
            let routeDisp = BuildSigningPresentation.ranOnDisplay(for: job, window: window, locale: locale, timeZone: timeZone)
            let signing = BuildSigningPresentation.signingModel(for: job, locale: locale)
            let startMs = job.startedAt ?? job.enqueuedAt
            let duration = BuildSigningPresentation.formatDuration(startedAt: job.startedAt, endedAt: job.endedAt, nowMs: now, locale: locale)
            let title = !job.title.isEmpty ? job.title : "\(kindText.capitalized) · \(projName)"

            let haystack = [
                job.id, title, job.summary, job.projectID, projName, job.initiatorID,
                normKind, kindText, normState, routeDisp.label, routeCat.rawValue,
                job.srcCommit, job.appKey, signing.signedWithLine ?? "", signing.windowsProviderLabel ?? "",
            ].joined(separator: " ").lowercased()

            rows.append(RunsHistoryRowModel(
                id: "job:\(job.id)",
                source: .buildJob,
                runID: job.turnID.isEmpty ? nil : job.turnID,
                jobID: job.id,
                threadID: job.threadID.isEmpty ? nil : job.threadID,
                projectID: job.projectID,
                projectName: projName,
                title: title,
                summary: job.summary.isEmpty ? job.id : job.summary,
                normalizedKind: normKind,
                kindLabel: kindText,
                normalizedState: normState,
                stateLabel: stMeta.label,
                stateTone: stMeta.tone,
                stateIcon: stMeta.icon,
                routeCategory: routeCat,
                routeLabel: routeDisp.label,
                routeIcon: routeDisp.icon,
                routeTone: routeDisp.tone,
                initiatorID: job.initiatorID,
                startedAt: startMs,
                durationText: duration,
                costText: nil,
                signing: signing.hasContent ? signing : nil,
                searchHaystack: haystack
            ))
        }

        return rows.sorted { lhs, rhs in
            if lhs.startedAt != rhs.startedAt {
                return lhs.startedAt > rhs.startedAt
            }
            return lhs.id < rhs.id
        }
    }

    /// Multi-axis filtered rows matching project, kind, state, route, initiator, and search query.
    public func filteredRows(locale: GuildLocale, nowMs: Int64? = nil) -> [RunsHistoryRowModel] {
        let queryTokens = searchQuery
            .trimmingCharacters(in: .whitespacesAndNewlines)
            .lowercased()
            .split(whereSeparator: { $0.isWhitespace })
            .map(String.init)

        return allRows(locale: locale, nowMs: nowMs).filter { row in
            if let pid = selectedProjectID, row.projectID != pid {
                return false
            }
            if let kind = selectedKind, row.normalizedKind != kind {
                return false
            }
            if let state = selectedState, row.normalizedState != state {
                return false
            }
            if let route = selectedRoute, row.routeCategory != route {
                return false
            }
            if let initiator = selectedInitiatorID, row.initiatorID != initiator {
                return false
            }
            if !queryTokens.isEmpty {
                for tok in queryTokens where !row.searchHaystack.contains(tok) {
                    return false
                }
            }
            return true
        }
    }

    public func totalPages(forFilteredCount count: Int) -> Int {
        max(1, Int(ceil(Double(count) / Double(max(1, pageSize)))))
    }

    public func paginatedRows(locale: GuildLocale, nowMs: Int64? = nil) -> (rows: [RunsHistoryRowModel], totalCount: Int, page: Int, totalPages: Int) {
        let filtered = filteredRows(locale: locale, nowMs: nowMs)
        let pages = totalPages(forFilteredCount: filtered.count)
        let clampedPage = min(max(1, currentPage), pages)
        let startIdx = (clampedPage - 1) * max(1, pageSize)
        let endIdx = min(filtered.count, startIdx + max(1, pageSize))
        let slice = startIdx < endIdx ? Array(filtered[startIdx..<endIdx]) : []
        return (slice, filtered.count, clampedPage, pages)
    }

    public func goToPreviousPage() {
        currentPage = max(1, currentPage - 1)
    }

    public func goToNextPage(totalPages: Int) {
        currentPage = min(max(1, totalPages), currentPage + 1)
    }

    // MARK: - Loading

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }

        var req = Guildhall_V1_RunServiceListRunsRequest()
        req.pageSize = Int32(max(pageSize, 50))

        do {
            async let runsCall = service.listRuns(req)
            async let queueCall = service.listQueue(projectID: "", includeRecent: true, mineOnly: false)
            let runsRes = try await runsCall
            let queueRes = try? await queueCall
            self.loadedRuns = runsRes.runs
            self.nextPageToken = runsRes.nextPageToken
            if let jobs = queueRes?.jobs {
                self.loadedJobs = jobs
            }
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    public func loadMoreFromHub() async {
        guard !nextPageToken.isEmpty, !isLoadingMore else { return }
        isLoadingMore = true
        defer { isLoadingMore = false }

        var req = Guildhall_V1_RunServiceListRunsRequest()
        req.pageSize = Int32(max(pageSize, 50))
        req.pageToken = nextPageToken

        do {
            let res = try await service.listRuns(req)
            let existingIDs = Set(loadedRuns.map(\.id))
            for run in res.runs where !existingIDs.contains(run.id) {
                loadedRuns.append(run)
            }
            self.nextPageToken = res.nextPageToken
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    // MARK: - Normalization & Helpers

    public static func normalizeRunKind(_ raw: String) -> String {
        let stripped = raw.replacingOccurrences(of: "RUN_KIND_", with: "").lowercased()
        return stripped.isEmpty || stripped == "unspecified" ? "turn" : stripped
    }

    public static func normalizeJobKind(_ raw: String) -> String {
        let stripped = raw.replacingOccurrences(of: "JOB_KIND_", with: "").lowercased()
        return stripped.isEmpty || stripped == "unspecified" ? "compile" : stripped
    }

    public static func normalizeState(_ raw: String) -> String {
        let stripped = raw
            .replacingOccurrences(of: "JOB_STATE_", with: "")
            .replacingOccurrences(of: "TURN_STATE_", with: "")
            .lowercased()
        switch stripped {
        case "completed", "succeeded": return "succeeded"
        case "stopped", "cancelled": return "cancelled"
        case "starting", "steering", "preparing", "running": return "running"
        case "pending", "waiting", "queued": return "queued"
        case "held": return "held"
        case "failed": return "failed"
        case "timed_out": return "timed_out"
        case "interrupted": return "interrupted"
        default: return stripped.isEmpty ? "queued" : stripped
        }
    }

    public func stateDisplayLabel(forNormalizedState state: String, locale: GuildLocale) -> String {
        stateMetadata(forNormalizedState: state, locale: locale).label
    }

    private func stateMetadata(forNormalizedState state: String, locale: GuildLocale) -> (label: String, tone: GuildBadgeTone, icon: GuildIcon) {
        switch state {
        case "succeeded":
            return (MacL10n.string("mac.home.myJobs.state.succeeded", locale: locale), .success, .checkCircle)
        case "failed":
            return (MacL10n.string("mac.home.myJobs.state.failed", locale: locale), .critical, .alertCritical)
        case "running":
            return (MacL10n.string("mac.home.myJobs.state.running", locale: locale), .ai, .runs)
        case "held":
            return (MacL10n.string("mac.home.myJobs.state.held", locale: locale), .warning, .signing)
        case "cancelled":
            return (MacL10n.string("mac.home.myJobs.state.cancelled", locale: locale), .neutral, .killSwitch)
        case "timed_out":
            return (MacL10n.string("mac.home.myJobs.state.timedOut", locale: locale), .critical, .clockEta)
        case "interrupted":
            return (MacL10n.string("mac.home.myJobs.state.interrupted", locale: locale), .warning, .alertWarning)
        default:
            return (MacL10n.string("mac.home.myJobs.state.queued", locale: locale), .info, .clockEta)
        }
    }

    private func runKindDisplay(_ normalizedKind: String, locale: GuildLocale) -> String {
        switch normalizedKind {
        case "automation": return MacL10n.string("mac.builds.runDetail.kind.automation", locale: locale)
        case "report": return MacL10n.string("mac.builds.runDetail.kind.report", locale: locale)
        default: return MacL10n.string("mac.builds.runDetail.kind.turn", locale: locale)
        }
    }

    private func projectName(for projectID: String) -> String {
        guard !projectID.isEmpty else { return "—" }
        if let proj = appStore.projectStore.projects.first(where: { $0.id == projectID }), !proj.name.isEmpty {
            return proj.name
        }
        return projectID
    }
}
