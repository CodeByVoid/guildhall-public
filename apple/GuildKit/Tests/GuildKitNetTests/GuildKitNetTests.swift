// GuildKitNetTests — Unit tests for PKCE, single-flight refresh, BackoffPolicy 1s..30s,
// StreamClient (Hello/Welcome, gap detection -> re-subscribe, Resync -> from_seq 0, Ping/Pong,
// 4003 revocation), EmergencyAction live-only check, and live fakehub integration test.

import CryptoKit
import Foundation
import GuildKitCore
@testable import GuildKitNet
import GuildKitState
import Testing

// MARK: - Mock WebSocket transport for deterministic StreamClient tests

private actor MockWSConnection: WebSocketConnection {
    private var incoming: [Result<WebSocketMessage, Error>] = []
    private var waiters: [CheckedContinuation<WebSocketMessage, Error>] = []
    public private(set) var sent: [Guildhall_V1_ClientFrame] = []
    public private(set) var closedCode: Int?

    func pushServerFrame(_ frame: Guildhall_V1_ServerFrame) throws {
        let data = try frame.serializedData()
        enqueue(.success(.binary(data)))
    }

    func pushError(_ error: Error) {
        enqueue(.failure(error))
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
        sent.append(frame)
    }

    func receive() async throws -> WebSocketMessage {
        if !incoming.isEmpty {
            let item = incoming.removeFirst()
            return try item.get()
        }
        return try await withCheckedThrowingContinuation { cont in
            waiters.append(cont)
        }
    }

    func close(code: Int, reason: String) async {
        closedCode = code
        while !waiters.isEmpty {
            let cont = waiters.removeFirst()
            cont.resume(throwing: WebSocketCloseError.closed(code: code, reason: reason))
        }
    }
}

private actor MockWSTransport: WebSocketTransport {
    private let connection: MockWSConnection
    public private(set) var requestedSubprotocols: [String] = []

    init(connection: MockWSConnection) {
        self.connection = connection
    }

    func connect(url: URL, subprotocol: String) async throws -> any WebSocketConnection {
        requestedSubprotocols.append(subprotocol)
        return connection
    }
}

@Suite("GuildKitNet")
struct GuildKitNetTests {
    @Test("PKCE S256 matches RFC 7636 Appendix B test vector")
    func pkceRFC7636() {
        let pair = PKCEPair(verifier: "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
        #expect(pair.method == "S256")
        #expect(pair.challenge == "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM")
    }

    @Test("BackoffPolicy stays bounded within 1 s ... 30 s")
    func backoffBounds() {
        let policy = BackoffPolicy(baseSeconds: 1.0, maxSeconds: 30.0, jitterFraction: 0.2)
        #expect(policy.delay(forAttempt: 0, unitRandom: 0.5) == 1.0)
        #expect(policy.delay(forAttempt: 1, unitRandom: 0.5) == 2.0)
        #expect(policy.delay(forAttempt: 2, unitRandom: 0.5) == 4.0)
        #expect(policy.delay(forAttempt: 3, unitRandom: 0.5) == 8.0)
        #expect(policy.delay(forAttempt: 4, unitRandom: 0.5) == 16.0)
        #expect(policy.delay(forAttempt: 5, unitRandom: 0.5) == 30.0)
        #expect(policy.delay(forAttempt: 10, unitRandom: 1.0) == 30.0)
        #expect(policy.delay(forAttempt: 0, unitRandom: 0.0) >= 1.0)
        for attempt in 0..<12 {
            for r in [0.0, 0.25, 0.5, 0.75, 1.0] {
                let d = policy.delay(forAttempt: attempt, unitRandom: r)
                #expect(d >= 1.0 && d <= 30.0)
            }
        }
    }

    @Test("AuthClient refreshSingleFlight coalesces concurrent callers into one refresh call")
    func singleFlightRefresh() async throws {
        let store = InMemoryTokenStore(initial: AuthTokens(
            hubBaseURL: "http://127.0.0.1:8480",
            accessToken: "old_access",
            refreshToken: "old_refresh",
            deviceID: "dev_1"
        ))
        let auth = AuthClient(hubBaseURL: "http://127.0.0.1:8480", tokenStore: store)
        let callCounter = CounterActor()

        try await withThrowingTaskGroup(of: String.self) { group in
            for _ in 0..<8 {
                group.addTask {
                    let rotated = try await auth.refreshSingleFlight { refreshToken, deviceID in
                        await callCounter.increment()
                        try await Task.sleep(nanoseconds: 30_000_000)
                        return AuthTokens(
                            hubBaseURL: "http://127.0.0.1:8480",
                            accessToken: "new_access_\(refreshToken)",
                            refreshToken: "new_refresh",
                            deviceID: deviceID
                        )
                    }
                    return rotated.accessToken
                }
            }
            var tokens: [String] = []
            for try await tok in group {
                tokens.append(tok)
            }
            #expect(tokens.count == 8)
            #expect(Set(tokens) == ["new_access_old_refresh"])
        }
        #expect(await callCounter.count == 1)
        #expect(await auth.tokens()?.refreshToken == "new_refresh")
    }

    @Test("EmergencyActionHelper refuses offline execution and produces ADR 0075 P-256 signature")
    func emergencyActionSigningAndOffline() async throws {
        await #expect(throws: GuildError.self) {
            try await EmergencyActionHelper.executeLive(isHubReachable: false) { "never" }
        }
        let key = P256.Signing.PrivateKey()
        let proof = try EmergencyActionHelper.makeReauthProof(
            procedure: "/guildhall.v1.AdminService/PauseBuildQueue",
            idempotencyKey: "idem_1",
            unixMs: 1_797_120_000_000,
            privateKey: key
        )
        #expect(proof.unixMs == 1_797_120_000_000)
        let sig = try P256.Signing.ECDSASignature(derRepresentation: proof.signature)
        let expectedData = Data("/guildhall.v1.AdminService/PauseBuildQueue|idem_1|1797120000000".utf8)
        #expect(key.publicKey.isValidSignature(sig, for: expectedData))
    }

    @Test("StreamClient negotiates guildhall.v1, completes Hello/Welcome, detects gaps -> re-subscribes, handles Resync and 4003")
    func streamClientProtocolLifecycle() async throws {
        let conn = MockWSConnection()
        let transport = MockWSTransport(connection: conn)
        let manualClock = ManualGuildClock(initialMs: 1_000_000)
        let offsetClock = ServerOffsetClock(base: manualClock)
        let receivedFrames = FrameCollector()

        let cfg = StreamClientConfig(
            streamURL: URL(string: "ws://127.0.0.1:8480/stream")!,
            pingIntervalSeconds: 0 // manual ping in test
        )
        let client = StreamClient(
            config: cfg,
            transport: transport,
            clock: offsetClock,
            tokenProvider: { ("tok_abc", "dev_abc") },
            onFrame: { frame in await receivedFrames.append(frame) }
        )

        // Queue Welcome frame before starting.
        var welcome = Guildhall_V1_Welcome()
        welcome.bootID = "boot_test_1"
        welcome.serverTime = 1_003_500
        welcome.protocolVersion = 1
        var welcomeFrame = Guildhall_V1_ServerFrame()
        welcomeFrame.welcome = welcome
        try await conn.pushServerFrame(welcomeFrame)

        await client.start()

        // Wait until connected and server clock offset updated.
        try await waitUntil {
            if case .connected(let boot, _) = await client.connectionState() {
                return boot == "boot_test_1"
            }
            return false
        }
        #expect(await transport.requestedSubprotocols == ["guildhall.v1"])
        #expect(offsetClock.currentOffsetMs == 3_500)

        // Subscribe to thread:thr_1 and feed Snapshot(seq=1) -> Event(seq=2) -> GAP Event(seq=5)!
        await client.subscribe(topic: "thread:thr_1", fromSeq: 0)
        var snap = Guildhall_V1_Snapshot()
        snap.topic = "thread:thr_1"
        snap.seq = 1
        snap.thread = Guildhall_V1_ThreadSnapshot()
        var snapFrame = Guildhall_V1_ServerFrame()
        snapFrame.snapshot = snap
        try await conn.pushServerFrame(snapFrame)

        var ev2 = Guildhall_V1_Event()
        ev2.topic = "thread:thr_1"
        ev2.seq = 2
        ev2.type = "thread.renamed"
        var ev2Frame = Guildhall_V1_ServerFrame()
        ev2Frame.event = ev2
        try await conn.pushServerFrame(ev2Frame)

        var ev5Gap = Guildhall_V1_Event()
        ev5Gap.topic = "thread:thr_1"
        ev5Gap.seq = 5
        ev5Gap.type = "thread.renamed"
        var ev5Frame = Guildhall_V1_ServerFrame()
        ev5Frame.event = ev5Gap
        try await conn.pushServerFrame(ev5Frame)

        // Expect StreamClient to drop seq 5 and re-subscribe from lastGoodSeq == 2!
        try await waitUntil {
            let sent = await conn.sent
            return sent.contains {
                if case .subscribe(let s)? = $0.frame {
                    return s.topic == "thread:thr_1" && s.fromSeq == 2
                }
                return false
            }
        }
        #expect(await client.lastGoodSeq(for: "thread:thr_1") == 2)

        // Send Resync frame -> expect Subscribe(topic: "thread:thr_1", fromSeq: 0).
        var resync = Guildhall_V1_Resync()
        resync.topic = "thread:thr_1"
        resync.reason = "too_old"
        var resyncFrame = Guildhall_V1_ServerFrame()
        resyncFrame.resync = resync
        try await conn.pushServerFrame(resyncFrame)

        try await waitUntil {
            let sent = await conn.sent
            let zeroSubs = sent.filter {
                if case .subscribe(let s)? = $0.frame {
                    return s.topic == "thread:thr_1" && s.fromSeq == 0
                }
                return false
            }
            return zeroSubs.count >= 2
        }

        // Send Ping + Pong round-trip.
        await client.sendPingNow()
        var pong = Guildhall_V1_Pong()
        pong.nonce = "1"
        var pongFrame = Guildhall_V1_ServerFrame()
        pongFrame.pong = pong
        try await conn.pushServerFrame(pongFrame)
        try await waitUntil { await client.lastReceivedPongNonce() == "1" }

        // Close with 4003 device revoked -> transitions to .revoked without reconnecting.
        await conn.pushError(WebSocketCloseError.closed(code: 4003, reason: "device_revoked"))
        try await waitUntil { await client.connectionState() == .revoked }

        await client.stop()
    }

    @Test("Live fakehub integration spike (runs when GUILDHALL_FAKEHUB_URL is set)")
    func liveFakeHubBusyThreadSpike() async throws {
        guard let urlStr = ProcessInfo.processInfo.environment["GUILDHALL_FAKEHUB_URL"],
              let hubURL = URL(string: urlStr)
        else {
            return // Unit test suite stays fast & self-contained when fakehub is not running.
        }
        let info = try await RPCClient.fetchFakeHubDevInfo(hubBaseURL: hubURL)
        let ownerToken = try #require(info.tokens["owner"])
        let ownerDevice = try #require(info.deviceIDs["owner"])

        let appStore = await AppStore(hubURLString: hubURL.absoluteString)
        await appStore.signInWithDevToken(accessToken: ownerToken, deviceID: ownerDevice)
        #expect(await appStore.isSignedIn)
        #expect(await !appStore.projectStore.projects.isEmpty)

        await appStore.openThread(info.threadID)
        // Wait for live Hermes busy-thread turn to stream deltas & complete!
        try await waitUntil(timeoutSeconds: 10.0) {
            await MainActor.run {
                let st = appStore.threadStore.state
                return st.base.hasSnapshot && st.lastTurn != nil && st.messages.count >= 2
            }
        }
        let finalState = await MainActor.run { appStore.threadStore.state }
        #expect(finalState.base.lastOutcome == .applied)
        #expect(finalState.messages.contains { $0.kind == Guildhall_V1_MessageKind.agent.protoEnumName && !$0.text.isEmpty })
        await appStore.signOut()
    }

    @Test("GuildDeepLink parses canonical guildhall:// routes including thread?seq, project, job, alert, admin, setup, and auth")
    func deepLinkParsing() {
        #expect(GuildDeepLink.parse("guildhall://thread/thr_01?seq=42") == .thread(id: "thr_01", seq: 42))
        #expect(GuildDeepLink.parse("guildhall://thread/thr_01") == .thread(id: "thr_01", seq: nil))
        #expect(GuildDeepLink.parse("guildhall://project/prj_9") == .project(id: "prj_9"))
        #expect(GuildDeepLink.parse("guildhall://project/prj_9/board") == .projectBoard(projectID: "prj_9"))
        #expect(GuildDeepLink.parse("guildhall://item/itm_3") == .backlogItem(id: "itm_3"))
        #expect(GuildDeepLink.parse("guildhall://run/run_7") == .run(id: "run_7"))
        #expect(GuildDeepLink.parse("guildhall://job/job_5") == .job(id: "job_5"))
        #expect(GuildDeepLink.parse("guildhall://alert/alr_2") == .alert(id: "alr_2"))
        #expect(GuildDeepLink.parse("guildhall://inbox") == .inbox)
        #expect(GuildDeepLink.parse("guildhall://brief/2026-12-13") == .brief(date: "2026-12-13"))
        #expect(GuildDeepLink.parse("guildhall://settings/signing") == .settingsSigning)
        #expect(GuildDeepLink.parse("guildhall://settings/privacy") == .settingsPrivacy)
        #expect(GuildDeepLink.parse("guildhall://admin/hub?tab=walls") == .adminHub(tab: "walls"))
        #expect(GuildDeepLink.parse("guildhall://admin/nodes") == .adminHub(tab: "queue"))
        #expect(GuildDeepLink.parse("guildhall://admin/people?tab=signing") == .adminPeople(tab: "signing"))
        #expect(GuildDeepLink.parse("guildhall://admin/signing") == .adminPeople(tab: "signing"))
        #expect(GuildDeepLink.parse("guildhall://admin/p19/signing") == .adminPeople(tab: "signing"))
        #expect(GuildDeepLink.parse("guildhall://admin/audit") == .adminAudit)
        #expect(GuildDeepLink.parse("guildhall://privacy") == .privacy)
        #expect(GuildDeepLink.parse("guildhall://setup") == .setup)
        #expect(GuildDeepLink.parse("guildhall://auth?code=abc123&state=st1") == .authCallback(code: "abc123", state: "st1"))
        #expect(GuildDeepLink.parse("guildhall://unknown/path") == .home)
        #expect(GuildDeepLink.parse("https://example.com/thread/thr_1") == nil)
    }
}

private actor CounterActor {
    var count = 0
    func increment() { count += 1 }
}

private actor FrameCollector {
    var frames: [Guildhall_V1_ServerFrame] = []
    func append(_ f: Guildhall_V1_ServerFrame) { frames.append(f) }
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
        try await Task.sleep(nanoseconds: 20_000_000)
    }
    Issue.record("Timed out waiting for async condition after \(timeoutSeconds)s")
}
