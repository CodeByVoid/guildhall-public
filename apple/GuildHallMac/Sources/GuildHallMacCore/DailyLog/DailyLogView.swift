// GuildHallMacCore — P25 Daily log & daily updates view (WP-145).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct DailyLogView: View {
    @Bindable public var viewModel: DailyLogViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: DailyLogViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void = { _ in }
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            headerBar
            filterBar

            if let err = viewModel.errorMessage {
                AdminTabErrorCardView(
                    message: MacL10n.string("mac.admin.error", locale: locale, args: [MacL10n.string("dailylog.title", locale: locale), err]),
                    details: err,
                    locale: locale,
                    onRetry: { Task { await viewModel.load() } }
                )
            } else if viewModel.isLoading && viewModel.entries.isEmpty {
                AdminTabLoadingSkeletonView(locale: locale)
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        if let draft = viewModel.dailyUpdateDraft {
                            dailyUpdateDraftCard(draft)
                        }

                        if !viewModel.dailySummary.isEmpty {
                            summaryCard
                        }

                        if viewModel.filteredEntries.isEmpty {
                            GuildEmptyStateView(
                                icon: .comment,
                                title: MacL10n.string("dailylog.empty", locale: locale, args: [viewModel.selectedDate]),
                                detail: MacL10n.string("mac.dailylog.emptyDetail", locale: locale)
                            )
                        } else {
                            ForEach(viewModel.filteredEntries) { entry in
                                entryRow(entry)
                            }
                        }
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.load()
        }
    }

    private var headerBar: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("dailylog.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.dailylog.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()

            if !viewModel.appStore.projectStore.projects.isEmpty {
                Picker("", selection: $viewModel.selectedProjectID) {
                    ForEach(viewModel.appStore.projectStore.projects) { project in
                        Text(project.name).tag(project.id)
                    }
                }
                .frame(maxWidth: 200)
                .onChange(of: viewModel.selectedProjectID) { _, _ in
                    Task { await viewModel.load() }
                }
            }

            HStack(spacing: GuildTokens.Spacing.s1) {
                Button("←") { Task { await viewModel.shiftDay(by: -1) } }
                Text(viewModel.selectedDate)
                    .font(.ghMonoSmall)
                    .padding(.horizontal, GuildTokens.Spacing.s2)
                Button("→") { Task { await viewModel.shiftDay(by: 1) } }
            }

            Button(MacL10n.string("common.refresh", locale: locale)) {
                Task { await viewModel.load() }
            }
            .disabled(viewModel.isLoading)
        }
    }

    private var filterBar: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                filterChip(title: MacL10n.string("mac.dailylog.kind.all", locale: locale), kind: "")
                ForEach(DailyLogViewModel.supportedKinds, id: \.self) { kind in
                    filterChip(title: MacL10n.string("mac.dailylog.kind.\(kind)", locale: locale), kind: kind)
                }
            }
        }
    }

    private func filterChip(title: String, kind: String) -> some View {
        let isSelected = viewModel.selectedKindFilter == kind
        return Button {
            viewModel.selectedKindFilter = kind
        } label: {
            Text(title)
                .font(.ghLabel)
                .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s1)
                .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                        .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                )
        }
        .buttonStyle(.plain)
    }

    private func dailyUpdateDraftCard(_ draft: DailyUpdateDraftItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.aiSparkle.swiftUIImage
                    .foregroundStyle(Color.ghBrandPrimary)
                Text(MacL10n.string("mac.dailylog.updateDraftTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    MacL10n.string(draft.confirmed ? "mac.dailylog.updateConfirmed" : "mac.dailylog.updateDraftBadge", locale: locale),
                    tone: draft.confirmed ? .success : .info,
                    icon: draft.confirmed ? .checkCircle : .clockEta
                )
            }

            Text(MacL10n.string("mac.dailylog.updateDraftHint", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            TextEditor(text: $viewModel.dailyUpdateEditText)
                .font(.ghBodyCompact)
                .frame(minHeight: 88)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )

            HStack {
                Spacer()
                Button(MacL10n.string(draft.confirmed ? "mac.dailylog.updateResubmit" : "mac.dailylog.confirmUpdate", locale: locale)) {
                    Task { _ = await viewModel.confirmDailyUpdate() }
                }
                .disabled(viewModel.isConfirmingUpdate)
            }
        }
        .guildCardStyle(elevated: true)
    }

    private var summaryCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.aiSparkle.swiftUIImage
                    .foregroundStyle(Color.ghAccentAi)
                Text(MacL10n.string("mac.dailylog.summaryTitle", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
            }
            Text(viewModel.dailySummary)
                .font(.ghBody)
                .foregroundStyle(Color.ghTextPrimary)
        }
        .guildCardStyle()
    }

    private func entryRow(_ entry: DailyLogEntryItem) -> some View {
        let tone: GuildBadgeTone = switch entry.kind {
        case "pr_test_report": .success
        case "build": .info
        case "pr": .ai
        case "decision": .warning
        default: .neutral
        }
        return HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildStatusBadge(MacL10n.string("mac.dailylog.kind.\(entry.kind)", locale: locale), tone: tone)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    if !entry.ref.isEmpty {
                        Text(entry.ref)
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                    Text(GuildL10n.formatClockTime(unixMs: entry.atMs, locale: locale, use24Hour: viewModel.appStore.clock24h))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                }
                Text(entry.body)
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)
            }
            Spacer()
            if let route = viewModel.targetRoute(for: entry) {
                Button(MacL10n.string("common.open", locale: locale)) {
                    onNavigate(route)
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghBorderSubtle, lineWidth: 1)
        )
    }
}
