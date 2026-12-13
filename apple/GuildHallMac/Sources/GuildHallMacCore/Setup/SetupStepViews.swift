// GuildHallMacCore — P28 First-run setup step forms (Steps 1–5 end-to-end in en & zh-Hans) + reusable TestResultList.
// Spec: Dev Plan §7.18, §22 WP-140; Master Plan R35, R46, Q22.

import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

/// Reusable pass/fail/warn check list rendered by every P28 `Test` button slot (DP §7.3, §7.18).
public struct SetupTestResultListView: View {
    public let result: SetupTestRunResult
    public let locale: GuildLocale

    public init(result: SetupTestRunResult, locale: GuildLocale) {
        self.result = result
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(
                    result.passed
                        ? MacL10n.string("admin.test.passed", locale: locale)
                        : MacL10n.string("admin.test.failed", locale: locale, args: [result.summary]),
                    tone: result.passed ? .success : .critical,
                    icon: result.passed ? .checkCircle : .alertCritical
                )
                Spacer()
            }

            ForEach(result.checks) { check in
                HStack(spacing: GuildTokens.Spacing.s2) {
                    statusIcon(check.status).swiftUIImage
                        .foregroundStyle(statusTone(check.status).foreground)
                    Text(check.label)
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    if !check.detail.isEmpty {
                        Text(check.detail)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    Spacer()
                    if check.durationMs > 0 {
                        Text("\(check.durationMs) ms")
                            .font(.ghMonoSmall)
                            .foregroundStyle(Color.ghTextMuted)
                    }
                }
                .padding(.vertical, GuildTokens.Spacing.s1)
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(result.passed ? Color.ghStatusSuccessBorder : Color.ghStatusCriticalBorder, lineWidth: 1)
        )
    }

    private func statusIcon(_ status: SetupTestCheckItem.CheckStatus) -> GuildIcon {
        switch status {
        case .pass: return .checkCircle
        case .warn: return .alertWarning
        case .fail: return .alertCritical
        default: return .clockEta
        }
    }

    private func statusTone(_ status: SetupTestCheckItem.CheckStatus) -> GuildBadgeTone {
        switch status {
        case .pass: return .success
        case .warn: return .warning
        case .fail: return .critical
        default: return .neutral
        }
    }
}

// MARK: - Step 1: Organization & Initial Projects

public struct SetupStep1OrganizationView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s1.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.setup.s1.orgName", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    TextField(
                        MacL10n.string("mac.setup.s1.orgName", locale: locale),
                        text: $controller.orgDraft.organizationName
                    )
                    .textFieldStyle(.roundedBorder)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.setup.s1.orgKind", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    Picker("", selection: $controller.orgDraft.isCompany) {
                        Text(MacL10n.string("mac.setup.s1.orgKind.company", locale: locale)).tag(true)
                        Text(MacL10n.string("mac.setup.s1.orgKind.personal", locale: locale)).tag(false)
                    }
                    .pickerStyle(.segmented)
                    .frame(maxWidth: 320)
                }

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.setup.s1.billingContact", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                    TextField(
                        MacL10n.string("mac.setup.s1.billingContact", locale: locale),
                        text: $controller.orgDraft.billingContact
                    )
                    .textFieldStyle(.roundedBorder)
                }
            }
            .guildCardStyle()

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.setup.s1.projectsHeading", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField(
                        MacL10n.string("mac.setup.s1.projectName", locale: locale),
                        text: $controller.newProjectName
                    )
                    .textFieldStyle(.roundedBorder)

                    Picker("", selection: $controller.newProjectBackend) {
                        Text("Hermes").tag("hermes")
                        Text("Claude Code").tag("claude_code")
                        Text("Codex").tag("codex")
                    }
                    .frame(width: 140)

                    TextField(
                        MacL10n.string("mac.setup.s1.repoURL", locale: locale),
                        text: $controller.newProjectRepoURL
                    )
                    .textFieldStyle(.roundedBorder)

                    Button(MacL10n.string("mac.setup.s1.addProject", locale: locale)) {
                        controller.addDraftProject()
                    }
                    .disabled(controller.newProjectName.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
                }

                if controller.orgDraft.projects.isEmpty {
                    Text(MacL10n.string("projects.empty", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextMuted)
                } else {
                    ForEach(controller.orgDraft.projects) { project in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.projects.swiftUIImage
                                .foregroundStyle(Color.ghBrandPrimary)
                            Text(project.name)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                            GuildStatusBadge(project.defaultBackend, tone: .neutral)
                            if !project.repositoryURL.isEmpty {
                                Text(project.repositoryURL)
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextSecondary)
                                    .lineLimit(1)
                            }
                            Spacer()
                            Button(MacL10n.string("common.delete", locale: locale)) {
                                controller.removeDraftProject(id: project.id)
                            }
                            .buttonStyle(.plain)
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghStatusCritical)
                        }
                        .padding(.vertical, GuildTokens.Spacing.s1)
                    }
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 2: Hub Profile Detection Result

public struct SetupStep2HubProfileView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        let draft = controller.profileDraft
        let profileState = HubProfileState(
            name: draft.detectedProfile,
            memoryBytes: draft.memoryBytes,
            diskClass: draft.diskClass,
            forced: draft.overrideEnabled,
            restartNeeded: false,
            displayName: draft.displayName,
            displayKey: draft.displayKey,
            detected: draft.detectedProfile
        )

        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s2.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack(spacing: GuildTokens.Spacing.s3) {
                    Text(MacL10n.string("mac.setup.s2.detectedHeading", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    // Neutral tone per R46 / V6-13 (never warning color for 8 GB baseline).
                    HubProfileChip(profile: profileState, locale: locale)
                    Spacer()
                }

                let detectedName = MacL10n.string(draft.displayKey, locale: locale)
                Text(MacL10n.string("hub.profile.detected", locale: locale, args: [detectedName, String(draft.memoryGiB)]))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)

                if !draft.caps.isEmpty {
                    Divider()
                    Text(MacL10n.string("mac.setup.s2.capsHeading", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextSecondary)
                    ForEach(draft.caps.sorted(by: { $0.key < $1.key }), id: \.key) { key, value in
                        HStack {
                            Text(key)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextSecondary)
                            Spacer()
                            Text(value)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                    }
                }
            }
            .guildCardStyle()

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Toggle(
                    MacL10n.string("mac.setup.s2.overrideToggle", locale: locale),
                    isOn: $controller.profileDraft.overrideEnabled
                )
                .font(.ghLabel)

                if controller.profileDraft.overrideEnabled {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertWarning.swiftUIImage
                            .foregroundStyle(Color.ghStatusWarning)
                        Text(MacL10n.string("mac.setup.s2.overrideWarning", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color.ghStatusWarningTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))

                    Picker(
                        MacL10n.string("mac.setup.s2.overrideProfile", locale: locale),
                        selection: $controller.profileDraft.overrideProfile
                    ) {
                        Text(MacL10n.string("hub.profile.chip.lean", locale: locale)).tag("lean")
                        Text(MacL10n.string("hub.profile.chip.standard", locale: locale)).tag("standard")
                        Text(MacL10n.string("hub.profile.chip.plus", locale: locale)).tag("plus")
                    }
                    .pickerStyle(.segmented)
                    .frame(maxWidth: 360)

                    TextField(
                        MacL10n.string("mac.setup.s2.overrideReason", locale: locale),
                        text: $controller.profileDraft.overrideReason
                    )
                    .textFieldStyle(.roundedBorder)
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 3: Provider Accounts, Q22 Vendor Terms Check, Test Button & Model Bindings

public struct SetupStep3ProvidersView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s3.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            // Add account card (write-only API key never displayed after save, §16.11).
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Picker(MacL10n.string("mac.setup.s3.vendor", locale: locale), selection: $controller.newProviderVendor) {
                        Text("Anthropic").tag("anthropic")
                        Text("OpenAI").tag("openai")
                        Text("Google").tag("google")
                    }
                    .frame(width: 180)

                    Picker(MacL10n.string("mac.setup.s3.mode", locale: locale), selection: $controller.newProviderMode) {
                        Text(MacL10n.string("mac.setup.s3.mode.apiKey", locale: locale)).tag("api_key")
                        Text(MacL10n.string("mac.setup.s3.mode.subscription", locale: locale)).tag("subscription")
                    }
                    .pickerStyle(.segmented)
                    .frame(width: 240)
                }

                TextField(
                    MacL10n.string("mac.setup.s3.label", locale: locale),
                    text: $controller.newProviderLabel
                )
                .textFieldStyle(.roundedBorder)

                if controller.newProviderMode == "api_key" {
                    SecureField(
                        MacL10n.string("mac.setup.s3.apiKey", locale: locale),
                        text: $controller.newProviderAPIKey
                    )
                    .textFieldStyle(.roundedBorder)
                    .font(.ghMonoSmall)
                }

                Button(MacL10n.string("mac.setup.s3.saveAccount", locale: locale)) {
                    Task { _ = await controller.saveNewProviderAccount(locale: locale) }
                }
                .disabled(controller.newProviderLabel.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
            .guildCardStyle()

            // Saved provider accounts with Q22 terms check (plan/use/link + checkbox) + live Test button.
            ForEach(controller.providerAccounts.indices, id: \.self) { idx in
                let account = controller.providerAccounts[idx]
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Text(account.label)
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                        GuildStatusBadge(account.vendor, tone: .info)
                        if account.secretSaved {
                            GuildStatusBadge(MacL10n.string("admin.secret.saved", locale: locale), tone: .neutral, icon: .lock)
                        }
                        if account.termsChecked {
                            GuildStatusBadge(MacL10n.string("mac.setup.s3.termsHeading", locale: locale), tone: .success, icon: .checkCircle)
                        }
                        Spacer()
                        Button {
                            Task { _ = await controller.runProviderConnectionTest(accountID: account.id) }
                        } label: {
                            Text(controller.isRunningTest
                                ? MacL10n.string("mac.setup.testing", locale: locale)
                                : MacL10n.string("mac.setup.runTest", locale: locale))
                                .font(.ghLabel)
                        }
                        .disabled(controller.isRunningTest)
                    }

                    // Q22 Vendor terms fields + acknowledgement checkbox calling RecordTermsCheck.
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        TextField(MacL10n.string("mac.setup.s3.termsPlan", locale: locale), text: $controller.providerAccounts[idx].termsPlan)
                            .textFieldStyle(.roundedBorder)
                        TextField(MacL10n.string("mac.setup.s3.termsUse", locale: locale), text: $controller.providerAccounts[idx].termsUse)
                            .textFieldStyle(.roundedBorder)
                        TextField(MacL10n.string("mac.setup.s3.termsLink", locale: locale), text: $controller.providerAccounts[idx].termsLink)
                            .textFieldStyle(.roundedBorder)
                    }

                    Toggle(
                        MacL10n.string("mac.setup.s3.termsCheckbox", locale: locale),
                        isOn: Binding(
                            get: { controller.providerAccounts[idx].termsChecked },
                            set: { checked in
                                Task { await controller.setVendorTermsChecked(accountID: account.id, checked: checked) }
                            }
                        )
                    )
                    .font(.ghBodyCompact)

                    if let testResult = account.lastTest {
                        SetupTestResultListView(result: testResult, locale: locale)
                    }
                }
                .guildCardStyle()
            }

            // Model bindings card
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.setup.s3.bindingsHeading", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                ForEach(controller.modelBindings.indices, id: \.self) { idx in
                    let role = controller.modelBindings[idx].role
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Text(MacL10n.string("mac.setup.s3.role.\(role)", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                            .frame(width: 170, alignment: .leading)
                        TextField("backend", text: $controller.modelBindings[idx].backend)
                            .textFieldStyle(.roundedBorder)
                            .font(.ghMonoSmall)
                            .frame(width: 120)
                        TextField("model", text: $controller.modelBindings[idx].model)
                            .textFieldStyle(.roundedBorder)
                            .font(.ghMonoSmall)
                    }
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 4: Toolchain Checks (Live Test Button)

public struct SetupStep4ToolchainsView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        let record = controller.stateRecord(for: .toolchains)
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s4.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            HStack(spacing: GuildTokens.Spacing.s3) {
                Button {
                    Task { _ = await controller.runToolchainCheckTest() }
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.terminal.swiftUIImage
                        Text(controller.isRunningTest
                            ? MacL10n.string("mac.setup.testing", locale: locale)
                            : MacL10n.string("mac.setup.s4.testButton", locale: locale))
                            .font(.ghLabel)
                    }
                    .foregroundStyle(Color.ghBrandPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s3)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghBrandPrimaryTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                            .strokeBorder(Color.ghBrandPrimaryBorder, lineWidth: 1)
                    )
                }
                .buttonStyle(.plain)
                .disabled(controller.isRunningTest)

                Spacer()
            }

            if let result = record.lastTest {
                SetupTestResultListView(result: result, locale: locale)
            } else {
                Text(MacL10n.string("admin.test.runFirst", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .guildCardStyle()
            }
        }
    }
}

// MARK: - Step 5: Clean-up Policy

public struct SetupStep5CleanupPolicyView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s5.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack {
                    Text(MacL10n.string("mac.setup.s5.retentionPreview", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                    GuildStatusBadge(
                        MacL10n.string("mac.setup.s5.diskClass", locale: locale, args: [controller.cleanupDraft.diskClass]),
                        tone: .neutral,
                        icon: .backup
                    )
                }

                ForEach(controller.cleanupDraft.retentionHighlights, id: \.self) { line in
                    Text("• \(line)")
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                }

                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.lock.swiftUIImage
                        .foregroundStyle(Color.ghStatusInfo)
                    Text(MacL10n.string("mac.setup.s5.denyListNote", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextPrimary)
                }
                .padding(GuildTokens.Spacing.s3)
                .frame(maxWidth: .infinity, alignment: .leading)
                .background(Color.ghStatusInfoTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }
            .guildCardStyle()

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.setup.s5.policyYAML", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                TextEditor(text: $controller.cleanupDraft.policyYAML)
                    .font(.ghMonoSmall)
                    .frame(minHeight: 160)
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                    .overlay(
                        RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                            .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                    )
            }
            .guildCardStyle()
        }
    }
}
