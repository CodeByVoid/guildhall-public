// WP-310 Acceptance Tests: WallStore conformance (`13_wall_modes_and_privacy.json`),
// default `full` mode, `< 2 s` admin switch to `summary`, D2 private-thread exclusion across all modes,
// C34 output sanitization, 6-char pairing flow, `wall_on_hub` friendly guidance, and instant revocation.

import Foundation
import GuildHallTVCore
import GuildKitCore
import GuildKitData
import GuildKitL10n
import GuildKitNet
import GuildKitState
import XCTest

// MARK: - Deterministic Test Doubles

private actor MockWallRPCTransport: WallRPCTransport {
    var pairHandler: @Sendable (PairWallSubmission) throws -> Guildhall_V1_PairWallResponse
    var snapshotHandler: @Sendable (String, Guildhall_V1_WallMode) throws -> Guildhall_V1_WallSnapshot?
    private(set) var currentServerMode: Guildhall_V1_WallMode
    private(set) var submittedPairings: [PairWallSubmission] = []
    private(set) var snapshotCalls: Int = 0

    init(
        initialServerMode: Guildhall_V1_WallMode = .unspecified,
        pairHandler: @escaping @Sendable (PairWallSubmission) throws -> Guildhall_V1_PairWallResponse,
        snapshotHandler: @escaping @Sendable (String, Guildhall_V1_WallMode) throws -> Guildhall_V1_WallSnapshot?
    ) {
        self.currentServerMode = initialServerMode
        self.pairHandler = pairHandler
        self.snapshotHandler = snapshotHandler
    }

    func setServerMode(_ mode: Guildhall_V1_WallMode) {
        currentServerMode = mode
    }

    func pairWall(_ submission: PairWallSubmission) async throws -> Guildhall_V1_PairWallResponse {
        submittedPairings.append(submission)
        return try pairHandler(submission)
    }

    func getWallSnapshot(wallToken: String) async throws -> Guildhall_V1_WallSnapshot? {
        snapshotCalls += 1
        return try snapshotHandler(wallToken, currentServerMode)
    }
}

private struct ConformanceFixtureFile: Decodable {
    struct Step: Decodable {
        let step: Int
        let comment: String
        let frame: AnyJSONValue
        let expect_state: ExpectWallState
    }

    struct ExpectWallState: Decodable {
        let topic: String
        let has_snapshot: Bool
        let last_seq: Int64
        let last_outcome: String
        let needs_resync: Bool
        let resync_reason: String
        let mode: String
        let scope: String
        let language: String
        let generated_at: Int64
        let projects: [WallProjectState]
        let threads: [WallThreadState]
        let queue: WallQueueState?
    }

    let name: String
    let topic: String
    let frames: [Step]
}

private enum AnyJSONValue: Decodable {
    case object([String: AnyJSONValue])
    case array([AnyJSONValue])
    case string(String)
    case number(Double)
    case bool(Bool)
    case null

    init(from decoder: Decoder) throws {
        let container = try decoder.singleValueContainer()
        if container.decodeNil() {
            self = .null
        } else if let b = try? container.decode(Bool.self) {
            self = .bool(b)
        } else if let n = try? container.decode(Double.self) {
            self = .number(n)
        } else if let s = try? container.decode(String.self) {
            self = .string(s)
        } else if let arr = try? container.decode([AnyJSONValue].self) {
            self = .array(arr)
        } else if let obj = try? container.decode([String: AnyJSONValue].self) {
            self = .object(obj)
        } else {
            throw DecodingError.dataCorruptedError(in: container, debugDescription: "Unsupported JSON value")
        }
    }

    func toFoundationObject() -> Any {
        switch self {
        case .object(let dict): return dict.mapValues { $0.toFoundationObject() }
        case .array(let arr): return arr.map { $0.toFoundationObject() }
        case .string(let s): return s
        case .number(let n): return n
        case .bool(let b): return b
        case .null: return NSNull()
        }
    }
}

@MainActor
final class WP310WallStoreConformanceAndModesTests: XCTestCase {
    private static func makeDaytimeClock() -> (@Sendable () -> Date, Calendar) {
        var cal = Calendar(identifier: .gregorian)
        cal.timeZone = TimeZone(secondsFromGMT: 0) ?? .current
        let date = cal.date(from: DateComponents(year: 2026, month: 12, day: 13, hour: 14, minute: 0))!
        return ({ date }, cal)
    }

    nonisolated private static func makeSampleWallSnapshotProto(
        mode: Guildhall_V1_WallMode,
        includeText: Bool = true
    ) -> Guildhall_V1_WallSnapshot {
        var snap = Guildhall_V1_WallSnapshot()
        snap.mode = mode
        snap.scope = "all"
        snap.language = "en"
        snap.generatedAt = 1_797_120_005_000

        var proj = Guildhall_V1_WallProject()
        proj.projectID = "prj_01"
        proj.name = "Guild Hall Core"
        proj.stage = "development"
        proj.openThreads = 2
        proj.runningTurns = 1
        snap.projects = [proj]

        var thread = Guildhall_V1_WallThread()
        thread.threadID = "thr_shared_01"
        thread.projectID = "prj_01"
        thread.title = "Implement tvOS SpriteKit wall"
        thread.status = "running"
        thread.activeMemberNames = ["Lin", "Kai"]
        thread.updatedAt = 1_797_120_004_000

        if includeText {
            var line1 = Guildhall_V1_WallLine()
            line1.senderName = "Lin"
            line1.text = "Shared message text: please verify 60fps SpriteKit differential updates."
            line1.at = 1_797_120_001_000
            line1.isAgent = false

            var line2 = Guildhall_V1_WallLine()
            line2.senderName = "Hermes"
            line2.text = "```swift\nlet fps = 60\n```"
            line2.at = 1_797_120_003_000
            line2.isAgent = true

            thread.recent = [line1, line2]
        }
        snap.threads = [thread]

        var queue = Guildhall_V1_WallQueue()
        queue.length = 2
        queue.runningJobID = "job_tv_01"
        queue.runningTitle = "Archive GuildHallTV"
        queue.runningRouteLabel = "cloud: mac-runner-01"
        queue.logTail = includeText ? ["Compiling WallScene.swift...", "Linking GuildHallTV..."] : []
        queue.heavyWindowStart = "22:30"
        queue.heavyWindowEnd = "03:30"
        queue.heavyWindowActive = false
        snap.queue = queue

        return snap
    }

    // MARK: - 1. Official Conformance Fixture `13_wall_modes_and_privacy.json`

    func testConformance13WallModesAndPrivacy() throws {
        // Resolve repo root relative to this test file:
        // apple/GuildHallTV/Tests/GuildHallTVTests/<this file> -> repo root is 4 levels up.
        let testFileURL = URL(fileURLWithPath: #filePath)
        let repoRoot = testFileURL
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
        let fixtureURL = repoRoot.appendingPathComponent("contracts/conformance/13_wall_modes_and_privacy.json")
        let data = try Data(contentsOf: fixtureURL)
        let fixture = try JSONDecoder().decode(ConformanceFixtureFile.self, from: data)
        XCTAssertEqual(fixture.name, "13_wall_modes_and_privacy")
        XCTAssertEqual(fixture.frames.count, 6)

        let (clock, cal) = Self.makeDaytimeClock()
        let store = TVWallStore(initialLocale: .en, ambientStart: nil, calendar: cal, nowProvider: clock)

        for step in fixture.frames {
            let frameData = try JSONSerialization.data(withJSONObject: step.frame.toFoundationObject())
            let protoFrame = try GuildProtoCodec.decodeServerFrame(jsonData: frameData)
            let state = store.applyFrame(protoFrame)
            let exp = step.expect_state

            XCTAssertEqual(state.base.topic, exp.topic, "step \(step.step)")
            XCTAssertEqual(state.base.hasSnapshot, exp.has_snapshot, "step \(step.step)")
            XCTAssertEqual(state.base.lastSeq, exp.last_seq, "step \(step.step)")
            XCTAssertEqual(state.base.lastOutcome.rawValue, exp.last_outcome, "step \(step.step)")
            XCTAssertEqual(state.base.needsResync, exp.needs_resync, "step \(step.step)")
            XCTAssertEqual(state.base.resyncReason, exp.resync_reason, "step \(step.step)")
            XCTAssertEqual(state.mode, exp.mode, "step \(step.step)")
            XCTAssertEqual(state.scope, exp.scope, "step \(step.step)")
            XCTAssertEqual(state.language, exp.language, "step \(step.step)")
            XCTAssertEqual(state.generatedAt, exp.generated_at, "step \(step.step)")
            XCTAssertEqual(state.projects, exp.projects, "step \(step.step)")
            XCTAssertEqual(state.threads, exp.threads, "step \(step.step)")
            XCTAssertEqual(state.queue, exp.queue, "step \(step.step)")
        }

        // Verify final step 6 is WALL_MODE_AMBIENT with zero recent text, zero titles, zero log tail.
        XCTAssertEqual(store.configuredMode, .ambient)
        XCTAssertEqual(store.effectiveMode, .ambient)
        XCTAssertTrue(store.visibleThreads.allSatisfy { $0.title.isEmpty && $0.recent.isEmpty })
        XCTAssertTrue((store.visibleQueue?.base.logTail ?? []).isEmpty)
    }

    // MARK: - 2. Freshly Paired Wall Defaults to `full` + Switch to `summary` Removes Text in < 2 s

    func testFreshlyPairedWallDefaultsToFullAndSwitchToSummaryRemovesTextWithin2Seconds() async throws {
        let (clock, cal) = Self.makeDaytimeClock()
        let credStore = InMemoryWallCredentialStore()
        let snapCache = InMemoryWallSnapshotCache()
        let store = TVWallStore(initialLocale: .en, ambientStart: "19:00", calendar: cal, nowProvider: clock)
        let scene = WallScene(colorScheme: .dark)

        let transport = MockWallRPCTransport(
            initialServerMode: .unspecified,
            pairHandler: { sub in
                var dev = Guildhall_V1_WallDevice()
                dev.id = "wall_tv_01"
                dev.name = sub.name
                dev.scope = sub.scope
                dev.mode = .unspecified // Verify unspecified server mode defaults to `full` (R51)
                dev.ambientStart = "19:00"
                var resp = Guildhall_V1_PairWallResponse()
                resp.wall = dev
                resp.wallToken = "wtok_live_tvos_01"
                return resp
            },
            snapshotHandler: { _, mode in
                Self.makeSampleWallSnapshotProto(mode: mode, includeText: true)
            }
        )

        let pairing = WallPairingController(
            hubBaseURL: "https://hub.example.ts.net",
            locale: .en,
            credentialStore: credStore,
            snapshotCache: snapCache,
            rpcTransport: transport,
            nowProvider: clock
        )

        pairing.boot(into: store)
        XCTAssertEqual(pairing.phase, .unpaired)
        XCTAssertTrue(WallPairingCode.isValid(pairing.activePairingCode))

        let pairedOK = await pairing.submitPairing(code: pairing.activePairingCode, into: store)
        XCTAssertTrue(pairedOK)
        XCTAssertEqual(pairing.phase, .connected)
        XCTAssertEqual(try credStore.load()?.wallToken, "wtok_live_tvos_01")

        // Freshly paired wall MUST default to `full` mode displaying shared-thread message text!
        XCTAssertEqual(store.configuredMode, .full)
        XCTAssertEqual(store.effectiveMode, .full)
        XCTAssertEqual(store.visibleThreads.count, 1)
        XCTAssertFalse(store.visibleThreads[0].recent.isEmpty)
        XCTAssertTrue(store.visibleThreads[0].recent[0].text.contains("Shared message text"))

        scene.applySnapshot(store.makeRenderSnapshot())
        let fullTexts = scene.renderedTexts.joined(separator: "\n")
        XCTAssertTrue(fullTexts.contains("Implement tvOS SpriteKit wall"))
        XCTAssertTrue(fullTexts.contains("Shared message text"))
        XCTAssertTrue(fullTexts.contains("Compiling WallScene.swift"))

        // Now simulate admin switching wall to `summary` in P18 › Walls:
        // Hub emits Resync(permission_changed) -> wall immediately fetches summary snapshot and updates WallScene.
        await transport.setServerMode(.summary)

        let switchDone = expectation(description: "summary resync applied")
        store.onResyncRequested = { _ in
            if let fresh = try? await transport.getWallSnapshot(wallToken: "wtok_live_tvos_01") {
                store.applySnapshotProto(fresh, seq: 2)
                scene.applySnapshot(store.makeRenderSnapshot())
                switchDone.fulfill()
            }
        }

        let wallStartNs = DispatchTime.now().uptimeNanoseconds
        var resync = Guildhall_V1_Resync()
        resync.topic = StreamTopic.wall
        resync.reason = "permission_changed"
        var resyncFrame = Guildhall_V1_ServerFrame()
        resyncFrame.resync = resync
        store.applyFrame(resyncFrame)

        await fulfillment(of: [switchDone], timeout: 2.0)
        let wallElapsedMs = Double(DispatchTime.now().uptimeNanoseconds &- wallStartNs) / 1_000_000.0

        // MUST complete well under the 2 s acceptance threshold!
        XCTAssertLessThan(wallElapsedMs, WallConstants.modeSwitchLatencyBudgetMs)
        XCTAssertNotNil(store.lastModeSwitchLatencyMs)
        XCTAssertLessThan(store.lastModeSwitchLatencyMs ?? 9999, WallConstants.modeSwitchLatencyBudgetMs)

        // ALL message text, thread titles, and build log tail MUST be gone in summary mode!
        XCTAssertEqual(store.configuredMode, .summary)
        XCTAssertEqual(store.effectiveMode, .summary)
        XCTAssertTrue(store.visibleThreads.allSatisfy { $0.title.isEmpty && $0.recent.isEmpty })
        XCTAssertTrue((store.visibleQueue?.base.logTail ?? []).isEmpty)

        let summaryTexts = scene.renderedTexts.joined(separator: "\n")
        XCTAssertFalse(summaryTexts.contains("Shared message text"))
        XCTAssertFalse(summaryTexts.contains("Implement tvOS SpriteKit wall"))
        XCTAssertFalse(summaryTexts.contains("Compiling WallScene.swift"))
        XCTAssertFalse(summaryTexts.contains("let fps = 60"))
        // Counts and stage/step metadata remain visible.
        XCTAssertTrue(summaryTexts.contains("Step "))
        XCTAssertTrue(summaryTexts.contains("Summary mode"))

        // Switching back to `full` restores shared message text immediately.
        store.applySnapshotProto(Self.makeSampleWallSnapshotProto(mode: .full, includeText: true), seq: 3)
        scene.applySnapshot(store.makeRenderSnapshot())
        XCTAssertEqual(store.effectiveMode, .full)
        XCTAssertTrue(scene.renderedTexts.joined(separator: "\n").contains("Shared message text"))
    }

    // MARK: - 3. D2 Privacy Invariant Across `full`, `summary`, and `ambient` + Output Sanitizer

    func testD2PrivateThreadsNeverAppearInFullSummaryOrAmbient() {
        let (clock, cal) = Self.makeDaytimeClock()
        let store = TVWallStore(initialLocale: .en, ambientStart: nil, calendar: cal, nowProvider: clock)
        let scene = WallScene(colorScheme: .dark)

        let secretCanary = "PRIVATE_CANARY_NEVER_SHOW_ON_WALL"
        let sharedThread = WallThreadRenderItem(
            threadID: "thr_shared_ok",
            projectID: "prj_01",
            title: "Public roadmap review",
            status: "running",
            activeMemberNames: ["Lin"],
            recent: [
                WallLineState(
                    senderName: "Lin",
                    text: "Shared update with leaked sk-ant-api03-1234567890ABCDEF and 10.0.4.22 at hub.ts.net",
                    at: 1_797_120_000_000,
                    isAgent: false
                ),
            ],
            updatedAt: 1_797_120_000_000,
            visibility: "shared",
            isPrivate: false
        )
        let privateFlagThread = WallThreadRenderItem(
            threadID: "thr_priv_flag",
            projectID: "prj_01",
            title: secretCanary,
            status: "running",
            recent: [WallLineState(senderName: "Alice", text: secretCanary, at: 1_797_120_000_000, isAgent: false)],
            updatedAt: 1_797_120_001_000,
            visibility: "shared",
            isPrivate: true
        )
        let privateVisThread = WallThreadRenderItem(
            threadID: "thr_priv_vis",
            projectID: "prj_01",
            title: secretCanary,
            status: "waiting",
            recent: [WallLineState(senderName: "Bob", text: secretCanary, at: 1_797_120_000_000, isAgent: false)],
            updatedAt: 1_797_120_002_000,
            visibility: "private",
            isPrivate: false
        )
        let privateIDThread = WallThreadRenderItem(
            threadID: "thr_priv_set",
            projectID: "prj_01",
            title: secretCanary,
            status: "running",
            recent: [WallLineState(senderName: "Eve", text: secretCanary, at: 1_797_120_000_000, isAgent: false)],
            updatedAt: 1_797_120_003_000,
            visibility: "shared",
            isPrivate: false
        )

        store.privateThreadIDs = ["thr_priv_set"]
        store.applySnapshotProto(Self.makeSampleWallSnapshotProto(mode: .full, includeText: true), seq: 1)
        store.setRichThreads([sharedThread, privateFlagThread, privateVisThread, privateIDThread])
        store.setExtendedQueue(WallQueueRenderInput(
            base: WallQueueState(
                length: 2,
                runningJobID: "job_01",
                runningTitle: "Build shared app",
                runningRouteLabel: "hub",
                logTail: ["ok"],
                heavyWindowStart: "22:00",
                heavyWindowEnd: "02:00"
            ),
            nextQueued: [
                WallQueuedJobSummary(jobID: "job_priv", kind: "build", title: secretCanary, routeLabel: "hub", position: 1, visibility: "private"),
                WallQueuedJobSummary(jobID: "job_pub", kind: "test", title: "Public suite", routeLabel: "cloud: gh-mac-1", position: 2, visibility: "shared"),
            ]
        ))

        for mode in WallEffectiveMode.allCases {
            store.applyAdminModeSwitch(mode)

            // Layer 1: TVWallStore
            XCTAssertEqual(store.visibleThreads.map(\.threadID), ["thr_shared_ok"], "mode \(mode)")
            XCTAssertFalse(store.visibleThreads.contains { $0.threadID.hasPrefix("thr_priv") }, "mode \(mode)")
            XCTAssertEqual(store.visibleQueue?.nextQueued.map(\.jobID), ["job_pub"], "mode \(mode)")

            // Layer 2: WallLayoutEngine (even if caller passes raw unfiltered threads directly!)
            let directLayout = WallLayoutEngine.compute(
                mode: mode,
                projects: store.visibleProjects,
                threads: [sharedThread, privateFlagThread, privateVisThread, privateIDThread],
                privateThreadIDs: ["thr_priv_set"]
            )
            XCTAssertEqual(directLayout.threads.map(\.thread.threadID), ["thr_shared_ok"], "layout mode \(mode)")

            // Layer 3: WallScene (even if given an unprojected snapshot directly!)
            let rawPoisonedSnap = WallRenderSnapshot(
                revision: store.stateRevision + 100 + UInt64(mode.hashValue & 0xFF),
                configuredMode: mode,
                effectiveMode: mode,
                locale: .en,
                scope: "all",
                projects: store.visibleProjects,
                threads: [sharedThread, privateFlagThread, privateVisThread, privateIDThread],
                queue: store.visibleQueue,
                headerCounts: store.headerCounts,
                pulses: [],
                tickerItems: [],
                ambientData: store.makeRenderSnapshot().ambientData,
                generatedAtMs: 1_797_120_005_000,
                connectionPhase: .connected
            )
            scene.applySnapshot(rawPoisonedSnap, privateThreadIDs: ["thr_priv_set"], forceUpdate: true)

            let rendered = scene.renderedTexts.joined(separator: "\n")
            XCTAssertFalse(rendered.contains(secretCanary), "private text leaked in mode \(mode)")
            XCTAssertFalse(scene.threadNodeIDs.contains("thr_priv_flag"), "mode \(mode)")
            XCTAssertFalse(scene.threadNodeIDs.contains("thr_priv_vis"), "mode \(mode)")
            XCTAssertFalse(scene.threadNodeIDs.contains("thr_priv_set"), "mode \(mode)")

            if mode == .full {
                // Verify C34 output sanitizer masked API key, internal IP, and internal hostname!
                XCTAssertFalse(rendered.contains("sk-ant-api03-1234567890ABCDEF"))
                XCTAssertFalse(rendered.contains("10.0.4.22"))
                XCTAssertFalse(rendered.contains("hub.ts.net"))
                XCTAssertTrue(rendered.contains("[redacted:api_key]"))
            }
        }
    }

    // MARK: - 4. Pairing Validation, Revocation Wipe, and `wall_on_hub` Guidance

    func testPairingRevocationWipesCredentialAndSnapshotAndShowsRevokedScreen() async throws {
        let (clock, cal) = Self.makeDaytimeClock()
        let credStore = InMemoryWallCredentialStore()
        let snapCache = InMemoryWallSnapshotCache()
        let store = TVWallStore(initialLocale: .en, ambientStart: "19:00", calendar: cal, nowProvider: clock)

        let transport = MockWallRPCTransport(
            pairHandler: { sub in
                var dev = Guildhall_V1_WallDevice()
                dev.id = "wall_rev_01"
                dev.name = sub.name
                dev.mode = .full
                var resp = Guildhall_V1_PairWallResponse()
                resp.wall = dev
                resp.wallToken = "wtok_secret_999"
                return resp
            },
            snapshotHandler: { _, _ in Self.makeSampleWallSnapshotProto(mode: .full) }
        )

        let pairing = WallPairingController(
            hubBaseURL: "https://hub.example.ts.net",
            locale: .en,
            credentialStore: credStore,
            snapshotCache: snapCache,
            rpcTransport: transport,
            nowProvider: clock
        )

        // Invalid pairing code rejected cleanly.
        let badResult = await pairing.submitPairing(code: "00II11", into: store)
        XCTAssertFalse(badResult)
        XCTAssertNotNil(pairing.pairingErrorMessage)

        // Valid 6-char code with dashes/spaces normalizes & pairs cleanly.
        let ok = await pairing.submitPairing(code: "ab2-3cd", into: store)
        XCTAssertTrue(ok)
        XCTAssertNotNil(try credStore.load())
        XCTAssertNotNil(snapCache.load())
        XCTAssertTrue(store.rawState.base.hasSnapshot)

        // Simulate 4003 WebSocket revocation!
        pairing.updateStreamPhase(.revoked, store: store)
        XCTAssertEqual(pairing.phase, .revoked)
        XCTAssertTrue(pairing.revokedNoticeVisible)
        XCTAssertNil(pairing.credential)
        XCTAssertNil(try credStore.load(), "Keychain wall token MUST be wiped on revoke")
        XCTAssertNil(snapCache.load(), "Cached wall snapshot MUST be wiped on revoke")
        XCTAssertFalse(store.rawState.base.hasSnapshot, "TVWallStore MUST be reset on revoke")
        XCTAssertTrue(WallPairingCode.isValid(pairing.activePairingCode))
    }

    func testWallOnHubRefusalShowsFriendlyGuidanceWithoutRawCode() async {
        let (clock, cal) = Self.makeDaytimeClock()
        let store = TVWallStore(initialLocale: .zhHans, ambientStart: nil, calendar: cal, nowProvider: clock)

        let transport = MockWallRPCTransport(
            pairHandler: { _ in
                throw GuildError(
                    code: .failedPrecondition,
                    reason: .wallOnHub,
                    message: "wall_on_hub",
                    params: ["wall_url": "https://hub.local/wall/"]
                )
            },
            snapshotHandler: { _, _ in nil }
        )

        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let pairing = WallPairingController(
                hubBaseURL: "https://hub.local",
                locale: locale,
                rpcTransport: transport,
                nowProvider: clock
            )
            let ok = await pairing.submitPairing(code: "ABCDEF", into: store)
            XCTAssertFalse(ok)
            XCTAssertEqual(pairing.phase, .hubBlocked)
            guard let guidance = pairing.hubBlockedGuidance else {
                XCTFail("Expected friendly hub guidance for \(locale)")
                continue
            }
            XCTAssertFalse(guidance.title.contains("wall_on_hub"))
            XCTAssertFalse(guidance.body.contains("wall_on_hub"))
            XCTAssertTrue(guidance.body.contains("https://hub.local/wall/"))
            XCTAssertTrue(guidance.body.contains("Apple TV"))
        }
    }

    // MARK: - 5. Two-Wall Per-Device Isolation (`full` vs `summary`) & Real GRDB Snapshot Cache Wipe

    func testTwoWallsPerDeviceModeIsolationAndGRDBSnapshotCachePersistence() throws {
        let (clock, cal) = Self.makeDaytimeClock()
        let fullStore = TVWallStore(initialLocale: .en, ambientStart: nil, calendar: cal, nowProvider: clock)
        let summaryStore = TVWallStore(initialLocale: .en, ambientStart: nil, calendar: cal, nowProvider: clock)
        let fullScene = WallScene(colorScheme: .dark)
        let summaryScene = WallScene(colorScheme: .dark)

        fullStore.applySnapshotProto(Self.makeSampleWallSnapshotProto(mode: .full, includeText: true), seq: 1)
        summaryStore.applySnapshotProto(Self.makeSampleWallSnapshotProto(mode: .summary, includeText: true), seq: 1)

        fullScene.applySnapshot(fullStore.makeRenderSnapshot())
        summaryScene.applySnapshot(summaryStore.makeRenderSnapshot())

        let fullText = fullScene.renderedTexts.joined(separator: "\n")
        let summaryText = summaryScene.renderedTexts.joined(separator: "\n")

        XCTAssertTrue(fullText.contains("Shared message text"))
        XCTAssertTrue(fullText.contains("Compiling WallScene.swift"))
        XCTAssertFalse(summaryText.contains("Shared message text"))
        XCTAssertFalse(summaryText.contains("Implement tvOS SpriteKit wall"))
        XCTAssertFalse(summaryText.contains("Compiling WallScene.swift"))

        // Real GRDB SQLite snapshot cache round-trip & wipe on revoke (Master Plan C33).
        let db = try GuildCacheDatabase(inMemory: true)
        let grdbCache = GRDBWallSnapshotCache(database: db)
        grdbCache.save(fullStore.rawState)

        let reloaded = try XCTUnwrap(grdbCache.load())
        XCTAssertTrue(reloaded.base.hasSnapshot)
        XCTAssertEqual(reloaded.mode, "WALL_MODE_FULL")
        XCTAssertEqual(reloaded.threads.count, 1)
        XCTAssertEqual(reloaded.threads[0].threadID, "thr_shared_01")

        let restoredStore = TVWallStore(initialLocale: .en, ambientStart: nil, calendar: cal, nowProvider: clock)
        restoredStore.restoreCachedState(reloaded)
        XCTAssertEqual(restoredStore.visibleThreads.count, 1)
        XCTAssertEqual(restoredStore.effectiveMode, .full)

        let pairing = WallPairingController(
            credentialStore: InMemoryWallCredentialStore(),
            snapshotCache: grdbCache,
            nowProvider: clock
        )
        pairing.handleRevoked(store: restoredStore)
        XCTAssertNil(grdbCache.load(), "GRDB cached wall snapshot MUST be deleted on revoke")
        XCTAssertFalse(restoredStore.rawState.base.hasSnapshot)
    }
}
