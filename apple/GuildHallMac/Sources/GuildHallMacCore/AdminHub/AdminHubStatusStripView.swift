// GuildHallMacCore — Always-visible P18 Status Strip, In-Page ⌘F Search Panel, and Mandatory
// Tab State views (Empty, Loading Skeleton >150 ms, Error with Retry + Copy details, Read-only badge).
// Spec: WP-187 steps 2, 8, 9; V6-13 (neutral "8 GB baseline" profile chip).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

/// Always-visible P18 Status Strip rendered above ALL 5 tabs (WP-187 step 2).
/// Tapping any item navigates straight to the tab that explains it!
public struct AdminHubStatusStripView: View {
    public let snapshot: AdminStatusStripSnapshot
    public let locale: GuildLocale
    public let onSelectTab: (AdminHubTab) -> Void

    public init(
        snapshot: AdminStatusStripSnapshot,
        locale: GuildLocale,
        onSelectTab: @escaping (AdminHubTab) -> Void
    ) {
        self.snapshot = snapshot
        self.locale = locale
        self.onSelectTab = onSelectTab
    }

    public var body: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                // 1. Profile chip — ALWAYS neutral tone (never warning colour on 8 GB baseline!)
                stripButton(tab: .health) {
                    GuildStatusBadge(snapshot.profileLabel, tone: snapshot.profileTone, icon: .hubStatus)
                }

                // 2. Memory pressure
                stripButton(tab: .health) {
                    GuildStatusBadge(snapshot.memoryPressureLabel, tone: snapshot.memoryPressureTone, icon: .hubStatus)
                }

                // 3. Disk used % + class
                stripButton(tab: .storage) {
                    GuildStatusBadge(snapshot.diskLabel, tone: snapshot.diskTone, icon: .backup)
                }

                // 4. UPS state
                stripButton(tab: .health) {
                    GuildStatusBadge(snapshot.upsLabel, tone: snapshot.upsTone, icon: .upsBattery)
                }

                // 5. Active alerts count by severity
                stripButton(tab: .health) {
                    if snapshot.totalActiveAlerts == 0 {
                        GuildStatusBadge(
                            MacL10n.string("admin.strip.noAlerts", locale: locale),
                            tone: .success,
                            icon: .checkCircle
                        )
                    } else {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            if snapshot.criticalAlerts > 0 {
                                GuildStatusBadge(
                                    "\(MacL10n.string("admin.alerts.severity.critical", locale: locale)) \(snapshot.criticalAlerts)",
                                    tone: .critical,
                                    icon: .alertCritical
                                )
                            }
                            if snapshot.warningAlerts > 0 {
                                GuildStatusBadge(
                                    "\(MacL10n.string("admin.alerts.severity.warning", locale: locale)) \(snapshot.warningAlerts)",
                                    tone: .warning,
                                    icon: .alertWarning
                                )
                            }
                            if snapshot.infoAlerts > 0 {
                                GuildStatusBadge(
                                    "\(MacL10n.string("admin.alerts.severity.info", locale: locale)) \(snapshot.infoAlerts)",
                                    tone: .info,
                                    icon: .alertInfo
                                )
                            }
                        }
                    }
                }

                // 6. On-duty person OR warning "No on-duty roster"
                stripButton(tab: .health) {
                    GuildStatusBadge(
                        snapshot.onDutyLabel,
                        tone: snapshot.onDutyIsMissingRoster ? .warning : .info,
                        icon: .onDuty
                    )
                }
            }
            .padding(.horizontal, GuildTokens.Spacing.s3)
            .padding(.vertical, GuildTokens.Spacing.s2)
        }
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
        )
    }

    private func stripButton<Content: View>(tab: AdminHubTab, @ViewBuilder content: () -> Content) -> some View {
        Button {
            onSelectTab(tab)
        } label: {
            content()
        }
        .buttonStyle(.plain)
    }
}

/// P18 In-page Search (`⌘F`) bar and grouped cross-tab results (WP-187 step 8).
public struct AdminHubSearchBarView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale
    @FocusState private var isFieldFocused: Bool

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.search.swiftUIImage
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextSecondary)

                TextField(
                    MacL10n.string("mac.admin.search.placeholder", locale: locale),
                    text: $viewModel.searchQuery
                )
                .textFieldStyle(.plain)
                .font(.ghBodyCompact)
                .focused($isFieldFocused)
                .onSubmit {
                    _ = viewModel.jumpToFirstSearchResult(locale: locale)
                }

                if !viewModel.searchQuery.isEmpty {
                    Button {
                        viewModel.searchQuery = ""
                    } label: {
                        Text(MacL10n.string("common.close", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .buttonStyle(.plain)
                }

                Text("⌘F")
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextMuted)
                    .padding(.horizontal, GuildTokens.Spacing.s2)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }
            .padding(.horizontal, GuildTokens.Spacing.s3)
            .padding(.vertical, GuildTokens.Spacing.s2)
            .background(Color.ghSurfacePrimary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                    .strokeBorder(isFieldFocused ? Color.ghBorderFocus : Color.ghBorderDefault, lineWidth: 1)
            )
            .onChange(of: viewModel.isSearchBarPresented) { _, presented in
                if presented {
                    isFieldFocused = true
                }
            }

            if !viewModel.searchQuery.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                let groups = viewModel.searchResultsGrouped(locale: locale)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    if groups.isEmpty {
                        Text(MacL10n.string("admin.p18.searchEmpty", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                            .padding(GuildTokens.Spacing.s2)
                    } else {
                        ForEach(groups) { group in
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                HStack(spacing: GuildTokens.Spacing.s2) {
                                    Text(MacL10n.string(group.tab.titleKey, locale: locale))
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    GuildStatusBadge("\(group.items.count)", tone: .neutral)
                                    if group.isStillLoading {
                                        GuildStatusBadge(
                                            MacL10n.string("mac.admin.search.stillLoading", locale: locale),
                                            tone: .info
                                        )
                                    }
                                }
                                ForEach(group.items) { hit in
                                    Button {
                                        viewModel.selectSearchResult(hit)
                                    } label: {
                                        HStack(spacing: GuildTokens.Spacing.s2) {
                                            Text(hit.title)
                                                .font(.ghBodyCompact)
                                                .foregroundStyle(Color.ghTextPrimary)
                                            if !hit.subtitle.isEmpty {
                                                Text(hit.subtitle)
                                                    .font(.ghCaption)
                                                    .foregroundStyle(Color.ghTextSecondary)
                                                    .lineLimit(1)
                                            }
                                            Spacer()
                                            GuildStatusBadge(hit.badge, tone: .neutral)
                                        }
                                        .padding(.horizontal, GuildTokens.Spacing.s2)
                                        .padding(.vertical, GuildTokens.Spacing.s1)
                                        .background(Color.ghSurfaceSecondary)
                                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                                    }
                                    .buttonStyle(.plain)
                                }
                            }
                        }
                    }
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghSurfaceElevated)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )
            }
        }
    }
}

/// Shared skeleton rows rendered whenever a tab load exceeds 150 ms (never blank!).
public struct AdminTabLoadingSkeletonView: View {
    public let rowCount: Int
    public let locale: GuildLocale

    public init(rowCount: Int = 4, locale: GuildLocale) {
        self.rowCount = rowCount
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                ProgressView().controlSize(.small)
                Text(MacL10n.string("common.loading", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            ForEach(0..<rowCount, id: \.self) { _ in
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous)
                        .fill(Color.ghSurfaceSecondary)
                        .frame(width: 220, height: 14)
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous)
                        .fill(Color.ghSurfaceSecondary)
                        .frame(maxWidth: .infinity, minHeight: 12, maxHeight: 12)
                }
                .guildCardStyle()
            }
        }
    }
}

/// Shared P18 tab error banner: `"Could not load {section}: {reason}"` with Retry + Copy details (WP-187 step 9).
public struct AdminTabErrorCardView: View {
    public let message: String
    public let details: String
    public let locale: GuildLocale
    public let onRetry: () -> Void
    @State private var copied: Bool = false

    public init(
        message: String,
        details: String,
        locale: GuildLocale,
        onRetry: @escaping () -> Void
    ) {
        self.message = message
        self.details = details
        self.locale = locale
        self.onRetry = onRetry
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.alertCritical.swiftUIImage
                    .foregroundStyle(Color.ghStatusCritical)
                Text(message)
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghStatusCritical)
                Spacer()
            }
            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("common.retry", locale: locale), action: onRetry)
                Button(MacL10n.string(copied ? "common.copied" : "common.copyDetails", locale: locale)) {
                    #if canImport(AppKit)
                    NSPasteboard.general.clearContents()
                    NSPasteboard.general.setString(details, forType: .string)
                    #endif
                    copied = true
                }
            }
        }
        .padding(GuildTokens.Spacing.s4)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color.ghStatusCriticalTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
        )
    }
}
