// GuildHallMacTests — WP-141 Acceptance & Unit Tests:
// - P06 New Thread: creating shared & private threads, CreateThread payload verification,
//   mandatory bilingual private-thread notice (en & zh-Hans), nullable Unlimited budget default (R50),
//   explicit budget cap SaveBudget call, validation, error handling, and immediate navigation to P05.
// - P02 Home "My jobs" live strip reactivity: feeding build.job.queued, build.job.position,
//   build.job.routed (hub / node: / cloud: / window), build.job.started, build.job.manual_window,
//   and hub.window through ReducerActor -> BuildQueueStore / HubStatusStore -> HomeViewModel
//   measuring < 1 s propagation, verifying eta_at present vs null (< 3 samples), dynamic
//   {start}/{end}/{countdown} window text, and immediate elimination of 01:00 when window changes to 22:00–02:00.
// - P02 Home active threads (shared + own private with lock, excluding others' private), setup prompt gating.
// - P03 Projects search, department/stage/active-build filters, grouping, repo/thread/build/PR badges.
// - P04 Project overview header, guild.yaml summary, role badge, All/Active/Shared/My Private/Archived filters,
//   branch locks, recent builds & PRs, and navigation to P06/P05/P22.
// - Bilingual (en / zh-Hans) hygiene with zero hardcoded 01:00 / 05:00 and zero Approve labels.

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Helpers

private actor FakeProjectOverviewService: ProjectOverviewServiceClient {
    let overview: Guildhall_V1_GetOverviewResponse
    let locks: [Guildhall_V1_Lock]

    init(overview: Guildhall_V1_GetOverviewResponse, locks: [Guildhall_V1_Lock]) {
        self.overview = overview
        self.locks = locks
    }

    func getOverview(projectID: String) async throws -> Guildhall_V1_GetOverviewResponse {
        overview
    }

    func listLocks() async throws -> [Guildhall_V1_Lock] {
        locks
    }
}

private func makeDummyStreamClient() -> StreamClient {
    StreamClient(
        config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_wp141", "dev_wp141") }
    )
}

private func waitUntil(
    timeoutSeconds: TimeInterval = 1.0,
    condition: @MainActor () -> Bool
) async -> (passed: Bool, elapsedMs: Double) {
    let start = Date()
    let deadline = start.addingTimeInterval(timeoutSeconds)
    while Date() < deadline {
        if await condition() {
            return (true, Date().timeIntervalSince(start) * 1000.0)
        }
        try? await Task.sleep(nanoseconds: 5_000_000)
    }
    return (await condition(), Date().timeIntervalSince(start) * 1000.0)
}

private func buildqSnapshotFrame(seq: Int64, jobs: [Guildhall_V1_BuildJob] = []) -> Guildhall_V1_ServerFrame {
    var snapData = Guildhall_V1_BuildqSnapshot()
    snapData.jobs = jobs
    var snap = Guildhall_V1_Snapshot()
    snap.topic = StreamTopic.buildq
    snap.seq = seq
    snap.buildq = snapData
    var frame = Guildhall_V1_ServerFrame()
    frame.snapshot = snap
    return frame
}

private func hubSnapshotFrame(seq: Int64, status: Guildhall_V1_HubStatus) -> Guildhall_V1_ServerFrame {
    var snapData = Guildhall_V1_HubSnapshot()
    snapData.status = status
    var snap = Guildhall_V1_Snapshot()
    snap.topic = StreamTopic.hub
    snap.seq = seq
    snap.hub = snapData
    var frame = Guildhall_V1_ServerFrame()
    frame.snapshot = snap
    return frame
}

private func makeBuildJobProto(
    id: String,
    projectID: String = "prj_alpha",
    threadID: String = "thr_1",
    initiatorID: String = "mem_alice",
    kind: Guildhall_V1_JobKind = .compile,
    state: Guildhall_V1_JobState = .queued,
    resourceClass: Guildhall_V1_ResourceClass = .standard,
    position: Int32 = 1,
    etaAt: Int64? = nil,
    routeKind: Guildhall_V1_RouteKind = .hub,
    nodeName: String = "",
    cloudRunnerName: String = "",
    waitingReason: String = "",
    title: String = ""
) -> Guildhall_V1_BuildJob {
    var job = Guildhall_V1_BuildJob()
    job.id = id
    job.projectID = projectID
    job.threadID = threadID
    job.initiatorID = initiatorID
    job.kind = kind
    job.state = state
    job.resourceClass = resourceClass
    job.position = position
    job.waitingReason = waitingReason
    job.title = title
    job.enqueuedAt = 1_797_120_000_000
    if let etaAt {
        job.etaAt = etaAt
    }
    var route = Guildhall_V1_Route()
    route.kind = routeKind
    route.nodeName = nodeName
    route.cloudRunnerName = cloudRunnerName
    job.route = route
    return job
}

// MARK: - Test Suite 1: P06 New Thread Acceptance Tests

@Suite("WP-141 P06 New Thread Acceptance & Unit Tests")
struct NewThreadAcceptanceTests {
    @Test("Acceptance: Create shared and private threads with bilingual private notice, Unlimited budget default, and immediate P05 navigation")
    @MainActor
    func createSharedAndPrivateThreadsEndToEnd() async throws {
        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        appStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_alice", name: "Alice"),
            isOwner: false,
            roles: [Guildhall_V1_Role.developer.protoEnumName],
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: makeDummyStreamClient()
        )
        appStore.projectStore.replaceProjects([
            ProjectRecord(
                id: "prj_core",
                name: "Guild Hall Core",
                stage: "build",
                defaultBackend: "claude_code",
                repositoryIDs: ["repo_guildhall"],
                departmentID: "dept_eng"
            ),
        ])

        let coordinator = WorkspaceCoordinator(appStore: appStore, userDefaults: nil)
        let fakeService = FakeNewThreadServiceClient(creatorID: "mem_alice")

        // 1. Shared thread creation (preselected from P04, blank budget = Unlimited, initial prompt included).
        let sharedVM = NewThreadViewModel(
            appStore: appStore,
            preselectedProjectID: "prj_core",
            service: fakeService,
            onCreated: { created in
                await coordinator.navigate(coordinator.mainWindow, to: .thread(threadID: created.id, scrollToSeq: nil))
            }
        )
        #expect(sharedVM.selectedProjectID == "prj_core")
        #expect(sharedVM.visibility == .shared)
        #expect(sharedVM.isPrivateNoticeVisible == false)
        // R50: default budget is blank -> Unlimited (nil), never 0!
        #expect(sharedVM.parsedBudgetState == .unlimited)
        #expect(sharedVM.parsedBudgetCapMicro == nil)

        sharedVM.title = "Implement build queue strip"
        sharedVM.initialPrompt = "Let's wire live buildq updates into P02 Home."
        sharedVM.agentProfile = .claudeCode

        let createdShared = try #require(await sharedVM.submit(locale: .en))
        #expect(createdShared.visibility == Guildhall_V1_ThreadVisibility.shared.protoEnumName)
        #expect(createdShared.projectID == "prj_core")
        #expect(createdShared.title == "Implement build queue strip")
        #expect(createdShared.budgetCapMicro == nil)
        // Navigated straight to P05 thread!
        #expect(coordinator.mainWindow.route == .thread(threadID: createdShared.id, scrollToSeq: nil))
        #expect(appStore.projectStore.threadsByProject["prj_core"]?.contains(where: { $0.id == createdShared.id }) == true)

        let reqsAfterShared = await fakeService.recordedCreateRequests
        #expect(reqsAfterShared.count == 1)
        #expect(!reqsAfterShared[0].idempotencyKey.isEmpty)
        #expect(reqsAfterShared[0].visibility == .shared)
        #expect(reqsAfterShared[0].projectID == "prj_core")
        #expect(reqsAfterShared[0].backendOverride == "claude_code")
        #expect(reqsAfterShared[0].hasFirstMessage == true)
        #expect(reqsAfterShared[0].firstMessage.text == "Let's wire live buildq updates into P02 Home.")
        #expect(reqsAfterShared[0].firstMessage.mode == .queue)
        // Zero SaveBudget calls when budget was left Unlimited!
        #expect((await fakeService.recordedBudgetRequests).isEmpty)

        // 2. Private thread creation: verify bilingual private notice in en & zh-Hans + CreateThread payload + navigation.
        let privateVM = NewThreadViewModel(
            appStore: appStore,
            preselectedProjectID: "prj_core",
            service: fakeService,
            onCreated: { created in
                await coordinator.navigate(coordinator.mainWindow, to: .thread(threadID: created.id, scrollToSeq: nil))
            }
        )
        privateVM.visibility = .private
        #expect(privateVM.isPrivateNoticeVisible == true)

        let noticeEn = "\(privateVM.privateNoticeTitle(locale: .en)) \(privateVM.privateNoticeLead(locale: .en)) \(privateVM.privateNoticeBody(locale: .en))"
        let noticeZh = "\(privateVM.privateNoticeTitle(locale: .zhHans)) \(privateVM.privateNoticeLead(locale: .zhHans)) \(privateVM.privateNoticeBody(locale: .zhHans))"
        #expect(noticeEn.contains("Only you"))
        #expect(noticeEn.contains("super_admin"))
        #expect(noticeEn.contains("TV walls"))
        #expect(noticeZh.contains("只有你"))
        #expect(noticeZh.contains("超级管理员"))
        #expect(noticeZh.contains("电视墙"))

        privateVM.title = "Personal refactor notes"
        privateVM.agentProfile = .hermes
        // Leave initial prompt empty and budget blank (Unlimited).
        let createdPrivate = try #require(await privateVM.submit(locale: .zhHans))
        #expect(createdPrivate.visibility == Guildhall_V1_ThreadVisibility.private.protoEnumName)
        #expect(createdPrivate.budgetCapMicro == nil)
        #expect(coordinator.mainWindow.route == .thread(threadID: createdPrivate.id, scrollToSeq: nil))
        #expect(appStore.inboxStore.state.myThreads.contains(where: { $0.id == createdPrivate.id }))

        let reqsAfterPrivate = await fakeService.recordedCreateRequests
        #expect(reqsAfterPrivate.count == 2)
        #expect(reqsAfterPrivate[1].visibility == .private)
        #expect(reqsAfterPrivate[1].hasFirstMessage == false)
        #expect(!reqsAfterPrivate[1].idempotencyKey.isEmpty)
        #expect(reqsAfterPrivate[1].idempotencyKey != reqsAfterPrivate[0].idempotencyKey)
        #expect((await fakeService.recordedBudgetRequests).isEmpty)

        // 3. Private scratch thread (no project) with an explicit optional budget cap ($25.50).
        let scratchVM = NewThreadViewModel(
            appStore: appStore,
            preselectedProjectID: nil,
            service: fakeService,
            onCreated: { created in
                await coordinator.navigate(coordinator.mainWindow, to: .thread(threadID: created.id, scrollToSeq: nil))
            }
        )
        scratchVM.visibility = .private
        scratchVM.selectedProjectID = nil
        scratchVM.title = "Private scratchpad"
        scratchVM.budgetDollarsText = "25.50"
        #expect(scratchVM.parsedBudgetCapMicro == 25_500_000)

        let createdScratch = try #require(await scratchVM.submit(locale: .en))
        #expect(createdScratch.projectID.isEmpty)
        #expect(createdScratch.budgetCapMicro == 25_500_000)
        #expect(coordinator.mainWindow.route == .thread(threadID: createdScratch.id, scrollToSeq: nil))

        let budgetReqs = await fakeService.recordedBudgetRequests
        #expect(budgetReqs.count == 1)
        #expect(budgetReqs[0].scopeKind == "thread")
        #expect(budgetReqs[0].scopeID == createdScratch.id)
        #expect(budgetReqs[0].capMicro == 25_500_000)
    }

    @Test("P06 New Thread validation and RPC failure preserve draft state cleanly")
    @MainActor
    func newThreadValidationAndErrorHandling() async {
        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        let fakeService = FakeNewThreadServiceClient(creatorID: "mem_alice")
        var navigatedCount = 0
        let vm = NewThreadViewModel(
            appStore: appStore,
            preselectedProjectID: nil,
            service: fakeService,
            onCreated: { _ in navigatedCount += 1 }
        )

        // Missing title fails validation
        #expect(await vm.submit(locale: .en) == nil)
        #expect(vm.validationError != nil)
        #expect((await fakeService.recordedCreateRequests).isEmpty)

        // Shared without project fails validation
        vm.title = "Shared without project"
        vm.visibility = .shared
        vm.selectedProjectID = nil
        #expect(await vm.submit(locale: .zhHans) == nil)
        #expect(vm.validationError?.contains("共享线程") == true)

        // Invalid budget fails validation
        vm.visibility = .private
        vm.budgetDollarsText = "-10"
        #expect(vm.parsedBudgetState == .invalid)
        #expect(await vm.submit(locale: .en) == nil)
        #expect(vm.validationError?.contains("Unlimited") == true)

        // RPC failure surfaces submitError and does not navigate
        vm.budgetDollarsText = ""
        await fakeService.setNextError(GuildError(code: .unavailable, reason: .backendDown, message: "Hub restarting"))
        #expect(await vm.submit(locale: .en) == nil)
        #expect(vm.submitError?.contains("Hub restarting") == true)
        #expect(navigatedCount == 0)
        #expect(vm.title == "Shared without project")
    }
}

// MARK: - Test Suite 2: P02 Home "My jobs" Live Reactivity & V6 Window Countdown

@Suite("WP-141 P02 Home Live Queue Strip & Window Countdown Acceptance Tests")
struct HomeLiveReactivityTests {
    @Test("Acceptance: Home 'my jobs' strip updates < 1s across build.job.* and hub.window events, handles ETA present/null and dynamic 22:00–02:00 window")
    @MainActor
    func homeStripLiveReactivityThroughReducerActor() async throws {
        let utc = TimeZone(secondsFromGMT: 0)!
        // Fixed deterministic "now": 2026-12-13 00:40:00 UTC
        let nowMs: Int64 = 1_797_122_400_000
        let manualClock = ManualGuildClock(initialMs: nowMs)
        let offsetClock = ServerOffsetClock(base: manualClock)

        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480", clock: offsetClock)
        appStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_alice", name: "Alice"),
            isOwner: false,
            roles: [Guildhall_V1_Role.developer.protoEnumName],
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: makeDummyStreamClient()
        )
        appStore.projectStore.replaceProjects([
            ProjectRecord(id: "prj_alpha", name: "Alpha App", stage: "build", defaultBackend: "claude_code"),
        ])

        let reducer = ReducerActor(coalesceIntervalMs: 16) { update in
            await appStore.applyReducerBatch(update)
        }
        let homeVM = HomeViewModel(appStore: appStore, timeZone: utc)

        // Seed empty buildq snapshot and initial hub snapshot with 01:00–05:00 window.
        _ = await reducer.reduce(frame: buildqSnapshotFrame(seq: 1))
        var initialHubStatus = Guildhall_V1_HubStatus()
        var win1 = Guildhall_V1_WindowStatus()
        win1.enabled = true
        win1.effective = true
        win1.active = false
        win1.start = "01:00"
        win1.end = "05:00"
        win1.nextStartAt = nowMs + 20 * 60 * 1_000   // 20 min from now
        win1.state = .scheduled
        initialHubStatus.window = win1
        initialHubStatus.affectsMe = [.windowActive]
        _ = await reducer.reduce(frame: hubSnapshotFrame(seq: 1, status: initialHubStatus))

        // 1. Feed build.job.queued for Alice (with eta_at) + another member's job (must be excluded) + second job with nil eta_at (< 3 samples).
        let etaTargetMs = nowMs + 40 * 60 * 1_000   // 01:20 UTC same day
        var evQueued1 = Guildhall_V1_Event()
        evQueued1.topic = StreamTopic.buildq
        evQueued1.seq = 2
        evQueued1.type = "build.job.queued"
        var payloadQ1 = Guildhall_V1_BuildJobPayload()
        payloadQ1.job = makeBuildJobProto(
            id: "job_alice_1",
            initiatorID: "mem_alice",
            kind: .compile,
            state: .queued,
            resourceClass: .standard,
            position: 2,
            etaAt: etaTargetMs,
            routeKind: .hub,
            title: "iOS Compile"
        )
        payloadQ1.position = 2
        payloadQ1.etaAt = etaTargetMs
        evQueued1.buildJobQueued = payloadQ1
        var frameQ1 = Guildhall_V1_ServerFrame()
        frameQ1.event = evQueued1

        var evQueuedOther = Guildhall_V1_Event()
        evQueuedOther.topic = StreamTopic.buildq
        evQueuedOther.seq = 3
        evQueuedOther.type = "build.job.queued"
        var payloadOther = Guildhall_V1_BuildJobPayload()
        payloadOther.job = makeBuildJobProto(
            id: "job_bob_other",
            initiatorID: "mem_bob",
            kind: .test,
            state: .queued,
            position: 1,
            title: "Bob's Job"
        )
        payloadOther.position = 1
        evQueuedOther.buildJobQueued = payloadOther
        var frameOther = Guildhall_V1_ServerFrame()
        frameOther.event = evQueuedOther

        var evQueuedNoEta = Guildhall_V1_Event()
        evQueuedNoEta.topic = StreamTopic.buildq
        evQueuedNoEta.seq = 4
        evQueuedNoEta.type = "build.job.queued"
        var payloadNoEta = Guildhall_V1_BuildJobPayload()
        payloadNoEta.job = makeBuildJobProto(
            id: "job_alice_2",
            initiatorID: "mem_alice",
            kind: .package,
            state: .queued,
            resourceClass: .heavy,
            position: 3,
            etaAt: nil,    // < 3 samples -> nil ETA!
            routeKind: .window,
            waitingReason: "heavy_window",
            title: "macOS Release Package"
        )
        payloadNoEta.position = 3
        evQueuedNoEta.buildJobQueued = payloadNoEta
        var frameNoEta = Guildhall_V1_ServerFrame()
        frameNoEta.event = evQueuedNoEta

        _ = await reducer.reduce(frame: frameQ1)
        _ = await reducer.reduce(frame: frameOther)
        _ = await reducer.reduce(frame: frameNoEta)

        let wait1 = await waitUntil(timeoutSeconds: 1.0) {
            homeVM.myRawJobs.count == 2
        }
        #expect(wait1.passed == true)
        #expect(wait1.elapsedMs < 1000.0, "Home strip must update within < 1 s (actual: \(wait1.elapsedMs) ms)")

        // Bob's job is excluded from Alice's "My jobs" strip!
        #expect(!homeVM.myRawJobs.contains(where: { $0.id == "job_bob_other" }))

        let rowsEn = homeVM.myJobRows(locale: .en, nowMs: nowMs)
        let rowsZh = homeVM.myJobRows(locale: .zhHans, nowMs: nowMs)
        #expect(rowsEn.count == 2)

        let row1En = try #require(rowsEn.first(where: { $0.id == "job_alice_1" }))
        let row1Zh = try #require(rowsZh.first(where: { $0.id == "job_alice_1" }))
        #expect(row1En.stateLabel == "Queued")
        #expect(row1Zh.stateLabel == "排队中")
        #expect(row1En.positionBadge == "#2")
        #expect(row1En.routeLabel == "hub")
        #expect(row1Zh.routeLabel == "中枢")
        // ETA present (01:20 UTC)
        #expect(row1En.etaText?.contains("Position 2") == true)
        #expect(row1En.etaText?.contains("01:20") == true)
        #expect(row1En.etaText?.contains("estimate") == true)
        #expect(row1Zh.etaText?.contains("第 2 位") == true)
        #expect(row1Zh.etaText?.contains("01:20") == true)

        // Second job has eta_at == nil (< 3 samples) -> cleanly omits estimate!
        let row2En = try #require(rowsEn.first(where: { $0.id == "job_alice_2" }))
        let row2Zh = try #require(rowsZh.first(where: { $0.id == "job_alice_2" }))
        #expect(row2En.positionBadge == "#3")
        #expect(row2En.etaText == "Position 3")
        #expect(row2Zh.etaText == "第 3 位")
        #expect(row2En.etaText?.contains("estimate") == false)
        #expect(row2En.windowWaitText?.contains("01:00") == true)

        // Initial window banner renders 01:00, 05:00, and 20 min countdown
        let bannerBeforeEn = try #require(homeVM.windowBanner(locale: .en, nowMs: nowMs))
        #expect(bannerBeforeEn.headlineText.contains("01:00"))
        #expect(bannerBeforeEn.headlineText.contains("20 min"))
        #expect(bannerBeforeEn.scheduleRangeText?.contains("01:00–05:00") == true)

        // 2. Route job_alice_1 to a build node (`node: Lin's Mac`) -> updates < 1 s.
        var evRoutedNode = Guildhall_V1_Event()
        evRoutedNode.topic = StreamTopic.buildq
        evRoutedNode.seq = 5
        evRoutedNode.type = "build.job.routed"
        var routedNodePayload = Guildhall_V1_BuildJobRouted()
        routedNodePayload.jobID = "job_alice_1"
        var nodeRoute = Guildhall_V1_Route()
        nodeRoute.kind = .node
        nodeRoute.nodeID = "nod_lin"
        nodeRoute.nodeName = "Lin's Mac"
        routedNodePayload.route = nodeRoute
        evRoutedNode.buildJobRouted = routedNodePayload
        var frameRoutedNode = Guildhall_V1_ServerFrame()
        frameRoutedNode.event = evRoutedNode
        _ = await reducer.reduce(frame: frameRoutedNode)

        let waitNode = await waitUntil(timeoutSeconds: 1.0) {
            homeVM.myJobRows(locale: .en, nowMs: nowMs)
                .first(where: { $0.id == "job_alice_1" })?.routeLabel == "node: Lin's Mac"
        }
        #expect(waitNode.passed == true)
        #expect(waitNode.elapsedMs < 1000.0)
        #expect(
            homeVM.myJobRows(locale: .zhHans, nowMs: nowMs)
                .first(where: { $0.id == "job_alice_1" })?.routeLabel == "节点：Lin's Mac"
        )

        // 3. Route job_alice_2 to a cloud runner (`cloud: gha-macos`) -> updates < 1 s.
        var evRoutedCloud = Guildhall_V1_Event()
        evRoutedCloud.topic = StreamTopic.buildq
        evRoutedCloud.seq = 6
        evRoutedCloud.type = "build.job.routed"
        var routedCloudPayload = Guildhall_V1_BuildJobRouted()
        routedCloudPayload.jobID = "job_alice_2"
        var cloudRoute = Guildhall_V1_Route()
        cloudRoute.kind = .cloud
        cloudRoute.cloudRunnerID = "clr_gha"
        cloudRoute.cloudRunnerName = "gha-macos"
        routedCloudPayload.route = cloudRoute
        evRoutedCloud.buildJobRouted = routedCloudPayload
        var frameRoutedCloud = Guildhall_V1_ServerFrame()
        frameRoutedCloud.event = evRoutedCloud
        _ = await reducer.reduce(frame: frameRoutedCloud)

        let waitCloud = await waitUntil(timeoutSeconds: 1.0) {
            homeVM.myJobRows(locale: .en, nowMs: nowMs)
                .first(where: { $0.id == "job_alice_2" })?.routeLabel == "cloud: gha-macos"
        }
        #expect(waitCloud.passed == true)
        #expect(waitCloud.elapsedMs < 1000.0)
        #expect(
            homeVM.myJobRows(locale: .zhHans, nowMs: nowMs)
                .first(where: { $0.id == "job_alice_2" })?.routeLabel == "云端：gha-macos"
        )

        // 4. Feed hub.window changing window to 22:00–02:00 (15 min countdown) -> immediately eliminates 01:00 and 05:00!
        var evWindowChange = Guildhall_V1_Event()
        evWindowChange.topic = StreamTopic.hub
        evWindowChange.seq = 2
        evWindowChange.type = "hub.window"
        var winPayload = Guildhall_V1_HubWindowPayload()
        var win2 = Guildhall_V1_WindowStatus()
        win2.enabled = true
        win2.effective = true
        win2.active = false
        win2.start = "22:00"
        win2.end = "02:00"
        win2.nextStartAt = nowMs + 15 * 60 * 1_000   // 15 min countdown
        win2.state = .scheduled
        winPayload.window = win2
        evWindowChange.hubWindow = winPayload
        var frameWindow2 = Guildhall_V1_ServerFrame()
        frameWindow2.event = evWindowChange
        _ = await reducer.reduce(frame: frameWindow2)

        let waitWin = await waitUntil(timeoutSeconds: 1.0) {
            homeVM.windowBanner(locale: .en, nowMs: nowMs)?.startTime == "22:00"
        }
        #expect(waitWin.passed == true)
        #expect(waitWin.elapsedMs < 1000.0)

        let updatedBannerEn = try #require(homeVM.windowBanner(locale: .en, nowMs: nowMs))
        let updatedBannerZh = try #require(homeVM.windowBanner(locale: .zhHans, nowMs: nowMs))
        #expect(updatedBannerEn.startTime == "22:00")
        #expect(updatedBannerEn.endTime == "02:00")
        #expect(updatedBannerEn.headlineText.contains("22:00"))
        #expect(updatedBannerEn.headlineText.contains("15 min"))
        #expect(updatedBannerEn.scheduleRangeText?.contains("22:00–02:00") == true)
        #expect(!updatedBannerEn.headlineText.contains("01:00") && !updatedBannerEn.headlineText.contains("05:00"))
        #expect(!(updatedBannerEn.scheduleRangeText ?? "").contains("01:00"))
        #expect(updatedBannerZh.headlineText.contains("22:00"))
        #expect(updatedBannerZh.headlineText.contains("15 分钟"))
        #expect(!updatedBannerZh.headlineText.contains("01:00") && !updatedBannerZh.headlineText.contains("05:00"))

        // Also re-route job_alice_2 back to window wait and confirm 22:00 appears and 01:00 is gone!
        var evRoutedWin = Guildhall_V1_Event()
        evRoutedWin.topic = StreamTopic.buildq
        evRoutedWin.seq = 7
        evRoutedWin.type = "build.job.routed"
        var routedWinPayload = Guildhall_V1_BuildJobRouted()
        routedWinPayload.jobID = "job_alice_2"
        var winRoute = Guildhall_V1_Route()
        winRoute.kind = .window
        routedWinPayload.route = winRoute
        evRoutedWin.buildJobRouted = routedWinPayload
        var frameRoutedWin = Guildhall_V1_ServerFrame()
        frameRoutedWin.event = evRoutedWin
        _ = await reducer.reduce(frame: frameRoutedWin)

        let waitJobWin = await waitUntil(timeoutSeconds: 1.0) {
            homeVM.myJobRows(locale: .en, nowMs: nowMs)
                .first(where: { $0.id == "job_alice_2" })?.windowWaitText?.contains("22:00") == true
        }
        #expect(waitJobWin.passed == true)
        let job2WinText = homeVM.myJobRows(locale: .en, nowMs: nowMs).first(where: { $0.id == "job_alice_2" })?.windowWaitText ?? ""
        #expect(job2WinText.contains("22:00"))
        #expect(!job2WinText.contains("01:00"))

        // 5. Feed manual "Run heavy jobs now" attribution ("Started by Lin") + build.job.started -> updates < 1 s.
        var evManual = Guildhall_V1_Event()
        evManual.topic = StreamTopic.hub
        evManual.seq = 3
        evManual.type = "hub.window"
        var manualPayload = Guildhall_V1_HubWindowPayload()
        var win3 = win2
        win3.active = true
        win3.manual = true
        win3.manualBy = "Lin"
        win3.manualAt = nowMs
        win3.nextEndAt = nowMs + 60 * 60 * 1_000
        win3.state = .active
        manualPayload.window = win3
        manualPayload.manualBy = "Lin"
        manualPayload.manualAt = nowMs
        evManual.hubWindow = manualPayload
        var frameManual = Guildhall_V1_ServerFrame()
        frameManual.event = evManual

        var evStarted = Guildhall_V1_Event()
        evStarted.topic = StreamTopic.buildq
        evStarted.seq = 8
        evStarted.type = "build.job.started"
        var startedPayload = Guildhall_V1_BuildJobPayload()
        startedPayload.job = makeBuildJobProto(
            id: "job_alice_1",
            initiatorID: "mem_alice",
            kind: .compile,
            state: .running,
            position: 0,
            routeKind: .node,
            nodeName: "Lin's Mac",
            title: "iOS Compile"
        )
        evStarted.buildJobStarted = startedPayload
        var frameStarted = Guildhall_V1_ServerFrame()
        frameStarted.event = evStarted

        _ = await reducer.reduce(frame: frameManual)
        _ = await reducer.reduce(frame: frameStarted)

        let waitStarted = await waitUntil(timeoutSeconds: 1.0) {
            homeVM.runningJobCount == 1 && homeVM.windowBanner(locale: .en, nowMs: nowMs)?.isManual == true
        }
        #expect(waitStarted.passed == true)
        #expect(waitStarted.elapsedMs < 1000.0)

        let manualBannerEn = try #require(homeVM.windowBanner(locale: .en, nowMs: nowMs))
        let manualBannerZh = try #require(homeVM.windowBanner(locale: .zhHans, nowMs: nowMs))
        #expect(manualBannerEn.startedByAttribution?.contains("Started by Lin") == true)
        #expect(manualBannerZh.startedByAttribution?.contains("由 Lin") == true)
        #expect(manualBannerEn.countdownText == "1h")
        #expect(manualBannerZh.countdownText == "1 小时")

        let runningRowEn = try #require(homeVM.myJobRows(locale: .en, nowMs: nowMs).first(where: { $0.id == "job_alice_1" }))
        #expect(runningRowEn.stateLabel == "Running")
        #expect(runningRowEn.positionBadge == nil)
        #expect(runningRowEn.etaText == nil)
    }

    @Test("P02 Home enforces private-thread isolation and admin-only setup prompt visibility")
    @MainActor
    func homePrivacyIsolationAndSetupPromptGating() async {
        // Regular member: never sees setup prompt, sees shared + own private, NEVER sees Bob's private thread.
        let memberStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        memberStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_alice", name: "Alice"),
            isOwner: false,
            roles: [Guildhall_V1_Role.member.protoEnumName],
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: makeDummyStreamClient()
        )
        memberStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_shared",
            projectID: "prj_1",
            visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: "mem_bob",
            title: "Team Sprint",
            status: Guildhall_V1_ThreadStatus.running.protoEnumName,
            updatedAt: 300
        ))
        memberStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_alice_priv",
            projectID: "prj_1",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_alice",
            title: "Alice Private Notes",
            status: Guildhall_V1_ThreadStatus.idle.protoEnumName,
            updatedAt: 200
        ))
        memberStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_bob_priv",
            projectID: "prj_1",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_bob",
            title: "Bob Secret Thread",
            status: Guildhall_V1_ThreadStatus.idle.protoEnumName,
            updatedAt: 400
        ))

        let memberVM = HomeViewModel(appStore: memberStore)
        #expect(memberVM.shouldShowSetupPrompt(setupController: nil) == false)
        #expect(memberVM.filteredActiveThreads.map(\.id) == ["thr_shared", "thr_alice_priv"])

        memberVM.threadFilter = .myPrivate
        #expect(memberVM.filteredActiveThreads.map(\.id) == ["thr_alice_priv"])

        // Admin sees setup prompt only while P28 core steps 1–5 are incomplete.
        let adminStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        adminStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_admin", name: "Admin", isOwner: true),
            isOwner: true,
            roles: [Guildhall_V1_Role.superAdmin.protoEnumName],
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: makeDummyStreamClient()
        )
        let adminVM = HomeViewModel(appStore: adminStore)
        let fakeSetup = FakeSetupServiceClient()
        let setupCtrl = SetupWizardController(
            hubKey: "test-hub",
            service: fakeSetup,
            persistence: InMemorySetupPersistenceStore()
        )
        #expect(adminVM.shouldShowSetupPrompt(setupController: setupCtrl) == true)

        // Complete all 5 core steps -> setup prompt card disappears!
        await setupCtrl.loadAndResume()
        setupCtrl.orgDraft.organizationName = "Studio"
        setupCtrl.newProjectName = "Core"
        setupCtrl.addDraftProject()
        _ = await setupCtrl.completeStep1Organization(locale: .en)
        _ = await setupCtrl.completeStep2HubProfile(locale: .en)
        setupCtrl.newProviderLabel = "Anthropic"
        setupCtrl.newProviderAPIKey = "sk-test"
        if let acc = await setupCtrl.saveNewProviderAccount(locale: .en) {
            await setupCtrl.setVendorTermsChecked(accountID: acc.id, checked: true)
            _ = await setupCtrl.runProviderConnectionTest(accountID: acc.id)
        }
        _ = await setupCtrl.completeStep3Providers(locale: .en)
        _ = await setupCtrl.runToolchainCheckTest()
        _ = await setupCtrl.completeStep4Toolchains(locale: .en)
        _ = await setupCtrl.completeStep5CleanupPolicy(locale: .en)

        #expect(setupCtrl.allCoreStepsComplete == true)
        #expect(adminVM.shouldShowSetupPrompt(setupController: setupCtrl) == false)
    }
}

// MARK: - Test Suite 3: P03 Projects & P04 Project Overview Tests

@Suite("WP-141 P03 Projects & P04 Project Overview Acceptance Tests")
struct ProjectsAndOverviewTests {
    @Test("P03 Projects: search, department/stage/active-build filters, department grouping, and repo/thread/build/PR badges")
    @MainActor
    func projectsSearchFilterAndGrouping() {
        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        appStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_alice", name: "Alice"),
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: makeDummyStreamClient()
        )
        appStore.projectStore.replaceProjects([
            ProjectRecord(
                id: "prj_mobile",
                name: "Guild Mobile iOS",
                stage: "build",
                defaultBackend: "claude_code",
                repositoryIDs: ["repo_ios", "repo_shared"],
                departmentID: "dept_client"
            ),
            ProjectRecord(
                id: "prj_hub",
                name: "Hub Daemon",
                stage: "verify",
                defaultBackend: "codex",
                repositoryIDs: ["repo_guildd"],
                departmentID: "dept_platform"
            ),
            ProjectRecord(
                id: "prj_docs",
                name: "Design Specs",
                stage: "plan",
                defaultBackend: "hermes",
                repositoryIDs: [],
                departmentID: ""
            ),
        ])

        // Seed threads (2 active on prj_mobile including 1 private of Alice; 1 private of Bob must NOT be counted!)
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_m1", projectID: "prj_mobile",
            visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: "mem_alice", title: "SwiftUI nav", status: Guildhall_V1_ThreadStatus.running.protoEnumName
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_m2", projectID: "prj_mobile",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_alice", title: "My notes", status: Guildhall_V1_ThreadStatus.idle.protoEnumName
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_m_bob", projectID: "prj_mobile",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_bob", title: "Bob private", status: Guildhall_V1_ThreadStatus.idle.protoEnumName
        ))

        // Active build on prj_mobile + PR side effect on thr_m1
        var bq = BuildqState()
        bq.jobs = [
            BuildJobRecord(
                id: "job_m1",
                kind: Guildhall_V1_JobKind.compile.protoEnumName,
                projectID: "prj_mobile",
                state: Guildhall_V1_JobState.running.protoEnumName
            ),
        ]
        appStore.buildQueueStore.apply(bq)

        var ts = ThreadState(topic: "thread:thr_m1")
        ts.thread = ThreadRecord(id: "thr_m1", projectID: "prj_mobile")
        ts.sideEffects = [
            SideEffectRecord(
                id: "se_pr_1",
                threadID: "thr_m1",
                kind: "github.pr",
                target: "PR #141",
                state: Guildhall_V1_SideEffectState.confirmed.protoEnumName
            ),
        ]
        appStore.threadStore.apply(ts)

        let vm = ProjectsViewModel(appStore: appStore)
        #expect(vm.availableDepartments == ["dept_client", "dept_platform"])
        #expect(vm.availableStages == ["build", "plan", "verify"])

        // Department grouping puts named departments first and ungrouped last
        let groupsEn = vm.groupedItems(locale: .en)
        #expect(groupsEn.map(\.id) == ["dept_client", "dept_platform", "_ungrouped"])
        let mobileCard = groupsEn[0].items[0]
        #expect(mobileCard.repositoryCount == 2)
        #expect(mobileCard.activeThreadCount == 2)    // excludes Bob's private thread
        #expect(mobileCard.openBuildCount == 1)
        #expect(mobileCard.openPRCount == 1)

        // Search by repo ID
        vm.searchQuery = "repo_guildd"
        #expect(vm.filteredItems(locale: .en).map(\.id) == ["prj_hub"])

        // Filter by active builds only
        vm.clearFilters()
        vm.onlyWithActiveBuilds = true
        #expect(vm.filteredItems(locale: .zhHans).map(\.id) == ["prj_mobile"])

        // Filter by department
        vm.clearFilters()
        vm.selectedDepartmentID = "dept_platform"
        #expect(vm.filteredItems(locale: .en).map(\.id) == ["prj_hub"])
    }

    @Test("P04 Project overview: header/role badge, All/Active/Shared/My Private/Archived filters, locks, builds, PRs, and P06/P05/P22 navigation")
    @MainActor
    func projectOverviewFilteringLocksBuildsAndNavigation() async throws {
        let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
        let alice = MemberRecord(
            id: "mem_alice",
            name: "Alice",
            roles: [
                RoleGrantRecord(
                    memberID: "mem_alice",
                    role: Guildhall_V1_Role.lead.protoEnumName,
                    scope: "project:prj_alpha"
                ),
            ]
        )
        appStore.attachSharedSessionForTesting(
            member: alice,
            isOwner: false,
            roles: [Guildhall_V1_Role.developer.protoEnumName],
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
            streamClient: makeDummyStreamClient()
        )
        appStore.projectStore.replaceProjects([
            ProjectRecord(
                id: "prj_alpha",
                name: "Alpha Workspace",
                stage: "build",
                defaultBackend: "claude_code",
                feishuGroupID: "oc_group_1",
                repositoryIDs: ["repo_alpha"],
                departmentID: "dept_eng"
            ),
        ])

        // Populate shared active, my private active, other's private (MUST be excluded), and archived threads.
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_shared_active",
            projectID: "prj_alpha",
            visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: "mem_alice",
            title: "Build queue UI",
            status: Guildhall_V1_ThreadStatus.running.protoEnumName,
            branch: "wp/141-macos-home",
            updatedAt: 500
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_my_private",
            projectID: "prj_alpha",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_alice",
            title: "My private scratch",
            status: Guildhall_V1_ThreadStatus.idle.protoEnumName,
            branch: "priv/notes",
            updatedAt: 400
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_bob_private",
            projectID: "prj_alpha",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_bob",
            title: "Bob private secret",
            status: Guildhall_V1_ThreadStatus.idle.protoEnumName,
            updatedAt: 600
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_archived",
            projectID: "prj_alpha",
            visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: "mem_alice",
            title: "Old sprint",
            status: Guildhall_V1_ThreadStatus.archived.protoEnumName,
            branch: "release/0.1",
            updatedAt: 100
        ))

        // Add PR side effect on thr_shared_active + build job on prj_alpha
        var ts = ThreadState(topic: "thread:thr_shared_active")
        ts.thread = ThreadRecord(id: "thr_shared_active", projectID: "prj_alpha")
        ts.sideEffects = [
            SideEffectRecord(
                id: "se_pr_alpha",
                threadID: "thr_shared_active",
                kind: "github.pr",
                target: "CodeByVoid/guildhall#141",
                state: Guildhall_V1_SideEffectState.confirmed.protoEnumName,
                result: "Open",
                updatedAt: 550
            ),
        ]
        appStore.threadStore.apply(ts)

        var bq = BuildqState()
        bq.jobs = [
            BuildJobRecord(
                id: "job_alpha_1",
                kind: Guildhall_V1_JobKind.test.protoEnumName,
                projectID: "prj_alpha",
                threadID: "thr_shared_active",
                state: Guildhall_V1_JobState.queued.protoEnumName,
                route: RouteState(kind: Guildhall_V1_RouteKind.node.protoEnumName, nodeName: "Studio Mini"),
                position: 1,
                title: "macOS Swift Tests"
            ),
        ]
        appStore.buildQueueStore.apply(bq)

        // Fake overview RPC returning Unlimited cap (no cap_micro set) + 1 active branch lock
        var overviewResp = Guildhall_V1_GetOverviewResponse()
        overviewResp.openThreads = 2
        overviewResp.runningTurns = 1
        overviewResp.queuedJobs = 1
        overviewResp.openBacklogItems = 7
        var lockProto = Guildhall_V1_Lock()
        lockProto.resource = "repo_alpha:wp/141-macos-home"
        lockProto.holderThreadID = "thr_shared_active"
        lockProto.holderTurnID = "trn_99"
        var holder = Guildhall_V1_MemberRef()
        holder.memberID = "mem_alice"
        holder.name = "Alice"
        lockProto.holderMember = holder
        lockProto.fencingToken = 42

        let fakeOverview = FakeProjectOverviewService(overview: overviewResp, locks: [lockProto])
        let vm = ProjectOverviewViewModel(projectID: "prj_alpha", appStore: appStore, service: fakeOverview)
        await vm.load()

        // Verify header & role badge (project-scoped `lead` beats global `developer`)
        #expect(vm.effectiveRoleBadge(locale: .en).label == "Lead")
        #expect(vm.effectiveRoleBadge(locale: .zhHans).label == "项目负责人")
        #expect(vm.guildYamlSummary.defaultBackend == "claude_code")
        #expect(vm.guildYamlSummary.repositoryIDs == ["repo_alpha"])
        #expect(vm.guildYamlSummary.feishuSyncEnabled == true)
        #expect(vm.overviewMetrics?.capMicro == nil)   // R50 Unlimited

        // Verify thread filters (Bob's private thread NEVER appears in any filter!)
        vm.selectedFilter = .all
        #expect(vm.filteredThreads.map(\.id) == ["thr_shared_active", "thr_my_private", "thr_archived"])

        vm.selectedFilter = .active
        #expect(vm.filteredThreads.map(\.id) == ["thr_shared_active", "thr_my_private"])

        vm.selectedFilter = .shared
        #expect(vm.filteredThreads.map(\.id) == ["thr_shared_active", "thr_archived"])

        vm.selectedFilter = .myPrivate
        #expect(vm.filteredThreads.map(\.id) == ["thr_my_private"])

        vm.selectedFilter = .archived
        #expect(vm.filteredThreads.map(\.id) == ["thr_archived"])

        // Search within project threads
        vm.selectedFilter = .all
        vm.searchQuery = "wp/141"
        #expect(vm.filteredThreads.map(\.id) == ["thr_shared_active"])

        // Verify active branch locks, recent builds, and PRs
        #expect(vm.activeBranchLocks.count == 1)
        #expect(vm.activeBranchLocks[0].resource == "repo_alpha:wp/141-macos-home")
        #expect(vm.activeBranchLocks[0].fencingToken == 42)
        #expect(vm.recentBuildJobs(locale: .en).first?.routeLabel == "node: Studio Mini")
        #expect(vm.recentPullRequests.count == 1)
        #expect(vm.recentPullRequests[0].target == "CodeByVoid/guildhall#141")

        // Verify navigation flows from P04 -> P06 (preselected), P05, and P22 Board via WorkspaceCoordinator
        let coordinator = WorkspaceCoordinator(appStore: appStore, userDefaults: nil)
        await coordinator.navigate(coordinator.mainWindow, to: .projectOverview(projectID: "prj_alpha"))
        #expect(coordinator.mainWindow.route == .projectOverview(projectID: "prj_alpha"))

        await coordinator.navigate(coordinator.mainWindow, to: .newThread(projectID: "prj_alpha"))
        #expect(coordinator.mainWindow.route == .newThread(projectID: "prj_alpha"))

        await coordinator.navigate(coordinator.mainWindow, to: .projectBoard(projectID: "prj_alpha"))
        #expect(coordinator.mainWindow.route == .projectBoard(projectID: "prj_alpha"))

        await coordinator.navigate(coordinator.mainWindow, to: .thread(threadID: "thr_shared_active", scrollToSeq: nil))
        #expect(coordinator.mainWindow.route == .thread(threadID: "thr_shared_active", scrollToSeq: nil))
    }
}

// MARK: - Test Suite 4: Bilingual & Spec Hygiene Checks

@Suite("WP-141 Bilingual en/zh-Hans & Design/Spec Invariant Tests")
struct WP141HygieneTests {
    @Test("All WP-141 MacL10n entries are bilingual (en & zh-Hans), contain zero hardcoded 01:00/05:00, and zero Approve labels")
    func bilingualAndNoHardcodedWindowTimes() {
        let wp141Prefixes = ["mac.home.", "mac.projects.", "mac.project.", "mac.newThread."]
        let wp141Keys = MacL10n.supplementKeys.filter { key in
            wp141Prefixes.contains(where: { key.hasPrefix($0) })
        }
        #expect(wp141Keys.count >= 50)

        for key in wp141Keys {
            let entry = MacL10n.supplementEntry(for: key)
            #expect(entry != nil)
            if let entry {
                #expect(!entry.en.isEmpty, "Empty en value for \(key)")
                #expect(!entry.zhHans.isEmpty, "Empty zh-Hans value for \(key)")
                #expect(!entry.en.contains("01:00") && !entry.en.contains("05:00"), "Hardcoded window time in \(key) en")
                #expect(!entry.zhHans.contains("01:00") && !entry.zhHans.contains("05:00"), "Hardcoded window time in \(key) zh-Hans")
                #expect(!entry.en.localizedCaseInsensitiveContains("Approve"), "Forbidden 'Approve' wording in \(key)")
                #expect(!entry.zhHans.contains("批准"), "Forbidden approval wording in \(key)")
            }
        }

        // Verify zh-Hans resolution never returns zh-CN
        #expect(GuildLocale.zhHans.rawValue == "zh-Hans")
        #expect(GuildLocale.resolve("zh-CN") == .zhHans)
    }
}
