// GuildKitState — Canonical reducer record types and protobuf conversions.
// Mirrors `backend/internal/stream/reducers/types.go` (ADR 0055).
// Every optional property encodes explicitly as JSON `null` (never omitted) to match Go reference JSON.

import Foundation
import GuildKitCore

public struct MemberRefState: Codable, Sendable, Equatable, Hashable {
    public var memberID: String
    public var name: String

    public init(memberID: String = "", name: String = "") {
        self.memberID = memberID
        self.name = name
    }

    enum CodingKeys: String, CodingKey {
        case memberID = "member_id"
        case name
    }

    public static func from(_ proto: Guildhall_V1_MemberRef) -> MemberRefState {
        MemberRefState(memberID: proto.memberID, name: proto.name)
    }
}

public struct BlobRefState: Codable, Sendable, Equatable, Hashable {
    public var sha256: String
    public var sizeBytes: Int64
    public var contentType: String
    public var name: String

    public init(sha256: String = "", sizeBytes: Int64 = 0, contentType: String = "", name: String = "") {
        self.sha256 = sha256
        self.sizeBytes = sizeBytes
        self.contentType = contentType
        self.name = name
    }

    enum CodingKeys: String, CodingKey {
        case sha256
        case sizeBytes = "size_bytes"
        case contentType = "content_type"
        case name
    }

    public static func from(_ proto: Guildhall_V1_BlobRef) -> BlobRefState {
        BlobRefState(
            sha256: proto.sha256,
            sizeBytes: proto.sizeBytes,
            contentType: proto.contentType,
            name: proto.name
        )
    }
}

public struct AttachmentState: Codable, Sendable, Equatable, Hashable {
    public var blob: BlobRefState?
    public var previewSha256: String

    public init(blob: BlobRefState? = nil, previewSha256: String = "") {
        self.blob = blob
        self.previewSha256 = previewSha256
    }

    enum CodingKeys: String, CodingKey {
        case blob
        case previewSha256 = "preview_sha256"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(blob, forKey: .blob)
        try c.encode(previewSha256, forKey: .previewSha256)
    }

    public static func from(_ proto: Guildhall_V1_Attachment) -> AttachmentState {
        AttachmentState(
            blob: proto.hasBlob ? .from(proto.blob) : nil,
            previewSha256: proto.previewSha256
        )
    }
}

public struct ReactionState: Codable, Sendable, Equatable, Hashable {
    public var emoji: String
    public var memberIDs: [String]

    public init(emoji: String = "", memberIDs: [String] = []) {
        self.emoji = emoji
        self.memberIDs = memberIDs
    }

    enum CodingKeys: String, CodingKey {
        case emoji
        case memberIDs = "member_ids"
    }

    public static func from(_ proto: Guildhall_V1_Reaction) -> ReactionState {
        ReactionState(emoji: proto.emoji, memberIDs: proto.memberIds)
    }
}

public struct MessageRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var threadID: String
    public var seq: Int64
    public var senderID: String
    public var clientMsgID: String
    public var kind: String
    public var mode: String
    public var state: String
    public var text: String
    public var attachments: [AttachmentState]
    public var turnID: String
    public var createdAt: Int64
    public var reactions: [ReactionState]
    public var replyToID: String

    public init(
        id: String = "",
        threadID: String = "",
        seq: Int64 = 0,
        senderID: String = "",
        clientMsgID: String = "",
        kind: String = "",
        mode: String = "",
        state: String = "",
        text: String = "",
        attachments: [AttachmentState] = [],
        turnID: String = "",
        createdAt: Int64 = 0,
        reactions: [ReactionState] = [],
        replyToID: String = ""
    ) {
        self.id = id
        self.threadID = threadID
        self.seq = seq
        self.senderID = senderID
        self.clientMsgID = clientMsgID
        self.kind = kind
        self.mode = mode
        self.state = state
        self.text = text
        self.attachments = attachments
        self.turnID = turnID
        self.createdAt = createdAt
        self.reactions = reactions
        self.replyToID = replyToID
    }

    enum CodingKeys: String, CodingKey {
        case id
        case threadID = "thread_id"
        case seq
        case senderID = "sender_id"
        case clientMsgID = "client_msg_id"
        case kind, mode, state, text, attachments
        case turnID = "turn_id"
        case createdAt = "created_at"
        case reactions
        case replyToID = "reply_to_id"
    }

    public static func from(_ m: Guildhall_V1_Message) -> MessageRecord {
        MessageRecord(
            id: m.id,
            threadID: m.threadID,
            seq: m.seq,
            senderID: m.senderID,
            clientMsgID: m.clientMsgID,
            kind: m.kind.protoEnumName,
            mode: m.mode.protoEnumName,
            state: m.state.protoEnumName,
            text: m.text,
            attachments: m.attachments.map(AttachmentState.from),
            turnID: m.turnID,
            createdAt: m.createdAt,
            reactions: m.reactions.map(ReactionState.from),
            replyToID: m.replyToID
        )
    }
}

public struct ThreadRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var projectID: String
    public var visibility: String
    public var creatorID: String
    public var title: String
    public var status: String
    public var backendOverride: String
    public var repositoryID: String
    public var branch: String
    public var parentThreadID: String
    public var parentSeq: Int64
    public var budgetCapMicro: Int64?
    public var lastSeq: Int64
    public var createdAt: Int64
    public var updatedAt: Int64
    public var queuedMessages: Int32
    public var waitingReason: String
    public var unread: Int64

    public init(
        id: String = "",
        projectID: String = "",
        visibility: String = "",
        creatorID: String = "",
        title: String = "",
        status: String = "",
        backendOverride: String = "",
        repositoryID: String = "",
        branch: String = "",
        parentThreadID: String = "",
        parentSeq: Int64 = 0,
        budgetCapMicro: Int64? = nil,
        lastSeq: Int64 = 0,
        createdAt: Int64 = 0,
        updatedAt: Int64 = 0,
        queuedMessages: Int32 = 0,
        waitingReason: String = "",
        unread: Int64 = 0
    ) {
        self.id = id
        self.projectID = projectID
        self.visibility = visibility
        self.creatorID = creatorID
        self.title = title
        self.status = status
        self.backendOverride = backendOverride
        self.repositoryID = repositoryID
        self.branch = branch
        self.parentThreadID = parentThreadID
        self.parentSeq = parentSeq
        self.budgetCapMicro = budgetCapMicro
        self.lastSeq = lastSeq
        self.createdAt = createdAt
        self.updatedAt = updatedAt
        self.queuedMessages = queuedMessages
        self.waitingReason = waitingReason
        self.unread = unread
    }

    enum CodingKeys: String, CodingKey {
        case id
        case projectID = "project_id"
        case visibility
        case creatorID = "creator_id"
        case title, status
        case backendOverride = "backend_override"
        case repositoryID = "repository_id"
        case branch
        case parentThreadID = "parent_thread_id"
        case parentSeq = "parent_seq"
        case budgetCapMicro = "budget_cap_micro"
        case lastSeq = "last_seq"
        case createdAt = "created_at"
        case updatedAt = "updated_at"
        case queuedMessages = "queued_messages"
        case waitingReason = "waiting_reason"
        case unread
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(projectID, forKey: .projectID)
        try c.encode(visibility, forKey: .visibility)
        try c.encode(creatorID, forKey: .creatorID)
        try c.encode(title, forKey: .title)
        try c.encode(status, forKey: .status)
        try c.encode(backendOverride, forKey: .backendOverride)
        try c.encode(repositoryID, forKey: .repositoryID)
        try c.encode(branch, forKey: .branch)
        try c.encode(parentThreadID, forKey: .parentThreadID)
        try c.encode(parentSeq, forKey: .parentSeq)
        try c.encode(budgetCapMicro, forKey: .budgetCapMicro)
        try c.encode(lastSeq, forKey: .lastSeq)
        try c.encode(createdAt, forKey: .createdAt)
        try c.encode(updatedAt, forKey: .updatedAt)
        try c.encode(queuedMessages, forKey: .queuedMessages)
        try c.encode(waitingReason, forKey: .waitingReason)
        try c.encode(unread, forKey: .unread)
    }

    public static func from(_ t: Guildhall_V1_Thread) -> ThreadRecord {
        ThreadRecord(
            id: t.id,
            projectID: t.projectID,
            visibility: t.visibility.protoEnumName,
            creatorID: t.creatorID,
            title: t.title,
            status: t.status.protoEnumName,
            backendOverride: t.backendOverride,
            repositoryID: t.repositoryID,
            branch: t.branch,
            parentThreadID: t.parentThreadID,
            parentSeq: t.parentSeq,
            budgetCapMicro: t.hasBudgetCapMicro ? t.budgetCapMicro : nil,
            lastSeq: t.lastSeq,
            createdAt: t.createdAt,
            updatedAt: t.updatedAt,
            queuedMessages: t.queuedMessages,
            waitingReason: t.waitingReason,
            unread: t.unread
        )
    }
}

public struct TurnRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var threadID: String
    public var initiatorID: String
    public var cosenderIDs: [String]
    public var state: String
    public var backend: String
    public var profile: String
    public var model: String
    public var effort: String
    public var startedAt: Int64?
    public var endedAt: Int64?
    public var tokensIn: Int64
    public var tokensOut: Int64
    public var costMicro: Int64
    public var endReason: String
    public var mergedMessageSeqs: [Int64]

    public init(
        id: String = "",
        threadID: String = "",
        initiatorID: String = "",
        cosenderIDs: [String] = [],
        state: String = "",
        backend: String = "",
        profile: String = "",
        model: String = "",
        effort: String = "",
        startedAt: Int64? = nil,
        endedAt: Int64? = nil,
        tokensIn: Int64 = 0,
        tokensOut: Int64 = 0,
        costMicro: Int64 = 0,
        endReason: String = "",
        mergedMessageSeqs: [Int64] = []
    ) {
        self.id = id
        self.threadID = threadID
        self.initiatorID = initiatorID
        self.cosenderIDs = cosenderIDs
        self.state = state
        self.backend = backend
        self.profile = profile
        self.model = model
        self.effort = effort
        self.startedAt = startedAt
        self.endedAt = endedAt
        self.tokensIn = tokensIn
        self.tokensOut = tokensOut
        self.costMicro = costMicro
        self.endReason = endReason
        self.mergedMessageSeqs = mergedMessageSeqs
    }

    enum CodingKeys: String, CodingKey {
        case id
        case threadID = "thread_id"
        case initiatorID = "initiator_id"
        case cosenderIDs = "cosender_ids"
        case state, backend, profile, model, effort
        case startedAt = "started_at"
        case endedAt = "ended_at"
        case tokensIn = "tokens_in"
        case tokensOut = "tokens_out"
        case costMicro = "cost_micro"
        case endReason = "end_reason"
        case mergedMessageSeqs = "merged_message_seqs"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(threadID, forKey: .threadID)
        try c.encode(initiatorID, forKey: .initiatorID)
        try c.encode(cosenderIDs, forKey: .cosenderIDs)
        try c.encode(state, forKey: .state)
        try c.encode(backend, forKey: .backend)
        try c.encode(profile, forKey: .profile)
        try c.encode(model, forKey: .model)
        try c.encode(effort, forKey: .effort)
        try c.encode(startedAt, forKey: .startedAt)
        try c.encode(endedAt, forKey: .endedAt)
        try c.encode(tokensIn, forKey: .tokensIn)
        try c.encode(tokensOut, forKey: .tokensOut)
        try c.encode(costMicro, forKey: .costMicro)
        try c.encode(endReason, forKey: .endReason)
        try c.encode(mergedMessageSeqs, forKey: .mergedMessageSeqs)
    }

    public static func from(_ t: Guildhall_V1_Turn) -> TurnRecord {
        TurnRecord(
            id: t.id,
            threadID: t.threadID,
            initiatorID: t.initiatorID,
            cosenderIDs: t.cosenderIds,
            state: t.state.protoEnumName,
            backend: t.backend,
            profile: t.profile,
            model: t.model,
            effort: t.effort,
            startedAt: t.hasStartedAt ? t.startedAt : nil,
            endedAt: t.hasEndedAt ? t.endedAt : nil,
            tokensIn: t.tokensIn,
            tokensOut: t.tokensOut,
            costMicro: t.costMicro,
            endReason: t.endReason,
            mergedMessageSeqs: t.mergedMessageSeqs
        )
    }
}

public struct TurnWaitingDetailState: Codable, Sendable, Equatable, Hashable {
    public var windowEndAt: Int64?
    public var windowStartAt: Int64?
    public var etaAt: Int64?
    public var expectedDurationS: Int64?
    public var nAhead: Int32?
    public var startedByName: String
    public var actionKey: String
    public var lockResource: String
    public var jobID: String

    public init(
        windowEndAt: Int64? = nil,
        windowStartAt: Int64? = nil,
        etaAt: Int64? = nil,
        expectedDurationS: Int64? = nil,
        nAhead: Int32? = nil,
        startedByName: String = "",
        actionKey: String = "",
        lockResource: String = "",
        jobID: String = ""
    ) {
        self.windowEndAt = windowEndAt
        self.windowStartAt = windowStartAt
        self.etaAt = etaAt
        self.expectedDurationS = expectedDurationS
        self.nAhead = nAhead
        self.startedByName = startedByName
        self.actionKey = actionKey
        self.lockResource = lockResource
        self.jobID = jobID
    }

    enum CodingKeys: String, CodingKey {
        case windowEndAt = "window_end_at"
        case windowStartAt = "window_start_at"
        case etaAt = "eta_at"
        case expectedDurationS = "expected_duration_s"
        case nAhead = "n_ahead"
        case startedByName = "started_by_name"
        case actionKey = "action_key"
        case lockResource = "lock_resource"
        case jobID = "job_id"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(windowEndAt, forKey: .windowEndAt)
        try c.encode(windowStartAt, forKey: .windowStartAt)
        try c.encode(etaAt, forKey: .etaAt)
        try c.encode(expectedDurationS, forKey: .expectedDurationS)
        try c.encode(nAhead, forKey: .nAhead)
        try c.encode(startedByName, forKey: .startedByName)
        try c.encode(actionKey, forKey: .actionKey)
        try c.encode(lockResource, forKey: .lockResource)
        try c.encode(jobID, forKey: .jobID)
    }

    public static func from(_ d: Guildhall_V1_TurnWaitingDetail) -> TurnWaitingDetailState {
        TurnWaitingDetailState(
            windowEndAt: d.hasWindowEndAt ? d.windowEndAt : nil,
            windowStartAt: d.hasWindowStartAt ? d.windowStartAt : nil,
            etaAt: d.hasEtaAt ? d.etaAt : nil,
            expectedDurationS: d.hasExpectedDurationS ? d.expectedDurationS : nil,
            nAhead: d.hasNAhead ? d.nAhead : nil,
            startedByName: d.startedByName,
            actionKey: d.actionKey,
            lockResource: d.lockResource,
            jobID: d.jobID
        )
    }
}

public struct TurnWaitingState: Codable, Sendable, Equatable, Hashable {
    public var turnID: String
    public var reason: String
    public var detail: TurnWaitingDetailState?

    public init(turnID: String = "", reason: String = "", detail: TurnWaitingDetailState? = nil) {
        self.turnID = turnID
        self.reason = reason
        self.detail = detail
    }

    enum CodingKeys: String, CodingKey {
        case turnID = "turn_id"
        case reason
        case detail
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(turnID, forKey: .turnID)
        try c.encode(reason, forKey: .reason)
        try c.encode(detail, forKey: .detail)
    }
}

public struct StreamingTextState: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var turnID: String
    public var itemID: String
    public var kind: String
    public var text: String

    public var id: String { "\(kind):\(itemID)" }

    public init(turnID: String = "", itemID: String = "", kind: String = "", text: String = "") {
        self.turnID = turnID
        self.itemID = itemID
        self.kind = kind
        self.text = text
    }

    enum CodingKeys: String, CodingKey {
        case turnID = "turn_id"
        case itemID = "item_id"
        case kind, text
    }
}

public struct PlanStepState: Codable, Sendable, Equatable, Hashable {
    public var title: String
    public var state: String

    public init(title: String = "", state: String = "") {
        self.title = title
        self.state = state
    }
}

public struct AgentToolState: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var turnID: String
    public var callID: String
    public var tool: String
    public var title: String
    public var inputSummary: String
    public var outputSummary: String
    public var state: String
    public var exitCode: Int32?
    public var terminalOutputBase64: String

    public var id: String { callID }

    public init(
        turnID: String = "",
        callID: String = "",
        tool: String = "",
        title: String = "",
        inputSummary: String = "",
        outputSummary: String = "",
        state: String = "",
        exitCode: Int32? = nil,
        terminalOutputBase64: String = ""
    ) {
        self.turnID = turnID
        self.callID = callID
        self.tool = tool
        self.title = title
        self.inputSummary = inputSummary
        self.outputSummary = outputSummary
        self.state = state
        self.exitCode = exitCode
        self.terminalOutputBase64 = terminalOutputBase64
    }

    enum CodingKeys: String, CodingKey {
        case turnID = "turn_id"
        case callID = "call_id"
        case tool, title
        case inputSummary = "input_summary"
        case outputSummary = "output_summary"
        case state
        case exitCode = "exit_code"
        case terminalOutputBase64 = "terminal_output_base64"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(turnID, forKey: .turnID)
        try c.encode(callID, forKey: .callID)
        try c.encode(tool, forKey: .tool)
        try c.encode(title, forKey: .title)
        try c.encode(inputSummary, forKey: .inputSummary)
        try c.encode(outputSummary, forKey: .outputSummary)
        try c.encode(state, forKey: .state)
        try c.encode(exitCode, forKey: .exitCode)
        try c.encode(terminalOutputBase64, forKey: .terminalOutputBase64)
    }
}

public struct AgentFileChangeState: Codable, Sendable, Equatable, Hashable {
    public var turnID: String
    public var path: String
    public var change: String
    public var additions: Int32
    public var deletions: Int32

    public init(turnID: String = "", path: String = "", change: String = "", additions: Int32 = 0, deletions: Int32 = 0) {
        self.turnID = turnID
        self.path = path
        self.change = change
        self.additions = additions
        self.deletions = deletions
    }

    enum CodingKeys: String, CodingKey {
        case turnID = "turn_id"
        case path, change, additions, deletions
    }
}

public struct AgentQuestionState: Codable, Sendable, Equatable, Hashable {
    public var turnID: String
    public var question: String
    public var options: [String]

    public init(turnID: String = "", question: String = "", options: [String] = []) {
        self.turnID = turnID
        self.question = question
        self.options = options
    }

    enum CodingKeys: String, CodingKey {
        case turnID = "turn_id"
        case question, options
    }
}

public struct ApprovalState: Codable, Sendable, Equatable, Hashable {
    public var approvalID: String
    public var category: String
    public var state: String
    public var feishuInstance: String
    public var deadline: Int64?
    public var summary: String

    public init(
        approvalID: String = "",
        category: String = "",
        state: String = "",
        feishuInstance: String = "",
        deadline: Int64? = nil,
        summary: String = ""
    ) {
        self.approvalID = approvalID
        self.category = category
        self.state = state
        self.feishuInstance = feishuInstance
        self.deadline = deadline
        self.summary = summary
    }

    enum CodingKeys: String, CodingKey {
        case approvalID = "approval_id"
        case category, state
        case feishuInstance = "feishu_instance"
        case deadline, summary
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(approvalID, forKey: .approvalID)
        try c.encode(category, forKey: .category)
        try c.encode(state, forKey: .state)
        try c.encode(feishuInstance, forKey: .feishuInstance)
        try c.encode(deadline, forKey: .deadline)
        try c.encode(summary, forKey: .summary)
    }
}

public struct LockState: Codable, Sendable, Equatable, Hashable {
    public var resource: String
    public var state: String
    public var holderTurnID: String
    public var fencingToken: Int64
    public var waitingTurnID: String

    public init(
        resource: String = "",
        state: String = "",
        holderTurnID: String = "",
        fencingToken: Int64 = 0,
        waitingTurnID: String = ""
    ) {
        self.resource = resource
        self.state = state
        self.holderTurnID = holderTurnID
        self.fencingToken = fencingToken
        self.waitingTurnID = waitingTurnID
    }

    enum CodingKeys: String, CodingKey {
        case resource, state
        case holderTurnID = "holder_turn_id"
        case fencingToken = "fencing_token"
        case waitingTurnID = "waiting_turn_id"
    }
}

public struct SideEffectRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var originKind: String
    public var originID: String
    public var threadID: String
    public var initiatorID: String
    public var kind: String
    public var target: String
    public var state: String
    public var attempts: Int32
    public var result: String
    public var createdAt: Int64
    public var updatedAt: Int64
    public var resolvedBy: String
    public var resolution: String

    public init(
        id: String = "",
        originKind: String = "",
        originID: String = "",
        threadID: String = "",
        initiatorID: String = "",
        kind: String = "",
        target: String = "",
        state: String = "",
        attempts: Int32 = 0,
        result: String = "",
        createdAt: Int64 = 0,
        updatedAt: Int64 = 0,
        resolvedBy: String = "",
        resolution: String = ""
    ) {
        self.id = id
        self.originKind = originKind
        self.originID = originID
        self.threadID = threadID
        self.initiatorID = initiatorID
        self.kind = kind
        self.target = target
        self.state = state
        self.attempts = attempts
        self.result = result
        self.createdAt = createdAt
        self.updatedAt = updatedAt
        self.resolvedBy = resolvedBy
        self.resolution = resolution
    }

    enum CodingKeys: String, CodingKey {
        case id
        case originKind = "origin_kind"
        case originID = "origin_id"
        case threadID = "thread_id"
        case initiatorID = "initiator_id"
        case kind, target, state, attempts, result
        case createdAt = "created_at"
        case updatedAt = "updated_at"
        case resolvedBy = "resolved_by"
        case resolution
    }

    public static func from(_ se: Guildhall_V1_SideEffect) -> SideEffectRecord {
        SideEffectRecord(
            id: se.id,
            originKind: se.originKind,
            originID: se.originID,
            threadID: se.threadID,
            initiatorID: se.initiatorID,
            kind: se.kind,
            target: se.target,
            state: se.state.protoEnumName,
            attempts: se.attempts,
            result: se.result,
            createdAt: se.createdAt,
            updatedAt: se.updatedAt,
            resolvedBy: se.resolvedBy,
            resolution: se.resolution
        )
    }
}

public struct CatchUpCardState: Codable, Sendable, Equatable, Hashable {
    public var threadID: String
    public var text: String
    public var updatedAt: Int64
    public var updatedBy: String
    public var version: Int64
    public var coversUpToSeq: Int64

    public init(
        threadID: String = "",
        text: String = "",
        updatedAt: Int64 = 0,
        updatedBy: String = "",
        version: Int64 = 0,
        coversUpToSeq: Int64 = 0
    ) {
        self.threadID = threadID
        self.text = text
        self.updatedAt = updatedAt
        self.updatedBy = updatedBy
        self.version = version
        self.coversUpToSeq = coversUpToSeq
    }

    enum CodingKeys: String, CodingKey {
        case threadID = "thread_id"
        case text
        case updatedAt = "updated_at"
        case updatedBy = "updated_by"
        case version
        case coversUpToSeq = "covers_up_to_seq"
    }

    public static func from(_ c: Guildhall_V1_CatchUpCard) -> CatchUpCardState {
        CatchUpCardState(
            threadID: c.threadID,
            text: c.text,
            updatedAt: c.updatedAt,
            updatedBy: c.updatedBy,
            version: c.version,
            coversUpToSeq: c.coversUpToSeq
        )
    }
}

public struct DecisionRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var threadID: String
    public var messageID: String
    public var what: String
    public var why: String
    public var who: String
    public var at: Int64

    public init(id: String = "", threadID: String = "", messageID: String = "", what: String = "", why: String = "", who: String = "", at: Int64 = 0) {
        self.id = id
        self.threadID = threadID
        self.messageID = messageID
        self.what = what
        self.why = why
        self.who = who
        self.at = at
    }

    enum CodingKeys: String, CodingKey {
        case id
        case threadID = "thread_id"
        case messageID = "message_id"
        case what, why, who, at
    }
}

public struct InterruptedState: Codable, Sendable, Equatable, Hashable {
    public var confirmed: [String]
    public var uncertain: [String]

    public init(confirmed: [String] = [], uncertain: [String] = []) {
        self.confirmed = confirmed
        self.uncertain = uncertain
    }
}

public struct MemberPresenceState: Codable, Sendable, Equatable, Hashable {
    public var memberID: String
    public var state: String

    public init(memberID: String = "", state: String = "") {
        self.memberID = memberID
        self.state = state
    }

    enum CodingKeys: String, CodingKey {
        case memberID = "member_id"
        case state
    }
}

public struct RouteState: Codable, Sendable, Equatable, Hashable {
    public var kind: String
    public var nodeID: String
    public var nodeName: String
    public var cloudRunnerID: String
    public var cloudRunnerName: String
    public var label: String
    public var reasonKey: String

    public init(
        kind: String = "",
        nodeID: String = "",
        nodeName: String = "",
        cloudRunnerID: String = "",
        cloudRunnerName: String = "",
        label: String = "",
        reasonKey: String = ""
    ) {
        self.kind = kind
        self.nodeID = nodeID
        self.nodeName = nodeName
        self.cloudRunnerID = cloudRunnerID
        self.cloudRunnerName = cloudRunnerName
        self.label = label
        self.reasonKey = reasonKey
    }

    enum CodingKeys: String, CodingKey {
        case kind
        case nodeID = "node_id"
        case nodeName = "node_name"
        case cloudRunnerID = "cloud_runner_id"
        case cloudRunnerName = "cloud_runner_name"
        case label
        case reasonKey = "reason_key"
    }

    public static func from(_ r: Guildhall_V1_Route) -> RouteState {
        RouteState(
            kind: r.kind.protoEnumName,
            nodeID: r.nodeID,
            nodeName: r.nodeName,
            cloudRunnerID: r.cloudRunnerID,
            cloudRunnerName: r.cloudRunnerName,
            label: r.label,
            reasonKey: r.reasonKey
        )
    }
}

public struct SignedWithState: Codable, Sendable, Equatable, Hashable {
    public var appKey: String
    public var method: String
    public var devinfoCommit: String
    public var label: String

    public init(appKey: String = "", method: String = "", devinfoCommit: String = "", label: String = "") {
        self.appKey = appKey
        self.method = method
        self.devinfoCommit = devinfoCommit
        self.label = label
    }

    enum CodingKeys: String, CodingKey {
        case appKey = "app_key"
        case method
        case devinfoCommit = "devinfo_commit"
        case label
    }

    public static func from(_ s: Guildhall_V1_SignedWith) -> SignedWithState {
        SignedWithState(appKey: s.appKey, method: s.method, devinfoCommit: s.devinfoCommit, label: s.label)
    }
}

public struct ManualWindowState: Codable, Sendable, Equatable, Hashable {
    public var by: String
    public var byName: String
    public var at: Int64

    public init(by: String = "", byName: String = "", at: Int64 = 0) {
        self.by = by
        self.byName = byName
        self.at = at
    }

    enum CodingKeys: String, CodingKey {
        case by
        case byName = "by_name"
        case at
    }

    public static func from(_ m: Guildhall_V1_ManualWindow) -> ManualWindowState {
        ManualWindowState(by: m.by, byName: m.byName, at: m.at)
    }
}

public struct ArtifactState: Codable, Sendable, Equatable, Hashable {
    public var name: String
    public var sha256: String
    public var sizeBytes: Int64
    public var retentionClass: String

    public init(name: String = "", sha256: String = "", sizeBytes: Int64 = 0, retentionClass: String = "") {
        self.name = name
        self.sha256 = sha256
        self.sizeBytes = sizeBytes
        self.retentionClass = retentionClass
    }

    enum CodingKeys: String, CodingKey {
        case name, sha256
        case sizeBytes = "size_bytes"
        case retentionClass = "retention_class"
    }

    public static func from(_ a: Guildhall_V1_Artifact) -> ArtifactState {
        ArtifactState(name: a.name, sha256: a.sha256, sizeBytes: a.sizeBytes, retentionClass: a.retentionClass)
    }
}

public struct BuildJobRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var kind: String
    public var projectID: String
    public var threadID: String
    public var turnID: String
    public var initiatorID: String
    public var priority: String
    public var state: String
    public var enqueuedAt: Int64
    public var startedAt: Int64?
    public var endedAt: Int64?
    public var cmd: String
    public var cwdRel: String
    public var srcCommit: String
    public var timeoutS: Int32
    public var exitCode: Int32?
    public var summary: String
    public var artifacts: [ArtifactState]
    public var replacedBy: String
    public var resourceClass: String
    public var route: RouteState?
    public var nodeID: String
    public var nodeName: String
    public var ranOn: String
    public var waitingReason: String
    public var needsSigning: Bool
    public var signedWith: SignedWithState?
    public var buildNumber: Int64?
    public var retryOf: String
    public var endReason: String
    public var position: Int32
    public var etaAt: Int64?
    public var nodeRequired: Bool
    public var manualWindow: ManualWindowState?
    public var heavyType: String
    public var requires: [String]
    public var title: String
    public var appKey: String
    public var channel: String
    public var progressPercent: Int32?
    public var progressLabel: String

    public init(
        id: String = "",
        kind: String = "",
        projectID: String = "",
        threadID: String = "",
        turnID: String = "",
        initiatorID: String = "",
        priority: String = "",
        state: String = "",
        enqueuedAt: Int64 = 0,
        startedAt: Int64? = nil,
        endedAt: Int64? = nil,
        cmd: String = "",
        cwdRel: String = "",
        srcCommit: String = "",
        timeoutS: Int32 = 0,
        exitCode: Int32? = nil,
        summary: String = "",
        artifacts: [ArtifactState] = [],
        replacedBy: String = "",
        resourceClass: String = "",
        route: RouteState? = nil,
        nodeID: String = "",
        nodeName: String = "",
        ranOn: String = "",
        waitingReason: String = "",
        needsSigning: Bool = false,
        signedWith: SignedWithState? = nil,
        buildNumber: Int64? = nil,
        retryOf: String = "",
        endReason: String = "",
        position: Int32 = 0,
        etaAt: Int64? = nil,
        nodeRequired: Bool = false,
        manualWindow: ManualWindowState? = nil,
        heavyType: String = "",
        requires: [String] = [],
        title: String = "",
        appKey: String = "",
        channel: String = "",
        progressPercent: Int32? = nil,
        progressLabel: String = ""
    ) {
        self.id = id
        self.kind = kind
        self.projectID = projectID
        self.threadID = threadID
        self.turnID = turnID
        self.initiatorID = initiatorID
        self.priority = priority
        self.state = state
        self.enqueuedAt = enqueuedAt
        self.startedAt = startedAt
        self.endedAt = endedAt
        self.cmd = cmd
        self.cwdRel = cwdRel
        self.srcCommit = srcCommit
        self.timeoutS = timeoutS
        self.exitCode = exitCode
        self.summary = summary
        self.artifacts = artifacts
        self.replacedBy = replacedBy
        self.resourceClass = resourceClass
        self.route = route
        self.nodeID = nodeID
        self.nodeName = nodeName
        self.ranOn = ranOn
        self.waitingReason = waitingReason
        self.needsSigning = needsSigning
        self.signedWith = signedWith
        self.buildNumber = buildNumber
        self.retryOf = retryOf
        self.endReason = endReason
        self.position = position
        self.etaAt = etaAt
        self.nodeRequired = nodeRequired
        self.manualWindow = manualWindow
        self.heavyType = heavyType
        self.requires = requires
        self.title = title
        self.appKey = appKey
        self.channel = channel
        self.progressPercent = progressPercent
        self.progressLabel = progressLabel
    }

    enum CodingKeys: String, CodingKey {
        case id, kind
        case projectID = "project_id"
        case threadID = "thread_id"
        case turnID = "turn_id"
        case initiatorID = "initiator_id"
        case priority, state
        case enqueuedAt = "enqueued_at"
        case startedAt = "started_at"
        case endedAt = "ended_at"
        case cmd
        case cwdRel = "cwd_rel"
        case srcCommit = "src_commit"
        case timeoutS = "timeout_s"
        case exitCode = "exit_code"
        case summary, artifacts
        case replacedBy = "replaced_by"
        case resourceClass = "resource_class"
        case route
        case nodeID = "node_id"
        case nodeName = "node_name"
        case ranOn = "ran_on"
        case waitingReason = "waiting_reason"
        case needsSigning = "needs_signing"
        case signedWith = "signed_with"
        case buildNumber = "build_number"
        case retryOf = "retry_of"
        case endReason = "end_reason"
        case position
        case etaAt = "eta_at"
        case nodeRequired = "node_required"
        case manualWindow = "manual_window"
        case heavyType = "heavy_type"
        case requires, title
        case appKey = "app_key"
        case channel
        case progressPercent = "progress_percent"
        case progressLabel = "progress_label"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(kind, forKey: .kind)
        try c.encode(projectID, forKey: .projectID)
        try c.encode(threadID, forKey: .threadID)
        try c.encode(turnID, forKey: .turnID)
        try c.encode(initiatorID, forKey: .initiatorID)
        try c.encode(priority, forKey: .priority)
        try c.encode(state, forKey: .state)
        try c.encode(enqueuedAt, forKey: .enqueuedAt)
        try c.encode(startedAt, forKey: .startedAt)
        try c.encode(endedAt, forKey: .endedAt)
        try c.encode(cmd, forKey: .cmd)
        try c.encode(cwdRel, forKey: .cwdRel)
        try c.encode(srcCommit, forKey: .srcCommit)
        try c.encode(timeoutS, forKey: .timeoutS)
        try c.encode(exitCode, forKey: .exitCode)
        try c.encode(summary, forKey: .summary)
        try c.encode(artifacts, forKey: .artifacts)
        try c.encode(replacedBy, forKey: .replacedBy)
        try c.encode(resourceClass, forKey: .resourceClass)
        try c.encode(route, forKey: .route)
        try c.encode(nodeID, forKey: .nodeID)
        try c.encode(nodeName, forKey: .nodeName)
        try c.encode(ranOn, forKey: .ranOn)
        try c.encode(waitingReason, forKey: .waitingReason)
        try c.encode(needsSigning, forKey: .needsSigning)
        try c.encode(signedWith, forKey: .signedWith)
        try c.encode(buildNumber, forKey: .buildNumber)
        try c.encode(retryOf, forKey: .retryOf)
        try c.encode(endReason, forKey: .endReason)
        try c.encode(position, forKey: .position)
        try c.encode(etaAt, forKey: .etaAt)
        try c.encode(nodeRequired, forKey: .nodeRequired)
        try c.encode(manualWindow, forKey: .manualWindow)
        try c.encode(heavyType, forKey: .heavyType)
        try c.encode(requires, forKey: .requires)
        try c.encode(title, forKey: .title)
        try c.encode(appKey, forKey: .appKey)
        try c.encode(channel, forKey: .channel)
        try c.encode(progressPercent, forKey: .progressPercent)
        try c.encode(progressLabel, forKey: .progressLabel)
    }

    public static func from(_ j: Guildhall_V1_BuildJob) -> BuildJobRecord {
        BuildJobRecord(
            id: j.id,
            kind: j.kind.protoEnumName,
            projectID: j.projectID,
            threadID: j.threadID,
            turnID: j.turnID,
            initiatorID: j.initiatorID,
            priority: j.priority.protoEnumName,
            state: j.state.protoEnumName,
            enqueuedAt: j.enqueuedAt,
            startedAt: j.hasStartedAt ? j.startedAt : nil,
            endedAt: j.hasEndedAt ? j.endedAt : nil,
            cmd: j.cmd,
            cwdRel: j.cwdRel,
            srcCommit: j.srcCommit,
            timeoutS: j.timeoutS,
            exitCode: j.hasExitCode ? j.exitCode : nil,
            summary: j.summary,
            artifacts: j.artifacts.map(ArtifactState.from),
            replacedBy: j.replacedBy,
            resourceClass: j.resourceClass.protoEnumName,
            route: j.hasRoute ? .from(j.route) : nil,
            nodeID: j.nodeID,
            nodeName: j.nodeName,
            ranOn: j.ranOn,
            waitingReason: j.waitingReason,
            needsSigning: j.needsSigning,
            signedWith: j.hasSignedWith ? .from(j.signedWith) : nil,
            buildNumber: j.hasBuildNumber ? j.buildNumber : nil,
            retryOf: j.retryOf,
            endReason: j.endReason,
            position: j.position,
            etaAt: j.hasEtaAt ? j.etaAt : nil,
            nodeRequired: j.nodeRequired,
            manualWindow: j.hasManualWindow ? .from(j.manualWindow) : nil,
            heavyType: j.heavyType,
            requires: j.requires,
            title: j.title,
            appKey: j.appKey,
            channel: j.channel
        )
    }

    internal static func applying(
        existing: BuildJobRecord?,
        payload p: Guildhall_V1_BuildJobPayload,
        kind: String
    ) -> BuildJobRecord {
        var rec: BuildJobRecord
        if p.hasJob {
            rec = BuildJobRecord.from(p.job)
            if let existing {
                rec.progressPercent = existing.progressPercent
                rec.progressLabel = existing.progressLabel
            }
        } else if let existing {
            rec = existing
        } else {
            rec = BuildJobRecord()
        }

        if p.position != 0 || kind == "build.job.position" {
            rec.position = p.position
        }
        if kind == "build.job.queued" || kind == "build.job.position" {
            rec.etaAt = p.hasEtaAt ? p.etaAt : nil
        } else if p.hasEtaAt {
            rec.etaAt = p.etaAt
        }
        if p.hasRoute {
            rec.route = .from(p.route)
        }
        if kind == "build.job.started"
            && (rec.state.isEmpty || rec.state == Guildhall_V1_JobState.unspecified.protoEnumName)
        {
            rec.state = Guildhall_V1_JobState.running.protoEnumName
        }
        if kind == "build.job.progress" {
            rec.progressPercent = p.hasPercent ? p.percent : nil
            rec.progressLabel = p.label
        }
        if kind == "build.job.ended" {
            if !p.summary.isEmpty {
                rec.summary = p.summary
            }
            rec.progressPercent = nil
            rec.progressLabel = ""
        }
        return rec
    }

    internal mutating func applyRouted(_ p: Guildhall_V1_BuildJobRouted) {
        if p.hasRoute {
            route = .from(p.route)
            if !p.route.nodeID.isEmpty {
                nodeID = p.route.nodeID
            }
            if !p.route.nodeName.isEmpty {
                nodeName = p.route.nodeName
            }
        }
        if !p.node.isEmpty && nodeName.isEmpty {
            nodeName = p.node
        }
        nodeRequired = p.nodeRequired
    }
}

public struct QueueStatusState: Codable, Sendable, Equatable, Hashable {
    public var paused: Bool
    public var pausedBy: String
    public var pausedAt: Int64?
    public var length: Int32
    public var runningJobID: String
    public var manualWindow: ManualWindowState?

    public init(
        paused: Bool = false,
        pausedBy: String = "",
        pausedAt: Int64? = nil,
        length: Int32 = 0,
        runningJobID: String = "",
        manualWindow: ManualWindowState? = nil
    ) {
        self.paused = paused
        self.pausedBy = pausedBy
        self.pausedAt = pausedAt
        self.length = length
        self.runningJobID = runningJobID
        self.manualWindow = manualWindow
    }

    enum CodingKeys: String, CodingKey {
        case paused
        case pausedBy = "paused_by"
        case pausedAt = "paused_at"
        case length
        case runningJobID = "running_job_id"
        case manualWindow = "manual_window"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(paused, forKey: .paused)
        try c.encode(pausedBy, forKey: .pausedBy)
        try c.encode(pausedAt, forKey: .pausedAt)
        try c.encode(length, forKey: .length)
        try c.encode(runningJobID, forKey: .runningJobID)
        try c.encode(manualWindow, forKey: .manualWindow)
    }

    public static func from(_ s: Guildhall_V1_QueueStatus) -> QueueStatusState {
        QueueStatusState(
            paused: s.paused,
            pausedBy: s.pausedBy,
            pausedAt: s.hasPausedAt ? s.pausedAt : nil,
            length: s.length,
            runningJobID: s.runningJobID,
            manualWindow: s.hasManualWindow ? .from(s.manualWindow) : nil
        )
    }
}

public struct SignOffRequestRecord: Codable, Sendable, Equatable, Hashable {
    public var requestID: String
    public var jobID: String
    public var threadID: String
    public var appKey: String
    public var version: String
    public var buildNumber: Int64
    public var kind: String
    public var requiredSigners: Int32
    public var signers: [MemberRefState]
    public var state: String
    public var expiresAt: Int64

    public init(
        requestID: String = "",
        jobID: String = "",
        threadID: String = "",
        appKey: String = "",
        version: String = "",
        buildNumber: Int64 = 0,
        kind: String = "",
        requiredSigners: Int32 = 0,
        signers: [MemberRefState] = [],
        state: String = "",
        expiresAt: Int64 = 0
    ) {
        self.requestID = requestID
        self.jobID = jobID
        self.threadID = threadID
        self.appKey = appKey
        self.version = version
        self.buildNumber = buildNumber
        self.kind = kind
        self.requiredSigners = requiredSigners
        self.signers = signers
        self.state = state
        self.expiresAt = expiresAt
    }

    enum CodingKeys: String, CodingKey {
        case requestID = "request_id"
        case jobID = "job_id"
        case threadID = "thread_id"
        case appKey = "app_key"
        case version
        case buildNumber = "build_number"
        case kind
        case requiredSigners = "required_signers"
        case signers, state
        case expiresAt = "expires_at"
    }

    public static func from(_ s: Guildhall_V1_SignOffRequest) -> SignOffRequestRecord {
        SignOffRequestRecord(
            requestID: s.requestID,
            jobID: s.jobID,
            threadID: s.threadID,
            appKey: s.appKey,
            version: s.version,
            buildNumber: s.buildNumber,
            kind: s.kind,
            requiredSigners: s.requiredSigners,
            signers: s.signers.map(MemberRefState.from),
            state: s.state.protoEnumName,
            expiresAt: s.expiresAt
        )
    }
}

public struct ProjectRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var organizationID: String
    public var name: String
    public var stage: String
    public var defaultBackend: String
    public var feishuGroupID: String
    public var feishuBaseApp: String
    public var repositoryIDs: [String]
    public var createdAt: Int64
    public var version: Int64
    public var departmentID: String

    public init(
        id: String = "",
        organizationID: String = "",
        name: String = "",
        stage: String = "",
        defaultBackend: String = "",
        feishuGroupID: String = "",
        feishuBaseApp: String = "",
        repositoryIDs: [String] = [],
        createdAt: Int64 = 0,
        version: Int64 = 0,
        departmentID: String = ""
    ) {
        self.id = id
        self.organizationID = organizationID
        self.name = name
        self.stage = stage
        self.defaultBackend = defaultBackend
        self.feishuGroupID = feishuGroupID
        self.feishuBaseApp = feishuBaseApp
        self.repositoryIDs = repositoryIDs
        self.createdAt = createdAt
        self.version = version
        self.departmentID = departmentID
    }

    enum CodingKeys: String, CodingKey {
        case id
        case organizationID = "organization_id"
        case name, stage
        case defaultBackend = "default_backend"
        case feishuGroupID = "feishu_group_id"
        case feishuBaseApp = "feishu_base_app"
        case repositoryIDs = "repository_ids"
        case createdAt = "created_at"
        case version
        case departmentID = "department_id"
    }

    public static func from(_ p: Guildhall_V1_Project) -> ProjectRecord {
        ProjectRecord(
            id: p.id,
            organizationID: p.organizationID,
            name: p.name,
            stage: p.stage,
            defaultBackend: p.defaultBackend,
            feishuGroupID: p.feishuGroupID,
            feishuBaseApp: p.feishuBaseApp,
            repositoryIDs: p.repositoryIds,
            createdAt: p.createdAt,
            version: p.version,
            departmentID: p.departmentID
        )
    }
}

public struct BoardCardState: Codable, Sendable, Equatable, Hashable {
    public var backlogItemID: String
    public var column: String
    public var sortKey: String
    public var version: Int64

    public init(backlogItemID: String = "", column: String = "", sortKey: String = "", version: Int64 = 0) {
        self.backlogItemID = backlogItemID
        self.column = column
        self.sortKey = sortKey
        self.version = version
    }

    enum CodingKeys: String, CodingKey {
        case backlogItemID = "backlog_item_id"
        case column
        case sortKey = "sort_key"
        case version
    }

    public static func from(_ c: Guildhall_V1_BoardCard) -> BoardCardState {
        BoardCardState(backlogItemID: c.backlogItemID, column: c.column, sortKey: c.sortKey, version: c.version)
    }
}

public struct SyncConflictState: Codable, Sendable, Equatable, Hashable {
    public var field: String
    public var localJSON: String
    public var remoteJSON: String
    public var baseJSON: String

    public init(field: String = "", localJSON: String = "", remoteJSON: String = "", baseJSON: String = "") {
        self.field = field
        self.localJSON = localJSON
        self.remoteJSON = remoteJSON
        self.baseJSON = baseJSON
    }

    enum CodingKeys: String, CodingKey {
        case field
        case localJSON = "local_json"
        case remoteJSON = "remote_json"
        case baseJSON = "base_json"
    }
}

public struct BacklogItemRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var projectID: String
    public var key: String
    public var title: String
    public var fieldsJSON: String
    public var version: Int64
    public var feishuRecordID: String
    public var syncState: String
    public var conflicts: [SyncConflictState]
    public var updatedBy: String
    public var updatedAt: Int64
    public var card: BoardCardState?

    public init(
        id: String = "",
        projectID: String = "",
        key: String = "",
        title: String = "",
        fieldsJSON: String = "",
        version: Int64 = 0,
        feishuRecordID: String = "",
        syncState: String = "",
        conflicts: [SyncConflictState] = [],
        updatedBy: String = "",
        updatedAt: Int64 = 0,
        card: BoardCardState? = nil
    ) {
        self.id = id
        self.projectID = projectID
        self.key = key
        self.title = title
        self.fieldsJSON = fieldsJSON
        self.version = version
        self.feishuRecordID = feishuRecordID
        self.syncState = syncState
        self.conflicts = conflicts
        self.updatedBy = updatedBy
        self.updatedAt = updatedAt
        self.card = card
    }

    enum CodingKeys: String, CodingKey {
        case id
        case projectID = "project_id"
        case key, title
        case fieldsJSON = "fields_json"
        case version
        case feishuRecordID = "feishu_record_id"
        case syncState = "sync_state"
        case conflicts
        case updatedBy = "updated_by"
        case updatedAt = "updated_at"
        case card
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(projectID, forKey: .projectID)
        try c.encode(key, forKey: .key)
        try c.encode(title, forKey: .title)
        try c.encode(fieldsJSON, forKey: .fieldsJSON)
        try c.encode(version, forKey: .version)
        try c.encode(feishuRecordID, forKey: .feishuRecordID)
        try c.encode(syncState, forKey: .syncState)
        try c.encode(conflicts, forKey: .conflicts)
        try c.encode(updatedBy, forKey: .updatedBy)
        try c.encode(updatedAt, forKey: .updatedAt)
        try c.encode(card, forKey: .card)
    }

    public static func from(_ b: Guildhall_V1_BacklogItem) -> BacklogItemRecord {
        BacklogItemRecord(
            id: b.id,
            projectID: b.projectID,
            key: b.key,
            title: b.title,
            fieldsJSON: b.fieldsJson,
            version: b.version,
            feishuRecordID: b.feishuRecordID,
            syncState: b.syncState.protoEnumName,
            conflicts: b.conflicts.map {
                SyncConflictState(field: $0.field, localJSON: $0.localJson, remoteJSON: $0.remoteJson, baseJSON: $0.baseJson)
            },
            updatedBy: b.updatedBy,
            updatedAt: b.updatedAt,
            card: b.hasCard ? .from(b.card) : nil
        )
    }
}

public struct DailyLogEntryRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var projectID: String
    public var day: String
    public var kind: String
    public var ref: String
    public var body: String
    public var at: Int64

    public init(id: String = "", projectID: String = "", day: String = "", kind: String = "", ref: String = "", body: String = "", at: Int64 = 0) {
        self.id = id
        self.projectID = projectID
        self.day = day
        self.kind = kind
        self.ref = ref
        self.body = body
        self.at = at
    }

    enum CodingKeys: String, CodingKey {
        case id
        case projectID = "project_id"
        case day, kind, ref, body, at
    }

    public static func from(_ e: Guildhall_V1_DailyLogEntry) -> DailyLogEntryRecord {
        DailyLogEntryRecord(id: e.id, projectID: e.projectID, day: e.day, kind: e.kind, ref: e.ref, body: e.body, at: e.at)
    }
}

public struct RoleGrantRecord: Codable, Sendable, Equatable, Hashable {
    public var memberID: String
    public var role: String
    public var scope: String
    public var grantedBy: String
    public var grantedAt: Int64
    public var expiresAt: Int64?
    public var reason: String
    public var grantID: String

    public init(
        memberID: String = "",
        role: String = "",
        scope: String = "",
        grantedBy: String = "",
        grantedAt: Int64 = 0,
        expiresAt: Int64? = nil,
        reason: String = "",
        grantID: String = ""
    ) {
        self.memberID = memberID
        self.role = role
        self.scope = scope
        self.grantedBy = grantedBy
        self.grantedAt = grantedAt
        self.expiresAt = expiresAt
        self.reason = reason
        self.grantID = grantID
    }

    enum CodingKeys: String, CodingKey {
        case memberID = "member_id"
        case role, scope
        case grantedBy = "granted_by"
        case grantedAt = "granted_at"
        case expiresAt = "expires_at"
        case reason
        case grantID = "grant_id"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(memberID, forKey: .memberID)
        try c.encode(role, forKey: .role)
        try c.encode(scope, forKey: .scope)
        try c.encode(grantedBy, forKey: .grantedBy)
        try c.encode(grantedAt, forKey: .grantedAt)
        try c.encode(expiresAt, forKey: .expiresAt)
        try c.encode(reason, forKey: .reason)
        try c.encode(grantID, forKey: .grantID)
    }

    internal var matchKey: String {
        grantID.isEmpty ? "\(memberID)|\(role)|\(scope)" : grantID
    }

    public static func from(_ g: Guildhall_V1_RoleGrant) -> RoleGrantRecord {
        RoleGrantRecord(
            memberID: g.memberID,
            role: g.role.protoEnumName,
            scope: g.scope,
            grantedBy: g.grantedBy,
            grantedAt: g.grantedAt,
            expiresAt: g.hasExpiresAt ? g.expiresAt : nil,
            reason: g.reason,
            grantID: g.grantID
        )
    }
}

public struct MemberRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var name: String
    public var status: String
    public var feishuOpenID: String
    public var feishuUnionID: String
    public var language: String
    public var gitName: String
    public var gitEmail: String
    public var githubLogin: String
    public var departmentID: String
    public var departmentName: String
    public var provisionedBy: String
    public var provisionedAt: Int64?
    public var deactivatedAt: Int64?
    public var deactivatedBy: String
    public var lastSignInAt: Int64?
    public var roles: [RoleGrantRecord]
    public var projectIDs: [String]
    public var isOwner: Bool
    public var version: Int64
    public var focusUntil: Int64?

    public init(
        id: String = "",
        name: String = "",
        status: String = "",
        feishuOpenID: String = "",
        feishuUnionID: String = "",
        language: String = "",
        gitName: String = "",
        gitEmail: String = "",
        githubLogin: String = "",
        departmentID: String = "",
        departmentName: String = "",
        provisionedBy: String = "",
        provisionedAt: Int64? = nil,
        deactivatedAt: Int64? = nil,
        deactivatedBy: String = "",
        lastSignInAt: Int64? = nil,
        roles: [RoleGrantRecord] = [],
        projectIDs: [String] = [],
        isOwner: Bool = false,
        version: Int64 = 0,
        focusUntil: Int64? = nil
    ) {
        self.id = id
        self.name = name
        self.status = status
        self.feishuOpenID = feishuOpenID
        self.feishuUnionID = feishuUnionID
        self.language = language
        self.gitName = gitName
        self.gitEmail = gitEmail
        self.githubLogin = githubLogin
        self.departmentID = departmentID
        self.departmentName = departmentName
        self.provisionedBy = provisionedBy
        self.provisionedAt = provisionedAt
        self.deactivatedAt = deactivatedAt
        self.deactivatedBy = deactivatedBy
        self.lastSignInAt = lastSignInAt
        self.roles = roles
        self.projectIDs = projectIDs
        self.isOwner = isOwner
        self.version = version
        self.focusUntil = focusUntil
    }

    enum CodingKeys: String, CodingKey {
        case id, name, status
        case feishuOpenID = "feishu_open_id"
        case feishuUnionID = "feishu_union_id"
        case language
        case gitName = "git_name"
        case gitEmail = "git_email"
        case githubLogin = "github_login"
        case departmentID = "department_id"
        case departmentName = "department_name"
        case provisionedBy = "provisioned_by"
        case provisionedAt = "provisioned_at"
        case deactivatedAt = "deactivated_at"
        case deactivatedBy = "deactivated_by"
        case lastSignInAt = "last_sign_in_at"
        case roles
        case projectIDs = "project_ids"
        case isOwner = "is_owner"
        case version
        case focusUntil = "focus_until"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(name, forKey: .name)
        try c.encode(status, forKey: .status)
        try c.encode(feishuOpenID, forKey: .feishuOpenID)
        try c.encode(feishuUnionID, forKey: .feishuUnionID)
        try c.encode(language, forKey: .language)
        try c.encode(gitName, forKey: .gitName)
        try c.encode(gitEmail, forKey: .gitEmail)
        try c.encode(githubLogin, forKey: .githubLogin)
        try c.encode(departmentID, forKey: .departmentID)
        try c.encode(departmentName, forKey: .departmentName)
        try c.encode(provisionedBy, forKey: .provisionedBy)
        try c.encode(provisionedAt, forKey: .provisionedAt)
        try c.encode(deactivatedAt, forKey: .deactivatedAt)
        try c.encode(deactivatedBy, forKey: .deactivatedBy)
        try c.encode(lastSignInAt, forKey: .lastSignInAt)
        try c.encode(roles, forKey: .roles)
        try c.encode(projectIDs, forKey: .projectIDs)
        try c.encode(isOwner, forKey: .isOwner)
        try c.encode(version, forKey: .version)
        try c.encode(focusUntil, forKey: .focusUntil)
    }

    public static func from(_ m: Guildhall_V1_Member) -> MemberRecord {
        MemberRecord(
            id: m.id,
            name: m.name,
            status: m.status.protoEnumName,
            feishuOpenID: m.feishuOpenID,
            feishuUnionID: m.feishuUnionID,
            language: m.language,
            gitName: m.gitName,
            gitEmail: m.gitEmail,
            githubLogin: m.githubLogin,
            departmentID: m.departmentID,
            departmentName: m.departmentName,
            provisionedBy: m.provisionedBy,
            provisionedAt: m.hasProvisionedAt ? m.provisionedAt : nil,
            deactivatedAt: m.hasDeactivatedAt ? m.deactivatedAt : nil,
            deactivatedBy: m.deactivatedBy,
            lastSignInAt: m.hasLastSignInAt ? m.lastSignInAt : nil,
            roles: m.roles.map(RoleGrantRecord.from),
            projectIDs: m.projectIds,
            isOwner: m.isOwner,
            version: m.version,
            focusUntil: m.hasFocusUntil ? m.focusUntil : nil
        )
    }
}

public struct NotificationRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var kind: String
    public var ref: String
    public var state: String
    public var heldUntil: Int64?
    public var at: Int64
    public var titleKey: String
    public var params: [String: String]
    public var link: String

    public init(
        id: String = "",
        kind: String = "",
        ref: String = "",
        state: String = "",
        heldUntil: Int64? = nil,
        at: Int64 = 0,
        titleKey: String = "",
        params: [String: String] = [:],
        link: String = ""
    ) {
        self.id = id
        self.kind = kind
        self.ref = ref
        self.state = state
        self.heldUntil = heldUntil
        self.at = at
        self.titleKey = titleKey
        self.params = params
        self.link = link
    }

    enum CodingKeys: String, CodingKey {
        case id, kind, ref, state
        case heldUntil = "held_until"
        case at
        case titleKey = "title_key"
        case params, link
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(kind, forKey: .kind)
        try c.encode(ref, forKey: .ref)
        try c.encode(state, forKey: .state)
        try c.encode(heldUntil, forKey: .heldUntil)
        try c.encode(at, forKey: .at)
        try c.encode(titleKey, forKey: .titleKey)
        try c.encode(params, forKey: .params)
        try c.encode(link, forKey: .link)
    }

    public static func from(_ n: Guildhall_V1_Notification) -> NotificationRecord {
        NotificationRecord(
            id: n.id,
            kind: n.kind,
            ref: n.ref,
            state: n.state.protoEnumName,
            heldUntil: n.hasHeldUntil ? n.heldUntil : nil,
            at: n.at,
            titleKey: n.titleKey,
            params: n.params,
            link: n.link
        )
    }
}

public struct SettingRecord: Codable, Sendable, Equatable, Hashable {
    public var key: String
    public var scope: String
    public var valueJSON: String
    public var defaultJSON: String
    public var isSet: Bool
    public var version: Int64
    public var updatedBy: String
    public var updatedAt: Int64?
    public var editRole: String

    public init(
        key: String = "",
        scope: String = "",
        valueJSON: String = "",
        defaultJSON: String = "",
        isSet: Bool = false,
        version: Int64 = 0,
        updatedBy: String = "",
        updatedAt: Int64? = nil,
        editRole: String = ""
    ) {
        self.key = key
        self.scope = scope
        self.valueJSON = valueJSON
        self.defaultJSON = defaultJSON
        self.isSet = isSet
        self.version = version
        self.updatedBy = updatedBy
        self.updatedAt = updatedAt
        self.editRole = editRole
    }

    enum CodingKeys: String, CodingKey {
        case key, scope
        case valueJSON = "value_json"
        case defaultJSON = "default_json"
        case isSet = "is_set"
        case version
        case updatedBy = "updated_by"
        case updatedAt = "updated_at"
        case editRole = "edit_role"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(key, forKey: .key)
        try c.encode(scope, forKey: .scope)
        try c.encode(valueJSON, forKey: .valueJSON)
        try c.encode(defaultJSON, forKey: .defaultJSON)
        try c.encode(isSet, forKey: .isSet)
        try c.encode(version, forKey: .version)
        try c.encode(updatedBy, forKey: .updatedBy)
        try c.encode(updatedAt, forKey: .updatedAt)
        try c.encode(editRole, forKey: .editRole)
    }

    public static func from(_ s: Guildhall_V1_Setting) -> SettingRecord {
        SettingRecord(
            key: s.key,
            scope: s.scope.protoEnumName,
            valueJSON: s.valueJson,
            defaultJSON: s.defaultJson,
            isSet: s.isSet,
            version: s.version,
            updatedBy: s.updatedBy,
            updatedAt: s.hasUpdatedAt ? s.updatedAt : nil,
            editRole: s.editRole
        )
    }
}

public struct PrivacyRecord: Codable, Sendable, Equatable, Hashable {
    public var currentVersion: Int32
    public var ackedVersion: Int32
    public var needsAck: Bool

    public init(currentVersion: Int32 = 0, ackedVersion: Int32 = 0, needsAck: Bool? = nil) {
        self.currentVersion = currentVersion
        self.ackedVersion = ackedVersion
        self.needsAck = needsAck ?? (ackedVersion < currentVersion)
    }

    enum CodingKeys: String, CodingKey {
        case currentVersion = "current_version"
        case ackedVersion = "acked_version"
        case needsAck = "needs_ack"
    }

    public static func from(_ p: Guildhall_V1_PrivacyState) -> PrivacyRecord {
        PrivacyRecord(
            currentVersion: p.currentVersion,
            ackedVersion: p.ackedVersion,
            needsAck: p.ackedVersion < p.currentVersion
        )
    }
}

public struct OwnershipTransferRecord: Codable, Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var from: MemberRefState?
    public var to: MemberRefState?
    public var startedAt: Int64
    public var expiresAt: Int64
    public var state: String
    public var resolvedAt: Int64?

    public init(
        id: String = "",
        from: MemberRefState? = nil,
        to: MemberRefState? = nil,
        startedAt: Int64 = 0,
        expiresAt: Int64 = 0,
        state: String = "",
        resolvedAt: Int64? = nil
    ) {
        self.id = id
        self.from = from
        self.to = to
        self.startedAt = startedAt
        self.expiresAt = expiresAt
        self.state = state
        self.resolvedAt = resolvedAt
    }

    enum CodingKeys: String, CodingKey {
        case id, from, to
        case startedAt = "started_at"
        case expiresAt = "expires_at"
        case state
        case resolvedAt = "resolved_at"
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(id, forKey: .id)
        try c.encode(from, forKey: .from)
        try c.encode(to, forKey: .to)
        try c.encode(startedAt, forKey: .startedAt)
        try c.encode(expiresAt, forKey: .expiresAt)
        try c.encode(state, forKey: .state)
        try c.encode(resolvedAt, forKey: .resolvedAt)
    }

    public static func from(_ t: Guildhall_V1_OwnershipTransfer) -> OwnershipTransferRecord {
        OwnershipTransferRecord(
            id: t.id,
            from: t.hasFrom ? .from(t.from) : nil,
            to: t.hasTo ? .from(t.to) : nil,
            startedAt: t.startedAt,
            expiresAt: t.expiresAt,
            state: t.state.protoEnumName,
            resolvedAt: t.hasResolvedAt ? t.resolvedAt : nil
        )
    }
}

public struct AlertRoutedRecord: Codable, Sendable, Equatable, Hashable {
    public var alertID: String
    public var escalationLevel: Int32

    public init(alertID: String = "", escalationLevel: Int32 = 0) {
        self.alertID = alertID
        self.escalationLevel = escalationLevel
    }

    enum CodingKeys: String, CodingKey {
        case alertID = "alert_id"
        case escalationLevel = "escalation_level"
    }
}

public struct TestCheckState: Codable, Sendable, Equatable, Hashable {
    public var key: String
    public var state: String
    public var errorText: String
    public var durationMs: Int64
    public var facts: [String: String]

    public init(key: String = "", state: String = "", errorText: String = "", durationMs: Int64 = 0, facts: [String: String] = [:]) {
        self.key = key
        self.state = state
        self.errorText = errorText
        self.durationMs = durationMs
        self.facts = facts
    }

    enum CodingKeys: String, CodingKey {
        case key, state
        case errorText = "error_text"
        case durationMs = "duration_ms"
        case facts
    }
}

public struct TestResultState: Codable, Sendable, Equatable, Hashable {
    public var testID: String
    public var state: String
    public var checks: [TestCheckState]
    public var startedAt: Int64
    public var endedAt: Int64?
    public var summary: String

    public init(testID: String = "", state: String = "", checks: [TestCheckState] = [], startedAt: Int64 = 0, endedAt: Int64? = nil, summary: String = "") {
        self.testID = testID
        self.state = state
        self.checks = checks
        self.startedAt = startedAt
        self.endedAt = endedAt
        self.summary = summary
    }

    enum CodingKeys: String, CodingKey {
        case testID = "test_id"
        case state, checks
        case startedAt = "started_at"
        case endedAt = "ended_at"
        case summary
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.container(keyedBy: CodingKeys.self)
        try c.encode(testID, forKey: .testID)
        try c.encode(state, forKey: .state)
        try c.encode(checks, forKey: .checks)
        try c.encode(startedAt, forKey: .startedAt)
        try c.encode(endedAt, forKey: .endedAt)
        try c.encode(summary, forKey: .summary)
    }

    public static func from(_ tr: Guildhall_V1_TestResult) -> TestResultState {
        TestResultState(
            testID: tr.testID,
            state: tr.state.protoEnumName,
            checks: tr.checks.map {
                TestCheckState(
                    key: $0.key,
                    state: $0.state.protoEnumName,
                    errorText: $0.errorText,
                    durationMs: $0.durationMs,
                    facts: $0.facts
                )
            },
            startedAt: tr.startedAt,
            endedAt: tr.hasEndedAt ? tr.endedAt : nil,
            summary: tr.summary
        )
    }
}
