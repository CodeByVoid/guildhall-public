// GuildHallMacCore — P16 Search Full-Page View:
// Searches across threads, messages, projects, backlog items, and commands/routes with
// project/kind/visibility filters, Private badge (caller's own private threads only),
// and keyboard navigation (↑ / ↓ / ↵).
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan D2.

import GuildKitDesign
import GuildKitL10n
import SwiftUI

public struct SearchView: View {
    @Bindable public var viewModel: SearchViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    @FocusState private var isQueryFocused: Bool

    public init(
        viewModel: SearchViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        let items = viewModel.results(locale: locale)

        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerSection
            searchBarAndFilters(resultCount: items.count)

            if items.isEmpty {
                GuildEmptyStateView(
                    icon: .search,
                    title: MacL10n.string("mac.search.emptyTitle", locale: locale),
                    detail: MacL10n.string("mac.search.emptyDetail", locale: locale)
                )
                .guildCardStyle()
            } else {
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                        ForEach(Array(items.enumerated()), id: \.element.id) { index, item in
                            resultRow(item: item, isSelected: index == viewModel.selectedIndex)
                                .onTapGesture {
                                    viewModel.selectedIndex = index
                                    onNavigate(item.route)
                                }
                        }
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .onAppear {
            isQueryFocused = true
        }
        .task(id: "\(viewModel.query)|\(viewModel.kindFilter.rawValue)|\(viewModel.selectedProjectID)") {
            await viewModel.executeSearch()
        }
        .onKeyPress(.upArrow) {
            viewModel.moveSelectionUp(locale: locale)
            return .handled
        }
        .onKeyPress(.downArrow) {
            viewModel.moveSelectionDown(locale: locale)
            return .handled
        }
        .onKeyPress(.return) {
            if let chosen = viewModel.selectedItem(locale: locale) {
                onNavigate(chosen.route)
                return .handled
            }
            return .ignored
        }
    }

    // MARK: - Header

    private var headerSection: some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.search.swiftUIImage
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghBrandPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p16.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.search.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
        }
    }

    // MARK: - Search Input & Filters

    private func searchBarAndFilters(resultCount: Int) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.search.swiftUIImage
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextSecondary)

                TextField(
                    MacL10n.string("mac.search.placeholder", locale: locale),
                    text: $viewModel.query
                )
                .textFieldStyle(.plain)
                .font(.ghBody)
                .foregroundStyle(Color.ghTextPrimary)
                .focused($isQueryFocused)
                .onSubmit {
                    if let chosen = viewModel.selectedItem(locale: locale) {
                        onNavigate(chosen.route)
                    }
                }

                if viewModel.isSearching {
                    ProgressView()
                        .controlSize(.small)
                }

                if !viewModel.query.isEmpty || viewModel.kindFilter != .all || viewModel.visibilityFilter != .all || !viewModel.selectedProjectID.isEmpty {
                    Button(MacL10n.string("mac.search.clearFilters", locale: locale)) {
                        viewModel.clearFilters()
                    }
                    .buttonStyle(.plain)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghBrandPrimary)
                }
            }
            .padding(GuildTokens.Spacing.s3)
            .background(Color.ghSurfacePrimary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
            )

            // Kind filter chips
            HStack(spacing: GuildTokens.Spacing.s2) {
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        ForEach(SearchKindFilter.allCases) { kind in
                            let selected = viewModel.kindFilter == kind
                            Button {
                                viewModel.kindFilter = kind
                            } label: {
                                Text(MacL10n.string(kind.titleKey, locale: locale))
                                    .font(.ghLabel)
                                    .foregroundStyle(selected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                                    .padding(.horizontal, GuildTokens.Spacing.s3)
                                    .padding(.vertical, GuildTokens.Spacing.s1)
                                    .background(selected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
                                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                    .overlay(
                                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                            .strokeBorder(selected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                                    )
                            }
                            .buttonStyle(.plain)
                        }
                    }
                }

                Spacer()

                Picker("", selection: $viewModel.selectedProjectID) {
                    Text(MacL10n.string("mac.search.projectFilter.all", locale: locale)).tag("")
                    ForEach(viewModel.availableProjects) { proj in
                        Text(proj.name).tag(proj.id)
                    }
                }
                .frame(width: 170)

                Picker("", selection: $viewModel.visibilityFilter) {
                    ForEach(SearchVisibilityFilter.allCases) { vis in
                        Text(MacL10n.string(vis.titleKey, locale: locale)).tag(vis)
                    }
                }
                .frame(width: 150)
            }

            HStack {
                Text(MacL10n.string("mac.search.resultsCount", locale: locale, args: [String(resultCount)]))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                Spacer()
                Text(MacL10n.string("mac.shell.palette.keyboardHint", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextMuted)
            }
        }
    }

    // MARK: - Result Row

    private func resultRow(item: SearchResultItem, isSelected: Bool) -> some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            item.icon.swiftUIImage
                .font(.ghHeadline)
                .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                .frame(width: 24)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(item.title)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(1)

                    if item.isPrivate {
                        GuildStatusBadge(
                            MacL10n.string("mac.search.privateBadge", locale: locale),
                            tone: .ai,
                            icon: .lock
                        )
                    }
                }

                if !item.subtitle.isEmpty {
                    Text(item.subtitle)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                        .lineLimit(1)
                }

                if !item.snippet.isEmpty {
                    Text(item.snippet)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                        .lineLimit(2)
                }
            }

            Spacer()

            GuildStatusBadge(MacL10n.string(item.kind.titleKey, locale: locale), tone: .neutral)
        }
        .padding(GuildTokens.Spacing.s3)
        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
        )
        .contentShape(Rectangle())
    }
}
