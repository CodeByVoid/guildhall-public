package com.guildhall.core.data.diagnostics

import android.app.ActivityManager
import android.app.ApplicationExitInfo
import android.content.Context
import android.os.Build
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.SystemGuildClock
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody.Companion.toRequestBody
import java.io.File
import java.util.concurrent.atomic.AtomicInteger

/**
 * Effective V6 crash reporting policy (Dev Plan §7.17, §10.13, Master Plan C27, R39, WP-186):
 * - On by default (`memberEnabled = true`, `adminEnabled = true`).
 * - Uploading requires `memberEnabled && adminEnabled && noticeAcked`.
 * - Capturing/persisting requires `memberEnabled && adminEnabled`; if EITHER switch is off, payloads
 *   are discarded immediately on-device, local crash files are deleted, and ZERO HTTP requests leave.
 */
data class CrashReportingPolicy(
    val memberEnabled: Boolean = true,
    val adminEnabled: Boolean = true,
    val noticeAcked: Boolean = true,
    val retentionDays: Int = 90,
) {
    val captureAllowed: Boolean
        get() = memberEnabled && adminEnabled

    val uploadAllowed: Boolean
        get() = memberEnabled && adminEnabled && noticeAcked
}

/**
 * Strict allowlist crash payload matching ADR 0280 `POST /crash` and WP-203/WP-210 step 5:
 * ONLY these 8 fields are EVER serialized:
 * `app_version`, `build`, `platform` ("android"), `os_version`, `device_class`, `stack_trace`,
 * `error_code`, `time`.
 *
 * NEVER contains message text, prompts, file contents, tokens, credentials, exception message
 * strings, URLs with query strings, or `member_id` (hub derives member_id from session).
 */
@Serializable
data class CrashReportPayload(
    @SerialName("app_version") val appVersion: String,
    @SerialName("build") val build: String,
    @SerialName("platform") val platform: String = PLATFORM_ANDROID,
    @SerialName("os_version") val osVersion: String,
    @SerialName("device_class") val deviceClass: String,
    @SerialName("stack_trace") val stackTrace: String,
    @SerialName("error_code") val errorCode: String,
    @SerialName("time") val time: Long,
) {
    companion object {
        const val PLATFORM_ANDROID = "android"
        const val MAX_BODY_BYTES = 256 * 1024 // ADR 0280 hard 256 KiB cap
    }
}

/**
 * Sanitizes exception traces so ONLY exception type names and stack frames are retained:
 * - Drops `Throwable.message` completely (exception messages can carry user text, C27).
 * - Redacts any Bearer tokens, API keys, or query secrets if present in a raw trace string.
 */
object StackTraceSanitizer {
    private val bearerRegex = Regex("""Bearer\s+[A-Za-z0-9._\-]+""", RegexOption.IGNORE_CASE)
    private val querySecretRegex = Regex("""([?&](?:token|code|secret|key|password)=)[^&\s)]+""", RegexOption.IGNORE_CASE)
    private val keyPrefixRegex = Regex("""\b(?:sk-[A-Za-z0-9_\-]{12,}|ghp_[A-Za-z0-9]{16,}|cli_[A-Za-z0-9]{12,})\b""")

    fun fromThrowable(throwable: Throwable, maxFrames: Int = 40): String {
        val sb = StringBuilder()
        var current: Throwable? = throwable
        var depth = 0
        while (current != null && depth < 4) {
            if (depth > 0) sb.append("\nCaused by: ")
            // Keep ONLY the exception class name — NEVER current.message (may contain user text!).
            sb.append(current::class.java.name)
            val frames = current.stackTrace
            val count = minOf(frames.size, maxFrames)
            for (i in 0 until count) {
                val f = frames[i]
                sb.append("\n\tat ")
                    .append(f.className)
                    .append('.')
                    .append(f.methodName)
                    .append('(')
                    .append(f.fileName ?: "UnknownSource")
                if (f.lineNumber >= 0) {
                    sb.append(':').append(f.lineNumber)
                }
                sb.append(')')
            }
            current = current.cause
            depth++
        }
        return sanitizeRaw(sb.toString())
    }

    fun sanitizeRaw(rawStack: String): String {
        val lines = rawStack.lineSequence().take(60).map { line ->
            line
                .replace(bearerRegex, "Bearer [redacted]")
                .replace(querySecretRegex, "$1[redacted]")
                .replace(keyPrefixRegex, "[redacted]")
        }
        return lines.joinToString("\n").take(16_384)
    }
}

/**
 * On-device local crash file storage (`crashes/`), bounded to 20 files / 7 days (Master Plan C27).
 * Calling [deleteAll] immediately removes every crash file from disk.
 */
class CrashFileStore(
    val directory: File,
    private val maxFiles: Int = 20,
    private val maxAgeMs: Long = 7L * 24L * 60L * 60L * 1000L,
    private val clock: GuildClock = SystemGuildClock,
) {
    private val json = Json { encodeDefaults = true }

    @Synchronized
    fun write(payload: CrashReportPayload): File {
        directory.mkdirs()
        pruneExpiredAndOverflow()
        val file = File(directory, "crash_${payload.time}_${System.nanoTime()}.json")
        val encoded = json.encodeToString(CrashReportPayload.serializer(), payload)
        file.writeText(encoded, Charsets.UTF_8)
        pruneExpiredAndOverflow()
        return file
    }

    @Synchronized
    fun listFiles(): List<File> {
        if (!directory.exists()) return emptyList()
        return directory.listFiles { f -> f.isFile && f.name.endsWith(".json") }
            ?.sortedBy { it.name }
            ?: emptyList()
    }

    @Synchronized
    fun readPayload(file: File): CrashReportPayload? = runCatching {
        json.decodeFromString(CrashReportPayload.serializer(), file.readText(Charsets.UTF_8))
    }.getOrNull()

    @Synchronized
    fun delete(file: File) {
        if (file.exists()) file.delete()
    }

    @Synchronized
    fun deleteAll(): Int {
        val files = listFiles()
        var deleted = 0
        for (f in files) {
            if (f.delete()) deleted++
        }
        return deleted
    }

    private fun pruneExpiredAndOverflow() {
        val files = listFiles()
        val cutoff = clock.nowMs() - maxAgeMs
        val surviving = mutableListOf<File>()
        for (f in files) {
            val payload = readPayload(f)
            if (payload == null || payload.time < cutoff) {
                f.delete()
            } else {
                surviving.add(f)
            }
        }
        if (surviving.size > maxFiles) {
            for (f in surviving.take(surviving.size - maxFiles)) {
                f.delete()
            }
        }
    }
}

sealed interface CrashUploadResult {
    data object Uploaded : CrashUploadResult
    data object RejectedCrashReportsOff : CrashUploadResult
    data class Failed(val reason: String) : CrashUploadResult
}

interface CrashTransport {
    fun postCrashJson(bodyJson: String, accessToken: String?): CrashUploadResult
}

/**
 * Production OkHttp transport posting allowlisted JSON to `POST <hubBaseUrl>/crash` (ADR 0280).
 */
class OkHttpCrashTransport(
    private val hubBaseUrl: String,
    private val okHttpClient: OkHttpClient,
) : CrashTransport {
    private val jsonMediaType = "application/json; charset=utf-8".toMediaType()
    private val endpoint: String = hubBaseUrl.trim().trimEnd('/') + "/crash"

    override fun postCrashJson(bodyJson: String, accessToken: String?): CrashUploadResult {
        val bytes = bodyJson.toByteArray(Charsets.UTF_8)
        if (bytes.size > CrashReportPayload.MAX_BODY_BYTES) {
            return CrashUploadResult.Failed("body_too_large")
        }
        val reqBuilder = Request.Builder()
            .url(endpoint)
            .post(bytes.toRequestBody(jsonMediaType))
            .header("x-client-kind", "android")
        if (!accessToken.isNullOrEmpty()) {
            reqBuilder.header("Authorization", "Bearer $accessToken")
        }
        return runCatching {
            okHttpClient.newCall(reqBuilder.build()).execute().use { resp ->
                when (resp.code) {
                    in 200..299 -> CrashUploadResult.Uploaded
                    412 -> CrashUploadResult.RejectedCrashReportsOff
                    else -> CrashUploadResult.Failed("http_${resp.code}")
                }
            }
        }.getOrElse { err ->
            CrashUploadResult.Failed(err.message ?: err::class.java.simpleName)
        }
    }
}

/**
 * V6 Android Crash Reporter (Dev Plan §7.17, §10.13, Master Plan C27/C31, R39, WP-186, WP-210):
 * - On by default (`memberEnabled = true`, `adminEnabled = true`).
 * - Captures ONLY allowlisted fields: `app_version`, `build`, `platform="android"`, `os_version`,
 *   `device_class`, `stack_trace`, `error_code`, `time`.
 * - When EITHER `memberEnabled` OR `adminEnabled` is false:
 *   discards payload in memory, deletes any local crash files on-device, increments [discardedCount],
 *   and sends ZERO network requests.
 */
class CrashReporter(
    private val fileStore: CrashFileStore,
    private val transport: CrashTransport,
    private val appVersion: String,
    private val buildNumber: String,
    private val osVersionProvider: () -> String = { "Android ${Build.VERSION.RELEASE ?: "unknown"} (API ${Build.VERSION.SDK_INT})" },
    private val deviceClassProvider: () -> String = { "AndroidPhone" },
    private val accessTokenProvider: () -> String? = { null },
    private val clock: GuildClock = SystemGuildClock,
    initialPolicy: CrashReportingPolicy = CrashReportingPolicy(),
) {
    private val json = Json { encodeDefaults = true }
    private val _policy = MutableStateFlow(initialPolicy)
    val policy: StateFlow<CrashReportingPolicy> = _policy.asStateFlow()

    private val _discardedCount = AtomicInteger(0)
    val discardedCount: Int
        get() = _discardedCount.get()

    /**
     * Updates cached crash reporting switches. Turning EITHER switch off immediately wipes all
     * queued crash files on disk (Master Plan C27).
     */
    fun updatePolicy(newPolicy: CrashReportingPolicy) {
        _policy.value = newPolicy
        if (!newPolicy.captureAllowed) {
            fileStore.deleteAll()
        }
    }

    /**
     * Captures a crash from a [Throwable] strictly using allowlisted fields.
     * Returns `true` if persisted locally, `false` if discarded on-device because a switch is off.
     */
    fun captureThrowable(throwable: Throwable): Boolean = capture(
        errorCode = throwable::class.java.simpleName.ifEmpty { "UnhandledException" },
        rawStackTrace = StackTraceSanitizer.fromThrowable(throwable),
    )

    /**
     * Captures a sanitized crash report to local disk if and only if BOTH switches are ON.
     * When EITHER member opt-out OR admin master switch is OFF:
     * discards payload on-device, deletes any local crash files, and returns `false`.
     */
    fun capture(errorCode: String, rawStackTrace: String): Boolean {
        val currentPolicy = _policy.value
        if (!currentPolicy.captureAllowed) {
            _discardedCount.incrementAndGet()
            fileStore.deleteAll()
            return false
        }
        val payload = CrashReportPayload(
            appVersion = appVersion,
            build = buildNumber,
            platform = CrashReportPayload.PLATFORM_ANDROID,
            osVersion = osVersionProvider(),
            deviceClass = deviceClassProvider(),
            stackTrace = StackTraceSanitizer.sanitizeRaw(rawStackTrace),
            errorCode = errorCode.take(128),
            time = clock.nowMs(),
        )
        fileStore.write(payload)
        return true
    }

    /**
     * Uploads pending local crash files to `POST /crash`.
     * When EITHER member opt-out OR admin master switch is OFF:
     * deletes all local crash files and sends ZERO HTTP requests!
     */
    fun flushPending(): Int {
        val currentPolicy = _policy.value
        if (!currentPolicy.captureAllowed) {
            fileStore.deleteAll()
            return 0
        }
        if (!currentPolicy.uploadAllowed) {
            // Privacy notice not yet acknowledged on first launch: keep queued, send 0 requests.
            return 0
        }
        val token = accessTokenProvider()
        var uploaded = 0
        for (file in fileStore.listFiles()) {
            // Re-check policy before every individual upload.
            if (!_policy.value.uploadAllowed) {
                if (!_policy.value.captureAllowed) fileStore.deleteAll()
                break
            }
            val payload = fileStore.readPayload(file)
            if (payload == null) {
                fileStore.delete(file)
                continue
            }
            val bodyJson = json.encodeToString(CrashReportPayload.serializer(), payload)
            when (transport.postCrashJson(bodyJson, token)) {
                CrashUploadResult.Uploaded -> {
                    fileStore.delete(file)
                    uploaded++
                }
                CrashUploadResult.RejectedCrashReportsOff -> {
                    fileStore.deleteAll()
                    _policy.value = _policy.value.copy(adminEnabled = false)
                    break
                }
                is CrashUploadResult.Failed -> {
                    // Leave on disk for next launch / reconnect (bounded to 20 files / 7 days).
                    break
                }
            }
        }
        return uploaded
    }

    /**
     * Installs an uncaught-exception handler that asks the gate first and chains to the previous
     * handler cleanly (Master Plan C31).
     */
    fun installUncaughtExceptionHandler(): Thread.UncaughtExceptionHandler {
        val previous = Thread.getDefaultUncaughtExceptionHandler()
        val handler = Thread.UncaughtExceptionHandler { thread, throwable ->
            runCatching { captureThrowable(throwable) }
            previous?.uncaughtException(thread, throwable)
        }
        Thread.setDefaultUncaughtExceptionHandler(handler)
        return handler
    }

    /**
     * Reads ANR / native crash records from `ApplicationExitInfo` (API 30+) under the same gate
     * (Dev Plan §10.13, Master Plan C31).
     */
    fun collectHistoricalProcessExits(context: Context, lastSeenTimestampMs: Long): Long {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.R) return lastSeenTimestampMs
        if (!_policy.value.captureAllowed) {
            fileStore.deleteAll()
            return lastSeenTimestampMs
        }
        val am = context.getSystemService(Context.ACTIVITY_SERVICE) as? ActivityManager ?: return lastSeenTimestampMs
        val reasons = runCatching { am.getHistoricalProcessExitReasons(context.packageName, 0, 5) }.getOrNull()
            ?: return lastSeenTimestampMs
        var newest = lastSeenTimestampMs
        for (info in reasons) {
            if (info.timestamp <= lastSeenTimestampMs) continue
            val isCrashOrAnr = info.reason == ApplicationExitInfo.REASON_CRASH ||
                info.reason == ApplicationExitInfo.REASON_CRASH_NATIVE ||
                info.reason == ApplicationExitInfo.REASON_ANR
            if (!isCrashOrAnr) continue
            val errorCode = when (info.reason) {
                ApplicationExitInfo.REASON_ANR -> "ANR"
                ApplicationExitInfo.REASON_CRASH_NATIVE -> "NativeCrash"
                else -> "ProcessCrash"
            }
            val trace = runCatching {
                info.traceInputStream?.bufferedReader()?.use { it.readText().take(8_192) }
            }.getOrNull().orEmpty().ifEmpty { "$errorCode status=${info.status}" }
            capture(errorCode = errorCode, rawStackTrace = trace)
            if (info.timestamp > newest) newest = info.timestamp
        }
        return newest
    }
}
