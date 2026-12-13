// GuildHallIOSCore — WP-204 Views: P02 Home, P03 Projects, P04 Project Overview, P06 New Thread.
// Spec: Dev Plan §9.1, §9.4, §14.1, WP-204, WP-196, WP-199; Master Plan R13, R48, R50, D2.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

// MARK: - P02 Home

public struct IOSHomeView: View {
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
                // 8 GB lean memory pressure banner (WP-204, WP-196)
                if isMemoryPressured {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.alertWarning.swiftUIImage
                                .foregroundStyle(Color.ghStatusWarning)
                            Text(IOSL10n.string("ios.home.memoryBanner.title", locale: locale))
                                .font(.ghHeadline)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                        Text(IOSL10n.string("ios.home.memoryBanner.body", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }

                // Dynamic heavy-job window banner (ONLY when affected, zero hardcoded 01:00/05:00!)
                if coordinator.appStore.hubStatusStore.shouldShowWindowBanner(),
                   let window = coordinator.appStore.hubStatusStore.hubState.status?.window
                {
                    let remaining = coordinator.appStore.hubStatusStore.windowCountdownSeconds() ?? 0
                    let bannerText = IOSBuildPresentation.windowBannerText(
                        window: window,
                        isActive: window.active,
                        remainingSeconds: remaining,
                        locale: locale
                    )
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.exclusiveWindow.swiftUIImage
                            .foregroundStyle(Color.ghStatusInfo)
                        Text(bannerText)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()
                }

                // Quick actions
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Button {
                        onNavigate(.newThread(projectID: coordinator.projects.first?.id))
                    } label: {
                        Label(
                            IOSL10n.string("ios.home.newThread", locale: locale),
                            systemImage: GuildIcon.thread.sfSymbolName ?? "plus"
                        )
                        .font(.ghLabel)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghBrandPrimary)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)

                    Button {
                        onNavigate(.morningBrief(date: nil))
                    } label: {
                        Text(IOSL10n.string("page.p23.title", locale: locale))
                            .font(.ghLabel)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghSurfaceSecondary)
                            .foregroundStyle(Color.ghTextPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)

                    Button {
                        onNavigate(.search)
                    } label: {
                        GuildIcon.search.swiftUIImage
                            .font(.ghLabel)
                            .padding(GuildTokens.Spacing.s2)
                            .background(Color.ghSurfaceSecondary)
                            .foregroundStyle(Color.ghTextPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }

                // Active threads
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(IOSL10n.string("ios.home.activeThreads", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    ForEach(Array(coordinator.threadsByID.values).sorted(by: { $0.updatedAt > $1.updatedAt })) { thread in
                        Button {
                            onNavigate(.thread(threadID: thread.id, scrollToSeq: nil))
                        } label: {
                            HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                    Text(thread.title)
                                        .font(.ghBody)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    if !thread.branch.isEmpty {
                                        Text(thread.branch)
                                            .font(.ghMonoSmall)
                                            .foregroundStyle(Color.ghTextSecondary)
                                    }
                                }
                                Spacer()
                                if thread.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName {
                                    GuildStatusBadge(
                                        IOSL10n.string("ios.thread.privateBadge", locale: locale),
                                        tone: .ai,
                                        icon: .lock
                                    )
                                }
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle()
                        }
                        .buttonStyle(.plain)
                    }
                }

                // Build queue strip (WP-204, WP-196)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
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
                        Button {
                            onNavigate(.buildWorkspace(jobID: job.id))
                        } label: {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                HStack {
                                    Text(job.title)
                                        .font(.ghBody)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    Spacer()
                                    GuildStatusBadge(route.label, tone: route.tone, icon: route.icon)
                                }
                                Text(eta)
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle()
                        }
                        .buttonStyle(.plain)
                    }
                }

                // Pending release sign-offs (R6: labelled "Sign off release", NEVER "Approve")
                let signOffs = coordinator.inboxItems.filter { $0.kind == .releaseSignOff && !$0.resolved }
                if !signOffs.isEmpty {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        Text(IOSL10n.string("ios.home.signOffs", locale: locale))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                        ForEach(signOffs) { item in
                            HStack {
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                    Text(item.title)
                                        .font(.ghBody)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    Text(item.subtitle)
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                }
                                Spacer()
                                Button {
                                    if let idx = coordinator.inboxItems.firstIndex(where: { $0.id == item.id }) {
                                        coordinator.inboxItems[idx].resolved = true
                                    }
                                } label: {
                                    Text(IOSL10n.string("ios.thread.signOffRelease", locale: locale))
                                        .font(.ghLabel)
                                        .padding(.horizontal, GuildTokens.Spacing.s3)
                                        .padding(.vertical, GuildTokens.Spacing.s2)
                                        .background(Color.ghBrandPrimary)
                                        .foregroundStyle(Color.ghBrandOnPrimary)
                                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                }
                                .buttonStyle(.plain)
                            }
                            .guildCardStyle()
                        }
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p02.title", locale: locale))
    }

    private var isMemoryPressured: Bool {
        let degraded = coordinator.appStore.hubStatusStore.hubState.status?.degraded ?? []
        return degraded.contains { $0.kind == Guildhall_V1_DegradedKind.memoryPressure.protoEnumName }
    }
}

// MARK: - P03 Projects

public struct IOSProjectsView: View {
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void
    @State private var query = ""

    public init(coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    private var filteredProjects: [ProjectRecord] {
        let trimmed = query.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard !trimmed.isEmpty else { return coordinator.projects }
        return coordinator.projects.filter {
            $0.name.lowercased().contains(trimmed) || $0.stage.lowercased().contains(trimmed)
        }
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                TextField(IOSL10n.string("ios.projects.search", locale: locale), text: $query)
                    .font(.ghBody)
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghSurfacePrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                            .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                    )

                if filteredProjects.isEmpty {
                    GuildEmptyStateView(
                        icon: .projects,
                        title: IOSL10n.string("ios.projects.empty", locale: locale)
                    )
                } else {
                    ForEach(filteredProjects) { project in
                        Button {
                            onNavigate(.projectOverview(projectID: project.id))
                        } label: {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                                HStack {
                                    Text(project.name)
                                        .font(.ghHeadline)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    Spacer()
                                    GuildStatusBadge(project.stage.isEmpty ? "Active" : project.stage, tone: .info)
                                }
                                let threadCount = coordinator.threadsByID.values.filter { $0.projectID == project.id }.count
                                let buildCount = coordinator.buildJobs.filter { $0.projectID == project.id }.count
                                HStack(spacing: GuildTokens.Spacing.s3) {
                                    Text("\(threadCount) threads")
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                    Text("\(buildCount) builds")
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                    Text(project.defaultBackend)
                                        .font(.ghMonoSmall)
                                        .foregroundStyle(Color.ghTextMuted)
                                }
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle()
                        }
                        .buttonStyle(.plain)
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p03.title", locale: locale))
    }
}

// MARK: - P04 Project Overview

public struct IOSProjectOverviewView: View {
    public let projectID: String
    public let coordinator: IOSAppCoordinator
    public let onNavigate: (IOSRoute) -> Void

    public init(projectID: String, coordinator: IOSAppCoordinator, onNavigate: @escaping (IOSRoute) -> Void) {
        self.projectID = projectID
        self.coordinator = coordinator
        self.onNavigate = onNavigate
    }

    private var locale: GuildLocale { coordinator.locale }

    private var project: ProjectRecord? {
        coordinator.projects.first(where: { $0.id == projectID }) ?? coordinator.projects.first
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                if let project {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        HStack {
                            Text(project.name)
                                .font(.ghTitleLarge)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge(project.stage, tone: .info)
                        }
                        HStack {
                            Text(IOSL10n.string("ios.project.budget", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            UnlimitedValueView(microAmount: nil, locale: locale)
                        }
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Button {
                                onNavigate(.newThread(projectID: project.id))
                            } label: {
                                Text(IOSL10n.string("ios.home.newThread", locale: locale))
                                    .font(.ghLabel)
                                    .padding(.horizontal, GuildTokens.Spacing.s3)
                                    .padding(.vertical, GuildTokens.Spacing.s2)
                                    .background(Color.ghBrandPrimary)
                                    .foregroundStyle(Color.ghBrandOnPrimary)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)

                            Button {
                                onNavigate(.projectBoard(projectID: project.id))
                            } label: {
                                Text(IOSL10n.string("ios.project.openBoard", locale: locale))
                                    .font(.ghLabel)
                                    .padding(.horizontal, GuildTokens.Spacing.s3)
                                    .padding(.vertical, GuildTokens.Spacing.s2)
                                    .background(Color.ghSurfaceSecondary)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)

                            Button {
                                onNavigate(.stageArchive(projectID: project.id))
                            } label: {
                                Text(IOSL10n.string("ios.project.openArchive", locale: locale))
                                    .font(.ghLabel)
                                    .padding(.horizontal, GuildTokens.Spacing.s3)
                                    .padding(.vertical, GuildTokens.Spacing.s2)
                                    .background(Color.ghSurfaceSecondary)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                            }
                            .buttonStyle(.plain)
                        }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .guildCardStyle()

                    let projectThreads = coordinator.threadsByID.values
                        .filter { $0.projectID == project.id }
                        .sorted { $0.updatedAt > $1.updatedAt }
                    ForEach(projectThreads) { thread in
                        Button {
                            onNavigate(.thread(threadID: thread.id, scrollToSeq: nil))
                        } label: {
                            HStack {
                                Text(thread.title)
                                    .font(.ghBody)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                                if thread.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName {
                                    GuildStatusBadge(IOSL10n.string("ios.thread.privateBadge", locale: locale), tone: .ai, icon: .lock)
                                }
                            }
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .guildCardStyle()
                        }
                        .buttonStyle(.plain)
                    }
                }
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p04.title", locale: locale))
    }
}

// MARK: - P06 New Thread (Shared / Private + D2 Explanation + Unlimited Budget Default)

public struct IOSNewThreadView: View {
    public let initialProjectID: String?
    public let coordinator: IOSAppCoordinator
    public let onCreated: (ThreadRecord) -> Void

    @State private var selectedProjectID: String
    @State private var title: String = ""
    @State private var initialPrompt: String = ""
    @State private var isPrivate: Bool = false
    @State private var backend: String = "claude_code"
    @State private var budgetText: String = ""

    public init(
        initialProjectID: String?,
        coordinator: IOSAppCoordinator,
        onCreated: @escaping (ThreadRecord) -> Void
    ) {
        self.initialProjectID = initialProjectID
        self.coordinator = coordinator
        self.onCreated = onCreated
        self._selectedProjectID = State(initialValue: initialProjectID ?? coordinator.projects.first?.id ?? "")
    }

    private var locale: GuildLocale { coordinator.locale }

    public var parsedBudgetMicro: Int64? {
        let trimmed = budgetText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, let dollars = Double(trimmed), dollars > 0 else { return nil }
        return Int64(dollars * 1_000_000.0)
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    TextField(IOSL10n.string("ios.newThread.titlePlaceholder", locale: locale), text: $title)
                        .font(.ghBody)
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                    Picker("Visibility", selection: $isPrivate) {
                        Text(locale == .zhHans ? "共享" : "Shared").tag(false)
                        Text(locale == .zhHans ? "私有" : "Private").tag(true)
                    }
                    .pickerStyle(.segmented)

                    // D2 privacy explanation when Private is selected (WP-204)
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                        (isPrivate ? GuildIcon.lock : GuildIcon.thread).swiftUIImage
                            .foregroundStyle(isPrivate ? Color.ghAccentAi : Color.ghBrandPrimary)
                        Text(
                            IOSL10n.string(
                                isPrivate ? "ios.thread.d2Explanation" : "ios.thread.sharedExplanation",
                                locale: locale
                            )
                        )
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(isPrivate ? Color.ghAccentAiTint : Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))

                    TextField(IOSL10n.string("ios.newThread.promptPlaceholder", locale: locale), text: $initialPrompt, axis: .vertical)
                        .font(.ghBody)
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                    // Nullable budget defaulting to Unlimited (R50)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack {
                            Text(IOSL10n.string("ios.newThread.budgetLabel", locale: locale))
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            UnlimitedValueView(microAmount: parsedBudgetMicro, locale: locale)
                        }
                        TextField(GuildL10n.shared.unlimitedLabel(locale: locale), text: $budgetText)
                            .font(.ghMonoSmall)
                            .padding(GuildTokens.Spacing.s2)
                            .background(Color.ghSurfaceSecondary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                        Text(IOSL10n.string("ios.newThread.budgetHint", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextMuted)
                    }

                    Button {
                        let resolvedTitle = title.trimmingCharacters(in: .whitespacesAndNewlines)
                        guard !resolvedTitle.isEmpty else { return }
                        let created = coordinator.createThread(
                            projectID: selectedProjectID,
                            title: resolvedTitle,
                            isPrivate: isPrivate,
                            backend: backend,
                            budgetCapMicro: parsedBudgetMicro,
                            initialPrompt: initialPrompt
                        )
                        onCreated(created)
                    } label: {
                        Text(IOSL10n.string("ios.newThread.create", locale: locale))
                            .font(.ghHeadline)
                            .frame(maxWidth: .infinity)
                            .padding(.vertical, GuildTokens.Spacing.s3)
                            .background(Color.ghBrandPrimary)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
                .guildCardStyle()
            }
            .padding(GuildTokens.Spacing.s4)
        }
        .background(Color.ghSurfaceCanvas)
        .navigationTitle(IOSL10n.string("page.p06.title", locale: locale))
    }
}
