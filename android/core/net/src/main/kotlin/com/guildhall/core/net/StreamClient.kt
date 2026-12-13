package com.guildhall.core.net

import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.ProtoJsonFrameDecoder
import com.guildhall.core.model.ServerOffsetClock
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.v1.*
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.ByteString
import okio.ByteString.Companion.toByteString
import kotlin.math.min
import kotlin.math.pow
import kotlin.random.Random

/**
 * Stream wire encoding (ADR 0070: binary protobuf default, proto3 JSON supported).
 */
enum class StreamWireEncoding {
    BINARY,
    JSON,
}

/**
 * Connection lifecycle state observed by `HubStatusStore` and UI chrome (Dev Plan §2.4, §7.13).
 */
sealed interface StreamConnectionState {
    data object Disconnected : StreamConnectionState
    data object Connecting : StreamConnectionState
    data class Connected(val bootId: String, val serverTimeMs: Long) : StreamConnectionState
    data class Reconnecting(
        val attempt: Int,
        val disconnectedSinceMs: Long,
        val retryInSeconds: Int,
    ) : StreamConnectionState
    data object Revoked : StreamConnectionState
}

/**
 * Jittered exponential back-off bounded strictly to `1 s .. 30 s` with ±20% jitter (Master Plan C27).
 */
data class BackoffPolicy(
    val baseMs: Long = 1_000L,
    val maxMs: Long = 30_000L,
    val jitterFraction: Double = 0.2,
) {
    fun delayMs(attempt: Int, unitRandom: Double = Random.nextDouble()): Long {
        val clampedAttempt = attempt.coerceIn(0, 20)
        val exp = min(maxMs.toDouble(), baseMs.toDouble() * 2.0.pow(clampedAttempt.toDouble()))
        val clampedRand = unitRandom.coerceIn(0.0, 1.0)
        val offset = (clampedRand * 2.0 - 1.0) * jitterFraction.coerceIn(0.0, 0.5) * exp
        return (exp + offset).toLong().coerceIn(baseMs, maxMs)
    }
}

sealed interface WebSocketMessage {
    data class Binary(val bytes: ByteArray) : WebSocketMessage {
        override fun equals(other: Any?): Boolean = other is Binary && bytes.contentEquals(other.bytes)
        override fun hashCode(): Int = bytes.contentHashCode()
    }
    data class Text(val text: String) : WebSocketMessage
}

class WebSocketCloseException(
    val code: Int,
    val reason: String,
    cause: Throwable? = null,
) : Exception("WebSocket closed ($code): $reason", cause)

interface WebSocketConnection {
    suspend fun send(message: WebSocketMessage)
    suspend fun receive(): WebSocketMessage
    suspend fun close(code: Int = 1000, reason: String = "normal")
}

interface WebSocketTransport {
    suspend fun connect(url: String, subprotocol: String): WebSocketConnection
}

/**
 * Production OkHttp WebSocket transport negotiating `Sec-WebSocket-Protocol: guildhall.v1`.
 */
class OkHttpWebSocketTransport(
    private val okHttpClient: OkHttpClient = GuildOkHttpFactory.create(),
) : WebSocketTransport {
    override suspend fun connect(url: String, subprotocol: String): WebSocketConnection {
        val opened = CompletableDeferred<OkHttpWebSocketConnection>()
        val incoming = Channel<Result<WebSocketMessage>>(capacity = Channel.BUFFERED)

        val request = Request.Builder()
            .url(url)
            .header("Sec-WebSocket-Protocol", subprotocol)
            .build()

        val listener = object : WebSocketListener() {
            override fun onOpen(webSocket: WebSocket, response: Response) {
                opened.complete(OkHttpWebSocketConnection(webSocket, incoming))
            }

            override fun onMessage(webSocket: WebSocket, bytes: ByteString) {
                incoming.trySend(Result.success(WebSocketMessage.Binary(bytes.toByteArray())))
            }

            override fun onMessage(webSocket: WebSocket, text: String) {
                incoming.trySend(Result.success(WebSocketMessage.Text(text)))
            }

            override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                webSocket.close(code, reason)
                incoming.trySend(Result.failure(WebSocketCloseException(code, reason)))
                incoming.close()
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                incoming.trySend(Result.failure(WebSocketCloseException(code, reason)))
                incoming.close()
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                val err = WebSocketCloseException(1006, t.message ?: "transport_failure", t)
                if (!opened.isCompleted) {
                    opened.completeExceptionally(err)
                }
                incoming.trySend(Result.failure(err))
                incoming.close()
            }
        }

        okHttpClient.newWebSocket(request, listener)
        return opened.await()
    }
}

private class OkHttpWebSocketConnection(
    private val webSocket: WebSocket,
    private val incoming: Channel<Result<WebSocketMessage>>,
) : WebSocketConnection {
    override suspend fun send(message: WebSocketMessage) {
        val ok = when (message) {
            is WebSocketMessage.Binary -> webSocket.send(message.bytes.toByteString())
            is WebSocketMessage.Text -> webSocket.send(message.text)
        }
        if (!ok) {
            throw WebSocketCloseException(1006, "send_failed")
        }
    }

    override suspend fun receive(): WebSocketMessage {
        val result = incoming.receive()
        return result.getOrThrow()
    }

    override suspend fun close(code: Int, reason: String) {
        webSocket.close(code, reason)
        incoming.close()
    }
}

data class StreamClientConfig(
    val streamUrl: String,
    val subprotocol: String = "guildhall.v1",
    val encoding: StreamWireEncoding = StreamWireEncoding.BINARY,
    val appVersion: String = "0.1.0",
    val protocolVersion: Int = 1,
    val language: String = "en",
    val pingIntervalMs: Long = 25_000L,
    val backoff: BackoffPolicy = BackoffPolicy(),
    val gapSnapshotThresholdCount: Int = 3,
    val gapSnapshotWindowMs: Long = 60_000L,
) {
    companion object {
        fun streamUrlFromHub(hubBaseUrl: String): String {
            val trimmed = hubBaseUrl.trim().trimEnd('/')
            val wsUrl = when {
                trimmed.startsWith("https://") -> "wss://" + trimmed.removePrefix("https://")
                trimmed.startsWith("http://") -> "ws://" + trimmed.removePrefix("http://")
                trimmed.startsWith("wss://") || trimmed.startsWith("ws://") -> trimmed
                else -> "wss://$trimmed"
            }
            return if (wsUrl.endsWith("/stream")) wsUrl else "$wsUrl/stream"
        }
    }
}

data class StreamCredentials(
    val accessToken: String,
    val deviceId: String,
)

/**
 * Single WebSocket `/stream` client per device (Master Plan C27, CR1, CR2; Dev Plan §2.4):
 * - `Hello` / `Welcome` handshake updating [ServerOffsetClock]
 * - Per-topic `lastGoodSeq`, gap detection -> re-subscribe from `lastGoodSeq`, 3 gaps in 60s -> `from_seq = 0`
 * - `Resync` -> re-subscribe with `from_seq = 0`
 * - Close code `4003` -> device revoked (stops reconnecting permanently)
 * - 25 s `Ping`/`Pong` keepalive & jittered exponential backoff (`1 s .. 30 s`)
 */
class StreamClient(
    private val config: StreamClientConfig,
    private val transport: WebSocketTransport = OkHttpWebSocketTransport(),
    private val clock: ServerOffsetClock = ServerOffsetClock(SystemGuildClock),
    private val scope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.IO),
    private val credentialsProvider: suspend () -> StreamCredentials?,
    private val onFrame: suspend (ServerFrame) -> Unit = {},
    private val onDeviceRevoked: (suspend () -> Unit)? = null,
) {
    private val mutex = Mutex()
    private val _connectionState = MutableStateFlow<StreamConnectionState>(StreamConnectionState.Disconnected)
    val connectionState: StateFlow<StreamConnectionState> = _connectionState.asStateFlow()

    private val _lastWelcome = MutableStateFlow<Welcome?>(null)
    val lastWelcome: StateFlow<Welcome?> = _lastWelcome.asStateFlow()

    private var connection: WebSocketConnection? = null
    private var runJob: Job? = null
    private var pingJob: Job? = null
    private var stopped = true

    private val subscriptions = linkedMapOf<String, Long>() // topic -> lastGoodSeq
    private val awaitingResync = mutableSetOf<String>()
    private val recentGapTimestamps = mutableMapOf<String, MutableList<Long>>()
    private var nextPingNonce: Long = 1L
    private var lastPongNonce: String = ""

    suspend fun lastGoodSeq(topic: String): Long? = mutex.withLock { subscriptions[topic] }
    suspend fun lastReceivedPongNonce(): String = mutex.withLock { lastPongNonce }

    suspend fun start() {
        mutex.withLock {
            if (runJob?.isActive == true) return
            stopped = false
            runJob = scope.launch { runLoop() }
        }
    }

    suspend fun stop() {
        val connToClose: WebSocketConnection?
        val jobsToCancel: List<Job?>
        mutex.withLock {
            stopped = true
            jobsToCancel = listOf(pingJob, runJob)
            pingJob = null
            runJob = null
            connToClose = connection
            connection = null
        }
        jobsToCancel.forEach { it?.cancel() }
        if (connToClose != null) {
            runCatching { connToClose.close(1000, "client_stop") }
        }
        if (_connectionState.value !is StreamConnectionState.Revoked) {
            _connectionState.value = StreamConnectionState.Disconnected
        }
    }

    suspend fun subscribe(topic: String, fromSeq: Long = 0L) {
        val conn = mutex.withLock {
            subscriptions[topic] = fromSeq
            awaitingResync.remove(topic)
            connection
        }
        if (conn != null) {
            sendSubscribe(conn, topic, fromSeq)
        }
    }

    suspend fun unsubscribe(topic: String) {
        val conn = mutex.withLock {
            subscriptions.remove(topic)
            awaitingResync.remove(topic)
            recentGapTimestamps.remove(topic)
            connection
        }
        if (conn != null) {
            val frame = ClientFrame.newBuilder()
                .setUnsubscribe(Unsubscribe.newBuilder().setTopic(topic).build())
                .build()
            sendClientFrame(conn, frame)
        }
    }

    suspend fun sendPingNow() {
        val (conn, nonce) = mutex.withLock {
            val n = (nextPingNonce++).toString()
            connection to n
        }
        if (conn != null) {
            val frame = ClientFrame.newBuilder()
                .setPing(Ping.newBuilder().setNonce(nonce).build())
                .build()
            sendClientFrame(conn, frame)
        }
    }

    suspend fun sendPresence(threadId: String, state: PresenceState) {
        val conn = mutex.withLock { connection } ?: return
        val frame = ClientFrame.newBuilder()
            .setPresence(Presence.newBuilder().setThreadId(threadId).setState(state).build())
            .build()
        sendClientFrame(conn, frame)
    }

    suspend fun sendTyping(threadId: String) {
        val conn = mutex.withLock { connection } ?: return
        val frame = ClientFrame.newBuilder()
            .setTyping(Typing.newBuilder().setThreadId(threadId).build())
            .build()
        sendClientFrame(conn, frame)
    }

    suspend fun sendActivityPing(focused: Boolean, hadInputLast5Min: Boolean) {
        val conn = mutex.withLock { connection } ?: return
        val frame = ClientFrame.newBuilder()
            .setActivityPing(
                ActivityPing.newBuilder()
                    .setFocused(focused)
                    .setHadInputLast5Min(hadInputLast5Min)
                    .build(),
            )
            .build()
        sendClientFrame(conn, frame)
    }

    private suspend fun runLoop() {
        var attempt = 0
        var disconnectedSinceMs: Long? = null

        while (scope.isActive) {
            if (mutex.withLock { stopped }) return

            val creds = credentialsProvider()
            if (creds == null || creds.accessToken.isEmpty()) {
                val since = disconnectedSinceMs ?: clock.nowMs().also { disconnectedSinceMs = it }
                val waitMs = config.backoff.delayMs(attempt)
                _connectionState.value = StreamConnectionState.Reconnecting(
                    attempt = attempt + 1,
                    disconnectedSinceMs = since,
                    retryInSeconds = ((waitMs + 999L) / 1000L).toInt(),
                )
                attempt++
                delay(waitMs)
                continue
            }

            _connectionState.value = if (attempt == 0) {
                StreamConnectionState.Connecting
            } else {
                val since = disconnectedSinceMs ?: clock.nowMs().also { disconnectedSinceMs = it }
                StreamConnectionState.Reconnecting(attempt = attempt, disconnectedSinceMs = since, retryInSeconds = 0)
            }

            var activeConn: WebSocketConnection? = null
            try {
                val conn = transport.connect(config.streamUrl, config.subprotocol)
                activeConn = conn
                mutex.withLock { connection = conn }

                // 1. Send Hello frame first.
                val hello = ClientFrame.newBuilder()
                    .setHello(
                        Hello.newBuilder()
                            .setAccessToken(creds.accessToken)
                            .setDeviceId(creds.deviceId)
                            .setAppVersion(config.appVersion)
                            .setProtocolVersion(config.protocolVersion)
                            .setLanguage(config.language)
                            .build(),
                    )
                    .build()
                sendClientFrame(conn, hello)

                // 2. Receive Welcome (or Error).
                val firstFrame = decodeMessage(conn.receive())
                when (firstFrame.frameCase) {
                    ServerFrame.FrameCase.WELCOME -> {
                        val w = firstFrame.welcome
                        if (w.serverTime > 0L) {
                            clock.update(w.serverTime)
                        }
                        _lastWelcome.value = w
                        attempt = 0
                        disconnectedSinceMs = null
                        _connectionState.value = StreamConnectionState.Connected(
                            bootId = w.bootId,
                            serverTimeMs = w.serverTime,
                        )
                        onFrame(firstFrame)
                    }
                    ServerFrame.FrameCase.ERROR -> {
                        onFrame(firstFrame)
                        if (firstFrame.error.reason == "device_revoked") {
                            handleRevoked(conn)
                            return
                        }
                        throw WebSocketCloseException(4001, firstFrame.error.reason)
                    }
                    else -> {
                        throw WebSocketCloseException(4002, "expected_welcome")
                    }
                }

                // 3. Re-subscribe every active topic from its lastGoodSeq.
                val subsSnapshot = mutex.withLock { subscriptions.toMap() }
                for ((topic, seq) in subsSnapshot) {
                    sendSubscribe(conn, topic, seq)
                }

                // 4. Start periodic Ping keepalive.
                val ping = scope.launch {
                    while (isActive) {
                        delay(config.pingIntervalMs)
                        runCatching { sendPingNow() }
                    }
                }
                mutex.withLock { pingJob = ping }

                // 5. Read frames until disconnect or cancellation.
                while (scope.isActive && !mutex.withLock { stopped }) {
                    val frame = decodeMessage(conn.receive())
                    handleIncomingFrame(conn, frame)
                }
            } catch (ce: CancellationException) {
                throw ce
            } catch (closeEx: WebSocketCloseException) {
                if (closeEx.code == CLOSE_CODE_DEVICE_REVOKED) {
                    handleRevoked(activeConn)
                    return
                }
                cleanupConnection(activeConn)
                if (mutex.withLock { stopped }) return
                val since = disconnectedSinceMs ?: clock.nowMs().also { disconnectedSinceMs = it }
                val waitMs = config.backoff.delayMs(attempt)
                _connectionState.value = StreamConnectionState.Reconnecting(
                    attempt = attempt + 1,
                    disconnectedSinceMs = since,
                    retryInSeconds = ((waitMs + 999L) / 1000L).toInt(),
                )
                attempt++
                delay(waitMs)
            } catch (_: Throwable) {
                cleanupConnection(activeConn)
                if (mutex.withLock { stopped }) return
                val since = disconnectedSinceMs ?: clock.nowMs().also { disconnectedSinceMs = it }
                val waitMs = config.backoff.delayMs(attempt)
                _connectionState.value = StreamConnectionState.Reconnecting(
                    attempt = attempt + 1,
                    disconnectedSinceMs = since,
                    retryInSeconds = ((waitMs + 999L) / 1000L).toInt(),
                )
                attempt++
                delay(waitMs)
            }
        }
    }

    private suspend fun handleIncomingFrame(conn: WebSocketConnection, frame: ServerFrame) {
        when (frame.frameCase) {
            ServerFrame.FrameCase.PONG -> {
                mutex.withLock { lastPongNonce = frame.pong.nonce }
                onFrame(frame)
            }
            ServerFrame.FrameCase.SNAPSHOT -> {
                val snap = frame.snapshot
                mutex.withLock {
                    subscriptions[snap.topic] = snap.seq
                    awaitingResync.remove(snap.topic)
                }
                onFrame(frame)
            }
            ServerFrame.FrameCase.RESYNC -> {
                val resync = frame.resync
                mutex.withLock {
                    awaitingResync.add(resync.topic)
                    subscriptions[resync.topic] = 0L
                }
                onFrame(frame)
                sendSubscribe(conn, resync.topic, 0L)
            }
            ServerFrame.FrameCase.EVENT -> {
                processSingleEvent(conn, frame.event, frame)
            }
            ServerFrame.FrameCase.BATCH -> {
                val accepted = mutableListOf<Event>()
                var gapResubscribe: Pair<String, Long>? = null
                for (ev in frame.batch.eventsList) {
                    when (val decision = evaluateEventSeq(ev)) {
                        EventSeqDecision.ACCEPT -> accepted.add(ev)
                        EventSeqDecision.DUPLICATE_OR_AWAITING -> Unit
                        is EventSeqDecision.GAP -> {
                            gapResubscribe = decision.topic to decision.fromSeq
                            break
                        }
                    }
                }
                if (accepted.isNotEmpty()) {
                    val forward = ServerFrame.newBuilder()
                        .setBatch(Batch.newBuilder().addAllEvents(accepted).build())
                        .build()
                    onFrame(forward)
                }
                if (gapResubscribe != null) {
                    sendSubscribe(conn, gapResubscribe.first, gapResubscribe.second)
                }
            }
            ServerFrame.FrameCase.ERROR -> {
                onFrame(frame)
                if (frame.error.reason == "device_revoked") {
                    handleRevoked(conn)
                    throw WebSocketCloseException(CLOSE_CODE_DEVICE_REVOKED, "device_revoked")
                }
            }
            else -> onFrame(frame)
        }
    }

    private sealed interface EventSeqDecision {
        data object ACCEPT : EventSeqDecision
        data object DUPLICATE_OR_AWAITING : EventSeqDecision
        data class GAP(val topic: String, val fromSeq: Long) : EventSeqDecision
    }

    private suspend fun processSingleEvent(
        conn: WebSocketConnection,
        ev: Event,
        originalFrame: ServerFrame,
    ) {
        when (val decision = evaluateEventSeq(ev)) {
            EventSeqDecision.ACCEPT -> onFrame(originalFrame)
            EventSeqDecision.DUPLICATE_OR_AWAITING -> Unit
            is EventSeqDecision.GAP -> sendSubscribe(conn, decision.topic, decision.fromSeq)
        }
    }

    private suspend fun evaluateEventSeq(ev: Event): EventSeqDecision = mutex.withLock {
        val topic = ev.topic
        if (topic.isEmpty() || ev.seq <= 0L) return@withLock EventSeqDecision.DUPLICATE_OR_AWAITING
        if (awaitingResync.contains(topic)) return@withLock EventSeqDecision.DUPLICATE_OR_AWAITING

        val lastSeq = subscriptions[topic] ?: 0L
        if (ev.seq <= lastSeq) return@withLock EventSeqDecision.DUPLICATE_OR_AWAITING
        if (ev.seq > lastSeq + 1L) {
            val now = clock.nowMs()
            val window = recentGapTimestamps.getOrPut(topic) { mutableListOf() }
            window.removeAll { now - it > config.gapSnapshotWindowMs }
            window.add(now)
            val fromSeq = if (window.size >= config.gapSnapshotThresholdCount) {
                window.clear()
                awaitingResync.add(topic)
                subscriptions[topic] = 0L
                0L
            } else {
                lastSeq
            }
            return@withLock EventSeqDecision.GAP(topic, fromSeq)
        }
        subscriptions[topic] = ev.seq
        EventSeqDecision.ACCEPT
    }

    private suspend fun handleRevoked(conn: WebSocketConnection?) {
        cleanupConnection(conn)
        mutex.withLock { stopped = true }
        _connectionState.value = StreamConnectionState.Revoked
        onDeviceRevoked?.invoke()
    }

    private suspend fun cleanupConnection(conn: WebSocketConnection?) {
        val pJob = mutex.withLock {
            val p = pingJob
            pingJob = null
            if (connection === conn) connection = null
            p
        }
        pJob?.cancel()
        if (conn != null) {
            runCatching { conn.close(1000, "reconnect") }
        }
    }

    private suspend fun sendSubscribe(conn: WebSocketConnection, topic: String, fromSeq: Long) {
        val frame = ClientFrame.newBuilder()
            .setSubscribe(Subscribe.newBuilder().setTopic(topic).setFromSeq(fromSeq).build())
            .build()
        runCatching { sendClientFrame(conn, frame) }
    }

    private suspend fun sendClientFrame(conn: WebSocketConnection, frame: ClientFrame) {
        when (config.encoding) {
            StreamWireEncoding.BINARY -> conn.send(WebSocketMessage.Binary(frame.toByteArray()))
            StreamWireEncoding.JSON -> conn.send(WebSocketMessage.Text(encodeClientFrameJson(frame)))
        }
    }

    private fun decodeMessage(msg: WebSocketMessage): ServerFrame = when (msg) {
        is WebSocketMessage.Binary -> ServerFrame.parseFrom(msg.bytes)
        is WebSocketMessage.Text -> ProtoJsonFrameDecoder.decodeServerFrame(msg.text)
    }

    private fun encodeClientFrameJson(frame: ClientFrame): String = when (frame.frameCase) {
        ClientFrame.FrameCase.HELLO -> {
            val h = frame.hello
            """{"hello":{"accessToken":${jsonStr(h.accessToken)},"deviceId":${jsonStr(h.deviceId)},"appVersion":${jsonStr(h.appVersion)},"protocolVersion":${h.protocolVersion},"language":${jsonStr(h.language)}}}"""
        }
        ClientFrame.FrameCase.SUBSCRIBE -> {
            val s = frame.subscribe
            """{"subscribe":{"topic":${jsonStr(s.topic)},"fromSeq":"${s.fromSeq}"}}"""
        }
        ClientFrame.FrameCase.UNSUBSCRIBE -> {
            """{"unsubscribe":{"topic":${jsonStr(frame.unsubscribe.topic)}}}"""
        }
        ClientFrame.FrameCase.PING -> {
            """{"ping":{"nonce":${jsonStr(frame.ping.nonce)}}}"""
        }
        else -> "{}"
    }

    private fun jsonStr(s: String): String = buildString {
        append('"')
        for (ch in s) {
            when (ch) {
                '"' -> append("\\\"")
                '\\' -> append("\\\\")
                '\n' -> append("\\n")
                '\r' -> append("\\r")
                '\t' -> append("\\t")
                else -> append(ch)
            }
        }
        append('"')
    }

    companion object {
        const val CLOSE_CODE_DEVICE_REVOKED = 4003
        const val CLOSE_CODE_BAD_SUBPROTOCOL = 4009
    }
}
