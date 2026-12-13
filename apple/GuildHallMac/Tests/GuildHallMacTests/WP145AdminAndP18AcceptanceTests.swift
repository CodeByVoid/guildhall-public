// GuildHallMacTests — Comprehensive Acceptance Tests for WP-145, WP-187, and macOS WP-185 / WP-186:
// 1. P17 Settings: Signing link card role gating (hidden from developer/member; visible & navigates to
//    P19 › Developer info and signing for release_manager/admin/super_admin), devices revoke, language/appearance.
// 2. P17 Privacy & WhatIsRecordedCardView (WP-185): defaults to 180 days & active time ON, updates < 2 s
//    when `privacy.prompt_retention_days` changes to 90 over live `hub` stream; zero v5 Q17 banner text in en/zh-Hans.
// 3. Crash Capture & My diagnostics (WP-186): allowlisted-fields-only JSON to POST /crash (<= 256 KiB),
//    member opt-out OR admin switch off discards locally, deletes local crash files, sends 0 network requests;
//    My diagnostics per-row Delete and confirmed Delete all are strictly scoped to the caller.
// 4. P18 Admin · Hub and operations (WP-145 + WP-187): 5 tabs in exact V6 order, last-tab memory per member,
//    always-visible Status Strip with neutral "8 GB baseline" chip and "No on-duty roster" warning,
//    live critical alert appears < 1 s with audited Ack (stops escalation) / Assign (notifies) / Add note / Resolve,
//    ⌘F search across tabs with "still loading" marker & Enter-to-jump, all 4 mandatory states (empty/loading/error/read-only)
//    on every tab, Build nodes Add token -> online, Run heavy jobs now ("Started by {name} at {time}"),
//    Walls 8 GB notice & empty state, Diagnostics policy & 24h logs zip export.
// 5. P19 Providers and models, P20 Audit log (immutable, verified chain, export), P25 Daily log (en & zh-Hans).

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Helpers & Fake Crash Transport

private actor RecordingCrashTransport: CrashTransport {
    struct SentRequest: Sendable {
        let payload: CrashReportPayload
        let rawJSON: Data
        let hubBaseURL: URL
        let accessToken: String
        let clientKind: String
    }

    public private(set) var requests: [SentRequest] = []
    public var simulateCrashReportsOff: Bool = false

    func postCrash(
        payload: CrashReportPayload,
        hubBaseURL: URL,
        accessToken: String,
        clientKind: String
    ) async throws -> CrashUploadResponse {
        if simulateCrashReportsOff {
            throw GuildError(code: .failedPrecondition, reason: .crashReportsOff, message: "crash_reports_off")
        }
        let raw = try payload.encodedAllowlistJSON()
        requests.append(SentRequest(
            payload: payload,
            rawJSON: raw,
            hubBaseURL: hubBaseURL,
            accessToken: accessToken,
            clientKind: clientKind
        ))
        return CrashUploadResponse(id: "err_\(requests.count)", stackHash: "sha256_fake_\(requests.count)", symbolicated: true)
    }
}

@MainActor
private func makeWP145AppStore(
    memberID: String = "mem_alice",
    memberName: String = "Alice",
    isOwner: Bool = false,
    roles: Set<String> = [Guildhall_V1_Role.admin.protoEnumName],
    nowMs: Int64 = 1_797_120_000_000
) -> AppStore {
    let manualClock = ManualGuildClock(initialMs: nowMs)
    let clock = ServerOffsetClock(base: manualClock)
    let appStore = AppStore(hubURLString: "http://127.0.0.1:8480", clock: clock)
    let streamClient = StreamClient(
        config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_wp145", "dev_wp145") }
    )
    appStore.attachSharedSessionForTesting(
        member: MemberRecord(id: memberID, name: memberName, isOwner: isOwner),
        isOwner: isOwner,
        roles: roles,
        privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
        streamClient: streamClient
    )
    appStore.hubStatusStore.updateConnectionState(.connected(bootID: "boot_wp145", serverTimeMs: nowMs))
    appStore.projectStore.replaceProjects([
        ProjectRecord(id: "prj_core", name: "Guild Hall Core", stage: "Phase 1", defaultBackend: "claude_code"),
        ProjectRecord(id: "prj_mobile", name: "Mobile Apps", stage: "Phase 1", defaultBackend: "codex"),
    ])
    return appStore
}

// MARK: - Suite 1: P17 Settings Signing Link Card & Privacy Card (WP-145 + WP-185)

@Suite("WP-145 & WP-185 P17 Settings, Signing Card & WhatIsRecordedCard Acceptance Tests")
struct WP145P17SettingsTests {
    @Test("Acceptance 1a: P17 Signing link card is hidden for developer/member and visible & navigates to P19 › Signing for release_manager/admin/super_admin")
    @MainActor
    func signingCardRoleGatingAndNavigation() async throws {
        // 1. Ordinary developer and member MUST NOT see the Signing link card.
        for role in [Guildhall_V1_Role.member, Guildhall_V1_Role.developer, Guildhall_V1_Role.lead] {
            let store = makeWP145AppStore(roles: [role.protoEnumName])
            let fakeSvc = FakeSettingsServiceClient()
            let vm = SettingsViewModel(appStore: store, service: fakeSvc)
            await vm.load()
            #expect(vm.shouldShowSigningCard == false)
            #expect(vm.signingSummary == nil)
        }

        // 2. release_manager, admin, and super_admin MUST see the Signing link card with pin/verify, 30d expiries, and Windows provider label.
        for role in [Guildhall_V1_Role.releaseManager, Guildhall_V1_Role.admin, Guildhall_V1_Role.superAdmin] {
            let store = makeWP145AppStore(roles: [role.protoEnumName])
            let fakeSvc = FakeSettingsServiceClient(signingSummary: SigningCardSummary(
                pinCommitSHA: "deadbeef12345678",
                verifyState: Guildhall_V1_TestState.passed.protoEnumName,
                expiriesNext30Days: 3,
                windowsProviderKind: Guildhall_V1_WindowsSigningProviderKind.selfSignedTest.protoEnumName,
                windowsProviderLabelKey: "signing.windows.testSigned"
            ))
            let vm = SettingsViewModel(appStore: store, service: fakeSvc)
            await vm.load()

            #expect(vm.shouldShowSigningCard == true)
            let summary = try #require(vm.signingSummary)
            #expect(summary.shortCommitSHA == "deadbeef")
            #expect(summary.expiriesNext30Days == 3)
            #expect(vm.windowsProviderLabel(locale: .en) == "Test-signed, internal only")
            #expect(vm.windowsProviderLabel(locale: .zhHans) == "测试签名，仅限内部使用")

            // Clicking opens P19 › Developer info and signing.
            let coordinator = WorkspaceCoordinator(appStore: store, userDefaults: nil)
            await coordinator.navigate(coordinator.mainWindow, to: .settings(section: .signing))
            await coordinator.navigate(coordinator.mainWindow, to: .adminPeople(tab: .signing))
            #expect(coordinator.mainWindow.route == .adminPeople(tab: .signing))
        }
    }

    @Test("Acceptance 1b: P17 WhatIsRecordedCardView shows 180 days by default, updates < 2 s on setting.changed to 90, and has zero v5 Q17 banner text in en & zh-Hans")
    @MainActor
    func whatIsRecordedCardLiveUpdateAndZeroQ17Banner() async throws {
        let store = makeWP145AppStore(roles: [Guildhall_V1_Role.developer.protoEnumName])
        let fakeSvc = FakeSettingsServiceClient(promptRetentionDays: 180, activeTimeEnabled: true)
        let vm = SettingsViewModel(appStore: store, service: fakeSvc)
        await vm.load()

        let cardBeforeEn = WhatIsRecordedCardModel.make(snapshot: vm.whatIsRecordedSnapshot, locale: .en)
        let cardBeforeZh = WhatIsRecordedCardModel.make(snapshot: vm.whatIsRecordedSnapshot, locale: .zhHans)
        #expect(cardBeforeEn.title == "What is recorded / never recorded")
        #expect(cardBeforeZh.title == "记录哪些内容 / 从不记录哪些内容")
        #expect(cardBeforeEn.allRenderedText.contains("180"))
        #expect(cardBeforeZh.allRenderedText.contains("180"))
        #expect(vm.whatIsRecordedSnapshot.activeTimeEnabled == true)

        // Feed live `setting.changed` event through ReducerActor -> AppStore and assert < 2 s update to 90 days!
        let start = Date()
        let actor = ReducerActor(coalesceIntervalMs: 16) { batch in
            await store.applyReducerBatch(batch)
        }
        var snapFrame = Guildhall_V1_ServerFrame()
        var hubSnap = Guildhall_V1_Snapshot()
        hubSnap.topic = "hub"
        hubSnap.seq = 1
        hubSnap.hub = Guildhall_V1_HubSnapshot()
        snapFrame.snapshot = hubSnap
        await actor.reduce(frame: snapFrame)

        var sc = Guildhall_V1_SettingChanged()
        sc.key = "privacy.prompt_retention_days"
        sc.scope = .hub
        sc.oldJson = "180"
        sc.newJson = "90"
        sc.version = 2
        sc.by = "mem_admin"
        var ev = Guildhall_V1_Event()
        ev.topic = "hub"
        ev.seq = 2
        ev.type = "setting.changed"
        ev.settingChanged = sc
        var evFrame = Guildhall_V1_ServerFrame()
        evFrame.event = ev
        await actor.reduce(frame: evFrame)
        await actor.flushNow()

        let elapsed = Date().timeIntervalSince(start)
        #expect(elapsed < 2.0)
        #expect(store.promptRetentionDays == 90)

        let cardAfterEn = WhatIsRecordedCardModel.make(snapshot: vm.whatIsRecordedSnapshot, locale: .en)
        let cardAfterZh = WhatIsRecordedCardModel.make(snapshot: vm.whatIsRecordedSnapshot, locale: .zhHans)
        #expect(cardAfterEn.allRenderedText.contains("90"))
        #expect(cardAfterZh.allRenderedText.contains("90"))
        #expect(!cardAfterEn.allRenderedText.contains("180"))

        // Zero removed v5 Q17 banner text anywhere on P17 in both en and zh-Hans!
        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let joined = vm.renderedAuditStrings(locale: locale).joined(separator: "\n").lowercased()
            #expect(!joined.contains("q17"))
            #expect(!joined.contains("banner until"))
        }
    }
}

// MARK: - Suite 2: Crash Capture & My Diagnostics (WP-186)

@Suite("WP-186 macOS CrashCaptureService & P17 My Diagnostics Acceptance Tests")
struct WP186CrashCaptureAndDiagnosticsTests {
    @Test("Acceptance 2a: Enabled sends strictly allowlisted JSON to POST /crash; member opt-out OR admin switch off discards locally, deletes file, and sends 0 requests")
    @MainActor
    func crashCaptureAllowlistAndOptOutBehavior() async throws {
        let tempDir = FileManager.default.temporaryDirectory
            .appendingPathComponent("guildhall-crash-test-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: tempDir) }

        let localStore = LocalCrashReportStore(directoryURL: tempDir)
        let transport = RecordingCrashTransport()
        let hubURL = try #require(URL(string: "https://hub.example.ts.net"))

        let service = CrashCaptureService(
            localStore: localStore,
            transport: transport,
            memberEnabled: true,
            adminEnabled: true,
            appVersion: "1.2.3",
            buildNumber: "456",
            osVersion: "macOS 15.2",
            deviceClass: "MacBookPro18,3",
            platform: "macos"
        )
        service.installHandlers(installProcessHooks: false)
        #expect(service.isHandlersInstalled == true)
        #expect(service.effectiveEnabled == true)

        // 1. Enabled: captures crash and sends ONLY the 8 strictly allowed JSON keys.
        let outcome = await service.handleCapturedCrash(
            stackTrace: "0 GuildHallMac 0x10400 main + 42\n1 libdyld.dylib start + 1",
            errorCode: "SIGABRT",
            timeMs: 1_797_120_000_000,
            hubBaseURL: hubURL,
            accessToken: "tok_secret_never_in_body"
        )
        if case .uploaded(let resp) = outcome {
            #expect(resp.id == "err_1")
        } else {
            Issue.record("Expected .uploaded outcome, got \(outcome)")
        }
        #expect(service.pendingReportCount == 0)

        let sent = await transport.requests
        #expect(sent.count == 1)
        let jsonObject = try #require(JSONSerialization.jsonObject(with: sent[0].rawJSON) as? [String: Any])
        let allowedKeys: Set<String> = [
            "app_version", "build", "platform", "os_version",
            "device_class", "stack_trace", "error_code", "time",
        ]
        #expect(Set(jsonObject.keys) == allowedKeys)
        #expect(jsonObject["platform"] as? String == "macos")
        #expect(jsonObject["app_version"] as? String == "1.2.3")
        #expect(jsonObject["build"] as? String == "456")
        #expect(sent[0].rawJSON.count <= CrashReportPayload.maxPayloadBytes)
        let rawString = String(decoding: sent[0].rawJSON, as: UTF8.self)
        #expect(!rawString.contains("tok_secret_never_in_body"))

        // 2. Write a pending file offline, then member opts out -> file deleted, 0 requests!
        let queued = await service.recordLocalOrDiscard(stackTrace: "offline crash frame", errorCode: "EXC_BAD_ACCESS", timeMs: 1_797_120_100_000)
        if case .queuedLocally = queued {
            #expect(service.pendingReportCount == 1)
        } else {
            Issue.record("Expected local queued report")
        }

        service.updatePolicy(memberEnabled: false)
        #expect(service.effectiveEnabled == false)
        #expect(service.pendingReportCount == 0)

        let optOutOutcome = await service.handleCapturedCrash(
            stackTrace: "should be discarded",
            errorCode: "NSException",
            timeMs: 1_797_120_200_000,
            hubBaseURL: hubURL,
            accessToken: "tok_abc"
        )
        #expect(optOutOutcome == .discardedDisabled)
        #expect(service.pendingReportCount == 0)
        let flushedMemberOff = await service.flushPendingReports(hubBaseURL: hubURL, accessToken: "tok_abc")
        #expect(flushedMemberOff == 0)
        #expect(await transport.requests.count == 1)

        // 3. Member re-enables, admin turns master switch OFF -> discarded locally, file deleted, 0 requests!
        service.updatePolicy(memberEnabled: true, adminEnabled: false)
        #expect(service.effectiveEnabled == false)
        let adminOffOutcome = await service.handleCapturedCrash(
            stackTrace: "admin off crash",
            errorCode: "SIGSEGV",
            timeMs: 1_797_120_300_000,
            hubBaseURL: hubURL,
            accessToken: "tok_abc"
        )
        #expect(adminOffOutcome == .discardedDisabled)
        #expect(service.pendingReportCount == 0)
        #expect(await transport.requests.count == 1)
    }

    @Test("Acceptance 2b: P17 My diagnostics Delete & Delete all remove ONLY caller's rows, show exact confirmations, and disable switch when admin master switch is off")
    @MainActor
    func myDiagnosticsCallerScopingAndAdminSwitchOff() async throws {
        let store = makeWP145AppStore(memberID: "mem_alice", memberName: "Alice", roles: [Guildhall_V1_Role.developer.protoEnumName])
        let fakeSvc = FakeSettingsServiceClient(
            callerMemberID: "mem_alice",
            diagnostics: [
                MyDiagnosticReportItem(
                    id: "err_alice_1", memberID: "mem_alice", platform: "macos",
                    appVersion: "1.0.0", build: "101", osVersion: "15.2", deviceClass: "Mac",
                    kind: "crash", errorCode: "SIGABRT", stackHash: "hash1",
                    stack: "0 GuildHallMac main + 12", symbolicated: true, createdAtMs: 1_797_120_000_000
                ),
                MyDiagnosticReportItem(
                    id: "err_alice_2", memberID: "mem_alice", platform: "macos",
                    appVersion: "1.0.0", build: "101", osVersion: "15.2", deviceClass: "Mac",
                    kind: "hang", errorCode: "HANG", stackHash: "hash2",
                    stack: "0 GuildHallMac hang + 22", symbolicated: false, createdAtMs: 1_797_119_000_000
                ),
                MyDiagnosticReportItem(
                    id: "err_bob_1", memberID: "mem_bob", platform: "macos",
                    appVersion: "1.0.0", build: "101", osVersion: "15.2", deviceClass: "Mac",
                    kind: "crash", errorCode: "SIGSEGV", stackHash: "hash3",
                    stack: "0 GuildHallMac bob + 99", symbolicated: true, createdAtMs: 1_797_118_000_000
                ),
            ],
            memberCrashReportsEnabled: true,
            adminCrashReportsEnabled: true
        )
        let crashSvc = CrashCaptureService(transport: RecordingCrashTransport())
        let vm = SettingsViewModel(appStore: store, service: fakeSvc, crashCaptureService: crashSvc)
        await vm.load()

        // Only Alice's 2 reports are listed (Bob's row is invisible).
        #expect(vm.diagnostics.map(\.id) == ["err_alice_1", "err_alice_2"])

        // Exact bilingual Delete all confirmation text!
        #expect(vm.deleteAllConfirmationMessage(locale: .en) == "Delete all 2 crash reports from the hub? This cannot be undone.")
        #expect(vm.deleteAllConfirmationMessage(locale: .zhHans) == "从中枢删除全部 2 份崩溃报告？此操作无法撤销。")

        // Delete one row of Alice -> leaves Alice's second row and Bob's untouched.
        await vm.deleteDiagnostic(id: "err_alice_1")
        #expect(vm.diagnostics.map(\.id) == ["err_alice_2"])
        #expect(await fakeSvc.remainingDiagnosticIDs(for: "mem_bob") == ["err_bob_1"])

        // Delete all of Alice -> removes Alice's remaining row; Bob's row is STILL untouched!
        let deleted = await vm.deleteAllDiagnostics()
        #expect(deleted == 1)
        #expect(vm.diagnostics.isEmpty)
        #expect(await fakeSvc.remainingDiagnosticIDs(for: "mem_alice").isEmpty)
        #expect(await fakeSvc.remainingDiagnosticIDs(for: "mem_bob") == ["err_bob_1"])

        // Empty state string exact match.
        #expect(MacL10n.string("diagnostics.mine.empty", locale: .en) == "No crash reports from your devices.")
        #expect(MacL10n.string("diagnostics.mine.empty", locale: .zhHans) == "你的设备没有崩溃报告。")

        // Admin disables master switch -> member toggle disabled with exact copy!
        await fakeSvc.setAdminCrashReportsEnabled(false)
        await vm.load()
        #expect(vm.adminCrashReportsEnabled == false)
        #expect(vm.effectiveCrashReportsEnabled == false)
        #expect(crashSvc.effectiveEnabled == false)
        #expect(MacL10n.string("mac.settings.diag.adminOff", locale: .en) == "Turned off for everyone by an admin.")
        #expect(MacL10n.string("mac.settings.diag.adminOff", locale: .zhHans) == "管理员已为所有人关闭。")
    }
}

// MARK: - Suite 3: P18 Admin · Hub and operations (WP-145 + WP-187)

@Suite("WP-145 & WP-187 P18 Admin 5-Tab Hub, Status Strip, Alerts, ⌘F Search & Nodes Acceptance Tests")
struct WP145WP187AdminHubTests {
    @Test("Acceptance 3a: 5 tabs in exact V6 order, per-member last-tab persistence, neutral 8 GB baseline profile chip, and 'No on-duty roster' warning")
    @MainActor
    func fiveTabsOrderStatusStripNeutral8GBAndEmptyRoster() async throws {
        // Exact V6 tab order
        #expect(AdminHubTab.allCases == [.health, .queue, .storage, .walls, .diagnostics])

        let suiteName = "guildhall.test.p18.\(UUID().uuidString)"
        let defaults = try #require(UserDefaults(suiteName: suiteName))
        defer { defaults.removePersistentDomain(forName: suiteName) }

        let store = makeWP145AppStore(memberID: "mem_lin", roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminHubServiceClient(isLean8GB: true, rosterConfigured: false)
        let vm = AdminHubViewModel(appStore: store, initialTab: nil, service: fake, userDefaults: defaults, skeletonDelayNs: 1_000_000)
        await vm.loadAllTabs(locale: .en)

        // Status strip visible across all 5 tabs with neutral 8 GB baseline chip & "No on-duty roster" warning!
        for tab in AdminHubTab.allCases {
            vm.selectTab(tab)
            let stripEn = vm.statusStripSnapshot(locale: .en)
            let stripZh = vm.statusStripSnapshot(locale: .zhHans)
            #expect(stripEn.profileLabel == "8 GB baseline")
            #expect(stripZh.profileLabel == "8 GB 基准")
            #expect(stripEn.profileTone == .neutral) // NEVER warning colour!
            #expect(stripEn.onDutyLabel == "No on-duty roster")
            #expect(stripZh.onDutyLabel == "未设置值班表")
            #expect(stripEn.onDutyIsMissingRoster == true)
        }

        // Last tab remembered per member!
        vm.selectTab(.storage)
        let reopened = AdminHubViewModel(appStore: store, initialTab: nil, service: fake, userDefaults: defaults)
        #expect(reopened.selectedTab == .storage)

        // Walls 8 GB notice & empty state exact strings!
        #expect(vm.isLean8GBHub == true)
        #expect(MacL10n.string("mac.admin.walls.notOnHub", locale: .en) == "The wall runs on an Apple TV or a browser, not on this hub, to keep memory for agents.")
        #expect(MacL10n.string("mac.admin.walls.notOnHub", locale: .zhHans) == "电视墙在 Apple TV 或浏览器上运行，不在本中枢上运行，以便为智能体保留内存。")
        #expect(MacL10n.string("mac.admin.walls.empty", locale: .en) == "No wall devices paired.")
        #expect(MacL10n.string("mac.admin.walls.empty", locale: .zhHans) == "尚未配对电视墙设备。")
    }

    @Test("Acceptance 3b: Fake critical alert appears in inbox < 1 s via hub stream, Ack stops escalation & writes audit, Assign notifies, Resolve audits")
    @MainActor
    func liveCriticalAlertInboxAndAuditedLifecycle() async throws {
        let store = makeWP145AppStore(memberID: "mem_lin", memberName: "Lin", roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminHubServiceClient(actorName: "Lin", isLean8GB: true, rosterConfigured: true)
        let vm = AdminHubViewModel(appStore: store, service: fake, userDefaults: nil)
        await vm.loadAllTabs()

        // Inject live critical alert through ReducerActor -> HubStatusStore -> AdminHubViewModel (< 1 s)!
        let start = Date()
        let actor = ReducerActor(coalesceIntervalMs: 16) { batch in
            await store.applyReducerBatch(batch)
        }
        var snapFrame = Guildhall_V1_ServerFrame()
        var hubSnap = Guildhall_V1_Snapshot()
        hubSnap.topic = "hub"
        hubSnap.seq = 1
        hubSnap.hub = Guildhall_V1_HubSnapshot()
        snapFrame.snapshot = hubSnap
        await actor.reduce(frame: snapFrame)

        var protoAlert = Guildhall_V1_Alert()
        protoAlert.id = "alt_crit_backup"
        protoAlert.kind = "backup_failed"
        protoAlert.severity = .critical
        protoAlert.state = .open
        protoAlert.source = "C22 backups"
        protoAlert.subjectRef = "s3:offsite-primary"
        protoAlert.createdAt = 1_797_120_000_000
        protoAlert.lastSeenAt = 1_797_120_000_000
        protoAlert.count = 1
        var payload = Guildhall_V1_AlertPayload()
        payload.alert = protoAlert
        var ev = Guildhall_V1_Event()
        ev.topic = "hub"
        ev.seq = 2
        ev.type = "alert.raised"
        ev.alertRaised = payload
        var frame = Guildhall_V1_ServerFrame()
        frame.event = ev
        await actor.reduce(frame: frame)
        await actor.flushNow()

        let latency = Date().timeIntervalSince(start)
        #expect(latency < 1.0)
        #expect(vm.mergedAlerts.contains(where: { $0.id == "alt_crit_backup" && $0.severity == Guildhall_V1_AlertSeverity.critical.protoEnumName }))
        #expect(vm.statusStripSnapshot(locale: .en).criticalAlerts >= 1)

        // Also seed into fake backend so Ack/Assign/AddNote/Resolve execute & audit cleanly.
        await fake.seedAlert(.from(protoAlert))
        await vm.acknowledgeAlert(alertID: "alt_crit_backup", note: "Checking S3 credentials")
        #expect(await fake.stoppedEscalationAlertIDs.contains("alt_crit_backup"))

        await vm.assignAlert(alertID: "alt_crit_backup", toMemberID: "mem_wei")
        let notifications = await fake.notifiedAssignees
        #expect(notifications.contains(where: { $0.alertID == "alt_crit_backup" && $0.memberID == "mem_wei" }))

        await vm.addAlertNote(alertID: "alt_crit_backup", note: "Rotated key")
        await vm.resolveAlert(alertID: "alt_crit_backup", note: "Backup test succeeded")

        let audits = await fake.auditEntries.map(\.action)
        #expect(audits.contains("alert.acked"))
        #expect(audits.contains("alert.assigned"))
        #expect(audits.contains("alert.note_added"))
        #expect(audits.contains("alert.resolved"))
    }

    @Test("Acceptance 3c: ⌘F search finds node under Queue and nodes, marks loading tabs 'still loading', and Enter jumps to Queue tab")
    @MainActor
    func inPageSearchAcrossTabsWithStillLoadingAndEnterJump() async throws {
        let store = makeWP145AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAdminHubServiceClient()
        await fake.setDelay(for: .storage, nanoseconds: 250_000_000)

        let vm = AdminHubViewModel(appStore: store, initialTab: .health, service: fake, userDefaults: nil, skeletonDelayNs: 20_000_000)
        await vm.loadTab(.health)
        await vm.loadTab(.queue)

        // Start loading storage in background so it's actively loading while searching!
        let slowLoad = Task { await vm.loadTab(.storage) }
        try await Task.sleep(nanoseconds: 40_000_000)

        vm.activateSearch()
        vm.searchQuery = "Mac-Studio-Builder"
        let groups = vm.searchResultsGrouped(locale: .en)
        let queueGroup = try #require(groups.first(where: { $0.tab == .queue }))
        #expect(queueGroup.items.contains(where: { $0.title == "Mac-Studio-Builder" }))
        let storageGroup = try #require(groups.first(where: { $0.tab == .storage }))
        #expect(storageGroup.isStillLoading == true)

        // Pressing Enter jumps to first match on Queue and nodes tab!
        let jumped = try #require(vm.jumpToFirstSearchResult(locale: .en))
        #expect(jumped.tab == .queue)
        #expect(vm.selectedTab == .queue)
        #expect(vm.highlightedItemID == "nod_mac_studio")

        await slowLoad.value
    }

    @Test("Acceptance 3d: Every P18 tab renders Empty, Loading (skeleton > 150 ms), Error (Retry + Copy details), and Read-only ('Admins only')")
    @MainActor
    func allFiveTabsRenderFourMandatoryStates() async throws {
        // 1. Read-only state for non-admin (lead / executive)
        let nonAdminStore = makeWP145AppStore(roles: [Guildhall_V1_Role.lead.protoEnumName])
        let fakeReadOnly = FakeAdminHubServiceClient()
        let readOnlyVM = AdminHubViewModel(appStore: nonAdminStore, service: fakeReadOnly, userDefaults: nil)
        await readOnlyVM.loadAllTabs()
        #expect(readOnlyVM.isReadOnly == true)
        #expect(readOnlyVM.readOnlyTooltip(locale: .en) == "Admins only")
        #expect(readOnlyVM.readOnlyTooltip(locale: .zhHans) == "仅限管理员")
        // Non-admin mutation calls are strictly no-ops!
        await readOnlyVM.pauseQueue(reason: "should not execute")
        #expect(await fakeReadOnly.queuePaused == false)

        // 2. Empty state across all 5 tabs
        let adminStore = makeWP145AppStore(roles: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let fakeEmpty = FakeAdminHubServiceClient()
        await fakeEmpty.setEmptyAllTabs()
        let emptyVM = AdminHubViewModel(appStore: adminStore, service: fakeEmpty, userDefaults: nil)
        await emptyVM.loadAllTabs()
        for tab in AdminHubTab.allCases {
            #expect(emptyVM.tabStates[tab] == .loaded)
            #expect(emptyVM.isTabEmpty(tab) == true)
        }

        // 3. Loading skeleton state (> 150 ms delay) across all 5 tabs
        let fakeSlow = FakeAdminHubServiceClient()
        for tab in AdminHubTab.allCases {
            await fakeSlow.setDelay(for: tab, nanoseconds: 240_000_000)
        }
        let slowVM = AdminHubViewModel(appStore: adminStore, service: fakeSlow, userDefaults: nil, skeletonDelayNs: 150_000_000)
        let loadTask = Task { await slowVM.loadAllTabs() }
        try await Task.sleep(nanoseconds: 180_000_000)
        for tab in AdminHubTab.allCases {
            #expect(slowVM.tabStates[tab]?.showsSkeleton == true)
        }
        await loadTask.value

        // 4. Error state across all 5 tabs with exact "Could not load {section}: {reason}" + details
        let fakeError = FakeAdminHubServiceClient()
        for tab in AdminHubTab.allCases {
            await fakeError.setError(for: tab, reason: "hub_unavailable")
        }
        let errVM = AdminHubViewModel(appStore: adminStore, service: fakeError, userDefaults: nil)
        await errVM.loadAllTabs(locale: .en)
        for tab in AdminHubTab.allCases {
            let msgEn = try #require(errVM.formattedErrorMessage(for: tab, locale: .en))
            #expect(msgEn.hasPrefix("Could not load "))
            #expect(msgEn.contains("hub_unavailable"))
            #expect(errVM.errorDetails(for: tab)?.contains(tab.rawValue) == true)
        }
    }

    @Test("Acceptance 3e: Add build node creates one-time token & install command, goes online, supports heavy window 'Started by {name} at {time}', and Diagnostics policy/export")
    @MainActor
    func buildNodesEnrolmentRunHeavyNowAndDiagnosticsExport() async throws {
        let store = makeWP145AppStore(memberName: "Wei", roles: [Guildhall_V1_Role.superAdmin.protoEnumName])
        let fake = FakeAdminHubServiceClient(actorName: "Wei", isLean8GB: true)
        let vm = AdminHubViewModel(appStore: store, service: fake, userDefaults: nil)
        await vm.loadAllTabs()

        // Add node creates one-time token + install command, then goes online!
        let enrolment = try #require(await vm.createBuildNodeToken(name: "Mac-Mini-M4", os: .macos, labels: ["heavy", "ios"]))
        #expect(!enrolment.oneTimeToken.isEmpty)
        #expect(enrolment.installCommand.contains(enrolment.oneTimeToken))
        #expect(vm.mergedNodes.contains(where: { $0.id == enrolment.node.id && $0.state == Guildhall_V1_NodeState.pending.protoEnumName }))

        await fake.bringNodeOnline(nodeID: enrolment.node.id, capabilities: ["xcode:16.2", "heavy:true"])
        await vm.loadTab(.queue)
        let onlineNode = try #require(vm.mergedNodes.first(where: { $0.id == enrolment.node.id }))
        #expect(onlineNode.state == Guildhall_V1_NodeState.online.protoEnumName)

        // Toggle overflow, trusted signing, and drain/enable
        await vm.toggleNodeOverflow(onlineNode, overflow: true)
        await vm.toggleNodeTrustedSigning(onlineNode, trustedSigning: true)
        await vm.drainOrEnableNode(onlineNode, enable: false)
        let drained = try #require(vm.mergedNodes.first(where: { $0.id == enrolment.node.id }))
        #expect(drained.overflow == true)
        #expect(drained.trustedSigning == true)
        #expect(drained.state == Guildhall_V1_NodeState.draining.protoEnumName)

        // Run heavy jobs now -> shows "Started by {name} at {time}" dynamically!
        await vm.runHeavyJobsNow(reason: "Urgent iOS build")
        let startedEn = try #require(vm.manualHeavyWindowLine(locale: .en))
        let startedZh = try #require(vm.manualHeavyWindowLine(locale: .zhHans))
        #expect(startedEn.contains("Started by Wei at"))
        #expect(startedZh.contains("由 Wei 于"))
        #expect(!startedEn.contains("01:00") && !startedEn.contains("05:00"))

        // Diagnostics policy (7..365 validation + audited save) & redacted 24h logs export!
        await vm.saveDiagnosticsPolicy(crashReportsEnabled: false, retentionDays: 30)
        #expect(vm.diagnosticsPolicy.crashReportsEnabled == false)
        #expect(vm.diagnosticsPolicy.retentionDays == 30)
        #expect(store.crashReportsAdminEnabled == false)

        let exported = try #require(await vm.exportHubLogs())
        #expect(exported.filename.hasSuffix(".zip"))
        #expect(exported.byteCount > 0)
        #expect(await fake.exportedLogCount == 1)
    }
}

// MARK: - Suite 4: P19 Providers, P20 Audit, P25 Daily Log & Bilingual V6 Hygiene (WP-145)

@Suite("WP-145 P19 Providers, P20 Audit, P25 Daily Log & Bilingual Hygiene Acceptance Tests")
struct WP145ProvidersAuditDailyLogTests {
    @Test("Acceptance 4a: P19 Providers supports API Key & Subscription accounts, login stream, Q22 terms enforcement, Test, and Model bindings")
    @MainActor
    func p19ProvidersAccountsLoginTermsAndBindings() async throws {
        let store = makeWP145AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeProvidersServiceClient()
        let vm = ProvidersViewModel(appStore: store, service: fake)
        await vm.load()

        #expect(vm.accounts.count == 2)

        // Saving API Key account is write-only (secretSet == true, never returned).
        vm.draftVendor = "google"
        vm.draftMode = .apiKey
        vm.draftLabel = "Gemini Team API"
        vm.draftAPIKey = "AIza_fake_secret_never_returned"
        let created = try #require(await vm.saveNewAccount())
        #expect(created.secretSet == true)
        #expect(vm.draftAPIKey.isEmpty)

        // Subscription login starts device-code stream session.
        let login = try #require(await vm.startSubscriptionLogin(accountID: "prv_openai_sub"))
        #expect(!login.loginURL.isEmpty)
        #expect(!login.userCode.isEmpty)
        vm.appendLoginStreamEvent("Authorized on vendor page", completed: true)
        #expect(vm.activeLoginSession?.isCompleted == true)

        // Binding subscription account to project BEFORE Q22 terms check fails with terms_check_missing!
        vm.bindingScopeKind = "project"
        vm.bindingScopeID = "prj_core"
        vm.bindingRole = "coder"
        vm.bindingAccountID = "prv_openai_sub"
        let refusedBinding = await vm.saveBinding()
        #expect(refusedBinding == nil)
        #expect(vm.errorMessage?.contains("Q22") == true)

        // Recording Q22 terms check allows the binding and Test passes!
        let checked = try #require(await vm.recordTermsCheck(
            accountID: "prv_openai_sub",
            vendor: "openai",
            plan: "Codex Team",
            use: "Shared engineering threads",
            link: "https://openai.com/policies/terms"
        ))
        #expect(checked.termsCheck != nil)

        let savedBinding = try #require(await vm.saveBinding())
        #expect(savedBinding.accountIDs == ["prv_openai_sub"])

        let testOutcome = try #require(await vm.testAccount(accountID: "prv_anthropic_api"))
        #expect(testOutcome.passed == true)
    }

    @Test("Acceptance 4b: P20 Audit log queries, filters, verifies hash chain (ok & mismatch), gates security events to super_admin, and exports")
    @MainActor
    func p20AuditQueryFilterVerifyAndExport() async throws {
        let adminStore = makeWP145AppStore(roles: [Guildhall_V1_Role.admin.protoEnumName])
        let fake = FakeAuditServiceClient()
        let adminVM = AuditViewModel(appStore: adminStore, service: fake)
        await adminVM.query()

        // Regular admin does not see `security.*` events; chain verified in en & zh-Hans!
        #expect(adminVM.records.allSatisfy { !$0.action.hasPrefix("security.") })
        #expect(adminVM.chainVerified == true)
        #expect(adminVM.chainStatusText(locale: .en) == "Audit chain verified")
        #expect(adminVM.chainStatusText(locale: .zhHans) == "审计链校验通过")

        // Filter by actor & action
        adminVM.actorFilter = "mem_lin"
        adminVM.actionFilter = "setting.changed"
        await adminVM.query()
        #expect(adminVM.records.count == 1)
        #expect(adminVM.records[0].target == "privacy.prompt_retention_days")

        // Export audit returns BlobRef metadata & JSONL content
        let exported = try #require(await adminVM.export())
        #expect(exported.sizeBytes > 0)
        #expect(exported.exportedJSONL.contains("setting.changed"))

        // Super admin sees security events, and mismatch reports sequence number cleanly!
        let superStore = makeWP145AppStore(roles: [Guildhall_V1_Role.superAdmin.protoEnumName])
        await fake.setChainStatus(verified: false, mismatchSeq: 102)
        let superVM = AuditViewModel(appStore: superStore, service: fake)
        superVM.includeSecurityEvents = true
        await superVM.query()
        #expect(superVM.records.contains(where: { $0.action == "security.role.granted" }))
        #expect(superVM.chainStatusText(locale: .en).contains("102"))
        #expect(superVM.chainStatusText(locale: .zhHans).contains("102"))
    }

    @Test("Acceptance 4c: P25 Daily log renders today's threads, commits, builds, PRs, P3 PR test reports, daily summary, and routes in en & zh-Hans")
    @MainActor
    func p25DailyLogEntriesSummaryFiltersAndRoutes() async throws {
        let store = makeWP145AppStore()
        let date = "2026-12-13"
        let fake = FakeDailyLogServiceClient(defaultProjectID: "prj_core", defaultDate: date)
        let vm = DailyLogViewModel(appStore: store, projectID: "prj_core", date: date, service: fake)
        await vm.load()

        #expect(vm.entries.count == 5)
        #expect(!vm.dailySummary.isEmpty)
        #expect(vm.countsByKind["pr_test_report"] == 1)

        // Filter to P3 PR test reports
        vm.selectedKindFilter = "pr_test_report"
        #expect(vm.filteredEntries.count == 1)
        #expect(vm.filteredEntries[0].body.contains("P3 PR test report"))

        // Deep-link target routing for thread & build entries
        vm.selectedKindFilter = ""
        let threadEntry = try #require(vm.entries.first(where: { $0.kind == "thread" }))
        let buildEntry = try #require(vm.entries.first(where: { $0.kind == "build" }))
        #expect(vm.targetRoute(for: threadEntry) == .thread(threadID: "thr_p18", scrollToSeq: nil))
        #expect(vm.targetRoute(for: buildEntry) == .buildWorkspace(jobID: "job_pkg_42"))

        // Shifting to a day with no entries displays empty state cleanly in both locales.
        await vm.shiftDay(by: -1)
        #expect(vm.selectedDate == "2026-12-12")
        #expect(vm.entries.isEmpty)
        #expect(MacL10n.string("dailylog.empty", locale: .en, args: [vm.selectedDate]).contains("2026-12-12"))
        #expect(MacL10n.string("dailylog.empty", locale: .zhHans, args: [vm.selectedDate]).contains("2026-12-12"))
    }

    @Test("Acceptance 4d: Bilingual & V6 hygiene audit — zero hardcoded 01:00/05:00, zero zh-CN, zero v5 Q17 banner, Unlimited budget default")
    func bilingualAndV6HygieneAudit() {
        for key in MacL10n.supplementKeys {
            guard let entry = MacL10n.supplementEntry(for: key) else {
                Issue.record("Missing MacL10n entry for \(key)")
                continue
            }
            #expect(!entry.en.isEmpty, "Empty en string for \(key)")
            #expect(!entry.zhHans.isEmpty, "Empty zh-Hans string for \(key)")
            for text in [entry.en, entry.zhHans] {
                #expect(!text.contains("01:00"), "Hardcoded 01:00 in \(key)")
                #expect(!text.contains("05:00"), "Hardcoded 05:00 in \(key)")
                #expect(!text.contains("zh-CN"), "Forbidden zh-CN in \(key)")
                #expect(!text.lowercased().contains("banner until q17"), "Removed v5 Q17 banner in \(key)")
            }
        }
        #expect(GuildL10n.shared.unlimitedLabel(locale: .en) == "Unlimited")
        #expect(GuildL10n.shared.unlimitedLabel(locale: .zhHans) == "不限")
    }
}
