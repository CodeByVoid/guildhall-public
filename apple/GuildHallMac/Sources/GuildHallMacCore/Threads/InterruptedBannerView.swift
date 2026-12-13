// GuildHallMacCore — P05 Interrupted Thread Banner & Uncertain Side-Effect Resolution View.
// Strictly enforces Master Plan 7.6 & Part 11.3: external side effects are NEVER replayed automatically;
// every Uncertain/Planned side effect offers explicit Check and mark done, Run again, or Discard
// via `ResolveSideEffect`, alongside explicit Continue and Restart controls.
// Spec: Dev Plan §7.4, §22 WP-142; Master Plan 7.1, 7.6, 7.9.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct InterruptedBannerView: View {
    @Bindable public var viewModel: ThreadViewModel
    public let locale: GuildLocale

    public init(viewModel: ThreadViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        let summary = viewModel.interruptedSummary
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                GuildIcon.alertCritical.swiftUIImage
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghStatusCritical)

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.thread.interrupted.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("mac.thread.interrupted.subtitle", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
            }

            // Confirmed vs Uncertain side-effect breakdown.
            HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                confirmedColumn(summary)
                    .frame(maxWidth: .infinity, alignment: .leading)
                uncertainColumn(summary)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }

            Divider()

            // Explicit Continue (with optional note) & Restart actions.
            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(
                    MacL10n.string("mac.thread.interrupted.notePlaceholder", locale: locale),
                    text: $viewModel.continueNoteText
                )
                .textFieldStyle(.roundedBorder)
                .font(.ghBodyCompact)

                Button {
                    Task { _ = await viewModel.continueInterruptedThread() }
                } label: {
                    Text(MacL10n.string("mac.thread.interrupted.continue", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandOnPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s4)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghBrandPrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)

                Button {
                    Task { _ = await viewModel.restartInterruptedThread() }
                } label: {
                    Text(MacL10n.string("mac.thread.interrupted.restart", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghStatusCritical)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghSurfacePrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
                        )
                }
                .buttonStyle(.plain)
            }
        }
        .padding(GuildTokens.Spacing.s4)
        .background(Color.ghStatusCriticalTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
        )
    }

    private func confirmedColumn(_ summary: ThreadInterruptedSummary) -> some View {
        let total = summary.confirmedItems.count + summary.confirmedLabels.count
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.thread.interrupted.confirmedHeading", locale: locale, args: [String(total)]))
                .font(.ghLabel)
                .foregroundStyle(Color.ghStatusSuccess)

            if total == 0 {
                Text(MacL10n.string("mac.thread.interrupted.noConfirmed", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(summary.confirmedItems) { item in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.checkCircle.swiftUIImage
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghStatusSuccess)
                        Text("\(item.kind) · \(item.target)")
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                            .lineLimit(1)
                    }
                }
                ForEach(summary.confirmedLabels, id: \.self) { label in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.checkCircle.swiftUIImage
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghStatusSuccess)
                        Text(label)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                            .lineLimit(1)
                    }
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
    }

    private func uncertainColumn(_ summary: ThreadInterruptedSummary) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.thread.interrupted.uncertainHeading", locale: locale, args: [String(summary.uncertainItems.count)]))
                .font(.ghLabel)
                .foregroundStyle(Color.ghStatusWarning)

            if summary.uncertainItems.isEmpty {
                Text(MacL10n.string("mac.thread.interrupted.noUncertain", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(summary.uncertainItems) { item in
                    uncertainSideEffectRow(item)
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
    }

    private func uncertainSideEffectRow(_ item: SideEffectRecord) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.alertWarning.swiftUIImage
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusWarning)
                Text(item.kind)
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(item.target)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextSecondary)
                    .lineLimit(1)
                Spacer()
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("mac.thread.interrupted.checkDone", locale: locale)) {
                    Task { _ = await viewModel.resolveSideEffect(id: item.id, action: .checkedDone) }
                }
                .buttonStyle(.borderedProminent)
                .controlSize(.small)

                Button(MacL10n.string("mac.thread.interrupted.runAgain", locale: locale)) {
                    Task { _ = await viewModel.resolveSideEffect(id: item.id, action: .runAgain) }
                }
                .buttonStyle(.bordered)
                .controlSize(.small)

                Button(MacL10n.string("mac.thread.interrupted.discard", locale: locale)) {
                    Task { _ = await viewModel.resolveSideEffect(id: item.id, action: .discard) }
                }
                .buttonStyle(.bordered)
                .controlSize(.small)
            }
        }
        .padding(GuildTokens.Spacing.s2)
        .background(Color.ghStatusWarningTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
    }
}
