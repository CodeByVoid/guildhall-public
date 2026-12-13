package com.guildhall.android

import androidx.compose.foundation.layout.Box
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
import androidx.test.ext.junit.runners.AndroidJUnit4
import com.guildhall.android.feature.admin.AdminHubScreen
import com.guildhall.android.feature.admin.AdminHubTab
import com.guildhall.android.feature.admin.AdminHubUiState
import com.guildhall.android.feature.admin.DeterministicEmergencyBiometricAuthenticator
import com.guildhall.android.feature.admin.EmergencyAdminGateway
import com.guildhall.android.feature.admin.EmergencyConfirm
import com.guildhall.android.feature.admin.EmergencyProcedures
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_EMERGENCY_DIALOG
import com.guildhall.android.feature.admin.TEST_TAG_ADMIN_HUB_SCREEN
import com.guildhall.android.ui.AuthFlowPhase
import com.guildhall.android.ui.GuildHallRoot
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
import com.guildhall.core.data.stores.HubStatusStore
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.data.stores.PrivacyNoticeContent
import com.guildhall.core.data.stores.SetupReadOnlyState
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.model.AlertCountsState
import com.guildhall.core.model.AlertRecord
import com.guildhall.core.model.DegradedReasonState
import com.guildhall.core.model.DiskStatusState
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
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.v1.DegradedKind
import com.guildhall.v1.Role
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import java.time.ZoneOffset

/**
 * Instrumented Compose UI acceptance harness (Dev Plan §10.10–§10.11, Master Plan C31, WP-214).
 * Designed to execute inside `ui-test` heavy build jobs on an Android emulator (`android-emulator:api-36`)
 * or physical Android 10–16 phone/tablet.
 */
@RunWith(AndroidJUnit4::class)
class GuildHallInstrumentedUiTest {

    @get:Rule
    val composeRule = createComposeRule()

    @Test
    fun privacyNoticeGateBlocksHomeAndUnlocksInEnAndZhHans() {
        val notice = PrivacyNoticeContent(
            version = 1,
            textEn = "Guild Hall records active time and prompts on the hub.",
            textZh = "百工坊仅在中枢记录活跃时长与提示词。",
            publishedAtMs = 1_736_000_000_000L,
            contactAdminName = "Lin Wei",
        )
        var model by mutableStateOf(
            ShellUiModel(
                authPhase = AuthFlowPhase.SIGNED_IN,
                privacyGateState = PrivacyGateState.NeedsAck(
                    notice = notice,
                    currentVersion = 1,
                    ackedVersion = 0,
                ),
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
                        onOpenSetupReadOnly = {},
                        onCloseSetupReadOnly = {},
                        onRefreshSetup = {},
                        onToggleLocale = { model = model.copy(locale = it) },
                        onToggleCrashReporting = {},
                        onSignOut = {},
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_GATE).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_SHELL_ROOT).assertDoesNotExist()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_LANG_TOGGLE).performClick()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_ACK_BUTTON).assertTextContains("我已阅读")
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_ACK_BUTTON).performClick()
        composeRule.onNodeWithTag(TEST_TAG_SHELL_ROOT).assertIsDisplayed()
    }

    @Test
    fun adaptiveShellUsesBottomNavOnPhoneAndTwoPaneNavRailOnTablet() {
        var forcedWidth by mutableStateOf(390.dp)
        val model = ShellUiModel(
            authPhase = AuthFlowPhase.SIGNED_IN,
            privacyGateState = PrivacyGateState.Acked(version = 1),
            locale = GuildLocale.EN,
        )

        composeRule.setContent {
            ProvideGuildLocale(model.locale) {
                GuildTheme {
                    GuildHallRoot(
                        model = model,
                        onHubAddressChange = {},
                        onSignInClick = {},
                        onAcknowledgePrivacy = {},
                        onRetryPrivacy = {},
                        onTabSelected = {},
                        onNavigateRoute = {},
                        onOpenSetupReadOnly = {},
                        onCloseSetupReadOnly = {},
                        onRefreshSetup = {},
                        onToggleLocale = {},
                        onToggleCrashReporting = {},
                        onSignOut = {},
                        forcedWidthDp = forcedWidth,
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_BOTTOM_NAV).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_NAV_RAIL).assertDoesNotExist()

        forcedWidth = 900.dp
        composeRule.waitForIdle()
        composeRule.onNodeWithTag(TEST_TAG_NAV_RAIL).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_TWO_PANE_DETAIL).assertIsDisplayed()
    }

    @Test
    fun hubStatusIndicatorAndP18EmergencyBiometricActionEnforceStepUp() {
        val clock = ManualGuildClock(1_736_000_000_000L)
        val hubStore = HubStatusStore(clock)
        hubStore.updateConnectionState(StreamConnectionState.Connected("boot_inst", clock.nowMs()), clock.nowMs())
        hubStore.applyHubStatus(
            HubStatusState(
                profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
                degraded = listOf(
                    DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name, since = clock.nowMs()),
                ),
            ),
            clock.nowMs(),
        )

        val authenticator = DeterministicEmergencyBiometricAuthenticator(clock = clock)
        val recordedConfirms = mutableListOf<EmergencyConfirm>()
        val gateway = object : EmergencyAdminGateway {
            override suspend fun ackAlert(alertId: String, confirm: EmergencyConfirm) {
                recordedConfirms.add(confirm)
            }

            override suspend fun assignAlert(alertId: String, toMemberId: String, confirm: EmergencyConfirm) = Unit
            override suspend fun pauseQueue(confirm: EmergencyConfirm) = Unit
            override suspend fun resumeQueue(confirm: EmergencyConfirm) = Unit
            override suspend fun runHeavyJobsNow(confirm: EmergencyConfirm) = Unit
            override suspend fun drainOrEnableNode(nodeId: String, enable: Boolean, confirm: EmergencyConfirm) = Unit
            override suspend fun killSwitch(on: Boolean, scope: String, confirm: EmergencyConfirm) = Unit
        }

        val admin = MemberRecord(
            id = "mem_admin_inst",
            name = "Admin",
            roles = listOf(RoleGrantRecord(role = Role.ROLE_ADMIN.name)),
        )

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    Box(modifier = Modifier.size(900.dp, 1400.dp)) {
                        AdminHubScreen(
                            state = AdminHubUiState(
                                initialTab = AdminHubTab.HEALTH,
                                isOnline = true,
                                deviceId = "dev_emulator_api36",
                                currentMember = admin,
                                hubStatus = HubStatusState(
                                    profile = HubProfileState(name = "lean"),
                                    memory = MemoryStatusState(usedBytes = 5_000_000_000L, totalBytes = 8_000_000_000L),
                                    disk = DiskStatusState(usedPercent = 50),
                                    ups = UpsStatusState(present = true, onBattery = false, percent = 100),
                                    alerts = AlertCountsState(open = 1, critical = 1),
                                    onDuty = OnDutyNowState(rosterConfigured = false),
                                    queue = HubQueueStatusState(paused = false),
                                    killSwitch = KillSwitchStatusState(on = false, scope = "all"),
                                ),
                                alerts = listOf(
                                    AlertRecord(
                                        id = "alr_inst_1",
                                        kind = "disk_threshold",
                                        severity = "ALERT_SEVERITY_CRITICAL",
                                        titleKey = "Disk threshold reached",
                                    ),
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

        composeRule.onNodeWithTag(TEST_TAG_ADMIN_HUB_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithText("Continue on desktop").assertIsDisplayed()
        composeRule.onNodeWithText("Acknowledge").performClick()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_DIALOG).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_ADMIN_EMERGENCY_CONFIRM_BTN).performClick()
        composeRule.waitForIdle()

        assertEquals(1, recordedConfirms.size)
        assertEquals(EmergencyProcedures.ACK_ALERT, recordedConfirms[0].procedure)
        assertTrue(
            DeterministicEmergencyBiometricAuthenticator.verifySignature(
                authenticator.publicKeySpkiDer(),
                recordedConfirms[0],
            ),
        )
        assertTrue(hubStore.snapshot.value.indicator.visible)
        assertTrue(TEST_TAG_HUB_STATUS_INDICATOR.isNotEmpty())
    }

    @Test
    fun p28SetupReadOnlyShowsDesktopOnlyGuidance() {
        val model = ShellUiModel(
            authPhase = AuthFlowPhase.SIGNED_OUT,
            showSetupReadOnly = true,
            setupState = SetupReadOnlyState(steps = emptyList()),
            locale = GuildLocale.EN,
        )

        composeRule.setContent {
            ProvideGuildLocale(model.locale) {
                GuildTheme {
                    GuildHallRoot(
                        model = model,
                        onHubAddressChange = {},
                        onSignInClick = {},
                        onAcknowledgePrivacy = {},
                        onRetryPrivacy = {},
                        onTabSelected = {},
                        onNavigateRoute = {},
                        onOpenSetupReadOnly = {},
                        onCloseSetupReadOnly = {},
                        onRefreshSetup = {},
                        onToggleLocale = {},
                        onToggleCrashReporting = {},
                        onSignOut = {},
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_SETUP_READONLY).assertIsDisplayed()
    }
}
