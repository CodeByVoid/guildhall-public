package com.guildhall.android

import android.app.Application
import android.content.res.Configuration
import com.guildhall.core.data.db.GuildCacheDatabase
import com.guildhall.core.data.diagnostics.CrashFileStore
import com.guildhall.core.data.diagnostics.CrashReporter
import com.guildhall.core.data.diagnostics.CrashReportingPolicy
import com.guildhall.core.data.diagnostics.OkHttpCrashTransport
import com.guildhall.core.data.outbox.OutboxManager
import com.guildhall.core.data.outbox.OutboxRetryWorker
import com.guildhall.core.data.outbox.RoomOutboxStore
import com.guildhall.core.net.AndroidKeystoreSessionStore
import com.guildhall.core.net.ForegroundSocketController
import com.guildhall.core.net.GuildOkHttpFactory
import com.guildhall.core.net.GuildRpcClient
import com.guildhall.core.net.OkHttpWebSocketTransport
import com.guildhall.core.net.SingleFlightTokenManager
import com.guildhall.core.net.StreamClient
import com.guildhall.core.net.StreamClientConfig
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.core.net.StreamCredentials
import com.guildhall.core.model.StreamTopic
import com.guildhall.v1.MessageMode
import com.guildhall.v1.SendMessageRequest
import com.guildhall.v1.ServerFrame
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.launch
import okhttp3.OkHttpClient
import java.io.File

/**
 * Application entry point wiring core Android infrastructure (Master Plan C31, Dev Plan §10.2, §10.7, WP-210):
 * - Room cache + FIFO offline outbox (`cache.db`)
 * - WorkManager hourly outbox retry (`OutboxRetryWorker`)
 * - V6 allowlisted crash capture (`CrashReporter`, default ON, strict member & admin opt-out gates)
 * - Foreground-only stream WebSocket closing 30 s after background (`ForegroundSocketController`)
 */
class GuildHallApplication : Application() {

    val appScope: CoroutineScope = CoroutineScope(SupervisorJob() + Dispatchers.Default)

    lateinit var okHttpClient: OkHttpClient
        private set

    lateinit var cacheDatabase: GuildCacheDatabase
        private set

    lateinit var outboxManager: OutboxManager
        private set

    lateinit var crashReporter: CrashReporter
        private set

    lateinit var sessionStore: AndroidKeystoreSessionStore
        private set

    lateinit var foregroundSocketController: ForegroundSocketController
        private set

    @Volatile
    private var activeStreamClient: StreamClient? = null

    @Volatile
    private var activeRpcClient: GuildRpcClient? = null

    @Volatile
    private var activeAccessToken: String? = null

    override fun onCreate() {
        super.onCreate()
        okHttpClient = GuildOkHttpFactory.create()
        cacheDatabase = GuildCacheDatabase.create(this)
        outboxManager = OutboxManager(RoomOutboxStore(cacheDatabase.outboxDao()))
        sessionStore = AndroidKeystoreSessionStore(this)

        val crashDir = File(filesDir, "crashes")
        crashReporter = CrashReporter(
            fileStore = CrashFileStore(crashDir),
            transport = OkHttpCrashTransport(
                hubBaseUrl = DEFAULT_HUB_URL,
                okHttpClient = okHttpClient,
            ),
            appVersion = BuildConfig.VERSION_NAME,
            buildNumber = BuildConfig.VERSION_CODE.toString(),
            deviceClassProvider = {
                val sw = resources.configuration.smallestScreenWidthDp
                if (sw >= 600 || (resources.configuration.screenLayout and Configuration.SCREENLAYOUT_SIZE_MASK) >= Configuration.SCREENLAYOUT_SIZE_LARGE) {
                    "AndroidTablet"
                } else {
                    "AndroidPhone"
                }
            },
            accessTokenProvider = { activeAccessToken },
            initialPolicy = CrashReportingPolicy(
                memberEnabled = true,
                adminEnabled = true,
                noticeAcked = false,
            ),
        )
        crashReporter.installUncaughtExceptionHandler()

        foregroundSocketController = ForegroundSocketController(
            scope = appScope,
            onConnect = { activeStreamClient?.start() },
            onDisconnect = { activeStreamClient?.stop() },
        )
        foregroundSocketController.attachToProcessLifecycle()

        OutboxRetryWorker.flushDelegate = { flushPendingOutbox() }
        runCatching { OutboxRetryWorker.scheduleHourly(this) }
    }

    fun attachLiveSession(
        hubBaseUrl: String,
        tokenManager: SingleFlightTokenManager,
        rpcClient: GuildRpcClient,
        onStreamFrame: (ServerFrame) -> Unit = {},
        onConnectionStateChange: (StreamConnectionState) -> Unit = {},
    ) {
        activeRpcClient = rpcClient
        appScope.launch {
            activeAccessToken = tokenManager.accessToken()
        }
        val stream = StreamClient(
            config = StreamClientConfig(
                streamUrl = StreamClientConfig.streamUrlFromHub(hubBaseUrl),
                appVersion = BuildConfig.VERSION_NAME,
            ),
            transport = OkHttpWebSocketTransport(okHttpClient),
            scope = appScope,
            credentialsProvider = {
                val tok = tokenManager.accessToken()
                activeAccessToken = tok
                if (tok.isNullOrEmpty()) {
                    null
                } else {
                    StreamCredentials(accessToken = tok, deviceId = tokenManager.deviceId())
                }
            },
            onFrame = onStreamFrame,
        )
        appScope.launch {
            stream.connectionState.collect { st -> onConnectionStateChange(st) }
        }
        appScope.launch {
            stream.subscribe(StreamTopic.ME, fromSeq = 0L)
            stream.subscribe(StreamTopic.BUILDQ, fromSeq = 0L)
            stream.subscribe(StreamTopic.HUB, fromSeq = 0L)
        }
        activeStreamClient = stream
        foregroundSocketController.enable()
    }

    fun subscribeTopic(topic: String) {
        val stream = activeStreamClient ?: return
        appScope.launch { stream.subscribe(topic, fromSeq = 0L) }
    }

    fun detachLiveSession() {
        foregroundSocketController.disable()
        val stream = activeStreamClient
        activeStreamClient = null
        activeRpcClient = null
        activeAccessToken = null
        if (stream != null) {
            appScope.launch { stream.stop() }
        }
    }

    private suspend fun flushPendingOutbox() = outboxManager.flushFifo { pending ->
        val client = activeRpcClient ?: error("Not signed in")
        val mode = runCatching { MessageMode.valueOf(pending.mode) }.getOrDefault(MessageMode.MESSAGE_MODE_QUEUE)
        val req = SendMessageRequest.newBuilder()
            .setThread(pending.threadId)
            .setClientMsgId(pending.clientMsgId)
            .setMode(mode)
            .setText(pending.text)
            .build()
        client.sendMessage(req)
    }

    companion object {
        const val DEFAULT_HUB_URL = "https://guildhall.tailnet.ts.net"
    }
}
