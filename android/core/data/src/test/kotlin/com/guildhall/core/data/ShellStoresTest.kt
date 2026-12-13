package com.guildhall.core.data

import com.guildhall.core.data.stores.HubStatusStore
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.data.stores.PrivacyGateStore
import com.guildhall.core.data.stores.PrivacyNoticeGateway
import com.guildhall.core.data.stores.SetupReadOnlyStore
import com.guildhall.core.model.DegradedReasonState
import com.guildhall.core.model.HubProfileState
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.ManualGuildClock
import com.guildhall.core.model.PrivacyRecord
import com.guildhall.core.model.WindowStatusState
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.v1.*
import kotlinx.coroutines.test.runTest
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * Unit tests for V6 shell stores:
 * - [PrivacyGateStore]: blocks Home before ack, calls AckPrivacyNotice, re-triggers on version bump.
 * - [HubStatusStore]: hidden while healthy, displays chip on degraded states / unreachable >10 s,
 *   hides on recovery, dynamic window countdown with zero hardcoded hours.
 * - [SetupReadOnlyStore]: read-only 13-step setup status snapshot for P28 on mobile.
 */
class ShellStoresTest {

    // ---------- PrivacyGateStore ----------

    private class FakePrivacyGateway : PrivacyNoticeGateway {
        var publishedVersion = 1
        var serverAckedVersion = 0
        var failAck = false
        val ackCalls = mutableListOf<Triple<Int, String, String>>()

        override suspend fun getPrivacyNotice(version: Int?): GetPrivacyNoticeResponse {
            val v = version ?: publishedVersion
            val builder = GetPrivacyNoticeResponse.newBuilder()
                .setNotice(
                    PrivacyNotice.newBuilder()
                        .setVersion(v)
                        .setTextEn("Guild Hall Privacy Notice v$v (English)")
                        .setTextZh("百工坊隐私说明 v$v（中文）")
                        .setPublishedAt(1_736_000_000_000L),
                )
                .setContactAdminName("Lin Wei")
            if (serverAckedVersion >= v) {
                builder.setAckedAt(1_736_000_100_000L)
            }
            return builder.build()
        }

        override suspend fun ackPrivacyNotice(version: Int, client: String, deviceId: String): AckPrivacyNoticeResponse {
            ackCalls.add(Triple(version, client, deviceId))
            if (failAck) throw IllegalStateException("network timeout")
            serverAckedVersion = version
            return AckPrivacyNoticeResponse.newBuilder()
                .setVersion(version)
                .setAckedAt(1_736_000_200_000L)
                .setPrivacy(
                    PrivacyState.newBuilder()
                        .setCurrentVersion(publishedVersion)
                        .setAckedVersion(version),
                )
                .build()
        }
    }

    @Test
    fun privacyGateBlocksHomeBeforeAckCallsAckAndRetriggersOnVersionBump() = runTest {
        val gateway = FakePrivacyGateway()
        val store = PrivacyGateStore(gateway, clientTag = "android 0.1.0 (1)")

        // Initial state blocks Home until verified.
        assertTrue(store.isBlockingHome)

        // First sign-in with ackedVersion = 0, currentVersion = 1 => MUST block Home.
        store.evaluatePrivacyState(PrivacyRecord(currentVersion = 1, ackedVersion = 0, needsAck = true))
        assertTrue(store.isBlockingHome)
        val needsV1 = store.state.value as PrivacyGateState.NeedsAck
        assertEquals(1, needsV1.notice.version)
        assertEquals("Lin Wei", needsV1.notice.contactAdminName)
        assertTrue(needsV1.notice.textEn.contains("v1"))
        assertTrue(needsV1.notice.textZh.contains("v1"))

        // If Ack fails, Home MUST stay blocked and error surfaced.
        gateway.failAck = true
        assertFalse(store.acknowledge(deviceId = "dev_android_1"))
        assertTrue(store.isBlockingHome)
        assertEquals("network timeout", (store.state.value as PrivacyGateState.NeedsAck).submitError)

        // Retry Ack succeeds => calls AckPrivacyNotice(1, "android 0.1.0 (1)", "dev_android_1") & unlocks Home.
        gateway.failAck = false
        assertTrue(store.acknowledge(deviceId = "dev_android_1"))
        assertFalse(store.isBlockingHome)
        assertEquals(PrivacyGateState.Acked(version = 1, ackedAtMs = 1_736_000_200_000L), store.state.value)
        assertEquals(Triple(1, "android 0.1.0 (1)", "dev_android_1"), gateway.ackCalls.last())

        // Admin publishes notice v2 => privacy.notice_published OR refreshFromServer re-triggers gate!
        gateway.publishedVersion = 2
        store.onNoticeVersionPublished(2)
        assertTrue("Version bump MUST re-block Home", store.isBlockingHome)
        val needsV2 = store.state.value as PrivacyGateState.NeedsAck
        assertEquals(2, needsV2.notice.version)
        assertEquals(1, needsV2.ackedVersion)

        // Acknowledging v2 unlocks Home again.
        assertTrue(store.acknowledge(deviceId = "dev_android_1"))
        assertFalse(store.isBlockingHome)
        assertEquals(2, (store.state.value as PrivacyGateState.Acked).version)

        // Refreshing when server already has v2 acked keeps Home unlocked.
        store.refreshFromServer()
        assertFalse(store.isBlockingHome)
    }

    // ---------- HubStatusStore ----------

    @Test
    fun hubStatusIndicatorHiddenWhenHealthyShownOnDegradedAndHiddenOnRecovery() {
        val clock = ManualGuildClock(1_000_000L)
        val store = HubStatusStore(clock)

        // Healthy hub connected => indicator MUST be hidden.
        store.updateConnectionState(StreamConnectionState.Connected("boot_1", clock.nowMs()), nowMs = clock.nowMs())
        store.applyHubStatus(
            HubStatusState(
                profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
                degraded = emptyList(),
                affectsMe = emptyList(),
            ),
            nowMs = clock.nowMs(),
        )
        assertFalse(store.snapshot.value.indicator.visible)
        assertEquals("", store.snapshot.value.indicator.primaryKind)
        assertEquals(0, store.snapshot.value.indicator.extraCount)

        // Memory pressure + disk low => visible, priority puts memory_pressure before disk_low, extraCount = 1.
        store.applyHubStatus(
            HubStatusState(
                profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
                degraded = listOf(
                    DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_DISK_LOW.name, since = 900_000L),
                    DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name, since = 950_000L),
                ),
                affectsMe = listOf(DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name),
            ),
            nowMs = clock.nowMs(),
        )
        val degradedSnap = store.snapshot.value
        assertTrue(degradedSnap.indicator.visible)
        assertEquals(DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name, degradedSnap.indicator.primaryKind)
        assertEquals(1, degradedSnap.indicator.extraCount)

        // Recovery => indicator hides again.
        store.applyHubStatus(
            HubStatusState(
                profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
                degraded = emptyList(),
                affectsMe = emptyList(),
            ),
            nowMs = clock.nowMs(),
        )
        assertFalse(store.snapshot.value.indicator.visible)
    }

    @Test
    fun hubUnreachableSynthesizedAfterTenSecondsDisconnectedAndClearsOnReconnect() {
        val clock = ManualGuildClock(5_000_000L)
        val store = HubStatusStore(clock)
        store.applyHubStatus(HubStatusState(profile = HubProfileState(name = "HUB_PROFILE_LEAN")), nowMs = clock.nowMs())

        // Disconnected for 5 s (< 10 s threshold): not yet flagged unreachable.
        store.updateConnectionState(
            StreamConnectionState.Reconnecting(attempt = 1, disconnectedSinceMs = 4_995_000L, retryInSeconds = 4),
            nowMs = 5_000_000L,
        )
        assertFalse(store.snapshot.value.indicator.visible)

        // 11 s disconnected (>= 10 s threshold): hub_unreachable appears at top priority.
        clock.advanceBy(6_000L)
        store.tick(nowMs = clock.nowMs())
        assertTrue(store.snapshot.value.indicator.visible)
        assertEquals(DegradedKind.DEGRADED_KIND_HUB_UNREACHABLE.name, store.snapshot.value.indicator.primaryKind)
        assertEquals(4, store.snapshot.value.retryInSeconds)

        // Reconnect clears unreachable immediately.
        store.updateConnectionState(StreamConnectionState.Connected("boot_1", clock.nowMs()), nowMs = clock.nowMs())
        assertFalse(store.snapshot.value.indicator.visible)
        assertNull(store.snapshot.value.retryInSeconds)
    }

    @Test
    fun exclusiveWindowCountdownAndBannerUseServerFieldsWithoutHardcodedHours() {
        val clock = ManualGuildClock(10_000_000L)
        val store = HubStatusStore(clock)
        store.updateConnectionState(StreamConnectionState.Connected("boot_1", clock.nowMs()), nowMs = clock.nowMs())

        // Custom admin window 02:30 - 06:15 starting in 20 minutes (within 30-min pre-window banner).
        val status = HubStatusState(
            profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
            window = WindowStatusState(
                enabled = true,
                effective = true,
                active = false,
                start = "02:30",
                end = "06:15",
                nextStartAt = 10_000_000L + 20L * 60L * 1_000L,
                nextEndAt = 10_000_000L + 245L * 60L * 1_000L,
            ),
            affectsMe = listOf(DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name),
        )
        store.applyHubStatus(status, nowMs = clock.nowMs())
        assertTrue(store.shouldShowWindowBanner(clock.nowMs()))
        assertEquals(1_200L, store.windowCountdownSeconds(clock.nowMs()))

        // When window does NOT affect this member, banner stays hidden.
        store.applyHubStatus(status.copy(affectsMe = emptyList()), nowMs = clock.nowMs())
        assertFalse(store.shouldShowWindowBanner(clock.nowMs()))
    }

    // ---------- SetupReadOnlyStore ----------

    @Test
    fun setupReadOnlyStoreLoadsAllThirteenStepsInOrder() = runTest {
        val store = SetupReadOnlyStore {
            GetSetupStateResponse.newBuilder()
                .setComplete(false)
                .addSteps(
                    SetupStep.newBuilder()
                        .setIndex(2)
                        .setKey("hub_profile")
                        .setStatus(SetupStepStatus.SETUP_STEP_STATUS_TODO),
                )
                .addSteps(
                    SetupStep.newBuilder()
                        .setIndex(1)
                        .setKey("organization")
                        .setStatus(SetupStepStatus.SETUP_STEP_STATUS_DONE)
                        .setCompletedBy(MemberRef.newBuilder().setMemberId("mem_owner").setName("Ada")),
                )
                .addSteps(
                    SetupStep.newBuilder()
                        .setIndex(7)
                        .setKey("build_node")
                        .setStatus(SetupStepStatus.SETUP_STEP_STATUS_SKIPPED)
                        .setSkippable(true),
                )
                .build()
        }

        // Default before load has all 13 canonical keys.
        assertEquals(13, store.state.value.steps.size)

        store.refresh()
        val loaded = store.state.value
        assertFalse(loaded.complete)
        assertNull(loaded.errorMessage)
        assertEquals(listOf("organization", "hub_profile", "build_node"), loaded.steps.map { it.key })
        assertEquals(SetupStepStatus.SETUP_STEP_STATUS_DONE, loaded.steps[0].status)
        assertEquals("Ada", loaded.steps[0].completedByName)
        assertEquals(SetupStepStatus.SETUP_STEP_STATUS_SKIPPED, loaded.steps[2].status)
    }
}
