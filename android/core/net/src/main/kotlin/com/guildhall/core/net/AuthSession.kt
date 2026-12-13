package com.guildhall.core.net

import android.content.Context
import android.net.Uri
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import androidx.browser.customtabs.CustomTabsIntent
import com.guildhall.core.model.ErrorReason
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.GuildError
import com.guildhall.core.model.GuildErrorCode
import com.guildhall.core.model.GuildULID
import com.guildhall.core.model.SystemGuildClock
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import java.io.File
import java.security.KeyStore
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.Base64
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * Active device session tokens.
 * Per Master Plan C31 / CR6, only `refreshToken` + `deviceId` are persisted encrypted on disk;
 * `accessToken` is held in memory only.
 */
data class AuthTokens(
    val hubBaseUrl: String,
    val accessToken: String,
    val refreshToken: String = "",
    val deviceId: String,
    val memberId: String = "",
    val accessExpiresAtMs: Long = 0L,
    val issuedAtMs: Long = 0L,
)

/**
 * RFC 7636 PKCE S256 verifier/challenge pair for Feishu Custom Tabs OAuth sign-in (Dev Plan §2.2).
 */
data class PkcePair(
    val verifier: String,
    val challenge: String,
    val method: String = "S256",
) {
    companion object {
        private val random = SecureRandom()

        fun fromVerifier(verifier: String): PkcePair {
            val digest = MessageDigest.getInstance("SHA-256").digest(verifier.toByteArray(Charsets.UTF_8))
            val challenge = Base64.getUrlEncoder().withoutPadding().encodeToString(digest)
            return PkcePair(verifier = verifier, challenge = challenge)
        }

        fun generate(byteCount: Int = 32): PkcePair {
            val bytes = ByteArray(byteCount.coerceAtLeast(32))
            random.nextBytes(bytes)
            val verifier = Base64.getUrlEncoder().withoutPadding().encodeToString(bytes)
            return fromVerifier(verifier)
        }
    }
}

/**
 * Persisted session payload (CR6: refresh token + device ID only, never access token or vendor creds).
 */
@Serializable
data class PersistedSession(
    val hubBaseUrl: String,
    val refreshToken: String,
    val deviceId: String,
    val memberId: String = "",
)

interface SessionPersistence {
    fun load(hubBaseUrl: String): PersistedSession?
    fun save(session: PersistedSession)
    fun clear(hubBaseUrl: String)
}

class InMemorySessionPersistence(initial: PersistedSession? = null) : SessionPersistence {
    private val map = mutableMapOf<String, PersistedSession>()

    init {
        if (initial != null) map[initial.hubBaseUrl] = initial
    }

    @Synchronized
    override fun load(hubBaseUrl: String): PersistedSession? = map[hubBaseUrl]

    @Synchronized
    override fun save(session: PersistedSession) {
        map[session.hubBaseUrl] = session
    }

    @Synchronized
    override fun clear(hubBaseUrl: String) {
        map.remove(hubBaseUrl)
    }
}

/**
 * Android Keystore AES-256-GCM encrypted session store using alias `guildhall_session_v1`
 * (Master Plan C31, Dev Plan §10.6; no StrongBox requirement, no external crypto library).
 */
class AndroidKeystoreSessionStore(
    private val storageFile: File,
    private val keyAlias: String = DEFAULT_KEY_ALIAS,
) : SessionPersistence {
    private val json = Json { ignoreUnknownKeys = true }

    constructor(context: Context) : this(File(context.filesDir, "guildhall_session.enc"))

    @Synchronized
    override fun load(hubBaseUrl: String): PersistedSession? {
        if (!storageFile.exists()) return null
        return runCatching {
            val raw = storageFile.readBytes()
            if (raw.size <= GCM_IV_LEN) return null
            val iv = raw.copyOfRange(0, GCM_IV_LEN)
            val ciphertext = raw.copyOfRange(GCM_IV_LEN, raw.size)
            val cipher = Cipher.getInstance(TRANSFORMATION)
            cipher.init(Cipher.DECRYPT_MODE, getOrCreateSecretKey(), GCMParameterSpec(GCM_TAG_BITS, iv))
            val plain = cipher.doFinal(ciphertext).toString(Charsets.UTF_8)
            val session = json.decodeFromString(PersistedSession.serializer(), plain)
            if (session.hubBaseUrl == hubBaseUrl) session else null
        }.getOrNull()
    }

    @Synchronized
    override fun save(session: PersistedSession) {
        storageFile.parentFile?.mkdirs()
        val plain = json.encodeToString(PersistedSession.serializer(), session).toByteArray(Charsets.UTF_8)
        val cipher = Cipher.getInstance(TRANSFORMATION)
        cipher.init(Cipher.ENCRYPT_MODE, getOrCreateSecretKey())
        val iv = cipher.iv
        val encrypted = cipher.doFinal(plain)
        val combined = ByteArray(iv.size + encrypted.size)
        System.arraycopy(iv, 0, combined, 0, iv.size)
        System.arraycopy(encrypted, 0, combined, iv.size, encrypted.size)
        storageFile.writeBytes(combined)
    }

    @Synchronized
    override fun clear(hubBaseUrl: String) {
        if (storageFile.exists()) {
            storageFile.delete()
        }
    }

    private fun getOrCreateSecretKey(): SecretKey {
        val ks = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
        val existing = ks.getEntry(keyAlias, null) as? KeyStore.SecretKeyEntry
        if (existing != null) return existing.secretKey

        val gen = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, ANDROID_KEYSTORE)
        val spec = KeyGenParameterSpec.Builder(
            keyAlias,
            KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
        )
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .build()
        gen.init(spec)
        return gen.generateKey()
    }

    companion object {
        const val DEFAULT_KEY_ALIAS = "guildhall_session_v1"
        private const val ANDROID_KEYSTORE = "AndroidKeyStore"
        private const val TRANSFORMATION = "AES/GCM/NoPadding"
        private const val GCM_IV_LEN = 12
        private const val GCM_TAG_BITS = 128
    }
}

/**
 * Helper launching Feishu OAuth PKCE in Android Chrome Custom Tabs (Dev Plan §10.2, WP-210 step 3).
 */
object CustomTabsAuthLauncher {
    fun buildAuthorizeUrl(baseAuthorizeUrl: String, pkce: PkcePair): String {
        val uri = Uri.parse(baseAuthorizeUrl)
        if (uri.getQueryParameter("code_challenge") != null) {
            return baseAuthorizeUrl
        }
        return uri.buildUpon()
            .appendQueryParameter("code_challenge", pkce.challenge)
            .appendQueryParameter("code_challenge_method", pkce.method)
            .build()
            .toString()
    }

    fun launch(context: Context, authorizeUrl: String) {
        val intent = CustomTabsIntent.Builder()
            .setShowTitle(true)
            .build()
        intent.launchUrl(context, Uri.parse(authorizeUrl))
    }
}

/**
 * Single-flight session token manager (Master Plan C27 `SessionActor`, ADR 0040):
 * - Coalesces concurrent refresh calls so a rotated refresh token is NEVER submitted twice.
 * - Persists the rotated refresh token BEFORE returning the new access token.
 * - Clears session and notifies [onDeviceRevoked] immediately on `device_revoked`.
 */
class SingleFlightTokenManager(
    val hubBaseUrl: String,
    private val persistence: SessionPersistence = InMemorySessionPersistence(),
    private val clock: GuildClock = SystemGuildClock,
    private val onDeviceRevoked: (suspend () -> Unit)? = null,
) {
    private val mutex = Mutex()
    private var current: AuthTokens? = null
    private var inFlightRefresh: CompletableDeferred<AuthTokens>? = null

    init {
        persistence.load(hubBaseUrl)?.let { saved ->
            current = AuthTokens(
                hubBaseUrl = saved.hubBaseUrl,
                accessToken = "",
                refreshToken = saved.refreshToken,
                deviceId = saved.deviceId,
                memberId = saved.memberId,
            )
        }
    }

    suspend fun currentTokens(): AuthTokens? = mutex.withLock { current }

    suspend fun accessToken(): String? = mutex.withLock {
        current?.accessToken?.takeIf { it.isNotEmpty() }
    }

    suspend fun deviceId(): String = mutex.withLock {
        current?.deviceId?.takeIf { it.isNotEmpty() } ?: GuildULID.generate("dev_", clock.nowMs())
    }

    suspend fun needsProactiveRefresh(): Boolean = mutex.withLock {
        val tok = current ?: return@withLock false
        if (tok.refreshToken.isEmpty()) return@withLock false
        if (tok.accessToken.isEmpty()) return@withLock true
        if (tok.accessExpiresAtMs <= 0L) return@withLock false
        val lifetime = (tok.accessExpiresAtMs - tok.issuedAtMs).coerceAtLeast(60_000L)
        val refreshThreshold = tok.issuedAtMs + (lifetime * 80L) / 100L
        clock.nowMs() >= refreshThreshold
    }

    suspend fun updateTokens(tokens: AuthTokens) {
        mutex.withLock {
            // Persist rotated refresh token BEFORE exposing new access token (Master Plan C27).
            if (tokens.refreshToken.isNotEmpty()) {
                persistence.save(
                    PersistedSession(
                        hubBaseUrl = tokens.hubBaseUrl,
                        refreshToken = tokens.refreshToken,
                        deviceId = tokens.deviceId,
                        memberId = tokens.memberId,
                    ),
                )
            }
            current = tokens
        }
    }

    suspend fun clearSession() {
        mutex.withLock {
            current = null
            persistence.clear(hubBaseUrl)
        }
    }

    /**
     * Executes single-flight refresh rotation. Concurrent callers await the same in-flight refresh.
     */
    suspend fun refreshSingleFlight(
        refreshCall: suspend (refreshToken: String, deviceId: String) -> AuthTokens,
    ): AuthTokens {
        val existingOrNew: Pair<CompletableDeferred<AuthTokens>, Boolean>
        val refreshToken: String
        val deviceId: String

        mutex.withLock {
            val active = inFlightRefresh
            if (active != null) {
                existingOrNew = active to false
                refreshToken = ""
                deviceId = ""
            } else {
                val snap = current
                if (snap == null || snap.refreshToken.isEmpty()) {
                    throw GuildError(
                        code = GuildErrorCode.UNAUTHENTICATED,
                        reason = ErrorReason.TokenExpired,
                        detailMessage = "No refresh token available",
                    )
                }
                val deferred = CompletableDeferred<AuthTokens>()
                inFlightRefresh = deferred
                existingOrNew = deferred to true
                refreshToken = snap.refreshToken
                deviceId = snap.deviceId
            }
        }

        val (deferred, isLeader) = existingOrNew
        if (!isLeader) {
            return deferred.await()
        }

        return try {
            val rotated = refreshCall(refreshToken, deviceId)
            // Persist rotated refresh token BEFORE completing waiters or exposing new access token.
            mutex.withLock {
                if (rotated.refreshToken.isNotEmpty()) {
                    persistence.save(
                        PersistedSession(
                            hubBaseUrl = rotated.hubBaseUrl,
                            refreshToken = rotated.refreshToken,
                            deviceId = rotated.deviceId,
                            memberId = rotated.memberId,
                        ),
                    )
                }
                current = rotated
                inFlightRefresh = null
            }
            deferred.complete(rotated)
            rotated
        } catch (t: Throwable) {
            val isRevoked = t is GuildError && t.reason == ErrorReason.DeviceRevoked
            mutex.withLock {
                if (isRevoked) {
                    current = null
                    persistence.clear(hubBaseUrl)
                }
                inFlightRefresh = null
            }
            if (isRevoked) {
                onDeviceRevoked?.invoke()
            }
            deferred.completeExceptionally(t)
            throw t
        }
    }
}
