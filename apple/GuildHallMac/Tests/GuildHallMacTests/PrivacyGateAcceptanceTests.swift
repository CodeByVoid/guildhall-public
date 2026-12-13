// GuildHallMacTests — Acceptance Test 3: P01 V6 Privacy Notice Gate (R38, CR13, DP §7.16).
// Verifies:
// - Blocks all workspace routes, new windows, command palette, and deep links until acknowledged.
// - Displays bilingual `en` / `zh-Hans` notice body and records AckPrivacyNotice with version/client/device.
// - Re-triggers blocking gate immediately when `privacy_notice_version` increments (v1 -> v2),
//   including through a live `privacy.notice_published` stream event on topic `me`.

import Foundation
import GuildHallMacCore
import GuildKitCore
import GuildKitL10n
import GuildKitNet
import GuildKitState
import Testing

@Suite("WP-140 P01 V6 Privacy Notice Gate Acceptance Tests")
struct PrivacyGateAcceptanceTests {
    @Test("Acceptance 3: Privacy notice gate blocks navigation until acknowledged and re-triggers on version increment")
    @MainActor
    func privacyGateBlocksAndRetriggersOnVersionBump() async throws {
        let appStore = AppStore(hubURLString: "https://guildhall-test.ts.net")
        let fakePrivacy = FakePrivacyServiceClient(currentVersion: 1, contactAdminName: "Chen (Owner)")
        let gateController = PrivacyGateController(
            privacyStore: appStore.privacyStore,
            service: fakePrivacy,
            clientDescriptor: "macos 0.1.0",
            deviceID: "dev_privacy_test"
        )

        let dummyStream = StreamClient(
            config: StreamClientConfig(streamURL: URL(string: "ws://127.0.0.1:8480/stream")!, pingIntervalSeconds: 0),
            tokenProvider: { ("tok", "dev_privacy_test") }
        )
        appStore.attachSharedSessionForTesting(
            member: MemberRecord(id: "mem_1", name: "Alice"),
            isOwner: false,
            roles: [Guildhall_V1_Role.developer.protoEnumName],
            privacy: PrivacyRecord(currentVersion: 1, ackedVersion: 0),
            streamClient: dummyStream
        )

        let coordinator = WorkspaceCoordinator(appStore: appStore, userDefaults: nil)

        // 1. After first sign-in with unacked v1, workspace is strictly blocked.
        await gateController.syncPrivacyState(PrivacyRecord(currentVersion: 1, ackedVersion: 0))
        #expect(gateController.isBlockingWorkspace == true)
        #expect(coordinator.isWorkspaceBlockedByPrivacyGate == true)

        // Bilingual notice body is loaded and supports toggling between en and zh-Hans.
        let bodyEn = gateController.noticeBody(for: .en)
        let bodyZh = gateController.noticeBody(for: .zhHans)
        #expect(bodyEn.contains("foreground active time"))
        #expect(bodyZh.contains("百工坊记录前台活跃时长"))
        gateController.toggleAlternateLanguage()
        #expect(gateController.noticeBody(for: .en) == bodyZh)
        gateController.toggleAlternateLanguage()

        // Attempting to navigate, open a new window, toggle ⌘K, or open a deep link is BLOCKED.
        await coordinator.navigate(coordinator.mainWindow, to: .projects)
        #expect(coordinator.mainWindow.route == .home)

        let blockedWindow = await coordinator.openInNewWindow(route: .thread(threadID: "thr_99", scrollToSeq: nil))
        #expect(blockedWindow == nil)
        #expect(coordinator.secondaryWindows.isEmpty)

        coordinator.toggleCommandPalette(in: coordinator.mainWindow)
        #expect(coordinator.mainWindow.isCommandPalettePresented == false)

        let deepLinkURL = try #require(URL(string: "guildhall://thread/thr_deferred?seq=17"))
        _ = await coordinator.handleDeepLink(deepLinkURL)
        #expect(coordinator.mainWindow.route == .home)
        #expect(coordinator.pendingDeepLinkWhileGated == .thread(id: "thr_deferred", seq: 17))

        // Failed ack stays strictly blocked (R38: no bypass on network error).
        await fakePrivacy.setFailures(load: false, ack: true)
        #expect(await gateController.acknowledgeCurrentNotice() == false)
        #expect(gateController.isBlockingWorkspace == true)
        #expect(gateController.ackError != nil)

        // 2. Successful ack unlocks workspace and flushes deferred deep link!
        await fakePrivacy.setFailures(load: false, ack: false)
        #expect(await gateController.acknowledgeCurrentNotice() == true)
        #expect(gateController.isBlockingWorkspace == false)
        #expect(coordinator.isWorkspaceBlockedByPrivacyGate == false)
        #expect(gateController.ackedVersion == 1)

        await coordinator.flushPendingDeepLinkIfUnlocked()
        #expect(coordinator.mainWindow.route == .thread(threadID: "thr_deferred", scrollToSeq: 17))
        #expect(coordinator.mainWindow.highlightedSeq == 17)

        let acksAfterV1 = await fakePrivacy.recordedAcks
        #expect(acksAfterV1.count == 1)
        #expect(acksAfterV1[0].version == 1)
        #expect(acksAfterV1[0].deviceID == "dev_privacy_test")

        // 3. Publish version 2 -> gate re-triggers immediately and blocks navigation again!
        await fakePrivacy.publishNewVersion(
            version: 2,
            textEn: "Version 2 updated privacy notice.",
            textZh: "第 2 版更新后的隐私告知。"
        )
        // Also verify MeReducer stream event `privacy.notice_published` computes needsAck == true.
        var meState = MeState()
        meState.base.hasSnapshot = true
        meState.base.lastSeq = 1
        meState.privacy = PrivacyRecord(currentVersion: 1, ackedVersion: 1)
        var pubPayload = Guildhall_V1_PrivacyNoticePublished()
        pubPayload.version = 2
        var ev = Guildhall_V1_Event()
        ev.topic = "me"
        ev.seq = 2
        ev.type = "privacy.notice_published"
        ev.privacyNoticePublished = pubPayload
        var frame = Guildhall_V1_ServerFrame()
        frame.event = ev
        let nextMe = MeReducer.reduce(meState, frame: frame)
        #expect(nextMe.privacy?.currentVersion == 2)
        #expect(nextMe.privacy?.ackedVersion == 1)
        #expect(nextMe.privacy?.needsAck == true)

        await gateController.handlePublishedNoticeVersion(2)
        #expect(gateController.isBlockingWorkspace == true)
        #expect(coordinator.isWorkspaceBlockedByPrivacyGate == true)
        #expect(gateController.noticeBody(for: .en).contains("Version 2"))
        #expect(gateController.noticeBody(for: .zhHans).contains("第 2 版"))

        // Navigation blocked again while v2 is unacked.
        await coordinator.navigate(coordinator.mainWindow, to: .settings(section: .privacy))
        #expect(coordinator.mainWindow.route == .thread(threadID: "thr_deferred", scrollToSeq: 17))

        // Acknowledge v2 -> workspace unblocks once more.
        #expect(await gateController.acknowledgeCurrentNotice() == true)
        #expect(gateController.isBlockingWorkspace == false)
        #expect(gateController.ackedVersion == 2)
        let acksAfterV2 = await fakePrivacy.recordedAcks
        #expect(acksAfterV2.map(\.version) == [1, 2])
    }
}
