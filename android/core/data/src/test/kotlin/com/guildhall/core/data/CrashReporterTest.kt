package com.guildhall.core.data

import com.guildhall.core.data.diagnostics.CrashFileStore
import com.guildhall.core.data.diagnostics.CrashReportPayload
import com.guildhall.core.data.diagnostics.CrashReporter
import com.guildhall.core.data.diagnostics.CrashReportingPolicy
import com.guildhall.core.data.diagnostics.OkHttpCrashTransport
import com.guildhall.core.model.ManualGuildClock
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.long
import mockwebserver3.MockResponse
import mockwebserver3.MockWebServer
import okhttp3.OkHttpClient
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Rule
import org.junit.Test
import org.junit.rules.TemporaryFolder

/**
 * Verifies V6 crash capture contract (Master Plan C27/C31, Dev Plan §7.17, §10.13, ADR 0280, WP-210):
 * - On by default (`memberEnabled = true`, `adminEnabled = true`).
 * - Sends ONLY the 8 allowlisted fields to `POST /crash`:
 *   `app_version`, `build`, `platform` ("android"), `os_version`, `device_class`, `stack_trace`,
 *   `error_code`, `time`.
 * - NEVER sends message text, prompts, exception message text, file contents, tokens, or credentials.
 * - When EITHER member opt-out OR admin master switch is OFF:
 *   discards on-device, deletes local crash files, and sends ZERO HTTP requests!
 */
class CrashReporterTest {

    @get:Rule
    val tempFolder = TemporaryFolder()

    private lateinit var server: MockWebServer
    private lateinit var client: OkHttpClient
    private val json = Json { ignoreUnknownKeys = false }

    private val allowedKeys = setOf(
        "app_version",
        "build",
        "platform",
        "os_version",
        "device_class",
        "stack_trace",
        "error_code",
        "time",
    )

    @Before
    fun setUp() {
        server = MockWebServer()
        server.start()
        client = OkHttpClient()
    }

    @After
    fun tearDown() {
        server.close()
    }

    private fun newReporter(
        policy: CrashReportingPolicy = CrashReportingPolicy(),
        clock: ManualGuildClock = ManualGuildClock(1_736_000_000_000L),
    ): Pair<CrashReporter, CrashFileStore> {
        val dir = tempFolder.newFolder()
        val store = CrashFileStore(dir, clock = clock)
        val transport = OkHttpCrashTransport(server.url("/").toString(), client)
        val reporter = CrashReporter(
            fileStore = store,
            transport = transport,
            appVersion = "0.1.0",
            buildNumber = "42",
            osVersionProvider = { "Android 16 (API 36)" },
            deviceClassProvider = { "AndroidPhone" },
            accessTokenProvider = { "tok_test_session_secret" },
            clock = clock,
            initialPolicy = policy,
        )
        return reporter to store
    }

    @Test
    fun defaultOnSendsStrictAllowlistedPayloadToPostCrashAndDeletesLocalFile() {
        server.enqueue(MockResponse(code = 201, body = """{"id":"err_01","accepted":true}"""))
        val (reporter, store) = newReporter()

        // Default policy MUST be ON (Dev Plan §7.17).
        assertTrue(reporter.policy.value.memberEnabled)
        assertTrue(reporter.policy.value.adminEnabled)
        assertTrue(reporter.policy.value.captureAllowed)
        assertTrue(reporter.policy.value.uploadAllowed)

        // Exception message intentionally contains sensitive user prompt, token, and file content.
        val sensitiveException = IllegalStateException(
            "User prompt: fix payroll bug; Bearer sk-secret-token-1234567890; file=/etc/passwd",
        )
        val captured = reporter.captureThrowable(sensitiveException)
        assertTrue(captured)
        assertEquals(1, store.listFiles().size)

        val uploaded = reporter.flushPending()
        assertEquals(1, uploaded)
        assertEquals(1, server.requestCount)
        assertEquals("Local crash file must be deleted after upload", 0, store.listFiles().size)

        val req = server.takeRequest()
        assertEquals("POST", req.method)
        assertEquals("/crash", req.target)
        assertEquals("Bearer tok_test_session_secret", req.headers["Authorization"])
        assertEquals("android", req.headers["x-client-kind"])

        val rawBody = req.body!!.utf8()
        val parsed = json.parseToJsonElement(rawBody).jsonObject

        // Strict 8-field allowlist check — zero extra keys permitted.
        assertEquals(allowedKeys, parsed.keys)
        assertEquals("0.1.0", parsed["app_version"]!!.jsonPrimitive.content)
        assertEquals("42", parsed["build"]!!.jsonPrimitive.content)
        assertEquals(CrashReportPayload.PLATFORM_ANDROID, parsed["platform"]!!.jsonPrimitive.content)
        assertEquals("Android 16 (API 36)", parsed["os_version"]!!.jsonPrimitive.content)
        assertEquals("AndroidPhone", parsed["device_class"]!!.jsonPrimitive.content)
        assertEquals("IllegalStateException", parsed["error_code"]!!.jsonPrimitive.content)
        assertEquals(1_736_000_000_000L, parsed["time"]!!.jsonPrimitive.long)

        // Stack trace contains exception class & frames, NEVER exception message / prompt / secrets.
        val stack = parsed["stack_trace"]!!.jsonPrimitive.content
        assertTrue(stack.contains("java.lang.IllegalStateException"))
        assertTrue(stack.contains("CrashReporterTest"))
        assertFalse(rawBody.contains("payroll"))
        assertFalse(rawBody.contains("sk-secret-token"))
        assertFalse(rawBody.contains("/etc/passwd"))
        assertFalse(rawBody.contains("tok_test_session_secret"))
    }

    @Test
    fun memberOptOutDiscardsOnDeviceDeletesFilesAndSendsZeroHttpRequests() {
        val (reporter, store) = newReporter()

        // Seed an existing crash file while enabled, then turn member opt-out OFF.
        assertTrue(reporter.capture("NullPointerException", "at com.guildhall.App.run(App.kt:12)"))
        assertEquals(1, store.listFiles().size)

        reporter.updatePolicy(CrashReportingPolicy(memberEnabled = false, adminEnabled = true))
        assertEquals("Turning member switch off must immediately wipe local crash files", 0, store.listFiles().size)

        // Subsequent capture must discard on-device and never persist.
        val captured = reporter.captureThrowable(RuntimeException("boom"))
        assertFalse(captured)
        assertEquals(1, reporter.discardedCount)
        assertEquals(0, store.listFiles().size)

        // Flush must send ZERO HTTP requests.
        val uploaded = reporter.flushPending()
        assertEquals(0, uploaded)
        assertEquals(0, server.requestCount)
    }

    @Test
    fun adminMasterSwitchOffDiscardsOnDeviceDeletesFilesAndSendsZeroHttpRequests() {
        val (reporter, store) = newReporter()

        // Seed an existing crash file while enabled, then turn admin master switch OFF.
        assertTrue(reporter.capture("IllegalArgumentException", "at com.guildhall.App.init(App.kt:20)"))
        assertEquals(1, store.listFiles().size)

        reporter.updatePolicy(CrashReportingPolicy(memberEnabled = true, adminEnabled = false))
        assertEquals("Turning admin master switch off must immediately wipe local crash files", 0, store.listFiles().size)

        val captured = reporter.captureThrowable(IllegalArgumentException("bad input"))
        assertFalse(captured)
        assertEquals(1, reporter.discardedCount)
        assertEquals(0, store.listFiles().size)

        val uploaded = reporter.flushPending()
        assertEquals(0, uploaded)
        assertEquals(0, server.requestCount)
    }

    @Test
    fun preAckLaunchQueuesLocallyWithoutUploadingUntilPrivacyNoticeAcked() {
        server.enqueue(MockResponse(code = 201, body = "{}"))
        val (reporter, store) = newReporter(
            policy = CrashReportingPolicy(memberEnabled = true, adminEnabled = true, noticeAcked = false),
        )

        assertTrue(reporter.capture("StartupCrash", "at com.guildhall.Main.onCreate(Main.kt:9)"))
        assertEquals(1, store.listFiles().size)

        // Before privacy notice ack, zero requests leave.
        assertEquals(0, reporter.flushPending())
        assertEquals(0, server.requestCount)
        assertEquals(1, store.listFiles().size)

        // Once privacy notice is acknowledged, flush uploads it.
        reporter.updatePolicy(CrashReportingPolicy(memberEnabled = true, adminEnabled = true, noticeAcked = true))
        assertEquals(1, reporter.flushPending())
        assertEquals(1, server.requestCount)
        assertEquals(0, store.listFiles().size)
    }

    @Test
    fun server412CrashReportsOffWipesLocalQueueAndUpdatesAdminFlag() {
        server.enqueue(MockResponse(code = 412, body = """{"error":"crash_reports_off"}"""))
        val (reporter, store) = newReporter()

        assertTrue(reporter.capture("CrashOne", "at com.guildhall.A.f(A.kt:1)"))
        assertTrue(reporter.capture("CrashTwo", "at com.guildhall.B.f(B.kt:2)"))
        assertEquals(2, store.listFiles().size)

        val uploaded = reporter.flushPending()
        assertEquals(0, uploaded)
        assertEquals(1, server.requestCount)
        assertEquals(0, store.listFiles().size)
        assertFalse(reporter.policy.value.adminEnabled)
    }

    @Test
    fun rawStackTraceRedactsTokensAndSecrets() {
        server.enqueue(MockResponse(code = 201, body = "{}"))
        val (reporter, _) = newReporter()

        reporter.capture(
            errorCode = "NetworkCrash",
            rawStackTrace = "at Net.call(Net.kt:44) Authorization: Bearer abc.def.ghi?token=secret123 sk-1234567890abcdef",
        )
        assertEquals(1, reporter.flushPending())

        val rawBody = server.takeRequest().body!!.utf8()
        assertFalse(rawBody.contains("abc.def.ghi"))
        assertFalse(rawBody.contains("secret123"))
        assertFalse(rawBody.contains("sk-1234567890abcdef"))
        assertTrue(rawBody.contains("[redacted]"))
    }
}
