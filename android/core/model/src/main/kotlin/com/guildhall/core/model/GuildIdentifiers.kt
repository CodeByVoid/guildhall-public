package com.guildhall.core.model

import java.security.SecureRandom

/**
 * Prefixed text ULID generator (`mem_`, `thr_`, `prj_`, `job_`, `dev_`, etc.).
 * Spec: Dev Plan §2.3, §2.4; Master Plan Part 20 C1; ADR 0010.
 */
object GuildULID {
    private const val ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
    private val random = SecureRandom()

    fun generate(prefix: String = "", timestampMs: Long = System.currentTimeMillis()): String {
        val ms = timestampMs.coerceAtLeast(0L)
        val bytes = ByteArray(16)
        bytes[0] = ((ms ushr 40) and 0xFF).toByte()
        bytes[1] = ((ms ushr 32) and 0xFF).toByte()
        bytes[2] = ((ms ushr 24) and 0xFF).toByte()
        bytes[3] = ((ms ushr 16) and 0xFF).toByte()
        bytes[4] = ((ms ushr 8) and 0xFF).toByte()
        bytes[5] = (ms and 0xFF).toByte()
        val rand = ByteArray(10)
        random.nextBytes(rand)
        System.arraycopy(rand, 0, bytes, 6, 10)
        return prefix + encodeBase32(bytes)
    }

    private fun encodeBase32(b: ByteArray): String {
        fun u(i: Int): Int = b[i].toInt() and 0xFF
        val out = CharArray(26)
        out[0] = ALPHABET[(u(0) and 0xE0) ushr 5]
        out[1] = ALPHABET[u(0) and 0x1F]
        out[2] = ALPHABET[(u(1) and 0xF8) ushr 3]
        out[3] = ALPHABET[((u(1) and 0x07) shl 2) or ((u(2) and 0xC0) ushr 6)]
        out[4] = ALPHABET[(u(2) and 0x3E) ushr 1]
        out[5] = ALPHABET[((u(2) and 0x01) shl 4) or ((u(3) and 0xF0) ushr 4)]
        out[6] = ALPHABET[((u(3) and 0x0F) shl 1) or ((u(4) and 0x80) ushr 7)]
        out[7] = ALPHABET[(u(4) and 0x7C) ushr 2]
        out[8] = ALPHABET[((u(4) and 0x03) shl 3) or ((u(5) and 0xE0) ushr 5)]
        out[9] = ALPHABET[u(5) and 0x1F]

        out[10] = ALPHABET[(u(6) and 0xF8) ushr 3]
        out[11] = ALPHABET[((u(6) and 0x07) shl 2) or ((u(7) and 0xC0) ushr 6)]
        out[12] = ALPHABET[(u(7) and 0x3E) ushr 1]
        out[13] = ALPHABET[((u(7) and 0x01) shl 4) or ((u(8) and 0xF0) ushr 4)]
        out[14] = ALPHABET[((u(8) and 0x0F) shl 1) or ((u(9) and 0x80) ushr 7)]
        out[15] = ALPHABET[(u(9) and 0x7C) ushr 2]
        out[16] = ALPHABET[((u(9) and 0x03) shl 3) or ((u(10) and 0xE0) ushr 5)]
        out[17] = ALPHABET[u(10) and 0x1F]
        out[18] = ALPHABET[(u(11) and 0xF8) ushr 3]
        out[19] = ALPHABET[((u(11) and 0x07) shl 2) or ((u(12) and 0xC0) ushr 6)]
        out[20] = ALPHABET[(u(12) and 0x3E) ushr 1]
        out[21] = ALPHABET[((u(12) and 0x01) shl 4) or ((u(13) and 0xF0) ushr 4)]
        out[22] = ALPHABET[((u(13) and 0x0F) shl 1) or ((u(14) and 0x80) ushr 7)]
        out[23] = ALPHABET[(u(14) and 0x7C) ushr 2]
        out[24] = ALPHABET[((u(14) and 0x03) shl 3) or ((u(15) and 0xE0) ushr 5)]
        out[25] = ALPHABET[u(15) and 0x1F]
        return String(out)
    }
}

/**
 * RFC 9562 UUIDv7 generator for mutation `idempotency_key` and offline outbox `client_msg_id`
 * (Dev Plan §2.3, §2.7).
 */
object GuildUUIDv7 {
    private val random = SecureRandom()

    fun generate(timestampMs: Long = System.currentTimeMillis()): String {
        val ms = timestampMs.coerceAtLeast(0L)
        val bytes = ByteArray(16)
        random.nextBytes(bytes)
        bytes[0] = ((ms ushr 40) and 0xFF).toByte()
        bytes[1] = ((ms ushr 32) and 0xFF).toByte()
        bytes[2] = ((ms ushr 24) and 0xFF).toByte()
        bytes[3] = ((ms ushr 16) and 0xFF).toByte()
        bytes[4] = ((ms ushr 8) and 0xFF).toByte()
        bytes[5] = (ms and 0xFF).toByte()
        bytes[6] = ((bytes[6].toInt() and 0x0F) or 0x70).toByte()
        bytes[8] = ((bytes[8].toInt() and 0x3F) or 0x80).toByte()
        val hex = StringBuilder(36)
        for (i in bytes.indices) {
            if (i == 4 || i == 6 || i == 8 || i == 10) hex.append('-')
            val v = bytes[i].toInt() and 0xFF
            hex.append(HEX_CHARS[v ushr 4])
            hex.append(HEX_CHARS[v and 0x0F])
        }
        return hex.toString()
    }

    private const val HEX_CHARS = "0123456789abcdef"
}

/**
 * Canonical stream topic kinds matching `contracts/conformance/schema.json` (ADR 0055).
 */
enum class TopicKind(val wireName: String) {
    THREAD("thread"),
    PROJECT("project"),
    ME("me"),
    BUILDQ("buildq"),
    JOB("job"),
    HUB("hub"),
    TEAM("team"),
    WALL("wall"),
    SIGNING("signing");

    companion object {
        fun of(topic: String): TopicKind? = when {
            topic.startsWith("thread:") && topic.length > "thread:".length -> THREAD
            topic.startsWith("project:") && topic.length > "project:".length -> PROJECT
            topic.startsWith("job:") && topic.length > "job:".length -> JOB
            topic == "me" -> ME
            topic == "buildq" -> BUILDQ
            topic == "hub" -> HUB
            topic == "team" -> TEAM
            topic == "wall" -> WALL
            topic == "signing" -> SIGNING
            else -> null
        }

        fun fromWireName(name: String): TopicKind? = entries.firstOrNull { it.wireName == name }
    }
}

/**
 * Typed builders for canonical wire topic strings (Dev Plan §2.4).
 */
object StreamTopic {
    const val ME: String = "me"
    const val BUILDQ: String = "buildq"
    const val HUB: String = "hub"
    const val TEAM: String = "team"
    const val WALL: String = "wall"
    const val SIGNING: String = "signing"

    fun thread(id: String): String = "thread:$id"
    fun project(id: String): String = "project:$id"
    fun job(id: String): String = "job:$id"
}

/**
 * Hub capability flags negotiated in `Welcome.capabilities` and `GetMeResponse.capabilities`
 * (Dev Plan §2.5; Master Plan C35 CR7).
 */
object HubCapabilities {
    const val HUB_PROFILE = "hub_profile"
    const val BUILD_NODES = "build_nodes"
    const val BUILD_ROUTING = "build_routing"
    const val SIGNING_TAB = "signing_tab"
    const val RELEASE_SIGNOFF = "release_signoff"
    const val HEAVY_WINDOW = "heavy_window"
    const val CRASH_REPORTS = "crash_reports"
    const val FEATURE_FLAGS = "feature_flags"
    const val ROLES_V6 = "roles_v6"
    const val ALERTS = "alerts"
    const val ON_DUTY = "on_duty"
    const val MEMBERS_ADMIN = "members_admin"
    const val HANDOVER = "handover"
    const val TWO_PERSON = "two_person"
    const val PRIVACY_NOTICE = "privacy_notice"
    const val CRASH_REPORTS_DEFAULT_ON = "crash_reports_default_on"
    const val MY_DIAGNOSTICS = "my_diagnostics"
    const val ARCHIVE_REMOTE = "archive_remote"
    const val BACKUP_TARGETS = "backup_targets"
    const val CLOUD_RUNNERS = "cloud_runners"
    const val DEVELOPER_ACCOUNTS = "developer_accounts"
    const val WINDOWS_SIGNING_PROVIDER = "windows_signing_provider"
    const val CHECKLISTS = "checklists"
    const val EMERGENCY_ACTIONS = "emergency_actions"
    const val HUB_STATUS_INDICATOR = "hub_status_indicator"
    const val QUEUE_ETA = "queue_eta"
    const val WINDOW_EDITOR = "window_editor"
    const val MERGE_QUEUED = "merge_queued"
    const val WALL_MODES = "wall_modes"
}
