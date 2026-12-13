// GuildHallMacCore — WP-188 Exclusive Window Editor for P18 › Queue and nodes.
// Rules:
// - ZERO hardcoded 01:00 or 05:00 literals in any user-visible string, help text, preview, or banner.
// - 15-minute step Start/End selectors, 7 day toggles, hub local time ({tz}), next-window & derived
//   cleanup/restore-drill previews, 1..8h & start!=end validation, non-blocking Sunday 03:10 backup warning,
//   "Not needed now: heavy jobs run on {where}." banner, confirmation naming new times & days, read-only for non-admin.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct AdminExclusiveWindowEditorView: View {
    @Bindable public var viewModel: AdminHubViewModel
    public let locale: GuildLocale

    @State private var showSaveConfirm: Bool = false

    public init(viewModel: AdminHubViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    private var readOnlyTip: String { viewModel.readOnlyTooltip(locale: locale) }
    private var validation: ExclusiveWindowValidation { viewModel.exclusiveWindowValidation }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            // "Not needed now: heavy jobs run on {where}." banner when heavy node or cloud runner online.
            if let whereTarget = viewModel.exclusiveWindowNotNeededTarget(locale: locale) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.checkCircle.swiftUIImage
                        .foregroundStyle(Color.ghStatusInfo)
                    Text(ExclusiveWindowLogic.notNeededText(whereLabel: whereTarget, locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusInfoTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                        .strokeBorder(Color.ghStatusInfoBorder, lineWidth: 1)
                )
            }

            // Enable switch
            Toggle(
                MacL10n.string("mac.window.useSwitch", locale: locale),
                isOn: $viewModel.exclusiveWindowDraft.enabled
            )
            .toggleStyle(.switch)
            .font(.ghLabel)
            .disabled(viewModel.isReadOnly || viewModel.isMutating)
            .help(viewModel.isReadOnly ? readOnlyTip : "")

            // Start & End 15-minute step pickers + hub local timezone line
            HStack(spacing: GuildTokens.Spacing.s3) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("admin.window.start", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Picker("", selection: $viewModel.exclusiveWindowDraft.start) {
                        ForEach(ExclusiveWindowLogic.stepClockOptions, id: \.self) { opt in
                            Text(opt).tag(opt)
                        }
                    }
                    .labelsHidden()
                    .frame(width: 110)
                    .disabled(viewModel.isReadOnly || viewModel.isMutating)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("admin.window.end", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    Picker("", selection: $viewModel.exclusiveWindowDraft.end) {
                        ForEach(ExclusiveWindowLogic.stepClockOptions, id: \.self) { opt in
                            Text(opt).tag(opt)
                        }
                    }
                    .labelsHidden()
                    .frame(width: 110)
                    .disabled(viewModel.isReadOnly || viewModel.isMutating)
                }

                Spacer()

                VStack(alignment: .trailing, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string(
                        "mac.window.hubLocalTime",
                        locale: locale,
                        args: [viewModel.exclusiveWindowDraft.hubTimezoneName]
                    ))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    if validation.crossesMidnight {
                        GuildStatusBadge(MacL10n.string("admin.window.crossesMidnight", locale: locale), tone: .neutral)
                    }
                }
            }

            // Seven day toggles
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("admin.window.days", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(ExclusiveWindowLogic.canonicalDays, id: \.self) { dayToken in
                        let isSelected = viewModel.exclusiveWindowDraft.days.contains(dayToken)
                        Button {
                            viewModel.toggleExclusiveWindowDay(dayToken)
                        } label: {
                            Text(ExclusiveWindowLogic.dayShortLabel(dayToken, locale: locale))
                                .font(.ghLabel)
                                .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                                .padding(.horizontal, GuildTokens.Spacing.s2)
                                .padding(.vertical, GuildTokens.Spacing.s1)
                                .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                                .overlay(
                                    RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                        .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                                )
                        }
                        .buttonStyle(.plain)
                        .disabled(viewModel.isReadOnly || viewModel.isMutating)
                        .help(viewModel.isReadOnly ? readOnlyTip : "")
                    }
                }
            }

            // Validation error (blocking)
            if let errorKey = validation.errorKey {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertCritical.swiftUIImage
                        .foregroundStyle(Color.ghStatusCritical)
                    Text(MacL10n.string(errorKey, locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusCritical)
                }
                .padding(GuildTokens.Spacing.s2)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Color.ghStatusCriticalTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }

            // Non-blocking Sunday 03:10 backup overlap warning
            if validation.overlapsWeeklyBackup {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertWarning.swiftUIImage
                        .foregroundStyle(Color.ghStatusWarning)
                    Text(MacL10n.string("window.warn.backup", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextPrimary)
                }
                .padding(GuildTokens.Spacing.s2)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Color.ghStatusWarningTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }

            // Dynamic next-window & derived clean-up / restore-drill preview
            if validation.isValid {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(ExclusiveWindowLogic.nextWindowPreview(
                        config: viewModel.exclusiveWindowDraft,
                        locale: locale,
                        use24Hour: viewModel.appStore.clock24h
                    ))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)

                    Text(ExclusiveWindowLogic.derivedJobsPreview(validation: validation, locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                .padding(GuildTokens.Spacing.s3)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }

            HStack {
                if viewModel.isReadOnly {
                    Text(MacL10n.string("admin.window.readOnly", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                }
                Spacer()
                Button(MacL10n.string("common.save", locale: locale)) {
                    showSaveConfirm = true
                }
                .disabled(viewModel.isReadOnly || viewModel.isMutating || !validation.isValid)
                .help(viewModel.isReadOnly ? readOnlyTip : "")
            }
        }
        .confirmationDialog(
            MacL10n.string("admin.window.title", locale: locale),
            isPresented: $showSaveConfirm,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("common.confirm", locale: locale)) {
                Task { _ = await viewModel.saveExclusiveWindow(locale: locale) }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(ExclusiveWindowLogic.confirmationText(config: viewModel.exclusiveWindowDraft, locale: locale))
        }
    }
}
