// GuildHallMacCore — P04 Project overview view: header (name, repo, default branch, guild.yaml summary,
// department, role badge), KPI summary with Unlimited budget (R50), filterable thread list
// (All / Active / Shared / My Private / Archived), active branch locks, recent build jobs & PRs,
// and quick links to P06 New thread (preselected) and P22 Board.
// Spec: Dev Plan §7.4, §14.1, §22 WP-141; Master Plan 19.3, R25, R29, R50, D2.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct ProjectOverviewView: View {
    @Bindable public var viewModel: ProjectOverviewViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: ProjectOverviewViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                projectHeaderSection
                kpiSummaryStrip
                guildYamlSummaryCard

                HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                    threadsSection
                        .frame(maxWidth: .infinity, alignment: .leading)

                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        branchLocksSection
                        recentBuildsSection
                        recentPullRequestsSection
                    }
                    .frame(minWidth: 300, idealWidth: 340, maxWidth: 380, alignment: .leading)
                }
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task(id: viewModel.projectID) {
            await viewModel.load()
        }
    }

    // MARK: - Project Header

    private var projectHeaderSection: some View {
        let roleBadge = viewModel.effectiveRoleBadge(locale: locale)
        let summary = viewModel.guildYamlSummary

        return HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.projects.swiftUIImage
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghBrandPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(viewModel.project?.name ?? viewModel.projectID)
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghTextPrimary)

                    if !summary.stage.isEmpty {
                        GuildStatusBadge(summary.stage, tone: .info)
                    }

                    rolePillView(label: roleBadge.label, roleKey: roleBadge.roleKey)
                }

                HStack(spacing: GuildTokens.Spacing.s3) {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.terminal.swiftUIImage
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                        Text(MacL10n.string("mac.project.defaultBranch", locale: locale, args: [summary.defaultBranch]))
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextSecondary)
                    }

                    if !summary.departmentID.isEmpty {
                        Text(MacL10n.string("mac.project.department", locale: locale, args: [summary.departmentID]))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }

                    if let firstRepo = summary.repositoryIDs.first {
                        Text(firstRepo)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextMuted)
                    }
                }
            }

            Spacer()

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button {
                    onNavigate(.projectBoard(projectID: viewModel.projectID))
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.board.swiftUIImage
                            .font(.ghCaption)
                        Text(MacL10n.string("project.overview.board", locale: locale))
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
                    onNavigate(.newThread(projectID: viewModel.projectID))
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
    }

    // MARK: - KPI Strip (incl. R50 Unlimited budget display)

    private var kpiSummaryStrip: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            kpiCard(
                title: MacL10n.string("mac.project.kpi.openThreads", locale: locale),
                value: String(viewModel.effectiveOpenThreadsCount),
                icon: .thread
            )
            kpiCard(
                title: MacL10n.string("mac.project.kpi.queuedJobs", locale: locale),
                value: String(viewModel.effectiveQueuedJobsCount),
                icon: .buildQueue
            )
            kpiCard(
                title: MacL10n.string("mac.project.kpi.backlog", locale: locale),
                value: String(viewModel.effectiveBacklogCount),
                icon: .board
            )
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    GuildIcon.ledger.swiftUIImage
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Text(MacL10n.string("mac.project.kpi.budget", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                UnlimitedValueView(microAmount: viewModel.overviewMetrics?.capMicro, locale: locale)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .guildCardStyle()
        }
    }

    private func kpiCard(title: String, value: String, icon: GuildIcon) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            HStack(spacing: GuildTokens.Spacing.s1) {
                icon.swiftUIImage
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                Text(title)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Text(value)
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .guildCardStyle()
    }

    // MARK: - guild.yaml Summary Card

    private var guildYamlSummaryCard: some View {
        let summary = viewModel.guildYamlSummary
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.library.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("mac.project.guildYaml.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button {
                    onNavigate(.stageArchive)
                } label: {
                    Text(MacL10n.string("project.overview.archive", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghBrandPrimary)
                }
                .buttonStyle(.plain)
            }

            HStack(spacing: GuildTokens.Spacing.s4) {
                Text(MacL10n.string("mac.project.guildYaml.executor", locale: locale, args: [summary.defaultBackend]))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)

                let repoList = summary.repositoryIDs.isEmpty
                    ? MacL10n.string("mac.projects.noRepo", locale: locale)
                    : summary.repositoryIDs.joined(separator: ", ")
                Text(MacL10n.string("mac.project.guildYaml.repos", locale: locale, args: [repoList]))
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
                    .lineLimit(1)

                Spacer()

                GuildStatusBadge(
                    MacL10n.string(
                        summary.feishuSyncEnabled ? "mac.project.guildYaml.feishuSync" : "mac.project.guildYaml.noFeishuSync",
                        locale: locale
                    ),
                    tone: summary.feishuSyncEnabled ? .success : .neutral
                )
            }
        }
        .guildCardStyle()
    }

    // MARK: - Filterable Thread List

    private var threadsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.thread.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("project.overview.threads", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.search.swiftUIImage
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                    TextField(
                        MacL10n.string("mac.project.threads.searchPlaceholder", locale: locale),
                        text: $viewModel.searchQuery
                    )
                    .textFieldStyle(.plain)
                    .font(.ghBodyCompact)
                }
                .padding(.horizontal, GuildTokens.Spacing.s2)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .frame(maxWidth: 220)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(ProjectThreadFilter.allCases) { filter in
                    let isSelected = viewModel.selectedFilter == filter
                    let count = viewModel.threadCount(for: filter)
                    Button {
                        viewModel.selectedFilter = filter
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            Text(MacL10n.string(filter.titleKey, locale: locale))
                                .font(.ghLabel)
                            Text("\(count)")
                                .font(.ghMicro)
                        }
                        .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s1)
                        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                        )
                    }
                    .buttonStyle(.plain)
                }
                Spacer()
            }

            let threads = viewModel.filteredThreads
            if threads.isEmpty {
                Text(MacL10n.string("mac.project.threads.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .padding(.vertical, GuildTokens.Spacing.s2)
            } else {
                VStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(threads) { thread in
                        projectThreadRow(thread)
                    }
                }
            }
        }
        .guildCardStyle()
    }

    private func projectThreadRow(_ thread: ThreadRecord) -> some View {
        let isPrivate = thread.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName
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
                    }

                    HStack(spacing: GuildTokens.Spacing.s2) {
                        if !thread.branch.isEmpty {
                            Text(thread.branch)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextMuted)
                        }
                        if thread.unread > 0 {
                            GuildStatusBadge(
                                MacL10n.string("mac.home.unreadCount", locale: locale, args: [String(thread.unread)]),
                                tone: .info
                            )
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
        }
        .buttonStyle(.plain)
    }

    // MARK: - Active Branch Locks

    private var branchLocksSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.lock.swiftUIImage
                    .foregroundStyle(Color.ghStatusWarning)
                Text(MacL10n.string("mac.project.locks.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
            }

            let locks = viewModel.activeBranchLocks
            if locks.isEmpty {
                Text(MacL10n.string("mac.project.locks.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(locks) { lock in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                            Text(lock.resource)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextPrimary)
                                .lineLimit(1)
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                if !lock.holderMemberName.isEmpty {
                                    Text(lock.holderMemberName)
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                }
                                Text(MacL10n.string("mac.project.locks.fencing", locale: locale, args: [String(lock.fencingToken)]))
                                    .font(.ghMicro)
                                    .foregroundStyle(Color.ghTextMuted)
                            }
                        }
                        Spacer()
                        GuildStatusBadge(
                            MacL10n.string(lock.expired ? "mac.project.locks.expired" : "mac.project.locks.held", locale: locale),
                            tone: lock.expired ? .critical : .warning,
                            icon: .lock
                        )
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: - Recent Build Jobs

    private var recentBuildsSection: some View {
        let jobs = viewModel.recentBuildJobs(locale: locale)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.buildQueue.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("mac.project.recentBuilds.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button {
                    onNavigate(.buildWorkspace(jobID: nil))
                } label: {
                    Text(MacL10n.string("project.overview.builds", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghBrandPrimary)
                }
                .buttonStyle(.plain)
            }

            if jobs.isEmpty {
                Text(MacL10n.string("mac.project.recentBuilds.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(jobs) { row in
                    HomeBuildJobRowView(
                        row: row,
                        locale: locale,
                        onOpenJob: { onNavigate(.buildWorkspace(jobID: row.id)) }
                    )
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: - Recent Pull Requests

    private var recentPullRequestsSection: some View {
        let prs = viewModel.recentPullRequests
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.checkCircle.swiftUIImage
                    .foregroundStyle(Color.ghStatusSuccess)
                Text(MacL10n.string("mac.project.recentPRs.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
            }

            if prs.isEmpty {
                Text(MacL10n.string("mac.project.recentPRs.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(prs) { pr in
                    Button {
                        onNavigate(.thread(threadID: pr.threadID, scrollToSeq: nil))
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                                Text(pr.target.isEmpty ? pr.id : pr.target)
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                    .lineLimit(1)
                                if !pr.result.isEmpty {
                                    Text(pr.result)
                                        .font(.ghCaption)
                                        .foregroundStyle(Color.ghTextSecondary)
                                        .lineLimit(1)
                                }
                            }
                            Spacer()
                            GuildStatusBadge(
                                pr.state.replacingOccurrences(of: "SIDE_EFFECT_STATE_", with: "").lowercased(),
                                tone: pr.state == Guildhall_V1_SideEffectState.confirmed.protoEnumName ? .success : .info
                            )
                        }
                        .padding(GuildTokens.Spacing.s2)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: - Semantic Role Chip using generated role color tokens

    private func rolePillView(label: String, roleKey: String) -> some View {
        let colors: (fg: Color, bg: Color, border: Color) = switch roleKey {
        case "owner", "super_admin":
            (.ghChipRoleSuperAdminText, .ghChipRoleSuperAdminBg, .ghChipRoleSuperAdminBorder)
        case "admin":
            (.ghChipRoleAdminText, .ghChipRoleAdminBg, .ghChipRoleAdminBorder)
        case "lead", "dept_lead":
            (.ghChipRoleLeadText, .ghChipRoleLeadBg, .ghChipRoleLeadBorder)
        case "developer":
            (.ghChipRoleDeveloperText, .ghChipRoleDeveloperBg, .ghChipRoleDeveloperBorder)
        case "builder":
            (.ghChipRoleBuilderText, .ghChipRoleBuilderBg, .ghChipRoleBuilderBorder)
        case "executive":
            (.ghChipRoleExecutiveText, .ghChipRoleExecutiveBg, .ghChipRoleExecutiveBorder)
        case "release_manager":
            (.ghChipRoleReleaseManagerText, .ghChipRoleReleaseManagerBg, .ghChipRoleReleaseManagerBorder)
        default:
            (.ghChipNeutralText, .ghChipNeutralBg, .ghChipNeutralBorder)
        }

        return HStack(spacing: GuildTokens.Spacing.s1) {
            GuildIcon.roles.swiftUIImage
                .font(.ghMicro)
            Text(label)
                .font(.ghMicro)
        }
        .foregroundStyle(colors.fg)
        .padding(.horizontal, GuildTokens.Spacing.s2)
        .padding(.vertical, GuildTokens.Spacing.s1)
        .background(colors.bg)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous)
                .strokeBorder(colors.border, lineWidth: 1)
        )
    }
}
