// GuildHallMacCore — P09 Unified Inbox View:
// - Filter tabs (All / Approvals & Sign-offs / Mentions & Replies / Handovers & Transfers / Unread)
// - Feishu red-line & release approvals: status + "Open in Feishu" ONLY (R6 — ZERO Approve button!)
// - V6 Ownership Transfer acceptance card (24 h countdown)
// - Release Manager Sign-off cards & Two-person confirmation cards
// - Handover checklist cards, mentions & notifications with mark read / mark all read & deep jump.
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan R6, R29, R30, R31.

import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitState
import SwiftUI

public struct InboxView: View {
    @Bindable public var viewModel: InboxViewModel
    public let locale: GuildLocale
    public let onNavigate: (MacRoute) -> Void

    public init(
        viewModel: InboxViewModel,
        locale: GuildLocale,
        onNavigate: @escaping (MacRoute) -> Void
    ) {
        self.viewModel = viewModel
        self.locale = locale
        self.onNavigate = onNavigate
    }

    public var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s5) {
                headerSection
                filterBar

                if let error = viewModel.errorMessage, !error.isEmpty {
                    HStack(spacing: GuildTokens.Spacing.s2) {
                        GuildIcon.alertCritical.swiftUIImage
                            .foregroundStyle(Color.ghStatusCritical)
                        Text(error)
                            .font(.ghBodyCompact)
                            .foregroundStyle(Color.ghStatusCritical)
                        Spacer()
                    }
                    .padding(GuildTokens.Spacing.s3)
                    .background(Color.ghStatusCriticalTint)
                    .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                }

                if viewModel.showOwnershipSection, let transfer = viewModel.pendingOwnershipTransfer {
                    ownershipTransferCard(transfer)
                }

                if viewModel.showApprovalsSection {
                    if !viewModel.feishuApprovals.isEmpty {
                        feishuApprovalsSection
                    }
                    if !viewModel.signoffCards.isEmpty {
                        signoffsSection
                    }
                    if !viewModel.twoPersonRequests.isEmpty {
                        twoPersonSection
                    }
                }

                if viewModel.showHandoversSection {
                    handoversSection
                }

                notificationsSection
            }
            .padding(GuildTokens.Spacing.s6)
        }
        .background(Color.ghSurfaceCanvas)
        .task {
            await viewModel.load()
        }
    }

    // MARK: - Header & Filter Tabs

    private var headerSection: some View {
        HStack(alignment: .top, spacing: GuildTokens.Spacing.s3) {
            GuildIcon.inbox.swiftUIImage
                .font(.ghTitleLarge)
                .foregroundStyle(Color.ghBrandPrimary)

            VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                HStack(spacing: GuildTokens.Spacing.s2) {
                    Text(MacL10n.string("page.p09.title", locale: locale))
                        .font(.ghTitleLarge)
                        .foregroundStyle(Color.ghTextPrimary)
                    if viewModel.unreadCount > 0 {
                        GuildStatusBadge(
                            MacL10n.string("mac.home.unreadCount", locale: locale, args: [String(viewModel.unreadCount)]),
                            tone: .info,
                            icon: .bell
                        )
                    }
                }
                Text(MacL10n.string("mac.inbox.subtitle", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
            }

            Spacer()

            HStack(spacing: GuildTokens.Spacing.s2) {
                Button {
                    Task { await viewModel.markAllRead() }
                } label: {
                    Text(MacL10n.string("mac.inbox.markAllRead", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghSurfacePrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                        )
                }
                .buttonStyle(.plain)
                .disabled(viewModel.unreadCount == 0 || viewModel.busyItemID != nil)

                Button {
                    Task { await viewModel.load() }
                } label: {
                    Text(MacL10n.string("mac.inbox.refresh", locale: locale))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(Color.ghSurfacePrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(Color.ghBorderDefault, lineWidth: 1)
                        )
                }
                .buttonStyle(.plain)
            }
        }
    }

    private var filterBar: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: GuildTokens.Spacing.s2) {
                ForEach(InboxFilterTab.allCases) { tab in
                    let isSelected = viewModel.activeTab == tab
                    let count = viewModel.count(for: tab)
                    Button {
                        viewModel.activeTab = tab
                    } label: {
                        HStack(spacing: GuildTokens.Spacing.s1) {
                            Text(MacL10n.string(tab.titleKey, locale: locale))
                                .font(.ghLabel)
                            if count > 0 {
                                Text(String(count))
                                    .font(.ghMicro)
                            }
                        }
                        .foregroundStyle(isSelected ? Color.ghBrandPrimary : Color.ghTextSecondary)
                        .padding(.horizontal, GuildTokens.Spacing.s3)
                        .padding(.vertical, GuildTokens.Spacing.s2)
                        .background(isSelected ? Color.ghBrandPrimaryTint : Color.ghSurfacePrimary)
                        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                        .overlay(
                            RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous)
                                .strokeBorder(isSelected ? Color.ghBrandPrimaryBorder : Color.ghBorderDefault, lineWidth: 1)
                        )
                    }
                    .buttonStyle(.plain)
                }
            }
        }
    }

    // MARK: - V6 Ownership Transfer Card (24 h countdown)

    private func ownershipTransferCard(_ transfer: OwnershipTransferRecord) -> some View {
        let fromName = transfer.from?.name ?? transfer.from?.memberID ?? "Owner"
        let toName = transfer.to?.name ?? transfer.to?.memberID ?? "Target"
        let countdown = viewModel.ownershipCountdownText(for: transfer, locale: locale)
        let isPending = viewModel.isOwnershipTransferPending(transfer)
        let canAccept = viewModel.canAcceptOwnershipTransfer(transfer)

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                GuildIcon.handover.swiftUIImage
                    .foregroundStyle(Color.ghStatusWarning)
                Text(MacL10n.string("mac.inbox.section.ownership", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
                if isPending && !countdown.isEmpty {
                    GuildStatusBadge(countdown, tone: .warning, icon: .clockEta)
                } else if !isPending {
                    GuildStatusBadge(MacL10n.string("mac.inbox.ownership.accepted", locale: locale), tone: .success, icon: .checkCircle)
                }
            }

            Text(MacL10n.string("mac.inbox.ownership.headline", locale: locale, args: [fromName, toName]))
                .font(.ghBody)
                .foregroundStyle(Color.ghTextPrimary)

            if isPending {
                if canAccept {
                    Button {
                        Task { await viewModel.acceptOwnershipTransfer(transferID: transfer.id) }
                    } label: {
                        Text(MacL10n.string("mac.inbox.ownership.accept", locale: locale))
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s4)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                    .buttonStyle(.plain)
                    .disabled(viewModel.busyItemID == transfer.id)
                } else {
                    Text(MacL10n.string("mac.inbox.ownership.targetOnly", locale: locale))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(GuildTokens.Spacing.s4)
        .background(Color.ghStatusWarningTint)
        .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous))
        .overlay(
            RoundedRectangle(cornerRadius: GuildTokens.Radii.card, style: .continuous)
                .strokeBorder(Color.ghStatusWarningBorder, lineWidth: 1)
        )
    }

    // MARK: - Feishu Red-Line & Release Approvals (R6: Status + "Open in Feishu" ONLY, ZERO Approve button!)

    private var feishuApprovalsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            HStack {
                Text(MacL10n.string("mac.inbox.section.feishuApprovals", locale: locale))
                    .font(.ghHeadline)
                    .foregroundStyle(Color.ghTextPrimary)
                Spacer()
            }

            Text(MacL10n.string("mac.inbox.feishu.readOnlyNote", locale: locale))
                .font(.ghCaption)
                .foregroundStyle(Color.ghTextSecondary)

            ForEach(viewModel.feishuApprovals) { card in
                let st = viewModel.feishuStateBadge(for: card.state, locale: locale)
                HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            GuildStatusBadge(st.label, tone: st.tone, icon: .signing)
                            if !card.feishuInstance.isEmpty {
                                Text(MacL10n.string("mac.inbox.feishu.instance", locale: locale, args: [card.feishuInstance]))
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                        }

                        Text(card.summary.isEmpty ? card.approvalID : card.summary)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)

                        if let deadline = card.deadlineMs, deadline > 0 {
                            let clock = GuildL10n.formatClockTime(unixMs: deadline, locale: locale, timeZone: viewModel.timeZone)
                            Text(MacL10n.string("mac.inbox.feishu.deadline", locale: locale, args: [clock]))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghTextSecondary)
                        }
                    }

                    Spacer()

                    HStack(spacing: GuildTokens.Spacing.s2) {
                        if let threadID = card.threadID, !threadID.isEmpty {
                            Button(MacL10n.string("mac.inbox.openTarget", locale: locale)) {
                                onNavigate(.thread(threadID: threadID, scrollToSeq: nil))
                            }
                            .buttonStyle(.bordered)
                        }

                        // R6: ONLY "Open in Feishu" link — NEVER an Approve button!
                        Link(MacL10n.string("mac.inbox.openInFeishu", locale: locale), destination: card.feishuURL)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghBrandOnPrimary)
                            .padding(.horizontal, GuildTokens.Spacing.s3)
                            .padding(.vertical, GuildTokens.Spacing.s2)
                            .background(Color.ghBrandPrimary)
                            .clipShape(RoundedRectangle(cornerRadius: GuildTokens.Radii.button, style: .continuous))
                    }
                }
                .guildCardStyle()
            }
        }
    }

    // MARK: - Release Manager Sign-Offs (R6: "Sign off release" / "Decline", NEVER "Approve")

    private var signoffsSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.inbox.section.signoffs", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            ForEach(viewModel.signoffCards, id: \.requestID) { card in
                let isPending = card.state.isEmpty || card.state == Guildhall_V1_SignOffState.pending.protoEnumName
                HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(MacL10n.string(
                            "mac.inbox.signoff.title",
                            locale: locale,
                            args: [card.appKey.isEmpty ? card.jobID : card.appKey, card.version, String(card.buildNumber)]
                        ))
                        .font(.ghLabel)
                        .foregroundStyle(Color.ghTextPrimary)

                        Text(MacL10n.string(
                            "mac.inbox.signoff.progress",
                            locale: locale,
                            args: [String(card.signers.count), String(max(1, card.requiredSigners))]
                        ))
                        .font(.ghCaption)
                        .foregroundStyle(Color.ghTextSecondary)

                        if isPending && !viewModel.canSignOffRelease {
                            Text(MacL10n.string("mac.inbox.signoff.roleRequired", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                        }
                    }

                    Spacer()

                    if isPending {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            if !card.threadID.isEmpty {
                                Button(MacL10n.string("mac.inbox.openTarget", locale: locale)) {
                                    onNavigate(.thread(threadID: card.threadID, scrollToSeq: nil))
                                }
                                .buttonStyle(.bordered)
                            }
                            Button(MacL10n.string("mac.inbox.signoff.decline", locale: locale)) {
                                Task { await viewModel.signOffRelease(requestID: card.requestID, decision: .decline) }
                            }
                            .buttonStyle(.bordered)
                            .disabled(!viewModel.canSignOffRelease || viewModel.busyItemID == card.requestID)

                            Button(MacL10n.string("mac.inbox.signoff.action", locale: locale)) {
                                Task { await viewModel.signOffRelease(requestID: card.requestID, decision: .signOff) }
                            }
                            .buttonStyle(.borderedProminent)
                            .disabled(!viewModel.canSignOffRelease || viewModel.busyItemID == card.requestID)
                        }
                    } else {
                        let signed = card.state == Guildhall_V1_SignOffState.signedOff.protoEnumName
                        GuildStatusBadge(
                            MacL10n.string(signed ? "mac.inbox.signoff.signed" : "mac.inbox.signoff.declined", locale: locale),
                            tone: signed ? .success : .neutral,
                            icon: signed ? .checkCircle : .killSwitch
                        )
                    }
                }
                .guildCardStyle()
            }
        }
    }

    // MARK: - Two-Person Confirmations (R30)

    private var twoPersonSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.inbox.section.twoPerson", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            ForEach(viewModel.twoPersonRequests) { req in
                let isActionable = viewModel.isTwoPersonActionable(req)
                let isSoloDelayed = req.state == Guildhall_V1_TwoPersonState.soloDelayed.protoEnumName
                let canConfirm = viewModel.canConfirmTwoPerson(req)
                let isSelf = viewModel.isCallerTwoPersonInitiator(req)

                HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(req.summary.isEmpty ? req.action : req.summary)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)

                        HStack(spacing: GuildTokens.Spacing.s2) {
                            if let initName = req.initiator?.name, !initName.isEmpty {
                                Text(MacL10n.string("mac.inbox.twoPerson.initiatedBy", locale: locale, args: [initName]))
                                    .font(.ghCaption)
                                    .foregroundStyle(Color.ghTextSecondary)
                            }
                            if !req.target.isEmpty {
                                Text(MacL10n.string("mac.inbox.twoPerson.target", locale: locale, args: [req.target]))
                                    .font(.ghMonoSmall)
                                    .foregroundStyle(Color.ghTextMuted)
                            }
                        }

                        if req.needsSuperAdmin {
                            Text(MacL10n.string("mac.inbox.twoPerson.needsSuperAdmin", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                        }

                        if isActionable && isSelf {
                            Text(MacL10n.string("mac.inbox.twoPerson.selfBlocked", locale: locale))
                                .font(.ghCaption)
                                .foregroundStyle(Color.ghStatusWarning)
                        }
                    }

                    Spacer()

                    if isActionable {
                        HStack(spacing: GuildTokens.Spacing.s2) {
                            Button(MacL10n.string("mac.inbox.twoPerson.cancel", locale: locale)) {
                                Task { await viewModel.cancelTwoPersonAction(requestID: req.id) }
                            }
                            .buttonStyle(.bordered)
                            .disabled(viewModel.busyItemID == req.id)

                            Button(MacL10n.string("mac.inbox.twoPerson.confirm", locale: locale)) {
                                Task { await viewModel.confirmTwoPersonAction(requestID: req.id) }
                            }
                            .buttonStyle(.borderedProminent)
                            .disabled(!canConfirm || viewModel.busyItemID == req.id)
                        }
                    } else if isSoloDelayed {
                        let remainingSec = max(0, ((req.soloDueAt ?? 0) - viewModel.appStore.clock.nowMs()) / 1000)
                        let cd = GuildL10n.formatCountdown(remainingSeconds: remainingSec, locale: locale)
                        GuildStatusBadge(
                            MacL10n.string("mac.inbox.twoPerson.soloDelayed", locale: locale, args: [cd]),
                            tone: .warning,
                            icon: .clockEta
                        )
                    } else {
                        let confirmed = req.state == Guildhall_V1_TwoPersonState.confirmed.protoEnumName
                            || req.state == Guildhall_V1_TwoPersonState.done.protoEnumName
                        GuildStatusBadge(
                            MacL10n.string(confirmed ? "mac.inbox.twoPerson.confirmed" : "mac.inbox.twoPerson.cancelled", locale: locale),
                            tone: confirmed ? .success : .neutral
                        )
                    }
                }
                .guildCardStyle()
            }
        }
    }

    // MARK: - Handover Checklists

    private var handoversSection: some View {
        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.inbox.section.handovers", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            ForEach(viewModel.handovers, id: \.handoverID) { handover in
                HStack(spacing: GuildTokens.Spacing.s3) {
                    GuildIcon.handover.swiftUIImage
                        .foregroundStyle(Color.ghBrandPrimary)

                    VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                        Text(handover.handoverID)
                            .font(.ghLabel)
                            .foregroundStyle(Color.ghTextPrimary)
                        Text(handover.completed
                            ? MacL10n.string("mac.inbox.handover.completed", locale: locale)
                            : MacL10n.string("mac.inbox.handover.openItems", locale: locale, args: [String(handover.openItems)]))
                            .font(.ghCaption)
                            .foregroundStyle(Color.ghTextSecondary)
                    }

                    Spacer()

                    Button(MacL10n.string("mac.inbox.handover.openAdmin", locale: locale)) {
                        onNavigate(.adminPeople(tab: .handovers))
                    }
                    .buttonStyle(.bordered)
                }
                .guildCardStyle()
            }
        }
    }

    // MARK: - Mentions, Replies & Notifications

    private var notificationsSection: some View {
        let items = viewModel.filteredNotifications
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName

        return VStack(alignment: .leading, spacing: GuildTokens.Spacing.s3) {
            Text(MacL10n.string("mac.inbox.section.notifications", locale: locale))
                .font(.ghHeadline)
                .foregroundStyle(Color.ghTextPrimary)

            if items.isEmpty && !viewModel.showApprovalsSection && !viewModel.showOwnershipSection && !viewModel.showHandoversSection {
                GuildEmptyStateView(
                    icon: .inbox,
                    title: MacL10n.string("inbox.empty", locale: locale),
                    detail: MacL10n.string("mac.inbox.empty", locale: locale)
                )
                .frame(minHeight: 180)
                .guildCardStyle()
            } else if items.isEmpty {
                Text(MacL10n.string("mac.inbox.empty", locale: locale))
                    .font(.ghBodyCompact)
                    .foregroundStyle(Color.ghTextSecondary)
                    .guildCardStyle()
            } else {
                ForEach(items) { notif in
                    let isUnread = notif.state == unreadEnum
                    let targetRoute = viewModel.route(for: notif)

                    HStack(alignment: .center, spacing: GuildTokens.Spacing.s3) {
                        GuildStatusBadge(
                            notif.kind,
                            tone: isUnread ? .info : .neutral,
                            icon: iconForNotification(notif.kind)
                        )

                        VStack(alignment: .leading, spacing: GuildTokens.Spacing.s1) {
                            Text(viewModel.displayTitle(for: notif, locale: locale))
                                .font(isUnread ? .ghLabel : .ghBodyCompact)
                                .foregroundStyle(Color.ghTextPrimary)

                            if notif.at > 0 {
                                Text(GuildL10n.formatClockTime(unixMs: notif.at, locale: locale, timeZone: viewModel.timeZone))
                                    .font(.ghMicro)
                                    .foregroundStyle(Color.ghTextMuted)
                            }
                        }

                        Spacer()

                        HStack(spacing: GuildTokens.Spacing.s2) {
                            if isUnread {
                                Button(MacL10n.string("mac.inbox.markRead", locale: locale)) {
                                    Task { await viewModel.markRead(id: notif.id) }
                                }
                                .buttonStyle(.bordered)
                                .disabled(viewModel.busyItemID == notif.id)
                            }
                            if let targetRoute {
                                Button(MacL10n.string("mac.inbox.openTarget", locale: locale)) {
                                    if isUnread {
                                        Task { await viewModel.markRead(id: notif.id) }
                                    }
                                    onNavigate(targetRoute)
                                }
                                .buttonStyle(.borderedProminent)
                            }
                        }
                    }
                    .guildCardStyle()
                }
            }
        }
    }

    private func iconForNotification(_ kind: String) -> GuildIcon {
        let lower = kind.lowercased()
        if lower.contains("alert") { return .alertWarning }
        if lower.contains("job") || lower.contains("build") { return .buildQueue }
        if lower.contains("signoff") || lower.contains("approval") { return .signing }
        if lower.contains("handover") || lower.contains("ownership") { return .handover }
        return .comment
    }
}
