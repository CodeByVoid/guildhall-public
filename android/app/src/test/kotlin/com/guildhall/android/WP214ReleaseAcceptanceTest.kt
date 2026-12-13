package com.guildhall.android

import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.size
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.Modifier
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.assertTextContains
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.compose.ui.unit.dp
import com.guildhall.android.feature.admin.AdminHubScreen
import com.guildhall.android.feature.admin.AdminHubTab
import com.guildhall.android.feature.admin.AdminHubUiState
import com.guildhall.android.feature.admin.DeterministicEmergencyBiometricAuthenticator
import com.guildhall.android.feature.admin.EmergencyAdminGateway
import com.guildhall.android.feature.admin.EmergencyConfirm
import com.guildhall.android.feature.admin.EmergencyProcedures
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_DIALOG
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_FEEDBACK
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_HUB_SCREEN
import com.guildhall.android.release.AndroidBuildVariant
import com.guildhall.android.release.AndroidReleaseConfig
import com.guildhall.android.release.DeveloperAccountStatus
import com.guildhall.android.release.ReleaseArtifactKind
import com.guildhall.android.release.ReleaseDistributionPlan
import com.guildhall.android.release.ReleaseDistributionPolicy
import com.guildhall.android.release.SigningSourceMode
import com.guildhall.android.ui.AuthFlowPhase
import com.guildhall.android.ui.GuildHallRoot
import com.guildhall.android.ui.HubStatusIndicator
import com.guildhall.android.ui.ShellUiModel
import com.guildhall.android.ui.TEST_TAG_BOTTOM_NAV
import com.guildhall.android.ui.TEST_TAG_HUB_STATUS_INDICATOR
import com.guildhall.android.ui.TEST_TAG_NAV_RAIL
import com.guildhall.android.ui.TEST_TAG_PRIVACY_ACK_BUTTON
import com.guildhall.android.ui.TEST_TAG_PRIVACY_GATE
import com.guildhall.android.ui.TEST_TAG_PRIVACY_LANG_TOGGLE
import com.guildhall.android.ui.TEST_TAG_SETUP_READONLY
import com.guildhall.android.ui.TEST_TAG_SHELL_ROOT
import com.guildhall.android.ui.TEST_TAG_TWO_PANE_DETAIL
import com.guildhall.core.data.diagnostics.CrashFileStore
import com.guildhall.core.data.diagnostics.CrashReporter
import com.guildhall.core.data.diagnostics.CrashReportingPolicy
import com.guildhall.core.data.diagnostics.CrashTransport
import com.guildhall.core.data.diagnostics.CrashUploadResult
import com.guildhall.core.data.outbox.InMemoryOutboxStore
import com.guildhall.core.data.outbox.OutboxManager
import com.guildhall.core.data.stores.HubStatusStore
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.data.stores.PrivacyNoticeContent
import com.guildhall.core.data.stores.SetupReadOnlyState
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.model.AlertCountsState
import com.guildhall.core.model.DegradedReasonState
import com.guildhall.core.model.DiskStatusState
import com.guildhall.core.model.ErrorReason
import com.guildhall.core.model.GuildError
import com.guildhall.core.model.GuildErrorCode
import com.guildhall.core.model.HubProfileState
import com.guildhall.core.model.HubQueueStatusState
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.KillSwitchStatusState
import com.guildhall.core.model.ManualGuildClock
import com.guildhall.core.model.MemberRecord
import com.guildhall.core.model.MemoryStatusState
import com.guildhall.core.model.OnDutyNowState
import com.guildhall.core.model.RoleGrantRecord
import com.guildhall.core.model.UpsStatusState
import com.guildhall.core.model.WindowStatusState
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.v1.DegradedKind
import com.guildhall.v1.Role
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config
import java.io.File
import java.nio.file.Files
import java.time.ZoneOffset

/**
 * Comprehensive JVM + Robolectric Compose UI acceptance tests for WP-214 (Dev Plan §10.9–§10.12,
 * Master Plan Part 15.5, Part 20 C31 / R23 / R44, Part 22.6 / 22.8, Q39):
 *
 * 1. Variant `applicationId` configuration (`GUILDHALL_APPLICATION_ID`, `.debug`, `.staging`).
 * 2. R8 full mode, resource shrinking, ProGuard rules, and ZERO hardcoded secrets.
 * 3. RAM-disk `signing.properties` and `GUILDHALL_UPLOAD_KEYSTORE*` env-var signing + unsigned fallback.
 * 4. ART Baseline Profile (`baseline-prof.txt`) & Startup Profile (`startup-prof.txt`) syntax & coverage.
 * 5. V6 Q39 / R23 / R44 pilot APK vs optional Google Play internal toggle & `developer_account_unconfirmed` gate.
 * 6. Fastlane Appfile/Fastfile wiring and `check-release-size.sh` <= 15 MiB budget enforcement.
 * 7. DP §10.11 acceptance checks across phone/tablet, en/zh-Hans, privacy gate, dynamic header status,
 *    P18 Level-E emergency biometric actions, P17 crash opt-out, and offline outbox FIFO flush.
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [36], qualifiers = "w1024dp-h1500dp")
class WP214ReleaseAcceptanceTest {

    @get:Rule
    val composeRule = createComposeRule()

    private fun locateAndroidRoot(): File {
        var dir: File? = File(System.getProperty("user.dir") ?: ".").absoluteFile
        while (dir != null) {
            if (File(dir, "settings.gradle.kts").isFile && File(dir, "gradle.properties").isFile) {
                return dir
            }
            val nested = File(dir, "android")
            if (File(nested, "settings.gradle.kts").isFile && File(nested, "gradle.properties").isFile) {
                return nested
            }
            dir = dir.parentFile
        }
        error("Could not locate android/ project root from ${System.getProperty("user.dir")}")
    }

    // ---------- 1. Variant applicationIds & BuildConfig ----------

    @Test
    fun variantApplicationIdsMatchStandardAndSupportConfigurableTeamId() {
        assertEquals("com.guildhall.android.debug", AndroidBuildVariant.DEBUG.resolveApplicationId())
        assertEquals("com.guildhall.android.staging", AndroidBuildVariant.STAGING.resolveApplicationId())
        assertEquals("com.guildhall.android", AndroidBuildVariant.RELEASE.resolveApplicationId())

        val teamId = "com.example.guildhall"
        assertTrue(ReleaseDistributionPolicy.isValidBaseApplicationId(teamId))
        assertEquals("com.example.guildhall.debug", AndroidBuildVariant.DEBUG.resolveApplicationId(teamId))
        assertEquals("com.example.guildhall.staging", AndroidBuildVariant.STAGING.resolveApplicationId(teamId))
        assertEquals("com.example.guildhall", AndroidBuildVariant.RELEASE.resolveApplicationId(teamId))

        assertFalse(ReleaseDistributionPolicy.isValidBaseApplicationId("com.guildhall.android.debug"))
        assertFalse(ReleaseDistributionPolicy.isValidBaseApplicationId("com.guildhall.android.staging"))
        assertFalse(ReleaseDistributionPolicy.isValidBaseApplicationId("invalid"))

        // Debug unit test BuildConfig must carry the configured base ID + .debug suffix.
        assertTrue(ReleaseDistributionPolicy.isValidBaseApplicationId(BuildConfig.BASE_APPLICATION_ID))
        assertEquals("${BuildConfig.BASE_APPLICATION_ID}.debug", BuildConfig.APPLICATION_ID)
    }

    // ---------- 2. RAM-disk & env-var signing resolution + unsigned fallback ----------

    @Test
    fun signingResolutionSupportsRamDiskPropertiesEnvVarsAndUnsignedFallback() {
        val existingFiles = setOf(
            "/Volumes/guild-sign-job1/signing.properties",
            "/Volumes/guild-sign-job2/upload.jks",
        )
        val exists: (String) -> Boolean = { it in existingFiles }

        // Canonical WP-120 RAM-disk signing.properties
        val canonical = ReleaseDistributionPolicy.resolveSigningMode(
            env = mapOf(
                ReleaseDistributionPolicy.ENV_SIGNING_PROPERTIES_CANONICAL to "/Volumes/guild-sign-job1/signing.properties",
            ),
            fileExists = exists,
        )
        assertEquals(SigningSourceMode.RAM_DISK_PROPERTIES, canonical.mode)
        assertTrue(canonical.signed)
        assertEquals(ReleaseDistributionPolicy.ENV_SIGNING_PROPERTIES_CANONICAL, canonical.propertiesEnvVarUsed)

        // Legacy STANDARD.md GUILD_SIGNING_PROPERTIES alias
        val legacy = ReleaseDistributionPolicy.resolveSigningMode(
            env = mapOf(
                ReleaseDistributionPolicy.ENV_SIGNING_PROPERTIES_LEGACY to "/Volumes/guild-sign-job1/signing.properties",
            ),
            fileExists = exists,
        )
        assertEquals(SigningSourceMode.RAM_DISK_PROPERTIES, legacy.mode)
        assertTrue(legacy.signed)
        assertEquals(ReleaseDistributionPolicy.ENV_SIGNING_PROPERTIES_LEGACY, legacy.propertiesEnvVarUsed)

        // Direct WP-214 env vars
        val envVars = ReleaseDistributionPolicy.resolveSigningMode(
            env = mapOf(
                ReleaseDistributionPolicy.ENV_UPLOAD_KEYSTORE to "/Volumes/guild-sign-job2/upload.jks",
                ReleaseDistributionPolicy.ENV_UPLOAD_KEYSTORE_PASSWORD to "ephemeral-pw-1",
                ReleaseDistributionPolicy.ENV_UPLOAD_KEY_ALIAS to "upload",
                ReleaseDistributionPolicy.ENV_UPLOAD_KEY_PASSWORD to "ephemeral-pw-2",
            ),
            fileExists = exists,
        )
        assertEquals(SigningSourceMode.ENV_VAR_KEYSTORE, envVars.mode)
        assertTrue(envVars.signed)

        // Absent env vars -> clean unsigned fallback
        val absent = ReleaseDistributionPolicy.resolveSigningMode(env = emptyMap(), fileExists = exists)
        assertEquals(SigningSourceMode.UNSIGNED_FALLBACK, absent.mode)
        assertFalse(absent.signed)
        assertNull(absent.propertiesEnvVarUsed)

        // Missing keystore file -> clean unsigned fallback
        val missingFile = ReleaseDistributionPolicy.resolveSigningMode(
            env = mapOf(
                ReleaseDistributionPolicy.ENV_UPLOAD_KEYSTORE to "/nonexistent/upload.jks",
                ReleaseDistributionPolicy.ENV_UPLOAD_KEYSTORE_PASSWORD to "pw",
                ReleaseDistributionPolicy.ENV_UPLOAD_KEY_ALIAS to "upload",
                ReleaseDistributionPolicy.ENV_UPLOAD_KEY_PASSWORD to "pw",
            ),
            fileExists = exists,
        )
        assertEquals(SigningSourceMode.UNSIGNED_FALLBACK, missingFile.mode)
        assertFalse(missingFile.signed)
    }

    // ---------- 3. R8 Full Mode, ProGuard & Zero Hardcoded Secrets ----------

    @Test
    fun gradlePropertiesBuildScriptAndProguardEnforceR8FullModeAndZeroSecrets() {
        val root = locateAndroidRoot()
        val gradleProps = File(root, "gradle.properties").readText()
        val appGradle = File(root, "app/build.gradle.kts").readText()
        val proguard = File(root, "app/proguard-rules.pro").readText()
        val appfile = File(root, "fastlane/Appfile").readText()
        val fastfile = File(root, "fastlane/Fastfile").readText()

        // R8 full mode + lean hub memory cap
        assertTrue(gradleProps.contains("android.enableR8.fullMode=true"))
        assertTrue(gradleProps.contains("-Xmx1536m"))

        // Release/staging minification, resource shrinking, configurable applicationId & suffixes
        assertTrue(appGradle.contains("GUILDHALL_APPLICATION_ID"))
        assertTrue(appGradle.contains("applicationIdSuffix = \".debug\""))
        assertTrue(appGradle.contains("applicationIdSuffix = \".staging\""))
        assertTrue(appGradle.contains("isMinifyEnabled = true"))
        assertTrue(appGradle.contains("isShrinkResources = true"))
        assertTrue(appGradle.contains("GUILDHALL_UPLOAD_KEYSTORE"))
        assertTrue(appGradle.contains("GUILDHALL_UPLOAD_KEYSTORE_PASSWORD"))
        assertTrue(appGradle.contains("GUILDHALL_UPLOAD_KEY_ALIAS"))
        assertTrue(appGradle.contains("GUILDHALL_UPLOAD_KEY_PASSWORD"))
        assertTrue(appGradle.contains("GUILDHALL_ANDROID_SIGNING_PROPERTIES"))
        assertTrue(appGradle.contains("GUILD_SIGNING_PROPERTIES"))
        assertTrue(appGradle.contains("androidx.profileinstaller"))

        // ProGuard keeps protobuf, Connect, SQLite/Room, Biometric, Compose, WorkManager, CrashReporter, and strips logs
        assertTrue(proguard.contains("android.util.Log"))
        assertTrue(proguard.contains("com.guildhall.v1.**"))
        assertTrue(proguard.contains("com.google.protobuf.GeneratedMessageLite"))
        assertTrue(proguard.contains("com.connectrpc.**"))
        assertTrue(proguard.contains("androidx.room.RoomDatabase"))
        assertTrue(proguard.contains("com.guildhall.core.data.db.**"))
        assertTrue(proguard.contains("androidx.biometric.**"))
        assertTrue(proguard.contains("androidx.compose.runtime.**"))
        assertTrue(proguard.contains("com.guildhall.core.data.diagnostics.CrashReporter"))
        assertTrue(proguard.contains("com.guildhall.core.data.outbox.OutboxRetryWorker"))

        // Zero hardcoded secrets or private keys across all release files (AGENTS.md §5)
        val trackedReleaseTexts = listOf(gradleProps, appGradle, proguard, appfile, fastfile)
        val forbiddenSecretPatterns = listOf(
            Regex("""storePassword\s*=\s*"[^"]+""""),
            Regex("""keyPassword\s*=\s*"[^"]+""""),
            Regex("""BEGIN [A-Z ]*PRIVATE KEY"""),
            Regex("""AGE-SECRET-KEY-1"""),
        )
        for (content in trackedReleaseTexts) {
            for (pattern in forbiddenSecretPatterns) {
                assertFalse(
                    "Found forbidden hardcoded secret pattern ${pattern.pattern}",
                    pattern.containsMatchIn(content),
                )
            }
        }
    }

    // ---------- 4. ART Baseline & Startup Profiles ----------

    @Test
    fun baselineAndStartupProfilesExistUseValidHrfAndCoverColdStartPaths() {
        val root = locateAndroidRoot()
        val baselineFile = File(root, "app/src/main/baseline-prof.txt")
        val startupFile = File(root, "app/src/main/startup-prof.txt")

        assertTrue("baseline-prof.txt must exist", baselineFile.isFile)
        assertTrue("startup-prof.txt must exist", startupFile.isFile)

        val hrfRuleRegex = Regex("""^[HSP]*L[A-Za-z0-9_/$*]+;(?:->\S+)?$""")
        val requiredColdStartSymbols = listOf(
            "Lcom/guildhall/android/GuildHallApplication;",
            "Lcom/guildhall/android/MainActivity;",
            "Lcom/guildhall/android/AppController;",
            "Lcom/guildhall/android/ui/GuildHallAppShellKt;",
            "Lcom/guildhall/core/net/AndroidKeystoreSessionStore;",
            "Lcom/guildhall/core/net/SingleFlightTokenManager;",
            "Lcom/guildhall/core/data/reducers/ThreadReducer;",
            "Lcom/guildhall/core/data/reducers/HubReducer;",
            "Lcom/guildhall/core/data/reducers/MeReducer;",
            "Lcom/guildhall/core/data/reducers/BuildqReducer;",
            "Lcom/guildhall/core/data/db/GuildCacheDatabase;",
            "Lcom/guildhall/core/data/diagnostics/CrashReporter;",
        )

        for (profileFile in listOf(baselineFile, startupFile)) {
            val rules = profileFile.readLines()
                .map { it.trim() }
                .filter { it.isNotEmpty() && !it.startsWith("#") }
            assertTrue("${profileFile.name} must contain HRF rules", rules.size >= 20)
            for (rule in rules) {
                assertTrue(
                    "Invalid ART HRF rule in ${profileFile.name}: '$rule'",
                    hrfRuleRegex.matches(rule),
                )
            }
            for (symbol in requiredColdStartSymbols) {
                assertTrue(
                    "${profileFile.name} missing cold-start symbol $symbol",
                    rules.any { it.contains(symbol) },
                )
            }
        }
    }

    // ---------- 5. V6 Q39 / R23 / R44 Distribution Policy & Fastlane ----------

    @Test
    fun pilotChannelDefaultProducesFeishuApkWithZeroPlayUploadJobs() {
        val defaultConfig = AndroidReleaseConfig()
        assertFalse(defaultConfig.playInternalEnabled)

        val plan = ReleaseDistributionPolicy.evaluate(defaultConfig)
        assertTrue("Default pilot release must succeed without Play account", plan is ReleaseDistributionPlan.Approved)
        val approved = plan as ReleaseDistributionPlan.Approved
        assertEquals(ReleaseDistributionPolicy.DEFAULT_APPLICATION_ID, approved.applicationId)
        assertEquals(ReleaseDistributionPolicy.PILOT_CHANNEL_FEISHU_APK, approved.pilotChannel)
        assertTrue(approved.producesApk)
        assertTrue(approved.distributesViaFeishu)
        assertFalse("Zero Play upload jobs when distribution.android.play_internal=false", approved.createsPlayUploadJob)
        assertNull(approved.playUploadLane)
        assertNull(approved.playTrack)
        assertEquals(ReleaseDistributionPolicy.FASTLANE_LANE_PILOT_APK, approved.fastlaneLane)
        assertEquals(listOf(":app:assembleRelease"), approved.gradleTasks)
        assertEquals(listOf(ReleaseArtifactKind.APK), approved.artifacts)
    }

    @Test
    fun playInternalEnabledRequiresConfirmedGooglePlayAccountElseFailsEarly() {
        val unconfirmedStates = listOf(
            DeveloperAccountStatus.UNCONFIGURED,
            DeveloperAccountStatus.DRAFT,
            DeveloperAccountStatus.CHECKING,
            DeveloperAccountStatus.CHECK_FAILED,
        )
        for (status in unconfirmedStates) {
            val plan = ReleaseDistributionPolicy.evaluate(
                AndroidReleaseConfig(
                    baseApplicationId = "com.example.guildhall",
                    playInternalEnabled = true,
                    playAccountStatus = status,
                ),
            )
            assertTrue("Status $status must be rejected when play_internal=true", plan is ReleaseDistributionPlan.Rejected)
            val rejected = plan as ReleaseDistributionPlan.Rejected
            assertEquals(ReleaseDistributionPolicy.ERROR_DEVELOPER_ACCOUNT_UNCONFIRMED, rejected.reason)
            assertTrue(rejected.settingsPath.contains("Google Play"))
        }
    }

    @Test
    fun playInternalEnabledWithConfirmedAccountSchedulesFastlaneSupplyToInternalTrack() {
        val plan = ReleaseDistributionPolicy.evaluate(
            AndroidReleaseConfig(
                baseApplicationId = "com.example.guildhall",
                playInternalEnabled = true,
                playAccountStatus = DeveloperAccountStatus.CONFIRMED,
            ),
        )
        assertTrue(plan is ReleaseDistributionPlan.Approved)
        val approved = plan as ReleaseDistributionPlan.Approved
        assertEquals("com.example.guildhall", approved.applicationId)
        assertTrue(approved.producesApk)
        assertTrue(approved.distributesViaFeishu)
        assertTrue(approved.createsPlayUploadJob)
        assertEquals(ReleaseDistributionPolicy.FASTLANE_LANE_PLAY_INTERNAL, approved.playUploadLane)
        assertEquals("internal", approved.playTrack)
        assertEquals(listOf(":app:assembleRelease", ":app:bundleRelease"), approved.gradleTasks)
        assertEquals(listOf(ReleaseArtifactKind.APK, ReleaseArtifactKind.AAB), approved.artifacts)
    }

    @Test
    fun fastlaneConfigEnforcesPilotFeishuDefaultAndPlayInternalConfirmationGate() {
        val root = locateAndroidRoot()
        val appfile = File(root, "fastlane/Appfile").readText()
        val fastfile = File(root, "fastlane/Fastfile").readText()

        assertTrue(appfile.contains("GUILDHALL_APPLICATION_ID"))
        assertTrue(appfile.contains("GUILDHALL_PLAY_SERVICE_ACCOUNT_JSON"))

        assertTrue(fastfile.contains("lane :pilot_apk"))
        assertTrue(fastfile.contains("lane :play_internal"))
        assertTrue(fastfile.contains("lane :release"))
        assertTrue(fastfile.contains("developer_account_unconfirmed"))
        assertTrue(fastfile.contains("GUILDHALL_PLAY_INTERNAL_ENABLED"))
        assertTrue(fastfile.contains("GUILDHALL_PLAY_ACCOUNT_STATUS"))
        assertTrue(fastfile.contains("upload_to_play_store"))
        assertTrue(fastfile.contains("\"internal\""))
        assertTrue(fastfile.contains("check-release-size.sh"))
    }

    // ---------- 6. Release APK <= 15 MiB Size Gate ----------

    @Test
    fun apkSizeBudgetEnforcesFifteenMiBLimitAndCheckScriptRunsCleanly() {
        assertEquals(15_728_640L, ReleaseDistributionPolicy.MAX_RELEASE_APK_BYTES)
        assertFalse(ReleaseDistributionPolicy.checkApkSize(0L).withinBudget)
        assertTrue(ReleaseDistributionPolicy.checkApkSize(1L).withinBudget)
        assertTrue(ReleaseDistributionPolicy.checkApkSize(15_728_640L).withinBudget)
        assertFalse(ReleaseDistributionPolicy.checkApkSize(15_728_641L).withinBudget)

        val root = locateAndroidRoot()
        val script = File(root, "scripts/check-release-size.sh")
        assertTrue("check-release-size.sh must exist", script.isFile)
        assertTrue("check-release-size.sh must be executable", script.canExecute())

        val tempDir = Files.createTempDirectory("wp214_apk_size_test").toFile()
        try {
            val okFile = File(tempDir, "ok.apk").apply { writeBytes(ByteArray(1024)) }
            val overFile = File(tempDir, "over.apk").apply { writeBytes(ByteArray(1025)) }

            val passProc = ProcessBuilder("bash", script.absolutePath, "--max-bytes", "1024", okFile.absolutePath)
                .redirectErrorStream(true)
                .start()
            val passOut = passProc.inputStream.bufferedReader().readText()
            assertEquals("Expected PASS for file within budget: $passOut", 0, passProc.waitFor())
            assertTrue(passOut.contains("PASS:"))

            val failProc = ProcessBuilder("bash", script.absolutePath, "--max-bytes", "1024", overFile.absolutePath)
                .redirectErrorStream(true)
                .start()
            val failOut = failProc.inputStream.bufferedReader().readText()
            assertEquals("Expected FAIL for file over budget: $failOut", 1, failProc.waitFor())
            assertTrue(failOut.contains("FAIL:"))

            val missingProc = ProcessBuilder("bash", script.absolutePath, File(tempDir, "missing.apk").absolutePath)
                .redirectErrorStream(true)
                .start()
            val missingOut = missingProc.inputStream.bufferedReader().readText()
            assertEquals("Expected FAIL for missing APK: $missingOut", 1, missingProc.waitFor())
            assertTrue(missingOut.contains("FAIL:"))
        } finally {
            tempDir.deleteRecursively()
        }
    }

    // ---------- 7. DP §10.11 Acceptance: Phone/Tablet Adaptive Shell, Bilingual Privacy Gate, P28 Desktop-Only ----------

    @Test
    fun dp1011AcceptancePhoneTabletAdaptiveNavigationPrivacyGateAndP28Bilingual() {
        val notice = PrivacyNoticeContent(
            version = 1,
            textEn = "Guild Hall records active time and prompts on the hub.",
            textZh = "百工坊仅在中枢记录活跃时长与提示词。",
            publishedAtMs = 1_736_000_000_000L,
            contactAdminName = "Lin Wei",
        )
        var forcedWidth by mutableStateOf(390.dp)
        var model by mutableStateOf(
            ShellUiModel(
                authPhase = AuthFlowPhase.SIGNED_IN,
                privacyGateState = PrivacyGateState.NeedsAck(
                    notice = notice,
                    currentVersion = 1,
                    ackedVersion = 0,
                ),
                setupState = SetupReadOnlyState(steps = emptyList()),
                locale = GuildLocale.EN,
            ),
        )

        composeRule.setContent {
            ProvideGuildLocale(model.locale) {
                GuildTheme {
                    GuildHallRoot(
                        model = model,
                        onHubAddressChange = {},
                        onSignInClick = {},
                        onAcknowledgePrivacy = {
                            model = model.copy(privacyGateState = PrivacyGateState.Acked(version = 1))
                        },
                        onRetryPrivacy = {},
                        onTabSelected = { model = model.copy(activeTab = it) },
                        onNavigateRoute = { model = model.copy(activeRoute = it) },
                        onOpenSetupReadOnly = { model = model.copy(showSetupReadOnly = true) },
                        onCloseSetupReadOnly = { model = model.copy(showSetupReadOnly = false) },
                        onRefreshSetup = {},
                        onToggleLocale = { model = model.copy(locale = it) },
                        onToggleCrashReporting = {},
                        onSignOut = {},
                        forcedWidthDp = forcedWidth,
                    )
                }
            }
        }

        // V6 Privacy Notice Gate blocks Home, has bilingual toggle, and NO Decline button.
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_GATE).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_SHELL_ROOT).assertDoesNotExist()
        composeRule.onNodeWithText("Decline", ignoreCase = true).assertDoesNotExist()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_LANG_TOGGLE).performClick()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_ACK_BUTTON).assertTextContains("我已阅读").performClick()

        // Phone width (< 840 dp): BottomNavigation, no NavigationRail.
        composeRule.onNodeWithTag(TEST_TAG_SHELL_ROOT).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_BOTTOM_NAV).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_NAV_RAIL).assertDoesNotExist()

        // Tablet width (>= 840 dp): NavigationRail + two-pane detail.
        forcedWidth = 960.dp
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_NAV_RAIL).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_TWO_PANE_DETAIL).assertIsDisplayed()

        // P28 First-run setup is desktop-only with read-only progress in both en & zh-Hans.
        model = model.copy(showSetupReadOnly = true, locale = GuildLocale.EN)
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_SETUP_READONLY).assertIsDisplayed()
        composeRule.onNodeWithText("Setup runs on a Mac or Windows computer", substring = true).assertIsDisplayed()

        model = model.copy(locale = GuildLocale.ZH_HANS)
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_SETUP_READONLY).assertIsDisplayed()
    }

    // ---------- 8. DP §10.11 Acceptance: Header Status, P18 Biometric Emergency Actions, Crash Opt-Out & Outbox ----------

    @Test
    fun dp1011AcceptanceHeaderStatusDynamicWindowP18BiometricCrashOptOutAndOutbox() {
        val clock = ManualGuildClock(1_765_600_000_000L)
        val hubStore = HubStatusStore(clock)
        hubStore.updateConnectionState(StreamConnectionState.Connected("boot_wp214", clock.nowMs()), clock.nowMs())
        hubStore.applyHubStatus(
            HubStatusState(
                profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
                window = WindowStatusState(enabled = true, active = true, start = "22:30", end = "03:30"),
                degraded = listOf(
                    DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name, since = clock.nowMs()),
                ),
                affectsMe = listOf(DegradedKind.DEGRADED_KIND_WINDOW_ACTIVE.name),
            ),
            clock.nowMs(),
        )
        assertTrue(hubStore.snapshot.value.indicator.visible)

        // P18 Level-E emergency actions: BiometricPrompt success, cancel, no-screen-lock, offline refusal
        val authenticator = DeterministicEmergencyBiometricAuthenticator(clock = clock)
        val recordedCalls = mutableListOf<Pair<String, EmergencyConfirm>>()
        val gateway = object : EmergencyAdminGateway {
            override suspend fun ackAlert(alertId: String, confirm: EmergencyConfirm) {
                recordedCalls.add("ack:$alertId" to confirm)
            }

            override suspend fun assignAlert(alertId: String, toMemberId: String, confirm: EmergencyConfirm) = Unit
            override suspend fun pauseQueue(confirm: EmergencyConfirm) {
                recordedCalls.add("pauseQueue" to confirm)
            }

            override suspend fun resumeQueue(confirm: EmergencyConfirm) = Unit
            override suspend fun runHeavyJobsNow(confirm: EmergencyConfirm) = Unit
            override suspend fun drainOrEnableNode(nodeId: String, enable: Boolean, confirm: EmergencyConfirm) = Unit
            override suspend fun killSwitch(on: Boolean, scope: String, confirm: EmergencyConfirm) = Unit
        }

        val admin = MemberRecord(
            id = "mem_admin_wp214",
            name = "Admin",
            roles = listOf(RoleGrantRecord(role = Role.ROLE_ADMIN.name)),
        )
        var isOnline by mutableStateOf(true)

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    Column(modifier = Modifier.size(900.dp, 1400.dp)) {
                        HubStatusIndicator(
                            snapshot = hubStore.snapshot.value,
                            onClick = {},
                        )
                        Box(modifier = Modifier.weight(1f)) {
                            AdminHubScreen(
                                state = AdminHubUiState(
                                    initialTab = AdminHubTab.QUEUE,
                                    isOnline = isOnline,
                                    deviceId = "dev_pixel_wp214",
                                    currentMember = admin,
                                    hubStatus = HubStatusState(
                                        profile = HubProfileState(name = "lean"),
                                        memory = MemoryStatusState(usedBytes = 4_500_000_000L, totalBytes = 8_000_000_000L),
                                        disk = DiskStatusState(usedPercent = 40),
                                        ups = UpsStatusState(present = true, onBattery = false, percent = 100),
                                        alerts = AlertCountsState(open = 0, critical = 0),
                                        onDuty = OnDutyNowState(rosterConfigured = true),
                                        queue = HubQueueStatusState(paused = false),
                                        window = WindowStatusState(enabled = true, active = true, start = "22:30", end = "03:30"),
                                        killSwitch = KillSwitchStatusState(on = false, scope = "all"),
                                    ),
                                ),
                                authenticator = authenticator,
                                gateway = gateway,
                                zoneId = ZoneOffset.UTC,
                            )
                        }
                    }
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_HUB_STATUS_INDICATOR)
            .assertIsDisplayed()
            .assertTextContains("03:30", substring = true)
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_HUB_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Continue on desktop").assertIsDisplayed()

        // 1. BiometricPrompt success -> verified P-256 ECDSA proof
        composeRule.onNodeWithText("Pause queue").performClick()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_DIALOG).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(1, recordedCalls.size)
        assertEquals("pauseQueue", recordedCalls[0].first)
        assertEquals(EmergencyProcedures.PAUSE_QUEUE, recordedCalls[0].second.procedure)
        assertTrue(
            DeterministicEmergencyBiometricAuthenticator.verifySignature(
                authenticator.publicKeySpkiDer(),
                recordedCalls[0].second,
            ),
        )

        // 2. No screen lock -> refused cleanly with 0 additional RPCs
        authenticator.mode = DeterministicEmergencyBiometricAuthenticator.Mode.NO_DEVICE_CREDENTIAL
        composeRule.onNodeWithText("Pause queue").performClick()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()
        assertEquals(1, recordedCalls.size)
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_FEEDBACK).assertIsDisplayed()

        // 3. Offline -> refused immediately with 0 RPCs
        authenticator.mode = DeterministicEmergencyBiometricAuthenticator.Mode.BIOMETRIC_SUCCESS
        isOnline = false
        composeRule.waitForIdle()
        composeRule.onNodeWithText("Pause queue").performClick()
        composeRule.waitForIdle()
        assertEquals(1, recordedCalls.size)

        // 4. V6 Crash Reports: default ON, opt-out discards on-device and sends ZERO HTTP requests
        val crashDir = Files.createTempDirectory("wp214_crash_test").toFile()
        try {
            var httpPosts = 0
            val transport = object : CrashTransport {
                override fun postCrashJson(bodyJson: String, accessToken: String?): CrashUploadResult {
                    httpPosts++
                    return CrashUploadResult.Uploaded
                }
            }
            val fileStore = CrashFileStore(crashDir, clock = clock)
            val reporter = CrashReporter(
                fileStore = fileStore,
                transport = transport,
                appVersion = BuildConfig.VERSION_NAME,
                buildNumber = BuildConfig.VERSION_CODE.toString(),
                clock = clock,
                initialPolicy = CrashReportingPolicy(memberEnabled = true, adminEnabled = true, noticeAcked = true),
            )
            assertTrue(reporter.capture("RuntimeException", "at com.guildhall.android.MainActivity.onCreate(MainActivity.kt:42)"))
            assertEquals(1, fileStore.listFiles().size)

            // Member opts out -> local crash files wiped, new capture discarded, 0 HTTP posts!
            reporter.updatePolicy(reporter.policy.value.copy(memberEnabled = false))
            assertEquals(0, fileStore.listFiles().size)
            assertFalse(reporter.capture("IllegalStateException", "at com.guildhall.android.MainActivity.onCreate(MainActivity.kt:50)"))
            assertEquals(0, reporter.flushPending())
            assertEquals(0, httpPosts)
        } finally {
            crashDir.deleteRecursively()
        }

        // 5. Offline outbox FIFO flush & duplicate-send idempotency (DP §10.11 criterion 3)
        val outbox = OutboxManager(InMemoryOutboxStore(), clock)
        runBlocking {
            val first = outbox.enqueueMessage("thr_wp214", "First offline reply")
            val second = outbox.enqueueMessage("thr_wp214", "Second offline reply")
            assertEquals(2, outbox.pendingCount())

            val sent = mutableListOf<String>()
            var firstCall = true
            outbox.flushFifo { pending ->
                sent.add(pending.clientMsgId)
                if (firstCall && pending.clientMsgId == first.clientMsgId) {
                    firstCall = false
                    throw GuildError(
                        code = GuildErrorCode.ALREADY_EXISTS,
                        reason = ErrorReason.ClientMsgId,
                        detailMessage = "duplicate idempotency key already committed",
                    )
                }
            }
            assertEquals(listOf(first.clientMsgId, second.clientMsgId), sent)
            assertEquals(0, outbox.pendingCount())
        }
    }
}
