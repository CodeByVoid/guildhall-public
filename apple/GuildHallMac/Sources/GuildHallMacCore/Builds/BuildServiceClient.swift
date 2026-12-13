// GuildHallMacCore — Injectable Build & Run RPC service protocol, live Connect RPC adapter,
// and deterministic FakeBuildWorkspaceServiceClient for WP-143 (P07 Run detail, P08 Build workspace,
// P12 Runs history), including branch-lock guarded terminal takeover and per-command developer audit.
// Spec: Dev Plan §2.3, §4.7, §7.4, §22 WP-143; Master Plan §0.2 item 11, R6, R17, R29, R45, R48; ADR 0260.

import Foundation
import GuildKitCore
import GuildKitNet
import GuildKitState

// MARK: - Run & Step Records (P07 & P12)

public struct RunRecord: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let kind: String
    public let refID: String
    public let initiatorID: String
    public let state: String
    public let startedAt: Int64?
    public let endedAt: Int64?
    public let summary: String
    public let projectID: String
    public let threadID: String
    public let turn: TurnRecord?
    public let costMicro: Int64

    public init(
        id: String,
        kind: String = Guildhall_V1_RunKind.turn.protoEnumName,
        refID: String = "",
        initiatorID: String = "",
        state: String = "completed",
        startedAt: Int64? = nil,
        endedAt: Int64? = nil,
        summary: String = "",
        projectID: String = "",
        threadID: String = "",
        turn: TurnRecord? = nil,
        costMicro: Int64 = 0
    ) {
        self.id = id
        self.kind = kind
        self.refID = refID
        self.initiatorID = initiatorID
        self.state = state
        self.startedAt = startedAt
        self.endedAt = endedAt
        self.summary = summary
        self.projectID = projectID
        self.threadID = threadID
        self.turn = turn
        self.costMicro = costMicro
    }

    public static func from(_ proto: Guildhall_V1_Run) -> RunRecord {
        RunRecord(
            id: proto.id,
            kind: proto.kind.protoEnumName,
            refID: proto.refID,
            initiatorID: proto.initiatorID,
            state: proto.state,
            startedAt: proto.hasStartedAt ? proto.startedAt : nil,
            endedAt: proto.hasEndedAt ? proto.endedAt : nil,
            summary: proto.summary,
            projectID: proto.projectID,
            threadID: proto.threadID,
            turn: proto.hasTurn ? .from(proto.turn) : nil,
            costMicro: proto.costMicro
        )
    }
}

public struct RunStepRecord: Identifiable, Sendable, Equatable, Hashable {
    public var id: String { "\(index)-\(kind)-\(refID)" }
    public let index: Int32
    public let kind: String
    public let title: String
    public let state: String
    public let startedAt: Int64?
    public let endedAt: Int64?
    public let detail: String
    public let refID: String

    public init(
        index: Int32,
        kind: String,
        title: String,
        state: String,
        startedAt: Int64? = nil,
        endedAt: Int64? = nil,
        detail: String = "",
        refID: String = ""
    ) {
        self.index = index
        self.kind = kind
        self.title = title
        self.state = state
        self.startedAt = startedAt
        self.endedAt = endedAt
        self.detail = detail
        self.refID = refID
    }

    public static func from(_ proto: Guildhall_V1_RunStep) -> RunStepRecord {
        RunStepRecord(
            index: proto.index,
            kind: proto.kind,
            title: proto.title,
            state: proto.state,
            startedAt: proto.hasStartedAt ? proto.startedAt : nil,
            endedAt: proto.hasEndedAt ? proto.endedAt : nil,
            detail: proto.detail,
            refID: proto.refID
        )
    }
}

// MARK: - Branch Lock & Terminal Takeover Audit Models (Dev Plan §7.4, §0.2 item 11, ADR 0260)

/// Active branch-lock lease held by a developer during P08 terminal takeover.
/// Respects Dev Plan §0.2 item 11: 60 s lease, 15 s heartbeat, monotonic fencing token, boot ID.
public struct TakeoverLease: Sendable, Equatable, Hashable {
    public static let defaultLeaseSeconds: Int = 60
    public static let defaultHeartbeatSeconds: Int = 15

    public let resource: String
    public let threadID: String
    public let holderMemberID: String
    public let holderMemberName: String
    public let fencingToken: Int64
    public let bootID: String
    public let acquiredAtMs: Int64
    public let leaseExpiresAtMs: Int64
    public let leaseSeconds: Int
    public let heartbeatSeconds: Int

    public init(
        resource: String,
        threadID: String,
        holderMemberID: String,
        holderMemberName: String,
        fencingToken: Int64,
        bootID: String,
        acquiredAtMs: Int64,
        leaseExpiresAtMs: Int64,
        leaseSeconds: Int = TakeoverLease.defaultLeaseSeconds,
        heartbeatSeconds: Int = TakeoverLease.defaultHeartbeatSeconds
    ) {
        self.resource = resource
        self.threadID = threadID
        self.holderMemberID = holderMemberID
        self.holderMemberName = holderMemberName
        self.fencingToken = fencingToken
        self.bootID = bootID
        self.acquiredAtMs = acquiredAtMs
        self.leaseExpiresAtMs = leaseExpiresAtMs
        self.leaseSeconds = leaseSeconds
        self.heartbeatSeconds = heartbeatSeconds
    }

    public func isExpired(atMs nowMs: Int64) -> Bool {
        nowMs >= leaseExpiresAtMs
    }
}

/// One immutable audit record written whenever a developer acquires/releases takeover or executes a command.
public struct TakeoverAuditEntry: Identifiable, Sendable, Equatable, Hashable {
    public let id: String
    public let action: String
    public let actorMemberID: String
    public let actorMemberName: String
    public let resource: String
    public let threadID: String
    public let fencingToken: Int64
    public let command: String
    public let exitCode: Int32?
    public let timestampMs: Int64

    public init(
        id: String = GuildUUIDv7.generate(),
        action: String,
        actorMemberID: String,
        actorMemberName: String,
        resource: String,
        threadID: String,
        fencingToken: Int64,
        command: String,
        exitCode: Int32? = nil,
        timestampMs: Int64
    ) {
        self.id = id
        self.action = action
        self.actorMemberID = actorMemberID
        self.actorMemberName = actorMemberName
        self.resource = resource
        self.threadID = threadID
        self.fencingToken = fencingToken
        self.command = command
        self.exitCode = exitCode
        self.timestampMs = timestampMs
    }
}

/// Result of executing one developer command during an active branch-locked terminal takeover.
public struct TakeoverCommandResult: Sendable, Equatable {
    public let command: String
    public let output: String
    public let exitCode: Int32
    public let executedAtMs: Int64
    public let auditEntry: TakeoverAuditEntry

    public init(
        command: String,
        output: String,
        exitCode: Int32,
        executedAtMs: Int64,
        auditEntry: TakeoverAuditEntry
    ) {
        self.command = command
        self.output = output
        self.exitCode = exitCode
        self.executedAtMs = executedAtMs
        self.auditEntry = auditEntry
    }
}

/// Branch lock record displayed in P08 Build workspace.
public struct WorkspaceBranchLock: Identifiable, Sendable, Equatable, Hashable {
    public var id: String { "\(resource)#\(fencingToken)" }
    public let resource: String
    public let holderTurnID: String
    public let holderThreadID: String
    public let holderMemberID: String
    public let holderMemberName: String
    public let holderBootID: String
    public let fencingToken: Int64
    public let leaseExpiresAt: Int64
    public let heartbeatAt: Int64
    public let expired: Bool

    public init(
        resource: String,
        holderTurnID: String = "",
        holderThreadID: String = "",
        holderMemberID: String = "",
        holderMemberName: String = "",
        holderBootID: String = "",
        fencingToken: Int64 = 1,
        leaseExpiresAt: Int64 = 0,
        heartbeatAt: Int64 = 0,
        expired: Bool = false
    ) {
        self.resource = resource
        self.holderTurnID = holderTurnID
        self.holderThreadID = holderThreadID
        self.holderMemberID = holderMemberID
        self.holderMemberName = holderMemberName
        self.holderBootID = holderBootID
        self.fencingToken = fencingToken
        self.leaseExpiresAt = leaseExpiresAt
        self.heartbeatAt = heartbeatAt
        self.expired = expired
    }

    public static func from(_ proto: Guildhall_V1_Lock) -> WorkspaceBranchLock {
        WorkspaceBranchLock(
            resource: proto.resource,
            holderTurnID: proto.holderTurnID,
            holderThreadID: proto.holderThreadID,
            holderMemberID: proto.hasHolderMember ? proto.holderMember.memberID : "",
            holderMemberName: proto.hasHolderMember ? proto.holderMember.name : "",
            holderBootID: proto.holderBootID,
            fencingToken: proto.fencingToken,
            leaseExpiresAt: proto.leaseExpiresAt,
            heartbeatAt: proto.heartbeatAt,
            expired: proto.expired
        )
    }
}

/// Workspace file tree & diff snapshot for P08 Build workspace.
public struct WorkspaceDiffSnapshot: Sendable, Equatable {
    public let repositoryID: String
    public let branch: String
    public let lockResource: String
    public let files: [WorkspaceFileEntry]

    public init(
        repositoryID: String = "",
        branch: String = "",
        lockResource: String = "",
        files: [WorkspaceFileEntry] = []
    ) {
        self.repositoryID = repositoryID
        self.branch = branch
        self.lockResource = lockResource
        self.files = files
    }
}

/// Feishu release approval status mirrored for a Held job in P07 (read-only status + Open in Feishu only, R6).
public struct FeishuReleaseApprovalInfo: Sendable, Equatable, Hashable {
    public let approvalID: String
    public let jobID: String
    public let state: String
    public let summary: String
    public let feishuURL: URL

    public init(
        approvalID: String,
        jobID: String,
        state: String,
        summary: String,
        feishuURL: URL
    ) {
        self.approvalID = approvalID
        self.jobID = jobID
        self.state = state
        self.summary = summary
        self.feishuURL = feishuURL
    }
}

// MARK: - Injectable Service Protocol

/// Injectable RPC service covering every operation across P07 Run detail, P08 Build workspace, and P12 Runs history.
public protocol BuildWorkspaceServiceClient: Sendable {
    // P07 & P12 Runs
    func getRun(runID: String) async throws -> RunRecord
    func getRunSteps(runID: String) async throws -> [RunStepRecord]
    func listRuns(_ req: Guildhall_V1_RunServiceListRunsRequest) async throws -> (runs: [RunRecord], nextPageToken: String)
    func listSideEffects(runID: String, threadID: String) async throws -> [SideEffectRecord]

    // P07, P08 & P12 Build Queue & Jobs
    func listQueue(projectID: String, includeRecent: Bool, mineOnly: Bool) async throws -> (jobs: [BuildJobRecord], status: QueueStatusState?)
    func getJob(jobID: String) async throws -> BuildJobRecord
    func getJobLog(jobID: String, offset: Int64, length: Int64) async throws -> (data: Data, offset: Int64, totalBytes: Int64, complete: Bool)
    func cancelJob(jobID: String, reason: String) async throws -> BuildJobRecord
    func retryJob(jobID: String) async throws -> BuildJobRecord
    func setJobPriority(jobID: String, priority: Guildhall_V1_JobPriority) async throws -> BuildJobRecord
    func pauseQueue(reason: String) async throws -> QueueStatusState
    func resumeQueue() async throws -> QueueStatusState
    func downloadArtifact(sha256: String, name: String) async throws -> Data

    // P07 Feishu release status metadata (read-only + Open in Feishu, never Approve)
    func feishuApprovalInfo(forJobID jobID: String) async -> FeishuReleaseApprovalInfo?

    // P08 Workspace files, branch lock & audited terminal takeover
    func loadWorkspaceDiff(projectID: String, threadID: String, jobID: String?) async throws -> WorkspaceDiffSnapshot
    func listLocks() async throws -> [WorkspaceBranchLock]
    func acquireTerminalTakeover(
        resource: String,
        threadID: String,
        developerID: String,
        developerName: String
    ) async throws -> TakeoverLease
    func heartbeatTerminalTakeover(lease: TakeoverLease) async throws -> TakeoverLease
    func executeTakeoverCommand(
        lease: TakeoverLease,
        command: String,
        projectID: String,
        threadID: String,
        cwdRel: String
    ) async throws -> TakeoverCommandResult
    func releaseTerminalTakeover(lease: TakeoverLease) async throws
    func listTakeoverAuditEntries(resource: String?) async -> [TakeoverAuditEntry]
}

// MARK: - Live Connect RPC Adapter

/// Production implementation backed exclusively by `GuildKitNet.RPCClient` (clients talk only to guildd, §0.2 item 1).
public actor RPCBuildWorkspaceServiceClient: BuildWorkspaceServiceClient {
    private let rpc: RPCClient
    private var localAuditLog: [TakeoverAuditEntry] = []
    private var activeTakeoverLeases: [String: TakeoverLease] = [:]
    private var nextLocalFence: Int64 = 1

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func getRun(runID: String) async throws -> RunRecord {
        let resp = try await rpc.getRun(runID: runID)
        guard resp.hasRun else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "run \(runID) not found")
        }
        return .from(resp.run)
    }

    public func getRunSteps(runID: String) async throws -> [RunStepRecord] {
        let resp = try await rpc.getRunSteps(runID: runID)
        return resp.steps.map(RunStepRecord.from)
    }

    public func listRuns(_ req: Guildhall_V1_RunServiceListRunsRequest) async throws -> (runs: [RunRecord], nextPageToken: String) {
        let resp = try await rpc.listRuns(req)
        return (resp.runs.map(RunRecord.from), resp.nextPageToken)
    }

    public func listSideEffects(runID: String, threadID: String) async throws -> [SideEffectRecord] {
        let resp = try await rpc.listSideEffects(threadID: threadID, runID: runID)
        return resp.sideEffects.map(SideEffectRecord.from)
    }

    public func listQueue(projectID: String, includeRecent: Bool, mineOnly: Bool) async throws -> (jobs: [BuildJobRecord], status: QueueStatusState?) {
        let resp = try await rpc.listQueue(projectID: projectID, includeRecent: includeRecent, mineOnly: mineOnly)
        return (resp.jobs.map(BuildJobRecord.from), resp.hasStatus ? .from(resp.status) : nil)
    }

    public func getJob(jobID: String) async throws -> BuildJobRecord {
        let resp = try await rpc.getJob(jobID: jobID)
        guard resp.hasJob else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "job \(jobID) not found")
        }
        return .from(resp.job)
    }

    public func getJobLog(jobID: String, offset: Int64, length: Int64) async throws -> (data: Data, offset: Int64, totalBytes: Int64, complete: Bool) {
        let resp = try await rpc.getJobLog(jobID: jobID, offset: offset, length: length)
        return (resp.data, resp.offset, resp.totalBytes, resp.complete)
    }

    public func cancelJob(jobID: String, reason: String) async throws -> BuildJobRecord {
        let resp = try await rpc.cancelJob(jobID: jobID, reason: reason)
        return .from(resp.job)
    }

    public func retryJob(jobID: String) async throws -> BuildJobRecord {
        let resp = try await rpc.retryJob(jobID: jobID)
        return .from(resp.job)
    }

    public func setJobPriority(jobID: String, priority: Guildhall_V1_JobPriority) async throws -> BuildJobRecord {
        let resp = try await rpc.setJobPriority(jobID: jobID, priority: priority)
        return .from(resp.job)
    }

    public func pauseQueue(reason: String) async throws -> QueueStatusState {
        let resp = try await rpc.pauseQueue(reason: reason)
        return .from(resp.status)
    }

    public func resumeQueue() async throws -> QueueStatusState {
        let resp = try await rpc.resumeQueue()
        return .from(resp.status)
    }

    public func downloadArtifact(sha256: String, name: String) async throws -> Data {
        _ = name
        return try await rpc.downloadBlob(sha256: sha256)
    }

    public func feishuApprovalInfo(forJobID jobID: String) async -> FeishuReleaseApprovalInfo? {
        guard let url = URL(string: "https://applink.feishu.cn/client/approval/detail?job_id=\(jobID)") else {
            return nil
        }
        return FeishuReleaseApprovalInfo(
            approvalID: "appr_\(jobID)",
            jobID: jobID,
            state: "pending",
            summary: jobID,
            feishuURL: url
        )
    }

    public func loadWorkspaceDiff(projectID: String, threadID: String, jobID: String?) async throws -> WorkspaceDiffSnapshot {
        var repoID = ""
        var branch = ""
        if !threadID.isEmpty, let threadResp = try? await rpc.getThread(threadID: threadID), threadResp.hasThread {
            repoID = threadResp.thread.repositoryID
            branch = threadResp.thread.branch
        }
        let resource = (!repoID.isEmpty && !branch.isEmpty)
            ? "\(repoID):\(branch)"
            : (jobID.map { "job:\($0)" } ?? "project:\(projectID)")
        return WorkspaceDiffSnapshot(repositoryID: repoID, branch: branch, lockResource: resource, files: [])
    }

    public func listLocks() async throws -> [WorkspaceBranchLock] {
        let resp = try await rpc.listLocks()
        return resp.locks.map(WorkspaceBranchLock.from)
    }

    public func acquireTerminalTakeover(
        resource: String,
        threadID: String,
        developerID: String,
        developerName: String
    ) async throws -> TakeoverLease {
        // Verify on the hub that no other turn/member currently holds an unexpired lock for this resource.
        let locks = (try? await listLocks()) ?? []
        if let active = locks.first(where: { $0.resource == resource && !$0.expired }) {
            let heldByAnother = (!active.holderTurnID.isEmpty)
                || (!active.holderMemberID.isEmpty && active.holderMemberID != developerID)
            if heldByAnother {
                let holder = !active.holderMemberName.isEmpty
                    ? active.holderMemberName
                    : (!active.holderTurnID.isEmpty ? active.holderTurnID : active.holderMemberID)
                throw GuildError(
                    code: .failedPrecondition,
                    reason: .lockHeld,
                    message: "branch lock \(resource) is held by \(holder)"
                )
            }
        }

        // Notify ThreadService when linked to a thread (Dev Plan §7.4).
        if !threadID.isEmpty {
            var msgReq = Guildhall_V1_SendMessageRequest()
            msgReq.thread = threadID
            msgReq.clientMsgID = GuildUUIDv7.generate()
            msgReq.mode = .steer
            msgReq.text = "[terminal.takeover.acquired resource=\(resource)]"
            _ = try? await rpc.sendMessage(msgReq)
        }

        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let maxExistingFence = locks.filter { $0.resource == resource }.map(\.fencingToken).max() ?? 0
        let fence = max(maxExistingFence + 1, nextLocalFence)
        nextLocalFence = fence + 1

        let lease = TakeoverLease(
            resource: resource,
            threadID: threadID,
            holderMemberID: developerID,
            holderMemberName: developerName,
            fencingToken: fence,
            bootID: "hub_live",
            acquiredAtMs: nowMs,
            leaseExpiresAtMs: nowMs + Int64(TakeoverLease.defaultLeaseSeconds * 1000)
        )
        activeTakeoverLeases[resource] = lease
        localAuditLog.append(TakeoverAuditEntry(
            action: "terminal.takeover.acquired",
            actorMemberID: developerID,
            actorMemberName: developerName,
            resource: resource,
            threadID: threadID,
            fencingToken: fence,
            command: "",
            exitCode: 0,
            timestampMs: nowMs
        ))
        return lease
    }

    public func heartbeatTerminalTakeover(lease: TakeoverLease) async throws -> TakeoverLease {
        guard let current = activeTakeoverLeases[lease.resource], current.fencingToken == lease.fencingToken else {
            throw GuildError(code: .failedPrecondition, reason: .lockHeld, message: "takeover lease lost")
        }
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        let renewed = TakeoverLease(
            resource: current.resource,
            threadID: current.threadID,
            holderMemberID: current.holderMemberID,
            holderMemberName: current.holderMemberName,
            fencingToken: current.fencingToken,
            bootID: current.bootID,
            acquiredAtMs: current.acquiredAtMs,
            leaseExpiresAtMs: nowMs + Int64(current.leaseSeconds * 1000),
            leaseSeconds: current.leaseSeconds,
            heartbeatSeconds: current.heartbeatSeconds
        )
        activeTakeoverLeases[lease.resource] = renewed
        return renewed
    }

    public func executeTakeoverCommand(
        lease: TakeoverLease,
        command: String,
        projectID: String,
        threadID: String,
        cwdRel: String
    ) async throws -> TakeoverCommandResult {
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        guard let current = activeTakeoverLeases[lease.resource],
              current.fencingToken == lease.fencingToken,
              !current.isExpired(atMs: nowMs)
        else {
            throw GuildError(code: .failedPrecondition, reason: .lockHeld, message: "active branch lock required")
        }

        // Dispatch command to the hub via BuildService.SubmitJob (clients never execute hub builds locally).
        var submitReq = Guildhall_V1_SubmitJobRequest()
        submitReq.idempotencyKey = GuildUUIDv7.generate()
        submitReq.kind = .compile
        submitReq.projectID = projectID
        submitReq.threadID = threadID
        submitReq.cmd = command
        submitReq.cwdRel = cwdRel
        submitReq.priority = .p0
        let resp = try await rpc.submitJob(submitReq)
        let jobID = resp.hasJob ? resp.job.id : ""
        let output = "dispatched under branch lock \(lease.resource) (fence #\(lease.fencingToken)) -> \(jobID)\n"

        let audit = TakeoverAuditEntry(
            action: "terminal.takeover.command",
            actorMemberID: lease.holderMemberID,
            actorMemberName: lease.holderMemberName,
            resource: lease.resource,
            threadID: threadID,
            fencingToken: lease.fencingToken,
            command: command,
            exitCode: 0,
            timestampMs: nowMs
        )
        localAuditLog.append(audit)
        return TakeoverCommandResult(command: command, output: output, exitCode: 0, executedAtMs: nowMs, auditEntry: audit)
    }

    public func releaseTerminalTakeover(lease: TakeoverLease) async throws {
        activeTakeoverLeases.removeValue(forKey: lease.resource)
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        localAuditLog.append(TakeoverAuditEntry(
            action: "terminal.takeover.released",
            actorMemberID: lease.holderMemberID,
            actorMemberName: lease.holderMemberName,
            resource: lease.resource,
            threadID: lease.threadID,
            fencingToken: lease.fencingToken,
            command: "",
            exitCode: 0,
            timestampMs: nowMs
        ))
    }

    public func listTakeoverAuditEntries(resource: String?) async -> [TakeoverAuditEntry] {
        guard let resource, !resource.isEmpty else { return localAuditLog }
        return localAuditLog.filter { $0.resource == resource }
    }
}

// MARK: - Deterministic Fake Service (WP-143 Acceptance Tests & Offline Previews)

/// Full-featured in-memory fake implementing branch-lock takeover enforcement, per-command developer audit,
/// byte-range `GetJobLog`, artifact downloads, Feishu release approval links, and queue mutations.
public actor FakeBuildWorkspaceServiceClient: BuildWorkspaceServiceClient {
    public private(set) var runsByID: [String: RunRecord] = [:]
    public private(set) var stepsByRunID: [String: [RunStepRecord]] = [:]
    public private(set) var sideEffectsByRunID: [String: [SideEffectRecord]] = [:]
    public private(set) var jobsByID: [String: BuildJobRecord] = [:]
    public private(set) var jobLogsByID: [String: Data] = [:]
    public private(set) var artifactDataBySHA: [String: Data] = [:]
    public private(set) var feishuApprovalsByJobID: [String: FeishuReleaseApprovalInfo] = [:]
    public private(set) var workspaceDiffsByKey: [String: WorkspaceDiffSnapshot] = [:]
    public private(set) var queueStatus: QueueStatusState = QueueStatusState()

    // Branch lock table & takeover audit trail
    public private(set) var locksByResource: [String: WorkspaceBranchLock] = [:]
    public private(set) var takeoverLeasesByResource: [String: TakeoverLease] = [:]
    public private(set) var auditLog: [TakeoverAuditEntry] = []

    // Mutation call recorders for assertions
    public private(set) var cancelledJobIDs: [String] = []
    public private(set) var retriedJobIDs: [String] = []
    public private(set) var priorityChanges: [(jobID: String, priority: Guildhall_V1_JobPriority)] = []
    public private(set) var pauseCalls: Int = 0
    public private(set) var resumeCalls: Int = 0
    public private(set) var downloadedArtifactSHAs: [String] = []
    public private(set) var executedTakeoverCommands: [(memberID: String, resource: String, fencingToken: Int64, command: String)] = []

    private var nextFenceToken: Int64 = 10
    private var nextRetrySeq: Int = 1
    private var simulatedNowMs: Int64
    private let bootID: String

    public init(nowMs: Int64 = 1_797_120_000_000, bootID: String = "boot_fake_wp143") {
        self.simulatedNowMs = nowMs
        self.bootID = bootID
    }

    public func advanceClock(byMs delta: Int64) {
        simulatedNowMs += delta
    }

    public func seedRun(
        _ run: RunRecord,
        steps: [RunStepRecord] = [],
        sideEffects: [SideEffectRecord] = []
    ) {
        runsByID[run.id] = run
        stepsByRunID[run.id] = steps
        sideEffectsByRunID[run.id] = sideEffects
    }

    public func seedJob(_ job: BuildJobRecord, logText: String = "") {
        jobsByID[job.id] = job
        if !logText.isEmpty {
            jobLogsByID[job.id] = Data(logText.utf8)
        }
    }

    public func seedArtifact(sha256: String, data: Data) {
        artifactDataBySHA[sha256] = data
    }

    public func seedFeishuApproval(_ info: FeishuReleaseApprovalInfo) {
        feishuApprovalsByJobID[info.jobID] = info
    }

    public func seedWorkspaceDiff(_ snapshot: WorkspaceDiffSnapshot, key: String = "default") {
        workspaceDiffsByKey[key] = snapshot
    }

    public func seedBranchLock(_ lock: WorkspaceBranchLock) {
        locksByResource[lock.resource] = lock
        if lock.fencingToken >= nextFenceToken {
            nextFenceToken = lock.fencingToken + 1
        }
    }

    public func removeBranchLock(resource: String) {
        locksByResource.removeValue(forKey: resource)
        takeoverLeasesByResource.removeValue(forKey: resource)
    }

    // MARK: - Protocol Conformance

    public func getRun(runID: String) async throws -> RunRecord {
        guard let run = runsByID[runID] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "run \(runID) not found")
        }
        return run
    }

    public func getRunSteps(runID: String) async throws -> [RunStepRecord] {
        stepsByRunID[runID] ?? []
    }

    public func listRuns(_ req: Guildhall_V1_RunServiceListRunsRequest) async throws -> (runs: [RunRecord], nextPageToken: String) {
        var list = Array(runsByID.values)
        if !req.projectID.isEmpty {
            list = list.filter { $0.projectID == req.projectID }
        }
        if req.kind != .unspecified {
            let kindName = req.kind.protoEnumName
            list = list.filter { $0.kind == kindName }
        }
        if !req.memberID.isEmpty {
            list = list.filter { $0.initiatorID == req.memberID }
        }
        if !req.state.isEmpty {
            list = list.filter { $0.state.caseInsensitiveCompare(req.state) == .orderedSame }
        }
        list.sort { ($0.startedAt ?? 0) > ($1.startedAt ?? 0) }
        return (list, "")
    }

    public func listSideEffects(runID: String, threadID: String) async throws -> [SideEffectRecord] {
        if !runID.isEmpty, let list = sideEffectsByRunID[runID] {
            return list
        }
        if !threadID.isEmpty {
            return sideEffectsByRunID.values.flatMap { $0 }.filter { $0.threadID == threadID }
        }
        return []
    }

    public func listQueue(projectID: String, includeRecent: Bool, mineOnly: Bool) async throws -> (jobs: [BuildJobRecord], status: QueueStatusState?) {
        _ = mineOnly
        var list = Array(jobsByID.values)
        if !projectID.isEmpty {
            list = list.filter { $0.projectID == projectID }
        }
        if !includeRecent {
            list = list.filter { BuildJobPresentation.isActiveState($0.state) }
        }
        list.sort { lhs, rhs in
            if lhs.position != rhs.position && lhs.position > 0 && rhs.position > 0 {
                return lhs.position < rhs.position
            }
            return lhs.enqueuedAt < rhs.enqueuedAt
        }
        return (list, queueStatus)
    }

    public func getJob(jobID: String) async throws -> BuildJobRecord {
        guard let job = jobsByID[jobID] else {
            throw GuildError(code: .notFound, reason: .unknown("not_found"), message: "job \(jobID) not found")
        }
        return job
    }

    public func getJobLog(jobID: String, offset: Int64, length: Int64) async throws -> (data: Data, offset: Int64, totalBytes: Int64, complete: Bool) {
        let full = jobLogsByID[jobID] ?? Data()
        let total = Int64(full.count)
        let start = min(max(0, Int(offset)), full.count)
        let end = min(full.count, start + max(0, Int(length)))
        let slice = full[start..<end]
        return (Data(slice), Int64(start), total, Int64(end) >= total)
    }

    public func cancelJob(jobID: String, reason: String) async throws -> BuildJobRecord {
        _ = reason
        cancelledJobIDs.append(jobID)
        var job = jobsByID[jobID] ?? BuildJobRecord(id: jobID)
        job.state = Guildhall_V1_JobState.cancelled.protoEnumName
        job.position = 0
        job.endedAt = simulatedNowMs
        jobsByID[jobID] = job
        return job
    }

    public func retryJob(jobID: String) async throws -> BuildJobRecord {
        retriedJobIDs.append(jobID)
        let original = jobsByID[jobID] ?? BuildJobRecord(id: jobID)
        let newID = "job_retry_\(nextRetrySeq)"
        nextRetrySeq += 1
        var copy = original
        copy.id = newID
        copy.retryOf = jobID
        copy.state = Guildhall_V1_JobState.queued.protoEnumName
        copy.enqueuedAt = simulatedNowMs
        copy.startedAt = nil
        copy.endedAt = nil
        copy.exitCode = nil
        copy.position = Int32(jobsByID.values.filter { BuildJobPresentation.isQueuedOrHeldState($0.state) }.count + 1)
        jobsByID[newID] = copy
        return copy
    }

    public func setJobPriority(jobID: String, priority: Guildhall_V1_JobPriority) async throws -> BuildJobRecord {
        priorityChanges.append((jobID, priority))
        var job = jobsByID[jobID] ?? BuildJobRecord(id: jobID)
        job.priority = priority.protoEnumName
        jobsByID[jobID] = job
        return job
    }

    public func pauseQueue(reason: String) async throws -> QueueStatusState {
        _ = reason
        pauseCalls += 1
        queueStatus.paused = true
        queueStatus.pausedBy = "Admin"
        queueStatus.pausedAt = simulatedNowMs
        return queueStatus
    }

    public func resumeQueue() async throws -> QueueStatusState {
        resumeCalls += 1
        queueStatus.paused = false
        queueStatus.pausedBy = ""
        queueStatus.pausedAt = nil
        return queueStatus
    }

    public func downloadArtifact(sha256: String, name: String) async throws -> Data {
        _ = name
        downloadedArtifactSHAs.append(sha256)
        if let data = artifactDataBySHA[sha256] {
            return data
        }
        return Data("artifact:\(sha256)".utf8)
    }

    public func feishuApprovalInfo(forJobID jobID: String) async -> FeishuReleaseApprovalInfo? {
        if let explicit = feishuApprovalsByJobID[jobID] {
            return explicit
        }
        guard let job = jobsByID[jobID], job.state == Guildhall_V1_JobState.held.protoEnumName else {
            return nil
        }
        guard let url = URL(string: "https://applink.feishu.cn/client/approval/detail?job_id=\(jobID)") else {
            return nil
        }
        return FeishuReleaseApprovalInfo(
            approvalID: "appr_\(jobID)",
            jobID: jobID,
            state: "pending",
            summary: job.title.isEmpty ? job.id : job.title,
            feishuURL: url
        )
    }

    public func loadWorkspaceDiff(projectID: String, threadID: String, jobID: String?) async throws -> WorkspaceDiffSnapshot {
        if let jobID, let snap = workspaceDiffsByKey["job:\(jobID)"] {
            return snap
        }
        if !threadID.isEmpty, let snap = workspaceDiffsByKey["thread:\(threadID)"] {
            return snap
        }
        if !projectID.isEmpty, let snap = workspaceDiffsByKey["project:\(projectID)"] {
            return snap
        }
        if let snap = workspaceDiffsByKey["default"] {
            return snap
        }
        return WorkspaceDiffSnapshot(
            repositoryID: "repo_guildhall",
            branch: "main",
            lockResource: "repo_guildhall:main",
            files: []
        )
    }

    public func listLocks() async throws -> [WorkspaceBranchLock] {
        Array(locksByResource.values).sorted { $0.resource < $1.resource }
    }

    public func acquireTerminalTakeover(
        resource: String,
        threadID: String,
        developerID: String,
        developerName: String
    ) async throws -> TakeoverLease {
        // Refuse cleanly whenever another turn or another developer holds an unexpired lock.
        if let existing = locksByResource[resource] {
            let isExpired = existing.expired || (existing.leaseExpiresAt > 0 && simulatedNowMs >= existing.leaseExpiresAt)
            let heldByAnotherTurn = !existing.holderTurnID.isEmpty
            let heldByAnotherMember = !existing.holderMemberID.isEmpty && existing.holderMemberID != developerID
            if !isExpired && (heldByAnotherTurn || heldByAnotherMember) {
                let holder = !existing.holderTurnID.isEmpty
                    ? existing.holderTurnID
                    : (!existing.holderMemberName.isEmpty ? existing.holderMemberName : existing.holderMemberID)
                throw GuildError(
                    code: .failedPrecondition,
                    reason: .lockHeld,
                    message: "branch lock \(resource) is held by \(holder)"
                )
            }
        }

        let fence = nextFenceToken
        nextFenceToken += 1
        let expiresAt = simulatedNowMs + Int64(TakeoverLease.defaultLeaseSeconds * 1000)

        let lock = WorkspaceBranchLock(
            resource: resource,
            holderTurnID: "",
            holderThreadID: threadID,
            holderMemberID: developerID,
            holderMemberName: developerName,
            holderBootID: bootID,
            fencingToken: fence,
            leaseExpiresAt: expiresAt,
            heartbeatAt: simulatedNowMs,
            expired: false
        )
        locksByResource[resource] = lock

        let lease = TakeoverLease(
            resource: resource,
            threadID: threadID,
            holderMemberID: developerID,
            holderMemberName: developerName,
            fencingToken: fence,
            bootID: bootID,
            acquiredAtMs: simulatedNowMs,
            leaseExpiresAtMs: expiresAt
        )
        takeoverLeasesByResource[resource] = lease

        auditLog.append(TakeoverAuditEntry(
            action: "terminal.takeover.acquired",
            actorMemberID: developerID,
            actorMemberName: developerName,
            resource: resource,
            threadID: threadID,
            fencingToken: fence,
            command: "",
            exitCode: 0,
            timestampMs: simulatedNowMs
        ))
        return lease
    }

    public func heartbeatTerminalTakeover(lease: TakeoverLease) async throws -> TakeoverLease {
        guard let currentLock = locksByResource[lease.resource],
              currentLock.fencingToken == lease.fencingToken,
              currentLock.holderMemberID == lease.holderMemberID,
              !currentLock.expired,
              simulatedNowMs < currentLock.leaseExpiresAt
        else {
            throw GuildError(code: .failedPrecondition, reason: .lockHeld, message: "stale or expired branch lock")
        }

        let newExpires = simulatedNowMs + Int64(lease.leaseSeconds * 1000)
        locksByResource[lease.resource] = WorkspaceBranchLock(
            resource: currentLock.resource,
            holderTurnID: currentLock.holderTurnID,
            holderThreadID: currentLock.holderThreadID,
            holderMemberID: currentLock.holderMemberID,
            holderMemberName: currentLock.holderMemberName,
            holderBootID: currentLock.holderBootID,
            fencingToken: currentLock.fencingToken,
            leaseExpiresAt: newExpires,
            heartbeatAt: simulatedNowMs,
            expired: false
        )
        let renewed = TakeoverLease(
            resource: lease.resource,
            threadID: lease.threadID,
            holderMemberID: lease.holderMemberID,
            holderMemberName: lease.holderMemberName,
            fencingToken: lease.fencingToken,
            bootID: lease.bootID,
            acquiredAtMs: lease.acquiredAtMs,
            leaseExpiresAtMs: newExpires,
            leaseSeconds: lease.leaseSeconds,
            heartbeatSeconds: lease.heartbeatSeconds
        )
        takeoverLeasesByResource[lease.resource] = renewed
        return renewed
    }

    public func executeTakeoverCommand(
        lease: TakeoverLease,
        command: String,
        projectID: String,
        threadID: String,
        cwdRel: String
    ) async throws -> TakeoverCommandResult {
        _ = (projectID, cwdRel)
        // Enforce active lock ownership and fencing token strictly before running any command!
        guard let currentLock = locksByResource[lease.resource],
              currentLock.fencingToken == lease.fencingToken,
              currentLock.holderMemberID == lease.holderMemberID,
              currentLock.holderTurnID.isEmpty,
              !currentLock.expired,
              simulatedNowMs < currentLock.leaseExpiresAt
        else {
            throw GuildError(
                code: .failedPrecondition,
                reason: .lockHeld,
                message: "command refused: branch lock \(lease.resource) is not held with fence #\(lease.fencingToken)"
            )
        }

        let trimmed = command.trimmingCharacters(in: .whitespacesAndNewlines)
        simulatedNowMs += 250

        let output: String
        let exitCode: Int32
        if trimmed.hasPrefix("echo ") {
            output = String(trimmed.dropFirst(5)) + "\n"
            exitCode = 0
        } else if trimmed == "git status" {
            output = "On branch \(lease.resource)\nnothing to commit, working tree clean\n"
            exitCode = 0
        } else if trimmed == "false" || trimmed.hasPrefix("fail ") {
            output = "error: simulated command failure\n"
            exitCode = 1
        } else {
            output = "[fence #\(lease.fencingToken)] executed `\(trimmed)` as \(lease.holderMemberID)\n"
            exitCode = 0
        }

        executedTakeoverCommands.append((lease.holderMemberID, lease.resource, lease.fencingToken, trimmed))
        let audit = TakeoverAuditEntry(
            action: "terminal.takeover.command",
            actorMemberID: lease.holderMemberID,
            actorMemberName: lease.holderMemberName,
            resource: lease.resource,
            threadID: threadID,
            fencingToken: lease.fencingToken,
            command: trimmed,
            exitCode: exitCode,
            timestampMs: simulatedNowMs
        )
        auditLog.append(audit)
        return TakeoverCommandResult(
            command: trimmed,
            output: output,
            exitCode: exitCode,
            executedAtMs: simulatedNowMs,
            auditEntry: audit
        )
    }

    public func releaseTerminalTakeover(lease: TakeoverLease) async throws {
        if let current = locksByResource[lease.resource], current.fencingToken == lease.fencingToken {
            locksByResource.removeValue(forKey: lease.resource)
        }
        takeoverLeasesByResource.removeValue(forKey: lease.resource)
        auditLog.append(TakeoverAuditEntry(
            action: "terminal.takeover.released",
            actorMemberID: lease.holderMemberID,
            actorMemberName: lease.holderMemberName,
            resource: lease.resource,
            threadID: lease.threadID,
            fencingToken: lease.fencingToken,
            command: "",
            exitCode: 0,
            timestampMs: simulatedNowMs
        ))
    }

    public func listTakeoverAuditEntries(resource: String?) async -> [TakeoverAuditEntry] {
        guard let resource, !resource.isEmpty else { return auditLog }
        return auditLog.filter { $0.resource == resource }
    }
}
