// GuildHallMacCore — P07 Run detail ViewModel: full run summary (status, initiator, backend/model,
// duration, cost/tokens, linked thread & PR, test summary pass/fail/skip), run steps, side effects,
// job history with ran_on, exit code, artifacts, "Signed with: <app> · <method> · devinfo <sha7>",
// V6 Windows provider labels (none/self_signed_test/local_pfx), Retry/Cancel/Download, and
// Feishu release approval status + "Open in Feishu" (zero Approve button, R6).
// Spec: Dev Plan §4.7, §7.4, §7.6, §14.1, §22 WP-143; Master Plan R6, R17, R22, R45, R48, Part 22.16.

import AppKit
import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import Observation

/// Resolved display row for one build artifact in P07 Run detail.
public struct BuildArtifactRowModel: Identifiable, Sendable, Equatable {
    public var id: String { "\(name)-\(artifact.sha256)" }
    public let artifact: ArtifactState
    public let name: String
    public let formattedSize: String
    public let retentionClass: String
    public let shortSHA: String
}

/// Resolved display row for one build job inside P07 Run detail's job history list.
public struct RunDetailJobRowModel: Identifiable, Sendable, Equatable {
    public let id: String
    public let job: BuildJobRecord
    public let title: String
    public let kindLabel: String
    public let stateLabel: String
    public let stateTone: GuildBadgeTone
    public let stateIcon: GuildIcon
    public let ranOnLabel: String
    public let ranOnIcon: GuildIcon
    public let ranOnTone: GuildBadgeTone
    public let exitCode: Int32?
    public let exitCodeLabel: String?
    public let exitCodeTone: GuildBadgeTone?
    public let durationText: String
    public let signing: BuildSigningDisplayModel
    public let artifacts: [BuildArtifactRowModel]
    public let canRetry: Bool
    public let canCancel: Bool
    public let isHeldRelease: Bool
    public let feishuApproval: FeishuReleaseApprovalInfo?
    public let feishuStatusText: String?
    public let feishuActionLabel: String?
}

/// Main-actor observable ViewModel for P07 Run detail.
@Observable
@MainActor
public final class RunDetailViewModel {
    public let runID: String
    public let appStore: AppStore
    public let timeZone: TimeZone
    private let service: any BuildWorkspaceServiceClient
    private let openExternalURL: (URL) -> Void

    public private(set) var run: RunRecord?
    public private(set) var steps: [RunStepRecord] = []
    public private(set) var sideEffects: [SideEffectRecord] = []
    public private(set) var loadedJobs: [BuildJobRecord] = []
    public private(set) var feishuApprovalsByJobID: [String: FeishuReleaseApprovalInfo] = [:]

    public private(set) var isLoading: Bool = false
    public private(set) var isPerformingAction: Bool = false
    public var errorMessage: String?
    public var statusFeedback: String?
    public private(set) var downloadedArtifactPaths: [String: URL] = [:]
    public private(set) var openedFeishuURLs: [URL] = []

    public init(
        runID: String,
        appStore: AppStore,
        service: (any BuildWorkspaceServiceClient)? = nil,
        timeZone: TimeZone = .current,
        openExternalURL: ((URL) -> Void)? = nil
    ) {
        self.runID = runID
        self.appStore = appStore
        self.timeZone = timeZone
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCBuildWorkspaceServiceClient(rpc: rpc)
        } else {
            self.service = FakeBuildWorkspaceServiceClient()
        }
        self.openExternalURL = openExternalURL ?? { url in
            NSWorkspace.shared.open(url)
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    public var projectName: String {
        guard let pid = run?.projectID, !pid.isEmpty else { return "—" }
        if let project = appStore.projectStore.projects.first(where: { $0.id == pid }), !project.name.isEmpty {
            return project.name
        }
        return pid
    }

    public var linkedThreadID: String? {
        guard let tid = run?.threadID, !tid.isEmpty else { return nil }
        return tid
    }

    public var linkedPR: SideEffectRecord? {
        sideEffects.first(where: {
            let k = $0.kind.lowercased()
            return k == "github.pr" || k == "git.pr" || k.contains("pull_request")
        })
    }

    public var backendAndModelText: String {
        guard let turn = run?.turn else { return "—" }
        let parts = [turn.backend, turn.model, turn.profile].filter { !$0.isEmpty }
        return parts.isEmpty ? "—" : parts.joined(separator: " · ")
    }

    public var costMicro: Int64 {
        if let run, run.costMicro > 0 { return run.costMicro }
        return run?.turn?.costMicro ?? 0
    }

    public var costText: String {
        BuildSigningPresentation.formatCostMicro(costMicro)
    }

    public func tokensText(locale: GuildLocale) -> String? {
        guard let turn = run?.turn, (turn.tokensIn > 0 || turn.tokensOut > 0) else { return nil }
        return MacL10n.string(
            "mac.builds.runDetail.tokensFormat",
            locale: locale,
            args: [formatCompactInt(turn.tokensIn), formatCompactInt(turn.tokensOut)]
        )
    }

    public func runKindLabel(locale: GuildLocale) -> String {
        switch run?.kind {
        case Guildhall_V1_RunKind.automation.protoEnumName:
            return MacL10n.string("mac.builds.runDetail.kind.automation", locale: locale)
        case Guildhall_V1_RunKind.report.protoEnumName:
            return MacL10n.string("mac.builds.runDetail.kind.report", locale: locale)
        default:
            return MacL10n.string("mac.builds.runDetail.kind.turn", locale: locale)
        }
    }

    public func runStateMetadata(locale: GuildLocale) -> (label: String, tone: GuildBadgeTone, icon: GuildIcon) {
        let raw = (run?.state ?? run?.turn?.state ?? "").lowercased()
            .replacingOccurrences(of: "turn_state_", with: "")
        switch raw {
        case "completed", "succeeded":
            return (MacL10n.string("mac.home.myJobs.state.succeeded", locale: locale), .success, .checkCircle)
        case "failed":
            return (MacL10n.string("mac.home.myJobs.state.failed", locale: locale), .critical, .alertCritical)
        case "running", "starting", "steering":
            return (MacL10n.string("mac.home.myJobs.state.running", locale: locale), .ai, .runs)
        case "waiting", "pending":
            return (MacL10n.string("mac.home.myJobs.state.queued", locale: locale), .info, .clockEta)
        case "interrupted":
            return (MacL10n.string("mac.home.myJobs.state.interrupted", locale: locale), .warning, .alertWarning)
        case "stopped", "cancelled":
            return (MacL10n.string("mac.home.myJobs.state.cancelled", locale: locale), .neutral, .killSwitch)
        default:
            return (raw.isEmpty ? "—" : raw, .neutral, .runs)
        }
    }

    public func durationText(locale: GuildLocale, nowMs: Int64? = nil) -> String {
        let now = nowMs ?? appStore.clock.nowMs()
        let start = run?.startedAt ?? run?.turn?.startedAt
        let end = run?.endedAt ?? run?.turn?.endedAt
        return BuildSigningPresentation.formatDuration(startedAt: start, endedAt: end, nowMs: now, locale: locale)
    }

    public var associatedJobs: [BuildJobRecord] {
        var byID: [String: BuildJobRecord] = [:]
        var order: [String] = []

        func upsert(_ job: BuildJobRecord) {
            if byID[job.id] == nil {
                order.append(job.id)
            }
            byID[job.id] = job
        }

        let stepJobIDs = Set(steps.filter { $0.kind == "build_job" && !$0.refID.isEmpty }.map(\.refID))
        let turnID = run?.turn?.id ?? (run?.kind == Guildhall_V1_RunKind.turn.protoEnumName ? run?.refID : nil) ?? ""
        let threadID = run?.threadID ?? ""

        for job in loadedJobs {
            upsert(job)
        }

        // Overlay live updates from BuildQueueStore & ThreadStore for jobs belonging to this run.
        let liveCandidates: [BuildJobRecord] = appStore.buildQueueStore.state.jobs
            + (!threadID.isEmpty ? appStore.threadStore.state(for: threadID).jobs : [])
        for job in liveCandidates {
            let matchesRun = byID[job.id] != nil
                || stepJobIDs.contains(job.id)
                || (!turnID.isEmpty && job.turnID == turnID)
                || (!threadID.isEmpty && job.threadID == threadID && (turnID.isEmpty || job.turnID.isEmpty))
            if matchesRun {
                upsert(job)
            }
        }

        return order.compactMap { byID[$0] }.sorted { lhs, rhs in
            if lhs.enqueuedAt != rhs.enqueuedAt {
                return lhs.enqueuedAt < rhs.enqueuedAt
            }
            return lhs.id < rhs.id
        }
    }

    public var testSummary: RunTestSummary? {
        BuildSigningPresentation.parseTestSummary(
            summaryText: run?.summary ?? "",
            stepDetails: steps.map { "\($0.title) \($0.detail)" },
            jobSummaries: associatedJobs.map(\.summary)
        )
    }

    public func jobRows(locale: GuildLocale, nowMs: Int64? = nil) -> [RunDetailJobRowModel] {
        let now = nowMs ?? appStore.clock.nowMs()
        let window = appStore.hubStatusStore.hubState.status?.window
        let currentMemberID = appStore.currentMember?.id ?? ""

        return associatedJobs.map { job in
            let st = BuildJobPresentation.stateMetadata(for: job.state, locale: locale)
            let ranOn = BuildSigningPresentation.ranOnDisplay(for: job, window: window, locale: locale, timeZone: timeZone)
            let signing = BuildSigningPresentation.signingModel(for: job, locale: locale)
            let kind = BuildJobPresentation.kindLabel(for: job.kind)
            let displayTitle = !job.title.isEmpty ? job.title : "\(kind.capitalized) · \(job.id)"
            let duration = BuildSigningPresentation.formatDuration(startedAt: job.startedAt, endedAt: job.endedAt, nowMs: now, locale: locale)

            let exitLabel: String?
            let exitTone: GuildBadgeTone?
            if let code = job.exitCode {
                exitLabel = MacL10n.string("mac.builds.runDetail.exitCode", locale: locale, args: [String(code)])
                exitTone = (code == 0) ? .success : .critical
            } else {
                exitLabel = nil
                exitTone = nil
            }

            let artifactRows = job.artifacts.map { art in
                BuildArtifactRowModel(
                    artifact: art,
                    name: art.name,
                    formattedSize: BuildSigningPresentation.formatBinaryBytes(art.sizeBytes),
                    retentionClass: art.retentionClass,
                    shortSHA: String(art.sha256.prefix(12))
                )
            }

            let isActive = BuildJobPresentation.isActiveState(job.state)
            let isHeld = job.state == Guildhall_V1_JobState.held.protoEnumName
            let canCancel = isActive && (roleSet.isLeadOrHigher || (!currentMemberID.isEmpty && job.initiatorID == currentMemberID))
            let canRetry = !isActive && job.state != Guildhall_V1_JobState.replaced.protoEnumName

            // R6 invariant: Held release jobs show Feishu approval status + "Open in Feishu" ONLY (ZERO Approve button).
            let feishuApproval: FeishuReleaseApprovalInfo?
            let feishuStatusText: String?
            let feishuActionLabel: String?
            if isHeld {
                let info = feishuApprovalsByJobID[job.id] ?? FeishuReleaseApprovalInfo(
                    approvalID: "appr_\(job.id)",
                    jobID: job.id,
                    state: "pending",
                    summary: displayTitle,
                    feishuURL: URL(string: "https://applink.feishu.cn/client/approval/detail?job_id=\(job.id)")!
                )
                feishuApproval = info
                feishuStatusText = MacL10n.string("mac.builds.feishuSignoff.status", locale: locale, args: [info.state])
                feishuActionLabel = MacL10n.string("mac.builds.openInFeishu", locale: locale)
            } else {
                feishuApproval = nil
                feishuStatusText = nil
                feishuActionLabel = nil
            }

            return RunDetailJobRowModel(
                id: job.id,
                job: job,
                title: displayTitle,
                kindLabel: kind,
                stateLabel: st.label,
                stateTone: st.tone,
                stateIcon: st.icon,
                ranOnLabel: ranOn.label,
                ranOnIcon: ranOn.icon,
                ranOnTone: ranOn.tone,
                exitCode: job.exitCode,
                exitCodeLabel: exitLabel,
                exitCodeTone: exitTone,
                durationText: duration,
                signing: signing,
                artifacts: artifactRows,
                canRetry: canRetry,
                canCancel: canCancel,
                isHeldRelease: isHeld,
                feishuApproval: feishuApproval,
                feishuStatusText: feishuStatusText,
                feishuActionLabel: feishuActionLabel
            )
        }
    }

    /// Returns the exact list of user-visible action button titles rendered for a job row (enforces R6 zero-Approve invariant).
    public func actionButtonTitles(for row: RunDetailJobRowModel, locale: GuildLocale) -> [String] {
        var titles: [String] = []
        if let feishuLabel = row.feishuActionLabel {
            titles.append(feishuLabel)
        }
        if row.canRetry {
            titles.append(MacL10n.string("mac.builds.runDetail.retryJob", locale: locale))
        }
        if row.canCancel {
            titles.append(MacL10n.string("mac.builds.runDetail.cancelJob", locale: locale))
        }
        if !row.artifacts.isEmpty {
            titles.append(MacL10n.string("mac.builds.runDetail.downloadArtifact", locale: locale))
        }
        titles.append(MacL10n.string("mac.builds.runDetail.openWorkspace", locale: locale))
        return titles
    }

    // MARK: - Loading & Mutations

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }

        do {
            let fetchedRun = try await service.getRun(runID: runID)
            self.run = fetchedRun

            async let fetchedSteps = service.getRunSteps(runID: runID)
            async let fetchedSideEffects = service.listSideEffects(runID: runID, threadID: fetchedRun.threadID)
            async let fetchedQueue = service.listQueue(projectID: fetchedRun.projectID, includeRecent: true, mineOnly: false)

            let stepsList = (try? await fetchedSteps) ?? []
            let effectsList = (try? await fetchedSideEffects) ?? []
            let queueResult = try? await fetchedQueue

            self.steps = stepsList.sorted { $0.index < $1.index }
            self.sideEffects = effectsList

            let stepJobIDs = Set(stepsList.filter { $0.kind == "build_job" && !$0.refID.isEmpty }.map(\.refID))
            let turnID = fetchedRun.turn?.id ?? (fetchedRun.kind == Guildhall_V1_RunKind.turn.protoEnumName ? fetchedRun.refID : "")
            var jobsByID: [String: BuildJobRecord] = [:]

            if let queueJobs = queueResult?.jobs {
                for job in queueJobs {
                    let matches = stepJobIDs.contains(job.id)
                        || (!turnID.isEmpty && job.turnID == turnID)
                        || (!fetchedRun.threadID.isEmpty && job.threadID == fetchedRun.threadID && (turnID.isEmpty || job.turnID.isEmpty))
                    if matches {
                        jobsByID[job.id] = job
                    }
                }
            }

            // Explicitly load any build job named in RunSteps that wasn't in the recent queue window.
            for jobID in stepJobIDs where jobsByID[jobID] == nil {
                if let job = try? await service.getJob(jobID: jobID) {
                    jobsByID[job.id] = job
                }
            }

            let resolvedJobs = Array(jobsByID.values).sorted { $0.enqueuedAt < $1.enqueuedAt }
            self.loadedJobs = resolvedJobs

            // Load Feishu approval links for any Held jobs.
            var approvals: [String: FeishuReleaseApprovalInfo] = [:]
            for job in resolvedJobs where job.state == Guildhall_V1_JobState.held.protoEnumName {
                if let info = await service.feishuApprovalInfo(forJobID: job.id) {
                    approvals[job.id] = info
                }
            }
            self.feishuApprovalsByJobID = approvals
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    @discardableResult
    public func retryJob(_ jobID: String) async -> BuildJobRecord? {
        isPerformingAction = true
        errorMessage = nil
        defer { isPerformingAction = false }
        do {
            let retried = try await service.retryJob(jobID: jobID)
            loadedJobs.append(retried)
            statusFeedback = retried.id
            return retried
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func cancelJob(_ jobID: String, reason: String = "") async -> BuildJobRecord? {
        isPerformingAction = true
        errorMessage = nil
        defer { isPerformingAction = false }
        do {
            let cancelled = try await service.cancelJob(jobID: jobID, reason: reason)
            if let idx = loadedJobs.firstIndex(where: { $0.id == cancelled.id }) {
                loadedJobs[idx] = cancelled
            }
            return cancelled
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    @discardableResult
    public func downloadArtifact(_ artifact: ArtifactState, jobID: String, locale: GuildLocale = .en) async -> URL? {
        isPerformingAction = true
        errorMessage = nil
        defer { isPerformingAction = false }
        do {
            let bytes = try await service.downloadArtifact(sha256: artifact.sha256, name: artifact.name)
            // Cache under ~/Library/Caches/GuildHall/artifacts/<jobID>/<name> per Dev Plan §7.6.
            let cacheRoot = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask).first
                ?? URL(fileURLWithPath: NSTemporaryDirectory(), isDirectory: true)
            let dir = cacheRoot
                .appendingPathComponent("GuildHall", isDirectory: true)
                .appendingPathComponent("artifacts", isDirectory: true)
                .appendingPathComponent(jobID, isDirectory: true)
            try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
            let safeName = artifact.name.replacingOccurrences(of: "/", with: "_")
            let destination = dir.appendingPathComponent(safeName.isEmpty ? artifact.sha256 : safeName)
            try bytes.write(to: destination, options: .atomic)
            downloadedArtifactPaths[artifact.sha256] = destination
            statusFeedback = MacL10n.string("mac.builds.runDetail.downloaded", locale: locale, args: [artifact.name])
            return destination
        } catch {
            errorMessage = error.localizedDescription
            return nil
        }
    }

    public func openInFeishu(_ approval: FeishuReleaseApprovalInfo) {
        openedFeishuURLs.append(approval.feishuURL)
        openExternalURL(approval.feishuURL)
    }

    private func formatCompactInt(_ value: Int64) -> String {
        let fmt = NumberFormatter()
        fmt.numberStyle = .decimal
        return fmt.string(from: NSNumber(value: value)) ?? String(value)
    }
}
