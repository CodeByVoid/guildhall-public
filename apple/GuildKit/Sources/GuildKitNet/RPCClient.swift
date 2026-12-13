// GuildKitNet — Connect v2 RPC client (binary protobuf + JSON), token injection,
// single-flight token refresh retry, and fakehub `/dev/info` loader.
// Spec: Dev Plan §2.1, §2.3, §2.6, §7.3; ADR 0075, ADR 0115.

import Connect
import Foundation
import GuildKitCore
import SwiftProtobuf

/// Wire codec for Connect RPC calls (ADR 0075: binary protobuf default, JSON supported).
public enum RPCCodecKind: Sendable, Hashable {
    case proto
    case json
}

/// Loopback-only `/dev/info` response emitted by `tools/fakehub` (ADR 0115).
public struct FakeHubDevInfo: Codable, Sendable, Equatable {
    public let addr: String
    public let httpURL: String
    public let streamURL: String
    public let scenario: String
    public let profile: String
    public let profileDisplayName: String
    public let profileDisplayKey: String
    public let bootID: String
    public let nowMs: Int64
    public let projectID: String
    public let threadID: String
    public let privateThreadID: String
    public let tokens: [String: String]
    public let deviceIDs: [String: String]
    public let wallTokens: [String: String]

    enum CodingKeys: String, CodingKey {
        case addr
        case httpURL = "http_url"
        case streamURL = "stream_url"
        case scenario, profile
        case profileDisplayName = "profile_display_name"
        case profileDisplayKey = "profile_display_key"
        case bootID = "boot_id"
        case nowMs = "now_ms"
        case projectID = "project_id"
        case threadID = "thread_id"
        case privateThreadID = "private_thread_id"
        case tokens
        case deviceIDs = "device_ids"
        case wallTokens = "wall_tokens"
    }
}

/// Guild Hall Connect RPC client mounted at `<hubBaseURL>/rpc`.
public final class RPCClient: Sendable {
    public let hubBaseURL: URL
    public let rpcBaseURL: URL
    public let codecKind: RPCCodecKind
    public let clientKindHeader: String
    public let protocolClient: ProtocolClient

    public let authService: Guildhall_V1_AuthServiceClient
    public let meService: Guildhall_V1_MeServiceClient
    public let projectService: Guildhall_V1_ProjectServiceClient
    public let threadService: Guildhall_V1_ThreadServiceClient
    public let buildService: Guildhall_V1_BuildServiceClient
    public let runService: Guildhall_V1_RunServiceClient
    public let adminService: Guildhall_V1_AdminServiceClient
    public let settingsService: Guildhall_V1_SettingsServiceClient
    public let backlogService: Guildhall_V1_BacklogServiceClient
    public let searchService: Guildhall_V1_SearchServiceClient
    public let notificationService: Guildhall_V1_NotificationServiceClient
    public let signingService: Guildhall_V1_SigningServiceClient
    public let wallService: Guildhall_V1_WallServiceClient
    public let diagnosticsService: Guildhall_V1_DiagnosticsServiceClient
    public let setupService: Guildhall_V1_SetupServiceClient
    public let dailyLogService: Guildhall_V1_DailyLogServiceClient
    public let teamService: Guildhall_V1_TeamServiceClient
    public let briefService: Guildhall_V1_BriefServiceClient
    public let ledgerService: Guildhall_V1_LedgerServiceClient
    public let automationService: Guildhall_V1_AutomationServiceClient
    public let libraryService: Guildhall_V1_LibraryServiceClient
    public let archiveService: Guildhall_V1_ArchiveServiceClient

    private let authClient: AuthClient?
    private let languageProvider: @Sendable () -> String

    public init(
        hubBaseURL: URL,
        codec: RPCCodecKind = .proto,
        clientKind: String = "macos",
        authClient: AuthClient? = nil,
        httpClient: HTTPClientInterface = URLSessionHTTPClient(configuration: .ephemeral),
        timeout: TimeInterval = 30,
        languageProvider: @escaping @Sendable () -> String = { "en" }
    ) {
        self.hubBaseURL = hubBaseURL
        let trimmed = hubBaseURL.absoluteString.trimmingCharacters(in: CharacterSet(charactersIn: "/"))
        let rpcURLString = trimmed.hasSuffix("/rpc") ? trimmed : "\(trimmed)/rpc"
        self.rpcBaseURL = URL(string: rpcURLString) ?? hubBaseURL.appendingPathComponent("rpc")
        self.codecKind = codec
        self.clientKindHeader = clientKind
        self.authClient = authClient
        self.languageProvider = languageProvider

        let connectCodec: any Connect.Codec = (codec == .proto) ? ProtoCodec() : JSONCodec()
        let config = ProtocolClientConfig(
            host: rpcURLString,
            networkProtocol: .connect,
            codec: connectCodec,
            timeout: timeout
        )
        let protoClient = ProtocolClient(httpClient: httpClient, config: config)
        self.protocolClient = protoClient
        self.authService = Guildhall_V1_AuthServiceClient(client: protoClient)
        self.meService = Guildhall_V1_MeServiceClient(client: protoClient)
        self.projectService = Guildhall_V1_ProjectServiceClient(client: protoClient)
        self.threadService = Guildhall_V1_ThreadServiceClient(client: protoClient)
        self.buildService = Guildhall_V1_BuildServiceClient(client: protoClient)
        self.runService = Guildhall_V1_RunServiceClient(client: protoClient)
        self.adminService = Guildhall_V1_AdminServiceClient(client: protoClient)
        self.settingsService = Guildhall_V1_SettingsServiceClient(client: protoClient)
        self.backlogService = Guildhall_V1_BacklogServiceClient(client: protoClient)
        self.searchService = Guildhall_V1_SearchServiceClient(client: protoClient)
        self.notificationService = Guildhall_V1_NotificationServiceClient(client: protoClient)
        self.signingService = Guildhall_V1_SigningServiceClient(client: protoClient)
        self.wallService = Guildhall_V1_WallServiceClient(client: protoClient)
        self.diagnosticsService = Guildhall_V1_DiagnosticsServiceClient(client: protoClient)
        self.setupService = Guildhall_V1_SetupServiceClient(client: protoClient)
        self.dailyLogService = Guildhall_V1_DailyLogServiceClient(client: protoClient)
        self.teamService = Guildhall_V1_TeamServiceClient(client: protoClient)
        self.briefService = Guildhall_V1_BriefServiceClient(client: protoClient)
        self.ledgerService = Guildhall_V1_LedgerServiceClient(client: protoClient)
        self.automationService = Guildhall_V1_AutomationServiceClient(client: protoClient)
        self.libraryService = Guildhall_V1_LibraryServiceClient(client: protoClient)
        self.archiveService = Guildhall_V1_ArchiveServiceClient(client: protoClient)
    }

    /// Convenience initializer accepting a custom `URLSessionConfiguration` (for WP-146 network-audit `URLProtocol` hooks).
    public convenience init(
        hubBaseURL: URL,
        codec: RPCCodecKind = .proto,
        clientKind: String = "macos",
        authClient: AuthClient? = nil,
        urlSessionConfiguration: URLSessionConfiguration,
        timeout: TimeInterval = 30,
        languageProvider: @escaping @Sendable () -> String = { "en" }
    ) {
        self.init(
            hubBaseURL: hubBaseURL,
            codec: codec,
            clientKind: clientKind,
            authClient: authClient,
            httpClient: URLSessionHTTPClient(configuration: urlSessionConfiguration),
            timeout: timeout,
            languageProvider: languageProvider
        )
    }

    public func defaultHeaders(authenticated: Bool = true, extra: Connect.Headers = [:]) async -> Connect.Headers {
        var headers = extra
        headers["x-client-kind"] = [clientKindHeader]
        headers["accept-language"] = [languageProvider()]
        if authenticated, let token = await authClient?.accessToken(), !token.isEmpty {
            headers["authorization"] = ["Bearer \(token)"]
        }
        return headers
    }

    /// Executes an authenticated unary RPC, decoding `GuildError` and automatically performing
    /// single-flight refresh once on `unauthenticated/token_expired`.
    public func execute<Output: ProtobufMessage>(
        authenticated: Bool = true,
        extraHeaders: Connect.Headers = [:],
        _ invoke: @Sendable (Connect.Headers) async -> ResponseMessage<Output>
    ) async throws -> Output {
        let headers = await defaultHeaders(authenticated: authenticated, extra: extraHeaders)
        let response = await invoke(headers)
        switch response.result {
        case .success(let message):
            return message
        case .failure(let connectError):
            let guildError = GuildError.from(connectError: connectError)
            if authenticated,
               guildError.code == .unauthenticated,
               guildError.reason == .tokenExpired,
               let authClient
            {
                _ = try await authClient.refreshSingleFlight { [self] refreshToken, deviceID in
                    var req = Guildhall_V1_RefreshRequest()
                    req.refreshToken = refreshToken
                    req.deviceID = deviceID
                    let refreshResp = try await self.refreshTokens(req)
                    return AuthTokens(
                        hubBaseURL: self.hubBaseURL.absoluteString,
                        accessToken: refreshResp.accessToken,
                        refreshToken: refreshResp.refreshToken,
                        deviceID: deviceID,
                        expiresAtMs: refreshResp.accessExpiresAt
                    )
                }
                let retryHeaders = await defaultHeaders(authenticated: true, extra: extraHeaders)
                let retryResponse = await invoke(retryHeaders)
                switch retryResponse.result {
                case .success(let msg): return msg
                case .failure(let retryErr): throw GuildError.from(connectError: retryErr)
                }
            }
            throw guildError
        }
    }

    // MARK: - Typed convenience RPC wrappers

    public func startFeishuLogin(_ req: Guildhall_V1_StartFeishuLoginRequest) async throws -> Guildhall_V1_StartFeishuLoginResponse {
        try await execute(authenticated: false) { headers in
            await authService.startFeishuLogin(request: req, headers: headers)
        }
    }

    public func completeLogin(_ req: Guildhall_V1_CompleteLoginRequest) async throws -> Guildhall_V1_CompleteLoginResponse {
        try await execute(authenticated: false) { headers in
            await authService.completeLogin(request: req, headers: headers)
        }
    }

    public func refreshTokens(_ req: Guildhall_V1_RefreshRequest) async throws -> Guildhall_V1_RefreshResponse {
        try await execute(authenticated: false) { headers in
            await authService.refresh(request: req, headers: headers)
        }
    }

    public func getMe() async throws -> Guildhall_V1_GetMeResponse {
        try await execute { headers in
            await meService.getMe(request: Guildhall_V1_GetMeRequest(), headers: headers)
        }
    }

    public func getPrivacyNotice(version: Int32? = nil) async throws -> Guildhall_V1_GetPrivacyNoticeResponse {
        var req = Guildhall_V1_GetPrivacyNoticeRequest()
        if let version { req.version = version }
        let immutableReq = req
        return try await execute { headers in
            await meService.getPrivacyNotice(request: immutableReq, headers: headers)
        }
    }

    public func ackPrivacyNotice(
        version: Int32,
        client: String = "macos",
        deviceID: String = ""
    ) async throws -> Guildhall_V1_AckPrivacyNoticeResponse {
        var req = Guildhall_V1_AckPrivacyNoticeRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.version = version
        req.client = client
        if !deviceID.isEmpty {
            req.deviceID = deviceID
        } else if let devID = await authClient?.deviceID() {
            req.deviceID = devID
        }
        let immutableReq = req
        return try await execute { headers in
            await meService.ackPrivacyNotice(request: immutableReq, headers: headers)
        }
    }

    public func updateProfile(_ req: Guildhall_V1_UpdateProfileRequest) async throws -> Guildhall_V1_UpdateProfileResponse {
        try await execute { headers in
            await meService.updateProfile(request: req, headers: headers)
        }
    }

    public func listProjects() async throws -> Guildhall_V1_ListProjectsResponse {
        try await execute { headers in
            await projectService.listProjects(request: Guildhall_V1_ListProjectsRequest(), headers: headers)
        }
    }

    public func createProject(_ req: Guildhall_V1_CreateProjectRequest) async throws -> Guildhall_V1_CreateProjectResponse {
        try await execute { headers in
            await projectService.createProject(request: req, headers: headers)
        }
    }

    public func getProjectOverview(projectID: String) async throws -> Guildhall_V1_GetOverviewResponse {
        var req = Guildhall_V1_GetOverviewRequest()
        req.projectID = projectID
        let immutableReq = req
        return try await execute { headers in
            await projectService.getOverview(request: immutableReq, headers: headers)
        }
    }

    public func listProjectMembers(projectID: String) async throws -> Guildhall_V1_ProjectServiceListMembersResponse {
        var req = Guildhall_V1_ProjectServiceListMembersRequest()
        req.projectID = projectID
        let immutableReq = req
        return try await execute { headers in
            await projectService.listMembers(request: immutableReq, headers: headers)
        }
    }

    public func listThreads(projectID: String = "", privateOnly: Bool = false) async throws -> Guildhall_V1_ListThreadsResponse {
        var req = Guildhall_V1_ListThreadsRequest()
        req.projectID = projectID
        req.privateOnly = privateOnly
        let immutableReq = req
        return try await execute { headers in
            await threadService.listThreads(request: immutableReq, headers: headers)
        }
    }

    public func getThread(threadID: String) async throws -> Guildhall_V1_GetThreadResponse {
        var req = Guildhall_V1_GetThreadRequest()
        req.threadID = threadID
        let immutableReq = req
        return try await execute { headers in
            await threadService.getThread(request: immutableReq, headers: headers)
        }
    }

    public func createThread(_ req: Guildhall_V1_CreateThreadRequest) async throws -> Guildhall_V1_CreateThreadResponse {
        try await execute { headers in
            await threadService.createThread(request: req, headers: headers)
        }
    }

    public func sendMessage(_ req: Guildhall_V1_SendMessageRequest) async throws -> Guildhall_V1_SendMessageResponse {
        try await execute { headers in
            await threadService.sendMessage(request: req, headers: headers)
        }
    }

    public func editQueuedMessage(
        messageID: String,
        text: String,
        attachments: [Guildhall_V1_Attachment] = []
    ) async throws -> Guildhall_V1_EditQueuedMessageResponse {
        var req = Guildhall_V1_EditQueuedMessageRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.messageID = messageID
        req.text = text
        req.attachments = attachments
        let immutableReq = req
        return try await execute { headers in
            await threadService.editQueuedMessage(request: immutableReq, headers: headers)
        }
    }

    public func withdrawQueuedMessage(messageID: String) async throws -> Guildhall_V1_WithdrawQueuedMessageResponse {
        var req = Guildhall_V1_WithdrawQueuedMessageRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.messageID = messageID
        let immutableReq = req
        return try await execute { headers in
            await threadService.withdrawQueuedMessage(request: immutableReq, headers: headers)
        }
    }

    public func stopTurn(threadID: String, turnID: String) async throws -> Guildhall_V1_StopTurnResponse {
        var req = Guildhall_V1_StopTurnRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.threadID = threadID
        req.turnID = turnID
        let immutableReq = req
        return try await execute { headers in
            await threadService.stopTurn(request: immutableReq, headers: headers)
        }
    }

    public func continueThread(threadID: String, note: String? = nil) async throws -> Guildhall_V1_ContinueResponse {
        var req = Guildhall_V1_ContinueRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.thread = threadID
        if let note, !note.isEmpty {
            req.note = note
        }
        let immutableReq = req
        return try await execute { headers in
            await threadService.continue(request: immutableReq, headers: headers)
        }
    }

    public func restartThread(threadID: String) async throws -> Guildhall_V1_RestartResponse {
        var req = Guildhall_V1_RestartRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.thread = threadID
        let immutableReq = req
        return try await execute { headers in
            await threadService.restart(request: immutableReq, headers: headers)
        }
    }

    public func resolveSideEffect(
        id: String,
        action: Guildhall_V1_SideEffectAction
    ) async throws -> Guildhall_V1_ResolveSideEffectResponse {
        var req = Guildhall_V1_ResolveSideEffectRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.action = action
        let immutableReq = req
        return try await execute { headers in
            await threadService.resolveSideEffect(request: immutableReq, headers: headers)
        }
    }

    public func addComment(
        threadID: String,
        clientMsgID: String = GuildUUIDv7.generate(),
        text: String,
        replyToID: String = ""
    ) async throws -> Guildhall_V1_AddCommentResponse {
        var req = Guildhall_V1_AddCommentRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.threadID = threadID
        req.clientMsgID = clientMsgID
        req.text = text
        req.replyToID = replyToID
        let immutableReq = req
        return try await execute { headers in
            await threadService.addComment(request: immutableReq, headers: headers)
        }
    }

    public func react(
        messageID: String,
        emoji: String,
        remove: Bool = false
    ) async throws -> Guildhall_V1_ReactResponse {
        var req = Guildhall_V1_ReactRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.messageID = messageID
        req.emoji = emoji
        req.remove = remove
        let immutableReq = req
        return try await execute { headers in
            await threadService.react(request: immutableReq, headers: headers)
        }
    }

    public func pinDecision(
        threadID: String,
        messageID: String,
        what: String,
        why: String
    ) async throws -> Guildhall_V1_PinDecisionResponse {
        var req = Guildhall_V1_PinDecisionRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.threadID = threadID
        req.messageID = messageID
        req.what = what
        req.why = why
        let immutableReq = req
        return try await execute { headers in
            await threadService.pinDecision(request: immutableReq, headers: headers)
        }
    }

    public func tagMembers(
        threadID: String,
        memberIDs: [String] = [],
        all: Bool = false,
        messageID: String = ""
    ) async throws -> Guildhall_V1_TagResponse {
        var req = Guildhall_V1_TagRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.thread = threadID
        req.memberIds = memberIDs
        req.all = all
        req.messageID = messageID
        let immutableReq = req
        return try await execute { headers in
            await threadService.tag(request: immutableReq, headers: headers)
        }
    }

    public func branchThread(
        fromThread: String,
        fromSeq: Int64,
        title: String,
        visibility: Guildhall_V1_ThreadVisibility = .shared
    ) async throws -> Guildhall_V1_BranchThreadResponse {
        var req = Guildhall_V1_BranchThreadRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.fromThread = fromThread
        req.fromSeq = fromSeq
        req.title = title
        req.visibility = visibility
        let immutableReq = req
        return try await execute { headers in
            await threadService.branchThread(request: immutableReq, headers: headers)
        }
    }

    public func getCatchUpCard(threadID: String) async throws -> Guildhall_V1_GetCatchUpCardResponse {
        var req = Guildhall_V1_GetCatchUpCardRequest()
        req.threadID = threadID
        let immutableReq = req
        return try await execute { headers in
            await threadService.getCatchUpCard(request: immutableReq, headers: headers)
        }
    }

    public func editCatchUpCard(
        threadID: String,
        text: String,
        expectedVersion: Int64
    ) async throws -> Guildhall_V1_EditCatchUpCardResponse {
        var req = Guildhall_V1_EditCatchUpCardRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.threadID = threadID
        req.text = text
        req.expectedVersion = expectedVersion
        let immutableReq = req
        return try await execute { headers in
            await threadService.editCatchUpCard(request: immutableReq, headers: headers)
        }
    }

    public func getHistory(
        threadID: String,
        beforeSeq: Int64,
        limit: Int32 = 100
    ) async throws -> Guildhall_V1_GetHistoryResponse {
        var req = Guildhall_V1_GetHistoryRequest()
        req.thread = threadID
        req.beforeSeq = beforeSeq
        req.limit = limit
        let immutableReq = req
        return try await execute { headers in
            await threadService.getHistory(request: immutableReq, headers: headers)
        }
    }

    public func signOffRelease(
        requestID: String,
        decision: Guildhall_V1_SignOffDecision,
        note: String = ""
    ) async throws -> Guildhall_V1_SignOffReleaseResponse {
        var req = Guildhall_V1_SignOffReleaseRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.requestID = requestID
        req.decision = decision
        req.note = note
        let immutableReq = req
        return try await execute { headers in
            await threadService.signOffRelease(request: immutableReq, headers: headers)
        }
    }

    public func listBacklogItems(
        projectID: String,
        query: String = "",
        column: String = ""
    ) async throws -> Guildhall_V1_ListItemsResponse {
        var req = Guildhall_V1_ListItemsRequest()
        req.projectID = projectID
        req.query = query
        req.column = column
        let immutableReq = req
        return try await execute { headers in
            await backlogService.listItems(request: immutableReq, headers: headers)
        }
    }

    public func getBacklogItem(id: String) async throws -> Guildhall_V1_GetItemResponse {
        var req = Guildhall_V1_GetItemRequest()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await backlogService.getItem(request: immutableReq, headers: headers)
        }
    }

    public func createBacklogItem(
        projectID: String,
        title: String,
        fieldsJSON: String = "{}",
        column: String = "todo"
    ) async throws -> Guildhall_V1_CreateItemResponse {
        var req = Guildhall_V1_CreateItemRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.projectID = projectID
        req.title = title
        req.fieldsJson = fieldsJSON
        req.column = column
        let immutableReq = req
        return try await execute { headers in
            await backlogService.createItem(request: immutableReq, headers: headers)
        }
    }

    public func updateBacklogItem(
        id: String,
        expectedVersion: Int64,
        patchJSON: String
    ) async throws -> Guildhall_V1_UpdateItemResponse {
        var req = Guildhall_V1_UpdateItemRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.expectedVersion = expectedVersion
        req.patchJson = patchJSON
        let immutableReq = req
        return try await execute { headers in
            await backlogService.updateItem(request: immutableReq, headers: headers)
        }
    }

    public func moveBoardCard(
        id: String,
        column: String,
        beforeID: String = "",
        expectedVersion: Int64
    ) async throws -> Guildhall_V1_MoveCardResponse {
        var req = Guildhall_V1_MoveCardRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.column = column
        req.beforeID = beforeID
        req.expectedVersion = expectedVersion
        let immutableReq = req
        return try await execute { headers in
            await backlogService.moveCard(request: immutableReq, headers: headers)
        }
    }

    public func resolveSyncConflict(
        id: String,
        field: String,
        choice: Guildhall_V1_SyncChoice
    ) async throws -> Guildhall_V1_ResolveSyncConflictResponse {
        var req = Guildhall_V1_ResolveSyncConflictRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.field = field
        req.choice = choice
        let immutableReq = req
        return try await execute { headers in
            await backlogService.resolveSyncConflict(request: immutableReq, headers: headers)
        }
    }

    // MARK: - SearchService, NotificationService, Focus Hold, Ownership & Two-Person wrappers (WP-144)

    public func search(
        query: String,
        scopes: [String] = [],
        projectID: String = "",
        limit: Int32 = 30,
        pageToken: String = ""
    ) async throws -> Guildhall_V1_SearchResponse {
        var req = Guildhall_V1_SearchRequest()
        req.query = query
        req.scopes = scopes
        req.projectID = projectID
        req.limit = limit
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await searchService.search(request: immutableReq, headers: headers)
        }
    }

    public func listPaletteCommands() async throws -> Guildhall_V1_ListCommandsResponse {
        try await execute { headers in
            await searchService.listCommands(request: Guildhall_V1_ListCommandsRequest(), headers: headers)
        }
    }

    public func listNotifications(
        states: [Guildhall_V1_NotificationState] = [],
        pageToken: String = ""
    ) async throws -> Guildhall_V1_NotificationServiceListResponse {
        var req = Guildhall_V1_NotificationServiceListRequest()
        req.state = states
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await notificationService.list(request: immutableReq, headers: headers)
        }
    }

    public func markNotificationsRead(ids: [String]) async throws -> Guildhall_V1_MarkReadResponse {
        var req = Guildhall_V1_MarkReadRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.ids = ids
        let immutableReq = req
        return try await execute { headers in
            await notificationService.markRead(request: immutableReq, headers: headers)
        }
    }

    public func markAllNotificationsRead() async throws -> Guildhall_V1_MarkAllReadResponse {
        var req = Guildhall_V1_MarkAllReadRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        let immutableReq = req
        return try await execute { headers in
            await notificationService.markAllRead(request: immutableReq, headers: headers)
        }
    }

    public func updateNotificationPreferences(
        _ preferences: [Guildhall_V1_NotificationPreference]
    ) async throws -> Guildhall_V1_UpdatePreferencesResponse {
        var req = Guildhall_V1_UpdatePreferencesRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.preferences = preferences
        let immutableReq = req
        return try await execute { headers in
            await notificationService.updatePreferences(request: immutableReq, headers: headers)
        }
    }

    public func getNotificationPreview(notificationID: String) async throws -> Guildhall_V1_GetPreviewResponse {
        var req = Guildhall_V1_GetPreviewRequest()
        req.notificationID = notificationID
        let immutableReq = req
        return try await execute { headers in
            await notificationService.getPreview(request: immutableReq, headers: headers)
        }
    }

    /// Updates the caller's P15/P30 focus hold timestamp (`0` clears focus hold).
    public func updateFocusUntil(_ focusUntilMs: Int64) async throws -> Guildhall_V1_UpdateProfileResponse {
        var req = Guildhall_V1_UpdateProfileRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.focusUntil = focusUntilMs
        let immutableReq = req
        return try await execute { headers in
            await meService.updateProfile(request: immutableReq, headers: headers)
        }
    }

    public func acceptOwnershipTransfer(
        transferID: String,
        reauth: Guildhall_V1_Reauth? = nil
    ) async throws -> Guildhall_V1_AcceptOwnershipTransferResponse {
        var req = Guildhall_V1_AcceptOwnershipTransferRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.transferID = transferID
        if let reauth {
            req.reauth = reauth
        }
        let immutableReq = req
        return try await execute { headers in
            await adminService.acceptOwnershipTransfer(request: immutableReq, headers: headers)
        }
    }

    public func listTwoPersonActions(
        states: [Guildhall_V1_TwoPersonState] = []
    ) async throws -> Guildhall_V1_ListTwoPersonActionsResponse {
        var req = Guildhall_V1_ListTwoPersonActionsRequest()
        req.state = states
        let immutableReq = req
        return try await execute { headers in
            await adminService.listTwoPersonActions(request: immutableReq, headers: headers)
        }
    }

    public func confirmTwoPersonAction(requestID: String) async throws -> Guildhall_V1_ConfirmTwoPersonActionResponse {
        var req = Guildhall_V1_ConfirmTwoPersonActionRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.requestID = requestID
        let immutableReq = req
        return try await execute { headers in
            await adminService.confirmTwoPersonAction(request: immutableReq, headers: headers)
        }
    }

    public func cancelTwoPersonAction(
        requestID: String,
        reason: String = ""
    ) async throws -> Guildhall_V1_CancelTwoPersonActionResponse {
        var req = Guildhall_V1_CancelTwoPersonActionRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.requestID = requestID
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await adminService.cancelTwoPersonAction(request: immutableReq, headers: headers)
        }
    }

    public func getHandover(handoverID: String = "", memberID: String = "") async throws -> Guildhall_V1_GetHandoverResponse {
        var req = Guildhall_V1_GetHandoverRequest()
        req.handoverID = handoverID
        req.memberID = memberID
        let immutableReq = req
        return try await execute { headers in
            await adminService.getHandover(request: immutableReq, headers: headers)
        }
    }

    public func resolveHandoverItem(
        itemID: String,
        action: Guildhall_V1_HandoverAction,
        toMemberID: String? = nil,
        note: String = ""
    ) async throws -> Guildhall_V1_ResolveHandoverItemResponse {
        var req = Guildhall_V1_ResolveHandoverItemRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.itemID = itemID
        req.action = action
        if let toMemberID {
            req.toMemberID = toMemberID
        }
        req.note = note
        let immutableReq = req
        return try await execute { headers in
            await adminService.resolveHandoverItem(request: immutableReq, headers: headers)
        }
    }

    public func getRun(runID: String) async throws -> Guildhall_V1_GetRunResponse {
        var req = Guildhall_V1_GetRunRequest()
        req.runID = runID
        let immutableReq = req
        return try await execute { headers in
            await runService.getRun(request: immutableReq, headers: headers)
        }
    }

    public func getRunSteps(runID: String) async throws -> Guildhall_V1_GetRunStepsResponse {
        var req = Guildhall_V1_GetRunStepsRequest()
        req.runID = runID
        let immutableReq = req
        return try await execute { headers in
            await runService.getRunSteps(request: immutableReq, headers: headers)
        }
    }

    public func listRuns(_ req: Guildhall_V1_RunServiceListRunsRequest) async throws -> Guildhall_V1_RunServiceListRunsResponse {
        try await execute { headers in
            await runService.listRuns(request: req, headers: headers)
        }
    }

    public func listRuns(
        projectID: String = "",
        pageSize: Int32 = 30
    ) async throws -> Guildhall_V1_RunServiceListRunsResponse {
        var req = Guildhall_V1_RunServiceListRunsRequest()
        req.projectID = projectID
        req.pageSize = pageSize
        let immutableReq = req
        return try await execute { headers in
            await runService.listRuns(request: immutableReq, headers: headers)
        }
    }

    public func listQueue(
        projectID: String = "",
        includeRecent: Bool = true,
        mineOnly: Bool = false
    ) async throws -> Guildhall_V1_ListQueueResponse {
        var req = Guildhall_V1_ListQueueRequest()
        req.projectID = projectID
        req.includeRecent = includeRecent
        req.mineOnly = mineOnly
        let immutableReq = req
        return try await execute { headers in
            await buildService.listQueue(request: immutableReq, headers: headers)
        }
    }

    public func getJob(jobID: String) async throws -> Guildhall_V1_GetJobResponse {
        var req = Guildhall_V1_GetJobRequest()
        req.jobID = jobID
        let immutableReq = req
        return try await execute { headers in
            await buildService.getJob(request: immutableReq, headers: headers)
        }
    }

    public func getJobLog(
        jobID: String,
        offset: Int64 = 0,
        length: Int64 = 131_072
    ) async throws -> Guildhall_V1_GetJobLogResponse {
        var req = Guildhall_V1_GetJobLogRequest()
        req.jobID = jobID
        req.offset = offset
        req.length = length
        let immutableReq = req
        return try await execute { headers in
            await buildService.getJobLog(request: immutableReq, headers: headers)
        }
    }

    public func submitJob(_ req: Guildhall_V1_SubmitJobRequest) async throws -> Guildhall_V1_SubmitJobResponse {
        try await execute { headers in
            await buildService.submitJob(request: req, headers: headers)
        }
    }

    public func cancelJob(jobID: String) async throws -> Guildhall_V1_CancelJobResponse {
        try await cancelJob(jobID: jobID, reason: "")
    }

    public func cancelJob(jobID: String, reason: String) async throws -> Guildhall_V1_CancelJobResponse {
        var req = Guildhall_V1_CancelJobRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.jobID = jobID
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await buildService.cancelJob(request: immutableReq, headers: headers)
        }
    }

    public func retryJob(jobID: String) async throws -> Guildhall_V1_RetryJobResponse {
        var req = Guildhall_V1_RetryJobRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.jobID = jobID
        let immutableReq = req
        return try await execute { headers in
            await buildService.retryJob(request: immutableReq, headers: headers)
        }
    }

    public func setJobPriority(
        jobID: String,
        priority: Guildhall_V1_JobPriority
    ) async throws -> Guildhall_V1_SetPriorityResponse {
        var req = Guildhall_V1_SetPriorityRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.jobID = jobID
        req.priority = priority
        let immutableReq = req
        return try await execute { headers in
            await buildService.setPriority(request: immutableReq, headers: headers)
        }
    }

    public func pauseQueue(reason: String = "") async throws -> Guildhall_V1_PauseQueueResponse {
        var req = Guildhall_V1_PauseQueueRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await buildService.pauseQueue(request: immutableReq, headers: headers)
        }
    }

    public func resumeQueue() async throws -> Guildhall_V1_ResumeQueueResponse {
        var req = Guildhall_V1_ResumeQueueRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        let immutableReq = req
        return try await execute { headers in
            await buildService.resumeQueue(request: immutableReq, headers: headers)
        }
    }

    /// Returns the authenticated hub blob download URL (`GET /blob/<sha256>`, Dev Plan §2.1).
    public func blobURL(sha256: String) -> URL {
        hubBaseURL.appendingPathComponent("blob").appendingPathComponent(sha256)
    }

    /// Downloads an artifact blob from the hub (`GET /blob/<sha256>`) using the current session bearer token.
    public func downloadBlob(sha256: String, session: URLSession = .shared) async throws -> Data {
        var request = URLRequest(url: blobURL(sha256: sha256))
        request.httpMethod = "GET"
        request.setValue(clientKindHeader, forHTTPHeaderField: "x-client-kind")
        if let token = await authClient?.accessToken(), !token.isEmpty {
            request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        }
        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "artifact blob download failed")
        }
        return data
    }

    public func listSideEffects(threadID: String = "", runID: String = "") async throws -> Guildhall_V1_ListSideEffectsResponse {
        var req = Guildhall_V1_ListSideEffectsRequest()
        req.threadID = threadID
        req.runID = runID
        let immutableReq = req
        return try await execute { headers in
            await runService.listSideEffects(request: immutableReq, headers: headers)
        }
    }

    public func listLocks() async throws -> Guildhall_V1_ListLocksResponse {
        try await execute { headers in
            await adminService.listLocks(request: Guildhall_V1_ListLocksRequest(), headers: headers)
        }
    }

    public func saveBudget(_ req: Guildhall_V1_SaveBudgetRequest) async throws -> Guildhall_V1_SaveBudgetResponse {
        try await execute { headers in
            await adminService.saveBudget(request: req, headers: headers)
        }
    }

    // MARK: - P28 Setup & Admin convenience RPC wrappers

    public func getSetupState() async throws -> Guildhall_V1_GetSetupStateResponse {
        try await execute { headers in
            await setupService.getSetupState(request: Guildhall_V1_GetSetupStateRequest(), headers: headers)
        }
    }

    public func completeSetupStep(key: String, skip: Bool = false) async throws -> Guildhall_V1_CompleteStepResponse {
        var req = Guildhall_V1_CompleteStepRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.key = key
        req.skip = skip
        let immutableReq = req
        return try await execute { headers in
            await setupService.completeStep(request: immutableReq, headers: headers)
        }
    }

    public func listOrganizations() async throws -> Guildhall_V1_ListOrganizationsResponse {
        try await execute { headers in
            await adminService.listOrganizations(request: Guildhall_V1_ListOrganizationsRequest(), headers: headers)
        }
    }

    public func saveOrganization(_ req: Guildhall_V1_SaveOrganizationRequest) async throws -> Guildhall_V1_SaveOrganizationResponse {
        try await execute { headers in
            await adminService.saveOrganization(request: req, headers: headers)
        }
    }

    public func getHubProfile() async throws -> Guildhall_V1_GetHubProfileResponse {
        try await execute { headers in
            await adminService.getHubProfile(request: Guildhall_V1_GetHubProfileRequest(), headers: headers)
        }
    }

    public func setHubProfile(name: Guildhall_V1_ProfileName, reason: String) async throws -> Guildhall_V1_SetHubProfileResponse {
        var req = Guildhall_V1_SetHubProfileRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.name = name
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await adminService.setHubProfile(request: immutableReq, headers: headers)
        }
    }

    public func listProviderAccounts(organizationID: String = "") async throws -> Guildhall_V1_ListProviderAccountsResponse {
        var req = Guildhall_V1_ListProviderAccountsRequest()
        req.organizationID = organizationID
        let immutableReq = req
        return try await execute { headers in
            await adminService.listProviderAccounts(request: immutableReq, headers: headers)
        }
    }

    public func saveProviderAccount(_ req: Guildhall_V1_SaveProviderAccountRequest) async throws -> Guildhall_V1_SaveProviderAccountResponse {
        try await execute { headers in
            await adminService.saveProviderAccount(request: req, headers: headers)
        }
    }

    public func recordTermsCheck(_ req: Guildhall_V1_RecordTermsCheckRequest) async throws -> Guildhall_V1_RecordTermsCheckResponse {
        try await execute { headers in
            await adminService.recordTermsCheck(request: req, headers: headers)
        }
    }

    public func testProviderAccount(accountID: String) async throws -> Guildhall_V1_TestProviderAccountResponse {
        var req = Guildhall_V1_TestProviderAccountRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.accountID = accountID
        let immutableReq = req
        return try await execute { headers in
            await adminService.testProviderAccount(request: immutableReq, headers: headers)
        }
    }

    public func listModelBindings(scopeKind: String = "", scopeID: String = "") async throws -> Guildhall_V1_ListModelBindingsResponse {
        var req = Guildhall_V1_ListModelBindingsRequest()
        req.scopeKind = scopeKind
        req.scopeID = scopeID
        let immutableReq = req
        return try await execute { headers in
            await adminService.listModelBindings(request: immutableReq, headers: headers)
        }
    }

    public func saveModelBinding(_ req: Guildhall_V1_SaveModelBindingRequest) async throws -> Guildhall_V1_SaveModelBindingResponse {
        try await execute { headers in
            await adminService.saveModelBinding(request: req, headers: headers)
        }
    }

    public func getCleanupPolicy() async throws -> Guildhall_V1_GetCleanupPolicyResponse {
        try await execute { headers in
            await adminService.getCleanupPolicy(request: Guildhall_V1_GetCleanupPolicyRequest(), headers: headers)
        }
    }

    public func updateCleanupPolicy(yaml: String, expectedVersion: Int64) async throws -> Guildhall_V1_UpdateCleanupPolicyResponse {
        var req = Guildhall_V1_UpdateCleanupPolicyRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.yaml = yaml
        req.expectedVersion = expectedVersion
        let immutableReq = req
        return try await execute { headers in
            await adminService.updateCleanupPolicy(request: immutableReq, headers: headers)
        }
    }

    public func getHubStatus() async throws -> Guildhall_V1_GetHubStatusResponse {
        try await execute { headers in
            await adminService.getHubStatus(request: Guildhall_V1_GetHubStatusRequest(), headers: headers)
        }
    }

    // MARK: - P17 Settings, Devices, Diagnostics & Signing summary wrappers (WP-145, WP-185, WP-186)

    public func listDevices(memberID: String = "") async throws -> Guildhall_V1_ListDevicesResponse {
        var req = Guildhall_V1_ListDevicesRequest()
        req.memberID = memberID
        let immutableReq = req
        return try await execute { headers in
            await authService.listDevices(request: immutableReq, headers: headers)
        }
    }

    public func revokeDevice(deviceID: String) async throws -> Guildhall_V1_RevokeDeviceResponse {
        var req = Guildhall_V1_RevokeDeviceRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.deviceID = deviceID
        let immutableReq = req
        return try await execute { headers in
            await authService.revokeDevice(request: immutableReq, headers: headers)
        }
    }

    public func setMyCrashReporting(enabled: Bool) async throws -> Guildhall_V1_SetMyCrashReportingResponse {
        var req = Guildhall_V1_SetMyCrashReportingRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.enabled = enabled
        let immutableReq = req
        return try await execute { headers in
            await meService.setMyCrashReporting(request: immutableReq, headers: headers)
        }
    }

    public func listMyDiagnostics(pageToken: String = "") async throws -> Guildhall_V1_ListMyDiagnosticsResponse {
        var req = Guildhall_V1_ListMyDiagnosticsRequest()
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await meService.listMyDiagnostics(request: immutableReq, headers: headers)
        }
    }

    public func deleteMyDiagnostic(id: String) async throws -> Guildhall_V1_DeleteMyDiagnosticResponse {
        var req = Guildhall_V1_DeleteMyDiagnosticRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await meService.deleteMyDiagnostic(request: immutableReq, headers: headers)
        }
    }

    public func deleteAllMyDiagnostics(confirm: Bool = true) async throws -> Guildhall_V1_DeleteAllMyDiagnosticsResponse {
        var req = Guildhall_V1_DeleteAllMyDiagnosticsRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.confirm = confirm
        let immutableReq = req
        return try await execute { headers in
            await meService.deleteAllMyDiagnostics(request: immutableReq, headers: headers)
        }
    }

    public func getSettings(scope: Guildhall_V1_SettingScope = .hub, keys: [String] = []) async throws -> Guildhall_V1_GetSettingsResponse {
        var req = Guildhall_V1_GetSettingsRequest()
        req.scope = scope
        req.keys = keys
        let immutableReq = req
        return try await execute { headers in
            await settingsService.getSettings(request: immutableReq, headers: headers)
        }
    }

    public func updateSettings(
        scope: Guildhall_V1_SettingScope,
        key: String,
        valueJSON: String,
        expectedVersion: Int64
    ) async throws -> Guildhall_V1_UpdateSettingsResponse {
        var req = Guildhall_V1_UpdateSettingsRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.scope = scope
        req.key = key
        req.valueJson = valueJSON
        req.expectedVersion = expectedVersion
        let immutableReq = req
        return try await execute { headers in
            await settingsService.updateSettings(request: immutableReq, headers: headers)
        }
    }

    public func getRetention() async throws -> Guildhall_V1_GetRetentionResponse {
        try await execute { headers in
            await settingsService.getRetention(request: Guildhall_V1_GetRetentionRequest(), headers: headers)
        }
    }

    public func getSigningOverview() async throws -> Guildhall_V1_GetSigningOverviewResponse {
        try await execute { headers in
            await signingService.getSigningOverview(request: Guildhall_V1_GetSigningOverviewRequest(), headers: headers)
        }
    }

    public func listCredentialExpiries(platform: Guildhall_V1_AppPlatform = .unspecified) async throws -> Guildhall_V1_ListCredentialExpiriesResponse {
        var req = Guildhall_V1_ListCredentialExpiriesRequest()
        req.platform = platform
        let immutableReq = req
        return try await execute { headers in
            await signingService.listCredentialExpiries(request: immutableReq, headers: headers)
        }
    }

    public func getWindowsSigningProvider() async throws -> Guildhall_V1_GetWindowsSigningProviderResponse {
        try await execute { headers in
            await signingService.getWindowsSigningProvider(request: Guildhall_V1_GetWindowsSigningProviderRequest(), headers: headers)
        }
    }

    // MARK: - P18 Admin · Hub and operations wrappers (WP-145, WP-187)

    public func listAlerts(_ req: Guildhall_V1_ListAlertsRequest) async throws -> Guildhall_V1_ListAlertsResponse {
        try await execute { headers in
            await adminService.listAlerts(request: req, headers: headers)
        }
    }

    public func ackAlert(alertID: String, note: String? = nil) async throws -> Guildhall_V1_AckAlertResponse {
        var req = Guildhall_V1_AckAlertRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.alertID = alertID
        if let note, !note.isEmpty {
            req.note = note
        }
        let immutableReq = req
        return try await execute { headers in
            await adminService.ackAlert(request: immutableReq, headers: headers)
        }
    }

    public func assignAlert(alertID: String, toMemberID: String, note: String? = nil) async throws -> Guildhall_V1_AssignAlertResponse {
        var req = Guildhall_V1_AssignAlertRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.alertID = alertID
        req.toMemberID = toMemberID
        if let note, !note.isEmpty {
            req.note = note
        }
        let immutableReq = req
        return try await execute { headers in
            await adminService.assignAlert(request: immutableReq, headers: headers)
        }
    }

    public func resolveAlert(alertID: String, note: String) async throws -> Guildhall_V1_ResolveAlertResponse {
        var req = Guildhall_V1_ResolveAlertRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.alertID = alertID
        req.note = note
        let immutableReq = req
        return try await execute { headers in
            await adminService.resolveAlert(request: immutableReq, headers: headers)
        }
    }

    public func getHermesStatus() async throws -> Guildhall_V1_GetHermesStatusResponse {
        try await execute { headers in
            await adminService.getHermesStatus(request: Guildhall_V1_GetHermesStatusRequest(), headers: headers)
        }
    }

    public func listExecutors() async throws -> Guildhall_V1_ListExecutorsResponse {
        try await execute { headers in
            await adminService.listExecutors(request: Guildhall_V1_ListExecutorsRequest(), headers: headers)
        }
    }

    public func stopExecutor(executorID: String, reason: String = "") async throws -> Guildhall_V1_StopExecutorResponse {
        var req = Guildhall_V1_StopExecutorRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.executorID = executorID
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await adminService.stopExecutor(request: immutableReq, headers: headers)
        }
    }

    public func releaseExpiredLock(resource: String, fencingToken: Int64) async throws -> Guildhall_V1_ReleaseExpiredLockResponse {
        var req = Guildhall_V1_ReleaseExpiredLockRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.resource = resource
        req.fencingToken = fencingToken
        let immutableReq = req
        return try await execute { headers in
            await adminService.releaseExpiredLock(request: immutableReq, headers: headers)
        }
    }

    public func listMissedJobs() async throws -> Guildhall_V1_ListMissedJobsResponse {
        try await execute { headers in
            await adminService.listMissedJobs(request: Guildhall_V1_ListMissedJobsRequest(), headers: headers)
        }
    }

    public func runMissedJob(job: String, dueAt: Int64) async throws -> Guildhall_V1_RunMissedJobResponse {
        var req = Guildhall_V1_RunMissedJobRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.job = job
        req.dueAt = dueAt
        let immutableReq = req
        return try await execute { headers in
            await adminService.runMissedJob(request: immutableReq, headers: headers)
        }
    }

    public func killSwitch(
        on: Bool,
        scope: String = "all",
        includeBuildIntake: Bool = false,
        reason: String = ""
    ) async throws -> Guildhall_V1_KillSwitchResponse {
        var req = Guildhall_V1_KillSwitchRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.on = on
        req.scope = scope
        req.includeBuildIntake = includeBuildIntake
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await adminService.killSwitch(request: immutableReq, headers: headers)
        }
    }

    public func runHeavyJobsNow(reason: String = "") async throws -> Guildhall_V1_RunHeavyJobsNowResponse {
        var req = Guildhall_V1_RunHeavyJobsNowRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await adminService.runHeavyJobsNow(request: immutableReq, headers: headers)
        }
    }

    public func listBuildNodes(states: [Guildhall_V1_NodeState] = []) async throws -> Guildhall_V1_ListBuildNodesResponse {
        var req = Guildhall_V1_ListBuildNodesRequest()
        req.state = states
        let immutableReq = req
        return try await execute { headers in
            await adminService.listBuildNodes(request: immutableReq, headers: headers)
        }
    }

    public func createBuildNodeToken(
        name: String,
        os: Guildhall_V1_NodeOs,
        labels: [String] = [],
        ownerMemberID: String = ""
    ) async throws -> Guildhall_V1_CreateBuildNodeTokenResponse {
        var req = Guildhall_V1_CreateBuildNodeTokenRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.name = name
        req.os = os
        req.labels = labels
        req.ownerMemberID = ownerMemberID
        let immutableReq = req
        return try await execute { headers in
            await adminService.createBuildNodeToken(request: immutableReq, headers: headers)
        }
    }

    public func updateBuildNode(_ req: Guildhall_V1_UpdateBuildNodeRequest) async throws -> Guildhall_V1_UpdateBuildNodeResponse {
        try await execute { headers in
            await adminService.updateBuildNode(request: req, headers: headers)
        }
    }

    public func setNodeTrustedSigning(id: String, trustedSigning: Bool) async throws -> Guildhall_V1_SetNodeTrustedSigningResponse {
        var req = Guildhall_V1_SetNodeTrustedSigningRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.trustedSigning = trustedSigning
        let immutableReq = req
        return try await execute { headers in
            await adminService.setNodeTrustedSigning(request: immutableReq, headers: headers)
        }
    }

    public func drainBuildNode(nodeID: String, enable: Bool) async throws -> Guildhall_V1_DrainBuildNodeResponse {
        var req = Guildhall_V1_DrainBuildNodeRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.nodeID = nodeID
        req.enable = enable
        let immutableReq = req
        return try await execute { headers in
            await adminService.drainBuildNode(request: immutableReq, headers: headers)
        }
    }

    public func revokeBuildNode(id: String, reason: String = "") async throws -> Guildhall_V1_RevokeBuildNodeResponse {
        var req = Guildhall_V1_RevokeBuildNodeRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await adminService.revokeBuildNode(request: immutableReq, headers: headers)
        }
    }

    public func listCloudRunners() async throws -> Guildhall_V1_ListCloudRunnersResponse {
        try await execute { headers in
            await adminService.listCloudRunners(request: Guildhall_V1_ListCloudRunnersRequest(), headers: headers)
        }
    }

    public func listCleanupRuns(pageToken: String = "") async throws -> Guildhall_V1_ListCleanupRunsResponse {
        var req = Guildhall_V1_ListCleanupRunsRequest()
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await adminService.listCleanupRuns(request: immutableReq, headers: headers)
        }
    }

    public func runCleanupNow(level: Int32) async throws -> Guildhall_V1_RunCleanupNowResponse {
        var req = Guildhall_V1_RunCleanupNowRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.level = level
        let immutableReq = req
        return try await execute { headers in
            await adminService.runCleanupNow(request: immutableReq, headers: headers)
        }
    }

    public func getArchiveRemote() async throws -> Guildhall_V1_GetArchiveRemoteResponse {
        try await execute { headers in
            await adminService.getArchiveRemote(request: Guildhall_V1_GetArchiveRemoteRequest(), headers: headers)
        }
    }

    public func listBackupTargets() async throws -> Guildhall_V1_ListBackupTargetsResponse {
        try await execute { headers in
            await adminService.listBackupTargets(request: Guildhall_V1_ListBackupTargetsRequest(), headers: headers)
        }
    }

    public func listBackups() async throws -> Guildhall_V1_ListBackupsResponse {
        try await execute { headers in
            await adminService.listBackups(request: Guildhall_V1_ListBackupsRequest(), headers: headers)
        }
    }

    public func listWalls() async throws -> Guildhall_V1_ListWallsResponse {
        try await execute { headers in
            await adminService.listWalls(request: Guildhall_V1_ListWallsRequest(), headers: headers)
        }
    }

    public func getDiagnosticsPolicy() async throws -> Guildhall_V1_GetDiagnosticsPolicyResponse {
        try await execute { headers in
            await adminService.getDiagnosticsPolicy(request: Guildhall_V1_GetDiagnosticsPolicyRequest(), headers: headers)
        }
    }

    public func setDiagnosticsPolicy(
        crashReportsEnabled: Bool,
        retentionDays: Int32,
        expectedVersion: Int64
    ) async throws -> Guildhall_V1_SetDiagnosticsPolicyResponse {
        var req = Guildhall_V1_SetDiagnosticsPolicyRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.crashReportsEnabled = crashReportsEnabled
        req.retentionDays = retentionDays
        req.expectedVersion = expectedVersion
        let immutableReq = req
        return try await execute { headers in
            await adminService.setDiagnosticsPolicy(request: immutableReq, headers: headers)
        }
    }

    public func listClientErrors(_ req: Guildhall_V1_ListClientErrorsRequest = Guildhall_V1_ListClientErrorsRequest()) async throws -> Guildhall_V1_ListClientErrorsResponse {
        try await execute { headers in
            await adminService.listClientErrors(request: req, headers: headers)
        }
    }

    public func submitCrashReport(_ req: Guildhall_V1_SubmitCrashReportRequest) async throws -> Guildhall_V1_SubmitCrashReportResponse {
        try await execute { headers in
            await diagnosticsService.submitCrashReport(request: req, headers: headers)
        }
    }

    /// Downloads the redacted 24-hour hub logs zip (admin-only, audited by guildd).
    public func exportHubLogs(session: URLSession = .shared) async throws -> Data {
        let url = hubBaseURL.appendingPathComponent("admin/logs/export")
        var request = URLRequest(url: url)
        request.httpMethod = "GET"
        request.setValue(clientKindHeader, forHTTPHeaderField: "x-client-kind")
        if let token = await authClient?.accessToken(), !token.isEmpty {
            request.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization")
        }
        let (data, response) = try await session.data(for: request)
        guard let http = response as? HTTPURLResponse else {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "hub logs export failed")
        }
        if http.statusCode == 403 {
            throw GuildError(code: .permissionDenied, reason: .role, message: "Admins only")
        }
        guard (200..<300).contains(http.statusCode) else {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "hub logs export failed with HTTP \(http.statusCode)")
        }
        return data
    }

    // MARK: - P19 Providers, P20 Audit, P25 Daily Log wrappers (WP-145)

    public func startProviderLogin(accountID: String) async throws -> Guildhall_V1_StartProviderLoginResponse {
        var req = Guildhall_V1_StartProviderLoginRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.accountID = accountID
        let immutableReq = req
        return try await execute { headers in
            await adminService.startProviderLogin(request: immutableReq, headers: headers)
        }
    }

    public func queryAudit(_ req: Guildhall_V1_QueryAuditRequest) async throws -> Guildhall_V1_QueryAuditResponse {
        try await execute { headers in
            await adminService.queryAudit(request: req, headers: headers)
        }
    }

    public func exportAudit(time: Guildhall_V1_TimeRange? = nil) async throws -> Guildhall_V1_ExportAuditResponse {
        var req = Guildhall_V1_ExportAuditRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let time {
            req.time = time
        }
        let immutableReq = req
        return try await execute { headers in
            await adminService.exportAudit(request: immutableReq, headers: headers)
        }
    }

    public func getDailyLog(project: String, date: String) async throws -> Guildhall_V1_GetDailyLogResponse {
        var req = Guildhall_V1_GetDailyLogRequest()
        req.project = project
        req.date = date
        let immutableReq = req
        return try await execute { headers in
            await dailyLogService.getDailyLog(request: immutableReq, headers: headers)
        }
    }

    public func listDailyLogEntries(_ req: Guildhall_V1_ListEntriesRequest) async throws -> Guildhall_V1_ListEntriesResponse {
        try await execute { headers in
            await dailyLogService.listEntries(request: req, headers: headers)
        }
    }

    public func listAdminMembers(query: String = "") async throws -> Guildhall_V1_AdminServiceListMembersResponse {
        var req = Guildhall_V1_AdminServiceListMembersRequest()
        req.query = query
        let immutableReq = req
        return try await execute { headers in
            await adminService.listMembers(request: immutableReq, headers: headers)
        }
    }

    // MARK: - P19 People, Roles, On-duty, Handovers, Policies, Signing, Checklists & Budgets (WP-184/192/193/194/198/199)

    public func listAdminMembers(_ req: Guildhall_V1_AdminServiceListMembersRequest) async throws -> Guildhall_V1_AdminServiceListMembersResponse {
        try await execute { headers in
            await adminService.listMembers(request: req, headers: headers)
        }
    }

    public func provisionMember(_ req: Guildhall_V1_ProvisionMemberRequest) async throws -> Guildhall_V1_ProvisionMemberResponse {
        try await execute { headers in
            await adminService.provisionMember(request: req, headers: headers)
        }
    }

    public func updateMember(_ req: Guildhall_V1_UpdateMemberRequest) async throws -> Guildhall_V1_UpdateMemberResponse {
        try await execute { headers in
            await adminService.updateMember(request: req, headers: headers)
        }
    }

    public func deactivateMember(
        memberID: String,
        reason: String,
        confirmName: String
    ) async throws -> Guildhall_V1_DeactivateMemberResponse {
        var req = Guildhall_V1_DeactivateMemberRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.memberID = memberID
        req.reason = reason
        req.confirmName = confirmName
        let immutableReq = req
        return try await execute { headers in
            await adminService.deactivateMember(request: immutableReq, headers: headers)
        }
    }

    public func reactivateMember(
        memberID: String,
        reason: String = ""
    ) async throws -> Guildhall_V1_ReactivateMemberResponse {
        var req = Guildhall_V1_ReactivateMemberRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.memberID = memberID
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await adminService.reactivateMember(request: immutableReq, headers: headers)
        }
    }

    public func startOwnershipTransfer(toMemberID: String) async throws -> Guildhall_V1_StartOwnershipTransferResponse {
        var req = Guildhall_V1_StartOwnershipTransferRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.toMemberID = toMemberID
        let immutableReq = req
        return try await execute { headers in
            await adminService.startOwnershipTransfer(request: immutableReq, headers: headers)
        }
    }

    public func listRoles(
        memberID: String = "",
        role: Guildhall_V1_Role = .unspecified,
        includeExpired: Bool = false
    ) async throws -> Guildhall_V1_ListRolesResponse {
        var req = Guildhall_V1_ListRolesRequest()
        req.memberID = memberID
        req.role = role
        req.includeExpired = includeExpired
        let immutableReq = req
        return try await execute { headers in
            await adminService.listRoles(request: immutableReq, headers: headers)
        }
    }

    public func grantRole(_ req: Guildhall_V1_GrantRoleRequest) async throws -> Guildhall_V1_GrantRoleResponse {
        try await execute { headers in
            await adminService.grantRole(request: req, headers: headers)
        }
    }

    public func revokeRole(_ req: Guildhall_V1_RevokeRoleRequest) async throws -> Guildhall_V1_RevokeRoleResponse {
        try await execute { headers in
            await adminService.revokeRole(request: req, headers: headers)
        }
    }

    public func getEffectivePermissions(
        memberID: String,
        scope: String? = nil
    ) async throws -> Guildhall_V1_GetEffectivePermissionsResponse {
        var req = Guildhall_V1_GetEffectivePermissionsRequest()
        req.memberID = memberID
        if let scope, !scope.isEmpty {
            req.scope = scope
        }
        let immutableReq = req
        return try await execute { headers in
            await adminService.getEffectivePermissions(request: immutableReq, headers: headers)
        }
    }

    public func getOnDutyRoster(rosterID: String? = nil) async throws -> Guildhall_V1_GetOnDutyRosterResponse {
        var req = Guildhall_V1_GetOnDutyRosterRequest()
        if let rosterID, !rosterID.isEmpty {
            req.rosterID = rosterID
        }
        let immutableReq = req
        return try await execute { headers in
            await adminService.getOnDutyRoster(request: immutableReq, headers: headers)
        }
    }

    public func saveOnDutyRoster(_ req: Guildhall_V1_SaveOnDutyRosterRequest) async throws -> Guildhall_V1_SaveOnDutyRosterResponse {
        try await execute { headers in
            await adminService.saveOnDutyRoster(request: req, headers: headers)
        }
    }

    public func getOnDutyNow() async throws -> Guildhall_V1_GetOnDutyNowResponse {
        try await execute { headers in
            await adminService.getOnDutyNow(request: Guildhall_V1_GetOnDutyNowRequest(), headers: headers)
        }
    }

    public func getHandover(
        handoverID: String = "",
        memberID: String = "",
        start: Bool
    ) async throws -> Guildhall_V1_GetHandoverResponse {
        var req = Guildhall_V1_GetHandoverRequest()
        req.handoverID = handoverID
        req.memberID = memberID
        let immutableReq = req
        let extra: Connect.Headers = start ? ["x-guildhall-start-handover": ["true"]] : [:]
        return try await execute(extraHeaders: extra) { headers in
            await adminService.getHandover(request: immutableReq, headers: headers)
        }
    }

    public func getPolicies() async throws -> Guildhall_V1_GetPoliciesResponse {
        try await execute { headers in
            await adminService.getPolicies(request: Guildhall_V1_GetPoliciesRequest(), headers: headers)
        }
    }

    public func updatePolicy(
        key: String,
        valueJSON: String,
        expectedVersion: Int64
    ) async throws -> Guildhall_V1_UpdatePolicyResponse {
        var req = Guildhall_V1_UpdatePolicyRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.key = key
        req.valueJson = valueJSON
        req.expectedVersion = expectedVersion
        let immutableReq = req
        return try await execute { headers in
            await adminService.updatePolicy(request: immutableReq, headers: headers)
        }
    }

    public func publishPrivacyNotice(
        textEN: String,
        textZH: String,
        basedOnVersion: Int32
    ) async throws -> Guildhall_V1_PublishPrivacyNoticeResponse {
        var req = Guildhall_V1_PublishPrivacyNoticeRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.textEn = textEN
        req.textZh = textZH
        req.basedOnVersion = basedOnVersion
        let immutableReq = req
        return try await execute { headers in
            await adminService.publishPrivacyNotice(request: immutableReq, headers: headers)
        }
    }

    public func listBudgets(scopeKind: String = "") async throws -> Guildhall_V1_ListBudgetsResponse {
        var req = Guildhall_V1_ListBudgetsRequest()
        req.scopeKind = scopeKind
        let immutableReq = req
        return try await execute { headers in
            await adminService.listBudgets(request: immutableReq, headers: headers)
        }
    }

    public func listSigningEvents(limit: Int32 = 50, pageToken: String = "") async throws -> Guildhall_V1_ListSigningEventsResponse {
        var req = Guildhall_V1_ListSigningEventsRequest()
        req.limit = limit
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await signingService.listSigningEvents(request: immutableReq, headers: headers)
        }
    }

    public func listRecipients() async throws -> Guildhall_V1_ListRecipientsResponse {
        try await execute { headers in
            await signingService.listRecipients(request: Guildhall_V1_ListRecipientsRequest(), headers: headers)
        }
    }

    public func useLatestDevinfo(expectedCommit: String) async throws -> Guildhall_V1_UseLatestDevinfoResponse {
        var req = Guildhall_V1_UseLatestDevinfoRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.expectedCommit = expectedCommit
        let immutableReq = req
        return try await execute { headers in
            await signingService.useLatestDevinfo(request: immutableReq, headers: headers)
        }
    }

    public func startSigningMaintenance(_ req: Guildhall_V1_StartSigningMaintenanceRequest) async throws -> Guildhall_V1_StartSigningMaintenanceResponse {
        try await execute { headers in
            await signingService.startSigningMaintenance(request: req, headers: headers)
        }
    }

    public func listDeveloperAccounts() async throws -> Guildhall_V1_ListDeveloperAccountsResponse {
        try await execute { headers in
            await signingService.listDeveloperAccounts(request: Guildhall_V1_ListDeveloperAccountsRequest(), headers: headers)
        }
    }

    public func saveDeveloperAccount(_ req: Guildhall_V1_SaveDeveloperAccountRequest) async throws -> Guildhall_V1_SaveDeveloperAccountResponse {
        try await execute { headers in
            await signingService.saveDeveloperAccount(request: req, headers: headers)
        }
    }

    public func checkDeveloperAccount(id: String) async throws -> Guildhall_V1_CheckDeveloperAccountResponse {
        var req = Guildhall_V1_CheckDeveloperAccountRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await signingService.checkDeveloperAccount(request: immutableReq, headers: headers)
        }
    }

    public func confirmDeveloperAccount(id: String) async throws -> Guildhall_V1_ConfirmDeveloperAccountResponse {
        var req = Guildhall_V1_ConfirmDeveloperAccountRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await signingService.confirmDeveloperAccount(request: immutableReq, headers: headers)
        }
    }

    public func setWindowsSigningProvider(_ req: Guildhall_V1_SetWindowsSigningProviderRequest) async throws -> Guildhall_V1_SetWindowsSigningProviderResponse {
        try await execute { headers in
            await signingService.setWindowsSigningProvider(request: req, headers: headers)
        }
    }

    public func testWindowsSigning() async throws -> Guildhall_V1_TestWindowsSigningResponse {
        var req = Guildhall_V1_TestWindowsSigningRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        let immutableReq = req
        return try await execute { headers in
            await signingService.testWindowsSigning(request: immutableReq, headers: headers)
        }
    }

    public func startChecklist(
        kind: Guildhall_V1_ChecklistKind,
        subject: String
    ) async throws -> Guildhall_V1_StartChecklistResponse {
        var req = Guildhall_V1_StartChecklistRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.kind = kind
        req.subject = subject
        let immutableReq = req
        return try await execute { headers in
            await signingService.startChecklist(request: immutableReq, headers: headers)
        }
    }

    public func getChecklist(runID: String) async throws -> Guildhall_V1_GetChecklistResponse {
        var req = Guildhall_V1_GetChecklistRequest()
        req.runID = runID
        let immutableReq = req
        return try await execute { headers in
            await signingService.getChecklist(request: immutableReq, headers: headers)
        }
    }

    public func updateChecklistStep(
        runID: String,
        index: Int32,
        status: Guildhall_V1_ChecklistStepStatus,
        detail: String = ""
    ) async throws -> Guildhall_V1_UpdateChecklistStepResponse {
        var req = Guildhall_V1_UpdateChecklistStepRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.runID = runID
        req.index = index
        req.status = status
        req.detail = detail
        let immutableReq = req
        return try await execute { headers in
            await signingService.updateChecklistStep(request: immutableReq, headers: headers)
        }
    }

    public func getDevinfoRemote() async throws -> Guildhall_V1_GetDevinfoRemoteResponse {
        try await execute { headers in
            await signingService.getDevinfoRemote(request: Guildhall_V1_GetDevinfoRemoteRequest(), headers: headers)
        }
    }

    public func saveDevinfoRemote(_ req: Guildhall_V1_SaveDevinfoRemoteRequest) async throws -> Guildhall_V1_SaveDevinfoRemoteResponse {
        try await execute { headers in
            await signingService.saveDevinfoRemote(request: req, headers: headers)
        }
    }

    public func testDevinfoRemote(_ req: Guildhall_V1_TestDevinfoRemoteRequest) async throws -> Guildhall_V1_TestDevinfoRemoteResponse {
        try await execute { headers in
            await signingService.testDevinfoRemote(request: req, headers: headers)
        }
    }

    // MARK: - WP-189 Storage, Archive Remote & Backup Target wrappers

    public func saveArchiveRemote(_ req: Guildhall_V1_SaveArchiveRemoteRequest) async throws -> Guildhall_V1_SaveArchiveRemoteResponse {
        try await execute { headers in
            await adminService.saveArchiveRemote(request: req, headers: headers)
        }
    }

    public func testArchiveRemote(_ req: Guildhall_V1_TestArchiveRemoteRequest) async throws -> Guildhall_V1_TestArchiveRemoteResponse {
        try await execute { headers in
            await adminService.testArchiveRemote(request: req, headers: headers)
        }
    }

    public func saveBackupTarget(_ req: Guildhall_V1_SaveBackupTargetRequest) async throws -> Guildhall_V1_SaveBackupTargetResponse {
        try await execute { headers in
            await adminService.saveBackupTarget(request: req, headers: headers)
        }
    }

    public func deleteBackupTarget(id: String, confirmName: String) async throws -> Guildhall_V1_DeleteBackupTargetResponse {
        var req = Guildhall_V1_DeleteBackupTargetRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.confirmName = confirmName
        let immutableReq = req
        return try await execute { headers in
            await adminService.deleteBackupTarget(request: immutableReq, headers: headers)
        }
    }

    public func testBackupTarget(_ req: Guildhall_V1_TestBackupTargetRequest) async throws -> Guildhall_V1_TestBackupTargetResponse {
        try await execute { headers in
            await adminService.testBackupTarget(request: req, headers: headers)
        }
    }

    public func runBackupTest(targetID: String) async throws -> Guildhall_V1_RunBackupTestResponse {
        var req = Guildhall_V1_RunBackupTestRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.targetID = targetID
        let immutableReq = req
        return try await execute { headers in
            await adminService.runBackupTest(request: immutableReq, headers: headers)
        }
    }

    public func runRestoreTest(targetID: String, setID: String? = nil) async throws -> Guildhall_V1_RunRestoreTestResponse {
        var req = Guildhall_V1_RunRestoreTestRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.targetID = targetID
        if let setID, !setID.isEmpty {
            req.setID = setID
        }
        let immutableReq = req
        return try await execute { headers in
            await adminService.runRestoreTest(request: immutableReq, headers: headers)
        }
    }

    public func runBackupNow(targetID: String = "") async throws -> Guildhall_V1_RunBackupNowResponse {
        var req = Guildhall_V1_RunBackupNowRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.targetID = targetID
        let immutableReq = req
        return try await execute { headers in
            await adminService.runBackupNow(request: immutableReq, headers: headers)
        }
    }

    // MARK: - WP-190 Build Node & WP-191 Cloud Runner wrappers

    public func getBuildNode(id: String) async throws -> Guildhall_V1_GetBuildNodeResponse {
        var req = Guildhall_V1_GetBuildNodeRequest()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await adminService.getBuildNode(request: immutableReq, headers: headers)
        }
    }

    public func deleteBuildNode(id: String, confirmName: String) async throws -> Guildhall_V1_DeleteBuildNodeResponse {
        var req = Guildhall_V1_DeleteBuildNodeRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.confirmName = confirmName
        let immutableReq = req
        return try await execute { headers in
            await adminService.deleteBuildNode(request: immutableReq, headers: headers)
        }
    }

    public func saveCloudRunner(_ req: Guildhall_V1_SaveCloudRunnerRequest) async throws -> Guildhall_V1_SaveCloudRunnerResponse {
        try await execute { headers in
            await adminService.saveCloudRunner(request: req, headers: headers)
        }
    }

    public func setCloudRunnerEnabled(id: String, enabled: Bool) async throws -> Guildhall_V1_SetCloudRunnerEnabledResponse {
        var req = Guildhall_V1_SetCloudRunnerEnabledRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.enabled = enabled
        let immutableReq = req
        return try await execute { headers in
            await adminService.setCloudRunnerEnabled(request: immutableReq, headers: headers)
        }
    }

    public func testCloudRunner(id: String) async throws -> Guildhall_V1_TestCloudRunnerResponse {
        var req = Guildhall_V1_TestCloudRunnerRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await adminService.testCloudRunner(request: immutableReq, headers: headers)
        }
    }

    public func deleteCloudRunner(id: String, confirmName: String) async throws -> Guildhall_V1_DeleteCloudRunnerResponse {
        var req = Guildhall_V1_DeleteCloudRunnerRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.confirmName = confirmName
        let immutableReq = req
        return try await execute { headers in
            await adminService.deleteCloudRunner(request: immutableReq, headers: headers)
        }
    }

    // MARK: - WP-220 TeamService, BriefService & LedgerService wrappers

    public func getTeamToday(date: String = "", departmentID: String = "") async throws -> Guildhall_V1_GetTodayResponse {
        var req = Guildhall_V1_GetTodayRequest()
        req.date = date
        req.departmentID = departmentID
        let immutableReq = req
        return try await execute { headers in
            await teamService.getToday(request: immutableReq, headers: headers)
        }
    }

    public func getTeamDrilldown(
        person: String = "",
        project: String = "",
        time: Guildhall_V1_TimeRange? = nil
    ) async throws -> Guildhall_V1_GetDrilldownResponse {
        var req = Guildhall_V1_GetDrilldownRequest()
        req.person = person
        req.project = project
        if let time { req.time = time }
        let immutableReq = req
        return try await execute { headers in
            await teamService.getDrilldown(request: immutableReq, headers: headers)
        }
    }

    public func getBrief(date: String = "") async throws -> Guildhall_V1_GetBriefResponse {
        var req = Guildhall_V1_GetBriefRequest()
        req.date = date
        let immutableReq = req
        return try await execute { headers in
            await briefService.getBrief(request: immutableReq, headers: headers)
        }
    }

    public func generateBriefNow(date: String = "") async throws -> Guildhall_V1_GenerateNowResponse {
        var req = Guildhall_V1_GenerateNowRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.date = date
        let immutableReq = req
        return try await execute { headers in
            await briefService.generateNow(request: immutableReq, headers: headers)
        }
    }

    public func getDailyUpdate(date: String = "", projectID: String = "") async throws -> Guildhall_V1_GetDailyUpdateResponse {
        var req = Guildhall_V1_GetDailyUpdateRequest()
        req.date = date
        req.projectID = projectID
        let immutableReq = req
        return try await execute { headers in
            await briefService.getDailyUpdate(request: immutableReq, headers: headers)
        }
    }

    public func confirmDailyUpdate(reportID: String, bodyMarkdown: String) async throws -> Guildhall_V1_ConfirmDailyUpdateResponse {
        var req = Guildhall_V1_ConfirmDailyUpdateRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.reportID = reportID
        req.bodyMarkdown = bodyMarkdown
        let immutableReq = req
        return try await execute { headers in
            await briefService.confirmDailyUpdate(request: immutableReq, headers: headers)
        }
    }

    public func getReport(kind: String, date: String = "", scope: String = "") async throws -> Guildhall_V1_GetReportResponse {
        var req = Guildhall_V1_GetReportRequest()
        req.kind = kind
        req.date = date
        req.scope = scope
        let immutableReq = req
        return try await execute { headers in
            await briefService.getReport(request: immutableReq, headers: headers)
        }
    }

    public func getMyLedger(time: Guildhall_V1_TimeRange? = nil) async throws -> Guildhall_V1_GetMyLedgerResponse {
        var req = Guildhall_V1_GetMyLedgerRequest()
        if let time { req.time = time }
        let immutableReq = req
        return try await execute { headers in
            await ledgerService.getMyLedger(request: immutableReq, headers: headers)
        }
    }

    public func getTeamLedger(
        time: Guildhall_V1_TimeRange? = nil,
        projectID: String = "",
        departmentID: String = ""
    ) async throws -> Guildhall_V1_GetTeamLedgerResponse {
        var req = Guildhall_V1_GetTeamLedgerRequest()
        if let time { req.time = time }
        req.projectID = projectID
        req.departmentID = departmentID
        let immutableReq = req
        return try await execute { headers in
            await ledgerService.getTeamLedger(request: immutableReq, headers: headers)
        }
    }

    public func exportLedger(time: Guildhall_V1_TimeRange? = nil) async throws -> Guildhall_V1_ExportLedgerResponse {
        var req = Guildhall_V1_ExportLedgerRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        if let time { req.time = time }
        let immutableReq = req
        return try await execute { headers in
            await ledgerService.exportLedger(request: immutableReq, headers: headers)
        }
    }

    // MARK: - WP-305 AutomationService, LibraryService & ArchiveService wrappers

    public func listAutomations(
        projectID: String = "",
        states: [Guildhall_V1_AutomationState] = [],
        pageToken: String = ""
    ) async throws -> Guildhall_V1_ListAutomationsResponse {
        var req = Guildhall_V1_ListAutomationsRequest()
        req.projectID = projectID
        req.state = states
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await automationService.listAutomations(request: immutableReq, headers: headers)
        }
    }

    public func getAutomation(id: String) async throws -> Guildhall_V1_GetAutomationResponse {
        var req = Guildhall_V1_GetAutomationRequest()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await automationService.getAutomation(request: immutableReq, headers: headers)
        }
    }

    public func saveAutomationDraft(_ req: Guildhall_V1_SaveDraftRequest) async throws -> Guildhall_V1_SaveDraftResponse {
        try await execute { headers in
            await automationService.saveDraft(request: req, headers: headers)
        }
    }

    public func testRunAutomation(id: String) async throws -> Guildhall_V1_TestRunResponse {
        var req = Guildhall_V1_TestRunRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await automationService.testRun(request: immutableReq, headers: headers)
        }
    }

    public func publishAutomation(id: String, expectedVersion: Int64) async throws -> Guildhall_V1_PublishResponse {
        var req = Guildhall_V1_PublishRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        req.expectedVersion = expectedVersion
        let immutableReq = req
        return try await execute { headers in
            await automationService.publish(request: immutableReq, headers: headers)
        }
    }

    public func pauseAutomation(id: String) async throws -> Guildhall_V1_PauseResponse {
        var req = Guildhall_V1_PauseRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await automationService.pause(request: immutableReq, headers: headers)
        }
    }

    public func resumeAutomation(id: String) async throws -> Guildhall_V1_ResumeResponse {
        var req = Guildhall_V1_ResumeRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.id = id
        let immutableReq = req
        return try await execute { headers in
            await automationService.resume(request: immutableReq, headers: headers)
        }
    }

    public func listAutomationTemplates() async throws -> Guildhall_V1_ListTemplatesResponse {
        try await execute { headers in
            await automationService.listTemplates(request: Guildhall_V1_ListTemplatesRequest(), headers: headers)
        }
    }

    public func listAutomationRuns(
        automationID: String,
        pageToken: String = ""
    ) async throws -> Guildhall_V1_AutomationServiceListRunsResponse {
        var req = Guildhall_V1_AutomationServiceListRunsRequest()
        req.automationID = automationID
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await automationService.listRuns(request: immutableReq, headers: headers)
        }
    }

    public func listLibraryAgents(projectID: String = "") async throws -> Guildhall_V1_ListAgentsResponse {
        var req = Guildhall_V1_ListAgentsRequest()
        req.projectID = projectID
        let immutableReq = req
        return try await execute { headers in
            await libraryService.listAgents(request: immutableReq, headers: headers)
        }
    }

    public func listLibrarySkills(projectID: String = "") async throws -> Guildhall_V1_ListSkillsResponse {
        var req = Guildhall_V1_ListSkillsRequest()
        req.projectID = projectID
        let immutableReq = req
        return try await execute { headers in
            await libraryService.listSkills(request: immutableReq, headers: headers)
        }
    }

    public func listLibraryPrompts(
        projectID: String = "",
        query: String = "",
        pageToken: String = ""
    ) async throws -> Guildhall_V1_ListPromptsResponse {
        var req = Guildhall_V1_ListPromptsRequest()
        req.projectID = projectID
        req.query = query
        req.pageToken = pageToken
        let immutableReq = req
        return try await execute { headers in
            await libraryService.listPrompts(request: immutableReq, headers: headers)
        }
    }

    public func getPromptStats(promptItemID: String) async throws -> Guildhall_V1_GetPromptStatsResponse {
        var req = Guildhall_V1_GetPromptStatsRequest()
        req.promptItemID = promptItemID
        let immutableReq = req
        return try await execute { headers in
            await libraryService.getPromptStats(request: immutableReq, headers: headers)
        }
    }

    public func listStages(projectID: String) async throws -> Guildhall_V1_ListStagesResponse {
        var req = Guildhall_V1_ListStagesRequest()
        req.projectID = projectID
        let immutableReq = req
        return try await execute { headers in
            await archiveService.listStages(request: immutableReq, headers: headers)
        }
    }

    public func getStage(projectID: String, stage: String) async throws -> Guildhall_V1_GetStageResponse {
        var req = Guildhall_V1_GetStageRequest()
        req.projectID = projectID
        req.stage = stage
        let immutableReq = req
        return try await execute { headers in
            await archiveService.getStage(request: immutableReq, headers: headers)
        }
    }

    public func uploadStageDocument(
        projectID: String,
        stage: String,
        name: String,
        blobSHA256: String
    ) async throws -> Guildhall_V1_UploadDocumentResponse {
        var req = Guildhall_V1_UploadDocumentRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.projectID = projectID
        req.stage = stage
        req.name = name
        req.blobSha256 = blobSHA256
        let immutableReq = req
        return try await execute { headers in
            await archiveService.uploadDocument(request: immutableReq, headers: headers)
        }
    }

    public func waiveStageDocument(documentID: String, reason: String) async throws -> Guildhall_V1_WaiveDocumentResponse {
        var req = Guildhall_V1_WaiveDocumentRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.documentID = documentID
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await archiveService.waiveDocument(request: immutableReq, headers: headers)
        }
    }

    public func closeStage(projectID: String, stage: String) async throws -> Guildhall_V1_CloseStageResponse {
        var req = Guildhall_V1_CloseStageRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.projectID = projectID
        req.stage = stage
        let immutableReq = req
        return try await execute { headers in
            await archiveService.closeStage(request: immutableReq, headers: headers)
        }
    }

    public func reopenStage(projectID: String, stage: String, reason: String) async throws -> Guildhall_V1_ReopenStageResponse {
        var req = Guildhall_V1_ReopenStageRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.projectID = projectID
        req.stage = stage
        req.reason = reason
        let immutableReq = req
        return try await execute { headers in
            await archiveService.reopenStage(request: immutableReq, headers: headers)
        }
    }

    public func getStageSnapshot(snapshotID: String) async throws -> Guildhall_V1_ArchiveServiceGetSnapshotResponse {
        var req = Guildhall_V1_ArchiveServiceGetSnapshotRequest()
        req.snapshotID = snapshotID
        let immutableReq = req
        return try await execute { headers in
            await archiveService.getSnapshot(request: immutableReq, headers: headers)
        }
    }

    public func exportStageToFeishuDoc(projectID: String, stage: String) async throws -> Guildhall_V1_ExportToFeishuDocResponse {
        var req = Guildhall_V1_ExportToFeishuDocRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.projectID = projectID
        req.stage = stage
        let immutableReq = req
        return try await execute { headers in
            await archiveService.exportToFeishuDoc(request: immutableReq, headers: headers)
        }
    }

    // MARK: - WP-320 Wall Pairing, Management & Snapshot wrappers

    public func pairWall(
        _ req: Guildhall_V1_PairWallRequest,
        extraHeaders: Connect.Headers = [:]
    ) async throws -> Guildhall_V1_PairWallResponse {
        try await execute(extraHeaders: extraHeaders) { headers in
            await authService.pairWall(request: req, headers: headers)
        }
    }

    public func updateWall(_ req: Guildhall_V1_UpdateWallRequest) async throws -> Guildhall_V1_UpdateWallResponse {
        try await execute { headers in
            await adminService.updateWall(request: req, headers: headers)
        }
    }

    public func revokeWall(wallID: String) async throws -> Guildhall_V1_RevokeWallResponse {
        var req = Guildhall_V1_RevokeWallRequest()
        req.idempotencyKey = GuildUUIDv7.generate()
        req.wallID = wallID
        let immutableReq = req
        return try await execute { headers in
            await adminService.revokeWall(request: immutableReq, headers: headers)
        }
    }

    public func getWallSnapshot(wallToken: String? = nil) async throws -> Guildhall_V1_WallServiceGetSnapshotResponse {
        var extra: Connect.Headers = [:]
        let useAuth = (wallToken == nil)
        if let wallToken, !wallToken.isEmpty {
            extra["authorization"] = ["Bearer \(wallToken)"]
        }
        return try await execute(authenticated: useAuth, extraHeaders: extra) { headers in
            await wallService.getSnapshot(request: Guildhall_V1_WallServiceGetSnapshotRequest(), headers: headers)
        }
    }

    /// Fetches `/dev/info` from a running local `tools/fakehub` instance (ADR 0115).
    public static func fetchFakeHubDevInfo(hubBaseURL: URL, session: URLSession = .shared) async throws -> FakeHubDevInfo {
        let infoURL = hubBaseURL.appendingPathComponent("dev/info")
        let (data, response) = try await session.data(from: infoURL)
        guard let http = response as? HTTPURLResponse, (200..<300).contains(http.statusCode) else {
            throw GuildError(code: .unavailable, reason: .backendDown, message: "fakehub /dev/info unavailable")
        }
        return try JSONDecoder().decode(FakeHubDevInfo.self, from: data)
    }
}
