// GuildHallMacCore — P17 Settings View (WP-145 + WP-185 + WP-186).
// Sections:
// 1. Appearance (Light / Dark / System) & Language (en / zh-Hans) + Notifications shortcut
// 2. Signed-in devices & sessions (list + revoke)
// 3. Privacy and diagnostics (permanent WhatIsRecordedCardView, Send crash reports switch,
//    My diagnostics list with detail sheet, per-row Delete & confirmed Delete all)
// 4. V6 Signing link card (strictly visible ONLY to release_manager / admin / super_admin; opens P19 › Signing)

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct SettingsView: View {
    @Bindable public var viewModel: SettingsViewModel
    @Binding public var appearance: AppAppearancePreference
    @Binding public var locale: GuildLocale
    public let initialSection: SettingsSection
    public let onOpenNotifications: () -> Void
    public let onOpenSigningTab: () -> Void

    public init(
        viewModel: SettingsViewModel,
        appearance: Binding<AppAppearancePreference>,
        locale: Binding<GuildLocale>,
        initialSection: SettingsSection = .general,
        onOpenNotifications: @escaping () -> Void = {},
        onOpenSigningTab: @escaping () -> Void = {}
    ) {
        self.viewModel = viewModel
        self._appearance = appearance
        self._locale = locale
        self.initialSection = initialSection
        self.onOpenNotifications = onOpenNotifications
        self.onOpenSigningTab = onOpenSigningTab
    }

    public var body: some View {
        ScrollViewReader { proxy in
            ScrollView {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                    headerSection
                    if let error = viewModel.errorMessage {
                        errorBanner(error)
                    }
                    appearanceAndLanguageCard
                        .id(SettingsSection.general)
                    notificationsShortcutCard
                    devicesSectionCard
                    privacyAndDiagnosticsSection
                        .id(SettingsSection.privacy)
                    if viewModel.shouldShowSigningCard {
                        signingLinkCard
                            .id(SettingsSection.signing)
                    }
                }
                .padding(GuildTokens.Spacing.s6)
            }
            .background(Color.ghSurfaceCanvas)
            .task {
                await viewModel.load()
                if initialSection != .general {
                    proxy.scrollTo(initialSection, anchor: .top)
                }
            }
        }
        .sheet(item: $viewModel.selectedDiagnostic) { report in
            diagnosticDetailSheet(report)
        }
        .confirmationDialog(
            MacL10n.string("diagnostics.mine.deleteAll", locale: locale),
            isPresented: $viewModel.isDeleteAllConfirmationPresented,
            titleVisibility: .visible
        ) {
            Button(MacL10n.string("diagnostics.mine.deleteAll", locale: locale), role: .destructive) {
                Task { _ = await viewModel.deleteAllDiagnostics() }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {}
        } message: {
            Text(viewModel.deleteAllConfirmationMessage(locale: locale))
        }
        .confirmationDialog(
            MacL10n.string("settings.devices.revoke", locale: locale),
            isPresented: Binding(
                get: { viewModel.devicePendingRevoke != nil },
                set: { if !$0 { viewModel.devicePendingRevoke = nil } }
            ),
            titleVisibility: .visible
        ) {
            if let device = viewModel.devicePendingRevoke {
                Button(MacL10n.string("settings.devices.revoke", locale: locale), role: .destructive) {
                    Task { await viewModel.revokeDevice(deviceID: device.id) }
                }
            }
            Button(MacL10n.string("common.cancel", locale: locale), role: .cancel) {
                viewModel.devicePendingRevoke = nil
            }
        } message: {
            if let device = viewModel.devicePendingRevoke {
                Text(MacL10n.string("mac.settings.devices.revokeConfirm", locale: locale, args: [device.deviceName]))
            }
        }
    }

    private var headerSection: some View {
        HStack(alignment: .center) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p17.title", locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.settings.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            Button {
                Task { await viewModel.load() }
            } label: {
                Text(MacL10n.string("common.refresh", locale: locale))
                    .font(.ghLabel)
            }
            .disabled(viewModel.isLoading)
        }
    }

    private func errorBanner(_ message: String) -> some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertWarning.swiftUIImage
                .foregroundStyle(Color.ghStatusCritical)
            Text(message)
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghStatusCritical)
            Spacer()
            Button(MacL10n.string("common.retry", locale: locale)) {
                Task { await viewModel.load() }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghStatusCriticalTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
        )
    }

    private var appearanceAndLanguageCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            HStack(spacing: GuildTokens.Spacing.s6) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("settings.theme.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Picker("", selection: $appearance) {
                        ForEach(AppAppearancePreference.allCases) { option in
                            Text(MacL10n.string(option.titleKey, locale: locale)).tag(option)
                        }
                    }
                    .pickerStyle(.segmented)
                    .frame(maxWidth: 280)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("settings.language.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Picker("", selection: $locale) {
                        Text(MacL10n.string("settings.language.en", locale: locale)).tag(GuildLocale.en)
                        Text(MacL10n.string("settings.language.zhHans", locale: locale)).tag(GuildLocale.zhHans)
                    }
                    .pickerStyle(.segmented)
                    .frame(maxWidth: 260)
                    .onChange(of: locale) { _, newLocale in
                        Task { await viewModel.saveLanguagePreference(newLocale) }
                    }
                }
                Spacer()
            }
        }
        .guildCardStyle()
    }

    private var notificationsShortcutCard: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            GuildIcon.bell.swiftUIImage
                .font(.ghTitle)
                .foregroundStyle(Color.ghBrandPrimary)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("page.p30.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.settings.notifications.desc", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
            Button(MacL10n.string("mac.settings.notifications.open", locale: locale)) {
                onOpenNotifications()
            }
        }
        .guildCardStyle()
    }

    private var devicesSectionCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("settings.devices.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    MacL10n.string("mac.settings.devices.count", locale: locale, args: [String(viewModel.activeDevices.count)]),
                    tone: .neutral
                )
            }

            if viewModel.devices.isEmpty {
                Text(MacL10n.string("mac.settings.devices.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.devices) { device in
                    HStack(spacing: GuildTokens.Spacing.s3) {
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            HStack(spacing: GuildTokens.Spacing.s2) {
                                Text(device.deviceName.isEmpty ? device.id : device.deviceName)
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                if device.isCurrent {
                                    GuildStatusBadge(MacL10n.string("mac.settings.devices.current", locale: locale), tone: .info)
                                }
                                if device.revokedAtMs != nil {
                                    GuildStatusBadge(MacL10n.string("mac.settings.devices.revoked", locale: locale), tone: .neutral)
                                }
                            }
                            let lastSeenText = device.lastSeenMs.map { GuildL10n.formatShortDate(unixMs: $0, locale: locale) } ?? "—"
                            Text("\(device.clientKind) · v\(device.appVersion) · \(lastSeenText)")
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                        Spacer()
                        if device.revokedAtMs == nil && !device.isCurrent {
                            Button(MacL10n.string("settings.devices.revoke", locale: locale)) {
                                viewModel.devicePendingRevoke = device
                            }
                            .disabled(viewModel.isMutating)
                        }
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    private var privacyAndDiagnosticsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("settings.privacy.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            // Permanent reusable WP-185 "What is recorded / never recorded" card.
            WhatIsRecordedCardView(
                snapshot: viewModel.whatIsRecordedSnapshot,
                locale: locale
            )

            // Crash reports member switch (WP-186).
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack(alignment: .top) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("settings.privacy.crashSwitch", locale: locale))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(MacL10n.string("mac.settings.diag.helpLine", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    Spacer()
                    Toggle(
                        "",
                        isOn: Binding(
                            get: { viewModel.effectiveCrashReportsEnabled },
                            set: { newValue in
                                Task { await viewModel.setMyCrashReporting(enabled: newValue) }
                            }
                        )
                    )
                    .labelsHidden()
                    .toggleStyle(.switch)
                    .disabled(!viewModel.adminCrashReportsEnabled || viewModel.isMutating)
                }

                if !viewModel.adminCrashReportsEnabled {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertInfo.swiftUIImage
                            .foregroundStyle(Color.ghTextSecondary)
                        Text(MacL10n.string("mac.settings.diag.adminOff", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                } else if !viewModel.memberCrashReportsEnabled {
                    Text(MacL10n.string(
                        "diagnostics.crash.offNote",
                        locale: locale,
                        args: [String(viewModel.diagnosticsRetentionDays)]
                    ))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                }
            }
            .guildCardStyle()

            // My diagnostics list (WP-186).
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("diagnostics.mine.title", locale: locale))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(MacL10n.string(
                            "diagnostics.mine.retention",
                            locale: locale,
                            args: [String(viewModel.diagnosticsRetentionDays)]
                        ))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    }
                    Spacer()
                    if !viewModel.diagnostics.isEmpty {
                        Button(MacL10n.string("diagnostics.mine.deleteAll", locale: locale), role: .destructive) {
                            viewModel.isDeleteAllConfirmationPresented = true
                        }
                        .disabled(viewModel.isMutating)
                    }
                }

                if viewModel.diagnostics.isEmpty {
                    Text(MacL10n.string("diagnostics.mine.empty", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                } else {
                    ForEach(viewModel.diagnostics) { report in
                        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                HStack(spacing: GuildTokens.Spacing.s2) {
                                    Text(GuildL10n.formatShortDate(unixMs: report.createdAtMs, locale: locale))
                                        .font(.ghLabel)
                                        .foregroundStyle(Color.ghTextPrimary)
                                    GuildStatusBadge(report.platform, tone: .neutral)
                                    GuildStatusBadge("v\(report.appVersion) (\(report.build))", tone: .info)
                                    GuildStatusBadge(report.kind, tone: .warning)
                                }
                                Text(report.firstStackLine)
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextSecondary)
                                    .lineLimit(1)
                            }
                            .contentShape(Rectangle())
                            .onTapGesture {
                                viewModel.selectedDiagnostic = report
                            }

                            Spacer()

                            Button(MacL10n.string("common.open", locale: locale)) {
                                viewModel.selectedDiagnostic = report
                            }
                            Button(MacL10n.string("diagnostics.mine.delete", locale: locale), role: .destructive) {
                                Task { await viewModel.deleteDiagnostic(id: report.id) }
                            }
                            .disabled(viewModel.isMutating)
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                }
            }
            .guildCardStyle()
        }
    }

    /// V6 Signing link card (strictly visible ONLY to `release_manager`, `admin`, `super_admin`).
    private var signingLinkCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
                GuildIcon.signing.swiftUIImage
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghBrandPrimary)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Text(MacL10n.string("settings.signing.cardTitle", locale: locale))
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                        if let summary = viewModel.signingSummary {
                            let verifyTone: GuildBadgeTone = summary.verifyState == Guildhall_V1_TestState.passed.protoEnumName
                                ? .success
                                : (summary.verifyState == Guildhall_V1_TestState.failed.protoEnumName ? .critical : .neutral)
                            GuildStatusBadge(
                                MacL10n.string("mac.settings.signing.pinVerify", locale: locale, args: [summary.shortCommitSHA, summary.verifyState]),
                                tone: verifyTone,
                                icon: .checkCircle
                            )
                        }
                    }

                    let expiryCount = viewModel.signingSummary?.expiriesNext30Days ?? 0
                    Text(MacL10n.string("mac.settings.signing.expiries30d", locale: locale, args: [String(expiryCount)]))
                        .font(.ghBodyCompact)
                        .foregroundStyle(expiryCount > 0 ? Color.ghStatusWarning : Color.ghTextSecondary)

                    Text(MacL10n.string(
                        "settings.signing.windowsProvider",
                        locale: locale,
                        args: [viewModel.windowsProviderLabel(locale: locale)]
                    ))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Button(MacL10n.string("settings.signing.open", locale: locale)) {
                    onOpenSigningTab()
                }
            }
        }
        .guildCardStyle()
    }

    private func diagnosticDetailSheet(_ report: MyDiagnosticReportItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            HStack {
                Text(MacL10n.string("diagnostics.mine.title", locale: locale))
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("common.close", locale: locale)) {
                    viewModel.selectedDiagnostic = nil
                }
            }
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(report.platform, tone: .neutral)
                GuildStatusBadge("v\(report.appVersion) (\(report.build))", tone: .info)
                GuildStatusBadge(report.osVersion, tone: .neutral)
                GuildStatusBadge(report.deviceClass, tone: .neutral)
                if report.symbolicated {
                    GuildStatusBadge(MacL10n.string("mac.admin.diag.symbolicated", locale: locale), tone: .success)
                }
            }
            if !report.errorCode.isEmpty {
                Text(report.errorCode)
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghStatusCritical)
            }
            ScrollView {
                Text(report.stack)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextPrimary)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(GuildTokens.Spacing.s3)
            }
            .background(Color.ghSurfaceSecondary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            HStack {
                Spacer()
                Button(MacL10n.string("diagnostics.mine.delete", locale: locale), role: .destructive) {
                    Task { await viewModel.deleteDiagnostic(id: report.id) }
                }
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 540, minHeight: 380)
        .background(Color.ghSurfacePrimary)
    }
}
