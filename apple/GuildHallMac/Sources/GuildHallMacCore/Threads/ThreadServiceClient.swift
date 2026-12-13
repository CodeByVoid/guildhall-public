// GuildHallMacCore — Injectable RPC service protocol, live RPC client adapter, and deterministic fake
// for P05 Thread (send/queue/steer, edit/withdraw queued, stop/continue/restart, resolve side effect,
// comments, reactions, pin decision, tag, branch, catch-up card, release sign-off, inspector data).
// Spec: Dev Plan §2.3, §7.4, §22 WP-142; Master Plan 7.1, 7.6, 7.9, R6.

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

/// Injectable service protocol covering every RPC performed by P05 Thread.
public protocol ThreadServiceClient: Sendable {
    func getThread(threadID: String) async throws -> Guildhall_V1_GetThreadResponse
    func getHistory(threadID: String, beforeSeq: Int64, limit: Int32) async throws -> Guildhall_V1_GetHistoryResponse
    func sendMessage(_ req: Guildhall_V1_SendMessageRequest) async throws -> Guildhall_V1_SendMessageResponse
    func editQueuedMessage(messageID: String, text: String) async throws -> Guildhall_V1_EditQueuedMessageResponse
    func withdrawQueuedMessage(messageID: String) async throws -> Guildhall_V1_WithdrawQueuedMessageResponse
    func stopTurn(threadID: String, turnID: String) async throws -> Guildhall_V1_StopTurnResponse
    func continueThread(threadID: String, note: String?) async throws -> Guildhall_V1_ContinueResponse
    func restartThread(threadID: String) async throws -> Guildhall_V1_RestartResponse
    func resolveSideEffect(id: String, action: Guildhall_V1_SideEffectAction) async throws -> Guildhall_V1_ResolveSideEffectResponse
    func addComment(threadID: String, clientMsgID: String, text: String, replyToID: String) async throws -> Guildhall_V1_AddCommentResponse
    func react(messageID: String, emoji: String, remove: Bool) async throws -> Guildhall_V1_ReactResponse
    func pinDecision(threadID: String, messageID: String, what: String, why: String) async throws -> Guildhall_V1_PinDecisionResponse
    func tagMembers(threadID: String, memberIDs: [String], all: Bool, messageID: String) async throws -> Guildhall_V1_TagResponse
    func branchThread(fromThread: String, fromSeq: Int64, title: String, visibility: Guildhall_V1_ThreadVisibility) async throws -> Guildhall_V1_BranchThreadResponse
    func getCatchUpCard(threadID: String) async throws -> Guildhall_V1_GetCatchUpCardResponse
    func editCatchUpCard(threadID: String, text: String, expectedVersion: Int64) async throws -> Guildhall_V1_EditCatchUpCardResponse
    func signOffRelease(requestID: String, decision: Guildhall_V1_SignOffDecision, note: String) async throws -> Guildhall_V1_SignOffReleaseResponse
    func listSideEffects(threadID: String) async throws -> Guildhall_V1_ListSideEffectsResponse
    func listBacklogItems(projectID: String) async throws -> Guildhall_V1_ListItemsResponse
    func listProjectMembers(projectID: String) async throws -> Guildhall_V1_ProjectServiceListMembersResponse
    func listLocks() async throws -> Guildhall_V1_ListLocksResponse
}

/// Live Connect RPC implementation delegating to `GuildKitNet.RPCClient`.
public struct RPCThreadServiceClient: ThreadServiceClient {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getThread(threadID: String) async throws -> Guildhall_V1_GetThreadResponse {
        try await rpc.getThread(threadID: threadID)
    }

    public func getHistory(threadID: String, beforeSeq: Int64, limit: Int32) async throws -> Guildhall_V1_GetHistoryResponse {
        try await rpc.getHistory(threadID: threadID, beforeSeq: beforeSeq, limit: limit)
    }

    public func sendMessage(_ req: Guildhall_V1_SendMessageRequest) async throws -> Guildhall_V1_SendMessageResponse {
        try await rpc.sendMessage(req)
    }

    public func editQueuedMessage(messageID: String, text: String) async throws -> Guildhall_V1_EditQueuedMessageResponse {
        try await rpc.editQueuedMessage(messageID: messageID, text: text)
    }

    public func withdrawQueuedMessage(messageID: String) async throws -> Guildhall_V1_WithdrawQueuedMessageResponse {
        try await rpc.withdrawQueuedMessage(messageID: messageID)
    }

    public func stopTurn(threadID: String, turnID: String) async throws -> Guildhall_V1_StopTurnResponse {
        try await rpc.stopTurn(threadID: threadID, turnID: turnID)
    }

    public func continueThread(threadID: String, note: String?) async throws -> Guildhall_V1_ContinueResponse {
        try await rpc.continueThread(threadID: threadID, note: note)
    }

    public func restartThread(threadID: String) async throws -> Guildhall_V1_RestartResponse {
        try await rpc.restartThread(threadID: threadID)
    }

    public func resolveSideEffect(id: String, action: Guildhall_V1_SideEffectAction) async throws -> Guildhall_V1_ResolveSideEffectResponse {
        try await rpc.resolveSideEffect(id: id, action: action)
    }

    public func addComment(threadID: String, clientMsgID: String, text: String, replyToID: String) async throws -> Guildhall_V1_AddCommentResponse {
        try await rpc.addComment(threadID: threadID, clientMsgID: clientMsgID, text: text, replyToID: replyToID)
    }

    public func react(messageID: String, emoji: String, remove: Bool) async throws -> Guildhall_V1_ReactResponse {
        try await rpc.react(messageID: messageID, emoji: emoji, remove: remove)
    }

    public func pinDecision(threadID: String, messageID: String, what: String, why: String) async throws -> Guildhall_V1_PinDecisionResponse {
        try await rpc.pinDecision(threadID: threadID, messageID: messageID, what: what, why: why)
    }

    public func tagMembers(threadID: String, memberIDs: [String], all: Bool, messageID: String) async throws -> Guildhall_V1_TagResponse {
        try await rpc.tagMembers(threadID: threadID, memberIDs: memberIDs, all: all, messageID: messageID)
    }

    public func branchThread(fromThread: String, fromSeq: Int64, title: String, visibility: Guildhall_V1_ThreadVisibility) async throws -> Guildhall_V1_BranchThreadResponse {
        try await rpc.branchThread(fromThread: fromThread, fromSeq: fromSeq, title: title, visibility: visibility)
    }

    public func getCatchUpCard(threadID: String) async throws -> Guildhall_V1_GetCatchUpCardResponse {
        try await rpc.getCatchUpCard(threadID: threadID)
    }

    public func editCatchUpCard(threadID: String, text: String, expectedVersion: Int64) async throws -> Guildhall_V1_EditCatchUpCardResponse {
        try await rpc.editCatchUpCard(threadID: threadID, text: text, expectedVersion: expectedVersion)
    }

    public func signOffRelease(requestID: String, decision: Guildhall_V1_SignOffDecision, note: String) async throws -> Guildhall_V1_SignOffReleaseResponse {
        try await rpc.signOffRelease(requestID: requestID, decision: decision, note: note)
    }

    public func listSideEffects(threadID: String) async throws -> Guildhall_V1_ListSideEffectsResponse {
        try await rpc.listSideEffects(threadID: threadID)
    }

    public func listBacklogItems(projectID: String) async throws -> Guildhall_V1_ListItemsResponse {
        try await rpc.listBacklogItems(projectID: projectID)
    }

    public func listProjectMembers(projectID: String) async throws -> Guildhall_V1_ProjectServiceListMembersResponse {
        try await rpc.listProjectMembers(projectID: projectID)
    }

    public func listLocks() async throws -> Guildhall_V1_ListLocksResponse {
        try await rpc.listLocks()
    }
}

/// Deterministic in-memory fake service for P05 Thread acceptance tests and offline previews.
/// Enforces server-like `client_msg_id` deduplication (`already_exists/client_msg_id`) and supports
/// injectable transient failures for outbox retry/FIFO verification.
public actor FakeThreadServiceClient: ThreadServiceClient {
    public private(set) var sentMessages: [Guildhall_V1_SendMessageRequest] = []
    public private(set) var deliveredClientMsgIDs: [String] = []
    public private(set) var editCalls: [(messageID: String, text: String)] = []
    public private(set) var withdrawCalls: [String] = []
    public private(set) var stopCalls: [(threadID: String, turnID: String)] = []
    public private(set) var continueCalls: [(threadID: String, note: String?)] = []
    public private(set) var restartCalls: [String] = []
    public private(set) var resolveCalls: [(id: String, action: Guildhall_V1_SideEffectAction)] = []
    public private(set) var commentCalls: [(threadID: String, text: String, replyToID: String)] = []
    public private(set) var reactCalls: [(messageID: String, emoji: String, remove: Bool)] = []
    public private(set) var pinDecisionCalls: [(threadID: String, messageID: String, what: String, why: String)] = []
    public private(set) var tagCalls: [(threadID: String, memberIDs: [String], all: Bool, messageID: String)] = []
    public private(set) var branchCalls: [(fromThread: String, fromSeq: Int64, title: String, visibility: Guildhall_V1_ThreadVisibility)] = []
    public private(set) var editCatchUpCalls: [(threadID: String, text: String, expectedVersion: Int64)] = []
    public private(set) var signOffCalls: [(requestID: String, decision: Guildhall_V1_SignOffDecision, note: String)] = []

    private var seenClientMsgIDs: Set<String> = []
    private var reactionsByMessageID: [String: [String: [String]]] = [:]
    private var seqCounter: Int64 = 100
    private var idCounter: Int = 1
    private let actorMemberID: String
    private var transientFailuresRemaining: [String: Int] = [:]
    private var simulateLostReplyAfterAccept: Set<String> = []

    public var stubBacklogItems: [Guildhall_V1_BacklogItem] = []
    public var stubProjectMembers: [Guildhall_V1_ProjectMember] = []
    public var stubLocks: [Guildhall_V1_Lock] = []
    public var stubSideEffects: [Guildhall_V1_SideEffect] = []

    public init(memberID: String = "mem_alice") {
        self.actorMemberID = memberID
    }

    /// Configures a deterministic transient failure on `sendMessage` for a specific `clientMsgID`.
    public func failSendOnce(forClientMsgID clientMsgID: String, times: Int = 1) {
        transientFailuresRemaining[clientMsgID] = times
    }

    /// Simulates server accepting `clientMsgID` while the HTTP reply drops (so next retry hits `already_exists/client_msg_id`).
    public func simulateDroppedReplyAfterAccept(forClientMsgID clientMsgID: String) {
        simulateLostReplyAfterAccept.insert(clientMsgID)
    }

    public func setStubInspectorData(
        backlog: [Guildhall_V1_BacklogItem] = [],
        members: [Guildhall_V1_ProjectMember] = [],
        locks: [Guildhall_V1_Lock] = [],
        sideEffects: [Guildhall_V1_SideEffect] = []
    ) {
        self.stubBacklogItems = backlog
        self.stubProjectMembers = members
        self.stubLocks = locks
        self.stubSideEffects = sideEffects
    }

    public func getThread(threadID: String) async throws -> Guildhall_V1_GetThreadResponse {
        var resp = Guildhall_V1_GetThreadResponse()
        var thread = Guildhall_V1_Thread()
        thread.id = threadID
        resp.thread = thread
        return resp
    }

    public func getHistory(threadID: String, beforeSeq: Int64, limit: Int32) async throws -> Guildhall_V1_GetHistoryResponse {
        _ = (threadID, beforeSeq, limit)
        return Guildhall_V1_GetHistoryResponse()
    }

    public func sendMessage(_ req: Guildhall_V1_SendMessageRequest) async throws -> Guildhall_V1_SendMessageResponse {
        if let rem = transientFailuresRemaining[req.clientMsgID], rem > 0 {
            transientFailuresRemaining[req.clientMsgID] = rem - 1
            throw GuildError(code: .unavailable, reason: .backendDown, message: "simulated transient transport drop")
        }
        if seenClientMsgIDs.contains(req.clientMsgID) {
            throw GuildError(code: .alreadyExists, reason: .clientMsgID, message: "duplicate client_msg_id")
        }
        seenClientMsgIDs.insert(req.clientMsgID)
        sentMessages.append(req)
        deliveredClientMsgIDs.append(req.clientMsgID)

        if simulateLostReplyAfterAccept.remove(req.clientMsgID) != nil {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "reply lost after server accept")
        }

        seqCounter += 1
        idCounter += 1
        var msg = Guildhall_V1_Message()
        msg.id = "msg_fake_\(idCounter)"
        msg.threadID = req.thread
        msg.seq = seqCounter
        msg.senderID = actorMemberID
        msg.clientMsgID = req.clientMsgID
        msg.kind = .prompt
        msg.mode = req.mode
        msg.state = (req.mode == .steer) ? .inTurn : .queued
        msg.text = req.text
        msg.replyToID = req.replyToID
        msg.createdAt = Int64(Date().timeIntervalSince1970 * 1000)

        var resp = Guildhall_V1_SendMessageResponse()
        resp.message = msg
        resp.queuePosition = 1
        return resp
    }

    public func editQueuedMessage(messageID: String, text: String) async throws -> Guildhall_V1_EditQueuedMessageResponse {
        editCalls.append((messageID, text))
        var msg = Guildhall_V1_Message()
        msg.id = messageID
        msg.senderID = actorMemberID
        msg.kind = .prompt
        msg.mode = .queue
        msg.state = .queued
        msg.text = text
        var resp = Guildhall_V1_EditQueuedMessageResponse()
        resp.message = msg
        return resp
    }

    public func withdrawQueuedMessage(messageID: String) async throws -> Guildhall_V1_WithdrawQueuedMessageResponse {
        withdrawCalls.append(messageID)
        var msg = Guildhall_V1_Message()
        msg.id = messageID
        msg.senderID = actorMemberID
        msg.kind = .prompt
        msg.state = .withdrawn
        var resp = Guildhall_V1_WithdrawQueuedMessageResponse()
        resp.message = msg
        return resp
    }

    public func stopTurn(threadID: String, turnID: String) async throws -> Guildhall_V1_StopTurnResponse {
        stopCalls.append((threadID, turnID))
        return Guildhall_V1_StopTurnResponse()
    }

    public func continueThread(threadID: String, note: String?) async throws -> Guildhall_V1_ContinueResponse {
        continueCalls.append((threadID, note))
        idCounter += 1
        var resp = Guildhall_V1_ContinueResponse()
        resp.turnID = "trn_cont_\(idCounter)"
        return resp
    }

    public func restartThread(threadID: String) async throws -> Guildhall_V1_RestartResponse {
        restartCalls.append(threadID)
        idCounter += 1
        var resp = Guildhall_V1_RestartResponse()
        resp.turnID = "trn_restart_\(idCounter)"
        return resp
    }

    public func resolveSideEffect(id: String, action: Guildhall_V1_SideEffectAction) async throws -> Guildhall_V1_ResolveSideEffectResponse {
        resolveCalls.append((id, action))
        var se = Guildhall_V1_SideEffect()
        se.id = id
        se.resolvedBy = actorMemberID
        se.updatedAt = Int64(Date().timeIntervalSince1970 * 1000)
        switch action {
        case .checkedDone:
            se.state = .confirmed
            se.resolution = "checked_done"
        case .runAgain:
            se.state = .confirmed
            se.resolution = "run_again"
        case .discard:
            se.state = .discarded
            se.resolution = "discard"
        default:
            se.state = .uncertain
            se.resolution = ""
        }
        var resp = Guildhall_V1_ResolveSideEffectResponse()
        resp.sideEffect = se
        return resp
    }

    public func addComment(threadID: String, clientMsgID: String, text: String, replyToID: String) async throws -> Guildhall_V1_AddCommentResponse {
        commentCalls.append((threadID, text, replyToID))
        seqCounter += 1
        idCounter += 1
        var msg = Guildhall_V1_Message()
        msg.id = "msg_cmt_\(idCounter)"
        msg.threadID = threadID
        msg.seq = seqCounter
        msg.senderID = actorMemberID
        msg.clientMsgID = clientMsgID
        msg.kind = .comment
        msg.state = .posted
        msg.text = text
        msg.replyToID = replyToID
        msg.createdAt = Int64(Date().timeIntervalSince1970 * 1000)
        var resp = Guildhall_V1_AddCommentResponse()
        resp.message = msg
        return resp
    }

    public func react(messageID: String, emoji: String, remove: Bool) async throws -> Guildhall_V1_ReactResponse {
        reactCalls.append((messageID, emoji, remove))
        var byEmoji = reactionsByMessageID[messageID] ?? [:]
        var members = byEmoji[emoji] ?? []
        if remove {
            members.removeAll { $0 == actorMemberID }
        } else if !members.contains(actorMemberID) {
            members.append(actorMemberID)
        }
        if members.isEmpty {
            byEmoji.removeValue(forKey: emoji)
        } else {
            byEmoji[emoji] = members
        }
        reactionsByMessageID[messageID] = byEmoji

        var resp = Guildhall_V1_ReactResponse()
        resp.reactions = byEmoji.keys.sorted().map { key in
            var r = Guildhall_V1_Reaction()
            r.emoji = key
            r.memberIds = byEmoji[key] ?? []
            return r
        }
        return resp
    }

    public func pinDecision(threadID: String, messageID: String, what: String, why: String) async throws -> Guildhall_V1_PinDecisionResponse {
        pinDecisionCalls.append((threadID, messageID, what, why))
        idCounter += 1
        var d = Guildhall_V1_Decision()
        d.id = "dec_\(idCounter)"
        d.threadID = threadID
        d.messageID = messageID
        d.what = what
        d.why = why
        d.who = actorMemberID
        d.at = Int64(Date().timeIntervalSince1970 * 1000)
        var resp = Guildhall_V1_PinDecisionResponse()
        resp.decision = d
        return resp
    }

    public func tagMembers(threadID: String, memberIDs: [String], all: Bool, messageID: String) async throws -> Guildhall_V1_TagResponse {
        tagCalls.append((threadID, memberIDs, all, messageID))
        var resp = Guildhall_V1_TagResponse()
        resp.notified = all ? Int32(max(stubProjectMembers.count, 3)) : Int32(memberIDs.count)
        return resp
    }

    public func branchThread(fromThread: String, fromSeq: Int64, title: String, visibility: Guildhall_V1_ThreadVisibility) async throws -> Guildhall_V1_BranchThreadResponse {
        branchCalls.append((fromThread, fromSeq, title, visibility))
        idCounter += 1
        var t = Guildhall_V1_Thread()
        t.id = "thr_branch_\(idCounter)"
        t.parentThreadID = fromThread
        t.parentSeq = fromSeq
        t.title = title
        t.visibility = visibility
        t.status = .idle
        t.creatorID = actorMemberID
        t.createdAt = Int64(Date().timeIntervalSince1970 * 1000)
        t.updatedAt = t.createdAt
        var resp = Guildhall_V1_BranchThreadResponse()
        resp.thread = t
        return resp
    }

    public func getCatchUpCard(threadID: String) async throws -> Guildhall_V1_GetCatchUpCardResponse {
        var card = Guildhall_V1_CatchUpCard()
        card.threadID = threadID
        var resp = Guildhall_V1_GetCatchUpCardResponse()
        resp.card = card
        return resp
    }

    public func editCatchUpCard(threadID: String, text: String, expectedVersion: Int64) async throws -> Guildhall_V1_EditCatchUpCardResponse {
        editCatchUpCalls.append((threadID, text, expectedVersion))
        var card = Guildhall_V1_CatchUpCard()
        card.threadID = threadID
        card.text = text
        card.version = expectedVersion + 1
        card.updatedBy = actorMemberID
        card.updatedAt = Int64(Date().timeIntervalSince1970 * 1000)
        var resp = Guildhall_V1_EditCatchUpCardResponse()
        resp.card = card
        return resp
    }

    public func signOffRelease(requestID: String, decision: Guildhall_V1_SignOffDecision, note: String) async throws -> Guildhall_V1_SignOffReleaseResponse {
        signOffCalls.append((requestID, decision, note))
        var req = Guildhall_V1_SignOffRequest()
        req.requestID = requestID
        req.state = (decision == .signOff) ? .signedOff : .declined
        var resp = Guildhall_V1_SignOffReleaseResponse()
        resp.request = req
        return resp
    }

    public func listSideEffects(threadID: String) async throws -> Guildhall_V1_ListSideEffectsResponse {
        _ = threadID
        var resp = Guildhall_V1_ListSideEffectsResponse()
        resp.sideEffects = stubSideEffects
        return resp
    }

    public func listBacklogItems(projectID: String) async throws -> Guildhall_V1_ListItemsResponse {
        _ = projectID
        var resp = Guildhall_V1_ListItemsResponse()
        resp.items = stubBacklogItems
        return resp
    }

    public func listProjectMembers(projectID: String) async throws -> Guildhall_V1_ProjectServiceListMembersResponse {
        _ = projectID
        var resp = Guildhall_V1_ProjectServiceListMembersResponse()
        resp.members = stubProjectMembers
        return resp
    }

    public func listLocks() async throws -> Guildhall_V1_ListLocksResponse {
        var resp = Guildhall_V1_ListLocksResponse()
        resp.locks = stubLocks
        return resp
    }
}
