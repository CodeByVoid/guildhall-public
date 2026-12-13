// GuildHallMacCore — WP-190 4-Step Build Node Wizard (Choose -> Install -> Wait -> Smoke job).
// Reused by both P18 › Queue and nodes and P28 First-run setup Step 7.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI
#if canImport(AppKit)
import AppKit
#endif

public struct AdminBuildNodeWizardView: View {
    @Bindable public var wizard: BuildNodeWizardViewModel
    public let locale: GuildLocale
    public let onFinished: (BuildNodeRecord?) -> Void
    public let onDismiss: () -> Void

    @State private var copiedCommand: Bool = false

    public init(
        wizard: BuildNodeWizardViewModel,
        locale: GuildLocale,
        onFinished: @escaping (BuildNodeRecord?) -> Void = { _ in },
        onDismiss: @escaping () -> Void = {}
    ) {
        self.wizard = wizard
        self.locale = locale
        self.onFinished = onFinished
        self.onDismiss = onDismiss
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            // Header
            HStack {
                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("admin.nodes.wizard.title", locale: locale))
                        .font(.ghTitle)
                        .foregroundStyle(Color.ghTextPrimary)
                    Text(wizard.runbookReference)
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
                Spacer()
                Button(MacL10n.string("common.close", locale: locale)) {
                    onDismiss()
                }
            }

            // 4-step progress strip
            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(BuildNodeWizardStep.allCases) { step in
                    let isActive = step == wizard.currentStep
                    let isDone = step.rawValue < wizard.currentStep.rawValue || (step == .smokeJob && wizard.isCompleted)
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        Text("\(step.rawValue).")
                            .font(.ghMonoSmall)
                        Text(MacL10n.string(step.titleKey, locale: locale))
                            .font(.ghLabel)
                    }
                    .foregroundStyle(isActive ? Color.ghBrandPrimary : (isDone ? Color.ghStatusSuccess : Color.ghTextSecondary))
                    .padding(.horizontal, GuildTokens.Spacing.s2)
                    .padding(.vertical, GuildTokens.Spacing.s1)
                    .background(isActive ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
            }

            if let err = wizard.errorMessage {
                GuildStatusBadge(err, tone: .critical, icon: .alertCritical)
            }

            // Step content
            switch wizard.currentStep {
            case .choose:
                step1ChooseView
            case .install:
                step2InstallView
            case .wait:
                step3WaitView
            case .smokeJob:
                step4SmokeJobView
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 560)
    }

    // MARK: Step 1 — Choose

    private var step1ChooseView: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Picker(MacL10n.string("mac.node.wizard.osLabel", locale: locale), selection: $wizard.os) {
                Text("macOS").tag(Guildhall_V1_NodeOs.macos)
                Text("Windows").tag(Guildhall_V1_NodeOs.windows)
                Text(MacL10n.string("mac.node.wizard.linuxAndroidOnly", locale: locale)).tag(Guildhall_V1_NodeOs.linux)
            }
            .pickerStyle(.segmented)

            TextField(MacL10n.string("mac.admin.nodes.namePlaceholder", locale: locale), text: $wizard.name)
                .textFieldStyle(.roundedBorder)

            TextField(MacL10n.string("mac.admin.nodes.labelsPlaceholder", locale: locale), text: $wizard.labelsText)
                .textFieldStyle(.roundedBorder)

            Toggle(MacL10n.string("admin.nodes.overflow", locale: locale), isOn: $wizard.overflow)
                .toggleStyle(.switch)

            Toggle(MacL10n.string("admin.nodes.trustedSigning", locale: locale), isOn: $wizard.trustedSigning)
                .toggleStyle(.switch)
                .disabled(!wizard.isSuperAdmin)
                .help(wizard.isSuperAdmin ? "" : MacL10n.string("mac.node.wizard.trustedSigningSuperAdminOnly", locale: locale))

            HStack {
                Spacer()
                Button(MacL10n.string("mac.admin.nodes.createToken", locale: locale)) {
                    Task { _ = await wizard.generateInstallToken() }
                }
                .disabled(wizard.isWorking || wizard.name.trimmingCharacters(in: .whitespaces).isEmpty)
            }
        }
        .guildCardStyle()
    }

    // MARK: Step 2 — Install

    private var step2InstallView: some View {
        let expired = wizard.isTokenExpired()
        let remainingMins = max(0, Int((wizard.remainingTokenSeconds() + 59) / 60))

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if let enrolment = wizard.enrolment {
                HStack {
                    Text(MacL10n.string("mac.admin.nodes.tokenReady", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(expired ? Color.ghStatusCritical : Color.ghStatusSuccess)
                    Spacer()
                    if expired {
                        GuildStatusBadge(MacL10n.string("mac.node.wizard.tokenExpired", locale: locale), tone: .critical, icon: .alertCritical)
                    } else {
                        GuildStatusBadge(
                            MacL10n.string("mac.node.wizard.tokenCountdown", locale: locale, args: [String(remainingMins)]),
                            tone: .info,
                            icon: .clockEta
                        )
                    }
                }

                if wizard.os == .windows {
                    Text(MacL10n.string("mac.node.wizard.windowsElevatedHint", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }

                Text(enrolment.installCommand)
                    .font(.ghMonoSmall)
                    .foregroundStyle(Color.ghTerminalText)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghTerminalSurface)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))

                HStack(spacing: GuildTokens.Spacing.s2) {
                    Button(MacL10n.string(copiedCommand ? "common.copied" : "common.copy", locale: locale)) {
                        #if canImport(AppKit)
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString(enrolment.installCommand, forType: .string)
                        #endif
                        copiedCommand = true
                    }
                    .disabled(expired)

                    if expired {
                        Button(MacL10n.string("mac.node.wizard.makeNewToken", locale: locale)) {
                            copiedCommand = false
                            Task { _ = await wizard.makeNewToken() }
                        }
                        .disabled(wizard.isWorking)
                    }

                    Spacer()

                    Text(MacL10n.string("mac.node.wizard.runbookLink", locale: locale, args: [enrolment.runbookLink]))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }

                HStack {
                    Button(MacL10n.string("common.back", locale: locale)) {
                        wizard.currentStep = .choose
                    }
                    Spacer()
                    Button(MacL10n.string("mac.node.wizard.nextWait", locale: locale)) {
                        Task { await wizard.advanceToWaitAndRefresh() }
                    }
                    .disabled(expired || wizard.isWorking)
                }
            }
        }
        .guildCardStyle()
    }

    // MARK: Step 3 — Wait for the node

    private var step3WaitView: some View {
        let nodeName = wizard.connectedNode?.name ?? wizard.name
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.node.wizard.waiting", locale: locale, args: [nodeName]))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                Button(MacL10n.string("common.refresh", locale: locale)) {
                    Task { _ = await wizard.pollNodeChecks() }
                }
                .disabled(wizard.isWorking)
            }

            ForEach(wizard.waitChecks) { check in
                HStack(spacing: GuildTokens.Spacing.s2) {
                    (check.passed ? GuildIcon.checkCircle : (check.failed ? GuildIcon.alertCritical : GuildIcon.clockEta)).swiftUIImage
                        .foregroundStyle(check.passed ? Color.ghStatusSuccess : (check.failed ? Color.ghStatusCritical : Color.ghStatusInfo))
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string("mac.node.wizard.check.\(check.key)", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        if !check.detail.isEmpty {
                            Text(check.detail)
                                .font(.ghCaption)
                                .foregroundStyle(check.failed ? Color.ghStatusCritical : Color.ghTextSecondary)
                        }
                    }
                    Spacer()
                }
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfaceSecondary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
            }

            HStack {
                Button(MacL10n.string("common.back", locale: locale)) {
                    wizard.currentStep = .install
                }
                Spacer()
                Button(MacL10n.string("mac.node.wizard.runSmoke", locale: locale)) {
                    Task { _ = await wizard.runSmokeJob() }
                }
                .disabled(!wizard.allWaitChecksPassed || wizard.isWorking)
            }
        }
        .guildCardStyle()
    }

    // MARK: Step 4 — Smoke job

    private var step4SmokeJobView: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            if let smoke = wizard.smokeResult {
                HStack {
                    GuildStatusBadge(
                        smoke.passed
                            ? MacL10n.string("mac.node.wizard.smokePassed", locale: locale)
                            : MacL10n.string("mac.node.wizard.smokeFailed", locale: locale),
                        tone: smoke.passed ? .success : .critical,
                        icon: smoke.passed ? .checkCircle : .alertCritical
                    )
                    Text("\(smoke.jobID) · exit \(smoke.exitCode)")
                        .font(.ghMonoSmall)
                        .foregroundStyle(Color.ghTextSecondary)
                    Spacer()
                }

                ScrollView {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        ForEach(Array(smoke.logLines.enumerated()), id: \.offset) { _, line in
                            Text(line)
                                .font(.ghMonoSmall)
                                .foregroundStyle(Color.ghTerminalText)
                                .frame(maxWidth: .infinity, alignment: .leading)
                        }
                    }
                    .padding(GuildTokens.Spacing.s3)
                }
                .frame(minHeight: 140, maxHeight: 220)
                .background(Color.ghTerminalSurface)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))

                HStack {
                    Button(MacL10n.string("common.retry", locale: locale)) {
                        Task { _ = await wizard.runSmokeJob() }
                    }
                    .disabled(wizard.isWorking)
                    Spacer()
                    Button(MacL10n.string("common.done", locale: locale)) {
                        onFinished(wizard.connectedNode)
                    }
                    .disabled(!smoke.passed)
                }
            } else {
                Button(MacL10n.string("mac.node.wizard.runSmoke", locale: locale)) {
                    Task { _ = await wizard.runSmokeJob() }
                }
                .disabled(wizard.isWorking)
            }
        }
        .guildCardStyle()
    }
}
