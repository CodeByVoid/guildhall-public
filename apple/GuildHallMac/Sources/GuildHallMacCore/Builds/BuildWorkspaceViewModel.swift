// GuildHallMacCore — P08 Build workspace ViewModel:
// - Interactive hierarchical file tree + file-by-file unified diff viewer
// - Live streaming build/terminal log viewer (`GetJobLog` + `job:<id>` stream chunks)
// - Explicit Terminal Takeover under the branch lock (60 s lease / 15 s heartbeat / fencing tokens)
//   with per-command developer audit attribution and clean refusal when another turn holds the lock
// - Live Queue Panel subscribed directly to `@Observable` `BuildQueueStore` + `HubStatusStore`
//   with exact positions (#1..#30+), `eta_at` (omitted when nil), dynamic routes (`hub`,
//   `node: <name>`, `cloud: <runner>`, `waiting for heavy-job window ({start})`), priority
//   adjustment (lead/admin), Pause/Resume queue (admin), and Cancel/Retry controls.
// Spec: Dev Plan §4.7, §7.4, §14.1, §16.11, §22 WP-143; Master Plan §0.2 item 11, R13, R14, R29, R42, R48, Part 22.16.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation

/// Center pane focus layout mode in P08 Build workspace.
public enum BuildWorkspaceCenterMode: String, CaseIterable, Sendable, Identifiable {
    case split
    case diffOnly
    case terminalOnly

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .split: return "mac.builds.workspace.viewMode.split"
        case .diffOnly: return "mac.builds.workspace.viewMode.diffOnly"
        case .terminalOnly: return "mac.builds.workspace.viewMode.terminalOnly"
        }
    }
}

/// Resolved live queue row displayed in P08 Build workspace's Live Queue Panel.
public struct BuildQueuePanelRowModel: Identifiable, Sendable, Equatable {
    public let id: String
    public let job: BuildJobRecord
    public let title: String
    public let projectName: String
    public let threadDisplayLabel: String
    public let initiatorLabel: String
    public let kindLabel: String
    public let priorityLabel: String
    public let stateLabel: String
    public let stateTone: GuildBadgeTone
    public let stateIcon: GuildIcon
    public let isRunning: Bool
    public let position: Int32?
    public let positionBadge: String?
    public let etaText: String?
    public let routeLabel: String
    public let routeIcon: GuildIcon
    public let routeTone: GuildBadgeTone
    public let windowWaitText: String?
    public let manualWindowAttribution: String?
    public let needsSigning: Bool
    public let progressPercent: Int32?
    public let canCancel: Bool
    public let canRetry: Bool
    public let canAdjustPriority: Bool
}

/// Main-actor observable ViewModel for P08 Build workspace.
@Observable
@MainActor
public final class BuildWorkspaceViewModel {
    public let appStore: AppStore
    public let timeZone: TimeZone
    private let service: any BuildWorkspaceServiceClient

    // Workspace selection & layout
    public var selectedJobID: String?
    public var selectedFilePath: String?
    public var fileFilterQuery: String = ""
    public var expandedDirectories: Set<String> = []
    public var centerMode: BuildWorkspaceCenterMode = .split
    public var followTerminalTail: Bool = true
    public var showTakeoverAuditDrawer: Bool = false

    // Workspace snapshot & branch lock state
    public private(set) var workspaceSnapshot: WorkspaceDiffSnapshot = WorkspaceDiffSnapshot()
    public private(set) var branchLocks: [WorkspaceBranchLock] = []
    public private(set) var activeTakeoverLease: TakeoverLease?
    public private(set) var takeoverAuditEntries: [TakeoverAuditEntry] = []
    public private(set) var takeoverTranscript: String = ""
    public var takeoverCommandInput: String = ""

    // Fallback loaded job metadata when inspecting a historical job not currently in BuildQueueStore
    public private(set) var loadedSelectedJob: BuildJobRecord?
    public private(set) var localQueueStatusOverride: QueueStatusState?
    public private(set) var isLoading: Bool = false
    public private(set) var isLoadingLog: Bool = false
    public private(set) var isExecutingTakeover: Bool = false
    public var errorMessage: String?
    public var takeoverErrorMessage: String?

    private var retainedJobTopic: String?
    private var heartbeatTask: Task<Void, Never>?

    public init(
        initialJobID: String? = nil,
        appStore: AppStore,
        service: (any BuildWorkspaceServiceClient)? = nil,
        timeZone: TimeZone = .current
    ) {
        self.selectedJobID = initialJobID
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

    // MARK: - Roles & Derived Workspace Context

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var canInitiateTakeover: Bool {
        roleSet.isDeveloperOrHigher
    }

    public var canAdjustPriority: Bool {
        roleSet.isLeadOrHigher
    }

    public var canPauseResumeQueue: Bool {
        roleSet.isAdmin
    }

    /// Currently inspected job (live `JobStore` > live `BuildQueueStore` > loaded RPC fallback).
    public var selectedJob: BuildJobRecord? {
        if let id = selectedJobID {
            if let liveJob = appStore.jobStore.state(for: id).job {
                return liveJob
            }
            if let qJob = appStore.buildQueueStore.state.jobs.first(where: { $0.id == id }) {
                return qJob
            }
            if loadedSelectedJob?.id == id {
                return loadedSelectedJob
            }
        }
        return appStore.buildQueueStore.state.jobs.first(where: { $0.state == Guildhall_V1_JobState.running.protoEnumName })
            ?? appStore.buildQueueStore.state.jobs.first
            ?? loadedSelectedJob
    }

    public var activeThreadID: String {
        selectedJob?.threadID ?? appStore.threadStore.activeThreadID ?? ""
    }

    public var activeProjectID: String {
        selectedJob?.projectID ?? appStore.projectStore.selectedProject?.id ?? ""
    }

    public var lockResource: String {
        if !workspaceSnapshot.lockResource.isEmpty {
            return workspaceSnapshot.lockResource
        }
        if !workspaceSnapshot.repositoryID.isEmpty, !workspaceSnapshot.branch.isEmpty {
            return "\(workspaceSnapshot.repositoryID):\(workspaceSnapshot.branch)"
        }
        if !activeThreadID.isEmpty, let thr = findThread(activeThreadID), !thr.repositoryID.isEmpty, !thr.branch.isEmpty {
            return "\(thr.repositoryID):\(thr.branch)"
        }
        if let job = selectedJob, !job.id.isEmpty {
            return "job:\(job.id)"
        }
        return "repo:main"
    }

    /// Active unexpired branch lock currently guarding `lockResource`, if any.
    public var currentResourceLock: WorkspaceBranchLock? {
        let nowMs = appStore.clock.nowMs()
        return branchLocks.first(where: {
            $0.resource == lockResource && !$0.expired && ($0.leaseExpiresAt == 0 || nowMs < $0.leaseExpiresAt)
        })
    }

    /// Effective queue status combining live `buildq` stream status with latest RPC pause/resume response.
    public var queueStatus: QueueStatusState? {
        appStore.buildQueueStore.state.status ?? localQueueStatusOverride
    }

    public var isQueuePaused: Bool {
        queueStatus?.paused ?? false
    }

    // MARK: - File Tree & Unified Diff (P08 Left & Top-Center Panes)

    /// Combined workspace files from snapshot + live `ThreadStore` `agent.file.changed` stream updates.
    public var allWorkspaceFiles: [WorkspaceFileEntry] {
        var byPath: [String: WorkspaceFileEntry] = [:]
        var order: [String] = []

        for file in workspaceSnapshot.files {
            if byPath[file.path] == nil { order.append(file.path) }
            byPath[file.path] = file
        }

        if !activeThreadID.isEmpty {
            let liveFiles = appStore.threadStore.state(for: activeThreadID).filesChanged
            for f in liveFiles {
                if let existing = byPath[f.path] {
                    byPath[f.path] = WorkspaceFileEntry(
                        path: f.path,
                        change: WorkspaceFileChangeKind(rawChange: f.change),
                        additions: Int(f.additions),
                        deletions: Int(f.deletions),
                        unifiedDiff: existing.unifiedDiff
                    )
                } else {
                    order.append(f.path)
                    byPath[f.path] = WorkspaceFileEntry(
                        path: f.path,
                        change: WorkspaceFileChangeKind(rawChange: f.change),
                        additions: Int(f.additions),
                        deletions: Int(f.deletions),
                        unifiedDiff: ""
                    )
                }
            }
        }

        return order.compactMap { byPath[$0] }
    }

    public var filteredWorkspaceFiles: [WorkspaceFileEntry] {
        let q = fileFilterQuery.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !q.isEmpty else { return allWorkspaceFiles }
        return allWorkspaceFiles.filter { $0.path.lowercased().contains(q) }
    }

    public var fileTreeNodes: [WorkspaceFileTreeNode] {
        WorkspaceFileTreeNode.buildTree(from: filteredWorkspaceFiles)
    }

    public var totalFileAdditions: Int {
        allWorkspaceFiles.reduce(0) { $0 + $1.additions }
    }

    public var totalFileDeletions: Int {
        allWorkspaceFiles.reduce(0) { $0 + $1.deletions }
    }

    public var selectedFileEntry: WorkspaceFileEntry? {
        if let path = selectedFilePath, let match = allWorkspaceFiles.first(where: { $0.path == path }) {
            return match
        }
        return allWorkspaceFiles.first
    }

    public var selectedFileDiff: FileDiffModel? {
        guard let entry = selectedFileEntry else { return nil }
        return UnifiedDiffParser.parse(entry: entry)
    }

    public func toggleDirectory(_ path: String) {
        if expandedDirectories.contains(path) {
            expandedDirectories.remove(path)
        } else {
            expandedDirectories.insert(path)
        }
    }

    public func expandAllDirectories(in nodes: [WorkspaceFileTreeNode]) {
        for node in nodes where node.isDirectory {
            expandedDirectories.insert(node.fullPath)
            expandAllDirectories(in: node.children)
        }
    }

    // MARK: - Live Streaming Terminal Output (`GetJobLog` + `job:<id>` + Takeover Transcript)

    /// Live combined build log text from `JobStore` (`GetJobLog` prefix + `job:<id>` stream chunks)
    /// plus any interactive takeover command transcript executed under the active branch lock.
    public var terminalOutputText: String {
        var chunks: [String] = []
        if let jobID = selectedJob?.id, !jobID.isEmpty {
            let jobLog = appStore.jobStore.combinedLogText(for: jobID)
            if !jobLog.isEmpty {
                chunks.append(jobLog)
            }
        }
        if !activeThreadID.isEmpty, chunks.isEmpty {
            let toolStreams = appStore.threadStore.state(for: activeThreadID).tools.compactMap { tool -> String? in
                guard !tool.terminalOutputBase64.isEmpty,
                      let data = Data(base64Encoded: tool.terminalOutputBase64)
                else {
                    return nil
                }
                let decoded = String(decoding: data, as: UTF8.self)
                return decoded.isEmpty ? nil : decoded
            }
            if !toolStreams.isEmpty {
                chunks.append(toolStreams.joined(separator: "\n"))
            }
        }
        if !takeoverTranscript.isEmpty {
            chunks.append(takeoverTranscript)
        }
        return chunks.joined(separator: chunks.count > 1 ? "\n" : "")
    }

    public var canLoadEarlierLog: Bool {
        guard let jobID = selectedJob?.id, !jobID.isEmpty else { return false }
        return appStore.jobStore.earliestLoadedOffset(for: jobID) > 0
    }

    // MARK: - Live Queue Panel Projection (Subscribes to BuildQueueStore + HubStatusStore)

    /// Dynamic V6 exclusive-window banner (rendered strictly from `{start}`, `{end}`, `{countdown}` — zero `01:00`/`05:00`).
    public func windowBanner(locale: GuildLocale, nowMs: Int64? = nil) -> HomeWindowBannerModel? {
        let now = nowMs ?? appStore.clock.nowMs()
        let window = appStore.hubStatusStore.hubState.status?.window
        guard let window, window.enabled else { return nil }

        let hasWaitingHeavyJob = appStore.buildQueueStore.state.jobs.contains {
            BuildJobPresentation.isActiveState($0.state) && BuildJobPresentation.isWindowWaiting($0)
        }
        guard window.active || window.manual || hasWaitingHeavyJob || appStore.hubStatusStore.shouldShowWindowBanner(nowMs: now) else {
            return nil
        }

        let start = BuildJobPresentation.resolvedWindowStart(window: window, locale: locale, timeZone: timeZone) ?? ""
        let end = BuildJobPresentation.resolvedWindowEnd(window: window, locale: locale, timeZone: timeZone) ?? ""
        let countdownSec = appStore.hubStatusStore.windowCountdownSeconds(nowMs: now) ?? 0
        let countdown = GuildL10n.formatCountdown(remainingSeconds: countdownSec, locale: locale)

        let manualAttr = BuildJobPresentation.manualWindowAttribution(
            jobManual: nil,
            queueManual: queueStatus?.manualWindow,
            window: window,
            locale: locale,
            timeZone: timeZone
        )

        let headline: String
        if window.active {
            headline = GuildL10n.shared.windowBannerDuring(end: end, locale: locale)
        } else {
            headline = GuildL10n.shared.windowBannerBefore(start: start, countdown: countdown, locale: locale)
        }

        let rangeText = (!start.isEmpty && !end.isEmpty)
            ? MacL10n.string("mac.home.window.scheduleRange", locale: locale, args: [start, end])
            : nil
        let countdownBadge = (appStore.hubStatusStore.windowCountdownSeconds(nowMs: now) != nil)
            ? MacL10n.string("mac.home.window.countdownBadge", locale: locale, args: [countdown])
            : nil

        return HomeWindowBannerModel(
            isActive: window.active,
            isManual: window.manual || queueStatus?.manualWindow != nil,
            startTime: start,
            endTime: end,
            countdownText: countdown,
            headlineText: headline,
            scheduleRangeText: rangeText,
            countdownBadgeText: countdownBadge,
            startedByAttribution: manualAttr,
            tone: window.active ? .ai : .warning
        )
    }

    /// Returns every active (running, preparing, queued, held) job in canonical server order:
    /// running/preparing jobs first, followed by queued/held jobs ordered strictly by `job.position` (`#1..#30+`).
    public func liveQueueRows(locale: GuildLocale, nowMs: Int64? = nil) -> [BuildQueuePanelRowModel] {
        let now = nowMs ?? appStore.clock.nowMs()
        let activeJobs = appStore.buildQueueStore.state.jobs.filter { BuildJobPresentation.isActiveState($0.state) }

        let sorted = activeJobs.sorted { lhs, rhs in
            let lhsRunning = isRunningOrPreparing(lhs.state)
            let rhsRunning = isRunningOrPreparing(rhs.state)
            if lhsRunning != rhsRunning {
                return lhsRunning
            }
            if !lhsRunning {
                let lp = lhs.position > 0 ? Int(lhs.position) : Int.max
                let rp = rhs.position > 0 ? Int(rhs.position) : Int.max
                if lp != rp { return lp < rp }
                let lPrio = BuildSigningPresentation.priorityRank(lhs.priority)
                let rPrio = BuildSigningPresentation.priorityRank(rhs.priority)
                if lPrio != rPrio { return lPrio < rPrio }
            }
            if lhs.enqueuedAt != rhs.enqueuedAt {
                return lhs.enqueuedAt < rhs.enqueuedAt
            }
            return lhs.id < rhs.id
        }

        return sorted.map { makeQueueRow(job: $0, locale: locale, nowMs: now) }
    }

    /// Finished/recent jobs from the live `buildq` stream (newest ended first).
    public func recentFinishedRows(locale: GuildLocale, nowMs: Int64? = nil) -> [BuildQueuePanelRowModel] {
        let now = nowMs ?? appStore.clock.nowMs()
        let finished = appStore.buildQueueStore.state.jobs
            .filter { !BuildJobPresentation.isActiveState($0.state) }
            .sorted { ($0.endedAt ?? $0.enqueuedAt) > ($1.endedAt ?? $1.enqueuedAt) }
        return finished.map { makeQueueRow(job: $0, locale: locale, nowMs: now) }
    }

    private func makeQueueRow(job: BuildJobRecord, locale: GuildLocale, nowMs: Int64) -> BuildQueuePanelRowModel {
        let window = appStore.hubStatusStore.hubState.status?.window
        let st = BuildJobPresentation.stateMetadata(for: job.state, locale: locale)
        let route = BuildSigningPresentation.queueRouteDisplay(for: job, window: window, locale: locale, timeZone: timeZone)
        let projName = projectName(for: job.projectID)
        let threadLabel = threadDisplayLabel(for: job.threadID, locale: locale)
        let kind = BuildJobPresentation.kindLabel(for: job.kind)
        let displayTitle = !job.title.isEmpty ? job.title : "\(kind.capitalized) · \(projName)"
        let isRunning = isRunningOrPreparing(job.state)
        let isQueuedOrHeld = BuildJobPresentation.isQueuedOrHeldState(job.state)
        let pos: Int32? = (isQueuedOrHeld && job.position > 0) ? job.position : nil
        let posBadge = pos.map { MacL10n.string("mac.home.myJobs.positionBadge", locale: locale, args: [String($0)]) }
        let eta = BuildJobPresentation.etaDisplayText(for: job, locale: locale, nowMs: nowMs, timeZone: timeZone)
        let manualAttr = (BuildJobPresentation.isHeavyJob(job) || job.manualWindow != nil || (window?.manual ?? false))
            ? BuildJobPresentation.manualWindowAttribution(
                jobManual: job.manualWindow,
                queueManual: queueStatus?.manualWindow,
                window: window,
                locale: locale,
                timeZone: timeZone
            )
            : nil

        let currentMemberID = appStore.currentMember?.id ?? ""
        let isActive = BuildJobPresentation.isActiveState(job.state)
        let canCancel = isActive && (roleSet.isLeadOrHigher || (!currentMemberID.isEmpty && job.initiatorID == currentMemberID))
        let canRetry = !isActive && job.state != Guildhall_V1_JobState.replaced.protoEnumName

        return BuildQueuePanelRowModel(
            id: job.id,
            job: job,
            title: displayTitle,
            projectName: projName,
            threadDisplayLabel: threadLabel,
            initiatorLabel: job.initiatorID.isEmpty ? "—" : job.initiatorID,
            kindLabel: kind,
            priorityLabel: BuildSigningPresentation.priorityLabel(job.priority, locale: locale),
            stateLabel: st.label,
            stateTone: st.tone,
            stateIcon: st.icon,
            isRunning: isRunning,
            position: pos,
            positionBadge: posBadge,
            etaText: eta,
            routeLabel: route.label,
            routeIcon: route.icon,
            routeTone: route.tone,
            windowWaitText: route.windowWaitText,
            manualWindowAttribution: manualAttr,
            needsSigning: job.needsSigning,
            progressPercent: job.progressPercent,
            canCancel: canCancel,
            canRetry: canRetry,
            canAdjustPriority: canAdjustPriority && isQueuedOrHeld
        )
    }

    // MARK: - Lifecycle, Loading & Live Job Subscription

    public func loadWorkspace() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }

        // Hydrate queue if BuildQueueStore doesn't have a live snapshot yet.
        if !appStore.buildQueueStore.state.base.hasSnapshot {
            if let q = try? await service.listQueue(projectID: "", includeRecent: true, mineOnly: false) {
                var state = appStore.buildQueueStore.state
                state.jobs = q.jobs
                state.status = q.status
                appStore.buildQueueStore.apply(state)
                localQueueStatusOverride = q.status
            }
        }

        if selectedJobID == nil {
            selectedJobID = appStore.buildQueueStore.state.jobs.first(where: {
                $0.state == Guildhall_V1_JobState.running.protoEnumName
            })?.id ?? appStore.buildQueueStore.state.jobs.first?.id
        }

        if let jobID = selectedJobID {
            await selectJob(jobID)
        } else {
            await refreshWorkspaceFilesAndLocks()
        }
    }

    public func selectJob(_ jobID: String) async {
        selectedJobID = jobID
        appStore.jobStore.select(jobID: jobID)

        let nextTopic = StreamTopic.job(jobID)
        if retainedJobTopic != nextTopic {
            if let prev = retainedJobTopic {
                await appStore.unsubscribeRetained(topic: prev)
            }
            retainedJobTopic = nextTopic
            await appStore.subscribeRetained(topic: nextTopic, fromSeq: 0)
        }

        if !appStore.buildQueueStore.state.jobs.contains(where: { $0.id == jobID }),
           let fetched = try? await service.getJob(jobID: jobID)
        {
            loadedSelectedJob = fetched
        }

        await loadInitialLog(for: jobID)
        await refreshWorkspaceFilesAndLocks()
    }

    public func detachSubscriptions() async {
        heartbeatTask?.cancel()
        heartbeatTask = nil
        if let prev = retainedJobTopic {
            await appStore.unsubscribeRetained(topic: prev)
            retainedJobTopic = nil
        }
    }

    public func loadInitialLog(for jobID: String) async {
        isLoadingLog = true
        defer { isLoadingLog = false }
        if let chunk = try? await service.getJobLog(jobID: jobID, offset: 0, length: 131_072), !chunk.data.isEmpty {
            appStore.jobStore.mergeHistoricalLog(jobID: jobID, offset: chunk.offset, data: chunk.data)
        }
    }

    public func loadEarlierLog() async {
        guard let jobID = selectedJob?.id else { return }
        let earliest = appStore.jobStore.earliestLoadedOffset(for: jobID)
        guard earliest > 0 else { return }
        let fetchLen: Int64 = min(earliest, 65_536)
        let fetchOffset = max(0, earliest - fetchLen)
        isLoadingLog = true
        defer { isLoadingLog = false }
        if let chunk = try? await service.getJobLog(jobID: jobID, offset: fetchOffset, length: fetchLen), !chunk.data.isEmpty {
            appStore.jobStore.mergeHistoricalLog(jobID: jobID, offset: chunk.offset, data: chunk.data)
        }
    }

    public func refreshWorkspaceFilesAndLocks() async {
        if let diff = try? await service.loadWorkspaceDiff(
            projectID: activeProjectID,
            threadID: activeThreadID,
            jobID: selectedJobID
        ) {
            self.workspaceSnapshot = diff
            expandAllDirectories(in: WorkspaceFileTreeNode.buildTree(from: diff.files))
            if selectedFilePath == nil || !diff.files.contains(where: { $0.path == selectedFilePath }) {
                selectedFilePath = diff.files.first?.path
            }
        }
        if let locks = try? await service.listLocks() {
            self.branchLocks = locks
        }
        self.takeoverAuditEntries = await service.listTakeoverAuditEntries(resource: lockResource)
    }

    // MARK: - Terminal Takeover Under Branch Lock (Dev Plan §7.4, §0.2 item 11, WP-143)

    /// Initiates terminal takeover by acquiring/verifying the branch lock under the developer's member identity.
    /// Refuses cleanly when the caller lacks Developer role or when another turn holds the branch lock.
    @discardableResult
    public func requestTakeover(locale: GuildLocale = .en) async -> Bool {
        takeoverErrorMessage = nil
        guard canInitiateTakeover else {
            takeoverErrorMessage = MacL10n.string("mac.builds.workspace.takeover.requiresDeveloper", locale: locale)
            return false
        }
        let devID = appStore.currentMember?.id ?? ""
        let devName = appStore.currentMember?.name ?? (devID.isEmpty ? "Developer" : devID)
        guard !devID.isEmpty else {
            takeoverErrorMessage = MacL10n.string("mac.builds.workspace.takeover.requiresDeveloper", locale: locale)
            return false
        }

        let resource = lockResource
        isExecutingTakeover = true
        defer { isExecutingTakeover = false }

        do {
            let lease = try await service.acquireTerminalTakeover(
                resource: resource,
                threadID: activeThreadID,
                developerID: devID,
                developerName: devName
            )
            self.activeTakeoverLease = lease
            self.branchLocks = (try? await service.listLocks()) ?? self.branchLocks
            self.takeoverAuditEntries = await service.listTakeoverAuditEntries(resource: resource)
            appendTranscriptLine("# [takeover acquired on \(resource) · fence #\(lease.fencingToken) · actor \(devName) (\(devID))]")
            startHeartbeatLoop(lease: lease)
            return true
        } catch let err as GuildError where err.reason == .lockHeld {
            self.activeTakeoverLease = nil
            self.branchLocks = (try? await service.listLocks()) ?? self.branchLocks
            let holder = currentResourceLock.map { lock in
                !lock.holderTurnID.isEmpty ? lock.holderTurnID : (!lock.holderMemberName.isEmpty ? lock.holderMemberName : lock.holderMemberID)
            } ?? err.message
            takeoverErrorMessage = MacL10n.string(
                "mac.builds.workspace.takeover.lockHeldError",
                locale: locale,
                args: [resource, holder]
            )
            return false
        } catch {
            self.activeTakeoverLease = nil
            takeoverErrorMessage = error.localizedDescription
            return false
        }
    }

    /// Executes a command strictly under the held takeover branch lock and records an audit entry attributed to the developer.
    @discardableResult
    public func sendTakeoverCommand(
        _ explicitCommand: String? = nil,
        locale: GuildLocale = .en
    ) async -> TakeoverCommandResult? {
        takeoverErrorMessage = nil
        let raw = explicitCommand ?? takeoverCommandInput
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return nil }

        guard let lease = activeTakeoverLease else {
            takeoverErrorMessage = MacL10n.string("mac.builds.workspace.takeover.noActiveLockError", locale: locale)
            return nil
        }

        isExecutingTakeover = true
        defer { isExecutingTakeover = false }

        do {
            let result = try await service.executeTakeoverCommand(
                lease: lease,
                command: trimmed,
                projectID: activeProjectID,
                threadID: activeThreadID,
                cwdRel: selectedJob?.cwdRel ?? ""
            )
            if explicitCommand == nil {
                takeoverCommandInput = ""
            }
            appendTranscriptLine("$ \(result.command)")
            let cleanOut = result.output.trimmingCharacters(in: .newlines)
            if !cleanOut.isEmpty {
                appendTranscriptLine(cleanOut)
            }
            if result.exitCode != 0 {
                appendTranscriptLine("[exit \(result.exitCode)]")
            }
            self.takeoverAuditEntries = await service.listTakeoverAuditEntries(resource: lease.resource)
            return result
        } catch let err as GuildError where err.reason == .lockHeld {
            // Lock lost or held by another turn — immediately drop active takeover lease and refuse execution.
            heartbeatTask?.cancel()
            heartbeatTask = nil
            self.activeTakeoverLease = nil
            self.branchLocks = (try? await service.listLocks()) ?? self.branchLocks
            takeoverErrorMessage = MacL10n.string(
                "mac.builds.workspace.takeover.lockHeldError",
                locale: locale,
                args: [lease.resource, err.message]
            )
            return nil
        } catch {
            takeoverErrorMessage = error.localizedDescription
            return nil
        }
    }

    /// Releases the active terminal takeover branch lock cleanly.
    public func releaseTakeover() async {
        heartbeatTask?.cancel()
        heartbeatTask = nil
        guard let lease = activeTakeoverLease else { return }
        self.activeTakeoverLease = nil
        try? await service.releaseTerminalTakeover(lease: lease)
        self.branchLocks = (try? await service.listLocks()) ?? self.branchLocks
        self.takeoverAuditEntries = await service.listTakeoverAuditEntries(resource: lease.resource)
        appendTranscriptLine("# [takeover released on \(lease.resource) · fence #\(lease.fencingToken)]")
    }

    private func startHeartbeatLoop(lease: TakeoverLease) {
        heartbeatTask?.cancel()
        let intervalNs = UInt64(max(1, lease.heartbeatSeconds)) * 1_000_000_000
        heartbeatTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: intervalNs)
                guard !Task.isCancelled, let self, let current = self.activeTakeoverLease else { break }
                do {
                    let renewed = try await self.service.heartbeatTerminalTakeover(lease: current)
                    self.activeTakeoverLease = renewed
                } catch {
                    self.activeTakeoverLease = nil
                    break
                }
            }
        }
    }

    private func appendTranscriptLine(_ line: String) {
        if takeoverTranscript.isEmpty {
            takeoverTranscript = line
        } else {
            takeoverTranscript += "\n" + line
        }
    }

    // MARK: - Queue Controls (Priority, Pause/Resume, Cancel, Retry)

    @discardableResult
    public func setPriority(jobID: String, priority: Guildhall_V1_JobPriority) async -> BuildJobRecord? {
        guard canAdjustPriority else { return nil }
        errorMessage = nil
        do {
            let updated = try await service.setJobPriority(jobID: jobID, priority: priority)
            applyLocalJobMutation(updated)
            return updated
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func pauseQueue(reason: String = "") async -> QueueStatusState? {
        guard canPauseResumeQueue else { return nil }
        errorMessage = nil
        do {
            let status = try await service.pauseQueue(reason: reason)
            applyLocalQueueStatus(status)
            return status
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func resumeQueue() async -> QueueStatusState? {
        guard canPauseResumeQueue else { return nil }
        errorMessage = nil
        do {
            let status = try await service.resumeQueue()
            applyLocalQueueStatus(status)
            return status
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func cancelJob(_ jobID: String, reason: String = "") async -> BuildJobRecord? {
        errorMessage = nil
        do {
            let cancelled = try await service.cancelJob(jobID: jobID, reason: reason)
            applyLocalJobMutation(cancelled)
            return cancelled
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func retryJob(_ jobID: String) async -> BuildJobRecord? {
        errorMessage = nil
        do {
            let retried = try await service.retryJob(jobID: jobID)
            applyLocalJobMutation(retried)
            return retried
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    // MARK: - Internal Helpers

    private func applyLocalJobMutation(_ job: BuildJobRecord) {
        var next = appStore.buildQueueStore.state
        if let idx = next.jobs.firstIndex(where: { $0.id == job.id }) {
            next.jobs[idx] = job
        } else {
            next.jobs.append(job)
        }
        appStore.buildQueueStore.apply(next)
    }

    private func applyLocalQueueStatus(_ status: QueueStatusState) {
        localQueueStatusOverride = status
        var next = appStore.buildQueueStore.state
        next.status = status
        appStore.buildQueueStore.apply(next)
    }

    private func isRunningOrPreparing(_ state: String) -> Bool {
        state == Guildhall_V1_JobState.running.protoEnumName
            || state == Guildhall_V1_JobState.preparing.protoEnumName
    }

    private func projectName(for projectID: String) -> String {
        guard !projectID.isEmpty else { return "—" }
        if let proj = appStore.projectStore.projects.first(where: { $0.id == projectID }), !proj.name.isEmpty {
            return proj.name
        }
        return projectID
    }

    private func findThread(_ threadID: String) -> ThreadRecord? {
        guard !threadID.isEmpty else { return nil }
        if let t = appStore.threadStore.state(for: threadID).thread {
            return t
        }
        for (_, list) in appStore.projectStore.threadsByProject {
            if let match = list.first(where: { $0.id == threadID }) { return match }
        }
        return appStore.inboxStore.state.myThreads.first(where: { $0.id == threadID })
    }

    private func threadDisplayLabel(for threadID: String, locale: GuildLocale) -> String {
        guard !threadID.isEmpty else { return "—" }
        let viewerID = appStore.currentMember?.id ?? ""
        if let thr = findThread(threadID) {
            if thr.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName && thr.creatorID != viewerID {
                return MacL10n.string("build.workspace.privateThread", locale: locale)
            }
            return thr.title.isEmpty ? thr.id : thr.title
        }
        return threadID
    }
}
