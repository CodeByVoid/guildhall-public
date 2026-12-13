// GuildHallMacCore — WP-197 P28 First-run setup V6 steps 6–13 SwiftUI views:
// - Step 6: Roles & on-duty (owner confirm, super_admins, admins, Chairman & CTO executives, release managers, on-duty, solo mode)
// - Step 7: Build node (skippable, launches WP-190 4-step wizard)
// - Step 8: Git archive remote (WP-189 form; Test connection MUST pass)
// - Step 9: Backup target (WP-189 form; "Test backup now" MUST pass)
// - Step 10: Developer accounts (skippable; Apple/Play + devinfo check; `confirmed` gate)
// - Step 11: UPS detection (skippable leaving P18 warning; exact bilingual no-UPS message)
// - Step 12: Privacy notice & diagnostics defaults (editable v1 EN+ZH preview, 4 defaults, audited publish)
// - Step 13: Budgets (skippable; Unlimited by default, zero budget warning/banner/wait elements when nil)

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

// MARK: - Step 6: Roles & On-duty

public struct SetupStep6RolesOnDutyView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s6.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            if controller.rolesDraft.isSoloMode {
                HStack(alignment: .top, spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.alertInfo.swiftUIImage
                        .foregroundStyle(Color.ghStatusInfo)
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.setup.s6.soloTitle", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(MacL10n.string("mac.setup.s6.soloExplain", locale: locale))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }
                    Spacer()
                }
                .padding(GuildTokens.Spacing.s3)
                .background(Color.ghStatusInfoTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            }

            // Owner confirmation
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.setup.s6.ownerHeading", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)

                if !controller.rolesDraft.availableMembers.isEmpty {
                    Picker(MacL10n.string("mac.setup.s6.ownerAccount", locale: locale), selection: $controller.rolesDraft.ownerMemberID) {
                        ForEach(controller.rolesDraft.availableMembers) { member in
                            Text("\(member.name) (\(member.feishuAccount))").tag(member.id)
                        }
                    }
                    .frame(maxWidth: 360)
                }

                Toggle(
                    MacL10n.string("mac.setup.s6.confirmOwnerToggle", locale: locale),
                    isOn: $controller.rolesDraft.ownerConfirmed
                )
                .font(.ghBodyCompact)
            }
            .guildCardStyle()

            // Executives: Chairman & CTO Feishu accounts -> `executive` grants
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.setup.s6.executivesHeading", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.setup.s6.executivesHint", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)

                HStack(spacing: GuildTokens.Spacing.s3) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.setup.s6.chairmanLabel", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        TextField(
                            MacL10n.string("mac.setup.s6.feishuPlaceholder", locale: locale),
                            text: $controller.rolesDraft.chairmanFeishuAccount
                        )
                        .textFieldStyle(.roundedBorder)
                    }

                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.setup.s6.ctoLabel", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        TextField(
                            MacL10n.string("mac.setup.s6.feishuPlaceholder", locale: locale),
                            text: $controller.rolesDraft.ctoFeishuAccount
                        )
                        .textFieldStyle(.roundedBorder)
                    }
                }

                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField(
                        MacL10n.string("mac.setup.s6.addExecutivePlaceholder", locale: locale),
                        text: $controller.newExtraExecutiveAccount
                    )
                    .textFieldStyle(.roundedBorder)
                    Button(MacL10n.string("mac.setup.s6.addExecutive", locale: locale)) {
                        controller.addExtraExecutiveAccount()
                    }
                    .disabled(controller.newExtraExecutiveAccount.trimmingCharacters(in: .whitespaces).isEmpty)
                }

                if !controller.rolesDraft.extraExecutiveAccounts.isEmpty {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        ForEach(controller.rolesDraft.extraExecutiveAccounts, id: \.self) { acc in
                            GuildStatusBadge(acc, tone: .info)
                        }
                    }
                }
            }
            .guildCardStyle()

            // Release managers (default none) & On-duty roster
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.setup.s6.onDutyHeading", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(MacL10n.string("mac.setup.s6.releaseManagersNote", locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)

                HStack(spacing: GuildTokens.Spacing.s3) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.setup.s6.onDutyPrimary", locale: locale))
                            .font(.ghLabel)
                        Picker("", selection: $controller.rolesDraft.onDutyPrimaryID) {
                            Text(MacL10n.string("mac.p19.onduty.unassigned", locale: locale)).tag("")
                            ForEach(controller.rolesDraft.availableMembers) { m in
                                Text(m.name).tag(m.id)
                            }
                        }
                    }

                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.setup.s6.onDutyBackup", locale: locale))
                            .font(.ghLabel)
                        Picker("", selection: $controller.rolesDraft.onDutyBackupID) {
                            Text(MacL10n.string("mac.p19.onduty.unassigned", locale: locale)).tag("")
                            ForEach(controller.rolesDraft.availableMembers) { m in
                                Text(m.name).tag(m.id)
                            }
                        }
                    }
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 7: Build Node (Skippable, launches WP-190 Wizard)

public struct SetupStep7BuildNodeView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    @State private var showWizardSheet: Bool = false
    @State private var activeWizard: BuildNodeWizardViewModel?

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s7.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                HStack {
                    GuildIcon.buildNode.swiftUIImage
                        .foregroundStyle(Color.ghBrandPrimary)
                    Text(MacL10n.string("admin.nodes.wizard.title", locale: locale))
                        .font(.ghHeadline)
                        .foregroundStyle(Color.ghTextPrimary)
                    Spacer()
                    Button(MacL10n.string("mac.setup.s7.launchWizard", locale: locale)) {
                        activeWizard = controller.makeStep7BuildNodeWizard()
                        showWizardSheet = true
                    }
                }

                if controller.buildNodeDraft.enrolledNodeNames.isEmpty {
                    Text(MacL10n.string("mac.setup.s7.empty", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                } else {
                    ForEach(controller.buildNodeDraft.enrolledNodeNames, id: \.self) { name in
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildIcon.checkCircle.swiftUIImage
                                .foregroundStyle(Color.ghStatusSuccess)
                            Text(name)
                                .font(.ghLabel)
                                .foregroundStyle(Color.ghTextPrimary)
                        }
                    }
                }
            }
            .guildCardStyle()
        }
        .sheet(isPresented: $showWizardSheet) {
            if let wizard = activeWizard {
                AdminBuildNodeWizardView(
                    wizard: wizard,
                    locale: locale,
                    onFinished: { node in
                        if let node {
                            controller.recordEnrolledBuildNode(node)
                        }
                        showWizardSheet = false
                    },
                    onDismiss: {
                        showWizardSheet = false
                    }
                )
            }
        }
    }
}

// MARK: - Step 8: Git Archive Remote (Test connection MUST pass)

public struct SetupStep8ArchiveRemoteView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s8.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                TextField(MacL10n.string("mac.storage.archive.urlPlaceholder", locale: locale), text: $controller.archiveDraft.url)
                    .textFieldStyle(.roundedBorder)
                    .font(.ghMonoSmall)

                HStack(spacing: GuildTokens.Spacing.s3) {
                    Picker(MacL10n.string("mac.p19.signing.repo.authKind", locale: locale), selection: $controller.archiveDraft.authKind) {
                        Text(MacL10n.string("mac.p19.signing.repo.authSSH", locale: locale)).tag("ssh_deploy_key")
                        Text(MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale)).tag("https_token")
                    }
                    .frame(maxWidth: 260)

                    Picker(MacL10n.string("mac.storage.archive.layout", locale: locale), selection: $controller.archiveDraft.layout) {
                        Text(MacL10n.string("mac.storage.archive.layout.single", locale: locale)).tag("single_repo")
                        Text(MacL10n.string("mac.storage.archive.layout.perProject", locale: locale)).tag("repo_per_project")
                    }
                    .frame(maxWidth: 260)
                }

                if controller.archiveDraft.authKind == "https_token" {
                    SecureField(
                        controller.archiveDraft.secretSaved
                            ? MacL10n.string("mac.p19.signing.repo.tokenSavedReplace", locale: locale)
                            : MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale),
                        text: $controller.archiveTokenInput
                    )
                    .textFieldStyle(.roundedBorder)
                    .font(.ghMonoSmall)
                } else if !controller.archiveDraft.sshPublicKey.isEmpty {
                    Text(controller.archiveDraft.sshPublicKey)
                        .font(.ghMonoSmall)
                        .textSelection(.enabled)
                        .padding(GuildTokens.Spacing.s2)
                        .background(Color.ghSurfaceSecondary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
                }

                Button(MacL10n.string("mac.p19.signing.repo.testConnection", locale: locale)) {
                    Task { _ = await controller.saveAndTestStep8ArchiveRemote(locale: locale) }
                }
                .disabled(controller.isRunningTest || controller.archiveDraft.url.trimmingCharacters(in: .whitespaces).isEmpty)

                if let test = controller.archiveDraft.lastTest {
                    SetupTestResultListView(result: test, locale: locale)
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 9: Backup Target ("Test backup now" MUST pass)

public struct SetupStep9BackupTargetView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s9.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                TextField(MacL10n.string("mac.storage.backup.targetName", locale: locale), text: $controller.backupDraft.name)
                    .textFieldStyle(.roundedBorder)

                Picker(MacL10n.string("mac.storage.backup.targetKind", locale: locale), selection: $controller.backupDraft.kind) {
                    Text(MacL10n.string("mac.storage.backup.kind.externalDisk", locale: locale)).tag("external_disk")
                    Text(MacL10n.string("mac.storage.backup.kind.nas", locale: locale)).tag("nas")
                    Text(MacL10n.string("mac.storage.backup.kind.s3", locale: locale)).tag("s3")
                    Text(MacL10n.string("mac.storage.backup.kind.git", locale: locale)).tag("git")
                }
                .pickerStyle(.segmented)

                if controller.backupDraft.kind == "external_disk" {
                    TextField(MacL10n.string("mac.storage.backup.mountPath", locale: locale), text: $controller.backupDraft.mountPath)
                        .textFieldStyle(.roundedBorder)
                } else if controller.backupDraft.kind == "s3" {
                    TextField(MacL10n.string("mac.storage.backup.s3Endpoint", locale: locale), text: $controller.backupDraft.s3Endpoint)
                        .textFieldStyle(.roundedBorder)
                    TextField(MacL10n.string("mac.storage.backup.s3Bucket", locale: locale), text: $controller.backupDraft.s3Bucket)
                        .textFieldStyle(.roundedBorder)
                    SecureField(MacL10n.string("mac.storage.backup.secretPlaceholder", locale: locale), text: $controller.backupSecretInput)
                        .textFieldStyle(.roundedBorder)
                } else if controller.backupDraft.kind == "nas" {
                    TextField(MacL10n.string("mac.storage.backup.nasPath", locale: locale), text: $controller.backupDraft.nasPath)
                        .textFieldStyle(.roundedBorder)
                    SecureField(MacL10n.string("mac.storage.backup.secretPlaceholder", locale: locale), text: $controller.backupSecretInput)
                        .textFieldStyle(.roundedBorder)
                } else {
                    TextField(MacL10n.string("mac.storage.archive.urlPlaceholder", locale: locale), text: $controller.backupDraft.gitURL)
                        .textFieldStyle(.roundedBorder)
                    SecureField(MacL10n.string("mac.p19.signing.repo.authHTTPS", locale: locale), text: $controller.backupSecretInput)
                        .textFieldStyle(.roundedBorder)
                }

                Button(MacL10n.string("mac.storage.backup.testBackupNow", locale: locale)) {
                    Task { _ = await controller.saveAndRunStep9BackupTest(locale: locale) }
                }
                .disabled(controller.isRunningTest || controller.backupDraft.name.trimmingCharacters(in: .whitespaces).isEmpty)

                if let test = controller.backupDraft.lastBackupTest {
                    SetupTestResultListView(result: test, locale: locale)
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 10: Developer Accounts (Skippable; confirmed gate)

public struct SetupStep10DeveloperAccountsView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s10.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildStatusBadge(
                    MacL10n.string(
                        controller.devAccountsDraft.isAllShippedPlatformsConfirmed
                            ? "mac.setup.s10.checklistDone"
                            : "mac.setup.s10.checklistPending",
                        locale: locale
                    ),
                    tone: controller.devAccountsDraft.isAllShippedPlatformsConfirmed ? .success : .warning,
                    icon: controller.devAccountsDraft.isAllShippedPlatformsConfirmed ? .checkCircle : .clockEta
                )
                Spacer()
            }

            // Apple section
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack {
                    Toggle(MacL10n.string("mac.p19.signing.apple.title", locale: locale), isOn: $controller.devAccountsDraft.shipsApple)
                        .font(.ghHeadline)
                    Spacer()
                    GuildStatusBadge(controller.devAccountsDraft.appleStatus, tone: controller.devAccountsDraft.appleStatus == "confirmed" ? .success : .neutral)
                }
                if controller.devAccountsDraft.shipsApple {
                    TextField(MacL10n.string("mac.p19.signing.apple.teamID", locale: locale), text: $controller.devAccountsDraft.appleTeamID)
                        .textFieldStyle(.roundedBorder)
                    TextField(MacL10n.string("mac.p19.signing.apple.ascPath", locale: locale), text: $controller.devAccountsDraft.appleASCKeyPath)
                        .textFieldStyle(.roundedBorder)
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Button(MacL10n.string("devaccounts.checkAccess", locale: locale)) {
                            Task { _ = await controller.checkStep10DeveloperAccount(platform: "apple") }
                        }
                        .disabled(controller.isRunningTest)
                        Button(MacL10n.string("devaccounts.confirm", locale: locale)) {
                            Task { await controller.confirmStep10DeveloperAccount(platform: "apple") }
                        }
                        .disabled(controller.devAccountsDraft.appleStatus != "configured")
                    }
                }
            }
            .guildCardStyle()

            // Google Play section
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack {
                    Toggle(MacL10n.string("mac.p19.signing.play.title", locale: locale), isOn: $controller.devAccountsDraft.shipsAndroid)
                        .font(.ghHeadline)
                    Spacer()
                    GuildStatusBadge(controller.devAccountsDraft.playStatus, tone: controller.devAccountsDraft.playStatus == "confirmed" ? .success : .neutral)
                }
                if controller.devAccountsDraft.shipsAndroid {
                    TextField(MacL10n.string("mac.p19.signing.play.accountID", locale: locale), text: $controller.devAccountsDraft.playAccountID)
                        .textFieldStyle(.roundedBorder)
                    TextField(MacL10n.string("mac.p19.signing.play.serviceAccountPath", locale: locale), text: $controller.devAccountsDraft.playServiceAccountPath)
                        .textFieldStyle(.roundedBorder)
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        Button(MacL10n.string("devaccounts.checkAccess", locale: locale)) {
                            Task { _ = await controller.checkStep10DeveloperAccount(platform: "google_play") }
                        }
                        .disabled(controller.isRunningTest)
                        Button(MacL10n.string("devaccounts.confirm", locale: locale)) {
                            Task { await controller.confirmStep10DeveloperAccount(platform: "google_play") }
                        }
                        .disabled(controller.devAccountsDraft.playStatus != "configured")
                    }
                }
            }
            .guildCardStyle()

            // Devinfo connection check
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.p19.signing.repo.title", locale: locale))
                    .font(.ghHeadline)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField(MacL10n.string("mac.p19.signing.repo.url", locale: locale), text: $controller.devAccountsDraft.devinfoRepoURL)
                        .textFieldStyle(.roundedBorder)
                    Button(MacL10n.string("mac.p19.signing.repo.testConnection", locale: locale)) {
                        Task { _ = await controller.testStep10DevinfoRemote() }
                    }
                    .disabled(controller.isRunningTest)
                }
                if let res = controller.devAccountsDraft.devinfoLastTest {
                    SetupTestResultListView(result: res, locale: locale)
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 11: UPS Detection (Skippable, leaving P18 warning)

public struct SetupStep11UPSView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s11.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                if let check = controller.upsDraft.lastCheck, check.detected {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.checkCircle.swiftUIImage
                            .foregroundStyle(Color.ghStatusSuccess)
                        Text(check.modelSummary.isEmpty ? MacL10n.string("admin.strip.ups.mains", locale: locale) : check.modelSummary)
                            .font(.ghHeadline)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                } else {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertWarning.swiftUIImage
                            .foregroundStyle(Color.ghStatusWarning)
                        Text(MacL10n.string("mac.setup.s11.notDetected", locale: locale))
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghTextPrimary)
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .background(Color.ghStatusWarningTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }

                Button(MacL10n.string("mac.setup.s11.checkAgain", locale: locale)) {
                    Task { _ = await controller.checkStep11UPS() }
                }
                .disabled(controller.isRunningTest)
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 12: Privacy Notice & Diagnostics Defaults

public struct SetupStep12PrivacyView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s12.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            // 4 V6 Privacy & Diagnostics defaults summary
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.setup.s12.defaultsHeading", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(MacL10n.string("mac.setup.s12.defaultActiveTime", locale: locale), tone: .success)
                    GuildStatusBadge(MacL10n.string("mac.setup.s12.defaultCrashReports", locale: locale), tone: .info)
                    GuildStatusBadge(MacL10n.string("mac.setup.s12.defaultPromptRetention", locale: locale), tone: .neutral)
                    GuildStatusBadge(MacL10n.string("mac.setup.s12.defaultCrashRetention", locale: locale), tone: .neutral)
                }
            }
            .guildCardStyle()

            // Editable v1 notice preview (EN + ZH-Hans)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                Text(MacL10n.string("mac.p19.policies.privacyVersions.englishText", locale: locale))
                    .font(.ghLabel)
                TextEditor(text: $controller.privacyDraft.noticeTextEn)
                    .font(.ghBodyCompact)
                    .frame(minHeight: 90)
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                Text(MacL10n.string("mac.p19.policies.privacyVersions.chineseText", locale: locale))
                    .font(.ghLabel)
                TextEditor(text: $controller.privacyDraft.noticeTextZh)
                    .font(.ghBodyCompact)
                    .frame(minHeight: 90)
                    .padding(GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))

                if let published = controller.privacyDraft.publishedVersion {
                    GuildStatusBadge(
                        MacL10n.string("mac.setup.s12.publishedVersion", locale: locale, args: [String(published)]),
                        tone: .success,
                        icon: .checkCircle
                    )
                }
            }
            .guildCardStyle()
        }
    }
}

// MARK: - Step 13: Budgets (Skippable; Unlimited by default — WP-199)

public struct SetupStep13BudgetsView: View {
    @Bindable public var controller: SetupWizardController
    public let locale: GuildLocale

    public init(controller: SetupWizardController, locale: GuildLocale) {
        self.controller = controller
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            Text(MacL10n.string("mac.setup.s13.desc", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
                budgetLevelRow(
                    titleKey: "budget.scope.organization",
                    text: $controller.budgetsDraft.organizationLimitText,
                    parsedMicro: controller.budgetsDraft.organizationLimitMicro
                )
                budgetLevelRow(
                    titleKey: "budget.scope.project",
                    text: $controller.budgetsDraft.projectLimitText,
                    parsedMicro: controller.budgetsDraft.projectLimitMicro
                )
                budgetLevelRow(
                    titleKey: "budget.scope.member",
                    text: $controller.budgetsDraft.memberLimitText,
                    parsedMicro: controller.budgetsDraft.memberLimitMicro
                )
                budgetLevelRow(
                    titleKey: "budget.scope.thread",
                    text: $controller.budgetsDraft.threadLimitText,
                    parsedMicro: controller.budgetsDraft.threadLimitMicro
                )
            }
            .guildCardStyle()
        }
    }

    private func budgetLevelRow(titleKey: String, text: Binding<String>, parsedMicro: Int64?) -> some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string(titleKey, locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
                .frame(width: 180, alignment: .leading)

            TextField(MacL10n.string("budget.unlimited", locale: locale), text: text)
                .textFieldStyle(.roundedBorder)
                .frame(maxWidth: 200)

            UnlimitedValueView(microAmount: parsedMicro, locale: locale)
            Spacer()
        }
    }
}
