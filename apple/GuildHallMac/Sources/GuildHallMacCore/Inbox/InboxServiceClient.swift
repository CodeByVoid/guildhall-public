// GuildHallMacCore — Injectable Inbox RPC service protocol, live Connect RPC adapter,
// and deterministic FakeInboxServiceClient for WP-144 (P09 Inbox).
// Spec: Dev Plan §2.3, §7.4, §14.1, §22 WP-144; Master Plan R6 (Feishu-only red-line approvals,
// NEVER an Approve button), R29, R30 (two-person non-self), R31 (handover), 7.11 (ownership transfer).

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

// MARK: - Feishu Red-Line & Release Approval Card (Read-Only Status + "Open in Feishu" ONLY, R6)

/// Mirror of a Chairman / Feishu red-line or release approval flow.
/// By Master Plan R6, Guild Hall NEVER renders an Approve button or sends an approval decision:
/// it exposes only live status and the `"Open in Feishu"` deep link.
public struct FeishuApprovalCardRecord: Identifiable, Sendable, Equatable, Hashable {
    public var id: String { approvalID }
    public let approvalID: String
    public let category: String
    public let state: String
    public let feishuInstance: String
    public let summary: String
    public let deadlineMs: Int64?
    public let threadID: String?
    public let feishuURL: URL

    public init(
        approvalID: String,
        category: String = "release",
        state: String = "requested",
        feishuInstance: String = "",
        summary: String = "",
        deadlineMs: Int64? = nil,
        threadID: String? = nil,
        feishuURL: URL? = nil
    ) {
        self.approvalID = approvalID
        self.category = category
        self.state = state
        self.feishuInstance = feishuInstance
        self.summary = summary
        self.deadlineMs = deadlineMs
        self.threadID = threadID
        let instanceParam = feishuInstance.isEmpty ? approvalID : feishuInstance
        self.feishuURL = feishuURL
            ?? URL(string: "https://applink.feishu.cn/client/approval/detail?instance_code=\(instanceParam)")!
    }
}

// MARK: - Injectable Service Protocol

public protocol InboxServiceClient: Sendable {
    func listNotifications(states: [Guildhall_V1_NotificationState]) async throws -> (notifications: [NotificationRecord], unread: Int32)
    func markRead(ids: [String]) async throws -> Int32
    func markAllRead() async throws
    func signOffRelease(requestID: String, decision: Guildhall_V1_SignOffDecision, note: String) async throws -> SignOffRequestRecord
    func acceptOwnershipTransfer(transferID: String) async throws -> OwnershipTransferRecord
    func listTwoPersonActions(states: [Guildhall_V1_TwoPersonState]) async throws -> [TwoPersonRequestRecord]
    func confirmTwoPersonAction(requestID: String) async throws -> TwoPersonRequestRecord
    func cancelTwoPersonAction(requestID: String, reason: String) async throws -> TwoPersonRequestRecord
    func listFeishuApprovals() async throws -> [FeishuApprovalCardRecord]
    func listHandovers(memberID: String) async throws -> [HandoverRecord]
}

// MARK: - Live Connect RPC Adapter

public actor RPCInboxServiceClient: InboxServiceClient {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func listNotifications(states: [Guildhall_V1_NotificationState] = []) async throws -> (notifications: [NotificationRecord], unread: Int32) {
        let resp = try await rpc.listNotifications(states: states)
        return (resp.notifications.map(NotificationRecord.from), resp.unread)
    }

    public func markRead(ids: [String]) async throws -> Int32 {
        let resp = try await rpc.markNotificationsRead(ids: ids)
        return resp.unread
    }

    public func markAllRead() async throws {
        _ = try await rpc.markAllNotificationsRead()
    }

    public func signOffRelease(
        requestID: String,
        decision: Guildhall_V1_SignOffDecision,
        note: String
    ) async throws -> SignOffRequestRecord {
        let resp = try await rpc.signOffRelease(requestID: requestID, decision: decision, note: note)
        return .from(resp.request)
    }

    public func acceptOwnershipTransfer(transferID: String) async throws -> OwnershipTransferRecord {
        let resp = try await rpc.acceptOwnershipTransfer(transferID: transferID)
        return .from(resp.transfer)
    }

    public func listTwoPersonActions(states: [Guildhall_V1_TwoPersonState] = []) async throws -> [TwoPersonRequestRecord] {
        let resp = try await rpc.listTwoPersonActions(states: states)
        return resp.requests.map(TwoPersonRequestRecord.from)
    }

    public func confirmTwoPersonAction(requestID: String) async throws -> TwoPersonRequestRecord {
        let resp = try await rpc.confirmTwoPersonAction(requestID: requestID)
        return .from(resp.request)
    }

    public func cancelTwoPersonAction(requestID: String, reason: String) async throws -> TwoPersonRequestRecord {
        let resp = try await rpc.cancelTwoPersonAction(requestID: requestID, reason: reason)
        return .from(resp.request)
    }

    public func listFeishuApprovals() async throws -> [FeishuApprovalCardRecord] {
        // Feishu approvals arrive via live `thread:*` approval events & notifications; no separate write RPC exists (R6).
        return []
    }

    public func listHandovers(memberID: String) async throws -> [HandoverRecord] {
        guard !memberID.isEmpty else { return [] }
        guard let resp = try? await rpc.getHandover(memberID: memberID), resp.hasHandover else {
            return []
        }
        let h = resp.handover
        return [HandoverRecord(
            handoverID: h.id,
            memberID: h.hasMember ? h.member.memberID : memberID,
            openItems: h.openItems,
            completed: h.state == .completed,
            items: h.items.map(HandoverItemRecord.from)
        )]
    }
}

// MARK: - Deterministic Fake Inbox Service (WP-144 Acceptance Tests)

public actor FakeInboxServiceClient: InboxServiceClient {
    public private(set) var notifications: [NotificationRecord] = []
    public private(set) var feishuApprovals: [FeishuApprovalCardRecord] = []
    public private(set) var signoffsByID: [String: SignOffRequestRecord] = [:]
    public private(set) var pendingTransfer: OwnershipTransferRecord?
    public private(set) var twoPersonByID: [String: TwoPersonRequestRecord] = [:]
    public private(set) var handovers: [HandoverRecord] = []

    public private(set) var markedReadIDs: [[String]] = []
    public private(set) var markAllReadCount: Int = 0
    public private(set) var signOffCalls: [(requestID: String, decision: Guildhall_V1_SignOffDecision, note: String)] = []
    public private(set) var acceptedTransferIDs: [String] = []
    public private(set) var confirmedTwoPersonIDs: [String] = []
    public private(set) var cancelledTwoPersonIDs: [String] = []

    private var callerMemberID: String
    private var nowMs: Int64

    public init(callerMemberID: String = "mem_me", nowMs: Int64 = 1_797_120_000_000) {
        self.callerMemberID = callerMemberID
        self.nowMs = nowMs
    }

    public func setCaller(memberID: String) {
        self.callerMemberID = memberID
    }

    public func seedNotifications(_ list: [NotificationRecord]) {
        self.notifications = list
    }

    public func seedFeishuApprovals(_ list: [FeishuApprovalCardRecord]) {
        self.feishuApprovals = list
    }

    public func seedSignOff(_ card: SignOffRequestRecord) {
        self.signoffsByID[card.requestID] = card
    }

    public func seedOwnershipTransfer(_ transfer: OwnershipTransferRecord?) {
        self.pendingTransfer = transfer
    }

    public func seedTwoPersonRequest(_ request: TwoPersonRequestRecord) {
        self.twoPersonByID[request.id] = request
    }

    public func seedHandovers(_ list: [HandoverRecord]) {
        self.handovers = list
    }

    public func listNotifications(states: [Guildhall_V1_NotificationState]) async throws -> (notifications: [NotificationRecord], unread: Int32) {
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        let filtered: [NotificationRecord]
        if states.isEmpty {
            filtered = notifications
        } else {
            let names = Set(states.map(\.protoEnumName))
            filtered = notifications.filter { names.contains($0.state) }
        }
        let unread = Int32(notifications.filter { $0.state == unreadEnum }.count)
        return (filtered, unread)
    }

    public func markRead(ids: [String]) async throws -> Int32 {
        markedReadIDs.append(ids)
        let idSet = Set(ids)
        let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
        let unreadEnum = Guildhall_V1_NotificationState.unread.protoEnumName
        for idx in notifications.indices where idSet.contains(notifications[idx].id) {
            notifications[idx].state = readEnum
        }
        return Int32(notifications.filter { $0.state == unreadEnum }.count)
    }

    public func markAllRead() async throws {
        markAllReadCount += 1
        let readEnum = Guildhall_V1_NotificationState.read.protoEnumName
        for idx in notifications.indices {
            notifications[idx].state = readEnum
        }
    }

    public func signOffRelease(
        requestID: String,
        decision: Guildhall_V1_SignOffDecision,
        note: String
    ) async throws -> SignOffRequestRecord {
        signOffCalls.append((requestID, decision, note))
        var card = signoffsByID[requestID] ?? SignOffRequestRecord(requestID: requestID)
        switch decision {
        case .signOff:
            card.state = Guildhall_V1_SignOffState.signedOff.protoEnumName
            if !card.signers.contains(where: { $0.memberID == callerMemberID }) {
                card.signers.append(MemberRefState(memberID: callerMemberID, name: callerMemberID))
            }
        case .decline:
            card.state = Guildhall_V1_SignOffState.declined.protoEnumName
        default:
            break
        }
        signoffsByID[requestID] = card
        return card
    }

    public func acceptOwnershipTransfer(transferID: String) async throws -> OwnershipTransferRecord {
        guard var tr = pendingTransfer, tr.id == transferID else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "ownership transfer not found")
        }
        if tr.expiresAt > 0 && nowMs > tr.expiresAt {
            throw GuildError(code: .failedPrecondition, reason: .transferExpired, message: "ownership transfer expired")
        }
        if let targetID = tr.to?.memberID, !targetID.isEmpty, targetID != callerMemberID {
            throw GuildError(code: .permissionDenied, reason: .ownerOnly, message: "only the designated target can accept")
        }
        acceptedTransferIDs.append(transferID)
        tr.state = Guildhall_V1_OwnershipTransferState.accepted.protoEnumName
        tr.resolvedAt = nowMs
        pendingTransfer = tr
        return tr
    }

    public func listTwoPersonActions(states: [Guildhall_V1_TwoPersonState]) async throws -> [TwoPersonRequestRecord] {
        var list = Array(twoPersonByID.values)
        if !states.isEmpty {
            let names = Set(states.map(\.protoEnumName))
            list = list.filter { names.contains($0.state) }
        }
        list.sort { $0.initiatedAt > $1.initiatedAt }
        return list
    }

    public func confirmTwoPersonAction(requestID: String) async throws -> TwoPersonRequestRecord {
        guard var req = twoPersonByID[requestID] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "two-person request not found")
        }
        if req.initiator?.memberID == callerMemberID {
            throw GuildError(code: .permissionDenied, reason: .selfConfirm, message: "cannot confirm your own two-person action")
        }
        confirmedTwoPersonIDs.append(requestID)
        req.state = Guildhall_V1_TwoPersonState.confirmed.protoEnumName
        req.second = MemberRefState(memberID: callerMemberID, name: callerMemberID)
        req.secondAt = nowMs
        twoPersonByID[requestID] = req
        return req
    }

    public func cancelTwoPersonAction(requestID: String, reason: String) async throws -> TwoPersonRequestRecord {
        _ = reason
        guard var req = twoPersonByID[requestID] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "two-person request not found")
        }
        cancelledTwoPersonIDs.append(requestID)
        req.state = Guildhall_V1_TwoPersonState.cancelled.protoEnumName
        twoPersonByID[requestID] = req
        return req
    }

    public func listFeishuApprovals() async throws -> [FeishuApprovalCardRecord] {
        feishuApprovals
    }

    public func listHandovers(memberID: String) async throws -> [HandoverRecord] {
        _ = memberID
        return handovers
    }
}
