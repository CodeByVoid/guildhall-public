// GuildHallMacCore — P12 Runs history SwiftUI view: multi-axis filter toolbar (search, project,
// kind, state, route, initiator), paginated history table, signing badges, and click-through
// navigation to P07 Run detail and P08 Build workspace.
// Spec: Dev Plan §4.7, §7.4, §14.1, §22 WP-143; Master Plan R17, R22, R42, R45.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct RunsHistoryView: View {
    @Bindable public var viewModel: RunsHistoryViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: RunsHistoryViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        let pageData = viewModel.paginatedRows(locale: locale)
        return ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                headerSection(totalMatches: pageData.totalCount)
                filterToolbarSection

                if let err = viewModel.errorMessage {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertCritical.swiftUIImage
                            .foregroundStyle(Color.ghStatusCritical)
                        Text(err)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghStatusCritical)
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghStatusCriticalTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                            .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
                    )
                }

                if pageData.rows.isEmpty {
                    GuildEmptyStateView(
                        icon: .runs,
                        title: MacL10n.string("page.p12.title", locale: locale),
                        detail: MacL10n.string("runs.history.empty", locale: locale)
                    )
                    .guildCardStyle()
                } else {
                    historyTableCard(rows: pageData.rows)
                    paginationBar(page: pageData.page, totalPages: pageData.totalPages)
                }
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.load()
        }
    }

    // MARK: - Header

    private func headerSection(totalMatches: Int) -> some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("page.p12.title", locale: locale))
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghTextPrimary)
                    GuildStatusBadge(
                        MacL10n.string("mac.builds.history.resultsCount", locale: locale, args: [String(totalMatches)]),
                        tone: .info
                    )
                }
                Text(MacL10n.string("mac.builds.history.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            Button {
                onNavigate(.buildWorkspace(jobID: nil))
            } label: {
                HStack(spacing: GuildTokens.Spacing.s1) {
                    GuildIcon.buildQueue.swiftUIImage
                        .font(.ghCaption)
                    Text(MacL10n.string("page.p08.title", locale: locale))
                        .font(.ghLabel)
                }
                .foregroundStyle(Color.ghBrandPrimary)
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghBrandPrimaryTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                        .strokeBorder(Color.ghBrandPrimaryBorder, lineWidth: 1)
                )
            }
            .buttonStyle(.plain)

            Button {
                Task { await viewModel.load() }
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

    // MARK: - Multi-Axis Filter Toolbar

    private var filterToolbarSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.search.swiftUIImage
                    .foregroundStyle(Color.ghTextMuted)
                TextField(
                    MacL10n.string("mac.builds.history.searchPlaceholder", locale: locale),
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

            HStack(spacing: GuildTokens.Spacing.s3) {
                Picker("", selection: $viewModel.selectedProjectID) {
                    Text(MacL10n.string("mac.builds.history.filter.allProjects", locale: locale))
                        .tag(Optional<String>.none)
                    ForEach(viewModel.availableProjects, id: \.id) { proj in
                        Text(proj.name).tag(Optional<String>.some(proj.id))
                    }
                }
                .frame(maxWidth: 180)

                Picker("", selection: $viewModel.selectedKind) {
                    Text(MacL10n.string("mac.builds.history.filter.allKinds", locale: locale))
                        .tag(Optional<String>.none)
                    ForEach(viewModel.availableKinds, id: \.self) { kind in
                        Text(kind.replacingOccurrences(of: "_", with: " ")).tag(Optional<String>.some(kind))
                    }
                }
                .frame(maxWidth: 160)

                Picker("", selection: $viewModel.selectedState) {
                    Text(MacL10n.string("mac.builds.history.filter.allStates", locale: locale))
                        .tag(Optional<String>.none)
                    ForEach(viewModel.availableStates, id: \.self) { st in
                        Text(viewModel.stateDisplayLabel(forNormalizedState: st, locale: locale))
                            .tag(Optional<String>.some(st))
                    }
                }
                .frame(maxWidth: 150)

                Picker("", selection: $viewModel.selectedRoute) {
                    Text(MacL10n.string("mac.builds.history.filter.allRoutes", locale: locale))
                        .tag(Optional<BuildRouteFilter>.none)
                    ForEach(BuildRouteFilter.allCases) { route in
                        Text(MacL10n.string(route.titleKey, locale: locale))
                            .tag(Optional<BuildRouteFilter>.some(route))
                    }
                }
                .frame(maxWidth: 165)

                Picker("", selection: $viewModel.selectedInitiatorID) {
                    Text(MacL10n.string("mac.builds.history.filter.allInitiators", locale: locale))
                        .tag(Optional<String>.none)
                    ForEach(viewModel.availableInitiators, id: \.self) { member in
                        Text(member).tag(Optional<String>.some(member))
                    }
                }
                .frame(maxWidth: 165)

                Spacer()

                if viewModel.hasActiveFilters {
                    Button {
                        viewModel.clearFilters()
                    } label: {
                        Text(MacL10n.string("mac.builds.history.clearFilters", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                    .buttonStyle(.plain)
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: - History Table

    private func historyTableCard(rows: [RunsHistoryRowModel]) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
            HStack(spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.builds.history.col.item", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(minWidth: 220, maxWidth: .infinity, alignment: .leading)
                Text(MacL10n.string("mac.builds.history.col.project", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 110, alignment: .leading)
                Text(MacL10n.string("mac.builds.history.col.kind", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 100, alignment: .leading)
                Text(MacL10n.string("mac.builds.history.col.state", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 110, alignment: .leading)
                Text(MacL10n.string("mac.builds.history.col.route", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 145, alignment: .leading)
                Text(MacL10n.string("mac.builds.history.col.initiator", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 95, alignment: .leading)
                Text(MacL10n.string("mac.builds.history.col.duration", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 75, alignment: .trailing)
            }
            .padding(.horizontal, GuildTokens.Spacing.s4)
            .padding(.vertical, GuildTokens.Spacing.s2)
            .background(Color.ghSurfaceSecondary)

            Divider()

            LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
                ForEach(rows) { row in
                    historyRowView(row)
                    if row.id != rows.last?.id {
                        Divider()
                    }
                }
            }
        }
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
        )
    }

    private func historyRowView(_ row: RunsHistoryRowModel) -> some View {
        Button {
            onNavigate(row.primaryRoute)
        } label: {
            HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(row.title)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(1)
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Text(row.summary)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                            .lineLimit(1)
                        if let winLabel = row.signing?.windowsProviderLabel, let tone = row.signing?.windowsBadgeTone {
                            GuildStatusBadge(winLabel, tone: tone, icon: .alertWarning)
                        } else if let signedLine = row.signing?.signedWithLine {
                            GuildStatusBadge(signedLine, tone: .success, icon: .signing)
                        }
                    }
                }
                .frame(minWidth: 220, maxWidth: .infinity, alignment: .leading)

                Text(row.projectName)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)
                    .lineLimit(1)
                    .frame(width: 110, alignment: .leading)

                GuildStatusBadge(row.kindLabel, tone: .neutral)
                    .frame(width: 100, alignment: .leading)

                GuildStatusBadge(row.stateLabel, tone: row.stateTone, icon: row.stateIcon)
                    .frame(width: 110, alignment: .leading)

                GuildStatusBadge(row.routeLabel, tone: row.routeTone, icon: row.routeIcon)
                    .frame(width: 145, alignment: .leading)

                Text(row.initiatorID.isEmpty ? "—" : row.initiatorID)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    .lineLimit(1)
                    .frame(width: 95, alignment: .leading)

                Text(row.durationText)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
                    .frame(width: 75, alignment: .trailing)
            }
            .padding(.horizontal, GuildTokens.Spacing.s4)
            .padding(.vertical, GuildTokens.Spacing.s3)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    // MARK: - Pagination Bar

    private func paginationBar(page: Int, totalPages: Int) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string(
                "mac.builds.history.pageIndicator",
                locale: locale,
                args: [String(page), String(totalPages)]
            ))
            .font(.ghCaption)
            .foregroundStyle(Color.ghTextSecondary)

            Spacer()

            if !viewModel.nextPageToken.isEmpty {
                Button {
                    Task { await viewModel.loadMoreFromHub() }
                } label: {
                    Text(MacL10n.string("mac.builds.history.loadMore", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandPrimary)
                }
                .buttonStyle(.plain)
                .disabled(viewModel.isLoadingMore)
            }

            Button {
                viewModel.goToPreviousPage()
            } label: {
                Text(MacL10n.string("mac.builds.history.previousPage", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(page > 1 ? Color.ghTextPrimary : Color.ghTextMuted)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(Color.ghSurfacePrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                            .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                    )
            }
            .buttonStyle(.plain)
            .disabled(page <= 1)

            Button {
                viewModel.goToNextPage(totalPages: totalPages)
            } label: {
                Text(MacL10n.string("mac.builds.history.nextPage", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(page < totalPages ? Color.ghTextPrimary : Color.ghTextMuted)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(Color.ghSurfacePrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                            .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                    )
            }
            .buttonStyle(.plain)
            .disabled(page >= totalPages)
        }
    }
}
