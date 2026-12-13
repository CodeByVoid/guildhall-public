// GuildHallMacCore — P03 Projects view: searchable & filterable grid/list of projects grouped by
// department with repository info, active thread counts, open build/PR badges, and quick nav to P04/P06.
// Spec: Dev Plan §7.4, §14.1, §22 WP-141; Master Plan 19.3.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct ProjectsView: View {
    @Bindable public var viewModel: ProjectsViewModel
    public let locale: GuildLocale
    public let onOpenProject: (String) -> Void
    public let onNewThread: (String) -> Void
    public let onOpenBoard: (String) -> Void

    public init(
        viewModel: ProjectsViewModel,
        locale: GuildLocale,
        onOpenProject: @escaping (String) -> Void,
        onNewThread: @escaping (String) -> Void,
        onOpenBoard: @escaping (String) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onOpenProject = onOpenProject
        self.onNewThread = onNewThread
        self.onOpenBoard = onOpenBoard
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                headerSection
                filterToolbarSection
                contentSection
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.refresh()
        }
    }

    // MARK: - Header

    private var headerSection: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p03.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.projects.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            Picker("", selection: $viewModel.layoutMode) {
                ForEach(ProjectsLayoutMode.allCases) { mode in
                    Text(MacL10n.string(mode.titleKey, locale: locale)).tag(mode)
                }
            }
            .pickerStyle(.segmented)
            .frame(maxWidth: 160)

            Button {
                Task { await viewModel.refresh() }
            } label: {
                Text(MacL10n.string("common.refresh", locale: locale))
                    .font(.ghLabel)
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
        }
    }

    // MARK: - Search & Filter Bar

    private var filterToolbarSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s3) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.search.swiftUIImage
                        .foregroundStyle(Color.ghTextMuted)
                    TextField(
                        MacL10n.string("mac.projects.searchPlaceholder", locale: locale),
                        text: $viewModel.searchQuery
                    )
                    .textFieldStyle(.plain)
                    .font(.ghBodyCompact)
                }
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghSurfacePrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )

                if !viewModel.availableDepartments.isEmpty {
                    Picker("", selection: $viewModel.selectedDepartmentID) {
                        Text(MacL10n.string("mac.projects.filter.allDepartments", locale: locale))
                            .tag(Optional<String>.none)
                        ForEach(viewModel.availableDepartments, id: \.self) { dept in
                            Text(dept).tag(Optional<String>.some(dept))
                        }
                    }
                    .frame(maxWidth: 180)
                }

                if !viewModel.availableStages.isEmpty {
                    Picker("", selection: $viewModel.selectedStage) {
                        Text(MacL10n.string("mac.projects.filter.allStages", locale: locale))
                            .tag(Optional<String>.none)
                        ForEach(viewModel.availableStages, id: \.self) { stage in
                            Text(stage).tag(Optional<String>.some(stage))
                        }
                    }
                    .frame(maxWidth: 150)
                }

                Toggle(MacL10n.string("mac.projects.filter.hasActiveBuilds", locale: locale), isOn: $viewModel.onlyWithActiveBuilds)
                    .toggleStyle(.checkbox)
                    .font(.ghCaption)

                Toggle(MacL10n.string("mac.projects.groupByDepartment", locale: locale), isOn: $viewModel.groupByDepartment)
                    .toggleStyle(.checkbox)
                    .font(.ghCaption)
            }

            if viewModel.hasActiveFilters {
                HStack {
                    Button {
                        viewModel.clearFilters()
                    } label: {
                        Text(MacL10n.string("mac.projects.clearFilters", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                    .buttonStyle(.plain)
                    Spacer()
                }
            }
        }
    }

    // MARK: - Content Grid / List

    @ViewBuilder
    private var contentSection: some View {
        let groups = viewModel.groupedItems(locale: locale)
        if viewModel.appStore.projectStore.projects.isEmpty {
            GuildEmptyStateView(
                icon: .projects,
                title: MacL10n.string("projects.empty", locale: locale)
            )
        } else if groups.isEmpty {
            VStack(spacing: GuildTokens.Spacing.s3) {
                GuildEmptyStateView(
                    icon: .search,
                    title: MacL10n.string("mac.projects.noMatches", locale: locale)
                )
                Button {
                    viewModel.clearFilters()
                } label: {
                    Text(MacL10n.string("mac.projects.clearFilters", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandPrimary)
                }
                .buttonStyle(.plain)
            }
        } else {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                ForEach(groups) { group in
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                        if viewModel.groupByDepartment {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                Text(group.title)
                                    .font(.ghHeadline)
                                    .foregroundStyle(Color.ghTextPrimary)
                                GuildStatusBadge(String(group.items.count), tone: .neutral)
                            }
                        }

                        if viewModel.layoutMode == .grid {
                            LazyVGrid(
                                columns: [GridItem(.adaptive(minimum: 320, maximum: 480), spacing: GuildTokens.Spacing.s4)],
                                spacing: GuildTokens.Spacing.s4
                            ) {
                                ForEach(group.items) { item in
                                    projectCard(item)
                                }
                            }
                        } else {
                            VStack(spacing: GuildTokens.Spacing.s2) {
                                ForEach(group.items) { item in
                                    projectListRow(item)
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    private func projectCard(_ item: ProjectListItemModel) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                GuildIcon.projects.swiftUIImage
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghBrandPrimary)

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(item.project.name)
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(1)
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        if !item.project.stage.isEmpty {
                            GuildStatusBadge(item.project.stage, tone: .info)
                        }
                        if !item.project.defaultBackend.isEmpty {
                            GuildStatusBadge(item.project.defaultBackend, tone: .neutral, icon: .aiSparkle)
                        }
                    }
                }

                Spacer()
            }

            // Repo info
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.terminal.swiftUIImage
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                Text(repoSummary(for: item))
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
                    .lineLimit(1)
            }

            // Active thread, build, PR badges
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(
                    MacL10n.string("mac.projects.activeThreadsBadge", locale: locale, args: [String(item.activeThreadCount)]),
                    tone: item.activeThreadCount > 0 ? .info : .neutral,
                    icon: .thread
                )
                if item.openBuildCount > 0 {
                    GuildStatusBadge(
                        MacL10n.string("mac.projects.openBuildsBadge", locale: locale, args: [String(item.openBuildCount)]),
                        tone: .warning,
                        icon: .buildQueue
                    )
                }
                if item.openPRCount > 0 {
                    GuildStatusBadge(
                        MacL10n.string("mac.projects.openPRsBadge", locale: locale, args: [String(item.openPRCount)]),
                        tone: .success,
                        icon: .checkCircle
                    )
                }
                Spacer()
            }

            Divider()

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button {
                    onOpenProject(item.id)
                } label: {
                    Text(MacL10n.string("mac.projects.openOverview", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s1)
                        .background(Color.ghBrandPrimaryTint)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(Color.ghBrandPrimaryBorder, lineWidth: 1)
                        )
                }
                .buttonStyle(.plain)

                Button {
                    onNewThread(item.id)
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        GuildIcon.thread.swiftUIImage
                            .font(.ghMicro)
                        Text(MacL10n.string("mac.home.newThread", locale: locale))
                            .font(.ghLabel)
                    }
                    .foregroundStyle(Color.ghTextPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)

                Spacer()

                Button {
                    onOpenBoard(item.id)
                } label: {
                    GuildIcon.board.swiftUIImage
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .buttonStyle(.plain)
                .help(MacL10n.string("project.overview.board", locale: locale))
            }
        }
        .guildCardStyle()
    }

    private func projectListRow(_ item: ProjectListItemModel) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.projects.swiftUIImage
                .foregroundStyle(Color.ghBrandPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(item.project.name)
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    if !item.project.stage.isEmpty {
                        GuildStatusBadge(item.project.stage, tone: .info)
                    }
                    if !item.project.departmentID.isEmpty {
                        GuildStatusBadge(item.project.departmentID, tone: .neutral)
                    }
                }
                Text(repoSummary(for: item))
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            GuildStatusBadge(
                MacL10n.string("mac.projects.activeThreadsBadge", locale: locale, args: [String(item.activeThreadCount)]),
                tone: item.activeThreadCount > 0 ? .info : .neutral,
                icon: .thread
            )
            if item.openBuildCount > 0 {
                GuildStatusBadge(
                    MacL10n.string("mac.projects.openBuildsBadge", locale: locale, args: [String(item.openBuildCount)]),
                    tone: .warning,
                    icon: .buildQueue
                )
            }
            if item.openPRCount > 0 {
                GuildStatusBadge(
                    MacL10n.string("mac.projects.openPRsBadge", locale: locale, args: [String(item.openPRCount)]),
                    tone: .success,
                    icon: .checkCircle
                )
            }

            Button {
                onNewThread(item.id)
            } label: {
                Text(MacL10n.string("mac.home.newThread", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)

            Button {
                onOpenProject(item.id)
            } label: {
                Text(MacL10n.string("common.open", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghBrandPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(Color.ghBrandPrimaryTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
        }
        .guildCardStyle()
    }

    private func repoSummary(for item: ProjectListItemModel) -> String {
        if let primary = item.primaryRepository {
            if item.repositoryCount > 1 {
                let countText = MacL10n.string("mac.projects.reposCount", locale: locale, args: [String(item.repositoryCount)])
                return "\(primary) · \(countText)"
            }
            return primary
        }
        return MacL10n.string("mac.projects.noRepo", locale: locale)
    }
}
