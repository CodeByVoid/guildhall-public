package com.guildhall.android.feature.admin

import android.os.Build
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import androidx.biometric.BiometricManager
import androidx.biometric.BiometricPrompt
import androidx.core.content.ContextCompat
import androidx.fragment.app.FragmentActivity
import com.google.protobuf.ByteString
import com.guildhall.core.model.GuildClock
import com.guildhall.core.model.SystemGuildClock
import com.guildhall.v1.Reauth
import kotlinx.coroutines.suspendCancellableCoroutine
import java.security.KeyPair
import java.security.KeyPairGenerator
import java.security.KeyStore
import java.security.Signature
import java.security.spec.ECGenParameterSpec
import kotlin.coroutines.resume

/**
 * Canonical Connect RPC procedure paths for the 5 mobile/H5 emergency admin actions (7 RPCs)
 * plus AcceptOwnershipTransfer, matching `backend/internal/api/procedures.go` byte-for-byte.
 */
object EmergencyProcedures {
    const val ACK_ALERT = "/guildhall.v1.AdminService/AckAlert"
    const val ASSIGN_ALERT = "/guildhall.v1.AdminService/AssignAlert"
    const val PAUSE_QUEUE = "/guildhall.v1.BuildService/PauseQueue"
    const val RESUME_QUEUE = "/guildhall.v1.BuildService/ResumeQueue"
    const val RUN_HEAVY_JOBS_NOW = "/guildhall.v1.AdminService/RunHeavyJobsNow"
    const val DRAIN_BUILD_NODE = "/guildhall.v1.AdminService/DrainBuildNode"
    const val KILL_SWITCH = "/guildhall.v1.AdminService/KillSwitch"
    const val ACCEPT_OWNERSHIP_TRANSFER = "/guildhall.v1.AdminService/AcceptOwnershipTransfer"

    /**
     * Exact canonical payload signed by Android Keystore ECDSA P-256 keys, matching
     * `backend/internal/api/auth.go:ReauthSigningPayload`:
     * `"<procedure>|<idempotency_key>|<unix_ms>"`
     */
    fun signingPayload(procedure: String, idempotencyKey: String, unixMs: Long): ByteArray =
        "$procedure|$idempotencyKey|$unixMs".toByteArray(Charsets.UTF_8)
}

/**
 * Signed emergency confirmation proof produced after `BiometricPrompt` (`BIOMETRIC_STRONG or DEVICE_CREDENTIAL`)
 * unlocks the Android Keystore P-256 key (Dev Plan §2.2 step 9, §22 WP-195/WP-213, R36).
 */
data class EmergencyConfirm(
    val deviceId: String,
    val client: String = "android",
    val reauthKind: String,
    val reauthAt: Long,
    val signature: ByteArray,
    val procedure: String,
    val idempotencyKey: String,
) {
    fun toReauthProto(): Reauth = Reauth.newBuilder()
        .setUnixMs(reauthAt)
        .setSignature(ByteString.copyFrom(signature))
        .build()

    override fun equals(other: Any?): Boolean {
        if (this === other) return true
        if (other !is EmergencyConfirm) return false
        return deviceId == other.deviceId &&
            client == other.client &&
            reauthKind == other.reauthKind &&
            reauthAt == other.reauthAt &&
            signature.contentEquals(other.signature) &&
            procedure == other.procedure &&
            idempotencyKey == other.idempotencyKey
    }

    override fun hashCode(): Int {
        var result = deviceId.hashCode()
        result = 31 * result + client.hashCode()
        result = 31 * result + reauthKind.hashCode()
        result = 31 * result + reauthAt.hashCode()
        result = 31 * result + signature.contentHashCode()
        result = 31 * result + procedure.hashCode()
        result = 31 * result + idempotencyKey.hashCode()
        return result
    }
}

data class EmergencyReauthRequest(
    val procedure: String,
    val idempotencyKey: String,
    val title: String,
    val subtitle: String,
    val deviceId: String,
)

sealed interface EmergencyReauthResult {
    data class Success(val confirm: EmergencyConfirm) : EmergencyReauthResult
    data object Cancelled : EmergencyReauthResult
    data object NoDeviceCredential : EmergencyReauthResult
    data class Error(val message: String) : EmergencyReauthResult
}

/**
 * Abstraction over Android `BiometricPrompt` + Keystore P-256 ECDSA signing so P18 Level-E
 * emergency actions use real hardware-backed authentication on Android devices and deterministic
 * cryptographic signing in JVM/Robolectric tests.
 */
interface EmergencyBiometricAuthenticator {
    suspend fun authenticateAndSign(request: EmergencyReauthRequest): EmergencyReauthResult
    fun publicKeySpkiDer(): ByteArray? = null
}

/**
 * Production Android implementation using `androidx.biometric.BiometricPrompt` with
 * `BIOMETRIC_STRONG or DEVICE_CREDENTIAL` and an Android Keystore ECDSA P-256 key (`secp256r1`,
 * `SHA256withECDSA`).
 */
class AndroidBiometricEmergencyAuthenticator(
    private val activityProvider: () -> FragmentActivity?,
    private val clock: GuildClock = SystemGuildClock,
    private val keyAlias: String = DEFAULT_KEY_ALIAS,
) : EmergencyBiometricAuthenticator {

    companion object {
        const val DEFAULT_KEY_ALIAS = "guildhall_android_reauth_p256"
        const val ALLOWED_AUTHENTICATORS =
            BiometricManager.Authenticators.BIOMETRIC_STRONG or BiometricManager.Authenticators.DEVICE_CREDENTIAL
    }

    override fun publicKeySpkiDer(): ByteArray? = runCatching {
        ensureKeyStoreKeyPair()
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        ks.getCertificate(keyAlias)?.publicKey?.encoded
    }.getOrNull()

    override suspend fun authenticateAndSign(request: EmergencyReauthRequest): EmergencyReauthResult {
        val activity = activityProvider() ?: return EmergencyReauthResult.Error("Activity unavailable")
        val manager = BiometricManager.from(activity)
        val canAuth = manager.canAuthenticate(ALLOWED_AUTHENTICATORS)
        if (canAuth == BiometricManager.BIOMETRIC_ERROR_NONE_ENROLLED ||
            canAuth == BiometricManager.BIOMETRIC_ERROR_NO_HARDWARE ||
            canAuth == BiometricManager.BIOMETRIC_ERROR_HW_UNAVAILABLE
        ) {
            return EmergencyReauthResult.NoDeviceCredential
        }

        val authKind = suspendCancellableCoroutine<Result<String>> { cont ->
            val executor = ContextCompat.getMainExecutor(activity)
            val prompt = BiometricPrompt(
                activity,
                executor,
                object : BiometricPrompt.AuthenticationCallback() {
                    override fun onAuthenticationSucceeded(result: BiometricPrompt.AuthenticationResult) {
                        if (!cont.isActive) return
                        val kind = when (result.authenticationType) {
                            BiometricPrompt.AUTHENTICATION_RESULT_TYPE_BIOMETRIC -> "biometric_strong"
                            BiometricPrompt.AUTHENTICATION_RESULT_TYPE_DEVICE_CREDENTIAL -> "device_credential"
                            else -> "biometric_or_device_credential"
                        }
                        cont.resume(Result.success(kind))
                    }

                    override fun onAuthenticationError(errorCode: Int, errString: CharSequence) {
                        if (!cont.isActive) return
                        when (errorCode) {
                            BiometricPrompt.ERROR_USER_CANCELED,
                            BiometricPrompt.ERROR_NEGATIVE_BUTTON,
                            BiometricPrompt.ERROR_CANCELED -> cont.resume(Result.failure(BiometricCancelledException()))
                            BiometricPrompt.ERROR_NO_DEVICE_CREDENTIAL,
                            BiometricPrompt.ERROR_NO_BIOMETRICS -> cont.resume(Result.failure(NoDeviceCredentialException()))
                            else -> cont.resume(Result.failure(IllegalStateException(errString.toString())))
                        }
                    }
                },
            )

            val promptInfo = BiometricPrompt.PromptInfo.Builder()
                .setTitle(request.title)
                .setSubtitle(request.subtitle)
                .setAllowedAuthenticators(ALLOWED_AUTHENTICATORS)
                .build()

            prompt.authenticate(promptInfo)
        }

        val reauthKind = authKind.getOrElse { err ->
            return when (err) {
                is BiometricCancelledException -> EmergencyReauthResult.Cancelled
                is NoDeviceCredentialException -> EmergencyReauthResult.NoDeviceCredential
                else -> EmergencyReauthResult.Error(err.message ?: "Biometric authentication failed")
            }
        }

        val nowMs = clock.nowMs()
        val payload = EmergencyProcedures.signingPayload(request.procedure, request.idempotencyKey, nowMs)
        val signature = runCatching { signWithKeyStore(payload) }.getOrElse { err ->
            return EmergencyReauthResult.Error(err.message ?: "Keystore signing failed")
        }

        return EmergencyReauthResult.Success(
            EmergencyConfirm(
                deviceId = request.deviceId,
                client = "android",
                reauthKind = reauthKind,
                reauthAt = nowMs,
                signature = signature,
                procedure = request.procedure,
                idempotencyKey = request.idempotencyKey,
            ),
        )
    }

    private fun ensureKeyStoreKeyPair() {
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        if (ks.containsAlias(keyAlias)) return
        val kpg = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, "AndroidKeyStore")
        val builder = KeyGenParameterSpec.Builder(
            keyAlias,
            KeyProperties.PURPOSE_SIGN or KeyProperties.PURPOSE_VERIFY,
        )
            .setAlgorithmParameterSpec(ECGenParameterSpec("secp256r1"))
            .setDigests(KeyProperties.DIGEST_SHA256)
            .setUserAuthenticationRequired(true)

        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            builder.setUserAuthenticationParameters(
                30,
                KeyProperties.AUTH_BIOMETRIC_STRONG or KeyProperties.AUTH_DEVICE_CREDENTIAL,
            )
        } else {
            @Suppress("DEPRECATION")
            builder.setUserAuthenticationValidityDurationSeconds(30)
        }
        kpg.initialize(builder.build())
        kpg.generateKeyPair()
    }

    private fun signWithKeyStore(payload: ByteArray): ByteArray {
        ensureKeyStoreKeyPair()
        val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
        val entry = ks.getEntry(keyAlias, null) as KeyStore.PrivateKeyEntry
        val sig = Signature.getInstance("SHA256withECDSA")
        sig.initSign(entry.privateKey)
        sig.update(payload)
        return sig.sign()
    }

    private class BiometricCancelledException : Exception()
    private class NoDeviceCredentialException : Exception()
}

/**
 * Deterministic JVM/Robolectric ECDSA P-256 authenticator implementing [EmergencyBiometricAuthenticator].
 * Produces real verifiable `SHA256withECDSA` signatures over `procedure|idempotency_key|unix_ms`
 * and allows tests to simulate biometric success, device credential, user cancel, or missing lock.
 */
class DeterministicEmergencyBiometricAuthenticator(
    private val clock: GuildClock = SystemGuildClock,
    var mode: Mode = Mode.BIOMETRIC_SUCCESS,
    private val keyPair: KeyPair = generateEphemeralP256KeyPair(),
) : EmergencyBiometricAuthenticator {

    enum class Mode {
        BIOMETRIC_SUCCESS,
        DEVICE_CREDENTIAL_SUCCESS,
        USER_CANCELLED,
        NO_DEVICE_CREDENTIAL,
        ERROR,
    }

    val recordedRequests = mutableListOf<EmergencyReauthRequest>()

    override fun publicKeySpkiDer(): ByteArray = keyPair.public.encoded

    override suspend fun authenticateAndSign(request: EmergencyReauthRequest): EmergencyReauthResult {
        recordedRequests.add(request)
        return when (mode) {
            Mode.USER_CANCELLED -> EmergencyReauthResult.Cancelled
            Mode.NO_DEVICE_CREDENTIAL -> EmergencyReauthResult.NoDeviceCredential
            Mode.ERROR -> EmergencyReauthResult.Error("Simulated biometric failure")
            Mode.BIOMETRIC_SUCCESS, Mode.DEVICE_CREDENTIAL_SUCCESS -> {
                val nowMs = clock.nowMs()
                val payload = EmergencyProcedures.signingPayload(request.procedure, request.idempotencyKey, nowMs)
                val sig = Signature.getInstance("SHA256withECDSA").apply {
                    initSign(keyPair.private)
                    update(payload)
                }.sign()
                val reauthKind = if (mode == Mode.BIOMETRIC_SUCCESS) "biometric_strong" else "device_credential"
                EmergencyReauthResult.Success(
                    EmergencyConfirm(
                        deviceId = request.deviceId,
                        client = "android",
                        reauthKind = reauthKind,
                        reauthAt = nowMs,
                        signature = sig,
                        procedure = request.procedure,
                        idempotencyKey = request.idempotencyKey,
                    ),
                )
            }
        }
    }

    companion object {
        fun generateEphemeralP256KeyPair(): KeyPair =
            KeyPairGenerator.getInstance("EC").apply {
                initialize(ECGenParameterSpec("secp256r1"))
            }.generateKeyPair()

        fun verifySignature(publicKeySpkiDer: ByteArray, confirm: EmergencyConfirm): Boolean {
            val pub = java.security.KeyFactory.getInstance("EC")
                .generatePublic(java.security.spec.X509EncodedKeySpec(publicKeySpkiDer))
            val payload = EmergencyProcedures.signingPayload(
                confirm.procedure,
                confirm.idempotencyKey,
                confirm.reauthAt,
            )
            return Signature.getInstance("SHA256withECDSA").apply {
                initVerify(pub)
                update(payload)
            }.verify(confirm.signature)
        }
    }
}
