// GuildHallMacCore — P28 First-run setup desktop wizard shell (WP-140 steps 1–5 + WP-197 slots 6–13 + Summary).
// Spec: Dev Plan §7.18, §14.1, §22 WP-140, WP-197; Master Plan R35, C28.

import GuildKitDesign
import GuildKitL10n
import SwiftUI

public struct SetupWizardView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale
    public let onOpenWalls: () -> Void
    public let onOpenAutomations: (() -> Void)?
    public let onOpenStageArchive: (() -> Void)?

    public init(
        controller: SetupWizardController,
        locale: GuildLocale,
        onOpenWalls: @escaping () -> Void,
        onOpenAutomations: (() -> Void)? = nil,
        onOpenStageArchive: (() -> Void)? = nil
    ) {
        self.controller = controller
        self.locale = locale
        self.onOpenWalls = onOpenWalls
        self.onOpenAutomations = onOpenAutomations
        self.onOpenStageArchive = onOpenStageArchive
    }

    public var body: some View {
        HStack(spacing: GuildTokens.Spacing.s0) {
            stepRail
                .frame(width: 280)
                .background(Color.ghSurfacePrimary)

            Divider()

            VStack(spacing: GuildTokens.Spacing.s0) {
                if let resumed = controller.resumedAtStepID {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertInfo.swiftUIImage
                            .foregroundStyle(Color.ghStatusInfo)
                        Text(MacL10n.string("mac.setup.resumedBanner", locale: locale, args: [String(resumed.index)]))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                    }
                    .padding(.horizontal, GuildTokens.Spacing.s5)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghStatusInfoTint)
                }

                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                        if controller.showingSummary {
                            summaryContent
                        } else {
                            activeStepContent
                        }
                    }
                    .padding(GuildTokens.Spacing.s6)
                }

                if !controller.showingSummary {
                    Divider()
                    stepFooterBar
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
            .background(Color.ghSurfaceCanvas)
        }
        .task {
            await controller.loadAndResume()
        }
    }

    // MARK: - Left Step Rail

    private var stepRail: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("page.p28.title", locale: locale))
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string(
                        "mac.setup.progressAll",
                        locale: locale,
                        args: [String(controller.completedAllStepsCount), String(controller.registry.implementedSteps.count)]
                    ))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.setup.coreSteps", locale: locale))
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextSecondary)
                    ForEach(SetupStepID.coreSteps) { stepID in
                        stepRow(stepID)
                    }
                }

                Divider()

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.setup.extendedSteps", locale: locale))
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextSecondary)
                    ForEach(SetupStepID.extendedWP197Steps) { stepID in
                        stepRow(stepID)
                    }
                }

                Divider()

                Button {
                    controller.showSummary()
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.checkCircle.swiftUIImage
                            .foregroundStyle(controller.showingSummary ? Color.ghBrandPrimary : Color.ghTextSecondary)
                        Text(MacL10n.string("mac.setup.summaryTitle", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(controller.showingSummary ? Color.ghBrandPrimary : Color.ghTextPrimary)
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(controller.showingSummary ? Color.ghBrandPrimaryTint : Color.clear)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
            }
            .padding(GuildTokens.Spacing.s4)
        }
    }

    private func stepRow(_ stepID: SetupStepID) -> some View {
        let stepStatus = controller.status(for: stepID)
        let isSelected = !controller.showingSummary && controller.selectedStepID == stepID
        return Button {
            controller.selectStep(stepID)
        } label: {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text("\(stepID.index).")
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTextMuted)
                    .frame(width: 22, alignment: .trailing)

                Text(MacL10n.string(stepID.titleKey, locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextPrimary)
                    .lineLimit(1)

                Spacer()

                GuildStatusBadge(
                    MacL10n.string(stepStatus.stateLocalizationKey, locale: locale),
                    tone: badgeTone(for: stepStatus)
                )
            }
            .padding(.horizontal, GuildTokens.Spacing.s2)
            .padding(.vertical, GuildTokens.Spacing.s2)
            .background(isSelected ? Color.ghBrandPrimaryTint : Color.clear)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
    }

    // MARK: - Active Step Body

    @ViewBuilder
    private var activeStepContent: some View {
        let stepID = controller.selectedStepID
        let record = controller.stateRecord(for: stepID)

        HStack(spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(MacL10n.string("mac.setup.stepLabel", locale: locale, args: [String(stepID.index)]))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextSecondary)
                Text(MacL10n.string(stepID.titleKey, locale: locale))
                    .font(.ghTitleLarge)
                    .foregroundStyle(Color.ghTextPrimary)
            }
            Spacer()
            GuildStatusBadge(
                MacL10n.string(record.status.stateLocalizationKey, locale: locale),
                tone: badgeTone(for: record.status)
            )
        }

        if let validationErr = record.validationError {
            GuildStatusBadge(validationErr, tone: .critical, icon: .alertCritical)
        }

        switch stepID {
        case .organization:
            SetupStep1OrganizationView(controller: controller, locale: locale)
        case .hubProfile:
            SetupStep2HubProfileView(controller: controller, locale: locale)
        case .providerAccounts:
            SetupStep3ProvidersView(controller: controller, locale: locale)
        case .toolchains:
            SetupStep4ToolchainsView(controller: controller, locale: locale)
        case .cleanupPolicy:
            SetupStep5CleanupPolicyView(controller: controller, locale: locale)
        case .rolesOnDuty:
            SetupStep6RolesOnDutyView(controller: controller, locale: locale)
        case .buildNode:
            SetupStep7BuildNodeView(controller: controller, locale: locale)
        case .archiveRemote:
            SetupStep8ArchiveRemoteView(controller: controller, locale: locale)
        case .backupTarget:
            SetupStep9BackupTargetView(controller: controller, locale: locale)
        case .developerAccounts:
            SetupStep10DeveloperAccountsView(controller: controller, locale: locale)
        case .ups:
            SetupStep11UPSView(controller: controller, locale: locale)
        case .privacyDiagnostics:
            SetupStep12PrivacyView(controller: controller, locale: locale)
        case .budgets:
            SetupStep13BudgetsView(controller: controller, locale: locale)
        }

        Text(MacL10n.string("mac.setup.auditedNotice", locale: locale))
            .font(.ghCaption)
            .foregroundStyle(Color.ghTextMuted)
    }

    // MARK: - Footer Navigation Bar

    private var stepFooterBar: some View {
        let stepID = controller.selectedStepID
        let allSteps = controller.registry.implementedSteps
        let idx = allSteps.firstIndex(of: stepID)
        let isSkippable = controller.registry.slots[stepID]?.skippable == true
        return HStack(spacing: GuildTokens.Spacing.s3) {
            if let idx, idx > 0 {
                Button(MacL10n.string("common.back", locale: locale)) {
                    controller.selectStep(allSteps[idx - 1])
                }
            }

            Spacer()

            if isSkippable {
                Button(MacL10n.string("mac.setup.skipForNow", locale: locale)) {
                    Task { _ = await controller.skipStep(stepID) }
                }
                .disabled(controller.isSubmittingStep || controller.isRunningTest)
            }

            Button {
                Task { await completeCurrentStep() }
            } label: {
                Text(controller.isSubmittingStep
                    ? MacL10n.string("common.loading", locale: locale)
                    : MacL10n.string("mac.setup.completeStep", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghBrandOnPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s4)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghBrandPrimary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
            .disabled(controller.isSubmittingStep || controller.isRunningTest)
        }
        .padding(.horizontal, GuildTokens.Spacing.s6)
        .padding(.vertical, GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
    }

    private func completeCurrentStep() async {
        switch controller.selectedStepID {
        case .organization:
            _ = await controller.completeStep1Organization(locale: locale)
        case .hubProfile:
            _ = await controller.completeStep2HubProfile(locale: locale)
        case .providerAccounts:
            _ = await controller.completeStep3Providers(locale: locale)
        case .toolchains:
            _ = await controller.completeStep4Toolchains(locale: locale)
        case .cleanupPolicy:
            _ = await controller.completeStep5CleanupPolicy(locale: locale)
        case .rolesOnDuty:
            _ = await controller.completeStep6RolesAndOnDuty(locale: locale)
        case .buildNode:
            _ = await controller.completeStep7BuildNode(locale: locale)
        case .archiveRemote:
            _ = await controller.completeStep8ArchiveRemote(locale: locale)
        case .backupTarget:
            _ = await controller.completeStep9BackupTarget(locale: locale)
        case .developerAccounts:
            _ = await controller.completeStep10DeveloperAccounts(locale: locale)
        case .ups:
            _ = await controller.completeStep11UPS(locale: locale)
        case .privacyDiagnostics:
            _ = await controller.completeStep12PrivacyAndDiagnostics(locale: locale)
        case .budgets:
            _ = await controller.completeStep13Budgets(locale: locale)
        }
    }

    // MARK: - Summary View with P18 › Walls link (WP-320)

    private var summaryContent: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.summaryTitle", locale: locale))
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.setup.summarySubtitle", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                ForEach(SetupStepID.allCases) { stepID in
                    let st = controller.status(for: stepID)
                    HStack {
                        Text("\(stepID.index). \(MacL10n.string(stepID.titleKey, locale: locale))")
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge(
                            MacL10n.string(st.stateLocalizationKey, locale: locale),
                            tone: badgeTone(for: st)
                        )
                    }
                    .padding(.vertical, GuildTokens.Spacing.s1)
                }
            }
            .guildCardStyle()

            if !controller.openSummaryWarnings.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("mac.setup.summaryWarningsTitle", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghStatusWarning)
                    ForEach(controller.openSummaryWarnings) { warning in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.alertWarning.swiftUIImage
                                .foregroundStyle(Color.ghStatusWarning)
                            Text(MacL10n.string(warning.messageKey, locale: locale))
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                        }
                    }
                }
                .padding(GuildTokens.Spacing.s4)
                .background(Color.ghStatusWarningTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                        .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
                )
            }

            // Link stub to P18 › Walls (WP-320) per DP §22 WP-140 / WP-197.
            HStack(spacing: GuildTokens.Spacing.s3) {
                GuildIcon.wall.swiftUIImage
                    .font(.ghTitle)
                    .foregroundStyle(Color.ghBrandPrimary)
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("admin.walls.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(MacL10n.string("mac.setup.summaryWallsHint", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Button(action: onOpenWalls) {
                    Text(MacL10n.string("mac.setup.summaryWallsLink", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghBrandPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghBrandPrimaryTint)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .accessibilityIdentifier("p28.summary.openWalls")
            }
            .guildCardStyle(elevated: true)

            if onOpenAutomations != nil || onOpenStageArchive != nil {
                HStack(spacing: GuildTokens.Spacing.s3) {
                    Text(MacL10n.string("mac.setup.summaryPhase3Title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                    if let onOpenAutomations {
                        Button(MacL10n.string("mac.setup.summaryAutomationsLink", locale: locale), action: onOpenAutomations)
                            .accessibilityIdentifier("p28.summary.openAutomations")
                    }
                    if let onOpenStageArchive {
                        Button(MacL10n.string("mac.setup.summaryArchiveLink", locale: locale), action: onOpenStageArchive)
                            .accessibilityIdentifier("p28.summary.openArchive")
                    }
                }
                .guildCardStyle()
            }
        }
    }

    private func badgeTone(for status: SetupStepStatus) -> GuildBadgeTone {
        switch status {
        case .todo: return .neutral
        case .running: return .info
        case .done: return .success
        case .failed: return .critical
        case .skipped: return .warning
        }
    }
}
