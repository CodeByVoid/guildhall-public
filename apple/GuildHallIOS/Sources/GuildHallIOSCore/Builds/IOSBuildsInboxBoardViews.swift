// GuildHallIOSCore — WP-205 Views:
// P07 Run detail, P08 Build workspace (R), P09 Inbox, P12 Runs history,
// P16 Search, P22 Project board (kanban), P29 Backlog item, P30 Notifications.
// Spec: Dev Plan §4.7, §9.1, §9.4, §14.1, WP-205, WP-191, WP-193, WP-196; Master Plan R6, R42, R45, R48.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import SwiftUI

/// Shared "Continue on desktop" banner for mobile read-only screens (P08, P11, P18 non-emergency, P19, P20).
public struct IOSContinueOnDesktopBanner: View {
    public let detail: String
    public let locale: GuildLocale

    public init(detail: String = "", locale: GuildLocale) {
        self.detail = detail
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.admin.swiftUIImage
                    .foregroundStyle(Color.ghStatusInfo)
                Text(IOSL10n.string("ios.shell.continueOnDesktop", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(IOSL10n.string("ios.shell.readOnlyBadge", locale: locale), tone: .neutral)
            }
            if !detail.isEmpty {
                Text(detail)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }
}

// MARK: - P07 Run Detail (Windows Unsigned / Test-signed badges, cloud: <runner> route labels)

public struct IOSRunDetailView: View {
    public let runID: String
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(runID: String, coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.runID = runID
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }
    private var run: IOSRunDetailItem? {
        coordinator.runs.first(where: { $0.id == runID }) ?? coordinator.runs.first
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                if let run {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(run.title)
                                .font(.ghTitle)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge(run.state, tone: run.state == "failed" ? .critical : .success)
                        }
                        Text("\(run.initiatorName) · \(run.backendModel) · \(run.durationSeconds)s")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildStatusBadge("\(run.testsPassed) passed", tone: .success)
                            if run.testsFailed > 0 {
                                GuildStatusBadge("\(run.testsFailed) failed", tone: .critical)
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()

                    ForEach(run.jobs) { job in
                        let route = IOSBuildPresentation.routeLabel(
                            routeKind: job.routeKind,
                            nodeName: job.nodeName,
                            cloudRunnerName: job.cloudRunnerName,
                            windowStart: coordinator.appStore.hubStatusStore.hubState.status?.window?.start,
                            locale: locale
                        )
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                            HStack {
                                Text(job.title)
                                    .font(.ghHeadline)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                                GuildStatusBadge(route.label, tone: route.tone, icon: route.icon)
                            }

                            if let winProvider = job.windowsSigningProvider,
                               let badge = IOSBuildPresentation.windowsSigningBadge(provider: winProvider, locale: locale)
                            {
                                GuildStatusBadge(badge.label, tone: badge.tone, icon: .signing)
                                Text(badge.smartScreenNote)
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }

                            if let signed = job.signedWithSummary, !signed.isEmpty {
                                Text("Signed with: \(signed)")
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }

                            HStack(spacing: GuildTokens.Spacing.s2) {
                                Button {
                                    onNavigate(.buildWorkspace(jobID: job.id))
                                } label: {
                                    Text(IOSL10n.string("page.p08.title", locale: locale))
                                        .font(.ghLabel)
                                        .padding(.horizontal, GuildTokens.Spacing.s3)
                                        .padding(.vertical, GuildTokens.Spacing.s1)
                                        .background(Color.ghSurfaceSecondary)
                                        .foregroundStyle(Color.ghTextPrimary)
                                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                }
                                .buttonStyle(.plain)

                                if job.ownerMemberID == coordinator.currentMemberID && job.state == "queued" {
                                    Button {
                                        _ = coordinator.cancelBuildJob(jobID: job.id)
                                    } label: {
                                        Text(IOSL10n.string("ios.builds.cancelOwnJob", locale: locale))
                                            .font(.ghLabel)
                                            .padding(.horizontal, GuildTokens.Spacing.s3)
                                            .padding(.vertical, GuildTokens.Spacing.s1)
                                            .background(Color.ghStatusCriticalTint)
                                            .foregroundStyle(Color.ghStatusCritical)
                                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                    }
                                    .buttonStyle(.plain)
                                }
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p07.title", locale: locale))
    }
}

// MARK: - P08 Build Workspace (R — Read-only with "Continue on desktop")

public struct IOSBuildWorkspaceReadOnlyView: View {
    public let jobID: String?
    public let coordinator: IOSAppCoordinator

    public init(jobID: String?, coordinator: IOSAppCoordinator) {
        self.jobID = jobID
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }
    private var job: IOSBuildJobItem? {
        if let jobID, let found = coordinator.buildJobs.first(where: { $0.id == jobID }) {
            return found
        }
        return coordinator.buildJobs.first
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                IOSContinueOnDesktopBanner(
                    detail: IOSL10n.string("ios.builds.workspace.readOnlyDetail", locale: locale),
                    locale: locale
                )

                if let job {
                    let route = IOSBuildPresentation.routeLabel(
                        routeKind: job.routeKind,
                        nodeName: job.nodeName,
                        cloudRunnerName: job.cloudRunnerName,
                        windowStart: coordinator.appStore.hubStatusStore.hubState.status?.window?.start,
                        locale: locale
                    )
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(job.title)
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge(route.label, tone: route.tone, icon: route.icon)
                        }
                        if !job.diffSummary.isEmpty {
                            Text(job.diffSummary)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        ForEach(job.changedFiles, id: \.self) { file in
                            Text(file)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()

                    // Read-only terminal log surface using semantic terminal tokens
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            GuildIcon.terminal.swiftUIImage
                                .foregroundStyle(Color.ghTerminalAccent)
                            Text("Build log (read-only)")
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTerminalText)
                        }
                        Text(job.logText.isEmpty ? "No build log captured yet." : job.logText)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTerminalText)
                            .frame(maxWidth: .infinity, alignment: .leading)
                    }
                    .padding(GuildTokens.Spacing.s4)
                    .background(Color.ghTerminalBackground)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p08.title", locale: locale))
    }
}

// MARK: - P09 Inbox

public struct IOSInboxView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void
    @State private var filter: String = "all"

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    private var visibleItems: [IOSInboxItem] {
        coordinator.inboxItems.filter { item in
            guard !item.resolved else { return false }
            switch filter {
            case "questions": return item.kind == .question
            case "signoffs": return item.kind == .releaseSignOff
            case "interrupted": return item.kind == .interrupted
            default: return true
            }
        }
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Picker("Filter", selection: $filter) {
                    Text(IOSL10n.string("ios.inbox.filter.all", locale: locale)).tag("all")
                    Text(IOSL10n.string("ios.inbox.filter.questions", locale: locale)).tag("questions")
                    Text(IOSL10n.string("ios.inbox.filter.signoffs", locale: locale)).tag("signoffs")
                    Text(IOSL10n.string("ios.inbox.filter.interrupted", locale: locale)).tag("interrupted")
                }
                .pickerStyle(.segmented)

                if visibleItems.isEmpty {
                    GuildEmptyStateView(icon: .inbox, title: IOSL10n.string("ios.inbox.empty", locale: locale))
                } else {
                    ForEach(visibleItems) { item in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                            Text(item.title)
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Text(item.subtitle)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                if item.kind == .releaseSignOff {
                                    Button {
                                        if let idx = coordinator.inboxItems.firstIndex(where: { $0.id == item.id }) {
                                            coordinator.inboxItems[idx].resolved = true
                                        }
                                    } label: {
                                        Text(IOSL10n.string("ios.thread.signOffRelease", locale: locale))
                                            .font(.ghLabel)
                                            .padding(.horizontal, GuildTokens.Spacing.s3)
                                            .padding(.vertical, GuildTokens.Spacing.s1)
                                            .background(Color.ghBrandPrimary)
                                            .foregroundStyle(Color.ghBrandOnPrimary)
                                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                    }
                                    .buttonStyle(.plain)
                                }
                                Button {
                                    onNavigate(item.targetRoute)
                                } label: {
                                    Text(locale == .zhHans ? "打开" : "Open")
                                        .font(.ghLabel)
                                        .padding(.horizontal, GuildTokens.Spacing.s3)
                                        .padding(.vertical, GuildTokens.Spacing.s1)
                                        .background(Color.ghSurfaceSecondary)
                                        .foregroundStyle(Color.ghTextPrimary)
                                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                }
                                .buttonStyle(.plain)
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p09.title", locale: locale))
    }
}

// MARK: - P12 Runs History (Queue position + ETA + Route labels + Cancel own jobs)

public struct IOSRunsHistoryView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                Text(IOSL10n.string("ios.home.buildQueue", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                ForEach(coordinator.buildJobs) { job in
                    let eta = IOSBuildPresentation.queueETAText(
                        position: job.position,
                        etaAtMs: job.etaAtMs,
                        sampleCount: job.etaSampleCount,
                        locale: locale
                    )
                    let route = IOSBuildPresentation.routeLabel(
                        routeKind: job.routeKind,
                        nodeName: job.nodeName,
                        cloudRunnerName: job.cloudRunnerName,
                        windowStart: coordinator.appStore.hubStatusStore.hubState.status?.window?.start,
                        locale: locale
                    )
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(job.title)
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge(job.state, tone: job.state == "cancelled" ? .neutral : .info)
                        }
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildStatusBadge(route.label, tone: route.tone, icon: route.icon)
                            if let winProvider = job.windowsSigningProvider,
                               let badge = IOSBuildPresentation.windowsSigningBadge(provider: winProvider, locale: locale)
                            {
                                GuildStatusBadge(badge.label, tone: badge.tone, icon: .signing)
                            }
                        }
                        Text("\(eta) · \(job.ownerName)")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)

                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Button {
                                onNavigate(.buildWorkspace(jobID: job.id))
                            } label: {
                                Text(IOSL10n.string("page.p08.title", locale: locale))
                                    .font(.ghLabel)
                                    .padding(.horizontal, GuildTokens.Spacing.s3)
                                    .padding(.vertical, GuildTokens.Spacing.s1)
                                    .background(Color.ghSurfaceSecondary)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)

                            if job.ownerMemberID == coordinator.currentMemberID && (job.state == "queued" || job.state == "running") {
                                Button {
                                    _ = coordinator.cancelBuildJob(jobID: job.id)
                                } label: {
                                    Text(IOSL10n.string("ios.builds.cancelOwnJob", locale: locale))
                                        .font(.ghLabel)
                                        .padding(.horizontal, GuildTokens.Spacing.s3)
                                        .padding(.vertical, GuildTokens.Spacing.s1)
                                        .background(Color.ghStatusCriticalTint)
                                        .foregroundStyle(Color.ghStatusCritical)
                                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                }
                                .buttonStyle(.plain)
                            }
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }

                ForEach(coordinator.runs) { run in
                    Button {
                        onNavigate(.runDetail(runID: run.id))
                    } label: {
                        HStack {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(run.title)
                                    .font(.ghBody)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text("\(run.initiatorName) · \(run.backendModel)")
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                            Spacer()
                            GuildStatusBadge(run.state, tone: .success)
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }
                    .buttonStyle(.plain)
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p12.title", locale: locale))
    }
}

// MARK: - P16 Search

public struct IOSSearchView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void
    @State private var query = ""

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                TextField(IOSL10n.string("ios.search.placeholder", locale: locale), text: $query)
                    .font(.ghBody)
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghSurfacePrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                            .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                    )

                let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
                if trimmed.isEmpty {
                    GuildEmptyStateView(icon: .search, title: IOSL10n.string("ios.search.empty", locale: locale))
                } else {
                    let matchingThreads = coordinator.threadsByID.values.filter { $0.title.lowercased().contains(trimmed) }
                    ForEach(matchingThreads) { thread in
                        Button {
                            onNavigate(.thread(threadID: thread.id, scrollToSeq: nil))
                        } label: {
                            HStack {
                                GuildIcon.thread.swiftUIImage.foregroundStyle(Color.ghBrandPrimary)
                                Text(thread.title).font(.ghBody).foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                            }
                            .guildCardStyle()
                        }
                        .buttonStyle(.plain)
                    }

                    let matchingCards = coordinator.boardCards.filter { $0.title.lowercased().contains(trimmed) }
                    ForEach(matchingCards) { card in
                        Button {
                            onNavigate(.backlogItem(itemID: card.id))
                        } label: {
                            HStack {
                                GuildIcon.board.swiftUIImage.foregroundStyle(Color.ghStatusInfo)
                                Text(card.title).font(.ghBody).foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                            }
                            .guildCardStyle()
                        }
                        .buttonStyle(.plain)
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p16.title", locale: locale))
    }
}

// MARK: - P22 Project Board (Kanban edit & move w/ optimistic version conflict handling)

public struct IOSProjectBoardView: View {
    public let projectID: String
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(projectID: String, coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.projectID = projectID
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                if let conflict = coordinator.activeBoardConflict {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        Text(IOSL10n.string("ios.board.conflictTitle", locale: locale))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghStatusWarning)
                        Text(
                            IOSL10n.string(
                                "ios.board.conflictBody",
                                locale: locale,
                                args: [String(conflict.serverCard.version), String(conflict.expectedVersion)]
                            )
                        )
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Button(IOSL10n.string("ios.board.conflictKeepMine", locale: locale)) {
                                coordinator.resolveBoardConflict(keepMine: true)
                            }
                            .font(.ghLabel)
                            Button(IOSL10n.string("ios.board.conflictAcceptServer", locale: locale)) {
                                coordinator.resolveBoardConflict(keepMine: false)
                            }
                            .font(.ghLabel)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }

                ForEach(IOSBoardColumn.allCases) { column in
                    let cards = coordinator.boardCards.filter { $0.projectID == projectID && $0.column == column }
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(column.title(locale: locale))
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge("\(cards.count)", tone: .neutral)
                        }

                        ForEach(cards) { card in
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                                Button {
                                    onNavigate(.backlogItem(itemID: card.id))
                                } label: {
                                    HStack {
                                        Text(card.title)
                                            .font(.ghBody)
                                            .foregroundStyle(Color.ghTextPrimary)
                                        Spacer()
                                        GuildStatusBadge("v\(card.version)", tone: .info)
                                    }
                                }
                                .buttonStyle(.plain)

                                Menu(IOSL10n.string("ios.board.moveCard", locale: locale)) {
                                    ForEach(IOSBoardColumn.allCases.filter { $0 != column }) { target in
                                        Button(target.title(locale: locale)) {
                                            _ = coordinator.moveBoardCard(
                                                cardID: card.id,
                                                to: target,
                                                expectedVersion: card.version
                                            )
                                        }
                                    }
                                }
                                .font(.ghCaption)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle()
                        }
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p22.title", locale: locale))
    }
}

// MARK: - P29 Backlog Item

public struct IOSBacklogItemView: View {
    public let itemID: String
    public let coordinator: IOSAppCoordinator
    @State private var editedTitle: String = ""
    @State private var editedNotes: String = ""
    @State private var didLoad = false

    public init(itemID: String, coordinator: IOSAppCoordinator) {
        self.itemID = itemID
        self.coordinator = coordinator
    }

    private var locale: GuildLocale { coordinator.locale }
    private var cardIndex: Int? { coordinator.boardCards.firstIndex(where: { $0.id == itemID }) }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                if let idx = cardIndex {
                    let card = coordinator.boardCards[idx]
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                        HStack {
                            GuildStatusBadge(card.column.title(locale: locale), tone: .info)
                            GuildStatusBadge(card.priority, tone: .warning)
                            Spacer()
                            Text("v\(card.version)")
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextMuted)
                        }
                        TextField("Title", text: $editedTitle)
                            .font(.ghHeadline)
                            .padding(GuildTokens.Spacing.s2)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                        TextField("Notes", text: $editedNotes, axis: .vertical)
                            .font(.ghBody)
                            .padding(GuildTokens.Spacing.s2)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                        Button {
                            coordinator.boardCards[idx].title = editedTitle
                            coordinator.boardCards[idx].notes = editedNotes
                            coordinator.boardCards[idx].version += 1
                        } label: {
                            Text(IOSL10n.string("ios.shell.save", locale: locale))
                                .font(.ghHeadline)
                                .frame(maxWidth: .infinity)
                                .padding(.vertical, GuildTokens.Spacing.s2)
                                .background(Color.ghBrandPrimary)
                                .foregroundStyle(Color.ghBrandOnPrimary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        }
                        .buttonStyle(.plain)
                    }
                    .guildCardStyle()
                    .onAppear {
                        if !didLoad {
                            editedTitle = card.title
                            editedNotes = card.notes
                            didLoad = true
                        }
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p29.title", locale: locale))
    }
}

// MARK: - P30 Notifications

public struct IOSNotificationsView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack {
                    Toggle(
                        IOSL10n.string("ios.notifications.focusHold", locale: locale),
                        isOn: Binding(
                            get: { coordinator.focusHoldActive },
                            set: { coordinator.focusHoldActive = $0 }
                        )
                    )
                    .font(.ghBodyCompact)
                }
                .guildCardStyle()

                HStack {
                    Spacer()
                    Button(IOSL10n.string("ios.notifications.markAllRead", locale: locale)) {
                        for idx in coordinator.notifications.indices {
                            coordinator.notifications[idx].unread = false
                        }
                    }
                    .font(.ghLabel)
                }

                ForEach(coordinator.notifications) { item in
                    Button {
                        if let idx = coordinator.notifications.firstIndex(where: { $0.id == item.id }) {
                            coordinator.notifications[idx].unread = false
                        }
                        onNavigate(item.targetRoute)
                    } label: {
                        HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.bell.swiftUIImage
                                .foregroundStyle(item.unread ? Color.ghBrandPrimary : Color.ghTextMuted)
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(item.title)
                                    .font(.ghHeadline)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Text(item.body)
                                    .font(.ghBodyCompact)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                            Spacer()
                            if item.unread {
                                GuildStatusBadge("New", tone: .info)
                            }
                        }
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .guildCardStyle()
                    }
                    .buttonStyle(.plain)
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p30.title", locale: locale))
    }
}
