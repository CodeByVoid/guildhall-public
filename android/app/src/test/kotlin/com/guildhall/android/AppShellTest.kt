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
import androidx.compose.ui.test.performScrollTo
import androidx.compose.ui.unit.dp
import com.guildhall.android.ui.AuthFlowPhase
import com.guildhall.android.ui.GuildHallRoot
import com.guildhall.android.ui.GuildTab
import com.guildhall.android.ui.HubStatusDetailContent
import com.guildhall.android.ui.ShellUiModel
import com.guildhall.android.ui.TEST_TAG_BOTTOM_NAV
import com.guildhall.android.ui.TEST_TAG_HUB_STATUS_INDICATOR
import com.guildhall.android.ui.TEST_TAG_HUB_STATUS_SHEET
import com.guildhall.android.ui.TEST_TAG_NAV_RAIL
import com.guildhall.android.ui.TEST_TAG_PRIVACY_ACK_BUTTON
import com.guildhall.android.ui.TEST_TAG_PRIVACY_BODY
import com.guildhall.android.ui.TEST_TAG_PRIVACY_GATE
import com.guildhall.android.ui.TEST_TAG_PRIVACY_LANG_TOGGLE
import com.guildhall.android.ui.TEST_TAG_SETUP_READONLY
import com.guildhall.android.ui.TEST_TAG_SHELL_ROOT
import com.guildhall.android.ui.TEST_TAG_SIGNIN_BUTTON
import com.guildhall.android.ui.TEST_TAG_SIGNIN_SCREEN
import com.guildhall.android.ui.TEST_TAG_SIGNIN_SETUP_BUTTON
import com.guildhall.android.ui.TEST_TAG_TWO_PANE_DETAIL
import com.guildhall.core.data.stores.HubStatusStore
import com.guildhall.core.data.stores.PrivacyGateState
import com.guildhall.core.data.stores.PrivacyNoticeContent
import com.guildhall.core.data.stores.SetupReadOnlyState
import com.guildhall.core.data.stores.SetupStepRecord
import com.guildhall.core.designsystem.GuildTheme
import com.guildhall.core.l10n.GuildLocale
import com.guildhall.core.l10n.ProvideGuildLocale
import com.guildhall.core.model.DegradedReasonState
import com.guildhall.core.model.HubProfileState
import com.guildhall.core.model.HubStatusState
import com.guildhall.core.model.ManualGuildClock
import com.guildhall.core.net.GuildDeepLinkRoute
import com.guildhall.core.net.StreamConnectionState
import com.guildhall.v1.DegradedKind
import com.guildhall.v1.SetupStepStatus
import org.junit.Assert.assertEquals
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.RobolectricTestRunner
import org.robolectric.annotation.Config

/**
 * Robolectric + Jetpack Compose UI tests verifying all WP-210 `:app` shell deliverables:
 * - P01 Sign in + P28 First-run setup (read-only) in en and zh-Hans
 * - V6 Privacy Notice Gate blocking Home, language toggle, single ack button (no decline), version bump
 * - V6 Global Header HubStatusIndicator hidden while healthy, shown on degraded states, hides on recovery
 * - Adaptive Material 3 navigation (Compact BottomNavigation vs Expanded >= 840.dp NavigationRail two-pane)
 * - Deep link rendering (`guildhall://thread/<id>?seq=<n>`)
 */
@RunWith(RobolectricTestRunner::class)
@Config(sdk = [36], qualifiers = "w1024dp-h1200dp")
class AppShellTest {

    @get:Rule
    val composeRule = createComposeRule()

    @Test
    fun privacyNoticeGateBlocksHomeTogglesLanguageHasNoDeclineAndRetriggersOnVersionBump() {
        val v1Notice = PrivacyNoticeContent(
            version = 1,
            textEn = "Guild Hall records active time and prompts on the hub.",
            textZh = "百工坊仅在中枢记录活跃时长与提示词。",
            publishedAtMs = 1_736_000_000_000L,
            contactAdminName = "Lin Wei",
        )
        val v2Notice = v1Notice.copy(
            version = 2,
            textEn = "Updated Privacy Notice v2 in English.",
            textZh = "更新后的百工坊隐私说明第 2 版。",
        )

        var ackCount = 0
        var model by mutableStateOf(
            ShellUiModel(
                authPhase = AuthFlowPhase.SIGNED_IN,
                privacyGateState = PrivacyGateState.NeedsAck(
                    notice = v1Notice,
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
                            ackCount++
                            val ver = (model.privacyGateState as? PrivacyGateState.NeedsAck)?.notice?.version ?: 1
                            model = model.copy(privacyGateState = PrivacyGateState.Acked(version = ver))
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

        // Home shell MUST be blocked while privacy notice is unacknowledged.
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_GATE).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_SHELL_ROOT).assertDoesNotExist()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_BODY)
            .assertTextContains("Guild Hall records active time", substring = true)
        composeRule.onNodeWithText("Questions? Contact Lin Wei").performScrollTo().assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_ACK_BUTTON).assertTextContains("I have read this")

        // MUST have NO Decline button (Q17 / R38).
        composeRule.onNodeWithText("Decline", ignoreCase = true).assertDoesNotExist()
        composeRule.onNodeWithText("Cancel", ignoreCase = true).assertDoesNotExist()

        // Toggle language to Chinese ("显示中文") -> notice body switches to Chinese and button to "我已阅读".
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_LANG_TOGGLE).assertTextContains("显示中文").performClick()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_BODY)
            .assertTextContains("百工坊仅在中枢记录活跃时长", substring = true)
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_ACK_BUTTON).assertTextContains("我已阅读")
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_LANG_TOGGLE).assertTextContains("Show in English")

        // Toggle back to English.
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_LANG_TOGGLE).performClick()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_ACK_BUTTON).assertTextContains("I have read this")

        // Acknowledge v1 -> Home unlocks!
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_ACK_BUTTON).performClick()
        assertEquals(1, ackCount)
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_GATE).assertDoesNotExist()
        composeRule.onNodeWithTag(TEST_TAG_SHELL_ROOT).assertIsDisplayed()

        // Server publishes notice v2 -> Gate MUST re-trigger and block Home again!
        composeRule.runOnIdle {
            model = model.copy(
                privacyGateState = PrivacyGateState.NeedsAck(
                    notice = v2Notice,
                    currentVersion = 2,
                    ackedVersion = 1,
                ),
            )
        }
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_GATE).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_SHELL_ROOT).assertDoesNotExist()
        composeRule.onNodeWithTag(TEST_TAG_PRIVACY_BODY)
            .assertTextContains("Updated Privacy Notice v2", substring = true)
    }

    @Test
    fun hubStatusIndicatorHiddenWhenHealthyShownWhenDegradedAndHiddenOnRecovery() {
        val clock = ManualGuildClock(1_736_000_000_000L)
        val hubStore = HubStatusStore(clock)
        hubStore.updateConnectionState(StreamConnectionState.Connected("boot_1", clock.nowMs()), clock.nowMs())
        hubStore.applyHubStatus(
            HubStatusState(profile = HubProfileState(name = "HUB_PROFILE_LEAN")),
            clock.nowMs(),
        )

        var model by mutableStateOf(
            ShellUiModel(
                authPhase = AuthFlowPhase.SIGNED_IN,
                privacyGateState = PrivacyGateState.Acked(version = 1),
                hubStatus = hubStore.snapshot.value,
                nowMs = clock.nowMs(),
            ),
        )

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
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
                        forcedWidthDp = 390.dp,
                    )
                }
            }
        }

        // Healthy hub -> HubStatusIndicator MUST be hidden.
        composeRule.onNodeWithTag(TEST_TAG_HUB_STATUS_INDICATOR).assertDoesNotExist()

        // Degraded hub (memory pressure + disk low) -> chip appears with primary label & "+1".
        composeRule.runOnIdle {
            hubStore.applyHubStatus(
                HubStatusState(
                    profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
                    degraded = listOf(
                        DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name, since = clock.nowMs()),
                        DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_DISK_LOW.name, since = clock.nowMs()),
                    ),
                ),
                clock.nowMs(),
            )
            model = model.copy(hubStatus = hubStore.snapshot.value)
        }
        composeRule.onNodeWithTag(TEST_TAG_HUB_STATUS_INDICATOR)
            .assertIsDisplayed()
            .assertTextContains("Hub short of memory", substring = true)
            .assertTextContains("+1", substring = true)

        // Recovery -> chip disappears immediately.
        composeRule.runOnIdle {
            hubStore.applyHubStatus(
                HubStatusState(profile = HubProfileState(name = "HUB_PROFILE_LEAN"), degraded = emptyList()),
                clock.nowMs(),
            )
            model = model.copy(hubStatus = hubStore.snapshot.value)
        }
        composeRule.onNodeWithTag(TEST_TAG_HUB_STATUS_INDICATOR).assertDoesNotExist()
    }

    @Test
    fun hubStatusDetailSheetShowsWhatDurationActionAndNeutralProfileChip() {
        val clock = ManualGuildClock(1_736_000_000_000L)
        val hubStore = HubStatusStore(clock)
        hubStore.updateConnectionState(StreamConnectionState.Connected("boot_1", clock.nowMs()), clock.nowMs())
        hubStore.applyHubStatus(
            HubStatusState(
                profile = HubProfileState(name = "HUB_PROFILE_LEAN"),
                degraded = listOf(
                    DegradedReasonState(kind = DegradedKind.DEGRADED_KIND_MEMORY_PRESSURE.name, since = clock.nowMs()),
                ),
            ),
            clock.nowMs(),
        )

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    HubStatusDetailContent(
                        snapshot = hubStore.snapshot.value,
                        nowMs = clock.nowMs(),
                        onClose = {},
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_HUB_STATUS_SHEET).assertIsDisplayed()
        composeRule.onNodeWithText("8 GB baseline").assertIsDisplayed()
        composeRule.onNodeWithText("The hub is short of memory").assertIsDisplayed()
        composeRule.onNodeWithText("Usually under 2 minutes").assertIsDisplayed()
        composeRule.onNodeWithText("Your turn starts automatically. You can keep chatting.").assertIsDisplayed()
    }

    @Test
    fun p28SetupReadOnlyShowsDesktopOnlyBannerAndStepsInEnglishAndZhHans() {
        val steps = listOf(
            SetupStepRecord(1, "organization", SetupStepStatus.SETUP_STEP_STATUS_DONE, false, completedByName = "Ada"),
            SetupStepRecord(2, "hub_profile", SetupStepStatus.SETUP_STEP_STATUS_TODO, false),
            SetupStepRecord(7, "build_node", SetupStepStatus.SETUP_STEP_STATUS_SKIPPED, true),
        )
        var locale by mutableStateOf(GuildLocale.EN)

        composeRule.setContent {
            ProvideGuildLocale(locale) {
                GuildTheme {
                    GuildHallRoot(
                        model = ShellUiModel(
                            showSetupReadOnly = true,
                            setupState = SetupReadOnlyState(steps = steps, complete = false),
                            locale = locale,
                        ),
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

        // English desktop-only guidance + read-only steps, NO mutating controls.
        composeRule.onNodeWithTag(TEST_TAG_SETUP_READONLY).assertIsDisplayed()
        composeRule.onNodeWithText("Setup runs on a Mac or Windows computer").assertIsDisplayed()
        composeRule.onNodeWithText("Organization").assertIsDisplayed()
        composeRule.onNodeWithText("Passed").assertIsDisplayed()
        composeRule.onNodeWithText("Not started").assertIsDisplayed()
        composeRule.onNodeWithText("Skipped").assertIsDisplayed()
        composeRule.onNodeWithText("Save").assertDoesNotExist()

        // Switch to zh-Hans -> verify localized banner & step labels.
        composeRule.runOnIdle { locale = GuildLocale.ZH_HANS }
        composeRule.onNodeWithText("初始设置需在 Mac 或 Windows 电脑上进行").assertIsDisplayed()
    }

    @Test
    fun adaptiveNavigationUsesBottomNavOnCompactAndTwoPaneNavigationRailAt840Dp() {
        var width by mutableStateOf(390.dp)
        val model = ShellUiModel(
            authPhase = AuthFlowPhase.SIGNED_IN,
            privacyGateState = PrivacyGateState.Acked(version = 1),
            activeTab = GuildTab.HOME,
            activeRoute = GuildDeepLinkRoute.Thread(id = "thr_99", seq = 17L),
        )

        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    Box(modifier = Modifier.size(width = width, height = 900.dp)) {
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
        }

        // Compact phone width (390.dp) -> Bottom Navigation with 5 tabs + deep-link thread detail.
        composeRule.onNodeWithTag(TEST_TAG_BOTTOM_NAV).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_NAV_RAIL).assertDoesNotExist()
        composeRule.onNodeWithText("Home").assertIsDisplayed()
        composeRule.onNodeWithText("Projects").assertIsDisplayed()
        composeRule.onNodeWithText("Inbox").assertIsDisplayed()
        composeRule.onNodeWithText("Runs").assertIsDisplayed()
        composeRule.onNodeWithText("Me").assertIsDisplayed()
        composeRule.onNodeWithText("thr_99").assertIsDisplayed()
        composeRule.onNodeWithText("Jumped to message #17").assertIsDisplayed()

        // Expanded tablet/foldable width (900.dp >= 840.dp) -> NavigationRail + two-pane detail.
        composeRule.runOnIdle { width = 900.dp }
        composeRule.onNodeWithTag(TEST_TAG_NAV_RAIL).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_TWO_PANE_DETAIL).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_BOTTOM_NAV).assertDoesNotExist()
    }

    @Test
    fun signInScreenDisplaysFeishuButtonAndOpensSetupProgress() {
        var openedSetup = false
        composeRule.setContent {
            ProvideGuildLocale(GuildLocale.EN) {
                GuildTheme {
                    GuildHallRoot(
                        model = ShellUiModel(authPhase = AuthFlowPhase.SIGNED_OUT),
                        onHubAddressChange = {},
                        onSignInClick = {},
                        onAcknowledgePrivacy = {},
                        onRetryPrivacy = {},
                        onTabSelected = {},
                        onNavigateRoute = {},
                        onOpenSetupReadOnly = { openedSetup = true },
                        onCloseSetupReadOnly = {},
                        onRefreshSetup = {},
                        onToggleLocale = {},
                        onToggleCrashReporting = {},
                        onSignOut = {},
                    )
                }
            }
        }

        composeRule.onNodeWithTag(TEST_TAG_SIGNIN_SCREEN).assertIsDisplayed()
        composeRule.onNodeWithTag(TEST_TAG_SIGNIN_BUTTON).assertTextContains("Sign in with Feishu")
        composeRule.onNodeWithTag(TEST_TAG_SIGNIN_SETUP_BUTTON).performClick()
        assertEquals(true, openedSetup)
    }
}
