// GuildHallMacCore — P02 Home view: greeting header, V6 dynamic exclusive-window banner,
// live "My jobs" build queue strip (state, position, route, ETA, manual window attribution),
// admin-only setup prompt card, active shared/private threads, recent activity & pending sign-offs.
// Spec: Dev Plan §4.7, §7.4, §7.13, §14.1, §19.19, §22 WP-141; Master Plan 19.3, R13, R14, R48, R56.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import SwiftUI

public struct HomeView: View {
    @Bindable public var viewModel: HomeViewModel
    public let locale: GuildLocale
    public let setupController: SetupWizardController?
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: HomeViewModel,
        locale: GuildLocale,
        setupController: SetupWizardController? = nil,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.setupController = setupController
        self.onNavigate = onNavigate
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                headerSection

                // Refresh countdown once a minute (R56) while reacting instantaneously to @Observable store changes.
                TimelineView(.periodic(from: .now, by: 60)) { context in
                    let tickMs = Int64(context.date.timeIntervalSince1970 * 1000)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        if let banner = viewModel.windowBanner(locale: locale, nowMs: tickMs) {
                            exclusiveWindowBanner(banner)
                        }

                        myJobsStripSection(nowMs: tickMs)
                    }
                }

                if viewModel.shouldShowSetupPrompt(setupController: setupController) {
                    setupPromptCard
                }

                HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                    activeThreadsSection
                        .frame(maxWidth: .infinity, alignment: .leading)

                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        recentActivitySection
                        if !viewModel.pendingSignoffs.isEmpty {
                            pendingSignoffsSection
                        }
                    }
                    .frame(minWidth: 280, idealWidth: 320, maxWidth: 360, alignment: .leading)
                }
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.refresh()
        }
    }

    // MARK: - Greeting Header & Quick CTAs

    private var headerSection: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(viewModel.greeting(locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.home.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            Button {
                onNavigate(.projects)
            } label: {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    GuildIcon.projects.swiftUIImage
                        .font(.ghCaption)
                    Text(MacL10n.string("page.p03.title", locale: locale))
                        .font(.ghLabel)
                }
                .foregroundStyle(Color.ghTextPrimary)
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghSurfacePrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )
            }
            .buttonStyle(.plain)

            Button {
                let defaultProject = viewModel.appStore.projectStore.selectedProject?.id
                onNavigate(.newThread(projectID: defaultProject))
            } label: {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    GuildIcon.thread.swiftUIImage
                        .font(.ghCaption)
                    Text(MacL10n.string("mac.home.newThread", locale: locale))
                        .font(.ghLabel)
                }
                .foregroundStyle(Color.ghBrandOnPrimary)
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghBrandPrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
        }
    }

    // MARK: - V6 Dynamic Exclusive-Window Banner (R13, R14, R37, R48)

    private func exclusiveWindowBanner(_ banner: HomeWindowBannerModel) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(alignment: .center, spacing: GuildTokens.Spacing.s2) {
                GuildIcon.exclusiveWindow.swiftUIImage
                    .font(.ghHeadline)
                    .foregroundStyle(banner.tone.foreground)

                Text(banner.headlineText)
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)

                Spacer()

                if let rangeText = banner.scheduleRangeText {
                    GuildStatusBadge(rangeText, tone: .neutral, icon: .exclusiveWindow)
                }
                if let cdBadge = banner.countdownBadgeText {
                    GuildStatusBadge(cdBadge, tone: banner.tone, icon: .clockEta)
                }
            }

            if let startedBy = banner.startedByAttribution {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.runs.swiftUIImage
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusWarning)
                    Text(startedBy)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }
        }
        .padding(GuildTokens.Spacing.s4)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(banner.tone.background)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(banner.tone.border, lineWidth: 1)
        )
    }

    // MARK: - "My jobs" Live Strip (buildq + me + hub)

    private func myJobsStripSection(nowMs: Int64) -> some View {
        let rows = viewModel.myJobRows(locale: locale, nowMs: nowMs)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.buildQueue.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                    Text(MacL10n.string("home.myBuilds", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("mac.home.myJobs.subtitle", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()

                if viewModel.runningJobCount > 0 || viewModel.queuedJobCount > 0 {
                    GuildStatusBadge(
                        MacL10n.string(
                            "mac.home.myJobs.summary",
                            locale: locale,
                            args: [String(viewModel.runningJobCount), String(viewModel.queuedJobCount)]
                        ),
                        tone: viewModel.runningJobCount > 0 ? .ai : .info,
                        icon: .buildQueue
                    )
                }

                Button {
                    onNavigate(.buildWorkspace(jobID: nil))
                } label: {
                    Text(MacL10n.string("mac.home.threads.openWorkspace", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghBrandPrimary)
                }
                .buttonStyle(.plain)
            }

            if rows.isEmpty {
                Text(MacL10n.string("mac.home.myJobs.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .padding(.vertical, GuildTokens.Spacing.s1)
            } else {
                VStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(rows) { row in
                        HomeBuildJobRowView(
                            row: row,
                            locale: locale,
                            onOpenJob: { onNavigate(.buildWorkspace(jobID: row.id)) },
                            onOpenThread: row.job.threadID.isEmpty ? nil : {
                                onNavigate(.thread(threadID: row.job.threadID, scrollToSeq: nil))
                            }
                        )
                    }
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: - Admin-Only Setup Prompt Card (P28 incomplete)

    private var setupPromptCard: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.checkCircle.swiftUIImage
                .font(.ghTitle)
                .foregroundStyle(Color.ghBrandPrimary)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.home.setupPrompt.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                if let setupController {
                    Text(MacL10n.string(
                        "mac.setup.progress",
                        locale: locale,
                        args: [String(setupController.completedCoreStepCount), String(SetupStepID.coreSteps.count)]
                    ))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                } else {
                    Text(MacL10n.string("mac.setup.subtitle", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }
            Spacer()
            Button {
                onNavigate(.setup)
            } label: {
                Text(MacL10n.string("mac.home.setupPrompt.action", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghBrandOnPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghBrandPrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
        }
        .guildCardStyle(elevated: true)
    }

    // MARK: - Active Threads (Shared + Own Private with Lock Badge)

    private var activeThreadsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.thread.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("home.activeThreads", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()

                Picker("", selection: $viewModel.threadFilter) {
                    ForEach(HomeThreadFilter.allCases) { filter in
                        Text(MacL10n.string(filter.titleKey, locale: locale)).tag(filter)
                    }
                }
                .pickerStyle(.segmented)
                .frame(maxWidth: 240)
            }

            let threads = viewModel.filteredActiveThreads
            if threads.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("home.empty", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                    Button {
                        onNavigate(.newThread(projectID: viewModel.appStore.projectStore.selectedProject?.id))
                    } label: {
                        Text(MacL10n.string("thread.new.create", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                    .buttonStyle(.plain)
                }
                .padding(.vertical, GuildTokens.Spacing.s2)
            } else {
                VStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(threads) { thread in
                        threadRow(thread)
                    }
                }
            }
        }
        .guildCardStyle()
    }

    private func threadRow(_ thread: ThreadRecord) -> some View {
        let isPrivate = thread.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName
        let projName = viewModel.projectName(for: thread.projectID)
        return Button {
            onNavigate(.thread(threadID: thread.id, scrollToSeq: nil))
        } label: {
            HStack(spacing: GuildTokens.Spacing.s3) {
                (isPrivate ? GuildIcon.lock : GuildIcon.thread).swiftUIImage
                    .foregroundStyle(isPrivate ? Color.ghStatusWarning : Color.ghBrandPrimary)

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Text(thread.title.isEmpty ? thread.id : thread.title)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                            .lineLimit(1)

                        if isPrivate {
                            GuildStatusBadge(
                                MacL10n.string("thread.visibility.private", locale: locale),
                                tone: .warning,
                                icon: .lock
                            )
                        }

                        if thread.unread > 0 {
                            GuildStatusBadge(
                                MacL10n.string("mac.home.unreadCount", locale: locale, args: [String(thread.unread)]),
                                tone: .info
                            )
                        }
                    }

                    HStack(spacing: GuildTokens.Spacing.s2) {
                        if !projName.isEmpty {
                            Text(projName)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        if !thread.branch.isEmpty {
                            Text(thread.branch)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextMuted)
                        }
                        if thread.updatedAt > 0 {
                            Text(GuildL10n.formatClockTime(unixMs: thread.updatedAt, locale: locale, timeZone: viewModel.timeZone))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextMuted)
                        }
                    }
                }

                Spacer()

                ThreadStatusPillView(status: thread.status, locale: locale)
            }
            .padding(GuildTokens.Spacing.s3)
            .background(Color.ghSurfaceSecondary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                    .strokeBorder(Color.ghBorderSubtle, lineWidth: 1)
            )
        }
        .buttonStyle(.plain)
    }

    // MARK: - Recent Activity & Unread Indicators

    private var recentActivitySection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.bell.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("mac.home.recentActivity", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if viewModel.unreadNotificationCount > 0 {
                    GuildStatusBadge(
                        MacL10n.string("mac.home.unreadCount", locale: locale, args: [String(viewModel.unreadNotificationCount)]),
                        tone: .info,
                        icon: .bell
                    )
                }
            }

            let notifications = viewModel.recentNotifications
            if notifications.isEmpty {
                Text(MacL10n.string("mac.home.recentActivity.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    ForEach(notifications) { notif in
                        let isUnread = notif.state == Guildhall_V1_NotificationState.unread.protoEnumName
                        Button {
                            if let url = URL(string: notif.link), let dl = GuildDeepLink.parse(url) {
                                onNavigate(MacRoute.from(deepLink: dl))
                            } else {
                                onNavigate(.notifications)
                            }
                        } label: {
                            HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                                GuildIcon.bell.swiftUIImage
                                    .font(.ghCaption)
                                    .foregroundStyle(isUnread ? Color.ghBrandPrimary : Color.ghTextMuted)
                                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                                    Text(notif.titleKey.isEmpty ? notif.kind : MacL10n.string(notif.titleKey, locale: locale))
                                        .font(isUnread ? .ghLabel : .ghBodyCompact)
                                        .foregroundStyle(Color.ghTextPrimary)
                                        .lineLimit(2)
                                    if notif.at > 0 {
                                        Text(GuildL10n.formatClockTime(unixMs: notif.at, locale: locale, timeZone: viewModel.timeZone))
                                            .font(.ghMicro)
                                            .foregroundStyle(Color.ghTextMuted)
                                    }
                                }
                                Spacer()
                            }
                            .padding(.vertical, GuildTokens.Spacing.s1)
                        }
                        .buttonStyle(.plain)
                    }
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: - Pending Release Sign-Offs (NEVER labelled "Approve", R6)

    private var pendingSignoffsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.signing.swiftUIImage
                    .foregroundStyle(Color.ghStatusWarning)
                Text(MacL10n.string("home.pendingSignoffs", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
            }

            ForEach(viewModel.pendingSignoffs, id: \.requestID) { card in
                Button {
                    onNavigate(.thread(threadID: card.threadID, scrollToSeq: nil))
                } label: {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack {
                            Text("\(card.appKey) · \(card.version)")
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            GuildStatusBadge(
                                MacL10n.string("thread.signoff.action", locale: locale),
                                tone: .warning,
                                icon: .signing
                            )
                        }
                        Text(MacL10n.string("thread.signoff.status.held", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghStatusWarningTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                            .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
                    )
                }
                .buttonStyle(.plain)
            }
        }
        .guildCardStyle()
    }
}

/// Reusable live build job strip row used by P02 Home and P04 Project overview.
public struct HomeBuildJobRowView: View {
    public let row: HomeJobRowModel
    public let locale: GuildLocale
    public let onOpenJob: () -> Void
    public let onOpenThread: (() -> Void)?

    public init(
        row: HomeJobRowModel,
        locale: GuildLocale,
        onOpenJob: @escaping () -> Void,
        onOpenThread: (() -> Void)? = nil
    ) {
        self.row = row
        self.locale = locale
        self.onOpenJob = onOpenJob
        self.onOpenThread = onOpenThread
    }

    public var body: some View {
        Button(action: onOpenJob) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack(alignment: .center, spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(row.stateLabel, tone: row.stateTone, icon: row.stateIcon)

                    if let posBadge = row.positionBadge {
                        GuildStatusBadge(posBadge, tone: .info)
                    }

                    Text(row.title)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(1)

                    Spacer()

                    GuildStatusBadge(row.routeLabel, tone: row.routeTone, icon: row.routeIcon)
                }

                HStack(spacing: GuildTokens.Spacing.s3) {
                    if let eta = row.etaText {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            GuildIcon.clockEta.swiftUIImage
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                            Text(eta)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }

                    if let waitText = row.windowWaitText {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            GuildIcon.exclusiveWindow.swiftUIImage
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                            Text(waitText)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                        }
                    }

                    if let pct = row.job.progressPercent {
                        Text("\(pct)% \(row.job.progressLabel)")
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghAccentAi)
                    }

                    if !row.job.summary.isEmpty && !row.isActive {
                        Text(row.job.summary)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                            .lineLimit(1)
                    }

                    Spacer()

                    if let onOpenThread {
                        Button(action: onOpenThread) {
                            HStack(spacing: GuildTokens.Spacing.s1) {
                                GuildIcon.thread.swiftUIImage
                                    .font(.ghMicro)
                                Text(MacL10n.string("page.p05.title", locale: locale))
                                    .font(.ghMicro)
                            }
                            .foregroundStyle(Color.ghBrandPrimary)
                        }
                        .buttonStyle(.plain)
                    }
                }

                if let manualAttr = row.manualWindowAttribution {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.runs.swiftUIImage
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghStatusWarning)
                        Text(manualAttr)
                            .font(.ghMicro)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                }
            }
            .padding(GuildTokens.Spacing.s3)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(Color.ghSurfaceSecondary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
            )
        }
        .buttonStyle(.plain)
    }
}

/// Reusable thread status pill respecting GuildTokens semantic palette.
public struct ThreadStatusPillView: View {
    public let status: String
    public let locale: GuildLocale

    public init(status: String, locale: GuildLocale) {
        self.status = status
        self.locale = locale
    }

    public var body: some View {
        let (label, tone) = metadata
        GuildStatusBadge(label, tone: tone)
    }

    private var metadata: (String, GuildBadgeTone) {
        switch status {
        case Guildhall_V1_ThreadStatus.running.protoEnumName:
            return (MacL10n.string("thread.status.running", locale: locale), .ai)
        case Guildhall_V1_ThreadStatus.waiting.protoEnumName:
            return (MacL10n.string("thread.status.waitingBuild", locale: locale), .warning)
        case Guildhall_V1_ThreadStatus.needsInput.protoEnumName:
            return (MacL10n.string("thread.status.queued", locale: locale), .info)
        case Guildhall_V1_ThreadStatus.interrupted.protoEnumName:
            return (MacL10n.string("thread.status.interrupted", locale: locale), .critical)
        case Guildhall_V1_ThreadStatus.stopped.protoEnumName:
            return (MacL10n.string("thread.status.failed", locale: locale), .critical)
        case Guildhall_V1_ThreadStatus.done.protoEnumName:
            return (MacL10n.string("thread.status.done", locale: locale), .success)
        case Guildhall_V1_ThreadStatus.archived.protoEnumName:
            return (MacL10n.string("mac.project.threads.filter.archived", locale: locale), .neutral)
        default:
            return (MacL10n.string("thread.sync.synced", locale: locale), .neutral)
        }
    }
}
