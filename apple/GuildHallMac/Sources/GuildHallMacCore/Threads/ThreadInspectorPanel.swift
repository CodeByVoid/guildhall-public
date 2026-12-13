// GuildHallMacCore — P05 Right Inspector Panel with all 6 required tabs:
// 1. Live run, 2. Branch & lock, 3. Files, 4. Tests & build queue (dynamic {start}/{end}/{countdown},
//    queue position, eta_at — ZERO hardcoded 01:00/05:00), 5. Work Order, 6. Feishu sync.
// Spec: Dev Plan §7.4, §14.1, §22 WP-142; Master Plan 7.1, 7.5, R13, R37, R48, R50, R56.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct ThreadInspectorPanel: View {
    @Bindable public var viewModel: ThreadViewModel
    public let locale: GuildLocale
    public let onNavigate: ((MacRoute) -> Void)?

    public init(
        viewModel: ThreadViewModel,
        locale: GuildLocale,
        onNavigate: ((MacRoute) -> Void)? = nil
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
            tabBar
            Divider()
            // Refresh countdowns once a minute (R56) while reacting instantaneously to store changes.
            TimelineView(.periodic(from: .now, by: 60)) { context in
                let tickMs = Int64(context.date.timeIntervalSince1970 * 1000)
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                        switch viewModel.selectedInspectorTab {
                        case .liveRun:
                            liveRunTab(nowMs: tickMs)
                        case .branchLock:
                            branchAndLockTab
                        case .files:
                            filesTab
                        case .testsQueue:
                            testsAndBuildQueueTab(nowMs: tickMs)
                        case .workOrder:
                            workOrderTab
                        case .feishuSync:
                            feishuSyncTab
                        }
                    }
                    .padding(GuildTokens.Spacing.s4)
                }
            }
        }
        .background(Color.ghSurfacePrimary)
    }

    // MARK: - 6-Tab Selector

    private var tabBar: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: GuildTokens.Spacing.s1) {
                ForEach(ThreadInspectorTab.allCases) { tab in
                    let isSelected = (viewModel.selectedInspectorTab == tab)
                    Button {
                        viewModel.selectedInspectorTab = tab
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            tab.icon.swiftUIImage
                                .font(.ghMicro)
                            Text(MacL10n.string(tab.titleKey, locale: locale))
                                .font(.ghMicro)
                                .lineLimit(1)
                        }
                        .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s2)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(isSelected ? Color.ghBrandPrimaryTint : Color.clear)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.clear, lineWidth: 1)
                        )
                    }
                    .buttonStyle(.plain)
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s3)
            .padding(.vertical, GuildTokens.Spacing.s2)
        }
    }

    // MARK: - Tab 1: Live Run

    private func liveRunTab(nowMs: Int64) -> some View {
        let activeTurn = viewModel.threadState.runningTurn ?? viewModel.threadState.lastTurn
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if let wait = viewModel.liveRunWaitSummary(locale: locale, nowMs: nowMs) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        wait.icon.swiftUIImage
                            .foregroundStyle(wait.tone.foreground)
                        Text(MacL10n.string("mac.thread.inspector.liveRun.waitTitle", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(wait.tone.foreground)
                    }
                    Text(wait.title)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                    if !wait.detail.isEmpty {
                        Text(wait.detail)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }
                .padding(GuildTokens.Spacing.s3)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(wait.tone.background)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                        .strokeBorder(wait.tone.border, lineWidth: 1)
                )
            }

            if let turn = activeTurn {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        GuildStatusBadge(
                            turn.state.replacingOccurrences(of: "TURN_STATE_", with: "").lowercased(),
                            tone: viewModel.threadState.runningTurn != nil ? .ai : .neutral,
                            icon: .runs
                        )
                        if ThreadPresentation.isCoderDispatch(backend: turn.backend, profile: turn.profile) {
                            GuildStatusBadge(MacL10n.string("mac.thread.coderChip", locale: locale), tone: .ai)
                        }
                        Spacer()
                    }
                    infoRow("mac.thread.inspector.liveRun.backend", value: ThreadPresentation.backendDisplayName(turn.backend, locale: locale))
                    infoRow("mac.thread.inspector.liveRun.model", value: turn.model.isEmpty ? "—" : turn.model)
                    if !turn.profile.isEmpty {
                        infoRow("mac.thread.inspector.liveRun.profile", value: turn.profile)
                    }
                    if !turn.effort.isEmpty {
                        infoRow("mac.thread.inspector.liveRun.effort", value: turn.effort)
                    }
                    infoRow("mac.thread.inspector.liveRun.initiator", value: turn.initiatorID.isEmpty ? "—" : turn.initiatorID)
                    if !turn.cosenderIDs.isEmpty {
                        infoRow("mac.thread.inspector.liveRun.cosenders", value: turn.cosenderIDs.joined(separator: ", "))
                    }
                    if let elapsed = viewModel.liveRunElapsedText(nowMs: nowMs) {
                        infoRow("mac.thread.inspector.liveRun.elapsed", value: elapsed)
                    }
                    infoRow("mac.thread.inspector.liveRun.tokens", value: "\(turn.tokensIn) / \(turn.tokensOut)")

                    // Nullable budget indicator (R50: null = Unlimited).
                    HStack {
                        Text(MacL10n.string("budget.scope.thread", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        Spacer()
                        UnlimitedValueView(microAmount: viewModel.threadState.thread?.budgetCapMicro, locale: locale)
                    }
                }
                .guildCardStyle()
            } else {
                GuildEmptyStateView(
                    icon: .runs,
                    title: MacL10n.string("mac.thread.inspector.liveRun.idle", locale: locale)
                )
            }
        }
    }

    // MARK: - Tab 2: Branch & Lock

    private var branchAndLockTab: some View {
        let thread = viewModel.threadState.thread
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                infoRow("mac.thread.inspector.branch.repo", value: (thread?.repositoryID.isEmpty == false) ? thread!.repositoryID : "—")
                infoRow("mac.thread.inspector.branch.branchName", value: (thread?.branch.isEmpty == false) ? thread!.branch : "—")
            }
            .guildCardStyle()

            // PR & non-author review checks.
            if !viewModel.prCommitCards.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("mac.thread.inspector.branch.prStatus", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    ForEach(viewModel.prCommitCards, id: \.id) { pr in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(pr.title)
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextPrimary)
                            GuildStatusBadge(
                                MacL10n.string("mac.thread.prCard.nonAuthorCheck", locale: locale, args: [pr.reviewCheckStatus]),
                                tone: pr.reviewCheckStatus == "passed" ? .success : .info,
                                icon: .checkCircle
                            )
                        }
                    }
                }
                .guildCardStyle()
            }

            // Branch lock status (holder, fencing token, lease).
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    GuildIcon.lock.swiftUIImage
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Text(MacL10n.string("mac.thread.inspector.branch.lockTitle", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                }

                if viewModel.effectiveLocks.isEmpty {
                    Text(MacL10n.string("mac.thread.inspector.branch.lockFree", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    ForEach(viewModel.effectiveLocks, id: \.resource) { lock in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            HStack {
                                Text(lock.resource)
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .lineLimit(1)
                                Spacer()
                                GuildStatusBadge(
                                    lock.state,
                                    tone: lock.state == "held" ? .warning : .info,
                                    icon: .lock
                                )
                            }
                            Text(MacL10n.string("mac.thread.inspector.branch.lockHolder", locale: locale, args: [lock.holderTurnID]))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            if lock.fencingToken > 0 {
                                Text(MacL10n.string("mac.project.locks.fencing", locale: locale, args: [String(lock.fencingToken)]))
                                    .font(.ghMicro)
                                    .foregroundStyle(Color.ghTextMuted)
                            }
                            if !lock.waitingTurnID.isEmpty {
                                Text(MacL10n.string("mac.thread.inspector.branch.lockWaiting", locale: locale, args: [lock.waitingTurnID]))
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghStatusWarning)
                            }
                        }
                        .padding(GuildTokens.Spacing.s2)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                    }
                }
            }
            .guildCardStyle()
        }
    }

    // MARK: - Tab 3: Files

    private var filesTab: some View {
        let counts = viewModel.filesSummaryCounts
        let activeJobID = viewModel.threadBuildJobs.first?.id
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if viewModel.threadState.filesChanged.isEmpty {
                GuildEmptyStateView(
                    icon: .library,
                    title: MacL10n.string("mac.thread.inspector.files.empty", locale: locale)
                )
            } else {
                HStack {
                    Text(MacL10n.string(
                        "mac.thread.inspector.files.summary",
                        locale: locale,
                        args: [String(counts.files), String(counts.additions), String(counts.deletions)]
                    ))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    ForEach(viewModel.threadState.filesChanged, id: \.path) { fc in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildStatusBadge(fc.change, tone: toneForFileChange(fc.change))
                            Text(fc.path)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextPrimary)
                                .lineLimit(1)
                                .truncationMode(.middle)
                            Spacer()
                            Text("+\(fc.additions) -\(fc.deletions)")
                                .font(.ghMicro)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }
                }
                .guildCardStyle()
            }

            if let onNavigate {
                Button {
                    onNavigate(.buildWorkspace(jobID: activeJobID))
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.buildQueue.swiftUIImage
                            .font(.ghCaption)
                        Text(MacL10n.string("mac.thread.action.openBuildWorkspace", locale: locale))
                            .font(.ghLabel)
                    }
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .foregroundStyle(Color.ghBrandPrimary)
                    .background(Color.ghBrandPrimaryTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
            }
        }
    }

    // MARK: - Tab 4: Tests & Build Queue (Dynamic {start}/{end}/{countdown}, Route, Position & ETA)

    private func testsAndBuildQueueTab(nowMs: Int64) -> some View {
        let rows = viewModel.buildJobRows(locale: locale, nowMs: nowMs)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if let banner = viewModel.windowBanner(locale: locale, nowMs: nowMs) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.exclusiveWindow.swiftUIImage
                            .font(.ghCaption)
                            .foregroundStyle(banner.tone.foreground)
                        Text(MacL10n.string("mac.thread.inspector.builds.windowBannerTitle", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(banner.tone.foreground)
                        Spacer()
                        if let cd = banner.countdownBadgeText {
                            GuildStatusBadge(cd, tone: banner.tone, icon: .clockEta)
                        }
                    }
                    Text(banner.headlineText)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                    if let attr = banner.startedByAttribution {
                        Text(attr)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }
                .padding(GuildTokens.Spacing.s3)
                .background(banner.tone.background)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                        .strokeBorder(banner.tone.border, lineWidth: 1)
                )
            }

            if rows.isEmpty {
                GuildEmptyStateView(
                    icon: .buildQueue,
                    title: MacL10n.string("mac.thread.inspector.builds.empty", locale: locale)
                )
            } else {
                ForEach(rows) { row in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Text(row.title)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                                .lineLimit(1)
                            Spacer()
                            GuildStatusBadge(row.stateLabel, tone: row.stateTone, icon: row.stateIcon)
                        }

                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildStatusBadge(row.routeLabel, tone: row.routeTone, icon: row.routeIcon)
                            if let posBadge = row.positionBadge {
                                GuildStatusBadge(posBadge, tone: .info)
                            }
                        }

                        if let etaText = row.etaText {
                            Text(etaText)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        if let waitText = row.windowWaitText {
                            Text(waitText)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                        }
                        if let manualAttr = row.manualWindowAttribution {
                            Text(manualAttr)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }
                    .guildCardStyle()
                    .onTapGesture {
                        onNavigate?(.buildWorkspace(jobID: row.id))
                    }
                }
            }
        }
    }

    // MARK: - Tab 5: Work Order (Hermes Kanban)

    private var workOrderTab: some View {
        let orders = viewModel.effectiveWorkOrders
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if orders.isEmpty {
                GuildEmptyStateView(
                    icon: .board,
                    title: MacL10n.string("mac.thread.inspector.workOrder.empty", locale: locale)
                )
            } else {
                ForEach(orders) { order in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Text(order.key)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghBrandPrimary)
                            if order.isCoderDispatch {
                                GuildStatusBadge(MacL10n.string("mac.thread.coderChip", locale: locale), tone: .ai)
                            }
                            Spacer()
                            GuildStatusBadge(order.column, tone: .info)
                        }
                        Text(order.title)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    .guildCardStyle()
                    .onTapGesture {
                        onNavigate?(.backlogItem(itemID: order.id))
                    }
                }
            }

            if let projectID = viewModel.threadState.thread?.projectID, !projectID.isEmpty, let onNavigate {
                Button {
                    onNavigate(.projectBoard(projectID: projectID))
                } label: {
                    Text(MacL10n.string("mac.thread.inspector.workOrder.openBoard", locale: locale))
                        .font(.ghLabel)
                        .frame(maxWidth: .infinity)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .foregroundStyle(Color.ghBrandPrimary)
                        .background(Color.ghBrandPrimaryTint)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
            }
        }
    }

    // MARK: - Tab 6: Feishu Sync

    private var feishuSyncTab: some View {
        let sync = viewModel.feishuSyncStatus
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            switch sync.status {
            case .privateExcluded:
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.lock.swiftUIImage
                            .foregroundStyle(Color.ghTextSecondary)
                        Text(MacL10n.string("thread.visibility.private", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    Text(MacL10n.string("mac.thread.inspector.feishu.privateNote", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .guildCardStyle()

            case .unlinked:
                GuildEmptyStateView(
                    icon: .thread,
                    title: MacL10n.string("mac.thread.inspector.feishu.unlinked", locale: locale)
                )

            case .synced, .pending, .conflict, .error:
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack {
                        Text(MacL10n.string("mac.thread.inspector.feishu.linked", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge(feishuStatusLabel(sync.status), tone: feishuStatusTone(sync.status))
                    }
                    if !sync.feishuGroupID.isEmpty {
                        infoRow("mac.thread.inspector.feishu.groupID", value: sync.feishuGroupID)
                    }
                    if !sync.feishuTopicID.isEmpty {
                        infoRow("mac.thread.inspector.feishu.topicID", value: sync.feishuTopicID)
                    }
                    if let syncedAt = sync.lastSyncedAt, syncedAt > 0 {
                        infoRow("mac.thread.inspector.feishu.lastSynced", value: GuildL10n.formatClockTime(unixMs: syncedAt, locale: locale))
                    }
                    if !sync.errorDetail.isEmpty {
                        Text(sync.errorDetail)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghStatusCritical)
                    }
                }
                .guildCardStyle()
            }
        }
    }

    // MARK: - Helpers

    private func infoRow(_ labelKey: String, value: String) -> some View {
        HStack {
            Text(MacL10n.string(labelKey, locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
            Spacer()
            Text(value)
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextPrimary)
                .lineLimit(1)
        }
    }

    private func toneForFileChange(_ change: String) -> GuildBadgeTone {
        switch change.lowercased() {
        case "added": return .success
        case "deleted": return .critical
        case "modified": return .warning
        default: return .info
        }
    }

    private func feishuStatusLabel(_ status: ThreadFeishuSyncModel.Status) -> String {
        switch status {
        case .synced: return MacL10n.string("thread.sync.synced", locale: locale)
        case .pending: return MacL10n.string("thread.sync.pending", locale: locale)
        case .conflict: return MacL10n.string("thread.sync.conflict", locale: locale)
        case .error: return MacL10n.string("thread.status.failed", locale: locale)
        case .unlinked, .privateExcluded: return "—"
        }
    }

    private func feishuStatusTone(_ status: ThreadFeishuSyncModel.Status) -> GuildBadgeTone {
        switch status {
        case .synced: return .success
        case .pending: return .info
        case .conflict: return .warning
        case .error: return .critical
        case .unlinked, .privateExcluded: return .neutral
        }
    }
}
