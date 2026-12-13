// GuildHallMacTests — WP-143 Acceptance & Unit Tests (P07 Run detail, P08 Build workspace, P12 Runs history):
// 1. 30-job live queue synchronization acceptance (< 1 s): feeds 30 jobs with concurrent priority/route/state
//    mutations (`build.job.queued`, `build.job.routed`, `build.job.position`, `build.job.started`,
//    `build.job.ended`) through `ReducerActor` -> `BuildQueueStore` -> `BuildWorkspaceViewModel` and
//    verifies all 30 queue positions & dynamic routes (`hub`, `node: Lin's Mac`, `cloud: github-macos`,
//    dynamic `22:00` heavy-job window with zero `01:00`/`05:00`), `eta_at` present vs nil, private thread
//    masking, and live `job:<id>` log streaming (`GetJobLog` + `job.log` stream deduplication).
// 2. Terminal takeover audit acceptance: verifies refusal when another turn holds the branch lock,
//    commands never run without a held lock, developer takeover acquires lock (60s lease / 15s heartbeat /
//    monotonic fence), executes commands strictly under held lock, and records an immutable audit entry
//    attributed to the developer for every single command.
// 3. P07 Signing & V6 Windows provider label acceptance: verifies `"Signed with: <app> · <method> · devinfo <sha7>"`,
//    Windows `none` -> `"Unsigned"` / `"未签名"`, Windows `self_signed_test` -> `"Test-signed, internal only"` /
//    `"测试签名，仅限内部"` (via catalog `signing.windows.testSigned`), production `local_pfx` -> zero warning label,
//    `Held` release shows Feishu status + `"Open in Feishu"` ONLY (zero Approve button), plus Retry/Cancel/Download.
// 4. P12 Runs history filtering, pagination, click-through navigation to P07/P08, file tree + unified diff parsing,
//    and WP-143 bilingual (en & zh-Hans) hygiene audit.

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Helpers

@MainActor
private func makeWP143AppStore(
    memberID: String = "mem_dev_lin",
    memberName: String = "Lin Chen",
    roles: Set<String> = [
        Guildhall_V1_Role.developer.protoEnumName,
        Guildhall_V1_Role.lead.protoEnumName,
        Guildhall_V1_Role.admin.protoEnumName,
    ]
) -> AppStore {
    let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
    let streamClient = StreamClient(
        config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_wp143", "dev_wp143") }
    )
    appStore.attachSharedSessionForTesting(
        member: MemberRecord(id: memberID, name: memberName),
        isOwner: false,
        roles: roles,
        privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
        streamClient: streamClient
    )
    appStore.hubStatusStore.updateConnectionState(.connected(bootID: "boot_wp143", serverTimeMs: 1_797_120_000_000))
    appStore.projectStore.replaceProjects([
        ProjectRecord(id: "prj_core", name: "Guild Hall Core", stage: "Phase 1", defaultBackend: "claude_code"),
        ProjectRecord(id: "prj_mobile", name: "Mobile Apps", stage: "Phase 1", defaultBackend: "codex"),
        ProjectRecord(id: "prj_win", name: "Windows Desktop", stage: "Phase 1", defaultBackend: "claude_code"),
    ])
    return appStore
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

private func makeBuildqSnapshotFrame(seq: Int64, jobs: [Guildhall_V1_BuildJob] = []) -> Guildhall_V1_ServerFrame {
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

private func makeHubWindowFrame(start: String, end: String, active: Bool = false) -> Guildhall_V1_ServerFrame {
    var win = Guildhall_V1_WindowStatus()
    win.enabled = true
    win.effective = true
    win.active = active
    win.start = start
    win.end = end
    win.nextStartAt = 1_797_141_600_000
    win.nextEndAt = 1_797_156_000_000

    var status = Guildhall_V1_HubStatus()
    status.window = win
    status.affectsMe = [.windowActive]

    var frame = Guildhall_V1_ServerFrame()
    frame.hubStatus = status
    return frame
}

private func makeProtoJob(
    id: String,
    projectID: String = "prj_core",
    threadID: String = "thr_1",
    initiatorID: String = "mem_dev_lin",
    kind: Guildhall_V1_JobKind = .compile,
    priority: Guildhall_V1_JobPriority = .normal,
    state: Guildhall_V1_JobState = .queued,
    position: Int32 = 1,
    etaAt: Int64? = nil,
    routeKind: Guildhall_V1_RouteKind = .hub,
    nodeName: String = "",
    cloudRunnerName: String = "",
    waitingReason: String = "",
    needsSigning: Bool = false,
    title: String = ""
) -> Guildhall_V1_BuildJob {
    var job = Guildhall_V1_BuildJob()
    job.id = id
    job.projectID = projectID
    job.threadID = threadID
    job.initiatorID = initiatorID
    job.kind = kind
    job.priority = priority
    job.state = state
    job.position = position
    job.waitingReason = waitingReason
    job.needsSigning = needsSigning
    job.title = title.isEmpty ? "Build \(id)" : title
    job.enqueuedAt = 1_797_120_000_000 + Int64(position) * 100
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

// MARK: - Suite 1: P08 30-Job Live Queue Synchronization & Streaming Log Acceptance

@Suite("WP-143 P08 Live Queue 30-Job Sync & Workspace Acceptance Tests")
struct WP143QueueSyncAndWorkspaceTests {
    @Test("Acceptance 1: 30 jobs with concurrent priority/route/state mutations sync through ReducerActor -> BuildQueueStore -> BuildWorkspaceViewModel within < 1 s")
    @MainActor
    func thirtyJobLiveQueueSynchronizationWithinOneSecond() async throws {
        let appStore = makeWP143AppStore()
        // Seed a private thread owned by another member to verify §4.7 privacy masking on queue rows.
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_other_private",
            projectID: "prj_core",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_other",
            title: "Secret Private Refactor"
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_shared",
            projectID: "prj_core",
            visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: "mem_dev_lin",
            title: "macOS Build Queue UI"
        ))

        let fakeService = FakeBuildWorkspaceServiceClient()
        let utc = TimeZone(secondsFromGMT: 0)!
        let vm = BuildWorkspaceViewModel(appStore: appStore, service: fakeService, timeZone: utc)

        let reducer = ReducerActor(coalesceIntervalMs: 16) { update in
            await appStore.applyReducerBatch(update)
        }

        let startClock = Date()
        var seq: Int64 = 1

        // 1. Configure dynamic exclusive window 22:00–02:00 (must eliminate any 01:00/05:00 literal).
        await reducer.reduce(frame: makeHubWindowFrame(start: "22:00", end: "02:00", active: false))
        await reducer.reduce(frame: makeBuildqSnapshotFrame(seq: seq))
        seq += 1

        // 2. Enqueue 30 jobs with diverse routes: hub, node: Lin's Mac, cloud: github-macos, heavy window.
        let nowMs: Int64 = 1_797_120_000_000
        for idx in 1...30 {
            let jobID = String(format: "job_%02d", idx)
            let routeKind: Guildhall_V1_RouteKind
            let nodeName: String
            let cloudName: String
            let waitingReason: String
            let etaAt: Int64?

            switch idx % 4 {
            case 1:
                routeKind = .hub; nodeName = ""; cloudName = ""; waitingReason = ""
                etaAt = nowMs + Int64(idx * 60_000)
            case 2:
                routeKind = .node; nodeName = "Lin's Mac"; cloudName = ""; waitingReason = ""
                etaAt = nowMs + Int64(idx * 60_000)
            case 3:
                routeKind = .cloud; nodeName = ""; cloudName = "github-macos"; waitingReason = ""
                etaAt = nil // < 3 samples -> ETA must be omitted cleanly (R48)
            default:
                routeKind = .window; nodeName = ""; cloudName = ""; waitingReason = "heavy_window"
                etaAt = nil
            }

            let protoJob = makeProtoJob(
                id: jobID,
                projectID: idx % 2 == 0 ? "prj_mobile" : "prj_core",
                threadID: idx == 5 ? "thr_other_private" : "thr_shared",
                initiatorID: idx % 3 == 0 ? "mem_bob" : "mem_dev_lin",
                kind: idx % 5 == 0 ? .release : .compile,
                priority: .normal,
                state: .queued,
                position: Int32(idx),
                etaAt: etaAt,
                routeKind: routeKind,
                nodeName: nodeName,
                cloudRunnerName: cloudName,
                waitingReason: waitingReason,
                needsSigning: idx % 5 == 0
            )
            var payload = Guildhall_V1_BuildJobPayload()
            payload.job = protoJob
            payload.position = Int32(idx)
            if let etaAt { payload.etaAt = etaAt }
            payload.route = protoJob.route

            var ev = Guildhall_V1_Event()
            ev.topic = StreamTopic.buildq
            ev.seq = seq
            ev.at = nowMs + seq
            ev.type = "build.job.queued"
            ev.buildJobQueued = payload
            seq += 1

            var frame = Guildhall_V1_ServerFrame()
            frame.event = ev
            await reducer.reduce(frame: frame)
        }

        // 3. Concurrent mutations:
        //    - job_01 starts running on hub (`build.job.started`)
        //    - job_30 is promoted to P0 at position #1 and routed to `node: Lin's Mac` (`build.job.position` + `build.job.routed`)
        //    - job_02 finishes (`build.job.ended`) -> drops out of active queue
        //    - Remaining active queued jobs (job_03..job_29) shift to positions #2..#28.
        do {
            var j1 = makeProtoJob(id: "job_01", state: .running, position: 0, routeKind: .hub)
            j1.startedAt = nowMs + 500
            var startPayload = Guildhall_V1_BuildJobPayload()
            startPayload.job = j1
            startPayload.position = 0
            var ev = Guildhall_V1_Event()
            ev.topic = StreamTopic.buildq; ev.seq = seq; ev.at = nowMs + seq
            ev.type = "build.job.started"; ev.buildJobStarted = startPayload
            seq += 1
            var f = Guildhall_V1_ServerFrame(); f.event = ev
            await reducer.reduce(frame: f)
        }

        do {
            var j2 = makeProtoJob(id: "job_02", state: .succeeded, position: 0, routeKind: .node, nodeName: "Lin's Mac")
            j2.endedAt = nowMs + 900
            j2.exitCode = 0
            var endPayload = Guildhall_V1_BuildJobPayload()
            endPayload.job = j2
            endPayload.summary = "Build succeeded"
            var ev = Guildhall_V1_Event()
            ev.topic = StreamTopic.buildq; ev.seq = seq; ev.at = nowMs + seq
            ev.type = "build.job.ended"; ev.buildJobEnded = endPayload
            seq += 1
            var f = Guildhall_V1_ServerFrame(); f.event = ev
            await reducer.reduce(frame: f)
        }

        do {
            let j30 = makeProtoJob(
                id: "job_30",
                priority: .p0,
                state: .queued,
                position: 1,
                etaAt: nowMs + 30_000,
                routeKind: .node,
                nodeName: "Lin's Mac"
            )
            var posPayload = Guildhall_V1_BuildJobPayload()
            posPayload.job = j30
            posPayload.position = 1
            posPayload.etaAt = nowMs + 30_000
            var evPos = Guildhall_V1_Event()
            evPos.topic = StreamTopic.buildq; evPos.seq = seq; evPos.at = nowMs + seq
            evPos.type = "build.job.position"; evPos.buildJobPosition = posPayload
            seq += 1
            var fPos = Guildhall_V1_ServerFrame(); fPos.event = evPos
            await reducer.reduce(frame: fPos)

            var routePayload = Guildhall_V1_BuildJobRouted()
            routePayload.jobID = "job_30"
            routePayload.node = "Lin's Mac"
            var rt = Guildhall_V1_Route()
            rt.kind = .node
            rt.nodeName = "Lin's Mac"
            routePayload.route = rt
            var evRt = Guildhall_V1_Event()
            evRt.topic = StreamTopic.buildq; evRt.seq = seq; evRt.at = nowMs + seq
            evRt.type = "build.job.routed"; evRt.buildJobRouted = routePayload
            seq += 1
            var fRt = Guildhall_V1_ServerFrame(); fRt.event = evRt
            await reducer.reduce(frame: fRt)
        }

        // Shift job_03..job_29 to server positions 2..28 via batch update.
        var shiftEvents: [Guildhall_V1_Event] = []
        for idx in 3...29 {
            let jobID = String(format: "job_%02d", idx)
            let newPos = Int32(idx - 1) // 3 -> #2 ... 29 -> #28
            let routeKind: Guildhall_V1_RouteKind
            let nodeName: String
            let cloudName: String
            let waitingReason: String
            let etaAt: Int64?

            switch idx % 4 {
            case 1:
                routeKind = .hub; nodeName = ""; cloudName = ""; waitingReason = ""
                etaAt = nowMs + Int64(newPos) * 60_000
            case 2:
                routeKind = .node; nodeName = "Lin's Mac"; cloudName = ""; waitingReason = ""
                etaAt = nowMs + Int64(newPos) * 60_000
            case 3:
                routeKind = .cloud; nodeName = ""; cloudName = "github-macos"; waitingReason = ""
                etaAt = nil
            default:
                routeKind = .window; nodeName = ""; cloudName = ""; waitingReason = "heavy_window"
                etaAt = nil
            }

            let protoJob = makeProtoJob(
                id: jobID,
                projectID: idx % 2 == 0 ? "prj_mobile" : "prj_core",
                threadID: idx == 5 ? "thr_other_private" : "thr_shared",
                kind: idx % 5 == 0 ? .release : .compile,
                state: .queued,
                position: newPos,
                etaAt: etaAt,
                routeKind: routeKind,
                nodeName: nodeName,
                cloudRunnerName: cloudName,
                waitingReason: waitingReason,
                needsSigning: idx % 5 == 0
            )
            var p = Guildhall_V1_BuildJobPayload()
            p.job = protoJob
            p.position = newPos
            if let etaAt { p.etaAt = etaAt }
            p.route = protoJob.route

            var ev = Guildhall_V1_Event()
            ev.topic = StreamTopic.buildq; ev.seq = seq; ev.at = nowMs + seq
            ev.type = "build.job.position"; ev.buildJobPosition = p
            seq += 1
            shiftEvents.append(ev)
        }
        var batch = Guildhall_V1_Batch()
        batch.events = shiftEvents
        var batchFrame = Guildhall_V1_ServerFrame()
        batchFrame.batch = batch
        await reducer.reduce(frame: batchFrame)

        // Wait for coalesced ReducerActor flush into BuildQueueStore -> BuildWorkspaceViewModel (< 1 s!).
        let syncResult = await waitUntil(timeoutSeconds: 1.0) {
            let rows = vm.liveQueueRows(locale: .en, nowMs: nowMs)
            return rows.count == 29 && rows.first?.id == "job_01" && rows.dropFirst().first?.id == "job_30"
        }
        let totalElapsedMs = Date().timeIntervalSince(startClock) * 1000.0
        #expect(syncResult.passed, "All 30 jobs must synchronize through ReducerActor -> BuildQueueStore -> BuildWorkspaceViewModel within 1 s")
        #expect(totalElapsedMs < 1000.0, "Total sync latency \(totalElapsedMs) ms exceeded 1,000 ms acceptance target")

        let rowsEN = vm.liveQueueRows(locale: .en, nowMs: nowMs)
        let rowsZH = vm.liveQueueRows(locale: .zhHans, nowMs: nowMs)
        #expect(rowsEN.count == 29) // 1 running (job_01) + 28 queued (job_30 at #1, job_03..job_29 at #2..#28); job_02 finished
        #expect(vm.recentFinishedRows(locale: .en, nowMs: nowMs).map(\.id) == ["job_02"])

        // Verify exact server order: running job_01 first, then P0 job_30 at #1, then #2..#28.
        #expect(rowsEN[0].id == "job_01")
        #expect(rowsEN[0].isRunning == true)
        #expect(rowsEN[0].routeLabel == "hub")

        #expect(rowsEN[1].id == "job_30")
        #expect(rowsEN[1].position == 1)
        #expect(rowsEN[1].positionBadge == "#1")
        #expect(rowsEN[1].routeLabel == "node: Lin's Mac")
        #expect(rowsEN[1].etaText?.contains("estimate") == true)

        for offset in 2..<rowsEN.count {
            let expectedPos = Int32(offset)
            let expectedJobID = String(format: "job_%02d", offset + 1)
            #expect(rowsEN[offset].id == expectedJobID)
            #expect(rowsEN[offset].position == expectedPos)
            #expect(rowsEN[offset].positionBadge == "#\(expectedPos)")
        }

        // Verify all four route labels including V6 `cloud: github-macos` and dynamic `22:00` heavy window (ZERO 01:00!).
        let cloudRow = try #require(rowsEN.first(where: { $0.id == "job_03" }))
        #expect(cloudRow.routeLabel == "cloud: github-macos")
        #expect(cloudRow.etaText == "Position 2", "When eta_at is nil (< 3 samples), ETA must be omitted cleanly")
        #expect(cloudRow.etaText?.contains("estimate") == false)

        let windowRowEN = try #require(rowsEN.first(where: { $0.id == "job_04" }))
        #expect(windowRowEN.routeLabel == "waiting for heavy-job window (22:00)")
        #expect(!windowRowEN.routeLabel.contains("01:00") && !windowRowEN.routeLabel.contains("05:00"))
        #expect(windowRowEN.windowWaitText?.contains("22:00") == true)
        #expect(windowRowEN.windowWaitText?.contains("01:00") == false)

        let windowRowZH = try #require(rowsZH.first(where: { $0.id == "job_04" }))
        #expect(windowRowZH.routeLabel.contains("22:00"))
        #expect(!windowRowZH.routeLabel.contains("01:00") && !windowRowZH.routeLabel.contains("05:00"))

        // Verify private thread owned by another user is masked as "Private thread" / "私有线程" (Dev Plan §4.7).
        let privateThreadRowEN = try #require(rowsEN.first(where: { $0.id == "job_05" }))
        #expect(privateThreadRowEN.threadDisplayLabel == "Private thread")
        #expect(privateThreadRowEN.needsSigning == true)
        let privateThreadRowZH = try #require(rowsZH.first(where: { $0.id == "job_05" }))
        #expect(privateThreadRowZH.threadDisplayLabel == "私有线程")

        // Verify admin Pause / Resume queue and Lead priority adjustment & Cancel/Retry controls.
        _ = await vm.pauseQueue(reason: "maintenance")
        #expect(vm.isQueuePaused == true)
        _ = await vm.resumeQueue()
        #expect(vm.isQueuePaused == false)
        _ = await vm.setPriority(jobID: "job_03", priority: .p0)
        #expect(await fakeService.priorityChanges.contains(where: { $0.jobID == "job_03" && $0.priority == .p0 }))
        _ = await vm.cancelJob("job_06")
        #expect(await fakeService.cancelledJobIDs == ["job_06"])
    }

    @Test("P08 live log streaming combines GetJobLog prefix with job:<id> stream chunks without duplicate bytes, and parses file tree + unified diff")
    @MainActor
    func jobLogStreamingAndDiffFileTree() async throws {
        let appStore = makeWP143AppStore()
        let fakeService = FakeBuildWorkspaceServiceClient()
        await fakeService.seedJob(
            BuildJobRecord(id: "job_log_1", kind: Guildhall_V1_JobKind.test.protoEnumName, projectID: "prj_core", threadID: "thr_1", state: Guildhall_V1_JobState.running.protoEnumName, title: "Swift Test"),
            logText: "line1: compiling\nline2: linking\n"
        )
        await fakeService.seedWorkspaceDiff(
            WorkspaceDiffSnapshot(
                repositoryID: "repo_guildhall",
                branch: "wp/143-macos-builds",
                lockResource: "repo_guildhall:wp/143-macos-builds",
                files: [
                    WorkspaceFileEntry(
                        path: "apple/GuildHallMac/Sources/Builds/RunDetailView.swift",
                        change: .added,
                        additions: 3,
                        deletions: 0,
                        unifiedDiff: """
                        @@ -0,0 +1,3 @@
                        +import SwiftUI
                        +public struct RunDetailView: View {
                        +}
                        """
                    ),
                    WorkspaceFileEntry(
                        path: "apple/GuildHallMac/Sources/Shell/ShellRouteContentView.swift",
                        change: .modified,
                        additions: 1,
                        deletions: 1,
                        unifiedDiff: """
                        @@ -58,2 +58,2 @@
                        -default: genericRouteShellView(route: window.route)
                        +case .runsHistory: RunsHistoryRouteHostView(coordinator: coordinator, window: window)
                        """
                    ),
                ]
            ),
            key: "job:job_log_1"
        )

        let vm = BuildWorkspaceViewModel(initialJobID: "job_log_1", appStore: appStore, service: fakeService)
        await vm.loadWorkspace()

        // Feed overlapping + new job.log chunk through ReducerActor -> AppStore.jobStore!
        let reducer = ReducerActor(coalesceIntervalMs: 0) { update in
            await appStore.applyReducerBatch(update)
        }
        var snapJob = Guildhall_V1_JobSnapshot()
        snapJob.logOffset = 17 // starts at "line2: linking\n" (overlapping with GetJobLog bytes 0..<32)
        snapJob.logTail = Data("line2: linking\n".utf8)
        var snap = Guildhall_V1_Snapshot()
        snap.topic = StreamTopic.job("job_log_1"); snap.seq = 1; snap.job = snapJob
        var snapFrame = Guildhall_V1_ServerFrame(); snapFrame.snapshot = snap
        await reducer.reduce(frame: snapFrame)

        var logPayload = Guildhall_V1_JobLogPayload()
        logPayload.jobID = "job_log_1"
        logPayload.offset = 32
        logPayload.data = Data("line3: 42 tests passed\n".utf8)
        var logEv = Guildhall_V1_Event()
        logEv.topic = StreamTopic.job("job_log_1"); logEv.seq = 2; logEv.type = "job.log"; logEv.jobLog = logPayload
        var logFrame = Guildhall_V1_ServerFrame(); logFrame.event = logEv
        await reducer.reduce(frame: logFrame)
        await reducer.flushNow()

        #expect(vm.terminalOutputText == "line1: compiling\nline2: linking\nline3: 42 tests passed\n")

        // Verify hierarchical file tree & unified diff parsing.
        #expect(vm.fileTreeNodes.count == 1)
        #expect(vm.fileTreeNodes.first?.name == "apple")
        #expect(vm.totalFileAdditions == 4)
        #expect(vm.totalFileDeletions == 1)
        let diff = try #require(vm.selectedFileDiff)
        #expect(diff.lines.contains(where: { $0.kind == .hunkHeader && $0.text.contains("@@ -0,0 +1,3 @@") }))
        #expect(diff.lines.filter { $0.kind == .addition }.count == 3)
    }
}

// MARK: - Suite 2: Terminal Takeover Under Branch Lock & Developer Audit Acceptance

@Suite("WP-143 P08 Terminal Takeover Audit & Branch-Lock Enforcement Tests")
struct WP143TerminalTakeoverAuditTests {
    @Test("Acceptance 2: Takeover is refused cleanly when another turn holds the lock; once free, developer acquires lock and every command is audited under developer identity")
    @MainActor
    func terminalTakeoverLockEnforcementAndDeveloperAudit() async throws {
        let appStore = makeWP143AppStore(
            memberID: "mem_dev_lin",
            memberName: "Lin Chen",
            roles: [Guildhall_V1_Role.developer.protoEnumName]
        )
        let fakeService = FakeBuildWorkspaceServiceClient(nowMs: 1_797_120_000_000)
        let resource = "repo_guildhall:wp/143-macos-builds"

        await fakeService.seedWorkspaceDiff(
            WorkspaceDiffSnapshot(
                repositoryID: "repo_guildhall",
                branch: "wp/143-macos-builds",
                lockResource: resource,
                files: []
            ),
            key: "default"
        )

        // 1. Another turn currently holds the branch lock -> takeover MUST be refused cleanly!
        await fakeService.seedBranchLock(WorkspaceBranchLock(
            resource: resource,
            holderTurnID: "trn_other_agent_99",
            holderThreadID: "thr_other",
            holderMemberID: "mem_bob",
            holderMemberName: "Bob",
            holderBootID: "boot_hub_1",
            fencingToken: 42,
            leaseExpiresAt: 1_797_120_060_000,
            heartbeatAt: 1_797_120_000_000,
            expired: false
        ))

        let vm = BuildWorkspaceViewModel(appStore: appStore, service: fakeService)
        await vm.loadWorkspace()

        let refused = await vm.requestTakeover(locale: .en)
        #expect(refused == false)
        #expect(vm.activeTakeoverLease == nil)
        #expect(vm.takeoverErrorMessage?.contains(resource) == true)
        #expect(vm.takeoverErrorMessage?.contains("trn_other_agent_99") == true)

        // Sending a command while lock is not held MUST be refused with zero executed commands and zero audit rows!
        let unheldResult = await vm.sendTakeoverCommand("git status", locale: .en)
        #expect(unheldResult == nil)
        #expect(await fakeService.executedTakeoverCommands.isEmpty)
        #expect(await fakeService.auditLog.isEmpty)

        // 2. Other turn releases the branch lock -> developer initiates takeover and sends commands.
        await fakeService.removeBranchLock(resource: resource)
        let acquired = await vm.requestTakeover(locale: .en)
        #expect(acquired == true)
        let lease = try #require(vm.activeTakeoverLease)
        #expect(lease.resource == resource)
        #expect(lease.holderMemberID == "mem_dev_lin")
        #expect(lease.fencingToken > 42)
        #expect(lease.leaseSeconds == 60)
        #expect(lease.heartbeatSeconds == 15)

        let res1 = try #require(await vm.sendTakeoverCommand("git status", locale: .en))
        let res2 = try #require(await vm.sendTakeoverCommand("echo hello-takeover", locale: .en))
        let res3 = try #require(await vm.sendTakeoverCommand("swift test --filter Build", locale: .en))

        #expect(res1.exitCode == 0)
        #expect(res2.output.contains("hello-takeover"))
        #expect(res3.exitCode == 0)
        #expect(vm.terminalOutputText.contains("$ git status"))
        #expect(vm.terminalOutputText.contains("$ echo hello-takeover"))
        #expect(vm.terminalOutputText.contains("$ swift test --filter Build"))

        // Verify EVERY command wrote an immutable audit entry attributed to the developer under the exact fencing token!
        let auditEntries = await fakeService.listTakeoverAuditEntries(resource: resource)
        let commandAudits = auditEntries.filter { $0.action == "terminal.takeover.command" }
        #expect(commandAudits.count == 3)
        #expect(commandAudits.map(\.command) == ["git status", "echo hello-takeover", "swift test --filter Build"])
        for entry in commandAudits {
            #expect(entry.actorMemberID == "mem_dev_lin")
            #expect(entry.actorMemberName == "Lin Chen")
            #expect(entry.resource == resource)
            #expect(entry.fencingToken == lease.fencingToken)
        }
        #expect(auditEntries.first?.action == "terminal.takeover.acquired")
        #expect(auditEntries.first?.actorMemberID == "mem_dev_lin")

        // 3. If the lock expires mid-session, further commands MUST be refused and activeTakeoverLease cleared!
        await fakeService.advanceClock(byMs: 65_000)
        let expiredRes = await vm.sendTakeoverCommand("echo should-fail", locale: .en)
        #expect(expiredRes == nil)
        #expect(vm.activeTakeoverLease == nil)
        #expect(await fakeService.executedTakeoverCommands.count == 3)
    }

    @Test("Non-developer member cannot initiate terminal takeover (R29 role gate)")
    @MainActor
    func nonDeveloperTakeoverRefused() async {
        let appStore = makeWP143AppStore(
            memberID: "mem_viewer",
            memberName: "Viewer",
            roles: [Guildhall_V1_Role.member.protoEnumName]
        )
        let fakeService = FakeBuildWorkspaceServiceClient()
        let vm = BuildWorkspaceViewModel(appStore: appStore, service: fakeService)
        #expect(vm.canInitiateTakeover == false)
        let ok = await vm.requestTakeover(locale: .zhHans)
        #expect(ok == false)
        #expect(vm.activeTakeoverLease == nil)
        #expect(vm.takeoverErrorMessage?.contains("开发者") == true)
    }
}

// MARK: - Suite 3: P07 Run Detail, Signing, V6 Windows Provider Labels & Zero-Approve Invariant

@Suite("WP-143 P07 Run Detail Signing & V6 Windows Provider Acceptance Tests")
struct WP143RunDetailSigningTests {
    @Test("Acceptance 3: Verifies Signed with format, Windows none/self_signed_test/local_pfx labels in en & zh-Hans, Held release Feishu-only link (zero Approve button), and Retry/Cancel/Download")
    @MainActor
    func runDetailSigningWindowsLabelsAndHeldFeishuOnly() async throws {
        let appStore = makeWP143AppStore()
        let fakeService = FakeBuildWorkspaceServiceClient()

        let run = RunRecord(
            id: "run_wp143_01",
            kind: Guildhall_V1_RunKind.turn.protoEnumName,
            refID: "trn_01",
            initiatorID: "mem_dev_lin",
            state: "completed",
            startedAt: 1_797_120_000_000,
            endedAt: 1_797_120_125_000,
            summary: "Ship macOS & Windows builds · 128 passed, 0 failed, 2 skipped",
            projectID: "prj_core",
            threadID: "thr_release_1",
            turn: TurnRecord(
                id: "trn_01",
                threadID: "thr_release_1",
                initiatorID: "mem_dev_lin",
                state: Guildhall_V1_TurnState.completed.protoEnumName,
                backend: "claude_code",
                profile: "build",
                model: "claude-sonnet-4",
                startedAt: 1_797_120_000_000,
                endedAt: 1_797_120_125_000,
                tokensIn: 14_200,
                tokensOut: 3_800,
                costMicro: 420_000
            ),
            costMicro: 420_000
        )

        let steps = [
            RunStepRecord(index: 1, kind: "build_job", title: "Archive macOS App Store", state: "succeeded", refID: "job_apple_signed"),
            RunStepRecord(index: 2, kind: "build_job", title: "Build Windows Unsigned MSIX", state: "succeeded", refID: "job_win_none"),
            RunStepRecord(index: 3, kind: "build_job", title: "Build Windows Test-Signed MSIX", state: "succeeded", refID: "job_win_test"),
            RunStepRecord(index: 4, kind: "build_job", title: "Build Windows Production PFX MSIX", state: "succeeded", refID: "job_win_pfx"),
            RunStepRecord(index: 5, kind: "build_job", title: "Release App Store Upload", state: "held", refID: "job_release_held"),
            RunStepRecord(index: 6, kind: "build_job", title: "Cloud UI Tests", state: "failed", refID: "job_cloud_failed"),
        ]
        let sideEffects = [
            SideEffectRecord(
                id: "se_pr_1",
                threadID: "thr_release_1",
                kind: "github.pr",
                target: "CodeByVoid/guildhall#143",
                state: Guildhall_V1_SideEffectState.confirmed.protoEnumName
            ),
        ]

        await fakeService.seedRun(run, steps: steps, sideEffects: sideEffects)

        // 1. Apple signed build: "Signed with: guild-hall · App Store · devinfo abc1234"
        await fakeService.seedJob(BuildJobRecord(
            id: "job_apple_signed",
            kind: Guildhall_V1_JobKind.package.protoEnumName,
            projectID: "prj_core",
            threadID: "thr_release_1",
            turnID: "trn_01",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.succeeded.protoEnumName,
            enqueuedAt: 1_797_120_001_000,
            startedAt: 1_797_120_002_000,
            endedAt: 1_797_120_062_000,
            exitCode: 0,
            artifacts: [
                ArtifactState(name: "GuildHall-1.0.42.dmg", sha256: "aabbccdd11223344", sizeBytes: 25 * 1024 * 1024, retentionClass: "release"),
            ],
            ranOn: "node: Lin's Mac",
            needsSigning: true,
            signedWith: SignedWithState(
                appKey: "guild-hall",
                method: "App Store",
                devinfoCommit: "abc12349999deadbeef",
                label: "signed"
            ),
            title: "Archive macOS App Store"
        ))
        await fakeService.seedArtifact(sha256: "aabbccdd11223344", data: Data("dmg-binary-bytes".utf8))

        // 2. Windows provider `none` -> "Unsigned" / "未签名"
        await fakeService.seedJob(BuildJobRecord(
            id: "job_win_none",
            kind: Guildhall_V1_JobKind.windows.protoEnumName,
            projectID: "prj_core",
            threadID: "thr_release_1",
            turnID: "trn_01",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.succeeded.protoEnumName,
            enqueuedAt: 1_797_120_002_000,
            exitCode: 0,
            artifacts: [ArtifactState(name: "GuildHall-win-unsigned.msix", sha256: "1111aaaa", sizeBytes: 18 * 1024 * 1024)],
            ranOn: "node: Win-Builder-01",
            signedWith: SignedWithState(appKey: "guildhall-win", method: "none", devinfoCommit: "", label: "unsigned"),
            title: "Build Windows Unsigned MSIX"
        ))

        // 3. Windows provider `self_signed_test` -> "Test-signed, internal only" / "测试签名，仅限内部..."
        await fakeService.seedJob(BuildJobRecord(
            id: "job_win_test",
            kind: Guildhall_V1_JobKind.windows.protoEnumName,
            projectID: "prj_core",
            threadID: "thr_release_1",
            turnID: "trn_01",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.succeeded.protoEnumName,
            enqueuedAt: 1_797_120_003_000,
            exitCode: 0,
            artifacts: [ArtifactState(name: "GuildHall-win-test.msix", sha256: "2222bbbb", sizeBytes: 18 * 1024 * 1024)],
            ranOn: "node: Win-Builder-01",
            signedWith: SignedWithState(appKey: "guildhall-win", method: "self_signed_test", devinfoCommit: "cafebabe1234", label: "test_signed"),
            title: "Build Windows Test-Signed MSIX"
        ))

        // 4. Windows production `local_pfx` -> NO warning label!
        await fakeService.seedJob(BuildJobRecord(
            id: "job_win_pfx",
            kind: Guildhall_V1_JobKind.windows.protoEnumName,
            projectID: "prj_core",
            threadID: "thr_release_1",
            turnID: "trn_01",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.succeeded.protoEnumName,
            enqueuedAt: 1_797_120_004_000,
            exitCode: 0,
            artifacts: [ArtifactState(name: "GuildHall-win-prod.msix", sha256: "3333cccc", sizeBytes: 18 * 1024 * 1024)],
            ranOn: "hub",
            needsSigning: true,
            signedWith: SignedWithState(appKey: "guildhall-win", method: "local_pfx", devinfoCommit: "def567890123", label: "signed"),
            title: "Build Windows Production PFX MSIX"
        ))

        // 5. Held release sign-off -> Feishu status + "Open in Feishu" ONLY (ZERO Approve button!)
        await fakeService.seedJob(BuildJobRecord(
            id: "job_release_held",
            kind: Guildhall_V1_JobKind.release.protoEnumName,
            projectID: "prj_core",
            threadID: "thr_release_1",
            turnID: "trn_01",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.held.protoEnumName,
            enqueuedAt: 1_797_120_005_000,
            ranOn: "hub",
            needsSigning: true,
            title: "Release App Store Upload"
        ))
        let feishuURL = URL(string: "https://applink.feishu.cn/client/approval/detail?instance=inst_999")!
        await fakeService.seedFeishuApproval(FeishuReleaseApprovalInfo(
            approvalID: "appr_999",
            jobID: "job_release_held",
            state: "pending",
            summary: "App Store v1.0.42",
            feishuURL: feishuURL
        ))

        // 6. Failed cloud job for Retry verification
        await fakeService.seedJob(BuildJobRecord(
            id: "job_cloud_failed",
            kind: Guildhall_V1_JobKind.uiTest.protoEnumName,
            projectID: "prj_core",
            threadID: "thr_release_1",
            turnID: "trn_01",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.failed.protoEnumName,
            enqueuedAt: 1_797_120_006_000,
            exitCode: 1,
            ranOn: "cloud: github-macos",
            title: "Cloud UI Tests"
        ))

        var openedURLs: [URL] = []
        let vm = RunDetailViewModel(
            runID: "run_wp143_01",
            appStore: appStore,
            service: fakeService,
            openExternalURL: { url in openedURLs.append(url) }
        )
        await vm.load()

        // Verify Run Summary metadata
        #expect(vm.projectName == "Guild Hall Core")
        #expect(vm.backendAndModelText == "claude_code · claude-sonnet-4 · build")
        #expect(vm.costText == "$0.42")
        #expect(vm.linkedThreadID == "thr_release_1")
        #expect(vm.linkedPR?.target == "CodeByVoid/guildhall#143")
        #expect(vm.testSummary == RunTestSummary(passed: 128, failed: 0, skipped: 2))

        let rowsEN = vm.jobRows(locale: .en)
        let rowsZH = vm.jobRows(locale: .zhHans)
        #expect(rowsEN.count == 6)

        // 1. Apple "Signed with: guild-hall · App Store · devinfo abc1234"
        let appleEN = try #require(rowsEN.first(where: { $0.id == "job_apple_signed" }))
        #expect(appleEN.signing.signedWithLine == "Signed with: guild-hall · App Store · devinfo abc1234")
        #expect(appleEN.signing.windowsProviderLabel == nil)
        #expect(appleEN.ranOnLabel == "node: Lin's Mac")
        #expect(appleEN.exitCodeLabel == "Exit 0")
        #expect(appleEN.artifacts.first?.formattedSize == "25.0 MiB")

        // 2. Windows provider `none` -> "Unsigned" / "未签名"
        let winNoneEN = try #require(rowsEN.first(where: { $0.id == "job_win_none" }))
        let winNoneZH = try #require(rowsZH.first(where: { $0.id == "job_win_none" }))
        #expect(winNoneEN.signing.windowsProviderLabel == "Unsigned")
        #expect(winNoneZH.signing.windowsProviderLabel == "未签名")
        #expect(winNoneEN.signing.smartScreenNote != nil)

        // 3. Windows provider `self_signed_test` -> "Test-signed, internal only" / "测试签名，仅限内部"
        let winTestEN = try #require(rowsEN.first(where: { $0.id == "job_win_test" }))
        let winTestZH = try #require(rowsZH.first(where: { $0.id == "job_win_test" }))
        #expect(winTestEN.signing.windowsProviderLabel == "Test-signed, internal only")
        #expect(winTestZH.signing.windowsProviderLabel?.contains("测试签名，仅限内部") == true)
        #expect(winTestEN.signing.signedWithLine == "Signed with: guildhall-win · self_signed_test · devinfo cafebab")

        // 4. Windows production `local_pfx` -> ZERO warning label!
        let winPfxEN = try #require(rowsEN.first(where: { $0.id == "job_win_pfx" }))
        let winPfxZH = try #require(rowsZH.first(where: { $0.id == "job_win_pfx" }))
        #expect(winPfxEN.signing.windowsProviderLabel == nil)
        #expect(winPfxZH.signing.windowsProviderLabel == nil)
        #expect(winPfxEN.signing.smartScreenNote == nil)
        #expect(winPfxEN.signing.signedWithLine == "Signed with: guildhall-win · local_pfx · devinfo def5678")

        // 5. Held release -> Feishu status + "Open in Feishu" ONLY, ZERO Approve button!
        let heldEN = try #require(rowsEN.first(where: { $0.id == "job_release_held" }))
        let heldZH = try #require(rowsZH.first(where: { $0.id == "job_release_held" }))
        #expect(heldEN.isHeldRelease == true)
        #expect(heldEN.feishuActionLabel == "Open in Feishu")
        #expect(heldZH.feishuActionLabel == "在飞书中打开")

        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            let row = locale == .en ? heldEN : heldZH
            let buttons = vm.actionButtonTitles(for: row, locale: locale)
            #expect(buttons.contains(locale == .en ? "Open in Feishu" : "在飞书中打开"))
            for title in buttons {
                #expect(!title.localizedCaseInsensitiveContains("approve"), "R6 violation: Approve button found: \(title)")
                #expect(!title.contains("批准"), "R6 violation: 批准 button found: \(title)")
            }
        }

        vm.openInFeishu(try #require(heldEN.feishuApproval))
        #expect(openedURLs == [feishuURL])

        // 6. Cloud ranOn + Retry + Cancel + Artifact download
        let cloudEN = try #require(rowsEN.first(where: { $0.id == "job_cloud_failed" }))
        #expect(cloudEN.ranOnLabel == "cloud: github-macos")
        #expect(cloudEN.canRetry == true)

        let retried = try #require(await vm.retryJob("job_cloud_failed"))
        #expect(retried.retryOf == "job_cloud_failed")
        _ = await vm.cancelJob("job_release_held")
        #expect(await fakeService.cancelledJobIDs == ["job_release_held"])
        let firstArtifact = try #require(appleEN.artifacts.first?.artifact)
        let downloadedURL = try #require(await vm.downloadArtifact(firstArtifact, jobID: "job_apple_signed"))
        #expect(FileManager.default.fileExists(atPath: downloadedURL.path))
    }
}

// MARK: - Suite 4: P12 Runs History Multi-Axis Filtering, Pagination & Navigation

@Suite("WP-143 P12 Runs History Filtering, Pagination & Bilingual Invariant Tests")
struct WP143RunsHistoryTests {
    @Test("Acceptance 4: P12 filters across project, kind, state, route, initiator, and search query, paginates, and navigates to P07/P08 in en & zh-Hans")
    @MainActor
    func runsHistoryMultiAxisFilteringAndNavigation() async throws {
        let appStore = makeWP143AppStore()
        let coordinator = WorkspaceCoordinator(appStore: appStore, locale: .en, userDefaults: nil)
        let fakeService = FakeBuildWorkspaceServiceClient()

        await fakeService.seedRun(RunRecord(
            id: "run_101",
            kind: Guildhall_V1_RunKind.turn.protoEnumName,
            refID: "trn_101",
            initiatorID: "mem_alice",
            state: "completed",
            startedAt: 1_797_120_500_000,
            endedAt: 1_797_120_560_000,
            summary: "Implement macOS run detail screen",
            projectID: "prj_core",
            threadID: "thr_101",
            turn: TurnRecord(id: "trn_101", backend: "claude_code", model: "claude-sonnet-4"),
            costMicro: 150_000
        ))
        await fakeService.seedRun(RunRecord(
            id: "run_102",
            kind: Guildhall_V1_RunKind.automation.protoEnumName,
            refID: "aut_nightly",
            initiatorID: "mem_bob",
            state: "failed",
            startedAt: 1_797_120_400_000,
            endedAt: 1_797_120_445_000,
            summary: "Nightly dependency check failed",
            projectID: "prj_mobile",
            costMicro: 50_000
        ))

        await fakeService.seedJob(BuildJobRecord(
            id: "job_201",
            kind: Guildhall_V1_JobKind.windows.protoEnumName,
            projectID: "prj_win",
            threadID: "thr_win",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.succeeded.protoEnumName,
            enqueuedAt: 1_797_120_600_000,
            startedAt: 1_797_120_601_000,
            endedAt: 1_797_120_650_000,
            ranOn: "node: Win-Builder-01",
            signedWith: SignedWithState(appKey: "guildhall-win", method: "none", label: "unsigned"),
            title: "Windows MSIX Nightly"
        ))
        await fakeService.seedJob(BuildJobRecord(
            id: "job_202",
            kind: Guildhall_V1_JobKind.uiTest.protoEnumName,
            projectID: "prj_mobile",
            threadID: "thr_mob",
            initiatorID: "mem_alice",
            state: Guildhall_V1_JobState.failed.protoEnumName,
            enqueuedAt: 1_797_120_700_000,
            startedAt: 1_797_120_702_000,
            endedAt: 1_797_120_790_000,
            ranOn: "cloud: github-macos",
            title: "iOS Simulator UI Tests"
        ))
        await fakeService.seedJob(BuildJobRecord(
            id: "job_203",
            kind: Guildhall_V1_JobKind.release.protoEnumName,
            projectID: "prj_core",
            threadID: "thr_rel",
            initiatorID: "mem_dev_lin",
            state: Guildhall_V1_JobState.held.protoEnumName,
            enqueuedAt: 1_797_120_800_000,
            ranOn: "hub",
            needsSigning: true,
            title: "macOS Release Candidate"
        ))

        let vm = RunsHistoryViewModel(appStore: appStore, service: fakeService)
        await vm.load()

        for locale in [GuildLocale.en, GuildLocale.zhHans] {
            vm.clearFilters()
            #expect(vm.filteredRows(locale: locale).count == 5)

            // 1. Project filter
            vm.selectedProjectID = "prj_mobile"
            #expect(Set(vm.filteredRows(locale: locale).map(\.id)) == ["run:run_102", "job:job_202"])

            // 2. Kind filter (combined with project)
            vm.selectedKind = "ui_test"
            #expect(vm.filteredRows(locale: locale).map(\.id) == ["job:job_202"])

            // 3. State filter
            vm.clearFilters()
            vm.selectedState = "failed"
            #expect(Set(vm.filteredRows(locale: locale).map(\.id)) == ["run:run_102", "job:job_202"])

            // 4. Route filter (`cloud`, `node`, `hub`)
            vm.clearFilters()
            vm.selectedRoute = .cloud
            #expect(vm.filteredRows(locale: locale).map(\.id) == ["job:job_202"])
            vm.selectedRoute = .node
            #expect(vm.filteredRows(locale: locale).map(\.id) == ["job:job_201"])
            vm.selectedRoute = .hub
            #expect(Set(vm.filteredRows(locale: locale).map(\.id)) == ["run:run_101", "run:run_102", "job:job_203"])

            // 5. Initiator filter
            vm.clearFilters()
            vm.selectedInitiatorID = "mem_dev_lin"
            #expect(Set(vm.filteredRows(locale: locale).map(\.id)) == ["job:job_201", "job:job_203"])

            // 6. Search query filter
            vm.clearFilters()
            vm.searchQuery = "msix"
            #expect(vm.filteredRows(locale: locale).map(\.id) == ["job:job_201"])
        }

        // 7. Pagination check
        vm.clearFilters()
        vm.pageSize = 2
        let page1 = vm.paginatedRows(locale: .en)
        #expect(page1.totalCount == 5)
        #expect(page1.totalPages == 3)
        #expect(page1.rows.count == 2)
        vm.goToNextPage(totalPages: page1.totalPages)
        let page2 = vm.paginatedRows(locale: .en)
        #expect(page2.page == 2)
        #expect(page2.rows.count == 2)
        vm.goToNextPage(totalPages: page1.totalPages)
        let page3 = vm.paginatedRows(locale: .en)
        #expect(page3.page == 3)
        #expect(page3.rows.count == 1)

        // 8. Click-through navigation to P07 Run detail and P08 Build workspace via WorkspaceCoordinator
        let all = vm.allRows(locale: .en)
        let runRow = try #require(all.first(where: { $0.id == "run:run_101" }))
        let jobRow = try #require(all.first(where: { $0.id == "job:job_202" }))

        await coordinator.navigate(coordinator.mainWindow, to: runRow.primaryRoute)
        #expect(coordinator.mainWindow.route == .runDetail(runID: "run_101"))

        await coordinator.navigate(coordinator.mainWindow, to: jobRow.primaryRoute)
        #expect(coordinator.mainWindow.route == .buildWorkspace(jobID: "job_202"))
    }

    @Test("All WP-143 MacL10n entries are bilingual (en & zh-Hans), zero hardcoded 01:00/05:00, zero zh-CN, and zero Approve/批准 wording")
    func wp143BilingualAndSpecHygieneAudit() {
        let wp143Keys = MacL10n.supplementKeys.filter { $0.hasPrefix("mac.builds.") }
        #expect(wp143Keys.count >= 60)

        for key in wp143Keys {
            let entry = MacL10n.supplementEntry(for: key)
            #expect(entry != nil, "Missing supplement entry for \(key)")
            if let entry {
                #expect(!entry.en.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "Empty en for \(key)")
                #expect(!entry.zhHans.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "Empty zh-Hans for \(key)")
                #expect(!entry.en.contains("01:00") && !entry.en.contains("05:00"), "Hardcoded window time in \(key) en")
                #expect(!entry.zhHans.contains("01:00") && !entry.zhHans.contains("05:00"), "Hardcoded window time in \(key) zh-Hans")
                #expect(!entry.en.contains("zh-CN") && !entry.zhHans.contains("zh-CN"), "Disallowed zh-CN locale in \(key)")
                #expect(!entry.en.localizedCaseInsensitiveContains("approve"), "R6 violation: Approve in \(key) en")
                #expect(!entry.zhHans.contains("批准"), "R6 violation: 批准 in \(key) zh-Hans")
            }
        }
    }
}
