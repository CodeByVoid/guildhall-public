// GuildHallMacCore — Collapsible Catch-up Card header (Summary / Next steps / Blockers from
// reporter runs) and Escape-dismissible collaboration sheets (Pin Decision, Tag Members,
// Branch Thread, Inline Comment, Edit Catch-up).
// Spec: Dev Plan §7.4, §22 WP-142; Master Plan P7, 7.1.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct CatchUpCardView: View {
    @Bindable public var viewModel: ThreadViewModel
    public let locale: GuildLocale

    public init(viewModel: ThreadViewModel, locale: GuildLocale) {
        self.viewModel = viewModel
        self.locale = locale
    }

    public var body: some View {
        if let card = viewModel.threadState.catchUp, let sections = viewModel.catchUpSections {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s2) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    GuildIcon.brief.swiftUIImage
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghBrandPrimary)
                    Text(MacL10n.string("mac.thread.catchup.title", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)

                    if card.coversUpToSeq > 0 {
                        GuildStatusBadge(
                            MacL10n.string("mac.thread.catchup.coversUpTo", locale: locale, args: [String(card.coversUpToSeq)]),
                            tone: .info
                        )
                    }
                    if !card.updatedBy.isEmpty {
                        Text(MacL10n.string("mac.thread.catchup.updatedBy", locale: locale, args: [card.updatedBy]))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }

                    Spacer()

                    Button(MacL10n.string("mac.thread.catchup.edit", locale: locale)) {
                        viewModel.activeSheet = .editCatchUp
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)

                    Button(MacL10n.string(viewModel.isCatchUpExpanded ? "mac.thread.catchup.collapse" : "mac.thread.catchup.expand", locale: locale)) {
                        viewModel.isCatchUpExpanded.toggle()
                    }
                    .buttonStyle(.plain)
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghBrandPrimary)
                }

                if viewModel.isCatchUpExpanded {
                    HStack(alignment: .top, spacing: GuildTokens.Spacing.s4) {
                        if !sections.summaryLines.isEmpty {
                            sectionBlock(
                                titleKey: "mac.thread.catchup.summarySection",
                                lines: sections.summaryLines,
                                tone: Color.ghTextPrimary
                            )
                        }
                        if !sections.nextStepLines.isEmpty {
                            sectionBlock(
                                titleKey: "mac.thread.catchup.nextStepsSection",
                                lines: sections.nextStepLines,
                                tone: Color.ghStatusInfo
                            )
                        }
                        if !sections.blockerLines.isEmpty {
                            sectionBlock(
                                titleKey: "mac.thread.catchup.blockersSection",
                                lines: sections.blockerLines,
                                tone: Color.ghStatusWarning
                            )
                        }
                    }
                }
            }
            .padding(GuildTokens.Spacing.s3)
            .background(Color.ghBrandPrimaryTint)
            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
            .overlay(
                RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                    .strokeBorder(Color.ghBrandPrimaryBorder, lineWidth: 1)
            )
        }
    }

    private func sectionBlock(titleKey: String, lines: [String], tone: Color) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
            Text(MacL10n.string(titleKey, locale: locale))
                .font(.ghMicro)
                .foregroundStyle(tone)
            ForEach(Array(lines.enumerated()), id: \.offset) { _, line in
                Text("• \(line)")
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextPrimary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

/// Collaboration action modal container supporting Esc dismissal (Dev Plan §7.4).
public struct ThreadCollaborationSheetView: View {
    @Bindable public var viewModel: ThreadViewModel
    public let action: ThreadSheetAction
    public let locale: GuildLocale

    @State private var whatText: String = ""
    @State private var whyText: String = ""
    @State private var branchTitle: String = ""
    @State private var branchVisibility: Guildhall_V1_ThreadVisibility = .shared
    @State private var tagAll: Bool = false
    @State private var selectedMemberIDs: Set<String> = []
    @State private var commentText: String = ""
    @State private var catchUpDraft: String = ""

    public init(viewModel: ThreadViewModel, action: ThreadSheetAction, locale: GuildLocale) {
        self.viewModel = viewModel
        self.action = action
        self.locale = locale
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s4) {
            switch action {
            case .pinDecision(let messageID, let suggestedWhat):
                pinDecisionBody(messageID: messageID, suggestedWhat: suggestedWhat)
            case .tagMembers(let messageID):
                tagMembersBody(messageID: messageID)
            case .branchThread(let fromSeq):
                branchThreadBody(fromSeq: fromSeq)
            case .addComment(let replyToID, let replyToSeq):
                addCommentBody(replyToID: replyToID, replyToSeq: replyToSeq)
            case .editCatchUp:
                editCatchUpBody
            }
        }
        .padding(GuildTokens.Spacing.s6)
        .frame(minWidth: 420)
        .background(Color.ghSurfaceElevated)
        .onAppear {
            switch action {
            case .pinDecision(_, let suggested):
                whatText = suggested
            case .editCatchUp:
                catchUpDraft = viewModel.threadState.catchUp?.text ?? ""
            default:
                break
            }
        }
        .onExitCommand {
            viewModel.activeSheet = nil
        }
    }

    private func pinDecisionBody(messageID: String, suggestedWhat: String) -> some View {
        _ = suggestedWhat
        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.thread.sheet.pinDecision.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            Text(MacL10n.string("mac.thread.sheet.pinDecision.what", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextSecondary)
            TextField("", text: $whatText)
                .textFieldStyle(.roundedBorder)

            Text(MacL10n.string("mac.thread.sheet.pinDecision.why", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextSecondary)
            TextField("", text: $whyText)
                .textFieldStyle(.roundedBorder)

            sheetFooter(submitTitleKey: "mac.thread.action.pinDecision", disabled: whatText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty) {
                Task { _ = await viewModel.pinDecision(messageID: messageID, what: whatText, why: whyText) }
            }
        }
    }

    private func tagMembersBody(messageID: String) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.thread.sheet.tag.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            Toggle(MacL10n.string("mac.thread.sheet.tag.everyone", locale: locale), isOn: $tagAll)
                .font(.ghBodyCompact)

            if !tagAll {
                ForEach(viewModel.projectMembers) { member in
                    Toggle(member.name, isOn: Binding(
                        get: { selectedMemberIDs.contains(member.id) },
                        set: { checked in
                            if checked { selectedMemberIDs.insert(member.id) }
                            else { selectedMemberIDs.remove(member.id) }
                        }
                    ))
                    .font(.ghBodyCompact)
                }
            }

            sheetFooter(submitTitleKey: "mac.thread.sheet.tag.submit", disabled: !tagAll && selectedMemberIDs.isEmpty) {
                Task { _ = await viewModel.tagMembers(memberIDs: Array(selectedMemberIDs).sorted(), all: tagAll, messageID: messageID) }
            }
        }
    }

    private func branchThreadBody(fromSeq: Int64) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.thread.sheet.branch.title", locale: locale, args: [String(fromSeq)]))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)

            Text(MacL10n.string("mac.thread.sheet.branch.newTitle", locale: locale))
                .font(.ghLabel)
                .foregroundStyle(Color.ghTextSecondary)
            TextField("", text: $branchTitle)
                .textFieldStyle(.roundedBorder)

            Picker(MacL10n.string("thread.new.visibility", locale: locale), selection: $branchVisibility) {
                Text(MacL10n.string("thread.visibility.shared", locale: locale)).tag(Guildhall_V1_ThreadVisibility.shared)
                Text(MacL10n.string("thread.visibility.private", locale: locale)).tag(Guildhall_V1_ThreadVisibility.private)
            }
            .pickerStyle(.segmented)

            sheetFooter(submitTitleKey: "mac.thread.sheet.branch.create", disabled: branchTitle.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty) {
                Task { _ = await viewModel.branchThread(fromSeq: fromSeq, title: branchTitle, visibility: branchVisibility) }
            }
        }
    }

    private func addCommentBody(replyToID: String, replyToSeq: Int64?) -> some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.thread.sheet.comment.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)
            if let seq = replyToSeq {
                Text(MacL10n.string("mac.thread.replyTo", locale: locale, args: [String(seq)]))
                    .font(.ghCaption)
                    .foregroundStyle(Color.ghTextSecondary)
            }
            TextEditor(text: $commentText)
                .font(.ghBody)
                .frame(minHeight: 80)
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )

            sheetFooter(submitTitleKey: "mac.thread.sheet.comment.submit", disabled: commentText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty) {
                Task { _ = await viewModel.addComment(text: commentText, replyToID: replyToID) }
            }
        }
    }

    private var editCatchUpBody: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.thread.catchup.title", locale: locale))
                .font(.ghTitle)
                .foregroundStyle(Color.ghTextPrimary)
            TextEditor(text: $catchUpDraft)
                .font(.ghBodyCompact)
                .frame(minHeight: 140)
                .overlay(
                    RoundedRectangle(cornerRadius: GuildTokens.Radii.input, style: .continuous)
                        .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                )
            sheetFooter(submitTitleKey: "mac.thread.queued.save", disabled: catchUpDraft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty) {
                Task { _ = await viewModel.saveCatchUpCard(text: catchUpDraft) }
            }
        }
    }

    private func sheetFooter(submitTitleKey: String, disabled: Bool, onSubmit: @escaping () -> Void) -> some View {
        HStack {
            Spacer()
            Button(MacL10n.string("mac.thread.queued.cancel", locale: locale)) {
                viewModel.activeSheet = nil
            }
            .keyboardShortcut(.cancelAction)

            Button(MacL10n.string(submitTitleKey, locale: locale), action: onSubmit)
                .buttonStyle(.borderedProminent)
                .disabled(disabled)
                .keyboardShortcut(.defaultAction)
        }
    }
}
