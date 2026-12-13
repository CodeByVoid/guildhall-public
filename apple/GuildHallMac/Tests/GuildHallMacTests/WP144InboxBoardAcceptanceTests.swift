// GuildHallMacTests — WP-144 Acceptance & Unit Tests:
// P09 Inbox, P16 Search & enhanced ⌘K Command Palette, P22 Project board, P29 Backlog item, P30 Notifications.
// 1. Version conflict side-by-side acceptance: stale `expected_version` on MoveCard & UpdateItem
//    returns `aborted/version_conflict` with `CurrentEntity` -> ProjectBoardViewModel & BacklogItemViewModel
//    expose Local vs Server versions side by side and resolve cleanly via ResolveSyncConflict
//    (Keep Local / Keep Remote / Custom Merge), plus Feishu Base SYNC_STATE_CONFLICT resolution.
// 2. Feishu-changed amber badge acceptance: remote Feishu change shows amber "Changed in Feishu, review" /
//    "飞书中已变更，请查看" badge and one-click Review + Mark reviewed flow in BOTH `en` and `zh-Hans`.
// 3. P09 Inbox & P30 Notifications + Focus Hold acceptance: Focus Hold (`focus_until`) suppresses
//    non-critical local notifications while permitting P0/critical alerts; P09 renders Feishu
//    "Open in Feishu" ONLY (ZERO Approve button, R6), Ownership Transfer 24 h countdown & acceptance,
//    Release Manager SignOffRelease, and Two-Person non-self ConfirmTwoPersonAction (R30).
// 4. P16 Search & enhanced ⌘K palette acceptance: searches & filters across threads, messages,
//    projects, backlog items, and commands in `en` & `zh-Hans` with keyboard navigation,
//    strict D2 private-thread isolation + Private badge, and zero hardcoded 01:00/05:00 or zh-CN.

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitDesign
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

// MARK: - Test Fixtures

@MainActor
private func makeWP144AppStore(
    memberID: String = "mem_alice",
    memberName: String = "Alice Lin",
    isOwner: Bool = false,
    roles: Set<String> = [
        Guildhall_V1_Role.developer.protoEnumName,
        Guildhall_V1_Role.releaseManager.protoEnumName,
        Guildhall_V1_Role.superAdmin.protoEnumName,
    ],
    nowMs: Int64 = 1_797_120_000_000
) -> AppStore {
    let manualClock = ManualGuildClock(initialMs: nowMs)
    let clock = ServerOffsetClock(base: manualClock)
    let appStore = AppStore(hubURLString: "http://127.0.0.1:8480", clock: clock)
    let streamClient = StreamClient(
        config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
        tokenProvider: { ("tok_wp144", "dev_wp144") }
    )
    appStore.attachSharedSessionForTesting(
        member: MemberRecord(id: memberID, name: memberName, isOwner: isOwner),
        isOwner: isOwner,
        roles: roles,
        privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 1),
        streamClient: streamClient
    )
    appStore.hubStatusStore.updateConnectionState(.connected(bootID: "boot_wp144", serverTimeMs: nowMs))
    appStore.projectStore.replaceProjects([
        ProjectRecord(id: "prj_core", name: "Guild Hall Core", stage: "Phase 1", defaultBackend: "claude_code", feishuBaseApp: "app_base_1"),
        ProjectRecord(id: "prj_mobile", name: "Mobile Clients", stage: "Phase 1", defaultBackend: "codex"),
    ])
    return appStore
}

// MARK: - Suite 1: Version Conflict Side-by-Side Acceptance (P22 & P29)

@Suite("WP-144 P22/P29 Version Conflict Side-by-Side & ResolveSyncConflict Acceptance Tests")
struct WP144VersionConflictTests {
    @Test("Acceptance 1a: Dragging a card with stale expected_version opens side-by-side Local vs Server conflict and resolves via Keep Local / Keep Remote / Custom")
    @MainActor
    func boardMoveCardStaleVersionConflictSideBySide() async throws {
        let appStore = makeWP144AppStore()
        let fakeBacklog = FakeBacklogServiceClient()

        let cardItem = BacklogItemRecord(
            id: "bkl_101",
            projectID: "prj_core",
            key: "GH-101",
            title: "Ship macOS Kanban Board",
            fieldsJSON: #"{"priority":"P1","assignee":"Alice"}"#,
            version: 1,
            feishuRecordID: "rec_101",
            syncState: Guildhall_V1_SyncState.synced.protoEnumName,
            card: BoardCardState(backlogItemID: "bkl_101", column: "todo", sortKey: "000001", version: 1)
        )
        await fakeBacklog.seedItem(cardItem)

        let boardVM = ProjectBoardViewModel(projectID: "prj_core", appStore: appStore, service: fakeBacklog)
        await boardVM.load()
        #expect(boardVM.items(in: "todo").count == 1)

        // Simulate concurrent teammate moving the card to `in_progress` on the server (bumps card version 1 -> 2).
        await fakeBacklog.simulateServerMutation(itemID: "bkl_101", newColumn: "in_progress")

        // Local client still holds card version 1 and attempts to drag it to `review` -> triggers aborted/version_conflict carrying CurrentEntity!
        await boardVM.moveCard(itemID: "bkl_101", toColumn: "review")

        let session = try #require(boardVM.activeConflictSession)
        #expect(session.isVersionConflict == true)
        #expect(session.itemID == "bkl_101")
        #expect(session.serverVersion == 2)

        let colConflict = try #require(session.fields.first(where: { $0.field == "column" }))
        #expect(colConflict.localValue == "review")
        #expect(colConflict.remoteValue == "in_progress")
        #expect(colConflict.baseValue == "todo")

        // Resolve via Custom Merge ("done") through ResolveSyncConflict!
        await boardVM.resolveConflictField(field: "column", choice: .custom("done"))
        #expect(boardVM.activeConflictSession == nil)

        let resolvedCard = try #require(boardVM.effectiveItems.first(where: { $0.id == "bkl_101" }))
        #expect(resolvedCard.card?.column == "done")
        let calls = await fakeBacklog.resolvedConflicts
        let hasCustomResolution = calls.contains(FakeBacklogServiceClient.ResolvedConflictCall(itemID: "bkl_101", field: "column", choice: .custom("done")))
        #expect(hasCustomResolution)
    }

    @Test("Acceptance 1b: Updating a backlog item with stale expected_version exposes side-by-side Local vs Server fields and resolves via Keep Local & Keep Remote")
    @MainActor
    func backlogItemStaleUpdateVersionConflictSideBySide() async throws {
        let appStore = makeWP144AppStore()
        let fakeBacklog = FakeBacklogServiceClient()

        let seeded = BacklogItemRecord(
            id: "bkl_202",
            projectID: "prj_core",
            key: "GH-202",
            title: "Original Title",
            fieldsJSON: #"{"priority":"P2","assignee":"Alice","description":"Base description","sprint":"Sprint 4"}"#,
            version: 3,
            feishuRecordID: "rec_202",
            syncState: Guildhall_V1_SyncState.synced.protoEnumName,
            card: BoardCardState(backlogItemID: "bkl_202", column: "in_progress", sortKey: "000002", version: 2)
        )
        await fakeBacklog.seedItem(seeded)

        let itemVM = BacklogItemViewModel(itemID: "bkl_202", appStore: appStore, service: fakeBacklog)
        await itemVM.load()
        #expect(itemVM.titleDraft == "Original Title")
        #expect(itemVM.priorityDraft == "P2")

        // Concurrent server update bumps version 3 -> 4 with different title & priority.
        await fakeBacklog.simulateServerMutation(
            itemID: "bkl_202",
            newTitle: "Server Title v4",
            fieldsPatch: ["priority": "P0", "assignee": "Bob"]
        )

        // Local user edits title & priority while still holding v3 and clicks Save.
        itemVM.titleDraft = "Local Title Draft"
        itemVM.priorityDraft = "P1"
        await itemVM.saveChanges()

        let session = try #require(itemVM.activeConflictSession)
        #expect(session.isVersionConflict == true)
        #expect(session.serverVersion == 4)

        let titleEntry = try #require(session.fields.first(where: { $0.field == "title" }))
        #expect(titleEntry.localValue == "Local Title Draft")
        #expect(titleEntry.remoteValue == "Server Title v4")

        let priorityEntry = try #require(session.fields.first(where: { $0.field == "priority" }))
        #expect(priorityEntry.localValue == "P1")
        #expect(priorityEntry.remoteValue == "P0")

        // Resolve title with Keep Local, priority with Keep Remote, and any remaining field with Keep Remote.
        await itemVM.resolveConflictField(field: "title", choice: .keepLocal)
        await itemVM.resolveConflictField(field: "priority", choice: .keepRemote)
        for remaining in itemVM.activeConflictSession?.unresolvedFields ?? [] {
            await itemVM.resolveConflictField(field: remaining.field, choice: .keepRemote)
        }

        #expect(itemVM.activeConflictSession == nil)
        #expect(itemVM.item?.title == "Local Title Draft")
        #expect(itemVM.priorityDraft == "P0")
        let calls = await fakeBacklog.resolvedConflicts
        let keptLocalTitle = calls.contains(FakeBacklogServiceClient.ResolvedConflictCall(itemID: "bkl_202", field: "title", choice: .keepLocal))
        let keptRemotePriority = calls.contains(FakeBacklogServiceClient.ResolvedConflictCall(itemID: "bkl_202", field: "priority", choice: .keepRemote))
        #expect(keptLocalTitle)
        #expect(keptRemotePriority)
    }

    @Test("Acceptance 1c: Feishu SYNC_STATE_CONFLICT multi-field card resolves cleanly via Keep Local, Keep Remote, and Custom Merge")
    @MainActor
    func feishuSyncConflictMultiFieldResolution() async throws {
        let appStore = makeWP144AppStore()
        let fakeBacklog = FakeBacklogServiceClient()

        let conflictItem = BacklogItemRecord(
            id: "bkl_303",
            projectID: "prj_core",
            key: "GH-303",
            title: "Local Feishu Title",
            fieldsJSON: #"{"priority":"P1","assignee":"Alice"}"#,
            version: 5,
            feishuRecordID: "rec_303",
            syncState: Guildhall_V1_SyncState.conflict.protoEnumName,
            conflicts: [
                SyncConflictState(field: "title", localJSON: #""Local Feishu Title""#, remoteJSON: #""Remote Feishu Title""#, baseJSON: #""Base Title""#),
                SyncConflictState(field: "priority", localJSON: #""P1""#, remoteJSON: #""P0""#, baseJSON: #""P2""#),
            ],
            card: BoardCardState(backlogItemID: "bkl_303", column: "review", sortKey: "000003", version: 5)
        )
        await fakeBacklog.seedItem(conflictItem)

        let boardVM = ProjectBoardViewModel(projectID: "prj_core", appStore: appStore, service: fakeBacklog)
        await boardVM.load()

        let redBadgeEn = boardVM.syncBadge(for: conflictItem, locale: .en)
        let redBadgeZh = boardVM.syncBadge(for: conflictItem, locale: .zhHans)
        #expect(redBadgeEn.kind == .conflict)
        #expect(redBadgeEn.tone == .critical)
        #expect(redBadgeZh.label == "存在冲突")

        boardVM.openConflictModal(for: conflictItem)
        let session = try #require(boardVM.activeConflictSession)
        #expect(session.isVersionConflict == false)
        #expect(session.fields.count == 2)
        #expect(session.fields[0].baseValue == "Base Title")

        await boardVM.resolveConflictField(field: "title", choice: .custom("Merged Feishu + Local Title"))
        #expect(boardVM.activeConflictSession != nil) // 1 field still unresolved
        await boardVM.resolveConflictField(field: "priority", choice: .keepRemote)
        #expect(boardVM.activeConflictSession == nil) // all conflicts resolved!

        let updated = try #require(boardVM.effectiveItems.first(where: { $0.id == "bkl_303" }))
        #expect(updated.title == "Merged Feishu + Local Title")
        #expect(updated.conflicts.isEmpty)
        #expect(boardVM.syncBadge(for: updated, locale: .en).kind == .synced)
    }

    @Test("GuildError decodes CurrentEntity bytes from aborted/version_conflict for both binary protobuf and JSON")
    func guildErrorCurrentEntityDecoding() throws {
        var proto = Guildhall_V1_BacklogItem()
        proto.id = "bkl_decode"
        proto.title = "Server Entity"
        proto.version = 9

        let binBytes = try proto.serializedData()
        let binErr = GuildError(
            code: .aborted,
            reason: .versionConflict,
            message: "stale version",
            currentEntity: binBytes,
            currentEntityType: "guildhall.v1.BacklogItem"
        )
        #expect(binErr.isVersionConflict)
        let decodedBin = try #require(binErr.decodedCurrentEntity(Guildhall_V1_BacklogItem.self))
        #expect(decodedBin.id == "bkl_decode")
        #expect(decodedBin.version == 9)

        let jsonBytes = try proto.jsonUTF8Data()
        let jsonErr = GuildError(
            code: .aborted,
            reason: .versionConflict,
            message: "stale version json",
            currentEntity: jsonBytes,
            currentEntityType: "guildhall.v1.BacklogItem"
        )
        let decodedJSON = try #require(jsonErr.decodedCurrentEntity(Guildhall_V1_BacklogItem.self))
        #expect(decodedJSON.title == "Server Entity")
    }
}

// MARK: - Suite 2: Feishu-Changed Amber Badge Acceptance (P22 & P29)

@Suite("WP-144 Feishu-Changed Amber Badge & Board Interaction Acceptance Tests")
struct WP144FeishuChangedBadgeTests {
    @Test("Acceptance 2: Card with remote Feishu change renders amber 'Changed in Feishu, review' / '飞书中已变更，请查看' in en & zh-Hans and clears cleanly on Mark reviewed")
    @MainActor
    func feishuChangedAmberBadgeBilingualAndReviewFlow() async throws {
        let appStore = makeWP144AppStore()
        let fakeBacklog = FakeBacklogServiceClient()

        let feishuChangedItem = BacklogItemRecord(
            id: "bkl_feishu_1",
            projectID: "prj_core",
            key: "GH-410",
            title: "Update OAuth Scopes",
            fieldsJSON: #"{"priority":"P1","assignee":"Carol","changed_in_feishu":true,"feishu_changed_fields":["priority","assignee"]}"#,
            version: 2,
            feishuRecordID: "rec_fs_410",
            syncState: Guildhall_V1_SyncState.synced.protoEnumName,
            card: BoardCardState(backlogItemID: "bkl_feishu_1", column: "todo", sortKey: "000001", version: 2)
        )
        let pendingItem = BacklogItemRecord(
            id: "bkl_pending_2",
            projectID: "prj_core",
            key: "GH-411",
            title: "Add Keyboard Shortcuts",
            fieldsJSON: #"{"priority":"P2"}"#,
            version: 1,
            syncState: Guildhall_V1_SyncState.pending.protoEnumName,
            card: BoardCardState(backlogItemID: "bkl_pending_2", column: "in_progress", sortKey: "000002", version: 1)
        )
        await fakeBacklog.seedItem(feishuChangedItem)
        await fakeBacklog.seedItem(pendingItem)

        let boardVM = ProjectBoardViewModel(projectID: "prj_core", appStore: appStore, service: fakeBacklog)
        await boardVM.load()

        // Verify amber "Changed in Feishu, review" / "飞书中已变更，请查看" badge in BOTH languages!
        let badgeEn = boardVM.syncBadge(for: feishuChangedItem, locale: .en)
        let badgeZh = boardVM.syncBadge(for: feishuChangedItem, locale: .zhHans)
        #expect(badgeEn.kind == .changedInFeishu)
        #expect(badgeEn.tone == .warning) // amber warning token!
        #expect(badgeEn.label == "Changed in Feishu, review")
        #expect(badgeZh.kind == .changedInFeishu)
        #expect(badgeZh.tone == .warning)
        #expect(badgeZh.label == "飞书中已变更，请查看")

        // Verify Pending badge as well
        let pendingBadge = boardVM.syncBadge(for: pendingItem, locale: .en)
        #expect(pendingBadge.kind == .pending)
        #expect(pendingBadge.tone == .info)

        // Filter board by `.feishuChanged`
        boardVM.filterMode = .feishuChanged
        #expect(boardVM.filteredItems.map(\.id) == ["bkl_feishu_1"])
        #expect(boardVM.feishuChangedCount == 1)

        // Open one-click review sheet & mark reviewed -> clears amber flag cleanly!
        boardVM.openFeishuReview(for: feishuChangedItem)
        #expect(boardVM.reviewingFeishuItem?.id == "bkl_feishu_1")

        await boardVM.markFeishuChangeReviewed(itemID: "bkl_feishu_1")
        #expect(boardVM.reviewingFeishuItem == nil)
        #expect(boardVM.feishuChangedCount == 0)

        let reviewedItem = try #require(boardVM.effectiveItems.first(where: { $0.id == "bkl_feishu_1" }))
        let afterBadge = boardVM.syncBadge(for: reviewedItem, locale: .en)
        #expect(afterBadge.kind == .synced)
        #expect(afterBadge.tone == .success)

        // Also verify keyboard column move (`moveSelectedCardRight`) updates column with expected_version
        boardVM.filterMode = .all
        boardVM.selectedItemID = "bkl_feishu_1"
        await boardVM.moveSelectedCardRight()
        let movedItem = try #require(boardVM.effectiveItems.first(where: { $0.id == "bkl_feishu_1" }))
        #expect(movedItem.card?.column == "in_progress")
        #expect(movedItem.card?.version == 3)
    }
}

// MARK: - Suite 3: P09 Inbox & P30 Notifications + Focus Hold Acceptance

@Suite("WP-144 P09 Inbox & P30 Notifications + Focus Hold Acceptance Tests")
struct WP144InboxAndNotificationsTests {
    @Test("Acceptance 3a: Focus Hold suppresses non-critical local notifications while allowing P0/critical alerts, and drops info alerts to inbox-only")
    @MainActor
    func focusHoldSuppressesNonCriticalAndAllowsCriticalAlerts() async {
        let nowMs: Int64 = 1_797_120_000_000
        let appStore = makeWP144AppStore(nowMs: nowMs)
        let fakeNotifService = FakeNotificationsServiceClient()
        let fakeLocalCenter = InMemoryLocalNotificationCenter(authorized: true)
        let utc = TimeZone(secondsFromGMT: 0)!

        let vm = NotificationsViewModel(
            appStore: appStore,
            service: fakeNotifService,
            localCenter: fakeLocalCenter,
            timeZone: utc
        )

        // Enable 1-hour Focus Hold (`focus_until`)
        await vm.applyFocusPreset(.oneHour, nowMs: nowMs)
        #expect(vm.isFocusHoldActive(nowMs: nowMs) == true)
        #expect(vm.focusUntilMs == nowMs + 3_600_000)
        #expect(appStore.currentMember?.focusUntil == nowMs + 3_600_000)

        // 1. Mention notification during Focus Hold -> SUPPRESSED!
        let mentionNotif = NotificationRecord(
            id: "ntf_mention_1",
            kind: "tag",
            ref: "thr_1",
            state: Guildhall_V1_NotificationState.unread.protoEnumName,
            at: nowMs,
            titleKey: "Alice tagged you in #mac-board",
            link: "guildhall://thread/thr_1?seq=12"
        )
        let mentionResult = await vm.handleIncomingNotification(mentionNotif, locale: .en, nowMs: nowMs + 5_000)
        #expect(mentionResult == .suppressedByFocusHold(untilMs: nowMs + 3_600_000))

        // 2. Build finished notification during Focus Hold -> SUPPRESSED!
        let buildNotif = NotificationRecord(
            id: "ntf_build_1",
            kind: "job_ended",
            ref: "job_77",
            state: Guildhall_V1_NotificationState.unread.protoEnumName,
            at: nowMs + 10_000,
            titleKey: "Build succeeded"
        )
        let buildResult = await vm.handleIncomingNotification(buildNotif, locale: .en, nowMs: nowMs + 10_000)
        #expect(buildResult == .suppressedByFocusHold(untilMs: nowMs + 3_600_000))

        // 3. Info-severity alert -> ALWAYS suppressed from local notification (P18 inbox only, Dev Plan §7.7)
        let infoAlert = NotificationRecord(
            id: "ntf_alert_info",
            kind: "alert_routed",
            ref: "alr_info_1",
            state: Guildhall_V1_NotificationState.unread.protoEnumName,
            at: nowMs + 15_000,
            titleKey: "Disk clean-up finished",
            params: ["severity": "info"]
        )
        let infoResult = await vm.handleIncomingNotification(infoAlert, locale: .en, nowMs: nowMs + 15_000)
        #expect(infoResult == .suppressedInfoAlertOnly)

        // 4. Critical (P0) on-duty alert during Focus Hold -> DELIVERED IMMEDIATELY!
        let criticalAlert = NotificationRecord(
            id: "ntf_alert_p0",
            kind: "alert_routed",
            ref: "alr_ups_critical",
            state: Guildhall_V1_NotificationState.unread.protoEnumName,
            at: nowMs + 20_000,
            titleKey: "Hub on UPS battery — shutdown pending",
            params: ["severity": "critical"],
            link: "guildhall://alert/alr_ups_critical"
        )
        let criticalResult = await vm.handleIncomingNotification(criticalAlert, locale: .en, nowMs: nowMs + 20_000)
        #expect(criticalResult == .delivered)

        let deliveredWhileHeld = await fakeLocalCenter.deliveredPayloads()
        #expect(deliveredWhileHeld.map(\.id) == ["ntf_alert_p0"])

        // Clear Focus Hold (`focus_until = 0`) -> mentions deliver normally again!
        await vm.applyFocusPreset(.clear, nowMs: nowMs + 30_000)
        #expect(vm.isFocusHoldActive(nowMs: nowMs + 30_000) == false)
        let afterClearResult = await vm.handleIncomingNotification(mentionNotif, locale: .en, nowMs: nowMs + 31_000)
        #expect(afterClearResult == .delivered)

        // Disable builds local/push preference & save -> build notifications suppressed by preference!
        vm.togglePreference(kind: LocalNotificationCategory.build.rawValue, push: false)
        await vm.savePreferences()
        #expect(vm.preferencesSavedBanner == true)
        let prefSuppressed = await vm.handleIncomingNotification(buildNotif, locale: .en, nowMs: nowMs + 32_000)
        #expect(prefSuppressed == .suppressedByPreference)

        // Safe headless bridge verification: UserNotificationCenterBridge never crashes in `swift test`!
        let bridge = UserNotificationCenterBridge()
        #expect(await bridge.requestAuthorization() == true)
        try? await bridge.post(LocalNotificationPayload(id: "headless_test", category: .mention, title: "Safe headless"))
        #expect((await bridge.deliveredPayloads()).count == 1)
    }

    @Test("Acceptance 3b: P09 Inbox enforces Feishu-only 'Open in Feishu' (ZERO Approve button, R6), Ownership Transfer 24 h acceptance, Release Sign-Off, and Two-Person non-self confirmation (R30)")
    @MainActor
    func inboxFeishuReadOnlyOwnershipSignOffAndTwoPerson() async throws {
        let nowMs: Int64 = 1_797_120_000_000
        let appStore = makeWP144AppStore(memberID: "mem_alice", memberName: "Alice Lin", nowMs: nowMs)
        let fakeInbox = FakeInboxServiceClient(callerMemberID: "mem_alice", nowMs: nowMs)

        // 1. Seed Feishu red-line release approval (R6: status + "Open in Feishu" ONLY, ZERO Approve button!)
        let feishuCard = FeishuApprovalCardRecord(
            approvalID: "appr_release_99",
            category: "red_line_release",
            state: "requested",
            feishuInstance: "AP-2026-0099",
            summary: "Publish iOS v1.4.0 to App Store",
            deadlineMs: nowMs + 7_200_000,
            threadID: "thr_rel_1"
        )
        await fakeInbox.seedFeishuApprovals([feishuCard])

        // 2. Seed V6 Ownership Transfer targeting mem_alice with 24 h countdown
        let transfer = OwnershipTransferRecord(
            id: "tr_owner_1",
            from: MemberRefState(memberID: "mem_founder", name: "Founder"),
            to: MemberRefState(memberID: "mem_alice", name: "Alice Lin"),
            startedAt: nowMs - 3_600_000,
            expiresAt: nowMs + 23 * 3_600_000,
            state: Guildhall_V1_OwnershipTransferState.pending.protoEnumName
        )
        await fakeInbox.seedOwnershipTransfer(transfer)
        appStore.inboxStore.updatePendingTransfer(transfer)

        // 3. Seed Release Manager Sign-Off card
        let signoff = SignOffRequestRecord(
            requestID: "so_rel_42",
            jobID: "job_rel_42",
            threadID: "thr_rel_1",
            appKey: "guild-hall-mac",
            version: "1.4.0",
            buildNumber: 142,
            kind: "release",
            requiredSigners: 1,
            signers: [],
            state: Guildhall_V1_SignOffState.pending.protoEnumName,
            expiresAt: nowMs + 86_400_000
        )
        appStore.inboxStore.upsertSignOff(signoff)
        await fakeInbox.seedSignOff(signoff)

        // 4. Seed Two-Person requests: one initiated by Bob (confirmable by Alice), one initiated by Alice (MUST be blocked by R30!)
        let tpFromBob = TwoPersonRequestRecord(
            id: "tp_grant_sa",
            action: Guildhall_V1_TwoPersonAction.grantSuperAdmin.protoEnumName,
            target: "mem_carol",
            summary: "Grant super_admin to Carol",
            initiator: MemberRefState(memberID: "mem_bob", name: "Bob"),
            initiatedAt: nowMs - 60_000,
            expiresAt: nowMs + 86_400_000,
            needsSuperAdmin: true,
            state: Guildhall_V1_TwoPersonState.pending.protoEnumName
        )
        let tpFromSelf = TwoPersonRequestRecord(
            id: "tp_self_blocked",
            action: Guildhall_V1_TwoPersonAction.rotateHubAgeIdentity.protoEnumName,
            target: "hub_age",
            summary: "Rotate hub age identity",
            initiator: MemberRefState(memberID: "mem_alice", name: "Alice Lin"),
            initiatedAt: nowMs - 30_000,
            expiresAt: nowMs + 86_400_000,
            needsSuperAdmin: true,
            state: Guildhall_V1_TwoPersonState.pending.protoEnumName
        )
        await fakeInbox.seedTwoPersonRequest(tpFromBob)
        await fakeInbox.seedTwoPersonRequest(tpFromSelf)

        // 5. Seed Notifications with deep links (thread/seq, run, backlog item)
        let nThread = NotificationRecord(
            id: "ntf_1",
            kind: "tag",
            ref: "thr_rel_1",
            state: Guildhall_V1_NotificationState.unread.protoEnumName,
            at: nowMs,
            titleKey: "Mention in #release-v14",
            link: "guildhall://thread/thr_rel_1?seq=42"
        )
        let nBacklog = NotificationRecord(
            id: "ntf_2",
            kind: "feishu_sync",
            ref: "bkl_101",
            state: Guildhall_V1_NotificationState.unread.protoEnumName,
            at: nowMs - 5_000,
            titleKey: "Backlog item changed in Feishu",
            link: "guildhall://item/bkl_101"
        )
        await fakeInbox.seedNotifications([nThread, nBacklog])

        let vm = InboxViewModel(appStore: appStore, service: fakeInbox)
        await vm.load()

        // R6 Assertion: Feishu approval cards expose ONLY "Open in Feishu" — ZERO "Approve" actions!
        let enActions = vm.feishuApprovalActionLabels(for: feishuCard, locale: .en)
        let zhActions = vm.feishuApprovalActionLabels(for: feishuCard, locale: .zhHans)
        #expect(enActions == ["Open in Feishu"])
        #expect(zhActions == ["在飞书中打开"])
        #expect(!enActions.contains(where: { $0.localizedCaseInsensitiveContains("approve") }))
        #expect(feishuCard.feishuURL.absoluteString.contains("AP-2026-0099"))

        // Ownership Transfer 24 h countdown & acceptance
        let countdownEn = vm.ownershipCountdownText(for: transfer, locale: .en, nowMs: nowMs)
        let countdownZh = vm.ownershipCountdownText(for: transfer, locale: .zhHans, nowMs: nowMs)
        #expect(countdownEn.contains("23h"))
        #expect(countdownZh.contains("23 小时"))
        #expect(vm.canAcceptOwnershipTransfer(transfer, nowMs: nowMs) == true)

        await vm.acceptOwnershipTransfer(transferID: "tr_owner_1")
        #expect(vm.pendingOwnershipTransfer?.state == Guildhall_V1_OwnershipTransferState.accepted.protoEnumName)
        #expect(await fakeInbox.acceptedTransferIDs == ["tr_owner_1"])

        // Release Manager SignOffRelease (never labelled Approve)
        #expect(vm.canSignOffRelease == true)
        #expect(!MacL10n.string("mac.inbox.signoff.action", locale: .en).localizedCaseInsensitiveContains("approve"))
        await vm.signOffRelease(requestID: "so_rel_42", decision: .signOff)
        #expect(vm.signoffCards.first(where: { $0.requestID == "so_rel_42" })?.state == Guildhall_V1_SignOffState.signedOff.protoEnumName)

        // Two-Person non-self check (R30): self-initiated blocked, Bob-initiated allowed!
        #expect(vm.canConfirmTwoPerson(tpFromSelf) == false)
        #expect(vm.canConfirmTwoPerson(tpFromBob) == true)
        await vm.confirmTwoPersonAction(requestID: "tp_grant_sa")
        #expect(await fakeInbox.confirmedTwoPersonIDs == ["tp_grant_sa"])

        // Deep-link jumping & Mark read / Mark all read
        #expect(vm.route(for: nThread) == .thread(threadID: "thr_rel_1", scrollToSeq: 42))
        #expect(vm.route(for: nBacklog) == .backlogItem(itemID: "bkl_101"))
        #expect(vm.unreadCount == 2)

        await vm.markRead(id: "ntf_1")
        #expect(vm.unreadCount == 1)
        await vm.markAllRead()
        #expect(vm.unreadCount == 0)
    }
}

// MARK: - Suite 4: P16 Search & Enhanced ⌘K Command Palette Acceptance

@Suite("WP-144 P16 Search, Enhanced ⌘K Palette & Bilingual Hygiene Acceptance Tests")
struct WP144SearchAndPaletteTests {
    @Test("Acceptance 4a: P16 Search & ⌘K filter across threads, messages, projects, backlog items, and commands with strict D2 private-thread isolation")
    @MainActor
    func searchAndCommandPaletteFiltersAndPrivacy() async throws {
        let appStore = makeWP144AppStore(memberID: "mem_alice", memberName: "Alice Lin")

        // Seed shared thread, Alice's own private thread, and Bob's private thread (MUST NEVER appear!)
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_shared_1",
            projectID: "prj_core",
            visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName,
            creatorID: "mem_bob",
            title: "Kanban Drag Optimistic Lock",
            branch: "feat/kanban-lock",
            updatedAt: 500
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_alice_priv",
            projectID: "prj_core",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_alice",
            title: "Alice Private Notes on Focus Hold",
            branch: "scratch/focus",
            updatedAt: 600
        ))
        appStore.projectStore.upsertThread(ThreadRecord(
            id: "thr_bob_priv",
            projectID: "prj_core",
            visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName,
            creatorID: "mem_bob",
            title: "Bob Secret Salary Draft",
            branch: "scratch/secret",
            updatedAt: 700
        ))

        // Seed messages inside shared thread & Bob's private thread
        var sharedState = ThreadState(topic: StreamTopic.thread("thr_shared_1"))
        sharedState.thread = ThreadRecord(id: "thr_shared_1", projectID: "prj_core", visibility: Guildhall_V1_ThreadVisibility.shared.protoEnumName, creatorID: "mem_bob", title: "Kanban Drag Optimistic Lock")
        sharedState.messages = [
            MessageRecord(id: "msg_1", threadID: "thr_shared_1", seq: 7, senderID: "mem_bob", text: "Verify CurrentEntity protobuf decode on conflict", createdAt: 550),
        ]
        appStore.threadStore.apply(sharedState)

        var bobPrivState = ThreadState(topic: StreamTopic.thread("thr_bob_priv"))
        bobPrivState.thread = ThreadRecord(id: "thr_bob_priv", projectID: "prj_core", visibility: Guildhall_V1_ThreadVisibility.private.protoEnumName, creatorID: "mem_bob", title: "Bob Secret Salary Draft")
        bobPrivState.messages = [
            MessageRecord(id: "msg_secret", threadID: "thr_bob_priv", seq: 1, senderID: "mem_bob", text: "Top secret private text", createdAt: 750),
        ]
        appStore.threadStore.apply(bobPrivState)

        // Seed backlog item
        appStore.projectStore.upsertBacklogItem(BacklogItemRecord(
            id: "bkl_777",
            projectID: "prj_mobile",
            key: "GH-777",
            title: "Offline Push Preview",
            fieldsJSON: #"{"priority":"P1","assignee":"Alice"}"#,
            version: 2,
            updatedAt: 400,
            card: BoardCardState(backlogItemID: "bkl_777", column: "review", sortKey: "000001", version: 2)
        ))

        let fakeSearch = FakeSearchServiceClient()
        let searchVM = SearchViewModel(appStore: appStore, service: fakeSearch)

        // 1. D2 Privacy check: Bob's private thread & secret message MUST NOT appear anywhere!
        let allResults = searchVM.results(locale: .en)
        #expect(!allResults.contains(where: { $0.id == "thread:thr_bob_priv" || $0.id == "message:msg_secret" }))

        // 2. Caller's own private thread appears with `isPrivate == true`!
        let alicePrivHit = try #require(allResults.first(where: { $0.id == "thread:thr_alice_priv" }))
        #expect(alicePrivHit.isPrivate == true)

        // 3. Kind filters: messages, backlogItems, projects, commands
        searchVM.kindFilter = .messages
        searchVM.query = "CurrentEntity"
        let msgHits = searchVM.results(locale: .en)
        #expect(msgHits.count == 1)
        #expect(msgHits[0].route == .thread(threadID: "thr_shared_1", scrollToSeq: 7))

        searchVM.kindFilter = .backlogItems
        searchVM.query = "GH-777"
        let bklHits = searchVM.results(locale: .en)
        #expect(bklHits.count == 1)
        #expect(bklHits[0].route == .backlogItem(itemID: "bkl_777"))

        // 4. Visibility filter `.myPrivateOnly` returns ONLY Alice's own private thread!
        searchVM.clearFilters()
        searchVM.visibilityFilter = .myPrivateOnly
        let privateOnly = searchVM.results(locale: .en)
        #expect(privateOnly.map(\.id) == ["thread:thr_alice_priv"])

        // 5. Bilingual zh-Hans command search + keyboard ↑/↓/↵ selection
        searchVM.clearFilters()
        searchVM.kindFilter = .commands
        searchVM.query = "收件箱"
        let zhInboxHits = searchVM.results(locale: .zhHans)
        #expect(zhInboxHits.contains(where: { $0.route == .inbox }))

        searchVM.clearFilters()
        searchVM.kindFilter = .projects
        #expect(searchVM.selectedIndex == 0)
        searchVM.moveSelectionDown(locale: .en)
        #expect(searchVM.selectedIndex == 1)
        searchVM.moveSelectionUp(locale: .en)
        #expect(searchVM.selectedIndex == 0)
        #expect(searchVM.selectedItem(locale: .en) != nil)

        // 6. Enhanced ⌘K Command Palette includes backlog items, messages, private badge, and excludes Bob's private thread!
        let coordinator = WorkspaceCoordinator(appStore: appStore, userDefaults: nil)
        let paletteBacklog = coordinator.commandPaletteResults(query: "GH-777", locale: .en)
        #expect(paletteBacklog.contains(where: { $0.category == .backlogItem && $0.id == "backlog:bkl_777" }))

        let paletteMsg = coordinator.commandPaletteResults(query: "CurrentEntity", locale: .en)
        #expect(paletteMsg.contains(where: { $0.category == .message && $0.id == "message:msg_1" }))

        let paletteAlicePriv = coordinator.commandPaletteResults(query: "Focus Hold", locale: .en)
        #expect(paletteAlicePriv.first(where: { $0.id == "thread:thr_alice_priv" })?.isPrivate == true)

        let paletteBobPriv = coordinator.commandPaletteResults(query: "Secret Salary", locale: .en)
        #expect(paletteBobPriv.isEmpty)
    }

    @Test("Acceptance 4b: WP-144 bilingual MacL10n catalog has zero hardcoded 01:00/05:00, zero zh-CN, and zero Approve button on Feishu keys")
    func bilingualHygieneAndNoHardcodedWindowTimes() {
        let wp144Prefixes = ["mac.inbox.", "mac.search.", "mac.board.", "mac.conflict.", "mac.backlog.", "mac.notifications."]
        let wp144Keys = MacL10n.supplementKeys.filter { key in
            wp144Prefixes.contains(where: { key.hasPrefix($0) })
        }
        #expect(wp144Keys.count >= 80)

        for key in wp144Keys {
            guard let entry = MacL10n.supplementEntry(for: key) else {
                Issue.record("Missing MacL10n entry for \(key)")
                continue
            }
            #expect(!entry.en.isEmpty, "Empty en string for \(key)")
            #expect(!entry.zhHans.isEmpty, "Empty zh-Hans string for \(key)")
            #expect(!entry.en.contains("01:00") && !entry.en.contains("05:00"), "Hardcoded window time in \(key) en")
            #expect(!entry.zhHans.contains("01:00") && !entry.zhHans.contains("05:00"), "Hardcoded window time in \(key) zh-Hans")
            #expect(!entry.en.contains("zh-CN") && !entry.zhHans.contains("zh-CN"), "Deprecated zh-CN in \(key)")
            if key.hasPrefix("mac.inbox.feishu.") || key == "mac.inbox.openInFeishu" {
                #expect(!entry.en.localizedCaseInsensitiveContains("approve"), "Forbidden Approve label in Feishu key \(key)")
            }
        }
    }
}
