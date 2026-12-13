// GuildHallIOSTests — Comprehensive Swift Testing acceptance suite covering
// WP-203, WP-204, WP-205, WP-206, WP-307, and WP-207.
// Verifies:
// - All 28 non-TV iOS pages reachable in router in both `en` & `zh-Hans` (zero `zh-CN`, zero hardcoded 01:00/05:00, zero "Approve", zero Q17 banner)
// - 30s background WebSocket close, foreground reconnect/replay, BGAppRefreshTask hourly registration & refresh
// - P01 Privacy Notice Gate blocking Home until AcceptPrivacyNotice & re-blocking on new version
// - Crash reporter strict allowlist & zero network requests on member opt-out OR admin switch off
// - P05 streaming 60fps coalescing, shared message queue edit/withdraw/steer/stop, merge_same_sender, dynamic window banners
// - P07 Windows signing labels ("Unsigned", "Test-signed, internal only") & `cloud: <runner>` route labels
// - P12 cancel own job & P22 optimistic version conflict resolution
// - P18 Level-E all 5 WP-195 emergency actions w/ real CryptoKit P-256 biometric re-auth, cancel no-op, offline refusal, super_admin kill-switch gate, audit row with device & client
// - P17 diagnostics delete syncing removal from P18 › Diagnostics + Unlimited default budgets
// - WP-207 `developer_account_unconfirmed` < 5 s precheck & Packaging hygiene.

import CryptoKit
import Foundation
import GuildHallIOSApp
import GuildHallIOSCore
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Test Doubles

private final class RecordingSocketController: SocketLifecycleController, @unchecked Sendable {
    private let lock = NSLock()
    private var _connectCalls = 0
    private var _closeCalls = 0

    var connectCalls: Int { lock.withLock { _connectCalls } }
    var closeCalls: Int { lock.withLock { _closeCalls } }

    func connectAndReplay() async {
        lock.withLock { _connectCalls += 1 }
    }

    func closeForBackground() async {
        lock.withLock { _closeCalls += 1 }
    }
}

private final class FakeBackgroundRefreshScheduler: BackgroundRefreshScheduling, @unchecked Sendable {
    private let lock = NSLock()
    private var _registeredIDs: [String] = []
    private var _scheduled: [(String, TimeInterval)] = []
    private var _handler: (@Sendable () async -> Bool)?

    var registeredIDs: [String] { lock.withLock { _registeredIDs } }
    var scheduled: [(String, TimeInterval)] { lock.withLock { _scheduled } }

    func register(taskIdentifier: String, handler: @escaping @Sendable () async -> Bool) -> Bool {
        lock.withLock {
            _registeredIDs.append(taskIdentifier)
            _handler = handler
        }
        return true
    }

    func scheduleNextRefresh(taskIdentifier: String, earliestIntervalSeconds: TimeInterval) throws {
        lock.withLock {
            _scheduled.append((taskIdentifier, earliestIntervalSeconds))
        }
    }

    func triggerRegisteredTask() async -> Bool {
        let handler = lock.withLock { _handler }
        return await handler?() ?? false
    }
}

private final class RecordingCrashTransport: CrashTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var _payloads: [(payload: CrashReportPayload, clientKind: String)] = []

    var payloads: [(payload: CrashReportPayload, clientKind: String)] {
        lock.withLock { _payloads }
    }

    func postCrash(
        payload: CrashReportPayload,
        hubBaseURL: URL,
        accessToken: String,
        clientKind: String
    ) async throws -> CrashUploadResponse {
        lock.withLock {
            _payloads.append((payload, clientKind))
        }
        return CrashUploadResponse(id: GuildULID.generate(prefix: "err_"), stackHash: "hash_ios", symbolicated: false)
    }
}

private final class RecordingEmergencyGateway: IOSEmergencyAdminGateway, @unchecked Sendable {
    private let lock = NSLock()
    private var _calls: [(action: IOSEmergencyAction, proof: IOSBiometricReauthProof)] = []

    var calls: [(action: IOSEmergencyAction, proof: IOSBiometricReauthProof)] {
        lock.withLock { _calls }
    }

    func execute(action: IOSEmergencyAction, proof: IOSBiometricReauthProof) async throws {
        lock.withLock {
            _calls.append((action, proof))
        }
    }
}

// MARK: - WP-203 & WP-307: Complete 28-Page Bilingual Inventory, Hygiene & Adaptive Navigation

@Suite("WP-203 & WP-307 · 28-Page Inventory, Bilingual Hygiene, Adaptive Shell, Deep Links")
struct IOSInventoryAndShellTests {
    @Test("All 28 non-TV iOS pages exist, route cleanly, and have non-empty en & zh-Hans titles")
    @MainActor
    func all28PagesReachableBilingual() {
        #expect(IOSPageID.allCases.count == 28)
        let coordinator = IOSAppCoordinator()

        for page in IOSPageID.allCases {
            let en = page.localizedTitle(locale: .en)
            let zh = page.localizedTitle(locale: .zhHans)
            #expect(!en.isEmpty && en != page.titleKey, "Missing en title for \(page.rawValue)")
            #expect(!zh.isEmpty && zh != page.titleKey, "Missing zh-Hans title for \(page.rawValue)")

            let route = page.canonicalRoute
            #expect(route.pageID == page)
            coordinator.navigate(to: route)
            #expect(coordinator.selectedRoute == route)

            // Verify view instantiation compiles & binds cleanly for every single page.
            _ = IOSRouteDestinationView(route: route, coordinator: coordinator) { _ in }
        }

        // Verify access levels strictly match Dev Plan §14.1 (`ios` column).
        #expect(IOSPageID.p08.accessLevel == .readOnly)
        #expect(IOSPageID.p11.accessLevel == .readOnly)
        #expect(IOSPageID.p18.accessLevel == .emergency)
        #expect(IOSPageID.p19.accessLevel == .readOnly)
        #expect(IOSPageID.p20.accessLevel == .readOnly)
        #expect(IOSPageID.p28.accessLevel == .desktopOnlyMessage)
    }

    @Test("Compact iPhone has 5 tabs (Home, Projects, Runs, Inbox, More) & iPadOS has NavigationSplitView sidebar")
    @MainActor
    func adaptiveShellTabsAndSidebar() {
        #expect(IOSTab.allCases == [.home, .projects, .runs, .inbox, .more])
        for tab in IOSTab.allCases {
            #expect(!tab.title(locale: .en).isEmpty)
            #expect(!tab.title(locale: .zhHans).isEmpty)
        }

        let adminRoles = IOSMemberRoleSet(
            roleNames: [Guildhall_V1_Role.admin.protoEnumName, Guildhall_V1_Role.superAdmin.protoEnumName],
            isOwner: true
        )
        let adminSections = IOSNavigationCatalog.sidebarSections(for: adminRoles)
        #expect(adminSections.contains { $0.section == .admin })

        let memberRoles = IOSMemberRoleSet(roleNames: [Guildhall_V1_Role.member.protoEnumName], isOwner: false)
        let memberAdminItems = IOSNavigationCatalog.sidebarSections(for: memberRoles)
            .first(where: { $0.section == .admin })?.items ?? []
        #expect(!memberAdminItems.contains { $0.id == "p18" })
        #expect(!memberAdminItems.contains { $0.id == "p20" })

        let coordinator = IOSAppCoordinator()
        _ = GuildHallIOSRootView(coordinator: coordinator, layoutOverride: .compactPhone)
        _ = GuildHallIOSRootView(coordinator: coordinator, layoutOverride: .regularPad)
    }

    @Test("IOSL10n enforces zero hardcoded 01:00/05:00, zero zh-CN, zero Approve button, zero Q17 banner")
    func bilingualSupplementHygiene() {
        for key in IOSL10n.supplementKeys {
            guard let entry = IOSL10n.supplementEntry(for: key) else {
                Issue.record("Missing entry for \(key)")
                continue
            }
            for text in [entry.en, entry.zhHans] {
                #expect(!text.contains("01:00"), "Hardcoded 01:00 in \(key): \(text)")
                #expect(!text.contains("05:00"), "Hardcoded 05:00 in \(key): \(text)")
                #expect(!text.contains("zh-CN"), "Disallowed zh-CN in \(key): \(text)")
                #expect(!text.contains("Q17"), "Disallowed Q17 banner in \(key): \(text)")
                #expect(text.trimmingCharacters(in: .whitespacesAndNewlines) != "Approve", "Disallowed Approve label in \(key)")
            }
        }
        #expect(IOSL10n.string("ios.setup.desktopOnlyTitle", locale: .en).contains("Mac or Windows"))
        #expect(IOSL10n.string("ios.setup.desktopOnlyTitle", locale: .zhHans).contains("Mac 或 Windows"))
    }

    @Test("Deep links parse both guildhall:// custom scheme and tailnet universal links")
    func deepLinkAndUniversalLinkRouting() {
        let custom = IOSRoute.from(url: URL(string: "guildhall://thread/thr_99?seq=42")!)
        #expect(custom == .thread(threadID: "thr_99", scrollToSeq: 42))

        let universal = IOSRoute.from(url: URL(string: "https://hub.tailnet.ts.net/thread/thr_99?seq=42")!)
        #expect(universal == .thread(threadID: "thr_99", scrollToSeq: 42))

        let signing = IOSRoute.from(url: URL(string: "guildhall://admin/p19/signing")!)
        #expect(signing == .adminPeople(tab: .signing))

        let alert = IOSRoute.from(url: URL(string: "guildhall://alert/alt_7")!)
        #expect(alert == .adminHub(tab: .health, alertID: "alt_7"))
    }
}

// MARK: - WP-203: Background 30s Socket Close, BGAppRefreshTask, P01 Privacy Gate, Crash Reporter, HubStatus

@Suite("WP-203 · Background Lifecycle, Privacy Notice Gate, Crash Reporter, HubStatusIndicator")
struct IOSWP203LifecycleAndSecurityTests {
    @Test("Background lifecycle closes WebSocket after 30s grace period, reconnects on foreground, and runs hourly BGAppRefreshTask")
    @MainActor
    func backgroundSocketCloseAndBGAppRefresh() async throws {
        let socket = RecordingSocketController()
        let scheduler = FakeBackgroundRefreshScheduler()
        let db = try GuildCacheDatabase(inMemory: true)
        let outbox = OutboxStore(database: db)
        _ = try outbox.enqueue(
            PendingMessageRecord(threadID: "thr_demo", text: "Offline message", createdAt: 1_000),
            kind: .message
        )

        final class SleepBox: @unchecked Sendable {
            private let lock = NSLock()
            private var values: [TimeInterval] = []
            func append(_ v: TimeInterval) { lock.withLock { values.append(v) } }
            var all: [TimeInterval] { lock.withLock { values } }
        }
        let recordedSleeps = SleepBox()
        let manager = BackgroundLifecycleManager(
            gracePeriodSeconds: 30.0,
            socketController: socket,
            refreshScheduler: scheduler,
            sleepFn: { seconds in
                recordedSleeps.append(seconds)
            },
            refreshWork: {
                let flushed = (try? await outbox.flush { _ in }) ?? 0
                return BackgroundRefreshOutcome(flushedOutboxCount: flushed, refreshedQueue: true, refreshedInbox: true, succeeded: true)
            }
        )

        #expect(manager.registerBackgroundRefresh())
        #expect(scheduler.registeredIDs == [BackgroundLifecycleManager.refreshTaskIdentifier])

        // Enter background -> waits 30s grace, then closes WebSocket & schedules >= 3600s refresh.
        await manager.handlePhaseChange(.background)
        await manager.waitForPendingGraceClosure()

        #expect(recordedSleeps.all == [30.0])
        #expect(manager.isSocketOpen == false)
        #expect(socket.closeCalls == 1)
        #expect(scheduler.scheduled.last?.1 == 3600.0)

        // Trigger BGAppRefreshTask -> flushes outbox and refreshes queue & inbox.
        let bgOK = await scheduler.triggerRegisteredTask()
        #expect(bgOK)
        #expect(manager.lastRefreshOutcome?.flushedOutboxCount == 1)
        #expect(manager.lastRefreshOutcome?.refreshedQueue == true)
        #expect(manager.lastRefreshOutcome?.refreshedInbox == true)
        #expect(try outbox.listPending().isEmpty)

        // Return to foreground -> reconnects and replays.
        await manager.handlePhaseChange(.active)
        #expect(manager.isSocketOpen == true)
        #expect(socket.connectCalls == 1)
        #expect(manager.foregroundReconnectCount == 1)
    }

    @Test("P01 Privacy Notice Gate blocks Home until AcceptPrivacyNotice and re-blocks on new version")
    @MainActor
    func privacyNoticeGateLifecycle() async {
        let gate = IOSPrivacyGateController(currentVersion: 1, ackedVersion: 0, clientKind: "ios", deviceID: "dev_iphone_1")
        #expect(gate.isBlockingHome == true)

        let acceptedV1 = await gate.acceptPrivacyNotice()
        #expect(acceptedV1 == true)
        #expect(gate.isBlockingHome == false)
        #expect(gate.ackedVersion == 1)
        #expect(gate.receipts.count == 1)
        #expect(gate.receipts[0].client == "ios")
        #expect(gate.receipts[0].deviceID == "dev_iphone_1")

        // Publishing version 2 re-blocks Home once until acknowledged again.
        gate.applyPublishedNotice(version: 2, textEn: "Updated notice v2", textZh: "更新隐私告知 v2")
        #expect(gate.isBlockingHome == true)

        let acceptedV2 = await gate.acceptPrivacyNotice()
        #expect(acceptedV2 == true)
        #expect(gate.isBlockingHome == false)
        #expect(gate.ackedVersion == 2)
        #expect(gate.receipts.count == 2)
    }

    @Test("Crash reporter uploads allowlist-only payload when ON and sends ZERO requests when member or admin switch is OFF")
    @MainActor
    func crashReporterOptOutAndAllowlist() async throws {
        let tempDir = FileManager.default.temporaryDirectory.appendingPathComponent("ios-crash-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let transport = RecordingCrashTransport()
        let reporter = IOSCrashReporter(
            localStore: LocalCrashReportStore(directoryURL: tempDir),
            transport: transport,
            memberEnabled: true,
            adminEnabled: true,
            platformKind: "ios"
        )
        let hubURL = URL(string: "http://127.0.0.1:8480")!

        // Default ON -> uploads strictly allowlisted JSON.
        #expect(reporter.memberEnabled == true)
        let outcomeOn = await reporter.captureCrash(
            stackTrace: "0 GuildHallIOSCore crashFrame()",
            errorCode: "TEST_CRASH",
            hubBaseURL: hubURL,
            accessToken: "tok_test"
        )
        guard case .uploaded = outcomeOn else {
            Issue.record("Expected crash upload when enabled")
            return
        }
        #expect(transport.payloads.count == 1)
        let encodedJSON = String(decoding: try transport.payloads[0].payload.encodedAllowlistJSON(), as: UTF8.self)
        #expect(encodedJSON.contains("\"app_version\""))
        #expect(encodedJSON.contains("\"stack_trace\""))
        #expect(!encodedJSON.contains("prompt"))
        #expect(!encodedJSON.contains("message"))
        #expect(!encodedJSON.contains("token"))

        // Member opt-out -> discards locally, ZERO network requests.
        reporter.updatePolicy(memberEnabled: false)
        let outcomeMemberOff = await reporter.captureCrash(
            stackTrace: "0 GuildHallIOSCore optedOut()",
            errorCode: "TEST_CRASH_2",
            hubBaseURL: hubURL,
            accessToken: "tok_test"
        )
        #expect(outcomeMemberOff == .discardedDisabled)
        #expect(transport.payloads.count == 1)

        // Member back ON, Admin master switch OFF -> discards locally, ZERO network requests.
        reporter.updatePolicy(memberEnabled: true, adminEnabled: false)
        let outcomeAdminOff = await reporter.captureCrash(
            stackTrace: "0 GuildHallIOSCore adminOff()",
            errorCode: "TEST_CRASH_3",
            hubBaseURL: hubURL,
            accessToken: "tok_test"
        )
        #expect(outcomeAdminOff == .discardedDisabled)
        #expect(transport.payloads.count == 1)
    }

    @Test("Global HubStatusIndicator is hidden when healthy, shows memory pressure in en/zh-Hans, and hides again when healthy")
    @MainActor
    func hubStatusIndicatorTransitions() {
        let store = HubStatusStore()
        var hubState = HubState()
        hubState.status = HubStatusState(degraded: [], affectsMe: [])
        store.apply(hubState)
        store.updateConnectionState(.connected(bootID: "b1", serverTimeMs: 1_000))

        #expect(IOSHubStatusPresentation.indicator(from: store, isAdmin: false).visible == false)

        // Force memory pressure -> chip appears with expected duration & action in both languages.
        hubState.status?.degraded = [DegradedReasonState(kind: Guildhall_V1_DegradedKind.memoryPressure.protoEnumName, since: 1_000)]
        store.apply(hubState)

        let degradedIndicator = IOSHubStatusPresentation.indicator(from: store, isAdmin: false)
        #expect(degradedIndicator.visible == true)
        #expect(degradedIndicator.primaryKind == Guildhall_V1_DegradedKind.memoryPressure.protoEnumName)

        let enCards = IOSHubStatusPresentation.reasonCards(hubStatusStore: store, isAdmin: false, locale: .en)
        let zhCards = IOSHubStatusPresentation.reasonCards(hubStatusStore: store, isAdmin: false, locale: .zhHans)
        #expect(enCards.count == 1)
        #expect(zhCards.count == 1)
        #expect(!enCards[0].title.isEmpty && !zhCards[0].title.isEmpty)

        // Clear memory pressure -> indicator hides again.
        hubState.status?.degraded = []
        store.apply(hubState)
        #expect(IOSHubStatusPresentation.indicator(from: store, isAdmin: false).visible == false)
    }
}

// MARK: - WP-204 & WP-205: Thread Streaming, Queue/Merge, Window Banners, Windows Signing, Cloud Routes, Board Conflict

@Suite("WP-204 & WP-205 · Thread Streaming/Queue, Window Banners, Signing Labels, Cancel Job, Board Conflict")
struct IOSWP204And205Tests {
    @Test("60fps streaming coalescer batches bursts within 16ms and publishes cleanly")
    @MainActor
    func streamingCoalescer60FPS() {
        let coalescer = IOSStreamingCoalescer()
        coalescer.append(delta: "Hello", nowMs: 100)
        coalescer.append(delta: " ", nowMs: 104)
        coalescer.append(delta: "Guild", nowMs: 110)
        #expect(coalescer.flushCount == 1)
        #expect(coalescer.renderedText == "Hello")

        coalescer.append(delta: " Hall", nowMs: 118)
        #expect(coalescer.flushCount == 2)
        #expect(coalescer.renderedText == "Hello Guild Hall")
    }

    @Test("Dynamic window banner uses configured 02:00-06:00 and live countdown with zero literal 01:00/05:00")
    func dynamicWindowBannerAndQueueETA() {
        let customWindow = WindowStatusState(
            enabled: true,
            effective: true,
            active: true,
            manual: false,
            start: "02:00",
            end: "06:00"
        )
        let enText = IOSBuildPresentation.windowBannerText(window: customWindow, isActive: true, remainingSeconds: 5_400, locale: .en)
        let zhText = IOSBuildPresentation.windowBannerText(window: customWindow, isActive: true, remainingSeconds: 5_400, locale: .zhHans)

        #expect(enText.contains("06:00"))
        #expect(zhText.contains("06:00"))
        #expect(!enText.contains("01:00") && !enText.contains("05:00"))
        #expect(!zhText.contains("01:00") && !zhText.contains("05:00"))

        // Manual "Run heavy jobs now" attribution.
        let manualWin = WindowStatusState(enabled: true, effective: true, active: true, manual: true, manualBy: "Taylor", manualAt: 1_700_000_000_000, start: "02:00", end: "06:00")
        let manualText = IOSBuildPresentation.windowBannerText(window: manualWin, isActive: true, remainingSeconds: 1_800, locale: .en)
        #expect(manualText.contains("Taylor"))

        // Queue ETA: >= 3 samples includes estimate, < 3 samples shows position only.
        let withETA = IOSBuildPresentation.queueETAText(position: 2, etaAtMs: 1_700_000_600_000, sampleCount: 10, locale: .en)
        let noETA = IOSBuildPresentation.queueETAText(position: 2, etaAtMs: 1_700_000_600_000, sampleCount: 2, locale: .en)
        #expect(withETA.contains("estimate"))
        #expect(noETA == "Position 2")
    }

    @Test("P05 shared queue edit/withdraw, merge_same_sender grouping, stop, and interrupted Continue/Restart")
    @MainActor
    func threadQueueMergeAndRespondActions() {
        let coordinator = IOSAppCoordinator()
        coordinator.runningTurnIDByThread["thr_demo"] = "trn_1"
        coordinator.mergeSameSenderEnabled = true

        let a1 = MessageRecord(id: "q1", threadID: "thr_demo", seq: 10, senderID: "mem_a", text: "Step 1")
        let a2 = MessageRecord(id: "q2", threadID: "thr_demo", seq: 11, senderID: "mem_a", text: "Step 2")
        let b1 = MessageRecord(id: "q3", threadID: "thr_demo", seq: 12, senderID: "mem_b", text: "Co-sender")
        let a3 = MessageRecord(id: "q4", threadID: "thr_demo", seq: 13, senderID: "mem_a", text: "Step 3")
        coordinator.queuedMessagesByThread["thr_demo"] = [a1, a2, b1, a3]

        let batches = IOSQueuedMessageBatch.group(queued: coordinator.queuedMessagesByThread["thr_demo"] ?? [], mergeSameSender: true)
        #expect(batches.count == 3)
        #expect(batches[0].messages.map(\.id) == ["q1", "q2"])
        #expect(batches[0].isMergedIntoSingleTurn == true)
        #expect(batches[1].messages.map(\.id) == ["q3"])
        #expect(batches[2].messages.map(\.id) == ["q4"])

        // Edit & withdraw queued messages.
        coordinator.editQueuedMessage(threadID: "thr_demo", messageID: "q1", newText: "Step 1 edited")
        #expect(coordinator.queuedMessagesByThread["thr_demo"]?.first?.text == "Step 1 edited")
        coordinator.withdrawQueuedMessage(threadID: "thr_demo", messageID: "q2")
        #expect(coordinator.queuedMessagesByThread["thr_demo"]?.map(\.id) == ["q1", "q3", "q4"])

        // Stop running turn & Continue interrupted thread.
        coordinator.stopRunningTurn(threadID: "thr_demo")
        #expect(coordinator.runningTurnIDByThread["thr_demo"] == nil)

        coordinator.interruptedByThread["thr_demo"] = InterruptedState(
            confirmed: [],
            uncertain: ["se_1: Post Feishu update"]
        )
        coordinator.resolveSideEffect(threadID: "thr_demo", effectID: "se_1: Post Feishu update", resolution: "done")
        #expect(coordinator.interruptedByThread["thr_demo"]?.uncertain.isEmpty == true)
        coordinator.continueInterruptedThread(threadID: "thr_demo")
        #expect(coordinator.interruptedByThread["thr_demo"] == nil)
        #expect(coordinator.runningTurnIDByThread["thr_demo"] != nil)

        // Private D2 thread creation defaults to Unlimited budget.
        let priv = coordinator.createThread(projectID: "prj_demo", title: "Secret scratch", isPrivate: true, backend: "hermes")
        #expect(priv.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName)
        #expect(priv.budgetCapMicro == nil)
    }

    @Test("P07 Windows signing labels, cloud: <runner> route labels, P12 cancel own job, and P22 board version conflict")
    @MainActor
    func buildsSigningLabelsCancelOwnJobAndBoardConflict() {
        let unsignedEn = IOSBuildPresentation.windowsSigningBadge(provider: "none", locale: .en)
        let unsignedZh = IOSBuildPresentation.windowsSigningBadge(provider: "none", locale: .zhHans)
        #expect(unsignedEn?.label == "Unsigned")
        #expect(unsignedZh?.label == "未签名")

        let testSignedEn = IOSBuildPresentation.windowsSigningBadge(provider: "self_signed_test", locale: .en)
        let testSignedZh = IOSBuildPresentation.windowsSigningBadge(provider: "self_signed_test", locale: .zhHans)
        #expect(testSignedEn?.label == "Test-signed, internal only")
        #expect(testSignedZh?.label == "测试签名，仅限内部使用")

        #expect(IOSBuildPresentation.windowsSigningBadge(provider: "local_pfx", locale: .en) == nil)

        let cloudRoute = IOSBuildPresentation.routeLabel(routeKind: "cloud", cloudRunnerName: "gh-ios-runner", locale: .en)
        #expect(cloudRoute.label == "cloud: gh-ios-runner")

        // Cancel own job vs another member's job as non-lead member.
        let coordinator = IOSAppCoordinator()
        coordinator.roles = IOSMemberRoleSet(roleNames: [Guildhall_V1_Role.member.protoEnumName], isOwner: false)
        #expect(coordinator.cancelBuildJob(jobID: "job_demo") == true)
        #expect(coordinator.buildJobs.first(where: { $0.id == "job_demo" })?.state == "cancelled")
        #expect(coordinator.cancelBuildJob(jobID: "job_win_unsigned") == false)

        // P22 Board optimistic version conflict handling.
        let staleMove = coordinator.moveBoardCard(cardID: "itm_demo", to: .done, expectedVersion: 1)
        #expect(staleMove == false)
        #expect(coordinator.activeBoardConflict != nil)
        #expect(coordinator.activeBoardConflict?.serverCard.version == 3)

        coordinator.resolveBoardConflict(keepMine: true)
        #expect(coordinator.activeBoardConflict == nil)
        #expect(coordinator.boardCards.first(where: { $0.id == "itm_demo" })?.column == .done)
        #expect(coordinator.boardCards.first(where: { $0.id == "itm_demo" })?.version == 4)
    }
}

// MARK: - WP-206: All 5 Level-E Emergency Actions (Biometric Re-auth, Cancel No-op, Audit, Offline), Diagnostics Sync, Ledger

@Suite("WP-206 · P18 Level-E Biometric Emergency Actions, P17 Diagnostics Sync, P24 Ledger Unlimited")
struct IOSWP206AdminAndSettingsTests {
    @Test("All 5 WP-195 emergency actions require confirmation + P-256 biometric signature + audit row with device & client")
    @MainActor
    func allFiveLevelEEmergencyActionsSucceedWithValidSignatures() async throws {
        let auth = DeterministicBiometricAuthenticator(mode: .succeed(.faceID))
        let gateway = RecordingEmergencyGateway()
        let emergency = IOSEmergencyAdminController(
            authenticator: auth,
            gateway: gateway,
            clientKind: "ios",
            deviceID: "dev_iphone_admin"
        )
        let coordinator = IOSAppCoordinator(emergencyController: emergency)

        let actions: [IOSEmergencyAction] = [
            .ackAlert(alertID: "alt_1", alertTitle: "Hub memory pressure warning", note: nil),
            .assignAlert(alertID: "alt_2", alertTitle: "win-node-01 disk low", toMemberID: "mem_alice", toMemberName: "Alice Chen", note: nil),
            .pauseQueue(reason: "Hotfix"),
            .resumeQueue,
            .runHeavyJobsNow(reason: "Urgent iOS build"),
            .drainNode(nodeID: "nod_win1", nodeName: "win-node-01"),
            .enableNode(nodeID: "nod_win1", nodeName: "win-node-01"),
            .killSwitch(on: true, scope: "all", reason: "Incident"),
            .killSwitch(on: false, scope: "all", reason: "Recovered"),
        ]

        for action in actions {
            // Confirm bilingual effect sentence & specific non-Approve primary button title.
            #expect(!action.effectSentence(locale: .en).isEmpty)
            #expect(!action.effectSentence(locale: .zhHans).isEmpty)
            #expect(action.primaryButtonTitle(locale: .en) != "Approve")
            #expect(action.primaryButtonTitle(locale: .en) != "OK")

            let opened = emergency.requestConfirmation(for: action, roles: coordinator.roles, isOnline: true, locale: .en)
            #expect(opened == true)
            if action.requiresStopWordConfirmation {
                emergency.typedStopWord = "STOP"
            }

            let audit = await emergency.confirmPendingAction(
                actorID: coordinator.currentMemberID,
                actorName: coordinator.currentMemberName,
                roles: coordinator.roles,
                isOnline: true,
                locale: .en
            ) { committed, rec in
                coordinator.applyCommittedEmergencyAction(committed, audit: rec)
            }

            guard let audit else {
                Issue.record("Expected audit record for \(action)")
                continue
            }
            #expect(audit.client == "ios")
            #expect(audit.deviceID == "dev_iphone_admin")
            #expect(audit.reauthKind == .faceID)

            // Verify cryptographic P-256 DER signature matches backend/internal/api/auth.go canonical payload!
            let lastCall = try #require(gateway.calls.last)
            let canonical = EmergencyActionHelper.signingPayload(
                procedure: lastCall.proof.procedure,
                idempotencyKey: lastCall.proof.idempotencyKey,
                unixMs: lastCall.proof.unixMs
            )
            let ecdsaSig = try P256.Signing.ECDSASignature(derRepresentation: lastCall.proof.signatureDER)
            #expect(auth.publicKey.isValidSignature(ecdsaSig, for: canonical))
        }

        #expect(gateway.calls.count == actions.count)
        #expect(emergency.auditEntries.count == actions.count)
        #expect(coordinator.alerts.first(where: { $0.id == "alt_1" })?.state == "acked")
        #expect(coordinator.alerts.first(where: { $0.id == "alt_2" })?.assignedTo == "Alice Chen")
        #expect(coordinator.isQueuePaused == false)
        #expect(coordinator.buildNodes.first(where: { $0.id == "nod_win1" })?.enabled == true)
        #expect(coordinator.killSwitchOn == false)
    }

    @Test("Cancelling confirmation sheet OR biometric re-auth changes NOTHING; offline refuses with 0 outbox entries; admin cannot release kill-switch scope all")
    @MainActor
    func emergencyCancelNoOpOfflineRefusalAndSuperAdminGate() async throws {
        let auth = DeterministicBiometricAuthenticator(mode: .cancel)
        let gateway = RecordingEmergencyGateway()
        let emergency = IOSEmergencyAdminController(authenticator: auth, gateway: gateway, clientKind: "ios", deviceID: "dev_iphone_2")
        let coordinator = IOSAppCoordinator(emergencyController: emergency)

        // 1. Cancelling confirmation sheet changes nothing.
        #expect(emergency.requestConfirmation(for: .pauseQueue(reason: "test"), roles: coordinator.roles, isOnline: true, locale: .en))
        emergency.cancelConfirmation()
        #expect(emergency.pendingAction == nil)
        #expect(coordinator.isQueuePaused == false)
        #expect(gateway.calls.isEmpty)
        #expect(emergency.auditEntries.isEmpty)

        // 2. Cancelling biometric prompt changes nothing.
        #expect(emergency.requestConfirmation(for: .pauseQueue(reason: "test"), roles: coordinator.roles, isOnline: true, locale: .en))
        let cancelledAudit = await emergency.confirmPendingAction(
            actorID: coordinator.currentMemberID,
            actorName: coordinator.currentMemberName,
            roles: coordinator.roles,
            isOnline: true,
            locale: .en
        ) { committed, rec in
            coordinator.applyCommittedEmergencyAction(committed, audit: rec)
        }
        #expect(cancelledAudit == nil)
        #expect(coordinator.isQueuePaused == false)
        #expect(gateway.calls.isEmpty)
        #expect(emergency.auditEntries.isEmpty)

        // 3. Offline attempt is refused immediately with 0 RPCs and 0 outbox entries (§16.11).
        auth.mode = .succeed(.touchID)
        let openedOffline = emergency.requestConfirmation(for: .pauseQueue(reason: "offline"), roles: coordinator.roles, isOnline: false, locale: .en)
        #expect(openedOffline == false)
        #expect(emergency.lastError == IOSL10n.string("ios.p18.error.offline", locale: .en))
        #expect(try coordinator.outboxStore.listPending().isEmpty)

        // Verify OutboxStore itself rejects emergencyAdminAction by construction.
        #expect(throws: OutboxError.emergencyActionForbidden) {
            try coordinator.outboxStore.enqueue(
                PendingMessageRecord(threadID: "hub", text: "pause", createdAt: 1),
                kind: .emergencyAdminAction
            )
        }

        // 4. Plain admin is refused releasing kill switch scope `all`; super_admin is allowed.
        let plainAdmin = IOSMemberRoleSet(roleNames: [Guildhall_V1_Role.admin.protoEnumName], isOwner: false)
        let releaseAll = IOSEmergencyAction.killSwitch(on: false, scope: "all", reason: "clear")
        #expect(emergency.requestConfirmation(for: releaseAll, roles: plainAdmin, isOnline: true, locale: .en) == false)
        #expect(emergency.lastError == IOSL10n.string("ios.p18.error.superAdminRequired", locale: .en))

        let superAdmin = IOSMemberRoleSet(roleNames: [Guildhall_V1_Role.superAdmin.protoEnumName], isOwner: false)
        #expect(emergency.requestConfirmation(for: releaseAll, roles: superAdmin, isOnline: true, locale: .en) == true)
    }

    @Test("Deleting a diagnostic in P17 removes it from P18 › Diagnostics too; P24 shows Unlimited & zero Q17 banner")
    @MainActor
    func diagnosticsDeleteSyncAndLedgerUnlimited() async {
        let coordinator = IOSAppCoordinator()
        #expect(coordinator.myDiagnostics.count == 2)
        #expect(coordinator.allDiagnostics.count == 3)

        // Delete one diagnostic in P17 -> removed from BOTH myDiagnostics and P18 allDiagnostics!
        await coordinator.deleteMyDiagnostic(id: "err_1")
        #expect(!coordinator.myDiagnostics.contains { $0.id == "err_1" })
        #expect(!coordinator.allDiagnostics.contains { $0.id == "err_1" })
        #expect(coordinator.allDiagnostics.contains { $0.id == "err_other" })

        // Delete all my diagnostics -> clears own reports, preserves other members' reports.
        await coordinator.deleteAllMyDiagnostics()
        #expect(coordinator.myDiagnostics.isEmpty)
        #expect(coordinator.allDiagnostics.map(\.id) == ["err_other"])

        // P17 Signing card role visibility.
        let memberRoles = IOSMemberRoleSet(roleNames: [Guildhall_V1_Role.member.protoEnumName])
        let releaseMgrRoles = IOSMemberRoleSet(roleNames: [Guildhall_V1_Role.releaseManager.protoEnumName])
        #expect(memberRoles.canViewSigningCard == false)
        #expect(releaseMgrRoles.canViewSigningCard == true)

        // P24 Ledger Unlimited defaults & WhatIsRecordedCard has zero Q17 banner.
        #expect(coordinator.ledger.hasAnyBudgetCap == false)
        let cardModel = WhatIsRecordedCardModel.make(snapshot: coordinator.whatIsRecordedSnapshot, locale: .en)
        #expect(!cardModel.allRenderedText.contains("Q17"))
        #expect(GuildL10n.shared.unlimitedLabel(locale: .en) == "Unlimited")
        #expect(GuildL10n.shared.unlimitedLabel(locale: .zhHans) == "不限")
    }
}

// MARK: - WP-207: TestFlight Release Precheck (< 5 s developer_account_unconfirmed) & Packaging Verification

@Suite("WP-207 · Release Precheck, Packaging Files, and §9.8 Performance Targets")
struct IOSWP207ReleaseAndPackagingTests {
    @Test("Unconfirmed Apple developer account fails within < 5 s with developer_account_unconfirmed and signs nothing")
    func precheckRejectsUnconfirmedAccountUnder5Seconds() {
        for status in [IOSDeveloperAccountStatus.unconfigured, .configured, .failed] {
            var signingWasInvoked = false
            let result = IOSReleasePrecheck.evaluate(
                IOSReleasePrecheckInput(
                    bundleID: "com.guildhall.ios",
                    teamID: "TEAM123456",
                    appleAccountStatus: status,
                    matchProfileType: "appstore",
                    releaseManagerSignedOff: true,
                    buildNumber: 42
                ),
                locale: .en,
                signingStep: {
                    signingWasInvoked = true
                }
            )
            #expect(result.approvedForSigning == false)
            #expect(result.approvedForTestFlightUpload == false)
            #expect(result.errorReason == .developerAccountUnconfirmed)
            #expect(result.errorReason?.description == "developer_account_unconfirmed")
            #expect(result.didInvokeSigning == false)
            #expect(signingWasInvoked == false)
            #expect(result.elapsedMs < 5_000)
            #expect(result.signingSettingsLink == "guildhall://admin/p19/signing")
        }
    }

    @Test("Confirmed Apple developer account passes precheck and enforces R6 release sign-off for TestFlight upload")
    func precheckApprovesConfirmedAccountAndChecksSignOff() {
        var signed = false
        let heldResult = IOSReleasePrecheck.evaluate(
            IOSReleasePrecheckInput(
                bundleID: "com.guildhall.ios",
                teamID: "TEAM123456",
                appleAccountStatus: .confirmed,
                matchProfileType: "appstore",
                releaseManagerSignedOff: false,
                buildNumber: 42
            ),
            signingStep: { signed = true }
        )
        #expect(heldResult.approvedForSigning == true)
        #expect(heldResult.approvedForTestFlightUpload == false)
        #expect(heldResult.errorReason == .signoffRequired)
        #expect(signed == true)

        let readyResult = IOSReleasePrecheck.evaluate(
            IOSReleasePrecheckInput(
                bundleID: "com.guildhall.ios",
                teamID: "TEAM123456",
                appleAccountStatus: .confirmed,
                matchProfileType: "appstore",
                releaseManagerSignedOff: true,
                buildNumber: 42
            )
        )
        #expect(readyResult.approvedForSigning == true)
        #expect(readyResult.approvedForTestFlightUpload == true)
        #expect(readyResult.errorReason == nil)
    }

    @Test("Packaging manifests, Fastlane, and XCUITest files exist with required WP-207 keys and zero secrets")
    func packagingArtifactsPresentAndValid() throws {
        let packageRoot = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // GuildHallIOSTests
            .deletingLastPathComponent() // Tests
            .deletingLastPathComponent() // apple/GuildHallIOS
        let packagingDir = packageRoot.appendingPathComponent("Packaging", isDirectory: true)

        let requiredFiles = [
            "Info.plist",
            "GuildHallIOS.entitlements",
            "ExportOptions.plist",
            "fastlane/Appfile",
            "fastlane/Fastfile",
            "GuildHallIOS.xctestplan",
            "UITests/GuildHallIOSUITests.swift",
        ]
        for rel in requiredFiles {
            let fullURL = packagingDir.appendingPathComponent(rel)
            #expect(FileManager.default.fileExists(atPath: fullURL.path), "Missing packaging file: \(rel)")
            let contents = try String(contentsOf: fullURL, encoding: .utf8)
            #expect(!contents.contains("BEGIN PRIVATE KEY"), "Secret key found in \(rel)")
            #expect(!contents.contains("zh-CN"), "Disallowed zh-CN in \(rel)")
        }

        let infoPlist = try String(contentsOf: packagingDir.appendingPathComponent("Info.plist"), encoding: .utf8)
        #expect(infoPlist.contains("guildhall"))
        #expect(infoPlist.contains("com.guildhall.ios.refresh"))
        #expect(infoPlist.contains("NSFaceIDUsageDescription"))
        #expect(infoPlist.contains("zh-Hans"))

        let fastfile = try String(contentsOf: packagingDir.appendingPathComponent("fastlane/Fastfile"), encoding: .utf8)
        #expect(fastfile.contains("developer_account_unconfirmed"))
        #expect(fastfile.contains("upload_to_testflight"))
    }

    @Test("§9.8 iOS device performance targets validator checks cold start, memory, fps, battery, and data")
    func performanceTargetsValidator() {
        let passing = IOSPerformanceMetrics(
            coldStartMs: 820,
            memoryTwoThreadsMB: 118.5,
            streamingFPS: 60.0,
            battery30MinPercent: 2.8,
            data30MinMB: 6.4
        )
        #expect(passing.passesAllTargets == true)

        let overMemory = IOSPerformanceMetrics(
            coldStartMs: 820,
            memoryTwoThreadsMB: 172.0,
            streamingFPS: 60.0,
            battery30MinPercent: 2.8,
            data30MinMB: 6.4
        )
        #expect(overMemory.passesAllTargets == false)
    }
}
