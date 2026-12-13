package com.guildhall.core.net

import com.guildhall.core.model.ErrorReason
import com.guildhall.core.model.GuildError
import com.guildhall.core.model.GuildErrorCode
import com.guildhall.core.model.ManualGuildClock
import com.guildhall.core.model.ServerOffsetClock
import com.guildhall.v1.*
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.async
import kotlinx.coroutines.awaitAll
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.test.StandardTestDispatcher
import kotlinx.coroutines.test.advanceTimeBy
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.concurrent.CopyOnWriteArrayList
import java.util.concurrent.atomic.AtomicInteger

@OptIn(ExperimentalCoroutinesApi::class)
class CoreNetTest {

    // ---------- DeepLinkRouter ----------

    @Test
    fun deepLinkRouterParsesAndFormatsAllP21Targets() {
        assertEquals(
            GuildDeepLinkRoute.Thread("thr_01", 42L),
            DeepLinkRouter.parse("guildhall://thread/thr_01?seq=42"),
        )
        assertEquals(
            GuildDeepLinkRoute.Thread("thr_01", null),
            DeepLinkRouter.parse("guildhall://thread/thr_01"),
        )
        assertEquals(GuildDeepLinkRoute.Project("prj_01"), DeepLinkRouter.parse("guildhall://project/prj_01"))
        assertEquals(GuildDeepLinkRoute.ProjectBoard("prj_01"), DeepLinkRouter.parse("guildhall://project/prj_01/board"))
        assertEquals(GuildDeepLinkRoute.BacklogItem("itm_01"), DeepLinkRouter.parse("guildhall://item/itm_01"))
        assertEquals(GuildDeepLinkRoute.Run("run_01"), DeepLinkRouter.parse("guildhall://run/run_01"))
        assertEquals(GuildDeepLinkRoute.Job("job_01"), DeepLinkRouter.parse("guildhall://job/job_01"))
        assertEquals(GuildDeepLinkRoute.Inbox, DeepLinkRouter.parse("guildhall://inbox"))
        assertEquals(GuildDeepLinkRoute.Brief("2026-12-13"), DeepLinkRouter.parse("guildhall://brief/2026-12-13"))
        assertEquals(GuildDeepLinkRoute.SettingsSigning, DeepLinkRouter.parse("guildhall://settings/signing"))
        assertEquals(GuildDeepLinkRoute.SettingsPrivacy, DeepLinkRouter.parse("guildhall://settings/privacy"))
        assertEquals(GuildDeepLinkRoute.AdminHub("diagnostics"), DeepLinkRouter.parse("guildhall://admin/hub?tab=diagnostics"))
        assertEquals(GuildDeepLinkRoute.AdminHub("queue"), DeepLinkRouter.parse("guildhall://admin/nodes"))
        assertEquals(GuildDeepLinkRoute.Alert("alr_01"), DeepLinkRouter.parse("guildhall://alert/alr_01"))
        assertEquals(GuildDeepLinkRoute.AdminPeople("signing"), DeepLinkRouter.parse("guildhall://admin/signing"))
        assertEquals(GuildDeepLinkRoute.AdminPeople("roles"), DeepLinkRouter.parse("guildhall://admin/people?tab=roles"))
        assertEquals(GuildDeepLinkRoute.AdminAudit, DeepLinkRouter.parse("guildhall://admin/audit"))
        assertEquals(GuildDeepLinkRoute.Privacy, DeepLinkRouter.parse("guildhall://privacy"))
        assertEquals(GuildDeepLinkRoute.Setup, DeepLinkRouter.parse("guildhall://setup"))
        assertEquals(
            GuildDeepLinkRoute.AuthCallback("abc123", "st9"),
            DeepLinkRouter.parse("guildhall://auth?code=abc123&state=st9"),
        )

        // Unknown guildhall:// path falls back to Home; non-guildhall scheme returns null.
        assertEquals(GuildDeepLinkRoute.Home, DeepLinkRouter.parse("guildhall://unknown/foo"))
        assertNull(DeepLinkRouter.parse("https://example.com/thread/thr_01"))

        // Round-trip canonical formatting
        val threadRoute = GuildDeepLinkRoute.Thread("thr_99", 77L)
        assertEquals(threadRoute, DeepLinkRouter.parse(DeepLinkRouter.format(threadRoute)))
    }

    // ---------- Single-Flight Token Refresh & PKCE ----------

    @Test
    fun singleFlightTokenRefreshCoalescesConcurrentCallersAndPersistsBeforeReturn() = runTest {
        val persistence = InMemorySessionPersistence(
            PersistedSession(
                hubBaseUrl = "https://hub.example.ts.net",
                refreshToken = "rt_initial",
                deviceId = "dev_01",
                memberId = "mem_01",
            ),
        )
        val manager = SingleFlightTokenManager(
            hubBaseUrl = "https://hub.example.ts.net",
            persistence = persistence,
        )

        val refreshCalls = AtomicInteger(0)
        val gate = CompletableDeferred<Unit>()
        val jobs = List(8) {
            async {
                manager.refreshSingleFlight { oldRt, devId ->
                    assertEquals("rt_initial", oldRt)
                    assertEquals("dev_01", devId)
                    refreshCalls.incrementAndGet()
                    gate.await()
                    AuthTokens(
                        hubBaseUrl = "https://hub.example.ts.net",
                        accessToken = "at_new",
                        refreshToken = "rt_rotated",
                        deviceId = devId,
                        memberId = "mem_01",
                        accessExpiresAtMs = 999_999L,
                    )
                }
            }
        }

        runCurrent()
        gate.complete(Unit)
        val results = jobs.awaitAll()

        assertEquals(1, refreshCalls.get())
        assertTrue(results.all { it.accessToken == "at_new" && it.refreshToken == "rt_rotated" })
        assertEquals("rt_rotated", persistence.load("https://hub.example.ts.net")?.refreshToken)
    }

    @Test
    fun deviceRevokedOnRefreshClearsSessionAndInvokesCallback() = runTest {
        val persistence = InMemorySessionPersistence(
            PersistedSession("https://hub.ts.net", "rt_1", "dev_1", "mem_1"),
        )
        var revoked = false
        val manager = SingleFlightTokenManager(
            hubBaseUrl = "https://hub.ts.net",
            persistence = persistence,
            onDeviceRevoked = { revoked = true },
        )

        var caught: GuildError? = null
        try {
            manager.refreshSingleFlight { _, _ ->
                throw GuildError(
                    code = GuildErrorCode.UNAUTHENTICATED,
                    reason = ErrorReason.DeviceRevoked,
                    detailMessage = "revoked",
                )
            }
        } catch (e: GuildError) {
            caught = e
        }

        assertEquals(ErrorReason.DeviceRevoked, caught?.reason)
        assertTrue(revoked)
        assertNull(manager.currentTokens())
        assertNull(persistence.load("https://hub.ts.net"))
    }

    @Test
    fun pkceS256GeneratesDeterministicChallenge() {
        val pair = PkcePair.fromVerifier("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
        assertEquals("E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM", pair.challenge)
        assertEquals("S256", pair.method)
    }

    // ---------- Backoff Policy ----------

    @Test
    fun backoffPolicyBoundsJitterStrictlyWithinOneToThirtySeconds() {
        val policy = BackoffPolicy(baseMs = 1_000L, maxMs = 30_000L, jitterFraction = 0.2)
        assertEquals(1_000L, policy.delayMs(0, unitRandom = 0.0))
        assertEquals(1_200L, policy.delayMs(0, unitRandom = 1.0))
        assertEquals(2_000L, policy.delayMs(1, unitRandom = 0.5))
        assertEquals(30_000L, policy.delayMs(10, unitRandom = 1.0))
        assertEquals(24_000L, policy.delayMs(10, unitRandom = 0.0))
    }

    // ---------- Foreground-Only & 30s Background Socket Close ----------

    @Test
    fun foregroundSocketControllerClosesThirtySecondsAfterBackgroundAndCancelsOnQuickReturn() = runTest {
        var connects = 0
        var disconnects = 0
        val controller = ForegroundSocketController(
            scope = this,
            onConnect = { connects++ },
            onDisconnect = { disconnects++ },
            backgroundGraceMs = 30_000L,
        )

        // Disabled or backgrounded -> never opens socket.
        controller.enable()
        runCurrent()
        assertEquals(0, connects)

        // Entering foreground opens socket immediately.
        controller.onForeground()
        runCurrent()
        assertEquals(1, connects)
        assertTrue(controller.isSocketActive.value)

        // Brief background (< 30 s) followed by return cancels close timer.
        controller.onBackground()
        advanceTimeBy(15_000L)
        runCurrent()
        assertEquals(0, disconnects)
        controller.onForeground()
        advanceTimeBy(25_000L)
        runCurrent()
        assertEquals(0, disconnects)
        assertTrue(controller.isSocketActive.value)

        // Staying backgrounded for >= 30 s closes the socket.
        controller.onBackground()
        advanceTimeBy(29_999L)
        runCurrent()
        assertEquals(0, disconnects)
        advanceTimeBy(1L)
        runCurrent()
        assertEquals(1, disconnects)
        assertFalse(controller.isSocketActive.value)

        // Returning to foreground reconnects cleanly.
        controller.onForeground()
        runCurrent()
        assertEquals(2, connects)
        assertTrue(controller.isSocketActive.value)
    }

    // ---------- StreamClient: Hello/Welcome, Gap/Resync, 4003 Device Revocation ----------

    @Test
    fun streamClientHandlesWelcomeGapResyncAnd4003Revocation() = runTest {
        val manualClock = ManualGuildClock(1_000_000L)
        val offsetClock = ServerOffsetClock(manualClock)
        val fakeConn = FakeWebSocketConnection()
        val fakeTransport = FakeWebSocketTransport(fakeConn)
        val received = CopyOnWriteArrayList<ServerFrame>()
        var revokedCalled = false

        val client = StreamClient(
            config = StreamClientConfig(
                streamUrl = "wss://hub.ts.net/stream",
                pingIntervalMs = 60_000L,
            ),
            transport = fakeTransport,
            clock = offsetClock,
            scope = this,
            credentialsProvider = { StreamCredentials("at_test", "dev_01") },
            onFrame = { received.add(it) },
            onDeviceRevoked = { revokedCalled = true },
        )

        // Queue Welcome + Snapshot(seq=10) + Event(seq=11) + Gap Event(seq=15) + Resync + 4003 close
        fakeConn.enqueueServerFrame(
            ServerFrame.newBuilder()
                .setWelcome(
                    Welcome.newBuilder()
                        .setBootId("boot_1")
                        .setServerTime(1_005_000L)
                        .setProtocolVersion(1)
                        .build(),
                )
                .build(),
        )
        fakeConn.enqueueServerFrame(
            ServerFrame.newBuilder()
                .setSnapshot(
                    Snapshot.newBuilder()
                        .setTopic("thread:thr_1")
                        .setSeq(10L)
                        .setThread(ThreadSnapshot.getDefaultInstance())
                        .build(),
                )
                .build(),
        )
        fakeConn.enqueueServerFrame(
            ServerFrame.newBuilder()
                .setEvent(
                    Event.newBuilder()
                        .setTopic("thread:thr_1")
                        .setSeq(11L)
                        .setType("thread.status")
                        .build(),
                )
                .build(),
        )
        // Gap: jumps from 11 -> 15; must be discarded and trigger Subscribe(from_seq=11)
        fakeConn.enqueueServerFrame(
            ServerFrame.newBuilder()
                .setEvent(
                    Event.newBuilder()
                        .setTopic("thread:thr_1")
                        .setSeq(15L)
                        .setType("thread.status")
                        .build(),
                )
                .build(),
        )
        // Server Resync; must trigger Subscribe(from_seq=0)
        fakeConn.enqueueServerFrame(
            ServerFrame.newBuilder()
                .setResync(Resync.newBuilder().setTopic("thread:thr_1").setReason("slow_consumer").build())
                .build(),
        )
        // Close with 4003 device revoked; must stop reconnecting permanently
        fakeConn.enqueueClose(StreamClient.CLOSE_CODE_DEVICE_REVOKED, "device_revoked")

        client.subscribe("thread:thr_1", fromSeq = 0L)
        client.start()
        runCurrent()

        // Verify Hello, initial Subscribe(0), gap recovery Subscribe(11), and Resync Subscribe(0)
        val sentFrames = fakeConn.sentClientFrames()
        assertEquals(ClientFrame.FrameCase.HELLO, sentFrames[0].frameCase)
        assertEquals("guildhall.v1", fakeTransport.lastSubprotocol)
        assertEquals(5_000L, offsetClock.currentOffsetMs)

        val subscribes = sentFrames.filter { it.frameCase == ClientFrame.FrameCase.SUBSCRIBE }.map { it.subscribe }
        assertTrue("Expected initial subscribe(0), gap subscribe(11), resync subscribe(0); got $subscribes",
            subscribes.map { it.fromSeq }.containsAll(listOf(0L, 11L)))
        assertEquals(0L, subscribes.last().fromSeq)

        // Gap event (seq=15) was discarded and NOT forwarded to onFrame
        val forwardedSeqs = received.filter { it.frameCase == ServerFrame.FrameCase.EVENT }.map { it.event.seq }
        assertEquals(listOf(11L), forwardedSeqs)

        // 4003 device revocation stopped the reconnect loop permanently
        assertTrue(revokedCalled)
        assertEquals(StreamConnectionState.Revoked, client.connectionState.value)
        assertEquals(1, fakeTransport.connectCount.get())
    }

    private class FakeWebSocketTransport(
        private val conn: FakeWebSocketConnection,
    ) : WebSocketTransport {
        val connectCount = AtomicInteger(0)
        var lastSubprotocol: String = ""

        override suspend fun connect(url: String, subprotocol: String): WebSocketConnection {
            connectCount.incrementAndGet()
            lastSubprotocol = subprotocol
            return conn
        }
    }

    private class FakeWebSocketConnection : WebSocketConnection {
        private val inbound = Channel<Result<WebSocketMessage>>(Channel.UNLIMITED)
        private val outbound = CopyOnWriteArrayList<ClientFrame>()

        fun enqueueServerFrame(frame: ServerFrame) {
            inbound.trySend(Result.success(WebSocketMessage.Binary(frame.toByteArray())))
        }

        fun enqueueClose(code: Int, reason: String) {
            inbound.trySend(Result.failure(WebSocketCloseException(code, reason)))
        }

        fun sentClientFrames(): List<ClientFrame> = outbound.toList()

        override suspend fun send(message: WebSocketMessage) {
            if (message is WebSocketMessage.Binary) {
                outbound.add(ClientFrame.parseFrom(message.bytes))
            }
        }

        override suspend fun receive(): WebSocketMessage = inbound.receive().getOrThrow()

        override suspend fun close(code: Int, reason: String) {
            inbound.close()
        }
    }
}
