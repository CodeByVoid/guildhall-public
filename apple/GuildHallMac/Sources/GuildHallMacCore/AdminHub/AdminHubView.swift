// GuildHallMacCore — P18 Admin · Hub and operations 5-tab shell view (WP-145 + WP-187).
// Hosts the always-visible Status Strip, ⌘F In-page Search, read-only banner for non-admins,
// the 5 tabs in exact V6 order, and per-tab loading/error/empty/content switching.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct AdminHubView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale
    public let slots: AdminHubSlotOverrides
    public let onSelectTabRoute: ((AdminHubTab) -> Void)?

    public init(
        viewModel: AdminHubViewModel,
        locale: GuildLocale,
        slots: AdminHubSlotOverrides = AdminHubSlotOverrides(),
        onSelectTabRoute: ((AdminHubTab) -> Void)? = nil
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.slots = slots
        self.onSelectTabRoute = onSelectTabRoute
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar

            // Always-visible Status Strip across ALL 5 tabs (WP-187 step 2).
            AdminHubStatusStripView(
                snapshot: viewModel.statusStripSnapshot(locale: locale),
                locale: locale,
                onSelectTab: { tab in
                    selectTab(tab)
                }
            )

            // In-page Search (`⌘F`, WP-187 step 8).
            AdminHubSearchBarView(viewModel: viewModel, locale: locale)

            if viewModel.isReadOnly {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.lock.swiftUIImage
                        .foregroundStyle(Color.ghTextSecondary)
                    Text(MacL10n.string(
                        "admin.readOnly",
                        locale: locale,
                        args: [viewModel.readOnlyTooltip(locale: locale)]
                    ))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                }
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }

            if let actionError = viewModel.actionError {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertCritical.swiftUIImage
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(actionError)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghStatusCritical)
                    Spacer()
                    Button(MacL10n.string("common.close", locale: locale)) {
                        viewModel.actionError = nil
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(MacL10n.string("common.close", locale: locale))
                    .accessibilityIdentifier("p18.errorBanner.close")
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusCriticalTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }

            // 5 V6 Tabs in exact required order.
            tabBar

            // Active tab content with mandatory Loading (>150 ms skeleton) / Error / Content handling.
            ScrollView {
                tabBody(for: viewModel.selectedTab)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("page.p18.adminHub")
        .background(
            Button("") {
                viewModel.activateSearch()
            }
            .keyboardShortcut("f", modifiers: [.command])
            .hidden()
        )
        .task {
            await viewModel.loadAllTabs(locale: locale)
        }
    }

    private var headerBar: some View {
        HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("admin.p18.title", locale: locale))
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghTextPrimary)
            Spacer()
            Button {
                Task { await viewModel.loadTab(viewModel.selectedTab, locale: locale) }
            } label: {
                Text(MacL10n.string("common.refresh", locale: locale))
                    .font(.ghLabel)
            }
            .disabled(viewModel.tabStates[viewModel.selectedTab]?.isLoading == true)
        }
    }

    private var tabBar: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(AdminHubTab.allCases) { tab in
                    let isSelected = tab == viewModel.selectedTab
                    Button {
                        selectTab(tab)
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            tab.icon.swiftUIImage
                                .font(.ghCaption)
                            Text(MacL10n.string(tab.titleKey, locale: locale))
                                .font(.ghLabel)
                            if viewModel.tabStates[tab]?.isLoading == true {
                                ProgressView().controlSize(.mini)
                            }
                        }
                        .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                        )
                    }
                    .buttonStyle(.plain)
                    .accessibilityLabel(MacL10n.string(tab.titleKey, locale: locale))
                    .accessibilityIdentifier("p18.tab.\(tab.rawValue)")
                }
            }
        }
    }

    @ViewBuilder
    private func tabBody(for tab: AdminHubTab) -> some View {
        let state = viewModel.tabStates[tab] ?? .idle
        switch state {
        case .loading(let showSkeleton):
            if showSkeleton {
                AdminTabLoadingSkeletonView(locale: locale)
            } else {
                AdminTabLoadingSkeletonView(rowCount: 2, locale: locale)
            }
        case .error(_, _, let details):
            AdminTabErrorCardView(
                message: viewModel.formattedErrorMessage(for: tab, locale: locale) ?? "",
                details: details,
                locale: locale,
                onRetry: {
                    Task { await viewModel.loadTab(tab, locale: locale) }
                }
            )
        case .idle, .loaded:
            switch tab {
            case .health:
                AdminHealthTabView(viewModel: viewModel, locale: locale)
            case .queue:
                AdminQueueTabView(viewModel: viewModel, locale: locale, slots: slots)
            case .storage:
                AdminStorageTabView(viewModel: viewModel, locale: locale, slots: slots)
            case .walls:
                AdminWallsTabView(viewModel: viewModel, locale: locale, slots: slots)
            case .diagnostics:
                AdminDiagnosticsTabView(viewModel: viewModel, locale: locale)
            }
        }
    }

    private func selectTab(_ tab: AdminHubTab) {
        viewModel.selectTab(tab)
        onSelectTabRoute?(tab)
    }
}
