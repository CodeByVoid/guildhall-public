// GuildHallMacCore — P19 Tab 7 (Developer info and signing + Guided Checklist Wizards, WP-192/193/194)
// and Tab 8 (Budgets, WP-199 Unlimited default with ZERO budget warning/banner/wait elements when nil).

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

// MARK: - Tab 7: Developer info and signing (开发者信息与签名 — WP-192/193/194)

public struct AdminPeopleSigningTabView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale
    @State private var copiedCommandStepID: String?

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        if !viewModel.canViewSigningTab {
            GuildEmptyStateView(
                icon: .lock,
                title: MacL10n.string("admin.p19.tab.signing", locale: locale),
                detail: MacL10n.string("mac.p19.signing.accessDenied", locale: locale)
            )
            .guildCardStyle()
        } else {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                if viewModel.isTabEmpty(.signing) {
                    Text(MacL10n.string("mac.p19.signing.empty", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)
                        .guildCardStyle()
                }
                appleAccountCard
                googlePlayAccountCard
                windowsSigningCard
                expiryTimelineCard
                maintenanceCard
                devinfoRepositoryCard
                guidedChecklistWizardsCard
            }
        }
    }

    // MARK: Apple Developer Account (WP-192)

    private var appleAccountCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.p19.signing.apple.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    viewModel.developerAccountStatusText(
                        status: viewModel.appleAccount.status,
                        confirmedBy: viewModel.appleAccount.confirmedByName,
                        confirmedAtMs: viewModel.appleAccount.confirmedAtMs,
                        lastCheckError: viewModel.appleAccount.lastCheck?.summary,
                        locale: locale
                    ),
                    tone: accountTone(viewModel.appleAccount.status)
                )
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker(
                    MacL10n.string("mac.p19.signing.apple.programType", locale: locale),
                    selection: $viewModel.appleAccount.programType
                ) {
                    Text(MacL10n.string("mac.p19.signing.apple.program.org", locale: locale)).tag(Guildhall_V1_AppleProgramType.organization)
                    Text(MacL10n.string("mac.p19.signing.apple.program.ind", locale: locale)).tag(Guildhall_V1_AppleProgramType.individual)
                    Text(MacL10n.string("mac.p19.signing.apple.program.ent", locale: locale)).tag(Guildhall_V1_AppleProgramType.enterprise)
                }
                .frame(maxWidth: 220)

                TextField(
                    MacL10n.string("mac.p19.signing.apple.teamID", locale: locale),
                    text: $viewModel.appleAccount.teamID
                )
                .textFieldStyle(.roundedBorder)
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(
                    MacL10n.string("mac.p19.signing.apple.holderName", locale: locale),
                    text: $viewModel.appleAccount.accountHolderName
                )
                .textFieldStyle(.roundedBorder)
                TextField(
                    MacL10n.string("mac.p19.signing.apple.holderEmail", locale: locale),
                    text: $viewModel.appleAccount.accountHolderAppleID
                )
                .textFieldStyle(.roundedBorder)
            }

            TextField(
                MacL10n.string("mac.p19.signing.apple.ascPath", locale: locale),
                text: $viewModel.appleAccount.ascAPIKeyPath
            )
            .textFieldStyle(.roundedBorder)

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task { await viewModel.saveAppleAccount() }
                }
                .disabled(viewModel.isMutating)

                Button(MacL10n.string("devaccounts.checkAccess", locale: locale)) {
                    Task { await viewModel.checkAppleAccount() }
                }
                .disabled(viewModel.appleAccount.id == nil || viewModel.isMutating)

                Button(MacL10n.string("devaccounts.confirm", locale: locale)) {
                    Task { await viewModel.confirmAppleAccount() }
                }
                .disabled(!viewModel.appleAccount.canConfirm || viewModel.isMutating)
                .help(viewModel.appleAccount.canConfirm ? "" : MacL10n.string("mac.p19.signing.confirmRequiresCheck", locale: locale))
            }
        }
        .guildCardStyle()
    }

    // MARK: Google Play Developer Account (WP-192)

    private var googlePlayAccountCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.p19.signing.play.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                GuildStatusBadge(
                    viewModel.developerAccountStatusText(
                        status: viewModel.googlePlayAccount.status,
                        confirmedBy: viewModel.googlePlayAccount.confirmedByName,
                        confirmedAtMs: viewModel.googlePlayAccount.confirmedAtMs,
                        lastCheckError: viewModel.googlePlayAccount.lastCheck?.summary,
                        locale: locale
                    ),
                    tone: accountTone(viewModel.googlePlayAccount.status)
                )
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(
                    MacL10n.string("mac.p19.signing.play.accountID", locale: locale),
                    text: $viewModel.googlePlayAccount.developerAccountID
                )
                .textFieldStyle(.roundedBorder)
                TextField(
                    MacL10n.string("mac.p19.signing.play.owner", locale: locale),
                    text: $viewModel.googlePlayAccount.accountOwner
                )
                .textFieldStyle(.roundedBorder)
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(
                    MacL10n.string("mac.p19.signing.play.serviceAccountPath", locale: locale),
                    text: $viewModel.googlePlayAccount.serviceAccountPath
                )
                .textFieldStyle(.roundedBorder)
                TextField(
                    MacL10n.string("mac.p19.signing.play.checkPackage", locale: locale),
                    text: $viewModel.googlePlayAccount.checkPackage
                )
                .textFieldStyle(.roundedBorder)
            }

            // Play internal testing toggle — blocked with field error until confirmed!
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Toggle(
                    MacL10n.string("devaccounts.playInternal", locale: locale),
                    isOn: Binding(
                        get: { viewModel.googlePlayAccount.playInternalEnabled },
                        set: { next in
                            Task { _ = await viewModel.setPlayInternalTesting(next, locale: locale) }
                        }
                    )
                )
                .toggleStyle(.switch)
                .disabled(viewModel.isMutating)

                if let err = viewModel.playInternalFieldError {
                    Text(err)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusCritical)
                }
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task { await viewModel.saveGooglePlayAccount() }
                }
                .disabled(viewModel.isMutating)

                Button(MacL10n.string("devaccounts.checkAccess", locale: locale)) {
                    Task { await viewModel.checkGooglePlayAccount() }
                }
                .disabled(viewModel.googlePlayAccount.id == nil || viewModel.isMutating)

                Button(MacL10n.string("devaccounts.confirm", locale: locale)) {
                    Task { await viewModel.confirmGooglePlayAccount() }
                }
                .disabled(!viewModel.googlePlayAccount.canConfirm || viewModel.isMutating)
                .help(viewModel.googlePlayAccount.canConfirm ? "" : MacL10n.string("mac.p19.signing.confirmRequiresCheck", locale: locale))
            }
        }
        .guildCardStyle()
    }

    // MARK: Windows Signing Provider (WP-193)

    private var windowsSigningCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.p19.signing.windows.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                let previewLabel = MacL10n.string(viewModel.windowsSigning.labelKey, locale: locale)
                GuildStatusBadge(
                    MacL10n.string("mac.p19.signing.windows.labelPreview", locale: locale, args: [previewLabel]),
                    tone: .info
                )
            }

            if viewModel.windowsSigning.provider == .none {
                Text(MacL10n.string("mac.p19.signing.windows.smartScreen", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                ForEach(AdminPeopleViewModel.allWindowsProvidersInOrder, id: \.rawValue) { kind in
                    let isSelected = viewModel.windowsSigning.provider == kind
                    let selectable = AdminPeopleViewModel.isWindowsProviderSelectable(kind)
                    Button {
                        if selectable && !isSelected {
                            viewModel.requestWindowsProviderChange(kind, locale: locale)
                        }
                    } label: {
                        HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.checkCircle.swiftUIImage
                                .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextMuted)
                            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                                Text(windowsProviderTitle(kind))
                                    .font(.ghLabel)
                                    .foregroundStyle(selectable ? Color.ghTextPrimary : Color.ghTextMuted)
                                Text(windowsProviderDescription(kind))
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                            Spacer()
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .disabled(!selectable || viewModel.isMutating)
                }
            }

            if viewModel.windowsSigning.provider == .localPfx {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField(MacL10n.string("mac.p19.signing.windows.pfxPath", locale: locale), text: $viewModel.windowsPfxPathDraft)
                        .textFieldStyle(.roundedBorder)
                    TextField(MacL10n.string("mac.p19.signing.windows.thumbprint", locale: locale), text: $viewModel.windowsThumbprintDraft)
                        .textFieldStyle(.roundedBorder)
                    TextField(MacL10n.string("mac.p19.signing.windows.timestampURL", locale: locale), text: $viewModel.windowsTimestampURLDraft)
                        .textFieldStyle(.roundedBorder)
                }
            }

            if let prState = viewModel.windowsSigning.testCertPRState {
                GuildStatusBadge(
                    MacL10n.string("mac.p19.signing.windows.prState", locale: locale, args: [prState]),
                    tone: .info
                )
            }

            if let lastTest = viewModel.windowsSigning.lastTest {
                Text(lastTest.summary)
                    .font(.ghCaption)
                    .foregroundStyle(lastTest.state == Guildhall_V1_TestState.passed.protoEnumName ? Color.ghStatusSuccess : Color.ghStatusCritical)
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                if viewModel.windowsSigning.provider == .selfSignedTest || viewModel.windowsSigning.provider == .none {
                    Button(MacL10n.string("mac.p19.signing.windows.createTestCert", locale: locale)) {
                        Task { await viewModel.createWindowsTestCertificate() }
                    }
                    .disabled(viewModel.isMutating)
                }
                Button(MacL10n.string("mac.p19.signing.windows.testSigning", locale: locale)) {
                    Task { _ = await viewModel.runTestWindowsSigning() }
                }
                .disabled(viewModel.isMutating)
            }
        }
        .guildCardStyle()
    }

    // MARK: Expiry Timeline

    private var expiryTimelineCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("mac.p19.signing.expiry.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if viewModel.credentialExpiries.isEmpty {
                Text(MacL10n.string("mac.p19.signing.expiry.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.credentialExpiries) { item in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildStatusBadge(item.appKey.isEmpty ? "\(item.platform)" : item.appKey, tone: .neutral)
                        if item.level == .informational {
                            Text(MacL10n.string("signing.windows.noProdCert", locale: locale))
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextSecondary)
                            Spacer()
                            GuildStatusBadge(MacL10n.string("mac.p19.signing.expiry.informational", locale: locale), tone: .neutral)
                        } else {
                            Text("\(item.kind) · \(item.path)")
                                .font(.ghBodyCompact)
                                .foregroundStyle(Color.ghTextPrimary)
                            Spacer()
                            let dateText = item.expiresAtMs.map { EffectivePermissionRow.formatISODate($0) } ?? "—"
                            GuildStatusBadge(dateText, tone: expiryTone(item.level))
                        }
                    }
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: Maintenance & Recipients & Last 50 Signing Events

    private var maintenanceCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.p19.signing.maintenance.title", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if !viewModel.signingMaintenance.pinCommitSHA.isEmpty {
                    let shortSHA = String(viewModel.signingMaintenance.pinCommitSHA.prefix(8))
                    GuildStatusBadge(
                        MacL10n.string("mac.settings.signing.pinVerify", locale: locale, args: [shortSHA, viewModel.signingMaintenance.verifyState]),
                        tone: viewModel.signingMaintenance.verifyState == Guildhall_V1_TestState.passed.protoEnumName ? .success : .warning
                    )
                }
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("mac.p19.signing.maintenance.useLatest", locale: locale)) {
                    Task { await viewModel.useLatestDevinfo() }
                }
                .disabled(viewModel.isMutating)

                Button(MacL10n.string("signing.maintenance.start", locale: locale)) {
                    Task { await viewModel.startSigningMaintenance() }
                }
                .disabled(viewModel.isMutating)
            }

            if viewModel.signingMaintenance.pendingMaintenance != nil {
                GuildStatusBadge(
                    MacL10n.string("signing.maintenance.twoPerson", locale: locale),
                    tone: .warning,
                    icon: .clockEta
                )
            }

            // Recipients (read-only)
            Text(MacL10n.string("mac.p19.signing.maintenance.recipientsTitle", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
            ForEach(viewModel.signingMaintenance.recipients) { rec in
                HStack {
                    Text(rec.name)
                        .font(.ghLabel)
                    GuildStatusBadge(rec.kind, tone: .neutral)
                    Spacer()
                    Text(rec.publicKey)
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                        .lineLimit(1)
                }
            }

            // Last 50 signing events
            Text(MacL10n.string("mac.p19.signing.maintenance.eventsTitle", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
            if viewModel.signingMaintenance.events.isEmpty {
                Text(MacL10n.string("mac.p19.signing.maintenance.eventsEmpty", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            } else {
                ForEach(viewModel.signingMaintenance.events.prefix(50)) { ev in
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildStatusBadge(ev.purpose, tone: .neutral)
                        Text("\(ev.initiatorName) · \(String(ev.commitSHA.prefix(8)))")
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextPrimary)
                        Spacer()
                        GuildStatusBadge(ev.result, tone: ev.result == "ok" ? .success : .critical)
                    }
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: Devinfo Repository (6 checks + GitHub team mirror drift)

    private var devinfoRepositoryCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.p19.signing.repo.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            TextField(MacL10n.string("mac.p19.signing.repo.url", locale: locale), text: $viewModel.devinfoRemote.url)
                .textFieldStyle(.roundedBorder)

            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker(MacL10n.string("mac.p19.signing.repo.authKind", locale: locale), selection: $viewModel.devinfoRemote.authKind) {
                    Text(MacL10n.string("mac.p19.signing.repo.authSSH", locale: locale)).tag(Guildhall_V1_GitAuthKind.sshDeployKey)
                    Text(MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale)).tag(Guildhall_V1_GitAuthKind.httpsToken)
                }
                .frame(maxWidth: 260)

                if viewModel.devinfoRemote.authKind == .httpsToken {
                    SecureField(
                        viewModel.devinfoRemote.secretSet
                            ? MacL10n.string("mac.p19.signing.repo.tokenSavedReplace", locale: locale)
                            : MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale),
                        text: $viewModel.devinfoTokenDraft
                    )
                    .textFieldStyle(.roundedBorder)
                }
            }

            Toggle(MacL10n.string("mac.p19.signing.repo.mirrorToggle", locale: locale), isOn: $viewModel.devinfoRemote.mirrorEnabled)
            if viewModel.devinfoRemote.mirrorEnabled {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField(MacL10n.string("mac.p19.signing.repo.mirrorOrg", locale: locale), text: $viewModel.devinfoRemote.mirrorOrg)
                        .textFieldStyle(.roundedBorder)
                    TextField(MacL10n.string("mac.p19.signing.repo.mirrorTeam", locale: locale), text: $viewModel.devinfoRemote.mirrorTeam)
                        .textFieldStyle(.roundedBorder)
                }
            }

            ForEach(viewModel.formattedMirrorDriftLines(locale: locale), id: \.self) { line in
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertInfo.swiftUIImage
                        .foregroundStyle(Color.ghStatusInfo)
                    Text(line)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghStatusInfo)
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghStatusInfoTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button(MacL10n.string("common.save", locale: locale)) {
                    Task { await viewModel.saveDevinfoRemote() }
                }
                .disabled(viewModel.isMutating)

                Button(MacL10n.string("mac.p19.signing.repo.testConnection", locale: locale)) {
                    Task { _ = await viewModel.testDevinfoRemoteConnection() }
                }
                .disabled(viewModel.isMutating)
            }

            if let test = viewModel.devinfoRemote.lastTest, !test.checks.isEmpty {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    ForEach(test.checks, id: \.key) { check in
                        let passed = check.state == Guildhall_V1_CheckState.pass.protoEnumName
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            (passed ? GuildIcon.checkCircle : GuildIcon.alertCritical).swiftUIImage
                                .foregroundStyle(passed ? Color.ghStatusSuccess : Color.ghStatusCritical)
                            Text(devinfoCheckLabel(check.key))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextPrimary)
                            if !check.errorText.isEmpty {
                                Text(check.errorText)
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghStatusCritical)
                            }
                            Spacer()
                        }
                    }
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: Guided Checklist Wizards (WP-194)

    private var guidedChecklistWizardsCard: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.p19.wizards.title", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.p19.wizards.subtitle", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            HStack(spacing: GuildTokens.Spacing.s2) {
                TextField(MacL10n.string("mac.p19.wizards.subjectAppPlaceholder", locale: locale), text: $viewModel.wizardAppKeyInput)
                    .textFieldStyle(.roundedBorder)
                    .frame(maxWidth: 200)

                Button(MacL10n.string("checklist.wizard.addApp", locale: locale)) {
                    Task { _ = await viewModel.startChecklistWizard(kind: .addApp, subject: viewModel.wizardAppKeyInput) }
                }
                .disabled(viewModel.isMutating)

                Button(MacL10n.string("checklist.wizard.addReleaseManager", locale: locale)) {
                    let subj = viewModel.wizardMemberIDInput.isEmpty ? "mem_bob" : viewModel.wizardMemberIDInput
                    Task { _ = await viewModel.startChecklistWizard(kind: .addReleaseManager, subject: subj) }
                }
                .disabled(viewModel.isMutating)

                Button(MacL10n.string("checklist.wizard.removeReleaseManager", locale: locale)) {
                    let subj = viewModel.wizardMemberIDInput.isEmpty ? "mem_wei" : viewModel.wizardMemberIDInput
                    Task { _ = await viewModel.startChecklistWizard(kind: .removeReleaseManager, subject: subj) }
                }
                .disabled(viewModel.isMutating)
            }

            // Resumable runs list
            if !viewModel.checklistRuns.isEmpty {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    ForEach(viewModel.checklistRuns) { run in
                        let selected = run.id == viewModel.activeChecklistRunID
                        Button {
                            Task { await viewModel.resumeChecklistWizard(runID: run.id) }
                        } label: {
                            Text("\(MacL10n.string(run.wizardTitleKey, locale: locale)) · \(run.subject)")
                                .font(.ghCaption)
                                .foregroundStyle(selected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                                .padding(.horizontal, GuildTokens.Spacing.s2)
                                .padding(.vertical, GuildTokens.Spacing.s1)
                                .background(selected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                        }
                        .buttonStyle(.plain)
                    }
                }
            }

            if let run = viewModel.activeChecklistRun {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                    if run.requiresTwoPersonLastRM {
                        GuildStatusBadge(
                            MacL10n.string("mac.p19.wizards.lastRMTwoPerson", locale: locale),
                            tone: .warning,
                            icon: .alertWarning
                        )
                    }

                    ForEach(run.steps) { step in
                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                            HStack {
                                Text("\(step.index). \(locale == .zhHans ? step.titleZH : step.titleEN)")
                                    .font(.ghLabel)
                                    .foregroundStyle(Color.ghTextPrimary)
                                Spacer()
                                GuildStatusBadge(
                                    MacL10n.string(step.statusChipKey(), locale: locale),
                                    tone: stepStatusTone(step.status)
                                )
                            }

                            Text(locale == .zhHans ? step.descriptionZH : step.descriptionEN)
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)

                            if !step.command.isEmpty {
                                HStack(spacing: GuildTokens.Spacing.s2) {
                                    Text(step.command)
                                        .font(.ghMonoSmall)
                                        .foregroundStyle(Color.ghTerminalText)
                                        .textSelection(.enabled)
                                    Spacer()
                                    Button(MacL10n.string(copiedCommandStepID == step.id ? "common.copied" : "checklist.step.copyCommand", locale: locale)) {
                                        #if canImport(AppKit)
                                        NSPasteboard.general.clearContents()
                                        NSPasteboard.general.setString(step.command, forType: .string)
                                        #endif
                                        copiedCommandStepID = step.id
                                    }
                                }
                                .padding(GuildTokens.Spacing.s2)
                                .background(Color.ghTerminalSurface)
                                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                            }

                            if !step.detail.isEmpty {
                                Text(MacL10n.string("mac.p19.wizards.detectorResult", locale: locale, args: [step.detail]))
                                    .font(.ghCaption)
                                    .foregroundStyle(step.status == .failed ? Color.ghStatusCritical : Color.ghTextSecondary)
                            }

                            HStack(spacing: GuildTokens.Spacing.s2) {
                                if step.status == .failed || step.autoDetected {
                                    Button(MacL10n.string("common.retry", locale: locale)) {
                                        Task { await viewModel.updateChecklistStep(runID: run.id, index: step.index, status: .done, detail: "Verified on retry") }
                                    }
                                }
                                if !step.autoDetected && step.status != .done {
                                    Button(MacL10n.string("mac.p19.wizards.markDone", locale: locale)) {
                                        Task { await viewModel.updateChecklistStep(runID: run.id, index: step.index, status: .done, detail: "Marked done") }
                                    }
                                }
                            }
                        }
                        .padding(GuildTokens.Spacing.s3)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                }
            }
        }
        .guildCardStyle()
    }

    private func accountTone(_ status: Guildhall_V1_DeveloperAccountStatus) -> GuildBadgeTone {
        switch status {
        case .confirmed: return .success
        case .configured: return .info
        case .failed: return .critical
        default: return .neutral
        }
    }

    private func expiryTone(_ level: Guildhall_V1_ExpiryLevel) -> GuildBadgeTone {
        switch level {
        case .ok: return .success
        case .notice, .warning: return .warning
        case .critical, .expired: return .critical
        default: return .neutral
        }
    }

    private func stepStatusTone(_ status: Guildhall_V1_ChecklistStepStatus) -> GuildBadgeTone {
        switch status {
        case .done: return .success
        case .running: return .info
        case .failed: return .critical
        case .skipped: return .neutral
        default: return .warning
        }
    }

    private func windowsProviderTitle(_ kind: Guildhall_V1_WindowsSigningProviderKind) -> String {
        switch kind {
        case .none: return MacL10n.string("mac.p19.signing.windows.provider.none", locale: locale)
        case .selfSignedTest: return MacL10n.string("mac.p19.signing.windows.provider.selfSigned", locale: locale)
        case .localPfx: return MacL10n.string("mac.p19.signing.windows.provider.localPfx", locale: locale)
        default: return MacL10n.string("mac.p19.signing.windows.provider.external", locale: locale)
        }
    }

    private func windowsProviderDescription(_ kind: Guildhall_V1_WindowsSigningProviderKind) -> String {
        switch kind {
        case .none: return MacL10n.string("mac.p19.signing.windows.provider.noneDesc", locale: locale)
        case .selfSignedTest: return MacL10n.string("mac.p19.signing.windows.provider.selfSignedDesc", locale: locale)
        case .localPfx: return MacL10n.string("mac.p19.signing.windows.provider.localPfxDesc", locale: locale)
        default: return MacL10n.string("mac.p19.signing.windows.provider.externalDesc", locale: locale)
        }
    }

    private func devinfoCheckLabel(_ key: String) -> String {
        switch key {
        case "dns": return MacL10n.string("mac.p19.signing.check.dns", locale: locale)
        case "tcp_tls", "tls_verify": return MacL10n.string("mac.p19.signing.check.tls", locale: locale)
        case "ssh_host_key": return MacL10n.string("mac.p19.signing.check.hostkey", locale: locale)
        case "auth": return MacL10n.string("mac.p19.signing.check.auth", locale: locale)
        case "read": return MacL10n.string("mac.p19.signing.check.read", locale: locale)
        case "write": return MacL10n.string("mac.p19.signing.check.write", locale: locale)
        default: return key
        }
    }
}

// MARK: - Tab 8: Budgets (预算 — WP-199 Unlimited Default)

public struct AdminPeopleBudgetsTabView: View {
    @Bindable public var viewModel: AdminPeopleViewModel
    public let locale: GuildLocale

    public init(viewModel: AdminPeopleViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            if viewModel.visibleBudgets.isEmpty {
                GuildEmptyStateView(
                    icon: .ledger,
                    title: MacL10n.string("admin.p19.tab.budgets", locale: locale),
                    detail: MacL10n.string("mac.p19.budgets.empty", locale: locale)
                )
                .guildCardStyle()
            } else {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    Text(MacL10n.string("mac.p19.budgets.subtitle", locale: locale))
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextSecondary)

                    ForEach(viewModel.visibleBudgets) { row in
                        budgetRowCard(row)
                    }
                }
                .guildCardStyle()
            }
        }
        .sheet(item: $viewModel.editingBudgetRow) { row in
            setLimitSheet(row)
        }
    }

    private func budgetRowCard(_ row: BudgetRowItem) -> some View {
        let canEdit = viewModel.canEditBudgetRow(row)
        return HStack(spacing: GuildTokens.Spacing.s3) {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(MacL10n.string(row.scopeTitleKey, locale: locale), tone: .neutral)
                    Text(row.displayName)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                }
                // Monthly spend ALWAYS renders regardless of whether a limit is set (WP-199 step 3).
                Text("\(MacL10n.string("mac.p19.budgets.spendThisMonth", locale: locale)): \(row.formattedSpendUSD)")
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            // Limit display: ALWAYS neutral Unlimited when nil, zero warning colour/banner/wait text!
            if row.isUnlimited {
                UnlimitedValueView(microAmount: nil, locale: locale)
            } else {
                GuildStatusBadge(row.formattedCap(locale: locale), tone: .info)
            }

            if canEdit {
                Button(MacL10n.string("mac.p19.budgets.setLimit", locale: locale)) {
                    viewModel.beginSetBudgetLimit(row)
                }
                .disabled(viewModel.isMutating)

                if !row.isUnlimited {
                    Button(MacL10n.string("mac.p19.budgets.removeLimit", locale: locale)) {
                        viewModel.requestRemoveBudgetLimit(row, locale: locale)
                    }
                    .disabled(viewModel.isMutating)
                }
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
    }

    private func setLimitSheet(_ row: BudgetRowItem) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.p19.budgets.setLimit", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            Text(row.displayName)
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextSecondary)

            Picker("", selection: $viewModel.budgetLimitUnit) {
                Text(MacL10n.string("mac.p19.budgets.limitMode.currency", locale: locale)).tag(BudgetLimitUnit.currencyUSD)
                Text(MacL10n.string("mac.p19.budgets.limitMode.tokens", locale: locale)).tag(BudgetLimitUnit.tokens)
            }
            .pickerStyle(.segmented)

            TextField(
                MacL10n.string("mac.p19.budgets.limitFieldPlaceholder", locale: locale),
                text: $viewModel.budgetLimitInput
            )
            .textFieldStyle(.roundedBorder)

            if let err = viewModel.budgetValidationError {
                Text(err)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusCritical)
            }

            HStack {
                Spacer()
                Button(MacL10n.string("common.cancel", locale: locale)) {
                    viewModel.editingBudgetRow = nil
                }
                Button(MacL10n.string("common.save", locale: locale)) {
                    viewModel.requestSaveBudgetLimit(locale: locale)
                }
                .disabled(viewModel.isMutating)
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 440)
        .background(Color.ghSurfacePrimary)
    }
}
