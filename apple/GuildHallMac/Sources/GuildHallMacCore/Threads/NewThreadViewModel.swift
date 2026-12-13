// GuildHallMacCore — P06 New thread ViewModel: project selector, agent/executor picker,
// Shared vs Private visibility with mandatory bilingual private notice (D2),
// optional nullable Unlimited budget (R50), and idempotent CreateThread RPC.
// Spec: Dev Plan §7.4, §14.1, §22 WP-141; Master Plan 19.3, D2, R50.

import Foundation
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Observation

/// P06 visibility choice (Master Plan 19.3: only Shared in project or Private; no "selected members").
public enum NewThreadVisibilityChoice: String, CaseIterable, Sendable, Hashable, Identifiable {
    case shared
    case `private`

    public var id: String { rawValue }

    public var protoVisibility: Guildhall_V1_ThreadVisibility {
        switch self {
        case .shared: return .shared
        case .private: return .private
        }
    }
}

/// Supported agent / executor profile overrides for P06 New thread.
public enum AgentProfileOption: String, CaseIterable, Sendable, Hashable, Identifiable {
    case projectDefault = ""
    case hermes = "hermes"
    case claudeCode = "claude_code"
    case codex = "codex"
    case acpAntigravity = "acp:antigravity"

    public var id: String { rawValue.isEmpty ? "default" : rawValue }

    public func label(defaultBackend: String, locale: GuildLocale) -> String {
        switch self {
        case .projectDefault:
            let resolved = defaultBackend.isEmpty ? "hermes" : defaultBackend
            return MacL10n.string("mac.newThread.agent.projectDefault", locale: locale, args: [resolved])
        case .hermes:
            return MacL10n.string("mac.newThread.agent.hermes", locale: locale)
        case .claudeCode:
            return MacL10n.string("mac.newThread.agent.claudeCode", locale: locale)
        case .codex:
            return MacL10n.string("mac.newThread.agent.codex", locale: locale)
        case .acpAntigravity:
            return MacL10n.string("mac.newThread.agent.acp", locale: locale)
        }
    }
}

/// Injectable RPC service protocol for P06 New thread (enables deterministic unit & acceptance testing).
public protocol NewThreadServiceClient: Sendable {
    func createThread(_ req: Guildhall_V1_CreateThreadRequest) async throws -> Guildhall_V1_CreateThreadResponse
    func saveThreadBudget(_ req: Guildhall_V1_SaveBudgetRequest) async throws -> Guildhall_V1_SaveBudgetResponse
}

public struct RPCNewThreadServiceClient: NewThreadServiceClient {
    private let rpc: RPCClient

    public init(rpc: RPCClient) {
        self.rpc = rpc
    }

    public func createThread(_ req: Guildhall_V1_CreateThreadRequest) async throws -> Guildhall_V1_CreateThreadResponse {
        try await rpc.createThread(req)
    }

    public func saveThreadBudget(_ req: Guildhall_V1_SaveBudgetRequest) async throws -> Guildhall_V1_SaveBudgetResponse {
        try await rpc.saveBudget(req)
    }
}

/// Deterministic in-memory fake service for P06 New thread tests and offline previews.
public actor FakeNewThreadServiceClient: NewThreadServiceClient {
    public private(set) var recordedCreateRequests: [Guildhall_V1_CreateThreadRequest] = []
    public private(set) var recordedBudgetRequests: [Guildhall_V1_SaveBudgetRequest] = []
    public var nextError: Error?
    private var counter: Int = 0
    private let creatorID: String

    public init(creatorID: String = "mem_tester") {
        self.creatorID = creatorID
    }

    public func setNextError(_ error: Error?) {
        self.nextError = error
    }

    public func createThread(_ req: Guildhall_V1_CreateThreadRequest) async throws -> Guildhall_V1_CreateThreadResponse {
        recordedCreateRequests.append(req)
        if let err = nextError {
            nextError = nil
            throw err
        }
        counter += 1
        var thread = Guildhall_V1_Thread()
        thread.id = "thr_created_\(counter)"
        thread.projectID = req.hasProjectID ? req.projectID : ""
        thread.visibility = req.visibility
        thread.creatorID = creatorID
        thread.title = req.title
        thread.status = .idle
        thread.backendOverride = req.backendOverride
        thread.repositoryID = req.repositoryID
        thread.lastSeq = req.hasFirstMessage ? 1 : 0
        let nowMs = Int64(Date().timeIntervalSince1970 * 1000)
        thread.createdAt = nowMs
        thread.updatedAt = nowMs

        var resp = Guildhall_V1_CreateThreadResponse()
        resp.thread = thread
        if req.hasFirstMessage {
            var msg = Guildhall_V1_Message()
            msg.id = "msg_first_\(counter)"
            msg.threadID = thread.id
            msg.seq = 1
            msg.senderID = creatorID
            msg.clientMsgID = req.firstMessage.clientMsgID
            msg.kind = .prompt
            msg.mode = req.firstMessage.mode
            msg.state = .queued
            msg.text = req.firstMessage.text
            msg.createdAt = nowMs
            resp.firstMessage = msg
        }
        return resp
    }

    public func saveThreadBudget(_ req: Guildhall_V1_SaveBudgetRequest) async throws -> Guildhall_V1_SaveBudgetResponse {
        recordedBudgetRequests.append(req)
        var budget = Guildhall_V1_Budget()
        budget.scopeKind = req.scopeKind
        budget.scopeID = req.scopeID
        budget.period = req.period
        if req.hasCapMicro {
            budget.capMicro = req.capMicro
        }
        var resp = Guildhall_V1_SaveBudgetResponse()
        resp.budget = budget
        return resp
    }
}

/// Parsed result of the nullable thread budget field (R50).
public enum ThreadBudgetInputState: Sendable, Equatable {
    case unlimited
    case capMicro(Int64)
    case invalid
}

/// Validation error raised when constructing a `CreateThreadRequest` from P06 form state.
public struct NewThreadValidationError: Error, Sendable, Equatable, LocalizedError {
    public let message: String

    public init(_ message: String) {
        self.message = message
    }

    public var errorDescription: String? { message }
}

/// Main-actor observable ViewModel for P06 New thread.
@Observable
@MainActor
public final class NewThreadViewModel {
    public let appStore: AppStore
    private let service: any NewThreadServiceClient
    private let onCreated: @MainActor (ThreadRecord) async -> Void

    public var selectedProjectID: String?
    public var title: String = ""
    public var initialPrompt: String = ""
    public var agentProfile: AgentProfileOption = .projectDefault
    public var visibility: NewThreadVisibilityChoice = .shared {
        didSet {
            if visibility == .shared && (selectedProjectID == nil || selectedProjectID?.isEmpty == true) {
                selectedProjectID = availableProjects.first?.id
            }
        }
    }
    /// Blank string strictly represents `Unlimited` (R50: nullable budget, zero warnings when unset).
    public var budgetDollarsText: String = ""

    public private(set) var idempotencyKey: String
    public private(set) var isSubmitting: Bool = false
    public private(set) var validationError: String?
    public private(set) var submitError: String?
    public private(set) var createdThread: ThreadRecord?

    public init(
        appStore: AppStore,
        preselectedProjectID: String? = nil,
        service: (any NewThreadServiceClient)? = nil,
        onCreated: @escaping @MainActor (ThreadRecord) async -> Void = { _ in }
    ) {
        self.appStore = appStore
        if let service {
            self.service = service
        } else if let rpc = appStore.rpcClient {
            self.service = RPCNewThreadServiceClient(rpc: rpc)
        } else {
            self.service = FakeNewThreadServiceClient(creatorID: appStore.currentMember?.id ?? "mem_local")
        }
        self.onCreated = onCreated
        self.idempotencyKey = GuildUUIDv7.generate()

        if let preselectedProjectID, !preselectedProjectID.isEmpty {
            self.selectedProjectID = preselectedProjectID
        } else {
            self.selectedProjectID = appStore.projectStore.selectedProject?.id ?? appStore.projectStore.projects.first?.id
        }
    }

    public var availableProjects: [ProjectRecord] {
        appStore.projectStore.projects
    }

    public var selectedProject: ProjectRecord? {
        guard let id = selectedProjectID, !id.isEmpty else { return nil }
        return availableProjects.first(where: { $0.id == id })
    }

    /// True whenever `Private` is chosen, rendering the mandatory bilingual private-thread notice (D2).
    public var isPrivateNoticeVisible: Bool {
        visibility == .private
    }

    public func privateNoticeTitle(locale: GuildLocale) -> String {
        MacL10n.string("mac.newThread.privateNotice.title", locale: locale)
    }

    public func privateNoticeLead(locale: GuildLocale) -> String {
        MacL10n.string("thread.visibility.privateNote", locale: locale)
    }

    public func privateNoticeBody(locale: GuildLocale) -> String {
        MacL10n.string("mac.newThread.privateNotice.body", locale: locale)
    }

    /// Parses the optional budget input strictly per R50: empty => `.unlimited` (`nil`), positive number => microdollars.
    public var parsedBudgetState: ThreadBudgetInputState {
        let trimmed = budgetDollarsText.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return .unlimited }
        let normalized = trimmed.hasPrefix("$") ? String(trimmed.dropFirst()) : trimmed
        guard let dollars = Double(normalized), dollars.isFinite, dollars > 0 else {
            return .invalid
        }
        let micro = Int64((dollars * 1_000_000.0).rounded())
        guard micro > 0 else { return .invalid }
        return .capMicro(micro)
    }

    /// Nullable micro-dollar cap (`nil` means Unlimited per R50).
    public var parsedBudgetCapMicro: Int64? {
        if case .capMicro(let micro) = parsedBudgetState {
            return micro
        }
        return nil
    }

    /// Builds the `CreateThreadRequest` payload from current form fields and validates invariants.
    public func buildCreateRequest(locale: GuildLocale) -> Result<Guildhall_V1_CreateThreadRequest, NewThreadValidationError> {
        let trimmedTitle = title.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmedTitle.isEmpty else {
            return .failure(NewThreadValidationError(MacL10n.string("mac.newThread.validation.titleRequired", locale: locale)))
        }

        let resolvedProjectID = selectedProjectID?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if visibility == .shared && resolvedProjectID.isEmpty {
            return .failure(NewThreadValidationError(MacL10n.string("mac.newThread.validation.projectRequired", locale: locale)))
        }

        if case .invalid = parsedBudgetState {
            return .failure(NewThreadValidationError(MacL10n.string("mac.newThread.validation.budgetInvalid", locale: locale)))
        }

        var req = Guildhall_V1_CreateThreadRequest()
        req.idempotencyKey = idempotencyKey
        if !resolvedProjectID.isEmpty {
            req.projectID = resolvedProjectID
        }
        req.visibility = visibility.protoVisibility
        req.title = trimmedTitle
        req.backendOverride = agentProfile.rawValue
        if let firstRepo = selectedProject?.repositoryIDs.first, !firstRepo.isEmpty {
            req.repositoryID = firstRepo
        }

        let trimmedPrompt = initialPrompt.trimmingCharacters(in: .whitespacesAndNewlines)
        if !trimmedPrompt.isEmpty {
            var msg = Guildhall_V1_SendMessageRequest()
            msg.clientMsgID = GuildUUIDv7.generate()
            msg.text = trimmedPrompt
            msg.mode = .queue
            req.firstMessage = msg
        }

        return .success(req)
    }

    /// Validates, calls `ThreadService.CreateThread` (plus optional `SaveBudget` ONLY if a cap was entered),
    /// updates local stores, and invokes `onCreated` to navigate straight to P05 `.thread(threadID:created.id, scrollToSeq:nil)`.
    @discardableResult
    public func submit(locale: GuildLocale) async -> ThreadRecord? {
        validationError = nil
        submitError = nil

        let request: Guildhall_V1_CreateThreadRequest
        switch buildCreateRequest(locale: locale) {
        case .success(let req):
            request = req
        case .failure(let err):
            validationError = err.message
            return nil
        }

        isSubmitting = true
        defer { isSubmitting = false }

        do {
            let response = try await service.createThread(request)
            guard response.hasThread else {
                submitError = MacL10n.string("error.generic", locale: locale)
                return nil
            }
            var created = ThreadRecord.from(response.thread)

            // R50: only invoke SaveBudget when a user explicitly entered a cap; blank stays nil = Unlimited.
            if let capMicro = parsedBudgetCapMicro {
                var budgetReq = Guildhall_V1_SaveBudgetRequest()
                budgetReq.idempotencyKey = GuildUUIDv7.generate()
                budgetReq.scopeKind = "thread"
                budgetReq.scopeID = created.id
                budgetReq.period = "month"
                budgetReq.capMicro = capMicro
                _ = try await service.saveThreadBudget(budgetReq)
                created.budgetCapMicro = capMicro
            }

            // Update local stores immediately so P02, P04, P05, and Sidebar reflect the new thread right away.
            if !created.projectID.isEmpty {
                appStore.projectStore.upsertThread(created)
            }
            appStore.inboxStore.upsertMyThread(created)
            appStore.threadStore.select(threadID: created.id)

            var initialThreadState = appStore.threadStore.state(for: created.id)
            initialThreadState.thread = created
            if response.hasFirstMessage {
                let firstMsg = MessageRecord.from(response.firstMessage)
                if !initialThreadState.messages.contains(where: { $0.id == firstMsg.id }) {
                    initialThreadState.messages.append(firstMsg)
                }
            }
            appStore.threadStore.apply(initialThreadState)

            self.createdThread = created
            self.idempotencyKey = GuildUUIDv7.generate()
            await onCreated(created)
            return created
        } catch {
            submitError = error.localizedDescription
            return nil
        }
    }
}
