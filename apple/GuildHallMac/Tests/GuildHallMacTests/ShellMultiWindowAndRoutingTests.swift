// GuildHallMacTests — Acceptance Test 4 & Shell Unit Tests:
// - Single shared WebSocket (`StreamClient`) across multiple windows (`⌘⇧O`) with ref-counted topic subscriptions
// - `guildhall://thread/<id>?seq=42` deep-link parsing & routing (plus project, job, alert, admin, setup)
// - `⌘K` Command Palette filtering across projects, threads, routes, and quick actions in `en` and `zh-Hans`
// - Global Header Hub Status Indicator (V6 R48 / WP-196 contract: hidden when healthy, active degraded reasons,
//   unreachable >10s banner, neutral profile tooltip, zero hardcoded 01:00 / 05:00)
// - Role-aware sidebar visibility and `MacL10n` bilingual catalog hygiene.

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Deterministic Mock WebSocket for Multi-Window Single-Socket Verification

private actor SharedSocketMockConnection: WebSocketConnection {
    private var incoming: [Result<WebSocketMessage, Error>] = []
    private var waiters: [CheckedContinuation<WebSocketMessage, Error>] = []
    public private(set) var sentFrames: [Guildhall_V1_ClientFrame] = []

    func push(_ frame: Guildhall_V1_ServerFrame) throws {
        let data = try frame.serializedData()
        enqueue(.success(.binary(data)))
    }

    private func enqueue(_ item: Result<WebSocketMessage, Error>) {
        if !waiters.isEmpty {
            let cont = waiters.removeFirst()
            cont.resume(with: item)
        } else {
            incoming.append(item)
        }
    }

    func send(_ message: WebSocketMessage) async throws {
        let frame: Guildhall_V1_ClientFrame
        switch message {
        case .binary(let data): frame = try Guildhall_V1_ClientFrame(serializedBytes: data)
        case .text(let text): frame = try Guildhall_V1_ClientFrame(jsonString: text)
        }
        sentFrames.append(frame)
    }

    func receive() async throws -> WebSocketMessage {
        if !incoming.isEmpty {
            return try incoming.removeFirst().get()
        }
        return try await withCheckedThrowingContinuation { cont in
            waiters.append(cont)
        }
    }

    func close(code: Int, reason: String) async {
        while !waiters.isEmpty {
            waiters.removeFirst().resume(throwing: WebSocketCloseError.closed(code: code, reason: reason))
        }
    }
}

private actor CountingMockTransport: WebSocketTransport {
    private let connection: SharedSocketMockConnection
    public private(set) var connectCount: Int = 0

    init(connection: SharedSocketMockConnection) {
        self.connection = connection
    }

    func connect(url: URL, subprotocol: String) async throws -> any WebSocketConnection {
        connectCount += 1
        return connection
    }
}

@Suite("WP-140 macOS Shell, Multi-Window, Deep Links, Command Palette & Hub Status Tests")
struct ShellMultiWindowAndRoutingTests {
    @Test("Acceptance 4a: Multiple windows share ONE WebSocket with ref-counted subscriptions")
    @MainActor
    func singleSharedWebSocketAcrossMultipleWindows() async throws {
        let conn = SharedSocketMockConnection()
        let transport = CountingMockTransport(connection: conn)
        let streamClient = StreamClient(
            config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
            transport: transport,
            tokenProvider: { ("tok_multi", "dev_multi") }
        )

        var welcome = Guildhall_V1_Welcome()
        welcome.bootID = "boot_multi"
        welcome.serverTime = 1_797_120_000_000
        welcome.protocolVersion = 1
        var welcomeFrame = Guildhall_V1_ServerFrame()
        welcomeFrame.welcome = welcome
        try await conn.push(welcomeFrame)

        await streamClient.start()
        try await waitUntil {
            if case .connected(let boot, _) = await streamClient.connectionState() {
                return boot == "boot_multi"
            }
            return false
        }

        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480", transport: transport)
        appStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_admin", name: "Lin", isOwner: true),
            isOwner: true,
            roles: [Guildhall_V1_Role.superAdmin.protoEnumName],
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: streamClient
        )
        let coordinator = WorkspaceCoordinator(appStore: appStore, userDefaults: nil)

        // Window 1 navigates to thr_alpha -> subscribes thread:thr_alpha once.
        await coordinator.navigate(coordinator.mainWindow, to: .thread(threadID: "thr_alpha", scrollToSeq: nil))
        #expect(appStore.topicRefCounts["thread:thr_alpha"] == 1)

        // Window 2 (⌘⇧O) opens the SAME thread -> refcount becomes 2, still ONLY 1 WebSocket connection and 1 Subscribe!
        let window2 = try #require(await coordinator.openInNewWindow(route: .thread(threadID: "thr_alpha", scrollToSeq: nil)))
        #expect(coordinator.allWindows.count == 2)
        #expect(appStore.topicRefCounts["thread:thr_alpha"] == 2)

        // Window 3 (⌘⇧O) opens a DIFFERENT thread -> subscribes thread:thr_beta over the SAME single WebSocket!
        let window3 = try #require(await coordinator.openInNewWindow(route: .thread(threadID: "thr_beta", scrollToSeq: nil)))
        #expect(coordinator.allWindows.count == 3)
        #expect(appStore.topicRefCounts["thread:thr_beta"] == 1)

        // Strictly ONE WebSocket connection opened across all 3 windows!
        #expect(await transport.connectCount == 1)

        let subsAlpha = await conn.sentFrames.filter { frame in
            if case .subscribe(let s)? = frame.frame { return s.topic == "thread:thr_alpha" }
            return false
        }
        let subsBeta = await conn.sentFrames.filter { frame in
            if case .subscribe(let s)? = frame.frame { return s.topic == "thread:thr_beta" }
            return false
        }
        #expect(subsAlpha.count == 1)
        #expect(subsBeta.count == 1)

        // Close Window 2 (still viewing thr_alpha in Window 1) -> refcount drops 2 -> 1, NO unsubscribe yet!
        await coordinator.closeSecondaryWindow(id: window2.id)
        #expect(appStore.topicRefCounts["thread:thr_alpha"] == 1)
        let unsubsAlphaBefore = await conn.sentFrames.filter { frame in
            if case .unsubscribe(let u)? = frame.frame { return u.topic == "thread:thr_alpha" }
            return false
        }
        #expect(unsubsAlphaBefore.isEmpty)

        // Close Window 3 (sole viewer of thr_beta) -> refcount drops 1 -> 0, unsubscribes thread:thr_beta!
        await coordinator.closeSecondaryWindow(id: window3.id)
        #expect(appStore.topicRefCounts["thread:thr_beta"] == nil)
        let unsubsBeta = await conn.sentFrames.filter { frame in
            if case .unsubscribe(let u)? = frame.frame { return u.topic == "thread:thr_beta" }
            return false
        }
        #expect(unsubsBeta.count == 1)

        await streamClient.stop()
    }

    @Test("Acceptance 4b: guildhall://thread/<id>?seq=42 deep link routes directly and scrolls to seq, plus project/job/alert targets")
    @MainActor
    func deepLinkRoutingAndScrollToSeq() async throws {
        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        let streamClient = StreamClient(
            config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
            tokenProvider: { ("tok", "dev") }
        )
        appStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_1", name: "Alex", isOwner: true),
            isOwner: true,
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: streamClient
        )
        let coordinator = WorkspaceCoordinator(appStore: appStore, userDefaults: nil)

        // Thread with seq=42
        let threadURL = try #require(URL(string: "guildhall://thread/thr_feishu_7?seq=42"))
        let parsed = await coordinator.handleDeepLink(threadURL)
        #expect(parsed == .thread(id: "thr_feishu_7", seq: 42))
        #expect(coordinator.mainWindow.route == .thread(threadID: "thr_feishu_7", scrollToSeq: 42))
        #expect(coordinator.mainWindow.highlightedSeq == 42)

        // Project deep link
        let projectURL = try #require(URL(string: "guildhall://project/prj_mobile"))
        _ = await coordinator.handleDeepLink(projectURL)
        #expect(coordinator.mainWindow.route == .projectOverview(projectID: "prj_mobile"))

        // Job deep link
        let jobURL = try #require(URL(string: "guildhall://job/job_ios_88"))
        _ = await coordinator.handleDeepLink(jobURL)
        #expect(coordinator.mainWindow.route == .buildWorkspace(jobID: "job_ios_88"))

        // Alert deep link -> P18 Health & alerts with alert selected
        let alertURL = try #require(URL(string: "guildhall://alert/alr_disk_9"))
        _ = await coordinator.handleDeepLink(alertURL)
        #expect(coordinator.mainWindow.route == .adminHub(tab: .health, alertID: "alr_disk_9"))

        // Walls deep link -> P18 Walls
        let wallsURL = try #require(URL(string: "guildhall://admin/hub?tab=walls"))
        _ = await coordinator.handleDeepLink(wallsURL)
        #expect(coordinator.mainWindow.route == .adminHub(tab: .walls, alertID: nil))

        // Invalid scheme ignored
        let httpURL = try #require(URL(string: "https://example.com/thread/thr_1"))
        #expect(await coordinator.handleDeepLink(httpURL) == nil)
    }

    @Test("Acceptance 4c: ⌘K Command Palette filters projects, threads, routes, and quick actions in both en and zh-Hans")
    @MainActor
    func commandPaletteFilteringBilingual() async {
        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        let streamClient = StreamClient(
            config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
            tokenProvider: { ("tok", "dev") }
        )
        appStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_1", name: "Owner", isOwner: true),
            isOwner: true,
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: streamClient
        )
        var projState = ProjectState(topic: "project:prj_guild")
        projState.base.lastSeq = 1
        projState.base.hasSnapshot = true
        projState.project = ProjectRecord(id: "prj_guild", name: "Guild Hall Mobile", stage: "build")
        projState.threads = [
            ThreadRecord(id: "thr_auth", projectID: "prj_guild", title: "Fix Feishu PKCE callback", branch: "feat/pkce"),
            ThreadRecord(id: "thr_build", projectID: "prj_guild", title: "Tune 8GB build queue", branch: "perf/lean"),
        ]
        appStore.projectStore.apply(projState)

        let coordinator = WorkspaceCoordinator(appStore: appStore, userDefaults: nil)

        // Filter by thread keyword
        let pkceMatches = coordinator.commandPaletteResults(query: "PKCE", locale: .en)
        #expect(pkceMatches.contains(where: { $0.id == "thread:thr_auth" }))
        #expect(!pkceMatches.contains(where: { $0.id == "thread:thr_build" }))

        // Filter by project name
        let projMatches = coordinator.commandPaletteResults(query: "Mobile", locale: .en)
        #expect(projMatches.contains(where: { $0.id == "project:prj_guild" }))

        // Filter by Chinese route title (首次运行设置 -> P28)
        let setupZhMatches = coordinator.commandPaletteResults(query: "首次运行设置", locale: .zhHans)
        #expect(setupZhMatches.contains(where: { $0.id == "route:p28" }))

        // Execute palette item -> navigates cleanly
        if let setupItem = setupZhMatches.first(where: { $0.id == "route:p28" }) {
            await coordinator.executeCommandPaletteItem(setupItem, in: coordinator.mainWindow)
            #expect(coordinator.mainWindow.route == .setup)
        }
    }

    @Test("Global header Hub Status Indicator: hidden when healthy, shows degraded/unreachable (>10s), zero hardcoded window times")
    @MainActor
    func hubStatusIndicatorContractAndProfileTooltip() {
        let manualClock = ManualGuildClock(initialMs: 1_797_120_000_000)
        let offsetClock = ServerOffsetClock(base: manualClock)
        let store = HubStatusStore(clock: offsetClock)

        // Healthy hub -> hidden!
        #expect(store.effectiveHeaderIndicator().visible == false)
        #expect(HubStatusPresentation.activeReasons(store: store).isEmpty)

        // Degraded: window_active with dynamic end 02:30 (never 01:00 / 05:00) + neutral 8 GB baseline profile.
        var hs = HubState()
        hs.status = HubStatusState(
            degraded: [
                DegradedReasonState(kind: Guildhall_V1_DegradedKind.windowActive.protoEnumName, since: 1_797_119_000_000),
            ],
            profile: HubProfileState(
                name: Guildhall_V1_ProfileName.lean.protoEnumName,
                memoryBytes: 8 * 1_073_741_824,
                diskClass: "small",
                displayName: "8 GB baseline",
                displayKey: "hub.profile.chip.lean"
            ),
            window: WindowStatusState(
                enabled: true,
                effective: true,
                active: true,
                start: "22:30",
                end: "02:30",
                nextEndAt: 1_797_120_000_000 + 3_600_000
            )
        )
        store.apply(hs)

        let ind = store.effectiveHeaderIndicator()
        #expect(ind.visible == true)
        let chipEn = HubStatusPresentation.chipLabel(indicator: ind, status: hs.status, locale: .en)
        let chipZh = HubStatusPresentation.chipLabel(indicator: ind, status: hs.status, locale: .zhHans)
        #expect(chipEn.contains("02:30"))
        #expect(chipZh.contains("02:30"))

        let tooltipEn = HubStatusPresentation.profileTooltip(profile: hs.status!.profile!, locale: .en)
        let tooltipZh = HubStatusPresentation.profileTooltip(profile: hs.status!.profile!, locale: .zhHans)
        #expect(tooltipEn.contains("8 GB baseline"))
        #expect(tooltipZh.contains("8 GB 基准"))

        // Disconnect for 11 seconds (>10s) -> hub_unreachable takes top priority.
        store.updateConnectionState(.reconnecting(attempt: 2, disconnectedSinceMs: 1_797_120_000_000))
        manualClock.advance(byMs: 11_000)
        let unreachableInd = store.effectiveHeaderIndicator()
        #expect(unreachableInd.primaryKind == Guildhall_V1_DegradedKind.hubUnreachable.protoEnumName)
        #expect(unreachableInd.extraCount == 1)
    }

    @Test("Role-aware sidebar visibility and MacL10n bilingual / zero hardcoded window-time invariants")
    func roleVisibilityAndMacL10nHygiene() {
        let memberRoles = MacMemberRoleSet(roleNames: [Guildhall_V1_Role.member.protoEnumName], isOwner: false)
        let memberSections = MacNavigationCatalog.visibleItems(for: memberRoles)
        #expect(!memberSections.contains(where: { $0.section == .admin }))

        let rmRoles = MacMemberRoleSet(roleNames: [Guildhall_V1_Role.releaseManager.protoEnumName], isOwner: false)
        #expect(rmRoles.canViewSigningCard == true)
        #expect(rmRoles.canViewAdminPeople == true)
        #expect(rmRoles.canViewSetupWizard == false)

        let adminRoles = MacMemberRoleSet(roleNames: [Guildhall_V1_Role.admin.protoEnumName], isOwner: false)
        #expect(adminRoles.canViewAdminHub == true)
        #expect(adminRoles.canViewSetupWizard == true)
        #expect(adminRoles.canViewAuditLog == true)

        // Verify every MacL10n supplement key is bilingual (en + zh-Hans) and contains zero literal 01:00 / 05:00.
        for key in MacL10n.supplementKeys {
            let entry = MacL10n.supplementEntry(for: key)
            #expect(entry != nil, "Missing supplement entry for \(key)")
            if let entry {
                #expect(!entry.en.isEmpty, "Empty en text for \(key)")
                #expect(!entry.zhHans.isEmpty, "Empty zh-Hans text for \(key)")
                #expect(!entry.en.contains("01:00") && !entry.en.contains("05:00"), "Hardcoded window time in \(key) en")
                #expect(!entry.zhHans.contains("01:00") && !entry.zhHans.contains("05:00"), "Hardcoded window time in \(key) zh-Hans")
            }
        }
    }
}

private func waitUntil(
    timeoutSeconds: TimeInterval = 3.0,
    condition: @Sendable () async -> Bool
) async throws {
    let deadline = Date().addingTimeInterval(timeoutSeconds)
    while Date() < deadline {
        if await condition() {
            return
        }
        try await Task.sleep(nanoseconds: 15_000_000)
    }
    Issue.record("Timed out waiting for async condition after \(timeoutSeconds)s")
}
