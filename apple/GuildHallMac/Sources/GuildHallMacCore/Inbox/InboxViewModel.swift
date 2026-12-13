// GuildHallMacCore — P09 Unified Inbox ViewModel:
// - Filter tabs: All / Approvals & Sign-offs / Mentions & Replies / Handovers & Transfers / Unread
// - Feishu red-line & release approvals: read-only status + "Open in Feishu" link ONLY (R6 — ZERO Approve button!)
// - V6 Ownership Transfer acceptance card (24 h countdown + AcceptOwnershipTransfer)
// - Release Manager SignOffRelease cards (never labelled Approve, R6)
// - Two-person confirmation cards (ConfirmTwoPersonAction with R30 non-self guard)
// - Mark read / mark all read & instant deep-link navigation to thread/seq, run, or backlog item.
// Spec: Dev Plan §7.4, §14.1, §22 WP-144; Master Plan R6, R29, R30, R31, Part 7.11.

import Foundation
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

public enum InboxFilterTab: String, CaseIterable, Sendable, Identifiable {
    case all
    case approvals
    case mentions
    case handovers
    case unread

    public var id: String { rawValue }

    public var titleKey: String {
        switch self {
        case .all: return "mac.inbox.tab.all"
        case .approvals: return "mac.inbox.tab.approvals"
        case .mentions: return "mac.inbox.tab.mentions"
        case .handovers: return "mac.inbox.tab.handovers"
        case .unread: return "mac.inbox.tab.unread"
        }
    }
}

@Observable
@MainActor
public final class InboxViewModel {
    public let appStore: AppStore
    private let service: any InboxServiceClient
    public let timeZone: TimeZone

    public var activeTab: InboxFilterTab = .all
    public private(set) var fetchedNotifications: [NotificationRecord] = []
    public private(set) var fetchedFeishuApprovals: [FeishuApprovalCardRecord] = []
    public private(set) var fetchedTwoPersonRequests: [TwoPersonRequestRecord] = []
    public private(set) var fetchedHandovers: [HandoverRecord] = []
    public private(set) var localSignOffOverrides: [String: SignOffRequestRecord] = [:]
    public private(set) var localTransferOverride: OwnershipTransferRecord?

    public var isLoading: Bool = false
    public var busyItemID: String?
    public var errorMessage: String?

    public init(
        appStore: AppStore,
        service: (any InboxServiceClient)? = nil,
        timeZone: TimeZone = .current
    ) {
        self.appStore = appStore
        self.timeZone = timeZone
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCInboxServiceClient(rpc: rpc)
        } else {
            self.service = FakeInboxServiceClient(callerMemberID: appStore.currentMember?.id ?? "mem_me")
        }
    }

    public var roleSet: MacMemberRoleSet {
        MacMemberRoleSet.from(
            member: appStore.currentMember,
            effectiveRoleNames: appStore.effectiveRoleNames,
            isOwner: appStore.isOwner
        )
    }

    // MARK: - Merged Live & Fetched Inbox Data

    /// All notifications merged from `InboxStore` and `NotificationService.List`, newest first.
    public var allNotifications: [NotificationRecord] {
        var byID: [String: NotificationRecord] = [:]
        for n in fetchedNotifications { byID[n.id] = n }
        for n in appStore.inboxStore.state.notifications { byID[n.id] = n }
        return byID.values.sorted { lhs, rhs in
            if lhs.at != rhs.at { return lhs.at > rhs.at }
            return lhs.id < rhs.id
        }
    }

    public var unreadCount: Int {
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        return allNotifications.filter { $0.state == unreadEnum }.count
    }

    /// Feishu red-line & release approvals (strictly read-only status + `"Open in Feishu"`, R6).
    public var feishuApprovals: [FeishuApprovalCardRecord] {
        var byID: [String: FeishuApprovalCardRecord] = [:]
        for card in fetchedFeishuApprovals {
            byID[card.approvalID] = card
        }
        // Also surface any live thread-level Feishu approvals from open threads.
        for (threadID, tState) in appStore.threadStore.statesByThreadID {
            for appr in tState.approvals where !appr.approvalID.isEmpty {
                if byID[appr.approvalID] == nil {
                    byID[appr.approvalID] = FeishuApprovalCardRecord(
                        approvalID: appr.approvalID,
                        category: appr.category,
                        state: appr.state,
                        feishuInstance: appr.feishuInstance,
                        summary: appr.summary,
                        deadlineMs: appr.deadline,
                        threadID: threadID
                    )
                }
            }
        }
        return byID.values.sorted { $0.approvalID < $1.approvalID }
    }

    /// Returns the ONLY allowed user action titles for a Feishu red-line/release approval card (R6).
    /// Strictly NEVER includes "Approve".
    public func feishuApprovalActionLabels(for card: FeishuApprovalCardRecord, locale: GuildLocale) -> [String] {
        _ = card
        return [MacL10n.string("mac.inbox.openInFeishu", locale: locale)]
    }

    /// Release Manager sign-off cards (R6 — "Sign off release" / "Decline", never labelled "Approve").
    public var signoffCards: [SignOffRequestRecord] {
        var byID: [String: SignOffRequestRecord] = [:]
        for card in appStore.inboxStore.state.signoffCards {
            byID[card.requestID] = card
        }
        for (id, card) in localSignOffOverrides {
            byID[id] = card
        }
        return byID.values.sorted { $0.expiresAt > $1.expiresAt }
    }

    public var canSignOffRelease: Bool {
        roleSet.isReleaseManager || roleSet.isOwner
    }

    /// Pending V6 Ownership Transfer (Part 7.11 — 24 h acceptance window for target super_admin).
    public var pendingOwnershipTransfer: OwnershipTransferRecord? {
        localTransferOverride
            ?? appStore.inboxStore.state.pendingTransfer
            ?? appStore.hubStatusStore.hubState.ownershipTransfer
    }

    public func isOwnershipTransferPending(_ transfer: OwnershipTransferRecord) -> Bool {
        let pendingState = Guildhall_V1_OwnershipTransferState.pending.protoEnumName
        return transfer.state.isEmpty || transfer.state == pendingState
    }

    public func canAcceptOwnershipTransfer(_ transfer: OwnershipTransferRecord, nowMs: Int64? = nil) -> Bool {
        guard isOwnershipTransferPending(transfer) else { return false }
        let now = nowMs ?? appStore.clock.nowMs()
        if transfer.expiresAt > 0 && now > transfer.expiresAt {
            return false
        }
        guard let meID = appStore.currentMember?.id, !meID.isEmpty else { return false }
        return transfer.to?.memberID == meID
    }

    public func ownershipCountdownText(for transfer: OwnershipTransferRecord, locale: GuildLocale, nowMs: Int64? = nil) -> String {
        let now = nowMs ?? appStore.clock.nowMs()
        if transfer.expiresAt <= 0 {
            return ""
        }
        let remainingSec = (transfer.expiresAt - now) / 1000
        if remainingSec <= 0 {
            return MacL10n.string("mac.inbox.ownership.expired", locale: locale)
        }
        let formatted = GuildL10n.formatCountdown(remainingSeconds: remainingSec, locale: locale)
        return MacL10n.string("mac.inbox.ownership.countdown", locale: locale, args: [formatted])
    }

    /// Two-person confirmation cards (R30 — non-self check enforced).
    public var twoPersonRequests: [TwoPersonRequestRecord] {
        var byID: [String: TwoPersonRequestRecord] = [:]
        for req in appStore.hubStatusStore.hubState.pendingTwoPerson {
            byID[req.id] = req
        }
        for req in fetchedTwoPersonRequests {
            byID[req.id] = req
        }
        return byID.values.sorted { $0.initiatedAt > $1.initiatedAt }
    }

    public func isTwoPersonActionable(_ req: TwoPersonRequestRecord) -> Bool {
        let pendingState = Guildhall_V1_TwoPersonState.pending.protoEnumName
        return req.state.isEmpty || req.state == pendingState
    }

    public func isCallerTwoPersonInitiator(_ req: TwoPersonRequestRecord) -> Bool {
        guard let meID = appStore.currentMember?.id, !meID.isEmpty else { return false }
        return req.initiator?.memberID == meID
    }

    /// R30: A second person (never the initiator) with the required role confirms a two-person action.
    public func canConfirmTwoPerson(_ req: TwoPersonRequestRecord) -> Bool {
        guard isTwoPersonActionable(req) else { return false }
        guard !isCallerTwoPersonInitiator(req) else { return false }
        if req.needsSuperAdmin {
            return roleSet.isSuperAdmin || roleSet.isOwner
        }
        return roleSet.isAdmin || roleSet.isReleaseManager || roleSet.isSuperAdmin
    }

    /// Handover checklists merged from `HubState` and `AdminService.GetHandover`.
    public var handovers: [HandoverRecord] {
        var byID: [String: HandoverRecord] = [:]
        for h in appStore.hubStatusStore.hubState.handovers { byID[h.handoverID] = h }
        for h in fetchedHandovers { byID[h.handoverID] = h }
        return byID.values.sorted { $0.openItems > $1.openItems }
    }

    // MARK: - Filtered Tab Views

    public var showOwnershipSection: Bool {
        guard pendingOwnershipTransfer != nil else { return false }
        return activeTab == .all || activeTab == .handovers || activeTab == .unread
    }

    public var showApprovalsSection: Bool {
        guard !feishuApprovals.isEmpty || !signoffCards.isEmpty || !twoPersonRequests.isEmpty else { return false }
        return activeTab == .all || activeTab == .approvals
    }

    public var showHandoversSection: Bool {
        guard !handovers.isEmpty else { return false }
        return activeTab == .all || activeTab == .handovers
    }

    public var filteredNotifications: [NotificationRecord] {
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        switch activeTab {
        case .all:
            return allNotifications
        case .unread:
            return allNotifications.filter { $0.state == unreadEnum }
        case .approvals:
            return allNotifications.filter { isApprovalKind($0.kind) }
        case .mentions:
            return allNotifications.filter { isMentionOrReplyKind($0.kind) }
        case .handovers:
            return allNotifications.filter { isHandoverOrTransferKind($0.kind) }
        }
    }

    public func count(for tab: InboxFilterTab) -> Int {
        switch tab {
        case .all:
            let transferCount = pendingOwnershipTransfer != nil ? 1 : 0
            return allNotifications.count + feishuApprovals.count + signoffCards.count + twoPersonRequests.count + handovers.count + transferCount
        case .approvals:
            return feishuApprovals.count + signoffCards.count + twoPersonRequests.count
                + allNotifications.filter { isApprovalKind($0.kind) }.count
        case .mentions:
            return allNotifications.filter { isMentionOrReplyKind($0.kind) }.count
        case .handovers:
            let transferCount = pendingOwnershipTransfer != nil ? 1 : 0
            return handovers.count + transferCount + allNotifications.filter { isHandoverOrTransferKind($0.kind) }.count
        case .unread:
            return unreadCount
        }
    }

    // MARK: - Actions & Mutations

    public func load() async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let notifResp = try await service.listNotifications(states: [])
            fetchedNotifications = notifResp.notifications
            appStore.inboxStore.replaceNotifications(notifResp.notifications, unread: notifResp.unread)

            let approvals = try await service.listFeishuApprovals()
            fetchedFeishuApprovals = approvals

            if roleSet.isAdmin || roleSet.isReleaseManager || roleSet.isSuperAdmin {
                if let tp = try? await service.listTwoPersonActions(states: []) {
                    fetchedTwoPersonRequests = tp
                }
            }
            if let meID = appStore.currentMember?.id, !meID.isEmpty,
               let hList = try? await service.listHandovers(memberID: meID)
            {
                fetchedHandovers = hList
            }
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func markRead(id: String) async {
        busyItemID = id
        errorMessage = nil
        defer { busyItemID = nil }
        do {
            _ = try await service.markRead(ids: [id])
            let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
            if let idx = fetchedNotifications.firstIndex(where: { $0.id == id }) {
                fetchedNotifications[idx].state = readEnum
            }
            appStore.inboxStore.markNotificationsRead(ids: [id])
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func markAllRead() async {
        busyItemID = "__all__"
        errorMessage = nil
        defer { busyItemID = nil }
        do {
            try await service.markAllRead()
            let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
            for idx in fetchedNotifications.indices {
                fetchedNotifications[idx].state = readEnum
            }
            appStore.inboxStore.markAllNotificationsRead()
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func signOffRelease(requestID: String, decision: Guildhall_V1_SignOffDecision, note: String = "") async {
        guard canSignOffRelease else { return }
        busyItemID = requestID
        errorMessage = nil
        defer { busyItemID = nil }
        do {
            let updated = try await service.signOffRelease(requestID: requestID, decision: decision, note: note)
            localSignOffOverrides[requestID] = updated
            appStore.inboxStore.upsertSignOff(updated)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func acceptOwnershipTransfer(transferID: String) async {
        busyItemID = transferID
        errorMessage = nil
        defer { busyItemID = nil }
        do {
            let updated = try await service.acceptOwnershipTransfer(transferID: transferID)
            localTransferOverride = updated
            appStore.inboxStore.updatePendingTransfer(updated)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func confirmTwoPersonAction(requestID: String) async {
        busyItemID = requestID
        errorMessage = nil
        defer { busyItemID = nil }
        do {
            let updated = try await service.confirmTwoPersonAction(requestID: requestID)
            upsertTwoPerson(updated)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    public func cancelTwoPersonAction(requestID: String, reason: String = "") async {
        busyItemID = requestID
        errorMessage = nil
        defer { busyItemID = nil }
        do {
            let updated = try await service.cancelTwoPersonAction(requestID: requestID, reason: reason)
            upsertTwoPerson(updated)
        } catch {
            errorMessage = error.localizedDescription
        }
    }

    // MARK: - Navigation Resolution & Formatting

    /// Resolves a notification's deep link or reference into a concrete `MacRoute` (thread/seq, run, job, backlog item, alert).
    public func route(for notification: NotificationRecord) -> MacRoute? {
        if !notification.link.isEmpty, let parsed = GuildDeepLink.parse(notification.link) {
            return MacRoute.from(deepLink: parsed)
        }
        let ref = notification.ref
        if ref.hasPrefix("thr_") {
            let seq = notification.params["seq"].flatMap(Int64.init)
            return .thread(threadID: ref, scrollToSeq: seq)
        }
        if ref.hasPrefix("run_") {
            return .runDetail(runID: ref)
        }
        if ref.hasPrefix("job_") {
            return .buildWorkspace(jobID: ref)
        }
        if ref.hasPrefix("bkl_") {
            return .backlogItem(itemID: ref)
        }
        if ref.hasPrefix("alr_") {
            return .adminHub(tab: .health, alertID: ref)
        }
        if ref.hasPrefix("prj_") {
            return .projectOverview(projectID: ref)
        }
        if notification.kind.contains("handover") {
            return .adminPeople(tab: .handovers)
        }
        return nil
    }

    public func displayTitle(for notification: NotificationRecord, locale: GuildLocale) -> String {
        if !notification.titleKey.isEmpty {
            if GuildL10n.shared.contains(key: notification.titleKey) {
                return GuildL10n.shared.icu(notification.titleKey, locale: locale, params: notification.params)
            }
            if MacL10n.supplementEntry(for: notification.titleKey) != nil {
                return MacL10n.string(notification.titleKey, locale: locale)
            }
            return notification.titleKey
        }
        return notification.ref.isEmpty ? notification.kind : "\(notification.kind) · \(notification.ref)"
    }

    public func feishuStateBadge(for state: String, locale: GuildLocale) -> (label: String, tone: GuildBadgeTone) {
        switch state.lowercased() {
        case "approved", "passed":
            return (MacL10n.string("mac.inbox.feishu.state.approved", locale: locale), .success)
        case "rejected", "denied":
            return (MacL10n.string("mac.inbox.feishu.state.rejected", locale: locale), .critical)
        case "expired":
            return (MacL10n.string("mac.inbox.feishu.state.expired", locale: locale), .neutral)
        default:
            return (MacL10n.string("mac.inbox.feishu.state.requested", locale: locale), .warning)
        }
    }

    private func upsertTwoPerson(_ updated: TwoPersonRequestRecord) {
        if let idx = fetchedTwoPersonRequests.firstIndex(where: { $0.id == updated.id }) {
            fetchedTwoPersonRequests[idx] = updated
        } else {
            fetchedTwoPersonRequests.insert(updated, at: 0)
        }
    }

    private func isApprovalKind(_ kind: String) -> Bool {
        let lower = kind.lowercased()
        return lower.contains("approval") || lower.contains("signoff") || lower.contains("two_person")
    }

    private func isHandoverOrTransferKind(_ kind: String) -> Bool {
        let lower = kind.lowercased()
        return lower.contains("handover") || lower.contains("ownership")
    }

    private func isMentionOrReplyKind(_ kind: String) -> Bool {
        let lower = kind.lowercased()
        return lower == "tag" || lower.contains("mention") || lower.contains("reply") || lower == "needs_input"
    }
}
