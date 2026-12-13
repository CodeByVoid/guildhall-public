// GuildHallMacCore — P05 Thread Composer with Queue/Steer/Comment mode selector, ⌘↵ send,
// per-thread GRDB draft persistence, offline outbox badge, active-turn Stop button, and
// Queued Messages strip with inline Edit and Withdraw actions.
// Spec: Dev Plan §7.4, §7.6, §22 WP-142; Master Plan 7.1, 7.2, 7.9.

import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct ThreadComposerView: View {
    @Bindable public var viewModel: ThreadViewModel
    public let locale: GuildLocale

    public init(viewModel: ThreadViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            if !viewModel.threadState.queued.isEmpty || !viewModel.pendingOutboxMessages.isEmpty {
                queuedMessagesStrip
            }

            if !viewModel.isOnline {
                offlineHintStrip
            }

            if let replyTarget = viewModel.replyToMessage {
                replyBanner(replyTarget)
            }

            composerBox
        }
        .padding(.horizontal, GuildTokens.Spacing.s4)
        .padding(.vertical, GuildTokens.Spacing.s3)
        .background(Color.ghSurfacePrimary)
    }

    // MARK: - Queued Messages Strip (Edit / Withdraw + Offline Pending)

    private var queuedMessagesStrip: some View {
        let queued = viewModel.threadState.queued
        let offline = viewModel.pendingOutboxMessages
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                GuildIcon.clockEta.swiftUIImage
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghStatusInfo)
                Text(MacL10n.string("mac.thread.queued.header", locale: locale, args: [String(queued.count + offline.count)]))
                    .font(.ghLabel)
                    .foregroundStyle(Color.ghTextPrimary)
                if !offline.isEmpty {
                    GuildStatusBadge(
                        MacL10n.string("mac.thread.queued.offlineCount", locale: locale, args: [String(offline.count)]),
                        tone: .warning,
                        icon: .clockEta
                    )
                }
                Spacer()
            }

            ForEach(queued) { msg in
                queuedRow(msg)
            }

            ForEach(offline) { pending in
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(MacL10n.string("thread.sync.pending", locale: locale), tone: .warning, icon: .clockEta)
                    Text(pending.text)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(2)
                    Spacer()
                }
                .padding(.horizontal, GuildTokens.Spacing.s3)
                .padding(.vertical, GuildTokens.Spacing.s2)
                .background(Color.ghStatusWarningTint)
                .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
            }
        }
        .padding(GuildTokens.Spacing.s3)
        .background(Color.ghSurfaceSecondary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
        )
    }

    private func queuedRow(_ msg: MessageRecord) -> some View {
        let isEditing = (viewModel.editingQueuedMessageID == msg.id)
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            if isEditing {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    TextField("", text: $viewModel.editingQueuedMessageText)
                        .textFieldStyle(.roundedBorder)
                        .font(.ghBodyCompact)

                    Button(MacL10n.string("mac.thread.queued.save", locale: locale)) {
                        let edited = viewModel.editingQueuedMessageText
                        Task { _ = await viewModel.saveEditedQueuedMessage(messageID: msg.id, newText: edited) }
                    }
                    .buttonStyle(.borderedProminent)
                    .controlSize(.small)

                    Button(MacL10n.string("mac.thread.queued.cancel", locale: locale)) {
                        viewModel.cancelEditingQueuedMessage()
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }
            } else {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildStatusBadge(MacL10n.string("thread.status.queued", locale: locale), tone: .info)
                    Text(msg.text)
                        .font(.ghBodyCompact)
                        .foregroundStyle(Color.ghTextPrimary)
                        .lineLimit(2)
                    Spacer()

                    Button(MacL10n.string("mac.thread.queued.edit", locale: locale)) {
                        viewModel.beginEditingQueuedMessage(msg)
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)

                    Button(MacL10n.string("mac.thread.queued.withdraw", locale: locale)) {
                        Task { _ = await viewModel.withdrawQueuedMessage(messageID: msg.id) }
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }
            }
        }
        .padding(.horizontal, GuildTokens.Spacing.s3)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(Color.ghSurfacePrimary)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                .strokeBorder(Color.ghBorderSubtle, lineWidth: 1)
        )
    }

    private var offlineHintStrip: some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.alertWarning.swiftUIImage
                .font(.ghCaption)
                .foregroundStyle(Color.ghStatusWarning)
            Text(MacL10n.string("mac.thread.composer.offlineHint", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextPrimary)
            Spacer()
        }
        .padding(.horizontal, GuildTokens.Spacing.s3)
        .padding(.vertical, GuildTokens.Spacing.s2)
        .background(Color.ghStatusWarningTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
    }

    private func replyBanner(_ msg: MessageRecord) -> some View {
        HStack(spacing: GuildTokens.Spacing.s2) {
            GuildIcon.comment.swiftUIImage
                .font(.ghCaption)
                .foregroundStyle(Color.ghAccentComment)
            Text(MacL10n.string("mac.thread.replyTo", locale: locale, args: [msg.seq > 0 ? String(msg.seq) : msg.id]))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)
            Text(msg.text)
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextPrimary)
                .lineLimit(1)
            Spacer()
            Button(MacL10n.string("mac.thread.queued.cancel", locale: locale)) {
                viewModel.replyToMessage = nil
            }
            .buttonStyle(.plain)
            .font(.ghCaption)
            .foregroundStyle(Color.ghTextSecondary)
        }
        .padding(.horizontal, GuildTokens.Spacing.s3)
        .padding(.vertical, GuildTokens.Spacing.s1)
        .background(Color.ghAccentCommentTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.tag, style: .continuous))
    }

    // MARK: - Multi-Line Composer + Queue/Steer Selector + ⌘↵ Send + Stop

    private var composerBox: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
            ZStack(alignment: .topLeading) {
                TextEditor(text: $viewModel.composerText)
                    .font(.ghBody)
                    .foregroundStyle(Color.ghTextPrimary)
                    .scrollContentBackground(.hidden)
                    .frame(minHeight: 58, maxHeight: 140)
                    .padding(GuildTokens.Spacing.s2)

                if viewModel.composerText.isEmpty {
                    let placeholderKey = (viewModel.composerMode == .comment)
                        ? "mac.thread.composer.commentPlaceholder"
                        : "thread.composer.placeholder"
                    Text(MacL10n.string(placeholderKey, locale: locale))
                        .font(.ghBody)
                        .foregroundStyle(Color.ghTextMuted)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s3)
                        .allowsHitTesting(false)
                }
            }
            .background(Color.ghSurfaceSecondary)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                    .strokeBorder(
                        viewModel.composerMode == .steer
                            ? Color.ghAccentAiBorder
                            : (viewModel.composerMode == .comment ? Color.ghAccentCommentBorder : Color.ghBorderDefault),
                        lineWidth: 1
                    )
            )

            HStack(spacing: GuildTokens.Spacing.s2) {
                Picker("", selection: $viewModel.composerMode) {
                    ForEach(ThreadComposerMode.allCases) { mode in
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            if mode == .steer {
                                GuildIcon.threadSteer.swiftUIImage
                            } else if mode == .comment {
                                GuildIcon.comment.swiftUIImage
                            }
                            Text(mode.title(locale: locale))
                        }
                        .tag(mode)
                    }
                }
                .pickerStyle(.segmented)
                .frame(maxWidth: 270)

                if viewModel.isDraftSaved {
                    Text(MacL10n.string("mac.thread.composer.draftSaved", locale: locale))
                        .font(.ghMicro)
                        .foregroundStyle(Color.ghTextMuted)
                }

                Spacer()

                Text(MacL10n.string("mac.thread.composer.shortcutHint", locale: locale))
                    .font(.ghMicro)
                    .foregroundStyle(Color.ghTextMuted)

                if viewModel.threadState.runningTurn != nil {
                    Button {
                        Task { _ = await viewModel.stopRunningTurn() }
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            GuildIcon.killSwitch.swiftUIImage
                                .font(.ghCaption)
                            Text(MacL10n.string("thread.composer.stop", locale: locale))
                                .font(.ghLabel)
                        }
                        .foregroundStyle(Color.ghStatusCritical)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghStatusCriticalTint)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(Color.ghStatusCriticalBorder, lineWidth: 1)
                        )
                    }
                    .buttonStyle(.plain)
                }

                Button {
                    Task { _ = await viewModel.sendComposerMessage() }
                } label: {
                    HStack(spacing: GuildTokens.Spacing.s1) {
                        if viewModel.composerMode == .steer {
                            GuildIcon.threadSteer.swiftUIImage
                                .font(.ghCaption)
                        } else if viewModel.composerMode == .comment {
                            GuildIcon.comment.swiftUIImage
                                .font(.ghCaption)
                        }
                        Text(sendButtonTitle)
                            .font(.ghLabel)
                    }
                    .foregroundStyle(Color.ghBrandOnPrimary)
                    .padding(.horizontal, GuildTokens.Spacing.s4)
                    .padding(.vertical, GuildTokens.Spacing.s2)
                    .background(sendButtonBackground)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }
                .buttonStyle(.plain)
                .disabled(viewModel.composerText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty || viewModel.isSending)
                .keyboardShortcut(.return, modifiers: .command)
            }
        }
    }

    private var sendButtonTitle: String {
        switch viewModel.composerMode {
        case .queue: return MacL10n.string("thread.composer.send", locale: locale)
        case .steer: return MacL10n.string("thread.composer.steer", locale: locale)
        case .comment: return MacL10n.string("mac.thread.sheet.comment.submit", locale: locale)
        }
    }

    private var sendButtonBackground: Color {
        switch viewModel.composerMode {
        case .queue: return Color.ghBrandPrimary
        case .steer: return Color.ghAccentAi
        case .comment: return Color.ghAccentComment
        }
    }
}
