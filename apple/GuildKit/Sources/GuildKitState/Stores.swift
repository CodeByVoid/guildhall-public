// GuildKitState — @Observable @MainActor topic stores and top-level AppStore coordinator.
// Spec: Dev Plan §2.7, §7.3, §7.13, §7.16; Master Plan 15.9, C2.

import Foundation
import GuildKitCore
import GuildKitNet
import Observation

/// Global header hub status store (Dev Plan §2.7, §7.13).
/// Combines `HubStatus` stream frames with `StreamConnectionState`, synthesizing
/// `DEGRADED_KIND_HUB_UNREACHABLE` once disconnected for > 10 seconds, and computes local
/// window countdowns corrected by `Welcome.server_time`.
@Observable
@MainActor
public final class HubStatusStore {
    public static let unreachableThresholdMs: Int64 = 10_000
    public static let preWindowBannerLeadMs: Int64 = 30 * 60 * 1_000

    public private(set) var hubState: HubState = HubState()
    public private(set) var connectionState: StreamConnectionState = .disconnected
    public let clock: ServerOffsetClock

    public init(clock: ServerOffsetClock = ServerOffsetClock()) {
        self.clock = clock
    }

    public func apply(_ state: HubState) {
        self.hubState = state
    }

    public func updateConnectionState(_ state: StreamConnectionState) {
        self.connectionState = state
    }

    /// Returns whether the stream has been unreachable for more than 10 seconds (§2.4, §7.13).
    public func isUnreachableExceeded(nowMs: Int64? = nil) -> Bool {
        guard case .reconnecting(_, let sinceMs) = connectionState else {
            return false
        }
        let now = nowMs ?? clock.nowMs()
        return (now - sinceMs) >= Self.unreachableThresholdMs
    }

    /// Effective header indicator combining server `HubStatus` with local `hub_unreachable` detection.
    public func effectiveHeaderIndicator(nowMs: Int64? = nil) -> HeaderIndicatorState {
        var status = hubState.status ?? HubStatusState()
        if isUnreachableExceeded(nowMs: nowMs) {
            let unreachableKind = Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName
            if !status.degraded.contains(where: { $0.kind == unreachableKind }) {
                let since: Int64
                if case .reconnecting(_, let s) = connectionState { since = s } else { since = nowMs ?? clock.nowMs() }
                status.degraded.append(DegradedReasonState(kind: unreachableKind, since: since))
            }
        }
        return HubReducer.deriveHeaderIndicator(status)
    }

    /// Computes remaining seconds until window start (if upcoming) or window end (if active).
    public func windowCountdownSeconds(nowMs: Int64? = nil) -> Int64? {
        guard let window = hubState.status?.window else { return nil }
        let now = nowMs ?? clock.nowMs()
        let target: Int64? = window.active ? window.nextEndAt : window.nextStartAt
        guard let target else { return nil }
        return max(0, (target - now) / 1000)
    }

    /// Dev Plan §2.7: show window banner 30 minutes before start or during window,
    /// ONLY when `affects_me` contains `window_active`.
    public func shouldShowWindowBanner(nowMs: Int64? = nil) -> Bool {
        guard let status = hubState.status, let window = status.window, window.enabled && window.effective else {
            return false
        }
        let windowKind = Guildhall_V1_DegradedKind.windowActive.protoEnumName
        guard status.affectsMe.contains(windowKind) else {
            return false
        }
        if window.active {
            return true
        }
        guard let nextStart = window.nextStartAt else { return false }
        let now = nowMs ?? clock.nowMs()
        let remaining = nextStart - now
        return remaining >= 0 && remaining <= Self.preWindowBannerLeadMs
    }

    public var isHubReachable: Bool {
        if case .connected = connectionState { return true }
        return false
    }
}

/// V6 Privacy notice gate store (Dev Plan §2.7, §7.3, §7.16).
@Observable
@MainActor
public final class PrivacyStore {
    public private(set) var privacy: PrivacyRecord?
    public private(set) var notice: Guildhall_V1_PrivacyNotice?
    public private(set) var contactAdminName: String = ""
    public private(set) var isLoading = false
    public private(set) var isSubmitting = false
    public private(set) var errorMessage: String?

    public init() {}

    public var needsAcknowledgement: Bool {
        privacy?.needsAck ?? false
    }

    public func update(privacy: PrivacyRecord?) {
        self.privacy = privacy
    }

    public func applyNoticeResponse(_ resp: Guildhall_V1_GetPrivacyNoticeResponse) {
        if resp.hasNotice {
            self.notice = resp.notice
        }
        self.contactAdminName = resp.contactAdminName
    }

    public func loadNotice(rpc: RPCClient) async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let resp = try await rpc.getPrivacyNotice()
            applyNoticeResponse(resp)
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    public func acknowledge(
        rpc: RPCClient,
        clientKind: String = "macos",
        deviceID: String = ""
    ) async -> Bool {
        guard let version = privacy?.currentVersion ?? notice?.version else { return false }
        isSubmitting = true
        errorMessage = nil
        defer { isSubmitting = false }
        do {
            let resp = try await rpc.ackPrivacyNotice(version: version, client: clientKind, deviceID: deviceID)
            if resp.hasPrivacy {
                self.privacy = .from(resp.privacy)
            } else {
                self.privacy = PrivacyRecord(currentVersion: version, ackedVersion: version, needsAck: false)
            }
            return true
        } catch {
            self.errorMessage = error.localizedDescription
            return false
        }
    }
}

/// Project list & per-project threads store (P03).
@Observable
@MainActor
public final class ProjectStore {
    public private(set) var projects: [ProjectRecord] = []
    public var selectedProjectID: String?
    public private(set) var threadsByProject: [String: [ThreadRecord]] = [:]
    public private(set) var backlogByProject: [String: [BacklogItemRecord]] = [:]
    public private(set) var projectStates: [String: ProjectState] = [:]
    public private(set) var isLoading = false
    public private(set) var errorMessage: String?

    public init() {}

    public var selectedProject: ProjectRecord? {
        guard let id = selectedProjectID else { return projects.first }
        return projects.first { $0.id == id }
    }

    public var selectedProjectThreads: [ThreadRecord] {
        guard let id = selectedProject?.id else { return [] }
        if let live = projectStates[StreamTopic.project(id)], live.base.hasSnapshot {
            return live.threads
        }
        return threadsByProject[id] ?? []
    }

    public func apply(_ state: ProjectState) {
        projectStates[state.base.topic] = state
        if let p = state.project {
            if let idx = projects.firstIndex(where: { $0.id == p.id }) {
                projects[idx] = p
            } else {
                projects.append(p)
            }
            threadsByProject[p.id] = state.threads
            backlogByProject[p.id] = state.backlog
        }
    }

    /// Returns live backlog items for `projectID` (preferring live `project:<id>` stream state when present).
    public func backlogItems(for projectID: String) -> [BacklogItemRecord] {
        if let live = projectStates[StreamTopic.project(projectID)], live.base.hasSnapshot {
            return live.backlog
        }
        return backlogByProject[projectID] ?? []
    }

    /// Returns all cached/streamed backlog items across all loaded projects.
    public var allBacklogItems: [BacklogItemRecord] {
        var byID: [String: BacklogItemRecord] = [:]
        for (_, items) in backlogByProject {
            for item in items { byID[item.id] = item }
        }
        for (_, pState) in projectStates where pState.base.hasSnapshot {
            for item in pState.backlog { byID[item.id] = item }
        }
        return byID.values.sorted { lhs, rhs in
            if lhs.updatedAt != rhs.updatedAt { return lhs.updatedAt > rhs.updatedAt }
            return lhs.id < rhs.id
        }
    }

    /// Replaces the cached backlog list for `projectID` (e.g., after `BacklogService.ListItems`).
    public func replaceBacklog(_ items: [BacklogItemRecord], for projectID: String) {
        backlogByProject[projectID] = items
        let topic = StreamTopic.project(projectID)
        if var live = projectStates[topic] {
            live.backlog = items
            projectStates[topic] = live
        }
    }

    /// Upserts one backlog item into local & live project state (e.g., after create/update/move/resolve).
    public func upsertBacklogItem(_ item: BacklogItemRecord) {
        let projectID = item.projectID
        guard !projectID.isEmpty else { return }
        var list = backlogByProject[projectID] ?? []
        if let idx = list.firstIndex(where: { $0.id == item.id }) {
            list[idx] = item
        } else {
            list.append(item)
        }
        backlogByProject[projectID] = list

        let topic = StreamTopic.project(projectID)
        if var live = projectStates[topic] {
            if let idx = live.backlog.firstIndex(where: { $0.id == item.id }) {
                live.backlog[idx] = item
            } else {
                live.backlog.append(item)
            }
            projectStates[topic] = live
        }
    }

    public func loadProjects(rpc: RPCClient) async {
        isLoading = true
        errorMessage = nil
        defer { isLoading = false }
        do {
            let resp = try await rpc.listProjects()
            self.projects = resp.projects.map(ProjectRecord.from)
            if selectedProjectID == nil {
                selectedProjectID = self.projects.first?.id
            }
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    public func loadThreads(projectID: String, rpc: RPCClient) async {
        do {
            let resp = try await rpc.listThreads(projectID: projectID)
            self.threadsByProject[projectID] = resp.threads.map(ThreadRecord.from)
        } catch {
            self.errorMessage = error.localizedDescription
        }
    }

    /// Upserts a single thread into the project's local thread list (e.g., immediately after P06 CreateThread).
    public func upsertThread(_ thread: ThreadRecord) {
        guard !thread.projectID.isEmpty else { return }
        var list = threadsByProject[thread.projectID] ?? []
        if let idx = list.firstIndex(where: { $0.id == thread.id }) {
            list[idx] = thread
        } else {
            list.insert(thread, at: 0)
        }
        threadsByProject[thread.projectID] = list

        let topic = StreamTopic.project(thread.projectID)
        if var live = projectStates[topic] {
            if let idx = live.threads.firstIndex(where: { $0.id == thread.id }) {
                live.threads[idx] = thread
            } else {
                live.threads.insert(thread, at: 0)
            }
            projectStates[topic] = live
        }
    }

    /// Seeds or updates the project list directly (e.g. from unit tests or refreshed snapshots).
    public func replaceProjects(_ list: [ProjectRecord]) {
        self.projects = list
        if selectedProjectID == nil {
            selectedProjectID = list.first?.id
        }
    }
}

/// Active thread live-streaming store (P05).
/// Supports multi-window observation via `statesByThreadID` while keeping `state` synced with `activeThreadID`.
@Observable
@MainActor
public final class ThreadStore {
    public private(set) var activeThreadID: String?
    public private(set) var state: ThreadState = ThreadState()
    public private(set) var statesByThreadID: [String: ThreadState] = [:]
    public private(set) var isLoading = false
    public private(set) var errorMessage: String?

    public init() {}

    public func select(threadID: String) {
        if activeThreadID != threadID {
            activeThreadID = threadID
            state = statesByThreadID[threadID] ?? ThreadState(topic: StreamTopic.thread(threadID))
            errorMessage = nil
        }
    }

    public func state(for threadID: String) -> ThreadState {
        if let existing = statesByThreadID[threadID] {
            return existing
        }
        if activeThreadID == threadID {
            return state
        }
        return ThreadState(topic: StreamTopic.thread(threadID))
    }

    public func apply(_ newState: ThreadState) {
        let topic = newState.base.topic
        if topic.hasPrefix("thread:") {
            let threadID = String(topic.dropFirst("thread:".count))
            statesByThreadID[threadID] = newState
        }
        if let active = activeThreadID, topic == StreamTopic.thread(active) {
            state = newState
            isLoading = false
        }
    }

    public var messages: [MessageRecord] { state.messages }
    public var streamingItems: [StreamingTextState] { state.streamingItems }
    public var plan: [PlanStepState] { state.plan }
    public var tools: [AgentToolState] { state.tools }
    public var runningTurn: TurnRecord? { state.runningTurn }
    public var lastTurn: TurnRecord? { state.lastTurn }
    public var waiting: TurnWaitingState? { state.waiting }
    public var interrupted: InterruptedState? { state.interrupted }
    public var queued: [MessageRecord] { state.queued }
    public var jobs: [BuildJobRecord] { state.jobs }
}

/// Inbox / `me` topic store.
@Observable
@MainActor
public final class InboxStore {
    public private(set) var state: MeState = MeState()
    public init() {}
    public func apply(_ newState: MeState) { self.state = newState }

    /// Upserts a thread into `state.myThreads` (e.g., immediately after P06 CreateThread).
    public func upsertMyThread(_ thread: ThreadRecord) {
        var next = state
        if let idx = next.myThreads.firstIndex(where: { $0.id == thread.id }) {
            next.myThreads[idx] = thread
        } else {
            next.myThreads.insert(thread, at: 0)
        }
        self.state = next
    }

    /// Marks specific notification IDs as read in local reactive state and recomputes unread count.
    public func markNotificationsRead(ids: Set<String>) {
        guard !ids.isEmpty else { return }
        let readState = Guildhall_V1_NotificationState.read.protoEnumName
        let unreadState = Guildhall_V1_NotificationState.unread.protoEnumName
        var next = state
        for idx in next.notifications.indices where ids.contains(next.notifications[idx].id) {
            next.notifications[idx].state = readState
        }
        next.unread = Int32(next.notifications.filter { $0.state == unreadState }.count)
        self.state = next
    }

    /// Marks every notification read in local reactive state.
    public func markAllNotificationsRead() {
        let readState = Guildhall_V1_NotificationState.read.protoEnumName
        var next = state
        for idx in next.notifications.indices {
            next.notifications[idx].state = readState
        }
        next.unread = 0
        self.state = next
    }

    /// Replaces the notification list in local reactive state (e.g., after `NotificationService.List`).
    public func replaceNotifications(_ items: [NotificationRecord], unread: Int32? = nil) {
        let unreadState = Guildhall_V1_NotificationState.unread.protoEnumName
        var next = state
        next.notifications = items
        next.unread = unread ?? Int32(items.filter { $0.state == unreadState }.count)
        self.state = next
    }

    /// Upserts a release sign-off card in local reactive state.
    public func upsertSignOff(_ record: SignOffRequestRecord) {
        var next = state
        if let idx = next.signoffCards.firstIndex(where: { $0.requestID == record.requestID }) {
            next.signoffCards[idx] = record
        } else {
            next.signoffCards.insert(record, at: 0)
        }
        self.state = next
    }

    /// Updates the pending V6 ownership transfer in local reactive state.
    public func updatePendingTransfer(_ transfer: OwnershipTransferRecord?) {
        var next = state
        next.pendingTransfer = transfer
        self.state = next
    }
}

/// Build queue (`buildq` topic) store.
@Observable
@MainActor
public final class BuildQueueStore {
    public private(set) var state: BuildqState = BuildqState()
    public init() {}
    public func apply(_ newState: BuildqState) { self.state = newState }
}

/// Live build job log & lifecycle (`job:<id>` topic) store (P08 Build workspace).
@Observable
@MainActor
public final class JobStore {
    public private(set) var activeJobID: String?
    public private(set) var statesByJobID: [String: JobState] = [:]
    private var historicalLogsByJobID: [String: (offset: Int64, data: Data)] = [:]

    public init() {}

    public func select(jobID: String) {
        activeJobID = jobID
    }

    public func state(for jobID: String) -> JobState {
        statesByJobID[jobID] ?? JobState(topic: StreamTopic.job(jobID))
    }

    public func apply(_ newState: JobState) {
        let topic = newState.base.topic
        if topic.hasPrefix("job:") {
            let jobID = String(topic.dropFirst("job:".count))
            statesByJobID[jobID] = newState
        } else if let jobID = newState.job?.id, !jobID.isEmpty {
            statesByJobID[jobID] = newState
        }
    }

    /// Merges an earlier byte range fetched via `BuildService.GetJobLog` before or overlapping the live stream tail.
    public func mergeHistoricalLog(jobID: String, offset: Int64, data: Data) {
        guard !data.isEmpty else { return }
        if let existing = historicalLogsByJobID[jobID] {
            if offset < existing.offset {
                let gapOrOverlap = existing.offset - offset
                if gapOrOverlap >= Int64(data.count) {
                    var combined = data
                    combined.append(existing.data)
                    historicalLogsByJobID[jobID] = (offset, combined)
                } else {
                    var combined = Data(data.prefix(Int(gapOrOverlap)))
                    combined.append(existing.data)
                    historicalLogsByJobID[jobID] = (offset, combined)
                }
            } else {
                let existingEnd = existing.offset + Int64(existing.data.count)
                if offset >= existingEnd {
                    var combined = existing.data
                    combined.append(data)
                    historicalLogsByJobID[jobID] = (existing.offset, combined)
                } else {
                    let overlap = existingEnd - offset
                    if overlap < Int64(data.count) {
                        var combined = existing.data
                        combined.append(data.dropFirst(Int(overlap)))
                        historicalLogsByJobID[jobID] = (existing.offset, combined)
                    }
                }
            }
        } else {
            historicalLogsByJobID[jobID] = (offset, data)
        }
    }

    /// Returns the lowest byte offset currently held in memory for `jobID` (0 if complete from start).
    public func earliestLoadedOffset(for jobID: String) -> Int64 {
        let streamState = statesByJobID[jobID]
        let hist = historicalLogsByJobID[jobID]
        switch (hist?.offset, streamState?.logOffset) {
        case (let h?, let s?): return min(h, s)
        case (let h?, nil): return h
        case (nil, let s?): return s
        case (nil, nil): return 0
        }
    }

    /// Returns combined UTF-8 log text (historical `GetJobLog` prefix + live `job:<id>` tail) without overlapping duplicates.
    public func combinedLogText(for jobID: String) -> String {
        let streamState = statesByJobID[jobID]
        let streamData = streamState.flatMap { Data(base64Encoded: $0.logTailBase64) } ?? Data()
        let streamOffset = streamState?.logOffset ?? 0

        guard let hist = historicalLogsByJobID[jobID], !hist.data.isEmpty else {
            return String(decoding: streamData, as: UTF8.self)
        }
        guard !streamData.isEmpty else {
            return String(decoding: hist.data, as: UTF8.self)
        }

        let histEnd = hist.offset + Int64(hist.data.count)
        if histEnd <= streamOffset {
            var out = hist.data
            out.append(streamData)
            return String(decoding: out, as: UTF8.self)
        }
        let overlap = histEnd - streamOffset
        if overlap < Int64(streamData.count) {
            var out = hist.data
            out.append(streamData.dropFirst(Int(overlap)))
            return String(decoding: out, as: UTF8.self)
        }
        return String(decoding: hist.data, as: UTF8.self)
    }

    public func clearLog(for jobID: String) {
        historicalLogsByJobID.removeValue(forKey: jobID)
    }
}

/// Team dashboard (`team` topic) store.
@Observable
@MainActor
public final class TeamStore {
    public private(set) var state: TeamState = TeamState()
    public init() {}
    public func apply(_ newState: TeamState) { self.state = newState }
}

/// Signing (`signing` topic) store.
@Observable
@MainActor
public final class SigningStore {
    public private(set) var state: SigningState = SigningState()
    public init() {}
    public func apply(_ newState: SigningState) { self.state = newState }
}

/// Wall (`wall` topic) store.
@Observable
@MainActor
public final class WallStore {
    public private(set) var state: WallState = WallState()
    public init() {}
    public func apply(_ newState: WallState) { self.state = newState }
}

/// Top-level application state coordinator binding `AuthClient`, `RPCClient`, `StreamClient`,
/// `ReducerActor`, and every `@Observable` topic store (Dev Plan §2.7, §7.3).
@Observable
@MainActor
public final class AppStore {
    public var hubURLString: String
    public var languageCode: String = "en"
    public private(set) var isSignedIn = false
    public private(set) var currentMember: MemberRecord?
    public private(set) var isOwner = false
    public private(set) var effectiveRoleNames: Set<String> = []
    public private(set) var capabilities: Set<String> = []
    public private(set) var topicRefCounts: [String: Int] = [:]
    public private(set) var authError: String?
    public private(set) var isAuthenticating = false
    /// Live V6 privacy & diagnostics settings synchronized via `GetMe`, `SettingsService`, and `setting.changed` events.
    public var promptRetentionDays: Int32 = 180
    public var activeTimeEnabled: Bool = true
    public var crashReportsMemberEnabled: Bool = true
    public var crashReportsAdminEnabled: Bool = true
    public var diagnosticsRetentionDays: Int32 = 90
    public var clock24h: Bool = true

    public let clock: ServerOffsetClock
    public let hubStatusStore: HubStatusStore
    public let privacyStore: PrivacyStore
    public let projectStore: ProjectStore
    public let threadStore: ThreadStore
    public let inboxStore: InboxStore
    public let buildQueueStore: BuildQueueStore
    public let jobStore: JobStore
    public let teamStore: TeamStore
    public let signingStore: SigningStore
    public let wallStore: WallStore

    private let tokenStore: any TokenStore
    private let webAuthPresenter: (any WebAuthSessionPresenter)?
    private let transport: any WebSocketTransport
    public private(set) var authClient: AuthClient?
    public private(set) var rpcClient: RPCClient?
    public private(set) var streamClient: StreamClient?
    public private(set) var reducerActor: ReducerActor?

    public init(
        hubURLString: String = "http://127.0.0.1:8480",
        tokenStore: any TokenStore = InMemoryTokenStore(),
        webAuthPresenter: (any WebAuthSessionPresenter)? = nil,
        transport: any WebSocketTransport = URLSessionWebSocketTransport(),
        clock: ServerOffsetClock = ServerOffsetClock()
    ) {
        self.hubURLString = hubURLString
        self.tokenStore = tokenStore
        self.webAuthPresenter = webAuthPresenter
        self.transport = transport
        self.clock = clock
        self.hubStatusStore = HubStatusStore(clock: clock)
        self.privacyStore = PrivacyStore()
        self.projectStore = ProjectStore()
        self.threadStore = ThreadStore()
        self.inboxStore = InboxStore()
        self.buildQueueStore = BuildQueueStore()
        self.jobStore = JobStore()
        self.teamStore = TeamStore()
        self.signingStore = SigningStore()
        self.wallStore = WallStore()
    }

    /// Sign in using a fakehub `/dev/info` role (`owner`, `dev`, `member`) — ideal for P01 spike.
    public func signInWithFakeHub(role: String = "owner") async {
        guard let url = URL(string: hubURLString) else {
            authError = "Invalid hub URL"
            return
        }
        isAuthenticating = true
        authError = nil
        defer { isAuthenticating = false }
        do {
            let info = try await RPCClient.fetchFakeHubDevInfo(hubBaseURL: url)
            guard let token = info.tokens[role], let deviceID = info.deviceIDs[role] else {
                authError = "Role \(role) not found in fakehub /dev/info"
                return
            }
            try await connectWithToken(hubURL: url, accessToken: token, deviceID: deviceID, defaultThreadID: info.threadID)
        } catch {
            authError = error.localizedDescription
        }
    }

    /// Sign in with an explicit access token and device ID (dev-token mode on P01).
    public func signInWithDevToken(accessToken: String, deviceID: String) async {
        guard let url = URL(string: hubURLString) else {
            authError = "Invalid hub URL"
            return
        }
        isAuthenticating = true
        authError = nil
        defer { isAuthenticating = false }
        do {
            try await connectWithToken(hubURL: url, accessToken: accessToken, deviceID: deviceID, defaultThreadID: nil)
        } catch {
            authError = error.localizedDescription
        }
    }

    /// Sign in with Feishu OAuth PKCE S256 via `ASWebAuthenticationSession` (Dev Plan §2.2).
    public func signInWithFeishu() async {
        guard let url = URL(string: hubURLString) else {
            authError = "Invalid hub URL"
            return
        }
        isAuthenticating = true
        authError = nil
        defer { isAuthenticating = false }
        do {
            let auth = AuthClient(hubBaseURL: url.absoluteString, tokenStore: tokenStore, presenter: webAuthPresenter)
            let rpc = RPCClient(hubBaseURL: url, authClient: auth, languageProvider: { [languageCode] in languageCode })
            var devInfo = Guildhall_V1_DeviceInfo()
            devInfo.deviceID = await auth.deviceID()
            devInfo.clientKind = GuildPlatformDevice.clientKind
            devInfo.appVersion = "0.1.0"
            devInfo.deviceName = GuildPlatformDevice.deviceName
            devInfo.language = languageCode

            let result = try await auth.signInWithFeishu(rpc: rpc, deviceInfo: devInfo)
            self.authClient = auth
            self.rpcClient = rpc
            if let priv = result.privacy {
                self.privacyStore.update(privacy: .from(priv))
            }
            if let me = try? await rpc.getMe() {
                self.applyGetMeResponse(me)
            }
            self.isSignedIn = true
            await startStream(hubURL: url, auth: auth)
            await postSignInBootstrap(rpc: rpc, defaultThreadID: nil)
        } catch {
            authError = error.localizedDescription
        }
    }

    public func acknowledgePrivacyAndContinue() async {
        guard let rpc = rpcClient else { return }
        let devID = await authClient?.deviceID() ?? ""
        if await privacyStore.acknowledge(rpc: rpc, clientKind: "macos", deviceID: devID) {
            await loadWorkspaceData(rpc: rpc, defaultThreadID: nil)
        }
    }

    /// Reference-counted topic subscription for multi-window shared-WebSocket clients (CR1).
    /// Subscribes on the single `StreamClient` only when reference count transitions `0 -> 1`.
    public func subscribeRetained(topic: String, fromSeq: Int64 = 0) async {
        let next = (topicRefCounts[topic] ?? 0) + 1
        topicRefCounts[topic] = next
        guard next == 1 else { return }
        guard !privacyStore.needsAcknowledgement || topic == StreamTopic.me else { return }
        await streamClient?.subscribe(topic: topic, fromSeq: fromSeq)
    }

    /// Releases one window's reference to `topic`; unsubscribes on the single `StreamClient`
    /// only when the last viewer closes (`1 -> 0`).
    public func unsubscribeRetained(topic: String) async {
        guard let current = topicRefCounts[topic], current > 0 else { return }
        let next = current - 1
        if next == 0 {
            topicRefCounts.removeValue(forKey: topic)
            await streamClient?.unsubscribe(topic: topic)
        } else {
            topicRefCounts[topic] = next
        }
    }

    /// Re-checks `MeService.GetMe` and loads the latest privacy notice if a newer version was published (§7.16).
    public func refreshPrivacyNoticeIfNeeded() async {
        guard isSignedIn, let rpc = rpcClient else { return }
        if let me = try? await rpc.getMe() {
            applyGetMeResponse(me)
        }
        if privacyStore.needsAcknowledgement {
            await privacyStore.loadNotice(rpc: rpc)
        }
    }

    /// Applies an updated privacy state directly (used for stream events and deterministic tests).
    public func applyPrivacyState(_ privacy: PrivacyRecord) {
        privacyStore.update(privacy: privacy)
    }

    /// Updates the signed-in member's focus hold deadline in local reactive state (`nil` or `<= 0` clears).
    public func updateFocusUntil(_ focusUntilMs: Int64?) {
        let normalized: Int64? = (focusUntilMs ?? 0) > 0 ? focusUntilMs : nil
        currentMember?.focusUntil = normalized
        var nextMe = inboxStore.state
        if nextMe.member != nil {
            nextMe.member?.focusUntil = normalized
            inboxStore.apply(nextMe)
        }
    }

    /// Applies a `GetMeResponse` into member, roles, capabilities, and privacy state.
    public func applyGetMeResponse(_ meResp: Guildhall_V1_GetMeResponse) {
        if meResp.hasMember {
            self.currentMember = .from(meResp.member)
        }
        self.isOwner = meResp.isOwner || (self.currentMember?.isOwner ?? false)
        var roleSet = Set<String>()
        for r in meResp.roles {
            roleSet.insert(r.role.protoEnumName)
        }
        if let memberRoles = self.currentMember?.roles {
            for g in memberRoles {
                roleSet.insert(g.role)
            }
        }
        if self.isOwner {
            roleSet.insert(Guildhall_V1_Role.superAdmin.protoEnumName)
        }
        self.effectiveRoleNames = roleSet
        if !meResp.capabilities.isEmpty {
            self.capabilities = Set(meResp.capabilities)
        }
        if meResp.hasPrivacy {
            self.privacyStore.update(privacy: .from(meResp.privacy))
        }
        self.crashReportsMemberEnabled = meResp.crashReports
        self.crashReportsAdminEnabled = meResp.crashReportsAdminEnabled
        self.clock24h = meResp.clock24H
    }

    /// Applies a live `setting.changed` key/value pair into reactive `AppStore` properties (< 2 s UI updates, WP-185/WP-186).
    public func applyLiveSettingChange(key: String, valueJSON: String) {
        let trimmed = valueJSON.trimmingCharacters(in: .whitespacesAndNewlines)
        switch key {
        case "privacy.prompt_retention_days":
            if let days = Int32(trimmed) {
                promptRetentionDays = days
            }
        case "privacy.active_time.enabled":
            if trimmed == "true" { activeTimeEnabled = true }
            else if trimmed == "false" { activeTimeEnabled = false }
        case "diagnostics.crash_reports.enabled":
            if trimmed == "true" { crashReportsAdminEnabled = true }
            else if trimmed == "false" { crashReportsAdminEnabled = false }
        case "diagnostics.retention_days":
            if let days = Int32(trimmed) {
                diagnosticsRetentionDays = days
            }
        case "me.crash_reports":
            if trimmed == "true" { crashReportsMemberEnabled = true }
            else if trimmed == "false" { crashReportsMemberEnabled = false }
        default:
            break
        }
    }

    /// Establishes a session backed by an injected `StreamClient` (for multi-window unit tests).
    public func attachSharedSessionForTesting(
        member: MemberRecord,
        isOwner: Bool = false,
        roles: Set<String> = [],
        privacy: PrivacyRecord? = nil,
        streamClient: StreamClient
    ) {
        self.currentMember = member
        self.isOwner = isOwner
        var roleSet = roles
        for g in member.roles { roleSet.insert(g.role) }
        if isOwner { roleSet.insert(Guildhall_V1_Role.superAdmin.protoEnumName) }
        self.effectiveRoleNames = roleSet
        if let privacy {
            self.privacyStore.update(privacy: privacy)
        }
        self.streamClient = streamClient
        self.isSignedIn = true
    }

    public func openProject(_ projectID: String) async {
        projectStore.selectedProjectID = projectID
        guard let rpc = rpcClient, !privacyStore.needsAcknowledgement else { return }
        await projectStore.loadThreads(projectID: projectID, rpc: rpc)
        await streamClient?.subscribe(topic: StreamTopic.project(projectID), fromSeq: 0)
    }

    public func openThread(_ threadID: String) async {
        if let prev = threadStore.activeThreadID, prev != threadID {
            await streamClient?.unsubscribe(topic: StreamTopic.thread(prev))
        }
        threadStore.select(threadID: threadID)
        guard !privacyStore.needsAcknowledgement else { return }
        await streamClient?.subscribe(topic: StreamTopic.thread(threadID), fromSeq: 0)
    }

    public func signOut() async {
        await streamClient?.stop()
        streamClient = nil
        await reducerActor?.reset()
        reducerActor = nil
        try? await authClient?.signOut()
        authClient = nil
        rpcClient = nil
        isSignedIn = false
        currentMember = nil
        isOwner = false
        effectiveRoleNames = []
        capabilities = []
        topicRefCounts = [:]
        hubStatusStore.updateConnectionState(.disconnected)
    }

    // MARK: - Internal wiring

    private func connectWithToken(
        hubURL: URL,
        accessToken: String,
        deviceID: String,
        defaultThreadID: String?
    ) async throws {
        await streamClient?.stop()
        let auth = AuthClient(hubBaseURL: hubURL.absoluteString, tokenStore: tokenStore, presenter: webAuthPresenter)
        let rpc = RPCClient(hubBaseURL: hubURL, authClient: auth, languageProvider: { [languageCode] in languageCode })
        let meResp = try await auth.signInWithDevToken(accessToken: accessToken, deviceID: deviceID, rpc: rpc)

        self.authClient = auth
        self.rpcClient = rpc
        self.applyGetMeResponse(meResp)
        self.isSignedIn = true

        await startStream(hubURL: hubURL, auth: auth)
        await postSignInBootstrap(rpc: rpc, defaultThreadID: defaultThreadID)
    }

    private func startStream(hubURL: URL, auth: AuthClient) async {
        let actor = ReducerActor(coalesceIntervalMs: 16) { [weak self] update in
            await self?.applyReducerBatch(update)
        }
        self.reducerActor = actor

        let wsURL = StreamClientConfig.streamURL(fromHubURL: hubURL)
        let cfg = StreamClientConfig(streamURL: wsURL, language: languageCode)
        let client = StreamClient(
            config: cfg,
            transport: transport,
            clock: clock,
            tokenProvider: {
                guard let tok = await auth.tokens() else { return nil }
                return (tok.accessToken, tok.deviceID)
            },
            onFrame: { frame in
                await actor.reduce(frame: frame)
            },
            onState: { [weak self] st in
                await MainActor.run {
                    self?.hubStatusStore.updateConnectionState(st)
                }
            }
        )
        self.streamClient = client
        await client.start()
        // Always subscribe to `me` (even during privacy gate, per Dev Plan §2.7).
        await client.subscribe(topic: StreamTopic.me, fromSeq: 0)
    }

    private func postSignInBootstrap(rpc: RPCClient, defaultThreadID: String?) async {
        if privacyStore.needsAcknowledgement {
            await privacyStore.loadNotice(rpc: rpc)
            return
        }
        await loadWorkspaceData(rpc: rpc, defaultThreadID: defaultThreadID)
    }

    private func loadWorkspaceData(rpc: RPCClient, defaultThreadID: String?) async {
        await streamClient?.subscribe(topic: StreamTopic.buildq, fromSeq: 0)
        await projectStore.loadProjects(rpc: rpc)
        if let firstProject = projectStore.selectedProject?.id {
            await openProject(firstProject)
            if let tid = defaultThreadID ?? projectStore.selectedProjectThreads.first?.id {
                await openThread(tid)
            }
        }
    }

    /// Applies a coalesced `ReducerActor` batch update into the `@MainActor` topic stores.
    public func applyReducerBatch(_ update: ReducerBatchUpdate) async {
        if let welcome = update.welcome {
            self.capabilities = Set(welcome.capabilities)
            if welcome.hasMember {
                self.currentMember = .from(welcome.member)
            }
            if welcome.hasPrivacy {
                self.privacyStore.update(privacy: .from(welcome.privacy))
            }
        }
        for (_, state) in update.states {
            switch state {
            case .hub(let s):
                hubStatusStore.apply(s)
                for setting in s.settings {
                    applyLiveSettingChange(key: setting.key, valueJSON: setting.newJSON)
                }
            case .thread(let s): threadStore.apply(s)
            case .project(let s): projectStore.apply(s)
            case .me(let s):
                inboxStore.apply(s)
                if let member = s.member {
                    currentMember = member
                    isOwner = member.isOwner
                    var roleSet = Set(member.roles.map(\.role))
                    if isOwner { roleSet.insert(Guildhall_V1_Role.superAdmin.protoEnumName) }
                    if !roleSet.isEmpty { effectiveRoleNames = roleSet }
                }
                if let priv = s.privacy {
                    let wasNeedingAck = privacyStore.needsAcknowledgement
                    privacyStore.update(privacy: priv)
                    if priv.needsAck && (!wasNeedingAck || privacyStore.notice?.version != priv.currentVersion),
                       let rpc = rpcClient
                    {
                        Task { await privacyStore.loadNotice(rpc: rpc) }
                    }
                }
            case .buildq(let s): buildQueueStore.apply(s)
            case .team(let s): teamStore.apply(s)
            case .signing(let s): signingStore.apply(s)
            case .wall(let s): wallStore.apply(s)
            case .job(let s): jobStore.apply(s)
            }
        }
        for req in update.resyncRequests {
            await streamClient?.subscribe(topic: req.topic, fromSeq: req.fromSeq)
        }
    }
}
