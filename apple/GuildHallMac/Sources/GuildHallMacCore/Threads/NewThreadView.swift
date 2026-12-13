// GuildHallMacCore — P06 New thread view: project selector (pre-filled from P04), thread title,
// optional initial prompt, agent/executor picker, Shared vs Private visibility selector with mandatory
// bilingual private-thread notice (D2), optional nullable Unlimited budget field (R50), and idempotent submit.
// Spec: Dev Plan §7.4, §14.1, §22 WP-141; Master Plan 19.3, D2, R50.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct NewThreadView: View {
    @Bindable public var viewModel: NewThreadViewModel
    public let locale: GuildLocale
    public let onCancel: () -> Void

    public init(
        viewModel: NewThreadViewModel,
        locale: GuildLocale,
        onCancel: @escaping () -> Void = {}
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onCancel = onCancel
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                headerSection

                VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
                    visibilitySection

                    if viewModel.isPrivateNoticeVisible {
                        privateNoticeBanner
                    }

                    projectPickerSection
                    titleSection
                    agentProfileSection
                    initialPromptSection
                    budgetSection

                    if let validationError = viewModel.validationError {
                        errorCallout(validationError)
                    }
                    if let submitError = viewModel.submitError {
                        errorCallout(submitError)
                    }

                    actionFooter
                }
                .guildCardStyle()
            }
            .frame(maxWidth: 720, alignment: .leading)
            .padding(GuildTokens.Spacing.s6)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color.ghSurfaceCanvas)
    }

    // MARK: - Header

    private var headerSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(MacL10n.string("thread.new.title", locale: locale))
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghTextPrimary)
            Text(MacL10n.string("mac.newThread.subtitle", locale: locale))
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghTextSecondary)
        }
    }

    // MARK: - Visibility Selector (Shared vs Private only — Master Plan 19.3)

    private var visibilitySection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            Text(MacL10n.string("thread.new.visibility", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)

            HStack(spacing: GuildTokens.Spacing.s3) {
                visibilityOptionCard(
                    choice: .shared,
                    icon: .thread,
                    title: MacL10n.string("mac.newThread.visibility.sharedTitle", locale: locale),
                    detail: MacL10n.string("mac.newThread.visibility.sharedDesc", locale: locale)
                )
                visibilityOptionCard(
                    choice: .private,
                    icon: .lock,
                    title: MacL10n.string("mac.newThread.visibility.privateTitle", locale: locale),
                    detail: MacL10n.string("mac.newThread.visibility.privateDesc", locale: locale)
                )
            }
        }
    }

    private func visibilityOptionCard(
        choice: NewThreadVisibilityChoice,
        icon: GuildIcon,
        title: String,
        detail: String
    ) -> some View {
        let isSelected = viewModel.visibility == choice
        return Button {
            viewModel.visibility = choice
        } label: {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    icon.swiftUIImage
                        .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                    Text(title)
                        .font(.ghLabel)
                        .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextPrimary)
                    Spacer()
                    if isSelected {
                        GuildIcon.checkCircle.swiftUIImage
                            .foregroundStyle(Color.ghBrandPrimary)
                    }
                }
                Text(detail)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
                    .multilineTextAlignment(.leading)
            }
            .padding(GuildTokens.Spacing.s3)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfaceSecondary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                    .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
            )
        }
        .buttonStyle(.plain)
    }

    // MARK: - Mandatory Bilingual Private-Thread Notice (D2)

    private var privateNoticeBanner: some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.lock.swiftUIImage
                .font(.ghTitle)
                .foregroundStyle(Color.ghStatusWarning)
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                Text(viewModel.privateNoticeTitle(locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(viewModel.privateNoticeLead(locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)
                Text(viewModel.privateNoticeBody(locale: locale))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            Spacer()
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghStatusWarningTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
        )
    }

    // MARK: - Project Picker

    private var projectPickerSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(MacL10n.string("thread.new.project", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)

            Picker("", selection: $viewModel.selectedProjectID) {
                if viewModel.visibility == .private {
                    Text(MacL10n.string("mac.newThread.scratchProject", locale: locale))
                        .tag(Optional<String>.none)
                } else if viewModel.availableProjects.isEmpty {
                    Text(MacL10n.string("mac.newThread.projectPlaceholder", locale: locale))
                        .tag(Optional<String>.none)
                }
                ForEach(viewModel.availableProjects) { project in
                    Text(project.name).tag(Optional<String>.some(project.id))
                }
            }
            .labelsHidden()
            .frame(maxWidth: 360, alignment: .leading)
        }
    }

    // MARK: - Thread Title

    private var titleSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(MacL10n.string("mac.newThread.threadTitle", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
            TextField(
                MacL10n.string("mac.newThread.threadTitlePlaceholder", locale: locale),
                text: $viewModel.title
            )
            .textFieldStyle(.roundedBorder)
            .font(.ghBody)
        }
    }

    // MARK: - Agent / Executor Profile Picker

    private var agentProfileSection: some View {
        let projectDefaultBackend = viewModel.selectedProject?.defaultBackend ?? "hermes"
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(MacL10n.string("mac.newThread.agentProfile", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)

            Picker("", selection: $viewModel.agentProfile) {
                ForEach(AgentProfileOption.allCases) { option in
                    Text(option.label(defaultBackend: projectDefaultBackend, locale: locale))
                        .tag(option)
                }
            }
            .labelsHidden()
            .frame(maxWidth: 360, alignment: .leading)
        }
    }

    // MARK: - Initial Prompt

    private var initialPromptSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(MacL10n.string("mac.newThread.initialPrompt", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextPrimary)
            TextEditor(text: $viewModel.initialPrompt)
                .font(.ghBody)
                .frame(minHeight: 110)
                .padding(GuildTokens.Spacing.s2)
                .background(Color.ghSurfacePrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )
            Text(MacL10n.string("mac.newThread.initialPromptHint", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextMuted)
        }
    }

    // MARK: - Optional Nullable Thread Budget (R50: blank = Unlimited, zero budget warnings)

    private var budgetSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                Text(MacL10n.string("mac.newThread.budget.title", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                HStack(spacing: GuildTokens.Spacing.s1) {
                    Text(MacL10n.string("mac.newThread.budget.effective", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                    UnlimitedValueView(microAmount: viewModel.parsedBudgetCapMicro, locale: locale)
                }
            }

            TextField(
                MacL10n.string("mac.newThread.budget.placeholder", locale: locale),
                text: $viewModel.budgetDollarsText
            )
            .textFieldStyle(.roundedBorder)
            .font(.ghMono)
            .frame(maxWidth: 260)

            Text(MacL10n.string("mac.newThread.budget.helper", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
        }
    }

    // MARK: - Error Callout & Actions

    private func errorCallout(_ message: String) -> some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertCritical.swiftUIImage
                .foregroundStyle(Color.ghStatusCritical)
            Text(message)
                .font(.ghBodyCompact)
                .foregroundStyle(Color.ghStatusCritical)
            Spacer()
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghStatusCriticalTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
        )
    }

    private var actionFooter: some View {
        HStack(spacing: GuildTokens.Spacing.s3) {
            Spacer()

            Button(action: onCancel) {
                Text(MacL10n.string("common.cancel", locale: locale))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s4)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(Color.ghSurfaceSecondary)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
            .disabled(viewModel.isSubmitting)

            Button {
                Task {
                    _ = await viewModel.submit(locale: locale)
                }
            } label: {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    if viewModel.isSubmitting {
                        ProgressView().controlSize(.small)
                    }
                    Text(MacL10n.string(
                        viewModel.isSubmitting ? "mac.newThread.creating" : "thread.new.create",
                        locale: locale
                    ))
                    .font(.ghLabel)
                }
                .foregroundStyle(Color.ghBrandOnPrimary)
                .padding(.horizontal, GuildTokens.Spacing.s4)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghBrandPrimary)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
            }
            .buttonStyle(.plain)
            .disabled(viewModel.isSubmitting)
        }
        .padding(.top, GuildTokens.Spacing.s2)
    }
}
