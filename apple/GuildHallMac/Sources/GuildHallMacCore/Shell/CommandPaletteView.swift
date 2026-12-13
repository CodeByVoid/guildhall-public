// GuildHallMacCore — Enhanced ⌘K Command Palette overlay (P16, Dev Plan §7.4, WP-140, WP-144).
// Searches threads, messages, projects, backlog items, role-visible routes, and quick actions
// in both en and zh-Hans with keyboard ↑/↓/↵ navigation, category filters, and Private badges.

import GuildKitDesign
import GuildKitL10n
import SwiftUI

public struct CommandPaletteView: View {
    @Bindable public var coordinator: WorkspaceCoordinator
    public let window: WindowSessionModel

    @State private var selectedIndex: Int = 0
    @State private var selectedCategory: CommandPaletteItem.Category?
    @FocusState private var isSearchFocused: Bool

    public init(coordinator: WorkspaceCoordinator, window: WindowSessionModel) {
        self.coordinator = coordinator
        self.window = window
    }

    public var body: some View {
        let locale = coordinator.locale
        let results = coordinator.commandPaletteResults(
            query: coordinator.commandPaletteQuery,
            category: selectedCategory,
            locale: locale
        )

        ZStack {
            Color.ghSurfaceScrim
                .ignoresSafeArea()
                .onTapGesture {
                    window.isCommandPalettePresented = false
                }

            VStack(spacing: GuildTokens.Spacing.s0) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.search.swiftUIImage
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextSecondary)
                    TextField(
                        MacL10n.string("mac.search.placeholder", locale: locale),
                        text: $coordinator.commandPaletteQuery
                    )
                    .textFieldStyle(.plain)
                    .font(.ghBody)
                    .foregroundStyle(Color.ghTextPrimary)
                    .focused($isSearchFocused)
                    .accessibilityLabel(MacL10n.string("mac.shell.commandPalette", locale: locale))
                    .accessibilityIdentifier("commandPalette.searchField")
                    .onSubmit {
                        if results.indices.contains(selectedIndex) {
                            let item = results[selectedIndex]
                            Task { await coordinator.executeCommandPaletteItem(item, in: window) }
                        }
                    }

                    Text("⌘K")
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s2)
                        .padding(.vertical, GuildTokens.Spacing.s1)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
                .padding(GuildTokens.Spacing.s4)

                // Category filter chips
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        categoryChip(title: MacL10n.string("mac.search.kind.all", locale: locale), isSelected: selectedCategory == nil) {
                            selectedCategory = nil
                            selectedIndex = 0
                        }
                        ForEach(CommandPaletteItem.Category.allCases) { cat in
                            categoryChip(
                                title: categoryLabel(cat, locale: locale),
                                isSelected: selectedCategory == cat
                            ) {
                                selectedCategory = cat
                                selectedIndex = 0
                            }
                        }
                    }
                    .padding(.horizontal, GuildTokens.Spacing.s4)
                    .padding(.bottom, GuildTokens.Spacing.s2)
                }

                Divider()

                if results.isEmpty {
                    VStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.search.swiftUIImage
                            .font(.ghTitle)
                            .foregroundStyle(Color.ghTextMuted)
                        Text(MacL10n.string("search.empty", locale: locale, args: [coordinator.commandPaletteQuery]))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .frame(maxWidth: .infinity, minHeight: 160)
                    .padding(GuildTokens.Spacing.s4)
                } else {
                    ScrollViewReader { proxy in
                        ScrollView {
                            LazyVStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                ForEach(Array(results.enumerated()), id: \.element.id) { index, item in
                                    paletteRow(item: item, isSelected: index == selectedIndex, locale: locale)
                                        .id(item.id)
                                }
                            }
                            .padding(GuildTokens.Spacing.s2)
                        }
                        .frame(maxHeight: 380)
                        .onChange(of: selectedIndex) { _, nextIdx in
                            if results.indices.contains(nextIdx) {
                                proxy.scrollTo(results[nextIdx].id, anchor: .center)
                            }
                        }
                    }
                }

                Divider()

                HStack {
                    Text(MacL10n.string("mac.shell.palette.keyboardHint", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Spacer()
                    Button(MacL10n.string("mac.shell.palette.openFullSearch", locale: locale)) {
                        window.isCommandPalettePresented = false
                        Task { await coordinator.navigate(window, to: .search) }
                    }
                    .buttonStyle(.plain)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghBrandPrimary)

                    Button(MacL10n.string("common.close", locale: locale)) {
                        window.isCommandPalettePresented = false
                    }
                    .buttonStyle(.plain)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                }
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
            }
            .background(Color.ghSurfaceElevated)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.modal, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.modal, style: .continuous)
                    .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
            )
            .frame(maxWidth: 620)
            .padding(GuildTokens.Spacing.s6)
        }
        .onAppear {
            selectedIndex = 0
            selectedCategory = nil
            isSearchFocused = true
        }
        .onChange(of: coordinator.commandPaletteQuery) { _, _ in
            selectedIndex = 0
        }
        .onKeyPress(.upArrow) {
            guard !results.isEmpty else { return .handled }
            selectedIndex = selectedIndex > 0 ? selectedIndex - 1 : results.count - 1
            return .handled
        }
        .onKeyPress(.downArrow) {
            guard !results.isEmpty else { return .handled }
            selectedIndex = (selectedIndex + 1) % results.count
            return .handled
        }
        .onKeyPress(.return) {
            guard results.indices.contains(selectedIndex) else { return .ignored }
            let item = results[selectedIndex]
            Task { await coordinator.executeCommandPaletteItem(item, in: window) }
            return .handled
        }
        .onExitCommand {
            window.isCommandPalettePresented = false
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("commandPalette.overlay")
    }

    private func categoryChip(title: String, isSelected: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Text(title)
                .font(.ghMicro)
                .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                .padding(.horizontal, GuildTokens.Spacing.s2)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous)
                        .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                )
        }
        .buttonStyle(.plain)
    }

    private func paletteRow(item: CommandPaletteItem, isSelected: Bool, locale: GuildLocale) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            item.icon.swiftUIImage
                .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                .frame(width: 20)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s0) {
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
            }

            Spacer()

            GuildStatusBadge(categoryLabel(item.category, locale: locale), tone: .neutral)
        }
        .padding(.horizontal, GuildTokens.Spacing.s3)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(isSelected ? Color.ghBrandPrimaryTint : Color.clear)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
        .contentShape(Rectangle())
        .onTapGesture {
            Task { await coordinator.executeCommandPaletteItem(item, in: window) }
        }
    }

    private func categoryLabel(_ category: CommandPaletteItem.Category, locale: GuildLocale) -> String {
        switch category {
        case .route: return MacL10n.string("mac.shell.palette.routes", locale: locale)
        case .project: return MacL10n.string("mac.shell.palette.projects", locale: locale)
        case .thread: return MacL10n.string("mac.shell.palette.threads", locale: locale)
        case .message: return MacL10n.string("mac.shell.palette.messages", locale: locale)
        case .backlogItem: return MacL10n.string("mac.shell.palette.backlog", locale: locale)
        case .action: return MacL10n.string("mac.shell.palette.actions", locale: locale)
        }
    }
}
