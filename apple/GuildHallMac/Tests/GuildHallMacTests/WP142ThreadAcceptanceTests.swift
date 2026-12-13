// GuildHallMacTests — WP-142 P05 Thread Acceptance & Performance Tests:
// 1. 10,000-event cache open benchmark: real GRDB GuildCacheDatabase seeded with 10,000 thread events ->
//    ThreadViewModel.openFromCache() cold load + timeline hydration ≤ 300 ms + NSTableView virtualization & scrollToSeq.
// 2. 3 concurrent streaming threads frame-pacing test: rapid agent.text.delta frames across 3 concurrent
//    ThreadViewModel instances simultaneously -> off-main reduction verified, ≤ 1 UI publish per 16 ms frame
//    (strictly bounded coalesced publish count), zero lost/corrupted text, and zero full NSTableView reloads.
// 3. Offline outbox FIFO once-only delivery test: enqueue 5 messages offline, reconnect with simulated
//    transient drop AND dropped-reply-after-accept retry -> exact FIFO ordering, preserved client_msg_id,
//    each message delivered exactly once.
// 4. Composer Queue/Steer, GRDB draft persistence, Edit/Withdraw queued, Stop turn.
// 5. Interrupted banner (Confirmed vs Uncertain side effects never auto-replayed; explicit Check/RunAgain/Discard
//    via ResolveSideEffect; Continue & Restart) in en & zh-Hans.
// 6. Catch-up card (structured Summary/Next steps/Blockers, collapse, edit) + Comments, Reactions,
//    Pin decision, Tag, Branch thread, and Release sign-off (never labelled Approve).
// 7. Right Inspector Panel (all 6 tabs + dynamic {start}/{end}/{countdown} eliminating 01:00 on 22:00–02:00)
//    in both en and zh-Hans, plus MacL10n bilingual hygiene audit.

import AppKit
import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitData
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Helpers

@MainActor
private func makeTestAppStore(memberID: String = "mem_alice", memberName: String = "Alice") -> AppStore {
    let appStore = AppStore(hubURLString: "http://127.0.0.1:8480")
    let streamClient = StreamClient(
        config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_wp142", "dev_wp142") }
    )
    appStore.attachSharedSessionForTesting(
        member: MemberRecord(id: memberID, name: memberName),
        isOwner: false,
        roles: [Guildhall_V1_Role.developer.protoEnumName, Guildhall_V1_Role.releaseManager.protoEnumName],
        privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
        streamClient: streamClient
    )
    appStore.hubStatusStore.updateConnectionState(.connected(bootID: "boot_wp142", serverTimeMs: 1_797_120_000_000))
    return appStore
}

private func makeThreadSnapshotFrame(
    threadID: String,
    projectID: String = "prj_core",
    title: String = "P05 Thread Session",
    branch: String = "wp/142-macos-thread",
    visibility: Guildhall_V1_ThreadVisibility = .shared,
    seq: Int64 = 1,
    catchUp: Guildhall_V1_CatchUpCard? = nil,
    runningTurn: Guildhall_V1_Turn? = nil,
    queued: [Guildhall_V1_Message] = [],
    sideEffects: [Guildhall_V1_SideEffect] = [],
    jobs: [Guildhall_V1_BuildJob] = [],
    signoffs: [Guildhall_V1_SignOffRequest] = []
) -> Guildhall_V1_ServerFrame {
    var thread = Guildhall_V1_Thread()
    thread.id = threadID
    thread.projectID = projectID
    thread.title = title
    thread.branch = branch
    thread.repositoryID = "repo_guildhall"
    thread.visibility = visibility
    thread.status = runningTurn != nil ? .running : .idle
    thread.lastSeq = seq
    thread.createdAt = 1_797_120_000_000
    thread.updatedAt = 1_797_120_000_000

    var snapData = Guildhall_V1_ThreadSnapshot()
    snapData.thread = thread
    snapData.queued = queued
    snapData.openSideEffects = sideEffects
    snapData.jobs = jobs
    snapData.signoffs = signoffs
    if let catchUp { snapData.catchUp = catchUp }
    if let runningTurn { snapData.runningTurn = runningTurn }

    var snap = Guildhall_V1_Snapshot()
    snap.topic = StreamTopic.thread(threadID)
    snap.seq = seq
    snap.thread = snapData

    var frame = Guildhall_V1_ServerFrame()
    frame.snapshot = snap
    return frame
}

private func makeTextDeltaFrame(
    threadID: String,
    seq: Int64,
    turnID: String,
    itemID: String,
    chunk: String
) -> Guildhall_V1_ServerFrame {
    var payload = Guildhall_V1_AgentText()
    payload.turnID = turnID
    payload.itemID = itemID
    payload.text = chunk

    var ev = Guildhall_V1_Event()
    ev.topic = StreamTopic.thread(threadID)
    ev.seq = seq
    ev.at = 1_797_120_000_000 + seq
    ev.type = "agent.text.delta"
    ev.agentTextDelta = payload

    var frame = Guildhall_V1_ServerFrame()
    frame.event = ev
    return frame
}

// MARK: - Test Suite 1: Performance & Virtualized NSTableView Acceptance Benchmarks

@Suite("WP-142 Performance & Virtualized Timeline Acceptance Tests")
struct WP142PerformanceAcceptanceTests {
    @Test("Acceptance 1: 10,000-event thread opens from real GRDB cache in ≤ 300 ms and virtualizes cleanly in NSTableView")
    @MainActor
    func tenThousandEventCacheOpenBenchmark() async throws {
        let threadID = "thr_bench_10k"
        let topic = StreamTopic.thread(threadID)
        let db = try GuildCacheDatabase(inMemory: true, maxEventsPerThread: 10_000)

        // Seed initial snapshot at seq 0.
        var thread = Guildhall_V1_Thread()
        thread.id = threadID
        thread.projectID = "prj_core"
        thread.title = "10k Cached Events Thread"
        thread.visibility = .shared
        thread.status = .idle
        var threadSnap = Guildhall_V1_ThreadSnapshot()
        threadSnap.thread = thread
        var snap = Guildhall_V1_Snapshot()
        snap.topic = topic
        snap.seq = 0
        snap.thread = threadSnap
        try db.saveSnapshot(CachedSnapshotRecord(
            topic: topic,
            seq: 0,
            payload: try snap.serializedData(),
            updatedAt: 1_797_120_000_000
        ))

        // Seed 10,000 realistic thread events (messages, agent replies, comments) in GRDB.
        var cachedRows: [CachedThreadEventRecord] = []
        cachedRows.reserveCapacity(10_000)
        for seq in Int64(1)...Int64(10_000) {
            var msg = Guildhall_V1_Message()
            msg.id = "msg_\(seq)"
            msg.threadID = threadID
            msg.seq = seq
            msg.senderID = (seq % 2 == 0) ? "" : "mem_alice"
            msg.kind = (seq % 10 == 0) ? .comment : ((seq % 2 == 0) ? .agent : .prompt)
            msg.state = .answered
            msg.text = "Cached timeline event #\(seq) verifying ≤300ms GRDB hydration"
            msg.createdAt = 1_797_120_000_000 + seq * 100

            var mp = Guildhall_V1_MessagePayload()
            mp.message = msg

            var ev = Guildhall_V1_Event()
            ev.topic = topic
            ev.seq = seq
            ev.at = msg.createdAt
            ev.type = (msg.kind == .comment) ? "comment.added" : "message.added"
            if msg.kind == .comment {
                ev.commentAdded = mp
            } else {
                ev.messageAdded = mp
            }

            cachedRows.append(CachedThreadEventRecord(
                threadID: threadID,
                seq: seq,
                payload: try ev.serializedData(),
                at: ev.at
            ))
        }
        try db.appendThreadEvents(threadID: threadID, events: cachedRows, openedAt: 1_797_120_000_000)
        #expect(try db.countThreadEvents(threadID: threadID) == 10_000)

        let appStore = makeTestAppStore()
        let vm = ThreadViewModel(threadID: threadID, appStore: appStore, cacheDatabase: db, locale: .en)

        // Measure cold cache open + timeline snapshot hydration.
        let elapsedMs = await vm.openFromCache()
        #expect(vm.cachedEventCountLoaded == 10_000)
        #expect(vm.threadState.messages.count == 10_000)
        #expect(vm.timelineItems.count == 10_000)
        #expect(elapsedMs <= 300.0, "10,000-event cache open took \(String(format: "%.1f", elapsedMs)) ms (budget ≤ 300 ms)")

        // Verify virtualized NSTableView mounts 10,000 rows and supports jump to seq 5000.
        let tableCoordinator = ThreadTimelineTableCoordinator(locale: .en)
        let scrollView = tableCoordinator.makeScrollView()
        scrollView.frame = NSRect(x: 0, y: 0, width: 720, height: 600)
        tableCoordinator.applyUpdate(
            items: vm.timelineItems,
            diff: vm.lastTimelineDiff,
            revision: vm.timelineRevision,
            locale: .en,
            actions: ThreadTimelineCellActions(),
            scrollToSeq: 5_000
        )
        #expect(tableCoordinator.tableView?.numberOfRows == 10_000)
        #expect(tableCoordinator.lastHighlightedSeq == 5_000)
        #expect(tableCoordinator.lastScrolledRow == 4_999)
        // Virtualization invariant: AppKit never allocates 10,000 cell views up front.
        #expect(tableCoordinator.cellAllocationCount < 200)
    }

    @Test("Acceptance 2: 3 concurrent streaming threads reduce off-main with ≤ 1 UI publish per 16 ms frame and zero lost/corrupted text")
    @MainActor
    func threeConcurrentStreamingThreadsFramePacing() async throws {
        let appStore = makeTestAppStore()
        let threadIDs = ["thr_stream_1", "thr_stream_2", "thr_stream_3"]
        let chunksPerThread = 150

        let vms = threadIDs.map { id in
            ThreadViewModel(threadID: id, appStore: appStore, locale: .en, coalesceIntervalMs: 16)
        }

        // Seed each thread with an active running turn snapshot.
        for (idx, vm) in vms.enumerated() {
            var turn = Guildhall_V1_Turn()
            turn.id = "trn_\(idx + 1)"
            turn.threadID = vm.threadID
            turn.backend = (idx == 0) ? "hermes" : ((idx == 1) ? "claude_code" : "codex")
            turn.state = .running
            await vm.ingestStreamFrame(makeThreadSnapshotFrame(threadID: vm.threadID, seq: 1, runningTurn: turn))
            await vm.flushPendingReductions()
        }

        let startPublishCounts = vms.map(\.uiPublishCount)

        // Attach a live NSTableView coordinator to thread 1 to verify zero full reloads during streaming deltas.
        let tvCoord = ThreadTimelineTableCoordinator(locale: .en)
        let sv = tvCoord.makeScrollView()
        sv.frame = NSRect(x: 0, y: 0, width: 720, height: 500)
        tvCoord.applyUpdate(
            items: vms[0].timelineItems,
            diff: nil,
            revision: vms[0].timelineRevision,
            locale: .en,
            actions: ThreadTimelineCellActions(),
            scrollToSeq: nil
        )
        let initialFullReloads = tvCoord.fullReloadCount

        // Drive 150 rapid agent.text.delta frames across all 3 threads concurrently in 3 bursts (~65 ms total).
        let expectedStrings: [String] = threadIDs.map { tid in
            (1...chunksPerThread).map { "[\(tid):#\($0)]" }.joined()
        }

        let streamStartNs = DispatchTime.now().uptimeNanoseconds
        await withTaskGroup(of: Void.self) { group in
            for (idx, vm) in vms.enumerated() {
                let tid = vm.threadID
                let turnID = "trn_\(idx + 1)"
                group.addTask {
                    for chunkIdx in 1...chunksPerThread {
                        let frame = makeTextDeltaFrame(
                            threadID: tid,
                            seq: Int64(chunkIdx + 1),
                            turnID: turnID,
                            itemID: "item_\(idx + 1)",
                            chunk: "[\(tid):#\(chunkIdx)]"
                        )
                        await vm.ingestStreamFrame(frame)
                        // Pace in 3 bursts across ~60 ms so multiple 16 ms frames elapse while heavily coalescing.
                        if chunkIdx == 50 || chunkIdx == 100 {
                            try? await Task.sleep(nanoseconds: 24_000_000)
                        }
                    }
                }
            }
        }
        // Let the last 16 ms window settle, then flush deterministically.
        try? await Task.sleep(nanoseconds: 25_000_000)
        for vm in vms {
            await vm.flushPendingReductions()
        }
        let streamElapsedMs = Double(DispatchTime.now().uptimeNanoseconds - streamStartNs) / 1_000_000.0

        // Feed thread 1's final streaming delta state into NSTableView and confirm incremental update (no full reload).
        tvCoord.applyUpdate(
            items: vms[0].timelineItems,
            diff: vms[0].lastTimelineDiff,
            revision: vms[0].timelineRevision,
            locale: .en,
            actions: ThreadTimelineCellActions(),
            scrollToSeq: nil
        )
        #expect(tvCoord.fullReloadCount == initialFullReloads || vms[0].timelineItems.count == 1)

        // Verify all 3 threads: off-main reduction, bounded coalesced publishes (≤ 1/16ms + 2 margin), exact intact text!
        let maxExpectedPublishes = max(4, Int(ceil(streamElapsedMs / 16.0)) + 2)
        for (idx, vm) in vms.enumerated() {
            let metrics = await vm.reductionMetrics()
            #expect(metrics.total == chunksPerThread + 1)
            #expect(metrics.offMain == metrics.total, "Every frame must reduce off the main thread")

            let deltaPublishes = vm.uiPublishCount - startPublishCounts[idx]
            #expect(deltaPublishes >= 1)
            #expect(deltaPublishes <= maxExpectedPublishes, "Expected ≤ \(maxExpectedPublishes) coalesced publishes for \(chunksPerThread) frames, got \(deltaPublishes)")
            #expect(deltaPublishes < chunksPerThread / 5, "Coalescing must batch rapid delta bursts")

            let accumulated = vm.threadState.streamingItems.first?.text ?? ""
            #expect(accumulated == expectedStrings[idx], "Zero lost or corrupted text across concurrent streams")
        }
    }

    @Test("Acceptance 3: Offline outbox delivers 5 messages in exact FIFO order exactly once across transient drops and duplicate-reply retries")
    @MainActor
    func offlineOutboxFIFOOnceOnlyDelivery() async throws {
        let db = try GuildCacheDatabase(inMemory: true)
        let fakeService = FakeThreadServiceClient(memberID: "mem_alice")
        let appStore = makeTestAppStore()
        let vm = ThreadViewModel(
            threadID: "thr_offline_fifo",
            appStore: appStore,
            cacheDatabase: db,
            service: fakeService,
            locale: .en
        )

        // Go offline and enqueue 5 messages with deterministic client_msg_ids.
        await vm.setOfflineMode(true)
        let expectedPayloads: [(id: String, text: String, mode: ThreadComposerMode)] = [
            ("cmsg_01", "First offline prompt", .queue),
            ("cmsg_02", "Second offline prompt", .queue),
            ("cmsg_03", "Third offline steer", .steer),
            ("cmsg_04", "Fourth offline prompt", .queue),
            ("cmsg_05", "Fifth offline prompt", .queue),
        ]
        for entry in expectedPayloads {
            let returnedID = await vm.send(text: entry.text, mode: entry.mode, clientMsgID: entry.id)
            #expect(returnedID == entry.id)
        }

        // All 5 wait in GRDB outbox in strict FIFO order; zero sent while offline.
        #expect(vm.pendingOutboxMessages.map(\.clientMsgID) == expectedPayloads.map(\.id))
        #expect(await fakeService.sentMessages.isEmpty)

        // Simulate:
        // - cmsg_02 fails transiently once -> flush MUST halt so cmsg_03 never overtakes cmsg_02!
        // - cmsg_04 is accepted by hub, then HTTP reply drops -> retry gets already_exists/client_msg_id and marks delivered once!
        await fakeService.failSendOnce(forClientMsgID: "cmsg_02", times: 1)
        await fakeService.simulateDroppedReplyAfterAccept(forClientMsgID: "cmsg_04")

        // Reconnect triggers flush #1: sends cmsg_01, fails on cmsg_02 and stops (preserving FIFO).
        await vm.setOfflineMode(false)
        #expect(await fakeService.deliveredClientMsgIDs == ["cmsg_01"])
        #expect(vm.pendingOutboxMessages.map(\.clientMsgID) == ["cmsg_02", "cmsg_03", "cmsg_04", "cmsg_05"])

        // Retry flush #2: sends cmsg_02, cmsg_03, accepts cmsg_04 (reply drops -> stops before cmsg_05).
        _ = await vm.flushOutboxOnReconnect()
        #expect(await fakeService.deliveredClientMsgIDs == ["cmsg_01", "cmsg_02", "cmsg_03", "cmsg_04"])
        #expect(vm.pendingOutboxMessages.map(\.clientMsgID) == ["cmsg_04", "cmsg_05"])

        // Retry flush #3: replays cmsg_04 -> hub returns already_exists/client_msg_id -> treated as delivered -> sends cmsg_05!
        _ = await vm.flushOutboxOnReconnect()

        #expect(vm.pendingOutboxMessages.isEmpty)
        #expect(try GuildOutboxStore(database: db).listPending(threadID: "thr_offline_fifo").isEmpty)

        let delivered = await fakeService.sentMessages
        #expect(delivered.count == 5)
        #expect(delivered.map(\.clientMsgID) == expectedPayloads.map(\.id))
        #expect(delivered.map(\.text) == expectedPayloads.map(\.text))
        #expect(delivered[2].mode == .steer)
        #expect(Set(delivered.map(\.clientMsgID)).count == 5)
    }
}

// MARK: - Test Suite 2: Composer, Queued Strip, Interrupted Recovery, Collaboration & 6-Tab Inspector

@Suite("WP-142 Composer, Interrupted Recovery, Catch-up, Collaboration & Inspector Tests")
struct WP142FeatureAcceptanceTests {
    @Test("Composer Queue/Steer, GRDB draft persistence, Edit/Withdraw queued, and Stop active turn")
    @MainActor
    func composerDraftQueueSteerEditWithdrawAndStop() async throws {
        let db = try GuildCacheDatabase(inMemory: true)
        let fakeService = FakeThreadServiceClient(memberID: "mem_alice")
        let appStore = makeTestAppStore()

        // 1. Draft persistence across reopening the thread.
        let vm1 = ThreadViewModel(threadID: "thr_comp", appStore: appStore, cacheDatabase: db, service: fakeService, locale: .en)
        vm1.composerText = "Unfinished architecture note"
        #expect(vm1.isDraftSaved == true)

        let vm2 = ThreadViewModel(threadID: "thr_comp", appStore: appStore, cacheDatabase: db, service: fakeService, locale: .en)
        _ = await vm2.openFromCache()
        #expect(vm2.composerText == "Unfinished architecture note")

        // 2. Send in Queue mode clears draft from GRDB.
        vm2.composerMode = .queue
        _ = await vm2.sendComposerMessage()
        #expect(vm2.composerText.isEmpty)
        #expect(try db.loadDraft(threadID: "thr_comp") == nil)

        // 3. Send in Steer mode during active turn.
        var turn = Guildhall_V1_Turn()
        turn.id = "trn_active_1"
        turn.threadID = "thr_comp"
        turn.backend = "claude_code"
        turn.state = .running
        var qMsg = Guildhall_V1_Message()
        qMsg.id = "msg_q_1"
        qMsg.threadID = "thr_comp"
        qMsg.seq = 2
        qMsg.senderID = "mem_alice"
        qMsg.kind = .prompt
        qMsg.mode = .queue
        qMsg.state = .queued
        qMsg.text = "Original queued prompt"

        await vm2.ingestStreamFrame(makeThreadSnapshotFrame(
            threadID: "thr_comp",
            seq: 2,
            runningTurn: turn,
            queued: [qMsg]
        ))
        await vm2.flushPendingReductions()

        vm2.composerMode = .steer
        vm2.composerText = "Focus on GRDB WAL indexing"
        _ = await vm2.sendComposerMessage()
        let sent = await fakeService.sentMessages
        #expect(sent.last?.mode == .steer)
        #expect(sent.last?.text == "Focus on GRDB WAL indexing")

        // 4. Inline Edit and Withdraw queued message.
        vm2.beginEditingQueuedMessage(vm2.threadState.queued[0])
        #expect(vm2.editingQueuedMessageID == "msg_q_1")
        let editedOK = await vm2.saveEditedQueuedMessage(messageID: "msg_q_1", newText: "Updated queued prompt")
        #expect(editedOK == true)
        #expect(vm2.threadState.queued.first?.text == "Updated queued prompt")
        #expect(await fakeService.editCalls.count == 1)

        let withdrawnOK = await vm2.withdrawQueuedMessage(messageID: "msg_q_1")
        #expect(withdrawnOK == true)
        #expect(vm2.threadState.queued.isEmpty)
        #expect(await fakeService.withdrawCalls == ["msg_q_1"])

        // 5. Stop running turn.
        let stoppedOK = await vm2.stopRunningTurn()
        #expect(stoppedOK == true)
        #expect(await fakeService.stopCalls.first?.turnID == "trn_active_1")
    }

    @Test("Interrupted banner separates Confirmed vs Uncertain side effects (never auto-replayed) and resolves Check/RunAgain/Discard + Continue/Restart in en & zh-Hans")
    @MainActor
    func interruptedBannerAndSideEffectResolution() async throws {
        let fakeService = FakeThreadServiceClient(memberID: "mem_alice")
        let appStore = makeTestAppStore()
        let vm = ThreadViewModel(threadID: "thr_interrupted", appStore: appStore, service: fakeService, locale: .en)

        func makeSE(id: String, kind: String, target: String, state: Guildhall_V1_SideEffectState) -> Guildhall_V1_SideEffect {
            var se = Guildhall_V1_SideEffect()
            se.id = id
            se.threadID = "thr_interrupted"
            se.kind = kind
            se.target = target
            se.state = state
            return se
        }

        let seConfirmed = makeSE(id: "se_ok", kind: "git.push", target: "wp/142-macos-thread", state: .confirmed)
        let seUncertain1 = makeSE(id: "se_u1", kind: "github.pr", target: "PR #88", state: .uncertain)
        let seUncertain2 = makeSE(id: "se_u2", kind: "feishu.message", target: "oc_team_chat", state: .uncertain)
        let seUncertain3 = makeSE(id: "se_u3", kind: "git.push", target: "refs/tags/v0.2", state: .planned)

        await vm.ingestStreamFrame(makeThreadSnapshotFrame(
            threadID: "thr_interrupted",
            seq: 1,
            sideEffects: [seConfirmed, seUncertain1, seUncertain2, seUncertain3]
        ))

        var interPayload = Guildhall_V1_ThreadInterrupted()
        interPayload.threadID = "thr_interrupted"
        interPayload.confirmed = ["git.push wp/142-macos-thread"]
        interPayload.uncertain = ["se_u1", "se_u2", "se_u3"]
        var interEvent = Guildhall_V1_Event()
        interEvent.topic = StreamTopic.thread("thr_interrupted")
        interEvent.seq = 2
        interEvent.type = "thread.interrupted"
        interEvent.threadInterrupted = interPayload
        var interFrame = Guildhall_V1_ServerFrame()
        interFrame.event = interEvent

        await vm.ingestStreamFrame(interFrame)
        await vm.flushPendingReductions()

        // Must be Interrupted with ZERO automatic side-effect replays!
        #expect(vm.isInterrupted == true)
        #expect(vm.interruptedSummary.confirmedItems.count == 1)
        #expect(vm.interruptedSummary.uncertainItems.count == 3)
        #expect(await fakeService.resolveCalls.isEmpty)
        #expect(await fakeService.continueCalls.isEmpty)
        #expect(await fakeService.restartCalls.isEmpty)

        // Explicit resolution of each uncertain item: Check done, Run again, Discard.
        _ = await vm.resolveSideEffect(id: "se_u1", action: .checkedDone)
        _ = await vm.resolveSideEffect(id: "se_u2", action: .runAgain)
        _ = await vm.resolveSideEffect(id: "se_u3", action: .discard)

        let calls = await fakeService.resolveCalls
        #expect(calls.count == 3)
        #expect(calls[0].id == "se_u1" && calls[0].action == .checkedDone)
        #expect(calls[1].id == "se_u2" && calls[1].action == .runAgain)
        #expect(calls[2].id == "se_u3" && calls[2].action == .discard)
        #expect(vm.interruptedSummary.unresolvedCount == 0)

        // Explicit Continue with note.
        let contTurnID = await vm.continueInterruptedThread(note: "Verified PR already open")
        #expect(contTurnID != nil)
        #expect(await fakeService.continueCalls.first?.note == "Verified PR already open")

        // Explicit Restart path.
        let restartTurnID = await vm.restartInterruptedThread()
        #expect(restartTurnID != nil)
        #expect(await fakeService.restartCalls == ["thr_interrupted"])

        // Verify bilingual Interrupted Banner labels in both en and zh-Hans.
        for loc in [GuildLocale.en, GuildLocale.zhHans] {
            #expect(!MacL10n.string("mac.thread.interrupted.checkDone", locale: loc).isEmpty)
            #expect(!MacL10n.string("mac.thread.interrupted.runAgain", locale: loc).isEmpty)
            #expect(!MacL10n.string("mac.thread.interrupted.discard", locale: loc).isEmpty)
            #expect(!MacL10n.string("mac.thread.interrupted.continue", locale: loc).isEmpty)
            #expect(!MacL10n.string("mac.thread.interrupted.restart", locale: loc).isEmpty)
        }
    }

    @Test("Catch-up card, inline comments, reactions, pin decision, tag, branch thread, and release sign-off")
    @MainActor
    func catchUpCardAndCollaborationActions() async throws {
        let fakeService = FakeThreadServiceClient(memberID: "mem_alice")
        let appStore = makeTestAppStore()
        var openedBranchedThreadID: String?

        let vm = ThreadViewModel(
            threadID: "thr_collab",
            appStore: appStore,
            service: fakeService,
            locale: .en,
            onOpenThread: { openedBranchedThreadID = $0 }
        )

        var card = Guildhall_V1_CatchUpCard()
        card.threadID = "thr_collab"
        card.text = """
        ## Summary
        - Implemented virtualized AppKit timeline
        ## Next steps
        - Add 10k cache benchmark
        ## Blockers
        - Waiting on CI macOS runner
        """
        card.updatedBy = "reporter"
        card.version = 2
        card.coversUpToSeq = 12

        var signoff = Guildhall_V1_SignOffRequest()
        signoff.requestID = "so_rel_1"
        signoff.jobID = "job_rel_1"
        signoff.threadID = "thr_collab"
        signoff.appKey = "guildhall-mac"
        signoff.version = "1.0.0"
        signoff.buildNumber = 42
        signoff.kind = "release"
        signoff.state = .pending

        await vm.ingestStreamFrame(makeThreadSnapshotFrame(
            threadID: "thr_collab",
            seq: 12,
            catchUp: card,
            signoffs: [signoff]
        ))
        await vm.flushPendingReductions()

        // 1. Catch-up card structured sections & collapse/edit.
        let sections = try #require(vm.catchUpSections)
        #expect(sections.summaryLines == ["Implemented virtualized AppKit timeline"])
        #expect(sections.nextStepLines == ["Add 10k cache benchmark"])
        #expect(sections.blockerLines == ["Waiting on CI macOS runner"])
        vm.isCatchUpExpanded.toggle()
        #expect(vm.isCatchUpExpanded == false)
        #expect(await vm.saveCatchUpCard(text: "## Summary\n- Ready to ship") == true)
        #expect(vm.threadState.catchUp?.version == 3)

        // 2. Inline comment (not sent to agent).
        let comment = try #require(await vm.addComment(text: "Looks solid!", replyToID: "msg_1"))
        #expect(comment.kind == Guildhall_V1_MessageKind.comment.protoEnumName)
        #expect(vm.timelineItems.contains(where: {
            if case .comment(let c) = $0.kind { return c.id == comment.id }
            return false
        }))

        // 3. Emoji reaction add & toggle remove.
        let addedReactions = try #require(await vm.toggleReaction(messageID: comment.id, emoji: "👍"))
        #expect(addedReactions.first?.memberIDs == ["mem_alice"])
        let removedReactions = try #require(await vm.toggleReaction(messageID: comment.id, emoji: "👍"))
        #expect(removedReactions.isEmpty)

        // 4. Pin decision.
        let decision = try #require(await vm.pinDecision(
            messageID: comment.id,
            what: "Use pure AppKit NSTableView for timeline",
            why: "Meets 60 fps and ≤300 ms 10k cache open targets"
        ))
        #expect(decision.what.contains("AppKit NSTableView"))
        #expect(vm.timelineItems.contains(where: {
            if case .pinnedDecision(let d) = $0.kind { return d.id == decision.id }
            return false
        }))

        // 5. Tag members.
        let notified = try #require(await vm.tagMembers(memberIDs: ["mem_bob", "mem_chen"], all: false, messageID: comment.id))
        #expect(notified == 2)

        // 6. Branch thread.
        let branched = try #require(await vm.branchThread(fromSeq: 12, title: "Explore WinUI parity", visibility: .shared))
        #expect(branched.parentThreadID == "thr_collab")
        #expect(branched.parentSeq == 12)
        #expect(openedBranchedThreadID == branched.id)

        // 7. Release sign-off (R6: Sign off release, NEVER Approve).
        #expect(await vm.signOffRelease(requestID: "so_rel_1", decision: .signOff, note: "Verified notarization") == true)
        #expect(await fakeService.signOffCalls.first?.decision == .signOff)
    }

    @Test("Right Inspector Panel (all 6 tabs) renders dynamic 22:00–02:00 window with zero 01:00/05:00 in en & zh-Hans, routes, ETA, Coder chip, and private Feishu exclusion")
    @MainActor
    func rightInspectorPanelAllSixTabsBilingualDynamicWindow() async throws {
        let tz = TimeZone(identifier: "UTC")!
        let appStore = makeTestAppStore()
        appStore.projectStore.replaceProjects([
            ProjectRecord(
                id: "prj_core",
                name: "Guild Hall",
                stage: "build",
                defaultBackend: "claude_code",
                feishuGroupID: "oc_guild_core",
                repositoryIDs: ["repo_guildhall"]
            ),
        ])

        // Configure HubStatus with custom window 22:00–02:00 (must eliminate 01:00 / 05:00 everywhere!).
        let nowMs: Int64 = 1_797_112_800_000 // 2026-12-12 22:00:00 UTC
        var hubState = HubState()
        hubState.status = HubStatusState(
            degraded: [DegradedReasonState(kind: Guildhall_V1_DegradedKind.windowActive.protoEnumName, since: nowMs)],
            affectsMe: [Guildhall_V1_DegradedKind.windowActive.protoEnumName],
            window: WindowStatusState(
                enabled: true,
                effective: true,
                active: true,
                start: "22:00",
                end: "02:00",
                nextStartAt: nowMs,
                nextEndAt: nowMs + 4 * 3_600_000
            )
        )
        appStore.hubStatusStore.apply(hubState)

        let fakeService = FakeThreadServiceClient(memberID: "mem_alice")
        var wo = Guildhall_V1_BacklogItem()
        wo.id = "wo_142"
        wo.projectID = "prj_core"
        wo.key = "WO-142"
        wo.title = "Implement virtualized timeline"
        wo.syncState = .synced
        var card = Guildhall_V1_BoardCard()
        card.backlogItemID = "wo_142"
        card.column = "in_progress"
        wo.card = card
        await fakeService.setStubInspectorData(backlog: [wo])

        let vm = ThreadViewModel(
            threadID: "thr_insp",
            appStore: appStore,
            service: fakeService,
            locale: .en,
            timeZone: tz
        )

        var turn = Guildhall_V1_Turn()
        turn.id = "trn_coder_1"
        turn.threadID = "thr_insp"
        turn.initiatorID = "mem_alice"
        turn.cosenderIds = ["mem_bob"]
        turn.backend = "claude_code"
        turn.profile = "coder"
        turn.model = "claude-sonnet-4-5"
        turn.effort = "high"
        turn.state = .running
        turn.startedAt = nowMs - 95_000

        func makeJob(id: String, route: Guildhall_V1_RouteKind, node: String = "", cloud: String = "", waitReason: String = "", pos: Int32, eta: Int64?) -> Guildhall_V1_BuildJob {
            var j = Guildhall_V1_BuildJob()
            j.id = id
            j.projectID = "prj_core"
            j.threadID = "thr_insp"
            j.kind = .compile
            j.state = .queued
            j.position = pos
            j.waitingReason = waitReason
            j.enqueuedAt = nowMs - Int64(pos) * 1000
            if let eta { j.etaAt = eta }
            var r = Guildhall_V1_Route()
            r.kind = route
            r.nodeName = node
            r.cloudRunnerName = cloud
            j.route = r
            return j
        }

        let jobs = [
            makeJob(id: "job_hub", route: .hub, pos: 1, eta: nowMs + 600_000),
            makeJob(id: "job_node", route: .node, node: "Lin's Mac", pos: 2, eta: nil),
            makeJob(id: "job_cloud", route: .cloud, cloud: "gh-mac-large", pos: 3, eta: nowMs + 900_000),
            makeJob(id: "job_win", route: .window, waitReason: "heavy_window", pos: 4, eta: nil),
        ]

        await vm.ingestStreamFrame(makeThreadSnapshotFrame(
            threadID: "thr_insp",
            projectID: "prj_core",
            branch: "wp/142-macos-thread",
            seq: 1,
            runningTurn: turn,
            jobs: jobs
        ))

        // Add lock, file change, and turn.waiting (exclusive_window) events.
        var lockPayload = Guildhall_V1_LockPayload()
        lockPayload.resource = "repo_guildhall:wp/142-macos-thread"
        lockPayload.holderTurnID = "trn_coder_1"
        lockPayload.fencingToken = 7
        var evLock = Guildhall_V1_Event()
        evLock.topic = StreamTopic.thread("thr_insp")
        evLock.seq = 2
        evLock.type = "lock.acquired"
        evLock.lockAcquired = lockPayload
        var fLock = Guildhall_V1_ServerFrame()
        fLock.event = evLock

        var fcPayload = Guildhall_V1_AgentFileChanged()
        fcPayload.turnID = "trn_coder_1"
        fcPayload.path = "apple/GuildHallMac/Sources/GuildHallMacCore/Threads/ThreadTimelineTableView.swift"
        fcPayload.change = "added"
        fcPayload.additions = 320
        fcPayload.deletions = 0
        var evFile = Guildhall_V1_Event()
        evFile.topic = StreamTopic.thread("thr_insp")
        evFile.seq = 3
        evFile.type = "agent.file.changed"
        evFile.agentFileChanged = fcPayload
        var fFile = Guildhall_V1_ServerFrame()
        fFile.event = evFile

        var waitDetail = Guildhall_V1_TurnWaitingDetail()
        waitDetail.windowEndAt = nowMs + 4 * 3_600_000
        var waitPayload = Guildhall_V1_TurnWaiting()
        waitPayload.turnID = "trn_coder_1"
        waitPayload.reason = "exclusive_window"
        waitPayload.detail = waitDetail
        var evWait = Guildhall_V1_Event()
        evWait.topic = StreamTopic.thread("thr_insp")
        evWait.seq = 4
        evWait.type = "turn.waiting"
        evWait.turnWaiting = waitPayload
        var fWait = Guildhall_V1_ServerFrame()
        fWait.event = evWait

        await vm.ingestStreamFrame(fLock)
        await vm.ingestStreamFrame(fFile)
        await vm.ingestStreamFrame(fWait)
        await vm.flushPendingReductions()
        await vm.refreshSupplementalData()

        // Verify all 6 tabs exist and populate cleanly in BOTH en and zh-Hans!
        #expect(ThreadInspectorTab.allCases.count == 6)

        for loc in [GuildLocale.en, GuildLocale.zhHans] {
            // Tab 1: Live run — dynamic window wait uses 02:00 (NEVER 01:00 or 05:00!).
            let waitSummary = try #require(vm.liveRunWaitSummary(locale: loc, nowMs: nowMs))
            #expect(waitSummary.title.contains("02:00"))
            #expect(!waitSummary.title.contains("01:00") && !waitSummary.title.contains("05:00"))
            #expect(vm.liveRunElapsedText(nowMs: nowMs) == "1m 35s")

            // Window banner uses 22:00 / 02:00 (NEVER 01:00 or 05:00!).
            let banner = try #require(vm.windowBanner(locale: loc, nowMs: nowMs))
            #expect(banner.headlineText.contains("02:00"))
            #expect(!banner.headlineText.contains("01:00") && !banner.headlineText.contains("05:00"))

            // Tab 4: Build jobs routes + dynamic 22:00 heavy-window wait + ETA present vs nil.
            let rows = vm.buildJobRows(locale: loc, nowMs: nowMs)
            #expect(rows.count == 4)
            let nodeRow = try #require(rows.first { $0.id == "job_node" })
            #expect(nodeRow.routeLabel.contains("Lin's Mac"))
            #expect(nodeRow.etaText?.contains("2") == true)

            let cloudRow = try #require(rows.first { $0.id == "job_cloud" })
            #expect(cloudRow.routeLabel.contains("gh-mac-large"))

            let winRow = try #require(rows.first { $0.id == "job_win" })
            let winWait = try #require(winRow.windowWaitText)
            #expect(winWait.contains("22:00"), "Expected dynamic window start 22:00 in \(loc.rawValue), got \(winWait)")
            #expect(!winWait.contains("01:00") && !winWait.contains("05:00"))
        }

        // Tab 2: Branch & lock.
        #expect(vm.effectiveLocks.first?.fencingToken == 7)
        // Tab 3: Files.
        #expect(vm.filesSummaryCounts == (1, 320, 0))
        // Tab 5: Work Orders + Coder chip.
        #expect(vm.effectiveWorkOrders.contains(where: { $0.key == "WO-142" && $0.isCoderDispatch }))
        // Tab 6: Feishu sync (shared -> synced; private -> privateExcluded).
        #expect(vm.feishuSyncStatus.status == .synced)
        #expect(vm.feishuSyncStatus.feishuGroupID == "oc_guild_core")

        // Verify private thread excludes Feishu sync (D2).
        let privateVM = ThreadViewModel(threadID: "thr_priv", appStore: appStore, service: fakeService, locale: .en)
        await privateVM.ingestStreamFrame(makeThreadSnapshotFrame(threadID: "thr_priv", visibility: .private, seq: 1))
        await privateVM.flushPendingReductions()
        #expect(privateVM.isPrivateThread == true)
        #expect(privateVM.feishuSyncStatus.status == .privateExcluded)
    }

    @Test("Timeline wait notices render turn.wait.memory and agent_slot with ETA in en & zh-Hans, and NSTableView performs incremental updates without full reload on streaming deltas")
    @MainActor
    func timelineWaitNoticesAndIncrementalNSTableViewUpdates() async throws {
        let tz = TimeZone(identifier: "UTC")!
        let nowMs: Int64 = 1_797_120_000_000

        // 1. turn.wait.memory (en & zh-Hans)
        let memWait = TurnWaitingState(
            turnID: "trn_m1",
            reason: "memory",
            detail: TurnWaitingDetailState(expectedDurationS: 120)
        )
        let memEn = ThreadPresentation.waitNoticeText(waiting: memWait, window: nil, locale: .en, nowMs: nowMs, timeZone: tz)
        let memZh = ThreadPresentation.waitNoticeText(waiting: memWait, window: nil, locale: .zhHans, nowMs: nowMs, timeZone: tz)
        #expect(memEn.title.contains("2"))
        #expect(memZh.title.contains("2"))
        #expect(!memEn.title.contains("01:00") && !memEn.title.contains("05:00"))

        // 2. agent_slot with queue position & ETA (en & zh-Hans)
        let slotWait = TurnWaitingState(
            turnID: "trn_s1",
            reason: "agent_slot",
            detail: TurnWaitingDetailState(etaAt: nowMs + 300_000, nAhead: 3)
        )
        let slotEn = ThreadPresentation.waitNoticeText(waiting: slotWait, window: nil, locale: .en, nowMs: nowMs, timeZone: tz)
        let slotZh = ThreadPresentation.waitNoticeText(waiting: slotWait, window: nil, locale: .zhHans, nowMs: nowMs, timeZone: tz)
        #expect(slotEn.title.contains("3"))
        #expect(slotZh.title.contains("3"))
        #expect(slotEn.detail.contains(":"))
        #expect(slotZh.detail.contains(":"))

        // 3. NSTableView incremental update (no full reload when streaming text updates in place) + scrollToSeq.
        let appStore = makeTestAppStore()
        let vm = ThreadViewModel(threadID: "thr_inc", appStore: appStore, locale: .en, coalesceIntervalMs: 0)
        var turn = Guildhall_V1_Turn()
        turn.id = "trn_inc"
        turn.threadID = "thr_inc"
        turn.backend = "hermes"
        turn.state = .running

        var m1 = Guildhall_V1_Message()
        m1.id = "msg_inc_1"
        m1.threadID = "thr_inc"
        m1.seq = 1
        m1.senderID = "mem_alice"
        m1.kind = .prompt
        m1.state = .inTurn
        m1.text = "Stream test"

        await vm.ingestStreamFrame(makeThreadSnapshotFrame(threadID: "thr_inc", seq: 1, runningTurn: turn))
        var mp = Guildhall_V1_MessagePayload()
        mp.message = m1
        var ev1 = Guildhall_V1_Event()
        ev1.topic = StreamTopic.thread("thr_inc")
        ev1.seq = 2
        ev1.type = "message.added"
        ev1.messageAdded = mp
        var f1 = Guildhall_V1_ServerFrame()
        f1.event = ev1
        await vm.ingestStreamFrame(f1)
        await vm.ingestStreamFrame(makeTextDeltaFrame(threadID: "thr_inc", seq: 3, turnID: "trn_inc", itemID: "it_1", chunk: "Hello "))
        await vm.flushPendingReductions()

        let coord = ThreadTimelineTableCoordinator(locale: .en)
        let sv = coord.makeScrollView()
        sv.frame = NSRect(x: 0, y: 0, width: 700, height: 480)
        coord.applyUpdate(
            items: vm.timelineItems,
            diff: nil,
            revision: vm.timelineRevision,
            locale: .en,
            actions: ThreadTimelineCellActions(),
            scrollToSeq: nil
        )
        #expect(coord.fullReloadCount == 1)
        #expect(coord.tableView?.numberOfRows == 2)

        // Apply streaming delta -> MUST be incremental update, ZERO additional full reloads!
        await vm.ingestStreamFrame(makeTextDeltaFrame(threadID: "thr_inc", seq: 4, turnID: "trn_inc", itemID: "it_1", chunk: "world!"))
        await vm.flushPendingReductions()
        coord.applyUpdate(
            items: vm.timelineItems,
            diff: vm.lastTimelineDiff,
            revision: vm.timelineRevision,
            locale: .en,
            actions: ThreadTimelineCellActions(),
            scrollToSeq: nil
        )
        #expect(coord.fullReloadCount == 1, "Streaming delta must NEVER trigger a full NSTableView reload")
        #expect(coord.incrementalUpdateCount == 1)
        #expect(coord.scrollToSequence(1) == true)
        #expect(coord.lastScrolledRow == 0)
    }

    @Test("All WP-142 MacL10n entries are bilingual (en & zh-Hans), zero hardcoded 01:00/05:00, zero zh-CN, and zero Approve button labels")
    func wp142LocalizationAndSpecInvariants() {
        let wp142Keys = MacL10n.supplementKeys.filter { $0.hasPrefix("mac.thread.") }
        #expect(wp142Keys.count >= 60)

        for key in wp142Keys {
            let entry = MacL10n.supplementEntry(for: key)
            #expect(entry != nil, "Missing supplement entry for \(key)")
            if let entry {
                #expect(!entry.en.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "Empty en for \(key)")
                #expect(!entry.zhHans.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, "Empty zh-Hans for \(key)")
                #expect(!entry.en.contains("01:00") && !entry.en.contains("05:00"), "Hardcoded window time in \(key) en")
                #expect(!entry.zhHans.contains("01:00") && !entry.zhHans.contains("05:00"), "Hardcoded window time in \(key) zh-Hans")
                #expect(!entry.en.contains("zh-CN") && !entry.zhHans.contains("zh-CN"), "Disallowed zh-CN locale in \(key)")
                #expect(!entry.en.localizedCaseInsensitiveContains("approve"), "Disallowed Approve text in \(key) en")
            }
        }
    }
}
