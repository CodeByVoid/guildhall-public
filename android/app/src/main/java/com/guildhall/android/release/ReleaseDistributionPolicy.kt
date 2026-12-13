package com.guildhall.android.release

/**
 * Google Play developer account confirmation status (Dev Plan §3.5.1, §21, Master Plan Part 22.14, R44).
 * Play `upload` / internal track publishing is blocked with `developer_account_unconfirmed`
 * unless the Google Play account record in P19 › Developer info and signing is [CONFIRMED].
 */
enum class DeveloperAccountStatus(val wireValue: String) {
    UNCONFIGURED("unconfigured"),
    DRAFT("draft"),
    CHECKING("checking"),
    CHECK_FAILED("check_failed"),
    CONFIRMED("confirmed"),
    ;

    val isConfirmed: Boolean
        get() = this == CONFIRMED

    companion object {
        fun fromWireValue(raw: String?): DeveloperAccountStatus {
            val normalized = raw?.trim()?.lowercase().orEmpty()
            return entries.firstOrNull { it.wireValue == normalized } ?: UNCONFIGURED
        }
    }
}

/**
 * Android build variants matching Master Plan Part 22.6 STANDARD.md and WP-214:
 * - `debug` -> `<base>.debug`
 * - `staging` -> `<base>.staging`
 * - `release` -> `<base>`
 */
enum class AndroidBuildVariant(
    val buildType: String,
    val applicationIdSuffix: String,
    val minifyEnabled: Boolean,
    val shrinkResources: Boolean,
) {
    DEBUG(
        buildType = "debug",
        applicationIdSuffix = ".debug",
        minifyEnabled = false,
        shrinkResources = false,
    ),
    STAGING(
        buildType = "staging",
        applicationIdSuffix = ".staging",
        minifyEnabled = true,
        shrinkResources = true,
    ),
    RELEASE(
        buildType = "release",
        applicationIdSuffix = "",
        minifyEnabled = true,
        shrinkResources = true,
    ),
    ;

    fun resolveApplicationId(baseApplicationId: String = ReleaseDistributionPolicy.DEFAULT_APPLICATION_ID): String {
        val base = baseApplicationId.trim()
        require(ReleaseDistributionPolicy.isValidBaseApplicationId(base)) {
            "Invalid Android base applicationId: '$base' (expected com.<team>.guildhall format)"
        }
        return base + applicationIdSuffix
    }
}

enum class ReleaseArtifactKind(val extension: String) {
    APK("apk"),
    AAB("aab"),
}

/**
 * Configuration snapshot for an Android release job (Dev Plan §10.9, WP-214, V6 Q39 / R23 / R44).
 */
data class AndroidReleaseConfig(
    val baseApplicationId: String = ReleaseDistributionPolicy.DEFAULT_APPLICATION_ID,
    val playInternalEnabled: Boolean = ReleaseDistributionPolicy.DEFAULT_PLAY_INTERNAL_ENABLED,
    val playAccountStatus: DeveloperAccountStatus = DeveloperAccountStatus.UNCONFIGURED,
    val playTrack: String = ReleaseDistributionPolicy.PLAY_INTERNAL_TRACK,
    val feishuDistributionEnabled: Boolean = true,
    val tailnetDownloadFeedPath: String = ReleaseDistributionPolicy.TAILNET_DOWNLOAD_FEED_PATH,
    val signingConfigured: Boolean = false,
)

/**
 * Result of evaluating [ReleaseDistributionPolicy.evaluate].
 */
sealed interface ReleaseDistributionPlan {
    data class Approved(
        val applicationId: String,
        val pilotChannel: String,
        val producesApk: Boolean,
        val distributesViaFeishu: Boolean,
        val tailnetDownloadFeedPath: String,
        val createsPlayUploadJob: Boolean,
        val playUploadLane: String?,
        val playTrack: String?,
        val fastlaneLane: String,
        val gradleTasks: List<String>,
        val artifacts: List<ReleaseArtifactKind>,
        val requiresUploadKeystore: Boolean,
    ) : ReleaseDistributionPlan

    data class Rejected(
        val reason: String,
        val message: String,
        val settingsPath: String,
    ) : ReleaseDistributionPlan
}

/**
 * Signing source selected for an Android release build without persisting or logging secret values.
 */
enum class SigningSourceMode {
    RAM_DISK_PROPERTIES,
    ENV_VAR_KEYSTORE,
    UNSIGNED_FALLBACK,
}

data class SigningResolutionSummary(
    val mode: SigningSourceMode,
    val signed: Boolean,
    val propertiesEnvVarUsed: String?,
)

/**
 * Result of enforcing the DP §10.8 / WP-214 `<= 15 MiB` release APK download size budget.
 */
data class ApkSizeCheckResult(
    val sizeBytes: Long,
    val maxBytes: Long = ReleaseDistributionPolicy.MAX_RELEASE_APK_BYTES,
) {
    val withinBudget: Boolean
        get() = sizeBytes in 1..maxBytes

    val sizeMiB: Double
        get() = sizeBytes.toDouble() / (1024.0 * 1024.0)
}

/**
 * Pure domain contract for V6 Android release packaging & distribution (Dev Plan §10.8–§10.9,
 * Master Plan Part 15.5, Part 20 C31 / R23 / R44, Part 22.6 / 22.8, WP-214):
 *
 * - Default V6 pilot channel (`distribution.android.play_internal == false`): produces the
 *   upload-keystore-signed APK distributed via Feishu app distribution and the tailnet download
 *   page with ZERO Google Play `upload` jobs created and no Google Play account requirement.
 * - Optional Google Play internal track (`distribution.android.play_internal == true`):
 *   - If the Google Play developer account is NOT `confirmed`, fails early with
 *     `developer_account_unconfirmed` (R1 / R44) before invoking fastlane `supply`.
 *   - If the Google Play developer account IS `confirmed`, runs fastlane `supply` for the AAB
 *     to the `internal` track alongside the pilot APK.
 */
object ReleaseDistributionPolicy {
    const val SETTING_KEY_PLAY_INTERNAL = "distribution.android.play_internal"
    const val DEFAULT_PLAY_INTERNAL_ENABLED = false

    const val ERROR_DEVELOPER_ACCOUNT_UNCONFIRMED = "developer_account_unconfirmed"
    const val ERROR_CHANNEL_DISABLED = "channel_disabled"
    const val ERROR_INVALID_APPLICATION_ID = "invalid_application_id"

    const val DEFAULT_APPLICATION_ID = "com.guildhall.android"
    const val PILOT_CHANNEL_FEISHU_APK = "feishu_apk"
    const val PLAY_INTERNAL_TRACK = "internal"
    const val FASTLANE_LANE_PILOT_APK = "pilot_apk"
    const val FASTLANE_LANE_PLAY_INTERNAL = "play_internal"
    const val TAILNET_DOWNLOAD_FEED_PATH = "/updates/android/latest.json"
    const val P19_GOOGLE_PLAY_SETTINGS_PATH = "P19 › Developer info and signing › Google Play"

    /** Dev Plan §10.8 & WP-214 ceiling: 15 MiB (15 * 1024 * 1024 bytes; binary sizes per §0). */
    const val MAX_RELEASE_APK_BYTES: Long = 15L * 1024L * 1024L // 15,728,640 bytes

    // Signing environment variable names (zero secret values stored here).
    const val ENV_APPLICATION_ID = "GUILDHALL_APPLICATION_ID"
    const val ENV_SIGNING_PROPERTIES_CANONICAL = "GUILDHALL_ANDROID_SIGNING_PROPERTIES"
    const val ENV_SIGNING_PROPERTIES_LEGACY = "GUILD_SIGNING_PROPERTIES"
    const val ENV_UPLOAD_KEYSTORE = "GUILDHALL_UPLOAD_KEYSTORE"
    const val ENV_UPLOAD_KEYSTORE_PASSWORD = "GUILDHALL_UPLOAD_KEYSTORE_PASSWORD"
    const val ENV_UPLOAD_KEY_ALIAS = "GUILDHALL_UPLOAD_KEY_ALIAS"
    const val ENV_UPLOAD_KEY_PASSWORD = "GUILDHALL_UPLOAD_KEY_PASSWORD"
    const val ENV_PLAY_INTERNAL_ENABLED = "GUILDHALL_PLAY_INTERNAL_ENABLED"
    const val ENV_PLAY_ACCOUNT_STATUS = "GUILDHALL_PLAY_ACCOUNT_STATUS"
    const val ENV_PLAY_SERVICE_ACCOUNT_JSON = "GUILDHALL_PLAY_SERVICE_ACCOUNT_JSON"

    private val APPLICATION_ID_REGEX = Regex("^[a-z][a-z0-9_]*(\\.[a-z][a-z0-9_]*){2,}$")

    fun isValidBaseApplicationId(applicationId: String): Boolean {
        val trimmed = applicationId.trim()
        return APPLICATION_ID_REGEX.matches(trimmed) &&
            !trimmed.endsWith(".debug") &&
            !trimmed.endsWith(".staging")
    }

    fun evaluate(config: AndroidReleaseConfig = AndroidReleaseConfig()): ReleaseDistributionPlan {
        val baseId = config.baseApplicationId.trim()
        if (!isValidBaseApplicationId(baseId)) {
            return ReleaseDistributionPlan.Rejected(
                reason = ERROR_INVALID_APPLICATION_ID,
                message = "Invalid Android applicationId '$baseId'; expected reverse-DNS format com.<team>.guildhall",
                settingsPath = P19_GOOGLE_PLAY_SETTINGS_PATH,
            )
        }

        if (!config.playInternalEnabled) {
            // V6 Q39 / R23 default: pilot channel APK distributed via Feishu & tailnet; NO Play upload job.
            return ReleaseDistributionPlan.Approved(
                applicationId = AndroidBuildVariant.RELEASE.resolveApplicationId(baseId),
                pilotChannel = PILOT_CHANNEL_FEISHU_APK,
                producesApk = true,
                distributesViaFeishu = config.feishuDistributionEnabled,
                tailnetDownloadFeedPath = config.tailnetDownloadFeedPath,
                createsPlayUploadJob = false,
                playUploadLane = null,
                playTrack = null,
                fastlaneLane = FASTLANE_LANE_PILOT_APK,
                gradleTasks = listOf(":app:assembleRelease"),
                artifacts = listOf(ReleaseArtifactKind.APK),
                requiresUploadKeystore = true,
            )
        }

        // V6 R44 gate: Play internal track requires a confirmed Google Play developer account.
        if (!config.playAccountStatus.isConfirmed) {
            return ReleaseDistributionPlan.Rejected(
                reason = ERROR_DEVELOPER_ACCOUNT_UNCONFIRMED,
                message = "Google Play developer account status is '${config.playAccountStatus.wireValue}'; " +
                    "confirm it in $P19_GOOGLE_PLAY_SETTINGS_PATH before uploading to Google Play internal testing.",
                settingsPath = P19_GOOGLE_PLAY_SETTINGS_PATH,
            )
        }

        val track = config.playTrack.trim().ifEmpty { PLAY_INTERNAL_TRACK }
        return ReleaseDistributionPlan.Approved(
            applicationId = AndroidBuildVariant.RELEASE.resolveApplicationId(baseId),
            pilotChannel = PILOT_CHANNEL_FEISHU_APK,
            producesApk = true,
            distributesViaFeishu = config.feishuDistributionEnabled,
            tailnetDownloadFeedPath = config.tailnetDownloadFeedPath,
            createsPlayUploadJob = true,
            playUploadLane = FASTLANE_LANE_PLAY_INTERNAL,
            playTrack = track,
            fastlaneLane = FASTLANE_LANE_PLAY_INTERNAL,
            gradleTasks = listOf(":app:assembleRelease", ":app:bundleRelease"),
            artifacts = listOf(ReleaseArtifactKind.APK, ReleaseArtifactKind.AAB),
            requiresUploadKeystore = true,
        )
    }

    /**
     * Resolves which RAM-disk / env-var signing mode applies for a Gradle invocation, mirroring
     * `android/app/build.gradle.kts` without reading or retaining secret values.
     */
    fun resolveSigningMode(
        env: Map<String, String>,
        fileExists: (String) -> Boolean,
    ): SigningResolutionSummary {
        val canonicalProps = env[ENV_SIGNING_PROPERTIES_CANONICAL]?.trim().orEmpty()
        if (canonicalProps.isNotEmpty() && fileExists(canonicalProps)) {
            return SigningResolutionSummary(
                mode = SigningSourceMode.RAM_DISK_PROPERTIES,
                signed = true,
                propertiesEnvVarUsed = ENV_SIGNING_PROPERTIES_CANONICAL,
            )
        }
        val legacyProps = env[ENV_SIGNING_PROPERTIES_LEGACY]?.trim().orEmpty()
        if (legacyProps.isNotEmpty() && fileExists(legacyProps)) {
            return SigningResolutionSummary(
                mode = SigningSourceMode.RAM_DISK_PROPERTIES,
                signed = true,
                propertiesEnvVarUsed = ENV_SIGNING_PROPERTIES_LEGACY,
            )
        }
        val keystorePath = env[ENV_UPLOAD_KEYSTORE]?.trim().orEmpty()
        val storePasswordPresent = !env[ENV_UPLOAD_KEYSTORE_PASSWORD].isNullOrBlank()
        val keyAliasPresent = !env[ENV_UPLOAD_KEY_ALIAS].isNullOrBlank()
        val keyPasswordPresent = !env[ENV_UPLOAD_KEY_PASSWORD].isNullOrBlank()
        if (keystorePath.isNotEmpty() &&
            fileExists(keystorePath) &&
            storePasswordPresent &&
            keyAliasPresent &&
            keyPasswordPresent
        ) {
            return SigningResolutionSummary(
                mode = SigningSourceMode.ENV_VAR_KEYSTORE,
                signed = true,
                propertiesEnvVarUsed = ENV_UPLOAD_KEYSTORE,
            )
        }
        return SigningResolutionSummary(
            mode = SigningSourceMode.UNSIGNED_FALLBACK,
            signed = false,
            propertiesEnvVarUsed = null,
        )
    }

    fun checkApkSize(
        sizeBytes: Long,
        maxBytes: Long = MAX_RELEASE_APK_BYTES,
    ): ApkSizeCheckResult = ApkSizeCheckResult(sizeBytes = sizeBytes, maxBytes = maxBytes)
}
